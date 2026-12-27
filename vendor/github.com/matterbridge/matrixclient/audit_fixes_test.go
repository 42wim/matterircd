package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/sirupsen/logrus"
)

func TestSplitTransportResetConnectionsReplacesPools(t *testing.T) {
	tr, ok := newTransport(&options{timeout: 5 * time.Second, skipTLSVerify: true}).(*splitTransport)
	if !ok {
		t.Fatalf("expected *splitTransport, got %T", tr)
	}

	_, rootAPILogger := newLoggers()
	wrapped := newAPILogTransport(tr, rootAPILogger.WithField("prefix", "test"), nil)

	apiBefore, genBefore := tr.currentTransport(false)
	syncBefore, _ := tr.currentTransport(true)

	type connectionResetter interface {
		ResetConnections()
	}

	resetter, ok := wrapped.(connectionResetter)
	if !ok {
		t.Fatal("expected apiLogTransport to implement ResetConnections")
	}

	resetter.ResetConnections()

	apiAfter, genAfter := tr.currentTransport(false)
	syncAfter, _ := tr.currentTransport(true)

	if genAfter != genBefore+1 {
		t.Fatalf("expected gen %d, got %d", genBefore+1, genAfter)
	}

	if apiAfter == apiBefore {
		t.Fatal("expected api transport pool to be replaced on ResetConnections")
	}

	if syncAfter == syncBefore {
		t.Fatal("expected sync transport pool to be replaced on ResetConnections")
	}

	if !apiAfter.TLSClientConfig.InsecureSkipVerify || !syncAfter.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("expected ResetConnections to preserve skipTLSVerify")
	}
}

func TestOnFailedSyncFatalAuthErrors(t *testing.T) {
	syncer := &readySyncer{
		failed: func(error, time.Duration) {
			t.Fatal("failed callback must not run for fatal auth errors")
		},
	}

	for _, authErr := range []error{mautrix.MUnknownToken, mautrix.MUserDeactivated, mautrix.MMissingToken} {
		wait, err := syncer.OnFailedSync(nil, authErr)
		if wait != 0 || !errors.Is(err, authErr) {
			t.Fatalf("OnFailedSync(%v) = (%s, %v), want (0, %v)", authErr, wait, err, authErr)
		}
	}
}

