// Package apron serves ssh-chat's room over the Apron chat protocol
// (https://github.com/shazow/apron), so that Apron apps can join the same
// chat as SSH users.
//
// ssh-chat stays the authority: an Apron connection becomes one more
// member of the Host's room, with an Identity like an SSH connection's, and
// what it posts goes through the room's HandleMsg, so commands, mutes,
// ignores, bans, ops, and rate limits apply to it as to anyone. The protocol
// itself is the apron module of github.com/apron-chat/apron-server-go: its
// vocabulary is package apron, and the engine this serves on is package
// server.
//
// What maps where:
//
//   - The room is the server's one room, Config.Room, and its log is the room's
//     history buffer: history pages it, and it ends where the buffer does,
//     with a membership record of everyone in the room once the buffer
//     has dropped the joins.
//   - A member is a user, with a user_id that stays the same across renames
//     for as long as the member is around, and for good for an SSH user
//     with a public key, whose user_id is the key's; the name is the
//     member's name, ops have role "op", and away members have status
//     "away".
//   - Public messages and emotes are logged messages, with message_ids
//     derived from their times as the gateway first sees them.
//   - Joins and leaves are memberships; other announcements are logged
//     ~room notices; system messages to one user, such as command replies,
//     are ~private notices.
//   - A private message is a transient message from its sender, marked in
//     ext.
//   - Commands arrive as command requests, and run as if typed over SSH;
//     ext:command_list lists those that ssh-chat's /help does;
//     me sets the name with /nick and status away with /away, and an op's
//     room_leave of another user is /kick.
//
// Sign-in is as a guest, only while ssh-chat lets in anonymous users: an
// allowlist, a passphrase, or --require-pubkey keeps Apron clients out.
//
// A bot (package apron/bot) runs on the gateway's Server: a Local
// connection is a member from the start, named as it asks, or as a guest
// when the name is taken, with a user_id of the gateway's own, which the
// server tells it of (Bot.Identity); its Data is the gateway's.
//
//	local := gateway.Server().Dialer(server.LocalOptions{User: apron.User{UserID: "echo", Name: "echo"}})
//	echo, err := bot.Start(local, bot.Options{
//		OnMessage: func(ctx context.Context, b *bot.Bot, m apron.Message) { ... },
//	})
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

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/shazow/rateio"
	"golang.org/x/crypto/ssh"

	sshchat "github.com/shazow/ssh-chat"
	"github.com/shazow/ssh-chat/chat/message"
	"github.com/shazow/ssh-chat/internal/sanitize"
)

// DefaultRoom is the room_id of ssh-chat's room, unless Config.Room names
// another.
const DefaultRoom = "ssh-chat"

// maxInputLength is ssh-chat's limit on one line of input.
const maxInputLength = 1024

// statusAway is the status of a member who is /away.
const statusAway apron.Status = "away"

// Config is what a Gateway serves.
type Config struct {
	Host *sshchat.Host
	Auth *sshchat.Auth
	// History is the room's history buffer, such as Host.HistoryBuffer():
	// the log that Apron clients page with history.
	History *message.History
	// Version is ssh-chat's, for the server frame.
	Version string
	// Room is the room_id of ssh-chat's room: DefaultRoom when empty, and
	// else a valid ID (apron.ValidID).
	Room string
	// Links, if set, shares the room with the Apron servers it names, as
	// trusted federation's owner (server.Config.Links): a server that signs
	// in with a token it accepts mirrors the room, and its users chat in
	// it as remote users.
	Links func(ctx context.Context, token string) (mirror string, ok bool)
	// HostKey is the server's SSH host key. An SSH user's user_id is a
	// hash of it and the user's key, so the same key has another user_id
	// on each server.
	HostKey ssh.PublicKey
	// watchInterval, a test's, replaces the default watchInterval.
	watchInterval time.Duration
}

