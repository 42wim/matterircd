package irckit

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

func newStage4bServiceUser() *User {
	svc := NewUser(nil)
	svc.UserInfo = &bridge.UserInfo{
		Nick: serviceMattermost,
		User: serviceMattermost,
		Host: serviceName,
		Real: serviceMattermost,
	}

	return svc
}

type stage4bTeardownBridge struct {
	*replayTestBridge

	eventChan       chan *bridge.Event
	updateStarted   chan struct{}
	updateOnce      sync.Once
	eventStarted    chan struct{}
	eventOnce       sync.Once
	activeCalls     atomic.Int32
	logoutCalled    atomic.Bool
	useAfterLogout  atomic.Bool
	logoutEventSent atomic.Bool
}

func (b *stage4bTeardownBridge) UpdateLastViewed(ctx context.Context, _ string) {
	b.activeCalls.Add(1)
	defer b.activeCalls.Add(-1)

	b.updateOnce.Do(func() {
		close(b.updateStarted)
	})

	<-ctx.Done()

	if b.logoutCalled.Load() {
		b.useAfterLogout.Store(true)
	}
}

func (b *stage4bTeardownBridge) GetChannelName(ctx context.Context, channelID string) string {
	b.activeCalls.Add(1)
	defer b.activeCalls.Add(-1)

	if b.eventStarted != nil {
		b.eventOnce.Do(func() {
			close(b.eventStarted)
		})
	}

	<-ctx.Done()

	if b.logoutCalled.Load() {
		b.useAfterLogout.Store(true)
	}

	return "#" + channelID
}

func (b *stage4bTeardownBridge) Logout(_ context.Context) error {
	if b.activeCalls.Load() != 0 {
		b.useAfterLogout.Store(true)
	}

	b.logoutCalled.Store(true)

	if b.eventChan != nil {
		select {
		case b.eventChan <- &bridge.Event{Data: &bridge.LogoutEvent{}}:
			b.logoutEventSent.Store(true)
		case <-time.After(250 * time.Millisecond):
		}
	}

	return nil
}

func TestStopAndLogoutBridgeStopsWorkersAndDrainsBeforeLogout(t *testing.T) {
	origDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Nanosecond

	defer func() {
		lastViewedMaxDelay = origDelay
	}()

	eventChan := make(chan *bridge.Event, 4)
	br := &stage4bTeardownBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		eventChan:        eventChan,
		updateStarted:    make(chan struct{}),
		eventStarted:     make(chan struct{}),
	}

	u, _ := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(br)
	u.beginBridgeSessionLocked()
	u.eventChan = eventChan
	loopCtx, loopStop := context.WithCancel(u.sessionCtx)
	loopDone := make(chan struct{})
	u.eventLoopStarted = true
	u.eventLoopStop = loopStop
	u.eventLoopDone = loopDone
	u.eventLoopMutex.Unlock()

	go func() {
		defer close(loopDone)
		defer loopStop()

		u.handleEventChanFor(loopCtx, br, eventChan)
	}()

	// Register ch-del before sending ChannelDeleteEvent so handleChannelDeleteEvent
	// exercises its live bridge lookup instead of returning early for an unknown channel.
	delCh := u.Srv.ChannelWithName("ch-del", "#ch-del")
	_ = delCh.Join(u)

	// Trigger an event-loop RPC (handleChannelDeleteEvent calls br.GetChannelName)
	// and a tracked updateLastViewed goroutine concurrently.
	eventChan <- &bridge.Event{
		Type: "channel_delete",
		Data: &bridge.ChannelDeleteEvent{ChannelID: "ch-del"},
	}

	u.updateLastViewed("ch1")

	select {
	case <-br.eventStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event loop handler to enter bridge call")
	}

	select {
	case <-br.updateStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for updateLastViewed to enter bridge call")
	}

	// Fill eventChan completely before logoutFrom to verify pre-logout draining
	// keeps br.Logout's LogoutEvent send non-blocking once the event loop stops.
	for len(eventChan) < cap(eventChan) {
		eventChan <- &bridge.Event{Data: &bridge.StatusChangeEvent{}}
	}

	start := time.Now()
	err := u.logoutFrom(serviceMattermost)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("logoutFrom returned unexpected error: %v", err)
	}

	assert.True(t, br.logoutCalled.Load(), "expected br.Logout to be called")
	assert.False(t, br.useAfterLogout.Load(), "workers/event loop must stop before br.Logout runs")
	assert.True(t, br.logoutEventSent.Load(), "expected pre-logout eventChan drain to allow non-blocking LogoutEvent send")
	assert.Less(t, elapsed, 200*time.Millisecond, "logoutFrom should not stall on LogoutEvent send")
}

