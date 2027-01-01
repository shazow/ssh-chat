package apron

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"

	"github.com/shazow/ssh-chat/chat"
	"github.com/shazow/ssh-chat/chat/message"
	"github.com/shazow/ssh-chat/set"
)

// maxDeparted is how many members are kept after they leave.
const maxDeparted = 64

// logState is the room's log as Apron clients see it: the history buffer,
// with joins and leaves as membership records. Guarded by Gateway.mu.
type logState struct {
	entries     []message.Message // The buffer as of the last sync.
	present     map[protocol.LogID]bool
	memberships map[protocol.LogID]*protocol.Membership // Joins and leaves.

	// snapshots are membership records of every member, which the gateway
	// adds when the buffer drops joins and leaves.
	snapshots []protocol.Membership

	// replyTo has what messages from Apron clients reply to. bodies has
	// messages' text as sent, and the users they mention.
	replyTo map[msgKey]protocol.MessageRef
	bodies  map[msgKey]protocol.Body

	// known has the members as clients were last told of them. departed
	// has those who left since, whose leave may not be announced yet.
	known    map[*message.User]protocol.User
	departed []protocol.User

	// oldest and newest are the log_ids of the buffer's ends. Once the
	// buffer has dropped a message, evicted is set, and the log starts at
	// oldest.
	oldest, newest protocol.LogID
	evicted        bool
}

// newLogState returns an empty log.
func newLogState() *logState {
	return &logState{
		memberships: make(map[protocol.LogID]*protocol.Membership),
		replyTo:     make(map[msgKey]protocol.MessageRef),
		bodies:      make(map[msgKey]protocol.Body),
		known:       make(map[*message.User]protocol.User),
	}
}

// msgKey identifies a message. The room hands every member the same one.
type msgKey struct {
	kind string
	from *message.User
	when int64
	body string
}

// newMsgKey returns a message's key, which a rename doesn't change.
func newMsgKey(m message.Message) msgKey {
	k := msgKey{kind: fmt.Sprintf("%T", m), when: m.Timestamp().UnixNano(), body: m.String()}
	if b, ok := m.(interface{ Body() string }); ok {
		k.body = b.Body()
	}
	if f, ok := m.(message.MessageFrom); ok {
		k.from = f.From()
	}
	return k
}

// Announcements of joins and leaves.
var (
	reJoined = regexp.MustCompile(`^(.+) joined\. \(Connected: \d+\)$`)
	reLeft   = regexp.MustCompile(`^(.+) left\. \(After .+\)$`)
)