// Gateway is an Apron server for an ssh-chat Host.
type Gateway struct {
	host    *sshchat.Host
	auth    *sshchat.Auth
	history *message.History
	version string
	// hostKey is Config.HostKey, as keyID hashes it.
	hostKey []byte
	server  *server.Server
	clock   server.Clock
	ids     server.MessageIDs[msgKey]
	// room is the room_id of ssh-chat's room, the server's only room
	// (server.Config.OnlyRoom), which refuses a request that names another.
	room string
	// roomCreated is the log_id of the room's creation, where its history
	// starts, and roomLogID that of its latest record, with topic, the
	// room's description in it: a new one when the topic changes.
	roomCreated apron.LogID
	topic       string
	// links are the addresses of the linked servers whose links are in
	// the room, sorted, which its record carries (ext:remote).
	links []string
	// roomLogID is the log_id of the room's record, issued when the gateway
	// started, before any message's.
	roomLogID apron.LogID
	// limiter makes each member's input limiter, as for SSH users.
	limiter func() rateio.Limiter
	// linkLimiter makes the input limiter a linked server's users share,
	// with its link, so that one link can't flood the room under many
	// names; linkLimits are theirs, and throttled when the room was last
	// told one was throttled, by "@" and the server's host (session.at).
	linkLimiter func() rateio.Limiter
	linkLimits  map[string]rateio.Limiter
	throttled   map[string]time.Time
	// stop ends watch.
	stop     chan struct{}
	stopOnce sync.Once
	// afterAuth, a test's, runs once a sign-in's result is queued, before
	// Auth returns.
	afterAuth func(*server.Conn)
	// beforeDeliver, a test's, runs as a message from the room is about to
	// be delivered to a connection, before deliver takes g.mu.
	beforeDeliver func(*server.Conn, message.Message)

	mu sync.Mutex
	// userIDs are the user_ids the gateway gave users, and users those
	// users by user_id.
	userIDs map[*message.User]string
	users   map[string]*message.User
	// exts are the ext of the users of linked servers (Config.Links), with
	// ext.remote, which their user objects carry.
	exts map[*message.User]apron.Ext
	// members are the users of the Apron connections that have joined the
	// room, with their connections.
	members map[*message.User]*server.Conn
	guests  int
	log     logState
}

// New returns a Gateway that joins Apron clients to the host's room.
func New(config Config) *Gateway {
	g := &Gateway{
		host:    config.Host,
		auth:    config.Auth,
		history: config.History,
		version: config.Version,
		hostKey: marshal(config.HostKey),
		userIDs: make(map[*message.User]string),
		users:   make(map[string]*message.User),
		exts:    make(map[*message.User]apron.Ext),
		members: make(map[*message.User]*server.Conn),
		limiter: func() rateio.Limiter { return rateio.NewSimpleLimiter(3, 3*time.Second) },
		// Five members' worth: a link carries many people, and the SSH
		// users read them all.
		linkLimiter: func() rateio.Limiter { return rateio.NewSimpleLimiter(15, 3*time.Second) },
		linkLimits:  make(map[string]rateio.Limiter),
		throttled:   make(map[string]time.Time),
	}
	if g.history == nil {
		g.history = message.NewHistory(0)
	}
	g.room = config.Room
	if g.room == "" {
		g.room = DefaultRoom
	}
	if !apron.ValidID(g.room) {
		panic("apron: Config.Room is not a valid room_id: " + g.room)
	}
	g.ids.Clock = &g.clock
	g.roomLogID = g.clock.Next()
	g.roomCreated, g.topic = g.roomLogID, g.host.Topic()
	g.log.init()
	router := g.newRouter(g.host.Commands())
	g.server = server.New(g, server.Config{
		Messages:     g,
		Commands:     router,
		Profiles:     g,
		Rooms:        g,
		History:      g,
		Status:       g,
		OnConnect:    g.connected,
		OnDisconnect: g.disconnected,
		// Any web app may connect, as apps outside a browser do: sign-in
		// is as a guest, with nothing of a visitor's for a page to use.
		CheckOrigin: server.AnyOrigin,
		OnlyRoom:    g.room,
		// A browser that opens the address goes to Apron's link page,
		// which offers apps to open the chat in.
		Browser: server.BrowserLink(apron.LinkPage),
		Links:   config.Links,
	})
	g.server.Handle(commandlist.Method, router.ListHandler())
	g.stop = make(chan struct{})
	g.mu.Lock()
	g.syncLocked()
	g.mu.Unlock()
	go g.watch(cmp.Or(config.watchInterval, watchInterval))
	return g
}

