package apron

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	sshchat "github.com/shazow/ssh-chat"
	"github.com/shazow/ssh-chat/chat/message"
	"github.com/shazow/ssh-chat/set"
	"github.com/shazow/ssh-chat/sshd"
)

// testMirror is the linked server of newChat's gateway, whose token is
// "secret".
const testMirror = "wss://mirror.example"

// testChat is an ssh-chat Host with the gateway in front of it.
type testChat struct {
	t       *testing.T
	auth    *sshchat.Auth
	host    *sshchat.Host
	gateway *Gateway
	sshAddr string
	wsURL   string
}

func newChat(t *testing.T) *testChat {
	t.Helper()
	return newChatWithKey(t, newKey(t))
}

// newChatWithKey is newChat with the host key key.
func newChatWithKey(t *testing.T, key ssh.Signer) *testChat {
	t.Helper()
	auth := sshchat.NewAuth()
	config := sshd.MakeAuth(auth)
	config.AddHostKey(key)
	listener, err := sshd.ListenSSH("127.0.0.1:0", config)
	if err != nil {
		t.Fatal(err)
	}
	host := sshchat.NewHost(listener, auth)
	go host.Serve()
	gateway := New(Config{
		Host: host, Auth: auth, Version: "test", HostKey: key.PublicKey(),
		Links: func(_ context.Context, token string) (string, bool) { return testMirror, token == "secret" },
	})
	web := httptest.NewServer(gateway.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		gateway.server.Shutdown(ctx)
		web.Close()
		listener.Close()
	})
	return &testChat{
		t: t, auth: auth, host: host, gateway: gateway,
		sshAddr: listener.Addr().String(), wsURL: "ws" + strings.TrimPrefix(web.URL, "http") + "/",
	}
}

// newKey returns a new SSH key.
func newKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// within returns a context for a wait.
func within(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// sshUser is an SSH client in bot mode.
type sshUser struct {
	t     *testing.T
	in    interface{ Write([]byte) (int, error) }
	lines chan string
}

// ssh connects an SSH user, and waits for its join.
func (c *testChat) ssh(name string) *sshUser {
	c.t.Helper()
	return c.sshWithConfig(name, sshd.NewClientConfig(name))
}

// sshOp connects an SSH user who is op, and waits for its join.
func (c *testChat) sshOp(name string) *sshUser {
	c.t.Helper()
	key := newKey(c.t)
	c.auth.Op(key.PublicKey(), 0)
	return c.sshWithConfig(name, sshd.NewClientConfigWithKey(name, key))
}

func (c *testChat) sshWithConfig(name string, config *ssh.ClientConfig) *sshUser {
	c.t.Helper()
	conn, err := ssh.Dial("tcp", c.sshAddr, config)
	if err != nil {
		c.t.Fatal(err)
	}
	session, err := conn.NewSession()
	if err != nil {
		c.t.Fatal(err)
	}
	if err := session.RequestPty("bot", 80, 40, ssh.TerminalModes{}); err != nil {
		c.t.Fatal(err)
	}
	in, _ := session.StdinPipe()
	out, _ := session.StdoutPipe()
	if err := session.Shell(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { conn.Close() })
	u := &sshUser{t: c.t, in: in, lines: make(chan string, 100)}
	go func() {
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			u.lines <- strings.TrimSpace(scanner.Text())
		}
		close(u.lines)
	}()
	u.expect(name + " joined")
	return u
}

func (u *sshUser) say(line string) { fmt.Fprintf(u.in, "%s\r\n", line) }

// expect waits for a line that contains want.
func (u *sshUser) expect(want string) string {
	u.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-u.lines:
			if !ok {
				u.t.Fatalf("ssh connection closed waiting for %q", want)
			}
			if strings.Contains(line, want) {
				return line
			}
		case <-timeout:
			u.t.Fatalf("no ssh line with %q", want)
		}
	}
}

// expectEach waits for a line with each of wants, in any order.
func (u *sshUser) expectEach(wants ...string) {
	u.t.Helper()
	timeout := time.After(5 * time.Second)
	for len(wants) > 0 {
		select {
		case line, ok := <-u.lines:
			if !ok {
				u.t.Fatalf("ssh connection closed waiting for %q", wants)
			}
			wants = slices.DeleteFunc(wants, func(want string) bool { return strings.Contains(line, want) })
		case <-timeout:
			u.t.Fatalf("no ssh lines with %q", wants)
		}
	}
}

func guest(name string) protocol.AuthParams { return protocol.AuthParams{Scheme: "guest", Name: name} }

// signIn connects an Apron client as a guest.
func (c *testChat) signIn(name string) (*aprontest.Client, protocol.User) {
	c.t.Helper()
	client, you := aprontest.SignIn(c.t, c.gateway.server, guest(name))
	return client, you.User
}

// call sends a request and returns its result, failing on an error reply.
func call[T any](t *testing.T, c *aprontest.Client, method string, params any) T {
	t.Helper()
	result, err := aprontest.Call[T](within(t), c, method, params)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return result
}

// expect waits for a notification that match accepts, or any if match is
// nil. Frames before it are kept for later.
func expect[T protocol.Notification](t *testing.T, c *aprontest.Client, match func(T) bool) T {
	t.Helper()
	n, err := aprontest.Expect(within(t), c, match)
	if err != nil {
		t.Fatalf("no matching %s: %v", n.Method(), err)
	}
	return n
}

// said matches a message whose text contains want.
func said(want string) func(protocol.Message) bool {
	return func(m protocol.Message) bool { return strings.Contains(m.Body.Text, want) }
}

// post posts a message, failing on an error reply.
func post(t *testing.T, c *aprontest.Client, text string) protocol.MessageResult {
	t.Helper()
	result, err := c.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: text}})
	if err != nil {
		t.Fatalf("message %q: %v", text, err)
	}
	return result
}

// handleAs posts a line, or runs a command, as a member, past the rate
// limit: the room handles it as if typed.
func (c *testChat) handleAs(name, line string) {
	c.t.Helper()
	member, ok := c.host.MemberByID(name)
	if !ok {
		c.t.Fatalf("no member %s", name)
	}
	c.host.HandleMsg(message.ParseInput(line, member.User))
}

// run runs a command line, failing on an error reply.
func run(t *testing.T, c *aprontest.Client, line string) {
	t.Helper()
	call[protocol.CommandResult](t, c, "command", protocol.CommandParams{Body: protocol.Body{Text: line}})
}

// expectMembership waits for a membership of the user named name, and
// returns the user.
func expectMembership(t *testing.T, c *aprontest.Client, name string, joined bool) protocol.User {
	t.Helper()
	var user protocol.User
	expect(t, c, func(u protocol.RoomUpdate) bool {
		for _, m := range u.Memberships {
			for _, e := range m.Members {
				if e.User.Name == name && e.Joined == joined {
					user = e.User
					return true
				}
			}
		}
		return false
	})
	return user
}

