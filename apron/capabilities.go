package apron

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"slices"
	"strings"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"golang.org/x/crypto/ssh"

	"github.com/shazow/ssh-chat/chat/message"
)

// historyLimit is the most records in a history page.
const historyLimit = 200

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

// published are the fields a complete user object always has, even when
// empty, such as roles: [] for a member who is not op.
var published = []string{"name", "roles", "status"}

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

// recordedLocked returns the user object a record keeps of a member.
func (g *Gateway) recordedLocked(user *message.User) protocol.User {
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

// membersLocked returns the room's members as of the last sync.
func (g *Gateway) membersLocked() []protocol.CurrentUser {
	users := []protocol.CurrentUser{}
	for _, member := range g.roomMembers() {
		if u, ok := g.log.known[member.User]; ok {
			users = append(users, u.CompleteWith(protocol.User{}, published...))
		}
	}
	return users
}

func (g *Gateway) roomLocked() protocol.Room {
	room := protocol.Room{RoomID: g.room, LogID: g.roomLogID, Title: g.room, Description: g.topic}
	if len(g.links) > 0 {
		room.Ext = protocol.Ext{}.With(remote.Key, remote.Ext{Links: g.links})
	}
	return room
}

// roomViewLocked returns the room as room_list and room_update carry it.
func (g *Gateway) roomViewLocked() protocol.RoomView {
	log := g.logLocked()
	return protocol.RoomView{Room: g.roomLocked(), LatestLogID: log.Latest, HistoryLogID: protocol.At(log.Lower)}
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
	if frame, err := protocol.Encode(protocol.RoomUpdate{Updated: []protocol.RoomView{g.roomViewLocked()}}); err == nil {
		g.server.Broadcast(frame, nil)
	}
}

func (g *Gateway) RoomList(_ context.Context, _ *server.Conn, p protocol.RoomListParams, reply server.Reply[protocol.RoomListResult]) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.syncLocked()
	var result protocol.RoomListResult
	// Everyone is in the room, which has no threads.
	if p.Filter != protocol.RoomsNotJoined && (p.RoomID != "" || p.ParentRoomID == "") {
		room := g.roomViewLocked()
		if p.Members {
			room.Members = g.membersLocked()
			if p.UserID != "" {
				room.Members = slices.DeleteFunc(room.Members, func(u protocol.CurrentUser) bool { return u.UserID != p.UserID })
			}
			result.Users = room.Members
		}
		result.Joined = []protocol.RoomView{room}
	}
	return reply.Send(result)
}

func (g *Gateway) RoomJoin(_ context.Context, _ *server.Conn, p protocol.RoomJoinParams, _ server.Reply[protocol.OK]) error {
	if p.UserID != "" {
		return protocol.Unsupported("Everyone connected is in the room")
	}
	return nil
}

// RoomLeave of another user is /kick.
func (g *Gateway) RoomLeave(ctx context.Context, c *server.Conn, p protocol.RoomLeaveParams, _ server.Reply[protocol.OK]) error {
	s, _ := c.Data().(*session)
	if p.UserID == "" || p.UserID == c.UserID() {
		return protocol.Denied("Everyone connected is in the room; disconnect to leave")
	}
	g.mu.Lock()
	target := g.users[p.UserID]
	g.mu.Unlock()
	if target == nil {
		return protocol.InvalidParams("No such user in the room")
	}
	if !g.host.IsOp(s.user) {
		return protocol.Denied("Only ops can remove people")
	}
	return g.run(ctx, s, "/kick "+target.ID())
}

func (g *Gateway) RoomSet(_ context.Context, _ *server.Conn, p protocol.RoomSetParams, _ server.Reply[protocol.RoomSetResult]) error {
	if p.RoomID == "" && p.Private == protocol.Private {
		return protocol.Unsupported("This server has no private rooms")
	}
	return protocol.Denied("This server has one room, which can't be changed")
}

func (g *Gateway) History(_ context.Context, _ *server.Conn, p protocol.HistoryParams, reply server.Reply[protocol.HistoryResult]) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.syncLocked()
	return reply.Send(server.Page(g.logLocked(), p, historyLimit))
}

// Status changes nothing: ssh-chat has no notifications to mute.
func (g *Gateway) Status(_ context.Context, c *server.Conn, p protocol.StatusParams, _ server.Reply[protocol.OK]) error {
	if !p.Mute.IsZero() {
		c.Notify(protocol.StatusUpdate{RoomID: p.RoomID, Mute: p.Mute})
	}
	return nil
}
