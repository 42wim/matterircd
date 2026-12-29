package irckit

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/utils"
	"github.com/sorcix/irc"
)

var errChannelUnlinked = errors.New("channel unlinked")

// Channel is a representation of a room in our server
type Channel interface { //nolint:interfacebloat
	Prefixer

	// ID is a normalized unique identifier for the channel
	ID() string

	// Created returns the time when the Channel was created.
	Created() time.Time

	// Names returns a sorted slice of Nicks in the channel
	Names() []string

	// Users returns a slice of Users in the channel.
	Users() []*User

	// HasUser returns whether a User is in the channel.
	HasUser(*User) bool //nolint:inamedparam

	// Invite prompts the User to join the Channel on behalf of Prefixer.
	Invite(from Prefixer, u *User) error

	// SendNamesResponse sends a User messages indicating the current members of the Channel.
	SendNamesResponse(u *User) error

	// Join introduces the User to the channel (handler for JOIN).
	Join(u *User) error

	// BatchJoin
	BatchJoin(users []*User) error

	// Part removes the User from the channel (handler for PART).
	Part(u *User, text string)

	// Message transmits a message from a User to the channel (handler for PRIVMSG).
	Message(u *User, text string)

	// Service returns the service that set the channel
	Service() string

	// Topic sets the topic of the channel (handler for TOPIC).
	Topic(from Prefixer, text string)

	// GetTopic gets the topic of the channel
	GetTopic() string

	// Unlink will disassociate the Channel from its Server.
	Unlink()

	// Len returns the number of Users in the channel.
	Len() int

	// String returns the name of the channel
	String() string

	// Spoof message
	SpoofMessage(from string, text string, maxlen ...int)

	// Spoof notice
	SpoofNotice(from string, text string, maxlen ...int)

	// SpoofWithPrefix is like SpoofMessage/SpoofNotice (cmd) with an already resolved prefix.
	SpoofWithPrefix(prefix *irc.Prefix, text string, cmd string, maxlen ...int)

	// SpoofWithPrefixTime is like SpoofWithPrefix with an optional IRCv3 server-time tag.
	SpoofWithPrefixTime(prefix *irc.Prefix, text string, cmd string, timeTag string, maxlen ...int)

	IsPrivate() bool
}

type channel struct {
	created    time.Time
	name       string
	nameParams [1]string
	server     Server
	id         string
	normID     string
	service    string
	private    bool

	mu            sync.RWMutex
	joinMu        sync.Mutex
	unlinked      atomic.Bool
	topic         string
	usersIdx      map[string]*User
	realUsersList []*User
}

// NewChannel returns a Channel implementation for a given Server.
func NewChannel(server Server, channelID string, name string, service string, modes map[string]bool) Channel {
	return &channel{
		created:    time.Now(),
		server:     server,
		id:         channelID,
		normID:     normalizeChannelID(channelID, service),
		name:       name,
		nameParams: [1]string{name},
		service:    service,
		private:    modes["p"],
		usersIdx:   make(map[string]*User),
	}
}

func normalizeChannelID(channelID, service string) string {
	if service == serviceMatrix || service == serviceSlack || service == serviceMsTeams || service == serviceGoogleChat || service == serviceRocketChat || service == serviceSignal || service == serviceWhatsApp {
		return channelID
	}

	return ID(channelID)
}

func (ch *channel) GetTopic() string {
	ch.mu.RLock()
	defer ch.mu.RUnlock()

	return ch.topic
}

func (ch *channel) Prefix() *irc.Prefix {
	return ch.server.Prefix()
}

func (ch *channel) Service() string {
	return ch.service
}

func (ch *channel) String() string {
	return ch.name
}

// Created returns the time when the Channel was created.
func (ch *channel) Created() time.Time {
	return ch.created
}

// ID returns a normalized unique identifier for the channel.
func (ch *channel) ID() string {
	return ch.normID
}

func (ch *channel) Message(from *User, text string) {
	text = utils.WrapMessage(text, ch.server.MaxLineLength())

	msg := irc.Message{
		Prefix:        from.Prefix(),
		Command:       irc.PRIVMSG,
		Params:        []string{ch.name},
		EmptyTrailing: true,
	}

	users := ch.realUsers()

	for _, to := range users {
		_ = to.encodeLines(msg, text, false)
	}
}