// expectRoles waits for a user notification with userID's roles, in its
// "you" or "new" field, and returns them, empty if cleared.
func expectRoles(t *testing.T, c *aprontest.Client, field, userID string) []string {
	t.Helper()
	var got []string
	expect(t, c, func(u protocol.UserUpdate) bool {
		user := u.New
		if field == "you" {
			user = u.You
		}
		got = user.Roles
		return user.UserID == userID && (len(got) > 0 || slices.Contains(user.Cleared, "roles"))
	})
	return got
}

func TestChatBothWays(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")

	ada, you := c.signIn("ada")
	if you.Name != "ada" || you.Status != protocol.StatusOnline {
		t.Fatalf("auth: %+v", you)
	}
	// The others in the room follow the result.
	expect(t, ada, func(u protocol.UserUpdate) bool {
		return u.New.Name == "alice" && u.New.Status == protocol.StatusOnline
	})
	alice.expect("ada joined")
	// A join is a membership, not a message.
	expectMembership(t, ada, "ada", true)

	// Apron to SSH.
	if result := post(t, ada, "hello from apron"); result.MessageID == 0 {
		t.Fatalf("message: %+v", result)
	}
	alice.expect("ada: hello from apron")

	// SSH to Apron, with the sender as a stable user.
	alice.say("hello from ssh")
	got := expect(t, ada, said("hello from ssh"))
	if got.From.Name != "alice" || got.MessageID == 0 || got.RoomID != DefaultRoomID {
		t.Fatalf("snapshot: %+v", got)
	}
	live := got

	// A rename keeps the user_id, and the message_ids of what was said.
	alice.say("/nick alicia")
	expect(t, ada, said("alice is now known as alicia"))
	alice.say("/me waves")
	got = expect(t, ada, said("waves"))
	if got.From.UserID != live.From.UserID || got.From.Name != "alicia" {
		t.Fatalf("after rename: %+v", got.From)
	}

	// An emote is emphasized, and only that. Another user, as alice is at
	// the rate limit.
	c.ssh("bob").say("/me ![x](https://tracker.example/x.png) *bold*")
	if got := expect(t, ada, said("tracker")); got.Body.Text != `_!\[x\](https://tracker.example/x.png) \*bold\*_` {
		t.Errorf("emote: %q", got.Body.Text)
	}
	var ids []protocol.LogID
	for _, m := range call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{}).Messages {
		if m.Body.Text == "hello from ssh" {
			ids = append(ids, m.MessageID)
		}
	}
	if !slices.Equal(ids, []protocol.LogID{live.MessageID}) {
		t.Fatalf("history's message_ids %v, live %v", ids, live.MessageID)
	}
}

func TestCommandsAndPrivateMessages(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, _ := c.signIn("ada")

	// A command reply is a ~private notice, before the result.
	if notices, err := ada.Command(within(t), "", "/names"); err != nil || !strings.Contains(strings.Join(notices, "\n"), "alice") {
		t.Fatalf("expected the notice before the result, got %q %v", notices, err)
	}

	// An Apron client's private message reaches the SSH user.
	run(t, ada, "/msg alice psst")
	alice.expect("[PM from ada] psst")

	// And an SSH user's reaches the Apron client, marked private.
	alice.say("/msg ada hi back")
	pm := expect(t, ada, said("hi back"))
	var ext struct{ Private bool }
	if err := json.Unmarshal(pm.Ext["ssh-chat"], &ext); err != nil || pm.From.Name != "alice" || !ext.Private || pm.MessageID != 0 {
		t.Fatalf("private message: %+v", pm)
	}

	// Unknown commands fail as ssh-chat says.
	run(t, ada, "/nope")
	expect(t, ada, said("Err:"))

	// me renames through ssh-chat, which normalizes the name. Another
	// guest, as ada is at the rate limit.
	bea, you := c.signIn("bea")
	me, err := bea.Me(within(t), protocol.MeParams{Name: protocol.To("Bea L")})
	if err != nil || me.Name != "BeaL" || me.UserID != you.UserID || me.Status != protocol.StatusOnline {
		t.Fatalf("me: %+v %v", me, err)
	}
	alice.expect("bea is now known as BeaL")

	// /nick sent as a command updates the connection's identity too.
	run(t, bea, "/nick bea2")
	expect(t, bea, func(u protocol.UserUpdate) bool { return u.You.Name == "bea2" })
}

func TestOpsAndPolicy(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")

	bob := c.ssh("bob")

	// Muted: the room shows a muted member's messages only to them.
	ada, _ := c.signIn("ada")
	bob.expect("ada joined")
	op.say("/mute ada")
	op.expect("Muted: ada")
	post(t, ada, "can anyone hear me")
	expect(t, ada, said("can anyone hear me"))
	op.say("marker")
	for line := bob.expect(""); !strings.Contains(line, "marker"); line = bob.expect("") {
		if strings.Contains(line, "can anyone hear me") {
			t.Fatalf("bob saw a muted member's message: %q", line)
		}
	}

	// Kicked: the connection closes with an error.
	op.say("/kick ada")
	op.expect("ada was kicked by op")
	f, err := ada.Expect(within(t), func(f aprontest.Frame) bool { return f.Error != nil && f.ID == "" && f.Method == "" })
	if err != nil || !errors.Is(f.Error, protocol.ErrDenied) {
		t.Fatalf("no error frame before the kick closed the connection: %v %v", f.Error, err)
	}
	if _, err := ada.Expect(within(t), func(aprontest.Frame) bool { return false }); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("the connection stayed open after the kick: %v", err)
	}

	// Banned by address. Only a WebSocket client has an address.
	c.auth.BanAddr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1")}, time.Minute)
	banned, err := aprontest.Dial(within(t), c.wsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer banned.Close()
	if _, err := banned.Auth(within(t), guest("ada")); !errors.Is(err, protocol.ErrDenied) {
		t.Fatalf("banned client signed in: %v", err)
	}

	// The allowlist lets in only SSH users, and tells others nothing.
	c.host.SetMotd("internal")
	c.auth.SetAllowlistMode(true)
	closed := aprontest.Connect(t, c.gateway.server)
	if info := closed.ServerInfo(); info.Description != "" || len(info.Auth) > 0 || info.Agent != "ssh-chat" {
		t.Errorf("server frame of an allowlist server: %+v", info)
	}
	if _, err := closed.Auth(within(t), guest("ada")); !errors.Is(err, protocol.ErrUnsupported) {
		t.Fatalf("allowlist: %v", err)
	}
}

