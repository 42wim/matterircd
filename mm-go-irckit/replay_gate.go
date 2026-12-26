package irckit

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/42wim/matterircd/bridge"
)

const (
	maxReplayHoldPerChannel = 256
	maxReplayDedupIDs       = 2048
)

var replayDedupTTL = 30 * time.Second

type replayDedupState struct {
	msgIDs    map[string]struct{}
	msgOrder  []string
	msgHead   int
	fileKeys  map[string]struct{}
	fileOrder []string
	fileHead  int
}

func (d *replayDedupState) empty() bool {
	return d == nil || (len(d.msgIDs) == 0 && len(d.fileKeys) == 0)
}

func (d *replayDedupState) clone() *replayDedupState {
	if d == nil {
		return nil
	}

	return &replayDedupState{
		msgIDs:    maps.Clone(d.msgIDs),
		msgOrder:  slices.Clone(d.msgOrder),
		msgHead:   d.msgHead,
		fileKeys:  maps.Clone(d.fileKeys),
		fileOrder: slices.Clone(d.fileOrder),
		fileHead:  d.fileHead,
	}
}

func (d *replayDedupState) record(msgID string, files []*bridge.File) {
	if msgID == "" {
		return
	}

	if d.msgIDs == nil {
		d.msgIDs = make(map[string]struct{})
	}

	recordBoundedID(d.msgIDs, &d.msgOrder, &d.msgHead, msgID, maxReplayDedupIDs)

	if len(files) == 0 {
		return
	}

	if d.fileKeys == nil {
		d.fileKeys = make(map[string]struct{})
	}

	for _, f := range files {
		if f == nil {
			continue
		}

		recordBoundedID(d.fileKeys, &d.fileOrder, &d.fileHead, replayFileKey(msgID, f), maxReplayDedupIDs)
	}
}

func recordBoundedID(set map[string]struct{}, order *[]string, head *int, key string, limit int) {
	if key == "" {
		return
	}

	if _, exists := set[key]; exists {
		return
	}

	if len(*order) >= limit {
		oldest := (*order)[*head]
		delete(set, oldest)

		(*order)[*head] = key
		*head = (*head + 1) % limit
	} else {
		*order = append(*order, key)
	}

	set[key] = struct{}{}
}

func replayFileKey(msgID string, f *bridge.File) string {
	return msgID + "\x00" + cmp.Or(f.URL, f.Name)
}

func (d *replayDedupState) filterEvent(event *bridge.Event) (*bridge.Event, bool) {
	if event == nil || d.empty() {
		return event, event != nil
	}

	switch e := event.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if isNewPostEvent(e.Event) && e.MessageID != "" {
			if _, dup := d.msgIDs[e.MessageID]; dup {
				return nil, false
			}
		}
	case *bridge.DirectMessageEvent:
		if isNewPostEvent(e.Event) && e.MessageID != "" {
			if _, dup := d.msgIDs[e.MessageID]; dup {
				return nil, false
			}
		}
	case *bridge.FileEvent:
		return d.filterFileEvent(event, e)
	}

	return event, true
}

func (d *replayDedupState) filterFileEvent(event *bridge.Event, fe *bridge.FileEvent) (*bridge.Event, bool) {
	if fe.MessageID == "" || len(d.fileKeys) == 0 || len(fe.Files) == 0 {
		return event, true
	}

	var kept []*bridge.File

	for i, f := range fe.Files {
		if f != nil {
			if _, dup := d.fileKeys[replayFileKey(fe.MessageID, f)]; dup {
				if kept == nil {
					kept = make([]*bridge.File, 0, len(fe.Files)-1)
					kept = append(kept, fe.Files[:i]...)
				}

				continue
			}
		}

		if kept != nil {
			kept = append(kept, f)
		}
	}

	if kept == nil {
		return event, true
	}

	if len(kept) == 0 {
		return nil, false
	}

	cp := *fe
	cp.Files = kept

	evCopy := *event
	evCopy.Data = &cp

	return &evCopy, true
}

type replayPostDrain struct {
	updateLastViewed bool
	saveLastViewed   bool
	recoverySince    int64
	failRev          uint64
	trimStaleHeld    bool
	staleEpoch       uint64
}

