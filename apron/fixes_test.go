package apron

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shazow/rateio"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
)

// room_list's room_id overrides parent_room_id (§4.2.1): the room is
// listed whatever parent it names; without room_id, the room's threads,
// which it has none of, are listed for its parent.
func TestRoomListRoomIDOverridesParent(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	ctx := within(t)
	list, err := aprontest.Call[apron.RoomListResult](ctx, ada, "room_list", map[string]any{"room_id": DefaultRoom, "parent_room_id": "elsewhere"})
	if err != nil || len(list.Joined) != 1 || list.Joined[0].RoomID != DefaultRoom {
		t.Fatalf("room_id with another parent: %+v, %v", list, err)
	}
	list, err = aprontest.Call[apron.RoomListResult](ctx, ada, "room_list", map[string]any{"parent_room_id": DefaultRoom})
	if err != nil || len(list.Joined) != 0 {
		t.Fatalf("the room's threads: %+v, %v", list, err)
	}
	if _, err := aprontest.Call[apron.RoomListResult](ctx, ada, "room_list", map[string]any{"parent_room_id": "elsewhere"}); !errors.Is(err, apron.ErrInvalidParams) {
		t.Fatalf("another parent: %v", err)
	}
}

// room_list's users are those of the rooms it lists (§4.2.1): none for the
// room's threads, which it has none of, nor for rooms not joined, which
// every connection has joined.
func TestRoomListUsersOfTheRoomsListed(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	ctx := within(t)
	for _, params := range []map[string]any{
		{"parent_room_id": DefaultRoom, "members": true},
		{"filter": "not_joined", "members": true},
		{"room_id": DefaultRoom, "filter": "not_joined", "members": true},
	} {
		list, err := aprontest.Call[apron.RoomListResult](ctx, ada, "room_list", params)
		if err != nil || len(list.Joined) != 0 || len(list.NotJoined) != 0 || len(list.Users) != 0 {
			t.Fatalf("%v: %+v, %v", params, list, err)
		}
	}
	list, err := aprontest.Call[apron.RoomListResult](ctx, ada, "room_list", map[string]any{"members": true})
	if err != nil || len(list.Joined) != 1 || len(list.Users) != 1 {
		t.Fatalf("the room with its members: %+v, %v", list, err)
	}
}

// A message of several lines is posted whole or refused: a line too long
// refuses it before any is posted, and it counts once against the rate,
// so one of more lines than the rate allows at once is posted.
func TestMessagePostedWholeOrRefused(t *testing.T) {
	c := newChat(t)
	c.gateway.limiter = func() rateio.Limiter { return rateio.NewSimpleLimiter(3, time.Minute) }
	ada, you := c.signIn("ada")
	bob := c.ssh("bob", nil)
	bob.expect("ada joined")
	ctx := within(t)
	long := strings.Repeat("x", maxInputLength+1)
	if _, err := ada.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "first\n" + long}}); !errors.Is(err, apron.ErrTooLarge) {
		t.Fatalf("a message with a line too long: %v", err)
	}
	if _, err := ada.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "one\ntwo\nthree\nfour\nfive"}}); err != nil {
		t.Fatalf("five lines at a rate of three: %v", err)
	}
	for _, line := range []string{"one", "two", "three", "four", "five"} {
		bob.expect(line)
	}
	// "first" was never posted: the room's history has the five lines only.
	history, err := aprontest.Call[apron.HistoryResult](ctx, ada, "history", map[string]any{"room_id": DefaultRoom})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, m := range history.Messages {
		if m.From.UserID == you.UserID {
			texts = append(texts, m.Body.Text)
		}
	}
	if strings.Join(texts, ",") != "one,two,three,four,five" {
		t.Fatalf("ada's messages in history: %q", texts)
	}
}

// A change of the room's topic gives the room a new record, which every
// connection gets as room_update updated, and history still starts at the
// room's creation.
func TestTopicChangeUpdatesRoom(t *testing.T) {
	c := newChat(t)
	ada, _ := c.signIn("ada")
	ctx := within(t)
	before, err := aprontest.Call[apron.RoomListResult](ctx, ada, "room_list", map[string]any{})
	if err != nil || len(before.Joined) != 1 {
		t.Fatalf("room_list: %+v, %v", before, err)
	}
	c.host.SetTopic("Deploys today")
	// The gateway sees the change at its next sync, such as a message.
	if _, err := ada.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	update, err := aprontest.Expect(ctx, ada, func(u apron.RoomUpdate) bool { return len(u.Updated) == 1 })
	if err != nil {
		t.Fatalf("no room_update: %v", err)
	}
	room := update.Updated[0]
	if room.Description != "Deploys today" || room.LogID <= before.Joined[0].LogID || room.HistoryLogID != before.Joined[0].HistoryLogID {
		t.Fatalf("updated %+v, before %+v", room, before.Joined[0])
	}
	after, err := aprontest.Call[apron.RoomListResult](ctx, ada, "room_list", map[string]any{})
	if err != nil || after.Joined[0].Description != "Deploys today" || after.Joined[0].LogID != room.LogID {
		t.Fatalf("room_list after: %+v, %v", after, err)
	}
}
