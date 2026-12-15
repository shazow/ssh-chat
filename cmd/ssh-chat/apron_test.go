package main

import "testing"

func TestParseApronBind(t *testing.T) {
	for _, c := range []struct {
		bind string
		want apronBind
	}{
		{"127.0.0.1:8080", apronBind{listen: "127.0.0.1:8080", path: "/ws"}},
		{":8080", apronBind{listen: ":8080", path: "/ws"}},
		{"ws://127.0.0.1:8080/chat", apronBind{listen: "127.0.0.1:8080", path: "/chat"}},
		{"ws://localhost", apronBind{listen: "localhost:80", path: "/"}},
		{"wss://ssh.chat/", apronBind{listen: ":443", path: "/", domain: "ssh.chat"}},
		{"wss://ssh.chat", apronBind{listen: ":443", path: "/", domain: "ssh.chat"}},
		{"ssh.chat", apronBind{listen: ":443", path: "/", domain: "ssh.chat"}},
		{"wss://ssh.chat:8443/ws", apronBind{listen: ":8443", path: "/ws", domain: "ssh.chat"}},
	} {
		got, err := parseApronBind(c.bind)
		if err != nil || got != c.want {
			t.Errorf("parseApronBind(%q) = %+v, %v; want %+v", c.bind, got, err, c.want)
		}
	}
	for _, bind := range []string{"8080", "127.0.0.1", "localhost", "https://ssh.chat/", "wss://127.0.0.1/", "wss:///ws", "wss://ssh.chat/?x=1", "wss://u@ssh.chat/"} {
		if got, err := parseApronBind(bind); err == nil {
			t.Errorf("parseApronBind(%q) = %+v, want an error", bind, got)
		}
	}
}
