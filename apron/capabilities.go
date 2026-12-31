package apron

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"golang.org/x/crypto/ssh"

	"github.com/shazow/ssh-chat/chat/message"
)

// userIDLocked returns a user's user_id, giving a new one to a new user.
// Linked servers keep a user_id as one person's for good, so it is never
// given to anyone else: an SSH user with a key gets the key's, unless a
// member in the room has it, and anyone else a random one.
func (g *Gateway) userIDLocked(user *message.User) string {
	if id, ok := g.userIDs[user]; ok {
		return id
	}
	id := g.keyID(user)
	if id == "" || g.inRoom(g.users[id]) {
		id = randomID()
	}
	g.userIDs[user], g.users[id] = id, user
	return id
}

// inRoom reports whether user is a member of the room.
func (g *Gateway) inRoom(user *message.User) bool {
	if user == nil {
		return false
	}
	_, ok := g.host.Member(user)
	return ok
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

// marshal returns key in the SSH wire format, or nil for no key.
func marshal(key ssh.PublicKey) []byte {
	if key == nil {
		return nil
	}
	return key.Marshal()
}

// randomID returns a random user_id, in keyID's form.
func randomID() string {
	b := make([]byte, 10)
	rand.Read(b)
	return "u" + idEncoding.EncodeToString(b)
}

// published are the fields of a user object, which a complete one carries
// even when empty, such as roles: [] for a member who is not op.
var published = []string{"name", "roles", "status"}

// userLocked returns a member's current user object.
func (g *Gateway) userLocked(user *message.User) apron.User {
	u := apron.User{UserID: g.userIDLocked(user), Name: apronName(user.Name(), g.exts[user]), Status: apron.StatusOnline, Ext: g.exts[user]}
	if away, _, _ := user.GetAway(); away {
		u.Status = statusAway
	}
	if member, ok := g.host.Member(user); ok && member.IsOp() {
		u.Roles = []string{"op"}
	}
	return u
}

// recordedLocked returns the user object a record keeps of a member.
func (g *Gateway) recordedLocked(user *message.User) apron.User {
	return apron.User{UserID: g.userIDLocked(user), Name: apronName(user.Name(), g.exts[user]), Ext: g.exts[user]}
}

// apronName returns a member's name for a user object: a linked server's
// user's without "@host", and a link's host. sshName is its inverse.
func apronName(name string, ext apron.Ext) string {
	r, ok := remote.Of(ext)
	if !ok {
		return name
	}
	host := remote.IDHost(r.Server)
	return cmp.Or(strings.TrimSuffix(name, "@"+host), host)
}

// sshName returns the ssh-chat name of a user object's member.
func sshName(u apron.User) string {
	r, ok := remote.Of(u.Ext)
	switch {
	case !ok:
		return u.Name
	case r.UserID == "":
		return "@" + remote.IDHost(r.Server)
	}
	return u.Name + "@" + remote.IDHost(r.Server)
}

// membersLocked returns the room's members as of the last sync.
func (g *Gateway) membersLocked() []apron.CurrentUser {
	users := []apron.CurrentUser{}
	for _, member := range g.roomMembers() {
		if u, ok := g.log.known[member.User]; ok {
			users = append(users, u.CompleteWith(apron.User{}, published...))
		}
	}
	return users
}

func (g *Gateway) roomLocked() apron.Room {
	room := apron.Room{RoomID: g.room, LogID: g.roomLogID, Title: g.room, Description: g.topic}
	if len(g.links) > 0 {
		room.Ext = apron.Ext{}.With(remote.Key, remote.Ext{Links: g.links})
	}
	return room
}

// roomViewLocked returns the room as room_list and room_update carry it.
func (g *Gateway) roomViewLocked() apron.RoomView {
	log := g.logLocked()
	return apron.RoomView{Room: g.roomLocked(), LatestLogID: log.Latest, HistoryLogID: apron.At(log.Lower)}
}

// syncTopicLocked gives the room a new record when its topic or its links
// changed, and sends it to every connection.
func (g *Gateway) syncTopicLocked() {
	topic, links := g.host.Topic(), []string{}
	for _, u := range g.log.known {
		if r, ok := remote.Of(u.Ext); ok && r.UserID == "" {
			links = append(links, r.Server)
		}
	}
	slices.Sort(links)
	if topic == g.topic && slices.Equal(links, g.links) {
		return
	}
	g.topic, g.links, g.roomLogID = topic, links, g.clock.Next()
	if frame, err := apron.Encode(apron.RoomUpdate{Updated: []apron.RoomView{g.roomViewLocked()}}); err == nil {
		g.server.Broadcast(frame, nil)
	}
}

func (g *Gateway) RoomList(_ context.Context, _ *server.Conn, p apron.RoomListParams, reply server.Reply[apron.RoomListResult]) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.syncLocked()
	var result apron.RoomListResult
	// Everyone is in the room, which has no threads.
	if p.Filter != apron.RoomsNotJoined && (p.RoomID != "" || p.ParentRoomID == "") {
		room := g.roomViewLocked()
		if p.Members {
			room.Members = g.membersLocked()
			if p.UserID != "" {
				room.Members = slices.DeleteFunc(room.Members, func(u apron.CurrentUser) bool { return u.UserID != p.UserID })
			}
			result.Users = room.Members
		}
		result.Joined = []apron.RoomView{room}
	}
	return reply.Send(result)
}

func (g *Gateway) RoomJoin(_ context.Context, _ *server.Conn, p apron.RoomJoinParams, _ server.Reply[apron.OK]) error {
	if p.UserID != "" {
		return apron.Unsupported("Everyone connected is in the room")
	}
	return nil
}

// RoomLeave of another user is /kick.
func (g *Gateway) RoomLeave(ctx context.Context, c *server.Conn, p apron.RoomLeaveParams, _ server.Reply[apron.OK]) error {
	s, _ := c.Data().(*session)
	if p.UserID == "" || p.UserID == c.UserID() {
		return apron.Denied("Everyone connected is in the room; disconnect to leave")
	}
	g.mu.Lock()
	target := g.users[p.UserID]
	g.mu.Unlock()
	if target == nil {
		return apron.InvalidParams("No such user in the room")
	}
	if !g.host.IsOp(s.user) {
		return apron.Denied("Only ops can remove people")
	}
	return g.run(ctx, s, "/kick "+target.ID())
}

func (g *Gateway) RoomSet(_ context.Context, _ *server.Conn, p apron.RoomSetParams, _ server.Reply[apron.RoomSetResult]) error {
	if p.RoomID == "" && p.Private == apron.Private {
		return apron.Unsupported("This server has no private rooms")
	}
	return apron.Denied("This server has one room, which can't be changed")
}

// historyLimit is the most records in a history page.
const historyLimit = 200

func (g *Gateway) History(_ context.Context, _ *server.Conn, p apron.HistoryParams, reply server.Reply[apron.HistoryResult]) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.syncLocked()
	return reply.Send(server.Page(g.logLocked(), p, historyLimit))
}

// Status changes nothing: ssh-chat has no notifications to mute.
func (g *Gateway) Status(_ context.Context, c *server.Conn, p apron.StatusParams, _ server.Reply[apron.OK]) error {
	if !p.Mute.IsZero() {
		c.Notify(apron.StatusUpdate{RoomID: p.RoomID, Mute: p.Mute})
	}
	return nil
}