func TestHandleSyncLoopErrorDeactivatedAndMissingToken(t *testing.T) {
	// M_USER_DEACTIVATED terminates the sync loop with ErrAuthExpired immediately even with password credentials.
	_, rootAPILogger := newLoggers()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	discCh := make(chan error, 1)
	c := &Client{
		ctx:          ctx,
		cancel:       cancel,
		cred:         Credentials{Login: "alice", Pass: "secret"},
		apiLogger:    rootAPILogger.WithField("prefix", "test"),
		onDisconnect: func(err error) { discCh <- err },
	}
	c.connected.Store(true)

	gotErr, stop := c.handleSyncLoopError(mautrix.MUserDeactivated)
	if gotErr != nil || !stop {
		t.Fatalf("handleSyncLoopError(MUserDeactivated) = (%v, %v), want (nil, true)", gotErr, stop)
	}

	if !c.sessionExpired.Load() {
		t.Fatal("expected sessionExpired=true on MUserDeactivated")
	}

	select {
	case discErr := <-discCh:
		if !errors.Is(discErr, ErrAuthExpired) || !errors.Is(discErr, mautrix.MUserDeactivated) {
			t.Fatalf("unexpected disconnect error: %v", discErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ErrAuthExpired callback on MUserDeactivated")
	}

	// M_MISSING_TOKEN on token-based credentials terminates with ErrAuthExpired.
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()

	discCh2 := make(chan error, 1)
	c2 := &Client{
		ctx:          ctx2,
		cancel:       cancel2,
		cred:         Credentials{Token: "tok"},
		apiLogger:    rootAPILogger.WithField("prefix", "test"),
		onDisconnect: func(err error) { discCh2 <- err },
	}
	c2.connected.Store(true)

	gotErr2, stop2 := c2.handleSyncLoopError(mautrix.MMissingToken)
	if gotErr2 != nil || !stop2 {
		t.Fatalf("handleSyncLoopError(MMissingToken) = (%v, %v), want (nil, true)", gotErr2, stop2)
	}

	select {
	case discErr := <-discCh2:
		if !errors.Is(discErr, ErrAuthExpired) {
			t.Fatalf("unexpected disconnect error: %v", discErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ErrAuthExpired callback on MMissingToken")
	}
}

func TestSplitTransportResetConnectionsDuringActiveSync(t *testing.T) {
	var syncCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/_matrix/client/v3/sync":
			if syncCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"next_batch":"b1"}`))

				return
			}

			_, _ = w.Write([]byte(`{"next_batch":"b2"}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	tr, ok := newTransport(&options{timeout: 5 * time.Second}).(*splitTransport)
	if !ok {
		t.Fatalf("expected *splitTransport, got %T", tr)
	}

	client := &http.Client{Transport: tr}

	req1, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/_matrix/client/v3/sync", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}

	// Reset while resp1's body is still open, then close resp1 and issue req2 on the fresh pool.
	tr.ResetConnections()

	err = resp1.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	req2, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/_matrix/client/v3/sync", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}

	err = resp2.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	if syncCalls.Load() != 2 {
		t.Fatalf("expected 2 sync requests, got %d", syncCalls.Load())
	}
}

type limitedOrderHandler struct {
	mu      sync.Mutex
	order   []string
	reconn  []ReconnectInfo
	after   []map[id.RoomID]string
	readyCh chan struct{}
	once    sync.Once
}

func (h *limitedOrderHandler) Ready() {
	h.once.Do(func() { close(h.readyCh) })
}

func (h *limitedOrderHandler) OnMessage(msg *Message) {
	h.mu.Lock()
	h.order = append(h.order, "msg:"+string(msg.EventID))
	h.mu.Unlock()
}

func (h *limitedOrderHandler) OnReaction(*Reaction) {}

func (h *limitedOrderHandler) OnLimitedTimelineBefore(limited map[id.RoomID]string) {
	h.mu.Lock()
	h.order = append(h.order, "before:"+limited["!r1:example.org"])
	h.mu.Unlock()
}

func (h *limitedOrderHandler) OnLimitedTimelineAfter(limited map[id.RoomID]string) {
	h.mu.Lock()
	h.order = append(h.order, "after:"+limited["!r1:example.org"])
	h.after = append(h.after, limited)
	h.mu.Unlock()
}

func (h *limitedOrderHandler) OnReconnectInfo(info ReconnectInfo) {
	h.mu.Lock()
	h.order = append(h.order, "reconn:"+info.LimitedRooms["!r1:example.org"])
	h.reconn = append(h.reconn, info)
	h.mu.Unlock()
}

func TestReadySyncerLimitedTimelineCallbacksOrderAndConnectedBurst(t *testing.T) {
	var syncCalls atomic.Int32

	srv := newSyncTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch syncCalls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"next_batch":"b1","rooms":{"join":{"!r1:example.org":{"timeline":{"events":[]}}}}}`))
		case 2:
			// Connected >50-event burst (Timeline.Limited == true without prior disconnect).
			_, _ = w.Write([]byte(`{
				"next_batch":"b2",
				"rooms":{"join":{"!r1:example.org":{"timeline":{
					"limited":true,
					"prev_batch":"prev-burst",
					"events":[{"type":"m.room.message","event_id":"$burst1","sender":"@bob:example.org","origin_server_ts":1700000000100,"content":{"msgtype":"m.text","body":"tail"}}]
				}}}}
			}`))
		case 3:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"bad gateway"}`))
		case 4:
			// Reconnect recovery sync with Timeline.Limited == true.
			_, _ = w.Write([]byte(`{
				"next_batch":"b3",
				"rooms":{"join":{"!r1:example.org":{"timeline":{
					"limited":true,
					"prev_batch":"prev-reconn",
					"events":[{"type":"m.room.message","event_id":"$reconn1","sender":"@bob:example.org","origin_server_ts":1700000000200,"content":{"msgtype":"m.text","body":"recovered"}}]
				}}}}
			}`))
		default:
			<-r.Context().Done()
		}
	})
	defer srv.Close()

	h := &limitedOrderHandler{readyCh: make(chan struct{})}

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, h)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	defer c.Logout()

	deadline := time.Now().Add(5 * time.Second)

	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.order)
		h.mu.Unlock()

		if n >= 6 {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	h.mu.Lock()
	gotOrder := slices.Clone(h.order)
	reconnCount := len(h.reconn)
	afterCount := len(h.after)
	h.mu.Unlock()

	want := []string{
		"before:prev-burst",
		"msg:$burst1",
		"after:prev-burst",
		"before:prev-reconn",
		"msg:$reconn1",
		"reconn:prev-reconn",
	}

	if !slices.Equal(gotOrder, want) {
		t.Fatalf("callback order = %v, want %v", gotOrder, want)
	}

	if afterCount != 1 || reconnCount != 1 {
		t.Fatalf("expected 1 afterLimited and 1 reconnect callback, got after=%d reconn=%d", afterCount, reconnCount)
	}
}

