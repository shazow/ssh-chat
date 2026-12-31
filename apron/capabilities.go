package apron

import (
	"context"
	"fmt"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"

	"github.com/shazow/ssh-chat/chat/message"
)

// userIDLocked returns a user's user_id, giving a new one to a new user.
func (g *Gateway) userIDLocked(user *message.User) string {
	if id, ok := g.userIDs[user]; ok {
		return id
	}
	g.nextID++
	id := fmt.Sprintf("u%d", g.nextID)
	g.userIDs[user], g.users[id] = id, user
	return id
}

// published are the fields of a user object, which a complete one carries
// even when empty, such as roles: [] for a member who is not op.
var published = []string{"name", "roles", "status"}

// userLocked returns a member's current user object.
func (g *Gateway) userLocked(user *message.User) apron.User {
	u := apron.User{UserID: g.userIDLocked(user), Name: user.Name(), Status: apron.StatusOnline}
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
	return apron.User{UserID: g.userIDLocked(user), Name: user.Name()}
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
	return apron.Room{RoomID: g.room, LogID: g.roomLogID, Description: g.topic}
}

// roomViewLocked returns the room as room_list and room_update carry it.
func (g *Gateway) roomViewLocked() apron.RoomView {
	log := g.logLocked()
	return apron.RoomView{Room: g.roomLocked(), LatestLogID: log.Latest, HistoryLogID: apron.At(log.Lower)}
}

// syncTopicLocked gives the room a new record when its topic changed, and
// sends it to every connection.
func (g *Gateway) syncTopicLocked() {
	topic := g.host.Topic()
	if topic == g.topic {
		return
	}
	g.topic, g.roomLogID = topic, g.clock.Next()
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
