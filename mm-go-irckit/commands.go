package irckit

import (
	"cmp"
	"errors"
	"maps"

	"github.com/sorcix/irc"
)

func nickOrStar(u *User) string {
	if u == nil {
		return "*"
	}

	return cmp.Or(u.getNick(), "*")
}

// ErrUnknownCommand The error returned when an invalid command is issued.
var ErrUnknownCommand = errors.New("unknown command")

// Handler is a container for an irc.Message handler.
type Handler struct {
	// Command is the IRC command that Call handles.
	Command string
	// Handler is a function that takes the server, user who sent the message, and a message to perform some command.
	Call func(s Server, u *User, msg *irc.Message) error
	// MinParams is the minimum number of params required on the message.
	MinParams int
	// LoggedIn is true when authenticated (logged in) against mattermost
	LoggedIn bool
}

type Commands interface {
	Add(Handler)                           //nolint:inamedparam
	Run(Server, *User, *irc.Message) error //nolint:inamedparam
}

// Commands is a registry for command handlers
type commands map[string]Handler

// Add registers a Handler. Will replace any existing handlers for the given Command.
func (cmds commands) Add(h Handler) {
	cmds[h.Command] = h
}

// Run executes an Handler to the irc.Message's Command.
func (cmds commands) Run(s Server, u *User, msg *irc.Message) error {
	cmd, ok := cmds[msg.Command]
	if !ok {
		return ErrUnknownCommand
	}

	// RFC 2812 allows the final parameter of a command to be ':'-prefixed, which
	// sorcix/irc places in msg.Trailing; fold it into Params when needed except for
	// PRIVMSG/NOTICE where Trailing is the message body rather than the target.
	if len(msg.Params) < cmd.MinParams && msg.Trailing != "" &&
		msg.Command != irc.PRIVMSG && msg.Command != irc.NOTICE {
		msg.Params = append(msg.Params, msg.Trailing)
		msg.Trailing = ""
		msg.EmptyTrailing = false
	}

	if len(msg.Params) < cmd.MinParams {
		return u.Encode(&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.ERR_NEEDMOREPARAMS,
			Params:   []string{nickOrStar(u), msg.Command},
			Trailing: "Not enough parameters",
		})
	}

	// check if we're logged in
	if cmd.LoggedIn && u.currentBridge() == nil {
		return nil
	}

	return cmd.Call(s, u, msg)
}

// defaultCommands wraps a shared immutable base command map and clones it on
// first Add so callers can customize a registry without mutating the shared
// defaults or allocating a map per server on the read-only path.
type defaultCommands struct {
	base   commands
	custom commands
}

func (d *defaultCommands) Add(h Handler) {
	if d.custom == nil {
		d.custom = make(commands, len(d.base)+1)
		maps.Copy(d.custom, d.base)
	}

	d.custom.Add(h)
}

func (d *defaultCommands) Run(s Server, u *User, msg *irc.Message) error {
	if d.custom != nil {
		return d.custom.Run(s, u, msg)
	}

	return d.base.Run(s, u, msg)
}