// watchInterval is how often the gateway looks at the room while no Apron
// client gives it a reason to.
const watchInterval = time.Second

// watch keeps up with the room while nobody is connected over Apron, so that
// a join or leave is recognized while its member is still known.
func (g *Gateway) watch(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-ticker.C:
			g.mu.Lock()
			g.syncLocked()
			g.mu.Unlock()
		}
	}
}

// Server is the gateway's protocol server, made with its configuration
// (server.New), for Local connections, such as bots' (see the package
// documentation), and methods of a program's own (server.Server.Handle).
func (g *Gateway) Server() *server.Server { return g.server }

// Handler serves the WebSocket at the root. A browser that opens it goes
// to Apron's link page with its address, where it chooses an app to open
// the chat in; other paths are not found.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/{$}", g.server)
	return mux
}

// Shutdown closes every Apron connection.
func (g *Gateway) Shutdown(ctx context.Context) error {
	g.stopOnce.Do(func() { close(g.stop) })
	return g.server.Shutdown(ctx)
}

// session is an Apron connection's member of the room, the connection's
// Data once it has signed in.
type session struct {
	user  *message.User
	limit rateio.Limiter
	// at is "@" and the host of a linked server's user (Config.Links),
	// which ends the user's name.
	at string
}

// Errors the gateway answers with in more than one place.
var (
	errDisconnected = apron.Denied("Disconnected from the chat")
)

func (g *Gateway) ServerInfo(context.Context, *server.Conn) apron.ServerInfo {
	info := apron.ServerInfo{
		Auth:  []string{"guest"},
		Agent: "ssh-chat/" + g.version,
		Title: "ssh-chat",
		Welcome: "Join as a guest, with the name you ask for. You chat with everyone " +
			"connected over SSH too; `/help` lists the commands.",
		Status: []apron.Status{statusAway},
	}
	if motd := g.host.Motd(); motd != "" {
		info.Description = plain(motd)
	}
	return info
}

func (g *Gateway) Auth(ctx context.Context, c *server.Conn, p apron.AuthParams, reply server.Reply[apron.AuthResult]) error {
	if c.Data() != nil {
		return apron.Denied("Already signed in")
	}
	if !g.auth.AllowAnonymous() {
		return apron.Denied("This server lets in only SSH users with an allowed key")
	}
	client := "apron"
	if p.Agent != "" {
		client += " " + p.Agent
	}
	conn := &connection{conn: c, name: p.Name, client: client}
	if err := g.auth.CheckBans(conn.RemoteAddr(), nil, client); err != nil {
		return apron.Denied("You are banned from this server")
	}
	user, err := g.admit(ctx, c, conn)
	if err != nil {
		return err
	}

	// The reply is sent under g.mu, which signs the connection in as the
	// result is queued, so that every user notification sent after it
	// reaches the connection too.
	g.mu.Lock()
	you, others, err := g.signInLocked(user, true)
	if err == nil {
		err = reply.Send(apron.AuthResult{You: you.CompleteWith(apron.User{}, published...)}, others...)
	}
	g.mu.Unlock()
	if g.afterAuth != nil {
		g.afterAuth(c)
	}
	return err
}