type legacyReconnectLimitedHandler struct {
	mu    sync.Mutex
	order []string
}

func (h *legacyReconnectLimitedHandler) Ready()               {}
func (h *legacyReconnectLimitedHandler) OnMessage(m *Message) { h.record("msg:" + string(m.EventID)) }
func (h *legacyReconnectLimitedHandler) OnReaction(*Reaction) {}
func (h *legacyReconnectLimitedHandler) OnReconnect(time.Duration) {
	h.record("legacy-reconn")
}

func (h *legacyReconnectLimitedHandler) OnLimitedTimelineBefore(limited map[id.RoomID]string) {
	h.record("before:" + limited["!r1:example.org"])
}

func (h *legacyReconnectLimitedHandler) OnLimitedTimelineAfter(limited map[id.RoomID]string) {
	h.record("after:" + limited["!r1:example.org"])
}

func (h *legacyReconnectLimitedHandler) record(entry string) {
	h.mu.Lock()
	h.order = append(h.order, entry)
	h.mu.Unlock()
}

func TestReadySyncerLimitedAfterRunsOnReconnectWithoutReconnectInfoHandler(t *testing.T) {
	var syncCalls atomic.Int32

	srv := newSyncTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch syncCalls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"next_batch":"b1","rooms":{"join":{"!r1:example.org":{"timeline":{"events":[]}}}}}`))
		case 2:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"bad gateway"}`))
		case 3:
			_, _ = w.Write([]byte(`{
				"next_batch":"b2",
				"rooms":{"join":{"!r1:example.org":{"timeline":{
					"limited":true,
					"prev_batch":"prev-legacy",
					"events":[{"type":"m.room.message","event_id":"$rec1","sender":"@bob:example.org","origin_server_ts":1700000000100,"content":{"msgtype":"m.text","body":"tail"}}]
				}}}}
			}`))
		default:
			<-r.Context().Done()
		}
	})
	defer srv.Close()

	h := &legacyReconnectLimitedHandler{}

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, h)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	defer c.Logout()

	deadline := time.Now().Add(5 * time.Second)

	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.order)
		h.mu.Unlock()

		if n >= 4 {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	h.mu.Lock()
	got := slices.Clone(h.order)
	h.mu.Unlock()

	want := []string{
		"before:prev-legacy",
		"msg:$rec1",
		"legacy-reconn",
		"after:prev-legacy",
	}

	if !slices.Equal(got, want) {
		t.Fatalf("callback order = %v, want %v", got, want)
	}
}

