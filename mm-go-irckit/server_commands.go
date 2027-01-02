package irckit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
)

var sharedDefaultCommands = commands{
	irc.AWAY:    {Command: irc.AWAY, Call: CmdAway, LoggedIn: true},
	irc.CAP:     {Command: irc.CAP, Call: CmdCap},
	irc.ISON:    {Command: irc.ISON, Call: CmdIson},
	irc.INVITE:  {Command: irc.INVITE, Call: CmdInvite, LoggedIn: true, MinParams: 2},
	irc.JOIN:    {Command: irc.JOIN, Call: CmdJoin, MinParams: 1, LoggedIn: true},
	irc.KICK:    {Command: irc.KICK, Call: CmdKick, MinParams: 2, LoggedIn: true},
	irc.LIST:    {Command: irc.LIST, Call: CmdList, LoggedIn: true},
	irc.LUSERS:  {Command: irc.LUSERS, Call: CmdLusers},
	irc.MODE:    {Command: irc.MODE, Call: CmdMode, MinParams: 1, LoggedIn: true},
	irc.MOTD:    {Command: irc.MOTD, Call: CmdMotd},
	irc.NAMES:   {Command: irc.NAMES, Call: CmdNames, MinParams: 0, LoggedIn: true},
	irc.NICK:    {Command: irc.NICK, Call: CmdNick, MinParams: 1},
	irc.PART:    {Command: irc.PART, Call: CmdPart, MinParams: 1, LoggedIn: true},
	irc.PING:    {Command: irc.PING, Call: CmdPing},
	irc.PRIVMSG: {Command: irc.PRIVMSG, Call: CmdPrivMsg, MinParams: 1},
	irc.QUIT:    {Command: irc.QUIT, Call: CmdQuit},
	"TAGMSG":    {Command: "TAGMSG", Call: CmdTagMsg, MinParams: 1, LoggedIn: true}, //nolint:goconst
	irc.TOPIC:   {Command: irc.TOPIC, Call: CmdTopic, MinParams: 1, LoggedIn: true},
	irc.WHO:     {Command: irc.WHO, Call: CmdWho, MinParams: 1, LoggedIn: true},
	irc.WHOIS:   {Command: irc.WHOIS, Call: CmdWhois, MinParams: 1, LoggedIn: true},
}

func DefaultCommands() Commands {
	return &defaultCommands{base: sharedDefaultCommands}
}

func CmdAway(s Server, u *User, msg *irc.Message) error {
	nick := u.getNick()

	awayText := msg.Trailing
	if awayText == "" && len(msg.Params) > 0 {
		awayText = strings.Join(msg.Params, " ")
	}

	br := u.currentBridge()
	if br != nil && br.BridgeConfig().DisableAway {
		if awayText == "" {
			u.away.Store(false)

			return s.EncodeMessage(u, irc.RPL_UNAWAY, []string{nick}, "You are no longer marked as being away")
		}

		return s.EncodeMessage(u, irc.RPL_NOWAWAY, []string{nick}, "You have been marked as being away")
	}

	u.statusMu.Lock()

	if awayText == "" {
		u.away.Store(false)
		u.setSelfStatus(statusOnline)
		u.touchActivity()

		if br != nil {
			_ = br.SetStatus(u.sessionContext(), statusOnline)
		}

		u.statusMu.Unlock()

		return s.EncodeMessage(u, irc.RPL_UNAWAY, []string{nick}, "You are no longer marked as being away")
	}

	u.away.Store(true)
	u.setSelfStatus(statusAway)

	if br != nil {
		_ = br.SetStatus(u.sessionContext(), statusAway)
	}

	u.statusMu.Unlock()

	return s.EncodeMessage(u, irc.RPL_NOWAWAY, []string{nick}, "You have been marked as being away")
}

func serverTimeEnabled(u *User) bool {
	return u != nil && u.userSession != nil && u.cfg != nil && u.cfg.Current().ServerTime
}

func capReplyTarget(s Server, u *User) string {
	if srv, ok := s.(*server); ok {
		srv.RLock()
		registered := srv.hasUserPointerLocked(u, u.ID())
		srv.RUnlock()

		if !registered {
			return "*"
		}
	}

	return nickOrStar(u)
}

//nolint:funlen,gocognit,gocyclo
func CmdCap(s Server, u *User, msg *irc.Message) error {
	params := msg.Params
	trailing := msg.Trailing

	if len(params) == 0 && trailing != "" {
		params = []string{trailing}
		trailing = ""
	}

	if len(params) < 1 {
		return nil
	}

	target := capReplyTarget(s, u)
	allowServerTime := serverTimeEnabled(u)
	subcommand := strings.ToUpper(params[0])

	switch subcommand {
	case irc.CAP_LS:
		lsCaps := "message-tags"
		if allowServerTime {
			lsCaps = "message-tags server-time"
		}

		_ = u.Encode(&irc.Message{
			Prefix:        s.Prefix(),
			Command:       irc.CAP,
			Params:        []string{target, irc.CAP_LS},
			Trailing:      lsCaps,
			EmptyTrailing: true,
		})

	case irc.CAP_LIST:
		var enabled []string

		u.capsMu.RLock()

		for capName, active := range u.Caps {
			if active && (capName != capServerTime || allowServerTime) {
				enabled = append(enabled, capName)
			}
		}

		u.capsMu.RUnlock()

		sort.Strings(enabled)

		_ = u.Encode(&irc.Message{
			Prefix:        s.Prefix(),
			Command:       irc.CAP,
			Params:        []string{target, irc.CAP_LIST},
			Trailing:      strings.Join(enabled, " "),
			EmptyTrailing: true,
		})

	case irc.CAP_REQ:
		var reqParts []string
		if len(params) > 1 {
			reqParts = append(reqParts, params[1:]...)
		}

		if trailing != "" {
			reqParts = append(reqParts, trailing)
		}

		reqCaps := strings.Join(reqParts, " ")

		fields := strings.Fields(reqCaps)
		supported := true

		for _, capName := range fields {
			cleanCap, removing := strings.CutPrefix(capName, "-")

			switch {
			case cleanCap == "message-tags":
			case cleanCap == capServerTime && (allowServerTime || removing):
			default:
				supported = false
			}

			if !supported {
				break
			}
		}

		if supported && len(fields) > 0 {
			u.capsMu.Lock()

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

			u.capsMu.Unlock()

			// Ensure we are sending the ACK EXACTLY as IRCv3 expects.
			// IRC formatting: CAP * ACK :message-tags
			_ = u.Encode(&irc.Message{
				Prefix:        s.Prefix(),
				Command:       irc.CAP,
				Params:        []string{target, irc.CAP_ACK},
				Trailing:      reqCaps,
				EmptyTrailing: true,
			})
		} else {
			_ = u.Encode(&irc.Message{
				Prefix:        s.Prefix(),
				Command:       irc.CAP,
				Params:        []string{target, irc.CAP_NAK},
				Trailing:      reqCaps,
				EmptyTrailing: true,
			})
		}

	case irc.CAP_END:
		// Do nothing
	default:
		_ = s.EncodeMessage(u, "410", []string{target, subcommand}, "Invalid or unsupported CAP command")
	}

	return nil
}

func CmdInvite(s Server, u *User, msg *irc.Message) error {
	who := msg.Params[0]
	channel := msg.Params[1]

	other, ok := s.HasUser(who)
	if !ok {
		return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), who}, "No such nick/channel")
	}

	ch, exists := s.HasChannel(channel)
	if !exists {
		return s.EncodeMessage(u, irc.ERR_NOSUCHCHANNEL, []string{nickOrStar(u), channel}, "No such channel")
	}

	br := u.currentBridge()
	if br == nil {
		return nil
	}

	ctx := u.sessionContext()
	otherUser := other.getUser()

	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		level := u.redactLogLevel()
		logger.Tracef("inviting %s to %s", redactLogID(level, otherUser), redactLogID(level, ch.ID()))
	}

	err := br.Invite(ctx, ch.ID(), otherUser)
	if u.isSessionStale(br, ctx) {
		return nil
	}

	if err != nil {
		return err
	}

	return s.EncodeMessage(u, irc.RPL_INVITING, []string{nickOrStar(u), other.getNick(), ch.String()}, "")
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
			Params:   []string{u.getNick()},
			Trailing: strings.Join(on, " "),
		},
	)
}

