package irckit

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
)

// NewUser creates a *User, wrapping a connection with metadata we need for our server.
func NewUser(c Conn) *User {
	u := &User{
		Conn: c,
	}

	if c != nil {
		ctx, cancel := context.WithCancel(context.Background())
		u.UserInfo = &bridge.UserInfo{
			Host: "*",
		}
		u.UserBridge = &UserBridge{}
		u.userSession = &userSession{
			DecodeCh: make(chan *irc.Message),
			ctx:      ctx,
			cancel:   cancel,
		}
	}

	return u
}

// NewUserNet creates a *User from a net.Conn connection.
func NewUserNet(c net.Conn) *User {
	return NewUser(newConn(c))
}

const defaultCloseMsg = "Closed."

type User struct {
	Conn

	sync.RWMutex
	*bridge.UserInfo
	*UserBridge
	*userSession

	infoMu   sync.RWMutex
	channels map[Channel]struct{}

	awayNotifyMu    sync.Mutex
	awayNotifiedAt  int64
	awayNotifiedGen uint64
	awayLookupBusy  atomic.Bool
}

// userSession holds connection- and login-only state for connected IRC clients.
// Ghost users created via NewUser(nil) leave both *UserBridge and *userSession
// nil so each ghost only allocates the minimal User metadata struct.
type userSession struct {
	BufferedMsg *irc.Message
	DecodeCh    chan *irc.Message

	cfg *config.Config

	//nolint:containedctx // Tied to the lifecycle of the persistent client session
	ctx    context.Context
	cancel context.CancelFunc

	lastSync time.Time

	// IRCv3 capabilities client negotiated
	capsMu sync.RWMutex
	Caps   map[string]bool

	awaySendMu sync.Mutex
	// writeMu is a strict leaf lock serializing IRC wire writes (and outbound queue
	// batches) for this user so multi-line and multi-message batches cannot interleave.
	writeMu sync.Mutex
	// encodeMsg is a reusable scratch buffer for synchronous encodeLocked calls under writeMu
	// so passing a pointer to Conn.Encode does not heap-allocate an irc.Message per call.
	encodeMsg irc.Message

	// writeStateMu guards writeCh, writeStop, writeDone, and writeCtxDone without ever
	// being held across channel sends, so Close can stop writeLoop even when writeCh is full.
	writeStateMu         sync.Mutex
	writeCh              chan outboundWrite
	writeStop            chan struct{}
	writeDone            chan struct{}
	writeCtxDone         <-chan struct{}
	writeStopOnce        sync.Once
	writeStopped         atomic.Bool
	writeSessionGen      atomic.Uint64
	writeCallbackMu      sync.Mutex
	writeEnqueueLimit    time.Duration
	writeFullSince       atomic.Pointer[time.Time]
	lastWriteErr         atomic.Pointer[error]
	loginReady           atomic.Bool
	loginReadyCh         chan struct{} // guarded by eventLoopMutex; closed when loginReady flips true or session stops
	initialSyncDone      atomic.Bool
	channelsBackfilled   atomic.Bool
	usersLoadDone        atomic.Bool
	loginStart           atomic.Pointer[time.Time]
	userLoadStart        atomic.Pointer[time.Time]
	pendingInitialStatus atomic.Pointer[pendingStatusNotice]

	// Original IRC client USER/Host/Real saved before bridge login so logout restores them.
	clientIdentitySaved bool
	clientUser          string
	clientHost          string
	clientReal          string

	serviceWg         sync.WaitGroup
	serviceSemOnce    sync.Once
	serviceCmdSem     chan struct{}
	serviceControlSem chan struct{}
}

const (
	maxConcurrentServiceCommands = 8
	maxConcurrentControlCommands = 4
	serviceCmdLogin              = "login"
	serviceCmdLogout             = "logout"
)

func (u *User) serviceSemaphores() (chan struct{}, chan struct{}) {
	if u == nil || u.userSession == nil {
		return nil, nil
	}

	u.serviceSemOnce.Do(func() {
		if u.serviceCmdSem == nil {
			u.serviceCmdSem = make(chan struct{}, maxConcurrentServiceCommands)
		}

		if u.serviceControlSem == nil {
			u.serviceControlSem = make(chan struct{}, maxConcurrentControlCommands)
		}
	})

	return u.serviceCmdSem, u.serviceControlSem
}

func isControlServiceCommand(raw string) bool {
	cleaned := utils.StripIRCFormatting(raw)

	args, err := parseCommandString(cleaned)
	if err == nil && len(args) > 0 {
		cmd := strings.ToLower(args[0])

		return cmd == serviceCmdLogin || cmd == serviceCmdLogout
	}

	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return false
	}

	cmd := strings.ToLower(strings.Trim(fields[0], `"'`))

	return cmd == serviceCmdLogin || cmd == serviceCmdLogout
}

func (u *User) startServiceCommand(service string, toUser *User, rawTrailing string) {
	if u == nil || u.userSession == nil {
		go u.handleServiceBot(service, toUser, rawTrailing)
		return
	}

	cmdSem, controlSem := u.serviceSemaphores()

	sem := cmdSem
	if isControlServiceCommand(rawTrailing) {
		sem = controlSem
	}

	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			u.MsgUser(toUser, "too many service commands in flight, please wait")
			return
		}
	}

	u.serviceWg.Go(func() {
		if sem != nil {
			defer func() { <-sem }()
		}

		u.handleServiceBot(service, toUser, rawTrailing)
	})
}

func (u *User) waitServiceCommands() {
	if u == nil || u.userSession == nil {
		return
	}

	u.serviceWg.Wait()
}

func (u *User) getNick() string {
	if u == nil {
		return ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return ""
	}

	return u.Nick
}

func (u *User) getUser() string {
	if u == nil {
		return ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return ""
	}

	return u.User
}

func isDisallowedIRCPrefixFieldByte(b byte) bool {
	return b <= ' ' || b == 0x7f || b == '@' || b == '!'
}

func sanitizeIRCPrefixField(s string) string {
	for i := range len(s) {
		if !isDisallowedIRCPrefixFieldByte(s[i]) {
			continue
		}

		var b strings.Builder

		b.Grow(len(s))
		b.WriteString(s[:i])

		for j := i; j < len(s); j++ {
			if isDisallowedIRCPrefixFieldByte(s[j]) {
				b.WriteByte('_')
			} else {
				b.WriteByte(s[j])
			}
		}

		return b.String()
	}

	return s
}

func (u *User) getIdent() string {
	if u == nil {
		return ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return ""
	}

	return sanitizeIRCPrefixField(cmp.Or(u.Ident, u.User))
}

func (u *User) getHost() string {
	if u == nil {
		return ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return ""
	}

	return sanitizeIRCPrefixField(u.Host)
}

func (u *User) getReal() string {
	if u == nil {
		return ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return ""
	}

	return u.Real
}

func (u *User) getUsername() string {
	if u == nil {
		return ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return ""
	}

	return u.Username
}

func (u *User) getRoles() string {
	if u == nil {
		return ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return ""
	}

	return u.Roles
}

func (u *User) getMentionKeys() []string {
	if u == nil {
		return nil
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return nil
	}

	return u.MentionKeys
}

func (u *User) setNick(nick string) {
	if u == nil {
		return
	}

	u.infoMu.Lock()
	defer u.infoMu.Unlock()

	if u.UserInfo != nil {
		u.Nick = nick
	}
}

func (u *User) setIdentity(info *bridge.UserInfo) string {
	if u == nil || info == nil {
		return ""
	}

	u.infoMu.Lock()
	defer u.infoMu.Unlock()

	if u.UserInfo == nil {
		return ""
	}

	if u.userSession != nil && !u.clientIdentitySaved {
		u.clientUser = u.User
		u.clientHost = u.Host
		u.clientReal = u.Real
		u.clientIdentitySaved = true
	}

	oldID := strings.ToLower(u.User)
	u.Me = true

	if info.User != "" {
		u.User = info.User
		u.Ident = info.Ident
	}

	if info.Host != "" && info.Host != serviceName {
		u.Host = info.Host
	} else if u.userSession != nil && u.clientIdentitySaved {
		u.Host = u.clientHost
	}

	if info.Real != "" {
		u.Real = info.Real
	} else if u.userSession != nil && u.clientIdentitySaved {
		u.Real = u.clientReal
	}

	u.Username = info.Username
	u.DisplayName = info.DisplayName
	u.FirstName = info.FirstName
	u.LastName = info.LastName
	u.Roles = info.Roles
	u.MentionKeys = slices.Clone(info.MentionKeys)

	return oldID
}

