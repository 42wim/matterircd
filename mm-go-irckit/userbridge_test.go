package irckit

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

const (
	testBridgeUser     = "testalice"
	testBridgeTeam     = "testteam"
	testBridgeTeamName = "testteamname"
	testPendingChan    = "ch1"
	testResolveHost    = "localhost"
	testEventPosted    = "posted"
)

type nopNetConn struct{}

func (nopNetConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (nopNetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (nopNetConn) Close() error                     { return nil }
func (nopNetConn) LocalAddr() net.Addr              { return nil }
func (nopNetConn) RemoteAddr() net.Addr             { return nil }
func (nopNetConn) SetDeadline(time.Time) error      { return nil }
func (nopNetConn) SetReadDeadline(time.Time) error  { return nil }
func (nopNetConn) SetWriteDeadline(time.Time) error { return nil }

type replayTestBridge struct {
	bridge.Bridger

	protocol         string
	cfg              *config.Config
	me               *bridge.UserInfo
	channels         []*bridge.ChannelInfo
	getChannelUsers  func(ctx context.Context, channelID string) ([]*bridge.UserInfo, error)
	getReplayEvents  func(ctx context.Context, channelID string, since int64) []*bridge.Event
	isDMChannelName  func(channelName string) bool
	getDMUser        func(ctx context.Context, channelName string) *bridge.UserInfo
	getDMOtherUserID func(channelName, myUserID string) (string, bool)

	mu          sync.Mutex
	viewedCalls []string
	statusCalls []string
	whoisCalls  []string
}

func (b *replayTestBridge) Protocol() string {
	return b.protocol
}

func (b *replayTestBridge) BridgeConfig() *config.BridgeConfig {
	if b.cfg == nil {
		return &config.BridgeConfig{}
	}

	rc := b.cfg.Current()

	switch b.protocol {
	case serviceMatrix:
		return &rc.Matrix.Bridge
	case serviceSlack:
		return &rc.Slack.Bridge
	case serviceGoogleChat:
		return &rc.GoogleChat.Bridge
	case serviceMsTeams:
		return &rc.MSTeams.Bridge
	case serviceRocketChat:
		return &rc.RocketChat.Bridge
	case serviceSignal:
		return &rc.Signal.Bridge
	case serviceWhatsApp:
		return &rc.WhatsApp.Bridge
	case serviceMastodon:
		return &rc.Mastodon.Bridge
	default:
		return &rc.Mattermost.Bridge
	}
}

func (b *replayTestBridge) FormatterConfig() *config.FormatterConfig {
	return &config.FormatterConfig{}
}

func (b *replayTestBridge) GetMe() *bridge.UserInfo {
	if b.me != nil {
		return b.me
	}

	return &bridge.UserInfo{User: testBridgeUser, Nick: testBridgeUser, TeamID: testBridgeTeam}
}

func (b *replayTestBridge) GetUsers() []*bridge.UserInfo {
	return nil
}

func (b *replayTestBridge) GetUserCount() int {
	return 0
}

func (b *replayTestBridge) GetUser(_ context.Context, userID string) *bridge.UserInfo {
	b.mu.Lock()
	b.whoisCalls = append(b.whoisCalls, "GetUser:"+userID)
	b.mu.Unlock()

	return nil
}

func (b *replayTestBridge) GetUserChannels(_ context.Context, userID string) ([]string, error) {
	b.mu.Lock()
	b.whoisCalls = append(b.whoisCalls, "GetUserChannels:"+userID)
	b.mu.Unlock()

	return nil, nil
}

func (b *replayTestBridge) StatusUser(_ context.Context, userID string) (string, error) {
	b.mu.Lock()
	b.whoisCalls = append(b.whoisCalls, "StatusUser:"+userID)
	b.mu.Unlock()

	return "", nil
}

func (b *replayTestBridge) GetChannels() []*bridge.ChannelInfo {
	return b.channels
}

func (b *replayTestBridge) GetChannel(_ context.Context, channelID string) (*bridge.ChannelInfo, error) {
	return &bridge.ChannelInfo{ID: channelID, Name: channelID, TeamID: testBridgeTeam}, nil
}

func (b *replayTestBridge) GetChannelName(_ context.Context, channelID string) string {
	return "#" + channelID
}

func (b *replayTestBridge) GetTeamName(_ context.Context, _ string) string {
	return testBridgeTeamName
}

func (b *replayTestBridge) GetChannelUsers(ctx context.Context, channelID string) ([]*bridge.UserInfo, error) {
	if b.getChannelUsers != nil {
		return b.getChannelUsers(ctx, channelID)
	}

	return nil, nil
}

func (b *replayTestBridge) IsChannelMember(_ string) bool {
	return true
}

func (b *replayTestBridge) IsDMChannelName(channelName string) bool {
	if b.isDMChannelName != nil {
		return b.isDMChannelName(channelName)
	}

	return false
}

func (b *replayTestBridge) GetDMUser(ctx context.Context, channelName string) *bridge.UserInfo {
	if b.getDMUser != nil {
		return b.getDMUser(ctx, channelName)
	}

	return nil
}

func (b *replayTestBridge) GetDMOtherUserID(channelName, myUserID string) (string, bool) {
	if b.getDMOtherUserID != nil {
		return b.getDMOtherUserID(channelName, myUserID)
	}

	return "", false
}

func (b *replayTestBridge) Topic(_ context.Context, _ string) string {
	return ""
}

func (b *replayTestBridge) GetLastViewedAt(_ context.Context, _ string) int64 {
	return 0
}

func (b *replayTestBridge) GetReplayEvents(ctx context.Context, channelID string, since int64) []*bridge.Event {
	if b.getReplayEvents != nil {
		return b.getReplayEvents(ctx, channelID, since)
	}

	return []*bridge.Event{}
}

func (b *replayTestBridge) UpdateLastViewed(_ context.Context, channelID string) {
	b.mu.Lock()
	b.viewedCalls = append(b.viewedCalls, channelID)
	b.mu.Unlock()
}

func (b *replayTestBridge) Logout(_ context.Context) error {
	return nil
}

func (b *replayTestBridge) HasCustomStatus(_ string) bool {
	return false
}

func (b *replayTestBridge) SetStatus(_ context.Context, status string) error {
	b.mu.Lock()
	b.statusCalls = append(b.statusCalls, status)
	b.mu.Unlock()

	return nil
}

func (b *replayTestBridge) viewedCount(channelID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()

	count := 0

	for _, id := range b.viewedCalls {
		if id == channelID {
			count++
		}
	}

	return count
}

var (
	emptyBoltDBOnce   sync.Once
	emptyBoltDBBytes  []byte
	emptyBoltDBErr    error
	testConfigDir     string
	testConfigCacheMu sync.Mutex
	testConfigCache   = make(map[string]*config.Config)
	testConfigSeq     int
)

func TestMain(m *testing.M) {
	l := logrus.New()
	l.SetOutput(io.Discard)
	SetLogger(logrus.NewEntry(l))

	dir, err := os.MkdirTemp("", "matterircd-irckit-testcfg-*")
	if err == nil {
		testConfigDir = dir
	}

	code := m.Run()

	if testConfigDir != "" {
		_ = os.RemoveAll(testConfigDir)
	}

	os.Exit(code)
}

func loadCachedTestConfig(t testing.TB, tomlContent string) *config.Config {
	t.Helper()

	testConfigCacheMu.Lock()
	defer testConfigCacheMu.Unlock()

	if cfg, ok := testConfigCache[tomlContent]; ok {
		return cfg
	}

	baseDir := testConfigDir
	if baseDir == "" {
		baseDir = t.TempDir()
	}

	testConfigSeq++
	cfgPath := filepath.Join(baseDir, fmt.Sprintf("cfg-%d.toml", testConfigSeq))

	if tomlContent != "" {
		err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	testConfigCache[tomlContent] = cfg

	return cfg
}

func openTestBoltDB(t testing.TB, dbPath string) *bolt.DB {
	t.Helper()

	emptyBoltDBOnce.Do(func() {
		tmplPath := filepath.Join(t.TempDir(), "bolt-template.db")

		db, err := bolt.Open(tmplPath, 0o600, &bolt.Options{
			Timeout:        time.Second,
			NoSync:         true,
			NoGrowSync:     true,
			NoFreelistSync: true,
		})
		if err != nil {
			emptyBoltDBErr = err

			return
		}

		err = db.Close()
		if err != nil {
			emptyBoltDBErr = err

			return
		}

		emptyBoltDBBytes, emptyBoltDBErr = os.ReadFile(tmplPath)
	})

	if emptyBoltDBErr != nil {
		t.Fatalf("init test bolt template: %v", emptyBoltDBErr)
	}

	_, statErr := os.Stat(dbPath)
	if os.IsNotExist(statErr) {
		err := os.WriteFile(dbPath, emptyBoltDBBytes, 0o600)
		if err != nil {
			t.Fatalf("write test bolt template: %v", err)
		}
	}

	db, err := bolt.Open(dbPath, 0o600, &bolt.Options{
		Timeout:        time.Second,
		NoSync:         true,
		NoGrowSync:     true,
		NoFreelistSync: true,
	})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	return db
}

func newTestUserBridge(t *testing.T, tomlContent string, br *replayTestBridge) (*User, *bolt.DB) {
	t.Helper()

	cfg := loadCachedTestConfig(t, tomlContent)
	br.cfg = cfg

	dbPath := filepath.Join(t.TempDir(), "lastviewed.db")
	db := openTestBoltDB(t, dbPath)

	srv := NewServer("matterircd")
	u := NewUserBridge(nopNetConn{}, srv, cfg, map[string]*bolt.DB{"default": db})
	u.User = testBridgeUser
	u.Nick = testBridgeUser
	u.Me = true
	u.setBridgeLocked(br)
	u.loginReady.Store(true)

	t.Cleanup(func() {
		if u.cancel != nil {
			u.cancel()
		}

		u.stopEventLoop()
	})

	return u, db
}

func readSavedLastViewed(t *testing.T, db *bolt.DB, u *User, channelID string) (int64, bool) {
	t.Helper()

	u.flushLastViewedAt()

	return readSavedLastViewedRaw(t, db, u, channelID)
}

func readSavedLastViewedRaw(t *testing.T, db *bolt.DB, u *User, channelID string) (int64, bool) {
	t.Helper()

	var (
		ts    int64
		found bool
	)

	err := db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(u.dbBucketName())
		if b == nil {
			return nil
		}

		v := b.Get([]byte(channelID))
		if len(v) != 8 {
			return nil
		}

		found = true

		for i := range 8 {
			ts |= int64(v[i]) << (8 * i)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return ts, found
}

func TestPendingReplayGuards(t *testing.T) {
	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = 25 * time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const (
		earlierTS = int64(1000)
		newerTS   = int64(5000)
	)

	u.saveLastViewedAt(testPendingChan, earlierTS)

	got, ok := readSavedLastViewed(t, db, u, testPendingChan)
	assert.True(t, ok)
	assert.Equal(t, earlierTS, got)

	assert.False(t, u.isPendingReplay(""))
	u.clearPendingReplay("")
	u.markPendingReplay([]*bridge.ChannelInfo{nil, {ID: ""}})
	assert.False(t, u.isPendingReplay(testPendingChan))

	// Trigger updateLastViewed before marking pending, then mark pending during its sleep window.
	u.updateLastViewed(testPendingChan)
	u.markPendingReplay([]*bridge.ChannelInfo{{ID: testPendingChan}})
	assert.True(t, u.isPendingReplay(testPendingChan))

	time.Sleep(40 * time.Millisecond)
	assert.Equal(t, 0, br.viewedCount(testPendingChan))

	u.saveLastViewedAt(testPendingChan, newerTS)

	got, ok = readSavedLastViewed(t, db, u, testPendingChan)
	assert.True(t, ok)
	assert.Equal(t, earlierTS, got)

	// Unrelated channels remain writable while testPendingChan is pending.
	u.saveLastViewedAt("ch2", newerTS)

	got2, ok2 := readSavedLastViewed(t, db, u, "ch2")
	assert.True(t, ok2)
	assert.Equal(t, newerTS, got2)
}

func TestPendingReplayRefcount(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const (
		earlierTS = int64(1000)
		newerTS   = int64(5000)
	)

	u.saveLastViewedAt(testPendingChan, earlierTS)

	// Overlapping mark increments the refcount so one clear keeps the channel protected.
	u.markPendingReplay([]*bridge.ChannelInfo{{ID: testPendingChan}})
	u.markPendingReplay([]*bridge.ChannelInfo{{ID: testPendingChan}})
	u.clearPendingReplay(testPendingChan)
	assert.True(t, u.isPendingReplay(testPendingChan))

	u.saveLastViewedAt(testPendingChan, newerTS)

	got, ok := readSavedLastViewed(t, db, u, testPendingChan)
	assert.True(t, ok)
	assert.Equal(t, earlierTS, got)

	// Second clear drops protection and allows cursor updates again.
	u.clearPendingReplay(testPendingChan)
	assert.False(t, u.isPendingReplay(testPendingChan))

	u.saveLastViewedAt(testPendingChan, newerTS)

	got, ok = readSavedLastViewed(t, db, u, testPendingChan)
	assert.True(t, ok)
	assert.Equal(t, newerTS, got)
}

func runWorkerForChannels(u *User, channels []*bridge.ChannelInfo, beforeWorker func()) {
	u.markPendingReplay(channels)

	if beforeWorker != nil {
		beforeWorker()
	}

	chQueue := make(chan *bridge.ChannelInfo, len(channels))
	for _, ch := range channels {
		chQueue <- ch
	}

	close(chQueue)

	throttle := time.NewTicker(time.Millisecond)
	defer throttle.Stop()

	u.addUserToChannelWorker(chQueue, throttle, logger)
}

func TestAddUserToChannelWorkerPendingReplaySuccess(t *testing.T) {
	const chOK = "ch-ok"

	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	seededTS := time.Now().Add(-2 * time.Hour).UnixMilli()
	liveTS := time.Now().Add(-time.Minute).UnixMilli()

	var (
		mu          sync.Mutex
		replaySince = make(map[string]int64)
		u           *User
		db          *bolt.DB
	)

	br := &replayTestBridge{
		protocol: serviceMatrix,
		getReplayEvents: func(_ context.Context, channelID string, since int64) []*bridge.Event {
			mu.Lock()
			replaySince[channelID] = since
			mu.Unlock()

			return []*bridge.Event{}
		},
	}

	u, db = newTestUserBridge(t, "[matrix]\nDisableAutoView = false\n", br)
	u.saveLastViewedAt(chOK, seededTS)

	runWorkerForChannels(u, []*bridge.ChannelInfo{
		{ID: chOK, Name: "ok", TeamID: testBridgeTeam, LastPostAt: liveTS},
	}, func() {
		// Simulate live traffic arriving while chOK is queued ahead of its worker.
		u.saveLastViewedAt(chOK, liveTS)
		u.updateLastViewed(chOK)
	})

	mu.Lock()
	assert.Equal(t, seededTS, replaySince[chOK])
	mu.Unlock()
	assert.False(t, u.isPendingReplay(chOK))

	tsOK, ok := readSavedLastViewed(t, db, u, chOK)
	assert.True(t, ok)
	assert.Greater(t, tsOK, liveTS)

	assert.Eventually(t, func() bool {
		return br.viewedCount(chOK) == 1
	}, time.Second, 5*time.Millisecond)
}

func TestAddUserToChannelWorkerPendingReplaySkipsAndFailure(t *testing.T) {
	const (
		chLazySkip   = "ch-lazy-skip"
		chReplayFail = "ch-replay-fail"
	)

	tomlCfg := "[matrix]\nEnableLazyJoin = true\nLazyJoinDuration = \"24h\"\nDisableAutoView = false\n"
	seededTS := time.Now().Add(-2 * time.Hour).UnixMilli()
	liveTS := time.Now().Add(-time.Minute).UnixMilli()
	oldTS := time.Now().Add(-72 * time.Hour).UnixMilli()

	var (
		u  *User
		db *bolt.DB
	)

	br := &replayTestBridge{
		protocol: serviceMatrix,
		getChannelUsers: func(_ context.Context, channelID string) ([]*bridge.UserInfo, error) {
			if channelID == chReplayFail {
				u.saveLastViewedAt(chReplayFail, liveTS)
				u.updateLastViewed(chReplayFail) //nolint:contextcheck
			}

			return nil, nil
		},
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return nil
		},
	}

	u, db = newTestUserBridge(t, tomlCfg, br)
	u.saveLastViewedAt(chLazySkip, seededTS)
	u.saveLastViewedAt(chReplayFail, seededTS)

	runWorkerForChannels(u, []*bridge.ChannelInfo{
		{ID: chLazySkip, Name: "lazy", TeamID: testBridgeTeam, LastPostAt: oldTS},
		{ID: chReplayFail, Name: "fail", TeamID: testBridgeTeam, LastPostAt: liveTS},
	}, nil)

	// LazyJoin skip clears pendingReplay without overwriting BoltDB and re-enables future saves.
	assert.False(t, u.isPendingReplay(chLazySkip))

	tsLazy, ok := readSavedLastViewed(t, db, u, chLazySkip)
	assert.True(t, ok)
	assert.Equal(t, seededTS, tsLazy)

	u.saveLastViewedAt(chLazySkip, liveTS)

	tsLazy, _ = readSavedLastViewed(t, db, u, chLazySkip)
	assert.Equal(t, liveTS, tsLazy)

	// Failed replay clears pendingReplay while keeping the original cursor and skipping UpdateLastViewed.
	assert.False(t, u.isPendingReplay(chReplayFail))

	tsFail, ok := readSavedLastViewed(t, db, u, chReplayFail)
	assert.True(t, ok)
	assert.Equal(t, seededTS, tsFail)
	assert.Equal(t, 0, br.viewedCount(chReplayFail))
}

func TestAddUserToChannelWorkerCancelClearsPending(t *testing.T) {
	entered := make(chan struct{})

	br := &replayTestBridge{
		protocol: serviceMatrix,
		getChannelUsers: func(ctx context.Context, _ string) ([]*bridge.UserInfo, error) {
			close(entered)
			<-ctx.Done()

			return nil, ctx.Err()
		},
	}

	u, _ := newTestUserBridge(t, "", br)

	cancelCh := []*bridge.ChannelInfo{{
		ID:         "ch-cancel",
		Name:       "cancel",
		TeamID:     testBridgeTeam,
		LastPostAt: time.Now().UnixMilli(),
	}}
	u.markPendingReplay(cancelCh)

	cancelQueue := make(chan *bridge.ChannelInfo, 1)
	cancelQueue <- cancelCh[0]

	close(cancelQueue)

	throttle := time.NewTicker(time.Millisecond)
	defer throttle.Stop()

	done := make(chan struct{})

	go func() {
		defer close(done)

		u.addUserToChannelWorker(cancelQueue, throttle, logger)
	}()

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("worker did not enter GetChannelUsers")
	}

	u.cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not exit after cancel")
	}

	assert.False(t, u.isPendingReplay("ch-cancel"))
}

func TestAddUsersToChannelsDrainsPendingOnCancel(t *testing.T) {
	entered := make(chan struct{})

	var enteredOnce sync.Once

	nowMs := time.Now().UnixMilli()
	chans := []*bridge.ChannelInfo{
		{ID: "ch-a", Name: "a", TeamID: testBridgeTeam, LastPostAt: nowMs},
		{ID: "ch-b", Name: "b", TeamID: testBridgeTeam, LastPostAt: nowMs},
		{ID: "ch-c", Name: "c", TeamID: testBridgeTeam, LastPostAt: nowMs},
		{ID: "ch-d", Name: "d", TeamID: testBridgeTeam, LastPostAt: nowMs},
		{ID: "ch-e", Name: "e", TeamID: testBridgeTeam, LastPostAt: nowMs},
		{ID: "ch-f", Name: "f", TeamID: testBridgeTeam, LastPostAt: nowMs},
	}

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: chans,
		getChannelUsers: func(ctx context.Context, _ string) ([]*bridge.UserInfo, error) {
			enteredOnce.Do(func() {
				close(entered)
			})
			<-ctx.Done()

			return nil, ctx.Err()
		},
	}

	u, _ := newTestUserBridge(t, "", br)

	go u.addUsersToChannels()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for addUsersToChannels worker to start")
	}

	// Workers block on GetChannelUsers while remaining entries in channels drain after wg.Wait.
	u.cancel()

	assert.Eventually(t, func() bool {
		for _, ch := range chans {
			if u.isPendingReplay(ch.ID) {
				return false
			}

			if _, ok := u.getSavedSinceSnap(ch.ID); ok {
				return false
			}
		}

		return true
	}, 2*time.Second, 10*time.Millisecond)
}

func writeRawLastViewed(t *testing.T, db *bolt.DB, bucket []byte, channelID string, ts int64) {
	t.Helper()

	err := db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucket)
		if err != nil {
			return err
		}

		buf := make([]byte, 8)

		//nolint:gosec // test timestamps are non-negative UnixMilli values
		binary.LittleEndian.PutUint64(buf, uint64(ts))

		return b.Put([]byte(channelID), buf)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSavedSinceSnapshotPinsPreSyncCursor(t *testing.T) {
	const (
		chSeeded = "ch-snap-seeded"
		chAbsent = "ch-snap-absent"
		chLegacy = "ch-snap-legacy"
	)

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "[mattermost]\nReplayStrategy = \"saved\"\n", br)

	seededTS := time.Now().Add(-2 * time.Hour).UnixMilli()
	laterTS := time.Now().Add(-time.Minute).UnixMilli()
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()

	u.saveLastViewedAt(chSeeded, seededTS)
	writeRawLastViewed(t, db, []byte(u.User), chLegacy, seededTS)

	channels := []*bridge.ChannelInfo{{ID: chSeeded}, {ID: chAbsent}, {ID: chLegacy}}
	u.markPendingReplay(channels)

	// Bypass saveLastViewedAt to verify getChannelSince reads the upfront BoltDB snapshot.
	writeRawLastViewed(t, db, u.dbBucketName(), chSeeded, laterTS)
	writeRawLastViewed(t, db, u.dbBucketName(), chAbsent, laterTS)
	writeRawLastViewed(t, db, []byte(u.User), chLegacy, laterTS)

	since, src, inDB := u.getChannelSince(context.Background(), &bridge.ChannelInfo{ID: chSeeded, Name: "seeded"}, cutoff)
	assert.Equal(t, seededTS, since)
	assert.Equal(t, "stored", src)
	assert.True(t, inDB)

	since, src, inDB = u.getChannelSince(context.Background(), &bridge.ChannelInfo{ID: chAbsent, Name: "absent"}, cutoff)
	assert.Equal(t, cutoff, since)
	assert.Equal(t, "cutoff-fallback", src)
	assert.False(t, inDB)

	since, _, inDB = u.getChannelSince(context.Background(), &bridge.ChannelInfo{ID: chLegacy, Name: "legacy"}, cutoff)
	assert.Equal(t, seededTS, since)
	assert.True(t, inDB)

	for _, ch := range channels {
		u.clearPendingReplay(ch.ID)
		_, ok := u.getSavedSinceSnap(ch.ID)
		assert.False(t, ok)
	}

	since, _, inDB = u.getChannelSince(context.Background(), &bridge.ChannelInfo{ID: chSeeded, Name: "seeded"}, cutoff)
	assert.Equal(t, laterTS, since)
	assert.True(t, inDB)
}

func TestSavedSinceSnapshotRefcountAndServerOnly(t *testing.T) {
	const chRef = "ch-snap-ref"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "[mattermost]\nReplayStrategy = \"hybrid\"\n", br)

	seededTS := time.Now().Add(-2 * time.Hour).UnixMilli()
	laterTS := time.Now().Add(-time.Minute).UnixMilli()
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()

	u.saveLastViewedAt(chRef, seededTS)

	u.markPendingReplay([]*bridge.ChannelInfo{{ID: chRef}})
	u.markPendingReplay([]*bridge.ChannelInfo{{ID: chRef}})
	writeRawLastViewed(t, db, u.dbBucketName(), chRef, laterTS)

	u.clearPendingReplay(chRef)

	since, _, inDB := u.getChannelSince(context.Background(), &bridge.ChannelInfo{ID: chRef, Name: "ref"}, cutoff)
	assert.Equal(t, seededTS, since)
	assert.True(t, inDB)

	u.clearPendingReplay(chRef)

	since, _, inDB = u.getChannelSince(context.Background(), &bridge.ChannelInfo{ID: chRef, Name: "ref"}, cutoff)
	assert.Equal(t, laterTS, since)
	assert.True(t, inDB)

	uServer, _ := newTestUserBridge(t, "[mattermost]\nReplayStrategy = \"server\"\n", &replayTestBridge{protocol: serviceMattermost})
	uServer.markPendingReplay([]*bridge.ChannelInfo{{ID: chRef}})
	_, ok := uServer.getSavedSinceSnap(chRef)
	assert.False(t, ok)
	uServer.clearPendingReplay(chRef)

	uServerOnly, _ := newTestUserBridge(t, "[mattermost]\nReplayStrategy = \"server-only\"\n", &replayTestBridge{protocol: serviceMattermost})
	uServerOnly.markPendingReplay([]*bridge.ChannelInfo{{ID: chRef}})
	_, ok = uServerOnly.getSavedSinceSnap(chRef)
	assert.False(t, ok)
	uServerOnly.clearPendingReplay(chRef)
}

func TestIsTableTopBorderAndContextPrefix(t *testing.T) {
	assert.True(t, isTableTopBorder("┌───┬───┐"))
	assert.True(t, isTableTopBorder("+---+---+"))
	assert.False(t, isTableTopBorder("│ A │ B │"))
	assert.False(t, isTableTopBorder("hello"))

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "[mattermost]\nPrefixContext = true\n", br)

	assert.Equal(t, "[2026-11-24 13:03] [↪abc]", u.formatContextMessage("2026-11-24 13:03", "[↪abc]", ""))
	assert.Equal(t, "[2026-11-24 13:03] ┌───┐", u.formatContextMessage("2026-11-24 13:03", "", "┌───┐"))
	assert.Equal(t, "[2026-11-24 13:03] [↪abc] hello", u.formatContextMessage("2026-11-24 13:03", "[↪abc]", "hello"))
}

func TestShouldShedEvent(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	typingEv := &bridge.Event{Type: "typing", Data: &bridge.TypingEvent{}}
	otherStatusEv := &bridge.Event{Type: "status_change", Data: &bridge.StatusChangeEvent{UserID: "other-user", Status: "online"}}
	selfStatusEv := &bridge.Event{Type: "status_change", Data: &bridge.StatusChangeEvent{UserID: testBridgeUser, Status: "away"}}
	msgEv := &bridge.Event{Type: "channel_message", Data: &bridge.ChannelMessageEvent{Text: "hi"}}

	// Unbuffered channels never shed.
	unbuffered := make(chan *bridge.Event)
	assert.False(t, u.shouldShedEvent(unbuffered, typingEv))
	assert.False(t, u.shouldShedEvent(unbuffered, otherStatusEv))

	ch := make(chan *bridge.Event, 100)

	// Below 50%: nothing is shed.
	for range 49 {
		ch <- msgEv
	}

	assert.False(t, u.shouldShedEvent(ch, typingEv))
	assert.False(t, u.shouldShedEvent(ch, otherStatusEv))
	assert.False(t, u.shouldShedEvent(ch, selfStatusEv))
	assert.False(t, u.shouldShedEvent(ch, msgEv))

	// At 50% (50/100): typing is shed, status changes are kept.
	ch <- msgEv

	assert.True(t, u.shouldShedEvent(ch, typingEv))
	assert.False(t, u.shouldShedEvent(ch, otherStatusEv))
	assert.False(t, u.shouldShedEvent(ch, selfStatusEv))
	assert.False(t, u.shouldShedEvent(ch, msgEv))

	// At 75% (75/100): typing and non-self status changes are shed; self status and messages are kept.
	for range 25 {
		ch <- msgEv
	}

	assert.True(t, u.shouldShedEvent(ch, typingEv))
	assert.True(t, u.shouldShedEvent(ch, otherStatusEv))
	assert.False(t, u.shouldShedEvent(ch, selfStatusEv))
	assert.False(t, u.shouldShedEvent(ch, msgEv))
}

type recordNetConn struct {
	nopNetConn

	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *recordNetConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.buf.Write(p)
}

func (c *recordNetConn) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	s := c.buf.String()
	c.buf.Reset()

	return s
}

func newRecordingTestUserBridge(t *testing.T, tomlContent string, br *replayTestBridge) (*User, *recordNetConn) {
	t.Helper()

	u, _ := newTestUserBridge(t, tomlContent, br)

	rc := &recordNetConn{}
	u.Conn = newConn(rc)

	return u, rc
}

func TestSyncAwayStatusEnabled(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "", br)

	assert.True(t, u.cfg.Current().SyncAwayStatus)

	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})
	assert.True(t, u.away.Load())
	assert.Contains(t, rc.take(), " 306 ")

	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusOnline})
	assert.False(t, u.away.Load())
	assert.Contains(t, rc.take(), " 305 ")

	// CmdAway updates u.away so the echoed status_change does not duplicate 306.
	err := CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "not here"})
	if err != nil {
		t.Fatal(err)
	}

	assert.True(t, u.away.Load())
	assert.Contains(t, rc.take(), " 306 ")

	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})
	assert.Empty(t, rc.take())
}

func TestSyncAwayStatusDisabled(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rc := newRecordingTestUserBridge(t, "SyncAwayStatus = false\n", br)

	assert.False(t, u.cfg.Current().SyncAwayStatus)

	// Remote away does not mark IRC user away.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusAway})
	assert.False(t, u.away.Load())
	assert.Empty(t, rc.take())

	// Explicit IRC /away marks away and updates backend status.
	err := CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "not here"})
	if err != nil {
		t.Fatal(err)
	}

	assert.True(t, u.away.Load())
	assert.Contains(t, rc.take(), " 306 ")

	// Remote online does not un-away the IRC user or send 305.
	u.handleStatusChangeEvent(&bridge.StatusChangeEvent{UserID: testBridgeUser, Status: statusOnline})
	assert.True(t, u.away.Load())
	assert.Empty(t, rc.take())

	// Explicit IRC /away (unset) marks online and sends 305.
	err = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY})
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, u.away.Load())
	assert.Contains(t, rc.take(), " 305 ")

	assert.Equal(t, []string{statusAway, statusOnline}, br.statusCalls)
}

func TestDisableAway(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, rc := newRecordingTestUserBridge(t, "[matrix]\nDisableAway = true\n", br)

	assert.True(t, u.br.BridgeConfig().DisableAway)

	err := CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY, Trailing: "away msg"})
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, u.away.Load())
	assert.Contains(t, rc.take(), " 306 ")
	assert.Empty(t, br.statusCalls)

	err = CmdAway(u.Srv, u, &irc.Message{Command: irc.AWAY})
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, u.away.Load())
	assert.Contains(t, rc.take(), " 305 ")
	assert.Empty(t, br.statusCalls)
}

func TestServiceNickCollisionAndWhois(t *testing.T) {
	br := &replayTestBridge{protocol: serviceSlack}
	u, rc := newRecordingTestUserBridge(t, "", br)

	// Local service user keeps its exact reserved nick.
	svc, ok := u.Srv.HasUser("matterircd")
	assert.True(t, ok)
	assert.Equal(t, serviceName, svc.Host)
	assert.Equal(t, "System Service", svc.Real)

	aliasSvc, ok := u.Srv.HasUser(serviceAlias)
	assert.True(t, ok)
	assert.Equal(t, "System Service", aliasSvc.Real)

	protoSvc, ok := u.Srv.HasUser(serviceSlack)
	assert.True(t, ok)
	assert.Equal(t, "Slack Service", protoSvc.Real)

	sysSvc, ok := u.Srv.HasUser(systemUser)
	assert.True(t, ok)
	assert.Equal(t, "System Service", sysSvc.Real)

	// Remote bridge user with a colliding nick is suffixed so both are addressable.
	const botRole = "bot"

	created := u.CreateUsersFromInfo([]*bridge.UserInfo{
		{Nick: "matterircd", User: "U_MATTERIRCD", Roles: botRole},
		{Nick: "slack", User: "U_SLACK", Roles: botRole},
		{Nick: "system", User: "U_SYSTEM", Roles: botRole},
	})
	assert.Len(t, created, 3)
	assert.Equal(t, "matterircd_", created[0].Nick)
	assert.Equal(t, "slack_", created[1].Nick)
	assert.Equal(t, "system_", created[2].Nick)
	u.Srv.BatchAdd(created)

	// WHOIS on the local network service emits RPL_WHOISOPERATOR (313), not 335.
	err := CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"matterircd"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisSvc := rc.take()
	assert.Contains(t, whoisSvc, " 313 ")
	assert.Contains(t, whoisSvc, "is a Network Service")
	assert.NotContains(t, whoisSvc, " 335 ")
	assert.Empty(t, br.whoisCalls)

	// WHOIS on the disambiguated remote bot emits RPL_WHOISBOT (335).
	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"matterircd_"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisBot := rc.take()
	assert.Contains(t, whoisBot, " 335 ")
	assert.NotContains(t, whoisBot, " 313 ")
	assert.NotEmpty(t, br.whoisCalls)
}

type whoisDetailerTestBridge struct {
	*replayTestBridge

	users    map[string]*bridge.UserInfo
	details  map[string]bridge.UserDetails
	statuses map[string]string
}

func (b *whoisDetailerTestBridge) GetUser(_ context.Context, userID string) *bridge.UserInfo {
	return b.users[userID]
}

func (b *whoisDetailerTestBridge) UserDetails(_ context.Context, userID string) bridge.UserDetails {
	return b.details[userID]
}

func (b *whoisDetailerTestBridge) StatusUsers(_ context.Context) (map[string]string, error) {
	return b.statuses, nil
}

func (b *whoisDetailerTestBridge) IsOnline(status string) bool {
	return status == statusOnline
}

func TestCmdWhoisUserDetailer(t *testing.T) {
	br := &whoisDetailerTestBridge{
		replayTestBridge: &replayTestBridge{protocol: "mattermost"},
		users: map[string]*bridge.UserInfo{
			"U_ALICE": {
				Nick: "alice",
				User: "U_ALICE",
				Real: "Alice Smith",
			},
			"U_BOT": {
				Nick:  "helperbot",
				User:  "U_BOT",
				Real:  "Helper Bot",
				Roles: "system_user bot",
			},
			"U_FALLBACK": {
				Nick:      "bob",
				User:      "U_FALLBACK",
				Real:      "Bob Fallback",
				Email:     "bob@example.com",
				Phone:     "+15559999",
				Directory: "https://dir.example/people/bob",
				Position:  "Engineer",
				Photo:     "https://img.example/bob.png",
			},
		},
		details: map[string]bridge.UserDetails{
			"U_ALICE": {
				Email:     "alice@example.com",
				Phone:     "+15551234",
				Directory: "https://dir.example/people/alice",
				Position:  "Staff Engineer",
				Photo:     "https://img.example/alice.png",
				Secure:    true,
			},
			"U_BOT": {
				Email:     "bot@example.com",
				Phone:     "+15550000",
				Directory: "https://dir.example/people/bot",
				Position:  "Automated",
				Photo:     "https://img.example/bot.png",
			},
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br

	created := u.CreateUsersFromInfo([]*bridge.UserInfo{
		br.users["U_ALICE"],
		br.users["U_BOT"],
		br.users["U_FALLBACK"],
	})
	u.Srv.BatchAdd(created)

	// Regular user resolves email, phone, and on-demand directory/position/photo/secure.
	err := CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"alice"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisAlice := rc.take()
	assert.Contains(t, whoisAlice, ":email: alice@example.com")
	assert.Contains(t, whoisAlice, ":phone: +15551234")
	assert.Contains(t, whoisAlice, ":directory: https://dir.example/people/alice")
	assert.Contains(t, whoisAlice, ":position: Staff Engineer")
	assert.Contains(t, whoisAlice, ":photo: https://img.example/alice.png")
	assert.Equal(t, 1, strings.Count(whoisAlice, ":photo: "))
	assert.Contains(t, whoisAlice, ":secure: verified")

	// Bot suppresses email/directory/position while retaining photo and RPL_WHOISBOT.
	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"helperbot"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisBot := rc.take()
	assert.NotContains(t, whoisBot, ":email: ")
	assert.NotContains(t, whoisBot, ":phone: ")
	assert.NotContains(t, whoisBot, ":directory: ")
	assert.NotContains(t, whoisBot, ":position: ")
	assert.Contains(t, whoisBot, ":photo: https://img.example/bot.png")
	assert.Contains(t, whoisBot, " 335 ")

	// Empty UserDetails fields fall back to UserInfo fields for backward compatibility.
	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"bob"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisBob := rc.take()
	assert.Contains(t, whoisBob, ":email: bob@example.com")
	assert.Contains(t, whoisBob, ":phone: +15559999")
	assert.Contains(t, whoisBob, ":directory: https://dir.example/people/bob")
	assert.Contains(t, whoisBob, ":position: Engineer")
	assert.Contains(t, whoisBob, ":photo: https://img.example/bob.png")

	// Missing/failed GetUser skips UserDetails to avoid duplicate retry loops.
	ghostMissing := u.CreateUsersFromInfo([]*bridge.UserInfo{{Nick: "ghost", User: "U_MISSING", Real: "Ghost"}})
	u.Srv.BatchAdd(ghostMissing)

	br.details["U_MISSING"] = bridge.UserDetails{Email: "should-not-appear@example.com"}

	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"ghost"}})
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, rc.take(), "should-not-appear@example.com")

	// Backfilled UserDetails.IsBot emits RPL_WHOISBOT (335) and suppresses non-bot fields on first WHOIS.
	br.users["U_STUB_BOT"] = &bridge.UserInfo{Nick: "stubbot", User: "U_STUB_BOT", Real: "Stub Bot"}
	br.details["U_STUB_BOT"] = bridge.UserDetails{
		Email: "stubbot@example.com",
		Photo: "https://img.example/stubbot.png",
		IsBot: true,
	}
	u.Srv.BatchAdd(u.CreateUsersFromInfo([]*bridge.UserInfo{br.users["U_STUB_BOT"]}))

	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"stubbot"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisStubBot := rc.take()
	assert.NotContains(t, whoisStubBot, ":email: ")
	assert.Contains(t, whoisStubBot, ":photo: https://img.example/stubbot.png")
	assert.Contains(t, whoisStubBot, " 335 "+u.getNick()+" stubbot :is a bot (🤖) on Mattermost\r\n")
}

