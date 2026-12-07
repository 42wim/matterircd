package irckit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/utils"
	"github.com/sorcix/irc"
)

func DefaultCommands() Commands {
	cmds := commands{}

	cmds.Add(Handler{Command: irc.AWAY, Call: CmdAway, LoggedIn: true})
	cmds.Add(Handler{Command: irc.CAP, Call: CmdCap})
	cmds.Add(Handler{Command: irc.ISON, Call: CmdIson})
	cmds.Add(Handler{Command: irc.INVITE, Call: CmdInvite, LoggedIn: true, MinParams: 2})
	cmds.Add(Handler{Command: irc.JOIN, Call: CmdJoin, MinParams: 1, LoggedIn: true})
	cmds.Add(Handler{Command: irc.KICK, Call: CmdKick, MinParams: 2, LoggedIn: true})
	cmds.Add(Handler{Command: irc.LIST, Call: CmdList, LoggedIn: true})
	cmds.Add(Handler{Command: irc.LUSERS, Call: CmdLusers})
	cmds.Add(Handler{Command: irc.MODE, Call: CmdMode, MinParams: 1, LoggedIn: true})
	cmds.Add(Handler{Command: irc.MOTD, Call: CmdMotd})
	cmds.Add(Handler{Command: irc.NAMES, Call: CmdNames, MinParams: 0, LoggedIn: true})
	cmds.Add(Handler{Command: irc.NICK, Call: CmdNick, MinParams: 1})
	cmds.Add(Handler{Command: irc.PART, Call: CmdPart, MinParams: 1, LoggedIn: true})
	cmds.Add(Handler{Command: irc.PING, Call: CmdPing})
	cmds.Add(Handler{Command: irc.PRIVMSG, Call: CmdPrivMsg, MinParams: 1})
	cmds.Add(Handler{Command: irc.QUIT, Call: CmdQuit})
	cmds.Add(Handler{Command: "TAGMSG", Call: CmdTagMsg, MinParams: 1, LoggedIn: true}) //nolint:goconst
	cmds.Add(Handler{Command: irc.TOPIC, Call: CmdTopic, MinParams: 1, LoggedIn: true})
	cmds.Add(Handler{Command: irc.WHO, Call: CmdWho, MinParams: 1, LoggedIn: true})
	cmds.Add(Handler{Command: irc.WHOIS, Call: CmdWhois, MinParams: 1, LoggedIn: true})

	return &cmds
}

func CmdAway(s Server, u *User, msg *irc.Message) error {
	if u.br != nil && u.br.BridgeConfig().DisableAway {
		if msg.Trailing == "" {
			return s.EncodeMessage(u, irc.RPL_UNAWAY, []string{u.Nick}, "You are no longer marked as being away")
		}

		return s.EncodeMessage(u, irc.RPL_NOWAWAY, []string{u.Nick}, "You have been marked as being away")
	}

	u.statusMu.Lock()

	if msg.Trailing == "" {
		u.away.Store(false)
		u.setSelfStatus(statusOnline)
		u.touchActivity()

		_ = u.br.SetStatus(u.ctx, statusOnline)
		u.statusMu.Unlock()

		return s.EncodeMessage(u, irc.RPL_UNAWAY, []string{u.Nick}, "You are no longer marked as being away")
	}

	u.away.Store(true)
	u.setSelfStatus(statusAway)

	_ = u.br.SetStatus(u.ctx, statusAway)
	u.statusMu.Unlock()

	return s.EncodeMessage(u, irc.RPL_NOWAWAY, []string{u.Nick}, "You have been marked as being away")
}

//nolint:funlen,gocognit,gocyclo
func CmdCap(s Server, u *User, msg *irc.Message) error {
	if len(msg.Params) < 1 {
		return nil
	}

	subcommand := strings.ToUpper(msg.Params[0])
	switch subcommand {
	case irc.CAP_LS:
		_ = u.Encode(&irc.Message{
			Prefix:        s.Prefix(),
			Command:       irc.CAP,
			Params:        []string{"*", irc.CAP_LS},
			Trailing:      "message-tags server-time",
			EmptyTrailing: true,
		})

	case irc.CAP_LIST:
		var enabled []string

		u.capsMu.RLock()

		for capName, active := range u.Caps {
			if active {
				enabled = append(enabled, capName)
			}
		}

		u.capsMu.RUnlock()

		sort.Strings(enabled)

		_ = u.Encode(&irc.Message{
			Prefix:        s.Prefix(),
			Command:       irc.CAP,
			Params:        []string{"*", irc.CAP_LIST},
			Trailing:      strings.Join(enabled, " "),
			EmptyTrailing: true,
		})

	case irc.CAP_REQ:
		reqCaps := msg.Trailing
		if reqCaps == "" && len(msg.Params) > 1 {
			reqCaps = msg.Params[1]
		}

		fields := strings.Fields(reqCaps)
		supported := true

		for _, capName := range fields {
			cleanCap, _ := strings.CutPrefix(capName, "-")

			switch cleanCap {
			case "message-tags", "server-time":
			default:
				supported = false
			}

			if !supported {
				break
			}
		}

		if supported && len(fields) > 0 {
			u.capsMu.Lock()
			defer u.capsMu.Unlock()

			if u.Caps == nil {
				u.Caps = make(map[string]bool)
			}

			for _, capName := range fields {
				if cleanCap, ok := strings.CutPrefix(capName, "-"); ok {
					delete(u.Caps, cleanCap)
				} else {
					u.Caps[capName] = true
				}
			}

			// Ensure we are sending the ACK EXACTLY as IRCv3 expects.
			// IRC formatting: CAP * ACK :message-tags
			_ = u.Encode(&irc.Message{
				Prefix:        s.Prefix(),
				Command:       irc.CAP,
				Params:        []string{"*", irc.CAP_ACK},
				Trailing:      reqCaps,
				EmptyTrailing: true,
			})
		} else {
			_ = u.Encode(&irc.Message{
				Prefix:        s.Prefix(),
				Command:       irc.CAP,
				Params:        []string{"*", irc.CAP_NAK},
				Trailing:      reqCaps,
				EmptyTrailing: true,
			})
		}

	case irc.CAP_END:
		// Do nothing
	default:
		_ = s.EncodeMessage(u, "410", []string{"*", subcommand}, "Invalid or unsupported CAP command")
	}

	return nil
}

func CmdInvite(s Server, u *User, msg *irc.Message) error {
	who := msg.Params[0]
	channel := msg.Params[1]

	other, ok := s.HasUser(who)
	if !ok {
		return nil
	}

	if ch, exists := s.HasChannel(channel); exists {
		logger.Tracef("inviting %s to %s", other.User, ch.ID())

		err := u.br.Invite(u.ctx, ch.ID(), other.User)
		if err != nil {
			return err
		}
	}

	return nil
}

// CmdIson is a handler for the /ISON command.
func CmdIson(s Server, u *User, msg *irc.Message) error {
	nicks := msg.Params
	if len(msg.Params) == 0 {
		nicks = strings.Fields(msg.Trailing)
	}

	on := make([]string, 0, len(nicks))
	for _, nick := range nicks {
		if _, ok := s.HasUser(nick); ok {
			on = append(on, nick)
		}
	}

	return u.Encode(
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_ISON,
			Params:   []string{u.Nick},
			Trailing: strings.Join(on, " "),
		},
	)
}

func CmdKick(s Server, u *User, msg *irc.Message) error {
	channel := msg.Params[0]
	who := msg.Params[1]

	other, ok := s.HasUser(who)
	if !ok {
		return nil
	}

	if ch, exists := s.HasChannel(channel); exists {
		err := u.br.Kick(u.ctx, ch.ID(), other.User)
		if err != nil {
			return err
		}
	}

	return nil
}

func joinActiveChannel(s Server, u *User, channelID string) {
	for range 2 {
		ch := s.Channel(channelID)
		if !errors.Is(ch.Join(u), errChannelUnlinked) {
			return
		}
	}
}

// CmdJoin is a handler for the /JOIN command.
func CmdJoin(s Server, u *User, msg *irc.Message) error {
	channels := strings.SplitSeq(msg.Params[0], ",")
	for channel := range channels {
		channelName := strings.Replace(channel, "#", "", 1)
		if channelName == "&messages" || channelName == "&users" { //nolint:goconst
			continue
		}

		br := u.currentBridge()
		if br == nil {
			continue
		}

		ctx := u.sessionContext()

		channelID, _, err := br.Join(ctx, channelName)
		if err != nil {
			logger.Errorf("Cannot join channel %s, id %s, err: %v", channelName, channelID, err)

			_ = s.EncodeMessage(u, irc.ERR_INVITEONLYCHAN, []string{u.Nick, channel}, "Cannot join channel (+i)")

			continue
		}

		logger.Tracef("Join channel %s, id %s, err: %v", channelName, channelID, err)

		err = u.syncChannelFor(ctx, br, channelID, channelName)
		if err == nil {
			if ctx.Err() == nil && u.currentBridge() == br {
				joinActiveChannel(s, u, channelID)
			}

			continue
		}

		if ctx.Err() != nil || u.currentBridge() != br {
			continue
		}

		// The error path: log, notify, and safely degrade by joining anyway
		logger.Warnf("Failed to sync nicklist for manual join to %s: %v", channelName, err)

		errMsg := fmt.Sprintf("Warning: Failed to fetch the user list for %s (timeout). You have joined the channel, but the nicklist may be incomplete.", channel)

		if svc, ok := s.HasUser(br.Protocol()); ok {
			u.MsgUser(svc, errMsg)
		} else {
			_ = s.EncodeMessage(u, "NOTICE", []string{u.Nick}, errMsg)
		}

		joinActiveChannel(s, u, channelID)
	}

	return nil
}

