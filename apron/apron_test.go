package apron

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/bot"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	sshchat "github.com/shazow/ssh-chat"
	"github.com/shazow/ssh-chat/chat/message"
	"github.com/shazow/ssh-chat/sshd"
)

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
	key, err := sshd.NewRandomSigner(1024)
	if err != nil {
		t.Fatal(err)
	}
	return newChatWith(t, key)
}

// newChatWith is newChat with the host key key.
func newChatWith(t *testing.T, key ssh.Signer) *testChat {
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
	return c.sshWith(name, sshd.NewClientConfig(name))
}

// sshOp connects an SSH user who is op, and waits for its join.
func (c *testChat) sshOp(name string) *sshUser {
	c.t.Helper()
	key, err := sshd.NewRandomSigner(1024)
	if err != nil {
		c.t.Fatal(err)
	}
	c.auth.Op(key.PublicKey(), 0)
	return c.sshWith(name, sshd.NewClientConfigWithKey(name, key))
}

func (c *testChat) sshWith(name string, config *ssh.ClientConfig) *sshUser {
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

// say posts a line as a member, past the rate limit.
func (c *testChat) say(name, line string) {
	c.t.Helper()
	member, ok := c.host.MemberByID(name)
	if !ok {
		c.t.Fatalf("no member %s", name)
	}
	c.host.HandleMsg(message.NewPublicMsg(line, member.User))
}

// run runs a command line, failing on an error reply.
func run(t *testing.T, c *aprontest.Client, line string) {
	t.Helper()
	call[protocol.CommandResult](t, c, "command", protocol.CommandParams{Body: protocol.Body{Text: line}})
}

// member waits for a membership of the user named name, and returns the
// user.
func member(t *testing.T, c *aprontest.Client, name string, joined bool) protocol.User {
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

// roles waits for a user notification with userID's roles, in its "you" or
// "new" field, and returns them, empty if cleared.
func roles(t *testing.T, c *aprontest.Client, role, userID string) []string {
	t.Helper()
	var got []string
	expect(t, c, func(u protocol.UserUpdate) bool {
		user := u.New
		if role == "you" {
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
	member(t, ada, "ada", true)

	// Apron to SSH.
	if result := post(t, ada, "hello from apron"); result.MessageID == 0 {
		t.Fatalf("message: %+v", result)
	}
	alice.expect("ada: hello from apron")

	// SSH to Apron, with the sender as a stable user.
	alice.say("hello from ssh")
	got := expect(t, ada, said("hello from ssh"))
	if got.From.Name != "alice" || got.MessageID == 0 || got.RoomID != DefaultRoom {
		t.Fatalf("snapshot: %+v", got)
	}
	aliceID := got.From.UserID

	// A rename keeps the user_id.
	alice.say("/nick alicia")
	expect(t, ada, said("alice is now known as alicia"))
	alice.say("/me waves")
	got = expect(t, ada, said("waves"))
	if got.From.UserID != aliceID || got.From.Name != "alicia" {
		t.Fatalf("after rename: %+v", got.From)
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

	// Too much input is refused, as over SSH.
	long := strings.Repeat("x", sshchat.MaxInputLength+1)
	if _, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: long}}); !errors.Is(err, protocol.ErrTooLarge) {
		t.Fatalf("long line: %v", err)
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

	// Mentions are written as names for SSH users.
	alice.say("ping")
	aliceID := expect(t, bea, said("ping")).From.UserID
	call[protocol.MessageResult](t, bea, "message", protocol.MessageParams{Body: protocol.Body{Text: "@" + aliceID + " pong", Mentions: []string{aliceID}}})
	alice.expect("bea2: alice pong")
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
}

// Guests may sign in from one address only so often, as each sign-in
// announces a join.
func TestSignInsLimited(t *testing.T) {
	c := newChat(t)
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

	// An IPv6 client may have a whole /64.
	for i := range maxSignIns + 1 {
		err := c.gateway.checkSignIn(&net.TCPAddr{IP: net.ParseIP(fmt.Sprintf("2001:db8::%x", i+1))})
		if i == maxSignIns && !errors.Is(err, protocol.ErrRetryAfter) {
			t.Fatalf("a sign-in past the limit from the same /64: %v", err)
		}
	}
}

// One address may have only so many connections open at once.
func TestConnectionsLimited(t *testing.T) {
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
	ctx := within(t)
	for {
		c.gateway.mu.Lock()
		n := len(c.gateway.conns)
		c.gateway.mu.Unlock()
		if n == 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("closed connections still counted: %d", n)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestAllowlistKeepsApronOut(t *testing.T) {
	c := newChat(t)
	c.auth.SetAllowlistMode(true)
	if _, err := aprontest.Connect(t, c.gateway.server).Auth(within(t), guest("ada")); !errors.Is(err, protocol.ErrDenied) {
		t.Fatalf("allowlist: %v", err)
	}
}

func TestRoomsHistoryAndStatus(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	op.say("said before anyone used Apron")

	ada, _ := c.signIn("ada")
	all := call[protocol.RoomListResult](t, ada, "room_list", protocol.RoomListParams{})
	if !slices.ContainsFunc(append(all.Joined, all.NotJoined...), func(r protocol.RoomView) bool { return r.RoomID == DefaultRoom }) {
		t.Fatalf("room_list without the room: %+v", all)
	}

	// The room lists everyone, SSH users too, with their roles and status.
	list := call[protocol.RoomListResult](t, ada, "room_list", protocol.RoomListParams{Filter: protocol.RoomsJoined, Members: true})
	if len(list.Joined) != 1 || list.Joined[0].RoomID != DefaultRoom || list.Joined[0].Title != DefaultRoom || list.Joined[0].LatestLogID == 0 || list.Joined[0].HistoryLogID.Or(0) == 0 {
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

	// History has what was said before ada came, with the same message_ids
	// as live delivery.
	op.say("said while ada is here")
	live := expect(t, ada, said("said while ada is here"))
	page := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{RoomID: DefaultRoom})
	var texts []string
	for _, m := range page.Messages {
		texts = append(texts, m.Body.Text)
		if strings.Contains(m.Body.Text, "said while ada is here") && m.MessageID != live.MessageID {
			t.Fatalf("history's message_id %v, live %v", m.MessageID, live.MessageID)
		}
	}
	if !strings.Contains(strings.Join(texts, "|"), "said before anyone used Apron") || len(page.Memberships) < 2 {
		t.Fatalf("history: %+v", page)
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
	// Mutes change nothing, but are told back.
	call[protocol.OK](t, ada, "status", map[string]any{"mute": true})
	if mute := expect[protocol.StatusUpdate](t, ada, nil); mute.Mute != (protocol.Mute{State: protocol.Muted}) {
		t.Fatalf("status: %+v", mute)
	}

	// room_leave of another user is /kick, for ops only.
	c.ssh("bob")
	kick := protocol.RoomLeaveParams{RoomID: DefaultRoom, UserID: member(t, ada, "bob", true).UserID}
	if _, err := ada.Call(within(t), "room_leave", kick); !errors.Is(err, protocol.ErrDenied) {
		t.Fatalf("a non-op removed someone: %v", err)
	}
	// Past the op's SSH rate limit.
	opMember, _ := c.host.MemberByID("op")
	c.host.HandleMsg(message.ParseInput("/op ada", opMember.User))
	expect(t, ada, said("Made op"))
	call[protocol.OK](t, ada, "room_leave", kick)
	op.expect("bob was kicked by ada")
	member(t, ada, "bob", false)

	// There is one room, which can't be changed or left.
	for method, p := range map[string]any{
		"room_set":   map[string]any{"title": "another"},
		"room_leave": protocol.RoomLeaveParams{RoomID: DefaultRoom},
	} {
		if _, err := ada.Call(within(t), method, p); !errors.Is(err, protocol.ErrDenied) {
			t.Errorf("%s: %v", method, err)
		}
	}
	if _, err := ada.Call(within(t), "room_set", map[string]any{"private": true}); !errors.Is(err, protocol.ErrUnsupported) {
		t.Errorf("private room_set: %v", err)
	}
	if _, err := ada.Call(within(t), "room_join", protocol.RoomJoinParams{RoomID: "elsewhere"}); !errors.Is(err, protocol.ErrInvalidParams) {
		t.Errorf("room_join of another room: %v", err)
	}
	if _, err := ada.Call(within(t), "room_set", map[string]any{"room_id": "elsewhere", "title": "another"}); !errors.Is(err, protocol.ErrInvalidParams) {
		t.Errorf("room_set of another room: %v", err)
	}
	call[protocol.OK](t, ada, "room_join", protocol.RoomJoinParams{RoomID: DefaultRoom})
}

// room_list's room_id overrides parent_room_id, and the room has no
// threads.
func TestRoomListRoomIDOverridesParent(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	if list := call[protocol.RoomListResult](t, ada, "room_list", map[string]any{"room_id": DefaultRoom, "parent_room_id": "elsewhere"}); len(list.Joined) != 1 || list.Joined[0].RoomID != DefaultRoom {
		t.Fatalf("room_id with another parent: %+v", list)
	}
	if list := call[protocol.RoomListResult](t, ada, "room_list", map[string]any{"parent_room_id": DefaultRoom}); len(list.Joined) != 0 {
		t.Fatalf("the room's threads: %+v", list)
	}
	if _, err := ada.Call(within(t), "room_list", map[string]any{"parent_room_id": "elsewhere"}); !errors.Is(err, protocol.ErrInvalidParams) {
		t.Fatalf("another parent: %v", err)
	}
}

// room_list's users are those of the rooms it lists.
func TestRoomListUsersOfTheRoomsListed(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	for _, params := range []map[string]any{
		{"parent_room_id": DefaultRoom, "members": true},
		{"filter": "not_joined", "members": true},
		{"room_id": DefaultRoom, "filter": "not_joined", "members": true},
	} {
		if list := call[protocol.RoomListResult](t, ada, "room_list", params); len(list.Joined) != 0 || len(list.NotJoined) != 0 || len(list.Users) != 0 {
			t.Fatalf("%v: %+v", params, list)
		}
	}
	if list := call[protocol.RoomListResult](t, ada, "room_list", map[string]any{"members": true}); len(list.Joined) != 1 || len(list.Users) != 1 {
		t.Fatalf("the room with its members: %+v", list)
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

// watched waits until the gateway has seen name join.
func (c *testChat) watched(name string) {
	c.t.Helper()
	ctx := within(c.t)
	for {
		c.gateway.mu.Lock()
		seen := false
		for _, m := range c.gateway.log.memberships {
			seen = seen || m.Members[0].Joined && m.Members[0].User.Name == name
		}
		c.gateway.mu.Unlock()
		if seen {
			return
		}
		select {
		case <-ctx.Done():
			c.t.Fatalf("the gateway never saw %s join", name)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestJoinsWhileNobodyIsConnectedOverApron(t *testing.T) {
	c := newChat(t)
	c.ssh("bob")
	c.watched("bob")
	c.ssh("alice")
	c.watched("alice")
	ada, _ := c.signIn("ada")
	page := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{})
	var joined []string
	for _, m := range page.Memberships {
		for _, e := range m.Members {
			joined = append(joined, e.User.Name)
		}
	}
	if !slices.Equal(joined, []string{"bob", "alice", "ada"}) {
		t.Fatalf("memberships: %v (history %+v)", joined, page)
	}
	for _, m := range page.Messages {
		if strings.Contains(m.Body.Text, "joined") {
			t.Fatalf("a join as a message: %+v", m)
		}
	}
}

// logIDs returns the sorted log_ids of a history result's records.
func logIDs(page protocol.HistoryResult) []protocol.LogID {
	var ids []protocol.LogID
	for _, r := range page.Rooms {
		ids = append(ids, r.LogID)
	}
	for _, m := range page.Messages {
		ids = append(ids, m.LogID)
	}
	for _, m := range page.Memberships {
		ids = append(ids, m.LogID)
	}
	for _, r := range page.Reactions {
		ids = append(ids, r.LogID)
	}
	slices.Sort(ids)
	return ids
}

func TestHistoryFollowsTheBuffer(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	lower := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{}).HistoryLogID
	for i := range 25 {
		c.say("ada", fmt.Sprintf("line %d", i))
	}
	page := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{Limit: 5})
	if !page.More || len(logIDs(page)) != 5 {
		t.Fatalf("a limited page: %+v", page)
	}
	full := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{})
	newLower := full.HistoryLogID
	if newLower <= lower || full.FirstLogID != newLower || len(full.Messages) != 20 {
		t.Fatalf("the log follows ssh-chat's 20-message buffer: lower %s -> %s, first %s, %d messages", lower, newLower, full.FirstLogID, len(full.Messages))
	}
	last := full.Messages[len(full.Messages)-1]
	if last.Body.Text != "line 24" || full.LatestLogID < last.LogID {
		t.Fatalf("latest: %s %+v", full.LatestLogID, last)
	}

	// Paging forward gives the same records as one page.
	var paged []protocol.LogID
	p := protocol.HistoryParams{After: protocol.At(newLower), Limit: 3}
	for {
		next := call[protocol.HistoryResult](t, ada, "history", p)
		ids := logIDs(next)
		if len(ids) == 0 {
			break
		}
		if next.FirstLogID != ids[0] || next.LastLogID != ids[len(ids)-1] || next.HistoryLogID != newLower {
			t.Fatalf("forward: %+v", next)
		}
		paged = append(paged, ids...)
		var more bool
		if p, more = p.Next(next); !more {
			break
		}
	}
	if want := logIDs(full); !slices.Equal(paged, want) {
		t.Fatalf("paged %v, one page %v", paged, want)
	}
	for i := 1; i < len(paged); i++ {
		if paged[i-1] >= paged[i] {
			t.Fatalf("log_ids out of order or repeated: %v", paged)
		}
	}
}

// When the history buffer drops joins, the log gets a membership record of
// everyone in the room.
func TestHistoryKeepsMembersAsTheBufferDrops(t *testing.T) {
	c := newChat(t)
	c.ssh("bob")
	ada, _ := c.signIn("ada")
	member(t, ada, "ada", true)
	for i := range 25 {
		c.say("ada", fmt.Sprintf("line %d", i))
	}
	full := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{})
	lower := full.HistoryLogID
	if len(full.Memberships) != 1 {
		t.Fatalf("memberships after the joins left the buffer: %+v", full.Memberships)
	}
	record := full.Memberships[0]
	var names []string
	for _, e := range record.Members {
		if !e.Joined {
			t.Fatalf("a member not joined: %+v", record)
		}
		names = append(names, e.User.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"ada", "bob"}) || record.LogID < lower {
		t.Fatalf("membership record %+v, history_log_id %s", record, lower)
	}

	// Once the buffer passes the record, another takes its place, and the
	// log's lower bound never moves back.
	for i := range 25 {
		c.say("ada", fmt.Sprintf("more %d", i))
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

func TestRenameKeepsMessageIDs(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, _ := c.signIn("ada")
	alice.say("before the rename")
	live := expect(t, ada, said("before the rename"))
	alice.say("/nick alicia")
	expect(t, ada, said("alice is now known as alicia"))
	page := call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{})
	found := 0
	for _, m := range page.Messages {
		if strings.Contains(m.Body.Text, "before the rename") {
			found++
			if m.MessageID != live.MessageID {
				t.Fatalf("the message's id changed with its sender's name: %v, live %v", m.MessageID, live.MessageID)
			}
		}
	}
	if found != 1 {
		t.Fatalf("%d copies of the message in history: %+v", found, page)
	}
}

// Taking op away reaches clients as roles: [].
func TestOpRemovalReachesClients(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	ada, adaUser := c.signIn("ada")
	bea, _ := c.signIn("bea")
	if others := roles(t, bea, "new", adaUser.UserID); len(others) != 0 {
		t.Fatalf("ada at bea's sign-in: roles %s, not []", others)
	}

	op.say("/op ada")
	expect(t, ada, said("Made op"))
	if you, others := roles(t, ada, "you", adaUser.UserID), roles(t, bea, "new", adaUser.UserID); !slices.Equal(you, []string{"op"}) || !slices.Equal(others, []string{"op"}) {
		t.Fatalf("op: you %s, others %s", you, others)
	}
	op.say("/op ada remove")
	expect(t, ada, said("Removed op"))
	for _, got := range [][]string{roles(t, ada, "you", adaUser.UserID), roles(t, bea, "new", adaUser.UserID)} {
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
func TestRoomDoesNotWaitForTheGateway(t *testing.T) {
	c := newChat(t)
	c.ssh("alice")
	ada, _ := c.signIn("ada")
	alice, _ := c.host.MemberByID("alice")
	c.gateway.mu.Lock()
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
		t.Error("the room waited for the gateway")
	}
	c.gateway.mu.Unlock()
	expect(t, ada, said("line 19"))
}

// A member that falls too far behind is closed, as a slow SSH user is.
func TestFallingBehindCloses(t *testing.T) {
	c := newChat(t)
	c.ssh("alice")
	ada, _ := c.signIn("ada")
	alice, _ := c.host.MemberByID("alice")
	// Holding the lock keeps every message queued, so that nothing but the
	// queue's cap can close the connection.
	c.gateway.mu.Lock()
	defer c.gateway.mu.Unlock()
	for i := range maxQueued + 100 {
		c.host.HandleMsg(message.NewPublicMsg(fmt.Sprintf("line %d", i), alice.User))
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
	// As two posts at once may do.
	c.host.HistoryBuffer().Add(first)
	c.host.HistoryBuffer().Add(second)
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

// A guest who cannot join gets an error, and nothing else, and can try
// again.
func TestFailedJoinLeavesTheConnectionOpen(t *testing.T) {
	c := newChat(t)
	c.host.SetMotd("welcome")
	c.ssh("ada")
	c.ssh("Guest1")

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
	if _, err := ada.Auth(within(t), guest("ada_too")); err != nil {
		t.Fatalf("a second auth: %v", err)
	}
	expect(t, ada, said("welcome"))
	post(t, ada, "made it")
	expect(t, ada, said("made it"))
}

// A guest whose guest name is taken gets another.
func TestGuestNameTaken(t *testing.T) {
	c := newChat(t)
	c.ssh("Guest1")
	if _, you := c.signIn(""); you.Name != "Guest2" {
		t.Fatalf("signed in as %q", you.Name)
	}
}

// Any web page may connect.
func TestAnyOrigin(t *testing.T) {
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
}

// commandList returns the listed commands, and their names.
func commandList(t *testing.T, c *aprontest.Client) ([]commandlist.Command, []string) {
	t.Helper()
	list := call[commandlist.Result](t, c, "ext:command_list", nil).Commands
	var names []string
	for _, e := range list {
		names = append(names, e.Name)
	}
	return list, names
}

func TestCommandList(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	ada, _ := c.signIn("ada")

	// The commands of /help, op commands only for ops.
	list, names := commandList(t, ada)
	if names[0] != "help" || !slices.Contains(names, "msg") || !slices.Contains(names, "nick") ||
		slices.Contains(names, "kick") || slices.Contains(names, "quit") || slices.Contains(names, "me") {
		t.Fatalf("command list: %v", names)
	}
	for _, e := range list {
		if e.Name == "msg" && (e.Hint != "USER MESSAGE" || e.Description != "Send MESSAGE to USER." || !slices.Equal(e.Uses, []string{"body.mentions"})) {
			t.Fatalf("msg: %+v", e)
		}
	}
	op.say("/op ada")
	expect(t, ada, said("Made op"))
	if _, names := commandList(t, ada); !slices.Contains(names, "kick") {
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

	if _, err := ada.Command(within(t), "", "/msg op "+strings.Repeat("x", sshchat.MaxInputLength)); !errors.Is(err, protocol.ErrTooLarge) {
		t.Fatalf("long command: %v", err)
	}
	if _, err := ada.Command(within(t), "elsewhere", "/names"); !errors.Is(err, protocol.ErrInvalidParams) {
		t.Fatalf("another room: %v", err)
	}
}

// A bot on a Local connection is a member of the room.
func TestBot(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, _ := c.signIn("ada")

	heard := make(chan protocol.Message, 10)
	echo, err := bot.Start(c.gateway.server.Dialer(server.LocalOptions{User: protocol.User{UserID: "echo", Name: "echo"}}), bot.Options{
		OnMessage: func(ctx context.Context, b *bot.Bot, m protocol.Message) {
			said, ok := strings.CutPrefix(m.Body.Text, "echo: ")
			if !b.Addressed(m) || !ok {
				return
			}
			heard <- m
			if _, err := b.Reply(ctx, m, "you said "+said); err != nil {
				t.Errorf("reply: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { echo.Close() })
	alice.expect("echo joined")
	u := echo.Identity()
	if bot := member(t, ada, "echo", true); bot.UserID != echo.UserID() || u.Name != "echo" {
		t.Fatalf("the bot's user: %+v, %+v", bot, u)
	}

	alice.say("echo: hello")
	var m protocol.Message
	select {
	case m = <-heard:
	case <-within(t).Done():
		t.Fatal("the bot heard nothing")
	}
	if m.From.Name != "alice" || m.RoomID != DefaultRoom {
		t.Fatalf("the bot heard %+v", m)
	}
	alice.expect("echo: you said hello")
	if reply := expect(t, ada, said("you said hello")); reply.From.UserID != echo.UserID() || reply.ReplyTo.MessageID != m.MessageID {
		t.Fatalf("the bot's reply: %+v", reply)
	}

	// A bot's commands run as ssh-chat's. Their replies may come after the
	// result.
	notices := make(chan string, 10)
	probe, err := bot.Start(c.gateway.server.Dialer(server.LocalOptions{User: protocol.User{UserID: "probe", Name: "probe"}}), bot.Options{
		OnMessage: func(_ context.Context, _ *bot.Bot, m protocol.Message) {
			if m.From.UserID == protocol.PrivateIdentity.UserID {
				notices <- m.Body.Text
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Command(within(t), protocol.CommandParams{Body: protocol.Body{Text: "/whois echo"}}); err != nil {
		t.Fatal(err)
	}
	for whois := ""; !strings.Contains(whois, "apron local"); {
		select {
		case whois = <-notices:
		case <-within(t).Done():
			t.Fatal("/whois echo: no notice of a local Apron client")
		}
	}
	probe.Close()

	// A Local connection gets the gateway's user_id, and a guest name if
	// its name is taken.
	twin, err := c.gateway.server.Local(server.LocalOptions{User: protocol.User{UserID: "echo", Name: "echo"}})
	if err != nil {
		t.Fatal(err)
	}
	if u := twin.Identity(); u.UserID == "echo" || u.UserID == echo.UserID() || !strings.HasPrefix(u.Name, "Guest") {
		t.Fatalf("the second echo is %+v", u)
	}
	twin.Close()

	// Closing the bot leaves the room.
	echo.Close()
	alice.expect("echo left")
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

// Each member may post three lines in three seconds, as over SSH.
func TestRateLimited(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	post(t, ada, "one")
	post(t, ada, "two")
	post(t, ada, "three")
	_, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: "four"}})
	if !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("over the limit: %v, want retry_after", err)
	}
	if delay, _ := protocol.RetryDelay(err); delay != 3*time.Second {
		t.Errorf("retry_after: %s (%v), want 3s", delay, err)
	}
}

// A linked server's users share a rate limit, and the room is told, once,
// when it is throttled.
func TestLinkRateLimited(t *testing.T) {
	c := newChat(t)
	ada := c.ssh("ada")
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	postAs := func(user string) error {
		_, err := aprontest.Call[protocol.MessageResult](within(t), link, "message", map[string]any{
			"room_id": DefaultRoom, "body": map[string]string{"text": "one\ntwo\nthree"},
			"ext": map[string]any{"remote": map[string]string{"user_id": user}},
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
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 0; err == nil; i++ {
		if i == 20 {
			t.Fatal("twenty users joined at once")
		}
		as := map[string]any{"remote": map[string]string{"user_id": fmt.Sprint("user", i)}}
		_, err = aprontest.Call[protocol.CurrentUser](within(t), link, "me", map[string]any{"ext": as})
	}
	if !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("over the link's limit: %v, want retry_after", err)
	}
}

// A linked server's users' input is checked as anyone's: their renames and
// each line count against the rate limit, and control characters are
// refused.
func TestLinkInputChecked(t *testing.T) {
	c := newChat(t)
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	as := func(user string) map[string]any { return map[string]any{"remote": map[string]string{"user_id": user}} }
	say := func(user, text string) error {
		_, err := aprontest.Call[protocol.MessageResult](within(t), link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": text}, "ext": as(user)})
		return err
	}
	rename := func(user, name string) error {
		_, err := aprontest.Call[protocol.CurrentUser](within(t), link, "me", map[string]any{"name": name, "ext": as(user)})
		return err
	}
	if err := say("bob", "\x1b[2Jhi"); !errors.Is(err, protocol.ErrInvalidParams) {
		t.Fatalf("control characters: %v", err)
	}
	if err := rename("bob", "bob2"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := say("bob", "one\ntwo"); err != nil {
		t.Fatalf("message: %v", err)
	}
	if err := rename("bob", "bob3"); !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("a fourth line at a rate of three: %v", err)
	}
}

// A rename to a name that is taken fails.
func TestMeNameTaken(t *testing.T) {
	c := newChat(t)
	c.ssh("alice")
	ada, _ := c.signIn("ada")
	if _, err := ada.Me(within(t), protocol.MeParams{Name: protocol.To("alice")}); !errors.Is(err, protocol.ErrInvalidParams) {
		t.Fatalf("a rename to a taken name: %v", err)
	}
}

// A change of name or status counts against the rate limit.
func TestMeRateLimited(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	if _, err := ada.Me(within(t), protocol.MeParams{Name: protocol.To("ada2")}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := ada.Me(within(t), protocol.MeParams{Status: protocol.To(statusAway)}); err != nil {
		t.Fatalf("away: %v", err)
	}
	if _, err := ada.Me(within(t), protocol.MeParams{Name: protocol.To("ada2"), Status: protocol.To(statusAway)}); err != nil {
		t.Fatalf("no change: %v", err)
	}
	if _, err := ada.Me(within(t), protocol.MeParams{Name: protocol.To("ada3")}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := ada.Me(within(t), protocol.MeParams{Name: protocol.To("ada4")}); !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("a fourth change at a rate of three: %v", err)
	}
}

// Asking for the name a member has is no change, though they have a symbol.
func TestMeSameNameWithSymbol(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	ada, _ := c.signIn("ada")
	op.say("/rename ada ada *")
	expect(t, ada, said("Assigned symbol"))
	for range 4 {
		if _, err := ada.Me(within(t), protocol.MeParams{Name: protocol.To("ada")}); err != nil {
			t.Fatalf("no change: %v", err)
		}
	}
}

// A message of several lines is posted whole or refused, and each line
// counts against the rate limit.
func TestMessagePostedWholeOrRefused(t *testing.T) {
	c := newChat(t)
	ada, you := c.signIn("ada")
	bob := c.ssh("bob")
	long := strings.Repeat("x", sshchat.MaxInputLength+1)
	if _, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: "first\n" + long}}); !errors.Is(err, protocol.ErrTooLarge) {
		t.Fatalf("a message with a line too long: %v", err)
	}
	post(t, ada, "one\ntwo\nthree")
	for _, line := range []string{"one", "two", "three"} {
		bob.expect(line)
	}
	if _, err := ada.Post(within(t), protocol.MessageParams{Body: protocol.Body{Text: "four\nfive"}}); !errors.Is(err, protocol.ErrRetryAfter) {
		t.Fatalf("five lines at a rate of three: %v", err)
	}
	var texts []string
	for _, m := range call[protocol.HistoryResult](t, ada, "history", protocol.HistoryParams{RoomID: DefaultRoom}).Messages {
		if m.From.UserID == you.UserID {
			texts = append(texts, m.Body.Text)
		}
	}
	if strings.Join(texts, ",") != "one,two,three" {
		t.Fatalf("ada's messages in history: %q", texts)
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

// A user_id is never given to another person, after a restart too: an SSH
// user with a key has the key's, and anyone else a random one.
func TestUserIDs(t *testing.T) {
	aliceKey, bobKey := newKey(t), newKey(t)
	form := regexp.MustCompile(`^u[a-z2-7]{16}$`)
	seen := map[string]string{}
	// give records a member's user_id, which must be new but for the same
	// key's.
	give := func(who, id string) {
		t.Helper()
		if !form.MatchString(id) {
			t.Errorf("%s has user_id %q", who, id)
		}
		if other, ok := seen[id]; ok && other != who {
			t.Errorf("%s has %s's user_id %s", who, other, id)
		}
		seen[id] = who
	}

	hostKey := newKey(t)
	c := newChatWith(t, hostKey)
	alice := c.sshWith("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	aliceID := c.userID("alice")
	if sum := sha256.Sum256(append(hostKey.PublicKey().Marshal(), aliceKey.PublicKey().Marshal()...)); aliceID != "u"+idEncoding.EncodeToString(sum[:10]) {
		t.Errorf("alice's user_id %s is not her key's on this server", aliceID)
	}
	give("alice", aliceID)
	c.sshWith("bob", sshd.NewClientConfigWithKey("bob", bobKey))
	give("bob", c.userID("bob"))
	c.ssh("gina")
	give("gina", c.userID("gina"))
	_, ada := c.signIn("ada")
	give("ada", ada.UserID)
	// A second connection with alice's key gets its own user_id.
	c.sshWith("twin", sshd.NewClientConfigWithKey("twin", aliceKey))
	give("twin", c.userID("twin"))

	// alice comes back as the same user.
	watcher := c.ssh("watcher")
	alice.say("hello")
	watcher.expect("alice: hello")
	alice.say("/exit")
	watcher.expect("alice left")
	c.sshWith("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	if id := c.userID("alice"); id != aliceID {
		t.Errorf("alice came back as %s, was %s", id, aliceID)
	}

	// After a restart, the same keys give the same user_ids.
	c = newChatWith(t, hostKey)
	c.ssh("gina")
	give("gina again", c.userID("gina"))
	_, ada = c.signIn("ada")
	give("ada again", ada.UserID)
	c.sshWith("bob", sshd.NewClientConfigWithKey("bob", bobKey))
	give("bob", c.userID("bob"))
	c.sshWith("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	if id := c.userID("alice"); id != aliceID {
		t.Errorf("alice is %s after a restart, was %s", id, aliceID)
	}

	// Another server gives alice's key another user_id.
	c = newChat(t)
	c.sshWith("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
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

	// A remote author's mentions are as its server writes them.
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	as := func(user, text string, mentions ...string) {
		t.Helper()
		call[protocol.MessageResult](t, link, "message", map[string]any{
			"room_id": DefaultRoom, "body": map[string]any{"text": text, "mentions": mentions},
			"ext": map[string]any{"remote": map[string]string{"user_id": user}},
		})
	}
	as("carol", "here")
	alice.expect("carol@mirror.example: here")
	text := "@" + aliceID + "@chat.example and @carol, hi"
	as("bob", text, aliceID, "carol@mirror.example")
	alice.expect("bob@mirror.example: alice and carol@mirror.example, hi")
	check(record(", hi"), text, aliceID, "carol@mirror.example")

	// An SSH user's.
	alice.say("@bob@mirror.example and @ada: hello")
	check(record("hello"), "@bob@mirror.example and @ada: hello", "bob@mirror.example", adaUser.UserID)

	// History has the same.
	found := 0
	for _, m := range call[protocol.HistoryResult](t, gina, "history", protocol.HistoryParams{RoomID: DefaultRoom}).Messages {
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

// Nothing is kept for a message the room drops, such as a muted remote
// user's.
func TestDroppedMessageKeepsNothing(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	say := func(text string) {
		t.Helper()
		call[protocol.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": text}, "ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}})
	}
	say("hello")
	op.expect("bob@mirror.example: hello")
	op.say("/mute bob@mirror.example")
	op.expect("Muted: bob@mirror.example")
	say("quiet")
	c.gateway.mu.Lock()
	defer c.gateway.mu.Unlock()
	for key := range c.gateway.log.bodies {
		if key.body == "quiet" {
			t.Errorf("the gateway keeps %+v for a message the room dropped", key)
		}
	}
}

// A browser at the root goes to the link page.
func TestBrowserGoesToLinkPage(t *testing.T) {
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c := newChat(t)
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

// testMirror is the linked server of newChat's gateway, whose token is
// "secret".
const testMirror = "wss://mirror.example"

// A linked server's users chat with SSH users as remote users.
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
	listed := call[protocol.RoomListResult](t, link, "room_list", map[string]any{"room_id": DefaultRoom, "members": true})
	if len(listed.Joined) != 1 || !slices.Equal(remote.Links(listed.Joined[0].Ext), []string{testMirror}) {
		t.Fatalf("the link's room_list: %+v", listed)
	}

	actAs := map[string]any{"remote": map[string]string{"user_id": "bob"}}
	call[protocol.CurrentUser](t, link, "me", map[string]any{"name": "bob", "ext": actAs})
	call[protocol.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": "hello from the mirror"}, "ext": actAs})
	// SSH users see the name with "@host"; Apron clients see the name and
	// ext.remote.
	ada.expect("bob@mirror.example: hello from the mirror")
	m := expect(t, link, said("hello from the mirror"))
	if r, _ := remote.Of(m.From.Ext); m.From.UserID != "bob@mirror.example" || m.From.Name != "bob" || r.Server != testMirror || r.UserID != "bob" {
		t.Errorf("bob's message is from %+v", m.From)
	}
	if r, _ := remote.Of(m.Ext); !r.Equal(remote.Ext{Server: testMirror, UserID: "bob"}) {
		t.Errorf("bob's message has remote %+v", r)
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

	// A rename keeps "@host", and private messages don't reach remote
	// users.
	call[protocol.CurrentUser](t, link, "me", map[string]any{"name": "robert", "ext": actAs})
	ada.expect("bob@mirror.example is now known as robert@mirror.example")
	ada.say("/msg robert@mirror.example psst")
	ada.expect("robert@mirror.example is on another server")

	call[protocol.OK](t, link, "room_leave", map[string]any{"room_id": DefaultRoom, "ext": actAs})
	ada.expect("robert@mirror.example left")
}

// A linked server's user is a virtual member, which /kick removes until its
// next request.
func TestLinkKick(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	say := func(text string) {
		t.Helper()
		call[protocol.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": text}, "ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}})
	}
	say("hello")
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: hello")
	c.gateway.mu.Lock()
	bob := c.gateway.users["bob@mirror.example"]
	c.gateway.mu.Unlock()
	if bob == nil || !bob.Virtual() {
		t.Fatalf("bob is %v, want a virtual member", bob)
	}
	// It has no address to ban.
	op.say("/ban bob@mirror.example")
	op.expect("bob@mirror.example is on another server")
	op.say("/kick bob@mirror.example")
	op.expectEach("bob@mirror.example was kicked by op", "bob@mirror.example left")
	say("back")
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: back")

	// Kicking the link removes its users too.
	op.say("/kick @mirror.example")
	op.expectEach("@mirror.example was kicked by op", "bob@mirror.example left")
}

// An op can't rename a linked server's user, whose name ends with its host.
func TestLinkRename(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	call[protocol.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": "hello"}, "ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}})
	op.expect("bob@mirror.example: hello")
	op.say("/rename bob@mirror.example bob")
	op.expect("bob@mirror.example is on another server")
}

// An SSH user whom an op gives the symbol '@' is not a linked server's.
func TestSymbolIsNotALink(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	alice := c.ssh("alice")
	op.say("/rename alice alice @")
	alice.expect(`Assigned symbol "@"`)
	op.say("/msg alice hi")
	alice.expect("[PM from op] hi")
	op.say("/ban alice")
	op.expect("alice was banned by op")
}

// A linked server's user who comes back keeps its user_id, and the server
// keeps its requests for deduplication.
func TestLinkUserComesBack(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := aprontest.Connect(t, c.gateway.server)
	if _, err := link.Auth(within(t), protocol.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	as := func(user string) map[string]any { return map[string]any{"remote": map[string]string{"user_id": user}} }
	call[protocol.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": "hello"}, "ext": as("bob")})
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: hello")
	call[protocol.OK](t, link, "room_leave", map[string]any{"room_id": DefaultRoom, "ext": as("bob")})
	op.expect("bob@mirror.example left")
	again := `{"method":"message","id":"again","params":{"room_id":"` + DefaultRoom + `","body":{"text":"back"},"ext":{"remote":{"user_id":"bob"}}}}`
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
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: back")
	for i := range 25 {
		c.say("op", fmt.Sprint("filler ", i))
	}
	c.gateway.mu.Lock()
	bob := c.gateway.users["bob@mirror.example"]
	c.gateway.mu.Unlock()
	if bob == nil {
		t.Fatal("bob@mirror.example has no member")
	}
	if second := resend(); string(second.Raw) != string(first.Raw) {
		t.Fatalf("a resend got %s, the original %s", second.Raw, first.Raw)
	}
}
