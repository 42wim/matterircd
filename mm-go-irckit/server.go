package irckit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
)

var ErrHandshakeFailed = errors.New("handshake failed")

var defaultVersion = "go-irckit"

const handshakeMsgTolerance = 20

// ID will normalize a name to be used as a unique identifier for comparison.
func ID(s string) string {
	if strings.HasPrefix(s, "!") {
		return s
	}

	return strings.ToLower(s)
}

type Prefixer interface {
	// Prefix returns a prefix configuration for the origin of the message.
	Prefix() *irc.Prefix
}

type Server interface { //nolint:interfacebloat
	Prefixer

	// Name of the server (usually hostname).
	Name() string

	// Motd is the Message of the Day for the server.
	Motd() []string

	// HardLineSplit returns whether lines exceeding IRC's line length limit are split.
	HardLineSplit() bool

	// MaxLineLength returns the configured maximum byte length per wrapped IRC line.
	MaxLineLength() int

	// Connect starts the handshake for a new user, blocks until it's completed or failed with an error.
	Connect(*User) error //nolint:inamedparam

	// Quit removes the user from all the channels and disconnects.
	Quit(*User, string) //nolint:inamedparam

	// HasUser returns an existing User with a given Nick.
	HasUser(string) (*User, bool) //nolint:inamedparam

	// HasUserID returns an existing User with a given ID
	HasUserID(string) (*User, bool) //nolint:inamedparam

	// RenameUser changes the Nick of a User if the new name is available.
	// Returns whether the rename was successful.
	RenameUser(*User, string) bool //nolint:inamedparam

	// Channel gets or creates a new channel with the given name and Id.
	Channel(string) Channel //nolint:inamedparam

	// ChannelWithName is Channel, but a channel that has to be created gets name instead
	// of the current name of channelID.
	ChannelWithName(channelID, name string) Channel

	// HasChannel returns an existing Channel with a given name.
	HasChannel(string) (Channel, bool) //nolint:inamedparam

	// UnlinkChannel removes the channel from the server's storage if it
	// exists. Once removed, the server is free to create a fresh channel with
	// the same ID. The server is not responsible for evicting members of an
	// unlinked channel.
	UnlinkChannel(Channel) //nolint:inamedparam

	Add(u *User) bool
	BatchAdd(users []*User)
	Handle(u *User)
	Logout(u *User)
	ChannelCount() int
	ClientCount() int
	UserCount() int
	EncodeMessage(u *User, cmd string, params []string, trailing string) error

	Version() string
	Features() string
}

// ServerConfig produces a Server setup with configuration options.
type ServerConfig struct {
	// Name is used as the prefix for the server.
	Name string
	// Version string of the server (default: go-irckit).
	Version string
	// Features is an optional comma-separated list of enabled build features shown in CTCP VERSION replies.
	Features string
	// Motd is the message of the day for the server, list of message lines where each line should be max 80 chars.
	Motd []string
	// InviteOnly prevents regular users from joining and making new channels.
	InviteOnly bool
	// MaxNickLen is the maximum length for a NICK value (default: 32)
	MaxNickLen int

	// DiscardEmpty setting will start a goroutine to discard empty channels.
	DiscardEmpty bool
	// NewChannel overrides the constructor for a new Channel in a given Server and Name.
	NewChannel func(s Server, channelId string, name string, service string, modes map[string]bool) Channel
	// Commands is the handler registry to use (default: DefaultCommands())
	Commands Commands
}

var (
	serviceName   = "service"
	activeClients atomic.Int64

	activeSessionsMu     sync.Mutex
	activeSessionsCount  int
	activeSessionsZeroCh chan struct{}
)

func trackActiveSessionStart() {
	activeSessionsMu.Lock()
	if activeSessionsCount == 0 {
		activeSessionsZeroCh = make(chan struct{})
	}

	activeSessionsCount++
	activeSessionsMu.Unlock()
}

func trackActiveSessionDone() {
	activeSessionsMu.Lock()
	activeSessionsCount--

	if activeSessionsCount == 0 && activeSessionsZeroCh != nil {
		close(activeSessionsZeroCh)
		activeSessionsZeroCh = nil
	}

	activeSessionsMu.Unlock()
}