// Quit will remove the user from the channel and emit a PART message.
func (ch *channel) Part(u *User, text string) {
	ch.joinMu.Lock()
	defer ch.joinMu.Unlock()

	msg := &irc.Message{
		Prefix:   u.Prefix(),
		Command:  irc.PART,
		Params:   []string{ch.name},
		Trailing: text,
	}

	ch.mu.Lock()

	if _, ok := ch.usersIdx[u.ID()]; !ok {
		ch.mu.Unlock()

		_ = u.Encode(&irc.Message{
			Prefix:   ch.Prefix(),
			Command:  irc.ERR_NOTONCHANNEL,
			Params:   []string{nickOrStar(u), ch.name},
			Trailing: "User not on that channel",
		})

		return
	}

	delete(ch.usersIdx, u.ID())

	if !u.Ghost {
		ch.removeRealUserLocked(u)
	}

	// Only real users see the part. Copy from the real-user list instead of
	// scanning all ghosts (a channel can have thousands).
	var userBuf [4]*User

	users := append(userBuf[:0], ch.realUsersList...)
	ch.mu.Unlock()

	u.Lock()
	delete(u.channels, ch)
	u.Unlock()

	u.Encode(msg) //nolint:errcheck

	for _, to := range users {
		to.Encode(msg) //nolint:errcheck
	}
}

func (ch *channel) partQuitting(u *User, text string) {
	ch.joinMu.Lock()
	defer ch.joinMu.Unlock()

	ch.mu.Lock()

	if _, ok := ch.usersIdx[u.ID()]; !ok {
		ch.mu.Unlock()

		return
	}

	delete(ch.usersIdx, u.ID())

	if !u.Ghost {
		ch.removeRealUserLocked(u)
	}

	var userBuf [4]*User

	users := append(userBuf[:0], ch.realUsersList...)
	ch.mu.Unlock()

	u.Lock()
	delete(u.channels, ch)
	u.Unlock()

	if len(users) == 0 {
		return
	}

	msg := &irc.Message{
		Prefix:   u.Prefix(),
		Command:  irc.PART,
		Params:   []string{ch.name},
		Trailing: text,
	}

	for _, to := range users {
		to.Encode(msg) //nolint:errcheck
	}
}

// evictIfOnlyGhosts removes everybody from the channel if there is no real user in it,
// and reports whether it did. Ghosts don't see anything, so nobody is told about it. This
// is what parting the ghosts one by one does, without copying all the other ghosts of
// the channel for every single one of them.
func (ch *channel) evictIfOnlyGhosts() bool {
	return ch.evictIfOnlyGhostsMode(false)
}

func (ch *channel) evictAndMarkUnlinkedIfOnlyGhosts() bool {
	return ch.evictIfOnlyGhostsMode(true)
}

func (ch *channel) evictIfOnlyGhostsMode(markUnlinked bool) bool {
	ch.joinMu.Lock()
	defer ch.joinMu.Unlock()

	ch.mu.Lock()

	if len(ch.realUsersList) > 0 {
		ch.mu.Unlock()
		return false
	}

	if markUnlinked {
		ch.unlinked.Store(true)
	}

	if len(ch.usersIdx) == 0 {
		ch.mu.Unlock()
		return true
	}

	evicted := ch.usersIdx
	ch.usersIdx = make(map[string]*User)
	ch.realUsersList = nil
	ch.mu.Unlock()

	for _, u := range evicted {
		u.Lock()
		delete(u.channels, ch)
		u.Unlock()
	}

	return true
}

// evictIfOnlyGhosts removes everybody from the channel if there is no real user in it,
// and reports whether it did.
func evictIfOnlyGhosts(ch Channel) bool {
	if c, ok := ch.(*channel); ok {
		return c.evictIfOnlyGhosts()
	}

	users := ch.Users()
	for _, u := range users {
		if !u.Ghost {
			return false
		}
	}

	for _, u := range users {
		ch.Part(u, "")
	}

	return true
}

