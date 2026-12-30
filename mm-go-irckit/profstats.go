package irckit

import (
	"fmt"
	"maps"
	"os"
	"runtime"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
)

// ProfilingSnapshot is a point-in-time cumulative snapshot of runtime,
// persistence, IRC, and per-bridge profiling counters.
type ProfilingSnapshot struct {
	PID           int                            `json:"pid"`
	StartedAt     time.Time                      `json:"started_at"`
	Timestamp     time.Time                      `json:"timestamp"`
	UptimeSeconds float64                        `json:"uptime_seconds"`
	Runtime       RuntimeStatsSnapshot           `json:"runtime"`
	Clients       int                            `json:"clients"`
	IRC           IRCStatsSnapshot               `json:"irc"`
	BoltDB        BoltDBStatsSnapshot            `json:"boltdb"`
	Bridges       map[string]BridgeStatsSnapshot `json:"bridges"`
}

// RuntimeStatsSnapshot captures lock-free Go runtime metrics and OS process stats.
type RuntimeStatsSnapshot struct {
	Goroutines      int     `json:"goroutines"`
	HeapLiveBytes   uint64  `json:"heap_live_bytes"`
	HeapObjects     uint64  `json:"heap_objects"`
	AllocBytesTotal uint64  `json:"alloc_bytes_total"`
	GCCycles        uint64  `json:"gc_cycles"`
	GCCPUSeconds    float64 `json:"gc_cpu_seconds"`
	RSSBytes        uint64  `json:"rss_bytes,omitempty"`
	OpenFDs         int     `json:"open_fds,omitempty"`
}

// IRCStatsSnapshot captures global IRC wire traffic and queue health.
type IRCStatsSnapshot struct {
	LinesSent       int64 `json:"lines_sent"`
	CommandsIn      int64 `json:"commands_in"`
	PrivmsgsIn      int64 `json:"privmsgs_in"`
	Keepalives      int64 `json:"keepalives,omitempty"`
	WriteQueuePeak  int64 `json:"write_queue_peak"`
	WriteQueueDrops int64 `json:"write_queue_drops"`
	CmdQueuePeak    int64 `json:"cmd_queue_peak"`
	CmdQueueDrops   int64 `json:"cmd_queue_drops"`
}

// BoltDBStatsSnapshot captures cumulative BoltDB flush counts and write errors.
type BoltDBStatsSnapshot struct {
	LastViewedFlushes     int64 `json:"last_viewed_flushes"`
	LastEventFlushes      int64 `json:"last_event_flushes"`
	ShortIDFlushes        int64 `json:"short_id_flushes"`
	RepliedThreadsFlushes int64 `json:"replied_threads_flushes"`
	Errors                int64 `json:"errors"`
}

// BridgeStatsSnapshot aggregates lifetime counters and live entity counts per bridge protocol.
type BridgeStatsSnapshot struct {
	Sessions      int                 `json:"sessions"`
	Events        EventCountsSnapshot `json:"events"`
	IRCLinesSent  int64               `json:"irc_lines_sent"`
	IRCCommandsIn int64               `json:"irc_commands_in"`
	IRCPrivmsgsIn int64               `json:"irc_privmsgs_in"`
	Reconnects    int64               `json:"reconnects"`
	LastReconnect *time.Time          `json:"last_reconnect,omitempty"`
	LastSync      *SyncStatsSnapshot  `json:"last_sync,omitempty"`
	Live          LiveStateSnapshot   `json:"live"`
}

// EventCountsSnapshot breaks down inbound bridge events and drops by category.
type EventCountsSnapshot struct {
	Total         int64 `json:"total"`
	Messages      int64 `json:"messages"`
	Replayed      int64 `json:"replayed"`
	Files         int64 `json:"files"`
	Reactions     int64 `json:"reactions"`
	Typing        int64 `json:"typing"`
	Status        int64 `json:"status"`
	UserUpdates   int64 `json:"user_updates"`
	ChannelEvents int64 `json:"channel_events"`
	Shed          int64 `json:"shed"`
	Deduped       int64 `json:"deduped"`
}

// SyncStatsSnapshot records the most recent login, channel sync, and user load timings.
type SyncStatsSnapshot struct {
	LoginMs        int64 `json:"login_ms,omitempty"`
	SyncMs         int64 `json:"sync_ms,omitempty"`
	UsersLoadMs    int64 `json:"users_load_ms,omitempty"`
	ChannelsTotal  int   `json:"channels_total,omitempty"`
	ChannelsSynced int   `json:"channels_synced,omitempty"`
	MsgsReplayed   int64 `json:"msgs_replayed,omitempty"`
}

