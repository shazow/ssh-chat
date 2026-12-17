package sanitize

import "testing"

func TestName(t *testing.T) {
	for in, want := range map[string]string{
		"alice":                 "alice",
		"eve@remote.example":    "everemote.exampl", // '@' is the server's alone.
		"a b!c":                 "abc",
		"averyveryverylongname": "averyveryverylon",
	} {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}
