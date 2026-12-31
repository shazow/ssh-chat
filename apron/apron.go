// Package apron serves ssh-chat's room to apron.chat clients, over the Apron
// chat protocol (https://github.com/shazow/apron). An Apron connection joins
// the room as a member, like an SSH connection, and its input goes through
// the room, so commands, mutes, bans, ops and rate limits apply to it too.
package apron

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/apron/server/commands"
	"github.com/shazow/rateio"
	"golang.org/x/crypto/ssh"

	sshchat "github.com/shazow/ssh-chat"
	"github.com/shazow/ssh-chat/chat/message"
	"github.com/shazow/ssh-chat/internal/sanitize"
)

// DefaultRoom is the room_id of the room, unless Config.Room is set.
const DefaultRoom = "ssh-chat"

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
)

// Config of a Gateway.
type Config struct {
	Host    *sshchat.Host
	Auth    *sshchat.Auth
	Version string // ssh-chat version.
	Room    string // room_id of the room, or DefaultRoom if empty.
}

// Gateway is an Apron server for an ssh-chat Host.
type Gateway struct {
	host    *sshchat.Host
	auth    *sshchat.Auth
	version string
	server  *server.Server
	clock   server.Clock
	ids     server.MessageIDs[msgKey]
	room    string

	// roomCreated is the log_id where the room's history starts, and
	// roomLogID that of the room's latest record, which has the topic.
	roomCreated protocol.LogID
	roomLogID   protocol.LogID
	topic       string

	mu      sync.Mutex
	userIDs map[*message.User]string
	users   map[string]*message.User
	members map[*message.User]*server.Conn // Apron members.
	nextID  int
	guests  int
	log     logState

	// conns counts the connections from each address, and signIns guests'
	// sign-ins since signInsSince, both by addrKey.
	conns        map[string]int
	signIns      map[string]int
	signInsSince time.Time
}

// New returns a Gateway that joins Apron clients to the host's room.
func New(config Config) *Gateway {
	g := &Gateway{
		host:    config.Host,
		auth:    config.Auth,
		version: config.Version,
		userIDs: make(map[*message.User]string),
		users:   make(map[string]*message.User),
		members: make(map[*message.User]*server.Conn),
		conns:   make(map[string]int),
	}
	g.room = config.Room
	if g.room == "" {
		g.room = DefaultRoom
	}
	if !protocol.ValidID(g.room) {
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
		// Sign-in is as a guest, so any web page may connect.
		CheckOrigin:    server.AnyOrigin,
		OnlyRoom:       g.room,
		Browser:        server.BrowserLink(protocol.LinkPage),
		MaxConnections: maxConnections,
	})
	g.server.Handle(commands.ListMethod, router.ListHandler())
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
	user  *message.User
	limit rateio.Limiter
}

var errDisconnected = protocol.Denied("Disconnected from the chat")

func (g *Gateway) ServerInfo(context.Context, *server.Conn) protocol.ServerInfo {
	info := protocol.ServerInfo{
		Auth:  []string{"guest"},
		Agent: "ssh-chat/" + g.version,
		Title: "ssh-chat",
		Welcome: "Join as a guest, with the name you ask for. You chat with everyone " +
			"connected over SSH too; `/help` lists the commands.",
		Status: []protocol.Status{statusAway},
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
	conn := &connection{conn: c, name: p.Name, client: client}
	if err := g.auth.CheckBans(conn.RemoteAddr(), nil, sanitize.Data(client, 64)); err != nil {
		return protocol.Denied("You are banned from this server")
	}
	if err := g.checkSignIn(c.RemoteAddr()); err != nil {
		return err
	}
	user, err := g.admit(ctx, c, conn)
	if err != nil {
		return err
	}

	// Reply under g.mu, so that no user notification is sent between the
	// result and the connection being signed in.
	g.mu.Lock()
	you, others, err := g.signInLocked(user)
	if err == nil {
		err = reply.Send(protocol.AuthResult{You: you.CompleteWith(protocol.User{}, published...)}, others...)
	}
	g.mu.Unlock()
	return err
}

// connected counts a connection against its address's limit.
func (g *Gateway) connected(_ context.Context, c *server.Conn) error {
	key := addrKey(c.RemoteAddr())
	if key == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.conns[key]++
	if g.conns[key] > maxAddrConnections {
		return protocol.RetryAfter("Too many connections from your address", 30*time.Second)
	}
	return nil
}

// checkSignIn counts a guest's sign-in against its address's limit.
func (g *Gateway) checkSignIn(addr net.Addr) error {
	key := addrKey(addr)
	if key == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Since(g.signInsSince) > signInWindow {
		g.signIns, g.signInsSince = make(map[string]int), time.Now()
	}
	g.signIns[key]++
	if g.signIns[key] > maxSignIns {
		return protocol.RetryAfter("Too many sign-ins from your address", time.Until(g.signInsSince.Add(signInWindow)))
	}
	return nil
}

// admit joins a connection's user to the room, as a guest if its name is
// taken, and delivers what the room sends it.
func (g *Gateway) admit(ctx context.Context, c *server.Conn, conn *connection) (*message.User, error) {
	id := sshchat.NewIdentity(conn)
	user := message.NewUser(id)
	cfg := user.Config()
	cfg.Theme = nil // Text goes out unrendered.
	user.SetConfig(cfg)
	if id.ID() == "" {
		id.SetName(g.guest())
	}

	// Delivery starts before the join, which sends the history. If the join
	// fails, nothing is delivered and the connection stays open for another
	// auth. Once joined, closing the user closes the connection.
	joined := make(chan bool, 1)
	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		g.consume(c, user)
		if <-joined {
			c.CloseWithError(errDisconnected)
		}
	}()
	if motd := g.host.Motd(); motd != "" {
		c.Notify(protocol.Notice(g.room, plain(motd)))
	}
	_, err := g.host.Join(user)
	if err != nil {
		id.SetName(g.guest())
		_, err = g.host.Join(user)
	}
	if err != nil {
		joined <- false
		user.Close()
		<-delivered
		return nil, protocol.Denied("Could not join the chat: " + err.Error())
	}
	joined <- true
	c.SetData(&session{user: user, limit: rateio.NewSimpleLimiter(3, time.Second*3)})
	g.mu.Lock()
	g.members[user] = c
	g.mu.Unlock()
	if err := g.settle(ctx, user); err != nil {
		return nil, err
	}
	return user, nil
}