// connected admits a Local connection (server.Server.Local), such as a bot's
// (apron/bot), which opens signed in as the user it asks to be: its member
// joins the room as an Apron client's does when it signs in, named as the
// user is, or as a guest when the name is taken, and the connection
// becomes the member's user, with the gateway's user_id, which the server
// tells it of. The program that opens it is the server's own, so an allowlist or
// a ban does not keep it out. A network connection signs in with auth
// instead.
func (g *Gateway) connected(ctx context.Context, c *server.Conn) error {
	if !c.Local() {
		return nil
	}
	u := c.Identity()
	name := u.Name
	if name == "" {
		name = u.UserID
	}
	conn := &connection{conn: c, name: name, client: "apron local"}
	if _, ok := remote.Of(u.Ext); ok {
		// A linked server's user, or its link (Config.Links), keeps the
		// user_id and ext.remote it asked for.
		conn.remote = u
	}
	user, err := g.admit(ctx, c, conn)
	if err != nil {
		return err // OnDisconnect undoes what admit did.
	}
	// What a sign-in would send: frames sent while the server opens the
	// connection go after its server frame, and the user, which the server
	// tells it of.
	g.mu.Lock()
	defer g.mu.Unlock()
	you, others, err := g.signInLocked(user, !conn.remoteUser())
	if err == nil {
		c.SetIdentity(you)
		c.Send(others...)
	}
	return err
}

// admit joins a connection's member to the room, as a guest when the name
// it asks for is taken, and starts delivering to the connection what the
// room sends the member.
func (g *Gateway) admit(ctx context.Context, c *server.Conn, conn *connection) (*message.User, error) {
	id := sshchat.NewIdentity(conn)
	user := message.NewUser(id)
	if conn.remoteUser() {
		// Sent nothing of its own: its link is sent the room.
		user = message.NewVirtualUser(id, func() { c.CloseWithError(errDisconnected) })
	}
	cfg := user.Config()
	cfg.Theme = nil // Text goes out unrendered.
	user.SetConfig(cfg)
	g.mu.Lock()
	g.guests++
	guest := fmt.Sprintf("Guest%d", g.guests)
	g.mu.Unlock()
	at := conn.at()
	guest += at
	switch {
	case at != "":
		// Only the server gives a name with '@' (sanitize.Name), so
		// nobody else can take a linked server's user's.
		// A link is named by its server alone.
		var name string
		if local, _ := remote.Of(conn.remote.Ext); local.UserID != "" {
			name = cmp.Or(sanitize.Name(conn.remote.Name), sanitize.Name(local.UserID))
		}
		id.SetName(name + at)
	case id.ID() == "":
		id.SetName(guest)
	}
	if conn.remote.UserID != "" {
		g.mu.Lock()
		g.userIDs[user], g.users[conn.remote.UserID] = conn.remote.UserID, user
		g.exts[user] = conn.remote.Ext
		g.mu.Unlock()
	}

	// Delivery starts before the join, which sends the room's history; what
	// it sends now goes out after the auth result (§3.2.2), or, when the
	// sign-in fails, not at all. Once the member has joined, its end, as by
	// /kick or /exit, ends the connection; a member that never joined
	// leaves the connection as it was, for another auth.
	joined := make(chan bool, 1)
	delivered := make(chan struct{})
	if user.Virtual() {
		close(delivered)
	} else {
		go func() {
			defer close(delivered)
			var last apron.LogID
			user.ConsumeFunc(func(m message.Message) { g.deliver(c, user, &last, m) })
			if <-joined {
				c.CloseWithError(errDisconnected)
			}
		}()
		if motd := g.host.Motd(); motd != "" {
			c.Notify(apron.Notice(g.room, plain(motd)))
		}
	}
	_, err := g.host.Join(user)
	if err != nil {
		id.SetName(guest)
		_, err = g.host.Join(user)
	}
	if err != nil {
		joined <- false
		user.Close()
		// Nothing more is delivered once Auth returns.
		<-delivered
		return nil, apron.Denied("Could not join the chat: " + err.Error())
	}
	joined <- true
	c.SetData(&session{user: user, limit: g.limiter(), at: at})
	g.mu.Lock()
	g.members[user] = c
	g.mu.Unlock()
	if err := g.settle(ctx, user); err != nil {
		return nil, err
	}
	return user, nil
}