func TestIsJoinedReadOnlyAndFiltersNonJoinedRooms(t *testing.T) {
	rootLogger, _ := newLoggers()

	mc, err := mautrix.NewClient("https://example.org", "@me:example.org", "tok")
	if err != nil {
		t.Fatal(err)
	}

	c := &Client{
		mc:             mc,
		logger:         rootLogger.WithField("prefix", "test"),
		channels:       make(map[id.RoomID]*Channel),
		dmChannels:     make(map[id.RoomID][]id.UserID),
		invitations:    make(map[id.RoomID]Invitation),
		leftRooms:      make(map[id.RoomID]struct{}),
		joinedRooms:    make(map[id.RoomID]struct{}),
		creatingDirect: make(map[id.UserID]int),
	}

	me := &User{ID: "@me:example.org"}
	bob := &User{ID: "@bob:example.org"}

	// Joined unnamed room: IsJoined returns true without mutating reportedName/listedAsChannel or starting nameHealing.
	unnamed := &Channel{ID: "!unnamed:example.org", Members: map[id.UserID]*User{me.ID: me, bob.ID: bob, "@carol:example.org": {ID: "@carol:example.org"}}}
	c.channels[unnamed.ID] = unnamed
	c.joinedRooms[unnamed.ID] = struct{}{}

	// Joined DM where peer left (members == 1, in joinedRooms): still joined.
	soloDM := &Channel{ID: "!solodm:example.org", IsDirect: true, Members: map[id.UserID]*User{me.ID: me}}
	c.channels[soloDM.ID] = soloDM
	c.dmChannels[soloDM.ID] = []id.UserID{bob.ID}
	c.joinedRooms[soloDM.ID] = struct{}{}

	// Departed DM still present in m.direct: must return false.
	leftDM := &Channel{ID: "!leftdm:example.org", IsDirect: true, Members: map[id.UserID]*User{me.ID: me, bob.ID: bob}}
	c.channels[leftDM.ID] = leftDM
	c.dmChannels[leftDM.ID] = []id.UserID{bob.ID}
	c.leftRooms[leftDM.ID] = struct{}{}

	// Pending invited DM: must return false.
	invitedDM := &Channel{ID: "!invited:example.org", IsDirect: true, Members: map[id.UserID]*User{bob.ID: bob}}
	c.channels[invitedDM.ID] = invitedDM
	c.dmChannels[invitedDM.ID] = []id.UserID{bob.ID}
	c.invitations[invitedDM.ID] = Invitation{RoomID: invitedDM.ID}

	// Unjoined m.direct room (members == 0): must return false.
	unjoinedDM := &Channel{ID: "!unjoined:example.org", IsDirect: true, Members: map[id.UserID]*User{}}
	c.channels[unjoinedDM.ID] = unjoinedDM
	c.dmChannels[unjoinedDM.ID] = []id.UserID{bob.ID}

	// Unjoined m.direct room (members == 1, absent from joinedRooms): must return false.
	unjoinedSoloDM := &Channel{ID: "!unjoinedsolo:example.org", IsDirect: true, Members: map[id.UserID]*User{me.ID: me}}
	c.channels[unjoinedSoloDM.ID] = unjoinedSoloDM
	c.dmChannels[unjoinedSoloDM.ID] = []id.UserID{bob.ID}

	// Direct room still being created by SendDirect: must return false until marked direct.
	creatingPeer := id.UserID("@creating:example.org")
	creatingDM := &Channel{ID: "!creating:example.org", Members: map[id.UserID]*User{me.ID: me, creatingPeer: {ID: creatingPeer}}}
	c.channels[creatingDM.ID] = creatingDM
	c.joinedRooms[creatingDM.ID] = struct{}{}
	c.creatingDirect[creatingPeer] = 1

	if !c.IsJoined(unnamed.ID) || !c.IsJoined(soloDM.ID) {
		t.Fatal("expected joined rooms to report IsJoined == true")
	}

	if unnamed.reportedName != "" || unnamed.listedAsChannel {
		t.Fatalf("IsJoined mutated room state: reportedName=%q listed=%v", unnamed.reportedName, unnamed.listedAsChannel)
	}

	if _, healing := c.nameHealing.Load(unnamed.ID); healing {
		t.Fatal("IsJoined must not trigger background name healing")
	}

	for _, id := range []id.RoomID{"", "!unknown:example.org", leftDM.ID, invitedDM.ID, unjoinedDM.ID, unjoinedSoloDM.ID, creatingDM.ID} {
		if c.IsJoined(id) {
			t.Fatalf("expected IsJoined(%s) == false", id)
		}
	}
}

