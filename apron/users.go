package apron

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"strings"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"golang.org/x/crypto/ssh"

	"github.com/shazow/ssh-chat/chat/message"
)

// userIDLocked returns a user's user_id, giving a new one to a new user.
// Linked servers treat a user_id as one person's for good, so it is never
// reused: an SSH user with a key gets one derived from the key, unless a
// member in the room has it already, and anyone else a random one.
func (g *Gateway) userIDLocked(user *message.User) string {
	if id, ok := g.userIDs[user]; ok {
		return id
	}
	id := g.keyID(user)
	if other := g.users[id]; other != nil {
		if _, ok := g.host.Member(other); ok {
			id = ""
		}
	}
	if id == "" {
		id = randomID()
	}
	g.userIDs[user], g.users[id] = id, user
	return id
}

// idEncoding is lowercase base32, which a mention can hold.
var idEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// keyID returns the user_id of an SSH user with a public key, derived from
// the key and the server's host key, or "" for a user without a key.
func (g *Gateway) keyID(user *message.User) string {
	k, ok := user.Identifier.(interface{ PublicKey() ssh.PublicKey })
	if !ok || k.PublicKey() == nil {
		return ""
	}
	h := sha256.New()
	h.Write(g.hostKey)
	h.Write(k.PublicKey().Marshal())
	return "u" + idEncoding.EncodeToString(h.Sum(nil)[:10])
}

// randomID returns a random user_id, in keyID's form.
func randomID() string {
	b := make([]byte, 10)
	rand.Read(b)
	return "u" + idEncoding.EncodeToString(b)
}

// completeFields are the fields a complete user object always has, even when
// empty, such as roles: [] for a member who is not op.
var completeFields = []string{"name", "roles", "status"}

// userLocked returns a member's current user object.
func (g *Gateway) userLocked(user *message.User) protocol.User {
	u := protocol.User{UserID: g.userIDLocked(user), Name: apronName(user.Name(), g.exts[user]), Status: protocol.StatusOnline, Ext: g.exts[user]}
	if away, _, _ := user.GetAway(); away {
		u.Status = statusAway
	}
	if member, ok := g.host.Member(user); ok && member.IsOp() {
		u.Roles = []string{"op"}
	}
	return u
}

// authorLocked returns the user object a record keeps of a member.
func (g *Gateway) authorLocked(user *message.User) protocol.User {
	return protocol.User{UserID: g.userIDLocked(user), Name: apronName(user.Name(), g.exts[user]), Ext: g.exts[user]}
}

// apronName returns a member's name as user objects carry it: a linked
// server's user's name without "@host", and a link's host. sshName undoes
// it.
func apronName(name string, ext protocol.Ext) string {
	r, ok := remote.Of(ext)
	if !ok {
		return name
	}
	host := remote.IDHost(r.Server)
	return cmp.Or(strings.TrimSuffix(name, "@"+host), host)
}

// sshName returns the ssh-chat name of a user object's member.
func sshName(u protocol.User) string {
	r, ok := remote.Of(u.Ext)
	switch {
	case !ok:
		return u.Name
	case r.UserID == "":
		return "@" + remote.IDHost(r.Server)
	}
	return u.Name + "@" + remote.IDHost(r.Server)
}

// currentUsersLocked returns the room's members as of the last sync.
func (g *Gateway) currentUsersLocked() []protocol.CurrentUser {
	users := []protocol.CurrentUser{}
	for _, member := range g.roomMembers() {
		if u, ok := g.log.known[member.User]; ok {
			users = append(users, u.CompleteWith(protocol.User{}, completeFields...))
		}
	}
	return users
}