func TestCmdWhoisBotProtocolName(t *testing.T) {
	tests := []struct {
		name     string
		protocol string
		want     string
	}{
		{name: "mattermost", protocol: serviceMattermost, want: "Mattermost"},
		{name: "slack", protocol: serviceSlack, want: "Slack"},
		{name: "matrix", protocol: serviceMatrix, want: "[matrix]"},
		{name: "msteams", protocol: serviceMsTeams, want: "MSTeams"},
		{name: "googlechat", protocol: serviceGoogleChat, want: "GoogleChat"},
		{name: "rocketchat", protocol: serviceRocketChat, want: "Rocket.Chat"},
		{name: "signal", protocol: serviceSignal, want: "Signal"},
		{name: "whatsapp", protocol: serviceWhatsApp, want: "WhatsApp"},
		{name: "mastodon", protocol: serviceMastodon, want: "Mastodon"},
		{name: "unknown", protocol: "custom", want: "Custom"},
		{name: "empty fallback", protocol: "", want: "Mattermost"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			br := &whoisDetailerTestBridge{
				replayTestBridge: &replayTestBridge{protocol: tc.protocol},
				users: map[string]*bridge.UserInfo{
					"U_BOT": {
						Nick:  "helperbot",
						User:  "U_BOT",
						Real:  "Helper Bot",
						Roles: "bot",
					},
				},
			}

			u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
			u.br = br
			u.Srv.BatchAdd(u.CreateUsersFromInfo([]*bridge.UserInfo{br.users["U_BOT"]}))

			err := CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"helperbot"}})
			if err != nil {
				t.Fatal(err)
			}

			assert.Contains(t, rc.take(), " 335 "+u.getNick()+" helperbot :is a bot (🤖) on "+tc.want+"\r\n")
		})
	}
}

func TestWhoisWhoPrefixIdentAndSelfHostLifecycle(t *testing.T) {
	const (
		selfNick   = "testuser"
		selfMRI    = "8:live:.cid.0123456789abcdef"
		selfIdent  = "0123456789abcdef"
		peerNick   = "bob.example"
		peerMRI    = "8:orgid:11111111-2222-3333-4444-555555555555"
		peerIdent  = "11111111-2222-3333-4444-555555555555"
		dirtyJID   = "15550100123@s.whatsapp.net"
		dirtyIdent = "15550100123_s.whatsapp.net"
	)

	br := &whoisDetailerTestBridge{
		replayTestBridge: &replayTestBridge{
			protocol: "msteams",
			me: &bridge.UserInfo{
				Nick:  selfNick,
				User:  selfMRI,
				Ident: selfIdent,
				Host:  "teams.live.com",
				Real:  "Test User",
				Me:    true,
			},
		},
		users: map[string]*bridge.UserInfo{
			selfMRI: {
				Nick:  selfNick,
				User:  selfMRI,
				Ident: selfIdent,
				Host:  "teams.live.com",
				Real:  "Test User",
				Me:    true,
			},
			peerMRI: {
				Nick:  peerNick,
				User:  peerMRI,
				Ident: peerIdent,
				Host:  "teams.microsoft.com",
				Real:  "Bob Example",
			},
			dirtyJID: {
				Nick: "dirty",
				User: dirtyJID,
				Host: "whatsapp.net",
				Real: "Dirty Fallback",
			},
		},
		details: map[string]bridge.UserDetails{
			selfMRI: {
				Email: "test.user@example.com",
			},
			peerMRI: {
				Photo: "https://teams.live.com/photo",
			},
		},
		statuses: map[string]string{
			selfMRI:  statusOnline,
			peerMRI:  statusOnline,
			dirtyJID: "offline",
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
	u.br = br
	u.UserInfo = &bridge.UserInfo{
		Nick: selfNick,
		User: "clientuser",
		Host: "localhost",
		Real: "Client Real",
	}
	u.Srv.Add(u)
	u.initBridgeIdentity(br)

	// Self uses bridge Ident, Host, and Real while keeping raw bridge User as internal ID.
	assert.Equal(t, selfMRI, u.getUser())
	assert.Equal(t, selfIdent, u.getIdent())
	assert.Equal(t, "teams.live.com", u.getHost())
	assert.Equal(t, "Test User", u.getReal())
	assert.Equal(t, selfNick+"!"+selfIdent+"@teams.live.com", u.Prefix().String())

	created := u.CreateUsersFromInfo([]*bridge.UserInfo{
		br.users[peerMRI],
		br.users[dirtyJID],
	})
	u.Srv.BatchAdd(created)

	ch := u.Srv.Channel("ch-1")

	err := ch.Join(u)
	if err != nil {
		t.Fatal(err)
	}

	for _, ghost := range created {
		err = ch.Join(ghost)
		if err != nil {
			t.Fatal(err)
		}
	}

	rc.take()

	// WHOIS on self emits clean ident@host while querying bridge with raw User ID.
	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{selfNick}})
	if err != nil {
		t.Fatal(err)
	}

	whoisSelf := rc.take()
	assert.Contains(t, whoisSelf, " 311 "+selfNick+" "+selfNick+" "+selfIdent+" teams.live.com * :Test User\r\n")
	assert.Contains(t, whoisSelf, ":email: test.user@example.com")

	// WHOIS on peer emits clean ident@host while querying bridge with raw MRI.
	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{peerNick}})
	if err != nil {
		t.Fatal(err)
	}

	whoisPeer := rc.take()
	assert.Contains(t, whoisPeer, " 311 "+selfNick+" "+peerNick+" "+peerIdent+" teams.microsoft.com * :Bob Example\r\n")
	assert.Contains(t, whoisPeer, ":photo: https://teams.live.com/photo")

	// Fallback when Ident is unset sanitizes illegal IRC ident characters like '@'.
	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"dirty"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisDirty := rc.take()
	assert.Contains(t, whoisDirty, " 311 "+selfNick+" dirty "+dirtyIdent+" whatsapp.net * :Dirty Fallback\r\n")

	// WHO emits clean ident@host for both self and peers.
	err = CmdWho(u.Srv, u, &irc.Message{Command: irc.WHO, Params: []string{ch.String()}})
	if err != nil {
		t.Fatal(err)
	}

	whoOut := rc.take()
	assert.Contains(t, whoOut, " 352 "+selfNick+" "+ch.String()+" "+selfIdent+" teams.live.com * "+selfNick+" H :0 Test User\r\n")
	assert.Contains(t, whoOut, " 352 "+selfNick+" "+ch.String()+" "+peerIdent+" teams.microsoft.com * "+peerNick+" H :0 Bob Example\r\n")
	assert.Contains(t, whoOut, " 352 "+selfNick+" "+ch.String()+" "+dirtyIdent+" whatsapp.net * dirty G :0 Dirty Fallback\r\n")

	// Updating a ghost with a resolved Ident/Host/Real refreshes WHOIS/Prefix without renaming.
	u.updateUserFromInfo(&bridge.UserInfo{
		Nick:        "dirty",
		User:        dirtyJID,
		Ident:       "123456789012345",
		Host:        "whatsapp.net",
		Real:        "Dirty Resolved",
		DisplayName: "Dirty Resolved",
		FirstName:   "Dirty",
		LastName:    "Resolved",
	})

	ghostDirty, ok := u.Srv.HasUserID(dirtyJID)
	assert.True(t, ok)
	assert.Equal(t, "123456789012345", ghostDirty.getIdent())
	assert.Equal(t, "Dirty Resolved", ghostDirty.getReal())
	assert.Equal(t, "dirty!123456789012345@whatsapp.net", ghostDirty.Prefix().String())

	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"dirty"}})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc.take(), " 311 "+selfNick+" dirty 123456789012345 whatsapp.net * :Dirty Resolved\r\n")

	// Clearing LastName via UserUpdateEvent must also clear stale LastName for CTCP USERINFO.
	u.handleUserUpdateEvent(&bridge.UserUpdateEvent{
		User: &bridge.UserInfo{
			Nick:        "dirty",
			User:        dirtyJID,
			Ident:       "123456789012345",
			Host:        "whatsapp.net",
			Real:        "Dirty",
			DisplayName: "Dirty",
			FirstName:   "Dirty",
			LastName:    "",
		},
	})
	assert.True(t, parseCTCP(u.Srv, u, "dirty", "\x01USERINFO\x01"))
	assert.Contains(t, rc.take(), "NOTICE "+selfNick+" :\x01USERINFO Dirty\x01\r\n")

	// DM spoof prefix uses the sender's clean Ident instead of duplicating Nick.
	err = u.msgSpoofDMTime(br.users[peerMRI], br.me, "hello dm", "")
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc.take(), ":"+peerNick+"!"+peerIdent+"@teams.microsoft.com PRIVMSG "+selfNick+" :hello dm\r\n")

	// Service host is never applied to self, self Real updates via UserUpdateEvent,
	// and restoreClientIdentity resets to USER@localhost and original Client Real.
	u.updateProfileFromInfo(&bridge.UserInfo{Ident: selfIdent, Host: serviceName, Real: "Updated Self"})
	assert.Equal(t, "teams.live.com", u.getHost())
	assert.Equal(t, "Updated Self", u.getReal())

	u.restoreClientIdentity()
	assert.Equal(t, "clientuser", u.getUser())
	assert.Equal(t, "clientuser", u.getIdent())
	assert.Equal(t, "localhost", u.getHost())
	assert.Equal(t, "Client Real", u.getReal())
	assert.Equal(t, selfNick+"!clientuser@localhost", u.Prefix().String())
}

func TestIdentHostSanitizationWirePathsAndAbortRestore(t *testing.T) {
	t.Parallel()

	// Control characters, whitespace, '@' and '!' are sanitized while '+' is preserved.
	assert.Equal(t, "+15550100123", sanitizeIRCPrefixField("+15550100123"))
	assert.Equal(t, "a_b_c_d_e_f_g", sanitizeIRCPrefixField("a\tb\x01c\x7fd e@f!g"))

	br := &whoisDetailerTestBridge{
		replayTestBridge: &replayTestBridge{
			protocol: "msteams",
			me: &bridge.UserInfo{
				Nick:  "testuser",
				User:  "8:live:.cid.0123456789abcdef",
				Ident: "0123456789abcdef",
				Host:  "teams.live.com",
				Real:  "Test User",
				Me:    true,
			},
		},
		users: map[string]*bridge.UserInfo{
			"8:orgid:11111111-2222-3333-4444-555555555555": {
				Nick:  "bob",
				User:  "8:orgid:11111111-2222-3333-4444-555555555555",
				Ident: "11111111-2222-3333-4444-555555555555",
				Host:  "teams.microsoft.com",
				Real:  "Bob Example",
			},
			"": {
				Nick: "hookbot",
				User: "",
				Host: "",
				Real: "Webhook Bot",
			},
		},
	}

	u, rc := newRecordingTestUserBridge(t, "EnableTyping = true\n", br.replayTestBridge)
	u.br = br
	u.UserInfo = &bridge.UserInfo{
		Nick: "testuser",
		User: "clientuser",
		Host: "localhost",
		Real: "Test User",
	}
	u.Srv.Add(u)
	u.initBridgeIdentity(br)

	// Empty GetMe().User must not overwrite u.User/u.Ident or desync u.ID() from s.users,
	// and empty GetMe().Real must preserve the saved clientReal.
	u.setIdentity(&bridge.UserInfo{Me: true})
	assert.Equal(t, "8:live:.cid.0123456789abcdef", u.getUser())
	assert.Equal(t, "0123456789abcdef", u.getIdent())
	assert.Equal(t, "localhost", u.getHost())
	assert.Equal(t, "Test User", u.getReal())

	gotMe, ok := u.Srv.HasUserID("8:live:.cid.0123456789abcdef")
	assert.True(t, ok)
	assert.Same(t, u, gotMe)

	// Re-apply bridge identity for wire tests.
	u.initBridgeIdentity(br)

	ch := u.Srv.Channel("ch-wire")

	err := ch.Join(u)
	if err != nil {
		t.Fatal(err)
	}

	bobInfo := br.users["8:orgid:11111111-2222-3333-4444-555555555555"]
	bobGhost := u.createUserFromInfo(bobInfo)

	err = ch.Join(bobGhost)
	if err != nil {
		t.Fatal(err)
	}

	// Ghost with empty User/Ident and empty Host must not emit empty IRC params in WHOIS/WHO.
	emptyGhost := NewUser(nil)
	emptyGhost.UserInfo = &bridge.UserInfo{
		Nick:  "hookbot",
		User:  "u-hookbot",
		Host:  "",
		Real:  "Webhook Bot",
		Ghost: true,
	}
	u.Srv.Add(emptyGhost)

	err = ch.Join(emptyGhost)
	if err != nil {
		t.Fatal(err)
	}

	emptyGhost.infoMu.Lock()
	emptyGhost.User = ""
	emptyGhost.infoMu.Unlock()

	rc.take()

	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"hookbot"}})
	if err != nil {
		t.Fatal(err)
	}

	const hookNick = "hookbot"

	assert.Contains(t, rc.take(), " 311 testuser "+hookNick+" "+hookNick+" matterircd * :Webhook Bot\r\n")

	err = CmdWho(u.Srv, u, &irc.Message{Command: irc.WHO, Params: []string{ch.String()}})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc.take(), " 352 testuser "+ch.String()+" hookbot matterircd * hookbot G :0 Webhook Bot\r\n")

	// Channel PRIVMSG, file event, and TAGMSG typing all emit clean Ident and sanitized Host.
	assert.True(t, u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID: "ch-wire",
		Sender:    bobInfo,
		Text:      "hello channel",
	}))
	assert.Contains(t, rc.take(), ":bob!11111111-2222-3333-4444-555555555555@teams.microsoft.com PRIVMSG "+ch.String()+" :hello channel\r\n")

	assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID: "ch-wire",
		Sender:    bobInfo,
		Files:     []*bridge.File{{Name: "report.txt", URL: "https://example.com/report.txt"}},
	}))
	assert.Contains(t, rc.take(), ":bob!11111111-2222-3333-4444-555555555555@teams.microsoft.com PRIVMSG "+ch.String()+" :[file: report.txt]\u00a0(https://example.com/report.txt)\r\n")

	u.capsMu.Lock()
	u.Caps = map[string]bool{"message-tags": true}
	u.capsMu.Unlock()

	dirtyHostSender := &bridge.UserInfo{
		Nick:  "carol",
		User:  "u-carol",
		Ident: "carol\tid",
		Host:  "bad host@example.com",
	}
	u.handleTyping(br, &bridge.TypingEvent{
		ChannelType: "D",
		Sender:      dirtyHostSender,
	})
	assert.Contains(t, rc.take(), "@+typing=active :carol!carol_id@bad_host_example.com TAGMSG testuser\r\n")

	// End-to-end logoutFrom restores clientuser@localhost and rekeys s.users.
	err = u.logoutFrom("msteams")
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "clientuser", u.getUser())
	assert.Equal(t, "clientuser", u.getIdent())
	assert.Equal(t, "localhost", u.getHost())

	gotRestored, ok := u.Srv.HasUserID("clientuser")
	assert.True(t, ok)
	assert.Same(t, u, gotRestored)

	// Re-login then teardownPreviousBridge restores clientuser@localhost as well.
	u.br = br
	u.initBridgeIdentity(br)
	assert.Equal(t, "teams.live.com", u.getHost())
	assert.True(t, u.teardownPreviousBridge())
	assert.Equal(t, "clientuser", u.getUser())
	assert.Equal(t, "localhost", u.getHost())

	// loginTo abort after initBridgeIdentity (when initBridgeDB fails) must restore client identity.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/accounts/verify_credentials":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"1","username":"masto_me","acct":"masto_me"}`))
		case "/api/v1/streaming/user":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	abortTOML := fmt.Sprintf("[mastodon]\nDefaultServer = %q\nAccessToken = \"tok\"\n", srv.URL)
	uAbort, dbAbort := newTestUserBridge(t, abortTOML, &replayTestBridge{protocol: serviceMastodon})
	uAbort.br = nil
	uAbort.UserInfo = &bridge.UserInfo{
		Nick: "testuser",
		User: "clientuser",
		Host: "localhost",
		Real: "Test User",
	}
	uAbort.Srv.Add(uAbort)

	// Closing the DB forces initBridgeDB to fail after initBridgeIdentity has run.
	err = dbAbort.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = uAbort.loginTo(serviceMastodon)
	if err == nil {
		t.Fatal("expected loginTo with closed DB to fail")
	}

	assert.Equal(t, "clientuser", uAbort.getUser())
	assert.Equal(t, "clientuser", uAbort.getIdent())
	assert.Equal(t, "localhost", uAbort.getHost())

	gotAbort, ok := uAbort.Srv.HasUserID("clientuser")
	assert.True(t, ok)
	assert.Same(t, uAbort, gotAbort)
}

type partialUsersTestBridge struct {
	*replayTestBridge

	partial     bool
	serverTotal int
}

func (b *partialUsersTestBridge) UsersPartial() (bool, int) {
	return b.partial, b.serverTotal
}

func TestFormatUsersLoadedNotice(t *testing.T) {
	t.Parallel()

	fullBr := &replayTestBridge{}
	assert.Equal(t, "loaded 4 users (took 2.15s)", formatUsersLoadedNotice(fullBr, 4, 2150*time.Millisecond))

	partialNoTotal := &partialUsersTestBridge{
		replayTestBridge: fullBr,
		partial:          true,
		serverTotal:      0,
	}
	assert.Equal(t, "loaded 847 users (partial; additional users loaded on demand) (took 3.12s)", formatUsersLoadedNotice(partialNoTotal, 847, 3123*time.Millisecond))

	partialWithTotal := &partialUsersTestBridge{
		replayTestBridge: fullBr,
		partial:          true,
		serverTotal:      620959,
	}
	assert.Equal(t, "loaded 102 of 620959 users (partial; additional users loaded on demand) (took 1.00s)", formatUsersLoadedNotice(partialWithTotal, 102, time.Second))

	nonPartial := &partialUsersTestBridge{
		replayTestBridge: fullBr,
		partial:          false,
		serverTotal:      10,
	}
	assert.Equal(t, "loaded 10 users", formatUsersLoadedNotice(nonPartial, 10, 0))
}

func TestFinishLoginNotice(t *testing.T) {
	br := &replayTestBridge{protocol: serviceSlack}
	u, rc := newRecordingTestUserBridge(t, "", br)

	start := time.Now().Add(-3010 * time.Millisecond)
	u.loginStart.Store(&start)

	u.finishLogin(u, serviceSlack)

	assert.True(t, u.loginReady.Load())
	assert.Regexp(t, `login OK \(took [34]\.\d{2}s\)`, rc.take())
}

func TestClassifyReplayMention(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		text      string
		nick      string
		direct    bool
		broadcast bool
	}{
		{name: "no at sign", text: "hello world", nick: testBridgeUser},
		{name: "direct mention", text: "hey @" + testBridgeUser + ", look", nick: testBridgeUser, direct: true},
		{name: "direct case insensitive", text: "@TESTALICE: ping", nick: testBridgeUser, direct: true},
		{name: "prefix not matched", text: "hey @" + testBridgeUser + "son", nick: testBridgeUser},
		{name: "hyphenated username not matched", text: "hey @" + testBridgeUser + "-smith", nick: testBridgeUser},
		{name: "dotted username not matched", text: "hey @" + testBridgeUser + ".smith", nick: testBridgeUser},
		{name: "consecutive punctuation username not matched", text: "hey @" + testBridgeUser + "--smith and @all..hands", nick: testBridgeUser},
		{name: "unicode suffix not matched", text: "hey @" + testBridgeUser + "é and @" + testBridgeUser + ".é and @allé", nick: testBridgeUser},
		{name: "unicode prefix before at not matched", text: "café@" + testBridgeUser + " and café@all", nick: testBridgeUser},
		{name: "matrix mxid and continuations not matched", text: "hi @" + testBridgeUser + ":other.example @" + testBridgeUser + "[other.example] @" + testBridgeUser + "/dev @" + testBridgeUser + "=work", nick: testBridgeUser},
		{name: "reply context quotation ignored", text: "OK (re @" + testBridgeUser + ": heads up @here)", nick: testBridgeUser},
		{name: "action reply context quotation ignored", text: "\x01ACTION nods (re @" + testBridgeUser + ": original)\x01", nick: testBridgeUser},
		{name: "attachment reply context quotation ignored", text: "OK (re @" + testBridgeUser + ": original)" + utils.AttachmentMarkerEnd, nick: testBridgeUser},
		{name: "mention before reply context still matched", text: "thanks @" + testBridgeUser + " (re @bob: original)", nick: testBridgeUser, direct: true},
		{name: "hyphenated broadcast not matched", text: "hey @all-hands and @all.team", nick: testBridgeUser},
		{name: "sentence punctuation matched", text: "@" + testBridgeUser + " - please check", nick: testBridgeUser, direct: true},
		{name: "trailing ellipsis matched", text: "cc @channel...", nick: testBridgeUser, broadcast: true},
		{name: "email not matched", text: "mail bob@" + testBridgeUser + ".com or foo@all.com", nick: testBridgeUser},
		{name: "broadcast all", text: "heads up @all!", nick: testBridgeUser, broadcast: true},
		{name: "broadcast here", text: "@Here quick check", nick: testBridgeUser, broadcast: true},
		{name: "broadcast channel", text: "cc @channel.", nick: testBridgeUser, broadcast: true},
		{name: "broadcast everyone", text: "hi @everyone", nick: testBridgeUser, broadcast: true},
		{name: "broadcast room", text: "hi @room", nick: testBridgeUser, broadcast: true},
		{name: "defanged broadcast ignored", text: "hi @-all and @\u200chere", nick: testBridgeUser},
		{name: "both prefers direct", text: "@here and @" + testBridgeUser + " please check", nick: testBridgeUser, direct: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			direct, broadcast := classifyReplayMention(tc.text, tc.nick)
			assert.Equal(t, tc.direct, direct)
			assert.Equal(t, tc.broadcast, broadcast)
		})
	}
}

func TestReplayMentionNicks(t *testing.T) {
	br := &replayTestBridge{
		me: &bridge.UserInfo{
			User:     "u-me",
			Nick:     "preferrednick",
			Username: "mmusername",
			TeamID:   testBridgeTeam,
		},
	}

	u, _ := newRecordingTestUserBridge(t, "", br)
	u.Nick = "ircnick"

	nicks := u.replayMentionNicks()
	assert.Equal(t, []string{"ircnick", "preferrednick", "mmusername"}, nicks)

	direct, broadcast := classifyReplayMention("ping @mmusername", nicks...)
	assert.True(t, direct)
	assert.False(t, broadcast)
}

func TestFormatSyncSummary(t *testing.T) {
	t.Parallel()

	t.Run("all empty without skipped", func(t *testing.T) {
		t.Parallel()

		stats := &syncStats{totalChannels: 2, totalDMs: 1}
		stats.addSynced(false, replayResult{})
		stats.addSynced(false, replayResult{})
		stats.addSynced(true, replayResult{})

		assert.Equal(t,
			"channel synchronization completed: 3 total (2 channels, 1 DMs/GMs), 3 synced (2 channels, 1 DMs/GMs; 3 empty), 0 msgs replayed (took 0.43s)",
			formatSyncSummary(stats, 430*time.Millisecond),
		)
	})

	t.Run("mixed messages mentions empty and skipped", func(t *testing.T) {
		t.Parallel()

		stats := &syncStats{totalChannels: 121, totalDMs: 362}
		for range 10 {
			stats.addSynced(false, replayResult{messages: 12})
		}

		for range 52 {
			stats.addSynced(false, replayResult{})
		}

		stats.addSynced(true, replayResult{messages: 11, directMentions: 3})
		stats.addSynced(true, replayResult{messages: 11, broadcastMentions: 2})

		for range 3 {
			stats.addSynced(true, replayResult{})
		}

		stats.skippedLazy.Store(59)
		stats.skippedDormant.Store(357)

		assert.Equal(t,
			"channel synchronization completed: 483 total (121 channels, 362 DMs/GMs), 67 synced (62 channels, 5 DMs/GMs; 55 empty), 142 msgs replayed (5 mentions: 3 direct, 2 broadcast), skipped: 59 lazy-join, 357 dormant DMs/GMs (took 24.33s)",
			formatSyncSummary(stats, 24330*time.Millisecond),
		)
	})

	t.Run("none synced", func(t *testing.T) {
		t.Parallel()

		stats := &syncStats{totalChannels: 2, totalDMs: 3}
		stats.skippedLazy.Store(2)
		stats.skippedDormant.Store(3)

		assert.Equal(t,
			"channel synchronization completed: 5 total (2 channels, 3 DMs/GMs), 0 synced, 0 msgs replayed, skipped: 2 lazy-join, 3 dormant DMs/GMs (took 0.10s)",
			formatSyncSummary(stats, 100*time.Millisecond),
		)
	})
}

func TestFormatSyncSummaryMentions(t *testing.T) {
	t.Parallel()

	directOne := &syncStats{totalChannels: 1}
	directOne.addSynced(false, replayResult{messages: 4, directMentions: 1})
	assert.Contains(t, formatSyncSummary(directOne, time.Second), "4 msgs replayed (1 direct mention)")

	directMany := &syncStats{totalChannels: 1}
	directMany.addSynced(false, replayResult{messages: 4, directMentions: 3})
	assert.Contains(t, formatSyncSummary(directMany, time.Second), "4 msgs replayed (3 direct mentions)")

	broadcastOne := &syncStats{totalChannels: 1}
	broadcastOne.addSynced(false, replayResult{messages: 4, broadcastMentions: 1})
	assert.Contains(t, formatSyncSummary(broadcastOne, time.Second), "4 msgs replayed (1 broadcast mention)")

	broadcastMany := &syncStats{totalChannels: 1}
	broadcastMany.addSynced(false, replayResult{messages: 4, broadcastMentions: 2})
	assert.Contains(t, formatSyncSummary(broadcastMany, time.Second), "4 msgs replayed (2 broadcast mentions)")
}

func TestReplaySyncHistoryCount(t *testing.T) {
	const msgsChanID = "ch-msgs"

	mkMsg := func(id, text string, ts int64, sender *bridge.UserInfo, files ...*bridge.File) *bridge.Event {
		return &bridge.Event{
			Data: &bridge.ChannelMessageEvent{
				Text: text, ChannelID: msgsChanID, MessageID: id, CreateAt: ts, Sender: sender, Files: files,
			},
		}
	}

	eventsByChannel := map[string][]*bridge.Event{
		"ch-empty": {},
		msgsChanID: {
			mkMsg("m1", "hey @"+testBridgeUser+"\nwith second line", 1700000000000, &bridge.UserInfo{Nick: "alice", User: "u1"}),
			mkMsg("m2", "heads up @here", 1700000001000, &bridge.UserInfo{Nick: "bob", User: "u2"}, &bridge.File{Name: "photo.png", Size: 1234}),
			mkMsg("m3", "self @all and @"+testBridgeUser+" ignored", 1700000002000, &bridge.UserInfo{Nick: testBridgeUser, User: testBridgeUser, Me: true}),
			mkMsg("m4", "real user named system mentioning @"+testBridgeUser, 1700000003000, &bridge.UserInfo{Nick: systemUser, User: "u-real-system"}),
			mkMsg("m5", "synthetic system notice @all ignored", 1700000004000, &bridge.UserInfo{Nick: systemUser}),
		},
	}

	br := &replayTestBridge{
		getReplayEvents: func(_ context.Context, channelID string, _ int64) []*bridge.Event {
			return eventsByChannel[channelID]
		},
	}

	u, _ := newRecordingTestUserBridge(t, "", br)
	u.Nick = testBridgeUser + "_"

	res, ok := u.replaySyncHistory(&bridge.ChannelInfo{ID: "ch-empty", Name: "empty"}, 1699999999000, "stored", false)
	assert.True(t, ok)
	assert.Equal(t, replayResult{}, res)

	res, ok = u.replaySyncHistory(&bridge.ChannelInfo{ID: msgsChanID, Name: "general"}, 1699999999000, "stored", false)
	assert.True(t, ok)
	assert.Equal(t, replayResult{messages: 5, directMentions: 2, broadcastMentions: 1}, res)

	res, ok = u.replaySyncHistory(&bridge.ChannelInfo{ID: "ch-fail", Name: "broken"}, 1699999999000, "stored", false)
	assert.False(t, ok)
	assert.Equal(t, replayResult{}, res)
}

func TestSaveLastViewedAtCoalescingAndBatchFlush(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const (
		chA = "ch-batch-a"
		chB = "ch-batch-b"
	)

	u.saveLastViewedAt(chA, 2000)
	u.saveLastViewedAt(chA, 1500) // lower timestamp must not regress high-water mark
	u.saveLastViewedAt(chA, 3000)
	u.saveLastViewedAt(chB, 4500)

	// Not yet persisted to BoltDB before flush.
	_, ok := readSavedLastViewedRaw(t, db, u, chA)
	assert.False(t, ok)
	_, ok = readSavedLastViewedRaw(t, db, u, chB)
	assert.False(t, ok)

	// Flush writes both channels in one transaction with distinct values (no slice aliasing).
	u.flushLastViewedAt()

	tsA, okA := readSavedLastViewedRaw(t, db, u, chA)
	assert.True(t, okA)
	assert.Equal(t, int64(3000), tsA)

	tsB, okB := readSavedLastViewedRaw(t, db, u, chB)
	assert.True(t, okB)
	assert.Equal(t, int64(4500), tsB)

	// Lower subsequent save must not overwrite higher persisted BoltDB value.
	u.saveLastViewedAt(chA, 2500)
	u.flushLastViewedAt()

	tsA, okA = readSavedLastViewedRaw(t, db, u, chA)
	assert.True(t, okA)
	assert.Equal(t, int64(3000), tsA)

	// snapshotSavedSince flushes pending writes before reading BoltDB.
	u.saveLastViewedAt(chA, 6000)

	snaps := u.snapshotSavedSince([]string{chA})
	assert.Equal(t, savedSinceSnapshot{since: 6000, inDB: true}, snaps[chA])
}

func TestHandleEventChanFlushesLastViewedOnTickerAndCancel(t *testing.T) {
	prevInterval := lastViewedFlushInterval
	lastViewedFlushInterval = 20 * time.Millisecond

	t.Cleanup(func() {
		lastViewedFlushInterval = prevInterval
	})

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	ctx, cancel := context.WithCancel(context.Background())
	evCh := make(chan *bridge.Event, 4)
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.handleEventChan(ctx, evCh)
	}()

	const (
		chTick   = "ch-tick"
		chCancel = "ch-cancel"
	)

	u.saveLastViewedAt(chTick, 7000)

	assert.Eventually(t, func() bool {
		ts, ok := readSavedLastViewedRaw(t, db, u, chTick)
		return ok && ts == 7000
	}, time.Second, 10*time.Millisecond)

	// Verify cancellation flushes pending entries immediately before returning.
	u.saveLastViewedAt(chCancel, 8000)
	cancel()
	<-done

	ts, ok := readSavedLastViewedRaw(t, db, u, chCancel)
	assert.True(t, ok)
	assert.Equal(t, int64(8000), ts)
}

func TestHandleEventChanOnDemandLastViewedRetryAndRearm(t *testing.T) {
	prevInterval := lastViewedFlushInterval
	lastViewedFlushInterval = 20 * time.Millisecond

	t.Cleanup(func() {
		lastViewedFlushInterval = prevInterval
	})

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const (
		chPreStart = "ch-prestart"
		chRetry    = "ch-retry"
		chRearm    = "ch-rearm"
	)

	var (
		failOnceMu sync.Mutex
		failRetry  = true
		attempts   atomic.Int32
	)

	u.writeLastViewedBatchHook = func(target lastViewedTarget, pending map[string]int64) error {
		failOnceMu.Lock()

		shouldFail := failRetry && pending[chRetry] > 0
		if shouldFail {
			failRetry = false
		}
		failOnceMu.Unlock()

		if shouldFail {
			attempts.Add(1)

			return errors.New("transient bolt failure")
		}

		return writeLastViewedBatch(target, pending)
	}

	// Queue an entry before handleEventChan starts to ensure startup arms the timer.
	u.saveLastViewedAt(chPreStart, 1111)

	ctx, cancel := context.WithCancel(context.Background())
	evCh := make(chan *bridge.Event, 4)
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.handleEventChan(ctx, evCh)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	assert.Eventually(t, func() bool {
		ts, ok := readSavedLastViewedRaw(t, db, u, chPreStart)
		return ok && ts == 1111
	}, time.Second, 10*time.Millisecond)

	// A failed flush requeues pending entries and re-arms the on-demand timer to retry.
	u.saveLastViewedAt(chRetry, 2222)

	assert.Eventually(t, func() bool {
		ts, ok := readSavedLastViewedRaw(t, db, u, chRetry)
		return attempts.Load() == 1 && ok && ts == 2222
	}, time.Second, 10*time.Millisecond)

	// A new save after going idle re-arms the timer and flushes.
	u.saveLastViewedAt(chRearm, 3333)

	assert.Eventually(t, func() bool {
		ts, ok := readSavedLastViewedRaw(t, db, u, chRearm)
		return ok && ts == 3333
	}, time.Second, 10*time.Millisecond)
}

func TestSaveGlobalLastEventTimeSkipsUnchanged(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	writes := func() int64 {
		stats := db.Stats()

		return stats.TxStats.GetWrite()
	}

	w0 := writes()

	u.saveGlobalLastEventTime(1000)

	w1 := writes()
	assert.Greater(t, w1, w0, "initial save should write to BoltDB")

	// Unchanged or lower timestamps must not trigger another BoltDB write transaction.
	u.saveGlobalLastEventTime(1000)
	u.saveGlobalLastEventTime(900)
	assert.Equal(t, w1, writes(), "unchanged or older timestamp should skip BoltDB write")

	// Advancing the timestamp must write to BoltDB.
	u.saveGlobalLastEventTime(2000)

	w2 := writes()
	assert.Greater(t, w2, w1, "newer timestamp should write to BoltDB")
	assert.Equal(t, int64(2000), u.getGlobalLastEventTime())

	// Loading an already-persisted primary timestamp on a fresh session should not cause a redundant write.
	u.resetSavedGlobalLastEvent()
	assert.Equal(t, int64(2000), u.getGlobalLastEventTime())

	u.saveGlobalLastEventTime(2000)
	assert.Equal(t, w2, writes(), "timestamp loaded from primary key should skip redundant write")

	// Switching protocol on the same User must write to the new protocol key.
	u.br = &replayTestBridge{protocol: serviceSlack}
	u.saveGlobalLastEventTime(2000)

	w3 := writes()
	assert.Greater(t, w3, w2, "protocol switch should persist to new protocol key")
	assert.Equal(t, int64(2000), u.getGlobalLastEventTime())
}

func TestReplayCursorWaitsForInFlightFlush(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const (
		chID    = "ch-inflight"
		oldTS   = int64(1000)
		freshTS = int64(9000)
	)

	u.saveLastViewedAt(chID, oldTS)
	u.flushLastViewedAt()

	started := make(chan struct{})
	release := make(chan struct{})
	u.writeLastViewedBatchHook = func(target lastViewedTarget, pending map[string]int64) error {
		close(started)
		<-release

		return writeLastViewedBatch(target, pending)
	}

	u.saveLastViewedAt(chID, freshTS)

	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)

		u.flushLastViewedAt()
	}()

	<-started

	u.writeLastViewedBatchHook = nil

	snapCh := make(chan map[string]savedSinceSnapshot, 1)
	sinceCh := make(chan int64, 1)

	go func() { snapCh <- u.snapshotSavedSince([]string{chID}) }()
	go func() {
		since, _, _ := u.getChannelSince(context.Background(), &bridge.ChannelInfo{ID: chID, Name: chID}, 0)
		sinceCh <- since
	}()

	select {
	case snaps := <-snapCh:
		t.Fatalf("snapshotSavedSince returned before in-flight flush committed: %+v", snaps)
	case since := <-sinceCh:
		t.Fatalf("getChannelSince returned before in-flight flush committed: %d", since)
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	<-flushDone

	assert.Equal(t, savedSinceSnapshot{since: freshTS, inDB: true}, (<-snapCh)[chID])
	assert.Equal(t, freshTS, <-sinceCh)

	ts, ok := readSavedLastViewedRaw(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, freshTS, ts)
}

func TestSnapshotSavedSinceMergesRequeuedOnFlushError(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const (
		chID     = "ch-flush-err"
		oldTS    = int64(1000)
		queuedTS = int64(5000)
	)

	// Seed BoltDB with an older cursor.
	u.saveLastViewedAt(chID, oldTS)
	u.flushLastViewedAt()

	u.saveLastViewedAt(chID, queuedTS)
	u.writeLastViewedBatchHook = func(_ lastViewedTarget, _ map[string]int64) error {
		return errors.New("simulated bolt write failure")
	}

	// Flush fails and requeues queuedTS while BoltDB remains readable with oldTS.
	snaps := u.snapshotSavedSince([]string{chID})
	assert.Equal(t, savedSinceSnapshot{since: queuedTS, inDB: true}, snaps[chID])

	// Verify BoltDB still has oldTS until a subsequent flush succeeds.
	rawTS, ok := readSavedLastViewedRaw(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, oldTS, rawTS)

	u.writeLastViewedBatchHook = nil
	u.flushLastViewedAt()

	rawTS, ok = readSavedLastViewedRaw(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, queuedTS, rawTS)
}

func TestLastViewedPendingIsolatedAcrossSessions(t *testing.T) {
	brA := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", brA)

	const (
		chID = "ch-shared-id"
		tsA  = int64(5000)
	)

	u.saveLastViewedAt(chID, tsA)
	u.writeLastViewedBatchHook = func(_ lastViewedTarget, _ map[string]int64) error {
		return errors.New("simulated bolt write failure")
	}

	// Logout fails to flush; batch must stay retained under Account A's target.
	_ = u.logoutFrom(serviceMattermost)

	// Switch the recycled User struct to Account B on another protocol.
	u.User = "otherbob"
	u.br = &replayTestBridge{protocol: serviceSlack}

	// Account B's snapshot must not see Account A's queued cursor.
	snapsB := u.snapshotSavedSince([]string{chID})
	assert.Equal(t, savedSinceSnapshot{since: 0, inDB: false}, snapsB[chID])

	// Once BoltDB recovers, flushing writes Account A's cursor to Account A's bucket, not B's.
	u.writeLastViewedBatchHook = nil
	u.flushLastViewedAt()

	_, okB := readSavedLastViewedRaw(t, db, u, chID)
	assert.False(t, okB)

	u.User = testBridgeUser
	u.br = brA

	gotA, okA := readSavedLastViewedRaw(t, db, u, chID)
	assert.True(t, okA)
	assert.Equal(t, tsA, gotA)
}

func TestQuitFlushesLastViewedBeforeClearingBridge(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const (
		chID = "ch-quit-startup"
		ts   = int64(7777)
	)

	// Event loop is not started (simulating a message sent during startup before addUsersToChannels).
	u.saveLastViewedAt(chID, ts)
	u.Srv.Quit(u, "bye")

	// Restore u.br only so readSavedLastViewedRaw resolves the same bucket name.
	u.br = br

	got, ok := readSavedLastViewedRaw(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, ts, got)
}

type lineCaptureConn struct {
	lines []string
}

func (c *lineCaptureConn) Close() error                       { return nil }
func (c *lineCaptureConn) Decode() (*irc.Message, error)      { return nil, io.EOF }
func (c *lineCaptureConn) ResolveHost() string                { return testResolveHost }
func (c *lineCaptureConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *lineCaptureConn) Encode(msg *irc.Message) error {
	if msg.Command == irc.PRIVMSG {
		c.lines = append(c.lines, msg.Trailing)
	}

	return nil
}