func (u *User) resetClientIdentity() (string, bool) {
	if u == nil {
		return "", false
	}

	u.infoMu.Lock()
	defer u.infoMu.Unlock()

	if u.UserInfo == nil || u.userSession == nil || !u.clientIdentitySaved {
		return "", false
	}

	oldID := strings.ToLower(u.User)
	u.User = u.clientUser
	u.Ident = ""
	u.Host = u.clientHost
	u.Real = u.clientReal
	u.Username = ""
	u.DisplayName = ""
	u.FirstName = ""
	u.LastName = ""
	u.Roles = ""
	u.MentionKeys = nil

	return oldID, true
}

func (u *User) updateProfileFromInfo(info *bridge.UserInfo) {
	if u == nil || info == nil {
		return
	}

	u.infoMu.Lock()
	defer u.infoMu.Unlock()

	if u.UserInfo == nil {
		return
	}

	if info.Username != "" {
		u.Username = info.Username
	}

	if info.Ident != "" {
		u.Ident = info.Ident
	}

	if info.Host != "" && info.Host != serviceName {
		u.Host = info.Host
	}

	if info.Real != "" {
		u.Real = info.Real
	}

	if info.DisplayName != "" {
		u.DisplayName = info.DisplayName
	}

	if info.FirstName != "" || info.LastName != "" {
		u.FirstName = info.FirstName
		u.LastName = info.LastName
	}

	if info.Roles != "" {
		u.Roles = info.Roles
	}
}

func (u *User) setMentionKeys(mentionKeys []string) {
	if u == nil {
		return
	}

	u.infoMu.Lock()
	defer u.infoMu.Unlock()

	if u.UserInfo != nil {
		u.MentionKeys = slices.Clone(mentionKeys)
	}
}

func (u *User) ID() string {
	// return strings.ToLower(u.Nick)
	return strings.ToLower(u.getUser())
}

func (u *User) Prefix() *irc.Prefix {
	if u == nil {
		return &irc.Prefix{}
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return &irc.Prefix{}
	}

	return &irc.Prefix{
		Name: u.Nick,
		User: sanitizeIRCPrefixField(cmp.Or(u.Ident, u.User)),
		Host: sanitizeIRCPrefixField(u.Host),
	}
}

func (u *User) Close() error {
	// Signal writer shutdown before parting channels so ch.Part cannot block on
	// a full outbound queue when the client socket is stalled.
	done, hasWriter := u.stopWriteLoop()

	// Channels() copies under the lock, Part modifies u.channels.
	for _, ch := range u.Channels() {
		ch.Part(u, defaultCloseMsg)
	}

	// ghosts don't have a connection
	if u.Conn == nil {
		return nil
	}

	if hasWriter {
		drainTimer := time.NewTimer(writeCloseDrainLimit)

		select {
		case <-done:
		case <-drainTimer.C:
		}

		drainTimer.Stop()
	}

	err := u.Conn.Close()

	if hasWriter {
		<-done
	}

	return err
}

func (u *User) String() string {
	return u.Prefix().String()
}

func (u *User) NumChannels() int {
	u.RLock()
	defer u.RUnlock()

	return len(u.channels)
}

func (u *User) Channels() []Channel {
	u.RLock()

	channels := make([]Channel, 0, len(u.channels))
	for ch := range u.channels {
		channels = append(channels, ch)
	}

	u.RUnlock()

	return channels
}

func (u *User) VisibleTo() []*User {
	seen := map[*User]struct{}{}
	seen[u] = struct{}{}

	channels := u.Channels()

	num := 0
	for _, ch := range channels {
		// Don't include self
		num += ch.Len()
	}

	// Pre-allocate
	users := make([]*User, 0, num)
	if num == 0 {
		return users
	}

	// Get all unique users
	for _, ch := range channels {
		for _, other := range ch.Users() {
			if _, dupe := seen[other]; dupe {
				continue
			}

			seen[other] = struct{}{}
			// TODO: Check visibility (once it's implemented)
			users = append(users, other)
		}
	}

	return users
}

const (
	writeTimeout         = 10 * time.Second
	writeQueueSize       = 1024
	writeCloseDrainLimit = 250 * time.Millisecond
	writeEnqueueTimeout  = 30 * time.Second
	writeBatchFlushLimit = 64
	inlineParamsCap      = 3
)

var decodeDrainTimeout = time.Second

var (
	errWriteClosed    = errors.New("irc outbound writer closed")
	errWriteQueueFull = errors.New("irc outbound write queue full")
)

type outboundLogOpts struct {
	redactNotice     bool
	redactedTrailing string
}

type outboundWrite struct {
	msg       irc.Message
	prefix    irc.Prefix
	hasPrefix bool
	paramsBuf [inlineParamsCap]string
	paramsLen uint8
	skipLog   bool
	logOpts   outboundLogOpts
	onFlush   func(error)
}

func (u *User) startWriteLoop() {
	u.startWriteLoopWithSize(writeQueueSize)
}

func (u *User) startWriteLoopWithSize(queueSize int) {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil || queueSize <= 0 {
		return
	}

	// Serialize mode transition with any in-flight synchronous Encode/encodeLines batch.
	u.writeMu.Lock()
	defer u.writeMu.Unlock()

	u.writeStateMu.Lock()
	if u.writeCh != nil || u.writeStopped.Load() {
		u.writeStateMu.Unlock()
		return
	}

	ch := make(chan outboundWrite, queueSize)
	stop := make(chan struct{})
	done := make(chan struct{})

	var ctxDone <-chan struct{}
	if u.ctx != nil {
		ctxDone = u.ctx.Done()
	}

	u.writeCh = ch
	u.writeStop = stop
	u.writeDone = done
	u.writeCtxDone = ctxDone
	u.writeStateMu.Unlock()

	go u.writeLoop(ch, stop, done)
}

func (u *User) stopWriteLoop() (chan struct{}, bool) {
	if u == nil || u.userSession == nil {
		return nil, false
	}

	u.writeStateMu.Lock()
	stop := u.writeStop
	done := u.writeDone
	u.writeStopped.Store(true)
	u.writeStateMu.Unlock()

	if stop == nil {
		return nil, false
	}

	u.writeStopOnce.Do(func() {
		close(stop)
	})

	return done, true
}

func (u *User) writeQueue() (chan outboundWrite, <-chan struct{}, <-chan struct{}) {
	if u == nil || u.userSession == nil {
		return nil, nil, nil
	}

	u.writeStateMu.Lock()
	ch := u.writeCh
	stop := u.writeStop
	ctxDone := u.writeCtxDone
	u.writeStateMu.Unlock()

	return ch, stop, ctxDone
}

func (u *User) writeLoop(ch <-chan outboundWrite, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)

	bf, _ := u.Conn.(bufferedFlusher)

	var (
		batchErr  error
		dirty     bool
		batchMsgs int
		cur       outboundWrite
	)

	for {
		select {
		case cur = <-ch:
			if len(ch) <= cap(ch)/2 {
				u.writeFullSince.Store(nil)
			}

			batchErr = u.processOutboundWrite(&cur, batchErr, bf, &dirty, &batchMsgs)
		case <-stop:
			if batchErr == nil {
				if errPtr := u.lastWriteErr.Load(); errPtr != nil {
					batchErr = *errPtr
				}
			}

			u.drainWriteQueue(ch, batchErr, bf, &dirty, &batchMsgs, &cur)

			return
		}

		// Coalesce additional already-queued items into the write buffer and
		// flush immediately once the queue empties or the batch limit is reached.
		for dirty {
			if batchMsgs >= writeBatchFlushLimit {
				batchErr = u.flushBuffered(bf, batchErr, &dirty, &batchMsgs)
				break
			}

			select {
			case cur = <-ch:
				if len(ch) <= cap(ch)/2 {
					u.writeFullSince.Store(nil)
				}

				batchErr = u.processOutboundWrite(&cur, batchErr, bf, &dirty, &batchMsgs)
			default:
				batchErr = u.flushBuffered(bf, batchErr, &dirty, &batchMsgs)
			}
		}

		// Release references to the last message and onFlush closure while idle.
		cur = outboundWrite{}
	}
}

func materializeOutboundMsg(item *outboundWrite) *irc.Message {
	if item.hasPrefix {
		item.msg.Prefix = &item.prefix
	}

	if item.paramsLen > 0 {
		item.msg.Params = item.paramsBuf[:item.paramsLen]
	}

	return &item.msg
}

func (u *User) flushBuffered(bf bufferedFlusher, batchErr error, dirty *bool, batchMsgs *int) error {
	*dirty = false
	*batchMsgs = 0

	if batchErr != nil || bf == nil {
		return batchErr
	}

	err := bf.Flush()
	if err != nil {
		u.recordWriteErr(err)
		return err
	}

	return nil
}