// CmdList is a handler for the /LIST command.
func CmdList(s Server, u *User, msg *irc.Message) error {
	ellipsis := quoteASCIIEllipsis
	if u.br.FormatterConfig().Unicode {
		ellipsis = "…"
	}

	u.sendServerNotice("fetching channel list" + ellipsis)

	start := time.Now()

	r := []*irc.Message{}
	r = append(r, &irc.Message{
		Prefix:   s.Prefix(),
		Command:  irc.RPL_LISTSTART,
		Params:   []string{u.Nick},
		Trailing: "Channel Users Topic",
	})

	info, err := u.br.List(u.ctx)
	if err != nil {
		return err
	}

	channelNames := make([]string, 0, len(info))
	for name := range info {
		channelNames = append(channelNames, name)
	}

	sort.Strings(channelNames)

	for _, channelName := range channelNames {
		topic := info[channelName]
		r = append(r, &irc.Message{
			Prefix:        s.Prefix(),
			Command:       irc.RPL_LIST,
			Params:        []string{u.Nick, channelName, "0"},
			Trailing:      sanitizeIRCTrailing(topic),
			EmptyTrailing: true,
		})
	}

	r = append(r, &irc.Message{
		Prefix:   s.Prefix(),
		Params:   []string{u.Nick},
		Command:  irc.RPL_LISTEND, //nolint:misspell
		Trailing: "End of /LIST",
	})

	err = u.Encode(r...)
	if err != nil {
		return err
	}

	u.sendServerNotice(fmt.Sprintf("listed %d channels (took %s)", len(channelNames), time.Since(start).Round(time.Millisecond)))

	return nil
}

// CmdLusers is a handler for the /LUSERS command.
func CmdLusers(s Server, u *User, msg *irc.Message) error {
	var userCount, channelCount int

	if u.br != nil {
		userCount = u.br.GetUserCount()
		channelCount = u.br.GetChannelCount()
	} else {
		userCount = s.UserCount()
	}

	var (
		users    = strconv.Itoa(userCount)
		clients  = strconv.Itoa(s.ClientCount())
		channels = strconv.Itoa(channelCount)
	)

	return u.Encode(
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_LUSERCLIENT,
			Params:   []string{u.Nick},
			Trailing: "There are " + users + " users and 0 services on 1 servers",
		},
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_LUSERCHANNELS,
			Params:   []string{u.Nick, channels},
			Trailing: "channels formed",
		},
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_LUSERME,
			Params:   []string{u.Nick},
			Trailing: "I have " + clients + " clients and 1 servers",
		},
	)
}

// CmdMode is a handler for the /MODE command.
//
//nolint:funlen
func CmdMode(s Server, u *User, msg *irc.Message) error {
	modetype := ""
	if len(msg.Params) > 1 {
		modetype = msg.Params[1]
	}

	if modetype != "" && modetype != "b" {
		return nil
	}

	channels := msg.Params[0]
	r := make([]*irc.Message, 0, strings.Count(channels, ",")+1)
	prefix := s.Prefix()

	for channel := range strings.SplitSeq(channels, ",") {
		if channel == "" {
			continue
		}

		switch modetype {
		case "":
			if !strings.HasPrefix(channel, "#") && !strings.HasPrefix(channel, "&") {
				if !strings.EqualFold(channel, u.Nick) {
					r = append(r, &irc.Message{
						Prefix:   prefix,
						Command:  irc.ERR_USERSDONTMATCH,
						Params:   []string{nickOrStar(u)},
						Trailing: "Cannot change mode for other users",
					})

					continue
				}

				r = append(r, &irc.Message{
					Prefix:  prefix,
					Command: irc.RPL_UMODEIS,
					Params:  []string{nickOrStar(u), "+"},
				})

				continue
			}

			mode := "+"
			if ch, exists := s.HasChannel(channel); exists && ch.IsPrivate() {
				mode = "+p"
			}

			r = append(r, &irc.Message{
				Prefix:  prefix,
				Command: irc.RPL_CHANNELMODEIS,
				Params:  []string{nickOrStar(u), channel, mode},
			})
		case "b":
			r = append(r, &irc.Message{
				Prefix:   prefix,
				Command:  irc.RPL_ENDOFBANLIST,
				Params:   []string{u.Nick, channel},
				Trailing: "End of channel ban list",
			})
		}
	}

	return u.Encode(r...)
}

// CmdMotd is a handler for the /MOTD command.
func CmdMotd(s Server, u *User, _ *irc.Message) error {
	var userCount, channelCount int

	if u.br != nil {
		userCount = u.br.GetUserCount()
		channelCount = u.br.GetChannelCount()
	} else {
		userCount = s.UserCount()
	}

	clientCount := s.ClientCount()
	motd := s.Motd()

	err := u.Encode(&irc.Message{
		Prefix:   s.Prefix(),
		Command:  irc.RPL_MOTDSTART,
		Params:   []string{u.Nick},
		Trailing: fmt.Sprintf("- %s Message of the Day -", s.Name()),
	})
	if err != nil {
		return err
	}

	if IsDebugLevel() {
		motd = append(motd, "server is running in debugmode.")
	}

	for _, line := range motd {
		err = u.Encode(&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_MOTD,
			Params:   []string{u.Nick},
			Trailing: fmt.Sprintf("- %s", line),
		})
		if err != nil {
			return err
		}
	}

	statsLine := fmt.Sprintf(
		"Current stats: %d IRC client(s) connected | %d total team users | %d active channels",
		clientCount, userCount, channelCount,
	)

	err = u.Encode(&irc.Message{
		Prefix:   s.Prefix(),
		Command:  irc.RPL_MOTD,
		Params:   []string{u.Nick},
		Trailing: fmt.Sprintf("- %s", statsLine),
	})
	if err != nil {
		return err
	}

	return u.Encode(&irc.Message{
		Prefix:   s.Prefix(),
		Command:  irc.RPL_ENDOFMOTD,
		Params:   []string{u.Nick},
		Trailing: "End of /MOTD command.",
	})
}

// CmdNames is a handler for the /NAMES command.
//
//nolint:funlen
func CmdNames(s Server, u *User, msg *irc.Message) error {
	if len(msg.Params) < 1 || msg.Params[0] == "**" {
		srv, ok := s.(*server)
		if !ok {
			return nil
		}

		srv.RLock()
		joined := make([]*channel, 0, len(srv.channels))

	ChannelLoop:
		for _, intfCh := range srv.channels {
			ch, ok := intfCh.(*channel)
			if !ok {
				continue
			}

			if !ch.HasUser(u) {
				continue
			}

			for _, existing := range joined {
				if existing.name == ch.name {
					continue ChannelLoop
				}
			}

			joined = append(joined, ch)
		}

		srv.RUnlock()

		sort.Slice(joined, func(i, j int) bool {
			return joined[i].name < joined[j].name
		})

		// Send the deduplicated, sorted responses
		for _, ch := range joined {
			_ = ch.SendNamesResponse(u)
		}

		return nil
	}

	channels := msg.Params[0]
	for len(channels) > 0 {
		var channel string

		idx := strings.IndexByte(channels, ',')
		if idx < 0 {
			channel = channels
			channels = ""
		} else {
			channel = channels[:idx]
			channels = channels[idx+1:]
		}

		if ch, exists := s.HasChannel(channel); exists {
			_ = ch.SendNamesResponse(u)
		} else {
			_ = s.EncodeMessage(u, irc.RPL_ENDOFNAMES, []string{nickOrStar(u), channel}, "End of /NAMES list.")
		}
	}

	return nil
}

// CmdNick is a handler for the /NICK command.
func CmdNick(s Server, u *User, msg *irc.Message) error {
	if u.br == nil {
		s.RenameUser(u, msg.Params[0])
		return nil
	}
	// only update mattermost nick if we're logged in
	err := u.br.Nick(u.ctx, msg.Params[0])
	if err != nil {
		_ = s.EncodeMessage(u, irc.ERR_ERRONEUSNICKNAME, []string{nickOrStar(u), msg.Params[0]}, "Erroneous nickname")
		return err
	}

	s.RenameUser(u, msg.Params[0])

	return nil
}

// CmdPart is a handler for the /PART command.
func CmdPart(s Server, u *User, msg *irc.Message) error {
	var err error

	channels := strings.SplitSeq(msg.Params[0], ",")
	for chName := range channels {
		// we can not leave & channels
		if strings.HasPrefix(chName, "&") {
			continue
		}

		ch, exists := s.HasChannel(chName)
		if !exists {
			err = s.EncodeMessage(u, irc.ERR_NOSUCHCHANNEL, []string{nickOrStar(u), chName}, "No such channel")
			continue
		}
		// first part on irc
		ch.Part(u, msg.Trailing)

		br := u.currentBridge()
		partFake := br == nil || br.BridgeConfig().PartFake

		// now part on mattermost/slack
		if !partFake {
			err = br.Part(u.ctx, ch.ID())
			if err != nil {
				return err
			}
		}
		// part all other (ghost)users on the channel
		if !partFake {
			if retireIfOnlyGhosts(ch) {
				u.clearChannelState(ch.ID())
			}
		} else if !evictIfOnlyGhosts(ch) {
			for _, k := range ch.Users() {
				ch.Part(k, "")
			}
		}
	}

	return err
}

// CmdPing is a handler for the /PING command.
func CmdPing(s Server, u *User, msg *irc.Message) error {
	if len(msg.Params) > 0 {
		msg.Trailing = msg.Params[0]
	}

	_ = s.EncodeMessage(u, irc.PONG, []string{s.Name()}, msg.Trailing)

	return nil
}

// Use static initialization to optimize.
// Color - https://modern.ircdocs.horse/formatting.html#color
var colorRegExp = regexp.MustCompile(`\x03([019]?[0-9](,[019]?[0-9])?)?`) //nolint:unused

// Hex Color - https://modern.ircdocs.horse/formatting.html#hex-color
var hexColorRegExp = regexp.MustCompile(`\x04[0-9a-fA-F]{6}`) //nolint:unused