func CmdKick(s Server, u *User, msg *irc.Message) error {
	channel := msg.Params[0]
	who := msg.Params[1]

	other, ok := s.HasUser(who)
	if !ok {
		return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), who}, "No such nick/channel")
	}

	ch, exists := s.HasChannel(channel)
	if !exists {
		return s.EncodeMessage(u, irc.ERR_NOSUCHCHANNEL, []string{nickOrStar(u), channel}, "No such channel")
	}

	br := u.currentBridge()
	if br == nil {
		return nil
	}

	ctx := u.sessionContext()

	err := br.Kick(ctx, ch.ID(), other.getUser())
	if u.isSessionStale(br, ctx) {
		return nil
	}

	return err
}

func joinActiveChannel(s Server, u *User, channelID string) {
	for range 2 {
		ch := s.Channel(channelID)
		if !errors.Is(ch.Join(u), errChannelUnlinked) {
			return
		}
	}
}

func notifyJoinNicklistFailure(s Server, u *User, proto, channel string) {
	errMsg := fmt.Sprintf("Warning: Failed to fetch the user list for %s (timeout). You have joined the channel, but the nicklist may be incomplete.", channel)

	if svc, ok := s.HasUser(proto); ok {
		u.MsgUser(svc, errMsg)

		return
	}

	level := u.redactLogLevel()
	if strings.ContainsAny(channel, " \t") || level.RedactChannels() {
		redactedChan := redactLogChannel(level, channel)
		if strings.ContainsAny(channel, " \t") {
			redactedChan = config.RedactLogPayload(channel)
		}

		redactedErrMsg := fmt.Sprintf("Warning: Failed to fetch the user list for %s (timeout). You have joined the channel, but the nicklist may be incomplete.", redactedChan)
		_ = u.encodeNoticeWithRedactedTrailing(&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.NOTICE,
			Params:   []string{u.getNick()},
			Trailing: errMsg,
		}, redactedErrMsg)

		return
	}

	_ = s.EncodeMessage(u, irc.NOTICE, []string{u.getNick()}, errMsg)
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
			if u.isSessionStale(br, ctx) {
				continue
			}

			logger.Errorf("Cannot join channel %s, id %s, err: %v", u.redactJoinTargetForLog(channelName), redactLogID(u.redactLogLevel(), channelID), u.redactErrForLog(err))

			_ = s.EncodeMessage(u, irc.ERR_INVITEONLYCHAN, []string{u.getNick(), channel}, "Cannot join channel (+i)")

			continue
		}

		if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
			logger.Tracef("Join channel %s, id %s, err: %v", u.redactJoinTargetForLog(channelName), redactLogID(u.redactLogLevel(), channelID), err)
		}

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
		logger.Warnf("Failed to sync nicklist for manual join to %s: %v", u.redactJoinTargetForLog(channelName), u.redactErrForLog(err))
		notifyJoinNicklistFailure(s, u, br.Protocol(), channel)
		joinActiveChannel(s, u, channelID)
	}

	return nil
}

func buildListMessages(prefix *irc.Prefix, myNick string, info map[string]string) ([]*irc.Message, int) {
	channelNames := make([]string, 0, len(info))
	for name := range info {
		channelNames = append(channelNames, name)
	}

	sort.Strings(channelNames)

	numCh := len(channelNames)
	r := make([]*irc.Message, numCh+2)
	messages := make([]irc.Message, numCh+2)
	paramsBacking := make([]string, numCh*3)

	messages[0] = irc.Message{
		Prefix:   prefix,
		Command:  irc.RPL_LISTSTART,
		Params:   []string{myNick},
		Trailing: "Channel Users Topic",
	}
	r[0] = &messages[0]

	for i, channelName := range channelNames {
		pIdx := i * 3
		params := paramsBacking[pIdx : pIdx+3 : pIdx+3]
		params[0] = myNick
		params[1] = channelName
		params[2] = "0"

		messages[i+1] = irc.Message{
			Prefix:        prefix,
			Command:       irc.RPL_LIST,
			Params:        params,
			Trailing:      sanitizeIRCTrailing(info[channelName]),
			EmptyTrailing: true,
		}
		r[i+1] = &messages[i+1]
	}

	messages[numCh+1] = irc.Message{
		Prefix:   prefix,
		Params:   []string{myNick},
		Command:  irc.RPL_LISTEND, //nolint:misspell
		Trailing: "End of /LIST",
	}
	r[numCh+1] = &messages[numCh+1]

	return r, numCh
}

// CmdList is a handler for the /LIST command.
func CmdList(s Server, u *User, msg *irc.Message) error {
	br := u.currentBridge()
	if br == nil {
		return nil
	}

	ellipsis := quoteASCIIEllipsis
	if br.FormatterConfig().Unicode {
		ellipsis = "…"
	}

	u.sendServerNotice("fetching channel list" + ellipsis)

	ctx := u.sessionContext()
	start := time.Now()

	info, err := br.List(ctx)
	if u.isSessionStale(br, ctx) {
		return nil
	}

	if err != nil {
		return err
	}

	r, numCh := buildListMessages(s.Prefix(), u.getNick(), info)

	err = u.Encode(r...)
	if err != nil {
		return err
	}

	u.sendServerNotice(fmt.Sprintf("listed %d channels (took %s)", numCh, time.Since(start).Round(time.Millisecond)))

	return nil
}

// CmdLusers is a handler for the /LUSERS command.
func CmdLusers(s Server, u *User, msg *irc.Message) error {
	var userCount, channelCount int

	if br := u.currentBridge(); br != nil {
		userCount = br.GetUserCount()
		channelCount = br.GetChannelCount()
	} else {
		userCount = s.UserCount()
	}

	var (
		users    = strconv.Itoa(userCount)
		clients  = strconv.Itoa(s.ClientCount())
		channels = strconv.Itoa(channelCount)
	)

	nick := u.getNick()

	return u.Encode(
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_LUSERCLIENT,
			Params:   []string{nick},
			Trailing: "There are " + users + " users and 0 services on 1 servers",
		},
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_LUSERCHANNELS,
			Params:   []string{nick, channels},
			Trailing: "channels formed",
		},
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_LUSERME,
			Params:   []string{nick},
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
	nick := u.getNick()

	for channel := range strings.SplitSeq(channels, ",") {
		if channel == "" {
			continue
		}

		switch modetype {
		case "":
			if !strings.HasPrefix(channel, "#") && !strings.HasPrefix(channel, "&") {
				if !strings.EqualFold(channel, nick) {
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
				Params:   []string{nick, channel},
				Trailing: "End of channel ban list",
			})
		}
	}

	return u.Encode(r...)
}

// CmdMotd is a handler for the /MOTD command.
func CmdMotd(s Server, u *User, _ *irc.Message) error {
	var userCount, channelCount int

	if br := u.currentBridge(); br != nil {
		userCount = br.GetUserCount()
		channelCount = br.GetChannelCount()
	} else {
		userCount = s.UserCount()
	}

	clientCount := s.ClientCount()
	motd := slices.Clone(s.Motd())
	nick := u.getNick()

	err := u.Encode(&irc.Message{
		Prefix:   s.Prefix(),
		Command:  irc.RPL_MOTDSTART,
		Params:   []string{nick},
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
			Params:   []string{nick},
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
		Params:   []string{nick},
		Trailing: fmt.Sprintf("- %s", statsLine),
	})
	if err != nil {
		return err
	}

	return u.Encode(&irc.Message{
		Prefix:   s.Prefix(),
		Command:  irc.RPL_ENDOFMOTD,
		Params:   []string{nick},
		Trailing: "End of /MOTD command.",
	})
}

func cmdNamesAllJoined(s Server, u *User) error {
	srv, ok := s.(*server)
	if !ok {
		return nil
	}

	srv.RLock()
	joined := make([]*channel, 0, len(srv.channels))
	seen := make(map[string]struct{}, len(srv.channels))

	for _, intfCh := range srv.channels {
		ch, ok := intfCh.(*channel)
		if !ok || !ch.HasUser(u) {
			continue
		}

		if _, dup := seen[ch.name]; dup {
			continue
		}

		seen[ch.name] = struct{}{}

		joined = append(joined, ch)
	}

	srv.RUnlock()

	sort.Slice(joined, func(i, j int) bool {
		return joined[i].name < joined[j].name
	})

	if len(joined) == 0 {
		return s.EncodeMessage(u, irc.RPL_ENDOFNAMES, []string{nickOrStar(u), "*"}, "End of /NAMES list.")
	}

	for _, ch := range joined {
		_ = ch.SendNamesResponse(u)
	}

	return nil
}