func (u *User) processOutboundWrite(item *outboundWrite, batchErr error, bf bufferedFlusher, dirty *bool, batchMsgs *int) error {
	if item.onFlush != nil {
		if *dirty {
			batchErr = u.flushBuffered(bf, batchErr, dirty, batchMsgs)
		}

		item.onFlush(batchErr)

		return batchErr
	}

	if batchErr != nil {
		return batchErr
	}

	msg := materializeOutboundMsg(item)

	if bf == nil {
		return u.writeDirectSanitizedOpts(msg, item.skipLog, item.logOpts)
	}

	if !*dirty {
		u.setWriteDeadline()
	}

	u.logOutboundMessageOpts(msg, item.skipLog, item.logOpts)

	err := bf.EncodeBuffered(msg)
	if err != nil {
		u.recordWriteErr(err)

		*dirty = false
		*batchMsgs = 0

		return err
	}

	*dirty = true
	*batchMsgs++

	u.recordIRCLineSent(msg.Command)

	return nil
}

func (u *User) drainWriteQueue(ch <-chan outboundWrite, batchErr error, bf bufferedFlusher, dirty *bool, batchMsgs *int, cur *outboundWrite) {
	for {
		select {
		case *cur = <-ch:
			batchErr = u.processOutboundWrite(cur, batchErr, bf, dirty, batchMsgs)
		default:
			if *dirty {
				_ = u.flushBuffered(bf, batchErr, dirty, batchMsgs)
			}

			return
		}
	}
}

func (u *User) recordWriteErr(err error) {
	if err != nil && u.lastWriteErr.CompareAndSwap(nil, &err) {
		// Close the underlying Conn (not User.Close, which waits for writeLoop)
		// so the read loop observes EOF/closed and triggers disconnect cleanup.
		_ = u.Conn.Close()
	}
}

func (u *User) writeDirectSanitizedOpts(msg *irc.Message, skipLog bool, opts outboundLogOpts) error {
	u.setWriteDeadline()
	u.logOutboundMessageOpts(msg, skipLog, opts)

	err := u.Conn.Encode(msg)
	u.recordWriteErr(err)

	if err == nil {
		u.recordIRCLineSent(msg.Command)
	}

	return err
}

func (u *User) enqueueLocked(ch chan outboundWrite, stop, ctxDone <-chan struct{}, item outboundWrite) error {
	return u.enqueueLockedWithCancel(ch, stop, ctxDone, nil, item)
}

func (u *User) enqueueTimeout() time.Duration {
	if u.writeEnqueueLimit > 0 {
		return u.writeEnqueueLimit
	}

	return writeEnqueueTimeout
}

func (u *User) disconnectWedgedClient(timeout time.Duration) error {
	err := errWriteQueueFull
	if u.lastWriteErr.CompareAndSwap(nil, &err) {
		recordWriteQueueDrop()
		logger.Warnf("closing wedged IRC client: outbound write queue full for %s", timeout)

		_, _ = u.stopWriteLoop()
		_ = u.Conn.Close()
	}

	return err
}

func (u *User) prepareOutboundMessage(item *outboundWrite) error {
	if item.onFlush != nil {
		return nil
	}

	if errPtr := u.lastWriteErr.Load(); errPtr != nil {
		return *errPtr
	}

	if item.msg.Prefix != nil {
		item.prefix = *item.msg.Prefix
		item.hasPrefix = true
		item.msg.Prefix = nil
	}

	if n := len(item.msg.Params); n > 0 {
		if n <= inlineParamsCap {
			copy(item.paramsBuf[:], item.msg.Params)
			item.paramsLen = uint8(n)
			item.msg.Params = nil
		} else {
			item.msg.Params = append([]string(nil), item.msg.Params...)
		}
	}

	item.msg.Trailing = sanitizeIRCTrailing(strings.TrimRight(item.msg.Trailing, " \t\r\n"))

	return nil
}

func (u *User) enqueueLockedWithCancel(ch chan outboundWrite, stop, ctxDone, cancelDone <-chan struct{}, item outboundWrite) error {
	if u.writeStopped.Load() {
		return errWriteClosed
	}

	err := u.prepareOutboundMessage(&item)
	if err != nil {
		return err
	}

	select {
	case ch <- item:
		recordWriteQueueDepth(len(ch))

		if u.writeStopped.Load() {
			return errWriteClosed
		}

		if len(ch) <= cap(ch)/2 {
			u.writeFullSince.Store(nil)
		}

		return nil
	default:
	}

	timeout := u.enqueueTimeout()
	now := time.Now()
	u.writeFullSince.CompareAndSwap(nil, &now)

	since := u.writeFullSince.Load()
	if since == nil {
		since = &now
	}

	remaining := timeout - now.Sub(*since)
	if remaining <= 0 {
		return u.disconnectWedgedClient(timeout)
	}

	enqueueTimer := time.NewTimer(remaining)
	defer enqueueTimer.Stop()

	select {
	case ch <- item:
		recordWriteQueueDepth(len(ch))

		if u.writeStopped.Load() {
			return errWriteClosed
		}

		return nil
	case <-stop:
		return errWriteClosed
	case <-ctxDone:
		return context.Canceled
	case <-cancelDone:
		return context.Canceled
	case <-enqueueTimer.C:
		return u.disconnectWedgedClient(timeout)
	}
}

// afterOutboundFlush invokes fn once all messages queued ahead of it have been
// written to u.Conn. When writeLoop is not active, fn runs synchronously with nil.
// If any preceding write in the batch failed or the writer stops before reaching
// the barrier, fn receives a non-nil error (or is not called with nil).
func (u *User) afterOutboundFlush(fn func(error)) {
	if u == nil || u.userSession == nil {
		if fn != nil {
			fn(nil)
		}

		return
	}

	u.afterOutboundFlushForSession(u.writeSessionGen.Load(), fn)
}

func (u *User) afterOutboundFlushForSession(gen uint64, fn func(error)) {
	if fn == nil {
		return
	}

	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil {
		fn(nil)
		return
	}

	if u.writeSessionGen.Load() != gen {
		return
	}

	u.writeMu.Lock()
	if u.writeSessionGen.Load() != gen {
		u.writeMu.Unlock()
		return
	}

	ch, stop, ctxDone := u.writeQueue()

	if ch == nil {
		u.writeMu.Unlock()
		fn(nil)

		return
	}

	var once sync.Once

	invoke := func(cbErr error) {
		u.writeCallbackMu.Lock()
		if u.writeSessionGen.Load() == gen {
			once.Do(func() {
				fn(cbErr)
			})
		}
		u.writeCallbackMu.Unlock()
	}

	err := u.enqueueLocked(ch, stop, ctxDone, outboundWrite{
		onFlush: invoke,
	})
	u.writeMu.Unlock()

	if err != nil {
		invoke(err)
	}
}

// finishOutboundSession drains already-queued outbound writes/callbacks up to
// writeCloseDrainLimit and then invalidates any remaining callbacks from the
// ending bridge session so they cannot race with teardown or a later relogin.
func (u *User) finishOutboundSession() {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil {
		return
	}

	defer func() {
		// Synchronize with any callback that already passed the generation check
		// before advancing the generation, so no ending-session callback can run
		// after finishOutboundSession returns.
		u.writeCallbackMu.Lock()
		u.writeSessionGen.Add(1)
		u.writeCallbackMu.Unlock()
	}()

	ch, stop, _ := u.writeQueue()
	if ch == nil {
		return
	}

	resCh := make(chan struct{}, 1)

	drainTimer := time.NewTimer(writeCloseDrainLimit)
	defer drainTimer.Stop()

	select {
	case ch <- outboundWrite{
		onFlush: func(error) {
			resCh <- struct{}{}
		},
	}:
	case <-stop:
		return
	case <-drainTimer.C:
		return
	}

	select {
	case <-resCh:
	case <-stop:
	case <-drainTimer.C:
	}
}

// flushOutbound waits until all messages currently queued for u have been
// written to u.Conn, returning any write or shutdown error.
func (u *User) flushOutbound() error {
	return u.flushOutboundWithCancel(nil)
}

// flushOutboundContext is like flushOutbound but also unblocks if ctx is
// canceled (e.g., bridge event-loop teardown during logout).
func (u *User) flushOutboundContext(ctx context.Context) error {
	if ctx == nil {
		return u.flushOutboundWithCancel(nil)
	}

	err := ctx.Err()
	if err != nil {
		return err
	}

	return u.flushOutboundWithCancel(ctx.Done())
}