// One address may have only so many connections open at once, and guests
// may sign in from it only so often, as each sign-in announces a join.
func TestAddressLimited(t *testing.T) {
	c := newChat(t)
	var clients []*aprontest.Client
	for range maxAddrConnections + 1 {
		client, err := aprontest.Dial(within(t), c.wsURL)
		if err != nil {
			t.Fatal(err)
		}
		clients = append(clients, client)
	}
	f, err := clients[maxAddrConnections].Expect(within(t), func(f aprontest.Frame) bool { return f.Error != nil && f.ID == "" })
	if err != nil || !errors.Is(f.Error, protocol.ErrRetryAfter) {
		t.Fatalf("a connection past the limit: %v %v", f.Error, err)
	}
	// Closed connections no longer count.
	for _, client := range clients {
		client.Close()
	}
	for ctx := within(t); ; {
		c.gateway.mu.Lock()
		n := len(c.gateway.addrConns)
		c.gateway.mu.Unlock()
		if n == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("closed connections still counted: %d", n)
		case <-time.After(time.Millisecond):
		}
	}

	for i := range maxSignIns + 1 {
		client, err := aprontest.Dial(within(t), c.wsURL)
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Auth(within(t), guest(""))
		client.Close()
		if i < maxSignIns && err != nil {
			t.Fatalf("sign-in %d: %v", i+1, err)
		}
		if i == maxSignIns && !errors.Is(err, protocol.ErrRetryAfter) {
			t.Fatalf("a sign-in past the limit: %v", err)
		}
	}

	// An IPv6 client may have a whole /56.
	for i := range maxSignIns + 1 {
		err := c.gateway.checkSignIn(&net.TCPAddr{IP: net.ParseIP(fmt.Sprintf("2001:db8:0:%x::1", i+1))})
		if i == maxSignIns && !errors.Is(err, protocol.ErrRetryAfter) {
			t.Fatalf("a sign-in past the limit from the same /56: %v", err)
		}
	}
}

// A client that doesn't sign in in time is disconnected.
func TestSignInTimeout(t *testing.T) {
	defer func(d time.Duration) { signInTimeout = d }(signInTimeout)
	signInTimeout = 100 * time.Millisecond
	c := newChat(t)
	idle := aprontest.Connect(t, c.gateway.server)
	ada, _ := c.signIn("ada")
	if _, err := idle.Expect(within(t), func(aprontest.Frame) bool { return false }); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("a client that didn't sign in stayed connected: %v", err)
	}
	time.Sleep(2 * signInTimeout)
	post(t, ada, "still here")
}

func TestRoomsHistoryAndStatus(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	op.say("said before anyone used Apron")

	ada, _ := c.signIn("ada")

	// The room lists everyone, SSH users too, with their roles and status.
	list := call[protocol.RoomListResult](t, ada, "room_list", protocol.RoomListParams{Filter: protocol.RoomsJoined, Members: true})
	if len(list.Joined) != 1 || list.Joined[0].RoomID != DefaultRoomID || list.Joined[0].Title != DefaultRoomID || list.Joined[0].LatestLogID == 0 || list.Joined[0].HistoryLogID.Or(0) == 0 {
		t.Fatalf("room_list: %+v", list)
	}
	users := map[string]protocol.CurrentUser{}
	for _, u := range list.Users {
		users[u.Name] = u
	}
	if users["op"].Status != protocol.StatusOnline || !slices.Equal(users["op"].Roles, []string{"op"}) || users["ada"].UserID == "" {
		t.Fatalf("users: %+v", users)
	}
	opID := users["op"].UserID

	// History has what was said before ada came, and joins as memberships.
	page := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{RoomID: DefaultRoomID})
	var texts, joined []string
	for _, m := range page.Messages {
		texts = append(texts, m.Body.Text)
	}
	for _, m := range page.Memberships {
		for _, e := range m.Members {
			joined = append(joined, e.User.Name)
		}
	}
	if !slices.Equal(texts, []string{"said before anyone used Apron"}) || !slices.Equal(joined, []string{"op", "ada"}) {
		t.Fatalf("history: messages %q, memberships of %q", texts, joined)
	}

	// Away is a status, both ways. A change leaves out the name.
	op.say("/away lunch")
	expect(t, ada, func(u protocol.UserUpdate) bool {
		return u.New.UserID == opID && u.New.Status == statusAway && u.New.Name == "" && !slices.Contains(u.New.Cleared, "name")
	})
	you, err := ada.Me(within(t), protocol.MeParams{Status: protocol.To(statusAway)})
	// The result is complete, with roles: [].
	if err != nil || you.Status != "away" || you.Name != "ada" || !slices.Contains(you.Cleared, "roles") {
		t.Fatalf("me status: %+v %v", you, err)
	}
	op.expect("ada has gone away")
	// A status the server does not offer is online.
	if you, err := ada.Me(within(t), protocol.MeParams{Status: protocol.To(protocol.StatusDND)}); err != nil || you.Status != protocol.StatusOnline {
		t.Fatalf("an unoffered status was kept: %+v %v", you, err)
	}

	// room_leave of another user is /kick, for ops only.
	c.ssh("bob")
	kick := protocol.RoomLeaveParams{RoomID: DefaultRoomID, UserID: expectMembership(t, ada, "bob", true).UserID}
	if _, err := ada.Call(within(t), "room_leave", kick); !errors.Is(err, protocol.ErrDenied) {
		t.Fatalf("a non-op removed someone: %v", err)
	}
	c.handleAs("op", "/op ada")
	expect(t, ada, said("Made op"))
	call[protocol.OK](t, ada, "room_leave", kick)
	op.expect("bob was kicked by ada")
	expectMembership(t, ada, "bob", false)

	// There is one room, which can't be changed or left.
	for method, p := range map[string]any{
		"room_set":   map[string]any{"title": "another"},
		"room_leave": protocol.RoomLeaveParams{RoomID: DefaultRoomID},
	} {
		if _, err := ada.Call(within(t), method, p); !errors.Is(err, protocol.ErrDenied) {
			t.Errorf("%s: %v", method, err)
		}
	}
}

// room_list lists the room, which has no threads, with its members only
// if asked.
func TestRoomList(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	for _, tc := range []struct {
		params        map[string]any
		joined, users int
	}{
		{map[string]any{}, 1, 0},
		{map[string]any{"members": true}, 1, 1},
		{map[string]any{"room_id": DefaultRoomID, "parent_room_id": "elsewhere"}, 1, 0},
		{map[string]any{"parent_room_id": DefaultRoomID, "members": true}, 0, 0},
		{map[string]any{"filter": "not_joined", "members": true}, 0, 0},
		{map[string]any{"room_id": DefaultRoomID, "filter": "not_joined", "members": true}, 0, 0},
	} {
		list := call[protocol.RoomListResult](t, ada, "room_list", tc.params)
		if len(list.Joined) != tc.joined || len(list.NotJoined) != 0 || len(list.Users) != tc.users {
			t.Errorf("%v: %+v", tc.params, list)
		}
	}
}