// CmdNames is a handler for the /NAMES command.
func CmdNames(s Server, u *User, msg *irc.Message) error {
	channels := msg.Trailing
	if len(msg.Params) > 0 {
		channels = msg.Params[0]
	}

	if channels == "" || channels == "**" {
		return cmdNamesAllJoined(s, u)
	}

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
	newNick := msg.Params[0]

	br := u.currentBridge()
	if br == nil {
		s.RenameUser(u, newNick)
		return nil
	}

	effectiveNick := newNick

	// Validate local nick availability before renaming on the remote platform
	// so a rejected reserved/duplicate nick cannot desync remote and local state.
	if srv, ok := s.(*server); ok {
		if allowed, errCode := srv.canRenameUser(u, newNick); !allowed {
			reason := "Nickname is already in use"
			if errCode == irc.ERR_ERRONEUSNICKNAME {
				reason = "Erroneous nickname"
			}

			_ = s.EncodeMessage(u, errCode, []string{nickOrStar(u), newNick}, reason)

			return nil
		}

		effectiveNick = truncateNick(newNick, srv.config.MaxNickLen)
	}

	// only update remote nick if we're logged in
	ctx := u.sessionContext()

	err := br.Nick(ctx, effectiveNick)
	if u.isSessionStale(br, ctx) {
		return nil
	}

	if err != nil {
		_ = s.EncodeMessage(u, irc.ERR_ERRONEUSNICKNAME, []string{nickOrStar(u), effectiveNick}, err.Error())
		return nil
	}

	s.RenameUser(u, effectiveNick)

	return nil
}

func cmdPartOne(s Server, u *User, chName, reason string) (error, bool) {
	if strings.HasPrefix(chName, "&") {
		return nil, false
	}

	ch, exists := s.HasChannel(chName)
	if !exists {
		return s.EncodeMessage(u, irc.ERR_NOSUCHCHANNEL, []string{nickOrStar(u), chName}, "No such channel"), false
	}

	if !ch.HasUser(u) {
		return s.EncodeMessage(u, irc.ERR_NOTONCHANNEL, []string{nickOrStar(u), ch.String()}, "User not on that channel"), false
	}

	ch.Part(u, reason)

	br := u.currentBridge()
	if br == nil || br.BridgeConfig().PartFake {
		_ = evictIfOnlyGhosts(ch)
		return nil, false
	}

	ctx := u.sessionContext()

	err := br.Part(ctx, ch.ID())
	if err != nil {
		if u.isSessionStale(br, ctx) {
			return nil, true
		}

		_ = evictIfOnlyGhosts(ch)

		return err, false
	}

	if retireIfOnlyGhosts(ch) {
		u.clearChannelStateFor(br, ch.ID())
	}

	return nil, false
}

// CmdPart is a handler for the /PART command.
func CmdPart(s Server, u *User, msg *irc.Message) error {
	var errs []error

	for chName := range strings.SplitSeq(msg.Params[0], ",") {
		err, stop := cmdPartOne(s, u, chName, msg.Trailing)
		if stop {
			return nil
		}

		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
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
// Supports !! / !$ (history) and native bridge post/thread IDs.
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

	after, ok := strings.CutPrefix(trimmed, "@@")
	if !ok {
		return false
	}

	first, rest := splitFirstToken(after)
	if rest == "" || !isValidThreadID(first) {
		return false
	}

	second := strings.TrimLeft(rest, " \t\r\n")
	if second == "" || strings.ContainsAny(second, " \t\r\n") {
		return false
	}

	qTok, hasGT := strings.CutPrefix(second, ">")
	if !hasGT {
		return false
	}

	qRest := stripQuoteLimitPrefix(qTok)
	if qRest == "@" {
		return true
	}

	if id, hasAt := strings.CutPrefix(qRest, "@@"); hasAt {
		return isValidThreadID(id)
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

		if msg.Trailing == "" {
			msg.Trailing = tr
		} else {
			msg.Trailing = tr + " " + msg.Trailing
		}
	}

	query := msg.Params[0]

	// empty message or in &users channel
	if msg.Trailing == "" || query == "&users" {
		return nil
	}

	msg.Trailing = strings.ReplaceAll(msg.Trailing, "\r", "")

	if parseCTCP(s, u, query, msg.Trailing) {
		return nil
	}

	if rejectAuthExpiredSend(s, u, query) {
		return nil
	}

	toTargetUser, isUserTarget := s.HasUser(query)
	isServiceTarget := (isUserTarget && isServiceUser(toTargetUser)) || (!isUserTarget && isServiceBot(query))

	// Convert IRC formatting / emphasis to markdown for chat destinations, but
	// preserve raw payloads for service-bot commands so passwords/tokens are not
	// mangled and IRC-formatted LOGIN tokens cannot bypass redaction.
	if !isServiceTarget {
		msg.Trailing = utils.Irc2Markdown(msg.Trailing)
	}

	origTrailing := msg.Trailing
	resolvedTrailing := origTrailing

	if hasPostIDRefPrefix(msg.Trailing) && !isServiceTarget {
		var ambErr error

		resolvedTrailing, ambErr = u.resolvePostIDRefs(u.postIDResolver(), getTargetChannelID(s, u, query), msg.Trailing)
		if ambErr != nil {
			sendDeliveryError(s, u, query, ambErr.Error())
			return nil
		}

		msg.Trailing = resolvedTrailing
	}

	if isBareThreadID(msg.Trailing) || isBareQuoteRef(msg.Trailing) {
		trimmed := strings.TrimSpace(msg.Trailing)

		if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
			level := u.redactLogLevel()
			logger.Debugf("Dropping bare thread ID without message text from %s: %s", u.redactLogUserNick(level, u.getNick()), config.RedactLogValue(level.Enabled(), trimmed))
		}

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
		chID := ch.ID()
		if chID == "&messages" || chID == "&users" {
			return nil
		}

		// no messages when we're not logged in (anymore)
		br := u.currentBridge()
		if br == nil {
			logger.Tracef("bridge was nil, ignored message")
			return nil
		}

		if parseReactionToMsg(s, u, msg, chID) {
			return nil
		}

		if parseModifyMsg(s, u, msg, chID, false) {
			return nil
		}

		if quoteMsgChannel(s, u, msg, chID) {
			return nil
		}

		if threadMsgChannel(s, u, msg, chID) {
			return nil
		}

		if msg.Trailing == resolvedTrailing {
			msg.Trailing = origTrailing
		}

		ctx := u.sessionContext()

		msgID, err2 := br.MsgChannel(ctx, chID, msg.Trailing)
		if u.isSessionStale(br, ctx) {
			return nil
		}

		if err2 != nil {
			sendDeliveryError(s, u, query, "msg \""+shortenMsg(u, msg.Trailing)+"\" could not be sent: "+err2.Error())

			return nil //nolint:nilerr
		}

		u.touchActivity()
		u.setMsgLast(chID, msgID, "")
		u.recordSeenID(chID, msgID, true)
		u.addRepliedThreadFor(br, chID, msgID)
		u.saveLastViewedAt(chID)

		if br.BridgeConfig().PrefixContext || br.BridgeConfig().SuffixContext {
			u.prefixContext(chID, msgID, "", "posted_self")
		}

		return nil
	}

	// or a user
	if toUser, exists := s.HasUser(query); exists { //nolint:nestif
		toNick := toUser.getNick()
		toUserID := toUser.getUser()

		switch {
		case isServiceUser(toUser):
			rawTrailing := msg.Trailing
			msg.Trailing = redactedParam

			if _, _, ok := u.resolveService(toNick); !ok {
				return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{u.getNick(), query}, "No such nick/channel")
			}

			u.startServiceCommand(toNick, toUser, rawTrailing)
		case toUser.Conn == nil && toUser.getHost() == serviceName && isReservedServiceNick(toNick):
			return nil
		case toUser.Ghost, toUser.Me:
			if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
				level := u.redactLogLevel()
				if level.Enabled() {
					logger.Tracef("sending message %s to user %s", config.RedactLogPayload(msg.Trailing), redactLogID(level, toUserID))
				} else {
					logger.Tracef("sending message %s to user %s", msg.Trailing, toUserID)
				}
			}
			// no messages when we're not logged in
			br := u.currentBridge()
			if br == nil {
				logger.Tracef("bridge was nil, ignored message")
				return nil
			}

			if parseReactionToMsg(s, u, msg, toUserID) {
				logger.Trace("matched parseReactionToMsg")
				return nil
			}

			if parseModifyMsg(s, u, msg, toUserID, true) {
				logger.Trace("matched parseModifyMsg")
				return nil
			}

			// If the user is away, DND, offline, or has a custom status, reply with 301 RPL_AWAY
			// But after reactions as we don't care if we're reacting to an existing message.
			// Looked up in the background so a slow status fetch never delays the message.
			// At most one lookup per recipient is in flight; a burst of DMs doesn't spawn more.
			if toUser.awayLookupBusy.CompareAndSwap(false, true) {
				if !u.startSyncTask(br, func(ctx context.Context) {
					defer toUser.awayLookupBusy.Store(false)

					awayNotice(ctx, s, u, br, toUser)
				}) {
					toUser.awayLookupBusy.Store(false)
				}
			}

			if quoteMsgUser(s, u, msg, toUserID) {
				logger.Trace("matched quoteMsgUser")
				return nil
			}

			if threadMsgUser(s, u, msg, toUserID) {
				logger.Trace("matched threadMsgUser")
				return nil
			}

			if msg.Trailing == resolvedTrailing {
				msg.Trailing = origTrailing
			}

			ctx := u.sessionContext()

			msgID, err2 := br.MsgUser(ctx, toUserID, msg.Trailing)
			if u.isSessionStale(br, ctx) {
				return nil
			}

			if err2 != nil {
				sendDeliveryError(s, u, query, "msg \""+shortenMsg(u, msg.Trailing)+"\" could not be sent: "+err2.Error())

				return nil //nolint:nilerr
			}

			u.touchActivity()
			u.setMsgLast(toUserID, msgID, "")
			u.recordSentIDs(ctx, br, toUserID, msgID, "", true)

			dmChannelID := br.GetChannelID(ctx, toUserID, "")
			if u.isSessionStale(br, ctx) {
				return nil
			}

			u.saveLastViewedAt(dmChannelID)
			u.maybePushDMTopicForUser(ctx, br, toUserID, toNick)

		default:
			if msg.Trailing == resolvedTrailing {
				msg.Trailing = origTrailing
			}

			err = s.EncodeMessage(u, irc.PRIVMSG, []string{toNick}, msg.Trailing)
		}

		return err
	}

	// no channel or user
	return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{u.getNick(), query}, "No such nick/channel")
}

