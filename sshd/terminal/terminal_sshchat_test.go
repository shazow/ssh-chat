package terminal

import (
	"bytes"
	"io"
	"testing"
	"time"
)

func TestReadLineFullBuffer(t *testing.T) {
	// An unterminated escape sequence longer than the input buffer used to
	// spin forever on zero-length reads.
	c := &MockTerminal{
		toSend:       append([]byte{keyEscape}, bytes.Repeat([]byte("1"), 300)...),
		bytesPerRead: 64,
	}
	term := NewTerminal(c, "")

	done := make(chan error, 1)
	go func() {
		_, err := term.ReadLine()
		done <- err
	}()

	select {
	case err := <-done:
		if err != io.ErrShortBuffer {
			t.Fatalf("ReadLine() error = %v, want %v", err, io.ErrShortBuffer)
		}
	case <-time.After(time.Second):
		t.Fatal("ReadLine() did not return")
	}
}

func TestAltWordKeys(t *testing.T) {
	tests := []struct {
		in   string
		line string
	}{
		{"ab cd\x1bbX\r", "ab Xcd"},                 // Alt-B
		{"ab cd ef\x1bb\x1bb\x1bfX\r", "ab cd Xef"}, // Alt-B, Alt-B, Alt-F
	}
	for i, test := range tests {
		for j := 1; j < len(test.in); j++ {
			c := &MockTerminal{toSend: []byte(test.in), bytesPerRead: j}
			line, err := NewTerminal(c, "> ").ReadLine()
			if err != nil || line != test.line {
				t.Errorf("test %d (%d bytes per read): ReadLine() = %q, %v; want %q", i, j, line, err, test.line)
				break
			}
		}
	}
}

func TestEnterClear(t *testing.T) {
	c := &MockTerminal{toSend: []byte("hi\r"), bytesPerRead: 1}
	term := NewTerminal(c, "> ")
	term.SetEnterClear(true)
	line, err := term.ReadLine()
	if err != nil || line != "hi" {
		t.Fatalf("ReadLine() = %q, %v; want %q", line, err, "hi")
	}
	if want := "> hi\x1b[2K\x1b[J"; string(c.received) != want {
		t.Errorf("output = %q, want %q", c.received, want)
	}
}

func TestVisualLength(t *testing.T) {
	tests := []struct {
		input string
		want  int
	}{
		{"hello world", 11},
		{"babalala", 8},
		{"端子", 4},
		{"を搭載", 6},
		{"baba端子lalaを搭載", 18},
	}
	for _, test := range tests {
		if got := visualLength([]rune(test.input)); got != test.want {
			t.Errorf("visualLength(%q) = %d, want %d", test.input, got, test.want)
		}
	}
}
