// Package apron serves ssh-chat's room to apron.chat clients, over the Apron
// chat protocol (https://github.com/shazow/apron). An Apron connection joins
// the room as a member, like an SSH connection, and its input goes through
// the room, so commands, mutes, bans, ops and rate limits apply to it too.
package apron

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/shazow/rateio"
	"golang.org/x/crypto/ssh"

	sshchat "github.com/shazow/ssh-chat"
	"github.com/shazow/ssh-chat/chat/message"
	"github.com/shazow/ssh-chat/internal/sanitize"
)

// DefaultRoomID is the room_id of the room, unless Config.RoomID is set.
const DefaultRoomID = "ssh-chat"

const (
	// statusAway is the status of a member who is /away.
	statusAway protocol.Status = "away"

	// watchInterval is how often the gateway syncs with the room on its own.
	watchInterval = time.Second

	// settleGrace is how long settle waits for replies after its barrier.
	settleGrace = 10 * time.Millisecond

	// maxQueued is how many messages a member may fall behind before it is
	// closed.
	maxQueued = 1000

	// maxConnections is how many clients may be connected at once, and
	// maxAddrConnections how many of them from one address.
	maxConnections     = 1000
	maxAddrConnections = 20

	// maxSignIns is how many times guests may sign in from one address in
	// signInWindow, as each sign-in announces a join.
	maxSignIns   = 10
	signInWindow = time.Minute

	// throttleNoticeInterval is how often the room is told that a link is
	// throttled.
	throttleNoticeInterval = time.Minute

	// maxLinkUsers is how many users of one linked server may be in the
	// room.
	maxLinkUsers = 1000

	// maxMentions is how many users a message may mention, as aprond allows.
	maxMentions = 256

	// maxFrame is how many bytes a frame from a client may have: a message
	// of the few lines the rate limit allows, with its mentions, fits.
	maxFrame = 32 << 10
)

// signInTimeout is how long a client may stay connected without signing in.
var signInTimeout = 30 * time.Second

// errDisconnected is the error of a member's connection once it is closed.
var errDisconnected = protocol.Denied("Disconnected from the chat")

// errFellBehind is the error of a member's connection closed by consume.
var errFellBehind = protocol.Denied("Disconnected for falling too far behind the chat")

// Config of a Gateway.
type Config struct {
	Host    *sshchat.Host
	Auth    *sshchat.Auth
	Version string // ssh-chat version.
	RoomID  string // room_id of the room, or DefaultRoomID if empty.

	// Links returns the linked server that a link token is for. Its users
	// join the room as linked users.
	Links func(ctx context.Context, token string) (mirror string, ok bool)

	// HostKey is the server's SSH host key, which SSH users' user_ids are
	// derived from.
	HostKey ssh.PublicKey
}

// Gateway is an Apron server for an ssh-chat Host.
type Gateway struct {
	host    *sshchat.Host
	auth    *sshchat.Auth
	version string
	hostKey []byte
	server  *server.Server
	clock   server.Clock
	msgIDs  server.MessageIDs[msgKey]
	roomID  string

	// firstLogID is the log_id where the room's history starts, and
	// roomLogID that of the room's latest record, which has the topic and
	// the addresses of linked servers in the room.
	firstLogID  protocol.LogID
	roomLogID   protocol.LogID
	topic       string
	linkServers []string

	mu         sync.Mutex
	userIDs    map[*message.User]string
	users      map[string]*message.User
	exts       map[*message.User]protocol.Ext // Linked servers' users' ext.remote.
	apronConns map[*message.User]*server.Conn // Apron members.
	guests     int
	log        *logState

	// A linked server's users share a rate limit, so that one link can't
	// flood the room. The room is told when a link is throttled, at most
	// once a throttleNoticeInterval. Both are by "@host" (session.atHost).
	linkLimits map[string]rateio.Limiter
	throttled  map[string]time.Time

	// addrConns counts the connections from each address, and addrSignIns
	// guests' sign-ins since addrSignInsSince, both by newAddrKey.
	addrConns        map[string]int
	addrSignIns      map[string]int
	addrSignInsSince time.Time
}