func openStage4bTestDB(t *testing.T, name string) *bolt.DB {
	t.Helper()

	db, err := bolt.Open(filepath.Join(t.TempDir(), name+".db"), 0o600, &bolt.Options{
		Timeout: time.Second,
		NoSync:  true,
	})
	if err != nil {
		t.Fatalf("failed to open bolt db %s: %v", name, err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	return db
}

func TestHandleEventChanForFlushesBoundBridgeOnSwitch(t *testing.T) {
	t.Parallel()

	dbA := openStage4bTestDB(t, "mattermost")
	dbB := openStage4bTestDB(t, "matrix")

	brA := &replayTestBridge{protocol: serviceMattermost}
	brB := &replayTestBridge{protocol: serviceMatrix}

	u, _ := newRecordingTestUserBridge(t, "[mattermost]\nHighlightRepliedThreads = \"on\"\n", brA)
	u.lastViewedDBs = map[string]*bolt.DB{
		serviceMattermost: dbA,
		serviceMatrix:     dbB,
	}
	u.setIdentity(&bridge.UserInfo{Nick: "alice", User: "u-alice", Host: "chat.example"})
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brA)
	u.eventLoopMutex.Unlock()

	const wantTS int64 = 1700000001234

	u.lastEventTime.Store(wantTS)
	u.addRepliedThread("ch-a", "thread-a")
	u.recordSeenID("ch-a", "shortid-a", true)

	loopCtx, loopCancel := context.WithCancel(t.Context())
	eventChan := make(chan *bridge.Event, 2)
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.handleEventChanFor(loopCtx, brA, eventChan)
	}()

	// Replace u.br with brB before stopping brA's event loop; brA's exit flush
	// must still persist to dbA rather than corrupting dbB.
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.eventLoopMutex.Unlock()

	loopCancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handleEventChanFor did not exit after cancel")
	}

	var (
		gotGlobalA  uint64
		gotRepliedA map[string][]string
		hasShortIDA bool
	)

	err := dbA.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(u.dbBucketNameFor(serviceMattermost))
		if b == nil {
			return nil
		}

		if raw := b.Get([]byte("__global_last_event_mattermost__")); len(raw) == 8 {
			gotGlobalA = binary.LittleEndian.Uint64(raw)
		}

		if raw := b.Get(repliedThreadsKey(serviceMattermost)); len(raw) > 0 {
			_ = json.Unmarshal(raw, &gotRepliedA)
		}

		if seenRoot := b.Bucket(seenIDsBucketName(serviceMattermost)); seenRoot != nil {
			if chB := seenRoot.Bucket([]byte("ch-a")); chB != nil && chB.Get([]byte("shortid-a")) != nil {
				hasShortIDA = true
			}
		}

		return nil
	})
	if err != nil {
		t.Fatalf("dbA view failed: %v", err)
	}

	assert.Equal(t, uint64(wantTS), gotGlobalA, "expected global last event time in dbA")
	assert.Equal(t, []string{"thread-a"}, gotRepliedA["ch-a"], "expected replied thread flushed to dbA")
	assert.True(t, hasShortIDA, "expected short ID flushed to dbA")

	var dbBHasBucket bool

	err = dbB.View(func(tx *bolt.Tx) error {
		dbBHasBucket = tx.Bucket(u.dbBucketNameFor(serviceMatrix)) != nil
		return nil
	})
	if err != nil {
		t.Fatalf("dbB view failed: %v", err)
	}

	assert.False(t, dbBHasBucket, "exit flush for brA must not write to replacement bridge dbB")
}

type stage4bBlockingBridge struct {
	*replayTestBridge

	entered         chan struct{}
	enteredOnce     sync.Once
	release         chan struct{}
	ctxCanceled     atomic.Bool
	searchCalls     atomic.Int32
	listResult      map[string]string
	eventsResult    []*bridge.Event
	channelResult   *bridge.ChannelInfo
	returnAfterWait bool
}

func (b *stage4bBlockingBridge) waitCall(ctx context.Context) {
	if b.entered != nil {
		b.enteredOnce.Do(func() {
			close(b.entered)
		})
	}

	select {
	case <-ctx.Done():
		b.ctxCanceled.Store(true)
	case <-b.release:
	}
}