// guest returns a new guest name.
func (g *Gateway) guest() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.guests++
	return fmt.Sprintf("Guest%d", g.guests)
}

// signInLocked returns the user object of a member who signs in, and user
// notifications of the others in the room.
func (g *Gateway) signInLocked(user *message.User) (protocol.User, []protocol.Frame, error) {
	g.syncLocked()
	you, ok := g.log.known[user]
	if !ok {
		return protocol.User{}, nil, errDisconnected
	}
	var others []protocol.Frame
	for _, other := range g.membersLocked() {
		if other.UserID == you.UserID {
			continue
		}
		frame, err := protocol.Encode(protocol.UserUpdate{New: other})
		if err != nil {
			return protocol.User{}, nil, err
		}
		others = append(others, frame)
	}
	return you, others, nil
}

func (g *Gateway) disconnected(c *server.Conn) {
	if key := addrKey(c.RemoteAddr()); key != "" {
		g.mu.Lock()
		g.conns[key]--
		if g.conns[key] == 0 {
			delete(g.conns, key)
		}
		g.mu.Unlock()
	}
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

func (g *Gateway) Message(ctx context.Context, c *server.Conn, p protocol.MessageParams, reply server.Reply[protocol.MessageResult]) error {
	if !p.ReplyTo.IsZero() {
		if _, ok := g.ids.Key(p.ReplyTo.MessageID); !ok {
			return protocol.InvalidParams("reply_to names no recent message")
		}
	}
	s, _ := c.Data().(*session)
	var lines []string
	for line := range strings.SplitSeq(strings.ReplaceAll(p.Body.Text, "\r\n", "\n"), "\n") {
		if line = strings.TrimRight(line, " \t"); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return protocol.InvalidParams("A new message needs text")
	}
	// Check every line before posting any, so that a message is posted whole
	// or refused.
	for _, line := range lines {
		if err := checkLine(line); err != nil {
			return err
		}
	}
	if err := checkRate(s, len(lines)); err != nil {
		return err
	}
	var posted []message.PublicMsg
	var err error
	for _, line := range lines {
		m := message.NewPublicMsg(g.withNames(protocol.Body{Text: line, Mentions: p.Body.Mentions}), s.user)
		if !p.ReplyTo.IsZero() && len(posted) == 0 {
			g.mu.Lock()
			g.log.replyTo[keyOf(m)] = p.ReplyTo
			g.mu.Unlock()
		}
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
	if err != nil {
		return err
	}
	var result protocol.MessageResult
	if len(posted) > 0 {
		result.MessageID, _ = g.ids.Lookup(keyOf(posted[0]))
	}
	return reply.Send(result)
}

// run a command line as if the member typed it, and wait for its replies.
func (g *Gateway) run(ctx context.Context, s *session, line string) error {
	if err := checkRate(s, 1); err != nil {
		return err
	}
	if err := g.start(s, line); err != nil {
		return err
	}
	return g.settle(ctx, s.user)
}

// start a command line as if the member typed it.
func (g *Gateway) start(s *session, line string) error {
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
	if p.Name.Set && sanitize.Name(p.Name.Value) != s.user.ID() {
		name := sanitize.Name(p.Name.Value)
		if name == "" {
			return protocol.InvalidParams("A name needs letters, digits, '.', '_', or '-'")
		}
		if err := g.run(ctx, s, "/nick "+name); err != nil {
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
	return reply.Send(you.CompleteWith(before, published...))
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

// checkRate counts lines against the member's rate limit.
func checkRate(s *session, lines int) error {
	if s.limit.Count(lines) != nil {
		return protocol.RetryAfter("Rate limiting is in effect", 3*time.Second)
	}
	return nil
}

// withNames returns a body's text with mentions written as names, as SSH
// users write them.
func (g *Gateway) withNames(body protocol.Body) string {
	mentioned := make(map[string]bool, len(body.Mentions))
	for _, id := range body.Mentions {
		mentioned[id] = true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return writeMentions(body.Text, func(userID string) (string, bool) {
		if user := g.users[userID]; user != nil && mentioned[userID] {
			return user.Name(), true
		}
		return "", false
	})
}

// idRE matches a whole ID, so that @u1 is not the start of @u10.
var idRE = regexp.MustCompile(`[A-Za-z0-9_.+@:-]+`)

// writeMentions replaces each mention of a user_id in text with the name
// that name returns for it.
func writeMentions(text string, name func(userID string) (string, bool)) string {
	return idRE.ReplaceAllStringFunc(text, func(token string) string {
		if userID, ok := strings.CutPrefix(token, "@"); ok {
			if n, ok := name(userID); ok {
				return n
			}
		}
		return token
	})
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
	others := make(map[*message.User]*server.Conn, len(g.members))
	for user, conn := range g.members {
		if user != except {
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
// member too far behind is closed at once, even while deliver waits.
func (g *Gateway) consume(c *server.Conn, user *message.User) {
	var mu sync.Mutex
	var queue []message.Message
	ready := make(chan struct{}, 1)
	closed := make(chan struct{})
	go func() {
		user.ConsumeFunc(func(m message.Message) {
			mu.Lock()
			if len(queue) >= maxQueued {
				mu.Unlock()
				user.Close()
				c.CloseWithError(errDisconnected)
				return
			}
			queue = append(queue, m)
			mu.Unlock()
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
		queue = nil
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
		c.Notify(protocol.Notice(g.room, plain(m.Body())))
	case *message.PrivateMsg:
		from, to := g.userIDLocked(m.From()), g.userIDLocked(m.To())
		c.Notify(protocol.Message{
			RoomID: g.room, From: protocol.User{UserID: from, Name: m.From().Name()}, Body: protocol.Body{Text: m.Body()},
			Ext: protocol.Ext{}.With("ssh-chat", map[string]any{"private": true, "to": to}),
		})
	case message.PublicMsg, *message.EmoteMsg, *message.AnnounceMsg:
		if id, ok := g.ids.Lookup(keyOf(m)); !ok || !g.log.present[id] {
			g.syncLocked()
		}
		// A muted member's own message is not in the history.
		id := g.ids.ID(keyOf(m), m.Timestamp())
		if id <= *last {
			return // Delivered already.
		}
		// Two messages posted at once can arrive out of history order, so
		// send any earlier ones first.
		for _, e := range g.log.entries {
			if eid, ok := g.ids.Lookup(keyOf(e)); ok && eid > *last && eid < id && due(user, e) {
				g.liveLocked(c, e, eid)
			}
		}
		g.liveLocked(c, m, id)
		*last = id
	}
}

// liveLocked sends a connection the record of a message.
func (g *Gateway) liveLocked(c *server.Conn, m message.Message, id protocol.LogID) {
	record, ok := g.recordLocked(m, id)
	switch {
	case !ok:
	case record.Membership != nil:
		c.Notify(protocol.RoomUpdate{Memberships: []protocol.Membership{*record.Membership}})
	default:
		c.Notify(*record.Message)
	}
}

// due returns whether the room sends a message to a member, as
// Room.HandleMsg decides.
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

// addrKey returns what a client's address counts against limits as: its IP,
// or for IPv6 its /64, which one client may have all of. Only a WebSocket
// client has an address; for any other it returns "".
func addrKey(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, _ := net.SplitHostPort(addr.String())
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return host
}

// connection is the sshd.Connection of an Apron client.
type connection struct {
	conn   *server.Conn
	name   string
	client string
}

func (c *connection) PublicKey() ssh.PublicKey { return nil }
func (c *connection) Name() string             { return c.name }
func (c *connection) ClientVersion() []byte    { return []byte(c.client) }
func (c *connection) Close() error             { c.conn.Close(); return nil }

// RemoteAddr returns the client's address, or 0.0.0.0 if it has none.
func (c *connection) RemoteAddr() net.Addr {
	if addr := c.conn.RemoteAddr(); addr != nil {
		return addr
	}
	return &net.TCPAddr{IP: net.IPv4zero}
}