func isValidThreadID(id string) bool {
	if id == "!!" || id == "!$" || (len(id) > 1 && id[0] == '$') {
		return true
	}

	switch len(id) {
	case 3:
		return isAllInAlphabet(id, "0123456789abcdef")
	case 11:
		return isAllInAlphabet(id, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-")
	case 16:
		return isAllInAlphabet(id, "0123456789abcdefghijklmnopqrstuv")
	case 17:
		return isAllInAlphabet(id, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz")
	case 26:
		return isAllInAlphabet(id, "0123456789abcdefghijklmnopqrstuvwxyz")
	default:
		return len(id) >= 34 && len(id) <= 80 && isAllInAlphabet(id, "0123456789abcdefghijklmnopqrstuv")
	}
}

// isBareThreadID checks if a message consists solely of an unadorned thread ID
// without any message body, preventing accidental sends from creating root posts.
// Supports !! (history), 3-hex IDs, 26-char Mattermost IDs, and Matrix ($) IDs.
func isBareThreadID(msg string) bool {
	if !strings.HasPrefix(msg, "@@") {
		return false
	}

	trimmed := strings.TrimSpace(msg)

	// A message with whitespace or newlines contains message text (or is a multiline paste buffer)
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return false
	}

	return isValidThreadID(trimmed[2:])
}

// stripQuoteLimitPrefix strips an optional leading "<N><l|w|c>" (case-insensitive, N >= 1)
// from s, returning the remaining substring.
func stripQuoteLimitPrefix(s string) string {
	if len(s) < 2 || s[0] < '1' || s[0] > '9' {
		return s
	}

	i := 1
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}

	if i < len(s) {
		switch s[i] {
		case 'l', 'L', 'w', 'W', 'c', 'C':
			return s[i+1:]
		}
	}

	return s
}

// isBareQuoteRef checks if a message consists solely of a quote reference
// (">[<N><l|w|c>]@@<id>", "@@<id> >[<N><l|w|c>]@", or "@@<id> >[<N><l|w|c>]@@<id>")
// without any reply body.
func isBareQuoteRef(msg string) bool {
	trimmed := strings.TrimSpace(msg)

	if after, ok := strings.CutPrefix(trimmed, ">"); ok {
		if strings.ContainsAny(after, " \t\r\n") {
			return false
		}

		rest := stripQuoteLimitPrefix(after)
		if id, hasAt := strings.CutPrefix(rest, "@@"); hasAt {
			return isValidThreadID(id)
		}

		return false
	}

	if after, ok := strings.CutPrefix(trimmed, "@@"); ok {
		fields := strings.Fields(after)
		if len(fields) != 2 || !isValidThreadID(fields[0]) {
			return false
		}

		qTok, hasGT := strings.CutPrefix(fields[1], ">")
		if !hasGT {
			return false
		}

		rest := stripQuoteLimitPrefix(qTok)
		if rest == "@" {
			return true
		}

		if id, hasAt := strings.CutPrefix(rest, "@@"); hasAt {
			return isValidThreadID(id)
		}
	}

	return false
}

func isAllInAlphabet(s, validChars string) bool {
	for i := range len(s) {
		if strings.IndexByte(validChars, s[i]) == -1 {
			return false
		}
	}

	return true
}

// CmdPrivMsg is a handler for the /PRIVMSG command.
//
//nolint:funlen,gocognit,gocyclo
func CmdPrivMsg(s Server, u *User, msg *irc.Message) error {
	var err error

	if len(msg.Params) > 1 {
		tr := strings.Join(msg.Params[1:], " ")
		msg.Params = []string{msg.Params[0]}
		msg.Trailing += tr
	}

	query := msg.Params[0]

	// empty message or in &users channel
	if msg.Trailing == "" || query == "&users" {
		return nil
	}

	msg.Trailing = strings.ReplaceAll(msg.Trailing, "\r", "")
	// fix non-rfc clients
	if !strings.HasPrefix(msg.Trailing, ":") {
		if len(msg.Params) == 2 {
			msg.Trailing = msg.Params[1]
		}
	}

	if parseCTCP(s, u, query, msg.Trailing) {
		return nil
	}

	// Convert IRC formatting / emphasis to markdown.
	msg.Trailing = utils.Irc2Markdown(msg.Trailing)

	origTrailing := msg.Trailing
	resolvedTrailing := origTrailing

	if hasPostIDRefPrefix(msg.Trailing) {
		if resolver, ok := u.postIDResolver(); ok {
			if toUser, isUser := s.HasUser(query); !isUser || !isServiceUser(toUser) {
				resolvedTrailing = resolvePostIDRefs(resolver, getTargetChannelID(s, u, query), msg.Trailing)
				msg.Trailing = resolvedTrailing
			}
		}
	}

	if isBareThreadID(msg.Trailing) || isBareQuoteRef(msg.Trailing) {
		trimmed := strings.TrimSpace(msg.Trailing)

		logger.Debugf("Dropping bare thread ID without message text from %s: %s", u.Nick, trimmed)

		fromUser := u

		br := u.currentBridge()
		if br != nil {
			if svc, ok := s.HasUser(br.Protocol()); ok {
				fromUser = svc
			}
		}

		u.MsgSpoofUser(fromUser, query, "Dropped bare thread ID without message text: "+trimmed)

		return nil
	}

	// are we sending to a channel
	if ch, exists := s.HasChannel(query); exists { //nolint:nestif
		if ch.ID() == "&messages" || ch.ID() == "&users" {
			return nil
		}

		// no messages when we're not logged in (anymore)
		if u.currentBridge() == nil {
			logger.Tracef("bridge was nil, ignored message")
			return nil
		}

		if parseReactionToMsg(s, u, msg, ch.ID()) {
			return nil
		}

		if parseModifyMsg(s, u, msg, ch.ID()) {
			return nil
		}

		if quoteMsgChannel(s, u, msg, ch.ID()) {
			return nil
		}

		if threadMsgChannel(s, u, msg, ch.ID()) {
			return nil
		}

		if msg.Trailing == resolvedTrailing {
			msg.Trailing = origTrailing
		}

		msgID, err2 := u.br.MsgChannel(u.ctx, ch.ID(), msg.Trailing)
		if err2 != nil {
			sendDeliveryError(s, u, query, "msg \""+shortenMsg(u, msg.Trailing)+"\" could not be sent: "+err2.Error())

			return nil //nolint:nilerr
		}

		u.touchActivity()
		u.setMsgLast(ch.ID(), msgID, "")
		u.addRepliedThread(ch.ID(), msgID)
		u.saveLastViewedAt(ch.ID())

		if u.br.BridgeConfig().PrefixContext || u.br.BridgeConfig().SuffixContext {
			u.prefixContext(ch.ID(), msgID, "", "posted_self")
		}

		return nil
	}

	// or a user
	if toUser, exists := s.HasUser(query); exists { //nolint:nestif
		switch {
		case isServiceUser(toUser):
			if _, _, ok := u.resolveService(query); !ok {
				return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{u.Nick, query}, "No such nick/channel")
			}

			go u.handleServiceBot(query, toUser, msg.Trailing)

			msg.Trailing = "<redacted>"
		case toUser.Ghost, toUser.Me:
			logger.Tracef("sending message %s to user %s", msg.Trailing, toUser.User)
			// no messages when we're not logged in
			if u.br == nil {
				logger.Tracef("u.br was nil, ignored message")
				return nil
			}

			if parseReactionToMsg(s, u, msg, toUser.User) {
				logger.Trace("matched parseReactionToMsg")
				return nil
			}

			if parseModifyMsg(s, u, msg, toUser.User) {
				logger.Trace("matched parseModifyMsg")
				return nil
			}

			// If the user is away, DND, offline, or has a custom status, reply with 301 RPL_AWAY
			// But after reactions as we don't care if we're reacting to an existing message.
			// Looked up in the background so a slow status fetch never delays the message.
			// At most one lookup per recipient is in flight; a burst of DMs doesn't spawn more.
			if toUser.awayLookupBusy.CompareAndSwap(false, true) {
				go func(br bridge.Bridger) {
					defer toUser.awayLookupBusy.Store(false)

					awayNotice(s, u, br, toUser)
				}(u.br)
			}

			if quoteMsgUser(s, u, msg, toUser.User) {
				logger.Trace("matched quoteMsgUser")
				return nil
			}

			if threadMsgUser(s, u, msg, toUser.User) {
				logger.Trace("matched threadMsgUser")
				return nil
			}

			if msg.Trailing == resolvedTrailing {
				msg.Trailing = origTrailing
			}

			msgID, err2 := u.br.MsgUser(u.ctx, toUser.User, msg.Trailing)
			if err2 != nil {
				sendDeliveryError(s, u, query, "msg \""+shortenMsg(u, msg.Trailing)+"\" could not be sent: "+err2.Error())

				return nil //nolint:nilerr
			}

			u.touchActivity()
			u.setMsgLast(toUser.User, msgID, "")
			u.saveLastViewedAt(u.br.GetChannelID(u.ctx, toUser.User, ""))
			u.maybePushDMTopicForUser(toUser.User, toUser.Nick)

			if u.br.BridgeConfig().PrefixContext || u.br.BridgeConfig().SuffixContext {
				u.prefixContext(toUser.User, msgID, "", "posted_self")
			}

		default:
			if msg.Trailing == resolvedTrailing {
				msg.Trailing = origTrailing
			}

			err = s.EncodeMessage(u, irc.PRIVMSG, []string{toUser.Nick}, msg.Trailing)
		}

		return err
	}

	// no channel or user
	return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{u.Nick, query}, "No such nick/channel")
}