// WaitActiveSessions blocks until all active IRC client sessions have completed
// teardown (bridge logout, channel cleanup, and service commands) or ctx expires.
func WaitActiveSessions(ctx context.Context) error {
	for {
		activeSessionsMu.Lock()
		if activeSessionsCount == 0 {
			activeSessionsMu.Unlock()

			return nil
		}

		ch := activeSessionsZeroCh
		activeSessionsMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c ServerConfig) Server() Server {
	activeClients.Add(1)

	if c.NewChannel == nil {
		c.NewChannel = NewChannel
	}

	if c.Commands == nil {
		c.Commands = sharedDefaultCommands
	}

	if c.Version == "" {
		c.Version = defaultVersion
	}

	if c.Name == "" {
		c.Name = "go-irckit"
	}

	if c.MaxNickLen == 0 {
		c.MaxNickLen = 32
	}

	srv := &server{
		config:      c,
		prefix:      irc.Prefix{Name: c.Name},
		users:       map[string]*User{},
		usersByNick: map[string][]*User{},
		channels:    map[string]Channel{},
		created:     time.Now(),
		commands:    c.Commands,
	}

	return srv
}

// NewServer creates a server.
func NewServer(name string) Server {
	return ServerConfig{Name: name}.Server()
}

type server struct {
	sync.RWMutex

	config   ServerConfig
	prefix   irc.Prefix
	created  time.Time
	commands Commands

	u           *User
	users       map[string]*User
	usersByNick map[string][]*User
	channels    map[string]Channel

	closeOnce sync.Once
}

func (s *server) Name() string {
	return s.config.Name
}

func (s *server) Motd() []string {
	return s.config.Motd
}

const defaultMaxLineLength = 460

// HardLineSplit defaults to true while no user is connected, like the config default.
func (s *server) HardLineSplit() bool {
	s.RLock()
	u := s.u
	s.RUnlock()

	if u == nil || u.userSession == nil || u.cfg == nil {
		return true
	}

	return u.cfg.Current().HardLineSplit
}

// MaxLineLength defaults to 460 while no user is connected, like the config default.
func (s *server) MaxLineLength() int {
	s.RLock()
	u := s.u
	s.RUnlock()

	if u == nil {
		return defaultMaxLineLength
	}

	return u.maxLineLength()
}

func (s *server) Close() error {
	// TODO: Send notice or something?
	// TODO: Clear channels?
	s.Lock()

	users := make([]*User, 0, len(s.users))
	for _, u := range s.users {
		users = append(users, u)
	}

	s.Unlock()

	for _, u := range users {
		u.Close()
	}

	return nil
}

// Prefix returns the server's command prefix string.
func (s *server) Prefix() *irc.Prefix {
	return &s.prefix
}

// HasUser returns whether a given user is in the server.
func (s *server) HasUser(nick string) (*User, bool) {
	s.RLock()
	defer s.RUnlock()

	// Service bots are keyed by their nick. Check that first as the index below may
	// also contain a remote user with the same nick.
	if u, ok := s.users[strings.ToLower(nick)]; ok && u.getNick() == nick {
		return u, true
	}

	var (
		foldMatch     *User
		foldAmbiguous bool
	)

	for _, u := range s.usersByNick[canonicalFoldKey(nick)] {
		uNick := u.getNick()
		if uNick == nick {
			return u, true
		}

		if strings.EqualFold(uNick, nick) {
			if foldMatch != nil && foldMatch != u {
				foldAmbiguous = true
			} else {
				foldMatch = u
			}
		}
	}

	if foldMatch != nil && !foldAmbiguous {
		return foldMatch, true
	}

	return nil, false
}

// canonicalFoldKey maps s to a canonical key that is identical for any two strings
// for which strings.EqualFold returns true, with a zero-allocation fast path for
// already-lowercase ASCII strings.
func canonicalFoldKey(s string) string {
	for i := range len(s) {
		b := s[i]
		if b >= utf8.RuneSelf || (b >= 'A' && b <= 'Z') {
			return canonicalFoldKeySlow(s, i)
		}
	}

	return s
}

func canonicalFoldKeySlow(s string, first int) string {
	var b strings.Builder

	b.Grow(len(s))
	b.WriteString(s[:first])

	for _, r := range s[first:] {
		if r < utf8.RuneSelf {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}

			b.WriteRune(r)

			continue
		}

		b.WriteRune(canonicalSimpleFoldRune(r))
	}

	return b.String()
}

func canonicalSimpleFoldRune(r rune) rune {
	minR := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < minR {
			minR = f
		}
	}

	if minR >= 'A' && minR <= 'Z' {
		minR += 'a' - 'A'
	}

	return minR
}

func (s *server) indexUserNickLocked(u *User) {
	if u == nil {
		return
	}

	nick := u.getNick()
	if nick == "" {
		return
	}

	if s.usersByNick == nil {
		s.usersByNick = make(map[string][]*User)
	}

	key := canonicalFoldKey(nick)
	s.usersByNick[key] = append(s.usersByNick[key], u)
}

func (s *server) unindexUserNickLocked(u *User, nick string) {
	if u == nil || nick == "" || s.usersByNick == nil {
		return
	}

	key := canonicalFoldKey(nick)

	bucket := s.usersByNick[key]
	for i, existing := range bucket {
		if existing != u {
			continue
		}

		last := len(bucket) - 1
		bucket[i] = bucket[last]
		bucket[last] = nil
		bucket = bucket[:last]

		if len(bucket) == 0 {
			delete(s.usersByNick, key)
		} else {
			s.usersByNick[key] = bucket
		}

		return
	}
}

func (s *server) updateGhostNick(u *User, newNick string) {
	s.Lock()
	s.unindexUserNickLocked(u, u.getNick())
	u.setNick(newNick)

	if s.users[u.ID()] == u {
		s.indexUserNickLocked(u)
	}

	s.Unlock()
}

func (s *server) tryUpdateGhostNick(owner, ghost *User, newNick string) (*irc.Prefix, bool) {
	if !isValidClientNick(newNick) || isReservedServiceNick(newNick) {
		return nil, false
	}

	if owner != nil && owner != ghost && strings.EqualFold(owner.getNick(), newNick) {
		return nil, false
	}

	s.Lock()
	defer s.Unlock()

	if (s.u != nil && s.u != ghost && strings.EqualFold(s.u.getNick(), newNick)) || s.isNickTakenLocked(ghost, newNick) {
		return nil, false
	}

	oldPrefix := ghost.Prefix()

	s.unindexUserNickLocked(ghost, oldPrefix.Name)
	ghost.setNick(newNick)

	if s.users[ghost.ID()] == ghost {
		s.indexUserNickLocked(ghost)
	}

	return oldPrefix, true
}

func setGhostNick(srv Server, ghost *User, newNick string) {
	if s, ok := srv.(*server); ok {
		s.updateGhostNick(ghost, newNick)

		return
	}

	ghost.setNick(newNick)
}

func trySetGhostNick(srv Server, owner, ghost *User, newNick string) (*irc.Prefix, bool) {
	if s, ok := srv.(*server); ok {
		return s.tryUpdateGhostNick(owner, ghost, newNick)
	}

	if !isValidClientNick(newNick) || isReservedServiceNick(newNick) {
		return nil, false
	}

	if owner != nil && owner != ghost && strings.EqualFold(owner.getNick(), newNick) {
		return nil, false
	}

	if existing, ok := srv.HasUser(newNick); ok && existing != ghost {
		return nil, false
	}

	oldPrefix := ghost.Prefix()
	ghost.setNick(newNick)

	return oldPrefix, true
}

func (s *server) removeUserKeyLocked(u *User, oldID string) (string, bool) {
	if oldID != "" && s.users[oldID] == u {
		delete(s.users, oldID)

		return oldID, true
	}

	var (
		actualKey string
		found     bool
	)

	for id, existing := range s.users {
		if existing == u {
			if !found {
				actualKey = id
			}

			delete(s.users, id)

			found = true
		}
	}

	return actualKey, found
}

func (s *server) hasUserPointerLocked(u *User, id string) bool {
	if id != "" && s.users[id] == u {
		return true
	}

	for _, existing := range s.users {
		if existing == u {
			return true
		}
	}

	return false
}

