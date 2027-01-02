package message

import "testing"

func TestMessage(t *testing.T) {
	var expected, actual string

	expected = " * foo"
	actual = NewAnnounceMsg("foo").String()
	if actual != expected {
		t.Errorf("Got: `%s`; Expected: `%s`", actual, expected)
	}

	u := NewUser(SimpleID("foo"))
	expected = "foo: hello"
	actual = NewPublicMsg("hello", u).String()
	if actual != expected {
		t.Errorf("Got: `%s`; Expected: `%s`", actual, expected)
	}

	expected = "** foo sighs."
	actual = NewEmoteMsg("sighs.", u).String()
	if actual != expected {
		t.Errorf("Got: `%s`; Expected: `%s`", actual, expected)
	}

	expected = "-> hello"
	actual = NewSystemMsg("hello", u).String()
	if actual != expected {
		t.Errorf("Got: `%s`; Expected: `%s`", actual, expected)
	}

	expected = "[PM from foo] hello"
	actual = NewPrivateMsg("hello", u, u).String()
	if actual != expected {
		t.Errorf("Got: `%s`; Expected: `%s`", actual, expected)
	}
}

type prefixedID struct{ SimpleID }

func (i prefixedID) Name() string {
	return "⭐ " + i.ID()
}

func TestPrivateMsgRenderTheme(t *testing.T) {
	from := NewUser(prefixedID{SimpleID("alice")})
	to := NewUser(SimpleID("bob"))
	msg := NewPrivateMsg("hello", from, to)

	for _, tt := range []struct {
		name  string
		theme *Theme
		want  string
	}{
		{"no theme", nil, "[PM from alice] hello"},
		{"mono", MonoTheme, "[PM from alice] hello"},
		{"colors", DefaultTheme, DefaultTheme.ColorPM("[PM from ⭐ alice] hello")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := msg.Render(tt.theme); got != tt.want {
				t.Errorf("Got: %q; Expected: %q", got, tt.want)
			}
		})
	}
}

// TODO: Add theme rendering tests
