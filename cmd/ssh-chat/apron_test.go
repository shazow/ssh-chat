package main

import (
	"context"
	"testing"
)

func TestParseApronBind(t *testing.T) {
	for _, c := range []struct {
		bind string
		want apronBind
	}{
		{"127.0.0.1:8080", apronBind{listen: "127.0.0.1:8080"}},
		{":8080", apronBind{listen: ":8080"}},
		{"ssh.chat", apronBind{listen: ":443", domain: "ssh.chat"}},
		{"wss://ssh.chat", apronBind{listen: ":443", domain: "ssh.chat"}},
		{"wss://ssh.chat/", apronBind{listen: ":443", domain: "ssh.chat"}},
	} {
		got, err := parseApronBind(c.bind)
		if err != nil || got != c.want {
			t.Errorf("parseApronBind(%q) = %+v, %v; want %+v", c.bind, got, err, c.want)
		}
	}
	for bind, want := range map[string]string{
		"127.0.0.1:8080":    "ssh-chat",
		":8080":             "ssh-chat",
		"localhost:8080":    "ssh-chat",
		"chat.example:8080": "chat.example",
		"ssh.chat":          "ssh.chat",
		"wss://ssh.chat/":   "ssh.chat",
	} {
		b, err := parseApronBind(bind)
		if err != nil || b.room() != want {
			t.Errorf("parseApronBind(%q).room() = %q, %v; want %q", bind, b.room(), err, want)
		}
	}
	for _, bind := range []string{"8080", "localhost", "127.0.0.1", "https://ssh.chat/", "ws://ssh.chat/", "wss://ssh.chat:8443/", "wss://ssh.chat/ws", "wss://127.0.0.1/"} {
		if got, err := parseApronBind(bind); err == nil {
			t.Errorf("parseApronBind(%q) = %+v, want an error", bind, got)
		}
	}
}

// --apron-link's tokens derive from the host key and the normalized
// address, so that an invite works across restarts, and only with that key.
func TestApronLinks(t *testing.T) {
	links, err := newApronLinks([]byte("key"), []string{"WSS://Mirror.example/ws"})
	if err != nil || len(links) != 1 {
		t.Fatalf("newApronLinks: %v, %v", links, err)
	}
	again, _ := newApronLinks([]byte("key"), []string{"wss://mirror.example/ws"})
	other, _ := newApronLinks([]byte("other key"), []string{"wss://mirror.example/ws"})
	for token := range links {
		if mirror, ok := again.mirror(context.Background(), token); !ok || mirror != "wss://mirror.example/ws" {
			t.Errorf("the same key and address: %q, %v", mirror, ok)
		}
		if _, ok := other.mirror(context.Background(), token); ok {
			t.Error("another key's token signs in")
		}
	}
	if _, err := newApronLinks([]byte("key"), []string{"mirror.example"}); err == nil {
		t.Error("an address without a scheme was taken")
	}
}