// New returns a Gateway that joins Apron clients to the host's room.
func New(config Config) *Gateway {
	g := &Gateway{
		host:       config.Host,
		auth:       config.Auth,
		version:    config.Version,
		userIDs:    make(map[*message.User]string),
		users:      make(map[string]*message.User),
		exts:       make(map[*message.User]protocol.Ext),
		apronConns: make(map[*message.User]*server.Conn),
		linkLimits: make(map[string]rateio.Limiter),
		throttled:  make(map[string]time.Time),
		addrConns:  make(map[string]int),
		log:        newLogState(),
	}
	if config.HostKey != nil {
		g.hostKey = config.HostKey.Marshal()
	}
	g.roomID = config.RoomID
	if g.roomID == "" {
		g.roomID = DefaultRoomID
	}
	if !protocol.ValidID(g.roomID) {
		panic("apron: Config.RoomID is not a valid room_id: " + g.roomID)
	}
	g.msgIDs.Clock = &g.clock
	g.roomLogID = g.clock.Next()
	g.firstLogID, g.topic = g.roomLogID, g.host.Topic()
	router := g.newRouter(g.host.Commands())
	g.server = server.New(g, server.Config{
		Messages:     g,
		Commands:     router,
		Profiles:     g,
		Rooms:        g,
		History:      g,
		Status:       g,
		OnConnect:    g.onConnect,
		OnDisconnect: g.onDisconnect,
		// Clients aren't tied to servers, and the gateway keeps no cookies.
		CheckOrigin:    server.AnyOrigin,
		OnlyRoom:       g.roomID,
		Browser:        server.BrowserLink(protocol.LinkPage),
		MaxConnections: maxConnections,
		ReadLimit:      maxFrame,
		Links:          config.Links,
	})
	g.server.Handle(commandlist.Method, router.ListHandler())
	g.mu.Lock()
	g.syncLocked()
	g.mu.Unlock()
	go g.watch()
	return g
}

// watch syncs with the room periodically, so that joins and leaves are seen
// while nobody is connected over Apron.
func (g *Gateway) watch() {
	for range time.Tick(watchInterval) {
		g.mu.Lock()
		g.syncLocked()
		g.mu.Unlock()
	}
}

// Handler serves the WebSocket at the root, and redirects browsers to the
// apron.chat link page.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/{$}", g.server)
	return mux
}

// session is the Data of a signed in connection.
type session struct {
	user   *message.User
	limit  rateio.Limiter
	atHost string // "@host" of a linked server's user, which ends its name.
}

func (g *Gateway) ServerInfo(context.Context, *server.Conn) protocol.ServerInfo {
	info := protocol.ServerInfo{
		Auth:  []string{"guest"},
		Agent: "ssh-chat/" + g.version,
		Title: "ssh-chat",
		Welcome: "Join as a guest, with the name you ask for. You chat with everyone " +
			"connected over SSH too; `/help` lists the commands.",
		Status: []protocol.Status{statusAway},
	}
	if !g.auth.AllowAnonymous() {
		// Tell those who can't sign in nothing about the server.
		info.Auth, info.Agent = []string{}, "ssh-chat"
		info.Welcome = "This server lets in only SSH users with an allowed key."
		return info
	}
	if motd := g.host.Motd(); motd != "" {
		info.Description = plain(motd)
	}
	return info
}