func awayNotice(ctx context.Context, s Server, u *User, br bridge.Bridger, toUser *User) {
	status, err := br.StatusUser(ctx, toUser.getUser())
	if err != nil || u.isSessionStale(br, ctx) {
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

	err = s.EncodeMessage(u, irc.RPL_AWAY, []string{u.getNick(), toUser.getNick()}, status)
	if err != nil {
		toUser.ResetAwayNotified()

		return
	}

	toUser.MarkAwayNotified(now, gen)
}

const (
	modifyIDPattern = `!!|\$[0-9A-Za-z\-_\.\+\/]{43}|\$[0-9A-Za-z\-_\.\+\/]+:(?:\[[0-9A-Fa-f:.]{2,45}\]|[0-9A-Za-z.-]+)(?::[0-9]{1,5})?|[0-9a-v]{34,80}|[0-9a-z]{26}|[0-9A-Za-z]{17}|[0-9a-v]{16}|[0-9A-Za-z_-]{11}`
	quoteIDPattern  = `!\$|` + modifyIDPattern
)

var (
	parseModifyMsgRegExp          = regexp.MustCompile(`(?s)^s(\/(?:` + modifyIDPattern + `)?\/)(.*)`)
	parseReactionToMsgRegExp      = regexp.MustCompile(`^\@\@(` + quoteIDPattern + `)\s+([\-\+]):(\S+):\s*$`)
	parseSelfQuoteMsgRegExp       = regexp.MustCompile(`(?s)^\@\@(` + quoteIDPattern + `)\s+>(?:([1-9][0-9]*)([lLwWcC]))?\@\s+(.*)`)
	parseCrossQuoteMsgRegExp      = regexp.MustCompile(`(?s)^\@\@(` + quoteIDPattern + `)\s+>(?:([1-9][0-9]*)([lLwWcC]))?\@\@(` + quoteIDPattern + `)\s+(.*)`)
	parseUnthreadedQuoteMsgRegExp = regexp.MustCompile(`(?s)^>(?:([1-9][0-9]*)([lLwWcC]))?\@\@(` + quoteIDPattern + `)\s+(.*)`)
	parseThreadIDRegExp           = regexp.MustCompile(`(?s)^\@\@(?:(` + quoteIDPattern + `)\s)(.*)`)
)

func hasPostIDRefPrefix(s string) bool {
	return strings.HasPrefix(s, "@@") || strings.HasPrefix(s, ">") || strings.HasPrefix(s, "s/")
}

func (u *User) postIDResolver() bridge.PostIDResolver {
	if u == nil {
		return nil
	}

	resolver, _ := u.currentBridge().(bridge.PostIDResolver)

	return resolver
}

func resolveBridgePostID(u *User, channelID, rawID string) (string, error) {
	if u == nil {
		return "", nil
	}

	resolved, err := u.resolveShortID(channelID, rawID)
	if err != nil {
		return "", err
	}

	if resolved != "" {
		return resolved, nil
	}

	br := u.currentBridge()
	if br == nil {
		return "", nil
	}

	if resolver, ok := br.(bridge.PostIDResolver); ok {
		return resolver.ResolvePostID(channelID, rawID), nil
	}

	return br.NormalizePostID(rawID), nil
}

func splitFirstToken(s string) (string, string) {
	for i := range len(s) {
		if isASCIIWhitespace(s[i]) {
			return s[:i], s[i:]
		}
	}

	return s, ""
}

func (u *User) resolvePostIDToken(resolver bridge.PostIDResolver, channelID, tok string) (string, error) {
	if tok == "" || tok == "!!" || tok == "!$" {
		return "", nil
	}

	shortResolved, err := u.resolveShortID(channelID, tok)
	if err != nil {
		return "", err
	}

	if shortResolved != "" {
		if shortResolved == tok {
			return "", nil
		}

		return shortResolved, nil
	}

	if resolver == nil {
		return "", nil
	}

	resolved := resolver.ResolvePostID(channelID, tok)
	if resolved == "" || resolved == tok {
		return "", nil
	}

	return resolved, nil
}

func (u *User) resolveModifyPostIDRef(resolver bridge.PostIDResolver, channelID, text string) (string, error) {
	rest := text[2:]
	if strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "!!/") {
		return text, nil
	}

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

		resolved, err := u.resolveShortID(channelID, tok)
		if err != nil {
			return text, err
		}

		if resolved == "" && resolver != nil {
			resolved = resolver.ResolvePostID(channelID, tok)
		}

		if resolved == "" {
			continue
		}

		if resolved == tok {
			return text, nil
		}

		return "s/" + resolved + rest[i:], nil
	}

	return text, nil
}

func (u *User) resolveQuotePostIDRef(resolver bridge.PostIDResolver, channelID, text string) (string, error) {
	rest := stripQuoteLimitPrefix(text[1:])

	after, ok := strings.CutPrefix(rest, "@@")
	if !ok {
		return text, nil
	}

	tok, tail := splitFirstToken(after)

	resolved, err := u.resolvePostIDToken(resolver, channelID, tok)
	if err != nil {
		return text, err
	}

	if resolved != "" {
		return text[:len(text)-len(after)] + resolved + tail, nil
	}

	return text, nil
}