func (u *User) flushOutboundWithCancel(callerDone <-chan struct{}) error {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil {
		return nil
	}

	ch, stop, ctxDone := u.writeQueue()
	if ch == nil {
		return nil
	}

	resCh := make(chan error, 1)

	err := u.enqueueLockedWithCancel(ch, stop, ctxDone, callerDone, outboundWrite{
		onFlush: func(flushErr error) {
			resCh <- flushErr
		},
	})
	if err != nil {
		return err
	}

	select {
	case err = <-resCh:
		return err
	case <-stop:
		return errWriteClosed
	case <-ctxDone:
		return context.Canceled
	case <-callerDone:
		return context.Canceled
	}
}

// Encode and send each msg until an error occurs, then returns.
func (u *User) Encode(msgs ...*irc.Message) error {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil {
		return nil
	}

	skipSingle, skipSlice := u.computeOutboundSkipLogs(msgs)

	return u.encodeWithSkip(msgs, skipSingle, skipSlice)
}

// encodeSingle sends a single outbound message using an explicit skipLog decision
// instead of recomputing LogExcludeUsers/LogExcludeChannels. Callers either pass a
// precomputed exclusion flag (live/replay/typing) or intentionally pass false for
// user-initiated commands (scrollback, search, CTCP) that must remain logged.
func (u *User) encodeSingle(msg *irc.Message, skipLog bool) error {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil || msg == nil {
		return nil
	}

	single := [1]*irc.Message{msg}

	return u.encodeWithOpts(single[:], skipLog, nil, outboundLogOpts{})
}

// encodeRedactedNotice sends a single server/service NOTICE whose payload is
// redacted in outbound logs when RedactMessageLogs is enabled, preserving exact
// wire ordering and error semantics through writeLoop.
func (u *User) encodeRedactedNotice(msg *irc.Message) error {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil || msg == nil {
		return nil
	}

	single := [1]*irc.Message{msg}

	return u.encodeWithOpts(single[:], false, nil, outboundLogOpts{redactNotice: true})
}

// encodeNoticeWithRedactedTrailing sends a single NOTICE using redactedTrailing
// in outbound logs when RedactMessageLogs is enabled, preserving exact wire
// ordering and producer-supplied metadata boundaries through writeLoop.
func (u *User) encodeNoticeWithRedactedTrailing(msg *irc.Message, redactedTrailing string) error {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil || msg == nil {
		return nil
	}

	single := [1]*irc.Message{msg}

	return u.encodeWithOpts(single[:], false, nil, outboundLogOpts{redactedTrailing: redactedTrailing})
}

func skipLogAt(single bool, skips []bool, idx int) bool {
	if skips != nil {
		return skips[idx]
	}

	return single
}

func (u *User) encodeWithSkip(msgs []*irc.Message, skipSingle bool, skipSlice []bool) error {
	return u.encodeWithOpts(msgs, skipSingle, skipSlice, outboundLogOpts{})
}

func (u *User) encodeWithOpts(msgs []*irc.Message, skipSingle bool, skipSlice []bool, opts outboundLogOpts) error {
	u.writeMu.Lock()
	defer u.writeMu.Unlock()

	ch, stop, ctxDone := u.writeQueue()
	if ch != nil {
		for i, msg := range msgs {
			if msg == nil {
				continue
			}

			err := u.enqueueLocked(ch, stop, ctxDone, outboundWrite{
				msg:     *msg,
				skipLog: skipLogAt(skipSingle, skipSlice, i),
				logOpts: opts,
			})
			if err != nil {
				return err
			}
		}

		return nil
	}

	if bf, ok := u.Conn.(bufferedFlusher); ok {
		return u.encodeSyncBuffered(bf, msgs, skipSingle, skipSlice, opts)
	}

	for i, msg := range msgs {
		if msg == nil {
			continue
		}

		u.encodeMsg = *msg

		err := u.encodeLockedOpts(&u.encodeMsg, skipLogAt(skipSingle, skipSlice, i), opts)
		if err != nil {
			return err
		}
	}

	return nil
}

func (u *User) encodeSyncBuffered(bf bufferedFlusher, msgs []*irc.Message, skipSingle bool, skipSlice []bool, opts outboundLogOpts) error {
	wrote := false

	for i, msg := range msgs {
		if msg == nil {
			continue
		}

		if !wrote {
			u.setWriteDeadline()

			wrote = true
		}

		u.encodeMsg = *msg
		u.encodeMsg.Trailing = sanitizeIRCTrailing(strings.TrimRight(u.encodeMsg.Trailing, " \t\r\n"))
		u.logOutboundMessageOpts(&u.encodeMsg, skipLogAt(skipSingle, skipSlice, i), opts)

		err := bf.EncodeBuffered(&u.encodeMsg)
		if err != nil {
			return err
		}
	}

	if !wrote {
		return nil
	}

	return bf.Flush()
}

// encodeLines writes all newline-delimited lines of text using base as the template
// message under a single writeMu acquisition so concurrent writers cannot interleave
// lines mid-message.
func (u *User) encodeLines(base irc.Message, text string, isAction bool) error {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil {
		return nil
	}

	skipLog := logger.Logger.IsLevelEnabled(logrus.DebugLevel) && u.isLogExcludedOutbound(&base)

	return u.encodeLinesWithSkip(base, text, isAction, skipLog)
}

func (u *User) encodeLinesWithSkip(base irc.Message, text string, isAction, skipLog bool) error {
	if u == nil || u.Ghost || u.Conn == nil || u.userSession == nil {
		return nil
	}

	u.writeMu.Lock()
	defer u.writeMu.Unlock()

	ch, stop, ctxDone := u.writeQueue()

	var bf bufferedFlusher
	if ch == nil {
		bf, _ = u.Conn.(bufferedFlusher)
		if bf != nil {
			u.setWriteDeadline()
		}
	}

	for {
		line, rest, found := strings.Cut(text, "\n")

		line = strings.TrimSuffix(line, "\r")
		if isAction {
			// Encode only trims whitespace after the closing delimiter, so trim it here.
			line = "\x01ACTION " + strings.TrimRight(line, " \t") + "\x01"
		}

		base.Trailing = line

		var err error

		switch {
		case ch != nil:
			err = u.enqueueLocked(ch, stop, ctxDone, outboundWrite{msg: base, skipLog: skipLog})
		case bf != nil:
			u.encodeMsg = base
			u.encodeMsg.Trailing = sanitizeIRCTrailing(strings.TrimRight(u.encodeMsg.Trailing, " \t\r\n"))
			u.logOutboundMessage(&u.encodeMsg, skipLog)
			err = bf.EncodeBuffered(&u.encodeMsg)
		default:
			u.encodeMsg = base
			err = u.encodeLocked(&u.encodeMsg, skipLog)
		}

		if err != nil {
			return err
		}

		if !found {
			if bf != nil {
				return bf.Flush()
			}

			return nil
		}

		text = rest
	}
}

func (u *User) setWriteDeadline() {
	err := u.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err != nil {
		logger.Warnf("failed to set write deadline for %s: %v", u.redactLogUserNick(u.redactLogLevel(), u.getNick()), u.redactErrForLog(err))
	}
}

// outboundMessageMeta extracts the IRC command word and sender nick/user/host
// from an outbound IRC message, handling both standard msg.Prefix and IRCv3
// tagged commands ("@tags :nick!user@host CMD" or "@tags CMD").
func outboundMessageMeta(msg *irc.Message) (string, string, string, string) {
	if msg == nil {
		return "", "", "", ""
	}

	if msg.Prefix != nil {
		return msg.Command, msg.Name, msg.User, msg.Host
	}

	if !strings.HasPrefix(msg.Command, "@") {
		return msg.Command, "", "", ""
	}

	sp := strings.IndexByte(msg.Command, ' ')
	if sp < 0 || sp+1 >= len(msg.Command) {
		return msg.Command, "", "", ""
	}

	rest := msg.Command[sp+1:]
	if rest[0] != ':' {
		cmd, _, _ := strings.Cut(rest, " ")

		return cmd, "", "", ""
	}

	rawPrefix, afterPrefix, _ := strings.Cut(rest[1:], " ")
	cmd, _, _ := strings.Cut(afterPrefix, " ")
	bang := strings.IndexByte(rawPrefix, '!')
	at := strings.IndexByte(rawPrefix, '@')

	switch {
	case bang > 0 && at > bang:
		return cmd, rawPrefix[:bang], rawPrefix[bang+1 : at], rawPrefix[at+1:]
	case bang > 0:
		return cmd, rawPrefix[:bang], rawPrefix[bang+1:], ""
	case at > 0:
		return cmd, rawPrefix[:at], "", rawPrefix[at+1:]
	default:
		return cmd, rawPrefix, "", ""
	}
}

// outboundMessageSender extracts the sender nick and user/ident from an outbound IRC message.
func outboundMessageSender(msg *irc.Message) (string, string) {
	_, nick, user, _ := outboundMessageMeta(msg)

	return nick, user
}