// LiveStateSnapshot holds deterministic in-memory entity and cache counts.
type LiveStateSnapshot struct {
	Channels       int `json:"channels"`
	JoinedChannels int `json:"joined_channels"`
	GhostUsers     int `json:"ghost_users"`
	BridgeUsers    int `json:"bridge_users"`
	ShortIDs       int `json:"short_ids"`
	ReplayGates    int `json:"replay_gates"`
	MsgLast        int `json:"msg_last"`
	DMTopics       int `json:"dm_topics"`
}

type protocolCounters struct {
	proto string

	eventsTotal         atomic.Int64
	eventsMessages      atomic.Int64
	eventsReplayed      atomic.Int64
	eventsFiles         atomic.Int64
	eventsReactions     atomic.Int64
	eventsTyping        atomic.Int64
	eventsStatus        atomic.Int64
	eventsUserUpdates   atomic.Int64
	eventsChannelEvents atomic.Int64
	eventsShed          atomic.Int64
	eventsDeduped       atomic.Int64

	ircLinesSent  atomic.Int64
	ircCommandsIn atomic.Int64
	ircPrivmsgsIn atomic.Int64

	reconnects            atomic.Int64
	lastReconnectUnixNano atomic.Int64

	syncMu   sync.Mutex
	hasSync  bool
	lastSync SyncStatsSnapshot
}

type globalProfStats struct {
	startTime time.Time

	ircLinesSent    atomic.Int64
	ircCommandsIn   atomic.Int64
	ircPrivmsgsIn   atomic.Int64
	ircKeepalives   atomic.Int64
	writeQueuePeak  atomic.Int64
	writeQueueDrops atomic.Int64
	cmdQueuePeak    atomic.Int64
	cmdQueueDrops   atomic.Int64

	boltLastViewedFlushes atomic.Int64
	boltLastEventFlushes  atomic.Int64
	boltShortIDFlushes    atomic.Int64
	boltRepliedFlushes    atomic.Int64
	boltErrors            atomic.Int64

	protoMu sync.RWMutex
	protos  map[string]*protocolCounters

	sessionsMu sync.Mutex
	sessions   map[*User]struct{}
}

func newGlobalProfStats() *globalProfStats {
	return &globalProfStats{
		// Strip monotonic clock so UptimeSeconds includes system suspend/resume
		// wall-clock elapsed time, matching Timestamp and session uptimes.
		startTime: time.Now().Round(0),
		protos:    make(map[string]*protocolCounters),
		sessions:  make(map[*User]struct{}),
	}
}

var profStats = newGlobalProfStats()

func resetProfilingStats() {
	profStats.ircLinesSent.Store(0)
	profStats.ircCommandsIn.Store(0)
	profStats.ircPrivmsgsIn.Store(0)
	profStats.ircKeepalives.Store(0)
	profStats.writeQueuePeak.Store(0)
	profStats.writeQueueDrops.Store(0)
	profStats.cmdQueuePeak.Store(0)
	profStats.cmdQueueDrops.Store(0)

	profStats.boltLastViewedFlushes.Store(0)
	profStats.boltLastEventFlushes.Store(0)
	profStats.boltShortIDFlushes.Store(0)
	profStats.boltRepliedFlushes.Store(0)
	profStats.boltErrors.Store(0)

	profStats.protoMu.Lock()
	profStats.protos = make(map[string]*protocolCounters)
	profStats.protoMu.Unlock()

	profStats.sessionsMu.Lock()
	profStats.sessions = make(map[*User]struct{})
	profStats.sessionsMu.Unlock()
}

func (g *globalProfStats) protocol(proto string) *protocolCounters {
	if proto == "" {
		return nil
	}

	g.protoMu.RLock()
	pc := g.protos[proto]
	g.protoMu.RUnlock()

	if pc != nil {
		return pc
	}

	g.protoMu.Lock()
	defer g.protoMu.Unlock()

	if pc = g.protos[proto]; pc != nil {
		return pc
	}

	pc = &protocolCounters{proto: proto}
	g.protos[proto] = pc

	return pc
}

func registerProfSession(u *User) {
	if u == nil {
		return
	}

	profStats.sessionsMu.Lock()
	profStats.sessions[u] = struct{}{}
	profStats.sessionsMu.Unlock()
}