// resolvePostIDRefs expands shortened post/thread IDs from the seen-ID index
// and delegates remaining bridge-specific shorthands to bridge.PostIDResolver
// so the standard IRC parsers handle them transparently.
func (u *User) resolvePostIDRefs(resolver bridge.PostIDResolver, channelID, text string) (string, error) {
	if text == "" {
		return text, nil
	}

	switch {
	case strings.HasPrefix(text, "s/"):
		return u.resolveModifyPostIDRef(resolver, channelID, text)
	case strings.HasPrefix(text, ">"):
		return u.resolveQuotePostIDRef(resolver, channelID, text)
	case strings.HasPrefix(text, "@@"):
		tok, tail := splitFirstToken(text[2:])

		resolved, err := u.resolvePostIDToken(resolver, channelID, tok)
		if err != nil {
			return text, err
		}

		if resolved != "" {
			tok = resolved
		}

		if isValidThreadID(tok) {
			trimmedTail := strings.TrimLeft(tail, " \t")
			if strings.HasPrefix(trimmedTail, ">") {
				wsLen := len(tail) - len(trimmedTail)

				resolvedTail, err := u.resolveQuotePostIDRef(resolver, channelID, trimmedTail)
				if err != nil {
					return text, err
				}

				tail = tail[:wsLen] + resolvedTail
			}
		}

		return "@@" + tok + tail, nil
	default:
		return text, nil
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

func (u *User) resolveReactionTarget(channelID, token string) (string, string, bool) {
	resolved, ok := u.resolveHistoryPostID(channelID, token, false)
	if !ok {
		return token, token, false
	}

	repliedID := resolved
	if rootID, rootOK := u.resolveHistoryPostID(channelID, token, true); rootOK && rootID != "" {
		repliedID = rootID
	}

	return resolved, repliedID, true
}

func applyReactionAction(ctx context.Context, s Server, u *User, br bridge.Bridger, query, channelID, msgID, repliedID, action, emoji string) {
	if action == "-" {
		err := br.RemoveReaction(ctx, msgID, emoji)
		if u.isSessionStale(br, ctx) {
			return
		}

		if err != nil {
			sendDeliveryError(s, u, query, "reaction: "+emoji+" could not be removed: "+err.Error())
		}

		return
	}

	err := br.AddReaction(ctx, msgID, emoji)
	if u.isSessionStale(br, ctx) {
		return
	}

	if err != nil {
		sendDeliveryError(s, u, query, "reaction: "+emoji+" could not be added: "+err.Error())
	} else if strings.HasPrefix(query, "#") {
		u.addRepliedThreadFor(br, channelID, repliedID)
	}
}

func parseReactionToMsg(s Server, u *User, msg *irc.Message, channelID string) bool {
	if !strings.HasPrefix(msg.Trailing, "@@") {
		return false
	}

	query := msg.Params[0]

	matches := parseReactionToMsgRegExp.FindStringSubmatch(msg.Trailing)
	if len(matches) != 4 {
		return false
	}

	msgID := matches[1]
	action := matches[2]
	emoji := matches[3]
	repliedID := msgID

	if msgID == "!!" || msgID == "!$" {
		origToken := msgID

		var ok bool

		msgID, repliedID, ok = u.resolveReactionTarget(channelID, origToken)
		if !ok && origToken == "!$" {
			verb := "added"
			if action == "-" {
				verb = "removed"
			}

			sendDeliveryError(s, u, query, "reaction: "+emoji+" could not be "+verb+": no previous received message found")

			return true
		}
	}

	br := u.currentBridge()
	if br == nil {
		return false
	}

	applyReactionAction(u.sessionContext(), s, u, br, query, channelID, msgID, repliedID, action, emoji)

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
func parseModifyMsg(s Server, u *User, msg *irc.Message, targetID string, isDM bool) bool {
	if !strings.HasPrefix(msg.Trailing, "s/") {
		return false
	}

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

	br := u.currentBridge()
	if br == nil {
		return false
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

		if msgLast, ok := u.msgLast[targetID]; ok {
			msgID = msgLast[0]
		}

		u.msgLastMutex.RUnlock()
	// Native bridge message/thread ID matching the active bridge.
	default:
		candidate := matches[1][1 : len(matches[1])-1]
		if matchesBridgePostID(br, candidate) {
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

	ctx := u.sessionContext()

	err := br.ModifyPost(ctx, msgID, text)
	if u.isSessionStale(br, ctx) {
		return true
	}

	if err != nil {
		// probably a wrong id, just put it through as normally
		if !useLast && isModifyFallthroughErr(br, msgID, text, err) {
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
		u.forgetMsgLast(targetID, msgID)
	} else if !useLast {
		if !recordModifiedMsgLast(ctx, u, br, targetID, msgID, isDM) {
			return true
		}
	}

	saveModifiedLastViewed(ctx, u, br, targetID, isDM)

	return true
}

func recordModifiedMsgLast(ctx context.Context, u *User, br bridge.Bridger, targetID, msgID string, isDM bool) bool {
	existingThreadID := ""
	if !isDM && !u.isLastSentMsgID(targetID, msgID) {
		existingThreadID = resolveModifiedThreadRoot(ctx, br, targetID, msgID)
		if u.isSessionStale(br, ctx) {
			return false
		}
	}

	u.setMsgLast(targetID, msgID, existingThreadID)

	return true
}

func (u *User) isLastSentMsgID(targetID, msgID string) bool {
	u.msgLastMutex.RLock()
	last, ok := u.msgLast[targetID]
	u.msgLastMutex.RUnlock()

	return ok && last[0] == msgID
}

func resolveModifiedThreadRoot(ctx context.Context, br bridge.Bridger, channelID, msgID string) string {
	pg, ok := br.(bridge.PostGetter)
	if !ok {
		return ""
	}

	post, err := pg.GetPost(ctx, channelID, msgID)
	if err != nil || post == nil || post.ParentID == "" || post.ParentID == msgID {
		return ""
	}

	return post.ParentID
}

func saveModifiedLastViewed(ctx context.Context, u *User, br bridge.Bridger, targetID string, isDM bool) {
	lastViewedChID := targetID
	if isDM {
		lastViewedChID = br.GetDMChannelID(ctx, targetID)
		if lastViewedChID == "" {
			lastViewedChID = br.GetChannelID(ctx, targetID, "")
		}

		if u.isSessionStale(br, ctx) {
			return
		}
	}

	if lastViewedChID != "" {
		u.saveLastViewedAt(lastViewedChID)
	}
}

func parseThreadID(u *User, msg *irc.Message, channelID string) (string, string) {
	if !strings.HasPrefix(msg.Trailing, "@@") {
		return "", ""
	}

	matches := parseThreadIDRegExp.FindStringSubmatch(msg.Trailing)
	if len(matches) == 0 {
		return "", ""
	}

	const expected = 3
	if len(matches) != expected {
		logTrailing := msg.Trailing
		if u.redactMessageLogs() {
			logTrailing = config.RedactLogPayload(msg.Trailing)
		}

		logger.Errorf("parseThreadID: expected %d matches for re match against %q, got %d",
			expected, logTrailing, len(matches))

		return "", ""
	}

	switch {
	case matches[1] == "!!", matches[1] == "!$":
		if parentID, ok := u.resolveHistoryPostID(channelID, matches[1], true); ok {
			return parentID, matches[2]
		}

		return "", ""
	case len(matches[1]) == 11, len(matches[1]) == 16, len(matches[1]) == 17, len(matches[1]) == 26:
		return matches[1], matches[2]
	// Matrix's Event ID format (v3/v4 44-char hash or v1/v2 $opaque:server):
	//   https://spec.matrix.org/latest/appendices/#common-identifier-format
	case len(matches[1]) > 1 && matches[1][0] == '$':
		return matches[1], matches[2]
	case len(matches[1]) >= 34 && len(matches[1]) <= 80:
		return matches[1], matches[2]
	default:
		logger.Errorf("parseThreadID: could not parse reply ID %q", config.RedactLogValue(u.redactMessageLogs(), matches[1]))
		return "", ""
	}
}

func finishSentReplyMeta(ctx context.Context, u *User, br bridge.Bridger, channelID, peerNick, msgID, threadID, repliedID string, toUser bool) {
	u.touchActivity()
	u.setMsgLast(channelID, msgID, threadID)
	u.recordSentIDs(ctx, br, channelID, msgID, threadID, toUser)

	if !toUser {
		u.addRepliedThreadFor(br, channelID, repliedID)
		u.saveLastViewedAt(channelID)
	} else {
		dmChID := br.GetChannelID(ctx, channelID, "")
		if u.isSessionStale(br, ctx) {
			return
		}

		u.saveLastViewedAt(dmChID)
		u.maybePushDMTopicForUser(ctx, br, channelID, peerNick)
	}

	if br.BridgeConfig().PrefixContext || br.BridgeConfig().SuffixContext {
		u.prefixContext(channelID, msgID, threadID, "posted_self")
	}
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

	br := u.currentBridge()
	if br == nil {
		return false
	}

	ctx := u.sessionContext()

	var (
		msgID string
		err   error
	)
	if toUser {
		msgID, err = br.MsgUserThread(ctx, channelID, threadID, text)
	} else {
		msgID, err = br.MsgChannelThread(ctx, channelID, threadID, text)
	}

	if u.isSessionStale(br, ctx) {
		return true
	}

	if err != nil {
		var netErr net.Error

		if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			sendDeliveryError(s, u, msg.Params[0], "could not reply to thread "+displayPostID(threadID)+": "+err.Error())

			return true
		}

		sendDeliveryError(s, u, msg.Params[0], "could not reply to thread "+displayPostID(threadID)+" ("+err.Error()+"), sending as regular message")

		msg.Trailing = text

		return false
	}

	finishSentReplyMeta(ctx, u, br, channelID, msg.Params[0], msgID, threadID, threadID, toUser)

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
	switch rawID {
	case "!!", "!$":
		resolved, _ := u.resolveHistoryPostID(channelID, rawID, preferThreadRoot)
		return resolved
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

	br := u.currentBridge()
	if br == nil {
		return false
	}

	ctx := u.sessionContext()
	brCfg := br.BridgeConfig()
	threaded := pq.forceThreaded || (!pq.forceUnthreaded && brCfg.QuoteThreaded)

	var (
		msgID        string
		threadRootID string
		err          error
	)

	if qs, ok := br.(bridge.QuoteSender); ok {
		if toUser {
			msgID, threadRootID, err = qs.MsgUserQuote(ctx, channelID, pq.threadID, pq.postID, threaded, pq.text)
		} else {
			msgID, threadRootID, err = qs.MsgChannelQuote(ctx, channelID, pq.threadID, pq.postID, threaded, pq.text)
		}
	} else {
		msgID, threadRootID, err = sendMarkdownQuote(ctx, u, br, channelID, pq, threaded, toUser)
	}

	if u.isSessionStale(br, ctx) {
		return true
	}

	if err != nil {
		sendDeliveryError(s, u, query, "could not quote post "+displayPostID(pq.postID)+": "+err.Error())

		return true
	}

	finishSentReplyMeta(ctx, u, br, channelID, msg.Params[0], msgID, threadRootID, threadOrMsgID(threadRootID, msgID), toUser)

	return true
}

func resolveQuoteThreadRoot(pq parsedQuote, quotedPost *bridge.QuotedPost, threaded bool) string {
	if !threaded {
		return ""
	}

	if pq.threadID != "" {
		return pq.threadID
	}

	if quotedPost.ParentID != "" {
		return quotedPost.ParentID
	}

	return pq.postID
}

func sendMarkdownQuote(ctx context.Context, u *User, br bridge.Bridger, channelID string, pq parsedQuote, threaded, toUser bool) (string, string, error) {
	pg, ok := br.(bridge.PostGetter)
	if !ok {
		return "", "", errors.New("quoting is not supported on this bridge")
	}

	lookupChannelID := channelID
	if toUser {
		lookupChannelID = br.GetDMChannelID(ctx, channelID)
		if u.isSessionStale(br, ctx) {
			return "", "", context.Canceled
		}
	}

	quotedPost, err := pg.GetPost(ctx, lookupChannelID, pq.postID)
	if u.isSessionStale(br, ctx) {
		return "", "", context.Canceled
	}

	if err != nil {
		return "", "", err
	}

	if quotedPost == nil || strings.TrimSpace(quotedPost.Text) == "" {
		return "", "", errors.New("original message has no text")
	}

	formatted := formatQuotedMessage(
		quotedPost,
		pq.text,
		br.BridgeConfig().QuoteAuthor,
		br.Protocol(),
		br.GetPostSizeLimit(),
		pq.limit,
		br.FormatterConfig().Unicode,
	)

	threadRootID := resolveQuoteThreadRoot(pq, quotedPost, threaded)

	var msgID string

	switch {
	case toUser && threadRootID != "":
		msgID, err = br.MsgUserThread(ctx, channelID, threadRootID, formatted)
	case toUser:
		msgID, err = br.MsgUser(ctx, channelID, formatted)
	case threadRootID != "":
		msgID, err = br.MsgChannelThread(ctx, channelID, threadRootID, formatted)
	default:
		msgID, err = br.MsgChannel(ctx, channelID, formatted)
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

	_ = u.Encode(&irc.Message{
		Prefix:   u.Prefix(),
		Command:  irc.QUIT,
		Trailing: partMsg,
	})
	_ = s.EncodeMessage(u, irc.ERROR, []string{}, "You will be missed.")

	s.Quit(u, partMsg)

	return nil
}

func getTargetChannelID(s Server, u *User, channelName string) string {
	if ch, ok := s.HasChannel(channelName); ok {
		return ch.ID()
	}

	toUser, ok := s.HasUser(channelName)
	if !ok {
		return ""
	}

	toUserID := toUser.getUser()

	if br := u.currentBridge(); br != nil {
		dmChannelID := br.GetDMChannelID(u.sessionContext(), toUserID)
		if dmChannelID != "" {
			return dmChannelID
		}
	}

	return toUserID
}

func resolveThreadTarget(s Server, u *User, channelName, threadID string) (string, error) {
	cleanID := strings.TrimPrefix(threadID, "@@")
	if cleanID == "" {
		return channelName, nil
	}

	br := u.currentBridge()
	if br == nil {
		return "", nil
	}

	targetChannelID := ""
	if channelName != "" {
		targetChannelID = getTargetChannelID(s, u, channelName)
	}

	postID, err := resolveBridgePostID(u, targetChannelID, cleanID)
	if err != nil {
		return "", err
	}

	if postID == "" {
		return "", nil
	}

	if channelName == "" {
		return "@@" + postID, nil
	}

	postChannelID := br.GetPostChannelID(u.sessionContext(), postID)
	if targetChannelID != "" && postChannelID == targetChannelID {
		return "@@" + postID, nil
	}

	if postChannelID == "" {
		if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
			level := u.redactLogLevel()
			logger.Tracef("resolveThreadTarget: channel of post %s unknown (not cached?), cannot verify it belongs to channel %s (%s)", threadID, u.redactLogTarget(level, channelName), redactLogID(level, targetChannelID))
		}

		return "", nil
	}

	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		level := u.redactLogLevel()
		logger.Tracef("resolveThreadTarget: post %s is in channel %s, not channel %s (%s)", threadID, redactLogID(level, postChannelID), u.redactLogTarget(level, channelName), redactLogID(level, targetChannelID))
	}

	return "", nil
}

func CmdTagMsg(s Server, u *User, msg *irc.Message) error {
	if len(msg.Params) == 0 || u.connState.Load() == connStateAuthExpired {
		return nil
	}

	target := msg.Params[0]

	switch {
	case len(msg.Params) > 1:
		channelName := target

		resolved, err := resolveThreadTarget(s, u, channelName, msg.Params[1])
		if err != nil {
			sendDeliveryError(s, u, channelName, err.Error())
			return nil
		}

		target = resolved
		if target == "" {
			if br := u.currentBridge(); br != nil && br.Protocol() == serviceMatrix {
				// Matrix typing is room-scoped; falling back to the channel would show phantom typing in the main room.
				return nil
			}

			// Unresolvable thread root (e.g. evicted from a cache): typing is still valid for the channel.
			target = channelName
		}
	case strings.HasPrefix(target, "@@"):
		resolved, err := resolveThreadTarget(s, u, "", target)
		if err != nil {
			sendDeliveryError(s, u, u.getNick(), err.Error())
			return nil
		}

		target = resolved
	}

	if target == "" {
		return nil
	}

	if br := u.currentBridge(); br != nil {
		br.SendTyping(u.sessionContext(), target)
	}

	return nil
}

func cmdTopicChannel(ctx context.Context, s Server, u *User, br bridge.Bridger, ch Channel, channelname string, msg *irc.Message) error {
	if msg.Trailing != "" || msg.EmptyTrailing {
		rawOld := br.Topic(ctx, ch.ID())
		if u.isSessionStale(br, ctx) {
			return nil
		}

		newTopic := u.mergeTopicEdit(rawOld, msg.Trailing)

		err := br.SetTopic(ctx, ch.ID(), newTopic)
		if u.isSessionStale(br, ctx) {
			return nil
		}

		if err != nil {
			return s.EncodeMessage(u, irc.ERR_CHANOPRIVSNEEDED, []string{nickOrStar(u), channelname}, err.Error())
		}

		ch.Topic(u, u.formatTopic(newTopic))

		return nil
	}

	t := ch.GetTopic()
	if t == "" {
		return u.Encode(&irc.Message{
			Prefix:   s.Prefix(),
			Params:   []string{u.getNick(), channelname},
			Command:  irc.RPL_NOTOPIC,
			Trailing: "No topic is set",
		})
	}

	return u.Encode(&irc.Message{
		Prefix:   s.Prefix(),
		Params:   []string{u.getNick(), channelname},
		Command:  irc.RPL_TOPIC,
		Trailing: t,
	})
}

func cmdTopicDM(ctx context.Context, s Server, u *User, br bridge.Bridger, toUser *User, channelname string, msg *irc.Message) error {
	dmChannelID := br.GetDMChannelID(ctx, toUser.getUser())
	if u.isSessionStale(br, ctx) {
		return nil
	}

	if dmChannelID == "" {
		return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), channelname}, "No such nick/channel")
	}

	if msg.Trailing != "" || msg.EmptyTrailing {
		rawOld := br.Topic(ctx, dmChannelID)
		if u.isSessionStale(br, ctx) {
			return nil
		}

		newTopic := u.mergeTopicEdit(rawOld, msg.Trailing)

		err := br.SetTopic(ctx, dmChannelID, newTopic)
		if u.isSessionStale(br, ctx) {
			return nil
		}

		if err != nil {
			return s.EncodeMessage(u, irc.ERR_CHANOPRIVSNEEDED, []string{nickOrStar(u), channelname}, err.Error())
		}

		_ = u.pushDMTopic(dmChannelID, toUser.getNick(), newTopic, true)

		return nil
	}

	rawTopic := br.Topic(ctx, dmChannelID)
	if u.isSessionStale(br, ctx) {
		return nil
	}

	t := u.formatTopic(rawTopic)
	u.recordDMTopic(dmChannelID, t)

	if t == "" {
		return s.EncodeMessage(u, irc.RPL_NOTOPIC, []string{u.getNick(), channelname}, "No topic is set")
	}

	return s.EncodeMessage(u, irc.RPL_TOPIC, []string{u.getNick(), channelname}, t)
}

// CmdTopic is a handler for the /TOPIC command.
func CmdTopic(s Server, u *User, msg *irc.Message) error {
	channelname := msg.Params[0]

	br := u.currentBridge()
	if channelname == "" || br == nil {
		return nil
	}

	if len(msg.Params) > 1 && msg.Trailing == "" {
		msg.Trailing = strings.Join(msg.Params[1:], " ")
	}

	ctx := u.sessionContext()

	if ch, exists := s.HasChannel(channelname); exists {
		return cmdTopicChannel(ctx, s, u, br, ch, channelname, msg)
	}

	if toUser, exists := s.HasUser(channelname); exists {
		return cmdTopicDM(ctx, s, u, br, toUser, channelname, msg)
	}

	if strings.HasPrefix(channelname, "#") || strings.HasPrefix(channelname, "&") {
		return s.EncodeMessage(u, irc.ERR_NOSUCHCHANNEL, []string{nickOrStar(u), channelname}, "No such channel")
	}

	return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), channelname}, "No such nick/channel")
}