func awayNotice(s Server, u *User, br bridge.Bridger, toUser *User) {
	status, err := br.StatusUser(u.ctx, toUser.User)
	if err != nil || u.ctx.Err() != nil {
		return
	}

	// u.ctx outlives a bridge logout, so drop the result if this bridge was replaced meanwhile.
	if u.currentBridge() != br {
		return
	}

	if status == "" || br.IsOnline(status) {
		if status != "" {
			toUser.ResetAwayNotified()
		}

		return
	}

	awayCooldown := int64(20 * 60)
	if dur := u.cfg.Current().AwayCooldown; dur > 0 {
		awayCooldown = int64(dur.Seconds())
	}

	// ShouldNotifyAway reserves the cooldown, so concurrent lookups send one notice.
	shouldNotify, now, gen := toUser.ShouldNotifyAway(awayCooldown)
	if !shouldNotify {
		return
	}

	status = utils.EmojiReplaceAliases(status, br.FormatterConfig().CustomEmoji)

	// Held across the check and the send; logoutFrom waits on it, so no notice goes
	// out after a logout has returned.
	u.awaySendMu.Lock()
	defer u.awaySendMu.Unlock()

	if u.currentBridge() != br {
		toUser.ResetAwayNotified()

		return
	}

	// The wait for the lock may have outlasted a reset (user seen online); don't send a stale notice.
	if !toUser.awayGenCurrent(gen) {
		return
	}

	err = s.EncodeMessage(u, irc.RPL_AWAY, []string{u.Nick, toUser.Nick}, status)
	if err != nil {
		toUser.ResetAwayNotified()

		return
	}

	toUser.MarkAwayNotified(now, gen)
}

const (
	modifyIDPattern = `!!|\$[0-9A-Za-z\-_\.\+\/]{43}|[0-9a-v]{34,80}|[0-9a-z]{26}|[0-9A-Za-z]{17}|[0-9a-v]{16}|[0-9A-Za-z_-]{11}|[0-9a-f]{3}`
	quoteIDPattern  = `!\$|` + modifyIDPattern
)

var (
	parseModifyMsgRegExp          = regexp.MustCompile(`^s(\/(?:` + modifyIDPattern + `)?\/)(.*)`)
	parseReactionToMsgRegExp      = regexp.MustCompile(`^\@\@(` + quoteIDPattern + `)\s+([\-\+]):(\S+):\s*$`)
	parseSelfQuoteMsgRegExp       = regexp.MustCompile(`(?s)^\@\@(` + quoteIDPattern + `)\s+>(?:([1-9][0-9]*)([lLwWcC]))?\@\s+(.*)`)
	parseCrossQuoteMsgRegExp      = regexp.MustCompile(`(?s)^\@\@(` + quoteIDPattern + `)\s+>(?:([1-9][0-9]*)([lLwWcC]))?\@\@(` + quoteIDPattern + `)\s+(.*)`)
	parseUnthreadedQuoteMsgRegExp = regexp.MustCompile(`(?s)^>(?:([1-9][0-9]*)([lLwWcC]))?\@\@(` + quoteIDPattern + `)\s+(.*)`)
	parseThreadIDRegExp           = regexp.MustCompile(`(?s)^\@\@(?:(` + quoteIDPattern + `)\s)(.*)`)
)

func hasPostIDRefPrefix(s string) bool {
	return strings.HasPrefix(s, "@@") || strings.HasPrefix(s, ">") || strings.HasPrefix(s, "s/")
}

func (u *User) postIDResolver() (bridge.PostIDResolver, bool) {
	if u == nil {
		return nil, false
	}

	resolver, ok := u.currentBridge().(bridge.PostIDResolver)

	return resolver, ok
}

func resolveBridgePostID(u *User, channelID, rawID string) string {
	if u == nil {
		return ""
	}

	br := u.currentBridge()
	if br == nil {
		return ""
	}

	if resolver, ok := br.(bridge.PostIDResolver); ok {
		return resolver.ResolvePostID(channelID, rawID)
	}

	return br.NormalizePostID(rawID)
}

func splitFirstToken(s string) (string, string) {
	for i := range len(s) {
		if isASCIIWhitespace(s[i]) {
			return s[:i], s[i:]
		}
	}

	return s, ""
}

func resolvePostIDToken(resolver bridge.PostIDResolver, channelID, tok string) string {
	if tok == "" || tok == "!!" || tok == "!$" || (len(tok) == 3 && isAllInAlphabet(tok, "0123456789abcdef")) {
		return ""
	}

	resolved := resolver.ResolvePostID(channelID, tok)
	if resolved == "" || resolved == tok {
		return ""
	}

	return resolved
}

func resolveModifyPostIDRef(resolver bridge.PostIDResolver, channelID, text string) string {
	rest := text[2:]

	end := len(rest)
	for i := range len(rest) {
		if isASCIIWhitespace(rest[i]) {
			end = i
			break
		}
	}

	// Scan longest-to-shortest before whitespace so full IDs containing '/'
	// match before shorter cached prefixes.
	for i := end - 1; i > 0; i-- {
		if rest[i] != '/' {
			continue
		}

		tok := rest[:i]
		if tok == "!!" || (len(tok) == 3 && isAllInAlphabet(tok, "0123456789abcdef")) {
			return text
		}

		resolved := resolver.ResolvePostID(channelID, tok)
		if resolved == "" {
			continue
		}

		if resolved == tok {
			return text
		}

		return "s/" + resolved + rest[i:]
	}

	return text
}

func resolveQuotePostIDRef(resolver bridge.PostIDResolver, channelID, text string) string {
	rest := stripQuoteLimitPrefix(text[1:])

	after, ok := strings.CutPrefix(rest, "@@")
	if !ok {
		return text
	}

	tok, tail := splitFirstToken(after)
	if resolved := resolvePostIDToken(resolver, channelID, tok); resolved != "" {
		return text[:len(text)-len(after)] + resolved + tail
	}

	return text
}

// resolvePostIDRefs delegates shorthand/prefix post IDs inside reply, reaction,
// quote, and edit prefixes to bridges implementing bridge.PostIDResolver so the
// standard IRC parsers handle them transparently.
func resolvePostIDRefs(resolver bridge.PostIDResolver, channelID, text string) string {
	if resolver == nil || text == "" {
		return text
	}

	switch {
	case strings.HasPrefix(text, "s/"):
		return resolveModifyPostIDRef(resolver, channelID, text)
	case strings.HasPrefix(text, ">"):
		return resolveQuotePostIDRef(resolver, channelID, text)
	case strings.HasPrefix(text, "@@"):
		tok, tail := splitFirstToken(text[2:])
		if resolved := resolvePostIDToken(resolver, channelID, tok); resolved != "" {
			tok = resolved
		}

		if isValidThreadID(tok) {
			trimmedTail := strings.TrimLeft(tail, " \t")
			if strings.HasPrefix(trimmedTail, ">") {
				wsLen := len(tail) - len(trimmedTail)
				tail = tail[:wsLen] + resolveQuotePostIDRef(resolver, channelID, trimmedTail)
			}
		}

		return "@@" + tok + tail
	default:
		return text
	}
}

func (u *User) resolveHistoryPostID(channelID, rawID string, preferThreadRoot bool) (string, bool) {
	switch rawID {
	case "!!":
		u.msgLastMutex.RLock()
		msgLast, ok := u.msgLast[channelID]
		u.msgLastMutex.RUnlock()

		if !ok || msgLast[0] == "" {
			return "", false
		}

		if preferThreadRoot && msgLast[1] != "" {
			return msgLast[1], true
		}

		return msgLast[0], true
	case "!$":
		lastMsgID, lastParentID, ok := u.getMsgLastRecv(channelID)
		if !ok {
			return "", false
		}

		if preferThreadRoot && lastParentID != "" {
			return lastParentID, true
		}

		return lastMsgID, true
	default:
		return "", false
	}
}

func parseReactionToMsg(s Server, u *User, msg *irc.Message, channelID string) bool {
	query := msg.Params[0]

	matches := parseReactionToMsgRegExp.FindStringSubmatch(msg.Trailing)
	if len(matches) != 4 {
		return false
	}

	msgID := matches[1]
	action := matches[2]
	emoji := matches[3]

	if msgID == "!!" || msgID == "!$" {
		resolved, ok := u.resolveHistoryPostID(channelID, msgID, false)
		if !ok && msgID == "!$" {
			verb := "added"
			if action == "-" {
				verb = "removed"
			}

			sendDeliveryError(s, u, query, "reaction: "+emoji+" could not be "+verb+": no previous received message found")

			return true
		}

		if ok {
			msgID = resolved
		}
	}

	// matterircd style prefix/suffix contexts (e.g. 001 and fa2).
	if len(msgID) == 3 {
		id, err := strconv.ParseInt(msgID, 16, 0)
		if err != nil {
			logger.Errorf("couldn't parseint %s: %s", msgID, err)
		}

		u.msgMapIndexMutex.RLock()
		defer u.msgMapIndexMutex.RUnlock()

		if _, ok := u.msgMapIndex[channelID][int(id)]; ok {
			msgID = u.msgMapIndex[channelID][int(id)]
		}
	}

	if action == "-" {
		err := u.br.RemoveReaction(u.ctx, msgID, emoji)
		if err != nil {
			sendDeliveryError(s, u, query, "reaction: "+emoji+" could not be removed: "+err.Error())
		}

		return true
	}

	err := u.br.AddReaction(u.ctx, msgID, emoji)
	if err != nil {
		sendDeliveryError(s, u, query, "reaction: "+emoji+" could not be added: "+err.Error())
	} else if strings.HasPrefix(query, "#") {
		u.addRepliedThread(channelID, msgID)
	}

	return true
}

func matchesBridgePostID(br bridge.Bridger, id string) bool {
	if br == nil {
		return isValidThreadID(id)
	}

	switch br.Protocol() {
	case serviceMatrix:
		return len(id) > 1 && id[0] == '$'
	case serviceGoogleChat:
		return len(id) == 11
	case serviceMsTeams, serviceSignal, serviceWhatsApp:
		return len(id) == 16
	case serviceRocketChat:
		return len(id) == 17
	case serviceMattermost:
		return len(id) == 26
	case serviceSlack:
		return len(id) >= 34 && len(id) <= 80
	default:
		return false
	}
}

