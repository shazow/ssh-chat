package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/shazow/ssh-chat/apron"
	"golang.org/x/crypto/acme/autocert"
)

// apronBind is where --apron-bind serves the chat over Apron, at the root.
type apronBind struct {
	listen string // the address to listen on
	domain string // with wss, the domain a certificate is got for
}

// parseApronBind reads --apron-bind: a host and port, such as
// 127.0.0.1:8080, serves ws; a domain, such as ssh.chat or wss://ssh.chat,
// serves wss on port 443.
func parseApronBind(bind string) (apronBind, error) {
	if domain, ok := strings.CutPrefix(bind, "wss://"); ok {
		bind = strings.TrimSuffix(domain, "/")
	} else if _, _, err := net.SplitHostPort(bind); err == nil && !strings.Contains(bind, "/") {
		return apronBind{listen: bind}, nil
	}
	if !strings.Contains(bind, ".") || strings.ContainsAny(bind, ":/?#@") || net.ParseIP(bind) != nil {
		return apronBind{}, fmt.Errorf("use a host and port, such as 127.0.0.1:8080, or a domain, such as ssh.chat")
	}
	return apronBind{listen: ":443", domain: bind}, nil
}

// room is the room_id of the chat: its domain, such as ssh.chat, or the
// host of a host and port, such as chat.example:8080, when it is one, and
// else apron.DefaultRoom.
func (b apronBind) room() string {
	if b.domain != "" {
		return b.domain
	}
	if host, _, _ := net.SplitHostPort(b.listen); strings.Contains(host, ".") && net.ParseIP(host) == nil {
		return host
	}
	return apron.DefaultRoom
}

// open opens b's listener, and prints where it serves. With a domain, it
// serves TLS with certificates from Let's Encrypt, which it answers for on
// the same port (TLS-ALPN-01) and caches in the user's cache directory.
func (b apronBind) open() (net.Listener, string, error) {
	l, err := net.Listen("tcp", b.listen)
	if err != nil {
		return nil, "", err
	}
	if b.domain == "" {
		host, port, _ := net.SplitHostPort(l.Addr().String())
		if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
			host = "localhost"
		}
		host = net.JoinHostPort(host, port)
		printApron("ws://"+host+"/", "http://"+host+"/")
		return l, "ws://" + host + "/", nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		l.Close()
		return nil, "", fmt.Errorf("no directory to cache certificates in: %w", err)
	}
	m := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(b.domain),
		Cache:      autocert.DirCache(filepath.Join(cache, "ssh-chat", "autocert")),
	}
	printApron("wss://"+b.domain+"/", "https://"+b.domain+"/")
	return tls.NewListener(l, m.TLSConfig()), "wss://" + b.domain + "/", nil
}

// apronLinks is --apron-link: the invites of servers to connect to and
// share the room with, and, for --apron-link without one, the token that
// servers connecting here sign in with: derived from the host key, so that
// the printed invite works across restarts.
type apronLinks struct {
	dial   []string
	listen string
}

func newApronLinks(secret []byte, values []string) (apronLinks, error) {
	var l apronLinks
	for _, value := range values {
		if value == "" {
			mac := hmac.New(sha256.New, secret)
			mac.Write([]byte("apron-link"))
			l.listen = base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
			continue
		}
		if link, err := protocol.ParseLink(value); err != nil || link.Server == "" || link.Token == "" || link.Room != "" {
			return l, fmt.Errorf("%q is not a server's invite, with server and token", value)
		}
		l.dial = append(l.dial, value)
	}
	return l, nil
}

// mirror is apron.Config.Links: a server that signs in with the printed
// token mirrors the room, as the address it states.
func (l apronLinks) mirror(_ context.Context, token, stated string) (string, bool) {
	return stated, l.listen != "" && stated != "" && hmac.Equal([]byte(token), []byte(l.listen))
}

// start prints the invite for servers to connect here with, and connects
// to the server of each invite, printing when the connection changes.
func (l apronLinks) start(s *server.Server, address, room string) {
	if l.listen != "" {
		fmt.Printf("Share the room with an apron.chat server: /remote connect `%s`\n", protocol.Link{Server: address, Room: room, Token: l.listen}.Apron())
	}
	for _, invite := range l.dial {
		go func() {
			err := s.DialLink(context.Background(), invite, func(state server.LinkState) {
				if state.Connected {
					fmt.Printf("Sharing the room with %s\n", state.Mirror)
				} else if state.Err != nil {
					fmt.Fprintf(os.Stderr, "Connection to %s failed, retrying in %s: %v\n", state.Mirror, state.Retry, state.Err)
				}
			})
			fmt.Fprintf(os.Stderr, "Stopped sharing the room with the server of %s: %v\n", invite, err)
		}()
	}
}

// printApron prints where it serves apron.chat clients, and the page
// browsers open, which redirects to link.apron.chat.
func printApron(address, web string) {
	fmt.Printf("Listening for apron.chat on %s\n", address)
	fmt.Printf("Serving %s with a redirect to %s\n", web, protocol.Link{Server: address}.URL(protocol.LinkPage))
}