// syncLocked brings the log and the members up to date with the room: it
// gives message_ids to new messages, recognizes joins and leaves, and tells
// clients of members' changes.
func (g *Gateway) syncLocked() {
	entries := g.host.HistoryEntries()
	members := g.roomMembers()
	present := make(map[protocol.LogID]bool, len(entries))
	referenced := make(map[*message.User]bool)
	var oldest, newest protocol.LogID
	for i, m := range entries {
		key := newMsgKey(m)
		_, seen := g.msgIDs.Lookup(key)
		id := g.msgIDs.ID(key, m.Timestamp())
		present[id] = true
		if i == 0 {
			oldest = id
		}
		newest = id
		if f, ok := m.(message.MessageFrom); ok {
			referenced[f.From()] = true
		}
		if a, ok := m.(*message.AnnounceMsg); ok && !seen {
			g.noteMembershipLocked(id, a.Body(), members)
		}
		if !seen {
			g.noteMentionsLocked(m)
		}
	}
	// Whether a membership record left the log.
	lost := false
	for id, membership := range g.log.memberships {
		if !present[id] {
			delete(g.log.memberships, id)
			lost = true
		} else {
			referenced[g.users[membership.Members[0].User.UserID]] = true
		}
	}
	// A buffer that turned over since the last sync may have dropped
	// memberships the gateway never saw.
	unseen := g.log.newest != 0 && !present[g.log.newest]
	if len(entries) > 0 {
		if g.log.oldest != 0 && g.log.oldest != oldest {
			g.log.evicted = true
		}
		g.log.oldest, g.log.newest = oldest, newest
	}
	if g.log.evicted {
		before := len(g.log.snapshots)
		g.log.snapshots = slices.DeleteFunc(g.log.snapshots, func(s protocol.Membership) bool { return s.LogID < g.log.oldest })
		lost = lost || len(g.log.snapshots) < before
	}
	// Add a membership record of every member when the log has no other
	// way to tell who is in the room.
	if (unseen || lost && len(g.log.snapshots) == 0) && len(members) > 0 {
		snapshot := protocol.Membership{LogID: g.clock.Next(), RoomID: g.roomID}
		for _, member := range members {
			snapshot.Members = append(snapshot.Members, protocol.Member{User: g.authorLocked(member.User), Joined: true})
		}
		g.log.snapshots = append(g.log.snapshots, snapshot)
	}
	for key := range g.log.replyTo {
		if id, ok := g.msgIDs.Lookup(key); ok && !present[id] {
			delete(g.log.replyTo, key)
		}
	}
	for key := range g.log.bodies {
		if id, ok := g.msgIDs.Lookup(key); ok && !present[id] {
			delete(g.log.bodies, key)
		}
	}
	g.log.entries, g.log.present = entries, present

	known := make(map[*message.User]protocol.User, len(members))
	for _, member := range members {
		u := g.userLocked(member.User)
		if old, ok := g.log.known[member.User]; ok {
			g.server.PublishUser(server.UserChange{Before: old, After: u}, nil)
		}
		known[member.User] = u
		referenced[member.User] = true
	}
	for user, u := range g.log.known {
		if _, ok := known[user]; !ok {
			g.log.departed = append(g.log.departed, u)
		}
	}
	if extra := len(g.log.departed) - maxDeparted; extra > 0 {
		g.log.departed = g.log.departed[extra:]
	}
	g.log.known = known
	// Forget user_ids no longer in the room or the log, unless someone who
	// came back has the same one, such as a linked server's user or an SSH
	// user with the same key.
	for user, id := range g.userIDs {
		if !referenced[user] {
			delete(g.userIDs, user)
			delete(g.exts, user)
			if g.users[id] == user {
				g.server.ForgetUser(id)
				delete(g.users, id)
			}
		}
	}
	g.syncRoomLocked()
}

// noteMembershipLocked records an announcement of a join or a leave as a
// membership.
func (g *Gateway) noteMembershipLocked(id protocol.LogID, text string, members []*chat.Member) {
	var user protocol.User
	var joined bool
	if match := reJoined.FindStringSubmatch(text); match != nil {
		for _, member := range members {
			if member.Name() == match[1] {
				user, joined = g.userLocked(member.User), true
			}
		}
	} else if match := reLeft.FindStringSubmatch(text); match != nil {
		// Someone who left is announced after they're gone, maybe once
		// another member has their name.
		for i, u := range slices.Backward(g.log.departed) {
			if sshName(u) == match[1] {
				user = u
				g.log.departed = slices.Delete(g.log.departed, i, i+1)
				break
			}
		}
		for member, u := range g.log.known {
			if user.UserID == "" && sshName(u) == match[1] {
				user = u
				delete(g.log.known, member) // Departed, with its leave noted.
			}
		}
	}
	if user.UserID == "" {
		return
	}
	g.log.memberships[id] = &protocol.Membership{LogID: id, RoomID: g.roomID, Members: []protocol.Member{{
		User: protocol.User{UserID: user.UserID, Name: user.Name, Ext: user.Ext}, Joined: joined,
	}}}
}