type replayGate struct {
	held                     []*bridge.Event
	staleHeld                int
	staleEpoch               uint64
	dedup                    *replayDedupState
	dedupUntil               time.Time
	replaying                bool
	replayDone               chan struct{}
	drainingHeld             bool
	replayFailed             bool
	failedSince              int64
	failRev                  uint64
	postDrain                *replayPostDrain
	deferredLastViewedTS     int64
	deferredAutoView         bool
	deferredAutoViewCanceled bool
	pendingIdleDelete        bool
}

type replayBatch struct {
	channelID     string
	gen           uint64
	dispatchToken uint64
	held          []*bridge.Event
	heldDedup     *replayDedupState
	liveDedup     *replayDedupState
	postDrain     *replayPostDrain
}

func (u *User) currentReplayGen() uint64 {
	u.pendingReplayMu.Lock()
	gen := u.replayGen
	u.pendingReplayMu.Unlock()

	return gen
}

func (u *User) resetReplayState() {
	u.pendingReplayMu.Lock()

	u.replayGen++

	u.dispatchingCh = ""

	if u.dispatchDone != nil {
		close(u.dispatchDone)
		u.dispatchDone = nil
	}

	for _, gate := range u.replayGates {
		if gate != nil && gate.replayDone != nil {
			close(gate.replayDone)
			gate.replayDone = nil
		}
	}

	clear(u.pendingReplay)
	clear(u.savedSinceSnap)
	clear(u.replayGates)
	clear(u.replayReady)

	u.pendingReplayMu.Unlock()
}

func (u *User) ensureReplayGateLocked(channelID string) *replayGate {
	if u.replayGates == nil {
		u.replayGates = make(map[string]*replayGate)
	}

	gate := u.replayGates[channelID]
	if gate == nil {
		gate = &replayGate{}
		u.replayGates[channelID] = gate
	}

	return gate
}

func (u *User) resetReplayGateLocked(channelID string) {
	gate := u.replayGates[channelID]
	if gate == nil {
		u.replayGates[channelID] = &replayGate{}
	} else {
		// Always clone dedup into a fresh map so any immutable snapshot already
		// handed to handleEventChan is never mutated concurrently. Preserve
		// unexpired IDs (or IDs for an undrained held batch) across replay cycles.
		hasUnexpired := !gate.dedup.empty() && !gate.dedupUntil.IsZero() && time.Now().Before(gate.dedupUntil)
		if !gate.dedup.empty() && (len(gate.held) > 0 || hasUnexpired) {
			gate.dedup = gate.dedup.clone()
		} else {
			gate.dedup = nil
		}

		gate.dedupUntil = time.Time{}
		gate.postDrain = nil
		gate.deferredLastViewedTS = 0
		gate.deferredAutoView = false
		gate.deferredAutoViewCanceled = false
		gate.pendingIdleDelete = false

		if u.dispatchingCh != channelID {
			gate.drainingHeld = false
		}

		u.markStaleHeldLocked(gate)
	}

	delete(u.replayReady, channelID)
}

func (u *User) markStaleHeldLocked(gate *replayGate) {
	if gate == nil || len(gate.held) == 0 {
		return
	}

	gate.staleHeld = max(gate.staleHeld, len(gate.held))
	gate.staleEpoch++
}

func (u *User) beginChannelDispatchLocked(channelID string) uint64 {
	if u.dispatchDone != nil {
		close(u.dispatchDone)
		u.dispatchDone = nil
	}

	u.dispatchToken++
	u.dispatchingCh = channelID

	return u.dispatchToken
}

func (u *User) endChannelDispatch(token uint64) {
	var (
		deferDelete bool
		channelID   string
		gen         uint64
		failRev     uint64
	)

	u.pendingReplayMu.Lock()

	if u.dispatchToken != token {
		u.pendingReplayMu.Unlock()

		return
	}

	channelID = u.dispatchingCh
	done := u.dispatchDone
	u.dispatchingCh = ""
	u.dispatchDone = nil

	if gate := u.replayGates[channelID]; gate != nil && gate.pendingIdleDelete {
		gate.pendingIdleDelete = false

		if u.pendingReplay[channelID] == 0 && !gate.drainingHeld && len(gate.held) == 0 && gate.replayFailed {
			deferDelete = true
			gen = u.replayGen
			failRev = gate.failRev
		}
	}

	u.pendingReplayMu.Unlock()

	if done != nil {
		close(done)
	}

	if deferDelete {
		u.scheduleIdleReplayGateDelete(channelID, gen, failRev)
	}
}

