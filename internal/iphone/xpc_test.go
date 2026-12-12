package iphone

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/danielpaulus/go-ios/ios/xpc"
	"golang.org/x/net/http2"
)

func TestLargePasteboardMessage(t *testing.T) {
	var fromPhone, toPhone bytes.Buffer
	peer := http2.NewFramer(&fromPhone, &toPhone)
	// The write runs out of both connection and stream credit before the reply.
	peer.WriteWindowUpdate(0, 1<<20)
	peer.WriteWindowUpdate(1, 1<<20)
	var reply bytes.Buffer
	xpc.EncodeMessage(&reply, xpc.Message{Flags: xpc.AlwaysSetFlag})
	xpc.EncodeMessage(&reply, xpc.Message{Body: dict{"command": "SET_REPLY"}})
	peer.WriteData(3, false, reply.Next(7))
	peer.WriteData(3, false, reply.Bytes())
	client := remoteXPC{frames: http2.NewFramer(&toPhone, &fromPhone), replyStream: 3, nextID: 1, connectionWindow: 65535, windows: map[uint32]int{1: 65535, 3: 65535}, initialWindow: 65535}
	text := strings.Repeat("🍏", 12000)
	ack, err := client.request(setText(text))
	if err != nil || ack["command"] != "SET_REPLY" {
		t.Fatalf("reply: %v %v", ack, err)
	}
	var request bytes.Buffer
	for {
		frame, err := peer.ReadFrame()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if data, ok := frame.(*http2.DataFrame); ok {
			if data.StreamID != 1 || data.Length > 16384 {
				t.Fatalf("bad data frame %v", data.Header())
			}
			request.Write(data.Data())
		}
	}
	msg, err := xpc.DecodeMessage(&request)
	if err != nil {
		t.Fatal(err)
	}
	got := snapshot{items: msg.Body["items"].([]any)}
	if got.text() != text {
		t.Fatal("text changed while framing")
	}
}

func TestWriteStopsAtWindow(t *testing.T) {
	for _, win := range [][2]int{{65535, 90000}, {90000, 65535}} {
		var sent bytes.Buffer
		client := remoteXPC{frames: http2.NewFramer(&sent, bytes.NewReader(nil)), connectionWindow: win[0], windows: map[uint32]int{1: win[1]}}
		if err := client.writeData(1, make([]byte, 80000)); err != io.EOF {
			t.Fatal("expected to wait for window update", err)
		}
		peer := http2.NewFramer(io.Discard, &sent)
		total := 0
		for sent.Len() > 0 {
			frame, err := peer.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			total += len(frame.(*http2.DataFrame).Data())
		}
		if total != 65535 {
			t.Fatalf("sent %d bytes before window update", total)
		}
	}
}

func TestReplyEndAndFileReset(t *testing.T) {
	var frames bytes.Buffer
	peer := http2.NewFramer(&frames, nil)
	peer.WriteRSTStream(5, http2.ErrCodeStreamClosed)
	peer.WriteData(3, true, []byte("final"))
	peer.WriteData(3, false, []byte("unexpected"))
	client := remoteXPC{frames: http2.NewFramer(io.Discard, &frames), replyStream: 3}
	data, err := io.ReadAll(&client)
	if err != nil || string(data) != "final" || frames.Len() == 0 {
		t.Fatal(string(data), err)
	}
	frames.Reset()
	peer.WriteRSTStream(5, http2.ErrCodeInternal)
	client.replyEnded = false
	if err := client.readFrame(); err != io.ErrUnexpectedEOF {
		t.Fatal(err)
	}
}