func isAllLowerASCII(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}

	return true
}

func isModifyFallthroughErr(br bridge.Bridger, msgID, text string, err error) bool {
	msg := err.Error()
	if strings.Contains(msg, "permissions") {
		return true
	}

	// On Google Chat, 11-char IDs can collide with lowercase words in sed-style
	// messages (e.g. s/environment/environments/). Only fall through for non-delete
	// edits with all-lowercase ASCII tokens so real base64url IDs fail loudly.
	return br != nil && br.Protocol() == serviceGoogleChat &&
		text != "" && isAllLowerASCII(msgID) && strings.Contains(msg, "not found")
}

//nolint:funlen,gocyclo
func parseModifyMsg(s Server, u *User, msg *irc.Message, channelID string) bool {
	query := msg.Params[0]

	matches := parseModifyMsgRegExp.FindStringSubmatch(msg.Trailing)
	text := msg.Trailing

	// only two so s/xxx/ which means a delete
	if len(matches) != 2 && len(matches) != 3 {
		return false
	}

	switch len(matches) {
	case 2:
		text = ""
	case 3:
		text = matches[2]
	}

	msgID := ""
	// s// and s/!!/ refer to the last message we sent (or the one before it
	// when the last one got deleted), they can never be a
	// literal message, so they must never be put through as one.
	useLast := matches[1] == "//" || matches[1] == "/!!/"

	switch {
	// last message from user. Also support '!!' like shell's history
	// substitution for previous command.
	case useLast:
		u.msgLastMutex.RLock()

		if msgLast, ok := u.msgLast[channelID]; ok {
			msgID = msgLast[0]
		}

		u.msgLastMutex.RUnlock()
	// matterircd message/thread ID (e.g. '004' and 'a12')
	case len(matches[1]) == 5:
		id, err := strconv.ParseInt(strings.ReplaceAll(matches[1], "/", ""), 16, 0)
		if err == nil {
			u.msgMapIndexMutex.RLock()

			if postID, ok := u.msgMapIndex[channelID][int(id)]; ok {
				msgID = postID
			}

			u.msgMapIndexMutex.RUnlock()
		}
	// Native bridge message/thread ID matching the active bridge.
	default:
		candidate := matches[1][1 : len(matches[1])-1]
		if matchesBridgePostID(u.br, candidate) {
			msgID = candidate
		}
	}

	if msgID == "" {
		if useLast {
			if text == "" {
				sendDeliveryError(s, u, query, "could not delete: no previous message found")
			} else {
				sendDeliveryError(s, u, query, "msg \""+shortenMsg(u, text)+"\" could not be modified: no previous message found to modify")
			}

			return true
		}

		return false
	}

	err := u.br.ModifyPost(u.ctx, msgID, text)
	if err != nil {
		// probably a wrong id, just put it through as normally
		if !useLast && isModifyFallthroughErr(u.br, msgID, text, err) {
			logger.Trace("parseModifyMsg triggered permissions or unknown ID error")
			return false
		}

		if text == "" {
			sendDeliveryError(s, u, query, "could not delete message: "+err.Error())
		} else {
			sendDeliveryError(s, u, query, "msg \""+shortenMsg(u, text)+"\" could not be modified: "+err.Error())
		}

		return true
	}

	if text == "" {
		// The message is deleted, s// and s/!!/ go back to the one sent before it.
		u.forgetMsgLast(channelID, msgID)
	} else if !useLast {
		u.setMsgLast(channelID, msgID, "")
	}

	u.saveLastViewedAt(channelID)

	return true
}

func parseThreadID(u *User, msg *irc.Message, channelID string) (string, string) {
	matches := parseThreadIDRegExp.FindStringSubmatch(msg.Trailing)
	if len(matches) == 0 {
		return "", ""
	}

	const expected = 3
	if len(matches) != expected {
		logger.Errorf("parseThreadID: expected %d matches for re match against %q, got %d",
			expected, msg.Trailing, len(matches))

		return "", ""
	}

	switch {
	case matches[1] == "!!", matches[1] == "!$":
		if parentID, ok := u.resolveHistoryPostID(channelID, matches[1], true); ok {
			return parentID, matches[2]
		}

		return "", ""
	case len(matches[1]) == 3:
		id, err := strconv.ParseInt(matches[1], 16, 0)
		if err != nil {
			logger.Errorf("couldn't parseint %s: %s", matches[1], err)
			return "", ""
		}

		u.msgMapIndexMutex.RLock()
		defer u.msgMapIndexMutex.RUnlock()

		if _, ok := u.msgMapIndex[channelID][int(id)]; ok {
			return u.msgMapIndex[channelID][int(id)], matches[2]
		}
	case len(matches[1]) == 11, len(matches[1]) == 16, len(matches[1]) == 17, len(matches[1]) == 26:
		return matches[1], matches[2]
	// Matrix's Event ID format:
	//   https://spec.matrix.org/latest/appendices/#common-identifier-format
	case len(matches[1]) == 44:
		return matches[1], matches[2]
	case len(matches[1]) >= 34 && len(matches[1]) <= 80:
		return matches[1], matches[2]
	default:
		logger.Errorf("parseThreadID: could not parse reply ID %q", matches[1])
		return "", ""
	}

	return "", ""
}

func threadMsgChannelUser(s Server, u *User, msg *irc.Message, channelID string, toUser bool) bool {
	threadID, text := parseThreadID(u, msg, channelID)
	if threadID == "" {
		if after, ok := strings.CutPrefix(msg.Trailing, "@@!$"); ok && len(after) > 0 && isASCIIWhitespace(after[0]) {
			sendDeliveryError(s, u, msg.Params[0], "could not reply: no previous received message found")
			return true
		}

		return false
	}

	var (
		msgID string
		err   error
	)
	if toUser {
		msgID, err = u.br.MsgUserThread(u.ctx, channelID, threadID, text)
	} else {
		msgID, err = u.br.MsgChannelThread(u.ctx, channelID, threadID, text)
	}

	if err != nil {
		var netErr net.Error

		if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			sendDeliveryError(s, u, msg.Params[0], "could not reply to thread "+threadID+": "+err.Error())

			return true
		}

		sendDeliveryError(s, u, msg.Params[0], "could not reply to thread "+threadID+" ("+err.Error()+"), sending as regular message")

		msg.Trailing = text

		return false
	}

	u.touchActivity()
	u.setMsgLast(channelID, msgID, threadID)

	if !toUser {
		u.addRepliedThread(channelID, threadID)
		u.saveLastViewedAt(channelID)
	} else {
		u.saveLastViewedAt(u.br.GetChannelID(u.ctx, channelID, ""))
		u.maybePushDMTopicForUser(channelID, msg.Params[0])
	}

	if u.br.BridgeConfig().PrefixContext || u.br.BridgeConfig().SuffixContext {
		u.prefixContext(channelID, msgID, threadID, "posted_self")
	}

	return true
}

func threadMsgChannel(s Server, u *User, msg *irc.Message, channelID string) bool {
	logger.Trace("entering threadMsgChannel")
	return threadMsgChannelUser(s, u, msg, channelID, false)
}

func threadMsgUser(s Server, u *User, msg *irc.Message, toUser string) bool {
	return threadMsgChannelUser(s, u, msg, toUser, true)
}

type quoteLimit struct {
	count int
	unit  byte // 'l', 'w', or 'c'; 0 when unset
}

type parsedQuote struct {
	threadID          string
	postID            string
	text              string
	limit             quoteLimit
	forceThreaded     bool
	forceUnthreaded   bool
	hasExplicitThread bool
}

func parseQuoteLimit(countStr, unitStr string) quoteLimit {
	if countStr == "" || unitStr == "" {
		return quoteLimit{}
	}

	n, err := strconv.Atoi(countStr)
	if err != nil || n <= 0 {
		return quoteLimit{}
	}

	return quoteLimit{
		count: n,
		unit:  strings.ToLower(unitStr)[0],
	}
}

func resolveQuoteID(u *User, rawID, channelID string, preferThreadRoot bool) string {
	switch {
	case rawID == "!!", rawID == "!$":
		resolved, _ := u.resolveHistoryPostID(channelID, rawID, preferThreadRoot)
		return resolved
	case len(rawID) == 3:
		id, err := strconv.ParseInt(rawID, 16, 0)
		if err != nil {
			logger.Errorf("couldn't parseint %s: %s", rawID, err)

			return ""
		}

		u.msgMapIndexMutex.RLock()
		defer u.msgMapIndexMutex.RUnlock()

		return u.msgMapIndex[channelID][int(id)]
	default:
		return rawID
	}
}

func parseQuoteMsg(u *User, msg *irc.Message, channelID string) (parsedQuote, bool) {
	switch {
	case strings.HasPrefix(msg.Trailing, "@@"):
		if matches := parseSelfQuoteMsgRegExp.FindStringSubmatch(msg.Trailing); len(matches) == 5 {
			return parsedQuote{
				postID: resolveQuoteID(u, matches[1], channelID, false),
				text:   matches[4],
				limit:  parseQuoteLimit(matches[2], matches[3]),
			}, true
		}

		if matches := parseCrossQuoteMsgRegExp.FindStringSubmatch(msg.Trailing); len(matches) == 6 {
			return parsedQuote{
				threadID:          resolveQuoteID(u, matches[1], channelID, true),
				postID:            resolveQuoteID(u, matches[4], channelID, false),
				text:              matches[5],
				limit:             parseQuoteLimit(matches[2], matches[3]),
				forceThreaded:     true,
				hasExplicitThread: true,
			}, true
		}
	case strings.HasPrefix(msg.Trailing, ">"):
		if matches := parseUnthreadedQuoteMsgRegExp.FindStringSubmatch(msg.Trailing); len(matches) == 5 {
			return parsedQuote{
				postID:          resolveQuoteID(u, matches[3], channelID, false),
				text:            matches[4],
				limit:           parseQuoteLimit(matches[1], matches[2]),
				forceUnthreaded: true,
			}, true
		}
	}

	return parsedQuote{}, false
}