// A change of topic gives the room a new record, which every connection
// gets.
func TestTopicChangeUpdatesRoom(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	before := call[protocol.RoomListResult](t, ada, "room_list", protocol.RoomListParams{})
	if len(before.Joined) != 1 {
		t.Fatalf("room_list: %+v", before)
	}
	c.host.SetTopic("Deploys today")
	// The gateway sees the change at its next sync.
	post(t, ada, "hi")
	room := expect(t, ada, func(u protocol.RoomUpdate) bool { return len(u.Updated) == 1 }).Updated[0]
	if room.Description != "Deploys today" || room.LogID <= before.Joined[0].LogID || room.HistoryLogID != before.Joined[0].HistoryLogID {
		t.Fatalf("updated %+v, before %+v", room, before.Joined[0])
	}
	if after := call[protocol.RoomListResult](t, ada, "room_list", protocol.RoomListParams{}); after.Joined[0].Description != "Deploys today" || after.Joined[0].LogID != room.LogID {
		t.Fatalf("room_list after: %+v", after)
	}
}

// The log follows ssh-chat's 20-message history buffer. As the buffer drops
// joins, the log gets a membership record of everyone in the room.
func TestHistoryFollowsTheBuffer(t *testing.T) {
	c := newChat(t)
	c.ssh("bob")
	ada, _ := c.signIn("ada")
	expectMembership(t, ada, "ada", true)
	lower := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{}).HistoryLogID
	for i := range 25 {
		c.handleAs("ada", fmt.Sprintf("line %d", i))
	}
	full := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{})
	if full.HistoryLogID <= lower || full.FirstLogID != full.HistoryLogID || len(full.Messages) != 20 {
		t.Fatalf("lower %s -> %s, first %s, %d messages", lower, full.HistoryLogID, full.FirstLogID, len(full.Messages))
	}
	lower = full.HistoryLogID
	last := full.Messages[len(full.Messages)-1]
	if last.Body.Text != "line 24" || full.LatestLogID < last.LogID {
		t.Fatalf("latest: %s %+v", full.LatestLogID, last)
	}
	if len(full.Memberships) != 1 {
		t.Fatalf("memberships after the joins left the buffer: %+v", full.Memberships)
	}
	record := full.Memberships[0]
	var names []string
	for _, e := range record.Members {
		if e.Joined {
			names = append(names, e.User.Name)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"ada", "bob"}) || record.LogID < lower {
		t.Fatalf("membership record %+v, history_log_id %s", record, lower)
	}
	seen := map[protocol.LogID]bool{record.LogID: true}
	for _, m := range full.Messages {
		if seen[m.LogID] {
			t.Fatalf("log_id %s repeated: %+v", m.LogID, full)
		}
		seen[m.LogID] = true
	}

	// Once the buffer passes the record, another takes its place, and the
	// log's lower bound never moves back.
	for i := range 25 {
		c.handleAs("ada", fmt.Sprintf("more %d", i))
		page := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{})
		if page.HistoryLogID < lower {
			t.Fatalf("history_log_id moved back: %s -> %s", lower, page.HistoryLogID)
		}
		lower = page.HistoryLogID
		if len(page.Memberships) == 0 {
			t.Fatalf("no membership record after %d more lines: %+v", i+1, page)
		}
	}
}

// Taking op away reaches clients as roles: [].
func TestOpRemovalReachesClients(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	ada, adaUser := c.signIn("ada")
	bea, _ := c.signIn("bea")
	if others := expectRoles(t, bea, "new", adaUser.UserID); len(others) != 0 {
		t.Fatalf("ada at bea's sign-in: roles %s, not []", others)
	}

	op.say("/op ada")
	expect(t, ada, said("Made op"))
	if you, others := expectRoles(t, ada, "you", adaUser.UserID), expectRoles(t, bea, "new", adaUser.UserID); !slices.Equal(you, []string{"op"}) || !slices.Equal(others, []string{"op"}) {
		t.Fatalf("op: you %s, others %s", you, others)
	}
	op.say("/op ada remove")
	expect(t, ada, said("Removed op"))
	for _, got := range [][]string{expectRoles(t, ada, "you", adaUser.UserID), expectRoles(t, bea, "new", adaUser.UserID)} {
		if len(got) != 0 {
			t.Fatalf("op taken away: roles %s, not []", got)
		}
	}
}

// Clients get a user's changes in order, however many goroutines sync.
func TestUserUpdatesInOrder(t *testing.T) {
	c := newChat(t)
	c.ssh("bob")
	ada, _ := c.signIn("ada")
	bobID := expect(t, ada, func(u protocol.UserUpdate) bool { return u.New.Name == "bob" }).New.UserID
	bob, _ := c.host.MemberByID("bob")

	stop := make(chan struct{})
	var syncing sync.WaitGroup
	for range 4 {
		syncing.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				c.gateway.mu.Lock()
				c.gateway.syncLocked()
				c.gateway.mu.Unlock()
			}
		})
	}
	const toggles = 60
	for i := range toggles {
		if i%2 == 0 {
			bob.User.SetAway("brb")
		} else {
			bob.User.SetAway("")
		}
		time.Sleep(200 * time.Microsecond)
	}
	close(stop)
	syncing.Wait()
	c.gateway.mu.Lock()
	c.gateway.syncLocked()
	c.gateway.mu.Unlock()

	_, before, err := ada.CallFrames(within(t), "history", protocol.HistoryParams{Limit: 1})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var statuses []protocol.Status
	for _, f := range before {
		var u protocol.UserUpdate
		if f.Method == "user" && f.Decode(&u) == nil && u.New.UserID == bobID && (u.New.Status != "" || slices.Contains(u.New.Cleared, "status")) {
			statuses = append(statuses, u.New.Status)
		}
	}
	// Each change is sent once, so the statuses alternate.
	for i, status := range statuses {
		if i > 0 && status == statuses[i-1] {
			t.Fatalf("bob's statuses out of order: %v", statuses)
		}
	}
	if len(statuses) == 0 || statuses[len(statuses)-1] != protocol.StatusOnline {
		t.Fatalf("bob's statuses end wrong: %v", statuses)
	}
}