func (g *Gateway) Auth(ctx context.Context, c *server.Conn, p protocol.AuthParams, reply server.Reply[protocol.AuthResult]) error {
	if c.Data() != nil {
		return protocol.Denied("Already signed in")
	}
	if !g.auth.AllowAnonymous() {
		return protocol.Denied("This server lets in only SSH users with an allowed key")
	}
	client := "apron"
	if p.Agent != "" {
		client += " " + p.Agent
	}
	client = sanitize.Data(client, 64)
	ac := &apronConn{conn: c, name: sanitize.Name(p.Name), client: client}
	if err := g.auth.CheckBans(ac.RemoteAddr(), nil, client); err != nil {
		return protocol.Denied("You are banned from this server")
	}
	if err := g.checkSignIn(c.RemoteAddr()); err != nil {
		return err
	}
	user, err := g.admit(ctx, c, ac)
	if err != nil {
		return err
	}

	// Reply under g.mu, so that no user notification is sent between the
	// result and the connection being signed in.
	g.mu.Lock()
	you, others, err := g.signInLocked(user, true)
	if err == nil {
		err = reply.Send(protocol.AuthResult{You: you.CompleteWith(protocol.User{}, completeFields...)}, others...)
	}
	g.mu.Unlock()
	return err
}

// onConnect counts a network connection against its address's limit, and
// closes it if it doesn't sign in in time. It admits a Local one: the server
// opens one, already signed in, for each link (Config.Links) and for each of
// its users.
func (g *Gateway) onConnect(ctx context.Context, c *server.Conn) error {
	if !c.Local() {
		time.AfterFunc(signInTimeout, func() {
			if c.Data() == nil {
				c.CloseWithError(protocol.Denied("Took too long to sign in"))
			}
		})
		return g.checkConnection(c.RemoteAddr())
	}
	u := c.Identity()
	name := u.Name
	if name == "" {
		name = u.UserID
	}
	ac := &apronConn{conn: c, name: name, client: "apron local"}
	if _, ok := remote.Of(u.Ext); ok {
		ac.linked = u
	}
	user, err := g.admit(ctx, c, ac)
	if err != nil {
		return err // OnDisconnect undoes admit.
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	you, others, err := g.signInLocked(user, !ac.isLinkedUser())
	if err == nil {
		c.SetIdentity(you)
		c.Send(others...)
	}
	return err
}

// checkConnection counts a connection against its address's limit.
func (g *Gateway) checkConnection(addr net.Addr) error {
	key := newAddrKey(addr)
	if key == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.addrConns[key]++
	if g.addrConns[key] > maxAddrConnections {
		return protocol.RetryAfter("Too many connections from your address", 30*time.Second)
	}
	return nil
}

// checkSignIn counts a guest's sign-in against its address's limit.
func (g *Gateway) checkSignIn(addr net.Addr) error {
	key := newAddrKey(addr)
	if key == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Since(g.addrSignInsSince) > signInWindow {
		g.addrSignIns, g.addrSignInsSince = make(map[string]int), time.Now()
	}
	g.addrSignIns[key]++
	if g.addrSignIns[key] > maxSignIns {
		return protocol.RetryAfter("Too many sign-ins from your address", time.Until(g.addrSignInsSince.Add(signInWindow)))
	}
	return nil
}

// admit joins a connection's user to the room, as a guest if its name is
// taken, and delivers what the room sends it.
func (g *Gateway) admit(ctx context.Context, c *server.Conn, ac *apronConn) (*message.User, error) {
	atHost := ac.atHost()
	if ac.isLinkedUser() && g.countLinkUsers(atHost) >= maxLinkUsers {
		return nil, protocol.Denied(fmt.Sprintf("A linked server may have at most %d users in the room", maxLinkUsers))
	}
	if atHost != "" {
		// Each join is announced, so it counts against the link's rate limit.
		// A new user refused for it is tried again without its name, which
		// counts again, but in a window over the limit already, which that
		// doesn't extend.
		if err := g.checkLinkRate(atHost, 1); err != nil {
			return nil, err
		}
	}
	id := sshchat.NewIdentity(ac)
	user := message.NewUser(id)
	if ac.isLinkedUser() {
		// It is sent nothing: its link gets the room.
		user = message.NewVirtualUser(id)
		user.OnClose = func() { c.CloseWithError(errDisconnected) }
	}
	cfg := user.Config()
	cfg.Theme = nil // Text goes out unrendered.
	user.SetConfig(cfg)
	switch {
	case atHost != "":
		// Only the server gives names with '@', so nobody else can take a
		// linked server's user's name. The link itself is named "@host".
		var name string
		if r, _ := remote.Of(ac.linked.Ext); r.UserID != "" {
			name = cmp.Or(sanitize.Name(ac.linked.Name), sanitize.Name(r.UserID))
		}
		id.SetName(name + atHost)
	case id.ID() == "":
		id.SetName(g.guestName())
	}
	if ac.linked.UserID != "" {
		g.mu.Lock()
		g.userIDs[user], g.users[ac.linked.UserID] = ac.linked.UserID, user
		g.exts[user] = ac.linked.Ext
		g.mu.Unlock()
	}

	// Delivery starts before the join, which sends the history. If the join
	// fails, nothing is delivered and the connection stays open for another
	// auth. Once joined, closing the user closes the connection.
	joined := make(chan bool, 1)
	delivered := make(chan struct{})
	if user.IsVirtual() {
		close(delivered)
	} else {
		go func() {
			defer close(delivered)
			g.consume(c, user)
			if <-joined {
				c.CloseWithError(errDisconnected)
			}
		}()
		if motd := g.host.Motd(); motd != "" {
			c.Notify(protocol.Notice(g.roomID, plain(motd)))
		}
	}
	_, err := g.host.Join(user)
	if err != nil {
		id.SetName(g.guestName() + atHost)
		_, err = g.host.Join(user)
	}
	if err != nil {
		joined <- false
		user.Close()
		<-delivered
		return nil, protocol.Denied("Could not join the chat: " + err.Error())
	}
	joined <- true
	c.SetData(&session{user: user, limit: rateio.NewSimpleLimiter(3, time.Second*3), atHost: atHost})
	g.mu.Lock()
	g.apronConns[user] = c
	g.mu.Unlock()
	if err := g.settle(ctx, user); err != nil {
		return nil, err
	}
	return user, nil
}

// countLinkUsers returns how many users of the link to "@host" atHost are in
// the room.
func (g *Gateway) countLinkUsers(atHost string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for user, c := range g.apronConns {
		if s, _ := c.Data().(*session); user.IsVirtual() && s.atHost == atHost {
			n++
		}
	}
	return n
}

// guestName returns a new guest name.
func (g *Gateway) guestName() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.guests++
	return fmt.Sprintf("Guest%d", g.guests)
}