// signInLocked returns what a sign-in tells the member: its user object,
// and, with others, the others in the room, with their statuses (§4.5.4).
func (g *Gateway) signInLocked(user *message.User, others bool) (apron.User, []apron.Frame, error) {
	g.syncLocked()
	you, ok := g.log.known[user]
	if !ok {
		return apron.User{}, nil, errDisconnected
	}
	if !others {
		return you, nil, nil
	}
	var frames []apron.Frame
	for _, other := range g.membersLocked() {
		if other.UserID == you.UserID {
			continue
		}
		frame, err := apron.Encode(apron.UserUpdate{New: other})
		if err != nil {
			return apron.User{}, nil, err
		}
		frames = append(frames, frame)
	}
	return you, frames, nil
}

func (g *Gateway) disconnected(c *server.Conn) {
	s, ok := c.Data().(*session)
	if !ok {
		return
	}
	g.mu.Lock()
	delete(g.members, s.user)
	g.mu.Unlock()
	_ = g.host.Leave(s.user)
	s.user.Close()
}

func (g *Gateway) Message(ctx context.Context, c *server.Conn, p apron.MessageParams, reply server.Reply[apron.MessageResult]) error {
	if !p.ReplyTo.IsZero() {
		if _, ok := g.ids.Key(p.ReplyTo.MessageID); !ok {
			return apron.InvalidParams("reply_to names no recent message")
		}
	}
	s, _ := c.Data().(*session)
	// Every new message's result has its message_id, so one ssh-chat
	// would post nothing of, as with no text or only blank lines, is
	// refused (§3.5.1). Each line is posted as SSH users read it, and its
	// record keeps its text as written, with the mentions it refers to.
	var lines []string
	var bodies []apron.Body
	g.mu.Lock()
	from, rest := apron.User{Ext: g.exts[s.user]}, slices.Clone(p.Body.Mentions)
	for text := range strings.SplitSeq(strings.ReplaceAll(p.Body.Text, "\r\n", "\n"), "\n") {
		if text = strings.TrimRight(text, " \t"); text != "" {
			line, mentioned := g.forSSHLocked(apron.Message{From: from, Body: apron.Body{Text: text, Mentions: p.Body.Mentions}})
			lines, bodies = append(lines, line), append(bodies, apron.Body{Text: text, Mentions: mentioned})
			rest = slices.DeleteFunc(rest, func(id string) bool { return slices.Contains(mentioned, id) })
		}
	}
	g.mu.Unlock()
	if len(lines) == 0 {
		return apron.InvalidParams("A new message needs text")
	}
	// Those the text does not show are the first line's.
	bodies[0].Mentions = append(bodies[0].Mentions, rest...)
	// Every line is checked before any is posted, so that a message is
	// posted whole or refused; it counts once against the member's rate,
	// as the one request it is, whatever lines it has.
	for _, line := range lines {
		if err := checkLength(line); err != nil {
			return err
		}
	}
	if err := g.checkRate(s); err != nil {
		return err
	}
	var posted []message.PublicMsg
	var err error
	for i, line := range lines {
		m := message.NewPublicMsg(line, s.user)
		g.mu.Lock()
		if !p.ReplyTo.IsZero() && len(posted) == 0 {
			g.log.replyTo[keyOf(m)] = p.ReplyTo
		}
		g.log.bodies[keyOf(m)] = bodies[i]
		g.mu.Unlock()
		posted = append(posted, m)
		g.host.HandleMsg(m)
	}
	// The member's own copy is sent before the result (§1), and so is
	// every other Apron member's, so that what the poster does once it has
	// the result, such as tell another member, comes after the message.
	if len(posted) > 0 {
		g.flushOthers(ctx, s.user)
	}
	if flushErr := g.flush(ctx, s.user); err == nil {
		err = flushErr
	}
	// A message the room dropped, such as a muted remote user's, which it
	// sends nobody, has no record: what was kept for one goes.
	g.mu.Lock()
	g.syncLocked()
	for _, m := range posted {
		if _, ok := g.ids.Lookup(keyOf(m)); !ok {
			delete(g.log.bodies, keyOf(m))
			delete(g.log.replyTo, keyOf(m))
		}
	}
	g.mu.Unlock()
	if err != nil {
		return err
	}
	var result apron.MessageResult
	if len(posted) > 0 {
		result.MessageID, _ = g.ids.Lookup(keyOf(posted[0]))
	}
	return reply.Send(result)
}