func (s *server) rekeyUser(u *User, oldID string) {
	if u == nil {
		return
	}

	newID := u.ID()
	if oldID == newID || newID == "" {
		return
	}

	s.Lock()
	defer s.Unlock()

	actualOldID, removed := s.removeUserKeyLocked(u, oldID)
	if !removed {
		return
	}

	existing, exists := s.users[newID]
	canReplace := !exists || existing == u || (existing.Conn == nil && existing.getHost() != serviceName)

	if canReplace {
		if exists && existing != u {
			s.unindexUserNickLocked(existing, existing.getNick())
		}

		s.users[newID] = u

		return
	}

	if actualOldID != "" {
		s.users[actualOldID] = u
	}
}

func (s *server) HasUserID(userID string) (*User, bool) {
	s.RLock()
	u, exists := s.users[strings.ToLower(userID)]
	s.RUnlock()

	return u, exists
}

func truncateNick(nick string, maxBytes int) string {
	if maxBytes <= 0 || len(nick) <= maxBytes {
		return nick
	}

	n := 0

	for i := range nick {
		if i > maxBytes {
			break
		}

		n = i
	}

	return nick[:n]
}

func isValidClientNick(nick string) bool {
	if nick == "" || nick[0] == ':' || nick[0] == '#' || nick[0] == '&' {
		return false
	}

	for i := range len(nick) {
		b := nick[i]
		if b <= ' ' || b == 0x7f || b == '!' || b == '@' || b == ',' || b == '*' || b == '?' {
			return false
		}
	}

	return true
}

// Rename will attempt to rename the given user's Nick if it's available.
func (s *server) RenameUser(u *User, newNick string) bool {
	if !isValidClientNick(newNick) {
		_ = s.EncodeMessage(u, irc.ERR_ERRONEUSNICKNAME, []string{nickOrStar(u), newNick}, "Erroneous nickname")

		return false
	}

	rawNick := newNick
	newNick = truncateNick(newNick, s.config.MaxNickLen)

	s.Lock()
	if isReservedServiceNick(rawNick) || isReservedServiceNick(newNick) || s.isNickTakenLocked(u, newNick) {
		s.Unlock()
		_ = s.EncodeMessage(u, irc.ERR_NICKNAMEINUSE, []string{nickOrStar(u), newNick}, "Nickname is already in use")

		return false
	}

	id := u.ID()
	if !s.hasUserPointerLocked(u, id) {
		s.Unlock()

		return false
	}

	oldPrefix := u.Prefix()

	s.unindexUserNickLocked(u, oldPrefix.Name)
	u.setNick(newNick)
	s.indexUserNickLocked(u)
	s.Unlock()

	changeMsg := &irc.Message{
		Prefix:  oldPrefix,
		Command: irc.NICK,
		Params:  []string{newNick},
	}

	_ = u.Encode(changeMsg)
	for _, other := range u.VisibleTo() {
		_ = other.Encode(changeMsg)
	}

	return true
}

// HasChannel returns whether a given channel already exists.
func (s *server) HasChannel(channelID string) (Channel, bool) {
	s.RLock()
	ch, exists := s.channels[channelID]
	s.RUnlock()

	if !exists || isChannelUnlinked(ch) {
		return nil, false
	}

	return ch, true
}

func (s *server) userBridge() bridge.Bridger {
	s.RLock()
	u := s.u
	s.RUnlock()

	if u == nil {
		return nil
	}

	return u.currentBridge()
}

// channelNameOr returns name, or the current name of the channel if it is empty, which
// the bridge may have to look up.
func channelNameOr(u *User, br bridge.Bridger, channelID, name string) string {
	if name != "" {
		return name
	}

	return br.GetChannelName(u.sessionContext(), channelID)
}

// Channel returns an existing or new channel with the give name.
func (s *server) Channel(channelID string) Channel {
	return s.ChannelWithName(channelID, "")
}

func shouldLogMissingChannel(channelID string, u *User) bool {
	return channelID != "" && !strings.HasPrefix(channelID, "&") &&
		u != nil && channelID != u.getNick() && channelID != u.getUsername()
}

//nolint:funlen
func (s *server) ChannelWithName(channelID, nameOverride string) Channel {
	s.RLock()
	ch, ok := s.channels[channelID]
	s.RUnlock()

	if ok && !isChannelUnlinked(ch) {
		return ch
	}

	var (
		service, name string
		info          *bridge.ChannelInfo
		err           error
	)

	// Safely retrieve the global user pointer to prevent concurrent dereference panics
	s.RLock()
	u := s.u
	s.RUnlock()

	var br bridge.Bridger
	if u != nil {
		br = u.currentBridge()
	}

	if br != nil {
		service = br.Protocol()
		name = channelNameOr(u, br, channelID, nameOverride)
		info, err = br.GetChannel(u.sessionContext(), channelID)
	} else {
		service = serviceName
		name = cmp.Or(nameOverride, channelID)
		err = errors.New("no active user bridge")
	}

	if err != nil || info == nil {
		// don't error on our special channels
		if err != nil && shouldLogMissingChannel(channelID, u) {
			level := u.redactLogLevel()
			logger.Errorf("didn't find channel %s (%s): %s", redactLogID(level, channelID), redactLogChannel(level, name), u.redactErrForLog(err))
		}

		info = &bridge.ChannelInfo{}
	}

	modes := make(map[string]bool, 1)
	if info.Private {
		modes["p"] = true
	}

	newCh := s.config.NewChannel(s, channelID, name, service, modes)

	s.Lock()
	defer s.Unlock()

	if ch, ok := s.channels[channelID]; ok && !isChannelUnlinked(ch) {
		return ch
	}

	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		level := u.redactLogLevel()
		logger.Tracef("new channel %s (id: %s)", redactLogChannel(level, name), redactLogID(level, channelID))
	}

	s.channels[channelID] = newCh
	if name != "" {
		s.channels[name] = newCh
	}

	return newCh
}

// UnlinkChannel unlinks the channel from the server's storage.
// By iterating the entire map, we guarantee all aliases are eradicated,
// preventing ghost channels from lingering in memory and blocking the GC.
func (s *server) UnlinkChannel(ch Channel) {
	s.Lock()
	for k, v := range s.channels {
		if v == ch {
			delete(s.channels, k)
		}
	}
	s.Unlock()
}