// signInLocked returns the user object of a member who signs in and, if
// others is set, user notifications of everyone else in the room.
func (g *Gateway) signInLocked(user *message.User, others bool) (protocol.User, []protocol.Frame, error) {
	g.syncLocked()
	you, ok := g.log.known[user]
	if !ok {
		return protocol.User{}, nil, errDisconnected
	}
	if !others {
		return you, nil, nil
	}
	var frames []protocol.Frame
	for _, other := range g.currentUsersLocked() {
		if other.UserID == you.UserID {
			continue
		}
		frame, err := protocol.Encode(protocol.UserUpdate{New: other})
		if err != nil {
			return protocol.User{}, nil, err
		}
		frames = append(frames, frame)
	}
	return you, frames, nil
}

func (g *Gateway) onDisconnect(c *server.Conn) {
	if key := newAddrKey(c.RemoteAddr()); key != "" {
		g.mu.Lock()
		g.addrConns[key]--
		if g.addrConns[key] == 0 {
			delete(g.addrConns, key)
		}
		g.mu.Unlock()
	}
	s, ok := c.Data().(*session)
	if !ok {
		return
	}
	g.mu.Lock()
	delete(g.apronConns, s.user)
	g.mu.Unlock()
	_ = g.host.Leave(s.user)
	s.user.Close()
}