func TestWithLogLevelOptionsAppliedBeforeLogin(t *testing.T) {
	srv := newSyncTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("since") == "" {
			_, _ = w.Write([]byte(`{"next_batch":"b1"}`))

			return
		}

		<-r.Context().Done()
	})
	defer srv.Close()

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "test-token",
	}, newSyncTestHandler(), WithLogLevel("debug"), WithLogAPICalls("trace"))
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	defer c.Logout()

	if c.rootLogger.GetLevel() != logrus.DebugLevel {
		t.Fatalf("rootLogger level = %s, want debug", c.rootLogger.GetLevel())
	}

	if c.rootAPILogger.GetLevel() != logrus.TraceLevel {
		t.Fatalf("rootAPILogger level = %s, want trace", c.rootAPILogger.GetLevel())
	}
}

type dedupTestHandler struct {
	msgs      int
	edits     int
	reactions int
	redacts   int
	members   []*MemberChange
}

func (h *dedupTestHandler) Ready()                    {}
func (h *dedupTestHandler) OnMessage(*Message)        { h.msgs++ }
func (h *dedupTestHandler) OnEdit(*Edit)              { h.edits++ }
func (h *dedupTestHandler) OnReaction(*Reaction)      { h.reactions++ }
func (h *dedupTestHandler) OnRedaction(*Redaction)    { h.redacts++ }
func (h *dedupTestHandler) OnMember(mc *MemberChange) { h.members = append(h.members, mc) }

