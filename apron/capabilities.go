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

// Users.

// userIDLocked returns a member's user_id, giving one to a user the gateway
// has not seen before. Mirrors keep a user_id as one person's for good, so
// one is never given to someone else, after a restart too: an SSH user
// with a public key gets the key's (keyID), and anyone else a random one.
// A second connection with a key that a member in the room holds gets a
// random one too, so that two members never share a user_id.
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

// idEncoding writes the part of a user_id after its u: lowercase base32,
// which Appendix A.3 lets a mention hold.
var idEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// keyID returns the user_id of an SSH user with a public key: u and 80
// bits of the SHA-256 of the server's host key and the user's key, such as
// uw6oajmx6fzoth7gf; the same on every connection and every run of this
// server, and another on another server. It returns "" for a user without
// a key.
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

// randomID returns a user_id of 80 random bits, in keyID's form, which
// never repeats.
func randomID() string {
	b := make([]byte, 10)
	rand.Read(b)
	return "u" + idEncoding.EncodeToString(b)
}

// userByIDLocked returns the user with a user_id, or nil.
func (g *Gateway) userByIDLocked(userID string) *message.User { return g.users[userID] }

// published are the profile fields the gateway publishes of a member
// (userLocked), which a complete user object carries, those the member has
// empty too, such as roles: [] for a member who is no op (§3.3.1).
var published = []string{"name", "roles", "status"}

// userLocked returns a member's current user object (§3.3.1), with every
// field the gateway publishes: complete once made so (User.CompleteWith).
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

// apronName returns the name a user object carries of a member whose
// ssh-chat name is name: a linked server's user's without the "@host"
// ssh-chat adds, as ext:remote keeps the name its server gives, and a
// link's its host. sshName is its inverse.
func apronName(name string, ext apron.Ext) string {
	r, ok := remote.Of(ext)
	if !ok {
		return name
	}
	host := remote.IDHost(r.Server)
	return cmp.Or(strings.TrimSuffix(name, "@"+host), host)
}

// sshName returns the ssh-chat name of the member whose user object is u.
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

// membersLocked returns the room's members as clients were last told of
// them, as complete user objects.
func (g *Gateway) membersLocked() []apron.CurrentUser {
	users := []apron.CurrentUser{}
	for _, member := range g.roomMembers() {
		if u, ok := g.log.known[member.User]; ok {
			users = append(users, u.CompleteWith(apron.User{}, published...))
		}
	}
	return users
}

// Rooms (§4.2): the one room, whose members are everyone connected.

func (g *Gateway) roomLocked() apron.Room {
	room := apron.Room{RoomID: g.room, LogID: g.roomLogID, Title: g.room, Description: g.topic}
	if len(g.links) > 0 {
		room.Ext = apron.Ext{}.With(remote.Key, remote.Ext{Links: g.links})
	}
	return room
}

// roomViewLocked returns the room's record with its delivery fields
// (§4.3.3), as room_list and room_update carry it.
func (g *Gateway) roomViewLocked() apron.RoomView {
	log := g.logLocked()
	return apron.RoomView{Room: g.roomLocked(), LatestLogID: log.Latest, HistoryLogID: apron.At(log.Lower)}
}

// syncTopicLocked gives the room a new record when its topic, or the
// links that share it, changed, and sends it to every connection as
// room_update updated (§4.2.3): a record is the room's state at its
// log_id, which a change of its description or ext moves on. The host changes the topic without telling the gateway, which
// so sees the change at its next sync.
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
	// Send makes the result what the filter asks for: the arrays it asks
	// for, empty too, and members only with members.
	var result apron.RoomListResult
	// Every connection has joined the room, which has no threads: it is
	// listed unless the request asks for rooms not joined, or for its
	// threads alone; and users are those of the rooms listed.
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
	// Under g.mu, so that the room is as the notifications before the
	// result left it, and those after it change it (§1).
	return reply.Send(result)
}

func (g *Gateway) RoomJoin(_ context.Context, _ *server.Conn, p apron.RoomJoinParams, _ server.Reply[apron.OK]) error {
	if p.UserID != "" {
		return apron.Unsupported("Everyone connected is in the room")
	}
	return nil // Every connection is in the room.
}

// RoomLeave of another user is an op's /kick; a connection leaves the room
// by closing.
func (g *Gateway) RoomLeave(ctx context.Context, c *server.Conn, p apron.RoomLeaveParams, _ server.Reply[apron.OK]) error {
	s, _ := c.Data().(*session)
	if p.UserID == "" || p.UserID == c.UserID() {
		return apron.Denied("Everyone connected is in the room; disconnect to leave")
	}
	g.mu.Lock()
	target := g.userByIDLocked(p.UserID)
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

// History (§4.3): the history buffer.

// historyLimit bounds a history page.
const historyLimit = 200

func (g *Gateway) History(_ context.Context, _ *server.Conn, p apron.HistoryParams, reply server.Reply[apron.HistoryResult]) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.syncLocked()
	return reply.Send(server.Page(g.logLocked(), p, historyLimit))
}

// Status (§4.5): members are online, or away. ssh-chat has no
// notifications to hold back, so mutes and idle reports change nothing.

func (g *Gateway) Status(_ context.Context, c *server.Conn, p apron.StatusParams, _ server.Reply[apron.OK]) error {
	if !p.Mute.IsZero() {
		c.Notify(apron.StatusUpdate{RoomID: p.RoomID, Mute: p.Mute})
	}
	return nil
}