// noteMentionsLocked notes which users a message from an SSH user mentions
// by name, such as @alice or @dora@b.example, for the message's record.
func (g *Gateway) noteMentionsLocked(m message.Message) {
	key := newMsgKey(m)
	if _, ok := g.log.bodies[key]; ok {
		return
	}
	var text string
	switch m := m.(type) {
	case message.PublicMsg:
		text = m.Body()
	case *message.EmoteMsg:
		text = m.Body()
	default:
		return
	}
	var mentioned []string
	writeMentions(text, func(name string) (string, bool) {
		if member, ok := g.host.MemberByID(name); ok {
			if id := g.userIDLocked(member.User); !slices.Contains(mentioned, id) {
				mentioned = append(mentioned, id)
			}
		}
		return "", false
	})
	if len(mentioned) > 0 {
		g.log.bodies[key] = protocol.Body{Text: text, Mentions: mentioned}
	}
}

// recordLocked returns the record of a message in the log.
func (g *Gateway) recordLocked(m message.Message, id protocol.LogID) (protocol.Record, bool) {
	snapshot := func(from protocol.User, body protocol.Body, ext protocol.Ext) (protocol.Record, bool) {
		if r, ok := remote.Of(from.Ext); ok && r.UserID != "" {
			ext = ext.With(remote.Key, remote.Ext{Server: r.Server, UserID: r.UserID})
		}
		return protocol.Record{LogID: id, Message: &protocol.Message{
			MessageID: id, LogID: id, RoomID: g.roomID, From: from, Body: body,
			ReplyTo: g.log.replyTo[newMsgKey(m)], Ext: ext,
		}}, true
	}
	switch m := m.(type) {
	case message.PublicMsg:
		body, ok := g.log.bodies[newMsgKey(m)]
		if !ok {
			body = protocol.Body{Text: m.Body()}
		}
		return snapshot(g.authorLocked(m.From()), body, nil)
	case *message.EmoteMsg:
		text := "_" + markdownEscaper.Replace(m.Body()) + "_"
		return snapshot(g.authorLocked(m.From()), protocol.Body{Text: text, Format: protocol.Markdown, Mentions: g.log.bodies[newMsgKey(m)].Mentions},
			protocol.Ext{}.With("ssh-chat", map[string]any{"emote": true}))
	case *message.AnnounceMsg:
		if membership := g.log.memberships[id]; membership != nil {
			return protocol.Record{LogID: id, Membership: membership}, true
		}
		return snapshot(protocol.RoomIdentity, protocol.Body{Text: plain(m.Body())}, nil)
	}
	return protocol.Record{}, false
}

// markdownEscaper escapes what would make an emote's text more than
// emphasized text in CommonMark, such as a link or an image.
var markdownEscaper = strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`, "~", `\~`)

// logLocked returns the log as of the last sync.
func (g *Gateway) logLocked() server.Log {
	room := g.roomLocked()
	records := []protocol.Record{{LogID: g.roomLogID, Room: &room}}
	for _, m := range g.log.entries {
		id, ok := g.msgIDs.Lookup(newMsgKey(m))
		if !ok {
			continue
		}
		if record, ok := g.recordLocked(m, id); ok {
			records = append(records, record)
		}
	}
	for i := range g.log.snapshots {
		records = append(records, protocol.Record{LogID: g.log.snapshots[i].LogID, Membership: &g.log.snapshots[i]})
	}
	slices.SortFunc(records, func(a, b protocol.Record) int { return cmp.Compare(a.LogID, b.LogID) })
	log := server.Log{Records: records, Lower: g.firstLogID, Latest: records[len(records)-1].LogID}
	if g.log.evicted {
		log.Lower = g.log.oldest
	}
	return log
}

// roomMembers returns the room's members.
func (g *Gateway) roomMembers() []*chat.Member {
	var members []*chat.Member
	g.host.Members.Each(func(_ string, item set.Item) error {
		if member, ok := item.Value().(*chat.Member); ok {
			members = append(members, member)
		}
		return nil
	})
	return members
}
