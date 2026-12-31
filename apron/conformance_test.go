package apron

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron/conformance"
)

// Checks that need more than ssh-chat allows, such as a long history, warn
// instead of failing.
func TestConformance(t *testing.T) {
	c := newChat(t)
	conformance.Run(t, conformance.Config{Server: c.gateway.server})
}