func stripLeadingBlockquote(text string) string {
	lines := strings.Split(text, "\n")

	i := 0
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, ">") {
			i++

			continue
		}

		break
	}

	if i == 0 {
		return text
	}

	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}

	if i >= len(lines) {
		return text
	}

	return strings.Join(lines[i:], "\n")
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func hasUnclosedCodeFence(text string) bool {
	fences := 0

	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fences++
		}
	}

	return fences%2 == 1
}

func appendQuoteEllipsis(prefix, ellipsis string) string {
	prefix = strings.TrimRight(prefix, " \t\r\n")
	if hasUnclosedCodeFence(prefix) {
		return prefix + "\n```\n" + ellipsis
	}

	return prefix + " " + ellipsis
}

func limitQuoteLines(text string, maxLines int, ellipsis string) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text
	}

	kept := strings.Join(lines[:maxLines], "\n")
	if hasUnclosedCodeFence(kept) {
		kept += "\n```"
	}

	return kept + "\n" + ellipsis
}

func limitQuoteWords(text string, maxWords int, ellipsis string) string {
	inWord := false
	words := 0
	endIdx := 0

	for i := range len(text) {
		if isASCIIWhitespace(text[i]) {
			inWord = false

			continue
		}

		if !inWord {
			words++
			if words > maxWords {
				return appendQuoteEllipsis(text[:endIdx], ellipsis)
			}

			inWord = true
		}

		if words == maxWords {
			endIdx = i + 1
		}
	}

	return text
}

func limitQuoteBytes(text string, maxBytes int, ellipsis string) string {
	if len(text) <= maxBytes {
		return text
	}

	cut := maxBytes
	for cut < len(text) && !isASCIIWhitespace(text[cut]) {
		cut++
	}

	if strings.TrimSpace(text[cut:]) == "" {
		return text
	}

	return appendQuoteEllipsis(text[:cut], ellipsis)
}

func applyQuoteLimit(text string, ql quoteLimit, ellipsis string) string {
	if ql.count <= 0 || ql.unit == 0 || text == "" {
		return text
	}

	switch ql.unit {
	case 'l':
		return limitQuoteLines(text, ql.count, ellipsis)
	case 'w':
		return limitQuoteWords(text, ql.count, ellipsis)
	case 'c':
		return limitQuoteBytes(text, ql.count, ellipsis)
	default:
		return text
	}
}

func resolveQuoteAuthor(author *bridge.UserInfo, mode string) string {
	if author == nil {
		return ""
	}

	var name string

	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "off", "none", "false", "disabled": //nolint:goconst
		return ""
	case "nick":
		name = cmp.Or(author.Nick, author.Username, author.DisplayName, author.Real)
	default:
		name = cmp.Or(author.DisplayName, author.Real, author.Nick, author.Username)
	}

	// Avoid accidental @mentions on the remote platform when quoting someone.
	name = strings.TrimLeft(strings.TrimSpace(name), "@")
	name = strings.NewReplacer("\r", " ", "\n", " ").Replace(name)

	return strings.TrimSpace(name)
}

func truncateUTF8(s string, maxBytes int, ellipsis string) string {
	if maxBytes <= 0 {
		return ""
	}

	if len(s) <= maxBytes {
		return s
	}

	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}

	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return strings.TrimRight(s[:cut], " \t\n") + ellipsis
}

const quoteASCIIEllipsis = "..."

func formatQuotedMessage(post *bridge.QuotedPost, replyText, quoteAuthor, protocol string, postLimit int, ql quoteLimit, unicode bool) string {
	ellipsis := quoteASCIIEllipsis
	if unicode {
		ellipsis = "…"
	}

	body := strings.ReplaceAll(post.Text, "\r\n", "\n")
	body = strings.Trim(body, "\r\n")
	body = stripLeadingBlockquote(body)
	body = applyQuoteLimit(body, ql, ellipsis)

	var header string

	if author := resolveQuoteAuthor(post.Author, quoteAuthor); author != "" {
		if protocol == serviceSlack {
			header = "> *" + author + "* wrote:\n"
		} else {
			header = "> **" + author + "** wrote:\n"
		}
	}

	lines := strings.Split(body, "\n")

	var qb strings.Builder

	qb.Grow(len(header) + len(body) + len(lines)*2 + len(replyText) + 2)
	qb.WriteString(header)

	for i, line := range lines {
		if i > 0 {
			qb.WriteByte('\n')
		}

		if strings.TrimSpace(line) == "" {
			qb.WriteByte('>')
		} else {
			qb.WriteString("> ")
			qb.WriteString(line)
		}
	}

	quotedBlock := qb.String()
	// Reserve room for "\n\n" + replyText if the bridge advertises a post size limit.
	if postLimit > 0 {
		maxQuoteBytes := postLimit - len(replyText) - 2
		if maxQuoteBytes > len(header)+len(ellipsis)+1 && len(quotedBlock) > maxQuoteBytes {
			quotedBlock = truncateUTF8(quotedBlock, maxQuoteBytes, ellipsis)
		}
	}

	return quotedBlock + "\n\n" + replyText
}

func quoteMsgChannelUser(s Server, u *User, msg *irc.Message, channelID string, toUser bool) bool {
	pq, matched := parseQuoteMsg(u, msg, channelID)
	if !matched {
		return false
	}

	query := msg.Params[0]
	if pq.hasExplicitThread && pq.threadID == "" {
		sendDeliveryError(s, u, query, "could not quote: thread ID not found")

		return true
	}

	if pq.postID == "" {
		sendDeliveryError(s, u, query, "could not quote: message ID not found")

		return true
	}

	brCfg := u.br.BridgeConfig()
	threaded := pq.forceThreaded || (!pq.forceUnthreaded && brCfg.QuoteThreaded)

	var (
		msgID        string
		threadRootID string
		err          error
	)

	if qs, ok := u.br.(bridge.QuoteSender); ok {
		if toUser {
			msgID, threadRootID, err = qs.MsgUserQuote(u.ctx, channelID, pq.threadID, pq.postID, threaded, pq.text)
		} else {
			msgID, threadRootID, err = qs.MsgChannelQuote(u.ctx, channelID, pq.threadID, pq.postID, threaded, pq.text)
		}
	} else {
		msgID, threadRootID, err = sendMarkdownQuote(u, channelID, pq, threaded, toUser)
	}

	if err != nil {
		sendDeliveryError(s, u, query, "could not quote post "+pq.postID+": "+err.Error())

		return true
	}

	u.touchActivity()
	u.setMsgLast(channelID, msgID, threadRootID)

	if !toUser {
		u.addRepliedThread(channelID, threadOrMsgID(threadRootID, msgID))
		u.saveLastViewedAt(channelID)
	} else {
		u.saveLastViewedAt(u.br.GetChannelID(u.ctx, channelID, ""))
		u.maybePushDMTopicForUser(channelID, msg.Params[0])
	}

	if brCfg.PrefixContext || brCfg.SuffixContext {
		u.prefixContext(channelID, msgID, threadRootID, "posted_self")
	}

	return true
}

func sendMarkdownQuote(u *User, channelID string, pq parsedQuote, threaded, toUser bool) (string, string, error) {
	pg, ok := u.br.(bridge.PostGetter)
	if !ok {
		return "", "", errors.New("quoting is not supported on this bridge")
	}

	lookupChannelID := channelID
	if toUser {
		lookupChannelID = u.br.GetDMChannelID(u.ctx, channelID)
	}

	quotedPost, err := pg.GetPost(u.ctx, lookupChannelID, pq.postID)
	if err != nil {
		return "", "", err
	}

	if quotedPost == nil || strings.TrimSpace(quotedPost.Text) == "" {
		return "", "", errors.New("original message has no text")
	}

	formatted := formatQuotedMessage(
		quotedPost,
		pq.text,
		u.br.BridgeConfig().QuoteAuthor,
		u.br.Protocol(),
		u.br.GetPostSizeLimit(),
		pq.limit,
		u.br.FormatterConfig().Unicode,
	)

	threadRootID := ""

	if threaded {
		if pq.threadID != "" {
			threadRootID = pq.threadID
		} else {
			threadRootID = pq.postID
			if quotedPost.ParentID != "" {
				threadRootID = quotedPost.ParentID
			}
		}
	}

	var msgID string

	switch {
	case toUser && threadRootID != "":
		msgID, err = u.br.MsgUserThread(u.ctx, channelID, threadRootID, formatted)
	case toUser:
		msgID, err = u.br.MsgUser(u.ctx, channelID, formatted)
	case threadRootID != "":
		msgID, err = u.br.MsgChannelThread(u.ctx, channelID, threadRootID, formatted)
	default:
		msgID, err = u.br.MsgChannel(u.ctx, channelID, formatted)
	}

	return msgID, threadRootID, err
}

func quoteMsgChannel(s Server, u *User, msg *irc.Message, channelID string) bool {
	logger.Trace("entering quoteMsgChannel")

	return quoteMsgChannelUser(s, u, msg, channelID, false)
}

func quoteMsgUser(s Server, u *User, msg *irc.Message, toUser string) bool {
	return quoteMsgChannelUser(s, u, msg, toUser, true)
}

// CmdQuit is a handler for the /QUIT command.
func CmdQuit(s Server, u *User, msg *irc.Message) error {
	partMsg := msg.Trailing

	_ = s.EncodeMessage(u, irc.QUIT, []string{}, partMsg)
	_ = s.EncodeMessage(u, irc.ERROR, []string{}, "You will be missed.")

	s.Quit(u, partMsg)

	return nil
}