func (b *stage4bBlockingBridge) SearchPosts(ctx context.Context, _ string) []*bridge.Event {
	b.searchCalls.Add(1)
	b.waitCall(ctx)

	if b.returnAfterWait {
		return b.eventsResult
	}

	return nil
}

func (b *stage4bBlockingBridge) GetPosts(ctx context.Context, _ string, _ int) []*bridge.Event {
	b.waitCall(ctx)

	if b.returnAfterWait {
		return b.eventsResult
	}

	return nil
}

func (b *stage4bBlockingBridge) List(ctx context.Context) (map[string]string, error) {
	b.waitCall(ctx)

	if b.returnAfterWait {
		return b.listResult, nil
	}

	return nil, ctx.Err()
}

func (b *stage4bBlockingBridge) GetChannel(ctx context.Context, _ string) (*bridge.ChannelInfo, error) {
	b.waitCall(ctx)

	if b.returnAfterWait {
		return b.channelResult, nil
	}

	return nil, ctx.Err()
}

func (b *stage4bBlockingBridge) GetChannelID(_ context.Context, name, _ string) string {
	return "ch-" + name
}

func (b *stage4bBlockingBridge) GetChannelName(_ context.Context, id string) string {
	return "#" + id
}

func TestSessionContextCancelsAndIsolatesCommandsAcrossBridgeSwitch(t *testing.T) {
	t.Parallel()

	t.Run("search cancels on switch and does not leak or resurrect &messages", func(t *testing.T) {
		t.Parallel()

		brA := &stage4bBlockingBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
			entered:          make(chan struct{}),
			release:          make(chan struct{}),
			returnAfterWait:  true,
			eventsResult: []*bridge.Event{{
				Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-secret",
					Sender:    &bridge.UserInfo{Nick: "bob", User: "u-bob"},
					Text:      "bridge-a secret search hit",
					MessageID: "post-1",
					CreateAt:  time.Now().UnixMilli(),
				},
			}},
		}
		brB := &replayTestBridge{protocol: serviceMatrix}

		u, rc := newRecordingTestUserBridge(t, "[mattermost]\nCollapseScrollback = true\n", brA.replayTestBridge)
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brA)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		svc := newStage4bServiceUser()
		u.Srv.Add(svc)
		rc.take()

		done := make(chan struct{})

		go func() {
			defer close(done)

			search(u, svc, []string{"secret"}, serviceMattermost)
		}()

		<-brA.entered

		// Simulate bridge switch: cancel brA's session and swap to brB.
		u.stopSyncWorkers()
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brB)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("search did not return promptly after session cancellation")
		}

		assert.True(t, brA.ctxCanceled.Load(), "expected SearchPosts context to cancel on session switch")
		assert.Empty(t, rc.take(), "stale search must emit zero output after bridge switch")
		assert.False(t, u.hasJoinedChannel("&messages"), "stale search must not resurrect &messages")
	})

	t.Run("scrollback cancels on switch and suppresses stale results", func(t *testing.T) {
		t.Parallel()

		brA := &stage4bBlockingBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
			entered:          make(chan struct{}),
			release:          make(chan struct{}),
			returnAfterWait:  true,
			eventsResult: []*bridge.Event{{
				Data: &bridge.ChannelMessageEvent{
					ChannelID: "ch-bugs",
					Sender:    &bridge.UserInfo{Nick: "bob", User: "u-bob"},
					Text:      "bridge-a scrollback leak",
					MessageID: "post-2",
					CreateAt:  time.Now().UnixMilli(),
				},
			}},
		}
		brB := &replayTestBridge{protocol: serviceMatrix}

		u, rc := newRecordingTestUserBridge(t, "[mattermost]\nCollapseScrollback = true\n", brA.replayTestBridge)
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brA)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		svc := newStage4bServiceUser()
		u.Srv.Add(svc)
		rc.take()

		done := make(chan struct{})

		go func() {
			defer close(done)

			scrollback(u, svc, []string{"#bugs", "5"}, serviceMattermost)
		}()

		<-brA.entered

		u.stopSyncWorkers()
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brB)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("scrollback did not return promptly after session cancellation")
		}

		assert.True(t, brA.ctxCanceled.Load(), "expected GetPosts context to cancel on session switch")
		assert.Empty(t, rc.take(), "stale scrollback must emit zero output after bridge switch")
		assert.False(t, u.hasJoinedChannel("&messages"), "stale scrollback must not resurrect &messages")
	})

	t.Run("CmdList cancels on switch and suppresses stale channels", func(t *testing.T) {
		t.Parallel()

		brA := &stage4bBlockingBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
			entered:          make(chan struct{}),
			release:          make(chan struct{}),
			returnAfterWait:  true,
			listResult:       map[string]string{"#secret-a": "bridge A topic"},
		}
		brB := &replayTestBridge{protocol: serviceMatrix}

		u, rc := newRecordingTestUserBridge(t, "", brA.replayTestBridge)
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brA)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()
		rc.take()

		errCh := make(chan error, 1)

		go func() {
			errCh <- CmdList(u.Srv, u, &irc.Message{Command: irc.LIST})
		}()

		<-brA.entered
		rc.take() // discard initial "fetching channel list" notice

		u.stopSyncWorkers()
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brB)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("CmdList returned unexpected error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CmdList did not return promptly after session cancellation")
		}

		assert.True(t, brA.ctxCanceled.Load(), "expected List context to cancel on session switch")
		assert.Empty(t, rc.take(), "stale CmdList must not emit channels after bridge switch")
	})

	t.Run("replay cancels on switch and suppresses stale errors", func(t *testing.T) {
		t.Parallel()

		brA := &stage4bBlockingBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
			entered:          make(chan struct{}),
			release:          make(chan struct{}),
		}
		brB := &replayTestBridge{protocol: serviceMatrix}

		u, rc := newRecordingTestUserBridge(t, "", brA.replayTestBridge)
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brA)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		svc := newStage4bServiceUser()
		u.Srv.Add(svc)
		rc.take()

		done := make(chan struct{})

		go func() {
			defer close(done)

			replay(u, svc, []string{"#bugs", "1h"}, serviceMattermost)
		}()

		<-brA.entered

		u.stopSyncWorkers()
		u.eventLoopMutex.Lock()
		u.setBridgeLocked(brB)
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("replay did not return promptly after session cancellation")
		}

		assert.True(t, brA.ctxCanceled.Load(), "expected GetChannel context to cancel on session switch")
		assert.Empty(t, rc.take(), "stale replay must emit zero output after bridge switch")
	})
}