func TestAtomicMultiLineWritesDoNotInterleave(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	// No mutex inside lineCaptureConn: -race verifies User.writeMu serializes Conn.Encode.
	capture := &lineCaptureConn{}
	u.Conn = capture

	ch := u.Srv.Channel("&messages")
	_ = ch.Join(u)

	sender := &User{UserInfo: &bridge.UserInfo{Nick: "writer", Host: "mattermost"}}
	payloads := []string{
		"A0\nA1\nA2\nA3\nA4",
		"B0\nB1\nB2\nB3\nB4",
		"C0\nC1\nC2\nC3\nC4",
		"D0\nD1\nD2\nD3\nD4",
	}

	const iterations = 50

	var wg sync.WaitGroup

	for idx, body := range payloads {
		wg.Go(func() {
			for range iterations {
				switch idx % 3 {
				case 0:
					ch.SpoofMessage("writer", body)
				case 1:
					u.MsgSpoofUser(sender, u.Nick, body)
				default:
					ch.Message(sender, body)
				}
			}
		})
	}

	wg.Wait()

	const blockSize = 5

	assert.Len(t, capture.lines, len(payloads)*iterations*blockSize)

	for i := 0; i < len(capture.lines); i += blockSize {
		tag := capture.lines[i][0]
		for j := range blockSize {
			want := string([]byte{tag, byte('0' + j)})
			assert.Equal(t, want, capture.lines[i+j])
		}
	}
}

type cmdCaptureConn struct {
	cmds []string
}

func (c *cmdCaptureConn) Close() error                       { return nil }
func (c *cmdCaptureConn) Decode() (*irc.Message, error)      { return nil, io.EOF }
func (c *cmdCaptureConn) ResolveHost() string                { return testResolveHost }
func (c *cmdCaptureConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *cmdCaptureConn) Encode(msg *irc.Message) error {
	c.cmds = append(c.cmds, msg.Command)

	return nil
}

func TestChannelJoinPartTopicSerializedByJoinMu(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	capture := &cmdCaptureConn{}
	u.Conn = capture

	ch := u.Srv.Channel("#joinmu")

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 50 {
			_ = ch.Join(u)
		}
	})

	wg.Go(func() {
		for range 50 {
			ch.Part(u, "")
		}
	})

	wg.Go(func() {
		for i := range 50 {
			if i%2 == 0 {
				ch.Topic(u, "topic-a")
			} else {
				ch.Topic(u, "topic-b")
			}
		}
	})

	wg.Wait()

	// Membership in ch.usersIdx and u.channels must remain strictly consistent.
	u.RLock()
	_, inUserMap := u.channels[ch]
	u.RUnlock()

	assert.Equal(t, ch.HasUser(u), inUserMap)

	// On the wire, JOIN must always be followed by RPL_ENDOFNAMES before PART or TOPIC.
	inJoinSequence := false

	for _, cmd := range capture.cmds {
		switch cmd {
		case irc.JOIN:
			inJoinSequence = true
		case irc.RPL_ENDOFNAMES:
			inJoinSequence = false
		case irc.PART, irc.TOPIC:
			assert.False(t, inJoinSequence, "received %s mid-JOIN before RPL_ENDOFNAMES", cmd)
		}
	}
}

type joinOrderCaptureConn struct {
	mu     sync.Mutex
	msgs   []*irc.Message
	onJoin func()
}

func (c *joinOrderCaptureConn) Close() error                       { return nil }
func (c *joinOrderCaptureConn) Decode() (*irc.Message, error)      { return nil, io.EOF }
func (c *joinOrderCaptureConn) ResolveHost() string                { return testResolveHost }
func (c *joinOrderCaptureConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *joinOrderCaptureConn) Encode(msg *irc.Message) error {
	cp := *msg

	c.mu.Lock()
	c.msgs = append(c.msgs, &cp)
	hook := c.onJoin
	c.mu.Unlock()

	if msg.Command == irc.JOIN && hook != nil {
		hook()
	}

	return nil
}

func TestChannelJoinDefersRealUsersVisibilityUntilAfterNames(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	otherCapture := &joinOrderCaptureConn{}
	other := NewUser(otherCapture)
	other.UserInfo = &bridge.UserInfo{Nick: "otherreal", User: "u-otherreal", Host: testResolveHost}

	ch := u.Srv.Channel("#join-vis")

	err := ch.Join(other)
	if err != nil {
		t.Fatalf("other join failed: %v", err)
	}

	otherCapture.mu.Lock()
	otherCapture.msgs = nil
	otherCapture.mu.Unlock()

	sender := &User{
		UserInfo: &bridge.UserInfo{Nick: "peer", User: "u-peer", Host: testResolveHost, Ghost: true},
	}

	uCapture := &joinOrderCaptureConn{}
	u.Conn = uCapture

	// Attempt a concurrent broadcast the instant u's JOIN is encoded (before SendNamesResponse).
	// Because u is not yet in realUsersList, this PRIVMSG must not interleave before RPL_ENDOFNAMES.
	uCapture.onJoin = func() {
		done := make(chan struct{})

		go func() {
			defer close(done)

			ch.Message(sender, "mid-join-msg")
		}()

		<-done
	}

	err = ch.Join(u)
	if err != nil {
		t.Fatalf("user join failed: %v", err)
	}

	uCapture.mu.Lock()
	uCapture.onJoin = nil
	uCapture.mu.Unlock()

	// Subsequent broadcast after Join completes must reach u.
	ch.Message(sender, "after-join-msg")

	uCapture.mu.Lock()
	msgs := append([]*irc.Message(nil), uCapture.msgs...)
	uCapture.mu.Unlock()

	var (
		joinCount int
		sawSelfIn bool
		endIdx    = -1
		privIdx   = -1
	)

	for i, m := range msgs {
		switch m.Command {
		case irc.JOIN:
			joinCount++
		case irc.RPL_NAMREPLY:
			if strings.Contains(m.Trailing, u.getNick()) {
				sawSelfIn = true
			}
		case irc.RPL_ENDOFNAMES:
			endIdx = i
		case irc.PRIVMSG:
			assert.Equal(t, "after-join-msg", m.Trailing)

			privIdx = i
		}
	}

	assert.Equal(t, 1, joinCount, "joining user must receive its own JOIN exactly once")
	assert.True(t, sawSelfIn, "RPL_NAMREPLY must include joining user")
	assert.Positive(t, endIdx)
	assert.Greater(t, privIdx, endIdx, "PRIVMSG must only arrive after RPL_ENDOFNAMES")

	// Existing real user must receive u's JOIN exactly once (and both broadcasts).
	otherCapture.mu.Lock()
	otherMsgs := append([]*irc.Message(nil), otherCapture.msgs...)
	otherCapture.mu.Unlock()

	otherJoins := 0

	for _, m := range otherMsgs {
		if m.Command == irc.JOIN {
			otherJoins++
		}
	}

	assert.Equal(t, 1, otherJoins)
}

func TestChannelJoinConcurrentBroadcastOrder(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	sender := &User{
		UserInfo: &bridge.UserInfo{Nick: "peer", User: "u-peer", Host: testResolveHost, Ghost: true},
	}

	stressCapture := &cmdCaptureConn{}
	u.Conn = stressCapture

	chStress := u.Srv.Channel("#join-vis-stress")

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 50 {
			_ = chStress.Join(u)
			chStress.Part(u, "")
		}
	})

	wg.Go(func() {
		for range 200 {
			chStress.Message(sender, "concurrent-msg")
		}
	})

	wg.Wait()

	inJoinSequence := false

	for _, cmd := range stressCapture.cmds {
		switch cmd {
		case irc.JOIN:
			inJoinSequence = true
		case irc.RPL_ENDOFNAMES:
			inJoinSequence = false
		case irc.PRIVMSG:
			assert.False(t, inJoinSequence, "received PRIVMSG mid-JOIN before RPL_ENDOFNAMES")
		}
	}
}

func TestChannelJoinAtomicWithNamesAgainstConcurrentWrite(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	sender := &User{
		UserInfo: &bridge.UserInfo{Nick: "peer", User: "u-peer", Host: testResolveHost, Ghost: true},
	}

	uCapture := &joinOrderCaptureConn{}
	u.Conn = uCapture

	chOther := u.Srv.Channel("#other-concurrent")

	err := chOther.Join(u)
	if err != nil {
		t.Fatalf("other join failed: %v", err)
	}

	uCapture.mu.Lock()
	uCapture.msgs = nil
	uCapture.mu.Unlock()

	msgDone := make(chan struct{})

	// Launch a concurrent PRIVMSG to u the instant JOIN hits the wire. Because Join
	// encodes JOIN + RPL_NAMREPLY + RPL_ENDOFNAMES under one u.writeMu acquisition,
	// the concurrent PRIVMSG must wait until after RPL_ENDOFNAMES.
	uCapture.onJoin = func() {
		started := make(chan struct{})

		go func() {
			defer close(msgDone)

			close(started)
			chOther.Message(sender, "concurrent-other-msg")
		}()

		<-started
		time.Sleep(5 * time.Millisecond)
	}

	chTarget := u.Srv.Channel("#join-atomic")

	err = chTarget.Join(u)
	if err != nil {
		t.Fatalf("target join failed: %v", err)
	}

	uCapture.mu.Lock()
	uCapture.onJoin = nil
	uCapture.mu.Unlock()

	<-msgDone

	uCapture.mu.Lock()
	msgs := append([]*irc.Message(nil), uCapture.msgs...)
	uCapture.mu.Unlock()

	joinIdx := -1
	endIdx := -1
	privIdx := -1

	for i, m := range msgs {
		switch m.Command {
		case irc.JOIN:
			joinIdx = i
		case irc.RPL_ENDOFNAMES:
			endIdx = i
		case irc.PRIVMSG:
			assert.Equal(t, "concurrent-other-msg", m.Trailing)

			privIdx = i
		}
	}

	assert.Zero(t, joinIdx, "JOIN must be emitted first")
	assert.Greater(t, endIdx, joinIdx, "RPL_ENDOFNAMES must follow JOIN")
	assert.Greater(t, privIdx, endIdx, "concurrent PRIVMSG must not interleave between JOIN and RPL_ENDOFNAMES")

	// Empty-channel sendNamesWithLeading encodes [JOIN, RPL_ENDOFNAMES] together.
	uCapture.mu.Lock()
	uCapture.msgs = nil
	uCapture.mu.Unlock()

	chEmpty, ok := u.Srv.Channel("#empty-leading").(*channel)
	if !ok {
		t.Fatal("expected *channel")
	}

	leadJoin := &irc.Message{Prefix: u.Prefix(), Command: irc.JOIN, Params: []string{"#empty-leading"}}

	err = chEmpty.sendNamesWithLeading(u, leadJoin)
	if err != nil {
		t.Fatalf("sendNamesWithLeading on empty channel failed: %v", err)
	}

	uCapture.mu.Lock()
	emptyMsgs := append([]*irc.Message(nil), uCapture.msgs...)
	uCapture.mu.Unlock()

	if assert.Len(t, emptyMsgs, 2) {
		assert.Equal(t, irc.JOIN, emptyMsgs[0].Command)
		assert.Equal(t, irc.RPL_ENDOFNAMES, emptyMsgs[1].Command)
	}

	// Ghost join broadcasts JOIN to existing real users without encoding NAMES to the ghost.
	ghostCapture := &joinOrderCaptureConn{}
	ghost := NewUser(ghostCapture)
	ghost.UserInfo = &bridge.UserInfo{Nick: "ghostpeer", User: "u-ghostpeer", Host: testResolveHost, Ghost: true}

	uCapture.mu.Lock()
	uCapture.msgs = nil
	uCapture.mu.Unlock()

	err = chTarget.Join(ghost)
	if err != nil {
		t.Fatalf("ghost join failed: %v", err)
	}

	assert.True(t, chTarget.HasUser(ghost))

	ghostCapture.mu.Lock()
	assert.Empty(t, ghostCapture.msgs)
	ghostCapture.mu.Unlock()

	uCapture.mu.Lock()
	if assert.Len(t, uCapture.msgs, 1) {
		assert.Equal(t, irc.JOIN, uCapture.msgs[0].Command)
	}
	uCapture.mu.Unlock()
}

func TestChannelJoinAtomicWithNamesAsyncWriteLoop(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	sender := &User{
		UserInfo: &bridge.UserInfo{Nick: "peer", User: "u-peer", Host: testResolveHost, Ghost: true},
	}

	uCapture := &joinOrderCaptureConn{}
	u.Conn = uCapture
	u.startWriteLoopWithSize(64)

	t.Cleanup(func() {
		_ = u.Close()
	})

	chOther := u.Srv.Channel("#other-async")

	err := chOther.Join(u)
	if err != nil {
		t.Fatalf("other join failed: %v", err)
	}

	err = u.flushOutbound()
	if err != nil {
		t.Fatalf("flushOutbound failed: %v", err)
	}

	uCapture.mu.Lock()
	uCapture.msgs = nil
	uCapture.mu.Unlock()

	chStress := u.Srv.Channel("#join-async-stress")

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 50 {
			_ = chStress.Join(u)
			chStress.Part(u, "")
		}
	})

	wg.Go(func() {
		for range 200 {
			chOther.Message(sender, "async-other-msg")
			chStress.Message(sender, "async-same-msg")
		}
	})

	wg.Wait()

	err = u.flushOutbound()
	if err != nil {
		t.Fatalf("flushOutbound after stress failed: %v", err)
	}

	uCapture.mu.Lock()
	msgs := append([]*irc.Message(nil), uCapture.msgs...)
	uCapture.mu.Unlock()

	inJoinSequence := false

	for _, m := range msgs {
		switch m.Command {
		case irc.JOIN:
			inJoinSequence = true
		case irc.RPL_ENDOFNAMES:
			inJoinSequence = false
		case irc.PRIVMSG:
			assert.False(t, inJoinSequence, "received PRIVMSG mid-JOIN before RPL_ENDOFNAMES on async write loop")
		}
	}
}

type syncLineCaptureConn struct {
	mu    sync.Mutex
	lines []string
}

func (c *syncLineCaptureConn) Close() error                       { return nil }
func (c *syncLineCaptureConn) Decode() (*irc.Message, error)      { return nil, io.EOF }
func (c *syncLineCaptureConn) ResolveHost() string                { return testResolveHost }
func (c *syncLineCaptureConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *syncLineCaptureConn) Encode(msg *irc.Message) error {
	if msg.Command == irc.PRIVMSG {
		c.mu.Lock()
		c.lines = append(c.lines, msg.Trailing)
		c.mu.Unlock()
	}

	return nil
}

func (c *syncLineCaptureConn) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make([]string, len(c.lines))
	copy(out, c.lines)

	return out
}

func startTestReplayEventLoop(t *testing.T, u *User) chan *bridge.Event {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	evCh := make(chan *bridge.Event, 16)
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.handleEventChan(ctx, evCh)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	return evCh
}

func waitReplayHeldCount(t *testing.T, u *User, chID string, want int) {
	t.Helper()

	assert.Eventually(t, func() bool {
		u.pendingReplayMu.Lock()
		defer u.pendingReplayMu.Unlock()

		return u.replayGates[chID] != nil && len(u.replayGates[chID].held) == want
	}, time.Second, 5*time.Millisecond)
}

func TestReplayGateHoldsDedupsAndDrainsInOrder(t *testing.T) {
	const (
		chID       = "ch-gate"
		replayedP1 = "replayed-1"
	)

	sender := &bridge.UserInfo{Nick: "sender1", User: "u1"}
	mkMsg := func(id, text, evType string, ts int64, files ...*bridge.File) *bridge.Event {
		return &bridge.Event{Data: &bridge.ChannelMessageEvent{Text: text, ChannelID: chID, MessageID: id, Event: evType, CreateAt: ts, Sender: sender, Files: files}}
	}
	br := &replayTestBridge{
		protocol: serviceMattermost,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{
				mkMsg("p0", "replayed-0", "", 1000),
				mkMsg("p1", replayedP1, "", 2000, &bridge.File{Name: "doc.txt", Size: 10}),
			}
		},
	}

	u, _ := newTestUserBridge(t, "", br)
	capture := &syncLineCaptureConn{}
	u.Conn = capture
	_ = u.Srv.Channel(chID).Join(u)
	evCh := startTestReplayEventLoop(t, u)

	chInfo := &bridge.ChannelInfo{ID: chID, Name: chID}
	u.markPendingReplay([]*bridge.ChannelInfo{chInfo})

	// Send overlapping live events while replay is pending: dup post, dup file, edit of p1, and new p2.
	for _, ev := range []*bridge.Event{
		mkMsg("p1", replayedP1, testEventPosted, 2000),
		{Data: &bridge.FileEvent{ChannelID: chID, MessageID: "p1", Sender: sender, Files: []*bridge.File{{Name: "doc.txt", Size: 10}}}},
		mkMsg("p1", "edited-1", eventPostEdited, 2000),
		mkMsg("p2", "live-2", testEventPosted, 3000),
	} {
		evCh <- ev
	}

	waitReplayHeldCount(t, u, chID, 4)
	assert.Empty(t, capture.snapshot())

	_, ok := u.replaySyncHistory(chInfo, 500, "stored", false)
	assert.True(t, ok)
	u.clearPendingReplay(chID)

	assert.Eventually(t, func() bool { return len(capture.snapshot()) == 5 }, time.Second, 5*time.Millisecond)

	// Send a late duplicate of p1 (as if still buffered in eventChan) plus a brand-new p3.
	evCh <- mkMsg("p1", replayedP1, testEventPosted, 2000)

	evCh <- mkMsg("p3", "live-3", testEventPosted, 4000)

	assert.Eventually(t, func() bool { return len(capture.snapshot()) == 6 }, time.Second, 5*time.Millisecond)

	got := capture.snapshot()
	assert.Contains(t, got[0], "replayed-0")
	assert.Contains(t, got[1], replayedP1)
	assert.Contains(t, got[2], "doc.txt")
	assert.Equal(t, []string{"edited-1", "live-2", "live-3"}, got[3:])
}

func TestReplayGateDrainsHeldEventsOnReplayFailure(t *testing.T) {
	const chID = "ch-gate-fail"

	sender := &bridge.UserInfo{Nick: "sender2", User: "u2"}
	br := &replayTestBridge{
		protocol: serviceMattermost,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return nil
		},
	}

	u, _ := newTestUserBridge(t, "", br)
	capture := &syncLineCaptureConn{}
	u.Conn = capture
	_ = u.Srv.Channel(chID).Join(u)
	evCh := startTestReplayEventLoop(t, u)

	chInfo := &bridge.ChannelInfo{ID: chID, Name: chID}
	u.markPendingReplay([]*bridge.ChannelInfo{chInfo})

	evCh <- &bridge.Event{Data: &bridge.ChannelMessageEvent{Text: "live-during-fail", ChannelID: chID, MessageID: "pLive", Event: testEventPosted, CreateAt: 1000, Sender: sender}}

	waitReplayHeldCount(t, u, chID, 1)

	_, ok := u.replaySyncHistory(chInfo, 500, "stored", false)
	assert.False(t, ok)

	u.clearPendingReplay(chID)

	assert.Eventually(t, func() bool { return len(capture.snapshot()) == 1 }, time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"live-during-fail"}, capture.snapshot())

	assert.Eventually(t, func() bool {
		u.pendingReplayMu.Lock()
		defer u.pendingReplayMu.Unlock()

		return len(u.replayGates) == 0
	}, time.Second, 5*time.Millisecond)
}

func TestReplayGateBackpressureAndPrunesExpiredDedup(t *testing.T) {
	prevTTL := replayDedupTTL
	replayDedupTTL = 15 * time.Millisecond

	t.Cleanup(func() {
		replayDedupTTL = prevTTL
	})

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	const chID = "ch-cap"

	gen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})

	for i := range maxReplayHoldPerChannel {
		ev := &bridge.Event{Data: &bridge.ChannelMessageEvent{ChannelID: chID, MessageID: string(rune('a' + (i % 26))), CreateAt: int64(i + 1)}}
		_, held := u.checkReplayGate(chID, ev)
		assert.True(t, held)
	}

	// The 257th replayable event must not block handleEventChan; it latches cursor protection
	// at T-1 while keeping the first 256 held events in order.
	overflowTS := int64(5000)
	_, held := u.checkReplayGate(chID, &bridge.Event{Data: &bridge.ChannelMessageEvent{ChannelID: chID, MessageID: "extra", CreateAt: overflowTS}})
	assert.True(t, held)

	// Non-replayable lifecycle events (e.g. ChannelDeleteEvent) must still be retained
	// even when the hold queue is full, without zeroing failedSince.
	_, held = u.checkReplayGate(chID, &bridge.Event{Data: &bridge.ChannelDeleteEvent{ChannelID: chID}})
	assert.True(t, held)

	u.recordReplayedID(gen, chID, "p-exp", nil)
	assert.False(t, u.finishPendingReplay(gen, chID, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 100}))

	batch, ok := u.popReadyReplayQueue()
	assert.True(t, ok)
	assert.Len(t, batch.held, maxReplayHoldPerChannel+1)
	oldest, ok := batch.held[0].Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, int64(1), oldest.CreateAt)
	assert.IsType(t, &bridge.ChannelDeleteEvent{}, batch.held[maxReplayHoldPerChannel].Data)
	u.finishHeldDrain(chID, batch.gen, true, false, 0, batch.postDrain)
	u.endChannelDispatch(batch.dispatchToken)

	// Overflow protection survives the in-flight replay, rejects stale failRev,
	// and requires recovery <= overflowTS-1 with matching failRev.
	curGen, curRev, hasFail := u.replayFailureState(chID)
	assert.True(t, hasFail)
	u.clearReplayFailureIfCovered(curGen, chID, overflowTS-1, curRev-1)
	assert.True(t, u.isReplayCursorProtected(chID))
	u.clearReplayFailureIfCovered(curGen, chID, overflowTS, curRev)
	assert.True(t, u.isReplayCursorProtected(chID))
	u.clearReplayFailureIfCovered(curGen, chID, overflowTS-1, curRev)
	assert.False(t, u.isReplayCursorProtected(chID))

	time.Sleep(25 * time.Millisecond)
	u.pruneExpiredReplayDedup()

	u.pendingReplayMu.Lock()
	assert.Empty(t, u.replayGates)
	u.pendingReplayMu.Unlock()
}

func TestReplayGateGenerationDedupRingAndFileFilter(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	const chID = "ch-gen"

	// Generation-scoped clear ignores stale workers from a prior session.
	oldGen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	u.resetReplayState()

	newGen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	assert.NotEqual(t, oldGen, newGen)

	// A stale generation release must return false (must not signal cursor save).
	assert.False(t, u.finishPendingReplay(oldGen, chID, false, 0, &replayPostDrain{saveLastViewed: true}))
	assert.True(t, u.isPendingReplay(chID))

	// Dedup ring retains the newest maxReplayDedupIDs rather than only the oldest.
	var dedup replayDedupState
	for i := range maxReplayDedupIDs + 5 {
		dedup.record(string(rune(i+1))+"-id", nil)
	}

	assert.Len(t, dedup.msgIDs, maxReplayDedupIDs)

	_, hasOldest := dedup.msgIDs[string(rune(1))+"-id"]
	assert.False(t, hasOldest)

	_, hasNewest := dedup.msgIDs[string(rune(maxReplayDedupIDs+5))+"-id"]
	assert.True(t, hasNewest)

	// Per-attachment FileEvent dedup keeps newly added attachments on edited posts.
	dedup.record("p-file", []*bridge.File{{Name: "old.png", URL: "https://ex/old.png"}})

	ev := &bridge.Event{Data: &bridge.FileEvent{
		ChannelID: chID,
		MessageID: "p-file",
		Files: []*bridge.File{
			{Name: "old.png", URL: "https://ex/old.png"},
			{Name: "new.png", URL: "https://ex/new.png"},
		},
	}}

	filtered, keep := dedup.filterEvent(ev)
	assert.True(t, keep)

	fe, ok := filtered.Data.(*bridge.FileEvent)
	assert.True(t, ok)
	assert.Len(t, fe.Files, 1)
	assert.Equal(t, "new.png", fe.Files[0].Name)

	// Lifecycle events carry channel IDs for gating.
	assert.Equal(t, chID, replayGateChannelID(&bridge.Event{Data: &bridge.ChannelUpdateEvent{ChannelID: chID}}))
	assert.Equal(t, chID, replayGateChannelID(&bridge.Event{Data: &bridge.ChannelDeleteEvent{ChannelID: chID}}))
	assert.Equal(t, chID, replayGateChannelID(&bridge.Event{Data: &bridge.ChannelCreateEvent{ChannelID: chID}}))
}

func TestReplayGateHeldDedupSurvivesTTLAndPreservesUnexpiredOnResync(t *testing.T) {
	prevTTL := replayDedupTTL
	replayDedupTTL = 15 * time.Millisecond

	t.Cleanup(func() {
		replayDedupTTL = prevTTL
	})

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	const chID = "ch-ttl"

	gen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	_, held := u.checkReplayGate(chID, &bridge.Event{
		Data: &bridge.ChannelMessageEvent{ChannelID: chID, MessageID: "p1", Event: testEventPosted},
	})
	assert.True(t, held)

	u.recordReplayedID(gen, chID, "p1", nil)
	u.finishPendingReplay(gen, chID, false, 0, nil)

	// Even after TTL expires before drain, heldDedup still suppresses the held duplicate.
	time.Sleep(25 * time.Millisecond)

	batch, ok := u.popReadyReplayQueue()
	assert.True(t, ok)
	u.finishHeldDrain(chID, batch.gen, true, false, 0, batch.postDrain)
	u.endChannelDispatch(batch.dispatchToken)

	_, keepHeld := batch.heldDedup.filterEvent(batch.held[0])
	assert.False(t, keepHeld)
	assert.Nil(t, batch.liveDedup)

	// Unexpired dedup IDs survive a back-to-back markPendingReplay even when held is empty.
	replayDedupTTL = time.Minute
	gen2 := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	u.recordReplayedID(gen2, chID, "p2", nil)
	u.finishPendingReplay(gen2, chID, false, 0, nil)

	gen3 := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	u.finishPendingReplay(gen3, chID, false, 0, nil)

	batch3, isHeld := u.checkReplayGate(chID, &bridge.Event{
		Data: &bridge.ChannelMessageEvent{ChannelID: chID, MessageID: "p2", Event: testEventPosted},
	})
	assert.False(t, isHeld)
	u.endChannelDispatch(batch3.dispatchToken)

	_, keepLive := batch3.liveDedup.filterEvent(&bridge.Event{
		Data: &bridge.ChannelMessageEvent{ChannelID: chID, MessageID: "p2", Event: testEventPosted},
	})
	assert.False(t, keepLive)
}

type failingEncodeConn struct {
	err error
}

func (c *failingEncodeConn) Close() error                       { return nil }
func (c *failingEncodeConn) Decode() (*irc.Message, error)      { return nil, io.EOF }
func (c *failingEncodeConn) ResolveHost() string                { return testResolveHost }
func (c *failingEncodeConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *failingEncodeConn) Encode(_ *irc.Message) error        { return c.err }

func TestReplayGateManualReplayRecoveryAndDrainFailure(t *testing.T) {
	const (
		chID     = "ch-recover"
		seededTS = int64(1000)
	)

	br := &replayTestBridge{
		protocol: serviceMattermost,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{}
		},
	}

	u, db := newTestUserBridge(t, "", br)
	u.saveLastViewedAt(chID, seededTS)

	// Sync failure latches replayFailed with failedSince = 1000.
	gen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	u.finishPendingReplay(gen, chID, true, seededTS, nil)
	assert.True(t, u.isReplayCursorProtected(chID))

	// A subsequent skipped/canceled sync (postDrain == nil) must NOT clear replayFailed.
	genSkip := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	u.finishPendingReplay(genSkip, chID, false, 0, nil)
	assert.True(t, u.isReplayCursorProtected(chID))

	// A shorter manual REPLAY (since 2000 > 1000) must NOT clear the latch.
	chInfo := &bridge.ChannelInfo{ID: chID, Name: chID}
	assert.True(t, u.replayHistory(chInfo, 2000, "manual"))
	assert.True(t, u.isReplayCursorProtected(chID))

	// A manual REPLAY covering <= failedSince clears the latch and re-enables cursor saves.
	assert.True(t, u.replayHistory(chInfo, seededTS, "manual"))
	assert.False(t, u.isReplayCursorProtected(chID))

	// finishHeldDrain must not delete the gate if another replay is already pending.
	gen2 := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chID, Name: chID}})
	u.finishHeldDrain(chID, gen2, true, false, 0, nil)

	u.pendingReplayMu.Lock()
	assert.NotNil(t, u.replayGates[chID])
	u.pendingReplayMu.Unlock()

	u.finishPendingReplay(gen2, chID, false, 0, nil)

	ts, ok := readSavedLastViewed(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, seededTS, ts)
}

func TestReplayGateDrainWriteFailureAndRecoveryBoundary(t *testing.T) {
	const (
		chID     = "ch-drain-err"
		seededTS = int64(1000)
	)

	br := &replayTestBridge{
		protocol: serviceMattermost,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{}
		},
	}

	u, db := newTestUserBridge(t, "", br)
	u.saveLastViewedAt(chID, seededTS)
	_ = u.Srv.Channel(chID).Join(u)
	u.Conn = &failingEncodeConn{err: errors.New("broken pipe")}

	peer := &bridge.UserInfo{Nick: "peer", User: "u2"}
	batch := replayBatch{
		channelID: chID,
		gen:       u.currentReplayGen(),
		held: []*bridge.Event{
			{Data: &bridge.ChannelMessageEvent{Text: "fail-write", ChannelID: chID, MessageID: "pErr", Event: testEventPosted, CreateAt: 5000, Sender: peer}},
		},
		postDrain: &replayPostDrain{updateLastViewed: true, saveLastViewed: true, recoverySince: 3000},
	}

	completed, drainFailed, failedSince := u.dispatchHeldBatch(context.Background(), batch)
	assert.False(t, completed)
	assert.True(t, drainFailed)
	assert.Equal(t, int64(3000), failedSince)

	u.finishHeldDrain(chID, batch.gen, completed, drainFailed, failedSince, batch.postDrain)
	assert.True(t, u.isReplayCursorProtected(chID))

	// Manual REPLAY after 3000 must not clear protection; <= 3000 clears it.
	chInfo := &bridge.ChannelInfo{ID: chID, Name: chID}
	assert.True(t, u.replayHistory(chInfo, 4000, "manual"))
	assert.True(t, u.isReplayCursorProtected(chID))
	assert.True(t, u.replayHistory(chInfo, 3000, "manual"))
	assert.False(t, u.isReplayCursorProtected(chID))

	// File and reaction write failures propagate as dispatchWriteFailed.
	status, _ := u.dispatchEvent(&bridge.Event{
		Data: &bridge.FileEvent{ChannelID: chID, MessageID: "pFile", Sender: peer, Files: []*bridge.File{{Name: "a.txt", Size: 1}}},
	})
	assert.Equal(t, dispatchWriteFailed, status)

	status, _ = u.dispatchEvent(&bridge.Event{
		Data: &bridge.ReactionAddEvent{ChannelID: chID, MessageID: "pReact", Reaction: "+1", Sender: peer},
	})
	assert.Equal(t, dispatchWriteFailed, status)

	// Unknown failedSince (0) must remain protected against manual REPLAY.
	u.finishHeldDrain(chID, u.currentReplayGen(), false, true, 0, nil)
	assert.True(t, u.replayHistory(chInfo, 1, "manual"))
	assert.True(t, u.isReplayCursorProtected(chID))

	ts, ok := readSavedLastViewed(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, seededTS, ts)
}

func TestReplayGateOverlappingFailureAndExclusiveBoundary(t *testing.T) {
	const chID = "ch-overlap-bound"

	br := &replayTestBridge{
		protocol: serviceMattermost,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{}
		},
	}

	u, _ := newTestUserBridge(t, "[mattermost]\n", br)
	_ = u.Srv.Channel(chID).Join(u)
	u.Conn = &failingEncodeConn{err: errors.New("broken pipe")}

	chInfo := &bridge.ChannelInfo{ID: chID, Name: chID}
	peer := &bridge.UserInfo{Nick: "peer2", User: "u2"}

	// Failed held post with nil postDrain uses T-1 as exclusive recovery boundary.
	_, drainFailed, failedSince := u.dispatchHeldBatch(context.Background(), replayBatch{
		channelID: chID,
		gen:       u.currentReplayGen(),
		held:      []*bridge.Event{{Data: &bridge.ChannelMessageEvent{Text: "fail-post", ChannelID: chID, MessageID: "pFail", Event: testEventPosted, CreateAt: 5000, Sender: peer}}},
	})
	assert.True(t, drainFailed)
	assert.Equal(t, int64(4999), failedSince)

	u.finishHeldDrain(chID, u.currentReplayGen(), false, drainFailed, failedSince, nil)
	assert.True(t, u.replayHistory(chInfo, 5000, "manual"))
	assert.True(t, u.isReplayCursorProtected(chID))
	assert.True(t, u.replayHistory(chInfo, 4999, "manual"))
	assert.False(t, u.isReplayCursorProtected(chID))

	// Overlapping sync failure must survive a subsequent skipped sync.
	gen1 := u.markPendingReplay([]*bridge.ChannelInfo{chInfo})
	gen2 := u.markPendingReplay([]*bridge.ChannelInfo{chInfo})
	assert.False(t, u.finishPendingReplay(gen1, chID, true, 2500, nil))
	assert.False(t, u.finishPendingReplay(gen2, chID, false, 0, nil))
	assert.True(t, u.isReplayCursorProtected(chID))
	assert.True(t, u.replayHistory(chInfo, 2501, "manual"))
	assert.True(t, u.isReplayCursorProtected(chID))
	assert.True(t, u.replayHistory(chInfo, 2500, "manual"))
	assert.False(t, u.isReplayCursorProtected(chID))
}

func TestReplayGateSelfJoinHistoryFailureContinuesHeldBatch(t *testing.T) {
	const chID = "ch-self-join"

	br := &replayTestBridge{
		protocol: serviceMattermost,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return nil
		},
	}

	u, _ := newTestUserBridge(t, "[mattermost]\nJoinReplayDuration = \"1h\"\n", br)
	capture := &syncLineCaptureConn{}
	u.Conn = capture

	batch := replayBatch{
		channelID: chID,
		gen:       u.currentReplayGen(),
		held: []*bridge.Event{
			{Data: &bridge.ChannelAddEvent{ChannelID: chID, CreateAt: 2000, Added: []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}}}},
			{Data: &bridge.ChannelMessageEvent{Text: "after-self-join", ChannelID: chID, MessageID: "pAfter", Event: testEventPosted, CreateAt: 3000, Sender: &bridge.UserInfo{Nick: "peer", User: "u2"}}},
		},
		postDrain: &replayPostDrain{updateLastViewed: true, saveLastViewed: true, recoverySince: 1500},
	}

	completed, drainFailed, failedSince := u.dispatchHeldBatch(context.Background(), batch)
	assert.True(t, completed)
	assert.True(t, drainFailed)
	assert.Equal(t, int64(1500), failedSince)
	assert.Equal(t, []string{"after-self-join"}, capture.snapshot())

	// With nil postDrain (e.g. after a lazy skip), self-join history failure retains
	// the JoinReplayDuration lower bound rather than the later join CreateAt.
	const chID2 = "ch-self-join-nil-postdrain"

	joinCreateAt := time.Now().UnixMilli()
	completed, drainFailed, failedSince = u.dispatchHeldBatch(context.Background(), replayBatch{
		channelID: chID2,
		gen:       u.currentReplayGen(),
		held: []*bridge.Event{
			{Data: &bridge.ChannelAddEvent{ChannelID: chID2, CreateAt: joinCreateAt, Added: []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}}}},
		},
	})
	assert.True(t, completed)
	assert.True(t, drainFailed)
	assert.Positive(t, failedSince)
	assert.Less(t, failedSince, joinCreateAt-int64(30*time.Minute/time.Millisecond))

	// Normal live self-join (no held batch) whose history fetch fails must also latch protection.
	const chID3 = "ch-self-join-live"

	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelAddEvent{ChannelID: chID3, CreateAt: joinCreateAt, Added: []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}}},
	})
	assert.True(t, u.isReplayCursorProtected(chID3))
}

func TestReplayGateSyncRecoveryCoverageAndTriggerWriteFailure(t *testing.T) {
	const (
		chID     = "ch-sync-cover"
		seededTS = int64(500)
	)

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)
	u.saveLastViewedAt(chID, seededTS)
	_ = u.Srv.Channel(chID).Join(u)

	chInfo := &bridge.ChannelInfo{ID: chID, Name: chID}

	// Failure at 1000 must not be cleared by a later sync starting at 2000.
	gen := u.markPendingReplay([]*bridge.ChannelInfo{chInfo})
	assert.False(t, u.finishPendingReplay(gen, chID, true, 1000, nil))
	assert.True(t, u.isReplayCursorProtected(chID))

	gen = u.markPendingReplay([]*bridge.ChannelInfo{chInfo})
	_, startRev, _ := u.replayFailureState(chID)
	assert.False(t, u.finishPendingReplay(gen, chID, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 2000, failRev: startRev}))
	assert.True(t, u.isReplayCursorProtected(chID))

	// A sync starting at <= 1000 with matching failRev covers the failed interval and clears protection.
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chInfo})
	_, startRev, _ = u.replayFailureState(chID)
	assert.True(t, u.finishPendingReplay(gen, chID, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 1000, failRev: startRev}))
	assert.False(t, u.isReplayCursorProtected(chID))

	// Triggering live event write failure after held batch must block cursor save.
	u.Conn = &failingEncodeConn{err: errors.New("broken pipe")}
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chInfo})
	peer := &bridge.UserInfo{Nick: "peer3", User: "u3"}
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "held-msg", ChannelID: chID, MessageID: "pHeld", Event: testEventPosted, CreateAt: 3000, Sender: peer},
	})
	assert.False(t, u.finishPendingReplay(gen, chID, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 2500}))

	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "trigger-msg", ChannelID: chID, MessageID: "pTrig", Event: testEventPosted, CreateAt: 4000, Sender: peer},
	})
	assert.True(t, u.isReplayCursorProtected(chID))

	ts, ok := readSavedLastViewed(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, seededTS, ts)

	// Merging an unknown failure boundary (0) with a timestamped failure in either
	// order must preserve the unknown boundary so later syncs cannot clear protection.
	const chUnknown = "ch-unknown-merge"

	chUnknownInfo := &bridge.ChannelInfo{ID: chUnknown, Name: chUnknown}
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chUnknownInfo})
	assert.False(t, u.finishPendingReplay(gen, chUnknown, true, 0, nil))
	u.finishHeldDrain(chUnknown, u.currentReplayGen(), false, true, 1000, nil)
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chUnknownInfo})
	assert.False(t, u.finishPendingReplay(gen, chUnknown, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 1}))
	assert.True(t, u.isReplayCursorProtected(chUnknown))
}

