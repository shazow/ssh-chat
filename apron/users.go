package apron

import (
	"fmt"

	protocol "github.com/apron-chat/apron-server-go/apron"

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

// completeFields are the fields a complete user object always has, even when
// empty, such as roles: [] for a member who is not op.
var completeFields = []string{"name", "roles", "status"}

// userLocked returns a member's current user object.
func (g *Gateway) userLocked(user *message.User) protocol.User {
	u := protocol.User{UserID: g.userIDLocked(user), Name: user.Name(), Status: protocol.StatusOnline}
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
	return protocol.User{UserID: g.userIDLocked(user), Name: user.Name()}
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