func TestSummarizeCancelsAndSuppressesOutputAcrossBridgeSwitch(t *testing.T) {
	t.Parallel()

	reqEntered := make(chan struct{})
	releaseSrv := make(chan struct{})
	reqCanceled := atomic.Bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		close(reqEntered)

		select {
		case <-r.Context().Done():
			reqCanceled.Store(true)
		case <-releaseSrv:
		}

		w.WriteHeader(http.StatusRequestTimeout)
	}))
	defer srv.Close()
	defer close(releaseSrv)

	brA := &stage4bBlockingBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		release:          make(chan struct{}),
		returnAfterWait:  true,
		channelResult:    &bridge.ChannelInfo{ID: "ch-dev", Name: "dev"},
		eventsResult: []*bridge.Event{{
			Data: &bridge.ChannelMessageEvent{
				ChannelID: "ch-dev",
				Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice"},
				Text:      "important decision",
				MessageID: "post-sum",
				CreateAt:  time.Now().UnixMilli(),
			},
		}},
	}
	close(brA.release)

	brB := &replayTestBridge{protocol: serviceMatrix}

	tomlCfg := "[ai]\nEnabled = true\nProvider = \"openai\"\nModel = \"gpt-4o-mini\"\n" +
		"OpenAIToken = \"test-token\"\nURL = \"" + srv.URL + "\"\n"

	u, rc := newRecordingTestUserBridge(t, tomlCfg, brA.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brA)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	svc := newStage4bServiceUser()
	u.Srv.Add(svc)
	rc.take()

	done := make(chan struct{})

	go func() {
		defer close(done)

		summarize(u, svc, []string{"#dev", "5"}, serviceMattermost)
	}()

	select {
	case <-reqEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("summarize did not issue AI HTTP request")
	}

	rc.take() // discard initial "Fetching messages..." notice

	u.stopSyncWorkers()
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("summarize did not exit promptly after session switch")
	}

	assert.Eventually(t, reqCanceled.Load, time.Second, 5*time.Millisecond, "expected AI HTTP request context to cancel on session switch")
	assert.Empty(t, rc.take(), "stale summarize must not emit failure or summary into new session")
}

type blockingEncodeConn struct {
	encodeEntered chan struct{}
	enteredOnce   sync.Once
	releaseEncode chan struct{}
}

func (c *blockingEncodeConn) Close() error { return nil }