func resolveDMThread(u *User, toUser *User, hexID string) (string, string) {
	var dmChannelID string

	if u.br != nil {
		dmChannelID = u.br.GetDMChannelID(u.ctx, toUser.User)
	}

	if dmChannelID != "" {
		postID := u.getPostIDFromHex(dmChannelID, hexID)
		if postID != "" {
			return postID, dmChannelID
		}
	}

	postID := u.getPostIDFromHex(toUser.User, hexID)
	if postID != "" {
		return postID, toUser.User
	}

	if dmChannelID != "" {
		return "", dmChannelID
	}

	return "", toUser.User
}

func getTargetChannelID(s Server, u *User, channelName string) string {
	if ch, ok := s.HasChannel(channelName); ok {
		return ch.ID()
	}

	toUser, ok := s.HasUser(channelName)
	if !ok {
		return ""
	}

	if u.br != nil {
		dmChannelID := u.br.GetDMChannelID(u.ctx, toUser.User)
		if dmChannelID != "" {
			return dmChannelID
		}
	}

	return toUser.User
}

func resolveThreadTarget(s Server, u *User, channelName, threadID string) string {
	cleanID := strings.TrimPrefix(threadID, "@@")
	if cleanID == "" {
		return channelName
	}

	if len(cleanID) == 3 && isAllInAlphabet(cleanID, "0123456789abcdef") {
		var channelID, postID string

		if ch, ok := s.HasChannel(channelName); ok {
			channelID = ch.ID()
			postID = u.getPostIDFromHex(channelID, cleanID)
		} else if toUser, ok := s.HasUser(channelName); ok {
			postID, channelID = resolveDMThread(u, toUser, cleanID)
		}

		if postID == "" {
			logger.Tracef("resolveThreadTarget: failed to resolve %s in channel %s (%s)", threadID, channelName, channelID)

			return ""
		}

		logger.Tracef("resolveThreadTarget: resolved %s in channel %s (%s) to post %s", threadID, channelName, channelID, postID)

		return "@@" + postID
	}

	br := u.currentBridge()
	if br == nil {
		return ""
	}

	targetChannelID := ""
	if channelName != "" {
		targetChannelID = getTargetChannelID(s, u, channelName)
	}

	postID := resolveBridgePostID(u, targetChannelID, cleanID)
	if postID == "" {
		return ""
	}

	if channelName == "" {
		return "@@" + postID
	}

	postChannelID := br.GetPostChannelID(u.ctx, postID)
	if targetChannelID != "" && postChannelID == targetChannelID {
		return "@@" + postID
	}

	if postChannelID == "" {
		logger.Tracef("resolveThreadTarget: channel of post %s unknown (not cached?), cannot verify it belongs to channel %s (%s)", threadID, channelName, targetChannelID)

		return ""
	}

	logger.Tracef("resolveThreadTarget: post %s is in channel %s, not channel %s (%s)", threadID, postChannelID, channelName, targetChannelID)

	return ""
}

func CmdTagMsg(s Server, u *User, msg *irc.Message) error {
	if len(msg.Params) == 0 {
		return nil
	}

	target := msg.Params[0]

	if len(msg.Params) > 1 {
		channelName := target

		target = resolveThreadTarget(s, u, channelName, msg.Params[1])
		if target == "" && u.br != nil && u.br.Protocol() == serviceMatrix {
			// Matrix typing is room-scoped; falling back to the channel would show phantom typing in the main room.
			return nil
		}

		if target == "" {
			// Unresolvable thread root (e.g. evicted from a cache): typing is still valid for the channel.
			target = channelName
		}
	} else if strings.HasPrefix(target, "@@") {
		target = resolveThreadTarget(s, u, "", target)
	}

	if target == "" {
		return nil
	}

	if u.br != nil {
		u.br.SendTyping(u.ctx, target)
	}

	return nil
}

// CmdTopic is a handler for the /TOPIC command.
//
//nolint:funlen,gocyclo
func CmdTopic(s Server, u *User, msg *irc.Message) error {
	channelname := msg.Params[0]
	if channelname == "" || u.br == nil {
		return nil
	}

	if len(msg.Params) > 1 && msg.Trailing == "" {
		msg.Trailing = strings.Join(msg.Params[1:], " ")
	}

	if ch, exists := s.HasChannel(channelname); exists { //nolint:nestif
		if msg.Trailing != "" || msg.EmptyTrailing {
			rawOld := u.br.Topic(u.ctx, ch.ID())
			newTopic := u.mergeTopicEdit(rawOld, msg.Trailing)

			err := u.br.SetTopic(u.ctx, ch.ID(), newTopic)
			if err != nil {
				return s.EncodeMessage(u, irc.ERR_CHANOPRIVSNEEDED, []string{nickOrStar(u), channelname}, err.Error())
			}

			ch.Topic(u, u.formatTopic(newTopic))
		} else {
			r := make([]*irc.Message, 0, ch.Len()+1)

			t := ch.GetTopic()
			if t == "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{u.Nick, channelname},
					Command:  irc.RPL_NOTOPIC,
					Trailing: "No topic is set",
				})
			} else {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{u.Nick, channelname},
					Command:  irc.RPL_TOPIC,
					Trailing: t,
				})
			}

			return u.Encode(r...)
		}

		return nil
	}

	if toUser, exists := s.HasUser(channelname); exists { //nolint:nestif
		dmChannelID := u.br.GetDMChannelID(u.ctx, toUser.User)
		if dmChannelID == "" {
			return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), channelname}, "No such nick/channel")
		}

		if msg.Trailing != "" || msg.EmptyTrailing {
			rawOld := u.br.Topic(u.ctx, dmChannelID)
			newTopic := u.mergeTopicEdit(rawOld, msg.Trailing)

			err := u.br.SetTopic(u.ctx, dmChannelID, newTopic)
			if err != nil {
				return s.EncodeMessage(u, irc.ERR_CHANOPRIVSNEEDED, []string{nickOrStar(u), channelname}, err.Error())
			}

			_ = u.pushDMTopic(dmChannelID, toUser.Nick, newTopic, true)

			return nil
		}

		t := u.formatTopic(u.br.Topic(u.ctx, dmChannelID))
		u.recordDMTopic(dmChannelID, t)

		if t == "" {
			return s.EncodeMessage(u, irc.RPL_NOTOPIC, []string{u.Nick, channelname}, "No topic is set")
		}

		return s.EncodeMessage(u, irc.RPL_TOPIC, []string{u.Nick, channelname}, t)
	}

	if strings.HasPrefix(channelname, "#") || strings.HasPrefix(channelname, "&") {
		return s.EncodeMessage(u, irc.ERR_NOSUCHCHANNEL, []string{nickOrStar(u), channelname}, "No such channel")
	}

	return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), channelname}, "No such nick/channel")
}

// CmdWho is a handler for the /WHO command.
func CmdWho(s Server, u *User, msg *irc.Message) error {
	// TODO: Use opFilter
	// := len(msg.Params) >= 2 && msg.Params[1] == "o"
	mask := msg.Params[0]

	// TODO: Handle arbitrary masks, not just channels
	ch, exists := s.HasChannel(mask)
	if !exists {
		return s.EncodeMessage(u, irc.RPL_ENDOFWHO, []string{nickOrStar(u), mask}, "End of /WHO list.")
	}

	users := ch.Users()

	sort.Slice(users, func(i, j int) bool {
		return users[i].Nick < users[j].Nick
	})

	numUsers := len(users)

	r := make([]*irc.Message, numUsers+1)
	messages := make([]irc.Message, numUsers+1)
	paramsBacking := make([]string, numUsers*7)

	statuses, _ := u.br.StatusUsers(u.ctx)

	prefix := s.Prefix()
	myNick := u.Nick

	for i, other := range users {
		status := "H"
		if !u.br.IsOnline(statuses[other.User]) {
			status = "G"
		}

		pIdx := i * 7
		params := paramsBacking[pIdx : pIdx+7 : pIdx+7]
		params[0] = myNick
		params[1] = mask
		params[2] = other.User
		params[3] = other.Host
		params[4] = "*"
		params[5] = other.Nick
		params[6] = status

		// <me> <channel> <user> <host> <server> <nick> [H/G]: 0 <real>
		messages[i] = irc.Message{
			Prefix:   prefix,
			Params:   params,
			Command:  irc.RPL_WHOREPLY,
			Trailing: "0 " + sanitizeIRCTrailing(other.Real),
		}

		r[i] = &messages[i]
	}

	messages[numUsers] = irc.Message{
		Prefix:   prefix,
		Params:   []string{myNick, mask},
		Command:  irc.RPL_ENDOFWHO,
		Trailing: "End of /WHO list.",
	}
	r[numUsers] = &messages[numUsers]

	return u.Encode(r...)
}

// sorcix/irc doesn't support these yet
const (
	RPL_WHOISBOT     = "335"
	RPL_WHOISSPECIAL = "320"
)

func sanitizeIRCTrailing(s string) string {
	if !strings.ContainsAny(s, "\r\n\x00") {
		return s
	}

	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\x00' {
			return ' '
		}

		return r
	}, s)
}