// A message reaches every Apron member before its poster gets the result.
func TestMessageReachesOthersBeforeItsResult(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	bob, _ := c.signIn("bob")
	// Hold up bob's copy behind long notices.
	member, _ := c.host.MemberByID("bob")
	c.gateway.mu.Lock()
	for i := range 100 {
		member.User.Send(message.NewSystemMsg(fmt.Sprintf("notice %d %s", i, strings.Repeat("x", 8000)), member.User))
	}
	c.gateway.mu.Unlock()
	post(t, ada, "held up")
	_, before, err := bob.CallFrames(within(t), "me", protocol.MeParams{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(before, func(f aprontest.Frame) bool {
		var m protocol.Message
		return f.Method == "message" && f.Decode(&m) == nil && said("held up")(m)
	}) {
		t.Fatal("bob's reply came before the message whose result ada had")
	}
}

// The room never waits for the gateway, which may be waiting for the room.
// A member half way to falling too far behind is told, and one that falls
// too far behind is closed, as a slow SSH user is.
func TestFallingBehindCloses(t *testing.T) {
	c := newChat(t)
	c.ssh("alice")
	ada, _ := c.signIn("ada")
	alice, _ := c.host.MemberByID("alice")
	// Holding the lock keeps every message queued, so that nothing but the
	// queue's cap can close the connection.
	c.gateway.mu.Lock()
	defer c.gateway.mu.Unlock()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for i := range 20 {
			c.host.HandleMsg(message.NewPublicMsg(fmt.Sprintf("line %d", i), alice.User))
		}
	}()
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Fatal("the room waited for the gateway")
	}
	for i := range maxQueued + 100 {
		c.host.HandleMsg(message.NewPublicMsg(fmt.Sprintf("more %d", i), alice.User))
	}
	expect(t, ada, said("falling behind"))
	f, err := ada.Expect(within(t), func(f aprontest.Frame) bool { return f.Error != nil && f.ID == "" && f.Method == "" })
	if err != nil || !strings.Contains(f.Error.Message, "behind") {
		t.Fatalf("closed with %v, %v; want that it fell behind", f.Error, err)
	}
	if _, err := ada.Expect(within(t), func(aprontest.Frame) bool { return false }); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("the connection stayed open: %v", err)
	}
}

// Messages arrive in history order, once each, though the room may hand
// them to a member in another order.
func TestMessagesArriveInLogOrder(t *testing.T) {
	c := newChat(t)
	c.signIn("ada")
	bob, _ := c.signIn("bob")
	sender, _ := c.host.MemberByID("ada")
	member, _ := c.host.MemberByID("bob")
	first, second := message.NewPublicMsg("first", sender.User), message.NewPublicMsg("second", sender.User)
	// As two posts at once may do. Ignoring ada keeps the room from sending
	// them to bob.
	member.User.Ignored.Add(set.Itemize(sender.ID(), sender.User))
	c.host.HandleMsg(first)
	c.host.HandleMsg(second)
	member.User.Ignored.Remove(sender.ID())
	member.User.Send(second)
	member.User.Send(first)
	member.User.Send(message.NewPublicMsg("third", sender.User))
	var got []string
	for len(got) == 0 || got[len(got)-1] != "third" {
		got = append(got, expect[protocol.Message](t, bob, nil).Body.Text)
	}
	if want := []string{"first", "second", "third"}; !slices.Equal(got, want) {
		t.Fatalf("bob's messages: %q, want %q", got, want)
	}
}

// A leave is announced after the member is gone, so it is credited to the
// member who left, even once another has their name.
func TestLeaveCredited(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	for range 3 {
		bob, you := c.signIn("bob")
		bob.Close()
		if left := expectMembership(t, ada, "bob", false); left.UserID != you.UserID {
			t.Fatalf("bob's leave credited to %s, not %s", left.UserID, you.UserID)
		}
	}

	g := c.gateway
	g.mu.Lock()
	defer g.mu.Unlock()
	g.log.departed = []protocol.User{{UserID: "ugone", Name: "alice"}}
	g.log.known = map[*message.User]protocol.User{new(message.User): {UserID: "unew", Name: "alice"}}
	id := g.clock.Next()
	g.noteMembershipLocked(id, "alice left. (After 1 minute)", nil)
	if m := g.log.memberships[id]; m == nil || m.Members[0].User.UserID != "ugone" || m.Members[0].Joined {
		t.Fatalf("leave credited as %+v", m)
	}
}

// A guest whose name is taken gets a guest name, and another if that is
// taken too. One who cannot join gets an error, and nothing else, and can
// try again.
func TestNameTaken(t *testing.T) {
	c := newChat(t)
	c.host.SetMotd("welcome")
	c.ssh("ada")
	c.ssh("Guest1")
	c.ssh("Guest2")

	ada := aprontest.Connect(t, c.gateway.server)
	if _, err := ada.Auth(within(t), guest("ada")); !errors.Is(err, protocol.ErrDenied) {
		t.Fatalf("auth with both names taken: %v", err)
	}
	if _, err := ada.Call(within(t), "history", protocol.HistoryParams{}); !errors.As(err, new(*protocol.Error)) {
		t.Fatalf("history before sign-in: %v", err)
	}
	if err := ada.Sync(within(t)); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if pending := ada.Pending(); len(pending) != 0 {
		t.Fatalf("frames of a failed sign-in: %s", pending[0].Raw)
	}
	if result, err := ada.Auth(within(t), guest("")); err != nil || result.You.Name != "Guest3" {
		t.Fatalf("a second auth: %+v %v", result.You, err)
	}
	expect(t, ada, said("welcome"))
	post(t, ada, "made it")
	expect(t, ada, said("made it"))

	// A rename to a name that is taken fails.
	if _, err := ada.Me(within(t), protocol.MeParams{Name: protocol.To("ada")}); !errors.Is(err, protocol.ErrInvalidParams) {
		t.Fatalf("a rename to a taken name: %v", err)
	}
}

// commandList returns the names of the listed commands.
func commandList(t *testing.T, c *aprontest.Client) []string {
	t.Helper()
	var names []string
	for _, e := range call[commandlist.Result](t, c, "ext:command_list", nil).Commands {
		if e.Name == "msg" && !slices.Equal(e.Uses, []string{"body.mentions"}) {
			t.Errorf("msg uses %q, not its mentions", e.Uses)
		}
		names = append(names, e.Name)
	}
	return names
}

// A client's input is bounded, and its name and agent are kept only as long
// as an SSH client's.
func TestInputBounded(t *testing.T) {
	c := newChat(t)
	long := strings.Repeat("a", 10<<10)
	client := aprontest.Connect(t, c.gateway.server)
	if _, err := client.Auth(within(t), protocol.AuthParams{Scheme: "guest", Name: long, Agent: long}); err != nil {
		t.Fatal(err)
	}
	member, ok := c.host.MemberByID(long[:16])
	if !ok {
		t.Fatal("no member")
	}
	id := member.Identifier.(*sshchat.Identity)
	if len(id.Connection.Name()) > 16 || len(id.ClientVersion()) > 64 {
		t.Errorf("kept a name of %d bytes, and an agent of %d", len(id.Connection.Name()), len(id.ClientVersion()))
	}
	client.Call(within(t), "message", protocol.MessageParams{Body: protocol.Body{Text: strings.Repeat("a", maxFrame)}})
	if _, err := client.Expect(within(t), func(aprontest.Frame) bool { return false }); !errors.Is(err, protocol.ErrClosed) {
		t.Errorf("the connection stayed open after a frame over the limit: %v", err)
	}
}