func unregisterProfSession(u *User) {
	if u == nil {
		return
	}

	profStats.sessionsMu.Lock()
	delete(profStats.sessions, u)
	profStats.sessionsMu.Unlock()
}

func updateAtomicMax(target *atomic.Int64, val int64) {
	for {
		cur := target.Load()
		if val <= cur {
			return
		}

		if target.CompareAndSwap(cur, val) {
			return
		}
	}
}

func recordWriteQueueDepth(depth int) {
	if depth > 0 {
		updateAtomicMax(&profStats.writeQueuePeak, int64(depth))
	}
}

func recordWriteQueueDrop() {
	profStats.writeQueueDrops.Add(1)
}

func recordCmdQueueDepth(depth int) {
	if depth > 0 {
		updateAtomicMax(&profStats.cmdQueuePeak, int64(depth))
	}
}

func recordCmdQueueDrop() {
	profStats.cmdQueueDrops.Add(1)
}

func recordBoltLastViewedFlush(err error) {
	profStats.boltLastViewedFlushes.Add(1)

	if err != nil {
		profStats.boltErrors.Add(1)
	}
}

func recordBoltLastEventFlush(err error) {
	profStats.boltLastEventFlushes.Add(1)

	if err != nil {
		profStats.boltErrors.Add(1)
	}
}

func recordBoltShortIDFlush(err error) {
	profStats.boltShortIDFlushes.Add(1)

	if err != nil {
		profStats.boltErrors.Add(1)
	}
}

func recordBoltRepliedThreadsFlush(err error) {
	profStats.boltRepliedFlushes.Add(1)

	if err != nil {
		profStats.boltErrors.Add(1)
	}
}

func (u *User) protoStatsFor(br bridge.Bridger) *protocolCounters {
	if u != nil && u.UserBridge != nil {
		if ps := u.protoStats.Load(); ps != nil && (br == nil || ps.proto == br.Protocol()) {
			return ps
		}
	}

	if br != nil {
		return profStats.protocol(br.Protocol())
	}

	return nil
}

func (u *User) recordBridgeEvent(br bridge.Bridger, event *bridge.Event) {
	if event == nil {
		return
	}

	ps := u.protoStatsFor(br)
	if ps == nil {
		return
	}

	ps.eventsTotal.Add(1)

	switch event.Data.(type) {
	case *bridge.ChannelMessageEvent, *bridge.DirectMessageEvent:
		ps.eventsMessages.Add(1)
	case *bridge.FileEvent:
		ps.eventsFiles.Add(1)
	case *bridge.ReactionAddEvent, *bridge.ReactionRemoveEvent:
		ps.eventsReactions.Add(1)
	case *bridge.TypingEvent:
		ps.eventsTyping.Add(1)
	case *bridge.StatusChangeEvent:
		ps.eventsStatus.Add(1)
	case *bridge.UserUpdateEvent:
		ps.eventsUserUpdates.Add(1)
	case *bridge.BannerChangeEvent, *bridge.ChannelTopicEvent,
		*bridge.ChannelAddEvent, *bridge.ChannelRemoveEvent,
		*bridge.ChannelInviteEvent, *bridge.ChannelCreateEvent,
		*bridge.ChannelDeleteEvent, *bridge.ChannelUpdateEvent:
		ps.eventsChannelEvents.Add(1)
	}
}

func (u *User) recordBridgeEventShed(br bridge.Bridger) {
	if ps := u.protoStatsFor(br); ps != nil {
		ps.eventsShed.Add(1)
	}
}

func (u *User) recordBridgeEventDeduped(br bridge.Bridger) {
	if ps := u.protoStatsFor(br); ps != nil {
		ps.eventsDeduped.Add(1)
	}
}

func (u *User) recordIRCLineSent(cmd string) {
	// Keepalive PONG replies are paired with inbound PING in ircKeepalives so
	// idle bridges stay quiet in irc_tx/irc_rx checkpoint deltas.
	if cmd == irc.PONG {
		return
	}

	profStats.ircLinesSent.Add(1)

	if u != nil && u.UserBridge != nil {
		if ps := u.protoStats.Load(); ps != nil {
			ps.ircLinesSent.Add(1)
		}
	}
}