func (c *blockingEncodeConn) Decode() (*irc.Message, error) { return nil, io.EOF }

func (c *blockingEncodeConn) Encode(_ *irc.Message) error {
	c.enteredOnce.Do(func() {
		close(c.encodeEntered)
	})
	<-c.releaseEncode

	return nil
}

func (c *blockingEncodeConn) SetWriteDeadline(_ time.Time) error { return nil }

func (c *blockingEncodeConn) ResolveHost() string { return testResolveHost }

func TestCmdCapUnlocksCapsMuBeforeEncoding(t *testing.T) {
	t.Parallel()

	conn := &blockingEncodeConn{
		encodeEntered: make(chan struct{}),
		releaseEncode: make(chan struct{}),
	}

	u := NewUser(conn)
	u.Nick = "alice"
	s := NewServer("matterircd")

	capDone := make(chan error, 1)

	go func() {
		capDone <- CmdCap(s, u, &irc.Message{
			Command:  irc.CAP,
			Params:   []string{irc.CAP_REQ},
			Trailing: "message-tags",
		})
	}()

	select {
	case <-conn.encodeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("CmdCap did not reach Encode")
	}

	// HasCapability acquires capsMu.RLock(); it must not block while CmdCap's
	// ACK write is stalled inside u.Encode.
	hasCapCh := make(chan bool, 1)

	go func() {
		hasCapCh <- u.HasCapability("message-tags")
	}()

	select {
	case got := <-hasCapCh:
		assert.True(t, got, "expected message-tags capability to be set before Encode")
	case <-time.After(200 * time.Millisecond):
		close(conn.releaseEncode)
		t.Fatal("HasCapability blocked while CmdCap was encoding ACK (capsMu held across Encode)")
	}

	close(conn.releaseEncode)

	select {
	case err := <-capDone:
		if err != nil {
			t.Fatalf("CmdCap returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CmdCap did not return after Encode unblocked")
	}
}

func TestServiceCommandConcurrencyBoundAndControlBypass(t *testing.T) {
	t.Parallel()

	allEntered := make(chan struct{})

	var enteredCount atomic.Int32

	br := &stage4bBlockingBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		release:          make(chan struct{}),
	}
	br.entered = nil

	// Wrap SearchPosts via a helper bridge so we can wait for all 8 slots to fill.
	slotBridge := &stage4bSlotBridge{
		stage4bBlockingBridge: br,
		onEnter: func() {
			if enteredCount.Add(1) == maxConcurrentServiceCommands {
				close(allEntered)
			}
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(slotBridge)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	svc := newStage4bServiceUser()
	u.Srv.Add(svc)
	rc.take()

	for range maxConcurrentServiceCommands {
		err := CmdPrivMsg(u.Srv, u, &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{serviceMattermost},
			Trailing: "search query",
		})
		if err != nil {
			t.Fatalf("CmdPrivMsg failed: %v", err)
		}
	}

	select {
	case <-allEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected %d concurrent service commands to start, got %d", maxConcurrentServiceCommands, enteredCount.Load())
	}

	// The 9th non-control command must be rejected immediately without spawning another RPC.
	err := CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{serviceMattermost},
		Trailing: "search overflow",
	})
	if err != nil {
		t.Fatalf("overflow CmdPrivMsg failed: %v", err)
	}

	assert.Contains(t, rc.take(), "too many service commands in flight, please wait")
	assert.Equal(t, int32(maxConcurrentServiceCommands), br.searchCalls.Load())

	// Control command (logout) must bypass the full semaphore, cancel sessionCtx,
	// and unblock all 8 in-flight search commands.
	err = CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{serviceMattermost},
		Trailing: "logout",
	})
	if err != nil {
		t.Fatalf("logout CmdPrivMsg failed: %v", err)
	}

	waitDone := make(chan struct{})

	go func() {
		defer close(waitDone)

		u.waitServiceCommands()
	}()

	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		close(br.release)
		t.Fatal("waitServiceCommands did not drain after logout canceled blocked service commands")
	}

	assert.Nil(t, u.currentBridge(), "expected logout to complete even when service command semaphore was saturated")
}

type stage4bSlotBridge struct {
	*stage4bBlockingBridge

	onEnter func()
}

func (b *stage4bSlotBridge) SearchPosts(ctx context.Context, query string) []*bridge.Event {
	if b.onEnter != nil {
		b.onEnter()
	}

	return b.stage4bBlockingBridge.SearchPosts(ctx, query)
}