func TestCommandList(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	ada, _ := c.signIn("ada")

	// The commands of /help, op commands only for ops.
	names := commandList(t, ada)
	if names[0] != "help" || !slices.Contains(names, "msg") || !slices.Contains(names, "nick") ||
		slices.Contains(names, "kick") || slices.Contains(names, "quit") || slices.Contains(names, "me") {
		t.Fatalf("command list: %v", names)
	}
	op.say("/op ada")
	expect(t, ada, said("Made op"))
	if names := commandList(t, ada); !slices.Contains(names, "kick") {
		t.Fatalf("an op's command list: %v", names)
	}

	// Commands that /help leaves out still run.
	run(t, ada, "/help")
	expect(t, ada, said("Operator commands"))
	run(t, ada, "/me waves")
	op.expect("ada waves")

	bea, _ := c.signIn("bea")
	run(t, bea, "/kick ada")
	expect(t, bea, said("must be op"))
}

// Control characters are refused in messages and commands.
func TestControlCharactersRefused(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, _ := c.signIn("ada")
	alice.expect("ada joined")
	for _, text := range []string{"\x1b[2Jcleared", "fake\ralice: hi", "bell\a", "two\nlines\x1b]0;title\a"} {
		if _, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: text}}); !errors.Is(err, protocol.ErrInvalidParams) {
			t.Errorf("message %q: %v", text, err)
		}
	}
	for _, line := range []string{"/me \x1b[31mred", "/away \a", "/topic \x1b]0;title\a", "/msg alice \x1b[2J"} {
		if _, err := ada.Command(within(t), "", line); !errors.Is(err, protocol.ErrInvalidParams) {
			t.Errorf("command %q: %v", line, err)
		}
	}
	post(t, ada, "plain")
	if line := alice.expect("ada"); !strings.Contains(line, "ada: plain") {
		t.Fatalf("alice saw %q", line)
	}
}

// Each member may post three lines in three seconds, as over SSH. A message
// of several lines is posted whole or refused, and each line counts.
func TestRateLimited(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	ada, you := c.signIn("ada")
	long := strings.Repeat("x", sshchat.MaxInputLength+1)
	if _, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: "first\n" + long}}); !errors.Is(err, protocol.ErrTooLarge) {
		t.Fatalf("a message with a line too long: %v", err)
	}
	post(t, ada, "one\ntwo\nthree")
	op.expect("ada: three")
	_, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: "four"}})
	if !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("a fourth line at a rate of three: %v, want retry_after", err)
	}
	if delay, _ := protocol.RetryDelay(err); delay != 3*time.Second {
		t.Errorf("retry_after: %s (%v), want 3s", delay, err)
	}
	var texts []string
	for _, m := range call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{}).Messages {
		if m.From.UserID == you.UserID {
			texts = append(texts, m.Body.Text)
		}
	}
	if !slices.Equal(texts, []string{"one", "two", "three"}) {
		t.Fatalf("ada's messages in history: %q", texts)
	}

	// Each change of name or status counts too, but asking for what a member
	// has is no change, though they have a symbol.
	bea, _ := c.signIn("bea")
	op.say("/rename bea bea *")
	expect(t, bea, said("Assigned symbol"))
	for _, p := range []protocol.MeParams{
		{Name: protocol.To("bea")},
		{Name: protocol.To("bea2")},
		{Status: protocol.To(statusAway)},
		{Name: protocol.To("bea2"), Status: protocol.To(statusAway)},
		{Name: protocol.To("bea3")},
	} {
		if _, err := bea.Me(within(t), p); err != nil {
			t.Fatalf("me %+v: %v", p, err)
		}
	}
	if _, err := bea.Me(within(t), protocol.MeParams{Name: protocol.To("bea4")}); !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("a fourth change at a rate of three: %v", err)
	}
}

// A linked server's users share a rate limit, and the room is told, once,
// when it is throttled.
func TestLinkRateLimited(t *testing.T) {
	c := newChat(t)
	ada := c.ssh("ada")
	link := c.signInLink()
	postAs := func(user string) error {
		_, err := aprontest.Call[protocol.MessageResult](within(t), link, "message", map[string]any{
			"room_id": DefaultRoomID, "body": map[string]string{"text": "one\ntwo\nthree"}, "ext": actAs(user),
		})
		return err
	}
	// Each user is within their own rate, but the link's is five members'.
	var err error
	for i := 0; err == nil; i++ {
		if i == 6 {
			t.Fatalf("six users posted three lines each")
		}
		err = postAs(fmt.Sprint("user", i))
	}
	if !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("over the link's limit: %v, want retry_after", err)
	}
	ada.expect("Messages from mirror.example are being throttled")
	if err := postAs("erin"); !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("over the link's limit again: %v, want retry_after", err)
	}
	// No second notice, and other members are unaffected.
	ben, _ := c.signIn("ben")
	post(t, ben, "unaffected")
	for line := ada.expect(""); !strings.Contains(line, "ben: unaffected"); line = ada.expect("") {
		if strings.Contains(line, "throttled") {
			t.Fatalf("told twice: %q", line)
		}
	}
}

// A linked server's new users count against its rate limit too, as each
// join is announced.
func TestLinkJoinsRateLimited(t *testing.T) {
	c := newChat(t)
	link := c.signInLink()
	var err error
	for i := 0; err == nil; i++ {
		if i == 20 {
			t.Fatal("twenty users joined at once")
		}
		_, err = aprontest.Call[protocol.CurrentUser](within(t), link, "me", map[string]any{"ext": actAs(fmt.Sprint("user", i))})
	}
	if !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("over the link's limit: %v, want retry_after", err)
	}
}

// userID returns the user_id the gateway gives the member named name.
func (c *testChat) userID(name string) string {
	c.t.Helper()
	user, ok := c.host.GetUser(name)
	if !ok {
		c.t.Fatalf("no member named %s", name)
	}
	c.gateway.mu.Lock()
	defer c.gateway.mu.Unlock()
	return c.gateway.userIDLocked(user)
}