// CmdWho is a handler for the /WHO command.
//
//nolint:funlen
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

	slices.SortFunc(users, func(a, b *User) int {
		return cmp.Compare(a.getNick(), b.getNick())
	})

	numUsers := len(users)

	r := make([]*irc.Message, numUsers+1)
	messages := make([]irc.Message, numUsers+1)
	paramsBacking := make([]string, numUsers*7)

	br := u.currentBridge()

	var statuses map[string]string

	if br != nil {
		ctx := u.sessionContext()

		statuses, _ = br.StatusUsers(ctx)
		if u.isSessionStale(br, ctx) {
			return nil
		}
	}

	prefix := s.Prefix()
	myNick := u.getNick()

	for i, other := range users {
		otherUserID := other.getUser()
		otherNick := other.getNick()
		otherIdent := sanitizeIRCMiddleIdent(cmp.Or(other.getIdent(), otherNick, "*"))
		otherHost := sanitizeIRCMiddleHost(cmp.Or(other.getHost(), s.Name(), "*"))
		otherReal := other.getReal()

		status := "H"
		if br != nil && !br.IsOnline(statuses[otherUserID]) {
			status = "G"
		}

		pIdx := i * 7
		params := paramsBacking[pIdx : pIdx+7 : pIdx+7]
		params[0] = myNick
		params[1] = mask
		params[2] = otherIdent
		params[3] = otherHost
		params[4] = "*"
		params[5] = otherNick
		params[6] = status

		// <me> <channel> <user> <host> <server> <nick> [H/G]: 0 <real>
		messages[i] = irc.Message{
			Prefix:   prefix,
			Params:   params,
			Command:  irc.RPL_WHOREPLY,
			Trailing: "0 " + sanitizeIRCTrailing(otherReal),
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

func sanitizeIRCMiddleHost(host string) string {
	if strings.HasPrefix(host, ":") {
		return "0" + host
	}

	return host
}

func sanitizeIRCMiddleIdent(ident string) string {
	if strings.HasPrefix(ident, ":") {
		return "_" + ident[1:]
	}

	return ident
}

func sanitizeIRCTrailing(s string) string {
	if strings.IndexByte(s, '\n') < 0 && strings.IndexByte(s, '\r') < 0 && strings.IndexByte(s, '\x00') < 0 {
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
	who := cmp.Or(msg.Trailing, msg.Params[len(msg.Params)-1])
	if other, ok := s.HasUser(who); ok { //nolint:nestif
		br := u.currentBridge()
		myNick := u.getNick()
		otherNick := other.getNick()
		otherUserID := other.getUser()
		otherIdent := sanitizeIRCMiddleIdent(cmp.Or(other.getIdent(), otherNick, "*"))
		rawHost := other.getHost()
		otherHost := sanitizeIRCMiddleHost(cmp.Or(rawHost, s.Name(), "*"))
		otherReal := other.getReal()
		otherRoles := other.getRoles()
		isLocalService := other.Conn == nil && rawHost == serviceName

		var r []*irc.Message

		r = append(r, &irc.Message{
			Prefix:   s.Prefix(),
			Params:   []string{myNick, otherNick, otherIdent, otherHost, "*"},
			Command:  irc.RPL_WHOISUSER,
			Trailing: sanitizeIRCTrailing(otherReal),
		})

		joinedChs := u.Channels()
		seen := make(map[string]struct{}, len(joinedChs))
		uChannels := make([]string, 0, len(joinedChs))

		for _, ch := range joinedChs {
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

		ctx := u.sessionContext()

		if br != nil && !isLocalService {
			remoteChannels, err := br.GetUserChannels(ctx, otherUserID)
			if u.isSessionStale(br, ctx) {
				return nil
			}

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
		maxTrailingLen := max(min(maxLineLen, wireTextBudget(s.Prefix(), irc.RPL_WHOISCHANNELS, myNick+" "+otherNick, maxLineLen)), 1)

		var line strings.Builder
		for _, chStr := range allChannels {
			if line.Len() > 0 && line.Len()+1+len(chStr) > maxTrailingLen {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{myNick, otherNick},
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
				Params:   []string{myNick, otherNick},
				Command:  irc.RPL_WHOISCHANNELS,
				Trailing: line.String(),
			})
		}

		var (
			otherUser *bridge.UserInfo
			details   bridge.UserDetails
		)

		if br != nil && !isLocalService {
			otherUser = br.GetUser(ctx, otherUserID)
			if u.isSessionStale(br, ctx) {
				return nil
			}

			if otherUser != nil && otherUser.User != "" {
				if detailer, ok := br.(bridge.UserDetailer); ok {
					details = detailer.UserDetails(ctx, otherUserID)
					if u.isSessionStale(br, ctx) {
						return nil
					}
				}
			}
		}

		isBot := details.IsBot || strings.Contains(otherRoles, "bot") || (otherUser != nil && strings.Contains(otherUser.Roles, "bot"))

		if !isBot {
			email := details.Email
			if email == "" && otherUser != nil {
				email = otherUser.Email
			}

			if email != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{myNick, otherNick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "email: " + sanitizeIRCTrailing(email),
				})
			}

			phone := details.Phone
			if phone == "" && otherUser != nil {
				phone = otherUser.Phone
			}

			if phone != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{myNick, otherNick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "phone: " + sanitizeIRCTrailing(phone),
				})
			}

			directory := details.Directory
			if directory == "" && otherUser != nil {
				directory = otherUser.Directory
			}

			if directory != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{myNick, otherNick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "directory: " + sanitizeIRCTrailing(directory),
				})
			}

			position := details.Position
			if position == "" && otherUser != nil {
				position = otherUser.Position
			}

			if position != "" {
				r = append(r, &irc.Message{
					Prefix:   s.Prefix(),
					Params:   []string{myNick, otherNick},
					Command:  RPL_WHOISSPECIAL,
					Trailing: "position: " + sanitizeIRCTrailing(position),
				})
			}
		}

		photo := details.Photo
		if photo == "" && otherUser != nil {
			photo = otherUser.Photo
		}

		if photo != "" {
			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{myNick, otherNick},
				Command:  RPL_WHOISSPECIAL,
				Trailing: "photo: " + sanitizeIRCTrailing(photo),
			})
		}

		if details.Secure {
			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{myNick, otherNick},
				Command:  RPL_WHOISSPECIAL,
				Trailing: "secure: verified",
			})
		}

		if br != nil && !isLocalService {
			status, _ := br.StatusUser(ctx, otherUserID)
			if u.isSessionStale(br, ctx) {
				return nil
			}

			if status != "" {
				if !br.IsOnline(status) {
					r = append(r, &irc.Message{
						Prefix:   s.Prefix(),
						Params:   []string{myNick, otherNick},
						Command:  irc.RPL_AWAY,
						Trailing: sanitizeIRCTrailing(utils.EmojiReplaceAliases(status, br.FormatterConfig().CustomEmoji)),
					})
				} else if status != statusOnline {
					r = append(r, &irc.Message{
						Prefix:   s.Prefix(),
						Params:   []string{myNick, otherNick},
						Command:  RPL_WHOISSPECIAL,
						Trailing: sanitizeIRCTrailing(utils.EmojiReplaceAliases(status, br.FormatterConfig().CustomEmoji)),
					})
				}
			}
		}

		if isLocalService {
			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{myNick, otherNick},
				Command:  irc.RPL_WHOISOPERATOR,
				Trailing: "is a Network Service",
			})
		} else if isBot {
			protocol := "Mattermost"

			if br != nil {
				if p := br.Protocol(); p != "" {
					protocol = u.protocolServerName(p)
				}
			}

			r = append(r, &irc.Message{
				Prefix:   s.Prefix(),
				Params:   []string{myNick, otherNick},
				Command:  RPL_WHOISBOT,
				Trailing: "is a bot (🤖) on " + protocol,
			})
		}

		r = append(r, &irc.Message{
			Prefix:   s.Prefix(),
			Params:   []string{myNick, otherNick},
			Command:  irc.RPL_ENDOFWHOIS,
			Trailing: "End of /WHOIS list.",
		})

		return u.Encode(r...)
	}

	return s.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{nickOrStar(u), who}, "No such nick/channel")
}