// evictAndMarkUnlinkedIfOnlyGhosts atomically evicts ghosts and marks the channel
// unlinked if no real user remains, preventing concurrent joins from adding members
// to a channel that is about to be unlinked from the server.
func evictAndMarkUnlinkedIfOnlyGhosts(ch Channel) bool {
	if c, ok := ch.(*channel); ok {
		return c.evictAndMarkUnlinkedIfOnlyGhosts()
	}

	return evictIfOnlyGhosts(ch)
}

// retireIfOnlyGhosts atomically evicts ghosts, marks the channel unlinked, and
// unlinks it from the server if no real user remains.
func retireIfOnlyGhosts(ch Channel) bool {
	if c, ok := ch.(*channel); ok {
		if !c.evictAndMarkUnlinkedIfOnlyGhosts() {
			return false
		}

		c.server.UnlinkChannel(c)

		return true
	}

	if !evictIfOnlyGhosts(ch) {
		return false
	}

	ch.Unlink()

	return true
}

func isChannelUnlinked(ch Channel) bool {
	if c, ok := ch.(*channel); ok {
		return c.unlinked.Load()
	}

	return false
}

// retire atomically parts partUser (if present), marks the channel unlinked,
// evicts all remaining members, and unlinks the channel from the server so no
// concurrent Join/BatchJoin can repopulate a deleted or renamed channel.
func (ch *channel) retire(partUser *User, partReason string) {
	ch.joinMu.Lock()

	ch.mu.Lock()

	hadPartUser := false
	if partUser != nil {
		_, hadPartUser = ch.usersIdx[partUser.ID()]
	}

	var userBuf [4]*User

	realUsers := append(userBuf[:0], ch.realUsersList...)
	evicted := ch.usersIdx
	ch.usersIdx = make(map[string]*User)
	ch.realUsersList = nil
	ch.mu.Unlock()

	for _, usr := range evicted {
		usr.Lock()
		delete(usr.channels, ch)
		usr.Unlock()
	}

	if partUser != nil && !hadPartUser {
		partUser.Lock()
		delete(partUser.channels, ch)
		partUser.Unlock()
	}

	if hadPartUser {
		msg := &irc.Message{
			Prefix:   partUser.Prefix(),
			Command:  irc.PART,
			Params:   []string{ch.name},
			Trailing: partReason,
		}

		for _, to := range realUsers {
			_ = to.Encode(msg)
		}
	}

	// Publish unlinked only after PART is queued so a replacement channel
	// cannot queue JOIN ahead of the old channel's PART.
	ch.unlinked.Store(true)
	ch.joinMu.Unlock()

	ch.server.UnlinkChannel(ch)
}

func retireChannel(ch Channel, partUser *User, partReason string) {
	if c, ok := ch.(*channel); ok {
		c.retire(partUser, partReason)
		return
	}

	if partUser != nil && ch.HasUser(partUser) {
		ch.Part(partUser, partReason)
	}

	evictIfOnlyGhosts(ch)
	ch.Unlink()
}

// Unlink will disassociate the Channel from the Server.
func (ch *channel) Unlink() {
	ch.joinMu.Lock()
	ch.mu.Lock()
	ch.unlinked.Store(true)
	ch.mu.Unlock()
	ch.joinMu.Unlock()

	ch.server.UnlinkChannel(ch)
}

// Close will evict all users in the channel.
func (ch *channel) Close() error {
	ch.joinMu.Lock()
	defer ch.joinMu.Unlock()

	ch.mu.Lock()

	users := make([]*User, 0, len(ch.usersIdx))
	for _, u := range ch.usersIdx {
		users = append(users, u)
	}

	ch.usersIdx = make(map[string]*User)
	ch.realUsersList = nil
	ch.mu.Unlock()

	for _, to := range users {
		to.Lock()
		delete(to.channels, ch)
		to.Unlock()

		_ = to.Encode(&irc.Message{
			Prefix:  to.Prefix(),
			Command: irc.PART,
			Params:  []string{ch.name},
		})
	}

	return nil
}