// A user_id is never given to another person, after a restart too: an SSH
// user with a key has the key's, and anyone else a random one.
func TestUserIDs(t *testing.T) {
	aliceKey, bobKey, hostKey := newKey(t), newKey(t), newKey(t)
	seen := map[string]string{}
	// give records a member's user_id, which must be new but for the same
	// key's.
	give := func(who, id string) {
		t.Helper()
		if !protocol.ValidID(id) {
			t.Errorf("%s has user_id %q", who, id)
		}
		if other, ok := seen[id]; ok && other != who {
			t.Errorf("%s has %s's user_id %s", who, other, id)
		}
		seen[id] = who
	}

	c := newChatWithKey(t, hostKey)
	alice := c.sshWithConfig("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	aliceID := c.userID("alice")
	give("alice", aliceID)
	c.sshWithConfig("bob", sshd.NewClientConfigWithKey("bob", bobKey))
	give("bob", c.userID("bob"))
	c.ssh("gina")
	give("gina", c.userID("gina"))
	_, ada := c.signIn("ada")
	give("ada", ada.UserID)
	// A second connection with alice's key gets its own user_id.
	c.sshWithConfig("twin", sshd.NewClientConfigWithKey("twin", aliceKey))
	give("twin", c.userID("twin"))

	// alice comes back as the same user.
	watcher := c.ssh("watcher")
	alice.say("hello")
	watcher.expect("alice: hello")
	alice.say("/exit")
	watcher.expect("alice left")
	c.sshWithConfig("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	if id := c.userID("alice"); id != aliceID {
		t.Errorf("alice came back as %s, was %s", id, aliceID)
	}

	// After a restart, the same keys give the same user_ids.
	c = newChatWithKey(t, hostKey)
	c.ssh("gina")
	give("gina again", c.userID("gina"))
	_, ada = c.signIn("ada")
	give("ada again", ada.UserID)
	c.sshWithConfig("bob", sshd.NewClientConfigWithKey("bob", bobKey))
	give("bob", c.userID("bob"))
	c.sshWithConfig("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	if id := c.userID("alice"); id != aliceID {
		t.Errorf("alice is %s after a restart, was %s", id, aliceID)
	}

	// Another server gives alice's key another user_id.
	c = newChat(t)
	c.sshWithConfig("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	if id := c.userID("alice"); id == aliceID {
		t.Errorf("alice has user_id %s on another server too", id)
	}
}

// A request refused for its size or rate is refused before the gateway's
// lock is taken, so that it can't hold up the others.
func TestRefusedWithoutTheLock(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	c.gateway.mu.Lock()
	defer c.gateway.mu.Unlock()
	var many []string
	for i := range maxMentions + 1 {
		many = append(many, fmt.Sprint("u", i))
	}
	if _, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: "hi", Mentions: many}}); !errors.Is(err, protocol.ErrDenied) {
		t.Fatalf("too many mentions: %v", err)
	}
	if _, err := ada.Call(within(t), "command", protocol.CommandParams{Body: protocol.Body{Text: "/me hi", Mentions: many}}); !errors.Is(err, protocol.ErrDenied) {
		t.Fatalf("a command with too many mentions: %v", err)
	}
	body := protocol.Body{Text: strings.Repeat("@zz\n", 1000), Mentions: []string{"zz"}}
	if _, err := ada.Post(within(t), protocol.MessageParams{Body: body}); !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("too many lines: %v", err)
	}
	if _, err := ada.Command(within(t), "", "/me "+strings.Repeat("@zz ", 300)); !errors.Is(err, protocol.ErrTooLarge) {
		t.Fatalf("a command too long: %v", err)
	}
}

func TestWriteMentions(t *testing.T) {
	for _, c := range []struct{ text, want string }{
		{"@u10 hi", "@u10 hi"},
		{"@u1 hi", "alice hi"},
		{"@u1, @u1x @u1.", "alice, @u1x alice."},
		{"hi @u1", "hi alice"},
		{"(@u1) @u1: @@u1", "(alice) alice: @alice"},
		{"@u1@u1", "@u1@u1"},
		{"foo@u1 @u1_", "foo@u1 @u1_"},
	} {
		got := writeMentions(c.text, func(id string) (string, bool) { return "alice", id == "u1" })
		if got != c.want {
			t.Errorf("%q: %q, want %q", c.text, got, c.want)
		}
	}
}

// A message's record keeps its text as written, with the users it mentions,
// while SSH users read mentions as names.
func TestMentions(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, adaUser := c.signIn("ada")
	gina, ginaUser := c.signIn("gina")
	aliceID := c.userID("alice")
	record := func(want string) protocol.Body {
		t.Helper()
		return expect(t, gina, said(want)).Body
	}
	check := func(got protocol.Body, text string, mentions ...string) {
		t.Helper()
		if got.Text != text || !slices.Equal(got.Mentions, mentions) {
			t.Errorf("body %+v, want %q mentioning %q", got, text, mentions)
		}
	}

	// An Apron client's mention.
	call[protocol.MessageResult](t, ada, "message", protocol.MessageParams{Body: protocol.Body{Text: "@" + aliceID + " pong", Mentions: []string{aliceID}}})
	alice.expect("ada: alice pong")
	check(record("pong"), "@"+aliceID+" pong", aliceID)

	// Each line mentions those it shows, and the first the members none
	// shows, once each.
	call[protocol.MessageResult](t, ada, "message", protocol.MessageParams{Body: protocol.Body{Text: "first\n@" + aliceID + " second", Mentions: []string{aliceID, ginaUser.UserID, "nobody", ginaUser.UserID}}})
	alice.expect("ada: alice second")
	check(record("first"), "first", ginaUser.UserID)
	check(record("second"), "@"+aliceID+" second", aliceID)

	// A linked author's mentions are as its server writes them.
	link := c.signInLink()
	sayAs(t, link, "carol", "here")
	alice.expect("carol@mirror.example: here")
	text := "@" + aliceID + "@chat.example and @carol, hi"
	sayAs(t, link, "bob", text, aliceID, "carol@mirror.example")
	alice.expect("bob@mirror.example: alice and carol@mirror.example, hi")
	check(record(", hi"), text, aliceID, "carol@mirror.example")

	// An SSH user's.
	alice.say("@bob@mirror.example and @ada: hello")
	check(record("hello"), "@bob@mirror.example and @ada: hello", "bob@mirror.example", adaUser.UserID)

	// History has the same.
	found := 0
	for _, m := range call[protocol.HistoryResult](t, gina, "history", protocol.HistoryParams{RoomID: DefaultRoomID}).Messages {
		switch {
		case strings.HasSuffix(m.Body.Text, "pong"):
			check(m.Body, "@"+aliceID+" pong", aliceID)
		case strings.HasSuffix(m.Body.Text, "hello"):
			check(m.Body, "@bob@mirror.example and @ada: hello", "bob@mirror.example", adaUser.UserID)
		default:
			continue
		}
		found++
	}
	if found != 2 {
		t.Errorf("history has %d of the 2 messages", found)
	}
}

// A command's mentions are written as IDs: a name has any symbol an op gave,
// which can be another member's name.
func TestCommandMentions(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	alice := c.ssh("alice")
	c.ssh("mod")
	op.say("/rename alice alice mod")
	alice.expect(`Assigned symbol "mod"`)
	ada, _ := c.signIn("ada")
	aliceID := c.userID("alice")
	call[protocol.CommandResult](t, ada, "command", protocol.CommandParams{Body: protocol.Body{Text: "/msg @" + aliceID + " psst", Mentions: []string{aliceID}}})
	alice.expect("[PM from ada] psst")
}