func (g *Gateway) Message(ctx context.Context, c *server.Conn, p protocol.MessageParams, reply server.Reply[protocol.MessageResult]) error {
	if !p.ReplyTo.IsZero() {
		if _, ok := g.msgIDs.Key(p.ReplyTo.MessageID); !ok {
			return protocol.InvalidParams("reply_to names no recent message")
		}
	}
	s, _ := c.Data().(*session)
	var texts []string
	for text := range strings.SplitSeq(strings.ReplaceAll(p.Body.Text, "\r\n", "\n"), "\n") {
		if text = strings.TrimRight(text, " \t"); text != "" {
			texts = append(texts, text)
		}
	}
	if len(texts) == 0 {
		return protocol.InvalidParams("A new message needs text")
	}
	if err := checkMentions(p.Body); err != nil {
		return err
	}
	// Check every line before posting any, so that a message is posted whole
	// or refused.
	for _, text := range texts {
		if err := checkLine(text); err != nil {
			return err
		}
	}
	if err := g.checkRate(s, len(texts)); err != nil {
		return err
	}
	// SSH users see each line with mentions written as names. Its record
	// keeps the text as sent, with the mentions it shows.
	lines := make([]string, len(texts))
	bodies := make([]protocol.Body, len(texts))
	shown := make(map[string]bool)
	g.mu.Lock()
	from := protocol.User{Ext: g.exts[s.user]}
	for i, text := range texts {
		line, mentioned := g.sshTextLocked(protocol.Message{From: from, Body: protocol.Body{Text: text, Mentions: p.Body.Mentions}}, (*message.User).Name)
		lines[i], bodies[i] = line, protocol.Body{Text: text, Mentions: mentioned}
		for _, id := range mentioned {
			shown[id] = true
		}
	}
	// Mentions of users that the text doesn't show go with the first line.
	for _, id := range p.Body.Mentions {
		if !shown[id] && g.users[id] != nil {
			bodies[0].Mentions = append(bodies[0].Mentions, id)
			shown[id] = true
		}
	}
	g.mu.Unlock()
	var posted []message.PublicMsg
	var err error
	for i, line := range lines {
		m := message.NewPublicMsg(line, s.user)
		g.mu.Lock()
		if !p.ReplyTo.IsZero() && len(posted) == 0 {
			g.log.replyTo[newMsgKey(m)] = p.ReplyTo
		}
		g.log.bodies[newMsgKey(m)] = bodies[i]
		g.mu.Unlock()
		posted = append(posted, m)
		g.host.HandleMsg(m)
	}
	// Every Apron member gets the message before the poster gets the result.
	if len(posted) > 0 {
		g.flushOthers(ctx, s.user)
	}
	if flushErr := g.flush(ctx, s.user); err == nil {
		err = flushErr
	}
	// Forget what was kept for a message the room dropped, such as a muted
	// linked user's.
	g.mu.Lock()
	g.syncLocked()
	for _, m := range posted {
		if _, ok := g.msgIDs.Lookup(newMsgKey(m)); !ok {
			delete(g.log.bodies, newMsgKey(m))
			delete(g.log.replyTo, newMsgKey(m))
		}
	}
	g.mu.Unlock()
	if err != nil {
		return err
	}
	var result protocol.MessageResult
	if len(posted) > 0 {
		result.MessageID, _ = g.msgIDs.Lookup(newMsgKey(posted[0]))
	}
	return reply.Send(result)
}

// rename renames a member as /nick does, but returns its error, and keeps
// "@host" at the end of a linked server's user's name.
func (g *Gateway) rename(ctx context.Context, s *session, name string) error {
	if err := g.checkRate(s, 1); err != nil {
		return err
	}
	member, ok := g.host.MemberByID(s.user.ID())
	if !ok {
		return errDisconnected
	}
	old := member.ID()
	member.SetID(name + s.atHost)
	if err := g.host.Rename(old, member); err != nil {
		member.SetID(old)
		return protocol.InvalidParams(err.Error())
	}
	return g.settle(ctx, s.user)
}