func TestReplayGateAsyncTriggerWriteFailure(t *testing.T) {
	const (
		chAsyncTrig = "ch-async-trigger-fail"
		seededTS    = int64(500)
	)

	br := &replayTestBridge{protocol: serviceMattermost}
	uAsync, dbAsync := newTestUserBridge(t, "", br)
	uAsync.saveLastViewedAt(chAsyncTrig, seededTS)
	_ = uAsync.Srv.Channel(chAsyncTrig).Join(uAsync)

	bc := newBlockingWriteConn()
	bc.failErr = errors.New("broken pipe")
	uAsync.Conn = bc
	uAsync.startWriteLoopWithSize(16)

	peer := &bridge.UserInfo{Nick: "peer3", User: "u3"}
	chAsyncInfo := &bridge.ChannelInfo{ID: chAsyncTrig, Name: chAsyncTrig}
	gen := uAsync.markPendingReplay([]*bridge.ChannelInfo{chAsyncInfo})
	uAsync.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "async-held-msg", ChannelID: chAsyncTrig, MessageID: "pAsyncHeld", Event: testEventPosted, CreateAt: 3000, Sender: peer},
	})
	assert.False(t, uAsync.finishPendingReplay(gen, chAsyncTrig, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 2500}))

	close(bc.block)

	uAsync.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "async-trigger-msg", ChannelID: chAsyncTrig, MessageID: "pAsyncTrig", Event: testEventPosted, CreateAt: 4000, Sender: peer},
	})
	assert.True(t, uAsync.isReplayCursorProtected(chAsyncTrig))

	tsAsync, okAsync := readSavedLastViewed(t, dbAsync, uAsync, chAsyncTrig)
	assert.True(t, okAsync)
	assert.Equal(t, seededTS, tsAsync)

	err := uAsync.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}
}

type blockingWriteConn struct {
	mu      sync.Mutex
	lines   []string
	block   chan struct{}
	closed  chan struct{}
	once    sync.Once
	failErr error
}

func newBlockingWriteConn() *blockingWriteConn {
	return &blockingWriteConn{
		block:  make(chan struct{}),
		closed: make(chan struct{}),
	}
}

func (c *blockingWriteConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
	})

	return nil
}

func (c *blockingWriteConn) Decode() (*irc.Message, error)      { return nil, io.EOF }
func (c *blockingWriteConn) ResolveHost() string                { return testResolveHost }
func (c *blockingWriteConn) SetWriteDeadline(_ time.Time) error { return nil }

func (c *blockingWriteConn) Encode(msg *irc.Message) error {
	select {
	case <-c.block:
	case <-c.closed:
		return io.ErrClosedPipe
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.failErr != nil {
		return c.failErr
	}

	c.lines = append(c.lines, msg.Trailing)

	return nil
}

func TestUserAsyncWriteLoopNonBlockingAndAtomic(t *testing.T) {
	const testAsyncChan = "#ch"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	bc := newBlockingWriteConn()
	u.Conn = bc
	u.startWriteLoopWithSize(64)

	// Encode must return immediately while the underlying Conn is blocked.
	done := make(chan error, 1)

	go func() {
		done <- u.encodeLines(irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}}, "L0\nL1\nL2", false)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected encodeLines error: %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("encodeLines blocked despite available outbound queue capacity")
	}

	close(bc.block)

	err := u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}

	bc.mu.Lock()
	assert.Equal(t, []string{"L0", "L1", "L2"}, bc.lines)
	bc.mu.Unlock()
}

func TestUserAsyncWriteLoopUnblocksFullQueueOnClose(t *testing.T) {
	t.Parallel()

	const testAsyncChan = "#ch"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	// Join a channel before swapping in the blocked Conn so Close exercises ch.Part
	// with a full outbound queue and stalled socket.
	ch := u.Srv.Channel(testAsyncChan)

	err := ch.Join(u)
	if err != nil {
		t.Fatalf("unexpected Join error: %v", err)
	}

	bc := newBlockingWriteConn()
	u.Conn = bc
	u.startWriteLoopWithSize(1)

	// First message enters writeLoop and blocks on bc.block; second fills the 1-slot buffer.
	err = u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m1"})
	if err != nil {
		t.Fatalf("unexpected Encode error for m1: %v", err)
	}

	err = u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m2"})
	if err != nil {
		t.Fatalf("unexpected Encode error for m2: %v", err)
	}

	// Third message blocks on the full queue until Close unblocks it without deadlocking.
	blockedErr := make(chan error, 1)

	go func() {
		blockedErr <- u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m3"})
	}()

	time.Sleep(20 * time.Millisecond)

	err = u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}

	select {
	case err = <-blockedErr:
		if !errors.Is(err, errWriteClosed) {
			t.Fatalf("expected errWriteClosed, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Encode remained blocked after User.Close")
	}
}

func TestUserAsyncWriteLoopSurfacesWriteError(t *testing.T) {
	const testAsyncChan = "#ch"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	bc := newBlockingWriteConn()
	bc.failErr = errors.New("broken pipe")
	u.Conn = bc
	u.startWriteLoopWithSize(8)

	// Keep bc.block open until the first Encode returns so error propagation is deterministic.
	err := u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "fail1"})
	if err != nil {
		t.Fatalf("unexpected Encode error for fail1: %v", err)
	}

	close(bc.block)

	var surfaced error

	for range 20 {
		time.Sleep(5 * time.Millisecond)

		err = u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "fail2"})
		if err != nil {
			surfaced = err
			break
		}
	}

	if surfaced == nil || surfaced.Error() != "broken pipe" {
		t.Fatalf("expected broken pipe error to surface, got %v", surfaced)
	}

	err = u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}
}

func TestUserAsyncWriteLoopCursorAdvancesOnlyAfterSocketWrite(t *testing.T) {
	const chID = "ch-async-cursor"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)

	const seededTS = int64(1000)
	u.saveLastViewedAt(chID, seededTS)
	u.flushLastViewedAt()

	bc := newBlockingWriteConn()
	bc.failErr = errors.New("broken pipe")
	u.Conn = bc
	u.startWriteLoopWithSize(16)

	peer := &bridge.UserInfo{Nick: "asyncpeer", User: "u1"}
	u.dispatchEvent(&bridge.Event{
		Data: &bridge.ChannelMessageEvent{
			Text:      "will-fail",
			ChannelID: chID,
			MessageID: "p1",
			Event:     testEventPosted,
			CreateAt:  2000,
			Sender:    peer,
		},
	})

	// Release the blocked writer and flush so writeLoop runs both onFlush callbacks
	// (saveLastViewedAt and updateLastEventTime) before Close; neither may advance.
	close(bc.block)

	flushErr := u.flushOutbound()
	if flushErr == nil || flushErr.Error() != "broken pipe" {
		t.Fatalf("expected broken pipe from flushOutbound, got %v", flushErr)
	}

	err := u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}

	u.flushLastViewedAt()

	ts, ok := readSavedLastViewed(t, db, u, chID)
	assert.True(t, ok)
	assert.Equal(t, seededTS, ts)
	assert.Equal(t, int64(0), u.lastEventTime.Load())
}

func TestUserAsyncWriteLoopLatchesFirstWriteError(t *testing.T) {
	const testAsyncChan = "#ch"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	bc := newBlockingWriteConn()
	bc.failErr = errors.New("transient write timeout")
	u.Conn = bc
	u.startWriteLoopWithSize(8)

	// Queue two messages before unblocking so writeLoop sees a failing write
	// followed by a succeeding write in the same queue.
	err := u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m1"})
	if err != nil {
		t.Fatalf("unexpected Encode error for m1: %v", err)
	}

	err = u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m2"})
	if err != nil {
		t.Fatalf("unexpected Encode error for m2: %v", err)
	}

	// Clear failErr after m1 fails? Even simpler: verify processOutboundWrite latches batchErr.
	close(bc.block)

	flushErr := u.flushOutbound()
	if flushErr == nil || flushErr.Error() != "transient write timeout" {
		t.Fatalf("expected latched error from flushOutbound, got %v", flushErr)
	}

	// First latched write error must close the underlying Conn so the read loop
	// observes EOF/closed and triggers disconnect cleanup, while keeping lastWriteErr latched.
	select {
	case <-bc.closed:
	case <-time.After(time.Second):
		t.Fatal("expected underlying Conn to be closed on first latched write error")
	}

	errPtr := u.lastWriteErr.Load()
	if errPtr == nil || (*errPtr).Error() != "transient write timeout" {
		t.Fatalf("expected lastWriteErr to remain latched, got %v", errPtr)
	}

	err = u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}
}

func TestUserAsyncWriteLoopInvalidatesCallbacksOnSessionEnd(t *testing.T) {
	t.Parallel()

	const testAsyncChan = "#ch"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	bc := newBlockingWriteConn()
	u.Conn = bc
	u.startWriteLoopWithSize(8)

	err := u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m1"})
	if err != nil {
		t.Fatalf("unexpected Encode error: %v", err)
	}

	var called atomic.Bool

	u.afterOutboundFlush(func(error) {
		called.Store(true)
	})

	// Socket is stalled, so finishOutboundSession hits writeCloseDrainLimit and
	// bumps writeSessionGen to invalidate the queued callback.
	u.finishOutboundSession()

	close(bc.block)

	err = u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}

	assert.False(t, called.Load(), "stale-session afterOutboundFlush callback must not run after finishOutboundSession")
}

func TestUserAsyncWriteLoopDispatchHeldBatchFlushesOutbound(t *testing.T) {
	const chID = "ch-held-flush"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	bc := newBlockingWriteConn()
	bc.failErr = errors.New("broken pipe")
	u.Conn = bc
	u.startWriteLoopWithSize(16)

	peer := &bridge.UserInfo{Nick: "heldpeer", User: "u1"}
	batch := replayBatch{
		channelID: chID,
		held: []*bridge.Event{
			{
				Data: &bridge.ChannelMessageEvent{
					Text:      "held-msg",
					ChannelID: chID,
					MessageID: "p-held-1",
					Event:     testEventPosted,
					CreateAt:  5000,
					Sender:    peer,
				},
			},
		},
	}

	close(bc.block)

	completed, drainFailed, failedSince := u.dispatchHeldBatch(context.Background(), batch)
	assert.False(t, completed)
	assert.True(t, drainFailed)
	assert.Equal(t, int64(4999), failedSince)

	err := u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}
}

func TestUserAsyncWriteLoopDisconnectsWedgedClient(t *testing.T) {
	t.Parallel()

	const testAsyncChan = "#ch"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	bc := newBlockingWriteConn()
	u.Conn = bc
	u.writeEnqueueLimit = 50 * time.Millisecond
	u.startWriteLoopWithSize(1)

	// m1 enters writeLoop and blocks on bc.block; m2 fills the 1-slot queue.
	err := u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m1"})
	if err != nil {
		t.Fatalf("unexpected Encode error for m1: %v", err)
	}

	err = u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m2"})
	if err != nil {
		t.Fatalf("unexpected Encode error for m2: %v", err)
	}

	// m3 hits the full queue, exceeds writeEnqueueLimit, and triggers wedged-client disconnect.
	err = u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "m3"})
	if !errors.Is(err, errWriteQueueFull) {
		t.Fatalf("expected errWriteQueueFull, got %v", err)
	}

	select {
	case <-bc.closed:
	case <-time.After(time.Second):
		t.Fatal("expected underlying Conn to be closed for wedged client")
	}

	err = u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}
}

type slowWriteConn struct {
	delay  time.Duration
	closed chan struct{}
	once   sync.Once
}

func newSlowWriteConn(delay time.Duration) *slowWriteConn {
	return &slowWriteConn{
		delay:  delay,
		closed: make(chan struct{}),
	}
}

func (c *slowWriteConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
	})

	return nil
}

func (c *slowWriteConn) Encode(*irc.Message) error {
	select {
	case <-c.closed:
		return io.ErrClosedPipe
	case <-time.After(c.delay):
		return nil
	}
}

func (c *slowWriteConn) Decode() (*irc.Message, error) {
	<-c.closed
	return nil, io.EOF
}

func (c *slowWriteConn) ResolveHost() string              { return "localhost" }
func (c *slowWriteConn) SetWriteDeadline(time.Time) error { return nil }

func TestUserAsyncWriteLoopDisconnectsSlowDrainingClient(t *testing.T) {
	t.Parallel()

	const testAsyncChan = "#ch"

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	// Each write takes 20ms (< 60ms writeEnqueueLimit), so individual enqueues succeed,
	// but sustained backpressure across enqueues must still disconnect the client.
	sc := newSlowWriteConn(20 * time.Millisecond)
	u.Conn = sc
	u.writeEnqueueLimit = 60 * time.Millisecond
	u.startWriteLoopWithSize(2)

	var gotErr error

	for range 20 {
		gotErr = u.Encode(&irc.Message{Command: irc.PRIVMSG, Params: []string{testAsyncChan}, Trailing: "slow"})
		if gotErr != nil {
			break
		}
	}

	if !errors.Is(gotErr, errWriteQueueFull) {
		t.Fatalf("expected errWriteQueueFull for slow-draining client, got %v", gotErr)
	}

	select {
	case <-sc.closed:
	case <-time.After(time.Second):
		t.Fatal("expected underlying Conn to be closed for slow-draining client")
	}

	err := u.Close()
	if err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}
}

func TestHandleChannelUpdateEventEvictsGhosts(t *testing.T) {
	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch1", Name: "new-name"},
		},
	}

	u, _ := newTestUserBridge(t, "", br)

	oldCh := u.Srv.ChannelWithName("ch1", "#old-name")

	err := oldCh.Join(u)
	if err != nil {
		t.Fatalf("Join user failed: %v", err)
	}

	ghost := u.CreateUserFromInfo(&bridge.UserInfo{
		Nick:  "alice",
		User:  "alice-id",
		Ghost: true,
	})

	err = oldCh.Join(ghost)
	if err != nil {
		t.Fatalf("Join ghost failed: %v", err)
	}

	u.handleChannelUpdateEvent(&bridge.ChannelUpdateEvent{
		ChannelID:   "ch1",
		Name:        "new-name",
		DisplayName: "New Name",
	})

	if oldCh.Len() != 0 {
		t.Fatalf("expected old channel to have 0 users after rename, got %d", oldCh.Len())
	}

	if ghost.NumChannels() != 0 {
		t.Fatalf("expected ghost to be evicted from old channel, still in %d channel(s)", ghost.NumChannels())
	}
}

func TestReleaseMsgChanLocksDeletesIdleAndPreservesReplaced(t *testing.T) {
	u := &User{UserBridge: &UserBridge{}}
	u.msgChanLocks = make(map[string]chan struct{})

	_, first := u.getMsgChanLocks("ch1", "ch2")
	prevs, second := u.getMsgChanLocks("ch1")

	if len(prevs) != 1 || prevs[0] != first {
		t.Fatalf("expected second lock on ch1 to chain onto first")
	}

	close(first)
	u.releaseMsgChanLocks(first, "ch1", "ch2")

	u.msgChanLockMutex.Lock()
	_, ch2Exists := u.msgChanLocks["ch2"]
	ch1Tail := u.msgChanLocks["ch1"]
	u.msgChanLockMutex.Unlock()

	if ch2Exists {
		t.Fatal("expected idle ch2 lock entry to be deleted")
	}

	if ch1Tail != second {
		t.Fatal("expected replaced ch1 lock entry to remain pointing to second")
	}

	close(second)
	u.releaseMsgChanLocks(second, "ch1")

	u.msgChanLockMutex.Lock()
	remaining := len(u.msgChanLocks)
	u.msgChanLockMutex.Unlock()

	if remaining != 0 {
		t.Fatalf("expected msgChanLocks to be empty after all locks released, got %d", remaining)
	}
}

func TestPruneUpdateCounter(t *testing.T) {
	u := &User{UserBridge: &UserBridge{}}
	u.updateCounter = map[string]time.Time{
		"expired": time.Now().Add(-updateLastViewedDebounce - time.Second),
		"fresh":   time.Now(),
	}

	u.pruneUpdateCounter()

	u.updateCounterMutex.Lock()
	_, hasExpired := u.updateCounter["expired"]
	_, hasFresh := u.updateCounter["fresh"]
	u.updateCounterMutex.Unlock()

	if hasExpired {
		t.Fatal("expected expired updateCounter entry to be pruned")
	}

	if !hasFresh {
		t.Fatal("expected fresh updateCounter entry to be retained")
	}
}

func TestClearChannelStateAndResetSessionState(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	u.setMsgLast("ch1", "post1", "root1")
	u.setMsgLast("ch2", "post2", "root2")
	u.setMsgLastRecv("ch1", "recv1", "")
	u.recordDMTopic("ch1", "topic1")

	u.updateCounterMutex.Lock()
	u.updateCounter["ch1"] = time.Now()
	u.updateCounter["ch2"] = time.Now()
	u.updateCounterMutex.Unlock()

	u.repliedMu.Lock()
	u.repliedThreads["ch1"] = []string{"t1"}
	u.repliedThreads["ch2"] = []string{"t2"}
	u.repliedDirty = false
	u.repliedMu.Unlock()

	u.clearChannelState("ch1")

	u.msgLastMutex.RLock()
	_, hasCh1Last := u.msgLast["ch1"]
	ch2Last := u.msgLast["ch2"]
	u.msgLastMutex.RUnlock()

	if hasCh1Last {
		t.Fatal("expected ch1 msgLast to be cleared")
	}

	if ch2Last[0] != "post2" {
		t.Fatal("expected ch2 msgLast to be preserved")
	}

	u.repliedMu.Lock()
	_, hasCh1Replied := u.repliedThreads["ch1"]
	dirty := u.repliedDirty
	u.repliedMu.Unlock()

	if hasCh1Replied || !dirty {
		t.Fatalf("expected ch1 repliedThreads cleared and dirty=true, got has=%v dirty=%v", hasCh1Replied, dirty)
	}

	u.resetSessionState()

	u.msgLastMutex.RLock()
	_, hasCh2Last := u.msgLast["ch2"]
	u.msgLastMutex.RUnlock()

	if hasCh2Last {
		t.Fatal("expected ch2 msgLast to be cleared after resetSessionState")
	}

	msgID, threadID, targetID := u.getLastSent()
	if msgID != "" || threadID != "" || targetID != "" {
		t.Fatalf("expected lastSent cleared, got %q %q %q", msgID, threadID, targetID)
	}

	u.repliedMu.Lock()
	repliedLen := len(u.repliedThreads)
	u.repliedMu.Unlock()

	if repliedLen != 0 {
		t.Fatalf("expected repliedThreads empty after resetSessionState, got %d", repliedLen)
	}
}

func TestHandleChannelRemoveEventSelfCleansChannel(t *testing.T) {
	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{
			{ID: "ch1", Name: "general"},
		},
	}

	u, _ := newTestUserBridge(t, "", br)

	ch := u.Srv.ChannelWithName("ch1", "#general")

	err := ch.Join(u)
	if err != nil {
		t.Fatalf("Join user failed: %v", err)
	}

	ghost := u.CreateUserFromInfo(&bridge.UserInfo{
		Nick:  "bob",
		User:  "bob-id",
		Ghost: true,
	})

	err = ch.Join(ghost)
	if err != nil {
		t.Fatalf("Join ghost failed: %v", err)
	}

	u.setMsgLast("ch1", "post1", "")

	ok := u.handleChannelRemoveEvent(u.writeSessionGen.Load(), &bridge.ChannelRemoveEvent{
		ChannelID: "ch1",
		Removed:   []*bridge.UserInfo{{User: u.User, Nick: u.Nick, Me: true}},
	})
	if !ok {
		t.Fatal("expected handleChannelRemoveEvent to return true")
	}

	if ch.Len() != 0 {
		t.Fatalf("expected channel to be empty after self-remove, got %d", ch.Len())
	}

	if ghost.NumChannels() != 0 {
		t.Fatalf("expected ghost evicted after self-remove, still in %d channel(s)", ghost.NumChannels())
	}

	if _, exists := u.Srv.HasChannel("ch1"); exists {
		t.Fatal("expected channel to be unlinked after self-remove")
	}

	u.msgLastMutex.RLock()
	_, hasCh1 := u.msgLast["ch1"]
	u.msgLastMutex.RUnlock()

	if hasCh1 {
		t.Fatal("expected per-channel msgLast state cleared after self-remove")
	}
}

type scriptedDecodeConn struct {
	msgs []*irc.Message
	idx  int
}

func (c *scriptedDecodeConn) Close() error                     { return nil }
func (c *scriptedDecodeConn) Encode(*irc.Message) error        { return nil }
func (c *scriptedDecodeConn) ResolveHost() string              { return "localhost" }
func (c *scriptedDecodeConn) SetWriteDeadline(time.Time) error { return nil }
func (c *scriptedDecodeConn) Decode() (*irc.Message, error) {
	if c.idx >= len(c.msgs) {
		return nil, io.EOF
	}

	msg := c.msgs[c.idx]
	c.idx++

	return msg, nil
}

func TestDecodeExitsOnEOFWithoutDecodeChReader(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)
	u.Conn = &scriptedDecodeConn{
		msgs: []*irc.Message{
			{Command: irc.PRIVMSG, Params: []string{"#ch"}, Trailing: "hello"},
			{Command: irc.QUIT, Trailing: "bye"},
		},
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		u.Decode()
	}()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("Decode blocked on EOF with no DecodeCh reader")
	}
}

func TestDecodeBoundedDrainOnMultipleTargetsWithoutReader(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)
	u.Conn = &scriptedDecodeConn{
		msgs: []*irc.Message{
			{Command: irc.PRIVMSG, Params: []string{"#ch1"}, Trailing: "one"},
			{Command: irc.PRIVMSG, Params: []string{"#ch2"}, Trailing: "two"},
			{Command: irc.PRIVMSG, Params: []string{"#ch3"}, Trailing: "three"},
			{Command: irc.PRIVMSG, Params: []string{"#ch4"}, Trailing: "four"},
			{Command: irc.PRIVMSG, Params: []string{"#ch5"}, Trailing: "five"},
		},
	}

	start := time.Now()
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.Decode()
	}()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed >= 2500*time.Millisecond {
			t.Fatalf("Decode drain took %s, expected a single bounded ~1s deadline", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Decode did not bound total shutdown drain across multiple targets")
	}
}

type partLogoutBridge struct {
	*replayTestBridge

	onPart func()
}

func (b *partLogoutBridge) Part(_ context.Context, _ string) error {
	if b.onPart != nil {
		b.onPart()
	}

	return nil
}

func TestCmdPartConcurrentLogoutDoesNotPanic(t *testing.T) {
	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch1", Name: "general"}},
	}

	var (
		u          *User
		partCalled bool
	)

	br := &partLogoutBridge{
		replayTestBridge: base,
		onPart: func() {
			partCalled = true

			u.eventLoopMutex.Lock()
			u.br = nil
			u.eventLoopMutex.Unlock()
		},
	}

	u, _ = newTestUserBridge(t, "", base)

	u.eventLoopMutex.Lock()
	u.br = br
	u.eventLoopMutex.Unlock()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.Lock()
	srv.u = u
	srv.Unlock()

	ch := u.Srv.ChannelWithName("ch1", "#general")

	err := ch.Join(u)
	if err != nil {
		t.Fatalf("Join failed: %v", err)
	}

	u.setMsgLast("ch1", "post1", "")

	err = CmdPart(u.Srv, u, &irc.Message{Command: irc.PART, Params: []string{"#general"}})
	if err != nil {
		t.Fatalf("CmdPart returned unexpected error: %v", err)
	}

	if !partCalled {
		t.Fatal("expected bridge Part to be called")
	}

	if _, exists := u.Srv.HasChannel("ch1"); exists {
		t.Fatal("expected channel to be unlinked after real PART")
	}

	u.msgLastMutex.RLock()
	_, hasCh1 := u.msgLast["ch1"]
	u.msgLastMutex.RUnlock()

	if hasCh1 {
		t.Fatal("expected channel state to be cleared after real PART")
	}
}

func TestSyncHelpersSafeDuringConcurrentLogout(t *testing.T) {
	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch1", Name: "general"}},
	}

	u, _ := newTestUserBridge(t, "", br)
	chInfo := &bridge.ChannelInfo{ID: "ch1", Name: "general"}

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 50 {
			u.eventLoopMutex.Lock()
			u.br = nil
			u.eventLoopMutex.Unlock()

			u.eventLoopMutex.Lock()
			u.br = br
			u.eventLoopMutex.Unlock()
		}
	})

	for range 50 {
		_ = u.isAnyDMChannel(br, chInfo)
		_ = u.mayJoinFor(br, chInfo.ID)
		_, _, _ = u.getChannelSinceFor(context.Background(), br, chInfo, 0)
		_ = u.isReplayExcludedFor(br, chInfo, chInfo.Name)
		_ = u.hasSharedCfgFor(br)
		_ = u.sharedCfgFor(br)
		_ = u.hasSharedCfg()
		_ = u.sharedCfg()
		_ = u.syncChannelFor(context.Background(), br, chInfo.ID, "#general")
	}

	wg.Wait()
}

func TestUnlinkedChannelRejectsJoinAndCmdJoinUsesFreshChannel(t *testing.T) {
	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch1", Name: "general"}},
	}

	u, _ := newTestUserBridge(t, "", base)

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.Lock()
	srv.u = u
	srv.Unlock()

	oldCh := u.Srv.ChannelWithName("ch1", "#general")
	if !retireIfOnlyGhosts(oldCh) {
		t.Fatal("expected retireIfOnlyGhosts to succeed on empty channel")
	}

	err := oldCh.Join(u)
	if !errors.Is(err, errChannelUnlinked) {
		t.Fatalf("expected errChannelUnlinked from Join on retired channel, got %v", err)
	}

	if u.NumChannels() != 0 {
		t.Fatalf("expected unlinked channel not to be retained in u.channels, got %d", u.NumChannels())
	}

	err = oldCh.BatchJoin([]*User{u})
	if !errors.Is(err, errChannelUnlinked) {
		t.Fatalf("expected errChannelUnlinked from BatchJoin on retired channel, got %v", err)
	}

	joinActiveChannel(u.Srv, u, "ch1")

	liveCh, exists := u.Srv.HasChannel("ch1")
	if !exists || liveCh == oldCh {
		t.Fatal("expected joinActiveChannel to join a fresh live channel")
	}

	if !liveCh.HasUser(u) {
		t.Fatal("expected user to be in the fresh live channel")
	}
}

type blockingSyncBridge struct {
	*replayTestBridge

	started chan struct{}
	release chan struct{}
}

func (b *blockingSyncBridge) GetChannelUsers(ctx context.Context, _ string) ([]*bridge.UserInfo, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.release:
		return []*bridge.UserInfo{{User: "u2", Nick: "bob", Ghost: true}}, nil
	}
}

func (b *blockingSyncBridge) IsChannelMember(_ string) bool  { return true }
func (b *blockingSyncBridge) Logout(_ context.Context) error { return nil }

func TestLogoutCancelsAndWaitsForSyncWorkers(t *testing.T) {
	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch1", Name: "general"}},
	}

	br := &blockingSyncBridge{
		replayTestBridge: base,
		started:          make(chan struct{}),
		release:          make(chan struct{}),
	}

	u, _ := newTestUserBridge(t, "", base)

	u.eventLoopMutex.Lock()
	u.br = br
	u.beginBridgeSessionLocked()
	u.eventLoopMutex.Unlock()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.Lock()
	srv.u = u
	srv.Unlock()

	workerDone := make(chan error, 1)

	started := u.startSyncTask(br, func(ctx context.Context) {
		workerDone <- u.syncChannelFor(ctx, br, "ch1", "#general")
	})
	if !started {
		t.Fatal("expected startSyncTask to start worker")
	}

	<-br.started

	err := u.logoutFrom(serviceMattermost)
	if err != nil {
		t.Fatalf("logoutFrom failed: %v", err)
	}

	select {
	case syncErr := <-workerDone:
		if !errors.Is(syncErr, context.Canceled) {
			t.Fatalf("expected context.Canceled from syncChannelFor on logout, got %v", syncErr)
		}
	case <-time.After(time.Second):
		t.Fatal("sync worker did not finish before logoutFrom returned")
	}

	if u.NumChannels() != 0 {
		t.Fatalf("expected no channels after logout, got %d", u.NumChannels())
	}
}

func TestHandshakePostWelcomeLoopRespectsHandshakeTimeout(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "HandshakeTimeout=1\n", br)

	// Handshake runs before bridge login, so u.br is nil.
	u.eventLoopMutex.Lock()
	u.br = nil
	u.eventLoopMutex.Unlock()

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	clientConn, serverConn := net.Pipe()

	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	u.Conn = newConn(serverConn)

	stopClient := make(chan struct{})
	defer close(stopClient)

	go func() {
		// Drain server responses so welcome writes never block.
		buf := make([]byte, 4096)
		for {
			_, err := clientConn.Read(buf)
			if err != nil {
				return
			}
		}
	}()

	go func() {
		_, _ = clientConn.Write([]byte("NICK alice\r\nUSER alice 0 * :Alice\r\n"))

		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()

		for i := 0; ; i++ {
			select {
			case <-stopClient:
				return
			case <-ticker.C:
				_, err := fmt.Fprintf(clientConn, "JOIN #ch%d\r\n", i)
				if err != nil {
					return
				}
			}
		}
	}()

	start := time.Now()
	err := srv.handshake(u)

	_ = clientConn.Close()
	_ = serverConn.Close()

	// Drain DecodeCh until Decode closes it so no background goroutine outlives the test.
	for range u.DecodeCh {
	}

	if !errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("expected ErrHandshakeFailed when postWelcomeLoop exceeds HandshakeTimeout, got %v", err)
	}

	if elapsed := time.Since(start); elapsed > 2500*time.Millisecond {
		t.Fatalf("handshake took %s, expected ~1s bound", elapsed)
	}
}

func TestDecodeBoundedBurstBeyondBufferCapacityWithoutReader(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	msgs := make([]*irc.Message, 520)
	for i := range msgs {
		msgs[i] = &irc.Message{Command: irc.PART, Params: []string{fmt.Sprintf("#ch%d", i)}}
	}

	u.Conn = &scriptedDecodeConn{msgs: msgs}

	start := time.Now()
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.Decode()
	}()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed >= 2500*time.Millisecond {
			t.Fatalf("Decode took %s on 520-PART burst, expected ~1s bound", elapsed)
		}

		if u.ctx.Err() == nil {
			t.Fatal("expected u.ctx to be canceled after Decode aborted on full buffer")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Decode deadlocked on 520-PART burst with no DecodeCh reader")
	}
}

func TestChannelLookupSkipsMarkedUnlinkedBeforeRegistryRemoval(t *testing.T) {
	base := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch1", Name: "general"}},
	}

	u, _ := newTestUserBridge(t, "", base)

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.Lock()
	srv.u = u
	srv.Unlock()

	oldCh := u.Srv.ChannelWithName("ch1", "#general")

	// Mark unlinked without removing from srv.channels yet (simulating the sweep/retire window).
	if !evictAndMarkUnlinkedIfOnlyGhosts(oldCh) {
		t.Fatal("expected evictAndMarkUnlinkedIfOnlyGhosts to succeed")
	}

	if _, exists := u.Srv.HasChannel("ch1"); exists {
		t.Fatal("expected HasChannel to skip marked-unlinked channel before registry removal")
	}

	freshCh := u.Srv.Channel("ch1")
	if freshCh == oldCh {
		t.Fatal("expected Channel() to create a fresh channel instead of returning marked-unlinked channel")
	}
}

func TestConcurrentStopSyncWorkersBothWait(t *testing.T) {
	base := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", base)

	release := make(chan struct{})
	started := make(chan struct{})

	if !u.startSyncTask(base, func(_ context.Context) {
		close(started)
		<-release
	}) {
		t.Fatal("expected startSyncTask to succeed")
	}

	<-started

	done1 := make(chan struct{})
	done2 := make(chan struct{})

	go func() {
		u.stopSyncWorkers()
		close(done1)
	}()

	go func() {
		u.stopSyncWorkers()
		close(done2)
	}()

	select {
	case <-done1:
		t.Fatal("first stopSyncWorkers returned while worker was still running")
	case <-done2:
		t.Fatal("second stopSyncWorkers returned while worker was still running")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	for _, ch := range []chan struct{}{done1, done2} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("stopSyncWorkers did not unblock after worker finished")
		}
	}
}

func TestParseMessagePreservesIRCv3TagCase(t *testing.T) {
	msg := irc.ParseMessage("@+typing=active;+draft/thread=$AbCdEf123 TAGMSG #general")
	if msg == nil {
		t.Fatal("expected parsed message")
	}

	if got := parseThreadTag(msg.Command); got != "$AbCdEf123" {
		t.Fatalf("expected case-preserved thread tag %q, got %q", "$AbCdEf123", got)
	}

	hexMsg := irc.ParseMessage("@+typing=active;+draft/thread=abc TAGMSG #general")
	if hexMsg == nil {
		t.Fatal("expected parsed hex tag message")
	}

	if got := parseThreadTag(hexMsg.Command); got != "abc" {
		t.Fatalf("expected lowercase hex thread tag %q, got %q", "abc", got)
	}

	plain := irc.ParseMessage("privmsg #general :hello")
	if plain == nil || plain.Command != irc.PRIVMSG {
		t.Fatalf("expected regular command to remain uppercased, got %#v", plain)
	}

	if prefixOnly := irc.ParseMessage(":prefix "); prefixOnly != nil {
		t.Fatalf("expected prefix-only IRC line to return nil, got %#v", prefixOnly)
	}
}

func TestSanitizeNickAndEncodeTrailingCRLF(t *testing.T) {
	if got := sanitizeNick("ali\r\nce\x00\tbob", false); got != "ali--ce--bob" {
		t.Fatalf("expected control chars replaced in nick, got %q", got)
	}

	br := &replayTestBridge{protocol: serviceMattermost}
	u, rec := newRecordingTestUserBridge(t, "", br)

	err := u.Encode(&irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"#general"},
		Trailing: "\x01ACTION line1\r\nINJECTED\x00\x01",
	})
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	got := rec.take()
	want := "PRIVMSG #general :\x01ACTION line1  INJECTED \x01\r\n"

	if got != want {
		t.Fatalf("expected CRLF/NUL sanitized while preserving CTCP, got %q want %q", got, want)
	}
}

func TestNumericErrorRepliesIncludeClientTarget(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rec := newRecordingTestUserBridge(t, "", br)

	cmds := DefaultCommands()

	err := cmds.Run(u.Srv, u, &irc.Message{Command: irc.JOIN})
	if err != nil {
		t.Fatalf("Run JOIN without params failed: %v", err)
	}

	if got, want := rec.take(), ":matterircd 461 "+u.Nick+" JOIN :Not enough parameters\r\n"; got != want {
		t.Fatalf("ERR_NEEDMOREPARAMS mismatch: got %q want %q", got, want)
	}

	err = CmdPart(u.Srv, u, &irc.Message{Command: irc.PART, Params: []string{"#missing"}})
	if err != nil {
		t.Fatalf("CmdPart failed: %v", err)
	}

	if got, want := rec.take(), ":matterircd 403 "+u.Nick+" #missing :No such channel\r\n"; got != want {
		t.Fatalf("ERR_NOSUCHCHANNEL mismatch: got %q want %q", got, want)
	}

	err = CmdWhois(u.Srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"nobody"}})
	if err != nil {
		t.Fatalf("CmdWhois failed: %v", err)
	}

	if got, want := rec.take(), ":matterircd 401 "+u.Nick+" nobody :No such nick/channel\r\n"; got != want {
		t.Fatalf("ERR_NOSUCHNICK mismatch: got %q want %q", got, want)
	}
}

func TestModeUserAndMissingNamesWhoTerminators(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rec := newRecordingTestUserBridge(t, "", br)

	err := CmdMode(u.Srv, u, &irc.Message{Command: irc.MODE, Params: []string{u.Nick}})
	if err != nil {
		t.Fatalf("CmdMode user failed: %v", err)
	}

	if got, want := rec.take(), ":matterircd 221 "+u.Nick+" +\r\n"; got != want {
		t.Fatalf("RPL_UMODEIS mismatch: got %q want %q", got, want)
	}

	err = CmdNames(u.Srv, u, &irc.Message{Command: irc.NAMES, Params: []string{"#missing"}})
	if err != nil {
		t.Fatalf("CmdNames missing failed: %v", err)
	}

	if got, want := rec.take(), ":matterircd 366 "+u.Nick+" #missing :End of /NAMES list.\r\n"; got != want {
		t.Fatalf("RPL_ENDOFNAMES mismatch: got %q want %q", got, want)
	}

	err = CmdWho(u.Srv, u, &irc.Message{Command: irc.WHO, Params: []string{"#missing"}})
	if err != nil {
		t.Fatalf("CmdWho missing failed: %v", err)
	}

	if got, want := rec.take(), ":matterircd 315 "+u.Nick+" #missing :End of /WHO list.\r\n"; got != want {
		t.Fatalf("RPL_ENDOFWHO mismatch: got %q want %q", got, want)
	}
}

func TestCmdCapStructuredWireFormat(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rec := newRecordingTestUserBridge(t, "ServerTime = true\n", br)

	_ = CmdCap(u.Srv, u, &irc.Message{Command: irc.CAP, Params: []string{irc.CAP_LS}})

	if got, want := rec.take(), ":matterircd CAP * LS :message-tags server-time\r\n"; got != want {
		t.Fatalf("CAP LS mismatch: got %q want %q", got, want)
	}

	_ = CmdCap(u.Srv, u, &irc.Message{Command: irc.CAP, Params: []string{irc.CAP_LIST}})

	if got, want := rec.take(), ":matterircd CAP * LIST :\r\n"; got != want {
		t.Fatalf("CAP LIST empty mismatch: got %q want %q", got, want)
	}

	_ = CmdCap(u.Srv, u, &irc.Message{Command: irc.CAP, Params: []string{irc.CAP_REQ}, Trailing: "message-tags"})

	if got, want := rec.take(), ":matterircd CAP * ACK :message-tags\r\n"; got != want {
		t.Fatalf("CAP ACK mismatch: got %q want %q", got, want)
	}
}

func TestSendNamesResponseRespectsWireBudgetAndHasUserCaseInsensitive(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, rec := newRecordingTestUserBridge(t, "", br)

	srv, ok := u.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srv.Lock()
	srv.u = u
	srv.Unlock()

	longChanName := "#" + strings.Repeat("a", 200)
	ch := u.Srv.ChannelWithName("ch1", longChanName)

	users := make([]*User, 0, 20)

	for i := range 20 {
		g := u.CreateUserFromInfo(&bridge.UserInfo{
			Nick:  fmt.Sprintf("nick%02d_%s", i, strings.Repeat("x", 20)),
			User:  fmt.Sprintf("u%d", i),
			Ghost: true,
		})
		users = append(users, g)
	}

	err := ch.BatchJoin(users)
	if err != nil {
		t.Fatalf("BatchJoin failed: %v", err)
	}

	err = ch.SendNamesResponse(u)
	if err != nil {
		t.Fatalf("SendNamesResponse failed: %v", err)
	}

	raw := rec.take()
	for line := range strings.SplitSeq(strings.TrimSuffix(raw, "\r\n"), "\r\n") {
		if len(line)+2 > 512 {
			t.Fatalf("NAMES reply exceeded 512 bytes (%d): %q", len(line)+2, line)
		}
	}

	// Case-insensitive HasUser fallback
	alice := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "alice", User: "alice-id", Ghost: true})

	if got, found := u.Srv.HasUser("ALICE"); !found || got != alice {
		t.Fatalf("expected case-insensitive HasUser match for ALICE, got %v (found=%v)", got, found)
	}

	// Ambiguous folded match must be rejected while exact match still succeeds
	aliceUpper := u.CreateUserFromInfo(&bridge.UserInfo{Nick: "Alice", User: "alice-upper-id", Ghost: true})

	if _, found := u.Srv.HasUser("ALICE"); found {
		t.Fatal("expected ambiguous folded HasUser(\"ALICE\") to return false")
	}

	if got, found := u.Srv.HasUser("Alice"); !found || got != aliceUpper {
		t.Fatalf("expected exact HasUser(\"Alice\") to still match, got %v (found=%v)", got, found)
	}

	// MODE targeting another user must return 502 ERR_USERSDONTMATCH
	err = CmdMode(u.Srv, u, &irc.Message{Command: irc.MODE, Params: []string{"alice"}})
	if err != nil {
		t.Fatalf("CmdMode other user failed: %v", err)
	}

	if got, want := rec.take(), ":matterircd 502 "+u.Nick+" :Cannot change mode for other users\r\n"; got != want {
		t.Fatalf("ERR_USERSDONTMATCH mismatch: got %q want %q", got, want)
	}
}