// Any web page may connect, and a browser at the root goes to the link page.
func TestHandler(t *testing.T) {
	c := newChat(t)
	for _, origin := range []string{"", "https://web.apron.chat", "https://other.example"} {
		header := http.Header{}
		if origin != "" {
			header.Set("Origin", origin)
		}
		ws, _, err := websocket.Dial(within(t), c.wsURL, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			t.Errorf("origin %q: %v", origin, err)
			continue
		}
		ws.CloseNow()
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	web := "http" + strings.TrimPrefix(c.wsURL, "ws")
	for path, want := range map[string]int{"/": http.StatusFound, "/favicon.ico": http.StatusNotFound} {
		resp, err := noRedirect.Get(web + strings.TrimPrefix(path, "/"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s: %d, want %d", path, resp.StatusCode, want)
		}
		if want == http.StatusFound {
			if got, want := resp.Header.Get("Location"), "https://link.apron.chat/#server="+c.wsURL; got != want {
				t.Errorf("GET %s: to %q, want %q", path, got, want)
			}
		}
	}
}

// signInLink signs in a link of testMirror.
func (c *testChat) signInLink() *aprontest.Client {
	c.t.Helper()
	link := aprontest.Connect(c.t, c.gateway.server)
	if _, err := link.Auth(within(c.t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		c.t.Fatal(err)
	}
	return link
}

// actAs returns the ext of a link's request that acts as the mirror's user.
func actAs(user string) map[string]any {
	return map[string]any{"remote": map[string]string{"user_id": user}}
}

// sayAs posts text as the mirror's user, mentioning mentions.
func sayAs(t *testing.T, link *aprontest.Client, user, text string, mentions ...string) {
	t.Helper()
	call[protocol.MessageResult](t, link, "message", map[string]any{
		"room_id": DefaultRoomID, "body": protocol.Body{Text: text, Mentions: mentions}, "ext": actAs(user),
	})
}

// A linked server's users chat with SSH users, as virtual users named
// name@host.
func TestLink(t *testing.T) {
	c := newChat(t)
	ada := c.ssh("ada")
	link := aprontest.Connect(t, c.gateway.server)
	result, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"})
	if r, _ := remote.Of(result.You.Ext); err != nil || r.Server != testMirror {
		t.Fatalf("link sign-in: %+v, %v", result.You, err)
	}
	// The link is named by its host, and the room lists it.
	ada.expect("@mirror.example joined")
	listed := call[protocol.RoomListResult](t, link, "room_list", map[string]any{"room_id": DefaultRoomID, "members": true})
	if len(listed.Joined) != 1 || !slices.Equal(remote.Links(listed.Joined[0].Ext), []string{testMirror}) {
		t.Fatalf("the link's room_list: %+v", listed)
	}

	call[protocol.CurrentUser](t, link, "me", map[string]any{"name": "bob", "ext": actAs("bob")})
	sayAs(t, link, "bob", "hello from the mirror")
	// SSH users see the name with "@host"; Apron clients see the name and
	// ext.remote.
	ada.expect("bob@mirror.example: hello from the mirror")
	m := expect(t, link, said("hello from the mirror"))
	if r, _ := remote.Of(m.From.Ext); m.From.UserID != "bob@mirror.example" || m.From.Name != "bob" || r.Server != testMirror || r.UserID != "bob" {
		t.Errorf("bob's message is from %+v", m.From)
	}
	if r, _ := remote.Of(m.Ext); !r.Equal(remote.Ext{Server: testMirror, UserID: "bob"}) {
		t.Errorf("bob's message has ext.remote %+v", r)
	}

	ada.say("hi bob")
	if m := expect(t, link, said("hi bob")); m.From.Name != "ada" || m.From.Ext != nil {
		t.Errorf("ada's message is from %+v", m.From)
	}
	page := call[protocol.HistoryResult](t, link, "history", map[string]any{"limit": 100})
	found := false
	for _, m := range page.Messages {
		r, _ := remote.Of(m.From.Ext)
		found = found || m.Body.Text == "hello from the mirror" && r.UserID == "bob"
	}
	if !found {
		t.Errorf("history without room_id lacks bob's message: %+v", page.Messages)
	}
	for _, membership := range page.Memberships {
		for _, member := range membership.Members {
			id := member.User.UserID
			if _, ok := remote.Of(member.User.Ext); ok != (id == "mirror.example" || strings.Contains(id, "@")) {
				t.Errorf("membership of %+v", member.User)
			}
		}
	}

	// A rename keeps "@host".
	call[protocol.CurrentUser](t, link, "me", map[string]any{"name": "robert", "ext": actAs("bob")})
	ada.expect("bob@mirror.example is now known as robert@mirror.example")
	call[protocol.OK](t, link, "room_leave", map[string]any{"room_id": DefaultRoomID, "ext": actAs("bob")})
	ada.expect("robert@mirror.example left")

	// A user who comes back keeps its user_id, and the server keeps its
	// requests for deduplication, once its first member leaves the log.
	again := `{"method":"message","id":"again","params":{"room_id":"` + DefaultRoomID + `","body":{"text":"back"},"ext":{"remote":{"user_id":"bob"}}}}`
	resend := func() aprontest.Frame {
		t.Helper()
		if err := link.Send(within(t), []byte(again)); err != nil {
			t.Fatal(err)
		}
		f, err := link.Expect(within(t), func(f aprontest.Frame) bool { return f.ID == "again" })
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	first := resend()
	ada.expectEach("bob@mirror.example joined", "bob@mirror.example: back")
	for i := range 25 {
		c.handleAs("ada", fmt.Sprint("filler ", i))
	}
	// history has the gateway catch up with the room first.
	call[protocol.HistoryResult](t, link, "history", protocol.HistoryParams{})
	if second := resend(); string(second.Raw) != string(first.Raw) {
		t.Fatalf("a resend got %s, the original %s", second.Raw, first.Raw)
	}
}

// Ops act on a linked server's users as the members of another server they
// are: they can't be banned, renamed or sent private messages, /kick removes
// one until its next request, and nothing is kept of a muted one's messages,
// which the room drops. An SSH user with the symbol '@' is none of them.
func TestLinkOps(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := c.signInLink()
	sayAs(t, link, "bob", "hello")
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: hello")
	for _, line := range []string{"/ban bob@mirror.example", "/rename bob@mirror.example bob", "/msg bob@mirror.example psst"} {
		c.handleAs("op", line)
		op.expect("bob@mirror.example is on another server")
	}
	c.handleAs("op", "/kick bob@mirror.example")
	op.expectEach("bob@mirror.example was kicked by op", "bob@mirror.example left")
	sayAs(t, link, "bob", "back")
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: back")

	c.handleAs("op", "/mute bob@mirror.example")
	op.expect("Muted: bob@mirror.example")
	sayAs(t, link, "bob", "quiet")
	c.gateway.mu.Lock()
	for key := range c.gateway.log.bodies {
		if key.body == "quiet" {
			t.Errorf("the gateway keeps %+v for a message the room dropped", key)
		}
	}
	c.gateway.mu.Unlock()

	// Kicking the link removes its users too.
	c.handleAs("op", "/kick @mirror.example")
	op.expectEach("@mirror.example was kicked by op", "bob@mirror.example left")

	alice := c.ssh("alice")
	c.handleAs("op", "/rename alice alice @")
	alice.expect(`Assigned symbol "@"`)
	c.handleAs("op", "/msg alice hi")
	alice.expect("[PM from op] hi")
	c.handleAs("op", "/ban alice")
	op.expect("alice was banned by op")
}
