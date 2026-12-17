package sanitize

import "regexp"

var (
	reStripName = regexp.MustCompile("[^\\w.-]")
	reStripData = regexp.MustCompile("[^[:ascii:]]|[[:cntrl:]]")
)

const maxLength = 16

// Name returns a name with only allowed characters and a reasonable length.
// It never keeps '@', which only the server puts in a name, such as for a
// user of another server (bob@example.com), so that nobody can choose a
// name that looks like one.
func Name(s string) string {
	s = reStripName.ReplaceAllString(s, "")
	nameLength := maxLength
	if len(s) <= maxLength {
		nameLength = len(s)
	}
	s = s[:nameLength]
	return s
}

// Data returns a string with only allowed characters for client-provided metadata inputs.
func Data(s string, maxlen int) string {
	if len(s) > maxlen {
		s = s[:maxlen]
	}
	return reStripData.ReplaceAllString(s, "")
}