func TestLiveEventDedupAndMemberTimestamp(t *testing.T) {
	rootLogger, _ := newLoggers()

	mc, err := mautrix.NewClient("https://example.org", "@me:example.org", "tok")
	if err != nil {
		t.Fatal(err)
	}

	evCache, _ := lru.New[id.EventID, *event.Event](64)
	seenCache, _ := lru.New[id.EventID, struct{}](64)
	h := &dedupTestHandler{}

	c := &Client{
		mc:             mc,
		handler:        h,
		logger:         rootLogger.WithField("prefix", "test"),
		channels:       make(map[id.RoomID]*Channel),
		users:          make(map[id.UserID]*User),
		nameDirty:      make(map[id.RoomID]struct{}),
		eventCache:     evCache,
		seenLiveEvents: seenCache,
	}
	c.synced.Store(true)

	const roomID id.RoomID = "!r1:example.org"

	msgEv := &event.Event{
		ID:        "$m1",
		RoomID:    roomID,
		Sender:    "@bob:example.org",
		Type:      event.EventMessage,
		Timestamp: 1700000000100,
		Content:   event.Content{Parsed: &event.MessageEventContent{MsgType: event.MsgText, Body: "hi"}},
	}
	editEv := &event.Event{
		ID:        "$e1",
		RoomID:    roomID,
		Sender:    "@bob:example.org",
		Type:      event.EventMessage,
		Timestamp: 1700000000200,
		Content: event.Content{Parsed: &event.MessageEventContent{
			MsgType:    event.MsgText,
			Body:       "* hi2",
			NewContent: &event.MessageEventContent{MsgType: event.MsgText, Body: "hi2"},
			RelatesTo:  &event.RelatesTo{Type: event.RelReplace, EventID: "$m1"},
		}},
	}
	reactEv := &event.Event{
		ID:        "$rx1",
		RoomID:    roomID,
		Sender:    "@bob:example.org",
		Type:      event.EventReaction,
		Timestamp: 1700000000300,
		Content:   event.Content{Parsed: &event.ReactionEventContent{RelatesTo: event.RelatesTo{EventID: "$m1", Key: "👍"}}},
	}
	redactEv := &event.Event{
		ID:        "$rd1",
		RoomID:    roomID,
		Sender:    "@bob:example.org",
		Type:      event.EventRedaction,
		Redacts:   "$m1",
		Timestamp: 1700000000400,
		Content:   event.Content{Parsed: &event.RedactionEventContent{Redacts: "$m1"}},
	}

	stateKey := "@bob:example.org"
	memberEv := &event.Event{
		ID:        "$mem1",
		RoomID:    roomID,
		Sender:    "@bob:example.org",
		StateKey:  &stateKey,
		Type:      event.StateMember,
		Timestamp: 1700000000500,
		Content:   event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Bob"}},
	}

	for range 2 {
		c.noteTimeline(&mautrix.RespSync{
			Rooms: mautrix.RespSyncRooms{
				Join: map[id.RoomID]*mautrix.SyncJoinedRoom{
					roomID: {Timeline: mautrix.SyncTimeline{SyncEventsList: mautrix.SyncEventsList{Events: []*event.Event{msgEv, editEv, reactEv, redactEv}}}},
				},
			},
		}, false)

		c.handleMessage(t.Context(), msgEv)
		c.handleMessage(t.Context(), editEv)
		c.handleReaction(t.Context(), reactEv)
		c.handleRedaction(t.Context(), redactEv)
		c.handleMember(t.Context(), memberEv)
	}

	if h.msgs != 1 || h.edits != 1 || h.reactions != 1 || h.redacts != 1 || len(h.members) != 1 {
		t.Fatalf("expected each live event once, got msgs=%d edits=%d reactions=%d redacts=%d members=%d",
			h.msgs, h.edits, h.reactions, h.redacts, len(h.members))
	}

	if h.members[0].Timestamp != 1700000000500 {
		t.Fatalf("MemberChange.Timestamp = %d, want 1700000000500", h.members[0].Timestamp)
	}

	ch := c.channels[roomID]
	ch.RLock()
	pending := len(ch.pending)
	ch.RUnlock()

	if pending != 0 {
		t.Fatalf("expected duplicate live events to resolve pending entries, got %d pending", pending)
	}
}

type mockCloseCrypto struct {
	mautrix.CryptoHelper

	onClose func()
}

func (m *mockCloseCrypto) Close() error {
	if m.onClose != nil {
		m.onClose()
	}

	return nil
}

type mockCloseVerification struct {
	VerificationController

	closed atomic.Bool
}

func (m *mockCloseVerification) Close() {
	m.closed.Store(true)
}