func registerBlockingTestCommand(s *server, release <-chan struct{}) (*atomic.Int32, *atomic.Int32, chan struct{}) {
	var (
		active    atomic.Int32
		maxActive atomic.Int32
	)

	allActive := make(chan struct{})

	isolated := make(commands, 3)
	isolated.Add(Handler{Command: irc.QUIT, Call: CmdQuit})
	isolated.Add(Handler{Command: irc.PING, Call: CmdPing})
	isolated.Add(Handler{
		Command: "BLOCKTEST",
		Call: func(_ Server, u *User, _ *irc.Message) error {
			cur := active.Add(1)
			defer active.Add(-1)

			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}

			if cur == maxConcurrentCommands {
				select {
				case <-allActive:
				default:
					close(allActive)
				}
			}

			select {
			case <-release:
			case <-u.ctx.Done():
			}

			return nil
		},
	})
	s.commands = isolated

	return &active, &maxActive, allActive
}

func recordConnContains(rc *recordNetConn, sub string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	return strings.Contains(rc.buf.String(), sub)
}

func TestServerHandleBoundsNonQuitCommands(t *testing.T) {
	t.Parallel()

	s, ok := NewServer("matterircd").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	release := make(chan struct{})
	active, maxActive, allActive := registerBlockingTestCommand(s, release)

	rc := &recordNetConn{}
	u := NewUser(newConn(rc))
	u.Nick = "alice"
	u.User = "alice"
	u.Srv = s

	handleDone := make(chan struct{})

	go func() {
		defer close(handleDone)

		s.handle(u)
	}()

	for range maxConcurrentCommands {
		u.DecodeCh <- &irc.Message{Command: "BLOCKTEST"}
	}

	select {
	case <-allActive:
	case <-time.After(2 * time.Second):
		close(release)
		close(u.DecodeCh)
		t.Fatalf("expected %d concurrent commands, got %d", maxConcurrentCommands, active.Load())
	}

	// Fill the bounded queue without blocking DecodeCh; active workers must stay capped.
	for range maxQueuedCommands {
		u.DecodeCh <- &irc.Message{Command: "BLOCKTEST"}
	}

	// One more command past maxConcurrentCommands + maxQueuedCommands must be
	// rejected immediately without blocking DecodeCh.
	overflowSent := make(chan struct{})

	go func() {
		u.DecodeCh <- &irc.Message{Command: "BLOCKTEST"}

		close(overflowSent)
	}()

	select {
	case <-overflowSent:
	case <-time.After(2 * time.Second):
		close(release)
		close(u.DecodeCh)
		t.Fatal("overflow command blocked DecodeCh instead of failing fast")
	}

	assert.Eventually(t, func() bool {
		return recordConnContains(rc, "too many commands in flight, please wait")
	}, time.Second, 5*time.Millisecond, "expected overflow notice when command queue is saturated")
	assert.Equal(t, int32(maxConcurrentCommands), maxActive.Load(), "command concurrency must stay bounded to maxConcurrentCommands")

	close(release)
	close(u.DecodeCh)

	select {
	case <-handleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server.handle did not exit cleanly after DecodeCh closed")
	}

	assert.Equal(t, int32(maxConcurrentCommands), maxActive.Load(), "command concurrency must remain bounded to maxConcurrentCommands")
}

func TestServerHandleAllowsQuitAndPingBypassWhenSaturated(t *testing.T) {
	t.Parallel()

	s, ok := NewServer("matterircd").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	neverRelease := make(chan struct{})
	active, maxActive, allActive := registerBlockingTestCommand(s, neverRelease)

	rc := &recordNetConn{}
	u := NewUser(newConn(rc))
	u.Nick = "alice"
	u.User = "alice"
	u.Srv = s

	handleDone := make(chan struct{})

	go func() {
		defer close(handleDone)

		s.handle(u)
	}()

	// Saturate all 32 workers AND queue 10 additional commands behind them.
	for range maxConcurrentCommands + 10 {
		u.DecodeCh <- &irc.Message{Command: "BLOCKTEST"}
	}

	select {
	case <-allActive:
	case <-time.After(2 * time.Second):
		u.cancel()
		close(u.DecodeCh)
		t.Fatalf("expected %d concurrent commands, got %d", maxConcurrentCommands, active.Load())
	}

	// PING must bypass the saturated queue and reply PONG immediately.
	u.DecodeCh <- &irc.Message{Command: irc.PING, Params: []string{"keepalive-1"}}

	assert.Eventually(t, func() bool {
		return recordConnContains(rc, "PONG matterircd :keepalive-1")
	}, time.Second, 5*time.Millisecond, "PING must bypass saturated command queue")

	// QUIT arriving behind queued non-QUIT commands must still bypass the queue,
	// cancel u.ctx, unblock all active handlers, and let handle() return cleanly.
	u.DecodeCh <- &irc.Message{Command: irc.QUIT, Trailing: "bye"}

	select {
	case <-u.ctx.Done():
	case <-time.After(2 * time.Second):
		u.cancel()
		close(u.DecodeCh)
		t.Fatal("QUIT did not bypass saturated worker queue")
	}

	close(u.DecodeCh)

	select {
	case <-handleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server.handle did not exit cleanly after QUIT")
	}

	assert.Equal(t, int32(maxConcurrentCommands), maxActive.Load(), "command concurrency must stay bounded to maxConcurrentCommands")
}