func (u *User) waitChannelDispatchIdle(ctx context.Context, channelID string) bool {
	if channelID == "" {
		return true
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	u.pendingReplayMu.Lock()

	for u.dispatchingCh == channelID {
		if u.dispatchDone == nil {
			u.dispatchDone = make(chan struct{})
		}

		done := u.dispatchDone
		u.pendingReplayMu.Unlock()

		select {
		case <-done:
		case <-ctxDone:
			return false
		}

		u.pendingReplayMu.Lock()
	}

	u.pendingReplayMu.Unlock()

	return ctx == nil || ctx.Err() == nil
}

func (u *User) beginChannelReplay(ctx context.Context, gen uint64, channelID string) (uint64, bool) {
	if channelID == "" {
		return 0, true
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	u.pendingReplayMu.Lock()

	for gen == u.replayGen {
		gate := u.replayGates[channelID]
		if gate == nil || !gate.replaying {
			break
		}

		if gate.replayDone == nil {
			gate.replayDone = make(chan struct{})
		}

		done := gate.replayDone
		u.pendingReplayMu.Unlock()

		select {
		case <-done:
		case <-ctxDone:
			return 0, false
		}

		u.pendingReplayMu.Lock()
	}

	if gen != u.replayGen || (ctx != nil && ctx.Err() != nil) {
		u.pendingReplayMu.Unlock()

		return 0, false
	}

	gate := u.ensureReplayGateLocked(channelID)
	gate.replaying = true
	staleEpoch := gate.staleEpoch
	u.pendingReplayMu.Unlock()

	return staleEpoch, true
}

func (u *User) endChannelReplay(gen uint64, channelID string) {
	if channelID == "" {
		return
	}

	u.pendingReplayMu.Lock()

	if gen != u.replayGen {
		u.pendingReplayMu.Unlock()

		return
	}

	var done chan struct{}

	if gate := u.replayGates[channelID]; gate != nil {
		gate.replaying = false
		done = gate.replayDone
		gate.replayDone = nil

		if u.canDeleteReplayGateLocked(channelID, gate) {
			delete(u.replayGates, channelID)
		}
	}

	u.pendingReplayMu.Unlock()

	if done != nil {
		close(done)
	}
}

func (u *User) isReplayCursorProtected(channelID string) bool {
	if channelID == "" {
		return false
	}

	u.pendingReplayMu.Lock()
	defer u.pendingReplayMu.Unlock()

	if u.pendingReplay[channelID] > 0 {
		return true
	}

	if gate := u.replayGates[channelID]; gate != nil {
		return gate.drainingHeld || gate.replayFailed
	}

	return false
}

func (u *User) protectOrDeferReplayCursor(channelID string, ts int64, autoView bool) bool {
	if channelID == "" {
		return false
	}

	u.pendingReplayMu.Lock()
	defer u.pendingReplayMu.Unlock()

	if u.pendingReplay[channelID] > 0 {
		return true
	}

	gate := u.replayGates[channelID]
	if gate == nil {
		return false
	}

	if gate.replayFailed {
		return true
	}

	if gate.drainingHeld {
		if ts > 0 {
			gate.deferredLastViewedTS = max(gate.deferredLastViewedTS, ts)
		}

		if autoView && !gate.deferredAutoViewCanceled {
			gate.deferredAutoView = true
		}

		return true
	}

	return false
}

func (u *User) cancelDeferredAutoView(channelID string) {
	if channelID == "" {
		return
	}

	u.pendingReplayMu.Lock()
	if gate := u.replayGates[channelID]; gate != nil && gate.drainingHeld {
		gate.deferredAutoView = false
		gate.deferredAutoViewCanceled = true
	}
	u.pendingReplayMu.Unlock()
}

func (u *User) restoreDeferredAutoView(channelID string) {
	if channelID == "" {
		return
	}

	u.pendingReplayMu.Lock()
	if gate := u.replayGates[channelID]; gate != nil && gate.drainingHeld {
		gate.deferredAutoViewCanceled = false
	}
	u.pendingReplayMu.Unlock()
}

func (u *User) deleteIdleReplayGateIfUnchanged(channelID string, gen, failRev uint64) {
	u.pendingReplayMu.Lock()
	defer u.pendingReplayMu.Unlock()

	if gen != u.replayGen || u.pendingReplay[channelID] > 0 {
		return
	}

	gate := u.replayGates[channelID]
	if gate == nil || (!gate.replaying && !gate.drainingHeld && len(gate.held) == 0 && gate.failRev == failRev) {
		delete(u.replayGates, channelID)
		delete(u.replayReady, channelID)
	}
}

func (u *User) scheduleIdleReplayGateDelete(channelID string, gen, failRev uint64) {
	u.afterOutboundFlushForSession(u.writeSessionGen.Load(), func(err error) {
		if err != nil {
			return
		}

		u.deleteIdleReplayGateIfUnchanged(channelID, gen, failRev)
	})
}

func (u *User) clearChannelReplayGate(channelID string) {
	if channelID == "" {
		return
	}

	u.pendingReplayMu.Lock()

	if u.pendingReplay[channelID] > 0 {
		u.pendingReplayMu.Unlock()

		return
	}

	gate := u.replayGates[channelID]
	if gate != nil && (gate.replaying || gate.drainingHeld || len(gate.held) > 0) {
		u.pendingReplayMu.Unlock()

		return
	}

	if gate == nil || !gate.replayFailed {
		delete(u.replayGates, channelID)
		delete(u.replayReady, channelID)
		u.pendingReplayMu.Unlock()

		return
	}

	if u.dispatchingCh == channelID {
		// Wait for the active channel dispatch to finish queuing its
		// outbound callbacks before scheduling the cleanup barrier.
		gate.pendingIdleDelete = true
		u.pendingReplayMu.Unlock()

		return
	}

	// Defer deleting an idle failed gate until preceding queued
	// outbound callbacks have run so they stay cursor-protected.
	gen := u.replayGen
	failRev := gate.failRev
	u.pendingReplayMu.Unlock()

	u.scheduleIdleReplayGateDelete(channelID, gen, failRev)
}

func (u *User) latchReplayFailureLocked(gate *replayGate, failedSince int64) {
	u.replayFailSeq++
	gate.failRev = u.replayFailSeq

	if !gate.replayFailed {
		gate.replayFailed = true
		gate.failedSince = max(failedSince, 0)

		return
	}

	if failedSince <= 0 || gate.failedSince <= 0 {
		gate.failedSince = 0
	} else if failedSince < gate.failedSince {
		gate.failedSince = failedSince
	}
}

func (u *User) applyReplayOutcomeLocked(gate *replayGate, replayFailed bool, failedSince int64, postDrain *replayPostDrain) {
	if replayFailed {
		gate.postDrain = nil
		u.latchReplayFailureLocked(gate, failedSince)

		return
	}

	if postDrain != nil && gate.replayFailed {
		// Only a completed replay whose failure revision is unchanged since before the
		// fetch and whose recoverySince covers the failed lower bound clears protection.
		if gate.failRev == postDrain.failRev && gate.failedSince > 0 && postDrain.recoverySince > 0 && postDrain.recoverySince <= gate.failedSince {
			gate.replayFailed = false
			gate.failedSince = 0
		}
	}
}

func isPreservedChannelLifecycleEvent(event *bridge.Event) bool {
	if event == nil {
		return false
	}

	switch e := event.Data.(type) {
	case *bridge.ChannelUpdateEvent, *bridge.ChannelDeleteEvent,
		*bridge.ChannelCreateEvent, *bridge.ChannelTopicEvent, *bridge.ChannelInviteEvent:
		return true
	case *bridge.ChannelRemoveEvent:
		for _, rm := range e.Removed {
			if rm != nil && rm.Me {
				return true
			}
		}

		return false
	default:
		return false
	}
}

func trimStaleHeldLocked(gate *replayGate, replayFailed bool, postDrain *replayPostDrain) {
	if replayFailed || gate.replayFailed || postDrain == nil || !postDrain.trimStaleHeld || gate.staleHeld <= 0 || postDrain.staleEpoch != gate.staleEpoch {
		return
	}

	drop := min(gate.staleHeld, len(gate.held))
	kept := 0

	for i := range drop {
		if isPreservedChannelLifecycleEvent(gate.held[i]) {
			gate.held[kept] = gate.held[i]
			kept++
		}
	}

	if kept > 0 {
		remaining := copy(gate.held[kept:], gate.held[drop:])
		newLen := kept + remaining
		clear(gate.held[newLen:])
		gate.held = gate.held[:newLen]
	} else {
		clear(gate.held[:drop])
		gate.held = gate.held[drop:]
	}

	gate.staleHeld = 0

	if len(gate.held) == 0 {
		gate.held = nil
	}
}

func (u *User) releaseReplayGateLocked(channelID string, replayFailed bool, failedSince int64, postDrain *replayPostDrain) (bool, bool) {
	gate := u.replayGates[channelID]
	if gate == nil {
		if !replayFailed {
			return false, postDrain != nil
		}

		gate = u.ensureReplayGateLocked(channelID)
	}

	u.applyReplayOutcomeLocked(gate, replayFailed, failedSince, postDrain)

	if !gate.dedup.empty() {
		gate.dedupUntil = time.Now().Add(replayDedupTTL)
	}

	trimStaleHeldLocked(gate, replayFailed, postDrain)

	if len(gate.held) > 0 {
		gate.drainingHeld = true
		if !replayFailed && !gate.replayFailed && postDrain != nil {
			gate.postDrain = postDrain
		}

		if u.replayReady == nil {
			u.replayReady = make(map[string]struct{})
		}

		u.replayReady[channelID] = struct{}{}

		return true, false
	}

	saveNow := !replayFailed && !gate.replayFailed && !gate.drainingHeld && postDrain != nil

	if u.canDeleteReplayGateLocked(channelID, gate) {
		delete(u.replayGates, channelID)
	}

	return false, saveNow
}

func (u *User) clearPendingReplay(channelID string) {
	u.finishPendingReplay(u.currentReplayGen(), channelID, false, 0, nil)
}

// finishPendingReplay releases a channel's pending replay refcount for gen.
// It returns true only when this call completed the final active replay for the
// current session without failure and without held events awaiting drain,
// meaning the caller may immediately advance read/saved cursors.
func (u *User) finishPendingReplay(gen uint64, channelID string, replayFailed bool, failedSince int64, postDrain *replayPostDrain) bool {
	if channelID == "" {
		return false
	}

	u.pendingReplayMu.Lock()

	if gen != u.replayGen {
		u.pendingReplayMu.Unlock()

		return false
	}

	if count := u.pendingReplay[channelID]; count > 1 {
		if replayFailed {
			gate := u.ensureReplayGateLocked(channelID)
			u.applyReplayOutcomeLocked(gate, true, failedSince, nil)
		}

		u.pendingReplay[channelID] = count - 1
		u.pendingReplayMu.Unlock()

		return false
	}

	delete(u.pendingReplay, channelID)
	delete(u.savedSinceSnap, channelID)
	wake, saveNow := u.releaseReplayGateLocked(channelID, replayFailed, failedSince, postDrain)

	u.pendingReplayMu.Unlock()

	if wake && u.replayWakeCh != nil {
		select {
		case u.replayWakeCh <- struct{}{}:
		default:
		}
	}

	return saveNow
}

func (u *User) canDeleteReplayGateLocked(channelID string, gate *replayGate) bool {
	if u.pendingReplay[channelID] > 0 || len(gate.held) > 0 || gate.drainingHeld || gate.replayFailed || gate.replaying {
		return false
	}

	return gate.dedup.empty() || (!gate.dedupUntil.IsZero() && time.Now().After(gate.dedupUntil))
}

func (u *User) finishHeldDrain(channelID string, gen uint64, completed, drainFailed bool, failedSince int64, postDrain *replayPostDrain) {
	var (
		deferredTS       int64
		deferredAutoView bool
		autoViewCanceled bool
	)

	u.pendingReplayMu.Lock()

	if gen != u.replayGen {
		u.pendingReplayMu.Unlock()

		return
	}

	gate := u.replayGates[channelID]
	if drainFailed {
		gate = u.ensureReplayGateLocked(channelID)
		u.latchReplayFailureLocked(gate, failedSince)
	}

	if gate != nil {
		if completed && !gate.replayFailed {
			deferredTS = gate.deferredLastViewedTS
			deferredAutoView = gate.deferredAutoView && !gate.deferredAutoViewCanceled
			autoViewCanceled = gate.deferredAutoViewCanceled
		}

		gate.deferredLastViewedTS = 0
		gate.deferredAutoView = false
		gate.deferredAutoViewCanceled = false
		gate.pendingIdleDelete = false
		gate.drainingHeld = len(gate.held) > 0 && u.pendingReplay[channelID] == 0

		if u.canDeleteReplayGateLocked(channelID, gate) {
			delete(u.replayGates, channelID)
		}
	}

	u.pendingReplayMu.Unlock()

	if !completed || drainFailed {
		return
	}

	u.applyPostDrainCursor(channelID, postDrain, deferredTS, deferredAutoView, autoViewCanceled)
}

func (u *User) applyPostDrainCursor(channelID string, postDrain *replayPostDrain, deferredTS int64, deferredAutoView, autoViewCanceled bool) {
	if deferredAutoView {
		if br := u.currentBridge(); br != nil && u.replayHidesHistory(br, channelID) {
			deferredAutoView = false
		}
	}

	if !autoViewCanceled && (deferredAutoView || (postDrain != nil && postDrain.updateLastViewed)) {
		u.updateLastViewed(channelID)
	}

	if postDrain != nil && postDrain.saveLastViewed {
		u.saveLastViewedAt(channelID, max(time.Now().UnixMilli(), deferredTS))

		return
	}

	if deferredTS > 0 {
		u.saveLastViewedAt(channelID, deferredTS)
	}
}

func (u *User) replayFailureState(channelID string) (uint64, uint64, bool) {
	u.pendingReplayMu.Lock()
	defer u.pendingReplayMu.Unlock()

	gate := u.replayGates[channelID]
	if gate == nil {
		return u.replayGen, 0, false
	}

	return u.replayGen, gate.failRev, gate.replayFailed
}

func (u *User) hasReplayFailure(channelID string) bool {
	_, _, failed := u.replayFailureState(channelID)
	return failed
}

func (u *User) clearReplayFailureIfCovered(gen uint64, channelID string, replayedSince int64, expectedFailRev uint64) {
	if channelID == "" || replayedSince <= 0 {
		return
	}

	u.pendingReplayMu.Lock()
	defer u.pendingReplayMu.Unlock()

	if gen != u.replayGen {
		return
	}

	gate := u.replayGates[channelID]
	if gate == nil || !gate.replayFailed {
		return
	}

	// Keep protection if a new failure occurred since the replay started, the recovery
	// boundary is unknown, or the manual replay started after the failed boundary.
	if gate.failRev != expectedFailRev || gate.failedSince <= 0 || replayedSince > gate.failedSince {
		return
	}

	gate.replayFailed = false
	gate.failedSince = 0

	if u.canDeleteReplayGateLocked(channelID, gate) {
		delete(u.replayGates, channelID)
	}
}

func (u *User) recordReplayedID(gen uint64, channelID, msgID string, files []*bridge.File) {
	if channelID == "" || msgID == "" {
		return
	}

	u.pendingReplayMu.Lock()
	defer u.pendingReplayMu.Unlock()

	if gen != u.replayGen || u.pendingReplay[channelID] <= 0 {
		return
	}

	gate := u.replayGates[channelID]
	if gate == nil {
		return
	}

	if gate.dedup == nil {
		gate.dedup = &replayDedupState{}
	}

	gate.dedup.record(msgID, files)
}

func isReplayableHistoryEvent(event *bridge.Event) bool {
	if event == nil {
		return false
	}

	var eventType string

	switch e := event.Data.(type) {
	case *bridge.ChannelMessageEvent:
		eventType = e.Event
	case *bridge.DirectMessageEvent:
		eventType = e.Event
	case *bridge.FileEvent:
		return true
	default:
		return false
	}

	return !strings.HasPrefix(eventType, "post_") && eventType != eventReaction
}

func (u *User) checkReplayGate(channelID string, event *bridge.Event) (replayBatch, bool) {
	u.pendingReplayMu.Lock()

	if u.pendingReplay[channelID] > 0 {
		gate := u.ensureReplayGateLocked(channelID)
		if len(gate.held) < maxReplayHoldPerChannel || (!isReplayableHistoryEvent(event) && len(gate.held) < maxReplayHoldPerChannel*2) {
			gate.held = append(gate.held, event)
			u.pendingReplayMu.Unlock()

			return replayBatch{}, true
		}

		// Never block handleEventChan's shared dispatcher on a single saturated channel:
		// latch cursor protection at this replayable event's exclusive lower bound so a
		// later unfiltered replay or manual REPLAY recovers the overflowed tail.
		gate.postDrain = nil
		u.latchReplayFailureLocked(gate, eventFailureSince(event))
		u.pendingReplayMu.Unlock()

		return replayBatch{}, true
	}

	batch := u.takeReplayBatchLocked(channelID)
	batch.dispatchToken = u.beginChannelDispatchLocked(channelID)
	u.pendingReplayMu.Unlock()

	return batch, false
}

func (u *User) popReadyReplayQueue() (replayBatch, bool) {
	u.pendingReplayMu.Lock()

	for channelID := range u.replayReady {
		delete(u.replayReady, channelID)

		if u.pendingReplay[channelID] > 0 {
			continue
		}

		gate := u.replayGates[channelID]
		if gate == nil || len(gate.held) == 0 {
			if gate != nil && !gate.replayFailed && !gate.replaying && gate.dedup.empty() {
				delete(u.replayGates, channelID)
			}

			continue
		}

		batch := u.takeReplayBatchLocked(channelID)
		batch.dispatchToken = u.beginChannelDispatchLocked(channelID)
		u.pendingReplayMu.Unlock()

		return batch, true
	}

	u.pendingReplayMu.Unlock()

	return replayBatch{}, false
}

func (u *User) takeReplayBatchLocked(channelID string) replayBatch {
	batch := replayBatch{
		channelID: channelID,
		gen:       u.replayGen,
	}

	gate := u.replayGates[channelID]
	if gate == nil {
		return batch
	}

	batch.held = gate.held
	gate.held = nil
	gate.staleHeld = 0
	batch.postDrain = gate.postDrain
	gate.postDrain = nil

	delete(u.replayReady, channelID)

	expired := !gate.dedupUntil.IsZero() && time.Now().After(gate.dedupUntil)
	// Always retain the dedup snapshot for the held batch even if TTL elapsed
	// before draining, while expiring it for subsequent live arrivals.
	if len(batch.held) > 0 {
		batch.heldDedup = gate.dedup
	}

	if !expired {
		batch.liveDedup = gate.dedup
	} else {
		gate.dedup = nil
	}

	if !gate.replaying && !gate.drainingHeld && !gate.replayFailed && (gate.dedup.empty() || expired) {
		delete(u.replayGates, channelID)
	}

	return batch
}

func (u *User) pruneExpiredReplayDedup() {
	now := time.Now()

	u.pendingReplayMu.Lock()
	defer u.pendingReplayMu.Unlock()

	for channelID, gate := range u.replayGates {
		if u.pendingReplay[channelID] > 0 || len(gate.held) > 0 || gate.drainingHeld || gate.replaying {
			continue
		}

		if !gate.dedupUntil.IsZero() && now.After(gate.dedupUntil) {
			gate.dedup = nil
		}

		if gate.dedup.empty() && !gate.replayFailed {
			delete(u.replayGates, channelID)
		}
	}
}

func replayGateChannelID(event *bridge.Event) string {
	if event == nil {
		return ""
	}

	switch e := event.Data.(type) {
	case *bridge.ChannelMessageEvent:
		return e.ChannelID
	case *bridge.DirectMessageEvent:
		return e.ChannelID
	case *bridge.FileEvent:
		return e.ChannelID
	case *bridge.ChannelTopicEvent:
		return e.ChannelID
	case *bridge.ChannelAddEvent:
		return e.ChannelID
	case *bridge.ChannelRemoveEvent:
		return e.ChannelID
	case *bridge.ChannelCreateEvent:
		return e.ChannelID
	case *bridge.ChannelDeleteEvent:
		return e.ChannelID
	case *bridge.ChannelUpdateEvent:
		return e.ChannelID
	case *bridge.ChannelInviteEvent:
		return e.ChannelID
	case *bridge.ReactionAddEvent:
		return e.ChannelID
	case *bridge.ReactionRemoveEvent:
		return e.ChannelID
	default:
		return ""
	}
}

func isNewPostEvent(eventType string) bool {
	return eventType == "" || eventType == "posted"
}