// Connect starts the handshake for a new User and returns when complete or failed.
func (s *server) Connect(u *User) error {
	err := s.handshake(u)
	if err != nil {
		// Track failed-handshake teardown as an active session so WaitActiveSessions
		// waits for Quit, DecodeCh draining, and any service commands spawned during
		// the post-welcome window before shutdown closes shared resources (e.g. BoltDBs).
		trackActiveSessionStart()

		defer trackActiveSessionDone()

		s.Quit(u, "")
		u.Close()

		// The handshake started Decode(), which may still be handing over buffered
		// messages until u.Close() causes it to exit and close u.DecodeCh.
		if !u.Ghost && u.DecodeCh != nil {
			for range u.DecodeCh {
				// discard
			}
		}

		u.waitServiceCommands()

		return err
	}

	u.startWriteLoop()

	trackActiveSessionStart()

	go func() {
		defer trackActiveSessionDone()

		s.handle(u)
	}()

	return nil
}

// Quit will remove the user from all channels and disconnect.
func (s *server) Quit(u *User, message string) {
	s.closeOnce.Do(func() {
		activeClients.Add(-1)
	})

	// Only the first Quit (the QUIT command, the connection closing or handle() returning, whichever
	// comes first) waits and cleans up. The others return at once instead of passing the context
	// check below at the same time, while that first one is still waiting.
	if !u.quitting.CompareAndSwap(false, true) {
		return
	}

	// Messages that are still on their way (the one that was held in the paste buffer when the
	// user quit, for example) would get aborted by the cancel below. Give them time to be sent.
	u.waitMsgChanLocks(5 * time.Second)

	if u.ctx != nil && u.ctx.Err() != nil {
		return
	}

	if u.cancel != nil {
		u.cancel()
	}

	// Don't hold eventLoopMutex while logging out: the logout hands an event to the event
	// loop, and that loop is started while holding the mutex.
	u.eventLoopMutex.Lock()
	br := u.br
	u.eventLoopMutex.Unlock()

	if br != nil {
		u.stopAndLogoutBridge(br)
	}

	for _, ch := range u.Channels() {
		if c, ok := ch.(*channel); ok {
			c.partQuitting(u, message)
		} else {
			ch.Part(u, message)
		}
	}

	s.sweep(u)

	go u.Close()
}

// ClientCount returns the global count of active IRC client connections.
func (s *server) ClientCount() int {
	return int(activeClients.Load())
}

// Len returns the number of users connected to the server.
func (s *server) Len() int {
	s.RLock()
	defer s.RUnlock()

	return len(s.users)
}

func (s *server) welcome(u *User) error {
	nick := u.getNick()

	var versionParam string
	if s.config.Version != "" {
		versionParam = strings.ReplaceAll(s.config.Version, " ", "-")
	}

	err := u.Encode(
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_WELCOME,
			Params:   []string{nick},
			Trailing: fmt.Sprintf("Welcome! %s", u.Prefix()),
		},
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_YOURHOST,
			Params:   []string{nick},
			Trailing: fmt.Sprintf("Your host is %s, running version %s", s.config.Name, s.config.Version),
		},
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_CREATED,
			Params:   []string{nick},
			Trailing: fmt.Sprintf("This server was created %s", s.created.Format(time.UnixDate)),
		},
		&irc.Message{
			Prefix:  s.Prefix(),
			Command: irc.RPL_MYINFO,
			Params:  []string{nick, s.config.Name, versionParam, "o", "o"},
		},
		&irc.Message{
			Prefix:   s.Prefix(),
			Command:  irc.RPL_ISUPPORT,
			Params:   []string{nick, "CHANMODES=b,k,l,ips", "PREFIX=(ov)@+", "NETWORK=matterircd"},
			Trailing: "are supported by this server",
		},
	)
	if err != nil {
		return err
	}

	err = CmdLusers(s, u, nil)
	if err != nil {
		return err
	}

	// Always include motd, even if it's empty? Seems some clients expect it (libpurple?).
	return CmdMotd(s, u, nil)
}

func (s *server) EncodeMessage(u *User, cmd string, params []string, trailing string) error {
	return u.Encode(&irc.Message{
		Prefix:   s.Prefix(),
		Command:  cmd,
		Params:   params,
		Trailing: trailing,
	})
}

func (s *server) Handle(u *User) {
	s.handle(u)
}

func parseThreadTag(tagStr string) string {
	tagStr = strings.TrimPrefix(tagStr, "@")

	for len(tagStr) > 0 {
		tag, rest, _ := strings.Cut(tagStr, ";")
		tagStr = rest

		key, val, found := strings.Cut(tag, "=")
		if found && (strings.EqualFold(key, "+draft/thread") || strings.EqualFold(key, "+thread")) {
			return val
		}
	}

	return ""
}

func isActiveTypingTag(tagStr string) bool {
	tagStr = strings.TrimPrefix(tagStr, "@")

	for len(tagStr) > 0 {
		tag, rest, _ := strings.Cut(tagStr, ";")
		tagStr = rest

		key, val, found := strings.Cut(tag, "=")
		if found && (strings.EqualFold(key, "+typing") || strings.EqualFold(key, "+draft/typing")) {
			return strings.EqualFold(val, "active")
		}
	}

	return false
}

const minSlackTokenLen = 20

func isSlackToken(pass string) bool {
	if strings.HasPrefix(pass, "xoxp-") && len(pass) >= minSlackTokenLen {
		return true
	}

	if token, cookie, ok := strings.Cut(pass, "|d="); ok {
		if !strings.HasSuffix(cookie, ";") {
			return false
		}

		cookie = strings.TrimSuffix(cookie, ";")

		return strings.HasPrefix(token, "xoxc-") && len(token) >= minSlackTokenLen &&
			strings.HasPrefix(cookie, "xoxd-") && len(cookie) >= minSlackTokenLen
	}

	return false
}

const (
	maxConcurrentCommands = 32
	maxQueuedCommands     = 256
	maxConcurrentPings    = 4
	cmdTagMsg             = "TAGMSG"
	cmdMonitor            = "MONITOR"
	cmdWhowas             = "WHOWAS"
	cmdUserhost           = "USERHOST"
)

type cmdJob struct {
	msg         *irc.Message
	prevs       []<-chan struct{}
	next        chan struct{}
	lockTargets []string
}