type stage4bScriptedConn struct {
	mu      sync.Mutex
	inCh    chan *irc.Message
	outBuf  []string
	closed  atomic.Bool
	closeCh chan struct{}
}

func (c *stage4bScriptedConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.closeCh)
	}

	return nil
}

func (c *stage4bScriptedConn) Decode() (*irc.Message, error) {
	select {
	case msg, ok := <-c.inCh:
		if !ok {
			return nil, io.EOF
		}

		return msg, nil
	case <-c.closeCh:
		return nil, io.EOF
	}
}

func (c *stage4bScriptedConn) Encode(msg *irc.Message) error {
	c.mu.Lock()
	c.outBuf = append(c.outBuf, msg.String())
	c.mu.Unlock()

	return nil
}

func (c *stage4bScriptedConn) hasOutput(substr string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, line := range c.outBuf {
		if strings.Contains(line, substr) {
			return true
		}
	}

	return false
}

func (c *stage4bScriptedConn) SetWriteDeadline(_ time.Time) error { return nil }

func (c *stage4bScriptedConn) ResolveHost() string { return testResolveHost }

func TestServerHandleDecodeEOFNotBlockedWhenSaturated(t *testing.T) {
	t.Parallel()

	s, ok := NewServer("matterircd").(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	neverRelease := make(chan struct{})
	active, _, allActive := registerBlockingTestCommand(s, neverRelease)

	conn := &stage4bScriptedConn{
		inCh:    make(chan *irc.Message, maxConcurrentCommands+8),
		closeCh: make(chan struct{}),
	}

	cfgUser, _ := newTestUserBridge(t, "", &replayTestBridge{protocol: serviceMattermost})

	u := NewUser(conn)
	u.Nick = "alice"
	u.User = "alice"
	u.Srv = s
	u.cfg = cfgUser.cfg

	decodeDone := make(chan struct{})
	handleDone := make(chan struct{})

	go func() {
		defer close(decodeDone)

		u.Decode()
	}()

	go func() {
		defer close(handleDone)

		s.handle(u)
	}()

	// Send 34 direct non-PRIVMSG commands (32 active + 2 queued) and a PING,
	// then close the simulated socket (io.EOF). Decode() must never block in
	// sendDirect and must trigger Quit + clean teardown promptly.
	for range maxConcurrentCommands + 2 {
		conn.inCh <- &irc.Message{Command: "BLOCKTEST"}
	}

	select {
	case <-allActive:
	case <-time.After(2 * time.Second):
		u.cancel()
		close(conn.inCh)
		t.Fatalf("expected %d active commands, got %d", maxConcurrentCommands, active.Load())
	}

	conn.inCh <- &irc.Message{Command: irc.PING, Params: []string{"eof-check"}}

	assert.Eventually(t, func() bool {
		return conn.hasOutput("PONG matterircd :eof-check")
	}, time.Second, 5*time.Millisecond, "expected PONG while workers are saturated")

	close(conn.inCh)

	select {
	case <-decodeDone:
	case <-time.After(2 * time.Second):
		u.cancel()
		t.Fatal("u.Decode did not observe EOF when worker pool was saturated")
	}

	select {
	case <-handleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server.handle did not exit after Decode observed EOF")
	}
}

func TestRepliedListCancelsAndIsolatesAcrossBridgeSwitch(t *testing.T) {
	t.Parallel()

	brA := &stage4bBlockingBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
		returnAfterWait:  true,
		channelResult:    &bridge.ChannelInfo{ID: "ch-a", Name: "secret-a"},
	}
	brB := &replayTestBridge{protocol: serviceMatrix}

	u, rc := newRecordingTestUserBridge(t, "[mattermost]\nHighlightRepliedThreads = \"on\"\n", brA.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brA)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	u.addRepliedThread("ch-a", "thread-secret")

	svc := newStage4bServiceUser()
	u.Srv.Add(svc)
	rc.take()

	done := make(chan struct{})

	go func() {
		defer close(done)

		u.repliedList(svc, "")
	}()

	<-brA.entered

	u.stopSyncWorkers()
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("repliedList did not return promptly after session switch")
	}

	assert.True(t, brA.ctxCanceled.Load(), "expected GetChannel context to cancel on session switch")
	assert.Empty(t, rc.take(), "stale repliedList must not emit Bridge A threads into Bridge B")
}