func (u *User) logIdentity() (string, string, string, string, string) {
	if u == nil {
		return "", "", "", "", ""
	}

	u.infoMu.RLock()
	defer u.infoMu.RUnlock()

	if u.UserInfo == nil {
		return "", "", "", "", ""
	}

	return u.Nick, u.Username, u.User, u.Ident, u.Host
}

func (u *User) isLogExcludedGhostUser(protocol string, brCfg *config.BridgeConfig) bool {
	nick, username, user, ident, host := u.logIdentity()

	return isLogExcludedGhost(protocol, brCfg, nick, username, user, ident, host)
}

func isServerOrServicePrefix(nick, user, host string) bool {
	return (user == "" && host == "") || host == serviceName || strings.EqualFold(nick, systemUser)
}

func (u *User) isLogExcludedOutboundUser(br bridge.Bridger, brCfg *config.BridgeConfig, nick, baseNick, user, host string, hasChan bool) bool {
	proto := br.Protocol()
	federated := isFederatedProtocol(proto)

	chanBase := ""
	if hasChan {
		chanBase = baseNick
	}

	userHost := formatLogUserHost(proto, user, host)

	var matched bool

	if federated {
		mxid := ""
		if proto == serviceMatrix {
			mxid = formatMatrixMXID(user, host)
		}

		matched = brCfg.IsLogExcludedUser(nick, chanBase, userHost, mxid)
	} else {
		matched = brCfg.IsLogExcludedUser(nick, chanBase, user, userHost)
	}

	if matched {
		return true
	}

	if baseNick == "" {
		return false
	}

	if strings.EqualFold(baseNick, u.getNick()) {
		return u.isLogExcludedGhostUser(proto, brCfg)
	}

	if u.Srv != nil {
		if ghost, ok := u.Srv.HasUser(baseNick); ok && ghost != nil {
			return ghost.isLogExcludedGhostUser(proto, brCfg)
		}
	}

	return false
}

func isChannelMessageLogCmd(msg *irc.Message, cmd string) bool {
	if cmd == irc.PRIVMSG || cmd == irc.NOTICE {
		return true
	}

	return cmd == "TAGMSG" && (strings.Contains(msg.Command, "+typing=") || strings.Contains(strings.ToLower(msg.Command), "+typing=")) //nolint:goconst
}

func (u *User) isLogExcludedIRCChannel(br bridge.Bridger, brCfg *config.BridgeConfig, rawChannel string) bool {
	if brCfg.IsLogExcludedChannel(rawChannel) {
		return true
	}

	if u.Srv == nil {
		return false
	}

	ch, ok := u.Srv.HasChannel(rawChannel)
	if !ok || ch == nil {
		if lower := strings.ToLower(rawChannel); lower != rawChannel {
			ch, ok = u.Srv.HasChannel(lower)
		}
	}

	if !ok || ch == nil {
		return false
	}

	if brCfg.IsLogExcludedChannel(ch.ID(), ch.String()) {
		return true
	}

	if checker, ok := br.(logExcludedChannelChecker); ok {
		return checker.IsLogExcludedChannelID(ch.ID())
	}

	return false
}

func (u *User) isLogExcludedOutboundChannel(br bridge.Bridger, brCfg *config.BridgeConfig, msg *irc.Message, cmd, baseNick, user, host, chanPart string, hasChan bool) bool {
	if !brCfg.HasLogExcludeChannels() || len(msg.Params) == 0 || !isChannelMessageLogCmd(msg, cmd) {
		return false
	}

	// Keep system and server-originated messages (e.g. header/purpose/join/part notices) visible.
	if baseNick == "" || strings.EqualFold(baseNick, systemUser) || (user == "" && host == "") {
		return false
	}

	target := msg.Params[0]

	switch {
	case target == "&messages" && hasChan: //nolint:goconst
		return u.isLogExcludedIRCChannel(br, brCfg, "#"+chanPart)
	case strings.HasPrefix(target, "#"):
		return u.isLogExcludedIRCChannel(br, brCfg, target)
	default:
		return false
	}
}

func (u *User) computeOutboundSkipLogs(msgs []*irc.Message) (bool, []bool) {
	if len(msgs) == 0 || !logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return false, nil
	}

	br := u.currentBridgeLockFree()
	if br == nil {
		return false, nil
	}

	brCfg := br.BridgeConfig()
	if !brCfg.HasLogExcludeUsers() && !brCfg.HasLogExcludeChannels() {
		return false, nil
	}

	if len(msgs) == 1 {
		return u.isLogExcludedOutboundFor(br, brCfg, msgs[0]), nil
	}

	var skips []bool

	for i, msg := range msgs {
		if msg != nil && u.isLogExcludedOutboundFor(br, brCfg, msg) {
			if skips == nil {
				skips = make([]bool, len(msgs))
			}

			skips[i] = true
		}
	}

	return false, skips
}

func (u *User) isLogExcludedOutbound(msg *irc.Message) bool {
	br := u.currentBridgeLockFree()
	if br == nil {
		return false
	}

	brCfg := br.BridgeConfig()
	if !brCfg.HasLogExcludeUsers() && !brCfg.HasLogExcludeChannels() {
		return false
	}

	return u.isLogExcludedOutboundFor(br, brCfg, msg)
}

func (u *User) isLogExcludedOutboundFor(br bridge.Bridger, brCfg *config.BridgeConfig, msg *irc.Message) bool {
	if msg == nil {
		return false
	}

	cmd, nick, user, host := outboundMessageMeta(msg)
	baseNick, chanPart, hasChan := strings.Cut(nick, "/#")

	if isServerOrServicePrefix(baseNick, user, host) {
		return false
	}

	if brCfg.HasLogExcludeUsers() && (nick != "" || user != "") {
		if u.isLogExcludedOutboundUser(br, brCfg, nick, baseNick, user, host, hasChan) {
			return true
		}
	}

	return u.isLogExcludedOutboundChannel(br, brCfg, msg, cmd, baseNick, user, host, chanPart, hasChan)
}

func (u *User) logOutboundMessage(msg *irc.Message, skipLog bool) {
	u.logOutboundMessageOpts(msg, skipLog, outboundLogOpts{})
}

func hasTypingTag(rawCmd string) bool {
	if !strings.HasPrefix(rawCmd, "@") {
		return false
	}

	tags, _, _ := strings.Cut(rawCmd, " ")
	if strings.HasPrefix(tags, "@+typing=") {
		return true
	}

	rest := tags[1:]
	for {
		part, after, hasMore := strings.Cut(rest, ";")
		if key, _, ok := strings.Cut(part, "="); ok && (strings.EqualFold(key, "+typing") || strings.EqualFold(key, "+draft/typing")) {
			return true
		}

		if !hasMore {
			return false
		}

		rest = after
	}
}

func isTraceOnlyOutboundCmd(msg *irc.Message) bool {
	if msg == nil {
		return false
	}

	if hasTypingTag(msg.Command) {
		return true
	}

	switch outboundMessageCommand(msg) {
	case irc.PONG, irc.TOPIC, irc.RPL_ENDOFBANLIST, irc.RPL_NAMREPLY, irc.RPL_WHOREPLY:
		return true
	default:
		return false
	}
}

func (u *User) logOutboundMessageOpts(msg *irc.Message, skipLog bool, opts outboundLogOpts) {
	// msg.String() and isSensitiveServiceMsg() allocate, skip them when nobody reads the log.
	if msg == nil || skipLog || !logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return
	}

	traceOnly := isTraceOnlyOutboundCmd(msg)
	if traceOnly && !logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		return
	}

	level := u.redactLogLevel()

	if isSensitiveServiceMsg(msg) {
		senderName := msg.Name
		if level.Enabled() && !u.isSafeLogPrefixOrigin(msg.Name, msg.User, msg.Host) {
			senderName = u.redactLogUserID(level, msg.Name)
		}

		logger.Debugf("-> %s %s %s", msg.Command, senderName, "[credentials redacted]")

		return
	}

	logMsg := msg

	if level.Enabled() {
		switch {
		case opts.redactedTrailing != "":
			logMsg = copyWithRedactedTrailing(msg, opts.redactedTrailing)
		case opts.redactNotice:
			logMsg = redactServerNoticeForLog(msg)
		default:
			logMsg = u.redactOutboundMsgForLogWithLevel(msg, level)
		}

		owned := logMsg != msg
		if level.RedactUsers() {
			logMsg = u.redactOutboundIdentitiesOwned(logMsg, level, owned)
		} else {
			logMsg = u.redactOutboundContentPII(logMsg, level, owned)
		}
	}

	if traceOnly {
		logger.Tracef("-> %q", logMsg.String())
	} else {
		logger.Debugf("-> %q", logMsg.String())
	}
}