func TestHasUserUnicodeSimpleFold(t *testing.T) {
	srv := NewServer("matterircd")

	// Greek final sigma ("ος") and uppercase ("ΟΣ") fold together under strings.EqualFold,
	// even though strings.ToLower("ΟΣ") == "οσ" != "ος".
	finalSigma := &User{
		UserInfo: &bridge.UserInfo{User: "uid-final-sigma", Nick: "ος", Ghost: true},
		channels: map[Channel]struct{}{},
	}
	srv.Add(finalSigma)

	if got, found := srv.HasUser("ΟΣ"); !found || got != finalSigma {
		t.Fatalf("expected HasUser(%q) to match %q, got %v (found=%v)", "ΟΣ", finalSigma.Nick, got, found)
	}

	// Registering medial sigma ("οσ") as well makes "ΟΣ" ambiguous, while exact matches still work.
	medialSigma := &User{
		UserInfo: &bridge.UserInfo{User: "uid-medial-sigma", Nick: "οσ", Ghost: true},
		channels: map[Channel]struct{}{},
	}
	srv.Add(medialSigma)

	if _, found := srv.HasUser("ΟΣ"); found {
		t.Fatal("expected ambiguous Unicode folded HasUser(\"ΟΣ\") to return false")
	}

	if got, found := srv.HasUser("ος"); !found || got != finalSigma {
		t.Fatalf("expected exact HasUser(%q) to match finalSigma, got %v (found=%v)", "ος", got, found)
	}

	if got, found := srv.HasUser("οσ"); !found || got != medialSigma {
		t.Fatalf("expected exact HasUser(%q) to match medialSigma, got %v (found=%v)", "οσ", got, found)
	}

	// Updating ghost nick re-indexes cleanly and resolves ambiguity.
	setGhostNick(srv, medialSigma, "other")

	if got, found := srv.HasUser("ΟΣ"); !found || got != finalSigma {
		t.Fatalf("expected HasUser(%q) to match finalSigma after rename, got %v (found=%v)", "ΟΣ", got, found)
	}

	if got, found := srv.HasUser("OTHER"); !found || got != medialSigma {
		t.Fatalf("expected HasUser(%q) to match renamed ghost, got %v (found=%v)", "OTHER", got, found)
	}

	// Cross-script ASCII/non-ASCII simple fold: Kelvin sign ('\u212A') folds with 'k'/'K'.
	kelvin := &User{
		UserInfo: &bridge.UserInfo{User: "uid-kelvin", Nick: "\u212Aelvin", Ghost: true},
		channels: map[Channel]struct{}{},
	}
	srv.Add(kelvin)

	if got, found := srv.HasUser("kelvin"); !found || got != kelvin {
		t.Fatalf("expected HasUser(\"kelvin\") to match Kelvin-sign nick, got %v (found=%v)", got, found)
	}

	// Updating a ghost that is no longer in s.users must not re-insert it into usersByNick.
	swept := &User{
		UserInfo: &bridge.UserInfo{User: "uid-swept", Nick: "sweptold", Ghost: true},
		channels: map[Channel]struct{}{},
	}
	setGhostNick(srv, swept, "sweptnew")

	if _, found := srv.HasUser("sweptnew"); found {
		t.Fatal("expected setGhostNick not to index a ghost absent from s.users")
	}
}

func TestReplayGateHeldDrainPreservesLiveCursorAndAutoView(t *testing.T) {
	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	const (
		chSkipped = "ch-held-skipped"
		chTrigger = "ch-held-trigger"
		chFailed  = "ch-held-failed"
		seededTS  = int64(500)
	)

	br := &replayTestBridge{protocol: serviceMattermost}
	u, db := newTestUserBridge(t, "", br)
	peer := &bridge.UserInfo{Nick: "peer", User: "u2"}

	// Case 1: Skipped channel (postDrain == nil) drains held events via drainReadyReplayQueues.
	u.saveLastViewedAt(chSkipped, seededTS)
	_ = u.Srv.Channel(chSkipped).Join(u)

	gen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chSkipped, Name: chSkipped}})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "held-1", ChannelID: chSkipped, MessageID: "p1", Event: testEventPosted, CreateAt: 2000, Sender: peer},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "held-2", ChannelID: chSkipped, MessageID: "p2", Event: testEventPosted, CreateAt: 3500, Sender: peer},
	})

	assert.False(t, u.finishPendingReplay(gen, chSkipped, false, 0, nil))
	u.drainReadyReplayQueues(context.Background())

	ts, ok := readSavedLastViewed(t, db, u, chSkipped)
	assert.True(t, ok)
	assert.Equal(t, int64(3500), ts)
	assert.Eventually(t, func() bool {
		return br.viewedCount(chSkipped) == 1
	}, 200*time.Millisecond, 5*time.Millisecond)

	// Case 2: Skipped channel drains held + triggering live event via handleLiveEvent.
	u.saveLastViewedAt(chTrigger, seededTS)
	_ = u.Srv.Channel(chTrigger).Join(u)

	gen = u.markPendingReplay([]*bridge.ChannelInfo{{ID: chTrigger, Name: chTrigger}})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "held-t1", ChannelID: chTrigger, MessageID: "pt1", Event: testEventPosted, CreateAt: 2100, Sender: peer},
	})
	assert.False(t, u.finishPendingReplay(gen, chTrigger, false, 0, nil))

	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "trigger-t2", ChannelID: chTrigger, MessageID: "pt2", Event: testEventPosted, CreateAt: 4200, Sender: peer},
	})

	ts, ok = readSavedLastViewed(t, db, u, chTrigger)
	assert.True(t, ok)
	assert.Equal(t, int64(4200), ts)
	assert.Eventually(t, func() bool {
		return br.viewedCount(chTrigger) == 1
	}, 200*time.Millisecond, 5*time.Millisecond)

	// Case 3: Failed replay keeps cursor protection and drops deferred live cursor/auto-view.
	u.saveLastViewedAt(chFailed, seededTS)
	_ = u.Srv.Channel(chFailed).Join(u)

	gen = u.markPendingReplay([]*bridge.ChannelInfo{{ID: chFailed, Name: chFailed}})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "held-f1", ChannelID: chFailed, MessageID: "pf1", Event: testEventPosted, CreateAt: 5000, Sender: peer},
	})
	assert.False(t, u.finishPendingReplay(gen, chFailed, true, 1000, nil))
	u.drainReadyReplayQueues(context.Background())

	ts, ok = readSavedLastViewed(t, db, u, chFailed)
	assert.True(t, ok)
	assert.Equal(t, seededTS, ts)
	assert.True(t, u.isReplayCursorProtected(chFailed))
	assert.Zero(t, br.viewedCount(chFailed))

	// Case 4: Held self-add followed by triggering self-remove must not auto-view the left room.
	const chLeft = "ch-held-add-then-remove"

	gen = u.markPendingReplay([]*bridge.ChannelInfo{{ID: chLeft, Name: chLeft}})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelAddEvent{
			ChannelID: chLeft,
			CreateAt:  6000,
			Added:     []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}},
		},
	})
	assert.False(t, u.finishPendingReplay(gen, chLeft, false, 0, nil))

	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelRemoveEvent{
			ChannelID: chLeft,
			CreateAt:  6100,
			Removed:   []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}},
		},
	})

	time.Sleep(15 * time.Millisecond)
	assert.Zero(t, br.viewedCount(chLeft))

	// Case 5: Held message routed to &messages (channel exists without u) preserves deferred auto-view.
	const chRouted = "ch-held-routed-messages"

	_ = u.Srv.Channel(chRouted) // exists in registry without u as a member
	gen = u.markPendingReplay([]*bridge.ChannelInfo{{ID: chRouted, Name: chRouted}})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "routed-held", ChannelID: chRouted, MessageID: "pr1", Event: testEventPosted, CreateAt: 7000, Sender: peer},
	})
	assert.False(t, u.finishPendingReplay(gen, chRouted, false, 0, nil))
	u.drainReadyReplayQueues(context.Background())

	assert.Eventually(t, func() bool {
		return br.viewedCount(chRouted) == 1
	}, 200*time.Millisecond, 5*time.Millisecond)

	// Case 6: Held self-remove followed by held self-add restores auto-view eligibility.
	const chRejoin = "ch-held-remove-then-add"

	_ = u.Srv.Channel(chRejoin).Join(u)
	gen = u.markPendingReplay([]*bridge.ChannelInfo{{ID: chRejoin, Name: chRejoin}})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelRemoveEvent{
			ChannelID: chRejoin,
			CreateAt:  7100,
			Removed:   []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}},
		},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelAddEvent{
			ChannelID: chRejoin,
			CreateAt:  7200,
			Added:     []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}},
		},
	})
	assert.False(t, u.finishPendingReplay(gen, chRejoin, false, 0, nil))
	u.drainReadyReplayQueues(context.Background())

	assert.Eventually(t, func() bool {
		return br.viewedCount(chRejoin) == 1
	}, 200*time.Millisecond, 5*time.Millisecond)
}

func TestHandleChannelAddEventReResolvesChannelAfterUnlinkedSync(t *testing.T) {
	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	const chID = "ch-unlinked-add"

	var (
		u            *User
		replayCalled bool
		retiredOnce  bool
	)

	br := &replayTestBridge{
		protocol: serviceMattermost,
		getChannelUsers: func(_ context.Context, id string) ([]*bridge.UserInfo, error) {
			if !retiredOnce {
				retiredOnce = true
				// Retire the stale channel captured before syncChannel so syncChannel joins a fresh instance.
				staleCh := u.Srv.Channel(id)
				retireChannel(staleCh, u, "")
			}

			return nil, nil
		},
		getReplayEvents: func(_ context.Context, id string, _ int64) []*bridge.Event {
			if id == chID {
				replayCalled = true
			}

			return []*bridge.Event{}
		},
	}

	u, _ = newTestUserBridge(t, "[mattermost]\nJoinReplayDuration = \"1h\"\n", br)

	// Pre-create the initial channel instance that will be retired during syncChannel.
	staleCh := u.Srv.Channel(chID)

	peer := &bridge.UserInfo{Nick: "otheruser", User: "u-other"}
	status, _ := u.handleChannelAddEvent(u.writeSessionGen.Load(), &bridge.ChannelAddEvent{
		ChannelID: chID,
		CreateAt:  3000,
		Added: []*bridge.UserInfo{
			{User: testBridgeUser, Nick: testBridgeUser, Me: true},
			peer,
		},
	})

	assert.Equal(t, dispatchOK, status)
	assert.True(t, replayCalled, "expected JoinReplayDuration replay to run after re-resolving live channel")

	liveCh, exists := u.Srv.HasChannel(chID)
	assert.True(t, exists)
	assert.NotSame(t, staleCh, liveCh)
	assert.True(t, liveCh.HasUser(u))

	peerGhost, peerExists := u.Srv.HasUser("otheruser")
	assert.True(t, peerExists)
	assert.True(t, liveCh.HasUser(peerGhost), "expected subsequent added user to join live channel")

	assert.Eventually(t, func() bool {
		return br.viewedCount(chID) == 1
	}, 200*time.Millisecond, 5*time.Millisecond)
}

func TestClearChannelStateClearsIdleReplayGate(t *testing.T) {
	const (
		chIdle    = "ch-gate-idle"
		chPending = "ch-gate-pending"
	)

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	// Idle failed gate is removed on channel teardown and cursor protection is cleared.
	gen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chIdle, Name: chIdle}})
	assert.False(t, u.finishPendingReplay(gen, chIdle, true, 1000, nil))
	assert.True(t, u.isReplayCursorProtected(chIdle))

	u.clearChannelState(chIdle)
	assert.False(t, u.isReplayCursorProtected(chIdle))

	u.pendingReplayMu.Lock()
	_, hasIdleGate := u.replayGates[chIdle]
	_, hasIdleReady := u.replayReady[chIdle]
	u.pendingReplayMu.Unlock()

	assert.False(t, hasIdleGate)
	assert.False(t, hasIdleReady)

	// Active pending replay retains its gate entry, failure protection, and dedup state.
	_ = u.markPendingReplay([]*bridge.ChannelInfo{{ID: chPending, Name: chPending}})
	u.pendingReplayMu.Lock()
	u.replayGates[chPending].replayFailed = true
	u.replayGates[chPending].failedSince = 1000
	u.replayGates[chPending].dedup = &replayDedupState{}
	u.replayGates[chPending].dedup.record("p-dedup", nil)
	u.pendingReplayMu.Unlock()

	u.clearChannelState(chPending)

	u.pendingReplayMu.Lock()
	pendingGate := u.replayGates[chPending]
	u.pendingReplayMu.Unlock()

	assert.NotNil(t, pendingGate)
	assert.True(t, pendingGate.replayFailed)
	assert.Equal(t, int64(1000), pendingGate.failedSince)
	assert.False(t, pendingGate.dedup.empty())

	// Self-remove on a channel with an idle failed replay gate clears the gate
	// without advancing the saved cursor to the removal timestamp.
	const (
		chFailedRemove = "ch-gate-failed-remove"
		seededTS       = int64(500)
	)

	uRemove, dbRemove := newTestUserBridge(t, "", br)
	uRemove.saveLastViewedAt(chFailedRemove, seededTS)
	_ = uRemove.Srv.Channel(chFailedRemove).Join(uRemove)

	genRemove := uRemove.markPendingReplay([]*bridge.ChannelInfo{{ID: chFailedRemove, Name: chFailedRemove}})
	assert.False(t, uRemove.finishPendingReplay(genRemove, chFailedRemove, true, 1000, nil))
	assert.True(t, uRemove.isReplayCursorProtected(chFailedRemove))

	ok := uRemove.handleChannelRemoveEvent(uRemove.writeSessionGen.Load(), &bridge.ChannelRemoveEvent{
		ChannelID: chFailedRemove,
		CreateAt:  9000,
		Removed:   []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}},
	})
	assert.True(t, ok)
	assert.False(t, uRemove.isReplayCursorProtected(chFailedRemove))

	ts, found := readSavedLastViewed(t, dbRemove, uRemove, chFailedRemove)
	assert.True(t, found)
	assert.Equal(t, seededTS, ts)
}

func TestReplayGateBlockedWriterHeldRemoveAndDeferredFailedGateDelete(t *testing.T) {
	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	const (
		chHeldRemove   = "ch-blocked-held-remove"
		chQueuedBefore = "ch-blocked-queued-before-remove"
		seededTS       = int64(500)
	)

	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)
	peer := &bridge.UserInfo{Nick: "peer", User: "u2"}

	// Case 1: Blocked writer with held message followed by held self-remove must not
	// re-arm deferredAutoView when the held message's flush callback runs after removal.
	_ = u.Srv.Channel(chHeldRemove).Join(u)

	bc1 := newBlockingWriteConn()
	u.Conn = bc1
	u.startWriteLoopWithSize(16)

	gen := u.markPendingReplay([]*bridge.ChannelInfo{{ID: chHeldRemove, Name: chHeldRemove}})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "before-remove", ChannelID: chHeldRemove, MessageID: "pm1", Event: testEventPosted, CreateAt: 2000, Sender: peer},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelRemoveEvent{
			ChannelID: chHeldRemove,
			CreateAt:  2100,
			Removed:   []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}},
		},
	})
	assert.False(t, u.finishPendingReplay(gen, chHeldRemove, false, 0, nil))

	drainDone := make(chan struct{})

	go func() {
		defer close(drainDone)

		u.drainReadyReplayQueues(context.Background())
	}()

	// Wait until the held self-remove has been dispatched while the writer is still blocked.
	assert.Eventually(t, func() bool {
		_, exists := u.Srv.HasChannel(chHeldRemove)
		return !exists
	}, 200*time.Millisecond, 2*time.Millisecond)
	close(bc1.block)
	<-drainDone

	time.Sleep(15 * time.Millisecond)
	assert.Zero(t, br.viewedCount(chHeldRemove))

	// Case 2: Blocked writer with an idle failed replay gate: a live message queued
	// before self-remove must remain cursor-protected until its callback runs, after
	// which the idle failed gate is deleted.
	u2, db2 := newTestUserBridge(t, "", br)
	u2.saveLastViewedAt(chQueuedBefore, seededTS)
	_ = u2.Srv.Channel(chQueuedBefore).Join(u2)

	bc2 := newBlockingWriteConn()
	u2.Conn = bc2
	u2.startWriteLoopWithSize(16)

	gen2 := u2.markPendingReplay([]*bridge.ChannelInfo{{ID: chQueuedBefore, Name: chQueuedBefore}})
	assert.False(t, u2.finishPendingReplay(gen2, chQueuedBefore, true, 1000, nil))
	assert.True(t, u2.isReplayCursorProtected(chQueuedBefore))

	u2.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "queued-before-remove", ChannelID: chQueuedBefore, MessageID: "pq1", Event: testEventPosted, CreateAt: 8000, Sender: peer},
	})

	u2.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelRemoveEvent{
			ChannelID: chQueuedBefore,
			CreateAt:  8100,
			Removed:   []*bridge.UserInfo{{User: testBridgeUser, Nick: testBridgeUser, Me: true}},
		},
	})

	// Gate must still protect the cursor while the earlier live-message callback is queued.
	assert.True(t, u2.isReplayCursorProtected(chQueuedBefore))

	close(bc2.block)

	err := u2.flushOutboundContext(context.Background())
	if err != nil {
		t.Fatalf("flushOutboundContext failed: %v", err)
	}

	assert.False(t, u2.isReplayCursorProtected(chQueuedBefore))

	ts, found := readSavedLastViewed(t, db2, u2, chQueuedBefore)
	assert.True(t, found)
	assert.Equal(t, seededTS, ts)
}

func TestFormatChannelDescAndWorkerDMLogging(t *testing.T) {
	const (
		dmConvID          = "0TestDMAAAAE"
		selfDMConvID      = "0SelfDMAAAAE"
		unknownDMID       = "0UnknownAAAE"
		emptyUserInfoDMID = "0EmptyInfoAE"
		emptyDMID         = "0EmptyDMAAAE"
		dmUserID          = "104123456789"
		unknownUserID     = "104999999999"
	)

	var dmUserCalls int

	br := &replayTestBridge{
		protocol: serviceGoogleChat,
		isDMChannelName: func(name string) bool {
			return name == dmConvID || name == selfDMConvID || name == unknownDMID || name == emptyUserInfoDMID || name == emptyDMID
		},
		getDMUser: func(_ context.Context, name string) *bridge.UserInfo {
			dmUserCalls++

			switch name {
			case dmConvID:
				return &bridge.UserInfo{Nick: "alice", User: dmUserID}
			case selfDMConvID:
				return &bridge.UserInfo{Nick: "other", User: testBridgeUser, Me: true}
			case emptyUserInfoDMID:
				return &bridge.UserInfo{}
			default:
				return nil
			}
		},
		getDMOtherUserID: func(name, _ string) (string, bool) {
			if name == unknownDMID || name == emptyUserInfoDMID {
				return unknownUserID, true
			}

			return "", false
		},
	}

	u, _ := newTestUserBridge(t, "", br)

	ctx := context.Background()

	assert.Equal(t, "DM with alice (104123456789)", u.formatChannelDesc(ctx, br, &bridge.ChannelInfo{ID: dmConvID, Name: dmConvID, DM: true}))
	assert.Equal(t, "DM with "+testBridgeUser+" ("+testBridgeUser+")", u.formatChannelDesc(ctx, br, &bridge.ChannelInfo{ID: selfDMConvID, Name: selfDMConvID, DM: true}))
	assert.Equal(t, "DM with UNKNOWN ("+unknownUserID+")", u.formatChannelDesc(ctx, br, &bridge.ChannelInfo{ID: unknownDMID, Name: unknownDMID, DM: true}))
	assert.Equal(t, "DM with UNKNOWN ("+unknownUserID+")", u.formatChannelDesc(ctx, br, &bridge.ChannelInfo{ID: emptyUserInfoDMID, Name: emptyUserInfoDMID, DM: true}))
	assert.Equal(t, "DM ("+emptyDMID+")", u.formatChannelDesc(ctx, br, &bridge.ChannelInfo{ID: emptyDMID, Name: emptyDMID, DM: true}))
	assert.Equal(t, "GM with alice, bob (gm-hash)", u.formatChannelDesc(ctx, br, &bridge.ChannelInfo{ID: "gm-id", Name: "gm-hash", DisplayName: "alice, bob", DM: true}))
	assert.Equal(t, "haw-test", u.formatChannelDesc(ctx, br, &bridge.ChannelInfo{ID: "space-id", Name: "haw-test", DisplayName: "Haw Test", TeamID: testBridgeTeam}))

	// Verify addUserToChannelWorker logs the resolved DM description at Debug level.
	var buf bytes.Buffer

	debugLog := logrus.New()
	debugLog.SetLevel(logrus.DebugLevel)
	debugLog.SetOutput(&buf)

	chQueue := make(chan *bridge.ChannelInfo, 1)
	chQueue <- &bridge.ChannelInfo{ID: dmConvID, Name: dmConvID, DM: true}

	close(chQueue)

	throttle := time.NewTicker(time.Millisecond)
	defer throttle.Stop()

	u.addUserToChannelWorker(chQueue, throttle, logrus.NewEntry(debugLog))

	assert.Contains(t, buf.String(), "addUserToChannelWorker DM with alice (104123456789)")
	assert.NotContains(t, buf.String(), "addUserToChannelWorker "+dmConvID)

	// Verify GetDMUser is not called by the debug log statement when Debug level is disabled.
	dmUserCalls = 0

	infoLog := logrus.New()
	infoLog.SetLevel(logrus.InfoLevel)
	infoLog.SetOutput(io.Discard)

	chQueue2 := make(chan *bridge.ChannelInfo, 1)
	chQueue2 <- &bridge.ChannelInfo{ID: dmConvID, Name: dmConvID, DM: true}

	close(chQueue2)

	u.addUserToChannelWorker(chQueue2, throttle, logrus.NewEntry(infoLog))
	assert.Zero(t, dmUserCalls)
}

func TestLogoutAndFailedBridgeSwitchResetLastSyncAndRestoreServices(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)

	u.eventLoopMutex.Lock()
	u.lastSync = time.Now()
	u.eventLoopMutex.Unlock()

	err := u.logoutFrom(serviceMattermost)
	if err != nil {
		t.Fatalf("logoutFrom failed: %v", err)
	}

	u.eventLoopMutex.Lock()
	clearedAfterLogout := u.lastSync.IsZero()
	u.eventLoopMutex.Unlock()
	assert.True(t, clearedAfterLogout)

	// Simulate an active Mattermost session whose inactive login services were pruned,
	// then a failed bridge switch in loginTo.
	u.eventLoopMutex.Lock()
	u.br = br
	u.lastSync = time.Now()
	u.eventLoopMutex.Unlock()
	u.pruneInactiveServices(serviceMattermost)

	_, hasMatrixBefore := u.Srv.HasUser(serviceMatrix)
	assert.False(t, hasMatrixBefore)

	err = u.loginTo("unknown-protocol")
	if err == nil {
		t.Fatal("expected loginTo with unknown protocol to fail")
	}

	assert.Nil(t, u.currentBridge())

	u.eventLoopMutex.Lock()
	clearedAfterSwitch := u.lastSync.IsZero()
	u.eventLoopMutex.Unlock()
	assert.True(t, clearedAfterSwitch)

	_, hasMatrixAfter := u.Srv.HasUser(serviceMatrix)
	assert.True(t, hasMatrixAfter)
}

func TestCurrentLastViewedTargetRequiresActiveBridge(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMatrix}
	u, defaultDB := newTestUserBridge(t, "", br)

	matrixDBPath := filepath.Join(t.TempDir(), "matrix.db")
	matrixDB := openTestBoltDB(t, matrixDBPath)

	u.lastViewedDBs = map[string]*bolt.DB{
		"default":     defaultDB,
		serviceMatrix: matrixDB,
	}

	target, ok := u.currentLastViewedTarget()
	assert.True(t, ok)
	assert.Equal(t, matrixDB, target.db)
	assert.Equal(t, serviceMatrix+":"+u.User, target.bucket)

	// When u.br is nil (e.g. after logout), currentLastViewedTarget must refuse
	// rather than falling back to the default Mattermost DB and legacy bucket.
	u.eventLoopMutex.Lock()
	u.br = nil
	u.eventLoopMutex.Unlock()

	_, ok = u.currentLastViewedTarget()
	assert.False(t, ok)

	u.saveLastViewedAt("room1", 12345)
	u.flushLastViewedAt()

	_, foundInDefault := readSavedLastViewedRaw(t, defaultDB, u, "room1")
	assert.False(t, foundInDefault)
}

func TestReplayHeaderDMAndChannel(t *testing.T) {
	const (
		dmConvID      = "dm-peer-1"
		selfDMConvID  = "0SelfDMAAAAE"
		noUserDMID    = "0NoUserAAAAE"
		chanID        = "ch-general"
		peerID        = "100000000000000000099"
		peerNick      = "peer"
		eventCreateAt = int64(1797881819061)
	)

	dateStr := time.UnixMilli(eventCreateAt).Format("2006-01-02 15:04:05")
	expectedHdr := "\x1d\x02Replaying msgs since " + dateStr + "\x02 (stored)\x1d"
	me := &bridge.UserInfo{User: testBridgeUser, Nick: testBridgeUser, Me: true}
	peer := &bridge.UserInfo{User: peerID, Nick: peerNick, Host: "localhost"}

	var replayEvents []*bridge.Event

	br := &replayTestBridge{
		protocol: serviceGoogleChat,
		isDMChannelName: func(name string) bool {
			return name == dmConvID || name == selfDMConvID || name == noUserDMID
		},
		getDMUser: func(_ context.Context, name string) *bridge.UserInfo {
			switch name {
			case dmConvID:
				return peer
			case selfDMConvID:
				return me
			default:
				return nil
			}
		},
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return replayEvents
		},
	}

	u, rc := newRecordingTestUserBridge(t, "", br)
	ctx := context.Background()

	u.createUserFromInfo(peer)
	rc.take()

	// Self-first DM: header NOTICE must come from the DM peer to us.
	replayEvents = []*bridge.Event{{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{ChannelID: dmConvID, Sender: me, Receiver: peer, CreateAt: eventCreateAt, Text: "here"},
	}}
	_, ok := u.replayHistoryEvents(ctx, br, &bridge.ChannelInfo{ID: dmConvID, Name: dmConvID, DM: true}, 1, "stored", false, false, 0)
	assert.True(t, ok)

	got := rc.take()
	assert.Contains(t, got, ":"+peerNick+"!"+peerID+"@localhost NOTICE "+testBridgeUser+" :"+expectedHdr)
	assert.Contains(t, got, "PRIVMSG "+peerNick+" :")

	// Peer-first DM.
	replayEvents = []*bridge.Event{{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{ChannelID: dmConvID, Sender: peer, Receiver: me, CreateAt: eventCreateAt, Text: "hello"},
	}}
	_, ok = u.replayHistoryEvents(ctx, br, &bridge.ChannelInfo{ID: dmConvID, Name: dmConvID, DM: true}, 1, "stored", false, false, 0)
	assert.True(t, ok)
	assert.Contains(t, rc.take(), ":"+peerNick+"!"+peerID+"@localhost NOTICE "+testBridgeUser+" :"+expectedHdr)

	// Self-DM (Note to Self).
	replayEvents = []*bridge.Event{{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{ChannelID: selfDMConvID, Sender: me, Receiver: me, CreateAt: eventCreateAt, Text: "note"},
	}}
	_, ok = u.replayHistoryEvents(ctx, br, &bridge.ChannelInfo{ID: selfDMConvID, Name: selfDMConvID, DM: true}, 1, "stored", false, false, 0)
	assert.True(t, ok)
	assert.Contains(t, rc.take(), ":"+u.Prefix().String()+" NOTICE "+testBridgeUser+" :"+expectedHdr)

	// DM when GetDMUser returns nil falls back to the first event's sender nick.
	replayEvents = []*bridge.Event{{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{ChannelID: noUserDMID, Sender: peer, Receiver: me, CreateAt: eventCreateAt, Text: "inbound"},
	}}
	_, ok = u.replayHistoryEvents(ctx, br, &bridge.ChannelInfo{ID: noUserDMID, Name: noUserDMID, DM: true}, 1, "stored", false, false, 0)
	assert.True(t, ok)
	assert.Contains(t, rc.take(), ":"+peerNick+"!"+peerID+"@localhost NOTICE "+testBridgeUser+" :"+expectedHdr)

	// Regular channel replay header remains unchanged.
	ch := u.Srv.Channel(chanID)
	ch.Join(u) //nolint:errcheck
	rc.take()

	replayEvents = []*bridge.Event{{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{ChannelID: chanID, Sender: peer, CreateAt: eventCreateAt, Text: "channel msg"},
	}}
	_, ok = u.replayHistoryEvents(ctx, br, &bridge.ChannelInfo{ID: chanID, Name: "general"}, 1, "stored", false, false, 0)
	assert.True(t, ok)
	assert.Contains(t, rc.take(), ":matterircd!matterircd@service NOTICE "+ch.String()+" :"+expectedHdr)
}

func TestReplayGateSerializesConcurrentChannelWorkers(t *testing.T) {
	prevDelay := lastViewedMaxDelay
	lastViewedMaxDelay = time.Millisecond

	t.Cleanup(func() {
		lastViewedMaxDelay = prevDelay
	})

	const chID = "ch-serialize-workers"

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		calls       atomic.Int32
	)

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})

	br := &replayTestBridge{
		protocol: serviceMattermost,
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)

			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}

			if calls.Add(1) == 1 {
				close(firstEntered)
				<-releaseFirst
			}

			return []*bridge.Event{}
		},
	}

	u, _ := newTestUserBridge(t, "", br)
	u.saveLastViewedAt(chID, 1000)

	chInfo := &bridge.ChannelInfo{ID: chID, Name: chID}
	gen1 := u.markPendingReplay([]*bridge.ChannelInfo{chInfo})
	gen2 := u.markPendingReplay([]*bridge.ChannelInfo{chInfo})

	ch1 := make(chan *bridge.ChannelInfo, 1)
	ch1 <- chInfo

	close(ch1)

	ch2 := make(chan *bridge.ChannelInfo, 1)
	ch2 <- chInfo

	close(ch2)

	throttle1 := time.NewTicker(time.Millisecond)
	defer throttle1.Stop()

	throttle2 := time.NewTicker(time.Millisecond)
	defer throttle2.Stop()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()

		u.addUserToChannelWorkerWithMode(u.sessionContext(), br, ch1, throttle1, logrus.NewEntry(logrus.New()), false, nil, gen1)
	}()

	<-firstEntered

	go func() {
		defer wg.Done()

		u.addUserToChannelWorkerWithMode(u.sessionContext(), br, ch2, throttle2, logrus.NewEntry(logrus.New()), true, nil, gen2)
	}()

	// Wait until worker 2 has registered its replayDone waiter on the active gate.
	assert.Eventually(t, func() bool {
		u.pendingReplayMu.Lock()
		defer u.pendingReplayMu.Unlock()

		gate := u.replayGates[chID]

		return gate != nil && gate.replaying && gate.replayDone != nil
	}, 200*time.Millisecond, 2*time.Millisecond)

	// Pruning and channel teardown must not remove the gate while replaying is active.
	u.pruneExpiredReplayDedup()
	u.clearChannelReplayGate(chID)

	u.pendingReplayMu.Lock()
	activeGate := u.replayGates[chID]
	u.pendingReplayMu.Unlock()

	assert.NotNil(t, activeGate)
	assert.Equal(t, int32(1), calls.Load())

	close(releaseFirst)
	wg.Wait()

	assert.Equal(t, int32(2), calls.Load())
	assert.Equal(t, int32(1), maxInFlight.Load())
	assert.False(t, u.isReplayCursorProtected(chID))

	u.pendingReplayMu.Lock()
	_, stillPresent := u.replayGates[chID]
	u.pendingReplayMu.Unlock()

	assert.False(t, stillPresent)

	// beginChannelReplay unblocks on context cancellation.
	const chCancel = "ch-serialize-cancel"

	cancelGen := u.currentReplayGen()
	_, ok := u.beginChannelReplay(context.Background(), cancelGen, chCancel)
	assert.True(t, ok)

	ctxCancel, cancel := context.WithCancel(context.Background())
	waitDone := make(chan bool, 1)

	go func() {
		_, acquired := u.beginChannelReplay(ctxCancel, cancelGen, chCancel)
		waitDone <- acquired
	}()

	assert.Eventually(t, func() bool {
		u.pendingReplayMu.Lock()
		defer u.pendingReplayMu.Unlock()

		gate := u.replayGates[chCancel]

		return gate != nil && gate.replayDone != nil
	}, 200*time.Millisecond, 2*time.Millisecond)

	cancel()
	assert.False(t, <-waitDone)
	u.endChannelReplay(cancelGen, chCancel)

	// resetReplayState unblocks waiting workers immediately on logout/relogin.
	const chReset = "ch-serialize-reset"

	resetGen := u.currentReplayGen()
	_, ok = u.beginChannelReplay(context.Background(), resetGen, chReset)
	assert.True(t, ok)

	resetWaitDone := make(chan bool, 1)

	go func() {
		_, acquired := u.beginChannelReplay(context.Background(), resetGen, chReset)
		resetWaitDone <- acquired
	}()

	assert.Eventually(t, func() bool {
		u.pendingReplayMu.Lock()
		defer u.pendingReplayMu.Unlock()

		gate := u.replayGates[chReset]

		return gate != nil && gate.replayDone != nil
	}, 200*time.Millisecond, 2*time.Millisecond)

	u.resetReplayState()
	assert.False(t, <-resetWaitDone)
}

func TestReplayGateTrimsStaleHeldOnSupersedingReplay(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	u, _ := newTestUserBridge(t, "", br)
	peer := &bridge.UserInfo{Nick: "peer", User: "u2"}

	// Case 1: Undrained held events from Sync 1 are trimmed when Sync 2 succeeds
	// with no new held events, falling through to saveNow without wedging drainingHeld.
	const chTrimAll = "ch-stale-trim-all"

	chAllInfo := &bridge.ChannelInfo{ID: chTrimAll, Name: chTrimAll}
	gen := u.markPendingReplay([]*bridge.ChannelInfo{chAllInfo})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "stale-edit", ChannelID: chTrimAll, MessageID: "p1", Event: "post_edited", CreateAt: 1000, Sender: peer},
	})
	assert.False(t, u.finishPendingReplay(gen, chTrimAll, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 900, trimStaleHeld: true}))

	// Sync 2 starts before handleEventChan drains Sync 1's held batch.
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chAllInfo})
	epoch, ok := u.beginChannelReplay(context.Background(), gen, chTrimAll)
	assert.True(t, ok)

	saveNow := u.finishPendingReplay(gen, chTrimAll, false, 0, &replayPostDrain{
		saveLastViewed: true,
		recoverySince:  900,
		trimStaleHeld:  true,
		staleEpoch:     epoch,
	})
	u.endChannelReplay(gen, chTrimAll)

	assert.True(t, saveNow)
	assert.False(t, u.isReplayCursorProtected(chTrimAll))

	_, hasReady := u.popReadyReplayQueue()
	assert.False(t, hasReady)

	// Case 2: Partial trim drops only the pre-Sync-2 prefix and delivers fresh events.
	const chPartial = "ch-stale-trim-partial"

	capture := &syncLineCaptureConn{}
	u.Conn = capture
	_ = u.Srv.Channel(chPartial).Join(u)

	chPartialInfo := &bridge.ChannelInfo{ID: chPartial, Name: chPartial}
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chPartialInfo})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "stale-pre-sync2", ChannelID: chPartial, MessageID: "ps1", Event: "post_edited", CreateAt: 1000, Sender: peer},
	})
	assert.False(t, u.finishPendingReplay(gen, chPartial, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 900, trimStaleHeld: true}))

	gen = u.markPendingReplay([]*bridge.ChannelInfo{chPartialInfo})
	epoch, ok = u.beginChannelReplay(context.Background(), gen, chPartial)
	assert.True(t, ok)

	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "fresh-during-sync2", ChannelID: chPartial, MessageID: "pf1", Event: testEventPosted, CreateAt: 2000, Sender: peer},
	})

	saveNow = u.finishPendingReplay(gen, chPartial, false, 0, &replayPostDrain{
		saveLastViewed: true,
		recoverySince:  900,
		trimStaleHeld:  true,
		staleEpoch:     epoch,
	})
	u.endChannelReplay(gen, chPartial)

	assert.False(t, saveNow)
	u.drainReadyReplayQueues(context.Background())
	assert.Equal(t, []string{"fresh-during-sync2"}, capture.snapshot())

	// Case 3: Skipped / non-replaying Sync 2 (trimStaleHeld == false) keeps held events.
	const chNoTrim = "ch-stale-no-trim"

	captureNoTrim := &syncLineCaptureConn{}
	u.Conn = captureNoTrim
	_ = u.Srv.Channel(chNoTrim).Join(u)

	chNoTrimInfo := &bridge.ChannelInfo{ID: chNoTrim, Name: chNoTrim}
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chNoTrimInfo})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "kept-on-skip", ChannelID: chNoTrim, MessageID: "pk1", Event: testEventPosted, CreateAt: 3000, Sender: peer},
	})
	assert.False(t, u.finishPendingReplay(gen, chNoTrim, false, 0, nil))

	gen = u.markPendingReplay([]*bridge.ChannelInfo{chNoTrimInfo})
	epoch, ok = u.beginChannelReplay(context.Background(), gen, chNoTrim)
	assert.True(t, ok)

	assert.False(t, u.finishPendingReplay(gen, chNoTrim, false, 0, &replayPostDrain{
		saveLastViewed: true,
		trimStaleHeld:  false,
		staleEpoch:     epoch,
	}))
	u.endChannelReplay(gen, chNoTrim)

	u.drainReadyReplayQueues(context.Background())
	assert.Equal(t, []string{"kept-on-skip"}, captureNoTrim.snapshot())

	// Case 4: Stale epoch mismatch (Sync 2 overlaps Sync 1 and then skips) does not
	// let Sync 1 trim events that arrived during Sync 1.
	const chEpoch = "ch-stale-epoch-mismatch"

	captureEpoch := &syncLineCaptureConn{}
	u.Conn = captureEpoch
	_ = u.Srv.Channel(chEpoch).Join(u)

	chEpochInfo := &bridge.ChannelInfo{ID: chEpoch, Name: chEpoch}
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chEpochInfo})
	sync1Epoch, ok := u.beginChannelReplay(context.Background(), gen, chEpoch)
	assert.True(t, ok)

	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "arrived-during-sync1", ChannelID: chEpoch, MessageID: "pe1", Event: testEventPosted, CreateAt: 4000, Sender: peer},
	})

	// Sync 2 overlaps (bumping staleEpoch) and then skips without replaying.
	gen2 := u.markPendingReplay([]*bridge.ChannelInfo{chEpochInfo})
	assert.False(t, u.finishPendingReplay(gen2, chEpoch, false, 0, nil))

	// Sync 1 completes with its older sync1Epoch; held event must NOT be trimmed.
	assert.False(t, u.finishPendingReplay(gen, chEpoch, false, 0, &replayPostDrain{
		saveLastViewed: true,
		recoverySince:  900,
		trimStaleHeld:  true,
		staleEpoch:     sync1Epoch,
	}))
	u.endChannelReplay(gen, chEpoch)

	u.drainReadyReplayQueues(context.Background())
	assert.Equal(t, []string{"arrived-during-sync1"}, captureEpoch.snapshot())

	// Case 5: Non-replayable channel lifecycle events (rename, topic, self-remove)
	// are preserved across stale trim while stale messages and non-self removals are dropped.
	const chLifecycle = "ch-stale-lifecycle"

	chLifeInfo := &bridge.ChannelInfo{ID: chLifecycle, Name: chLifecycle}
	gen = u.markPendingReplay([]*bridge.ChannelInfo{chLifeInfo})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "stale-msg", ChannelID: chLifecycle, MessageID: "lm1", Event: "post_edited", CreateAt: 1000, Sender: peer},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Type: "channel_update",
		Data: &bridge.ChannelUpdateEvent{ChannelID: chLifecycle, Name: "renamed-ops", DisplayName: "Renamed Ops"},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Type: "channel_remove",
		Data: &bridge.ChannelRemoveEvent{ChannelID: chLifecycle, Removed: []*bridge.UserInfo{peer}},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Type: "channel_topic",
		Data: &bridge.ChannelTopicEvent{ChannelID: chLifecycle, Text: "new topic"},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Type: "channel_create",
		Data: &bridge.ChannelCreateEvent{ChannelID: chLifecycle, Name: "#renamed-ops"},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Type: "channel_invite",
		Data: &bridge.ChannelInviteEvent{ChannelID: chLifecycle, Inviter: peer},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Type: "channel_delete",
		Data: &bridge.ChannelDeleteEvent{ChannelID: chLifecycle},
	})
	u.handleLiveEvent(context.Background(), &bridge.Event{
		Type: "channel_remove",
		Data: &bridge.ChannelRemoveEvent{ChannelID: chLifecycle, Removed: []*bridge.UserInfo{{Nick: "me", User: "u1", Me: true}}},
	})
	assert.False(t, u.finishPendingReplay(gen, chLifecycle, false, 0, &replayPostDrain{saveLastViewed: true, recoverySince: 900, trimStaleHeld: true}))

	gen = u.markPendingReplay([]*bridge.ChannelInfo{chLifeInfo})
	epoch, ok = u.beginChannelReplay(context.Background(), gen, chLifecycle)
	assert.True(t, ok)

	u.handleLiveEvent(context.Background(), &bridge.Event{
		Data: &bridge.ChannelMessageEvent{Text: "fresh-msg", ChannelID: chLifecycle, MessageID: "lm2", Event: testEventPosted, CreateAt: 2000, Sender: peer},
	})

	saveNow = u.finishPendingReplay(gen, chLifecycle, false, 0, &replayPostDrain{
		saveLastViewed: true,
		recoverySince:  900,
		trimStaleHeld:  true,
		staleEpoch:     epoch,
	})
	u.endChannelReplay(gen, chLifecycle)
	assert.False(t, saveNow)

	ready, hasReady := u.popReadyReplayQueue()
	assert.True(t, hasReady)
	assert.Len(t, ready.held, 7)
	assert.IsType(t, &bridge.ChannelUpdateEvent{}, ready.held[0].Data)
	assert.IsType(t, &bridge.ChannelTopicEvent{}, ready.held[1].Data)
	assert.IsType(t, &bridge.ChannelCreateEvent{}, ready.held[2].Data)
	assert.IsType(t, &bridge.ChannelInviteEvent{}, ready.held[3].Data)
	assert.IsType(t, &bridge.ChannelDeleteEvent{}, ready.held[4].Data)
	assert.IsType(t, &bridge.ChannelRemoveEvent{}, ready.held[5].Data)
	assert.IsType(t, &bridge.ChannelMessageEvent{}, ready.held[6].Data)
	assert.False(t, isPreservedChannelLifecycleEvent(nil))
}

