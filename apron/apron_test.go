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
	"sync/atomic"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/bot"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/coder/websocket"
	"github.com/shazow/rateio"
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
	// The watch runs often, so that a test sees a change it alone notices,
	// such as of a member's op, soon.
	gateway := New(Config{
		Host: host, Auth: auth, History: host.HistoryBuffer(), Version: "test", HostKey: key.PublicKey(), watchInterval: 10 * time.Millisecond,
		Links: func(_ context.Context, token string) (string, bool) { return testMirror, token == "secret" },
	})
	gateway.limiter = func() rateio.Limiter { return rateio.NewSimpleLimiter(100, time.Second) }
	gateway.linkLimiter = gateway.limiter
	web := httptest.NewServer(gateway.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		gateway.Shutdown(ctx)
		web.Close()
		listener.Close()
	})
	return &testChat{
		t: t, auth: auth, host: host, gateway: gateway,
		sshAddr: listener.Addr().String(), wsURL: "ws" + strings.TrimPrefix(web.URL, "http") + "/",
	}
}

// within returns a context that ends a wait for a frame or a line.
func within(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// sshUser is an SSH client in bot mode: no echo, no colors, one line per
// message.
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

// sshOp connects an SSH user with a key that ssh-chat makes op, and waits
// for its join.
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

// expectEach waits for a line with each of wants, in any order, as the
// room sends each message on its own goroutine (chat.Room.Serve).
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

func guest(name string) apron.AuthParams { return apron.AuthParams{Scheme: "guest", Name: name} }

// signIn connects an Apron client to the gateway's Server, in process, and
// signs it in as a guest.
func (c *testChat) signIn(name string) (*aprontest.Client, apron.User) {
	c.t.Helper()
	client, you := aprontest.SignIn(c.t, c.gateway.Server(), guest(name))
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

// expect waits for the first notification of T that match accepts, any
// when match is nil, and fails when none comes. The frames before it stay
// for later expects.
func expect[T apron.Notification](t *testing.T, c *aprontest.Client, match func(T) bool) T {
	t.Helper()
	n, err := aprontest.Expect(within(t), c, match)
	if err != nil {
		t.Fatalf("no matching %s: %v", n.Method(), err)
	}
	return n
}

// said matches a message whose text contains want.
func said(want string) func(apron.Message) bool {
	return func(m apron.Message) bool { return strings.Contains(m.Body.Text, want) }
}

// post posts a message, failing on an error reply.
func post(t *testing.T, c *aprontest.Client, text string) apron.MessageResult {
	t.Helper()
	result, err := c.Post(within(t), apron.MessageParams{Body: apron.Body{Text: text}})
	if err != nil {
		t.Fatalf("message %q: %v", text, err)
	}
	return result
}

// run runs a command line, failing on an error reply. Its notices stay for
// expect.
func run(t *testing.T, c *aprontest.Client, line string) {
	t.Helper()
	call[apron.CommandResult](t, c, "command", apron.CommandParams{Body: apron.Body{Text: line}})
}

// member waits for a room_update with a membership of the user named name,
// and returns the user.
func member(t *testing.T, c *aprontest.Client, name string, joined bool) apron.User {
	t.Helper()
	var user apron.User
	expect(t, c, func(u apron.RoomUpdate) bool {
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

// roles waits for a user notification that carries userID's roles, as
// role, "you" or "new", and returns them: [] for roles taken away, which a
// decoded object names in Cleared (§3.3.1).
func roles(t *testing.T, c *aprontest.Client, role, userID string) []string {
	t.Helper()
	var got []string
	expect(t, c, func(u apron.UserUpdate) bool {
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
	if you.Name != "ada" || you.Status != apron.StatusOnline {
		t.Fatalf("auth: %+v", you)
	}
	// The others in the room, with their statuses, follow the result
	// (§4.5.4).
	expect(t, ada, func(u apron.UserUpdate) bool { return u.New.Name == "alice" && u.New.Status == apron.StatusOnline })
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
	// (A third line: ssh-chat lets in three in three seconds.)
	alice.say("/me waves")
	got = expect(t, ada, said("waves"))
	if got.From.UserID != aliceID || got.From.Name != "alicia" {
		t.Fatalf("after rename: %+v", got.From)
	}
}

func TestCommandsAndPrivateMessages(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, you := c.signIn("ada")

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
	long := strings.Repeat("x", maxInputLength+1)
	if _, err := ada.Post(within(t), apron.MessageParams{Body: apron.Body{Text: long}}); !errors.Is(err, apron.ErrTooLarge) {
		t.Fatalf("long line: %v", err)
	}

	// Unknown commands fail as ssh-chat says.
	run(t, ada, "/nope")
	expect(t, ada, said("Err:"))

	// me renames through ssh-chat, which normalizes the name.
	me, err := ada.Me(within(t), apron.MeParams{Name: apron.To("Ada L")})
	if err != nil || me.Name != "AdaL" || me.UserID != you.UserID || me.Status != apron.StatusOnline {
		t.Fatalf("me: %+v %v", me, err)
	}
	alice.expect("ada is now known as AdaL")

	// /nick sent as a command updates the connection's identity too.
	run(t, ada, "/nick ada2")
	expect(t, ada, func(u apron.UserUpdate) bool { return u.You.Name == "ada2" })

	// Mentions are written as names for SSH users.
	alice.say("ping")
	aliceID := expect(t, ada, said("ping")).From.UserID
	call[apron.MessageResult](t, ada, "message", apron.MessageParams{Body: apron.Body{Text: "@" + aliceID + " pong", Mentions: []string{aliceID}}})
	alice.expect("ada2: alice pong")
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
	if line := bob.expect("op: "); !strings.Contains(line, "marker") {
		t.Fatalf("bob saw a muted member's message: %q", line)
	}

	// Kicked: the connection closes with an error.
	op.say("/kick ada")
	op.expect("ada was kicked by op")
	f, err := ada.Expect(within(t), func(f aprontest.Frame) bool { return f.Error != nil && f.ID == "" && f.Method == "" })
	if err != nil || !errors.Is(f.Error, apron.ErrDenied) {
		t.Fatalf("no error frame before the kick closed the connection: %v %v", f.Error, err)
	}
	if _, err := ada.Expect(within(t), func(aprontest.Frame) bool { return false }); !errors.Is(err, apron.ErrClosed) {
		t.Fatalf("the connection stayed open after the kick: %v", err)
	}

	// Banned by address: a new Apron client from it is refused. (A client
	// in process has no address: this one comes over the WebSocket.)
	c.auth.BanAddr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1")}, time.Minute)
	banned, err := aprontest.Dial(within(t), c.wsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer banned.Close()
	if _, err := banned.Auth(within(t), guest("ada")); !errors.Is(err, apron.ErrDenied) {
		t.Fatalf("banned client signed in: %v", err)
	}
}

func TestAllowlistKeepsApronOut(t *testing.T) {
	c := newChat(t)
	c.auth.SetAllowlistMode(true)
	if _, err := aprontest.Connect(t, c.gateway.Server()).Auth(within(t), guest("ada")); !errors.Is(err, apron.ErrDenied) {
		t.Fatalf("allowlist: %v", err)
	}
}

func TestRoomsHistoryAndStatus(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	op.say("said before anyone used Apron")

	ada, _ := c.signIn("ada")
	all := call[apron.RoomListResult](t, ada, "room_list", apron.RoomListParams{})
	if !slices.ContainsFunc(append(all.Joined, all.NotJoined...), func(r apron.RoomView) bool { return r.RoomID == DefaultRoom }) {
		t.Fatalf("room_list without the room: %+v", all)
	}

	// The room lists everyone, SSH users too, with their roles and status.
	list := call[apron.RoomListResult](t, ada, "room_list", apron.RoomListParams{Filter: apron.RoomsJoined, Members: true})
	if len(list.Joined) != 1 || list.Joined[0].RoomID != DefaultRoom || list.Joined[0].Title != DefaultRoom || list.Joined[0].LatestLogID == 0 || list.Joined[0].HistoryLogID.Or(0) == 0 {
		t.Fatalf("room_list: %+v", list)
	}
	users := map[string]apron.CurrentUser{}
	for _, u := range list.Users {
		users[u.Name] = u
	}
	if users["op"].Status != apron.StatusOnline || !slices.Equal(users["op"].Roles, []string{"op"}) || users["ada"].UserID == "" {
		t.Fatalf("users: %+v", users)
	}
	opID := users["op"].UserID

	// History has what was said before ada came, with the same message_ids
	// as live delivery.
	op.say("said while ada is here")
	live := expect(t, ada, said("said while ada is here"))
	page := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{RoomID: DefaultRoom})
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

	// Away is a status, both ways; a change carries what changed, and
	// leaves out the name.
	op.say("/away lunch")
	expect(t, ada, func(u apron.UserUpdate) bool {
		return u.New.UserID == opID && u.New.Status == statusAway && u.New.Name == "" && !slices.Contains(u.New.Cleared, "name")
	})
	you, err := ada.Me(within(t), apron.MeParams{Status: apron.To(statusAway)})
	// The result is complete, with roles: [] for a member who is no op
	// (§3.3.1).
	if err != nil || you.Status != "away" || you.Name != "ada" || !slices.Contains(you.Cleared, "roles") {
		t.Fatalf("me status: %+v %v", you, err)
	}
	op.expect("ada has gone away")
	// A status the server does not offer is not an error: the server
	// keeps one it does (§4.5.1), here back from away.
	if you, err := ada.Me(within(t), apron.MeParams{Status: apron.To(apron.StatusDND)}); err != nil || you.Status != apron.StatusOnline {
		t.Fatalf("an unoffered status was kept: %+v %v", you, err)
	}
	// Mutes change nothing here, but are told back (§4.5.3).
	call[apron.OK](t, ada, "status", map[string]any{"mute": true})
	if mute := expect[apron.StatusUpdate](t, ada, nil); mute.Mute != (apron.Mute{State: apron.Muted}) {
		t.Fatalf("status: %+v", mute)
	}

	// room_leave of another user is /kick, for ops only.
	c.ssh("bob")
	kick := apron.RoomLeaveParams{RoomID: DefaultRoom, UserID: member(t, ada, "bob", true).UserID}
	if _, err := ada.Call(within(t), "room_leave", kick); !errors.Is(err, apron.ErrDenied) {
		t.Fatalf("a non-op removed someone: %v", err)
	}
	// The op's fourth line in three seconds, which ssh-chat's SSH input
	// limit would refuse, runs as if typed, past the limit.
	opMember, _ := c.host.MemberByID("op")
	c.host.HandleMsg(message.ParseInput("/op ada", opMember.User))
	expect(t, ada, said("Made op"))
	call[apron.OK](t, ada, "room_leave", kick)
	op.expect("bob was kicked by ada")
	member(t, ada, "bob", false)

	// One room: creating others is refused; leaving it is disconnecting.
	for method, p := range map[string]any{
		"room_set":   map[string]any{"title": "another"},
		"room_leave": apron.RoomLeaveParams{RoomID: DefaultRoom},
	} {
		if _, err := ada.Call(within(t), method, p); !errors.Is(err, apron.ErrDenied) {
			t.Errorf("%s: %v", method, err)
		}
	}
	if _, err := ada.Call(within(t), "room_set", map[string]any{"private": true}); !errors.Is(err, apron.ErrUnsupported) {
		t.Errorf("private room_set: %v", err)
	}
	if _, err := ada.Call(within(t), "room_join", apron.RoomJoinParams{RoomID: "elsewhere"}); !errors.Is(err, apron.ErrInvalidParams) {
		t.Errorf("room_join of another room: %v", err)
	}
	if _, err := ada.Call(within(t), "room_set", map[string]any{"room_id": "elsewhere", "title": "another"}); !errors.Is(err, apron.ErrInvalidParams) {
		t.Errorf("room_set of another room: %v", err)
	}
	call[apron.OK](t, ada, "room_join", apron.RoomJoinParams{RoomID: DefaultRoom})
}

// room_list's room_id overrides parent_room_id (§4.2.1): the room is
// listed whatever parent it names; without room_id, the room's threads,
// which it has none of, are listed for its parent.
func TestRoomListRoomIDOverridesParent(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	if list := call[apron.RoomListResult](t, ada, "room_list", map[string]any{"room_id": DefaultRoom, "parent_room_id": "elsewhere"}); len(list.Joined) != 1 || list.Joined[0].RoomID != DefaultRoom {
		t.Fatalf("room_id with another parent: %+v", list)
	}
	if list := call[apron.RoomListResult](t, ada, "room_list", map[string]any{"parent_room_id": DefaultRoom}); len(list.Joined) != 0 {
		t.Fatalf("the room's threads: %+v", list)
	}
	if _, err := ada.Call(within(t), "room_list", map[string]any{"parent_room_id": "elsewhere"}); !errors.Is(err, apron.ErrInvalidParams) {
		t.Fatalf("another parent: %v", err)
	}
}

// room_list's users are those of the rooms it lists (§4.2.1): none for the
// room's threads, which it has none of, nor for rooms not joined, which
// every connection has joined.
func TestRoomListUsersOfTheRoomsListed(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	for _, params := range []map[string]any{
		{"parent_room_id": DefaultRoom, "members": true},
		{"filter": "not_joined", "members": true},
		{"room_id": DefaultRoom, "filter": "not_joined", "members": true},
	} {
		if list := call[apron.RoomListResult](t, ada, "room_list", params); len(list.Joined) != 0 || len(list.NotJoined) != 0 || len(list.Users) != 0 {
			t.Fatalf("%v: %+v", params, list)
		}
	}
	if list := call[apron.RoomListResult](t, ada, "room_list", map[string]any{"members": true}); len(list.Joined) != 1 || len(list.Users) != 1 {
		t.Fatalf("the room with its members: %+v", list)
	}
}

// A change of the room's topic gives the room a new record, which every
// connection gets as room_update updated, and history still starts at the
// room's creation.
func TestTopicChangeUpdatesRoom(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	before := call[apron.RoomListResult](t, ada, "room_list", apron.RoomListParams{})
	if len(before.Joined) != 1 {
		t.Fatalf("room_list: %+v", before)
	}
	c.host.SetTopic("Deploys today")
	// The gateway sees the change at its next sync, such as a message's.
	post(t, ada, "hi")
	room := expect(t, ada, func(u apron.RoomUpdate) bool { return len(u.Updated) == 1 }).Updated[0]
	if room.Description != "Deploys today" || room.LogID <= before.Joined[0].LogID || room.HistoryLogID != before.Joined[0].HistoryLogID {
		t.Fatalf("updated %+v, before %+v", room, before.Joined[0])
	}
	if after := call[apron.RoomListResult](t, ada, "room_list", apron.RoomListParams{}); after.Joined[0].Description != "Deploys today" || after.Joined[0].LogID != room.LogID {
		t.Fatalf("room_list after: %+v", after)
	}
}

// watched waits until the gateway has recorded the join of the member
// named name, as its watch does while nobody is connected over Apron.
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
	page := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{})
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

// logIDs returns the log_ids of a history result's records, in order.
func logIDs(page apron.HistoryResult) []apron.LogID {
	var ids []apron.LogID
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
	lower := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{}).HistoryLogID
	for i := range 25 {
		post(t, ada, fmt.Sprintf("line %d", i))
	}
	page := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{Limit: 5})
	if !page.More || len(logIDs(page)) != 5 {
		t.Fatalf("a limited page: %+v", page)
	}
	full := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{})
	newLower := full.HistoryLogID
	if newLower <= lower || full.FirstLogID != newLower || len(full.Messages) != 20 {
		t.Fatalf("the log follows ssh-chat's 20-message buffer: lower %s -> %s, first %s, %d messages", lower, newLower, full.FirstLogID, len(full.Messages))
	}
	last := full.Messages[len(full.Messages)-1]
	if last.Body.Text != "line 24" || full.LatestLogID < last.LogID {
		t.Fatalf("latest: %s %+v", full.LatestLogID, last)
	}

	// Paging forward from the start, a few records at a time, gives the
	// whole log once, in order, as one page does.
	var paged []apron.LogID
	p := apron.HistoryParams{After: apron.At(newLower), Limit: 3}
	for {
		next := call[apron.HistoryResult](t, ada, "history", p)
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

// The history buffer drops joins as it fills; before the log loses them,
// it gets a membership record of everyone in the room (§4.3.3).
func TestHistoryKeepsMembersAsTheBufferDrops(t *testing.T) {
	c := newChat(t)
	c.ssh("bob")
	ada, _ := c.signIn("ada")
	member(t, ada, "ada", true)
	for i := range 25 {
		post(t, ada, fmt.Sprintf("line %d", i))
	}
	full := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{})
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

	// The record stays in the log as long as it is newer than the
	// buffer's oldest, and the bound never moves back; once the buffer
	// passes it, another takes its place.
	for i := range 25 {
		post(t, ada, fmt.Sprintf("more %d", i))
		page := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{})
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
	page := call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{})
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

// Taking op away is a change too: clients merge user objects (§3.3.1), so
// it reaches them as roles: [].
func TestOpRemovalReachesClients(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	ada, adaUser := c.signIn("ada")
	bea, _ := c.signIn("bea")
	// The sign-in tells bea of ada complete, with roles: [] (§3.3.1).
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

// Every client gets a user's changes in the order they were made, however
// many goroutines see them: the gateway sends them as it sees them, under
// its lock.
func TestUserUpdatesInOrder(t *testing.T) {
	c := newChat(t)
	c.ssh("bob")
	ada, _ := c.signIn("ada")
	bobID := expect(t, ada, func(u apron.UserUpdate) bool { return u.New.Name == "bob" }).New.UserID
	bob, _ := c.host.MemberByID("bob")

	// bob goes away and comes back, over and over, while connections'
	// deliveries and the watch sync at once.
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

	// Every frame sent before the reply has arrived with it.
	_, before, err := ada.CallFrames(within(t), "history", apron.HistoryParams{Limit: 1})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	var statuses []apron.Status
	for _, f := range before {
		var u apron.UserUpdate
		if f.Method == "user" && f.Decode(&u) == nil && u.New.UserID == bobID && (u.New.Status != "" || slices.Contains(u.New.Cleared, "status")) {
			statuses = append(statuses, u.New.Status)
		}
	}
	// Each change is sent once, so the statuses alternate, and the last is
	// bob's.
	for i, status := range statuses {
		if i > 0 && status == statuses[i-1] {
			t.Fatalf("bob's statuses out of order: %v", statuses)
		}
	}
	if len(statuses) == 0 || statuses[len(statuses)-1] != apron.StatusOnline {
		t.Fatalf("bob's statuses end wrong: %v", statuses)
	}
}

// A connection is signed in as its auth result is queued, so a change made
// while the sign-in finishes reaches it, after the result (§3.2.2).
func TestSignInSeesChangesMadeDuringAuth(t *testing.T) {
	c := newChat(t)
	c.sshOp("op")
	c.gateway.afterAuth = func(*server.Conn) {
		member, _ := c.host.MemberByID("op")
		member.SetOp(false)
		c.gateway.mu.Lock()
		c.gateway.syncLocked()
		c.gateway.mu.Unlock()
	}
	ada, _ := c.signIn("ada")
	opUser := expect(t, ada, func(u apron.UserUpdate) bool { return u.New.Name == "op" }).New
	if !slices.Equal(opUser.Roles, []string{"op"}) {
		t.Fatalf("op as of the sign-in: %+v", opUser)
	}
	if update := roles(t, ada, "new", opUser.UserID); len(update) != 0 {
		t.Fatalf("the change made during auth: roles %s", update)
	}
}

// A message reaches every Apron member's connection before its poster has
// the result, though the room hands it to the members' queues, which
// goroutines deliver later: what a member asks once the poster has told it
// of the message, such as for the history, comes after the message (§1,
// §3.5.3).
func TestMessageReachesOthersBeforeItsResult(t *testing.T) {
	c := newChat(t)
	// Bob's copy is held up, as on a busy machine, until a moment after the
	// message is posted.
	var bobID atomic.Value
	release := make(chan struct{})
	c.gateway.beforeDeliver = func(conn *server.Conn, m message.Message) {
		if p, ok := m.(message.PublicMsg); ok && p.Body() == "held up" && conn.UserID() == bobID.Load() {
			<-release
		}
	}
	ada, _ := c.signIn("ada")
	bob, bobUser := c.signIn("bob")
	bobID.Store(bobUser.UserID)
	time.AfterFunc(200*time.Millisecond, func() { close(release) })
	if _, err := ada.Post(within(t), apron.MessageParams{RoomID: DefaultRoom, Body: apron.Body{Text: "held up"}}); err != nil {
		t.Fatal(err)
	}
	_, before, err := bob.CallFrames(within(t), "me", apron.MeParams{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(before, func(f aprontest.Frame) bool {
		var m apron.Message
		return f.Method == "message" && f.Decode(&m) == nil && said("held up")(m)
	}) {
		t.Fatal("bob's reply came before the message whose result ada had")
	}
}

// The room's goroutines may hand two messages to a member in another order
// than they entered the history buffer, as when two are posted at once:
// each adds its message to the buffer and then hands it to the members.
// They still arrive in log order, once each (§3.5.3).
func TestMessagesArriveInLogOrder(t *testing.T) {
	c := newChat(t)
	c.signIn("ada")
	bob, _ := c.signIn("bob")
	sender, _ := c.host.MemberByID("ada")
	member, _ := c.host.MemberByID("bob")
	first, second := message.NewPublicMsg("first", sender.User), message.NewPublicMsg("second", sender.User)
	// What two posts' goroutines do, interleaved: both add their message,
	// and the second's hands it out first.
	c.host.HistoryBuffer().Add(first)
	c.host.HistoryBuffer().Add(second)
	member.User.Send(second)
	member.User.Send(first)
	member.User.Send(message.NewPublicMsg("third", sender.User))
	var got []string
	for len(got) == 0 || got[len(got)-1] != "third" {
		got = append(got, expect[apron.Message](t, bob, nil).Body.Text)
	}
	if want := []string{"first", "second", "third"}; !slices.Equal(got, want) {
		t.Fatalf("bob's messages: %q, want %q", got, want)
	}
}

// A guest who cannot join, as when the name and the guest name are both
// taken, gets the error as the auth reply, and nothing of the sign-in: the
// connection stays open for another try.
func TestFailedJoinLeavesTheConnectionOpen(t *testing.T) {
	c := newChat(t)
	c.host.SetMotd("welcome")
	c.ssh("ada")
	c.ssh("Guest1")

	ada := aprontest.Connect(t, c.gateway.Server())
	if _, err := ada.Auth(within(t), guest("ada")); !errors.Is(err, apron.ErrDenied) {
		t.Fatalf("auth with both names taken: %v", err)
	}
	// Nothing the failed sign-in sent goes out: not the welcome, not the
	// history; a request before sign-in is refused.
	if _, err := ada.Call(within(t), "history", apron.HistoryParams{}); !errors.As(err, new(*apron.Error)) {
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

// Any web app may connect, as one without an origin does.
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

// commandList returns the commands ext:command_list lists, and their names.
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

	// The commands of ssh-chat's /help, with its usage and help, op
	// commands only for ops.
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

	// /help is ssh-chat's, and commands it does not list still run.
	run(t, ada, "/help")
	expect(t, ada, said("Operator commands"))
	run(t, ada, "/me waves")
	op.expect("ada waves")

	// An op command is ssh-chat's to refuse, as over SSH.
	bea, _ := c.signIn("bea")
	run(t, bea, "/kick ada")
	expect(t, bea, said("must be op"))

	// Every command line is checked as a line of input.
	if _, err := ada.Command(within(t), "", "/msg op "+strings.Repeat("x", maxInputLength)); !errors.Is(err, apron.ErrTooLarge) {
		t.Fatalf("long command: %v", err)
	}
	if _, err := ada.Command(within(t), "elsewhere", "/names"); !errors.Is(err, apron.ErrInvalidParams) {
		t.Fatalf("another room: %v", err)
	}
}

// A bot of apron/bot runs on the gateway as a member of the room, on a
// Local connection: it sees what SSH users say, and they see its replies.
func TestBot(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, _ := c.signIn("ada")

	heard := make(chan apron.Message, 10)
	echo, err := bot.Start(c.gateway.Server().Dialer(server.LocalOptions{User: apron.User{UserID: "echo", Name: "echo"}}), bot.Options{
		OnMessage: func(ctx context.Context, b *bot.Bot, m apron.Message) {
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
	var m apron.Message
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

	// A Local connection's commands are ssh-chat's, with their replies
	// before the result; ssh-chat knows it as a local Apron client. A bot
	// is handed them on a goroutine of its own, maybe after the result.
	notices := make(chan string, 10)
	probe, err := bot.Start(c.gateway.Server().Dialer(server.LocalOptions{User: apron.User{UserID: "probe", Name: "probe"}}), bot.Options{
		OnMessage: func(_ context.Context, _ *bot.Bot, m apron.Message) {
			if m.From.UserID == apron.PrivateIdentity.UserID {
				notices <- m.Body.Text
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Command(within(t), apron.CommandParams{Body: apron.Body{Text: "/whois echo"}}); err != nil {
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

	// A Local connection gets a user_id of the gateway's, and a guest's
	// name when its name is taken.
	twin, err := c.gateway.Server().Local(server.LocalOptions{User: apron.User{UserID: "echo", Name: "echo"}})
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

// TestRateLimited checks that a member over ssh-chat's input limit is
// told to retry after the limiter's window, in seconds.
func TestRateLimited(t *testing.T) {
	c := newChat(t)
	c.gateway.limiter = func() rateio.Limiter { return rateio.NewSimpleLimiter(1, time.Minute) }
	ada, _ := c.signIn("ada")
	post(t, ada, "one")
	_, err := ada.Post(within(t), apron.MessageParams{Body: apron.Body{Text: "two"}})
	if !errors.Is(err, apron.ErrRetryAfter) {
		t.Fatalf("over the limit: %v, want retry_after", err)
	}
	if delay, _ := apron.RetryDelay(err); delay != 3*time.Second {
		t.Errorf("retry_after: %s (%v), want 3s", delay, err)
	}
}

// A linked server's users share a rate with their link, so that one link
// can't flood the room under many names; the room is told, once a while,
// that it is throttled.
func TestLinkRateLimited(t *testing.T) {
	c := newChat(t)
	c.gateway.linkLimiter = func() rateio.Limiter { return rateio.NewSimpleLimiter(2, time.Minute) }
	ada := c.ssh("ada")
	link := aprontest.Connect(t, c.gateway.Server())
	if _, err := link.Auth(within(t), apron.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	postAs := func(user string) error {
		_, err := aprontest.Call[apron.MessageResult](within(t), link, "message", map[string]any{
			"room_id": DefaultRoom, "body": map[string]string{"text": "hi from " + user},
			"ext": map[string]any{"remote": map[string]string{"user_id": user}},
		})
		return err
	}
	for _, user := range []string{"bob", "carol"} {
		if err := postAs(user); err != nil {
			t.Fatalf("%s: %v", user, err)
		}
	}
	// A third name is the same link, over its rate.
	if err := postAs("dave"); !errors.Is(err, apron.ErrRetryAfter) {
		t.Fatalf("over the link's limit: %v, want retry_after", err)
	}
	ada.expect("Messages from mirror.example are being throttled")
	if err := postAs("erin"); !errors.Is(err, apron.ErrRetryAfter) {
		t.Fatalf("over the link's limit again: %v, want retry_after", err)
	}
	// Once a while: an SSH user's message comes next, with no second
	// notice before it.
	ada.say("still here")
	if line := ada.expect("still here"); strings.Contains(line, "throttled") {
		t.Errorf("told twice: %q", line)
	}
	// Other members keep their own rates.
	ben, _ := c.signIn("ben")
	post(t, ben, "unaffected")
}

// A message of several lines is posted whole or refused: a line too long
// refuses it before any is posted, and it counts once against the rate,
// so one of more lines than the rate allows at once is posted.
func TestMessagePostedWholeOrRefused(t *testing.T) {
	c := newChat(t)
	c.gateway.limiter = func() rateio.Limiter { return rateio.NewSimpleLimiter(3, time.Minute) }
	ada, you := c.signIn("ada")
	bob := c.ssh("bob")
	long := strings.Repeat("x", maxInputLength+1)
	if _, err := ada.Post(within(t), apron.MessageParams{Body: apron.Body{Text: "first\n" + long}}); !errors.Is(err, apron.ErrTooLarge) {
		t.Fatalf("a message with a line too long: %v", err)
	}
	post(t, ada, "one\ntwo\nthree\nfour\nfive") // Five lines at a rate of three.
	for _, line := range []string{"one", "two", "three", "four", "five"} {
		bob.expect(line)
	}
	// "first" was never posted: the room's history has the five lines only.
	var texts []string
	for _, m := range call[apron.HistoryResult](t, ada, "history", apron.HistoryParams{RoomID: DefaultRoom}).Messages {
		if m.From.UserID == you.UserID {
			texts = append(texts, m.Body.Text)
		}
	}
	if strings.Join(texts, ",") != "one,two,three,four,five" {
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

// A user_id is never given to another person, after a restart too, which
// mirrors would take for the same person: an SSH user with a key has the
// key's, on every connection and every run, and anyone else a random one.
func TestUserIDs(t *testing.T) {
	aliceKey, bobKey := newKey(t), newKey(t)
	form := regexp.MustCompile(`^u[a-z2-7]{16}$`)
	seen := map[string]string{}
	// give records the user_id of a member, which must be new but for the
	// same key's.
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
	// A second connection with alice's key, while she is in the room, is
	// another member, with a user_id of its own.
	c.sshWith("twin", sshd.NewClientConfigWithKey("twin", aliceKey))
	give("twin", c.userID("twin"))

	// alice comes back after she left, while her messages are still in the
	// log, as the same user.
	watcher := c.ssh("watcher")
	alice.say("hello")
	watcher.expect("alice: hello")
	alice.say("/exit")
	watcher.expect("alice left")
	c.sshWith("alice", sshd.NewClientConfigWithKey("alice", aliceKey))
	if id := c.userID("alice"); id != aliceID {
		t.Errorf("alice came back as %s, was %s", id, aliceID)
	}

	// After a restart, the same keys give the same user_ids, and nobody
	// else gets one given before.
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

// A mention is rewritten as the member's name only where it is the whole
// user_id: @u1 is not the start of @u10, and an ID ends with a letter, a
// digit, or _ (Appendix A.3).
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

// A message's record keeps its text as written, with the users it
// mentions in body.mentions, while SSH users read each mention as the
// member's name: a remote author's as written on its server (ext:remote),
// and an SSH user's mention of a member is @ and the member's name.
func TestMentions(t *testing.T) {
	c := newChat(t)
	alice := c.ssh("alice")
	ada, adaUser := c.signIn("ada")
	gina, ginaUser := c.signIn("gina")
	aliceID := c.userID("alice")
	record := func(want string) apron.Body {
		t.Helper()
		return expect(t, gina, said(want)).Body
	}
	check := func(got apron.Body, text string, mentions ...string) {
		t.Helper()
		if got.Text != text || !slices.Equal(got.Mentions, mentions) {
			t.Errorf("body %+v, want %q mentioning %q", got, text, mentions)
		}
	}

	// An Apron client's mention.
	call[apron.MessageResult](t, ada, "message", apron.MessageParams{Body: apron.Body{Text: "@" + aliceID + " pong", Mentions: []string{aliceID}}})
	alice.expect("ada: alice pong")
	check(record("pong"), "@"+aliceID+" pong", aliceID)

	// Each line's record mentions those it shows; the first, those none
	// shows.
	call[apron.MessageResult](t, ada, "message", apron.MessageParams{Body: apron.Body{Text: "first\n@" + aliceID + " second", Mentions: []string{aliceID, ginaUser.UserID}}})
	alice.expect("ada: alice second")
	check(record("first"), "first", ginaUser.UserID)
	check(record("second"), "@"+aliceID+" second", aliceID)

	// A remote author's text reads as its server wrote it: @x is its user,
	// and @y@h this server's y, where mentions lists y.
	link := aprontest.Connect(t, c.gateway.Server())
	if _, err := link.Auth(within(t), apron.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	as := func(user, text string, mentions ...string) {
		t.Helper()
		call[apron.MessageResult](t, link, "message", map[string]any{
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
	for _, m := range call[apron.HistoryResult](t, gina, "history", apron.HistoryParams{RoomID: DefaultRoom}).Messages {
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

// What the gateway keeps for a message's record goes with a message the
// room drops, as a muted remote user's, which it sends nobody.
func TestDroppedMessageKeepsNothing(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := aprontest.Connect(t, c.gateway.Server())
	if _, err := link.Auth(within(t), apron.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	say := func(text string) {
		t.Helper()
		call[apron.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": text}, "ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}})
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

// A browser that opens the chat's address, the root, goes to Apron's link
// page with it, where it chooses an app; other paths are not found.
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

// testMirror is the server that newChat's gateway shares the room with,
// which signs in with the token "secret".
const testMirror = "wss://mirror.example"

// A linked server's link is sent the room's records, and its users chat
// with SSH users as remote users, whose records carry ext.remote.
func TestLink(t *testing.T) {
	c := newChat(t)
	ada := c.ssh("ada")
	link := aprontest.Connect(t, c.gateway.Server())
	result, err := link.Auth(within(t), apron.AuthParams{Scheme: "token", Token: "secret"})
	if r, _ := remote.Of(result.You.Ext); err != nil || r.Server != testMirror {
		t.Fatalf("link sign-in: %+v, %v", result.You, err)
	}
	// The link is named by its server alone, and the room's record lists
	// it.
	ada.expect("@mirror.example joined")
	listed := call[apron.RoomListResult](t, link, "room_list", map[string]any{"room_id": DefaultRoom, "members": true})
	if len(listed.Joined) != 1 || !slices.Equal(remote.Links(listed.Joined[0].Ext), []string{testMirror}) {
		t.Fatalf("the link's room_list: %+v", listed)
	}

	actAs := map[string]any{"remote": map[string]string{"user_id": "bob"}}
	call[apron.CurrentUser](t, link, "me", map[string]any{"name": "bob", "ext": actAs})
	call[apron.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": "hello from the mirror"}, "ext": actAs})
	// To SSH users, a remote user's name ends with @ and its server's
	// host, which only the server gives; its user object keeps the name
	// its server gave, and ext.remote says where it is from, as on its
	// messages.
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
	page := call[apron.HistoryResult](t, link, "history", map[string]any{"limit": 100})
	found := false
	for _, m := range page.Messages {
		r, _ := remote.Of(m.From.Ext)
		found = found || m.Body.Text == "hello from the mirror" && r.UserID == "bob"
	}
	if !found {
		t.Errorf("history without room_id lacks bob's message: %+v", page.Messages)
	}
	// Records keep ext.remote on the link's and remote users' objects.
	for _, membership := range page.Memberships {
		for _, member := range membership.Members {
			id := member.User.UserID
			if _, ok := remote.Of(member.User.Ext); ok != (id == "mirror.example" || strings.Contains(id, "@")) {
				t.Errorf("membership of %+v", member.User)
			}
		}
	}

	// A rename keeps it, and a private message does not reach a remote
	// user, which its sender is told.
	call[apron.CurrentUser](t, link, "me", map[string]any{"name": "robert", "ext": actAs})
	ada.expect("bob@mirror.example is now known as robert@mirror.example")
	ada.say("/msg robert@mirror.example psst")
	ada.expect("robert@mirror.example is on another server")

	// bob leaving the room ends bob's connection, which SSH users see.
	call[apron.OK](t, link, "room_leave", map[string]any{"room_id": DefaultRoom, "ext": actAs})
	ada.expect("robert@mirror.example left")
}

// A linked server's user is a virtual member, sent nothing: an op's /kick
// ends its connection all the same, and the link's next request as it
// joins it again.
func TestLinkKick(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := aprontest.Connect(t, c.gateway.Server())
	if _, err := link.Auth(within(t), apron.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	say := func(text string) {
		t.Helper()
		call[apron.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": text}, "ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}})
	}
	say("hello")
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: hello")
	c.gateway.mu.Lock()
	bob := c.gateway.users["bob@mirror.example"]
	c.gateway.mu.Unlock()
	if bob == nil || !bob.Virtual() {
		t.Fatalf("bob is %v, want a virtual member", bob)
	}
	op.say("/kick bob@mirror.example")
	op.expectEach("bob@mirror.example was kicked by op", "bob@mirror.example left")
	say("back")
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: back")

	// Kicking the link itself, named by its server alone, ends its remote
	// users too: they leave with it.
	op.say("/kick @mirror.example")
	op.expectEach("@mirror.example was kicked by op", "bob@mirror.example left")
}

// A linked server's user that comes back is a member of its own, with the
// same user_id: the first one's leaving the log forgets neither the
// user_id's member nor the requests kept of it (§1.2).
func TestLinkUserComesBack(t *testing.T) {
	c := newChat(t)
	op := c.sshOp("op")
	link := aprontest.Connect(t, c.gateway.Server())
	if _, err := link.Auth(within(t), apron.AuthParams{Scheme: "token", Token: "secret"}); err != nil {
		t.Fatal(err)
	}
	as := func(user string) map[string]any { return map[string]any{"remote": map[string]string{"user_id": user}} }
	call[apron.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": "hello"}, "ext": as("bob")})
	op.expectEach("bob@mirror.example joined", "bob@mirror.example: hello")
	call[apron.OK](t, link, "room_leave", map[string]any{"room_id": DefaultRoom, "ext": as("bob")})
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
	// The first bob's hello leaves the log.
	for i := range 25 {
		call[apron.MessageResult](t, link, "message", map[string]any{"room_id": DefaultRoom, "body": map[string]string{"text": fmt.Sprint("filler ", i)}, "ext": as("carol")})
	}
	op.expect("carol@mirror.example: filler 24")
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
