package irckit

import (
	"errors"
	"strings"

	"github.com/sorcix/irc"
)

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

	if len(msg.Params) < cmd.MinParams {
		return u.Encode(&irc.Message{
			Prefix:  s.Prefix(),
			Command: irc.ERR_NEEDMOREPARAMS,
			Params:  []string{msg.Command},
		})
	}

	// check if we're logged in
	if cmd.LoggedIn && u.br == nil {
		return nil
	}

	err := cmd.Call(s, u, msg)
	if err == nil && msg.Command == irc.PRIVMSG && !isLocalPrivMsg(s, msg) {
		u.touchActivity()
	}

	return err
}

func isLocalPrivMsg(s Server, msg *irc.Message) bool {
	if len(msg.Params) == 0 {
		return true
	}

	target := msg.Params[0]
	if strings.EqualFold(target, "&users") || strings.EqualFold(target, "&messages") {
		return true
	}

	if _, ok := s.HasChannel(target); ok {
		return false
	}

	if toUser, ok := s.HasUser(target); ok && toUser.Conn == nil && toUser.Host == serviceName && isReservedServiceNick(toUser.Nick) {
		return true
	}

	return false
}