func TestLastViewedSaveFileReloadSendsServerNotice(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "lastsaved-matrix.db")
	db := openTestBoltDB(t, dbPath)

	cfgPath := filepath.Join(dir, "matterircd.toml")
	initialTOML := fmt.Sprintf("[bridge]\nLastViewedSaveFile = %q\n", filepath.Join(dir, "lastsaved-{protocol}.db"))

	err := os.WriteFile(cfgPath, []byte(initialTOML), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	reload := func(content string) {
		t.Helper()

		if content != "" {
			writeErr := os.WriteFile(cfgPath, []byte(content), 0o600)
			if writeErr != nil {
				t.Fatal(writeErr)
			}
		}

		reloadErr := testCfg.Reload()
		if reloadErr != nil {
			t.Fatal(reloadErr)
		}
	}

	rc := &recordNetConn{}
	u := NewUserBridge(rc, ServerConfig{Name: "matterircd"}.Server(), testCfg, map[string]*bolt.DB{serviceMatrix: db})
	br := &replayTestBridge{protocol: serviceMatrix}

	ctx, cancel := context.WithCancel(context.Background())
	evCh := make(chan *bridge.Event)
	done := make(chan struct{})

	go func() {
		defer close(done)

		u.handleEventChanFor(ctx, br, evCh)
	}()

	// Wait until handleEventChanFor has registered its reload hook by triggering a
	// changed reload and asserting delivery via the session goroutine.
	assert.Eventually(t, func() bool {
		reload("[bridge]\nLastViewedSaveFile = \"/tmp/new-{protocol}.db\"\n")

		return strings.Contains(rc.take(), fmt.Sprintf("NOTICE * :*** matrix.LastViewedSaveFile changed from %q to \"/tmp/new-matrix.db\", a matterircd restart is required for it to take effect", dbPath))
	}, 2*time.Second, 10*time.Millisecond)

	// Reverting back to the open DB path emits no spurious restart notice.
	reload(initialTOML)
	time.Sleep(30 * time.Millisecond)
	assert.Empty(t, rc.take())

	// Stopping handleEventChanFor unregisters the hook so later reloads emit nothing.
	cancel()
	<-done

	reload("[matrix]\nLastViewedSaveFile = \"/tmp/after-exit.db\"\n")
	assert.Empty(t, rc.take())

	// Back-to-back change then revert before consumption drains the pending notice.
	reload(initialTOML)

	noticeCh, unregister := u.registerLastViewedReloadNotice(br)
	defer unregister()

	reload("[bridge]\nLastViewedSaveFile = \"/tmp/transient-{protocol}.db\"\n")
	reload(initialTOML)

	select {
	case msg := <-noticeCh:
		t.Fatalf("expected reverted notice to be drained, got %q", msg)
	default:
	}

	// Explicit nil entry for a protocol enabled after startup does not fall back
	// to "default" or "mattermost" and emits an immediate restart notice.
	uNil := NewUserBridge(&recordNetConn{}, ServerConfig{Name: "matterircd"}.Server(), testCfg, map[string]*bolt.DB{
		serviceMattermost: db,
		serviceMsTeams:    nil,
		"default":         db,
	})
	assert.Nil(t, uNil.getDB(serviceMsTeams))
	assert.Equal(t, db, uNil.getDB(serviceMattermost))
	assert.Equal(t, db, uNil.getDB(serviceMastodon))

	teamsNoticeCh, teamsUnreg := uNil.registerLastViewedReloadNotice(&replayTestBridge{protocol: serviceMsTeams})
	defer teamsUnreg()

	select {
	case msg := <-teamsNoticeCh:
		assert.Contains(t, msg, "msteams was enabled after startup with LastViewedSaveFile")
	default:
		t.Fatal("expected immediate restart notice for unopened protocol DB")
	}
}

func TestHandleBridgeAuthExpiredEmitsNoticeAndServicePM(t *testing.T) {
	t.Run("active bridge", func(t *testing.T) {
		br := &replayTestBridge{protocol: serviceGoogleChat}
		u, rc := newRecordingTestUserBridge(t, "", br)

		svc := &User{UserInfo: &bridge.UserInfo{Nick: serviceGoogleChat, User: serviceGoogleChat, Host: serviceName}}
		u.Srv.Add(svc)
		rc.take()

		u.handleBridgeWsError(bridge.WrapAuthExpired(errors.New("cookies expired")))

		out := rc.take()
		assert.Contains(t, out, ":GoogleChat NOTICE * :*** \x02\x0304SESSION EXPIRED\x03\x02: Disconnected from GoogleChat (cookies expired) — please re-authenticate")
		assert.Contains(t, out, ":googlechat!googlechat@service PRIVMSG "+testBridgeUser+" :\x02\x0304Session expired\x03\x02: disconnected from GoogleChat (cookies expired) — please re-authenticate (/msg googlechat login).")
		assert.Equal(t, connStateAuthExpired, u.connState.Load())

		// Repeated auth-expired callbacks must be suppressed.
		u.handleBridgeWsError(bridge.WrapAuthExpired(errors.New("cookies expired again")))
		assert.Empty(t, rc.take())
	})

	t.Run("before bridge is published in loginTo", func(t *testing.T) {
		u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{protocol: serviceWhatsApp})
		u.br = nil

		svc := &User{UserInfo: &bridge.UserInfo{Nick: serviceWhatsApp, User: serviceWhatsApp, Host: serviceName}}
		u.Srv.Add(svc)
		rc.take()

		u.handleBridgeWsErrorFor(serviceWhatsApp, bridge.WrapAuthExpired(errors.New("logged out")))

		out := rc.take()
		assert.Contains(t, out, ":WhatsApp NOTICE * :*** \x02\x0304SESSION EXPIRED\x03\x02: Disconnected from WhatsApp (logged out) — please re-authenticate")
		assert.Contains(t, out, ":whatsapp!whatsapp@service PRIVMSG "+testBridgeUser+" :\x02\x0304Session expired\x03\x02: disconnected from WhatsApp (logged out) — please re-authenticate (/msg whatsapp login).")
		assert.Equal(t, connStateAuthExpired, u.connState.Load())
	})

	t.Run("missing service user still emits server notice", func(t *testing.T) {
		u, rc := newRecordingTestUserBridge(t, "", &replayTestBridge{protocol: serviceSignal})
		u.br = nil
		u.pruneInactiveServices("")

		rc.take()

		u.handleBridgeWsErrorFor(serviceSignal, bridge.WrapAuthExpired(errors.New("device unlinked")))

		out := rc.take()
		assert.Contains(t, out, ":Signal NOTICE * :*** \x02\x0304SESSION EXPIRED\x03\x02: Disconnected from Signal (device unlinked) — please re-authenticate")
		assert.NotContains(t, out, "PRIVMSG")
	})
}

func TestCmdPrivMsgAndTagMsgWhenAuthExpired(t *testing.T) {
	br := &replayTestBridge{protocol: serviceGoogleChat}
	u, rc := newRecordingTestUserBridge(t, "", br)

	svc := &User{UserInfo: &bridge.UserInfo{Nick: serviceGoogleChat, User: serviceGoogleChat, Host: serviceName}}
	u.Srv.Add(svc)

	ch := u.Srv.Channel("space/AAA")
	ch.Join(u) //nolint:errcheck

	u.createUserFromInfo(&bridge.UserInfo{Nick: "alice", User: "u-alice", Host: "localhost"})

	u.handleBridgeWsError(bridge.WrapAuthExpired(errors.New("cookies expired")))
	rc.take()

	wantChanErr := " 404 " + testBridgeUser + " " + ch.String() + " :cannot send message: GoogleChat session expired — please re-authenticate (/msg googlechat login)"

	// All channel message forms (plain, reaction, edit, reply, bare ID, quote, /me) are rejected with the auth-expired hint.
	for _, payload := range []string{
		"hello channel",
		"+👍",
		"s/old/new/",
		"@@abc123 threaded reply",
		"@@abc123",
		">@@abc123 quoted reply",
		"\x01ACTION waves\x01",
	} {
		err := CmdPrivMsg(u.Srv, u, &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{ch.String()},
			Trailing: payload,
		})
		if err != nil {
			t.Fatalf("payload %q: unexpected error: %v", payload, err)
		}

		assert.Contains(t, rc.take(), wantChanErr, "payload=%q", payload)
	}

	// DM send while auth-expired returns service-bot error in the DM window.
	err := CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"alice"},
		Trailing: "hello alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	dmOut := rc.take()
	assert.Contains(t, dmOut, ":googlechat!googlechat@service PRIVMSG alice :cannot send message: GoogleChat session expired — please re-authenticate (/msg googlechat login)")

	// TAGMSG typing notifications are ignored silently (must not call br.SendTyping on nil embedded Bridger).
	err = CmdTagMsg(u.Srv, u, &irc.Message{
		Command: "TAGMSG",
		Params:  []string{ch.String()},
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Empty(t, rc.take())

	// Service-bot commands remain unblocked so the user can re-authenticate.
	err = CmdPrivMsg(u.Srv, u, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{serviceGoogleChat},
		Trailing: "login help",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Eventually(t, func() bool {
		out := rc.take()

		return strings.Contains(out, ":googlechat!googlechat@service PRIVMSG "+testBridgeUser+" :") &&
			!strings.Contains(out, "cannot send message:")
	}, 2*time.Second, 10*time.Millisecond)
}

func TestFormatSessionDurationAndConnNotices(t *testing.T) {
	durationCases := []struct {
		d    time.Duration
		want string
	}{
		{-5 * time.Second, ""},
		{0, ""},
		{200 * time.Microsecond, "<1ms"},
		{500 * time.Microsecond, "1ms"},
		{5 * time.Millisecond, "5ms"},
		{10 * time.Millisecond, "0.01s"},
		{420 * time.Millisecond, "0.42s"},
		{994 * time.Millisecond, "0.99s"},
		{996 * time.Millisecond, "1s"},
		{11 * time.Second, "11s"},
		{59*time.Second + 400*time.Millisecond, "59s"},
		{59*time.Second + 600*time.Millisecond, "1m"},
		{5 * time.Minute, "5m"},
		{5*time.Minute + 12*time.Second, "5m12s"},
		{59*time.Minute + 59*time.Second, "59m59s"},
		{59*time.Minute + 59*time.Second + 600*time.Millisecond, "1h"},
		{5 * time.Hour, "5h"},
		{5*time.Hour + 23*time.Minute + 29*time.Second, "5h23m"},
		{5*time.Hour + 23*time.Minute + 30*time.Second, "5h24m"},
		{23*time.Hour + 59*time.Minute + 30*time.Second, "1d"},
		{24 * time.Hour, "1d"},
		{26 * time.Hour, "1d2h"},
		{24*time.Hour + 15*time.Minute, "1d15m"},
		{53*time.Hour + 23*time.Minute, "2d5h23m"},
	}

	for _, tc := range durationCases {
		assert.Equal(t, tc.want, formatSessionDuration(tc.d), "duration=%v", tc.d)
	}

	assert.Equal(t,
		"Disconnected from Signal (EOF; up 5h23m), reconnecting...",
		formatDisconnectNotice("Signal", "EOF", 5*time.Hour+23*time.Minute),
	)
	assert.Equal(t,
		"Disconnected from Signal (EOF), reconnecting...",
		formatDisconnectNotice("Signal", "EOF", 0),
	)
	assert.Equal(t,
		"Disconnected from Signal (up 5h23m), reconnecting...",
		formatDisconnectNotice("Signal", "", 5*time.Hour+23*time.Minute),
	)
	assert.Equal(t,
		"Disconnected from Signal, reconnecting...",
		formatDisconnectNotice("Signal", "", 0),
	)

	assert.Equal(t,
		"Reconnected to Signal (was up 5h23m, down 11s)",
		formatReconnectNotice("Signal", 5*time.Hour+23*time.Minute, 11*time.Second),
	)
	assert.Equal(t,
		"Reconnected to Signal (was up 5h23m)",
		formatReconnectNotice("Signal", 5*time.Hour+23*time.Minute, 0),
	)
	assert.Equal(t,
		"Reconnected to Signal (down 11s)",
		formatReconnectNotice("Signal", 0, 11*time.Second),
	)
	assert.Equal(t,
		"Reconnected to Signal",
		formatReconnectNotice("Signal", 0, 0),
	)
}

func setupGraceReconnectUser(t *testing.T, tomlContent string, br *refreshableTestBridge) (*User, *recordNetConn, uint64, *sync.WaitGroup) {
	t.Helper()

	u, rc := newRecordingTestUserBridge(t, tomlContent, br.replayTestBridge)
	u.br = br
	t.Cleanup(u.stopSyncWorkers)

	u.eventLoopMutex.Lock()
	u.beginBridgeSessionLocked()
	u.eventLoopStarted = true
	u.lastSync = time.Now().Round(0).Add(-time.Hour)
	gen := u.bridgeSessionGen
	wg := u.sessionWg
	u.eventLoopMutex.Unlock()

	u.resetConnTracking(time.Now().Round(0).Add(-5*time.Hour - 23*time.Minute))
	rc.take()

	return u, rc, gen, wg
}

func TestDisconnectGraceWindowShortReconnectAndSyncNotices(t *testing.T) {
	t.Parallel()

	t.Run("0 msgs replayed condenses to single Reconnected notice", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: serviceSignal,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
					{ID: "ch2", Name: "random", LastPostAt: time.Now().UnixMilli()},
				},
			},
			initialStatus: statusOnline,
		}
		u, rc, gen, wg := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"200ms\"\n", br)

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		assert.Empty(t, rc.take())

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, ":Signal NOTICE * :*** Reconnected to Signal (was up 5h23m, down ")
		assert.NotContains(t, out, "Disconnected from Signal")
		assert.NotContains(t, out, "Remote status:")
		assert.NotContains(t, out, "starting channel synchronization")
		assert.NotContains(t, out, "channel synchronization completed")

		// Canceled grace timer must not fire after reconnect.
		u.connMu.Lock()
		pending := u.disconnectPending
		u.connMu.Unlock()
		assert.False(t, pending)
	})

	t.Run("replayed messages emit Reconnected and completion summary only", func(t *testing.T) {
		now := time.Now()
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: serviceSignal,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: now.UnixMilli()},
					{ID: "ch2", Name: "random", LastPostAt: now.UnixMilli()},
				},
				getReplayEvents: func(_ context.Context, channelID string, _ int64) []*bridge.Event {
					if channelID != "ch1" {
						return nil
					}

					return []*bridge.Event{{
						Type: "channel_message",
						Data: &bridge.ChannelMessageEvent{
							ChannelID: channelID,
							Text:      "missed during blip",
							Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice"},
							CreateAt:  now.UnixMilli(),
						},
					}}
				},
			},
			initialStatus: statusOnline,
		}
		u, rc, gen, wg := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"200ms\"\n", br)

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		assert.Empty(t, rc.take())

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, ":Signal NOTICE * :*** Reconnected to Signal (was up 5h23m, down ")
		assert.Contains(t, out, ":Signal NOTICE * :*** channel synchronization completed:")
		assert.Contains(t, out, "1 msgs replayed")
		assert.NotContains(t, out, "Disconnected from Signal")
		assert.NotContains(t, out, "Remote status:")
		assert.NotContains(t, out, "starting channel synchronization")
	})

	t.Run("ReconnectEvent within grace transitions state and suppresses Remote status", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceRocketChat},
			initialStatus:    statusOnline,
		}
		u, rc, _, _ := setupGraceReconnectUser(t, "[rocketchat]\nDisconnectNoticeGrace = \"200ms\"\n", br)

		u.handleBridgeWsErrorFor(serviceRocketChat, errors.New("ddp read eof"))
		assert.Empty(t, rc.take())
		assert.Equal(t, connStateDisconnected, u.connState.Load())

		u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})

		out := rc.take()

		assert.Equal(t, connStateConnected, u.connState.Load())
		assert.Contains(t, out, ":Rocket.Chat NOTICE * :*** Reconnected to Rocket.Chat (was up 5h23m, down ")
		assert.NotContains(t, out, "Disconnected from Rocket.Chat")
		assert.NotContains(t, out, "Remote status:")
	})

	t.Run("paired ReconnectEvent and sync within grace stay condensed in either order", func(t *testing.T) {
		for _, eventFirst := range []bool{true, false} {
			br := &refreshableTestBridge{
				replayTestBridge: &replayTestBridge{
					protocol: serviceRocketChat,
					channels: []*bridge.ChannelInfo{
						{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
					},
				},
				initialStatus: statusOnline,
			}
			u, rc, gen, wg := setupGraceReconnectUser(t, "[rocketchat]\nDisconnectNoticeGrace = \"200ms\"\n", br)

			u.handleBridgeWsErrorFor(serviceRocketChat, errors.New("ddp read eof"))
			assert.Empty(t, rc.take())

			if eventFirst {
				u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
				u.addUsersToChannelsFor(gen)
				wg.Wait()
			} else {
				u.addUsersToChannelsFor(gen)
				wg.Wait()
				u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
			}

			out := rc.take()
			assert.Equal(t, 1, strings.Count(out, "Reconnected to Rocket.Chat"), "eventFirst=%v", eventFirst)
			assert.NotContains(t, out, "Disconnected from Rocket.Chat", "eventFirst=%v", eventFirst)
			assert.NotContains(t, out, "Remote status:", "eventFirst=%v", eventFirst)
			assert.NotContains(t, out, "starting channel synchronization", "eventFirst=%v", eventFirst)
			assert.NotContains(t, out, "channel synchronization completed", "eventFirst=%v", eventFirst)
		}
	})
}

func TestHideBriefReconnects(t *testing.T) {
	t.Parallel()

	newBridge := func(protocol string) *refreshableTestBridge {
		return &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: protocol,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
				},
			},
			initialStatus: statusOnline,
		}
	}

	t.Run("reconnect within grace is silent", func(t *testing.T) {
		for _, protocol := range []string{serviceSlack, serviceMastodon} {
			u, rc, gen, wg := setupGraceReconnectUser(t, "[bridge]\nDisconnectNoticeGrace = \"1m\"\nHideBriefReconnects = true\n", newBridge(protocol))

			u.handleBridgeWsErrorFor(protocol, errors.New("EOF"))
			u.addUsersToChannelsFor(gen)
			wg.Wait()

			assert.Equal(t, connStateConnected, u.connState.Load(), "protocol=%s", protocol)
			assert.NotContains(t, rc.take(), " NOTICE ", "protocol=%s", protocol)
		}

		// ReconnectEvent path (Rocket.Chat / Matrix) is also silent within grace.
		u, rc, _, _ := setupGraceReconnectUser(t, "[rocketchat]\nDisconnectNoticeGrace = \"1m\"\nHideBriefReconnects = true\n", newBridge(serviceRocketChat))

		u.handleBridgeWsErrorFor(serviceRocketChat, errors.New("ddp read eof"))
		u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})

		assert.Equal(t, connStateConnected, u.connState.Load())
		assert.NotContains(t, rc.take(), " NOTICE ")
	})

	t.Run("replayed messages are still announced", func(t *testing.T) {
		now := time.Now()
		br := newBridge(serviceSlack)
		br.getReplayEvents = func(_ context.Context, channelID string, _ int64) []*bridge.Event {
			return []*bridge.Event{{
				Type: "channel_message",
				Data: &bridge.ChannelMessageEvent{
					ChannelID: channelID,
					Text:      "missed during blip",
					Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice"},
					CreateAt:  now.UnixMilli(),
				},
			}}
		}
		u, rc, gen, wg := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\nHideBriefReconnects = true\n", br)

		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))
		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.NotContains(t, out, "Reconnected to")
		assert.Contains(t, out, "1 msgs replayed")
		assert.Contains(t, out, "missed during blip")
	})

	t.Run("reconnect after a shown disconnect is announced", func(t *testing.T) {
		u, rc, _, _ := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"0s\"\nHideBriefReconnects = true\n", newBridge(serviceSlack))

		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))
		assert.Contains(t, rc.take(), "Disconnected from")

		u.handleBridgeReconnect()
		assert.Contains(t, rc.take(), "Reconnected to")
	})

	t.Run("long downtime is announced even if suspend kept the grace timer pending", func(t *testing.T) {
		u, rc, gen, wg := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\nHideBriefReconnects = true\n", newBridge(serviceSlack))

		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))
		u.connMu.Lock()
		u.disconnectedAt = u.disconnectedAt.Add(-time.Hour)
		u.connMu.Unlock()

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, "down 1h)")
		assert.Contains(t, out, "Remote status:")
		assert.Contains(t, out, "starting channel synchronization")
	})

	t.Run("reloading grace to 0s with backward clock step still announces reconnect", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

		err := os.WriteFile(cfgPath, []byte("[slack]\nDisconnectNoticeGrace = \"1m\"\nHideBriefReconnects = true\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
		if err != nil {
			t.Fatal(err)
		}

		br := newBridge(serviceSlack)
		u, rc, _, _ := setupGraceReconnectUser(t, "", br)
		u.cfg = cfg
		br.cfg = cfg

		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))

		u.connMu.Lock()
		u.disconnectedAt = time.Now().Round(0).Add(5 * time.Second)
		u.connMu.Unlock()

		err = os.WriteFile(cfgPath, []byte("[slack]\nDisconnectNoticeGrace = \"0s\"\nHideBriefReconnects = true\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		err = cfg.Reload()
		if err != nil {
			t.Fatal(err)
		}

		u.handleBridgeReconnect()
		assert.Contains(t, rc.take(), "Reconnected to Slack")
	})
}

func TestRoutineReconnectNotices(t *testing.T) {
	newBridge := func(protocol string) *refreshableTestBridge {
		return &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: protocol,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
				},
			},
			initialStatus: statusOnline,
		}
	}

	t.Run("routine recycle within grace is silent by default and increments profstats", func(t *testing.T) {
		resetProfilingStats()
		t.Cleanup(resetProfilingStats)

		u, rc, gen, wg := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\n", newBridge(serviceSlack))
		registerProfSession(u)
		t.Cleanup(func() { unregisterProfSession(u) })

		u.handleBridgeWsErrorFor(serviceSlack, bridge.WrapRoutineReconnect(errors.New("goodbye detected")))
		u.addUsersToChannelsFor(gen)
		wg.Wait()

		assert.Equal(t, connStateConnected, u.connState.Load())
		assert.NotContains(t, rc.take(), " NOTICE ")

		snap := CollectProfilingSnapshot()
		assert.Equal(t, int64(1), snap.Bridges[serviceSlack].Reconnects)
		assert.Equal(t, int64(1), snap.Bridges[serviceSlack].RoutineReconnects)
	})

	t.Run("routine ReconnectEvent within grace is silent by default while unexpected error stays visible", func(t *testing.T) {
		u, rc, _, _ := setupGraceReconnectUser(t, "[rocketchat]\nDisconnectNoticeGrace = \"1m\"\n", newBridge(serviceRocketChat))

		u.handleBridgeWsErrorFor(serviceRocketChat, bridge.WrapRoutineReconnect(errors.New("close 1001")))
		u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
		assert.NotContains(t, rc.take(), " NOTICE ")

		// Unexpected brief disconnect stays visible when HideBriefReconnects is false.
		u.handleBridgeWsErrorFor(serviceRocketChat, errors.New("EOF"))
		u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
		assert.Contains(t, rc.take(), "Reconnected to Rocket.Chat")
	})

	t.Run("routine recycle with replayed messages still announces replay", func(t *testing.T) {
		now := time.Now()
		br := newBridge(serviceSlack)
		br.getReplayEvents = func(_ context.Context, channelID string, _ int64) []*bridge.Event {
			return []*bridge.Event{{
				Type: "channel_message",
				Data: &bridge.ChannelMessageEvent{
					ChannelID: channelID,
					Text:      "sent during goodbye",
					Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice"},
					CreateAt:  now.UnixMilli(),
				},
			}}
		}
		u, rc, gen, wg := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\n", br)

		u.handleBridgeWsErrorFor(serviceSlack, bridge.WrapRoutineReconnect(errors.New("goodbye detected")))
		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.NotContains(t, out, "Reconnected to")
		assert.Contains(t, out, "1 msgs replayed")
		assert.Contains(t, out, "sent during goodbye")
	})

	t.Run("trailing non-routine error during redial demotes routine recycle", func(t *testing.T) {
		u, rc, gen, wg := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\n", newBridge(serviceSlack))

		u.handleBridgeWsErrorFor(serviceSlack, bridge.WrapRoutineReconnect(errors.New("goodbye detected")))
		// Redial attempt fails with a real transport error before reconnect succeeds.
		u.handleBridgeWsErrorFor(serviceSlack, errors.New("dial tcp: connection refused"))

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		assert.Contains(t, rc.take(), "Reconnected to Slack")
	})

	t.Run("routine recycle after grace disabled or post-suspend downtime is announced", func(t *testing.T) {
		uZero, rcZero, _, _ := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"0s\"\n", newBridge(serviceSlack))
		uZero.handleBridgeWsErrorFor(serviceSlack, bridge.WrapRoutineReconnect(errors.New("goodbye detected")))
		assert.Contains(t, rcZero.take(), "Disconnected from Slack")

		uZero.handleBridgeReconnect()
		assert.Contains(t, rcZero.take(), "Reconnected to Slack")

		uSusp, rcSusp, _, _ := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\n", newBridge(serviceSlack))
		uSusp.handleBridgeWsErrorFor(serviceSlack, bridge.WrapRoutineReconnect(errors.New("goodbye detected")))
		uSusp.connMu.Lock()
		uSusp.disconnectedAt = uSusp.disconnectedAt.Add(-time.Hour)
		uSusp.connMu.Unlock()

		uSusp.handleBridgeReconnect()

		out := rcSusp.take()
		assert.Contains(t, out, "down 1h)")
		assert.Contains(t, out, "Remote status:")
	})

	t.Run("routine recycle expiring grace timer escalates notices and is not recorded as routine in profstats", func(t *testing.T) {
		resetProfilingStats()
		t.Cleanup(resetProfilingStats)

		u, rc, gen, wg := setupGraceReconnectUser(t, "[googlechat]\nDisconnectNoticeGrace = \"25ms\"\n", newBridge(serviceGoogleChat))
		registerProfSession(u)
		t.Cleanup(func() { unregisterProfSession(u) })

		u.handleBridgeWsErrorFor(serviceGoogleChat, bridge.WrapRoutineReconnect(errors.New("webchannel control stop received")))

		assert.Eventually(t, func() bool {
			return strings.Contains(rc.take(), "Disconnected from GoogleChat")
		}, 2*time.Second, 5*time.Millisecond)

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, "Reconnected to GoogleChat")
		assert.Contains(t, out, "Remote status:")

		snap := CollectProfilingSnapshot()
		assert.Equal(t, int64(1), snap.Bridges[serviceGoogleChat].Reconnects)
		assert.Equal(t, int64(0), snap.Bridges[serviceGoogleChat].RoutineReconnects)
	})
}

func TestPostSuspendWakeReconnectGrace(t *testing.T) {
	newBridge := func(protocol string) *refreshableTestBridge {
		return &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: protocol,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
				},
			},
			initialStatus: statusOnline,
		}
	}

	t.Run("post-suspend disconnect bypasses grace and subsequent post-wake blip stays within grace", func(t *testing.T) {
		wakeBase := time.Now().Round(0)
		loginTime := wakeBase.Add(-5 * time.Hour)
		preSleepTick := wakeBase.Add(-3 * time.Hour)

		clk := newFakeWakeClock(preSleepTick)
		wt := newSuspendWakeTracker(10*time.Second, clk.sample)
		wt.seed()

		u, rc, gen, wg := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\nHideBriefReconnects = true\n", newBridge(serviceSlack))
		u.wakeTracker = wt
		u.resetConnTracking(loginTime)
		rc.take()

		// Simulate 3h laptop sleep; disconnect arrives immediately after wake before any ticker tick.
		clk.sleep(3*time.Hour, 2*time.Second)

		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))

		discOut := rc.take()
		assert.Contains(t, discOut, "Disconnected from Slack (EOF; up 2h), reconnecting...")

		u.connMu.Lock()
		pending := u.disconnectPending
		u.connMu.Unlock()
		assert.False(t, pending)

		// Reconnect 5s later must bypass withinGrace even with HideBriefReconnects = true.
		clk.advanceAwake(5 * time.Second)
		u.addUsersToChannelsFor(gen)
		wg.Wait()

		reconnOut := rc.take()
		assert.Contains(t, reconnOut, "Reconnected to Slack (was up 2h, down 3h)")
		assert.Contains(t, reconnOut, "starting channel synchronization")
		assert.Contains(t, reconnOut, "channel synchronization completed:")
		assert.Contains(t, reconnOut, "Remote status:")

		// A second brief disconnect 5s later (still inside wakeWindow) belongs to the
		// post-wake session and must remain within grace.
		clk.advanceAwake(5 * time.Second)
		u.handleBridgeWsErrorFor(serviceSlack, errors.New("brief blip"))
		assert.Empty(t, rc.take())

		clk.advanceAwake(2 * time.Second)
		u.addUsersToChannelsFor(gen)
		wg.Wait()
		assert.NotContains(t, rc.take(), " NOTICE ")
	})

	t.Run("post-suspend routine recycle is announced and not counted as routine in profstats", func(t *testing.T) {
		resetProfilingStats()
		t.Cleanup(resetProfilingStats)

		wakeBase := time.Now().Round(0)
		loginTime := wakeBase.Add(-5 * time.Hour)
		preSleepTick := wakeBase.Add(-3 * time.Hour)

		clk := newFakeWakeClock(preSleepTick)
		wt := newSuspendWakeTracker(10*time.Second, clk.sample)
		wt.seed()

		u, rc, gen, wg := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"1m\"\n", newBridge(serviceSignal))
		u.wakeTracker = wt
		u.resetConnTracking(loginTime)
		registerProfSession(u)
		t.Cleanup(func() { unregisterProfSession(u) })
		rc.take()

		clk.sleep(3*time.Hour, 3*time.Second)
		u.handleBridgeWsErrorFor(serviceSignal, bridge.WrapRoutineReconnect(errors.New("close 1001")))
		assert.Contains(t, rc.take(), "Disconnected from Signal (close 1001; up 2h), reconnecting...")

		clk.advanceAwake(3 * time.Second)
		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, "Reconnected to Signal (was up 2h, down 3h)")
		assert.Contains(t, out, "Remote status:")

		snap := CollectProfilingSnapshot()
		assert.Equal(t, int64(1), snap.Bridges[serviceSignal].Reconnects)
		assert.Equal(t, int64(0), snap.Bridges[serviceSignal].RoutineReconnects)
	})

	t.Run("brand-new session connected after wake is not backdated on brief disconnect", func(t *testing.T) {
		wakeBase := time.Now().Round(0)
		clk := newFakeWakeClock(wakeBase.Add(-3 * time.Hour))
		wt := newSuspendWakeTracker(10*time.Second, clk.sample)
		wt.seed()

		clk.sleep(3*time.Hour, 1*time.Second)
		wt.observeTick()

		u, rc, _, _ := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\nHideBriefReconnects = true\n", newBridge(serviceSlack))
		u.wakeTracker = wt

		clk.advanceAwake(3 * time.Second)
		u.resetConnTracking(wt.now())
		rc.take()

		clk.advanceAwake(2 * time.Second)
		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))
		assert.Empty(t, rc.take())

		clk.advanceAwake(2 * time.Second)
		u.handleBridgeReconnect()
		assert.NotContains(t, rc.take(), " NOTICE ")
	})

	t.Run("short sleep below DisconnectNoticeGrace defers for remaining grace", func(t *testing.T) {
		wakeBase := time.Now().Round(0)
		loginTime := wakeBase.Add(-10 * time.Minute)
		preSleepTick := wakeBase.Add(-2 * time.Minute)

		clk := newFakeWakeClock(preSleepTick)
		wt := newSuspendWakeTracker(10*time.Second, clk.sample)
		wt.seed()

		u, rc, _, _ := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"5m\"\nHideBriefReconnects = true\n", newBridge(serviceSlack))
		u.wakeTracker = wt
		u.resetConnTracking(loginTime)
		rc.take()

		clk.sleep(2*time.Minute, 2*time.Second)
		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))
		assert.Empty(t, rc.take())

		u.connMu.Lock()
		pending := u.disconnectPending
		u.connMu.Unlock()
		assert.True(t, pending)

		clk.advanceAwake(5 * time.Second)
		u.handleBridgeReconnect()
		assert.NotContains(t, rc.take(), " NOTICE ")
	})

	t.Run("short sleep below DisconnectNoticeGrace fires disconnect notice after remainingGrace", func(t *testing.T) {
		wakeBase := time.Now().Round(0)
		loginTime := wakeBase.Add(-10 * time.Minute)
		preSleepTick := wakeBase.Add(-40 * time.Second)

		clk := newFakeWakeClock(preSleepTick)
		wt := newSuspendWakeTracker(10*time.Second, clk.sample)
		wt.seed()

		// 40s sleep leaves only 30ms of remaining grace out of 40.03s.
		u, rc, _, _ := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"40030ms\"\n", newBridge(serviceSlack))
		u.wakeTracker = wt
		u.resetConnTracking(loginTime)
		rc.take()

		clk.sleep(40*time.Second, time.Second)
		u.handleBridgeWsErrorFor(serviceSlack, errors.New("EOF"))
		assert.Empty(t, rc.take())

		assert.Eventually(t, func() bool {
			return strings.Contains(rc.take(), "Disconnected from Slack (EOF; up 9m21s), reconnecting...")
		}, time.Second, 5*time.Millisecond)
	})

	t.Run("direct post-suspend auth expiry reports pre-sleep uptime", func(t *testing.T) {
		wakeBase := time.Now().Round(0)
		loginTime := wakeBase.Add(-5 * time.Hour)
		preSleepTick := wakeBase.Add(-3 * time.Hour)

		clk := newFakeWakeClock(preSleepTick)
		wt := newSuspendWakeTracker(10*time.Second, clk.sample)
		wt.seed()

		u, rc, _, _ := setupGraceReconnectUser(t, "[slack]\nDisconnectNoticeGrace = \"1m\"\n", newBridge(serviceSlack))
		u.wakeTracker = wt
		u.resetConnTracking(loginTime)
		rc.take()

		clk.sleep(3*time.Hour, 2*time.Second)
		u.handleBridgeAuthExpired(serviceSlack, "token revoked")

		assert.Contains(t, rc.take(), "SESSION EXPIRED\x03\x02: Disconnected from Slack (token revoked) — please re-authenticate (up 2h)")
	})
}