func TestLogoutAwaitsBackgroundWorkAndClosesVerificationBeforeCrypto(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	release := make(chan struct{})

	var (
		bgDone       atomic.Bool
		closedEarly  atomic.Bool
		cryptoClosed atomic.Bool
	)

	verif := &mockCloseVerification{}
	c := &Client{
		ctx:          ctx,
		cancel:       cancel,
		verification: verif,
		crypto: &mockCloseCrypto{
			onClose: func() {
				if !bgDone.Load() || !verif.closed.Load() {
					closedEarly.Store(true)
				}

				cryptoClosed.Store(true)
			},
		},
	}

	if !c.spawnBackground(func() {
		close(started)
		<-release
		bgDone.Store(true)
	}) {
		t.Fatal("expected spawnBackground to succeed before Logout")
	}

	<-started

	logoutDone := make(chan struct{})

	go func() {
		defer close(logoutDone)

		c.Logout()
	}()

	// Logout must wait for the background goroutine before closing crypto.
	select {
	case <-logoutDone:
		t.Fatal("Logout returned while background goroutine was still running")
	case <-time.After(30 * time.Millisecond):
	}

	// Post-logout spawns must be rejected cleanly without racing bgWG.Wait.
	if c.spawnBackground(func() { t.Error("background task ran after Logout") }) {
		t.Fatal("expected spawnBackground to return false after Logout began")
	}

	close(release)

	select {
	case <-logoutDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Logout")
	}

	if !cryptoClosed.Load() || !verif.closed.Load() {
		t.Fatalf("expected verification and crypto to close, got verif=%v crypto=%v", verif.closed.Load(), cryptoClosed.Load())
	}

	if closedEarly.Load() {
		t.Fatal("crypto.Close ran before background work or verification.Close completed")
	}
}

type userUpdateTestHandler struct {
	members []*MemberChange
	updates []*UserUpdate
	msgs    []*Message
}

func (h *userUpdateTestHandler) Ready()                     {}
func (h *userUpdateTestHandler) OnMessage(m *Message)       { h.msgs = append(h.msgs, m) }
func (h *userUpdateTestHandler) OnReaction(*Reaction)       {}
func (h *userUpdateTestHandler) OnMember(m *MemberChange)   { h.members = append(h.members, m) }
func (h *userUpdateTestHandler) OnUserUpdate(u *UserUpdate) { h.updates = append(h.updates, u) }

func newUserUpdateTestClient(t *testing.T) (*Client, *userUpdateTestHandler) {
	t.Helper()

	rootLogger, _ := newLoggers()

	mc, err := mautrix.NewClient("https://example.org", "@me:example.org", "tok")
	if err != nil {
		t.Fatal(err)
	}

	evCache, _ := lru.New[id.EventID, *event.Event](64)
	seenCache, _ := lru.New[id.EventID, struct{}](64)
	h := &userUpdateTestHandler{}

	c := &Client{
		mc:             mc,
		handler:        h,
		logger:         rootLogger.WithField("prefix", "test"),
		channels:       make(map[id.RoomID]*Channel),
		users:          make(map[id.UserID]*User),
		nameDirty:      make(map[id.RoomID]struct{}),
		eventCache:     evCache,
		seenLiveEvents: seenCache,
	}

	return c, h
}

