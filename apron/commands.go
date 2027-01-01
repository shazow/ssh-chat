package apron

import (
	"cmp"
	"context"
	"slices"
	"strings"

	protocol "github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/apron/server/commands"

	"github.com/shazow/ssh-chat/chat"
)

// newRouter returns a Router that lists the commands of ssh-chat's /help,
// and runs every command line as if typed over SSH, for ssh-chat to check.
func (g *Gateway) newRouter(registry chat.Commands) *commands.Router {
	r := &commands.Router{Before: g.checkCommand, Fallback: g.forward, SkipChecks: commands.CheckAll}
	r.MustAdd(commands.Command{
		Name:  "help",
		Forms: []commands.Form{{Help: "List the commands.", Group: commandlist.GroupAll}},
		Run:   g.forward,
	})
	var listed []*chat.Command
	for prefix, cmd := range registry {
		// Like /help, leave out aliases and commands without help.
		if prefix == cmd.Prefix && cmd.Help != "" && prefix != "/help" {
			listed = append(listed, cmd)
		}
	}
	slices.SortFunc(listed, func(a, b *chat.Command) int { return cmp.Compare(a.Prefix, b.Prefix) })
	for _, cmd := range listed {
		form := commands.Form{
			Hint:  strings.TrimSpace(cmd.PrefixHelp),
			Help:  cmd.Help,
			Group: commandlist.GroupAll,
		}
		if strings.Contains(cmd.PrefixHelp, "USER") {
			form.Uses = []string{commandlist.FieldMentions}
		}
		if cmd.Op {
			form.Group = commandlist.GroupAdmin
			form.May = g.isOp
		}
		if err := r.Add(commands.Command{
			Name:  strings.TrimPrefix(cmd.Prefix, "/"),
			Forms: []commands.Form{form},
			Run:   g.forward,
		}); err != nil {
			continue // Unlisted, but still runs.
		}
	}
	return r
}

// isOp returns whether the connection's member is an op, to list op
// commands.
func (g *Gateway) isOp(_ context.Context, c *server.Conn, _ string) bool {
	s, ok := c.Data().(*session)
	return ok && g.host.IsOp(s.user)
}

// checkCommand checks a command line as a line of input, and keeps it in the
// call's Data with mentions written as IDs.
func (g *Gateway) checkCommand(_ context.Context, call *commands.Call) error {
	s, _ := call.Conn.Data().(*session)
	text := strings.TrimSpace(call.Params.Body.Text)
	if strings.ContainsAny(text, "\r\n") {
		return protocol.InvalidParams("A command is one line")
	}
	if err := checkLine(text); err != nil {
		return err
	}
	if err := checkMentions(call.Params.Body); err != nil {
		return err
	}
	if err := g.checkRate(s, 1); err != nil {
		return err
	}
	text = g.commandText(s, protocol.Body{Text: text, Mentions: call.Params.Body.Mentions})
	call.Data = text
	_, call.Args, _ = commands.Parse(text)
	return nil
}

// forward runs a command line, and replies once its replies are delivered.
func (g *Gateway) forward(ctx context.Context, call *commands.Call) error {
	s, _ := call.Conn.Data().(*session)
	line, _ := call.Data.(string)
	if err := g.startCommand(s, line); err != nil {
		return err
	}
	// Waiting can take a while, so reply later, and let the connection go on
	// with its next request.
	if err := call.Reply.Later(); err != nil {
		return err
	}
	go func() {
		if err := g.settle(ctx, s.user); err != nil {
			call.Reply.Fail(err)
			return
		}
		call.Done()
	}()
	return nil
}
