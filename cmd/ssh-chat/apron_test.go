package main

import "testing"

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
	for _, bind := range []string{"8080", "localhost", "127.0.0.1", "https://ssh.chat/", "ws://ssh.chat/", "wss://ssh.chat:8443/", "wss://ssh.chat/ws", "wss://127.0.0.1/"} {
		if got, err := parseApronBind(bind); err == nil {
			t.Errorf("parseApronBind(%q) = %+v, want an error", bind, got)
		}
	}
}