func handleCTCPPing(s Server, u *User, target string, prefix *irc.Prefix, parts []string) {
	hasClientArg := len(parts) > 1
	payload := ""

	if hasClientArg {
		payload = " " + parts[1]
	}

	start := time.Now()

	if br := u.currentBridge(); br != nil && target != s.Name() {
		pingCtx, cancel := context.WithTimeout(u.sessionContext(), 3*time.Second)
		err := br.Ping(pingCtx)

		cancel()

		if err != nil {
			if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
				logger.Debugf("CTCP PING failed for %s: %v", br.Protocol(), u.redactErrForLog(err))
			}

			return
		}
	}

	if payload == "" {
		payload = fmt.Sprintf(" %d %d", start.Unix(), start.Nanosecond()/1000)
	}

	reply := &irc.Message{
		Prefix:   prefix,
		Command:  irc.NOTICE,
		Params:   []string{u.getNick()},
		Trailing: fmt.Sprintf("\x01PING%s\x01", payload),
	}

	if hasClientArg {
		_ = u.encodeRedactedNotice(reply)
	} else {
		_ = u.encodeSingle(reply, false)
	}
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
		handleCTCPPing(s, u, target, prefix, parts)

		return true

	case "TIME":
		_ = u.encodeSingle(&irc.Message{
			Prefix:   prefix,
			Command:  irc.NOTICE,
			Params:   []string{u.getNick()},
			Trailing: fmt.Sprintf("\x01TIME %s\x01", time.Now().Format(time.RFC1123)),
		}, false)

		return true

	case "USERINFO":
		var info string

		if targetUser, exists := s.HasUser(target); exists && targetUser.UserInfo != nil {
			targetUser.infoMu.RLock()
			fullName := strings.TrimSpace(targetUser.FirstName + " " + targetUser.LastName)
			realName := targetUser.Real
			displayName := targetUser.DisplayName
			targetNick := targetUser.Nick
			targetUser.infoMu.RUnlock()

			switch {
			case fullName != "":
				info = fullName
			case realName != "":
				info = realName
			case displayName != "":
				info = displayName
			default:
				info = targetNick
			}
		} else if target == s.Name() {
			info = fmt.Sprintf("%s IRC bridge", s.Name())
		} else {
			info = target
		}

		_ = u.encodeSingle(&irc.Message{
			Prefix:   prefix,
			Command:  irc.NOTICE,
			Params:   []string{u.getNick()},
			Trailing: fmt.Sprintf("\x01USERINFO %s\x01", info),
		}, false)

		return true

	case "VERSION":
		ver := fmt.Sprintf("%s %s", s.Name(), s.Version())
		if features := s.Features(); features != "" {
			ver += " [" + features + "]"
		}

		_ = u.encodeSingle(&irc.Message{
			Prefix:   prefix,
			Command:  irc.NOTICE,
			Params:   []string{u.getNick()},
			Trailing: fmt.Sprintf("\x01VERSION %s\x01", ver),
		}, false)

		return true

	default:
		// Silently drop unhandled queries (CLIENTINFO, DCC, etc.)
		return true
	}
}