func (u *User) encodeLocked(msg *irc.Message, skipLog bool) error {
	return u.encodeLockedOpts(msg, skipLog, outboundLogOpts{})
}

func (u *User) encodeLockedOpts(msg *irc.Message, skipLog bool, opts outboundLogOpts) error {
	msg.Trailing = sanitizeIRCTrailing(strings.TrimRight(msg.Trailing, " \t\r\n"))

	u.setWriteDeadline()
	u.logOutboundMessageOpts(msg, skipLog, opts)

	return u.Conn.Encode(msg)
}

var (
	replyRegExp           = regexp.MustCompile(`^\@\@(?:` + quoteIDPattern + `)\s`)
	unthreadedQuoteRegExp = regexp.MustCompile(`^>(?:[1-9][0-9]*[lLwWcC])?\@\@(?:` + quoteIDPattern + `)\s`)
	modifyRegExp          = regexp.MustCompile(`^s/(?:` + modifyIDPattern + `)?/`)
)

// threadPrefix returns the thread ("@@id ") that text is a reply to, or an empty string.
func threadPrefix(text string) string {
	if !strings.HasPrefix(text, "@@") {
		return ""
	}

	return replyRegExp.FindString(text)
}

func (u *User) resolveTargetChannelID(target string) string {
	if u.Srv == nil || target == "" {
		return ""
	}

	return getTargetChannelID(u.Srv, u, target)
}

func (u *User) threadPrefixFor(target, text string) string {
	if strings.HasPrefix(text, "@@") {
		resolved, err := u.resolvePostIDRefs(u.postIDResolver(), u.resolveTargetChannelID(target), text)
		if err == nil {
			text = resolved
		}
	}

	return threadPrefix(text)
}

func (u *User) matchesModifyMsg(text string) bool {
	if !modifyRegExp.MatchString(text) {
		return false
	}

	// Matrix event IDs start with '$' and may contain '/' (v3 base64);
	// modifyRegExp already validated the 43-char ID and closing '/'.
	if len(text) > 2 && text[2] == '$' {
		br := u.currentBridge()

		return br == nil || br.Protocol() == serviceMatrix
	}

	// s// and s/!!/ always refer to the last message; 3-hex IDs are local short IDs.
	end := strings.IndexByte(text[2:], '/')
	if end <= 0 || (end == 2 && text[2:4] == "!!") || end == 3 {
		return true
	}

	return matchesBridgePostID(u.currentBridge(), text[2:2+end])
}

// Decode will receive and return a decoded message, or an error.
//
//nolint:funlen,gocognit,gocyclo
func (u *User) Decode() {
	if u.Ghost {
		logger.Trace("ghost user, skipping Decode")
		return
	}

	buffer := make(chan *irc.Message, 512)
	bufferTimeout := max(
		// we need at least 100
		u.cfg.Current().PasteBufferTimeout, 100)
	logger.Tracef("using paste buffer timeout: %#v", bufferTimeout)
	timeout := time.Duration(bufferTimeout) * time.Millisecond
	t := time.NewTimer(timeout)
	t.Stop()

	var (
		wg            sync.WaitGroup
		drainTimedOut bool
	)

	wg.Add(1)

	var ctxDone <-chan struct{}
	if u.ctx != nil {
		ctxDone = u.ctx.Done()
	}

	closing := make(chan struct{})
	abortDrain := make(chan struct{})

	go func(buffer chan *irc.Message) {
		defer wg.Done()
		defer t.Stop()

		var (
			drainTimer *time.Timer
			drainC     <-chan time.Time
		)

		defer func() {
			if drainTimer != nil {
				drainTimer.Stop()
			}
		}()

		sendDecoded := func(msg *irc.Message) bool {
			if drainTimedOut {
				return false
			}

			if drainC == nil {
				select {
				case u.DecodeCh <- msg:
					return true
				case <-abortDrain:
					drainTimedOut = true
					return false
				case <-closing:
					drainTimer = time.NewTimer(decodeDrainTimeout)
					drainC = drainTimer.C
				}
			}

			select {
			case u.DecodeCh <- msg:
				return true
			case <-abortDrain:
				drainTimedOut = true
				return false
			case <-drainC:
				drainTimedOut = true

				logger.Warnf("timed out flushing decode buffer for %s", u.redactLogUserNick(u.redactLogLevel(), u.getNick()))

				return false
			}
		}

		var (
			bufferedMsg    *irc.Message
			bufferDeadline time.Time
			// When the last line was added to the buffer.
			lastLine time.Time
			// Set when a message was sent because it had been held for the full timeout: the recipient
			// and the thread of it. A paste that is still going carries on in that thread.
			resumeTarget, resumeReply string
		)

		flush := func() bool {
			t.Stop()

			resumeTarget, resumeReply = "", ""

			if bufferedMsg == nil {
				return true
			}

			// trim last newline
			bufferedMsg.Trailing = strings.TrimSpace(bufferedMsg.Trailing)

			if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
				// Redact sensitive information for logging
				logMsg := u.redactIncomingMsgForLog(bufferedMsg)
				if logMsg == bufferedMsg {
					cmd, _ := unwrapIncomingCommand(bufferedMsg)
					if cmd == irc.PRIVMSG && isSensitiveServiceTrailing(bufferedMsg.Trailing) {
						redactedMsg := *bufferedMsg
						redactedMsg.Trailing = redactedLoginTrailing
						logMsg = &redactedMsg
					}
				}

				logger.Tracef("flushing buffer: %#v", logMsg)
			}

			msgToSend := bufferedMsg
			// clear buffer
			bufferedMsg = nil

			return sendDecoded(msgToSend)
		}

		// The timer is not restarted by the lines added to the message, it is the limit
		// for how long a message is held, however many lines it consists of.
		startBuffer := func(msg *irc.Message) {
			resumeTarget, resumeReply = "", ""
			bufferedMsg = msg
			lastLine = time.Now()
			bufferDeadline = lastLine.Add(timeout)

			t.Reset(timeout)
		}

		for {
			select {
			case msg, ok := <-buffer:
				if !ok {
					// Best-effort flush on shutdown. Avoid blocking forever if nobody is draining DecodeCh.
					t.Stop()

					if bufferedMsg != nil {
						// trim last newline
						bufferedMsg.Trailing = strings.TrimSpace(bufferedMsg.Trailing)
						_ = sendDecoded(bufferedMsg)

						bufferedMsg = nil
					}

					if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
						logger.Tracef("decode buffer goroutine exiting for %s", u.redactLogUserNick(u.redactLogLevel(), u.getNick()))
					}

					return
				}

				// Only PRIVMSGs get merged. QUIT and PART are in the buffer to go after the
				// message that is held, they must not wait for the timer.
				// Without a target (e.g. "PRIVMSG :text") there is nothing to compare, the
				// command handler will reject it. Never buffer those.
				// The same goes for commands (CTCP, message modifications, reactions and the
				// messages to the service bots): they are not text to post, so they must not
				// get merged with the lines around them or wait for the timer.
				checkTrailing := msg.Trailing
				ambiguousRef := false

				if msg.Command == irc.PRIVMSG && len(msg.Params) > 0 && hasPostIDRefPrefix(msg.Trailing) && !u.isServiceBotTarget(msg.Params[0]) {
					resolved, err := u.resolvePostIDRefs(u.postIDResolver(), u.resolveTargetChannelID(msg.Params[0]), msg.Trailing)
					if err == nil {
						checkTrailing = resolved
					} else if isAmbiguousPostIDErr(err) {
						ambiguousRef = true
					}
				}

				if msg.Command != irc.PRIVMSG ||
					len(msg.Params) == 0 ||
					u.isServiceBotTarget(msg.Params[0]) ||
					isSensitiveIncomingMsg(msg) ||
					strings.HasPrefix(msg.Trailing, "\x01") ||
					ambiguousRef ||
					u.matchesModifyMsg(checkTrailing) ||
					(strings.HasPrefix(checkTrailing, "@@") && parseReactionToMsgRegExp.MatchString(checkTrailing)) {
					logger.Trace("flushing buffer because of QUIT, PART, CTCP, message modifications, reactions, service bots or a missing target")

					if !flush() || !sendDecoded(msg) {
						return
					}

					continue
				}

				// If starting a thread reply or quote reply, flush any previous message buffer first.
				if (strings.HasPrefix(checkTrailing, "@@") && replyRegExp.MatchString(checkTrailing)) ||
					(strings.HasPrefix(checkTrailing, ">") && unthreadedQuoteRegExp.MatchString(checkTrailing)) {
					logger.Trace("flushing buffer because of replies to threads")

					if !flush() {
						return
					}
				}

				// are we starting a new buffer ?
				if bufferedMsg == nil { //nolint:nestif
					// A paste that is still going after its message was sent for having been held for
					// the full timeout (the line follows less than that after the previous one) carries
					// on in the thread of that message, instead of ending up in the channel.
					if resumeReply != "" && resumeTarget == msg.Params[0] && time.Since(lastLine) < timeout {
						msg.Trailing = resumeReply + msg.Trailing
					}

					startBuffer(msg)
				} else {
					// make sure we're sending to the same recipient in the buffer
					if bufferedMsg.Params[0] == msg.Params[0] {
						// Guard against exceeding post size limit
						postLimit := 460
						if br := u.currentBridge(); br != nil {
							postLimit = br.GetPostSizeLimit()
						}

						if len(bufferedMsg.Trailing)+len(msg.Trailing)+1 > postLimit-50 || time.Until(bufferDeadline) <= 0 {
							replyPrefix := u.threadPrefixFor(bufferedMsg.Params[0], bufferedMsg.Trailing)

							if !flush() {
								return
							}

							msg.Trailing = replyPrefix + msg.Trailing

							startBuffer(msg)
						} else {
							bufferedMsg.Trailing += "\n" + msg.Trailing
							lastLine = time.Now()
						}
					} else {
						if !flush() {
							return
						}

						startBuffer(msg)
					}
				}
			case <-t.C:
				// The message has been held for as long as it is allowed to.
				var target, reply string
				if bufferedMsg != nil {
					target, reply = bufferedMsg.Params[0], u.threadPrefixFor(bufferedMsg.Params[0], bufferedMsg.Trailing)
				}

				if !flush() {
					return
				}

				resumeTarget, resumeReply = target, reply
			}
		}
	}(buffer)

	stopBuffer := func(abort bool) {
		if abort {
			close(abortDrain)
		}

		close(closing)
		close(buffer)
		wg.Wait()
	}

	enqueueBuffer := func(msg *irc.Message) bool {
		select {
		case buffer <- msg:
			return true
		default:
		}

		enqueueTimer := time.NewTimer(decodeDrainTimeout)
		defer enqueueTimer.Stop()

		select {
		case buffer <- msg:
			return true
		case <-ctxDone:
			return false
		case <-enqueueTimer.C:
			logger.Warnf("timed out enqueueing decode buffer for %s", u.redactLogUserNick(u.redactLogLevel(), u.getNick()))

			return false
		}
	}

	sendDirect := func(msg *irc.Message) bool {
		select {
		case u.DecodeCh <- msg:
			return true
		case <-ctxDone:
			return false
		}
	}

