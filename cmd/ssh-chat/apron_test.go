package main

import "testing"

func TestParseApronBind(t *testing.T) {
	for _, c := range []struct {
		bind string
		want apronBind
		room string
	}{
		{"127.0.0.1:8080", apronBind{listen: "127.0.0.1:8080"}, "ssh-chat"},
		{":8080", apronBind{listen: ":8080"}, "ssh-chat"},
		{"localhost:8080", apronBind{listen: "localhost:8080"}, "ssh-chat"},
		{"chat.example:8080", apronBind{listen: "chat.example:8080"}, "chat.example"},
		{"ssh.chat", apronBind{listen: ":443", domain: "ssh.chat"}, "ssh.chat"},
		{"wss://ssh.chat", apronBind{listen: ":443", domain: "ssh.chat"}, "ssh.chat"},
		{"wss://ssh.chat/", apronBind{listen: ":443", domain: "ssh.chat"}, "ssh.chat"},
	} {
		got, err := parseApronBind(c.bind)
		if err != nil || got != c.want || got.roomID() != c.room {
			t.Errorf("parseApronBind(%q) = %+v (room %q), %v; want %+v (room %q)", c.bind, got, got.roomID(), err, c.want, c.room)
		}
	}
	for _, bind := range []string{"8080", "localhost", "127.0.0.1", "https://ssh.chat/", "ws://ssh.chat/", "wss://ssh.chat:8443/", "wss://ssh.chat/ws", "wss://127.0.0.1/"} {
		if got, err := parseApronBind(bind); err == nil {
			t.Errorf("parseApronBind(%q) = %+v, want an error", bind, got)
		}
	}
}