// runCommand runs a command line as if the member typed it, and waits for
// its replies.
func (g *Gateway) runCommand(ctx context.Context, s *session, line string) error {
	if err := g.checkRate(s, 1); err != nil {
		return err
	}
	if err := g.startCommand(s, line); err != nil {
		return err
	}
	return g.settle(ctx, s.user)
}

// startCommand starts a command line as if the member typed it.
func (g *Gateway) startCommand(s *session, line string) error {
	cmd, ok := message.NewPublicMsg(line, s.user).ParseCommand()
	if !ok {
		return protocol.InvalidParams("A command starts with /")
	}
	g.host.HandleMsg(cmd)
	return nil
}

func (g *Gateway) Me(ctx context.Context, c *server.Conn, p protocol.MeParams, reply server.Reply[protocol.CurrentUser]) error {
	s, _ := c.Data().(*session)
	before := c.Identity()
	if p.Name.Set && sanitize.Name(p.Name.Value)+s.atHost != s.user.ID() {
		name := sanitize.Name(p.Name.Value)
		if name == "" {
			return protocol.InvalidParams("A name needs letters, digits, '.', '_', or '-'")
		}
		if err := g.rename(ctx, s, name); err != nil {
			return err
		}
	}
	if p.Status.Set {
		away, _, _ := s.user.GetAway()
		switch {
		case p.Status.Value == statusAway && !away:
			if err := g.runCommand(ctx, s, "/away away"); err != nil {
				return err
			}
		case p.Status.Value != statusAway && away:
			if err := g.runCommand(ctx, s, "/back"); err != nil {
				return err
			}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.syncLocked()
	you, ok := g.log.known[s.user]
	if !ok {
		return errDisconnected
	}
	return reply.Send(you.CompleteWith(before, completeFields...))
}

// checkLine refuses a line that is too long, or has control characters,
// which SSH users' terminals would act on.
func checkLine(line string) error {
	if len(line) > sshchat.MaxInputLength {
		return protocol.TooLarge(fmt.Sprintf("A line is at most %d bytes", sshchat.MaxInputLength))
	}
	if strings.ContainsFunc(line, unicode.IsControl) {
		return protocol.InvalidParams("A line can't have control characters")
	}
	return nil
}

// checkMentions refuses a body that mentions too many users, as each token
// of its text is looked for among them.
func checkMentions(body protocol.Body) error {
	if len(body.Mentions) > maxMentions {
		return protocol.Denied(fmt.Sprintf("A message mentions at most %d users", maxMentions))
	}
	return nil
}

// checkRate counts lines against the member's rate limit, and a linked
// server's user's against its link's too.
func (g *Gateway) checkRate(s *session, lines int) error {
	if s.limit.Count(lines) != nil {
		return protocol.RetryAfter("Rate limiting is in effect", 3*time.Second)
	}
	if s.atHost == "" {
		return nil
	}
	return g.checkLinkRate(s.atHost, lines)
}

// checkLinkRate counts lines, or joins, against the rate limit of the link to
// "@host" atHost.
func (g *Gateway) checkLinkRate(atHost string, n int) error {
	g.mu.Lock()
	limit := g.linkLimits[atHost]
	if limit == nil {
		// A link carries many people: five members' worth.
		limit = rateio.NewSimpleLimiter(15, time.Second*3)
		g.linkLimits[atHost] = limit
	}
	err := limit.Count(n)
	tell := err != nil && time.Since(g.throttled[atHost]) >= throttleNoticeInterval
	if tell {
		g.throttled[atHost] = time.Now()
	}
	g.mu.Unlock()
	if err == nil {
		return nil
	}
	host := strings.TrimPrefix(atHost, "@")
	if tell {
		g.host.Send(message.NewAnnounceMsg(fmt.Sprintf("Messages from %s are being throttled: it is sending too many.", host)))
	}
	return protocol.RetryAfter("Rate limiting is in effect for "+host, 3*time.Second)
}

// commandText returns a command line from a member with mentions written as
// IDs, which commands take. A name can have an op's symbol in front.
func (g *Gateway) commandText(s *session, body protocol.Body) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	text, _ := g.sshTextLocked(protocol.Message{From: protocol.User{Ext: g.exts[s.user]}, Body: body}, (*message.User).ID)
	return text
}

// sshTextLocked returns a message's text with mentions written as name
// writes each user, and the user_ids it mentions.
func (g *Gateway) sshTextLocked(m protocol.Message, name func(*message.User) string) (string, []string) {
	var mentioned []string
	text := writeMentions(m.Body.Text, func(token string) (string, bool) {
		id, ok := remote.Mentioned(m, token)
		if !ok {
			return "", false
		}
		if !slices.Contains(mentioned, id) {
			mentioned = append(mentioned, id)
		}
		if user := g.users[id]; user != nil {
			return name(user), true
		}
		return "", false
	})
	return text, mentioned
}

// reMention matches a mention: @, not after a letter or digit, and a whole
// ID, so that @u1 does not match the start of @u10, and foo@u1 is not a
// mention.
var reMention = regexp.MustCompile(`(?:^|[^A-Za-z0-9])@([A-Za-z0-9_](?:[A-Za-z0-9_.+@:-]*[A-Za-z0-9_])?)`)

// writeMentions replaces each mention in text with the name that name
// returns for its ID.
func writeMentions(text string, name func(id string) (string, bool)) string {
	var b strings.Builder
	last := 0
	for _, match := range reMention.FindAllStringSubmatchIndex(text, -1) {
		at, end := match[2]-1, match[3]
		if n, ok := name(text[at+1 : end]); ok {
			b.WriteString(text[last:at])
			b.WriteString(n)
			last = end
		}
	}
	b.WriteString(text[last:])
	return b.String()
}

// barrier marks a place in a member's queue.
type barrier struct {
	message.Msg
	to   *message.User
	done chan struct{}
}

func (b *barrier) To() *message.User { return b.to }

// settle waits for what the room is still sending a member, such as replies
// to a command. The room sends each from its own goroutine, so they are not
// ordered. Once a barrier sent the same way arrives, the others most likely
// have too, and settle waits settleGrace for any stragglers.
func (g *Gateway) settle(ctx context.Context, user *message.User) error {
	if user.IsVirtual() {
		return nil
	}
	b := &barrier{to: user, done: make(chan struct{})}
	g.host.Send(b)
	select {
	case <-b.done:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
	}
	select {
	case <-time.After(settleGrace):
	case <-ctx.Done():
		return ctx.Err()
	}
	return g.flush(ctx, user)
}

// flush waits until what the room has sent a member so far is delivered.
func (g *Gateway) flush(ctx context.Context, user *message.User) error {
	if user.IsVirtual() {
		return nil
	}
	b := &barrier{done: make(chan struct{})}
	if err := user.Send(b); err != nil {
		return errDisconnected
	}
	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// flushOthers flushes every Apron member but one, so that none can find a
// message in the history before it arrives.
func (g *Gateway) flushOthers(ctx context.Context, except *message.User) {
	type waiting struct {
		b    *barrier
		conn *server.Conn
	}
	g.mu.Lock()
	others := make(map[*message.User]*server.Conn, len(g.apronConns))
	for user, conn := range g.apronConns {
		if user != except && !user.IsVirtual() {
			others[user] = conn
		}
	}
	g.mu.Unlock()
	var queued []waiting
	for user, conn := range others {
		b := &barrier{done: make(chan struct{})}
		if user.Send(b) == nil {
			queued = append(queued, waiting{b, conn})
		}
	}
	for _, w := range queued {
		select {
		case <-w.b.done:
		case <-w.conn.Done():
		case <-ctx.Done():
			return
		}
	}
}

// consume delivers what the room sends a member until it is closed. It
// queues each message right away so the room never waits on deliver, as
// deliver takes g.mu and the holder of g.mu may be waiting on the room. A
// member half way to maxQueued behind is told, once until deliver takes the
// queue, and one too far behind is closed at once, even while deliver waits.
func (g *Gateway) consume(c *server.Conn, user *message.User) {
	var mu sync.Mutex
	var queue []message.Message
	var warned bool
	ready := make(chan struct{}, 1)
	closed := make(chan struct{})
	go func() {
		user.ConsumeFunc(func(m message.Message) {
			mu.Lock()
			if len(queue) >= maxQueued {
				mu.Unlock()
				user.Close()
				c.CloseWithError(errFellBehind)
				return
			}
			queue = append(queue, m)
			warn := !warned && len(queue) > maxQueued/2
			warned = warned || warn
			mu.Unlock()
			if warn {
				c.Notify(protocol.Notice(g.roomID, "You are falling behind the chat: messages may arrive late."))
			}
			select {
			case ready <- struct{}{}:
			default:
			}
		})
		close(closed)
	}()
	var last protocol.LogID
	for {
		select {
		case <-ready:
		case <-closed:
			return
		}
		mu.Lock()
		next := queue
		queue, warned = nil, false
		mu.Unlock()
		for _, m := range next {
			select {
			case <-closed:
				return
			default:
			}
			g.deliver(c, user, &last, m)
		}
	}
}

// deliver sends a message from the room to a member's connection. last is
// the log_id of the latest record the connection has. It sends under g.mu,
// so that records and user notifications stay in order.
func (g *Gateway) deliver(c *server.Conn, user *message.User, last *protocol.LogID, m message.Message) {
	if b, ok := m.(*barrier); ok {
		close(b.done)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch m := m.(type) {
	case *message.SystemMsg:
		c.Notify(protocol.Notice(g.roomID, plain(m.Body())))
	case *message.PrivateMsg:
		from, to := g.userIDLocked(m.From()), g.userIDLocked(m.To())
		c.Notify(protocol.Message{
			RoomID: g.roomID, From: protocol.User{UserID: from, Name: apronName(m.From().Name(), g.exts[m.From()])}, Body: protocol.Body{Text: m.Body()},
			Ext: protocol.Ext{}.With("ssh-chat", map[string]any{"private": true, "to": to}),
		})
	case message.PublicMsg, *message.EmoteMsg, *message.AnnounceMsg:
		if id, ok := g.msgIDs.Lookup(newMsgKey(m)); !ok || !g.log.present[id] {
			g.syncLocked()
		}
		// A muted member's own message is not in the history.
		id := g.msgIDs.ID(newMsgKey(m), m.Timestamp())
		if id <= *last {
			return // Delivered already.
		}
		// Two messages posted at once can arrive out of history order, so
		// send any earlier ones first.
		for _, e := range g.log.entries {
			if eid, ok := g.msgIDs.Lookup(newMsgKey(e)); ok && eid > *last && eid < id && isDue(user, e) {
				g.notifyRecordLocked(c, e, eid)
			}
		}
		g.notifyRecordLocked(c, m, id)
		*last = id
	}
}

// notifyRecordLocked sends a connection the record of a message.
func (g *Gateway) notifyRecordLocked(c *server.Conn, m message.Message, id protocol.LogID) {
	record, ok := g.recordLocked(m, id)
	switch {
	case !ok:
	case record.Membership != nil:
		c.Notify(protocol.RoomUpdate{Memberships: []protocol.Membership{*record.Membership}})
	default:
		c.Notify(*record.Message)
	}
}

// isDue returns whether the room sends a message to a member, as
// Room.HandleMsg decides.
func isDue(user *message.User, m message.Message) bool {
	if f, ok := m.(message.MessageFrom); ok && user.Ignored.In(f.From().ID()) {
		return false
	}
	if _, ok := m.(*message.AnnounceMsg); ok && user.Config().Quiet {
		return false
	}
	return true
}

// plain turns ssh-chat's terminal line breaks into newlines.
func plain(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, message.Newline, "\n"))
}