func (u *User) recordIRCCommand(cmd string) {
	if cmd == irc.PING {
		profStats.ircKeepalives.Add(1)

		return
	}

	profStats.ircCommandsIn.Add(1)

	isPrivmsg := cmd == irc.PRIVMSG
	if isPrivmsg {
		profStats.ircPrivmsgsIn.Add(1)
	}

	if u != nil && u.UserBridge != nil {
		if ps := u.protoStats.Load(); ps != nil {
			ps.ircCommandsIn.Add(1)

			if isPrivmsg {
				ps.ircPrivmsgsIn.Add(1)
			}
		}
	}
}

func (u *User) recordLoginDuration(d time.Duration) {
	ps := u.protoStatsFor(u.currentBridge())
	if ps == nil {
		return
	}

	ps.syncMu.Lock()
	ps.hasSync = true
	ps.lastSync.LoginMs = d.Milliseconds()
	ps.syncMu.Unlock()
}

func (u *User) recordUsersLoadDuration(br bridge.Bridger, d time.Duration) {
	ps := u.protoStatsFor(br)
	if ps == nil {
		return
	}

	ps.syncMu.Lock()
	ps.hasSync = true
	ps.lastSync.UsersLoadMs = d.Milliseconds()
	ps.syncMu.Unlock()
}

func (u *User) recordChannelSync(br bridge.Bridger, stats *syncStats, duration time.Duration, replayedMsgs int64) {
	ps := u.protoStatsFor(br)
	if ps == nil {
		return
	}

	if replayedMsgs > 0 {
		ps.eventsReplayed.Add(replayedMsgs)
	}

	total := 0
	synced := 0

	if stats != nil {
		total = stats.totalChannels + stats.totalDMs
		synced = int(stats.syncedChannels.Load() + stats.syncedDMs.Load())
	}

	ps.syncMu.Lock()
	ps.hasSync = true
	ps.lastSync.SyncMs = duration.Milliseconds()
	ps.lastSync.ChannelsTotal = total
	ps.lastSync.ChannelsSynced = synced
	ps.lastSync.MsgsReplayed = replayedMsgs
	ps.syncMu.Unlock()
}

func (u *User) recordBridgeReconnect(ts time.Time) {
	ps := u.protoStatsFor(u.currentBridge())
	if ps == nil {
		return
	}

	ps.reconnects.Add(1)
	ps.lastReconnectUnixNano.Store(ts.UnixNano())
}

func (u *User) shortIDEntryCount() int {
	if u == nil || u.UserBridge == nil {
		return 0
	}

	u.shortIDMu.Lock()
	defer u.shortIDMu.Unlock()

	total := 0
	for _, ch := range u.shortIDs {
		total += len(ch.entries)
	}

	return total
}

func (u *User) replayGateCount() int {
	if u == nil || u.UserBridge == nil {
		return 0
	}

	u.pendingReplayMu.Lock()
	n := len(u.replayGates)
	u.pendingReplayMu.Unlock()

	return n
}

func (u *User) msgLastCount() int {
	if u == nil || u.UserBridge == nil {
		return 0
	}

	u.msgLastMutex.RLock()
	n := len(u.msgLast)
	u.msgLastMutex.RUnlock()

	return n
}

func (u *User) dmTopicCount() int {
	if u == nil || u.UserBridge == nil {
		return 0
	}

	u.dmTopicMu.RLock()
	n := len(u.dmTopicPushed)
	u.dmTopicMu.RUnlock()

	return n
}

func collectRuntimeStats() RuntimeStatsSnapshot {
	samples := [5]metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/heap/objects:objects"},
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
	}

	metrics.Read(samples[:])

	snap := RuntimeStatsSnapshot{
		Goroutines: runtime.NumGoroutine(),
	}

	if samples[0].Value.Kind() == metrics.KindUint64 {
		snap.HeapLiveBytes = samples[0].Value.Uint64()
	}

	if samples[1].Value.Kind() == metrics.KindUint64 {
		snap.HeapObjects = samples[1].Value.Uint64()
	}

	if samples[2].Value.Kind() == metrics.KindUint64 {
		snap.AllocBytesTotal = samples[2].Value.Uint64()
	}

	if samples[3].Value.Kind() == metrics.KindUint64 {
		snap.GCCycles = samples[3].Value.Uint64()
	}

	if samples[4].Value.Kind() == metrics.KindFloat64 {
		snap.GCCPUSeconds = samples[4].Value.Float64()
	}

	if runtime.GOOS == "linux" {
		snap.RSSBytes = readLinuxRSSBytes()
		snap.OpenFDs = readLinuxOpenFDs()
	}

	return snap
}

func readLinuxRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}

	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}

	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}

	pageSize := os.Getpagesize()
	if pageSize <= 0 {
		return 0
	}

	return pages * uint64(pageSize)
}

func readLinuxOpenFDs() int {
	f, err := os.Open("/proc/self/fd")
	if err != nil {
		return 0
	}

	defer func() {
		_ = f.Close()
	}()

	names, err := f.Readdirnames(-1)
	if err != nil {
		return 0
	}

	// Exclude the directory FD opened by os.Open itself.
	if len(names) > 0 {
		return len(names) - 1
	}

	return 0
}

func snapshotBridgeCounters() map[string]BridgeStatsSnapshot {
	profStats.protoMu.RLock()

	protoCopy := make(map[string]*protocolCounters, len(profStats.protos))
	maps.Copy(protoCopy, profStats.protos)

	profStats.protoMu.RUnlock()

	bridges := make(map[string]BridgeStatsSnapshot, len(protoCopy))

	for name, pc := range protoCopy {
		b := BridgeStatsSnapshot{
			Events: EventCountsSnapshot{
				Total:         pc.eventsTotal.Load(),
				Messages:      pc.eventsMessages.Load(),
				Replayed:      pc.eventsReplayed.Load(),
				Files:         pc.eventsFiles.Load(),
				Reactions:     pc.eventsReactions.Load(),
				Typing:        pc.eventsTyping.Load(),
				Status:        pc.eventsStatus.Load(),
				UserUpdates:   pc.eventsUserUpdates.Load(),
				ChannelEvents: pc.eventsChannelEvents.Load(),
				Shed:          pc.eventsShed.Load(),
				Deduped:       pc.eventsDeduped.Load(),
			},
			IRCLinesSent:  pc.ircLinesSent.Load(),
			IRCCommandsIn: pc.ircCommandsIn.Load(),
			IRCPrivmsgsIn: pc.ircPrivmsgsIn.Load(),
			Reconnects:    pc.reconnects.Load(),
		}

		if ts := pc.lastReconnectUnixNano.Load(); ts > 0 {
			t := time.Unix(0, ts)
			b.LastReconnect = &t
		}

		pc.syncMu.Lock()
		if pc.hasSync {
			syncCopy := pc.lastSync
			b.LastSync = &syncCopy
		}
		pc.syncMu.Unlock()

		bridges[name] = b
	}

	return bridges
}

func scrapeLiveSessions(bridges map[string]BridgeStatsSnapshot) {
	profStats.sessionsMu.Lock()

	sessions := make([]*User, 0, len(profStats.sessions))
	for u := range profStats.sessions {
		sessions = append(sessions, u)
	}

	profStats.sessionsMu.Unlock()

	for _, u := range sessions {
		if u == nil || u.UserBridge == nil {
			continue
		}

		br := u.currentBridge()
		if br == nil {
			continue
		}

		proto := br.Protocol()
		if proto == "" {
			continue
		}

		b := bridges[proto]
		b.Sessions++

		if u.Srv != nil {
			if srv, ok := u.Srv.(*server); ok {
				b.Live.Channels += srv.uniqueChannelCount()
			} else {
				b.Live.Channels += u.Srv.ChannelCount()
			}

			b.Live.GhostUsers += u.Srv.UserCount()
		}

		b.Live.JoinedChannels += u.NumChannels()
		b.Live.BridgeUsers += br.GetUserCount()
		b.Live.ShortIDs += u.shortIDEntryCount()
		b.Live.ReplayGates += u.replayGateCount()
		b.Live.MsgLast += u.msgLastCount()
		b.Live.DMTopics += u.dmTopicCount()

		bridges[proto] = b
	}
}