type stage4bStaleLookupBridge struct {
	*replayTestBridge

	entered     chan struct{}
	enteredOnce sync.Once
	ctxCanceled atomic.Bool
}

func (b *stage4bStaleLookupBridge) GetChannelName(ctx context.Context, _ string) string {
	b.enteredOnce.Do(func() {
		close(b.entered)
	})
	<-ctx.Done()
	b.ctxCanceled.Store(true)

	return ""
}

func (b *stage4bStaleLookupBridge) GetDMChannelID(ctx context.Context, _ string) string {
	b.enteredOnce.Do(func() {
		close(b.entered)
	})
	<-ctx.Done()
	b.ctxCanceled.Store(true)

	return "dm-stale"
}

func (b *stage4bStaleLookupBridge) GetChannelID(_ context.Context, _, _ string) string {
	return ""
}

func TestHandleChannelTopicEventStopsWhenSessionStale(t *testing.T) {
	t.Parallel()

	brA := &stage4bStaleLookupBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		entered:          make(chan struct{}),
	}
	brB := &replayTestBridge{protocol: serviceMatrix}

	u, rc := newRecordingTestUserBridge(t, "", brA.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brA)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()
	rc.take()

	done := make(chan struct{})

	go func() {
		defer close(done)

		u.handleChannelTopicEvent(0, &bridge.ChannelTopicEvent{
			ChannelID: "ch-topic",
			UserID:    u.getUser(),
			Text:      "stale topic",
		})
	}()

	<-brA.entered

	u.stopSyncWorkers()
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handleChannelTopicEvent did not exit after session switch")
	}

	assert.True(t, brA.ctxCanceled.Load(), "expected topic lookup context to cancel on session switch")

	_, exists := u.Srv.HasChannel("ch-topic")
	assert.False(t, exists, "stale handleChannelTopicEvent must not create or mutate a phantom channel")
	assert.Empty(t, rc.take(), "stale handleChannelTopicEvent must emit zero output")
}

func TestRecordSentIDsSkipsWhenSessionStale(t *testing.T) {
	t.Parallel()

	brA := &stage4bStaleLookupBridge{
		replayTestBridge: &replayTestBridge{protocol: serviceMattermost},
		entered:          make(chan struct{}),
	}
	brB := &replayTestBridge{protocol: serviceMatrix}

	u, _ := newRecordingTestUserBridge(t, "", brA.replayTestBridge)
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brA)
	u.beginBridgeSessionLocked()
	ctx := u.sessionCtx
	u.eventLoopMutex.Unlock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		u.recordSentIDs(ctx, brA, "u-bob", "msg-stale-a", "parent-stale-a", true)
	}()

	<-brA.entered

	u.stopSyncWorkers()
	u.eventLoopMutex.Lock()
	u.setBridgeLocked(brB)
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recordSentIDs did not return after session switch")
	}

	assert.True(t, brA.ctxCanceled.Load(), "expected GetDMChannelID context to cancel on session switch")
	assert.Empty(t, u.lookupExactShortID("dm-stale", "msg-stale-a"), "stale recordSentIDs must not pollute new session shortIDs")
}

func TestWaitActiveSessionsTracksAndRespectsContext(t *testing.T) {
	trackActiveSessionStart()

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := WaitActiveSessions(shortCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		trackActiveSessionDone()
		t.Fatalf("expected DeadlineExceeded while session active, got %v", err)
	}

	waitDone := make(chan error, 1)

	go func() {
		waitDone <- WaitActiveSessions(context.Background())
	}()

	trackActiveSessionDone()

	select {
	case err = <-waitDone:
		if err != nil {
			t.Fatalf("expected WaitActiveSessions to return nil after session done, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitActiveSessions did not unblock after trackActiveSessionDone")
	}
}