// Invite prompts the User to join the Channel on behalf of Prefixer.
func (ch *channel) Invite(from Prefixer, u *User) error {
	return u.Encode(&irc.Message{
		Prefix:  from.Prefix(),
		Command: irc.INVITE,
		Params:  []string{u.getNick(), ch.name},
	})
	// TODO: Save state that the user is invited?
}

// Topic sets the topic of the channel (handler for TOPIC).
func (ch *channel) Topic(from Prefixer, text string) {
	_ = ch.setTopic(from, text)
}

func (ch *channel) setTopic(from Prefixer, text string) error {
	// no newlines in topic; normalize before the echo check so multi-line
	// remote topics do not re-broadcast duplicate TOPIC messages on sync.
	text = strings.ReplaceAll(text, "\n", " ")
	text = strings.ReplaceAll(text, "\r", " ")

	ch.joinMu.Lock()
	defer ch.joinMu.Unlock()

	ch.mu.Lock()

	// this probably an echo
	if ch.topic == text {
		ch.mu.Unlock()
		return nil
	}

	ch.topic = text

	msg := &irc.Message{
		Prefix:   from.Prefix(),
		Command:  irc.TOPIC,
		Params:   []string{ch.name},
		Trailing: ch.topic,
	}

	var userBuf [4]*User

	users := append(userBuf[:0], ch.realUsersList...)

	ch.mu.Unlock()

	var firstErr error

	// only send topic messages to real users
	for _, to := range users {
		err := to.Encode(msg)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

func setChannelTopic(ch Channel, from Prefixer, text string) error {
	if c, ok := ch.(*channel); ok {
		return c.setTopic(from, text)
	}

	ch.Topic(from, text)

	return nil
}

// SendNamesResponse sends a User messages indicating the current members of the Channel.
func (ch *channel) SendNamesResponse(u *User) error {
	return ch.sendNamesWithLeading(u, nil)
}

//nolint:funlen
func (ch *channel) sendNamesWithLeading(u *User, leading *irc.Message) error {
	if u == nil || u.Ghost {
		return nil
	}

	names := ch.Names()
	nick := u.getNick()

	prefix := ch.Prefix()
	if len(names) == 0 {
		end := &irc.Message{
			Prefix:   prefix,
			Params:   []string{nick, ch.name},
			Command:  irc.RPL_ENDOFNAMES,
			Trailing: "End of /NAMES list.",
		}

		if leading != nil {
			return u.Encode(leading, end)
		}

		return u.Encode(end)
	}

	estimatedMsgs := (len(names) / 20) + 2
	if leading != nil {
		estimatedMsgs++
	}

	messages := make([]irc.Message, 0, estimatedMsgs)
	if leading != nil {
		messages = append(messages, *leading)
	}

	chanType := "="
	if ch.IsPrivate() {
		chanType = "*"
	}

	sharedNamReplyParams := []string{nick, chanType, ch.name}
	maxLineLen := ch.server.MaxLineLength()
	maxTrailingLen := max(min(maxLineLen, wireTextBudget(prefix, irc.RPL_NAMREPLY, nick+" "+chanType+" "+ch.name, maxLineLen)), 1)

	var line strings.Builder
	line.Grow(min(maxTrailingLen, 512))

	for _, name := range names {
		if line.Len() > 0 && line.Len()+1+len(name) > maxTrailingLen {
			messages = append(messages, irc.Message{
				Prefix:   prefix,
				Command:  irc.RPL_NAMREPLY,
				Params:   sharedNamReplyParams,
				Trailing: line.String(),
			})
			line.Reset()
		}

		if line.Len() > 0 {
			line.WriteByte(' ')
		}

		line.WriteString(name)
	}

	if line.Len() > 0 {
		messages = append(messages, irc.Message{
			Prefix:   prefix,
			Command:  irc.RPL_NAMREPLY,
			Params:   sharedNamReplyParams,
			Trailing: line.String(),
		})
	}

	messages = append(messages, irc.Message{
		Prefix:   prefix,
		Params:   []string{nick, ch.name},
		Command:  irc.RPL_ENDOFNAMES,
		Trailing: "End of /NAMES list.",
	})

	r := make([]*irc.Message, len(messages))
	for j := range messages {
		r[j] = &messages[j]
	}

	return u.Encode(r...)
}

func (ch *channel) BatchJoin(inputusers []*User) error {
	if len(inputusers) == 0 {
		return nil
	}

	ch.joinMu.Lock()
	defer ch.joinMu.Unlock()

	ch.mu.Lock()
	if ch.unlinked.Load() {
		ch.mu.Unlock()
		return errChannelUnlinked
	}

	if ch.usersIdx == nil {
		ch.usersIdx = make(map[string]*User, len(inputusers))
	}

	// We only need to post-process the "Me" user to update their internal map.
	// A tiny stack buffer is more than enough since there is typically only 1 "Me" user.
	var inlineBuf [2]*User

	meUsers := inlineBuf[:0]

	for _, u := range inputusers {
		uid := u.ID()
		if _, exists := ch.usersIdx[uid]; !exists {
			ch.usersIdx[uid] = u
			if !u.Ghost {
				ch.realUsersList = append(ch.realUsersList, u)
			}

			// Only gather the "Me" user(s) for the secondary loop.
			// This prevents allocating a massive slice for ghost users.
			if u.UserInfo != nil && u.Me {
				meUsers = append(meUsers, u)
			}
		}
	}
	ch.mu.Unlock()

	// Process only the "Me" user(s)
	for _, u := range meUsers {
		u.Lock()
		if u.channels == nil {
			u.channels = make(map[Channel]struct{}, 2)
		}

		u.channels[ch] = struct{}{}
		u.Unlock()
	}

	return nil
}

// Join introduces a User to the channel (sends relevant messages, stores).
func (ch *channel) Join(u *User) error {
	// TODO: Check if user is already here?
	if u.ID() == "" {
		return nil
	}

	ch.joinMu.Lock()
	defer ch.joinMu.Unlock()

	ch.mu.Lock()
	if ch.unlinked.Load() {
		ch.mu.Unlock()
		return errChannelUnlinked
	}

	if ch.usersIdx == nil {
		ch.usersIdx = make(map[string]*User)
	}

	if _, exists := ch.usersIdx[u.ID()]; exists {
		ch.mu.Unlock()
		return nil
	}

	ch.usersIdx[u.ID()] = u

	var userBuf [4]*User

	existingReal := append(userBuf[:0], ch.realUsersList...)

	ch.mu.Unlock()
	u.Lock()

	if u.channels == nil {
		u.channels = make(map[Channel]struct{})
	}

	u.channels[ch] = struct{}{}

	u.Unlock()

	// speed up &users join
	if ch.name == "&users" && u.Ghost { //nolint:goconst
		return nil
	}

	msg := &irc.Message{
		Prefix:  u.Prefix(),
		Command: irc.JOIN,
		Params:  []string{ch.name},
	}

	// only send join messages to real users
	for _, to := range existingReal {
		to.Encode(msg) //nolint:errcheck
	}

	if u.Ghost {
		return nil
	}

	// Encode JOIN together with NAMES under a single u.writeMu acquisition so no
	// concurrent writer (including a delayed broadcast captured before a prior Part)
	// can interleave between JOIN and RPL_ENDOFNAMES.
	_ = ch.sendNamesWithLeading(u, msg)
	ch.publishRealUser(u)

	return nil
}

func (ch *channel) publishRealUser(u *User) {
	ch.mu.Lock()
	if !ch.unlinked.Load() && ch.usersIdx[u.ID()] == u {
		ch.realUsersList = append(ch.realUsersList, u)
	}
	ch.mu.Unlock()
}

func (ch *channel) HasUser(u *User) bool {
	ch.mu.RLock()
	defer ch.mu.RUnlock()

	_, ok := ch.usersIdx[u.ID()]

	return ok
}

// Users returns an unsorted slice of users who are in the channel.
func (ch *channel) Users() []*User {
	ch.mu.RLock()
	defer ch.mu.RUnlock()

	users := make([]*User, 0, len(ch.usersIdx))
	for _, u := range ch.usersIdx {
		users = append(users, u)
	}

	return users
}

func (ch *channel) removeRealUserLocked(u *User) {
	for i, existing := range ch.realUsersList {
		if existing != u {
			continue
		}

		last := len(ch.realUsersList) - 1
		ch.realUsersList[i] = ch.realUsersList[last]
		ch.realUsersList[last] = nil
		ch.realUsersList = ch.realUsersList[:last]

		return
	}
}

// appendRealUsers appends all non-ghost users currently in the channel to dst
// in O(real users) time, allowing callers to supply a stack buffer for zero allocations.
func (ch *channel) appendRealUsers(dst []*User) []*User {
	ch.mu.RLock()
	dst = append(dst, ch.realUsersList...)
	ch.mu.RUnlock()

	return dst
}

// realUsers returns the users who are in the channel and have a connection.
func (ch *channel) realUsers() []*User {
	return ch.appendRealUsers(nil)
}

// eachUser calls fn for every user in the channel, without copying them like Users()
// does. fn runs with the channel locked, so it must not call back into the channel.
func (ch *channel) eachUser(fn func(*User)) {
	ch.mu.RLock()
	defer ch.mu.RUnlock()

	for _, u := range ch.usersIdx {
		fn(u)
	}
}

// Names returns a sorted slice of Nick strings of users who are in the channel.
func (ch *channel) Names() []string {
	users := ch.Users()
	names := make([]string, 0, len(users))

	var rolePrefixer bridge.ChannelRolePrefixer

	if bp, ok := ch.server.(interface{ userBridge() bridge.Bridger }); ok {
		if br := bp.userBridge(); br != nil {
			rolePrefixer, _ = br.(bridge.ChannelRolePrefixer)
		}
	}

	chID := ch.ID()

	for _, u := range users {
		prefix := ""
		if rolePrefixer != nil {
			prefix = rolePrefixer.ChannelUserPrefix(chID, u.getUser())
		} else if strings.Contains(u.getRoles(), "system_admin") {
			prefix = "@"
		}

		names = append(names, prefix+u.getNick())
	}

	// TODO: Append in sorted order?
	sort.Strings(names)

	return names
}

// Len returns the number of users in the channel.
func (ch *channel) Len() int {
	ch.mu.RLock()
	defer ch.mu.RUnlock()

	return len(ch.usersIdx)
}

func (ch *channel) Spoof(from string, text string, cmd string, maxlen ...int) {
	_ = ch.spoof(from, text, cmd, maxlen...)
}

func (ch *channel) spoof(from string, text string, cmd string, maxlen ...int) error {
	// Match the user/host shown in WHOIS when the sender is a known user.
	prefix := &irc.Prefix{Name: from, User: from, Host: ch.server.Name()}
	if sender, ok := ch.server.HasUser(from); ok {
		prefix = sender.Prefix()
	}

	return ch.spoofWithPrefix(prefix, text, cmd, maxlen...)
}

// wireTextBudget returns how many bytes of text fit in a ":prefix CMD target :text\r\n"
// line within the IRC wire limit.
func wireTextBudget(prefix *irc.Prefix, cmd, target string, maxLineLen int) int {
	// Default 460 targets IRC's 512-byte wire limit (505 after framing); larger values
	// scale up to vendored sorcix/irc's 16384-byte ceiling (16377 after framing).
	wireMax := 505
	if maxLineLen > defaultMaxLineLength {
		wireMax = min(maxLineLen+45, 16377)
	}

	return wireMax - prefix.Len() - len(cmd) - len(target)
}

func (ch *channel) SpoofWithPrefix(prefix *irc.Prefix, text string, cmd string, maxlen ...int) {
	_ = ch.spoofWithPrefix(prefix, text, cmd, maxlen...)
}

func (ch *channel) spoofWithPrefix(prefix *irc.Prefix, text string, cmd string, maxlen ...int) error {
	return ch.spoofWithPrefixTime(prefix, text, cmd, "", maxlen...)
}

func (ch *channel) SpoofWithPrefixTime(prefix *irc.Prefix, text string, cmd string, timeTag string, maxlen ...int) {
	_ = ch.spoofWithPrefixTime(prefix, text, cmd, timeTag, maxlen...)
}

func (ch *channel) spoofWithPrefixTime(prefix *irc.Prefix, text string, cmd string, timeTag string, maxlen ...int) error {
	return ch.spoofWithPrefixTimeSkipLog(prefix, text, cmd, timeTag, nil, maxlen...)
}

//nolint:funlen
func (ch *channel) spoofWithPrefixTimeSkipLog(prefix *irc.Prefix, text string, cmd string, timeTag string, skipLog *bool, maxlen ...int) error {
	maxLineLen := ch.server.MaxLineLength()

	limit := maxLineLen
	if len(maxlen) > 0 {
		limit = maxlen[0]
	}

	hardSplit := ch.server.HardLineSplit()

	if hardSplit {
		// At least one byte per line, as WrapMessage doesn't wrap at zero or below.
		limit = max(min(limit, wireTextBudget(prefix, cmd, ch.name, maxLineLen)), 1)
	}

	// A CTCP ACTION must keep its envelope on every fragment regardless of HardLineSplit.
	isAction := strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01")
	if isAction {
		text = text[8 : len(text)-1]
		limit = max(limit-len("\x01ACTION \x01"), 1)
	}

	var userBuf [4]*User

	users := ch.appendRealUsers(userBuf[:0])
	if len(users) == 0 {
		return nil
	}

	text = utils.WrapMessage(text, limit, hardSplit)

	msg := irc.Message{Prefix: prefix, Command: cmd, Params: ch.nameParams[:], EmptyTrailing: true}

	var (
		timeMsg    irc.Message
		hasTimeMsg bool
	)

	if timeTag != "" {
		for _, to := range users {
			if to.HasCapability("server-time") {
				hasTimeMsg = true

				break
			}
		}

		if hasTimeMsg {
			timeMsg = irc.Message{
				Command:       buildServerTimeCommand(timeTag, prefix, cmd),
				Params:        ch.nameParams[:],
				EmptyTrailing: true,
			}
		}
	}

	for _, to := range users {
		base := msg
		if hasTimeMsg && to.HasCapability("server-time") {
			base = timeMsg
		}

		err := encodeLinesOptionalSkip(to, base, text, isAction, skipLog)
		if err != nil {
			return err
		}
	}

	return nil
}

func encodeLinesOptionalSkip(to *User, base irc.Message, text string, isAction bool, skipLog *bool) error {
	if skipLog != nil {
		return to.encodeLinesWithSkip(base, text, isAction, *skipLog)
	}

	return to.encodeLines(base, text, isAction)
}

func writeSanitizedPrefixToken(b *strings.Builder, s string) {
	start := 0

	for i := range len(s) {
		if !isDisallowedIRCByte(s[i], true) {
			continue
		}

		if i > start {
			b.WriteString(s[start:i])
		}

		b.WriteByte('_')

		start = i + 1
	}

	if start < len(s) {
		b.WriteString(s[start:])
	}
}

func buildServerTimeCommand(timeTag string, prefix *irc.Prefix, cmd string) string {
	if prefix == nil {
		return timeTag + " " + cmd
	}

	var b strings.Builder

	b.Grow(len(timeTag) + 2 + prefix.Len() + 1 + len(cmd))
	b.WriteString(timeTag)
	b.WriteString(" :")
	writeSanitizedPrefixToken(&b, prefix.Name)

	if len(prefix.User) > 0 {
		b.WriteByte('!')
		writeSanitizedPrefixToken(&b, prefix.User)
	}

	if len(prefix.Host) > 0 {
		b.WriteByte('@')
		writeSanitizedPrefixToken(&b, prefix.Host)
	}

	b.WriteByte(' ')
	b.WriteString(cmd)

	return b.String()
}

func (ch *channel) SpoofMessage(from string, text string, maxlen ...int) {
	_ = ch.spoofMessage(from, text, maxlen...)
}

func (ch *channel) spoofMessage(from string, text string, maxlen ...int) error {
	if len(maxlen) == 0 {
		return ch.spoof(from, text, irc.PRIVMSG, ch.server.MaxLineLength())
	}

	return ch.spoof(from, text, irc.PRIVMSG, maxlen[0])
}

func spoofChannelMessage(ch Channel, from string, text string, maxlen ...int) error {
	if c, ok := ch.(*channel); ok {
		return c.spoofMessage(from, text, maxlen...)
	}

	ch.SpoofMessage(from, text, maxlen...)

	return nil
}

func (ch *channel) resolveServerTimeBatch(users []*User, userSTBuf *[4]bool, prefix *irc.Prefix, cmd, timeTag string) ([]bool, irc.Message, bool) {
	if timeTag == "" {
		return nil, irc.Message{}, false
	}

	var userST []bool
	if len(users) <= len(userSTBuf) {
		userST = userSTBuf[:len(users)]
	} else {
		userST = make([]bool, len(users))
	}

	hasTimeMsg := false

	for i, to := range users {
		if to.HasCapability("server-time") {
			userST[i] = true
			hasTimeMsg = true
		}
	}

	if !hasTimeMsg {
		return nil, irc.Message{}, false
	}

	return userST, irc.Message{
		Command:       buildServerTimeCommand(timeTag, prefix, cmd),
		Params:        ch.nameParams[:],
		EmptyTrailing: true,
	}, true
}

func (ch *channel) spoofLinesWithPrefixTime(prefix *irc.Prefix, lines []string, cmd string, timeTag string, skipLog *bool) error {
	if len(lines) == 0 {
		return nil
	}

	var userBuf [4]*User

	users := ch.appendRealUsers(userBuf[:0])
	if len(users) == 0 {
		return nil
	}

	maxLineLen := ch.server.MaxLineLength()
	hardSplit := ch.server.HardLineSplit()

	var wireBudget int
	if hardSplit {
		wireBudget = wireTextBudget(prefix, cmd, ch.name, maxLineLen)
	}

	msg := irc.Message{Prefix: prefix, Command: cmd, Params: ch.nameParams[:], EmptyTrailing: true}

	var userSTBuf [4]bool

	userST, timeMsg, hasTimeMsg := ch.resolveServerTimeBatch(users, &userSTBuf, prefix, cmd, timeTag)

	for _, text := range lines {
		isAction := strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01")
		if isAction {
			text = text[8 : len(text)-1]
		}

		limit := len(text)

		if hardSplit {
			budget := wireBudget
			if isAction {
				budget -= len("\x01ACTION \x01")
			}

			limit = max(min(limit, budget), 1)
		}

		text = utils.WrapMessage(text, limit, hardSplit)

		for i, to := range users {
			base := msg
			if hasTimeMsg && userST[i] {
				base = timeMsg
			}

			err := encodeLinesOptionalSkip(to, base, text, isAction, skipLog)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func spoofChannelLinesWithPrefixTime(ch Channel, prefix *irc.Prefix, lines []string, cmd string, timeTag string) error {
	return spoofChannelLinesWithPrefixTimeSkipLog(ch, prefix, lines, cmd, timeTag, nil)
}

func spoofChannelLinesWithPrefixTimeSkipLog(ch Channel, prefix *irc.Prefix, lines []string, cmd string, timeTag string, skipLog *bool) error {
	if c, ok := ch.(*channel); ok {
		return c.spoofLinesWithPrefixTime(prefix, lines, cmd, timeTag, skipLog)
	}

	for _, line := range lines {
		ch.SpoofWithPrefixTime(prefix, line, cmd, timeTag, len(line))
	}

	return nil
}

func spoofChannelWithPrefixTimeSkipLog(ch Channel, prefix *irc.Prefix, text string, cmd string, timeTag string, skipLog *bool, maxlen ...int) error {
	if c, ok := ch.(*channel); ok {
		return c.spoofWithPrefixTimeSkipLog(prefix, text, cmd, timeTag, skipLog, maxlen...)
	}

	ch.SpoofWithPrefixTime(prefix, text, cmd, timeTag, maxlen...)

	return nil
}

func (ch *channel) SpoofNotice(from string, text string, maxlen ...int) {
	if len(maxlen) == 0 {
		ch.Spoof(from, text, irc.NOTICE, ch.server.MaxLineLength())
	} else {
		ch.Spoof(from, text, irc.NOTICE, maxlen[0])
	}
}

func (ch *channel) IsPrivate() bool {
	ch.mu.RLock()
	defer ch.mu.RUnlock()

	return ch.private
}
