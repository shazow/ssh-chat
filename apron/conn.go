package apron

import (
	"net"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"golang.org/x/crypto/ssh"
)

// apronConn is the sshd.Connection of an Apron client.
type apronConn struct {
	conn   *server.Conn
	name   string
	client string
	linked protocol.User // Who a link's connection asked to be.
}

// isLinkedUser returns whether the connection is for a linked server's user.
func (ac *apronConn) isLinkedUser() bool {
	r, _ := remote.Of(ac.linked.Ext)
	return r.UserID != ""
}

// atHost returns "@host" for a linked server's user and for the link
// itself, or "" for anyone else.
func (ac *apronConn) atHost() string {
	if r, ok := remote.Of(ac.linked.Ext); ok {
		return "@" + remote.IDHost(r.Server)
	}
	return ""
}

func (ac *apronConn) PublicKey() ssh.PublicKey { return nil }
func (ac *apronConn) Name() string             { return ac.name }
func (ac *apronConn) ClientVersion() []byte    { return []byte(ac.client) }
func (ac *apronConn) Close() error             { ac.conn.Close(); return nil }

// RemoteAddr returns the client's address, or 0.0.0.0 if it has none.
func (ac *apronConn) RemoteAddr() net.Addr {
	if addr := ac.conn.RemoteAddr(); addr != nil {
		return addr
	}
	return &net.TCPAddr{IP: net.IPv4zero}
}

// newAddrKey returns what a client's address counts against limits as: its
// IP, or for IPv6 its /64, which one client may have all of. Only a
// WebSocket client has an address; for any other it returns "".
func newAddrKey(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, _ := net.SplitHostPort(addr.String())
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return host
}
