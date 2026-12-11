package terminal

// ssh-chat changes to upstream golang.org/x/term (see NOTICE for the version).
//
// terminal.go is upstream with the package renamed and a few hooks into this
// file; every inline change there is marked with an "ssh-chat:" comment, so
// rebasing is: copy upstream terminal.go, re-add the marked lines.

import "golang.org/x/text/width"

// SetEnterClear sets whether the input line should be cleared or echoed on
// enter. Clearing is useful for replacing the input with something else
// without echoing it.
func (t *Terminal) SetEnterClear(on bool) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.enterClear = on
}

// clearOnEnter handles Enter when enterClear is set: it erases the input
// (including wrapped lines) instead of echoing a newline, and returns the line.
// The cursor position is left as is, since Write clears back to the start of
// the prompt before printing (adjusting it here caused #316).
func (t *Terminal) clearOnEnter() string {
	line := string(t.line)
	t.queue([]rune{
		keyEscape, '[', '2', 'K', // Clear whole line
		keyEscape, '[', 'J', // Clear screen below (for any wrapped lines)
	})
	t.line = t.line[:0]
	t.pos = 0
	t.maxLine = 0
	return line
}

// bytesToReadlineKey maps readline's ESC b / ESC f to word movement. Upstream
// only handles the ESC [1;3D / ESC [1;3C form of Alt-Left/Alt-Right.
func bytesToReadlineKey(b []byte, pasteActive bool) (rune, []byte, bool) {
	if pasteActive || len(b) < 2 || b[0] != keyEscape {
		return 0, b, false
	}
	switch b[1] {
	case 'b':
		return keyAltLeft, b[2:], true
	case 'f':
		return keyAltRight, b[2:], true
	}
	return 0, b, false
}

// extraWidth returns the cells r takes beyond the one visualLength already
// counts: 1 for East Asian wide and fullwidth runes, 0 otherwise.
func extraWidth(r rune) int {
	switch width.LookupRune(r).Kind() {
	case width.EastAsianFullwidth, width.EastAsianWide:
		return 1
	}
	return 0
}

// visualPos returns the number of cells the line takes up to pos, clamping pos
// to the line length.
func (t *Terminal) visualPos(pos int) int {
	if pos > len(t.line) {
		pos = len(t.line)
	}
	return visualLength(t.line[:pos])
}