func TestDisconnectGraceWindowExpiryDisabledAuthExpiredAndTeardown(t *testing.T) {
	t.Parallel()

	t.Run("prolonged disconnect emits disconnect then full reconnect notices", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: serviceSignal,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
				},
			},
			initialStatus: statusOnline,
		}
		u, rc, gen, wg := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"30ms\"\n", br)

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		assert.Empty(t, rc.take())

		assert.Eventually(t, func() bool {
			return strings.Contains(rc.take(), ":Signal NOTICE * :*** Disconnected from Signal (EOF; up 5h23m), reconnecting...")
		}, 2*time.Second, 5*time.Millisecond)

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, ":Signal NOTICE * :*** Reconnected to Signal (was up 5h23m, down ")
		assert.Contains(t, out, ":Signal NOTICE * :*** Remote status: \x02\x0303online\x03\x02")
		assert.Contains(t, out, "starting channel synchronization")
		assert.Contains(t, out, "channel synchronization completed:")
	})

	t.Run("zero grace emits disconnect immediately", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceSignal},
			initialStatus:    statusOnline,
		}
		u, rc, _, _ := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"0s\"\n", br)

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		assert.Contains(t, rc.take(), ":Signal NOTICE * :*** Disconnected from Signal (EOF; up 5h23m), reconnecting...")
	})

	t.Run("auth expired cancels pending grace timer and includes uptime", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceSignal},
			initialStatus:    statusOnline,
		}
		u, rc, _, _ := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"40ms\"\n", br)

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		assert.Empty(t, rc.take())

		u.handleBridgeWsErrorFor(serviceSignal, bridge.WrapAuthExpired(errors.New("device unlinked")))

		out := rc.take()
		assert.Contains(t, out, ":Signal NOTICE * :*** \x02\x0304SESSION EXPIRED\x03\x02: Disconnected from Signal (device unlinked) — please re-authenticate (up 5h23m)")

		u.connMu.Lock()
		pending := u.disconnectPending
		timer := u.disconnectTimer
		u.connMu.Unlock()
		assert.False(t, pending)
		assert.Nil(t, timer)

		time.Sleep(70 * time.Millisecond)
		assert.Empty(t, rc.take())
	})

	t.Run("stopSyncWorkers cancels pending grace timer", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceSignal},
			initialStatus:    statusOnline,
		}
		u, rc, _, _ := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"40ms\"\n", br)

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		u.stopSyncWorkers()

		u.connMu.Lock()
		pending := u.disconnectPending
		timer := u.disconnectTimer
		u.connMu.Unlock()
		assert.False(t, pending)
		assert.Nil(t, timer)

		time.Sleep(70 * time.Millisecond)
		assert.Empty(t, rc.take())
	})

	t.Run("stopped session suppresses disconnect arming, delayed fire, and logout races", func(t *testing.T) {
		br := &slowLogoutTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceSignal},
			logoutDelay:      60 * time.Millisecond,
		}
		u, rc := newRecordingTestUserBridge(t, "[signal]\nDisconnectNoticeGrace = \"25ms\"\n", br.replayTestBridge)
		u.br = br
		t.Cleanup(u.stopSyncWorkers)

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		u.eventLoopMutex.Unlock()
		u.resetConnTracking(time.Now().Round(0).Add(-time.Hour))
		rc.take()

		// logoutFrom cancels pending grace timer before slow br.Logout runs.
		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))

		err := u.logoutFrom(serviceSignal)
		if err != nil {
			t.Fatal(err)
		}

		assert.Empty(t, rc.take())

		// Disconnect callbacks arriving after stopSyncWorkers must neither arm a timer nor emit a notice.
		u.resetConnTracking(time.Now().Round(0).Add(-time.Hour))
		u.handleBridgeWsErrorFor(serviceSignal, errors.New("late EOF after logout"))

		u.connMu.Lock()
		pending := u.disconnectPending
		timer := u.disconnectTimer
		u.connMu.Unlock()
		assert.False(t, pending)
		assert.Nil(t, timer)
		assert.Empty(t, rc.take())

		// A timer already past connMu when stopSyncWorkers ran must still be suppressed by isSessionStopped.
		u.connMu.Lock()
		u.connState.Store(connStateDisconnected)
		u.disconnectPending = true
		gen := u.disconnectTimerGen
		u.connMu.Unlock()

		u.fireDisconnectNotice(gen, serviceSignal, "Disconnected from Signal (EOF), reconnecting...", "")
		assert.Empty(t, rc.take())
	})
}

type slowLogoutTestBridge struct {
	*replayTestBridge

	logoutDelay time.Duration
}

func (b *slowLogoutTestBridge) Logout(_ context.Context) error {
	time.Sleep(b.logoutDelay)

	return nil
}

func TestDisconnectGraceWindowPresenceInitialBlipAndEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("grace reconnect skips StatusUser without ConnectPresenceSetter", func(t *testing.T) {
		var statusCalls atomic.Int32

		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceSignal},
			status:           statusOnline,
			setOnline:        false,
			onStatus: func() {
				statusCalls.Add(1)
			},
		}
		u, rc := newRecordingTestUserBridge(t, "[signal]\nDisconnectNoticeGrace = \"200ms\"\n", br.replayTestBridge)
		u.br = br
		t.Cleanup(u.stopSyncWorkers)

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		u.eventLoopStarted = true
		u.eventLoopMutex.Unlock()
		u.resetConnTracking(time.Now().Round(0).Add(-time.Hour))
		rc.take()

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		u.handleBridgeReconnect()

		out := rc.take()
		assert.Contains(t, out, ":Signal NOTICE * :*** Reconnected to Signal (was up 1h, down ")
		assert.NotContains(t, out, "Remote status:")
		assert.Equal(t, int32(0), statusCalls.Load())
	})

	t.Run("grace reconnect still restores online presence for ConnectPresenceSetter direct and busy retry", func(t *testing.T) {
		for _, busy := range []bool{false, true} {
			br := &connectPresenceTestBridge{
				replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
				status:           statusOffline,
				setOnline:        true,
			}
			u, rc := newRecordingTestUserBridge(t, "[matrix]\nDisconnectNoticeGrace = \"200ms\"\n", br.replayTestBridge)
			u.br = br
			t.Cleanup(u.stopSyncWorkers)

			u.eventLoopMutex.Lock()
			u.beginBridgeSessionLocked()
			u.eventLoopStarted = true
			wg := u.sessionWg
			u.eventLoopMutex.Unlock()
			u.resetConnTracking(time.Now().Round(0).Add(-time.Hour))
			rc.take()

			u.handleBridgeWsErrorFor(serviceMatrix, errors.New("sync error"))

			if busy {
				u.statusMu.Lock()
				u.handleBridgeReconnect()
				u.statusMu.Unlock()
				wg.Wait()
			} else {
				u.handleBridgeReconnect()
			}

			calls, last := br.calls()
			assert.Equal(t, 1, calls, "busy=%v", busy)
			assert.Equal(t, statusOnline, last, "busy=%v", busy)
			assert.Equal(t, selfStatusOnline, u.getSelfStatus(), "busy=%v", busy)

			out := rc.take()
			assert.Contains(t, out, ":[matrix] NOTICE * :*** Reconnected to [matrix] (was up 1h, down ", "busy=%v", busy)
			assert.NotContains(t, out, "Remote status:", "busy=%v", busy)
		}
	})

	t.Run("initial login blip does not suppress initial channel sync notices", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: serviceSignal,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
				},
			},
			initialStatus: statusOnline,
		}
		u, rc := newRecordingTestUserBridge(t, "[signal]\nDisconnectNoticeGrace = \"200ms\"\n", br.replayTestBridge)
		u.br = br
		u.eventChan = make(chan *bridge.Event, 8)

		t.Cleanup(func() {
			u.stopSyncWorkers()
			u.stopEventLoop()
		})

		u.eventLoopMutex.Lock()
		u.beginBridgeSessionLocked()
		u.eventLoopStarted = false
		u.lastSync = time.Time{}
		gen := u.bridgeSessionGen
		wg := u.sessionWg
		u.eventLoopMutex.Unlock()

		u.resetConnTracking(time.Now().Round(0).Add(-5 * time.Second))
		rc.take()

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("startup EOF"))
		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, "starting channel synchronization")
		assert.Contains(t, out, "channel synchronization completed:")
	})

	t.Run("prolonged Rocket.Chat ReconnectEvent paired with sync does not duplicate Remote status", func(t *testing.T) {
		for _, eventFirst := range []bool{true, false} {
			br := &refreshableTestBridge{
				replayTestBridge: &replayTestBridge{
					protocol: serviceRocketChat,
					channels: []*bridge.ChannelInfo{
						{ID: "ch1", Name: "general", LastPostAt: time.Now().UnixMilli()},
					},
				},
				initialStatus: statusOnline,
			}
			u, rc, gen, wg := setupGraceReconnectUser(t, "[rocketchat]\nDisconnectNoticeGrace = \"25ms\"\n", br)

			u.handleBridgeWsErrorFor(serviceRocketChat, errors.New("ddp read eof"))
			assert.Eventually(t, func() bool {
				return strings.Contains(rc.take(), ":Rocket.Chat NOTICE * :*** Disconnected from Rocket.Chat (ddp read eof; up 5h23m), reconnecting...")
			}, 2*time.Second, 5*time.Millisecond)

			if eventFirst {
				u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
				u.addUsersToChannelsFor(gen)
				wg.Wait()
			} else {
				u.addUsersToChannelsFor(gen)
				wg.Wait()
				u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
			}

			out := rc.take()
			assert.Equal(t, 1, strings.Count(out, "Reconnected to Rocket.Chat"), "eventFirst=%v", eventFirst)
			assert.Equal(t, 1, strings.Count(out, "Remote status:"), "eventFirst=%v", eventFirst)
			assert.Contains(t, out, "starting channel synchronization", "eventFirst=%v", eventFirst)
			assert.Contains(t, out, "channel synchronization completed:", "eventFirst=%v", eventFirst)
		}
	})

	t.Run("non-heavy prolonged reconnect with replayed messages emits completion summary", func(t *testing.T) {
		now := time.Now()
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{
				protocol: serviceSignal,
				channels: []*bridge.ChannelInfo{
					{ID: "ch1", Name: "general", LastPostAt: now.UnixMilli()},
				},
				getReplayEvents: func(_ context.Context, channelID string, _ int64) []*bridge.Event {
					return []*bridge.Event{{
						Type: "channel_message",
						Data: &bridge.ChannelMessageEvent{
							ChannelID: channelID,
							Text:      "missed during outage",
							Sender:    &bridge.UserInfo{Nick: "alice", User: "u-alice"},
							CreateAt:  now.UnixMilli(),
						},
					}}
				},
			},
			initialStatus: statusOnline,
		}
		u, rc, gen, wg := setupGraceReconnectUser(t, "[signal]\nDisconnectNoticeGrace = \"25ms\"\n", br)

		// Recent lastSync makes isHeavySync false while grace expires.
		u.eventLoopMutex.Lock()
		u.lastSync = now.Round(0).Add(-time.Minute)
		u.eventLoopMutex.Unlock()

		u.handleBridgeWsErrorFor(serviceSignal, errors.New("EOF"))
		assert.Eventually(t, func() bool {
			return strings.Contains(rc.take(), "Disconnected from Signal")
		}, 2*time.Second, 5*time.Millisecond)

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, ":Signal NOTICE * :*** Reconnected to Signal")
		assert.Contains(t, out, ":Signal NOTICE * :*** channel synchronization completed:")
		assert.Contains(t, out, "1 msgs replayed")
		assert.NotContains(t, out, "starting channel synchronization")
	})

	t.Run("markConnectedSince, auth-expired zero-uptime disconnect, and ReconnectEvent after auth-expired", func(t *testing.T) {
		var statusCalls atomic.Int32

		br := &connectPresenceTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMatrix},
			status:           statusOnline,
			setOnline:        true,
			onStatus: func() {
				statusCalls.Add(1)
			},
		}
		u, rc := newRecordingTestUserBridge(t, "", br.replayTestBridge)
		u.br = br
		t.Cleanup(u.stopSyncWorkers)

		t0 := time.Now().Round(0).Add(-2 * time.Hour)
		t1 := time.Now().Round(0).Add(-5 * time.Minute)

		u.resetConnTracking(t0)

		u.markConnectedSince(t1)
		u.connMu.Lock()
		assert.Equal(t, t1, u.connectedSince)
		u.connState.Store(connStateDisconnected)
		u.disconnectedAt = time.Now().Round(0).Add(-time.Minute)
		u.prevSessionUptime = 0
		u.connMu.Unlock()

		// Must not overwrite connectedSince while disconnected.
		u.markConnectedSince(time.Now().Round(0))
		u.connMu.Lock()
		assert.Equal(t, t1, u.connectedSince)
		u.connMu.Unlock()

		// Auth expiry after a 0-uptime disconnect must not report offline duration as uptime.
		u.handleBridgeAuthExpired(serviceMatrix, "token revoked")

		out := rc.take()
		assert.Contains(t, out, "SESSION EXPIRED")
		assert.NotContains(t, out, "(up ")

		// Late ReconnectEvent while auth-expired must not probe StatusUser.
		u.dispatchEvent(&bridge.Event{Type: "reconnect", Data: &bridge.ReconnectEvent{}})
		assert.Equal(t, int32(0), statusCalls.Load())
		assert.Empty(t, rc.take())
	})

	t.Run("prolonged Mastodon reconnect skips empty channel sync notices", func(t *testing.T) {
		br := &refreshableTestBridge{
			replayTestBridge: &replayTestBridge{protocol: serviceMastodon},
		}
		u, rc, gen, wg := setupGraceReconnectUser(t, "[mastodon]\nDisconnectNoticeGrace = \"25ms\"\n", br)

		u.handleBridgeWsErrorFor(serviceMastodon, errors.New("system suspend/resume"))
		assert.Eventually(t, func() bool {
			return strings.Contains(rc.take(), ":Mastodon NOTICE * :*** Disconnected from Mastodon (system suspend/resume; up 5h23m), reconnecting...")
		}, 2*time.Second, 5*time.Millisecond)

		u.addUsersToChannelsFor(gen)
		wg.Wait()

		out := rc.take()
		assert.Contains(t, out, ":Mastodon NOTICE * :*** Reconnected to Mastodon (was up 5h23m, down ")
		assert.NotContains(t, out, "starting channel synchronization")
		assert.NotContains(t, out, "channel synchronization completed")
	})
}

func TestLogExcludeUsersOutboundAndEvents(t *testing.T) {
	t.Run("outboundMessageSender parses standard and IRCv3 tagged prefixes", func(t *testing.T) {
		nick, user := outboundMessageSender(&irc.Message{
			Prefix:  &irc.Prefix{Name: "is-flux-bot", User: "55n7z5xprfrj5qza7m1rqj7zpe", Host: "chat.example"},
			Command: irc.PRIVMSG,
		})
		assert.Equal(t, "is-flux-bot", nick)
		assert.Equal(t, "55n7z5xprfrj5qza7m1rqj7zpe", user)

		nick, user = outboundMessageSender(&irc.Message{
			Command: "@time=2026-12-25T00:00:00.000Z :is-flux-bot!55n7z5xprfrj5qza7m1rqj7zpe@chat.example PRIVMSG",
		})
		assert.Equal(t, "is-flux-bot", nick)
		assert.Equal(t, "55n7z5xprfrj5qza7m1rqj7zpe", user)

		nick, user = outboundMessageSender(&irc.Message{
			Command: "@+typing=active :is-flux-bot!55n7z5xprfrj5qza7m1rqj7zpe@chat.example TAGMSG",
		})
		assert.Equal(t, "is-flux-bot", nick)
		assert.Equal(t, "55n7z5xprfrj5qza7m1rqj7zpe", user)

		nick, user = outboundMessageSender(&irc.Message{
			Command: "@time=2026-12-25T00:00:00.000Z :bot@chat.example PRIVMSG",
		})
		assert.Equal(t, "bot", nick)
		assert.Empty(t, user)

		nick, user = outboundMessageSender(&irc.Message{
			Command: "@time=2026-12-25T00:00:00.000Z PRIVMSG",
		})
		assert.Empty(t, nick)
		assert.Empty(t, user)
	})

	t.Run("suppresses excluded outbound and eventchan logs while keeping delivery", func(t *testing.T) {
		br := &replayTestBridge{protocol: serviceMattermost}
		u, rc := newRecordingTestUserBridge(t, "[mattermost]\nLogExcludeUsers = [\"is-flux-bot\", \"bot/matrix.org\"]\n", br)
		u.setBridgeLocked(br)

		logBuf := setupTraceLogBuffer(t)

		// Standard channel PRIVMSG from excluded nick is delivered but not logged.
		err := u.Encode(&irc.Message{
			Prefix:   &irc.Prefix{Name: "is-flux-bot", User: "55n7z5xprfrj5qza7m1rqj7zpe", Host: "chat.example"},
			Command:  irc.PRIVMSG,
			Params:   []string{"#ops"},
			Trailing: "noisy flux log",
		})
		if err != nil {
			t.Fatal(err)
		}

		assert.Contains(t, rc.take(), "noisy flux log")
		assert.Empty(t, logBuf.String())

		// &messages decorated nick ("is-flux-bot/#ops") and Matrix remote nick ("bot/matrix.org/#room") are suppressed.
		err = u.Encode(&irc.Message{
			Prefix:   &irc.Prefix{Name: "is-flux-bot/#ops", User: "is-flux-bot/#ops", Host: "matterircd"},
			Command:  irc.PRIVMSG,
			Params:   []string{"&messages"},
			Trailing: "unjoined noisy log",
		})
		if err != nil {
			t.Fatal(err)
		}

		assert.Contains(t, rc.take(), "unjoined noisy log")

		err = u.Encode(&irc.Message{
			Prefix:   &irc.Prefix{Name: "bot/matrix.org/#room:matrix.org", User: "bot/matrix.org/#room:matrix.org", Host: "matterircd"},
			Command:  irc.PRIVMSG,
			Params:   []string{"&messages"},
			Trailing: "matrix noisy log",
		})
		if err != nil {
			t.Fatal(err)
		}

		assert.Contains(t, rc.take(), "matrix noisy log")

		// IRCv3 server-time and +typing TAGMSG from excluded user are suppressed.
		err = u.Encode(&irc.Message{
			Command:  "@time=2026-12-25T00:00:00.000Z :IS-FLUX-BOT!55n7z5xprfrj5qza7m1rqj7zpe@chat.example PRIVMSG",
			Params:   []string{"#ops"},
			Trailing: "server-time noisy log",
		})
		if err != nil {
			t.Fatal(err)
		}

		assert.Contains(t, rc.take(), "server-time noisy log")

		err = u.Encode(&irc.Message{
			Command: "@+typing=active :is-flux-bot!55n7z5xprfrj5qza7m1rqj7zpe@chat.example TAGMSG",
			Params:  []string{"#ops"},
		})
		if err != nil {
			t.Fatal(err)
		}

		assert.Contains(t, rc.take(), "TAGMSG")
		assert.Empty(t, logBuf.String())

		// Non-excluded user is logged normally.
		err = u.Encode(&irc.Message{
			Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
			Command:  irc.PRIVMSG,
			Params:   []string{"#ops"},
			Trailing: "hello from alice",
		})
		if err != nil {
			t.Fatal(err)
		}

		assert.Contains(t, rc.take(), "hello from alice")
		assert.Contains(t, logBuf.String(), "hello from alice")

		// Bridge event helper matches sender info and cached ghost user IDs.
		brCfg := br.BridgeConfig()
		botGhost := u.createUserFromInfo(&bridge.UserInfo{
			Nick:     "is-flux-bot",
			Username: "is-flux-bot",
			User:     "55n7z5xprfrj5qza7m1rqj7zpe",
			Host:     "chat.example",
		})
		assert.NotNil(t, botGhost)

		assert.True(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "is-flux-bot", User: "55n7z5xprfrj5qza7m1rqj7zpe"}},
		}))
		assert.True(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "status_change",
			Data: &bridge.StatusChangeEvent{UserID: "55n7z5xprfrj5qza7m1rqj7zpe", Status: "online"},
		}))
		assert.False(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{Sender: &bridge.UserInfo{Nick: "alice", User: "u-alice"}},
		}))
	})

	t.Run("all nine bridges match canonical user IDs and usernames on outbound wire logs", func(t *testing.T) {
		cases := []struct {
			protocol string
			exclude  string
			sender   bridge.UserInfo
		}{
			{
				protocol: serviceMattermost,
				exclude:  "is-flux-bot",
				sender:   bridge.UserInfo{Nick: "FluxBot", Username: "is-flux-bot", User: "55n7z5xprfrj5qza7m1rqj7zpe", Host: "chat.example"},
			},
			{
				protocol: serviceMatrix,
				exclude:  "@ci-bot:example.org",
				sender:   bridge.UserInfo{Nick: "ci-bot/example.org", Username: "@ci-bot:example.org", User: "@ci-bot:example.org", Ident: "ci-bot", Host: "example.org"},
			},
			{
				protocol: serviceGoogleChat,
				exclude:  "users/12345",
				sender:   bridge.UserInfo{Nick: "GChatBot", Username: "GChatBot", User: "users/12345", Host: "chat.google.com"},
			},
			{
				protocol: serviceSignal,
				exclude:  "+15559876543",
				sender:   bridge.UserInfo{Nick: "SignalBot", Username: "+15559876543", User: "aci-uuid-1", Ident: "aci-uuid-1", Host: "signal.org"},
			},
			{
				protocol: serviceMastodon,
				exclude:  "bot@mastodon.social",
				sender:   bridge.UserInfo{Nick: "bot/mastodon.social", Username: "bot", User: "bot@mastodon.social", Ident: "bot", Host: "mastodon.social"},
			},
			{
				protocol: serviceWhatsApp,
				exclude:  "15551234567@s.whatsapp.net",
				sender:   bridge.UserInfo{Nick: "WhatsAppBot", Username: "+15551234567", User: "15551234567@s.whatsapp.net", Ident: "15551234567", Host: "whatsapp.net"},
			},
			{
				protocol: serviceSlack,
				exclude:  "deploy-bot",
				sender:   bridge.UserInfo{Nick: "DeployBot", Username: "deploy-bot", User: "U_DEPLOY", Host: "slack.com"},
			},
			{
				protocol: serviceMsTeams,
				exclude:  "8:orgid:abc-123",
				sender:   bridge.UserInfo{Nick: "TeamsBot", Username: "TeamsBot", User: "8:orgid:abc-123", Ident: "abc123", Host: "teams.microsoft.com"},
			},
			{
				protocol: serviceRocketChat,
				exclude:  "rc-noisy-bot",
				sender:   bridge.UserInfo{Nick: "RCBot", Username: "rc-noisy-bot", User: "rc-uid-1", Host: "rc.example"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.protocol, func(t *testing.T) {
				br := &replayTestBridge{
					protocol: tc.protocol,
					channels: []*bridge.ChannelInfo{{ID: "ch1", Name: "ops"}},
				}
				tomlCfg := fmt.Sprintf("[%s]\nLogExcludeUsers = [%q]\n", tc.protocol, tc.exclude)
				u, rc := newRecordingTestUserBridge(t, tomlCfg, br)
				u.setBridgeLocked(br)

				ch := u.Srv.Channel("ch1")

				err := ch.Join(u)
				if err != nil {
					t.Fatal(err)
				}

				_ = rc.take()

				logBuf := setupTraceLogBuffer(t)

				senderCopy := tc.sender
				ev := &bridge.ChannelMessageEvent{
					ChannelID:   "ch1",
					ChannelType: "O",
					Sender:      &senderCopy,
					Text:        "noisy message from " + tc.protocol,
					MessageID:   "msg-1",
				}
				u.handleChannelMessageEvent(br, 0, ev)

				assert.Contains(t, rc.take(), "noisy message from "+tc.protocol)
				assert.Empty(t, logBuf.String())

				// Non-excluded user on the same bridge is still logged.
				otherEv := &bridge.ChannelMessageEvent{
					ChannelID:   "ch1",
					ChannelType: "O",
					Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "chat.example"},
					Text:        "normal message from " + tc.protocol,
					MessageID:   "msg-2",
				}
				u.handleChannelMessageEvent(br, 0, otherEv)

				assert.Contains(t, rc.take(), "normal message from "+tc.protocol)
				assert.Contains(t, logBuf.String(), "normal message from "+tc.protocol)
			})
		}
	})
}

func TestLogExcludeChannelsOutboundAndEvents(t *testing.T) {
	t.Run("suppresses channel messages while keeping joins parts topics and system messages", func(t *testing.T) {
		br := &replayTestBridge{
			protocol: serviceMattermost,
			channels: []*bridge.ChannelInfo{{ID: "ch-flux", Name: "is-flux-notifications"}},
		}
		u, rc := newRecordingTestUserBridge(t, "[mattermost]\nLogExcludeChannels = [\"#is-flux-notifications\"]\n", br)
		u.setBridgeLocked(br)

		logBuf := setupTraceLogBuffer(t)

		// User PRIVMSG, NOTICE (@channel), server-time PRIVMSG, and &messages routed msg are suppressed.
		for _, msg := range []*irc.Message{
			{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.PRIVMSG,
				Params:   []string{"#is-flux-notifications"},
				Trailing: "noisy alert",
			},
			{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.NOTICE,
				Params:   []string{"#is-flux-notifications"},
				Trailing: "@channel noisy mention",
			},
			{
				Command:  "@time=2026-12-25T00:00:00.000Z :alice!u-alice@chat.example PRIVMSG",
				Params:   []string{"#IS-FLUX-NOTIFICATIONS"},
				Trailing: "server-time noisy alert",
			},
			{
				Prefix:   &irc.Prefix{Name: "alice/#is-flux-notifications", User: "alice/#is-flux-notifications", Host: "matterircd"},
				Command:  irc.PRIVMSG,
				Params:   []string{"&messages"},
				Trailing: "unjoined noisy alert",
			},
		} {
			err := u.Encode(msg)
			if err != nil {
				t.Fatal(err)
			}

			assert.Contains(t, rc.take(), msg.Trailing)
		}

		assert.Empty(t, logBuf.String())

		// JOIN, PART, TOPIC, and system messages (e.g. header/purpose changes) in the SAME channel MUST still log.
		for _, tc := range []struct {
			name string
			msg  *irc.Message
			want string
		}{
			{
				name: "JOIN",
				msg: &irc.Message{
					Prefix:  &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
					Command: irc.JOIN,
					Params:  []string{"#is-flux-notifications"},
				},
				want: "JOIN #is-flux-notifications",
			},
			{
				name: "PART",
				msg: &irc.Message{
					Prefix:  &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
					Command: irc.PART,
					Params:  []string{"#is-flux-notifications"},
				},
				want: "PART #is-flux-notifications",
			},
			{
				name: "TOPIC",
				msg: &irc.Message{
					Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
					Command:  irc.TOPIC,
					Params:   []string{"#is-flux-notifications"},
					Trailing: "new channel header",
				},
				want: "new channel header",
			},
			{
				name: "system message",
				msg: &irc.Message{
					Prefix:   &irc.Prefix{Name: systemUser, User: systemUser, Host: "matterircd"},
					Command:  irc.PRIVMSG,
					Params:   []string{"#is-flux-notifications"},
					Trailing: "alice updated the channel header",
				},
				want: "alice updated the channel header",
			},
			{
				name: "system message via &messages",
				msg: &irc.Message{
					Prefix:   &irc.Prefix{Name: "system/#is-flux-notifications", User: "system/#is-flux-notifications", Host: "matterircd"},
					Command:  irc.PRIVMSG,
					Params:   []string{"&messages"},
					Trailing: "alice updated the channel purpose",
				},
				want: "alice updated the channel purpose",
			},
		} {
			logBuf.Reset()

			err := u.Encode(tc.msg)
			if err != nil {
				t.Fatal(err)
			}

			_ = rc.take()

			assert.Contains(t, logBuf.String(), tc.want, tc.name)
		}

		// eventchan filtering suppresses non-system channel messages but keeps joins/parts/topics/system events.
		if srv, ok := u.Srv.(*server); ok {
			srv.u = u
		}

		brCfg := br.BridgeConfig()
		ch := u.Srv.ChannelWithName("ch-flux", "#is-flux-notifications")
		assert.NotNil(t, ch)
		assert.Equal(t, "#is-flux-notifications", ch.String())

		assert.True(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-flux",
				ChannelType: "O",
				Sender:      &bridge.UserInfo{Nick: "alice", User: "u-alice"},
				Text:        "noisy message",
			},
		}))
		assert.False(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-flux",
				ChannelType: "O",
				Sender:      &bridge.UserInfo{Nick: systemUser},
				Text:        "header changed",
			},
		}))
		assert.False(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-flux",
				ChannelType: "O",
				Event:       eventChannelPurpose,
				Sender:      &bridge.UserInfo{Nick: "alice", User: "u-alice"},
				Text:        "set purpose",
			},
		}))
		assert.False(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_add",
			Data: &bridge.ChannelAddEvent{ChannelID: "ch-flux"},
		}))
		assert.False(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_remove",
			Data: &bridge.ChannelRemoveEvent{ChannelID: "ch-flux"},
		}))
		assert.False(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
			Type: "channel_topic",
			Data: &bridge.ChannelTopicEvent{ChannelID: "ch-flux", Text: "new topic"},
		}))
	})

	t.Run("all nine bridges suppress messages when excluded by channel ID or name", func(t *testing.T) {
		cases := []struct {
			protocol  string
			channelID string
			ircName   string
			exclude   string
		}{
			{protocol: serviceMattermost, channelID: "mm-ch-1", ircName: "#is-flux-notifications", exclude: "#is-flux-notifications"},
			{protocol: serviceMatrix, channelID: "!flux:example.org", ircName: "#is-flux-notifications", exclude: "!flux:example.org"},
			{protocol: serviceGoogleChat, channelID: "spaces/AAAA", ircName: "#is-flux-notifications", exclude: "spaces/AAAA"},
			{protocol: serviceSignal, channelID: "sig-grp-1", ircName: "#is-flux-notifications", exclude: "sig-grp-1"},
			{protocol: serviceMastodon, channelID: "mastodon", ircName: "#mastodon", exclude: "#mastodon"},
			{protocol: serviceWhatsApp, channelID: "120363000@g.us", ircName: "#is-flux-notifications", exclude: "120363000@g.us"},
			{protocol: serviceSlack, channelID: "C012345", ircName: "#is-flux-notifications", exclude: "C012345"},
			{protocol: serviceMsTeams, channelID: "19:abc@thread.v2", ircName: "#is-flux-notifications", exclude: "19:abc@thread.v2"},
			{protocol: serviceRocketChat, channelID: "rc-room-1", ircName: "#is-flux-notifications", exclude: "is-flux-notifications"},
		}

		for _, tc := range cases {
			t.Run(tc.protocol, func(t *testing.T) {
				br := &replayTestBridge{
					protocol: tc.protocol,
					channels: []*bridge.ChannelInfo{{ID: tc.channelID, Name: strings.TrimPrefix(tc.ircName, "#")}},
				}
				tomlCfg := fmt.Sprintf("[%s]\nLogExcludeChannels = [%q]\n", tc.protocol, tc.exclude)
				u, rc := newRecordingTestUserBridge(t, tomlCfg, br)
				u.setBridgeLocked(br)

				if srv, ok := u.Srv.(*server); ok {
					srv.u = u
				}

				ch := u.Srv.ChannelWithName(tc.channelID, tc.ircName)
				assert.Equal(t, tc.ircName, ch.String())

				err := ch.Join(u)
				if err != nil {
					t.Fatal(err)
				}

				_ = rc.take()

				logBuf := setupTraceLogBuffer(t)

				// First message from alice: auto-join JOIN still logs (on non-Mastodon bridges),
				// while the message PRIVMSG itself is delivered and NOT logged.
				u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
					ChannelID:   tc.channelID,
					ChannelType: "O",
					Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "chat.example"},
					Text:        "noisy channel msg 1 on " + tc.protocol,
					MessageID:   "m1",
				})
				assert.Contains(t, rc.take(), "noisy channel msg 1 on "+tc.protocol)
				assert.NotContains(t, logBuf.String(), "PRIVMSG")
				assert.NotContains(t, logBuf.String(), "noisy channel msg 1")

				if tc.protocol != serviceMastodon {
					assert.Contains(t, logBuf.String(), "JOIN "+tc.ircName)
				}

				// Subsequent message from already-joined alice produces zero debug/trace log output.
				logBuf.Reset()
				u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
					ChannelID:   tc.channelID,
					ChannelType: "O",
					Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "chat.example"},
					Text:        "noisy channel msg 2 on " + tc.protocol,
					MessageID:   "m2",
				})
				assert.Contains(t, rc.take(), "noisy channel msg 2 on "+tc.protocol)
				assert.Empty(t, logBuf.String())

				// System message in the same excluded channel: delivered AND logged.
				u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
					ChannelID:   tc.channelID,
					ChannelType: "O",
					Sender:      &bridge.UserInfo{Nick: systemUser},
					Text:        "header updated on " + tc.protocol,
					MessageID:   "m3",
				})
				assert.Contains(t, rc.take(), "header updated on "+tc.protocol)
				assert.Contains(t, logBuf.String(), "header updated on "+tc.protocol)
			})
		}
	})
}

func setupTraceLogBuffer(t *testing.T) *bytes.Buffer {
	t.Helper()

	prevLogger := logger

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.TraceLevel)
	SetLogger(logrus.NewEntry(l))

	t.Cleanup(func() {
		SetLogger(prevLogger)
	})

	return &logBuf
}

func TestLogExcludeFederatedIdentIsolation(t *testing.T) {
	t.Run("matrix remote bots sharing localpart do not collide", func(t *testing.T) {
		br := &replayTestBridge{
			protocol: serviceMatrix,
			channels: []*bridge.ChannelInfo{{ID: "!room:example.org", Name: "ops"}},
		}
		u, rc := newRecordingTestUserBridge(t, "[matrix]\nLogExcludeUsers = [\"@ci-bot:spam.org\"]\n", br)
		u.setBridgeLocked(br)

		ch := u.Srv.Channel("!room:example.org")
		_ = ch.Join(u)
		_ = rc.take()

		logBuf := setupTraceLogBuffer(t)

		// Real Matrix createUser shape: User="~ci-bot/spam.org", Ident="ci-bot", Host="spam.org".
		spamBot := &bridge.UserInfo{
			Nick:     "ci-bot[spam.org]",
			Username: "ci-bot[spam.org]",
			User:     "~ci-bot/spam.org",
			Ident:    "ci-bot",
			Host:     "spam.org",
		}
		u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "!room:example.org",
			ChannelType: "P",
			Sender:      spamBot,
			Text:        "spam alert",
			MessageID:   "$m1",
		})
		assert.Contains(t, rc.take(), "spam alert")
		assert.Empty(t, logBuf.String())

		// Unrelated Matrix user on another homeserver with identical bare Ident="ci-bot" MUST log.
		corpBot := &bridge.UserInfo{
			Nick:     "ci-bot[corp.org]",
			Username: "ci-bot[corp.org]",
			User:     "~ci-bot/corp.org",
			Ident:    "ci-bot",
			Host:     "corp.org",
		}
		u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "!room:example.org",
			ChannelType: "P",
			Sender:      corpBot,
			Text:        "corp build green",
			MessageID:   "$m2",
		})
		assert.Contains(t, rc.take(), "corp build green")
		assert.Contains(t, logBuf.String(), "corp build green")
	})

	t.Run("mastodon remote bots sharing localpart do not collide", func(t *testing.T) {
		br := &replayTestBridge{
			protocol: serviceMastodon,
			channels: []*bridge.ChannelInfo{{ID: "mastodon", Name: "mastodon"}},
		}
		u, rc := newRecordingTestUserBridge(t, "[mastodon]\nLogExcludeUsers = [\"bot@botsin.space\"]\n", br)
		u.setBridgeLocked(br)

		ch := u.Srv.Channel("mastodon")
		_ = ch.Join(u)
		_ = rc.take()

		logBuf := setupTraceLogBuffer(t)

		u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "mastodon",
			ChannelType: "O",
			Sender:      &bridge.UserInfo{Nick: "bot|botsin.space", Username: "bot", User: "bot@botsin.space", Ident: "bot", Host: "botsin.space"},
			Text:        "excluded mastodon bot",
			MessageID:   "s1",
		})
		assert.Contains(t, rc.take(), "excluded mastodon bot")
		assert.Empty(t, logBuf.String())

		u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "mastodon",
			ChannelType: "O",
			Sender:      &bridge.UserInfo{Nick: "bot", Username: "bot", User: "bot@mastodon.social", Ident: "bot", Host: "mastodon.social"},
			Text:        "allowed local bot",
			MessageID:   "s2",
		})
		assert.Contains(t, rc.take(), "allowed local bot")
		assert.Contains(t, logBuf.String(), "allowed local bot")
	})

	t.Run("mastodon bare localpart exclusion does not suppress remote accounts", func(t *testing.T) {
		br := &replayTestBridge{
			protocol: serviceMastodon,
			channels: []*bridge.ChannelInfo{{ID: "mastodon", Name: "mastodon"}},
		}
		u, rc := newRecordingTestUserBridge(t, "[mastodon]\nLogExcludeUsers = [\"bot\"]\n", br)
		u.setBridgeLocked(br)

		ch := u.Srv.Channel("mastodon")
		_ = ch.Join(u)
		_ = rc.take()

		logBuf := setupTraceLogBuffer(t)

		// Remote account with bare Username="bot" MUST still log when only local "bot" is excluded.
		u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "mastodon",
			ChannelType: "O",
			Sender:      &bridge.UserInfo{Nick: "bot|botsin.space", Username: "bot", User: "bot@botsin.space", Ident: "bot", Host: "botsin.space"},
			Text:        "remote mastodon bot visible",
			MessageID:   "s3",
		})
		assert.Contains(t, rc.take(), "remote mastodon bot visible")
		assert.Contains(t, logBuf.String(), "remote mastodon bot visible")

		logBuf.Reset()

		// Local account with Nick="bot" IS suppressed.
		u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
			ChannelID:   "mastodon",
			ChannelType: "O",
			Sender:      &bridge.UserInfo{Nick: "bot", Username: "bot", User: "bot@mastodon.social", Ident: "bot", Host: "mastodon.social"},
			Text:        "local mastodon bot suppressed",
			MessageID:   "s4",
		})
		assert.Contains(t, rc.take(), "local mastodon bot suppressed")
		assert.Empty(t, logBuf.String())
	})
}