decodeLoop:
	for {
		msg, err := u.Conn.Decode()
		if err != nil {
			stopBuffer(false)

			// The message that was held has been handed over by now, but handle() may not have
			// queued it yet and Quit has to wait for it. handle() only takes this empty message
			// when it is done with the previous one.
			if u.DecodeCh != nil && !drainTimedOut {
				select {
				case u.DecodeCh <- nil:
				case <-time.After(decodeDrainTimeout):
				}
			}

			isEOF := errors.Is(err, io.EOF) || err.Error() == "EOF"

			isClosed := errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "use of closed network connection")
			if !isEOF && !isClosed {
				logMsg := msg
				if msg != nil {
					logMsg = u.redactIncomingMsgForLog(msg)
				}

				logger.Errorf("msg: %v err: %v", logMsg, u.redactErrForLog(err))
			}

			break
		}

		if msg == nil {
			continue
		}

		// PRIVMSG can be buffered. QUIT and PART go through the buffer as well, so that what is
		// held in it is sent before them (and not canceled by them).
		command, _ := unwrapIncomingCommand(msg)

		// Don't spend time formatting every incoming message when nobody reads the log.
		dmsg := ""

		switch command {
		case irc.PING, irc.MODE:
			if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
				dmsg = u.incomingLogLineFor(msg)
			}
		default:
			if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
				dmsg = u.incomingLogLineFor(msg)
			}
		}

		switch command {
		case irc.PRIVMSG, irc.QUIT, irc.PART:
			if dmsg != "" {
				logger.Debugf("B: %#v", dmsg)
			}

			if !enqueueBuffer(msg) {
				stopBuffer(true)
				break decodeLoop
			}
		case irc.PING, irc.MODE:
			if dmsg != "" {
				logger.Trace(dmsg)
			}

			if !sendDirect(msg) {
				stopBuffer(true)
				break decodeLoop
			}
		default:
			if dmsg != "" {
				logger.Debug(dmsg)
			}

			if !sendDirect(msg) {
				stopBuffer(true)
				break decodeLoop
			}
		}
	}

	if u.Srv != nil {
		u.Srv.Quit(u, "connection closed")
	}

	if u.DecodeCh != nil {
		close(u.DecodeCh)
	}
}

const (
	serviceMattermost = "mattermost"
	serviceMatrix     = "matrix"
	serviceSlack      = "slack"
	serviceMastodon   = "mastodon"
	serviceMsTeams    = "msteams"
	serviceGoogleChat = "googlechat"
	serviceRocketChat = "rocketchat"
	serviceSignal     = "signal"
	serviceWhatsApp   = "whatsapp"

	// serviceAlias is the service bot that handles the commands of whichever bridge is logged in.
	serviceAlias = "service"
)

var loginServices = [...]string{
	serviceMattermost,
	serviceSlack,
	serviceMatrix,
	serviceMastodon,
	serviceMsTeams,
	serviceGoogleChat,
	serviceRocketChat,
	serviceSignal,
	serviceWhatsApp,
}

// isServiceBot tells if nick is one of the service bots (the ones to login to and to send commands to).
func isServiceBot(nick string) bool {
	nick = strings.ToLower(nick)

	return nick == serviceSlack || nick == serviceMattermost || nick == serviceMastodon || nick == serviceMatrix || nick == serviceMsTeams || nick == serviceGoogleChat || nick == serviceRocketChat || nick == serviceSignal || nick == serviceWhatsApp || nick == serviceAlias
}

// isServiceUser reports whether target is one of the local bridge service bots, not a remote user with the same nick.
func isServiceUser(target *User) bool {
	return target != nil && target.Conn == nil && target.getHost() == serviceName && isServiceBot(target.getNick())
}

// resolveService maps a service bot nick to the active bridge and protocol it handles, and reports
// whether the bot is reachable in the user's current login state. The generic bot handles the
// logged in bridge's protocol, which is empty when not logged in.
func (u *User) resolveService(nick string) (bridge.Bridger, string, bool) {
	nick = strings.ToLower(nick)
	br := u.currentBridge()

	if nick == serviceAlias {
		if br == nil {
			return nil, "", true
		}

		return br, br.Protocol(), true
	}

	return br, nick, br == nil || br.Protocol() == nick
}

// isActiveServiceBot reports whether nick is a service bot reachable in the user's current login state.
func (u *User) isActiveServiceBot(nick string) bool {
	if !isServiceBot(nick) {
		return false
	}

	_, _, ok := u.resolveService(nick)

	return ok
}

// isServiceBotTarget reports whether target addresses either an active or pruned
// service bot (excluding real non-service users whose nick matches a service name).
func (u *User) isServiceBotTarget(target string) bool {
	if u.isActiveServiceBot(target) {
		return true
	}

	if !isServiceBot(target) {
		return false
	}

	if u.Srv != nil {
		if usr, ok := u.Srv.HasUser(target); ok && !isServiceUser(usr) {
			return false
		}
	}

	return true
}

func unwrapIncomingCommandOffset(msg *irc.Message) (string, []string, int) {
	if msg == nil {
		return "", nil, 0
	}

	if strings.HasPrefix(msg.Command, "@") {
		for i, p := range msg.Params {
			if p != "" {
				return strings.ToUpper(p), msg.Params[i+1:], i + 1
			}
		}

		return "", nil, 0
	}

	return strings.ToUpper(msg.Command), msg.Params, 0
}

func unwrapIncomingCommand(msg *irc.Message) (string, []string) {
	cmd, params, _ := unwrapIncomingCommandOffset(msg)

	return cmd, params
}

var loginTokenReplacer = strings.NewReplacer("\"", "", "'", "", "\\", "")

func isLoginToken(s string) bool {
	cleaned := utils.StripIRCFormatting(s)
	trimmed := strings.TrimSpace(cleaned)

	if strings.ContainsAny(trimmed, "\"'\\") {
		trimmed = loginTokenReplacer.Replace(trimmed)
	}

	return strings.EqualFold(trimmed, serviceCmdLogin)
}

func isSensitiveServiceTrailing(trailing string) bool {
	cleaned := utils.StripIRCFormatting(trailing)

	args, err := parseCommandString(cleaned)
	if err == nil && len(args) > 0 && isLoginToken(args[0]) {
		return true
	}

	fields := strings.Fields(cleaned)

	return len(fields) > 0 && isLoginToken(fields[0])
}