// CollectProfilingSnapshot captures a consistent point-in-time snapshot of all
// profiling counters, live session counts, and runtime/OS metrics.
func CollectProfilingSnapshot() ProfilingSnapshot {
	now := time.Now().UTC()
	startedAt := profStats.startTime.UTC()
	bridges := snapshotBridgeCounters()
	scrapeLiveSessions(bridges)

	return ProfilingSnapshot{
		PID:           os.Getpid(),
		StartedAt:     startedAt,
		Timestamp:     now,
		UptimeSeconds: max(now.Sub(startedAt).Seconds(), 0),
		Runtime:       collectRuntimeStats(),
		Clients:       int(activeClients.Load()),
		IRC: IRCStatsSnapshot{
			LinesSent:       profStats.ircLinesSent.Load(),
			CommandsIn:      profStats.ircCommandsIn.Load(),
			PrivmsgsIn:      profStats.ircPrivmsgsIn.Load(),
			Keepalives:      profStats.ircKeepalives.Load(),
			WriteQueuePeak:  profStats.writeQueuePeak.Load(),
			WriteQueueDrops: profStats.writeQueueDrops.Load(),
			CmdQueuePeak:    profStats.cmdQueuePeak.Load(),
			CmdQueueDrops:   profStats.cmdQueueDrops.Load(),
		},
		BoltDB: BoltDBStatsSnapshot{
			LastViewedFlushes:     profStats.boltLastViewedFlushes.Load(),
			LastEventFlushes:      profStats.boltLastEventFlushes.Load(),
			ShortIDFlushes:        profStats.boltShortIDFlushes.Load(),
			RepliedThreadsFlushes: profStats.boltRepliedFlushes.Load(),
			Errors:                profStats.boltErrors.Load(),
		},
		Bridges: bridges,
	}
}

func formatProfBytes(b uint64) string {
	const (
		kb = 1024.0
		mb = 1024.0 * 1024.0
		gb = 1024.0 * 1024.0 * 1024.0
	)

	switch {
	case b >= uint64(gb):
		return fmt.Sprintf("%.2fGB", float64(b)/gb)
	case b >= uint64(mb):
		return fmt.Sprintf("%.1fMB", float64(b)/mb)
	case b >= uint64(kb):
		return fmt.Sprintf("%.1fKB", float64(b)/kb)
	default:
		return fmt.Sprintf("%dB", b)
	}
}

func formatSignedProfBytes(cur, prev uint64) string {
	if cur >= prev {
		return "+" + formatProfBytes(cur-prev)
	}

	return "-" + formatProfBytes(prev-cur)
}

func deltaInt64(cur, prev int64) int64 {
	if cur > prev {
		return cur - prev
	}

	return 0
}

func deltaUint64(cur, prev uint64) uint64 {
	if cur > prev {
		return cur - prev
	}

	return 0
}

func formatBridgeDeltaLine(proto string, prevB, curB BridgeStatsSnapshot) (string, bool) {
	dTotal := deltaInt64(curB.Events.Total, prevB.Events.Total)
	dReplay := deltaInt64(curB.Events.Replayed, prevB.Events.Replayed)
	dTx := deltaInt64(curB.IRCLinesSent, prevB.IRCLinesSent)
	dRx := deltaInt64(curB.IRCCommandsIn, prevB.IRCCommandsIn)
	dReconn := deltaInt64(curB.Reconnects, prevB.Reconnects)

	hasActivity := dTotal > 0 || dReplay > 0 || dTx > 0 || dRx > 0 || dReconn > 0
	if !hasActivity {
		if curB.Sessions == 0 {
			return "", false
		}

		return fmt.Sprintf("  %s: idle (users=%d ch=%d)", proto, curB.Live.BridgeUsers, curB.Live.Channels), true
	}

	fields := [9]struct {
		label string
		delta int64
	}{
		{"msg", deltaInt64(curB.Events.Messages, prevB.Events.Messages)},
		{"file", deltaInt64(curB.Events.Files, prevB.Events.Files)},
		{"react", deltaInt64(curB.Events.Reactions, prevB.Events.Reactions)},
		{"typing", deltaInt64(curB.Events.Typing, prevB.Events.Typing)},
		{"status", deltaInt64(curB.Events.Status, prevB.Events.Status)},
		{"user", deltaInt64(curB.Events.UserUpdates, prevB.Events.UserUpdates)},
		{"ch_ev", deltaInt64(curB.Events.ChannelEvents, prevB.Events.ChannelEvents)},
		{"shed", deltaInt64(curB.Events.Shed, prevB.Events.Shed)},
		{"dedup", deltaInt64(curB.Events.Deduped, prevB.Events.Deduped)},
	}

	var breakdown []string

	for _, f := range fields {
		if f.delta > 0 {
			breakdown = append(breakdown, fmt.Sprintf("%s=+%d", f.label, f.delta))
		}
	}

	var line strings.Builder

	fmt.Fprintf(&line, "  %s: events=+%d", proto, dTotal)

	if len(breakdown) > 0 {
		fmt.Fprintf(&line, " (%s)", strings.Join(breakdown, ", "))
	}

	if dReplay > 0 {
		fmt.Fprintf(&line, " replay=+%d", dReplay)
	}

	fmt.Fprintf(&line, " irc_tx=+%d irc_rx=+%d", dTx, dRx)

	if dReconn > 0 {
		fmt.Fprintf(&line, " reconn=+%d", dReconn)
	}

	fmt.Fprintf(&line, " users=%d ch=%d", curB.Live.BridgeUsers, curB.Live.Channels)

	return line.String(), true
}