func TestLogExcludeReplayScrollbackAndPrefixContext(t *testing.T) {
	chInfo := &bridge.ChannelInfo{ID: "ch-flux-id", Name: "flux-alerts"}
	botSender := &bridge.UserInfo{Nick: "FluxBot", Username: "flux-bot", User: "u-flux-id", Ident: "flux-bot", Host: "chat.example"}

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{chInfo},
		isDMChannelName: func(channelName string) bool {
			return channelName == "dm-1"
		},
		getReplayEvents: func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{
				{
					Type: "channel_message",
					Data: &bridge.ChannelMessageEvent{
						ChannelID:   "ch-flux-id",
						ChannelType: "O",
						Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Ident: "alice", Host: "chat.example"},
						Text:        "replayed noise",
						MessageID:   "msg-r1",
						CreateAt:    time.Now().UnixMilli(),
					},
				},
			}
		},
	}

	u, rc := newRecordingTestUserBridge(t, `
[mattermost]
CollapseScrollback = true
PrefixContext = true
LogExcludeUsers = ["u-flux-id"]
LogExcludeChannels = ["ch-flux-id"]
`, br)
	u.setBridgeLocked(br)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	// CreateUsersFromInfo tracks ID-excluded users before any live message.
	created := u.CreateUsersFromInfo([]*bridge.UserInfo{botSender})
	assert.Len(t, created, 1)

	ch := u.Srv.ChannelWithName("ch-flux-id", "#flux-alerts")
	_ = ch.Join(u)
	_ = rc.take()

	logBuf := setupTraceLogBuffer(t)

	// Replay in an ID-excluded channel suppresses both prefixContext traces and replayed PRIVMSG logs.
	_, ok := u.replayHistoryEvents(t.Context(), br, chInfo, 1, "1m", false, false, 0)
	assert.True(t, ok)
	assert.Contains(t, rc.take(), "replayed noise")
	assert.NotContains(t, logBuf.String(), "prefixContext")
	assert.NotContains(t, logBuf.String(), "replayed noise")

	// Scrollback and search (/scrollback, /search) are user-initiated and MUST remain logged
	// even for excluded users and excluded channels.
	logBuf.Reset()
	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, &bridge.Event{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{
			ChannelID: "dm-1",
			Sender:    botSender,
			Text:      "scrollback dm visible",
			MessageID: "msg-dm1",
			CreateAt:  time.Now().UnixMilli(),
		},
	}, "alice", nil, false)
	assert.Contains(t, rc.take(), "scrollback dm visible")
	assert.Contains(t, logBuf.String(), "prefixContext")
	assert.Contains(t, logBuf.String(), "scrollback dm visible")

	logBuf.Reset()
	dispatchHistoricalEvent(u.sessionContext(), u, br, nil, &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID:   "ch-flux-id",
			ChannelType: "O",
			Sender:      botSender,
			Text:        "scrollback channel visible",
			MessageID:   "msg-ch1",
			CreateAt:    time.Now().UnixMilli(),
		},
	}, "", nil, false)
	assert.Contains(t, rc.take(), "scrollback channel visible")
	assert.Contains(t, logBuf.String(), "prefixContext")
	assert.Contains(t, logBuf.String(), "scrollback channel visible")

	// Server notices and local service bots MUST remain logged even if LogExcludeUsers matches their nick.
	u2, rc2 := newRecordingTestUserBridge(t, "[mattermost]\nLogExcludeUsers = [\"matterircd\", \"mattermost\", \"self-remote\"]\n", br)
	u2.setBridgeLocked(br)
	u2.setIdentity(&bridge.UserInfo{Nick: "my-irc-nick", Username: "self-remote", User: "u-me", Host: "chat.example"})

	logBuf = setupTraceLogBuffer(t)

	err := u2.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: "matterircd"},
		Command:  irc.NOTICE,
		Params:   []string{"my-irc-nick"},
		Trailing: "server notice visible",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc2.take(), "server notice visible")
	assert.Contains(t, logBuf.String(), "server notice visible")

	logBuf.Reset()

	err = u2.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: "mattermost", User: "mattermost", Host: serviceName},
		Command:  irc.PRIVMSG,
		Params:   []string{"my-irc-nick"},
		Trailing: "service reply visible",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc2.take(), "service reply visible")
	assert.Contains(t, logBuf.String(), "service reply visible")

	// Self-message excluded by remote Username (when IRC nick differs) is suppressed.
	logBuf.Reset()

	err = u2.Encode(&irc.Message{
		Prefix:   u2.Prefix(),
		Command:  irc.PRIVMSG,
		Params:   []string{"#ops"},
		Trailing: "self echo suppressed",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc2.take(), "self echo suppressed")
	assert.Empty(t, logBuf.String())
}

func TestLogExcludeReloadRenamesIRCv3AndHandlers(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("EnableTyping = true\n\n[mattermost]\nPrefixContext = true\nHideReactions = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	br := &replayTestBridge{
		protocol: serviceMattermost,
		cfg:      cfg,
		channels: []*bridge.ChannelInfo{{ID: "ch-ren", Name: "old-flux"}},
	}

	u := NewUserBridge(&nopNetConn{}, NewServer("test"), cfg, nil)
	u.Nick = "me"
	u.User = testBridgeUser
	rc := &recordNetConn{}
	u.Conn = newConn(rc)
	u.setBridgeLocked(br)
	u.Caps = map[string]bool{"message-tags": true}

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	// Create ghost and channel BEFORE reload adds LogExcludeUsers / LogExcludeChannels.
	bot := u.createUserFromInfo(&bridge.UserInfo{Nick: "old-bot", Username: "old-bot", User: "u-bot-1", Ident: "old-bot", Host: "chat.example"})
	ch := u.Srv.ChannelWithName("ch-ren", "#old-flux")
	_ = ch.Join(u)
	_ = ch.Join(bot)
	_ = rc.take()

	// Reload config mid-session adding user and channel exclusions.
	err = os.WriteFile(cfgPath, []byte("EnableTyping = true\n\n[mattermost]\nPrefixContext = true\nHideReactions = true\nLogExcludeUsers = [\"u-bot-1\"]\nLogExcludeChannels = [\"#old-flux\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = cfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	logBuf := setupTraceLogBuffer(t)

	// User rename after reload suppresses NICK log, evicts old-bot, and tracks new-bot.
	u.handleUserUpdateEvent(&bridge.UserUpdateEvent{
		User: &bridge.UserInfo{Nick: "new-bot", Username: "new-bot", User: "u-bot-1", Ident: "old-bot", Host: "chat.example"},
	})
	assert.Contains(t, rc.take(), "NICK new-bot")
	assert.Empty(t, logBuf.String())

	// ChannelTopicEvent on cached ghost after reload suppresses topic trace & outbound TOPIC.
	u.handleChannelTopicEvent(0, &bridge.ChannelTopicEvent{ChannelID: "ch-ren", UserID: "u-bot-1", Text: "bot topic"})
	assert.Contains(t, rc.take(), "bot topic")
	assert.Empty(t, logBuf.String())

	// Multi-tag +typing TAGMSG in excluded channel is suppressed (both trace and outbound wire).
	u.handleTyping(br, &bridge.TypingEvent{
		ChannelID:   "ch-ren",
		ChannelType: "O",
		ParentID:    "root-1",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Ident: "alice", Host: "chat.example"},
	})
	assert.Contains(t, rc.take(), "TAGMSG")
	assert.Empty(t, logBuf.String())

	// HideReactions in excluded channel suppresses debug log; FileEvent suppresses prefixContext and wire logs
	// while still logging alice's first auto-JOIN into the excluded channel.
	u.handleReactionEvent(br, 0, &bridge.ReactionAddEvent{
		ChannelID:   "ch-ren",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", User: "u-alice"},
		Reaction:    "+1",
	})
	assert.Empty(t, logBuf.String())

	u.handleFileEvent(br, 0, &bridge.FileEvent{
		ChannelID:   "ch-ren",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Ident: "alice", Host: "chat.example"},
		MessageID:   "fmsg-1",
		Files:       []*bridge.File{{Name: "a.txt", URL: "https://example.org/a.txt", Size: 1024}},
	})
	assert.Contains(t, logBuf.String(), "JOIN #old-flux")
	assert.NotContains(t, logBuf.String(), "prefixContext")
	assert.NotContains(t, logBuf.String(), "[file:")
	assert.NotContains(t, logBuf.String(), "https://example.org/a.txt")

	_ = rc.take()

	// IRCv3 server-originated NOTICE in excluded channel MUST stay logged!
	err = u.Encode(&irc.Message{
		Command:  "@time=2026-12-25T00:00:00.000Z :matterircd NOTICE",
		Params:   []string{"#old-flux"},
		Trailing: "server announcement",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, logBuf.String(), "server announcement")

	// Channel rename from #old-flux -> #new-flux evicts old exclusion when excluded by old name.
	logBuf.Reset()

	br.channels = []*bridge.ChannelInfo{{ID: "ch-ren", Name: "new-flux"}}
	u.handleChannelUpdateEvent(&bridge.ChannelUpdateEvent{ChannelID: "ch-ren", Name: "new-flux", DisplayName: "New Flux"})

	_ = rc.take()

	logBuf.Reset()
	u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-ren",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Ident: "alice", Host: "chat.example"},
		Text:        "after rename msg",
		MessageID:   "m-after-ren",
	})
	assert.Contains(t, logBuf.String(), "after rename msg")

	// ChannelAddEvent is excluded by LogExcludeUsers (all added excluded), NOT by LogExcludeChannels.
	brCfg := br.BridgeConfig()
	assert.True(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
		Type: "channel_add",
		Data: &bridge.ChannelAddEvent{
			ChannelID: "ch-ren",
			Added:     []*bridge.UserInfo{{Nick: "new-bot", User: "u-bot-1"}},
		},
	}))
	assert.False(t, u.isLogExcludedBridgeEvent(brCfg, &bridge.Event{
		Type: "channel_add",
		Data: &bridge.ChannelAddEvent{
			ChannelID: "ch-ren",
			Added:     []*bridge.UserInfo{{Nick: "new-bot", User: "u-bot-1"}, {Nick: "alice", User: "u-alice"}},
		},
	}))
}

func TestLogExcludeLiveLookupConcurrency(t *testing.T) {
	t.Parallel()

	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch-1", Name: "flux"}},
	}
	u, _ := newRecordingTestUserBridge(t, "[mattermost]\nLogExcludeUsers = [\"u-bot\"]\nLogExcludeChannels = [\"ch-1\"]\n", br)
	u.setBridgeLocked(br)

	ghost := u.createUserFromInfo(&bridge.UserInfo{Nick: "flux-bot", Username: "flux-bot", User: "u-bot", Ident: "flux-bot", Host: "chat.example"})
	_ = u.Srv.ChannelWithName("ch-1", "#flux")

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for i := range 100 {
				if i%2 == 0 {
					setGhostNick(u.Srv, ghost, "flux-bot")
				} else {
					setGhostNick(u.Srv, ghost, "flux-bot-2")
				}

				_ = u.isLogExcludedOutbound(&irc.Message{
					Prefix:   &irc.Prefix{Name: "flux-bot", User: "flux-bot", Host: "chat.example"},
					Command:  irc.PRIVMSG,
					Params:   []string{"#flux"},
					Trailing: "msg",
				})
			}
		})
	}

	wg.Wait()
}

type channelCheckerTestBridge struct {
	*replayTestBridge

	excludedIDs map[string]bool
}

func (b *channelCheckerTestBridge) IsLogExcludedChannelID(channelID string) bool {
	return b.excludedIDs[channelID]
}

type namedChannelTestBridge struct {
	*replayTestBridge

	names map[string]string
}

func (b *namedChannelTestBridge) GetChannelName(_ context.Context, channelID string) string {
	if name, ok := b.names[channelID]; ok {
		return name
	}

	return "#" + channelID
}

func TestLogExcludeFollowUpFixes(t *testing.T) {
	// 1. Joined channel whose IRC name differs from the configured exclusion alias (e.g. DisplayName / Space base)
	// must still consult logExcludedChannelChecker.IsLogExcludedChannelID for both event and outbound wire logs.
	baseBr := &replayTestBridge{
		protocol: serviceMatrix,
		channels: []*bridge.ChannelInfo{{ID: "!room-coll:example.org", Name: "eng/alerts-9999"}},
	}
	checkerBr := &channelCheckerTestBridge{
		replayTestBridge: baseBr,
		excludedIDs:      map[string]bool{"!room-coll:example.org": true},
	}

	u, rc := newRecordingTestUserBridge(t, "[matrix]\nLogExcludeUsers = [\"system\", \"Flux-Bot\", \"cached-bot\"]\nLogExcludeChannels = [\"#eng/alerts\"]\n", baseBr)
	u.setBridgeLocked(checkerBr)

	if srv, ok := u.Srv.(*server); ok {
		srv.u = u
	}

	joinedCh := u.Srv.ChannelWithName("!room-coll:example.org", "#eng/alerts-9999")
	_ = joinedCh.Join(u)
	_ = rc.take()

	logBuf := setupTraceLogBuffer(t)

	u.handleChannelMessageEvent(checkerBr, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "!room-coll:example.org",
		ChannelType: "P",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "~alice/example.org", Ident: "alice", Host: "example.org"},
		Text:        "joined checker msg",
		MessageID:   "$c1",
	})
	assert.Contains(t, rc.take(), "joined checker msg")
	assert.NotContains(t, logBuf.String(), "joined checker msg")

	// Direct outbound Encode on joined channel also consults logExcludedChannelChecker.
	logBuf.Reset()

	err := u.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#eng/alerts-9999"},
		Trailing: "direct joined checker msg",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc.take(), "direct joined checker msg")
	assert.Empty(t, logBuf.String())

	// &messages outbound Encode for a non-system user on a collision-renamed channel also consults checker.
	logBuf.Reset()

	err = u.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: "alice/#eng/alerts-9999", User: "alice/#eng/alerts-9999", Host: "matterircd"},
		Command:  irc.PRIVMSG,
		Params:   []string{"&messages"},
		Trailing: "unjoined checker msg",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc.take(), "unjoined checker msg")
	assert.Empty(t, logBuf.String())

	// Synthetic system sender stays logged even when "system" is in LogExcludeUsers (both direct and &messages).
	logBuf.Reset()
	u.handleChannelMessageEvent(checkerBr, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "!room-coll:example.org",
		ChannelType: "P",
		Sender:      &bridge.UserInfo{Nick: systemUser},
		Text:        "system header notice",
		MessageID:   "$c2",
	})
	assert.Contains(t, rc.take(), "system header notice")
	assert.Contains(t, logBuf.String(), "system header notice")

	logBuf.Reset()

	err = u.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: "system/#eng/alerts-9999", User: "system/#eng/alerts-9999", Host: "matterircd"},
		Command:  irc.PRIVMSG,
		Params:   []string{"&messages"},
		Trailing: "unjoined system notice",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, logBuf.String(), "unjoined system notice")

	// Real remote user named "system" (non-empty User ID) IS excluded when "system" is in LogExcludeUsers.
	logBuf.Reset()
	u.handleChannelMessageEvent(checkerBr, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "!room-coll:example.org",
		ChannelType: "P",
		Sender:      &bridge.UserInfo{Nick: systemUser, User: "~system/example.org", Ident: "system", Host: "example.org"},
		Text:        "real system user msg",
		MessageID:   "$c3",
	})
	assert.Contains(t, rc.take(), "real system user msg")
	assert.NotContains(t, logBuf.String(), "real system user msg")

	// 2. Encode(nil) and mixed-batch Encode(excluded, visible) do not panic and selectively suppress.
	logBuf.Reset()

	err = u.Encode(nil)
	if err != nil {
		t.Fatal(err)
	}

	err = u.Encode(
		&irc.Message{
			Prefix:   &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"},
			Command:  irc.PRIVMSG,
			Params:   []string{"#eng/alerts-9999"},
			Trailing: "batch suppressed",
		},
		&irc.Message{
			Prefix:   &irc.Prefix{Name: "alice", User: "alice", Host: "example.org"},
			Command:  irc.PRIVMSG,
			Params:   []string{"#other"},
			Trailing: "batch visible",
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	assert.NotContains(t, logBuf.String(), "batch suppressed")
	assert.Contains(t, logBuf.String(), "batch visible")

	// 3. Cached ghost fallback in isLogExcludedSenderFor when DM carries partial UserInfo.
	_ = u.createUserFromInfo(&bridge.UserInfo{Nick: "cached-bot", Username: "cached-bot", User: "u-cached-bot", Ident: "cached-bot", Host: "example.org"})

	logBuf.Reset()
	u.handleDirectMessageEvent(checkerBr, 0, &bridge.DirectMessageEvent{
		ChannelID: "dm-cached-bot",
		Sender:    &bridge.UserInfo{Nick: "renamed-partial", User: "u-cached-bot"},
		Text:      "partial ghost dm",
		MessageID: "dm1",
	})
	assert.Contains(t, rc.take(), "partial ghost dm")
	assert.NotContains(t, logBuf.String(), "partial ghost dm")

	// 4. Event-level helper handles sanitized nick, ChannelInviteEvent, ChannelAddEvent, UserUpdateEvent,
	// service sender exemption, and typed-nil payloads safely.
	brCfg := checkerBr.BridgeConfig()
	assert.False(t, u.isLogExcludedSenderFor(checkerBr, brCfg, &bridge.UserInfo{Nick: "Flux-Bot", User: "flux", Host: serviceName}, "Flux-Bot", nil))
	assert.True(t, u.isLogExcludedBridgeEventFor(checkerBr, brCfg, &bridge.Event{
		Type: "channel_invite",
		Data: &bridge.ChannelInviteEvent{Inviter: &bridge.UserInfo{Nick: "Flux Bot", User: "u-flux"}},
	}))
	assert.True(t, u.isLogExcludedBridgeEventFor(checkerBr, brCfg, &bridge.Event{
		Type: "channel_add",
		Data: &bridge.ChannelAddEvent{Added: []*bridge.UserInfo{{Nick: "Flux Bot", User: "u-flux"}}},
	}))
	assert.True(t, u.isLogExcludedBridgeEventFor(checkerBr, brCfg, &bridge.Event{
		Type: "user_updated",
		Data: &bridge.UserUpdateEvent{User: &bridge.UserInfo{Nick: "Flux Bot", User: "u-flux"}},
	}))

	for _, nilData := range []any{
		(*bridge.ChannelMessageEvent)(nil),
		(*bridge.DirectMessageEvent)(nil),
		(*bridge.ChannelInviteEvent)(nil),
		(*bridge.FileEvent)(nil),
		(*bridge.ReactionAddEvent)(nil),
		(*bridge.ReactionRemoveEvent)(nil),
		(*bridge.TypingEvent)(nil),
		(*bridge.ChannelAddEvent)(nil),
		(*bridge.ChannelRemoveEvent)(nil),
		(*bridge.UserUpdateEvent)(nil),
		(*bridge.StatusChangeEvent)(nil),
		(*bridge.ChannelTopicEvent)(nil),
	} {
		assert.False(t, u.isLogExcludedBridgeEventFor(checkerBr, brCfg, &bridge.Event{Data: nilData}))
	}

	// 5. updateProfileFromInfo refreshes u.Username.
	u.updateProfileFromInfo(&bridge.UserInfo{Username: "new-username"})
	assert.Equal(t, "new-username", u.getUsername())

	// 6. ShowOnlyJoined=true drops unjoined channel messages before tracing handleChannelMessageEvent,
	// and unjoined &messages files (ShowOnlyJoined=false) suppress prefixContext and wire logs.
	fileBaseBr := &replayTestBridge{
		protocol: serviceRocketChat,
		channels: []*bridge.ChannelInfo{{ID: "rc-noisy", Name: "noisy-files"}},
	}
	fileBr := &namedChannelTestBridge{
		replayTestBridge: fileBaseBr,
		names:            map[string]string{"rc-noisy": "#noisy-files"},
	}
	u2, rc2 := newRecordingTestUserBridge(t, "[rocketchat]\nJoinExclude = [\".*\"]\nPrefixContext = true\nLogExcludeChannels = [\"#noisy-files\"]\n", fileBaseBr)
	u2.setBridgeLocked(fileBr)

	if srv, ok := u2.Srv.(*server); ok {
		srv.u = u2
	}

	logBuf = setupTraceLogBuffer(t)

	u2.handleFileEvent(fileBr, 0, &bridge.FileEvent{
		ChannelID:   "rc-noisy",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Ident: "alice", Host: "rc.example"},
		MessageID:   "rf1",
		Files:       []*bridge.File{{Name: "report.log", URL: "https://rc.example/report.log", Size: 2048}},
	})

	wireOut := rc2.take()
	assert.Contains(t, wireOut, "&messages")
	assert.Contains(t, wireOut, "report.log")
	assert.NotContains(t, logBuf.String(), "prefixContext")
	assert.NotContains(t, logBuf.String(), "report.log")

	u3, rc3 := newRecordingTestUserBridge(t, "[rocketchat]\nShowOnlyJoined = true\nJoinExclude = [\".*\"]\nLogExcludeChannels = [\"#noisy-files\"]\n", fileBaseBr)
	u3.setBridgeLocked(fileBr)

	if srv, ok := u3.Srv.(*server); ok {
		srv.u = u3
	}

	logBuf = setupTraceLogBuffer(t)

	u3.handleChannelMessageEvent(fileBr, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "rc-noisy",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Ident: "alice", Host: "rc.example"},
		Text:        "dropped unjoined msg",
		MessageID:   "rm1",
	})
	assert.NotContains(t, rc3.take(), "dropped unjoined msg")
	assert.NotContains(t, logBuf.String(), "in handleChannelMessageEvent")

	// 7. LogExcludeUsers matches ident@host when UserInfo.Ident is empty (defaulting to User)
	// and Matrix @ident:host outbound prefixes even when the ghost is not in u.Srv.
	slackBr := &replayTestBridge{protocol: serviceSlack}
	uSlack, _ := newRecordingTestUserBridge(t, "[slack]\nLogExcludeUsers = [\"U12345678@slack.com\"]\n", slackBr)
	assert.True(t, uSlack.isLogExcludedSenderFor(slackBr, slackBr.BridgeConfig(), &bridge.UserInfo{
		Nick: "ci-bot", User: "U12345678", Host: "slack.com",
	}, "ci-bot", nil))

	mxBr := &replayTestBridge{protocol: serviceMatrix}
	uMx, _ := newRecordingTestUserBridge(t, "[matrix]\nLogExcludeUsers = [\"@ci-bot:spam.org\"]\n", mxBr)
	assert.True(t, uMx.isLogExcludedOutbound(&irc.Message{
		Prefix:   &irc.Prefix{Name: "unindexed-ghost", User: "ci-bot", Host: "spam.org"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#ops"},
		Trailing: "hello",
	}))
}

func TestCmdWhoAndWhoisSanitizeLeadingColonMiddleParams(t *testing.T) {
	srv := ServerConfig{Name: "matterircd"}.Server()
	rc := &recordNetConn{}
	u := NewUserNet(rc)
	u.UserInfo = &bridge.UserInfo{Nick: "me", User: "me", Ident: ":badident", Host: "::1", Real: "Me"}
	srv.Add(u)

	err := CmdWhois(srv, u, &irc.Message{Command: irc.WHOIS, Params: []string{"me"}})
	if err != nil {
		t.Fatal(err)
	}

	whoisLines := strings.Split(strings.TrimSpace(rc.take()), "\r\n")
	assert.NotEmpty(t, whoisLines)

	parsedWhois := irc.ParseMessage(whoisLines[0])
	assert.NotNil(t, parsedWhois)
	assert.Equal(t, irc.RPL_WHOISUSER, parsedWhois.Command)
	assert.Equal(t, []string{"me", "me", "_badident", "0::1", "*"}, parsedWhois.Params)
	assert.Equal(t, "Me", parsedWhois.Trailing)

	ch := srv.Channel("#ops")
	_ = ch.Join(u)

	rc.take()

	err = CmdWho(srv, u, &irc.Message{Command: irc.WHO, Params: []string{"#ops"}})
	if err != nil {
		t.Fatal(err)
	}

	whoLines := strings.Split(strings.TrimSpace(rc.take()), "\r\n")
	assert.NotEmpty(t, whoLines)

	parsedWho := irc.ParseMessage(whoLines[0])
	assert.NotNil(t, parsedWho)
	assert.Equal(t, irc.RPL_WHOREPLY, parsedWho.Command)
	assert.Equal(t, []string{"me", "#ops", "_badident", "0::1", "*", "me", "H"}, parsedWho.Params)
	assert.Equal(t, "0 Me", parsedWho.Trailing)
}

func TestFormatFileDownloadFormatting(t *testing.T) {
	t.Parallel()

	t.Run("label text and message variants", func(t *testing.T) {
		defaultFC := &config.FormatterConfig{MarkdownLinkText: "\x1f"}
		unicodeFC := &config.FormatterConfig{MarkdownLinkText: "\x1f", Unicode: true}
		coloredFC := &config.FormatterConfig{MarkdownLinkText: "\x0312", MarkdownLinkURL: "\x0314"}
		coloredUnicodeFC := &config.FormatterConfig{MarkdownLinkText: "\x0312", MarkdownLinkURL: "\x0314", Unicode: true}
		plainFC := &config.FormatterConfig{}

		assert.Empty(t, formatFileDownloadLabel(nil, false))
		assert.Empty(t, formatFileDownloadLabel(nil, true))
		assert.Empty(t, formatFileDownloadText(nil))
		assert.Empty(t, formatFileDownloadMessage(nil, defaultFC))

		fileWithSize := &bridge.File{Name: "report.txt", URL: "https://example.com/report.txt", Size: 12 * 1024}
		assert.Equal(t, "[file: report.txt, 12 KBytes]", formatFileDownloadLabel(fileWithSize, false))
		assert.Equal(t, "[📥file: report.txt, 12 KBytes]", formatFileDownloadLabel(fileWithSize, true))
		assert.Equal(t, "[file: report.txt, 12 KBytes] (https://example.com/report.txt)", formatFileDownloadText(fileWithSize))
		assert.Equal(t, "\x1f[file: report.txt, 12 KBytes]\x1f\u00a0(https://example.com/report.txt)", formatFileDownloadMessage(fileWithSize, defaultFC))
		assert.Equal(t, "\x1f[📥file: report.txt, 12 KBytes]\x1f\u00a0(https://example.com/report.txt)", formatFileDownloadMessage(fileWithSize, unicodeFC))
		assert.Equal(t, "\x0312[file: report.txt, 12 KBytes]\x03\u00a0\x0312(\x03\x0314https://example.com/report.txt\x03\x0312)\x03", formatFileDownloadMessage(fileWithSize, coloredFC))
		assert.Equal(t, "\x0312[📥file: report.txt, 12 KBytes]\x03\u00a0\x0312(\x03\x0314https://example.com/report.txt\x03\x0312)\x03", formatFileDownloadMessage(fileWithSize, coloredUnicodeFC))
		assert.Equal(t, "[file: report.txt, 12 KBytes]\u00a0(https://example.com/report.txt)", formatFileDownloadMessage(fileWithSize, plainFC))
		assert.Equal(t, "[file: report.txt, 12 KBytes]\u00a0(https://example.com/report.txt)", formatFileDownloadMessage(fileWithSize, nil))

		fileWithMime := &bridge.File{Name: "MMh6kVFu.png", MimeType: "IMAGE/PNG", Width: 1536, Height: 2040, URL: "https://example.com/MMh6kVFu.png", Size: 43 * 1024}
		assert.Equal(t, "[file: MMh6kVFu.png, image/png, 1536x2040, 43 KBytes]", formatFileDownloadLabel(fileWithMime, false))
		assert.Equal(t, "[📥file: MMh6kVFu.png, image/png, 1536×2040, 43 KBytes]", formatFileDownloadLabel(fileWithMime, true))
		assert.Equal(t, "[file: MMh6kVFu.png, image/png, 1536x2040, 43 KBytes] (https://example.com/MMh6kVFu.png)", formatFileDownloadText(fileWithMime))
		assert.Equal(t, "\x1f[📥file: MMh6kVFu.png, image/png, 1536×2040, 43 KBytes]\x1f\u00a0(https://example.com/MMh6kVFu.png)", formatFileDownloadMessage(fileWithMime, unicodeFC))

		smallFile := &bridge.File{Name: "tiny.bin", URL: "https://example.com/tiny.bin", Size: 512}
		assert.Equal(t, "[file: tiny.bin, 1 KBytes]", formatFileDownloadLabel(smallFile, false))
		assert.Equal(t, "[📥file: tiny.bin, 1 KBytes]", formatFileDownloadLabel(smallFile, true))

		unknownSizeFile := &bridge.File{Name: "notes.md", URL: "https://example.com/notes.md"}
		assert.Equal(t, "[file: notes.md]", formatFileDownloadLabel(unknownSizeFile, false))
		assert.Equal(t, "[📥file: notes.md]", formatFileDownloadLabel(unknownSizeFile, true))
		assert.Equal(t, "[file: notes.md] (https://example.com/notes.md)", formatFileDownloadText(unknownSizeFile))
		assert.Equal(t, "\x1f[file: notes.md]\x1f\u00a0(https://example.com/notes.md)", formatFileDownloadMessage(unknownSizeFile, defaultFC))
		assert.Equal(t, "\x1f[📥file: notes.md]\x1f\u00a0(https://example.com/notes.md)", formatFileDownloadMessage(unknownSizeFile, unicodeFC))

		unnamedSizedFile := &bridge.File{URL: "https://example.com/blob", Size: 4096}
		assert.Equal(t, "[file: 4 KBytes]", formatFileDownloadLabel(unnamedSizedFile, false))
		assert.Equal(t, "[📥file: 4 KBytes]", formatFileDownloadLabel(unnamedSizedFile, true))
		assert.Equal(t, "\x1f[file: 4 KBytes]\x1f\u00a0(https://example.com/blob)", formatFileDownloadMessage(unnamedSizedFile, defaultFC))
		assert.Equal(t, "\x1f[📥file: 4 KBytes]\x1f\u00a0(https://example.com/blob)", formatFileDownloadMessage(unnamedSizedFile, unicodeFC))

		unnamedMimeFile := &bridge.File{MimeType: "image/jpeg", URL: "https://example.com/img", Size: 72 * 1024}
		assert.Equal(t, "[📥file: image/jpeg, 72 KBytes]", formatFileDownloadLabel(unnamedMimeFile, true))

		unnamedUnsizedFile := &bridge.File{URL: "https://example.com/blob"}
		assert.Equal(t, "[file]", formatFileDownloadLabel(unnamedUnsizedFile, false))
		assert.Equal(t, "[📥file]", formatFileDownloadLabel(unnamedUnsizedFile, true))
		assert.Equal(t, "\x1f[file]\x1f\u00a0(https://example.com/blob)", formatFileDownloadMessage(unnamedUnsizedFile, defaultFC))
		assert.Equal(t, "\x1f[📥file]\x1f\u00a0(https://example.com/blob)", formatFileDownloadMessage(unnamedUnsizedFile, unicodeFC))

		noURLFile := &bridge.File{Name: "offline.pdf", MimeType: "application/pdf", Size: 2048}
		assert.Equal(t, "[file: offline.pdf, application/pdf, 2 KBytes]", formatFileDownloadText(noURLFile))
		assert.Equal(t, "\x1f[file: offline.pdf, application/pdf, 2 KBytes]\x1f", formatFileDownloadMessage(noURLFile, defaultFC))
		assert.Equal(t, "\x1f[📥file: offline.pdf, application/pdf, 2 KBytes]\x1f", formatFileDownloadMessage(noURLFile, unicodeFC))

		encryptedFile := &bridge.File{Name: "secret.pdf \x1d(🔒encrypted)\x1d", MimeType: "application/pdf", URL: "https://matrix.example/m", Size: 2048}
		assert.Equal(t, "\x1f[file: secret.pdf \x1d(🔒encrypted)\x1d, application/pdf, 2 KBytes]\x1f\u00a0(https://matrix.example/m)", formatFileDownloadMessage(encryptedFile, defaultFC))
		assert.Equal(t, "\x0312[📥file: secret.pdf \x1d(🔒encrypted)\x1d, application/pdf, 2 KBytes]\x03\u00a0\x0312(\x03\x0314https://matrix.example/m\x03\x0312)\x03", formatFileDownloadMessage(encryptedFile, coloredUnicodeFC))
	})

	t.Run("live FileEvent, replay, and scrollback honor MarkdownLinkText, MarkdownLinkURL, and Unicode", func(t *testing.T) {
		tomlCfg := `[mattermost]
MarkdownLinkText = '\x0312'
MarkdownLinkURL = '\x0314'
Unicode = true
`
		base := &replayTestBridge{protocol: serviceMattermost}
		br := &formatterTestBridge{replayTestBridge: base}

		u, rc := newRecordingTestUserBridge(t, tomlCfg, base)
		u.setBridgeLocked(br)
		br.cfg = u.cfg

		if srv, ok := u.Srv.(*server); ok {
			srv.u = u
		}

		ch := u.Srv.Channel("ch-files")

		err := ch.Join(u)
		if err != nil {
			t.Fatal(err)
		}

		rc.take()

		alice := &bridge.UserInfo{Nick: "alice", User: "u-alice", Ident: "alice", Host: "mm.example"}
		file := &bridge.File{Name: "report.txt", MimeType: "text/plain", URL: "https://example.com/report.txt", Size: 12 * 1024}
		want := "\x0312[📥file: report.txt, text/plain, 12 KBytes]\x03\u00a0\x0312(\x03\x0314https://example.com/report.txt\x03\x0312)\x03"

		// 1. Live FileEvent
		assert.True(t, u.handleFileEvent(br, 0, &bridge.FileEvent{
			ChannelID:   "ch-files",
			ChannelType: "O",
			Sender:      alice,
			MessageID:   "m-live",
			Files:       []*bridge.File{file},
		}))
		assert.Contains(t, rc.take(), "PRIVMSG "+ch.String()+" :"+want+"\r\n")

		// 2. Replay
		base.getReplayEvents = func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{{
				Data: &bridge.ChannelMessageEvent{
					ChannelID:   "ch-files",
					ChannelType: "O",
					Sender:      alice,
					MessageID:   "m-replay",
					CreateAt:    1700000000000,
					Files:       []*bridge.File{file},
				},
			}}
		}

		_, ok := u.replayHistoryEvents(t.Context(), br, &bridge.ChannelInfo{ID: "ch-files", Name: ch.String()}, 1, "test", false, false, 0)
		assert.True(t, ok)
		assert.Contains(t, rc.take(), want+"\r\n")

		// 3. Scrollback (also verifies nil file entries are skipped safely)
		scrollEv := &bridge.Event{
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-files",
				ChannelType: "O",
				Sender:      alice,
				MessageID:   "m-scroll",
				CreateAt:    1700000000000,
				Files:       []*bridge.File{nil, file},
			},
		}
		dispatchHistoricalEvent(u.sessionContext(), u, br, u, scrollEv, "", nil, false)
		assert.Contains(t, rc.take(), want+"\r\n")
	})

	t.Run("sparse nil file entries preserve PrefixContext and SuffixContext in replay and scrollback", func(t *testing.T) {
		alice := &bridge.UserInfo{Nick: "alice", User: "u-alice", Ident: "alice", Host: "mm.example"}
		file := &bridge.File{Name: "report.txt", URL: "https://example.com/report.txt", Size: 1024}

		// PrefixContext with leading nil entry in file-only event.
		baseP := &replayTestBridge{protocol: serviceMattermost}
		brP := &formatterTestBridge{replayTestBridge: baseP}

		uP, rcP := newRecordingTestUserBridge(t, "[mattermost]\nPrefixContext = true\n", baseP)
		uP.setBridgeLocked(brP)
		brP.cfg = uP.cfg

		if srv, ok := uP.Srv.(*server); ok {
			srv.u = uP
		}

		chP := uP.Srv.Channel("ch-prefix")

		err := chP.Join(uP)
		if err != nil {
			t.Fatal(err)
		}

		rcP.take()

		prefixEv := &bridge.Event{
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-prefix",
				ChannelType: "O",
				Sender:      alice,
				MessageID:   "m-sparse-prefix",
				CreateAt:    1700000000000,
				Files:       []*bridge.File{nil, file},
			},
		}
		baseP.getReplayEvents = func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{prefixEv}
		}

		_, ok := uP.replayHistoryEvents(t.Context(), brP, &bridge.ChannelInfo{ID: "ch-prefix", Name: chP.String()}, 1, "test", false, false, 0)
		assert.True(t, ok)
		assert.Contains(t, rcP.take(), "[@@m-sparse-prefix]")

		dispatchHistoricalEvent(uP.sessionContext(), uP, brP, uP, prefixEv, "", nil, false)
		assert.Contains(t, rcP.take(), "[@@m-sparse-prefix]")

		// SuffixContext with trailing nil entry in file-only event and all-nil files on text event.
		baseS := &replayTestBridge{protocol: serviceMattermost}
		brS := &formatterTestBridge{replayTestBridge: baseS}

		uS, rcS := newRecordingTestUserBridge(t, "[mattermost]\nSuffixContext = true\n", baseS)
		uS.setBridgeLocked(brS)
		brS.cfg = uS.cfg

		if srv, ok := uS.Srv.(*server); ok {
			srv.u = uS
		}

		chS := uS.Srv.Channel("ch-suffix")

		err = chS.Join(uS)
		if err != nil {
			t.Fatal(err)
		}

		rcS.take()

		suffixFileEv := &bridge.Event{
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-suffix",
				ChannelType: "O",
				Sender:      alice,
				MessageID:   "m-sparse-suffix",
				CreateAt:    1700000000000,
				Files:       []*bridge.File{file, nil},
			},
		}
		suffixTextEv := &bridge.Event{
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-suffix",
				ChannelType: "O",
				Sender:      alice,
				Text:        "caption only",
				MessageID:   "m-text-nilfile",
				CreateAt:    1700000001000,
				Files:       []*bridge.File{nil},
			},
		}
		baseS.getReplayEvents = func(_ context.Context, _ string, _ int64) []*bridge.Event {
			return []*bridge.Event{suffixFileEv, suffixTextEv}
		}

		_, ok = uS.replayHistoryEvents(t.Context(), brS, &bridge.ChannelInfo{ID: "ch-suffix", Name: chS.String()}, 1, "test", false, false, 0)
		assert.True(t, ok)

		replayOut := rcS.take()
		assert.Contains(t, replayOut, "[@@m-sparse-suffix]")
		assert.Contains(t, replayOut, "[@@m-text-nilfile]")

		dispatchHistoricalEvent(uS.sessionContext(), uS, brS, uS, suffixFileEv, "", nil, false)
		assert.Contains(t, rcS.take(), "[@@m-sparse-suffix]")

		dispatchHistoricalEvent(uS.sessionContext(), uS, brS, uS, suffixTextEv, "", nil, false)
		assert.Contains(t, rcS.take(), "[@@m-text-nilfile]")
	})
}

func TestStopSyncWorkersWaitsForWaitForLoginReadyFor(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMastodon}
	u, _ := newTestUserBridge(t, "", br)

	u.clearLoginReady()

	u.eventLoopMutex.Lock()
	u.setBridgeLocked(nil)
	u.beginBridgeSessionLocked()
	bridgeGen := u.bridgeSessionGen
	u.eventLoopMutex.Unlock()

	waitDone := make(chan bool, 1)

	go func() {
		_, ok := u.waitForLoginReadyFor(bridgeGen)
		waitDone <- ok
	}()

	// Wait until waitForLoginReadyFor has entered the wait loop and registered on u.sessionWg.
	assert.Eventually(t, func() bool {
		u.eventLoopMutex.Lock()
		waiting := u.loginReadyCh != nil
		u.eventLoopMutex.Unlock()

		return waiting
	}, time.Second, time.Millisecond)

	// stopSyncWorkers must wait for waitForLoginReadyFor to exit before returning,
	// so concurrent logger replacement afterwards is race-free.
	u.stopSyncWorkers()

	l := logrus.New()
	l.SetOutput(io.Discard)
	SetLogger(logrus.NewEntry(l))

	select {
	case ok := <-waitDone:
		assert.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("waitForLoginReadyFor did not exit after stopSyncWorkers")
	}
}