func (s *server) commandLockTargets(u *User, msg *irc.Message) ([]<-chan struct{}, chan struct{}, []string) {
	switch msg.Command {
	case irc.PRIVMSG:
		if len(msg.Params) == 0 {
			return nil, nil, nil
		}

		var target string

		if ch, ok := s.HasChannel(msg.Params[0]); ok {
			target = ch.ID()
		} else if toUser, ok := s.HasUser(msg.Params[0]); ok {
			target = toUser.getUser()
		}

		if target == "" {
			return nil, nil, nil
		}

		prevs, next := u.getMsgChanLocks(target)

		return prevs, next, []string{target}

	case irc.PART:
		rawTargets := msg.Trailing
		if len(msg.Params) > 0 {
			rawTargets = msg.Params[0]
		}

		if rawTargets == "" {
			return nil, nil, nil
		}

		var targets []string

		for chName := range strings.SplitSeq(rawTargets, ",") {
			if ch, ok := s.HasChannel(chName); ok {
				targets = append(targets, ch.ID())
			}
		}

		if len(targets) == 0 {
			return nil, nil, nil
		}

		prevs, next := u.getMsgChanLocks(targets...)

		return prevs, next, targets

	default:
		return nil, nil, nil
	}
}

func isTraceOnlyExecutedCmd(cmd string) bool {
	switch cmd {
	case irc.PING, irc.MODE, cmdTagMsg, irc.WHO, irc.WHOIS:
		return true
	default:
		return false
	}
}

func logExecutedCommand(cmd string, logMsg *irc.Message, logErr error) {
	if isTraceOnlyExecutedCmd(cmd) {
		if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
			logger.Tracef("Executed %#v %#v", logMsg, logErr)
		}

		return
	}

	if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.Debugf("Executed %#v %#v", logMsg, logErr)
	}
}

func redactDecodedMsgForLog(u *User, origMsg, credMsg *irc.Message, preMsg irc.Message, level config.RedactLogLevel) *irc.Message {
	if !level.Enabled() {
		return credMsg
	}

	if credMsg != origMsg {
		owned := false
		work := credMsg

		if strings.HasPrefix(work.Command, "@") {
			work = redactInboundTagsForLog(work, level, &owned)
		}

		if work.Prefix != nil {
			work = u.redactMessagePrefixOnly(work, level, &owned)
		}

		return work
	}

	snap := preMsg

	redacted, trailingRedacted := redactInboundContentMsgForLevel(&snap, level, u.isActiveServiceBotTarget)
	owned := true

	if level.RedactUsers() {
		return u.redactInboundIdentitiesWithState(redacted, level, owned, trailingRedacted, true)
	}

	if strings.HasPrefix(redacted.Command, "@") {
		redacted = redactInboundTagsForLog(redacted, level, &owned)
	}

	if redacted.Prefix != nil {
		redacted = u.redactMessagePrefixOnly(redacted, level, &owned)
	}

	return redactInboundContentPII(redacted, level, &owned, trailingRedacted)
}

func (s *server) logDecodedCommandOutcome(u *User, cmd string, origMsg, credMsg, logMsg *irc.Message, preMsg irc.Message, logLevel config.RedactLogLevel, err error) {
	execLogEnabled := logger.Logger.IsLevelEnabled(logrus.DebugLevel)
	if execLogEnabled && isTraceOnlyExecutedCmd(cmd) {
		execLogEnabled = logger.Logger.IsLevelEnabled(logrus.TraceLevel)
	}

	needLog := execLogEnabled || (err != nil && !errors.Is(err, ErrUnknownCommand))

	level := config.RedactLogOff
	if needLog {
		level = u.redactLogLevel()
	}

	if level.Enabled() && (logMsg == credMsg || level > logLevel) {
		logMsg = redactDecodedMsgForLog(u, origMsg, credMsg, preMsg, level)
	}

	logErr := err
	if level.Enabled() {
		logErr = redactHandlerErrForLog(err)
	}

	logExecutedCommand(cmd, logMsg, logErr)

	if errors.Is(err, ErrUnknownCommand) {
		// TODO: Emit event?
	} else if err != nil {
		logger.Errorf("handler error for %s: %s: %#v", u.redactLogUserID(level, u.ID()), logErr.Error(), logMsg)

		wireErrMsg := fmt.Sprintf("%s: %#v", err.Error(), credMsg)
		s.EncodeMessage(u, irc.PRIVMSG, []string{u.getNick()}, wireErrMsg) //nolint:errcheck
	}
}

func redactDroppedCommandForLog(msg *irc.Message, level config.RedactLogLevel) string {
	if msg == nil {
		return ""
	}

	if hasMalformedCommandPayload(msg) || strings.HasPrefix(msg.Command, "@") {
		if level.Enabled() {
			return config.RedactLogPayload(msg.Command)
		}

		return redactedParam
	}

	return msg.Command
}

func (s *server) runDecodedCommand(u *User, job cmdJob) {
	if job.next != nil {
		defer func() {
			close(job.next)
			u.releaseMsgChanLocks(job.next, job.lockTargets...)
		}()

		for _, prev := range job.prevs {
			<-prev
		}
	}

	if job.msg.Command != irc.QUIT && u.ctx != nil && u.ctx.Err() != nil {
		return
	}

	u.recordIRCCommand(job.msg.Command)

	// Redact credentials before running the command so in-place payload
	// mutations (e.g. Irc2Markdown or parameter joining) cannot defeat
	// credential redaction. Keep preMsg as a stack value and only take the
	// address of a copy inside the redaction helper so preMsg does not escape
	// to the heap when RedactMessageLogs or debug logging is disabled.
	credMsg := redactIncomingMsg(job.msg)
	preMsg := *credMsg
	logMsg := credMsg
	logLevel := config.RedactLogOff

	needExecLog := logger.Logger.IsLevelEnabled(logrus.DebugLevel)
	if needExecLog && isTraceOnlyExecutedCmd(job.msg.Command) {
		needExecLog = logger.Logger.IsLevelEnabled(logrus.TraceLevel)
	}

	if needExecLog {
		if level := u.redactLogLevel(); level.Enabled() {
			logMsg = redactDecodedMsgForLog(u, job.msg, credMsg, preMsg, level)
			logLevel = level
		}
	}

	err := s.commands.Run(s, u, job.msg)

	s.logDecodedCommandOutcome(u, job.msg.Command, job.msg, credMsg, logMsg, preMsg, logLevel, err)
}