func TestUserUpdateOnProfileAndBotChanges(t *testing.T) {
	c, h := newUserUpdateTestClient(t)

	const roomID id.RoomID = "!r1:example.org"

	aliceKey := "@alice:example.org"

	// Initial sync seeds Alice as joined with Displayname "Alice".
	c.handleMember(t.Context(), &event.Event{
		ID:       "$init-join",
		RoomID:   roomID,
		Sender:   "@alice:example.org",
		StateKey: &aliceKey,
		Type:     event.StateMember,
		Content:  event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Alice"}},
	})

	c.synced.Store(true)

	// Profile-only display name change while already joined: emits OnUserUpdate, NOT spurious OnMember.
	c.handleMember(t.Context(), &event.Event{
		ID:       "$rename-1",
		RoomID:   roomID,
		Sender:   "@alice:example.org",
		StateKey: &aliceKey,
		Type:     event.StateMember,
		Content:  event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Alice Renamed"}},
	})

	if len(h.members) != 0 {
		t.Fatalf("expected no OnMember on profile-only rename, got %d", len(h.members))
	}

	if len(h.updates) != 1 || h.updates[0].OldDisplayName != "Alice" || h.updates[0].DisplayName != "Alice Renamed" || h.updates[0].Bot {
		t.Fatalf("unexpected profile UserUpdate: %+v", h.updates)
	}

	// Non-join kick/ban/invite with empty displayname must NOT wipe Alice's global profile or emit OnUserUpdate.
	c.handleMember(t.Context(), &event.Event{
		ID:       "$kick-1",
		RoomID:   "!r2:example.org",
		Sender:   "@mod:example.org",
		StateKey: &aliceKey,
		Type:     event.StateMember,
		Content:  event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipLeave, Displayname: ""}},
	})

	if len(h.updates) != 1 {
		t.Fatalf("expected kick with empty displayname not to emit UserUpdate, got %+v", h.updates)
	}

	if got := c.DisplayName("@alice:example.org"); got != "Alice Renamed" {
		t.Fatalf("expected Alice global display name preserved after kick, got %q", got)
	}

	// Authoritative join event clearing displayname still emits OnUserUpdate.
	c.handleMember(t.Context(), &event.Event{
		ID:       "$clear-1",
		RoomID:   roomID,
		Sender:   "@alice:example.org",
		StateKey: &aliceKey,
		Type:     event.StateMember,
		Content:  event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipJoin, Displayname: ""}},
	})

	if len(h.updates) != 2 || h.updates[1].OldDisplayName != "Alice Renamed" || h.updates[1].DisplayName != "" {
		t.Fatalf("expected authoritative join clear to emit UserUpdate, got %+v", h.updates)
	}

	// Bot classification transitions emit OnUserUpdate (notice -> Bot=true, text -> Bot=false).
	c.noteSender("@alice:example.org", event.MsgNotice)
	c.noteSender("@alice:example.org", event.MsgText)

	if len(h.updates) != 4 || !h.updates[2].Bot || h.updates[3].Bot {
		t.Fatalf("expected bot transitions true->false in OnUserUpdate, got %+v", h.updates)
	}
}

func TestNonThreadedReplyPopulatesParentID(t *testing.T) {
	c, h := newUserUpdateTestClient(t)
	c.synced.Store(true)

	const roomID id.RoomID = "!r1:example.org"

	// Non-threaded Matrix rich reply (m.in_reply_to without m.thread) populates ParentID in live & history paths.
	richReply := &event.Event{
		ID:        "$reply1",
		RoomID:    roomID,
		Sender:    "@alice:example.org",
		Type:      event.EventMessage,
		Timestamp: 1700000000600,
		Content: event.Content{Parsed: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    "> <@bob:example.org> hi\n\nmy reply",
			RelatesTo: &event.RelatesTo{
				InReplyTo: &event.InReplyTo{EventID: "$orig1"},
			},
		}},
	}

	c.handleMessage(t.Context(), richReply)

	if len(h.msgs) != 1 || h.msgs[0].ParentID != "$orig1" {
		t.Fatalf("expected live non-threaded reply ParentID=$orig1, got %+v", h.msgs)
	}

	histMsg := c.messageFromEvent(t.Context(), richReply)
	if histMsg == nil || histMsg.ParentID != "$orig1" {
		t.Fatalf("expected historical non-threaded reply ParentID=$orig1, got %+v", histMsg)
	}

	// Threaded reply still uses RelatesTo.EventID (the thread root).
	threadReply := &event.Event{
		ID:        "$thread1",
		RoomID:    roomID,
		Sender:    "@alice:example.org",
		Type:      event.EventMessage,
		Timestamp: 1700000000700,
		Content: event.Content{Parsed: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    "in thread",
			RelatesTo: &event.RelatesTo{
				Type:      event.RelThread,
				EventID:   "$root1",
				InReplyTo: &event.InReplyTo{EventID: "$prev1"},
			},
		}},
	}

	c.handleMessage(t.Context(), threadReply)

	if len(h.msgs) != 2 || h.msgs[1].ParentID != "$root1" {
		t.Fatalf("expected threaded reply ParentID=$root1, got %+v", h.msgs)
	}
}
