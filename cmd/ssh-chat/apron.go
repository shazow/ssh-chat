package main

import (
	"crypto/tls"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/shazow/ssh-chat/apron"
	"golang.org/x/crypto/acme/autocert"
)

// apronBind is where --apron-bind serves apron.chat clients.
type apronBind struct {
	listen string // Address to listen on.
	domain string // Domain to get a TLS certificate for, if any.
}

// parseApronBind parses a host and port, such as 127.0.0.1:8080, to serve
// ws on, or a domain, such as ssh.chat, to serve wss on port 443.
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

// roomID returns the room_id: the domain or host name, or apron.DefaultRoomID.
func (b apronBind) roomID() string {
	if b.domain != "" {
		return b.domain
	}
	if host, _, _ := net.SplitHostPort(b.listen); strings.Contains(host, ".") && net.ParseIP(host) == nil {
		return host
	}
	return apron.DefaultRoomID
}

// open listens, with TLS from Let's Encrypt for a domain, prints where, and
// returns the address for apron.chat clients.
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
		printApronAddress("ws://"+host+"/", "http://"+host+"/")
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
	printApronAddress("wss://"+b.domain+"/", "https://"+b.domain+"/")
	return tls.NewListener(l, m.TLSConfig()), "wss://" + b.domain + "/", nil
}

// printApronInvites prints the invite for each linked server.
func printApronInvites(links remote.Tokens, address, roomID string) {
	for _, token := range slices.Sorted(maps.Keys(links)) {
		invite := protocol.Link{Server: address, Room: roomID, Token: token}.URL(protocol.LinkPage)
		fmt.Printf("Share with %s: /remote connect `%s`\n", links[token], invite)
	}
}

// printApronAddress prints the address for apron.chat clients, and for
// browsers.
func printApronAddress(address, web string) {
	fmt.Printf("Listening for apron.chat on %s\n", address)
	fmt.Printf("Serving %s with a redirect to %s\n", web, protocol.Link{Server: address}.URL(protocol.LinkPage))
}