//nolint:funlen,gocognit,gocyclo
func (s *server) handle(u *User) {
	var (
		partMsg     string
		cmdWg       sync.WaitGroup
		inFlight    atomic.Int32
		workerCount int
	)

	workCh := make(chan cmdJob, maxQueuedCommands)
	queueSem := make(chan struct{}, maxQueuedCommands)
	pingSem := make(chan struct{}, maxConcurrentPings)

	registerProfSession(u)
	defer unregisterProfSession(u)

	sharedWakeTracker.acquire()
	defer sharedWakeTracker.release()

	// LIFO teardown order: Quit waits up to 5s for msgChanLocks while workers
	// finish draining, then cancels u.ctx and tears down the bridge; close(workCh)
	// lets workers exit cleanly; cmdWg.Wait ensures no new handleServiceBot
	// goroutines can be spawned; waitServiceCommands drains active service commands.
	defer u.waitServiceCommands()
	defer cmdWg.Wait()
	defer close(workCh)
	defer s.Quit(u, partMsg)

	for msg := range u.DecodeCh {
		if msg == nil {
			// Ignore empty messages
			continue
		}

		var rawTags string

		if strings.HasPrefix(msg.Command, "@") && len(msg.Params) > 0 {
			rawTags = msg.Command
			threadID := parseThreadTag(rawTags)

			msg.Command = strings.ToUpper(msg.Params[0])
			msg.Params = msg.Params[1:]

			if threadID != "" && msg.Command == cmdTagMsg && len(msg.Params) == 1 {
				msg.Params = append(msg.Params, threadID)
			}
		}

		if msg.Command == cmdTagMsg && !isActiveTypingTag(rawTags) {
			continue
		}

		// Handle QUIT and PING outside the bounded worker queue so keepalives and
		// explicit disconnects always run even when all workers are busy, and
		// server.handle never blocks reading u.DecodeCh.
		if msg.Command == irc.QUIT {
			if u.quitting.Load() {
				continue
			}

			quitMsg := msg

			cmdWg.Go(func() {
				s.runDecodedCommand(u, cmdJob{msg: quitMsg})
			})

			continue
		}

		if msg.Command == irc.PING {
			select {
			case pingSem <- struct{}{}:
				pingMsg := msg

				cmdWg.Go(func() {
					defer func() { <-pingSem }()

					s.runDecodedCommand(u, cmdJob{msg: pingMsg})
				})
			default:
			}

			continue
		}

		if u.ctx != nil && u.ctx.Err() != nil {
			continue
		}

		select {
		case queueSem <- struct{}{}:
		default:
			recordCmdQueueDrop()

			level := u.redactLogLevel()
			logger.Warnf("command queue full for %s, dropping %s", u.redactLogUserID(level, u.ID()), redactDroppedCommandForLog(msg, level))
			_ = s.EncodeMessage(u, irc.NOTICE, []string{nickOrStar(u)}, "too many commands in flight, please wait")

			continue
		}

		prevs, next, lockTargets := s.commandLockTargets(u, msg)
		pending := int(inFlight.Add(1))
		recordCmdQueueDepth(pending)

		// Guaranteed non-blocking: queueSem capacity matches workCh capacity and
		// tokens are only released by workers after popping from workCh.
		workCh <- cmdJob{
			msg:         msg,
			prevs:       prevs,
			next:        next,
			lockTargets: lockTargets,
		}

		if workerCount < maxConcurrentCommands && pending > workerCount {
			workerCount++

			cmdWg.Go(func() {
				for job := range workCh {
					<-queueSem

					s.runDecodedCommand(u, job)
					inFlight.Add(-1)
				}
			})
		}
	}
}

func (s *server) BatchAdd(users []*User) {
	s.batchAddOrGet(users)
}

func (s *server) batchAddOrGet(users []*User) map[*User]*User {
	if len(users) == 0 {
		return nil
	}

	s.Lock()
	defer s.Unlock()

	if s.users == nil {
		s.users = make(map[string]*User, len(users))
	}

	var replaced map[*User]*User

	for _, u := range users {
		id := u.ID()
		if existing, exists := s.users[id]; exists {
			if existing != u {
				if replaced == nil {
					replaced = make(map[*User]*User)
				}

				replaced[u] = existing
			}

			continue
		}

		s.users[id] = u
		s.indexUserNickLocked(u)
	}

	return replaced
}

func (s *server) addOrGetGhost(u *User) *User {
	s.Lock()
	defer s.Unlock()

	if s.users == nil {
		s.users = make(map[string]*User, 1)
	}

	id := u.ID()
	if existing, exists := s.users[id]; exists {
		return existing
	}

	s.users[id] = u
	s.indexUserNickLocked(u)

	return u
}

func (s *server) Add(u *User) bool {
	return s.add(u)
}

func (s *server) isNickTakenLocked(self *User, nick string) bool {
	if existing, exists := s.users[ID(nick)]; exists && existing != self {
		return true
	}

	for _, existing := range s.usersByNick[canonicalFoldKey(nick)] {
		if existing != self && strings.EqualFold(existing.getNick(), nick) {
			return true
		}
	}

	return false
}

func (s *server) canRenameUser(u *User, newNick string) (bool, string) {
	if !isValidClientNick(newNick) {
		return false, irc.ERR_ERRONEUSNICKNAME
	}

	rawNick := newNick
	newNick = truncateNick(newNick, s.config.MaxNickLen)

	s.RLock()
	taken := isReservedServiceNick(rawNick) || isReservedServiceNick(newNick) || s.isNickTakenLocked(u, newNick)
	s.RUnlock()

	if taken {
		return false, irc.ERR_NICKNAMEINUSE
	}

	return true, ""
}

func (s *server) add(u *User) bool {
	s.Lock()
	defer s.Unlock()

	nick := u.getNick()
	if u.Conn != nil && (isReservedServiceNick(nick) || s.isNickTakenLocked(u, nick)) {
		return false
	}

	id := u.ID()
	if existing, exists := s.users[id]; exists {
		if u.Conn == nil || existing.Conn != nil || existing.getHost() != serviceName {
			return false
		}

		// Disambiguate client handshake USER that matches a local service bot
		// (e.g. USER slack) instead of colliding with the service bot key.
		u.infoMu.Lock()
		u.User = "~" + u.User
		u.infoMu.Unlock()

		id = u.ID()
		if _, exists2 := s.users[id]; exists2 {
			return false
		}
	}

	s.users[id] = u
	s.indexUserNickLocked(u)

	return true
}