// CmdWhois is a handler for the /WHOIS command.
//
//nolint:funlen,gocognit,gocyclo
func CmdWhois(s Server, u *User, msg *irc.Message) error {
	who := msg.Params[0]
	if _, ok := s.HasUser(msg.Params[0]); ok { //nolint:nestif
		other, _ := s.HasUser(who)
		br := u.currentBridge()
		isLocalService := other.Conn == nil && other.Host == serviceName

		var r []*irc.Message

		r = append(r, &irc.Message{
			Prefix:   s.Prefix(),
			Params:   []string{u.Nick, other.Nick, other.User, other.Host, "*"},
			Command:  irc.RPL_WHOISUSER,
			Trailing: sanitizeIRCTrailing(other.Real),
		})

		seen := make(map[string]struct{})
		uChannels := make([]string, 0, len(u.channels))

		for _, ch := range u.Channels() {
			if ch.HasUser(other) {
				chStr := ch.String()
				cleanName := strings.TrimPrefix(chStr, "#")
				seen[cleanName] = struct{}{}

				uChannels = append(uChannels, chStr)
			}
		}

		sort.Strings(uChannels)

		var otherChannels []string

		for _, ch := range other.Channels() {
			chStr := ch.String()
			cleanName := strings.TrimPrefix(chStr, "#")

			if _, ok := seen[cleanName]; !ok {
				seen[cleanName] = struct{}{}

				otherChannels = append(otherChannels, chStr)
			}
		}

		if br != nil && !isLocalService {
			remoteChannels, err := br.GetUserChannels(u.ctx, other.User)
			if err == nil {
				for _, name := range remoteChannels {
					cleanName := strings.TrimPrefix(name, "#")
					if _, ok := seen[cleanName]; !ok {
						seen[cleanName] = struct{}{}
						otherChannels = append(otherChannels, "#"+cleanName)
					}
				}
			}
		}

		sort.Strings(otherChannels)

		allChannels := make([]string, 0, len(uChannels)+len(otherChannels))
		allChannels = append(allChannels, uChannels...)
		allChannels = append(allChannels, otherChannels...)

		maxLineLen := u.maxLineLength()
		maxTrailingLen := max(min(maxLineLen, wireTextBudget(s.Prefix(), irc.RPL_WHOISCHANNELS, u.Nick+" "+other.Nick, maxLineLen)), 1)

		var line strings.Builder
		for _, chStr := range allChannels {
			if line.Len() > 0 && line.Len()+1+len(chStr) > maxTrailingLen {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{u.Nick, other.Nick},
					Command:  irc.RPL_WHOISCHANNELS,
					Trailing: line.String(),
				})
				line.Reset()
			}

			if line.Len() > 0 {
				line.WriteByte(' ')
			}

			line.WriteString(chStr)
		}

		if line.Len() > 0 {
			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{u.Nick, other.Nick},
				Command:  irc.RPL_WHOISCHANNELS,
				Trailing: line.String(),
			})
		}

		var otherUser *bridge.UserInfo
		if br != nil && !isLocalService {
			otherUser = br.GetUser(u.ctx, other.User)
		}

		if otherUser != nil && !strings.Contains(otherUser.Roles, "bot") {
			if otherUser.Email != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{u.Nick, other.Nick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "email: " + sanitizeIRCTrailing(otherUser.Email),
				})
			}

			if otherUser.Phone != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{u.Nick, other.Nick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "phone: " + sanitizeIRCTrailing(otherUser.Phone),
				})
			}

			if otherUser.Directory != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{u.Nick, other.Nick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "directory: " + sanitizeIRCTrailing(otherUser.Directory),
				})
			}

			if otherUser.Position != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{u.Nick, other.Nick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "position: " + sanitizeIRCTrailing(otherUser.Position),
				})
			}
		}

		if otherUser != nil && otherUser.Photo != "" {
			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{u.Nick, other.Nick},
				Command:  RPL_WHOISSPECIAL,
				Trailing: "photo: " + sanitizeIRCTrailing(otherUser.Photo),
			})
		}

		if br != nil && !isLocalService {
			if detailer, ok := br.(bridge.UserDetailer); ok {
				photo, secure := detailer.UserDetails(u.ctx, other.User)

				if photo != "" {
					r = append(r, &irc.Message{
						Prefix:   s.Prefix(),
						Params:   []string{u.Nick, other.Nick},
						Command:  RPL_WHOISSPECIAL,
						Trailing: "photo: " + sanitizeIRCTrailing(photo),
					})
				}

				if secure {
					r = append(r, &irc.Message{
						Prefix:   s.Prefix(),
						Params:   []string{u.Nick, other.Nick},
						Command:  RPL_WHOISSPECIAL,
						Trailing: "secure: verified",
					})
				}
			}

			status, _ := br.StatusUser(u.ctx, other.User)

			if status != "" {
				if !br.IsOnline(status) {
					r = append(r, &irc.Message{
						Prefix:   s.Prefix(),
						Params:   []string{u.Nick, other.Nick},
						Command:  irc.RPL_AWAY,
						Trailing: sanitizeIRCTrailing(utils.EmojiReplaceAliases(status, br.FormatterConfig().CustomEmoji)),
					})
				} else if status != statusOnline {
					r = append(r, &irc.Message{
						Prefix:   s.Prefix(),
						Params:   []string{u.Nick, other.Nick},
						Command:  RPL_WHOISSPECIAL,
						Trailing: sanitizeIRCTrailing(utils.EmojiReplaceAliases(status, br.FormatterConfig().CustomEmoji)),
					})
				}
			}
		}

		if isLocalService {
			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{u.Nick, other.Nick},
				Command:  irc.RPL_WHOISOPERATOR,
				Trailing: "is a Network Service",
			})
		} else if strings.Contains(other.Roles, "bot") || (otherUser != nil && strings.Contains(otherUser.Roles, "bot")) {
			protocol := "Mattermost"

			if br != nil {
				if p := br.Protocol(); p != "" {
					protocol = strings.ToUpper(p[:1]) + p[1:]
				}
			}

			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{u.Nick, other.Nick},
				Command:  RPL_WHOISBOT,
				Trailing: "is a bot (🤖) on " + protocol,
			})
		}

		r = append(r, &irc.Message{
			Prefix:   s.Prefix(),
			Params:   []string{u.Nick, other.Nick},
			Command:  irc.RPL_ENDOFWHOIS,
			Trailing: "End of /WHOIS list.",
		})

		return u.Encode(r...)
	}

	return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), who}, "No such nick/channel")
}

//nolint:funlen,gocyclo
func parseCTCP(s Server, u *User, target string, text string) bool {
	if !strings.HasPrefix(text, "\x01") || !strings.HasSuffix(text, "\x01") {
		return false
	}

	content := strings.Trim(text, "\x01")
	parts := strings.SplitN(content, " ", 2)
	cmd := strings.ToUpper(parts[0])

	if cmd == "ACTION" {
		// Allow /me actions to proceed to standard message handling
		return false
	}

	// Drop channel-wide CTCP queries locally (#channel, &messages, etc.)
	if strings.HasPrefix(target, "#") || strings.HasPrefix(target, "&") {
		return true
	}

	// Determine the origin prefix for the CTCP reply
	var prefix *irc.Prefix
	if targetUser, exists := s.HasUser(target); exists {
		prefix = targetUser.Prefix()
	} else if target == s.Name() {
		prefix = s.Prefix()
	} else {
		prefix = &irc.Prefix{Name: target}
	}

	switch cmd {
	case "PING":
		payload := ""
		if len(parts) > 1 {
			payload = " " + parts[1]
		}

		start := time.Now()

		if u.br != nil {
			pingCtx, cancel := context.WithTimeout(u.ctx, 3*time.Second)
			_ = u.br.Ping(pingCtx)

			cancel()
		}

		if payload == "" {
			payload = fmt.Sprintf(" %d %d", start.Unix(), start.Nanosecond()/1000)
		}

		_ = u.Encode(&irc.Message{
			Prefix:   prefix,
			Command:  irc.NOTICE,
			Params:   []string{u.Nick},
			Trailing: fmt.Sprintf("\x01PING%s\x01", payload),
		})

		return true

	case "TIME":
		_ = u.Encode(&irc.Message{
			Prefix:   prefix,
			Command:  irc.NOTICE,
			Params:   []string{u.Nick},
			Trailing: fmt.Sprintf("\x01TIME %s\x01", time.Now().Format(time.RFC1123)),
		})

		return true

	case "USERINFO":
		var info string

		if targetUser, exists := s.HasUser(target); exists && targetUser.UserInfo != nil {
			fullName := strings.TrimSpace(targetUser.FirstName + " " + targetUser.LastName)
			switch {
			case fullName != "":
				info = fullName
			case targetUser.Real != "":
				info = targetUser.Real
			case targetUser.DisplayName != "":
				info = targetUser.DisplayName
			default:
				info = targetUser.Nick
			}
		} else if target == s.Name() {
			info = fmt.Sprintf("%s IRC bridge", s.Name())
		} else {
			info = target
		}

		_ = u.Encode(&irc.Message{
			Prefix:   prefix,
			Command:  irc.NOTICE,
			Params:   []string{u.Nick},
			Trailing: fmt.Sprintf("\x01USERINFO %s\x01", info),
		})

		return true

	case "VERSION":
		ver := fmt.Sprintf("%s %s", s.Name(), s.Version())
		if features := s.Features(); features != "" {
			ver += " [" + features + "]"
		}

		_ = u.Encode(&irc.Message{
			Prefix:   prefix,
			Command:  irc.NOTICE,
			Params:   []string{u.Nick},
			Trailing: fmt.Sprintf("\x01VERSION %s\x01", ver),
		})

		return true

	default:
		// Silently drop unhandled queries (CLIENTINFO, DCC, etc.)
		return true
	}
}

func sendDeliveryError(s Server, u *User, target, reason string) {
	reason = sanitizeIRCTrailing(reason)

	if _, ok := s.HasChannel(target); ok || strings.HasPrefix(target, "#") || strings.HasPrefix(target, "&") || strings.HasPrefix(target, "!") {
		_ = s.EncodeMessage(u, irc.ERR_CANNOTSENDTOCHAN, []string{u.Nick, target}, reason)

		return
	}

	fromUser := u

	br := u.currentBridge()
	if br != nil {
		svc, ok := s.HasUser(br.Protocol())
		if ok {
			fromUser = svc
		}
	}

	u.MsgSpoofUser(fromUser, target, reason)
}

func shortenMsg(u *User, text string) string {
	useUnicode := false

	br := u.currentBridge()
	if br != nil {
		useUnicode = br.FormatterConfig().Unicode
	}

	return utils.FormatAndShortenSummary(text, utils.SummaryOpts{
		DisableMarkdown: true,
		DisableEmoji:    true,
		MaxLength:       30,
		Unicode:         useUnicode,
	})
}
