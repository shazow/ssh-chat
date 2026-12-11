package sshd

import (
	"bytes"
	"io"
	"testing"

	"github.com/shazow/ssh-chat/sshd/terminal"
)

type fakeChannel struct {
	io.Reader
	io.Writer
}

func TestInputFilter(t *testing.T) {
	in := bytes.NewBufferString("a\x03b\nc\r\n\x03\nd\r")
	term := terminal.NewTerminal(inputFilter{fakeChannel{in, io.Discard}}, "")

	for _, want := range []string{"abc", "d"} {
		line, err := term.ReadLine()
		if err != nil {
			t.Fatalf("ReadLine() error: %v", err)
		}
		if line != want {
			t.Errorf("ReadLine() = %q, want %q", line, want)
		}
	}
	if _, err := term.ReadLine(); err != io.EOF {
		t.Errorf("ReadLine() error = %v, want io.EOF", err)
	}
}