func (s *server) removeService(nick string) {
	s.Lock()
	defer s.Unlock()

	id := strings.ToLower(nick)
	if usr, ok := s.users[id]; ok && usr.Conn == nil && usr.getHost() == serviceName {
		s.unindexUserNickLocked(usr, usr.getNick())
		delete(s.users, id)
	}
}

//nolint:funlen,gocognit,gocyclo
func (s *server) handshake(u *User) error {
	defer func() {
		clear(u.Pass)
		u.Pass = nil
	}()

	// Assign host
	u.Host = u.ResolveHost()
	go u.Decode()

	timeout := u.cfg.Current().HandshakeTimeout
	if timeout == 0 {
		timeout = 10
	}

	handshakeTimer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer handshakeTimer.Stop()

	// Consume N messages then give up.
	i := handshakeMsgTolerance
	capNegotiating := false
	// Read messages until we filled in USER details.
outerloop:
	for {
		select {
		case msg, ok := <-u.DecodeCh:
			if !ok {
				return ErrHandshakeFailed
			}
			// fmt.Printf("in handshake %#v\n", msg)
			i--
			// Consume N messages then give up.
			if i == 0 {
				break outerloop
			}

			if msg == nil {
				// Empty message, ignore.
				continue
			}

			// apparently NICK message can have a : prefix on connection
			// https://github.com/42wim/matterircd/issues/32
			if msg.Command == irc.CAP && msg.Trailing != "" && len(msg.Params) == 0 {
				msg.Params = append(msg.Params, msg.Trailing)
				msg.Trailing = ""
			} else if (msg.Command == irc.NICK || msg.Command == irc.PASS || msg.Command == irc.JOIN) && msg.Trailing != "" {
				msg.Params = append(msg.Params, msg.Trailing)
			}

			if len(msg.Params) < 1 {
				continue
			}

			switch msg.Command {
			case irc.NICK:
				if !isValidClientNick(msg.Params[0]) {
					_ = s.EncodeMessage(u, irc.ERR_ERRONEUSNICKNAME, []string{nickOrStar(u), msg.Params[0]}, "Erroneous nickname")
					continue
				}

				u.setNick(msg.Params[0])
			case irc.USER:
				cleanUser := strings.Map(func(r rune) rune {
					if r == '\r' || r == '\n' || r == 0 || r == ' ' || r == '\t' {
						return -1
					}

					return r
				}, msg.Params[0])

				u.infoMu.Lock()
				u.User = cleanUser
				u.Real = msg.Trailing
				u.infoMu.Unlock()
			case irc.PASS:
				u.Pass = msg.Params
				// A sole trailing PASS (":a b c") arrives as one param, split it like LOGIN args.
				// With other params present the trailing part is a password and stays verbatim.
				if len(msg.Params) == 1 && msg.Trailing != "" && strings.ContainsAny(msg.Trailing, " \t") {
					args, err := parseCommandString(msg.Trailing)
					if err != nil {
						// Never fall through with the raw payload, it could be sent to Slack as a token.
						return fmt.Errorf("invalid PASS: %w", err)
					}

					u.Pass = args
				}
			case irc.JOIN:
				if len(msg.Params) > 0 {
					channels := strings.Split(msg.Params[0], ",")
					u.addRequestedChannels(channels)
				}

				_ = s.EncodeMessage(u, irc.ERR_NOTREGISTERED, []string{"*"}, "Please register first")
			// https://ircv3.net/specs/extensions/capability-negotiation.html
			case irc.CAP:
				sub := strings.ToUpper(msg.Params[0])
				if sub == irc.CAP_LS || sub == irc.CAP_REQ {
					capNegotiating = true
				}

				_ = CmdCap(s, u, msg)

				if sub != irc.CAP_END {
					continue
				}

				capNegotiating = false
			}

			if capNegotiating || u.getNick() == "" || u.getUser() == "" {
				// Wait for CAP END (if negotiating) and both NICK and USER before welcoming.
				continue
			}

			u.setNick(truncateNick(u.getNick(), s.config.MaxNickLen))

			ok = s.add(u)
			if !ok {
				_ = s.EncodeMessage(u, irc.ERR_NICKNAMEINUSE, []string{nickOrStar(u), u.getNick()}, "Nickname is already in use")
				continue
			}

			s.Lock()
			s.u = u
			s.Unlock()

			err := s.welcome(u)
			if err != nil {
				return err
			}

			// Wait briefly for the client's auto-JOIN burst sent immediately after MOTD
			drainTimer := time.NewTimer(500 * time.Millisecond)
			defer drainTimer.Stop()

		postWelcomeLoop:
			for {
				select {
				case postMsg, ok := <-u.DecodeCh:
					if !ok {
						return ErrHandshakeFailed
					}

					if postMsg == nil {
						return ErrHandshakeFailed
					}

					if postMsg.Command == irc.JOIN && (len(postMsg.Params) > 0 || postMsg.Trailing != "") {
						joinTarget := postMsg.Trailing
						if len(postMsg.Params) > 0 {
							joinTarget = postMsg.Params[0]
						}

						channels := strings.Split(joinTarget, ",")
						u.addRequestedChannels(channels)

						if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
							logger.Debugf("Handshake captured autojoin channels: %v", u.redactJoinTargetsForLog(channels))
						}

						// Reset timer to quickly catch any subsequent split JOIN lines
						if !drainTimer.Stop() {
							select {
							case <-drainTimer.C:
							default:
							}
						}

						drainTimer.Reset(100 * time.Millisecond)

						continue
					}

					// Route any non-JOIN message received during the wait window
					_ = s.commands.Run(s, u, postMsg)

					if u.quitting.Load() || (u.ctx != nil && u.ctx.Err() != nil) {
						return ErrHandshakeFailed
					}

				case <-drainTimer.C:
					break postWelcomeLoop
				case <-handshakeTimer.C:
					return ErrHandshakeFailed
				}
			}

			if u.quitting.Load() || (u.ctx != nil && u.ctx.Err() != nil) {
				return ErrHandshakeFailed
			}

			if u.Pass != nil {
				service := u.serviceForPass(u.Pass)
				passArgs := u.Pass

				if service == "" {
					switch {
					case len(u.Pass) == 1 && !u.cfg.Slack().Bridge.Disable && isSlackToken(u.Pass[0]):
						service = serviceSlack
					case !u.cfg.MSTeams().Bridge.Disable && len(u.Pass) >= 1 && strings.EqualFold(u.Pass[0], serviceMsTeams):
						service = serviceMsTeams
						passArgs = u.Pass[1:]
					case !u.cfg.MSTeams().Bridge.Disable && len(u.Pass) == 1 && strings.HasPrefix(u.Pass[0], "skypetoken="):
						service = serviceMsTeams
						passArgs = []string{loginArgToken, u.Pass[0]}
					case !u.cfg.GoogleChat().Bridge.Disable && len(u.Pass) >= 1 && strings.EqualFold(u.Pass[0], serviceGoogleChat):
						service = serviceGoogleChat
						passArgs = u.Pass[1:]
					case !u.cfg.Signal().Bridge.Disable && len(u.Pass) >= 1 && strings.EqualFold(u.Pass[0], serviceSignal):
						service = serviceSignal
						passArgs = u.Pass[1:]
					case !u.cfg.WhatsApp().Bridge.Disable && len(u.Pass) >= 1 && strings.EqualFold(u.Pass[0], serviceWhatsApp):
						service = serviceWhatsApp
						passArgs = u.Pass[1:]
					case !u.cfg.Mastodon().Bridge.Disable && len(u.Pass) >= 1 && strings.EqualFold(u.Pass[0], serviceMastodon):
						service = serviceMastodon
						passArgs = u.Pass[1:]
					default:
						service = serviceMattermost
					}
				}

				login(u, nil, passArgs, service)
			}

			return nil
		case <-handshakeTimer.C:
			return ErrHandshakeFailed
		}
	}

	return ErrHandshakeFailed
}