func formatProfilingHeader(b *strings.Builder, prev, cur ProfilingSnapshot) {
	windowStr := formatSessionDuration(max(cur.Timestamp.Sub(prev.Timestamp), 0))
	if windowStr == "" {
		windowStr = "0s"
	}

	uptimeStr := formatSessionDuration(time.Duration(cur.UptimeSeconds * float64(time.Second)))
	if uptimeStr == "" {
		uptimeStr = "0s"
	}

	boltCur := cur.BoltDB.LastViewedFlushes + cur.BoltDB.LastEventFlushes + cur.BoltDB.ShortIDFlushes + cur.BoltDB.RepliedThreadsFlushes
	boltPrev := prev.BoltDB.LastViewedFlushes + prev.BoltDB.LastEventFlushes + prev.BoltDB.ShortIDFlushes + prev.BoltDB.RepliedThreadsFlushes

	fmt.Fprintf(
		b,
		"profiling summary (last %s | uptime %s): goroutines=%d (%+d) heap=%s (%s)",
		windowStr,
		uptimeStr,
		cur.Runtime.Goroutines,
		cur.Runtime.Goroutines-prev.Runtime.Goroutines,
		formatProfBytes(cur.Runtime.HeapLiveBytes),
		formatSignedProfBytes(cur.Runtime.HeapLiveBytes, prev.Runtime.HeapLiveBytes),
	)

	if cur.Runtime.RSSBytes > 0 {
		fmt.Fprintf(b, " rss=%s (%s)", formatProfBytes(cur.Runtime.RSSBytes), formatSignedProfBytes(cur.Runtime.RSSBytes, prev.Runtime.RSSBytes))
	}

	fmt.Fprintf(
		b,
		" alloc=+%s gc=+%d",
		formatProfBytes(deltaUint64(cur.Runtime.AllocBytesTotal, prev.Runtime.AllocBytesTotal)),
		deltaUint64(cur.Runtime.GCCycles, prev.Runtime.GCCycles),
	)

	if cur.Runtime.OpenFDs > 0 {
		fmt.Fprintf(b, " fds=%d", cur.Runtime.OpenFDs)
	}

	fmt.Fprintf(
		b,
		" clients=%d irc_tx=+%d irc_rx=+%d boltdb=+%d",
		cur.Clients,
		deltaInt64(cur.IRC.LinesSent, prev.IRC.LinesSent),
		deltaInt64(cur.IRC.CommandsIn, prev.IRC.CommandsIn),
		deltaInt64(boltCur, boltPrev),
	)

	if d := deltaInt64(cur.IRC.WriteQueueDrops, prev.IRC.WriteQueueDrops); d > 0 {
		fmt.Fprintf(b, " tx_drops=+%d", d)
	}

	if d := deltaInt64(cur.IRC.CmdQueueDrops, prev.IRC.CmdQueueDrops); d > 0 {
		fmt.Fprintf(b, " cmd_drops=+%d", d)
	}

	if d := deltaInt64(cur.BoltDB.Errors, prev.BoltDB.Errors); d > 0 {
		fmt.Fprintf(b, " boltdb_err=+%d", d)
	}
}

// FormatProfilingSummary formats a human-readable checkpoint delta between prev and cur.
func FormatProfilingSummary(prev, cur ProfilingSnapshot) string {
	var b strings.Builder

	formatProfilingHeader(&b, prev, cur)

	protos := make([]string, 0, len(cur.Bridges))
	for proto := range cur.Bridges {
		protos = append(protos, proto)
	}

	sort.Strings(protos)

	for _, proto := range protos {
		line, ok := formatBridgeDeltaLine(proto, prev.Bridges[proto], cur.Bridges[proto])
		if !ok {
			continue
		}

		b.WriteByte('\n')
		b.WriteString(line)
	}

	return b.String()
}
