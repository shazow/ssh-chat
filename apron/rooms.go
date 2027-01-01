package apron

import (
	"context"
	"slices"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// maxHistoryPage is the most records in a history page.
const maxHistoryPage = 200

func (g *Gateway) roomLocked() protocol.Room {
	room := protocol.Room{RoomID: g.roomID, LogID: g.roomLogID, Title: g.roomID, Description: g.topic}
	if len(g.linkServers) > 0 {
		room.Ext = protocol.Ext{}.With(remote.Key, remote.Ext{Links: g.linkServers})
	}
	return room
}

// roomViewLocked returns the room as room_list and room_update carry it.
func (g *Gateway) roomViewLocked() protocol.RoomView {
	log := g.logLocked()
	return protocol.RoomView{Room: g.roomLocked(), LatestLogID: log.Latest, HistoryLogID: protocol.At(log.Lower)}
}

// syncRoomLocked gives the room a new record when its topic or its links
// changed, and sends it to every connection.
func (g *Gateway) syncRoomLocked() {
	topic, links := g.host.Topic(), []string{}
	for _, u := range g.log.known {
		if r, ok := remote.Of(u.Ext); ok && r.UserID == "" {
			links = append(links, r.Server)
		}
	}
	slices.Sort(links)
	if topic == g.topic && slices.Equal(links, g.linkServers) {
		return
	}
	g.topic, g.linkServers, g.roomLogID = topic, links, g.clock.Next()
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
			room.Members = g.currentUsersLocked()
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

// RoomLeave kicks another user, as /kick does.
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
	return g.runCommand(ctx, s, "/kick "+target.ID())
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
	return reply.Send(server.Page(g.logLocked(), p, maxHistoryPage))
}

// Status changes nothing: ssh-chat has no notifications to mute.
func (g *Gateway) Status(_ context.Context, c *server.Conn, p protocol.StatusParams, _ server.Reply[protocol.OK]) error {
	if !p.Mute.IsZero() {
		c.Notify(protocol.StatusUpdate{RoomID: p.RoomID, Mute: p.Mute})
	}
	return nil
}
