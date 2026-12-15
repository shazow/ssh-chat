package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/acme/autocert"
)

// apronBind is where --apron-bind serves the chat over Apron.
type apronBind struct {
	listen string // the address to listen on
	path   string // where the WebSocket is
	domain string // with wss, the domain a certificate is got for
}

// parseApronBind reads --apron-bind: a host and port, such as
// 127.0.0.1:8080, serves ws at /ws; a domain alone, such as ssh.chat, is
// wss://ssh.chat/; a ws URL, such as ws://:8080/chat,
// serves ws at its path; and a wss URL, such as wss://ssh.chat/, serves
// wss at its path, on port 443 unless it names one, with a Let's Encrypt
// certificate for its host.
func parseApronBind(bind string) (apronBind, error) {
	u, err := url.Parse(bind)
	if !strings.Contains(bind, "://") {
		if !strings.Contains(bind, ":") && strings.Contains(bind, ".") {
			return parseApronBind("wss://" + bind + "/")
		}
		// A host and port, as before URLs.
		if _, _, err := net.SplitHostPort(bind); err != nil {
			return apronBind{}, fmt.Errorf("use a host and port, such as 127.0.0.1:8080, or a ws or wss URL, such as wss://ssh.chat/")
		}
		return apronBind{listen: bind, path: "/ws"}, nil
	}
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") {
		return apronBind{}, fmt.Errorf("use a ws or wss URL, such as wss://ssh.chat/, or a host and port")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return apronBind{}, fmt.Errorf("use a ws or wss URL without user, query, or fragment")
	}
	b := apronBind{path: u.EscapedPath()}
	if b.path == "" {
		b.path = "/"
	}
	port := u.Port()
	if u.Scheme == "wss" {
		b.domain = u.Hostname()
		if b.domain == "" || net.ParseIP(b.domain) != nil {
			return apronBind{}, fmt.Errorf("a wss URL names the domain to get a certificate for, such as wss://ssh.chat/")
		}
		// It listens on every interface: the domain is for the certificate.
		b.listen = net.JoinHostPort("", cmpOr(port, "443"))
	} else {
		b.listen = net.JoinHostPort(u.Hostname(), cmpOr(port, "80"))
	}
	return b, nil
}

// listenAndAddress opens b's listener, and returns the address clients
// connect to: with a domain, over TLS with certificates from Let's
// Encrypt, which it answers for on the same port (TLS-ALPN-01), and caches
// in the user's cache directory. On port 443, it also redirects http on
// port 80 to https.
func (b apronBind) listenAndAddress() (net.Listener, string, error) {
	l, err := net.Listen("tcp", b.listen)
	if err != nil {
		return nil, "", err
	}
	if b.domain == "" {
		return l, "ws://" + l.Addr().String() + b.path, nil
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
	address := "wss://" + b.domain
	if _, port, _ := net.SplitHostPort(b.listen); port != "443" {
		address += ":" + port
	} else {
		// http:// goes to https://, at the same path; best effort.
		go func() { fmt.Fprintln(os.Stderr, http.ListenAndServe(":80", m.HTTPHandler(nil))) }()
	}
	return tls.NewListener(l, m.TLSConfig()), address + b.path, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