func hasWhitespacePrefix(p *irc.Prefix) bool {
	return p != nil && (strings.ContainsAny(p.Name, " \t") || strings.ContainsAny(p.User, " \t") || strings.ContainsAny(p.Host, " \t"))
}

func hasMalformedCommandPayload(msg *irc.Message) bool {
	if msg == nil {
		return false
	}

	if hasWhitespacePrefix(msg.Prefix) {
		return true
	}

	// A leading space or tab makes sorcix/irc store the entire line in Command
	// with empty Params/Trailing; treat any whitespace-containing Command as
	// sensitive so malformed PASS/PRIVMSG lines never leak in logs.
	if strings.ContainsAny(msg.Command, " \t") {
		return true
	}

	cmd, _ := unwrapIncomingCommand(msg)
	if cmd != "" {
		return false
	}

	if msg.Trailing != "" {
		return true
	}

	for _, p := range msg.Params {
		if p != "" {
			return true
		}
	}

	return false
}

func redactMalformedCommandMsg(msg *irc.Message) *irc.Message {
	if msg == nil {
		return nil
	}

	redacted := *msg

	if hasWhitespacePrefix(msg.Prefix) {
		prefixCopy := *msg.Prefix
		if strings.ContainsAny(prefixCopy.Name, " \t") {
			prefixCopy.Name = redactedParam
		}

		if strings.ContainsAny(prefixCopy.User, " \t") {
			prefixCopy.User = redactedParam
		}

		if strings.ContainsAny(prefixCopy.Host, " \t") {
			prefixCopy.Host = redactedParam
		}

		redacted.Prefix = &prefixCopy
		redacted.Command = redactedParam
	} else if strings.ContainsAny(msg.Command, " \t") {
		redacted.Command = redactedParam
	}

	if len(msg.Params) > 0 {
		newParams := make([]string, 0, len(msg.Params))
		for _, p := range msg.Params {
			if p != "" {
				newParams = append(newParams, redactedParam)
			}
		}

		redacted.Params = newParams
	}

	if msg.Trailing != "" {
		redacted.Trailing = redactedParam
	}

	return &redacted
}

func isSensitiveIncomingMsg(msg *irc.Message) bool {
	if hasMalformedCommandPayload(msg) {
		return true
	}

	cmd, params := unwrapIncomingCommand(msg)

	switch {
	case cmd == irc.PASS || cmd == cmdAuthenticate:
		return true
	case cmd == irc.PRIVMSG && len(params) > 0 && isServiceBot(params[0]):
		return isSensitiveServiceTrailing(msg.Trailing) || (len(params) > 1 && isLoginToken(params[1]))
	default:
		return false
	}
}

const (
	capServerTime         = "server-time"
	cmdAuthenticate       = "AUTHENTICATE"
	redactedParam         = "<redacted>"
	redactedLoginTrailing = "login [redacted]"
)

func redactIncomingMsg(msg *irc.Message) *irc.Message {
	if !isSensitiveIncomingMsg(msg) {
		return msg
	}

	if hasMalformedCommandPayload(msg) {
		return redactMalformedCommandMsg(msg)
	}

	cmd, params := unwrapIncomingCommand(msg)
	redacted := *msg
	hasTags := strings.HasPrefix(msg.Command, "@")

	if cmd == irc.PASS || cmd == cmdAuthenticate {
		if hasTags {
			redacted.Params = []string{cmd, redactedParam}
		} else {
			redacted.Params = []string{redactedParam}
		}

		redacted.Trailing = ""

		return &redacted
	}

	if len(params) > 0 {
		if hasTags {
			redacted.Params = []string{cmd, params[0]}
		} else {
			redacted.Params = []string{params[0]}
		}
	}

	redacted.Trailing = redactedLoginTrailing

	return &redacted
}

// incomingLogLine describes a message from the client for the log, without the credentials in it.
func incomingLogLine(msg *irc.Message) string {
	if hasMalformedCommandPayload(msg) {
		return "<- " + redactMalformedCommandMsg(msg).String()
	}

	cmd, params := unwrapIncomingCommand(msg)

	switch {
	case cmd == irc.PRIVMSG && len(params) > 0 && isServiceBot(params[0]) &&
		(isSensitiveServiceTrailing(msg.Trailing) || (len(params) > 1 && isLoginToken(params[1]))):
		return "<- PRIVMSG " + params[0] + " :login [redacted]"
	case cmd == irc.PASS:
		return "<- PASS [redacted]"
	case cmd == cmdAuthenticate:
		return "<- AUTHENTICATE [redacted]"
	default:
		return "<- " + msg.String()
	}
}

func (u *User) HasCapability(capability string) bool {
	if u == nil || u.userSession == nil {
		return false
	}

	if capability == capServerTime && (u.cfg == nil || !u.cfg.Current().ServerTime) {
		return false
	}

	u.capsMu.RLock()
	defer u.capsMu.RUnlock()

	if u.Caps == nil {
		return false
	}

	return u.Caps[capability]
}

func (u *User) createService(nick string, what string) {
	u.CreateUserFromInfo(
		&bridge.UserInfo{
			Nick:  nick,
			User:  nick,
			Real:  what,
			Host:  "service",
			Ghost: true,
		})
}

func (u *User) createLoginServices() {
	for _, svc := range loginServices {
		u.createService(svc, u.protocolServerName(svc)+" Service")
	}
}

func (u *User) pruneInactiveServices(active string) {
	srv, ok := u.Srv.(*server)
	if !ok {
		return
	}

	for _, svc := range loginServices {
		if svc != active {
			srv.removeService(svc)
		}
	}
}

// ShouldNotifyAway checks if the away cooldown has elapsed and returns
// whether to notify, the current timestamp, and the generation snapshot.
// A true result starts the cooldown so concurrent callers can't both notify.
func (u *User) ShouldNotifyAway(cooldownSec int64) (bool, int64, uint64) {
	u.awayNotifyMu.Lock()
	defer u.awayNotifyMu.Unlock()

	now := time.Now().Unix()
	if now-u.awayNotifiedAt < cooldownSec {
		return false, 0, 0
	}

	u.awayNotifiedAt = now

	return true, now, u.awayNotifiedGen
}

// awayGenCurrent reports whether no reset happened since the generation was snapshotted.
func (u *User) awayGenCurrent(gen uint64) bool {
	u.awayNotifyMu.Lock()
	defer u.awayNotifyMu.Unlock()

	return u.awayNotifiedGen == gen
}

// MarkAwayNotified records that an away notification was delivered if no reset
// occurred while the message was in-flight.
func (u *User) MarkAwayNotified(now int64, expectedGen uint64) {
	u.awayNotifyMu.Lock()
	defer u.awayNotifyMu.Unlock()

	if u.awayNotifiedGen == expectedGen {
		u.awayNotifiedAt = now
	}
}

// ResetAwayNotified clears the cooldown and bumps the generation counter so
// any stale in-flight sends are discarded.
func (u *User) ResetAwayNotified() {
	u.awayNotifyMu.Lock()
	defer u.awayNotifyMu.Unlock()

	u.awayNotifiedAt = 0
	u.awayNotifiedGen++
}

//nolint:gocyclo
func isSensitiveServiceMsg(msg *irc.Message) bool {
	if msg == nil || msg.Prefix == nil {
		return false
	}

	if msg.Command == irc.NOTICE {
		lower := strings.ToLower(strings.TrimSpace(msg.Trailing))

		return strings.Contains(lower, "sgnl://linkdevice") ||
			strings.Contains(lower, "link whatsapp device with qr:") ||
			strings.Contains(lower, "whatsapp pairing code:") ||
			strings.Contains(lower, "and enter code ")
	}

	if msg.Command != irc.PRIVMSG || msg.Host != "service" {
		return false
	}

	if msg.Name != serviceSlack && msg.Name != serviceMattermost && msg.Name != serviceMatrix && msg.Name != serviceMsTeams && msg.Name != serviceGoogleChat && msg.Name != serviceRocketChat && msg.Name != serviceSignal && msg.Name != serviceWhatsApp && msg.Name != serviceAlias {
		return false
	}

	lower := strings.ToLower(strings.TrimSpace(msg.Trailing))

	return (lower != "login ok" && !strings.HasPrefix(lower, "login ok ") && strings.HasPrefix(lower, "login ")) ||
		strings.HasPrefix(lower, "link ") ||
		strings.Contains(lower, "save this login password:") ||
		strings.Contains(lower, "token") ||
		strings.Contains(lower, "sapisid") ||
		strings.Contains(lower, "xoxp-") ||
		strings.Contains(lower, "xoxc-") ||
		strings.Contains(lower, "xoxd-")
}