func (s *server) Logout(user *User) {
	for _, ch := range user.Channels() {
		ch.Part(user, "")
	}

	s.sweep(nil)
}

// sweep cleans up empty channels, orphaned ghosts, and the global server registry.
//
//nolint:funlen,gocognit,gocyclo
func (s *server) sweep(u *User) {
	// Global Channel Sweep
	s.RLock()

	uniqueChannels := make(map[Channel]struct{})
	for _, ch := range s.channels {
		uniqueChannels[ch] = struct{}{}
	}

	s.RUnlock()

	var emptied []Channel

	for ch := range uniqueChannels {
		if evictAndMarkUnlinkedIfOnlyGhosts(ch) {
			emptied = append(emptied, ch)
		}
	}

	s.unlinkChannels(emptied)

	// Global Server Registry & Pointer Sweep
	if u != nil {
		s.Lock()
		for id, userPtr := range s.users {
			if userPtr == u {
				s.unindexUserNickLocked(userPtr, userPtr.getNick())
				delete(s.users, id)
			}
		}

		if s.u == u {
			s.u = nil
			for _, other := range s.users {
				if !other.Ghost && other.currentBridge() != nil {
					s.u = other
					break
				}
			}
		}
		s.Unlock()
	}

	// Ghost Sweeper
	s.RLock()

	activeGhosts := make(map[*User]struct{})
	seen := make(map[Channel]struct{}, len(s.channels)/2+1)
	markActive := func(usr *User) {
		// Deterministic check: No TCP connection + not the service bot = Ghost
		if usr.Conn == nil && usr.getHost() != serviceName {
			activeGhosts[usr] = struct{}{}
		}
	}

	// every channel is in the map under its id and its name, look at it once
	for _, ch := range s.channels {
		if _, dupe := seen[ch]; dupe {
			continue
		}

		seen[ch] = struct{}{}

		if c, ok := ch.(*channel); ok {
			c.eachUser(markActive)
			continue
		}

		for _, usr := range ch.Users() {
			markActive(usr)
		}
	}

	type orphanedGhost struct {
		id  string
		ptr *User
	}

	var orphaned []orphanedGhost

	for id, ghost := range s.users {
		if ghost.Conn == nil && ghost.getHost() != serviceName {
			if _, isActive := activeGhosts[ghost]; !isActive {
				orphaned = append(orphaned, orphanedGhost{id: id, ptr: ghost})
			}
		}
	}

	s.RUnlock()

	if len(orphaned) > 0 {
		s.Lock()
		for _, entry := range orphaned {
			ghost, ok := s.users[entry.id]
			if !ok || ghost != entry.ptr || ghost.Conn != nil || ghost.getHost() == serviceName {
				continue
			}

			if ghost.NumChannels() > 0 {
				continue
			}

			s.unindexUserNickLocked(ghost, ghost.getNick())

			// EXPLICITLY release the context to prevent the Go runtime
			// from leaking the struct in the heap!
			if ghost.userSession != nil && ghost.cancel != nil {
				ghost.cancel()
			}

			delete(s.users, entry.id)
		}
		s.Unlock()
	}
}

// unlinkChannels unlinks the channels from the server's storage, like UnlinkChannel does
// for a single one, but with a single pass over the storage instead of one for each channel.
func (s *server) unlinkChannels(chs []Channel) {
	if len(chs) == 0 {
		return
	}

	unlink := make(map[Channel]struct{}, len(chs))
	for _, ch := range chs {
		unlink[ch] = struct{}{}
	}

	s.Lock()
	for k, v := range s.channels {
		if _, ok := unlink[v]; ok {
			delete(s.channels, k)
		}
	}
	s.Unlock()
}

func (s *server) ChannelCount() int {
	s.RLock()
	defer s.RUnlock()

	return len(s.channels)
}

func (s *server) uniqueChannelCount() int {
	s.RLock()
	defer s.RUnlock()

	seen := make(map[Channel]struct{}, len(s.channels))
	for _, ch := range s.channels {
		seen[ch] = struct{}{}
	}

	return len(seen)
}

func (s *server) UserCount() int {
	s.RLock()
	defer s.RUnlock()

	return len(s.users)
}

func (s *server) Version() string {
	return s.config.Version
}

func (s *server) Features() string {
	return s.config.Features
}