// rename renames a member, as /nick does, but for a linked server's user,
// whose name keeps its "@" and host, which /nick drops.
func (g *Gateway) rename(ctx context.Context, s *session, name string) error {
	if s.at == "" {
		return g.run(ctx, s, "/nick "+name)
	}
	member, ok := g.host.MemberByID(s.user.ID())
	if !ok {
		return errDisconnected
	}
	old := member.ID()
	member.SetID(name + s.at)
	if err := g.host.Rename(old, member); err != nil {
		member.SetID(old)
		return apron.InvalidParams(err.Error())
	}
	return g.settle(ctx, s.user)
}

// run runs a command line as the member typed it, and waits for what it
// sends the member.
func (g *Gateway) run(ctx context.Context, s *session, line string) error {
	if err := g.start(s, line); err != nil {
		return err
	}
	// Replies to the command are sent before the result (§1, §4.1).
	return g.settle(ctx, s.user)
}

// start runs a command line as the member typed it.
func (g *Gateway) start(s *session, line string) error {
	cmd, ok := message.NewPublicMsg(line, s.user).ParseCommand()
	if !ok {
		return apron.InvalidParams("A command starts with /")
	}
	g.host.HandleMsg(cmd)
	return nil
}

func (g *Gateway) Me(ctx context.Context, c *server.Conn, p apron.MeParams, reply server.Reply[apron.CurrentUser]) error {
	s, _ := c.Data().(*session)
	before := c.Identity()
	if p.Name.Set && sanitize.Name(p.Name.Value)+s.at != s.user.Name() {
		// ssh-chat's names are one short word; the server may normalize
		// what a client asks for (§1.1).
		name := sanitize.Name(p.Name.Value)
		if name == "" {
			return apron.InvalidParams("A name needs letters, digits, '.', '_', or '-'")
		}
		if err := g.rename(ctx, s, name); err != nil {
			return err
		}
	}
	if p.Status.Set {
		away, _, _ := s.user.GetAway()
		switch {
		case p.Status.Value == statusAway && !away:
			if err := g.run(ctx, s, "/away away"); err != nil {
				return err
			}
		case p.Status.Value != statusAway && away:
			if err := g.run(ctx, s, "/back"); err != nil {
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
	// The complete object, with what the request cleared (§3.3.2).
	return reply.Send(you.CompleteWith(before, published...))
}

// check applies ssh-chat's limits on input.
func (g *Gateway) check(s *session, line string) error {
	if err := checkLength(line); err != nil {
		return err
	}
	return g.checkRate(s)
}

// checkLength refuses a line longer than ssh-chat takes.
func checkLength(line string) error {
	if len(line) > maxInputLength {
		return apron.TooLarge(fmt.Sprintf("A line is at most %d bytes", maxInputLength))
	}
	return nil
}

// checkRate counts one line against the member's rate, and a linked
// server's user's against its link's too, and refuses it past either
// limit. The room is told when a link is throttled, once a while.
func (g *Gateway) checkRate(s *session) error {
	if s.limit.Count(1) != nil {
		return apron.RetryAfter("Rate limiting is in effect", 3*time.Second)
	}
	if s.at == "" {
		return nil
	}
	g.mu.Lock()
	limit := g.linkLimits[s.at]
	if limit == nil {
		limit = g.linkLimiter()
		g.linkLimits[s.at] = limit
	}
	err := limit.Count(1)
	tell := err != nil && time.Since(g.throttled[s.at]) >= throttleNotice
	if tell {
		g.throttled[s.at] = time.Now()
	}
	g.mu.Unlock()
	if err == nil {
		return nil
	}
	server := strings.TrimPrefix(s.at, "@")
	if tell {
		g.host.Send(message.NewAnnounceMsg(fmt.Sprintf("Messages from %s are being throttled: it is sending too many.", server)))
	}
	return apron.RetryAfter("Rate limiting is in effect for "+server, 3*time.Second)
}

// throttleNotice is how often, at most, the room is told that a link is
// throttled.
const throttleNotice = time.Minute

// withNames returns the text of a body from a session's member as SSH
// users read it (forSSHLocked), such as a command line's.
func (g *Gateway) withNames(s *session, body apron.Body) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	text, _ := g.forSSHLocked(apron.Message{From: apron.User{Ext: g.exts[s.user]}, Body: body})
	return text
}

// forSSHLocked returns a message's text as SSH users read it, with each
// mention written as the member's name, and the users in body.mentions
// that it refers to, read as ext:remote has a remote author's text read
// (remote.Mentioned).
func (g *Gateway) forSSHLocked(m apron.Message) (string, []string) {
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
			return user.Name(), true
		}
		return "", false
	})
	return text, mentioned
}

