package iphone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios/xpc"
)

func TestLiveOnlyTextSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	const phoneText = "  hello\n🍏\n"
	const desktopText = "one\ntwo"
	events := make(chan struct{}, 8)
	pushed := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/ios/stream":
			fmt.Fprint(w, ": connected\n\n: keepalive\n\n")
			for _, item := range []dict{
				{"origin": origin, "text": "echo"},
				{"origin": "linux", "text": ""},
				{"origin": "linux", "text": strings.Repeat("🍏", 26)},
				{"origin": "linux", "text": desktopText},
			} {
				data, _ := json.Marshal(item)
				fmt.Fprintf(w, "data: %s\n\n", data)
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "POST /v1/ios/push":
			if r.Header.Get("Content-Type") != "text/plain;charset=utf-8" {
				t.Error("missing text content type")
			}
			data, _ := io.ReadAll(r.Body)
			pushed <- string(data)
		default:
			t.Errorf("unexpected URL %s", r.URL)
		}
	}))
	defer server.Close()

	text := func(count int64, s string) snapshot {
		return snapshot{revision{"board", count}, []any{dict{"types": []any{textTypes[0]}, "data": dict{textTypes[0]: dict{"data": []byte(s)}}}}}
	}
	own := text(2, desktopText)
	copy := text(3, phoneText)
	large := text(4, strings.Repeat("🍏", 26))
	responses := []snapshot{
		text(1, "preexisting"), own, own, copy, copy, copy, large, large,
		{revision{"board", 5}, []any{dict{"types": []any{"public.jpeg"}}}},
		{revision{"board", 6}, nil},
	}
	var calls []string
	request := func(req dict) (snapshot, error) {
		if len(responses) == 0 {
			t.Fatal("unexpected request")
		}
		reply := responses[0]
		responses = responses[1:]
		if req["command"] == "SET" {
			calls = append(calls, "SET")
			// Deliver notifications before the device acknowledges our write.
			for range 6 {
				events <- struct{}{}
			}
			close(events)
			var wire bytes.Buffer
			if err := xpc.EncodeMessage(&wire, xpc.Message{Body: req}); err != nil {
				t.Fatal(err)
			}
			decoded, err := xpc.DecodeMessage(&wire)
			if err != nil {
				t.Fatal(err)
			}
			got := snapshot{items: decoded.Body["items"].([]any)}
			if !got.offersText() || got.text() != desktopText {
				t.Fatalf("bad SET: %+v", got)
			}
		} else {
			for policy := range req["dataPolicy"].(dict) {
				calls = append(calls, policy)
			}
		}
		return reply, nil
	}
	err := syncText(ctx, request, events, server.URL, 100)
	if err == nil || err.Error() != "iPhone notifications stopped" {
		t.Fatalf("sync: %v", err)
	}
	want := "allPromised SET allPromised allPromised promiseSecondary allPromised allPromised promiseSecondary allPromised allPromised"
	if strings.Join(calls, " ") != want {
		t.Errorf("unexpected operations %v", calls)
	}
	if len(pushed) != 1 || <-pushed != phoneText {
		t.Error("expected exactly one unmodified phone copy")
	}
}

func TestRejectReplayAndClosedStream(t *testing.T) {
	for _, first := range []string{`data: {"text":"old"}`, ": connected"} {
		t.Run(first, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, first) }))
			defer server.Close()
			calls := 0
			err := syncText(t.Context(), func(dict) (snapshot, error) { calls++; return snapshot{}, nil }, nil, server.URL, 100)
			if err == nil || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}