func isBridgeMessageTarget(s Server, target string) bool {
	if ch, exists := s.HasChannel(target); exists {
		chID := ch.ID()

		return chID != "&messages" && chID != "&users"
	}

	if toUser, exists := s.HasUser(target); exists {
		return !isServiceUser(toUser) && (toUser.Ghost || toUser.Me)
	}

	return false
}

func rejectAuthExpiredSend(s Server, u *User, target string) bool {
	if u.connState.Load() != connStateAuthExpired {
		return false
	}

	if !isBridgeMessageTarget(s, target) {
		return false
	}

	br := u.currentBridge()
	if br == nil {
		return false
	}

	proto := br.Protocol()
	sendDeliveryError(s, u, target, fmt.Sprintf("cannot send message: %s session expired — please re-authenticate (/msg %s login)", u.protocolServerName(proto), proto))

	return true
}

func sendDeliveryError(s Server, u *User, target, reason string) {
	reason = sanitizeIRCTrailing(reason)

	if _, ok := s.HasChannel(target); ok || strings.HasPrefix(target, "#") || strings.HasPrefix(target, "&") || strings.HasPrefix(target, "!") {
		_ = s.EncodeMessage(u, irc.ERR_CANNOTSENDTOCHAN, []string{u.getNick(), target}, reason)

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
