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

// --apron-link without an invite prints a token derived from the host key,
// so that it works across restarts and only with that key, which a server
// signs in with as the address it states; with an invite, it connects to
// that invite's server.
func TestApronLinks(t *testing.T) {
	links, err := newApronLinks([]byte("key"), []string{"", "apron:?server=wss://mirror.example/ws&token=t"})
	if err != nil || links.listen == "" || len(links.dial) != 1 {
		t.Fatalf("newApronLinks: %+v, %v", links, err)
	}
	again, _ := newApronLinks([]byte("key"), []string{""})
	other, _ := newApronLinks([]byte("other key"), []string{""})
	if mirror, ok := again.mirror(context.Background(), links.listen, "wss://mirror.example/ws"); !ok || mirror != "wss://mirror.example/ws" {
		t.Errorf("the same key: %q, %v", mirror, ok)
	}
	if _, ok := again.mirror(context.Background(), links.listen, ""); ok {
		t.Error("a server that states no address signs in")
	}
	if _, ok := other.mirror(context.Background(), links.listen, "wss://mirror.example/ws"); ok {
		t.Error("another key's token signs in")
	}
	if dial, _ := newApronLinks([]byte("key"), []string{"apron:?server=wss://mirror.example/ws&token=t"}); dial.listen != "" {
		t.Error("an invite alone lets servers connect here")
	}
	for _, invite := range []string{"wss://mirror.example/ws", "apron:?server=wss://mirror.example/ws", "apron:?server=wss://a.example/&room=r&token=t"} {
		if _, err := newApronLinks([]byte("key"), []string{invite}); err == nil {
			t.Errorf("%q was taken as a server's invite", invite)
		}
	}
}
