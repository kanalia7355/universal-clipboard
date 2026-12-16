package iphone

import (
	"errors"
	"net"
	"slices"
	"time"
	"unicode/utf8"
)

type dict = map[string]any

var textTypes = []string{"public.utf8-plain-text", "public.plain-text", "public.text"}

type revision struct {
	nonce string
	count int64
}

type snapshot struct {
	revision
	items []any
}

func (s snapshot) offersText() bool {
	for _, raw := range s.items {
		item, _ := raw.(dict)
		types, _ := item["types"].([]any)
		for _, v := range types {
			if name, ok := v.(string); ok && slices.Contains(textTypes, name) {
				return true
			}
		}
	}
	return false
}

func (s snapshot) text() string {
	for _, raw := range s.items {
		item, _ := raw.(dict)
		data, _ := item["data"].(dict)
		for _, name := range textTypes {
			entry, _ := data[name].(dict)
			b, _ := entry["data"].([]byte)
			if len(b) > 0 && utf8.Valid(b) {
				return string(b)
			}
		}
	}
	return ""
}

func (s snapshot) listsTextAfterRichFormat() bool {
	for _, raw := range s.items {
		item, _ := raw.(dict)
		types, _ := item["types"].([]any)
		if len(types) == 0 {
			continue
		}
		if first, _ := types[0].(string); slices.Contains(textTypes, first) {
			continue
		}
		for _, v := range types[1:] {
			if name, ok := v.(string); ok && slices.Contains(textTypes, name) {
				return true
			}
		}
	}
	return false
}

type requestFunc func(dict) (snapshot, error)

func boardClient(conn net.Conn, client *remoteXPC) requestFunc {
	return func(request dict) (snapshot, error) {
		conn.SetDeadline(time.Now().Add(timeout))
		response, err := client.request(request)
		if err != nil {
			return snapshot{}, err
		}
		board, _ := response["pasteboard"].(dict)
		metadata, _ := board["metadata"].(dict)
		nonce, ok := metadata["nonce"].(string)
		count, valid := metadata["changeCount"].(int64)
		if !ok || !valid || response["command"] != request["command"].(string)+"_REPLY" {
			return snapshot{}, errors.New("invalid pasteboard reply")
		}
		items, _ := board["items"].([]any)
		return snapshot{revision{nonce, count}, items}, nil
	}
}

func pull(policy string) dict {
	return dict{"command": "PULL", "pasteboardName": "general", "dataPolicy": dict{policy: dict{}}}
}

func setText(text string) dict {
	data := dict{}
	payload := []byte(text)
	for _, name := range textTypes {
		data[name] = dict{"data": payload}
	}
	return dict{"command": "SET", "pasteboardName": "general", "sourceMetadata": nil, "items": []any{dict{"types": textTypes, "data": data}}}
}