// mentionRE matches a mention (Appendix A.3): @, not after a letter or a
// digit, and the ID, the longest run of an ID's characters that starts and
// ends with a letter, a digit, or _, so @u1 is not the start of @u10, nor
// of @u1@u1, and foo@u1 has none.
var mentionRE = regexp.MustCompile(`(?:^|[^A-Za-z0-9])@([A-Za-z0-9_](?:[A-Za-z0-9_.+@:-]*[A-Za-z0-9_])?)`)

// writeMentions writes each mention in text, @ and its ID, as the name that
// name gives the ID, and leaves the others as they are.
func writeMentions(text string, name func(id string) (string, bool)) string {
	var b strings.Builder
	last := 0
	for _, match := range mentionRE.FindAllStringSubmatchIndex(text, -1) {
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

// barrier is a message that marks a place in a member's queue.
type barrier struct {
	message.Msg
	to   *message.User
	done chan struct{}
}

// To makes a barrier a message to one member, which the room passes on.
func (b *barrier) To() *message.User { return b.to }

// settle waits for what the room is still sending a member, as well as it
// can. Replies to commands and announcements go through the room's queue,
// which hands each to a goroutine of its own, so they are not ordered: once
// a barrier sent the same way arrives, everything queued before it has a
// goroutine, which has most likely run after a moment's grace.
func (g *Gateway) settle(ctx context.Context, user *message.User) error {
	if user.Virtual() {
		return nil // Sent nothing.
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

// settleGrace is how long settle gives the room's goroutines to deliver.
const settleGrace = 10 * time.Millisecond

// flush waits until a member's queue has been delivered up to now: the
// room hands a message to every member before HandleMsg returns, so what a
// request caused comes before its result.
func (g *Gateway) flush(ctx context.Context, user *message.User) error {
	if user.Virtual() {
		return nil // Sent nothing.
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

// flushOthers waits until the queue of every Apron member but one has been
// delivered up to now, as flush does a member's own. The room hands a
// message to every member before HandleMsg returns, but only to their
// queues, which goroutines of the gateway's deliver to the connections
// later: until then, a member that has seen the poster's result may ask
// for the room's history, and find the message there before it arrives
// live (§1, §3.5.3). A member that goes away is not waited for.
func (g *Gateway) flushOthers(ctx context.Context, except *message.User) {
	type waiting struct {
		b    *barrier
		conn *server.Conn
	}
	g.mu.Lock()
	others := make(map[*message.User]*server.Conn, len(g.members))
	for user, conn := range g.members {
		if user != except && !user.Virtual() {
			others[user] = conn
		}
	}
	g.mu.Unlock()
	// Under g.mu no more: delivering takes it.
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

// deliver sends a message from the room to an Apron connection, its
// member's, which has had the records up to log_id last. It sends under
// g.mu, as every other change the gateway tells clients of, so that the
// user notifications a sync sends and the records keep their order.
func (g *Gateway) deliver(c *server.Conn, user *message.User, last *apron.LogID, m message.Message) {
	if b, ok := m.(*barrier); ok {
		close(b.done)
		return
	}
	if g.beforeDeliver != nil {
		g.beforeDeliver(c, m)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch m := m.(type) {
	case *message.SystemMsg:
		c.Notify(apron.Notice(g.room, plain(m.Body())))
	case *message.PrivateMsg:
		from, to := g.userIDLocked(m.From()), g.userIDLocked(m.To())
		c.Notify(apron.Message{
			RoomID: g.room, From: apron.User{UserID: from, Name: apronName(m.From().Name(), g.exts[m.From()])}, Body: apron.Body{Text: m.Body()},
			Ext: apron.Ext{}.With("ssh-chat", map[string]any{"private": true, "to": to}),
		})
	case message.PublicMsg, *message.EmoteMsg, *message.AnnounceMsg:
		// Every member is handed the same message: the first to have it
		// syncs, and the others find it synced.
		if id, ok := g.ids.Lookup(keyOf(m)); !ok || !g.log.present[id] {
			g.syncLocked()
		}
		// A muted member's own message is not in the history, and gets
		// its message_id here.
		id := g.ids.ID(keyOf(m), m.Timestamp())
		if id <= *last {
			return // Delivered already, ahead of its turn.
		}
		// The room adds a message to the buffer, the log, and then hands
		// it to the members, in the poster's goroutine or one of its own,
		// so two at once may reach a member in the other order. Those
		// the buffer has before this one, which the member is due but has
		// not had, go first, and are skipped when they come (§3.5.3).
		for _, e := range g.log.entries {
			if eid, ok := g.ids.Lookup(keyOf(e)); ok && eid > *last && eid < id && due(user, e) {
				g.liveLocked(c, e, eid)
			}
		}
		g.liveLocked(c, m, id)
		*last = id
	}
	// Commands are never delivered to members; anything new is skipped.
}

// liveLocked sends a connection the record of a message, with log_id id.
func (g *Gateway) liveLocked(c *server.Conn, m message.Message, id apron.LogID) {
	record, ok := g.recordLocked(m, id)
	switch {
	case !ok:
	case record.Membership != nil:
		c.Notify(apron.RoomUpdate{Memberships: []apron.Membership{*record.Membership}})
	default:
		c.Notify(*record.Message)
	}
}

// due returns whether the room hands a message of its buffer to a member,
// as Room.HandleMsg decides: not one from someone the member ignores, nor
// an announcement while the member is quiet.
func due(user *message.User, m message.Message) bool {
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

// connection is the sshd.Connection of an Apron client, for its Identity.
type connection struct {
	conn   *server.Conn
	name   string
	client string
	// remote is who a linked server's connection asked to be.
	remote apron.User
}

// remoteUser reports whether the connection is a linked server's user's,
// which is sent nothing of its own: its link is sent the room.
func (c *connection) remoteUser() bool {
	r, _ := remote.Of(c.remote.Ext)
	return r.UserID != ""
}

// at is "@" and the host of a linked server's user, or of its link, which
// ends its name, or "".
func (c *connection) at() string {
	if r, ok := remote.Of(c.remote.Ext); ok {
		return "@" + remote.IDHost(r.Server)
	}
	return ""
}

func (c *connection) PublicKey() ssh.PublicKey { return nil }
func (c *connection) Name() string             { return c.name }
func (c *connection) ClientVersion() []byte    { return []byte(c.client) }
func (c *connection) Close() error             { c.conn.Close(); return nil }

// RemoteAddr is the client's address, or a placeholder for a transport
// without one.
func (c *connection) RemoteAddr() net.Addr {
	if addr := c.conn.RemoteAddr(); addr != nil {
		return addr
	}
	return &net.TCPAddr{IP: net.IPv4zero}
}
