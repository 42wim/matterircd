package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matterclient"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

const testChannelID = "#test"

func newTestMattermost(t *testing.T) *Mattermost {
	t.Helper()

	loggerOnce.Do(func() {
		logger = logrus.NewEntry(logrus.New())
	})

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	return &Mattermost{
		mc: &matterclient.Client{
			User:  &model.User{Id: "me-id", Username: "testuser", Nickname: "testuser"},
			Users: &matterclient.UsersCache{},
		},
		cfg: cfg,
	}
}

func newTestPost(id string, createAt int64) *model.Post {
	return &model.Post{
		Id:        id,
		ChannelId: testChannelID,
		UserId:    "user1",
		CreateAt:  createAt,
		Message:   "msg-" + id,
	}
}

func testMessageIDs(events []*bridge.Event) []string {
	ids := make([]string, 0, len(events))
	for _, ev := range events {
		data, ok := ev.Data.(*bridge.ChannelMessageEvent)
		if ok {
			ids = append(ids, data.MessageID)
		}
	}

	return ids
}

func TestPostListToEventsThreadRootReordering(t *testing.T) {
	m := newTestMattermost(t)

	const rootID = "root"

	postList := &model.PostList{
		// Mattermost API can place a thread root post at index 0 even when older.
		Order: []string{rootID, "p3", "p2"},
		Posts: map[string]*model.Post{
			rootID: newTestPost(rootID, 100),
			"p2":   newTestPost("p2", 200),
			"p3":   newTestPost("p3", 300),
		},
	}

	events := m.postListToEvents(context.Background(), postList, "replay", 50)
	assert.Equal(t, []string{rootID, "p2", "p3"}, testMessageIDs(events))
}

func TestPostListToEventsStableOnCreateAtTies(t *testing.T) {
	m := newTestMattermost(t)

	const count = 20

	order := make([]string, 0, count)
	posts := make(map[string]*model.Post, count)
	want := make([]string, 0, count)

	// Order is newest-first; slices.Backward processes from the tail forward.
	for i := count - 1; i >= 0; i-- {
		id := fmt.Sprintf("p%02d", i)
		order = append(order, id)
		posts[id] = newTestPost(id, 500)
	}

	for i := range count {
		want = append(want, fmt.Sprintf("p%02d", i))
	}

	postList := &model.PostList{
		Order: order,
		Posts: posts,
	}

	events := m.postListToEvents(context.Background(), postList, "scrollback", 0)
	assert.Equal(t, want, testMessageIDs(events))
}

func TestPostListToEventsNilAndMissingPosts(t *testing.T) {
	m := newTestMattermost(t)

	const (
		id100 = "p100"
		id200 = "p200"
		id300 = "p300"
	)

	postList := &model.PostList{
		Order: []string{id100, "missing", "explicit_nil", id300, id200},
		Posts: map[string]*model.Post{
			id100:          newTestPost(id100, 100),
			"explicit_nil": nil,
			id200:          newTestPost(id200, 200),
			id300:          newTestPost(id300, 300),
		},
	}

	events := m.postListToEvents(context.Background(), postList, "replay", 50)
	assert.Equal(t, []string{id100, id200, id300}, testMessageIDs(events))

	var typedNil *model.PostList
	assert.Nil(t, m.postListToEvents(context.Background(), typedNil, "replay", 0))
	assert.Nil(t, m.postListToEvents(context.Background(), nil, "replay", 0))
	assert.Empty(t, m.postListToEvents(context.Background(), &model.PostList{Order: []string{"missing"}}, "replay", 0))
}

func TestChannelOrdererPreservesPerChannelOrderAndCleansUp(t *testing.T) {
	var o channelOrderer

	ctx := context.Background()
	done := make(chan struct{})

	var emitted []string

	emit := func(_ context.Context, ev *bridge.Event) {
		emitted = append(emitted, ev.Type)
	}

	assert.Nil(t, o.acquire("", done, emit))

	t1 := o.acquire("chA", done, emit)
	t2 := o.acquire("chA", done, emit)
	t3 := o.acquire("chA", done, emit)
	tB := o.acquire("chB", done, emit)

	// Independent channel commits immediately without waiting on chA.
	tB.commit(ctx, &bridge.Event{Type: "B1"})
	assert.Equal(t, []string{"B1"}, emitted)

	// Later chA turns commit without blocking the worker, but do not emit before t1.
	t3.commit(ctx, &bridge.Event{Type: "A3"})
	t2.cancel()
	assert.Equal(t, []string{"B1"}, emitted)

	// Completing t1 drains t1 and the parked t3 in FIFO order.
	t1.commit(ctx, &bridge.Event{Type: "A1"})
	assert.Equal(t, []string{"B1", "A1", "A3"}, emitted)

	o.mu.Lock()
	assert.Empty(t, o.channels)
	o.mu.Unlock()
}

func TestChannelOrdererUnlinksSkippedTurnsWithoutRetainingQueueEntries(t *testing.T) {
	var o channelOrderer

	ctx := context.Background()
	done := make(chan struct{})

	var emitted []string

	emit := func(_ context.Context, ev *bridge.Event) {
		emitted = append(emitted, ev.Type)
	}

	head := o.acquire("chA", done, emit)

	// Simulate a stream of skipped/malformed posts behind an unfinished predecessor.
	for range 500 {
		skipped := o.acquire("chA", done, emit)
		skipped.cancel()
	}

	o.mu.Lock()
	q := o.channels["chA"]
	assert.NotNil(t, q)
	assert.Equal(t, head, q.head)
	assert.Equal(t, head, q.tail)
	assert.Equal(t, 0, q.readyCount)
	o.mu.Unlock()

	head.commit(ctx, &bridge.Event{Type: "head"})
	assert.Equal(t, []string{"head"}, emitted)

	o.mu.Lock()
	assert.Empty(t, o.channels)
	o.mu.Unlock()
}

func TestChannelOrdererCancelAndDoneDiscardEventsAndCleanUp(t *testing.T) {
	var o channelOrderer

	done := make(chan struct{})

	var emitted []string

	emit := func(_ context.Context, ev *bridge.Event) {
		emitted = append(emitted, ev.Type)
	}

	t1 := o.acquire("chCancel", done, emit)
	t2 := o.acquire("chCancel", done, emit)
	t3 := o.acquire("chCancel", done, emit)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	t2.commit(ctx, &bridge.Event{Type: "canceled"})

	close(done)

	t3.commit(context.Background(), &bridge.Event{Type: "after-done"})
	t1.commit(context.Background(), &bridge.Event{Type: "head-after-done"})

	assert.Empty(t, emitted)

	o.mu.Lock()
	assert.Empty(t, o.channels)
	o.mu.Unlock()
}

func TestPostEventChannelIDFallback(t *testing.T) {
	rawPost, err := json.Marshal(&model.Post{
		Id:        "join1",
		ChannelId: testChannelID,
		Type:      model.PostTypeAddToChannel,
	})
	if err != nil {
		t.Fatal(err)
	}

	// User-targeted membership post with empty broadcast channel_id.
	ev := model.NewWebSocketEvent(model.WebsocketEventPosted, "", "", "user1", nil, "")
	ev.Add("post", string(rawPost))

	assert.Equal(t, testChannelID, wsEventChannelID(ev))

	// Explicit broadcast channel_id takes precedence.
	evWithBroadcast := model.NewWebSocketEvent(model.WebsocketEventPosted, "", "broadcast-ch", "", nil, "")
	evWithBroadcast.Add("post", string(rawPost))

	assert.Equal(t, "broadcast-ch", wsEventChannelID(evWithBroadcast))

	// Reaction JSON payload fallback when broadcast channel_id is empty.
	rawReaction, err := json.Marshal(&model.Reaction{PostId: "p1", ChannelId: "react-ch", EmojiName: "thumbsup"})
	if err != nil {
		t.Fatal(err)
	}

	evReact := model.NewWebSocketEvent(model.WebsocketEventReactionAdded, "", "", "", nil, "")
	evReact.Add("reaction", string(rawReaction))
	assert.Equal(t, "react-ch", wsEventChannelID(evReact))

	evReactPtr := model.NewWebSocketEvent(model.WebsocketEventReactionRemoved, "", "", "", nil, "")
	evReactPtr.Add("reaction", &model.Reaction{PostId: "p1", ChannelId: "react-ptr-ch"})
	assert.Equal(t, "react-ptr-ch", wsEventChannelID(evReactPtr))

	// Channel JSON and pointer fallback for channel_updated / channel_created.
	rawCh, err := json.Marshal(&model.Channel{Id: "upd-ch", Name: "general"})
	if err != nil {
		t.Fatal(err)
	}

	evCh := model.NewWebSocketEvent(model.WebsocketEventChannelUpdated, "", "", "", nil, "")
	evCh.Add("channel", string(rawCh))
	assert.Equal(t, "upd-ch", wsEventChannelID(evCh))

	evChPtr := model.NewWebSocketEvent(model.WebsocketEventChannelCreated, "", "", "", nil, "")
	evChPtr.Add("channel", &model.Channel{Id: "ptr-ch"})
	assert.Equal(t, "ptr-ch", wsEventChannelID(evChPtr))

	// Verify all 13 channel-scoped WS event types are ordered and non-channel events are not.
	for _, evType := range []model.WebsocketEventType{
		model.WebsocketEventPosted,
		model.WebsocketEventPostEdited,
		model.WebsocketEventPostDeleted,
		model.WebsocketEventEphemeralMessage,
		model.WebsocketEventReactionAdded,
		model.WebsocketEventReactionRemoved,
		model.WebsocketEventUserAdded,
		model.WebsocketEventUserRemoved,
		model.WebsocketEventChannelCreated,
		model.WebsocketEventGroupAdded,
		model.WebsocketEventChannelDeleted,
		model.WebsocketEventChannelRestored,
		model.WebsocketEventChannelUpdated,
	} {
		assert.True(t, isOrderedChannelEvent(evType), "expected %s to be ordered", evType)
	}

	for _, evType := range []model.WebsocketEventType{
		model.WebsocketEventTyping,
		model.WebsocketEventStatusChange,
		model.WebsocketEventUserUpdated,
		model.WebsocketEventConfigChanged,
	} {
		assert.False(t, isOrderedChannelEvent(evType), "expected %s to be unordered", evType)
	}
}

func newTestWsPostMessage(t *testing.T, id, channelID, text string) *matterclient.Message {
	t.Helper()

	rawPost, err := json.Marshal(&model.Post{
		Id:        id,
		ChannelId: channelID,
		UserId:    "user1",
		CreateAt:  1000,
		Message:   text,
	})
	if err != nil {
		t.Fatal(err)
	}

	ev := model.NewWebSocketEvent(model.WebsocketEventPosted, "", channelID, "", nil, "")
	ev.Add("post", string(rawPost))

	return &matterclient.Message{Raw: ev}
}

func TestDispatchWsMessagesOrdersSameChannelPostsWithoutStarvingOtherChannels(t *testing.T) {
	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, 16)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, 16)

	// Send post1, a malformed post, post2 for testChannelID, plus a post for another channel.
	m.mc.MessageChan <- newTestWsPostMessage(t, "p1", testChannelID, "first")

	badEv := model.NewWebSocketEvent(model.WebsocketEventPosted, "", testChannelID, "", nil, "")
	badEv.Add("post", "{not-json")

	m.mc.MessageChan <- &matterclient.Message{Raw: badEv}

	m.mc.MessageChan <- newTestWsPostMessage(t, "p2", testChannelID, "second")

	m.mc.MessageChan <- newTestWsPostMessage(t, "pOther", "otherchan", "other")

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	workChan := make(chan wsWorkItem)

	go m.dispatchWsMessages(ctx, quitChan, workChan)

	item1 := <-workChan
	itemBad := <-workChan
	// 3rd message for testChannelID is backlogged while maxWorkersPerChannel (2) are active,
	// so otherchan is dispatched immediately onto workChan without waiting.
	itemOther := <-workChan

	// Run itemBad (which pops backlogged item2 via nextChannelWork), item2, and itemOther
	// before item1 finishes: item2 must park without blocking the worker, and itemOther must emit immediately.
	m.handleWsActionPost(ctx, itemBad.msg.Raw, itemBad.msg.Post, itemBad.turn, logger)

	item2, hasMore := m.channelOrder.nextChannelWork(ctx, quitChan, m.done, testChannelID)
	assert.True(t, hasMore)

	m.handleWsActionPost(ctx, item2.msg.Raw, item2.msg.Post, item2.turn, logger)
	_, hasMore = m.channelOrder.nextChannelWork(ctx, quitChan, m.done, testChannelID)
	assert.False(t, hasMore)

	m.handleWsActionPost(ctx, itemOther.msg.Raw, itemOther.msg.Post, itemOther.turn, logger)
	_, hasMore = m.channelOrder.nextChannelWork(ctx, quitChan, m.done, "otherchan")
	assert.False(t, hasMore)

	select {
	case ev := <-m.eventChan:
		assert.Equal(t, []string{"pOther"}, testMessageIDs([]*bridge.Event{ev}))
	case <-time.After(100 * time.Millisecond):
		t.Fatal("unrelated channel post was blocked by stalled testChannelID")
	}

	select {
	case ev := <-m.eventChan:
		t.Fatalf("post 2 committed before post 1: %+v", ev)
	case <-time.After(25 * time.Millisecond):
	}

	m.handleWsActionPost(ctx, item1.msg.Raw, item1.msg.Post, item1.turn, logger)
	_, hasMore = m.channelOrder.nextChannelWork(ctx, quitChan, m.done, testChannelID)
	assert.False(t, hasMore)

	cancel()
	close(quitChan)

	ev1 := <-m.eventChan
	ev2 := <-m.eventChan

	assert.Equal(t, []string{"p1", "p2"}, testMessageIDs([]*bridge.Event{ev1, ev2}))
}

func TestChannelOrdererSaturatedQueueWakesPromotedHead(t *testing.T) {
	var o channelOrderer

	ctx := context.Background()
	done := make(chan struct{})

	var emitted []string

	emit := func(_ context.Context, ev *bridge.Event) {
		emitted = append(emitted, ev.Type)
	}

	head := o.acquire("chSat", done, emit)
	second := o.acquire("chSat", done, emit)

	// Saturate the queue with maxPendingChannelTurns ready successors behind second.
	for i := range maxPendingChannelTurns {
		succ := o.acquire("chSat", done, emit)
		succ.commit(ctx, &bridge.Event{Type: fmt.Sprintf("s%d", i)})
	}

	secondDone := make(chan struct{})

	go func() {
		defer close(secondDone)

		second.commit(ctx, &bridge.Event{Type: "second"})
	}()

	// Wait until second is parked on spaceCh.
	assert.Eventually(t, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()

		q := o.channels["chSat"]

		return q != nil && q.spaceCh != nil
	}, time.Second, time.Millisecond)

	// Canceling the empty head promotes second and must wake it from spaceCh.
	head.cancel()

	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("promoted head remained blocked on spaceCh after empty head canceled")
	}

	assert.Len(t, emitted, maxPendingChannelTurns+1)
	assert.Equal(t, "second", emitted[0])
	assert.Equal(t, "s0", emitted[1])
	assert.Equal(t, fmt.Sprintf("s%d", maxPendingChannelTurns-1), emitted[maxPendingChannelTurns])

	o.mu.Lock()
	assert.Empty(t, o.channels)
	o.mu.Unlock()
}

func TestChannelOrdererPostEnqueueCancelDiscardsAndInterrupts(t *testing.T) {
	var o channelOrderer

	done := make(chan struct{})

	var emitted []string

	emit := func(_ context.Context, ev *bridge.Event) {
		emitted = append(emitted, ev.Type)
	}

	head := o.acquire("chPostCancel", done, emit)
	succ := o.acquire("chPostCancel", done, emit)

	succCtx, succCancel := context.WithCancel(context.Background())

	// Enqueue successor while its context is still active, then cancel before head finishes.
	succ.commit(succCtx, &bridge.Event{Type: "canceled-after-enqueue"})
	succCancel()

	head.commit(context.Background(), &bridge.Event{Type: "head-ok"})
	assert.Equal(t, []string{"head-ok"}, emitted)

	o.mu.Lock()
	assert.Empty(t, o.channels)
	o.mu.Unlock()

	// Verify sendEventContext interrupts a blocked send on an unbuffered eventChan when ctx cancels.
	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event)
	m.done = make(chan struct{})

	sendCtx, sendCancel := context.WithCancel(context.Background())
	sendDone := make(chan struct{})

	go func() {
		defer close(sendDone)

		m.sendEventContext(sendCtx, &bridge.Event{Type: "blocked"})
	}()

	sendCancel()

	select {
	case <-sendDone:
	case <-time.After(time.Second):
		t.Fatal("sendEventContext remained blocked after ctx cancel")
	}
}

func startTestWsWorkerPool(m *Mattermost, ctx context.Context, quitChan chan struct{}) *sync.WaitGroup {
	workChan := make(chan wsWorkItem)

	var wg sync.WaitGroup

	wg.Go(func() {
		m.dispatchWsMessages(ctx, quitChan, workChan)
	})

	for range 10 {
		wg.Go(func() {
			m.handleWsMessage(ctx, quitChan, workChan, logger)
		})
	}

	return &wg
}

func collectChannelEvents(t *testing.T, ch <-chan *bridge.Event, total int) map[string][]string {
	t.Helper()

	got := make(map[string][]string)

	for count := 0; count < total; {
		select {
		case ev := <-ch:
			if msg, ok := ev.Data.(*bridge.ChannelMessageEvent); ok {
				got[msg.ChannelID] = append(got[msg.ChannelID], msg.MessageID)
				count++
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for events: got %d/%d", count, total)
		}
	}

	return got
}

func TestWsWorkerPoolConcurrentOrderingAndSaturation(t *testing.T) {
	const (
		chACount = maxPendingChannelTurns + 44
		chBCount = 50
	)

	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, chACount+chBCount)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, chACount+chBCount+64)

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	wg := startTestWsWorkerPool(m, ctx, quitChan)

	wantA := make([]string, 0, chACount)
	wantB := make([]string, 0, chBCount)

	for i := range chACount {
		id := fmt.Sprintf("a-%03d", i)
		wantA = append(wantA, id)

		m.mc.MessageChan <- newTestWsPostMessage(t, id, "#chanA", id)

		if i%10 == 0 {
			bad := model.NewWebSocketEvent(model.WebsocketEventPosted, "", "#chanA", "", nil, "")
			bad.Add("post", "{bad")

			m.mc.MessageChan <- &matterclient.Message{Raw: bad}
		}

		if i < chBCount {
			bID := fmt.Sprintf("b-%03d", i)
			wantB = append(wantB, bID)

			m.mc.MessageChan <- newTestWsPostMessage(t, bID, "#chanB", bID)
		}
	}

	got := collectChannelEvents(t, m.eventChan, chACount+chBCount)

	cancel()
	close(quitChan)
	close(m.done)
	wg.Wait()

	assert.Equal(t, wantA, got["#chanA"])
	assert.Equal(t, wantB, got["#chanB"])

	m.channelOrder.mu.Lock()
	assert.Empty(t, m.channelOrder.channels)
	m.channelOrder.mu.Unlock()
}

func TestWsWorkerPoolCancelUnderBackpressure(t *testing.T) {
	m := newTestMattermost(t)
	// Unbuffered eventChan with no reader forces full downstream backpressure.
	m.eventChan = make(chan *bridge.Event)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, maxPendingChannelTurns+32)

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	wg := startTestWsWorkerPool(m, ctx, quitChan)

	for i := range maxPendingChannelTurns + 20 {
		id := fmt.Sprintf("bp-%03d", i)
		m.mc.MessageChan <- newTestWsPostMessage(t, id, "#chanBP", id)
	}

	// Give workers a brief moment to saturate the queue and block on eventChan / spaceCh.
	time.Sleep(25 * time.Millisecond)

	cancel()
	close(quitChan)
	close(m.done)

	stopped := make(chan struct{})

	go func() {
		wg.Wait()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("10-worker pool did not exit cleanly on cancel under backpressure")
	}

	m.channelOrder.mu.Lock()
	assert.Empty(t, m.channelOrder.channels)
	m.channelOrder.mu.Unlock()
}

func TestChannelOrdererOrdersReactionsMembershipAndLifecycleBehindSlowPost(t *testing.T) {
	const chID = "#ch-ordered-lifecycle"

	m := newTestMattermost(t)
	m.mc = matterclient.New("", "", "", "", "")
	m.mc.Team = &matterclient.Team{ID: "t1", Team: &model.Team{Id: "t1", Name: "team1"}}
	m.mc.User = &model.User{Id: "me-id", Username: "testuser", Nickname: "testuser"}
	m.eventChan = make(chan *bridge.Event, 32)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, 32)

	m.msgParentCache, _ = lru.New[string, CachedPost](16)
	m.msgParentCache.Add("p1", CachedPost{
		ParentUser: &bridge.UserInfo{Nick: "alice", User: "u1"},
		ReplyMsg:   " (re @alice: hello)",
	})

	m.mc.UpdateUser(&model.User{Id: "u1", Username: "alice", Nickname: "alice"})
	m.mc.UpdateUser(&model.User{Id: "u2", Username: "bob", Nickname: "bob"})
	m.mc.UpdateUser(&model.User{Id: "u3", Username: "carol", Nickname: "carol"})

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	wg := startTestWsWorkerPool(m, ctx, quitChan)

	// Hold a head turn representing a slow REST-fetching post ahead of all follow-up events.
	headTurn := m.channelOrder.acquire(chID, m.done, m.sendEventContext)

	// 1. Reaction added (with broadcast channel_id).
	rawReaction, err := json.Marshal(&model.Reaction{
		UserId:    "u2",
		PostId:    "p1",
		EmojiName: "thumbsup",
		ChannelId: chID,
	})
	if err != nil {
		t.Fatal(err)
	}

	evReact := model.NewWebSocketEvent(model.WebsocketEventReactionAdded, "", chID, "", nil, "")
	evReact.Add("reaction", string(rawReaction))

	m.mc.MessageChan <- &matterclient.Message{Raw: evReact}

	// 2. Reaction removed (pointer payload).
	evReactRem := model.NewWebSocketEvent(model.WebsocketEventReactionRemoved, "", chID, "", nil, "")
	evReactRem.Add("reaction", &model.Reaction{
		UserId:    "u2",
		PostId:    "p1",
		EmojiName: "thumbsup",
		ChannelId: chID,
	})

	m.mc.MessageChan <- &matterclient.Message{Raw: evReactRem}

	// 3. Malformed reaction (must cancel its turn via defer so it does not wedge chID).
	evBadReact := model.NewWebSocketEvent(model.WebsocketEventReactionAdded, "", chID, "", nil, "")
	evBadReact.Add("reaction", "{invalid")

	m.mc.MessageChan <- &matterclient.Message{Raw: evBadReact}

	// 4. User added.
	evAdd := model.NewWebSocketEvent(model.WebsocketEventUserAdded, "", chID, "", nil, "")
	evAdd.Add("user_id", "u3")

	m.mc.MessageChan <- &matterclient.Message{Raw: evAdd}

	// 5. User removed.
	evRem := model.NewWebSocketEvent(model.WebsocketEventUserRemoved, "", chID, "", nil, "")
	evRem.Add("user_id", "u3")
	evRem.Add("remover_id", "u1")
	evRem.Add("channel_id", chID)

	m.mc.MessageChan <- &matterclient.Message{Raw: evRem}

	// 6. Channel created, group added, channel updated (pointer payload), deleted, and restored.
	evCreated := model.NewWebSocketEvent(model.WebsocketEventChannelCreated, "", "", "", nil, "")
	evCreated.Add("channel_id", chID)

	m.mc.MessageChan <- &matterclient.Message{Raw: evCreated}

	evGroup := model.NewWebSocketEvent(model.WebsocketEventGroupAdded, "", chID, "", nil, "")
	evGroup.Add("channel_id", chID)

	m.mc.MessageChan <- &matterclient.Message{Raw: evGroup}

	evUpdated := model.NewWebSocketEvent(model.WebsocketEventChannelUpdated, "t1", chID, "", nil, "")
	evUpdated.Add("channel", &model.Channel{
		Id:          chID,
		TeamId:      "t1",
		Type:        model.ChannelTypeOpen,
		Name:        "renamed",
		DisplayName: "Renamed",
	})

	m.mc.MessageChan <- &matterclient.Message{Raw: evUpdated}

	evDel := model.NewWebSocketEvent(model.WebsocketEventChannelDeleted, "", chID, "", nil, "")
	evDel.Add("channel_id", chID)

	m.mc.MessageChan <- &matterclient.Message{Raw: evDel}

	evRestored := model.NewWebSocketEvent(model.WebsocketEventChannelRestored, "", chID, "", nil, "")
	evRestored.Add("channel_id", chID)

	m.mc.MessageChan <- &matterclient.Message{Raw: evRestored}

	// None of the follow-up events may overtake the stalled head post turn.
	select {
	case ev := <-m.eventChan:
		t.Fatalf("event %q overtook stalled head post turn", ev.Type)
	case <-time.After(30 * time.Millisecond):
	}

	// Commit the head post turn and verify all events emit in exact FIFO order.
	headTurn.commit(ctx, &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{ChannelID: chID, MessageID: "p1", Text: "first"},
	})

	wantTypes := []string{
		"channel_message",
		"reaction_add",
		"reaction_remove",
		"channel_add",
		"channel_remove",
		"channel_create",
		"channel_create",
		"channel_update",
		"channel_delete",
		"channel_create",
	}
	gotTypes := make([]string, 0, len(wantTypes))

	for range wantTypes {
		select {
		case ev := <-m.eventChan:
			gotTypes = append(gotTypes, ev.Type)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for ordered events; got %v", gotTypes)
		}
	}

	assert.Equal(t, wantTypes, gotTypes)

	cancel()
	close(quitChan)
	close(m.done)
	wg.Wait()

	m.channelOrder.mu.Lock()
	assert.Empty(t, m.channelOrder.channels)
	m.channelOrder.mu.Unlock()
}

func TestWsWorkerPoolStalledChannelBurstDoesNotStarveOtherChannels(t *testing.T) {
	const (
		stalledCh    = "#chanStalled"
		healthyCh    = "#chanHealthy"
		stalledCount = maxPendingChannelTurns + 44
		healthyCount = 20
	)

	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, stalledCount+healthyCount+16)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, stalledCount+healthyCount+64)

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	wg := startTestWsWorkerPool(m, ctx, quitChan)

	// Stall the head turn on stalledCh so a >256-event burst fills readyCount and spills into backlog.
	stalledHead := m.channelOrder.acquire(stalledCh, m.done, m.sendEventContext)

	wantStalled := make([]string, 0, stalledCount)
	for i := range stalledCount {
		id := fmt.Sprintf("s-%03d", i)
		wantStalled = append(wantStalled, id)

		m.mc.MessageChan <- newTestWsPostMessage(t, id, stalledCh, id)
	}

	// Wait until stalledCh has saturated its worker cap and populated its backlog.
	assert.Eventually(t, func() bool {
		m.channelOrder.mu.Lock()
		defer m.channelOrder.mu.Unlock()

		q := m.channelOrder.channels[stalledCh]

		return q != nil && q.activeWorkers == maxWorkersPerChannel && q.backlogCount > 0
	}, 2*time.Second, 5*time.Millisecond)

	// Unrelated healthyCh must still be processed immediately by the remaining 8 free workers.
	wantHealthy := make([]string, 0, healthyCount)
	for i := range healthyCount {
		id := fmt.Sprintf("h-%03d", i)
		wantHealthy = append(wantHealthy, id)

		m.mc.MessageChan <- newTestWsPostMessage(t, id, healthyCh, id)
	}

	gotHealthy := collectChannelEvents(t, m.eventChan, healthyCount)
	assert.Equal(t, wantHealthy, gotHealthy[healthyCh])

	// Release stalledCh and verify all 300 posts drain in exact FIFO order.
	stalledHead.cancel()

	gotStalled := collectChannelEvents(t, m.eventChan, stalledCount)
	assert.Equal(t, wantStalled, gotStalled[stalledCh])

	cancel()
	close(quitChan)
	close(m.done)
	wg.Wait()

	m.channelOrder.mu.Lock()
	assert.Empty(t, m.channelOrder.channels)
	m.channelOrder.mu.Unlock()
}

func TestChannelQueueBacklogRingBufferWrapAround(t *testing.T) {
	var q channelQueue

	makeItem := func(id string) wsWorkItem {
		return wsWorkItem{msg: &matterclient.Message{Post: &model.Post{Id: id}}}
	}

	// Fill initial capacity (16), pop 10 to advance backlogHead, then push 30 more
	// to force wrap-around followed by growth while preserving strict FIFO order.
	for i := range 16 {
		q.pushBacklogLocked(makeItem(fmt.Sprintf("m-%02d", i)))
	}

	got := make([]string, 0, 46)
	for range 10 {
		got = append(got, q.popBacklogLocked().msg.Post.Id)
	}

	for i := 16; i < 46; i++ {
		q.pushBacklogLocked(makeItem(fmt.Sprintf("m-%02d", i)))
	}

	drained := q.drainBacklogLocked(nil)
	for _, item := range drained {
		got = append(got, item.msg.Post.Id)
	}

	want := make([]string, 46)
	for i := range 46 {
		want[i] = fmt.Sprintf("m-%02d", i)
	}

	assert.Equal(t, want, got)
	assert.Zero(t, q.backlogCount)
	assert.Zero(t, q.backlogHead)
	assert.Nil(t, q.backlog)
}

func TestWsWorkerPoolBacklogBackpressureResumesAndPreservesOrder(t *testing.T) {
	const (
		chID       = "#chanBackpressureResume"
		totalPosts = maxPendingChannelTurns + maxChannelWorkBacklog + 30
	)

	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, totalPosts+16)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, totalPosts+16)

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	wg := startTestWsWorkerPool(m, ctx, quitChan)

	stalledHead := m.channelOrder.acquire(chID, m.done, m.sendEventContext)

	want := make([]string, 0, totalPosts)
	for i := range totalPosts {
		id := fmt.Sprintf("r-%03d", i)
		want = append(want, id)

		m.mc.MessageChan <- newTestWsPostMessage(t, id, chID, id)
	}

	// Wait until enqueueWork is genuinely parked on q.backlogSpace.
	assert.Eventually(t, func() bool {
		m.channelOrder.mu.Lock()
		defer m.channelOrder.mu.Unlock()

		q := m.channelOrder.channels[chID]

		return q != nil && q.backlogCount == maxChannelWorkBacklog && q.backlogSpace != nil
	}, 2*time.Second, 5*time.Millisecond)

	stalledHead.cancel()

	got := collectChannelEvents(t, m.eventChan, totalPosts)
	assert.Equal(t, want, got[chID])

	cancel()
	close(quitChan)
	close(m.done)
	wg.Wait()

	m.channelOrder.mu.Lock()
	assert.Empty(t, m.channelOrder.channels)
	m.channelOrder.mu.Unlock()
}

func TestWsWorkerPoolCancelWhileBlockedOnBacklogSpace(t *testing.T) {
	const (
		chID       = "#chanBacklogCancel"
		totalPosts = maxPendingChannelTurns + maxChannelWorkBacklog + 30
	)

	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, totalPosts+16)

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	wg := startTestWsWorkerPool(m, ctx, quitChan)

	for i := range totalPosts {
		id := fmt.Sprintf("c-%03d", i)
		m.mc.MessageChan <- newTestWsPostMessage(t, id, chID, id)
	}

	// Wait until dispatchWsMessages blocks on q.backlogSpace.
	assert.Eventually(t, func() bool {
		m.channelOrder.mu.Lock()
		defer m.channelOrder.mu.Unlock()

		q := m.channelOrder.channels[chID]

		return q != nil && q.backlogCount == maxChannelWorkBacklog && q.backlogSpace != nil
	}, 2*time.Second, 5*time.Millisecond)

	cancel()
	close(quitChan)
	close(m.done)

	stopped := make(chan struct{})

	go func() {
		wg.Wait()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("worker pool did not exit cleanly while blocked on backlogSpace")
	}

	m.channelOrder.mu.Lock()
	assert.Empty(t, m.channelOrder.channels)
	m.channelOrder.mu.Unlock()
}

func TestChannelOrdererReleaseChannelWorkerOnWorkChanCancel(t *testing.T) {
	const chID = "#chanWorkChanCancel"

	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, 4)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, 4)

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	// Unbuffered workChan with no worker reading forces dispatchWsMessages to block on send.
	workChan := make(chan wsWorkItem)

	doneCh := make(chan struct{})

	go func() {
		defer close(doneCh)

		m.dispatchWsMessages(ctx, quitChan, workChan)
	}()

	m.mc.MessageChan <- newTestWsPostMessage(t, "w1", chID, "hello")

	assert.Eventually(t, func() bool {
		m.channelOrder.mu.Lock()
		defer m.channelOrder.mu.Unlock()

		q := m.channelOrder.channels[chID]

		return q != nil && q.activeWorkers == 1
	}, 2*time.Second, 5*time.Millisecond)

	cancel()
	close(quitChan)

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatchWsMessages did not exit cleanly while blocked on workChan")
	}

	m.channelOrder.mu.Lock()
	assert.Empty(t, m.channelOrder.channels)
	m.channelOrder.mu.Unlock()
}

func TestStripMarkdownLinks(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		want        string
		wantChanged bool
	}{
		{
			name:        "plain text unchanged",
			input:       "subject (32 lines) (https://example.com)",
			want:        "subject (32 lines) (https://example.com)",
			wantChanged: false,
		},
		{
			name:        "markdown link splitting phrase",
			input:       "[Format subject](https://example.com/mp/1) (32 lines)",
			want:        "Format subject (32 lines)",
			wantChanged: true,
		},
		{
			name:        "nested brackets in link text",
			input:       "[[BUG] Fix thing](https://example.com/mp/2) (10 lines)",
			want:        "[BUG] Fix thing (10 lines)",
			wantChanged: true,
		},
		{
			name:        "balanced parens in URL",
			input:       "[Foo](https://en.wikipedia.org/wiki/Foo_(bar)) details",
			want:        "Foo details",
			wantChanged: true,
		},
		{
			name:        "multiple links",
			input:       "[One](https://a.example) and [Two](https://b.example)",
			want:        "One and Two",
			wantChanged: true,
		},
		{
			name:        "image link",
			input:       "![Alt text](https://example.com/img.png) caption",
			want:        "Alt text caption",
			wantChanged: true,
		},
		{
			name:        "unclosed bracket before link",
			input:       "[prefix [subject](https://example.com) (5 lines)",
			want:        "[prefix subject (5 lines)",
			wantChanged: true,
		},
		{
			name:        "malformed unclosed paren unchanged",
			input:       "[subject](https://example.com",
			want:        "[subject](https://example.com",
			wantChanged: false,
		},
		{
			name:        "empty text or url unchanged",
			input:       "[](https://example.com) [text]()",
			want:        "[](https://example.com) [text]()",
			wantChanged: false,
		},
		{
			name:        "many unmatched openers recover trailing link linearly",
			input:       strings.Repeat("[", 4096) + "[subject](https://example.com) (32 lines)",
			want:        strings.Repeat("[", 4096) + "subject (32 lines)",
			wantChanged: true,
		},
		{
			name:        "unmatched link paren recovers trailing link linearly",
			input:       strings.Repeat("[a](", 1024) + "[subject](https://example.com) (32 lines)",
			want:        strings.Repeat("[a](", 1024) + "subject (32 lines)",
			wantChanged: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := stripMarkdownLinks(tc.input)
			assert.Equal(t, tc.want, got.text)
			assert.Equal(t, tc.wantChanged, got.changed)
		})
	}
}

func TestParseMessageAttachmentsMarkdownLinkDedup(t *testing.T) {
	m := newTestMattermost(t)

	const (
		subject = "Format attachment fallback subject as Markdown link with trailing line count"
		url     = "https://example.com/~testuser/reviewbot/+git/reviewbot/+merge/123456"
	)

	t.Run("deduplicates author split by markdown link in fallback", func(t *testing.T) {
		var sb strings.Builder

		attachments := []*model.MessageAttachment{
			{
				Fallback:   "[" + subject + "](" + url + ") (32 lines)",
				AuthorName: subject + " (32 lines)",
				AuthorLink: url,
				Text:       "diff body",
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Equal(t, 1, strings.Count(out, subject), "expected subject only once in fallback, got:\n%s", out)
		assert.Equal(t, 1, strings.Count(out, url), "expected URL only once in fallback, got:\n%s", out)
		assert.Contains(t, out, "diff body")
	})

	t.Run("preserves author when author_link differs from fallback link", func(t *testing.T) {
		var sb strings.Builder

		otherURL := "https://example.com/other"
		attachments := []*model.MessageAttachment{
			{
				Fallback:   "[" + subject + "](" + url + ") (32 lines)",
				AuthorName: subject + " (32 lines)",
				AuthorLink: otherURL,
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Contains(t, out, otherURL)
		assert.Equal(t, 2, strings.Count(out, subject), "expected author line preserved when URL differs, got:\n%s", out)
	})

	t.Run("deduplicates title split by markdown link in fallback", func(t *testing.T) {
		var sb strings.Builder

		attachments := []*model.MessageAttachment{
			{
				Fallback:  "[" + subject + "](" + url + ") (32 lines)",
				Title:     subject + " (32 lines)",
				TitleLink: url,
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Equal(t, 1, strings.Count(out, subject), "expected title deduplicated against fallback, got:\n%s", out)
	})

	t.Run("deduplicates author split by markdown link in root message", func(t *testing.T) {
		var sb strings.Builder

		rootMsg := "[" + subject + "](" + url + ") (32 lines)"
		attachments := []*model.MessageAttachment{
			{
				AuthorName: subject + " (32 lines)",
				AuthorLink: url,
				Text:       "attachment body",
			},
		}

		m.parseMessageAttachments(&sb, attachments, false, rootMsg, "")

		out := sb.String()
		assert.NotContains(t, out, subject)
		assert.Contains(t, out, "attachment body")
	})

	t.Run("preserves author when author_link matches only stripped fallback text", func(t *testing.T) {
		var sb strings.Builder

		linkURL := "https://example.com/details"
		attachments := []*model.MessageAttachment{
			{
				Fallback:   "[https://example.com](https://other.example)/details",
				AuthorName: linkURL,
				AuthorLink: linkURL,
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Contains(t, out, "("+linkURL+")", "expected author link preserved when absent from raw fallback, got:\n%s", out)
	})

	t.Run("does not deduplicate author against undisplayed fallback lines", func(t *testing.T) {
		var sb strings.Builder

		attachments := []*model.MessageAttachment{
			{
				Fallback:   "summary\n[" + subject + "](" + url + ") (32 lines)",
				AuthorName: subject + " (32 lines)",
				AuthorLink: url,
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Contains(t, out, "summary")
		assert.Contains(t, out, subject+" (32 lines)")
		assert.Contains(t, out, url)
	})

	t.Run("does not match author_link against undisplayed fallback line", func(t *testing.T) {
		var sb strings.Builder

		attachments := []*model.MessageAttachment{
			{
				Fallback:   "[" + subject + "](https://old.example) (32 lines)\nhttps://new.example",
				AuthorName: subject + " (32 lines)",
				AuthorLink: "https://new.example",
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Contains(t, out, "(https://new.example)", "expected author block preserved when URL only appears on undisplayed fallback line, got:\n%s", out)
	})

	t.Run("preserves text block when only link-stripped fallback matches", func(t *testing.T) {
		var sb strings.Builder

		textURL := "https://example.com/details"
		attachments := []*model.MessageAttachment{
			{
				Fallback: "[https://example.com](https://other.example)/details",
				Text:     textURL,
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Contains(t, out, textURL, "expected text block preserved when URL is absent from raw fallback, got:\n%s", out)
	})

	t.Run("does not deduplicate prefix-related author_link or title_link", func(t *testing.T) {
		var sb strings.Builder

		attachments := []*model.MessageAttachment{
			{
				Fallback:   "[Fix build](https://example.com/pr/12) (32 lines)",
				AuthorName: "Fix build (32 lines)",
				AuthorLink: "https://example.com/pr/1",
				Title:      "Fix build (32 lines)",
				TitleLink:  "https://example.com/pr/1",
			},
		}

		m.parseMessageAttachments(&sb, attachments, true, "", "")

		out := sb.String()
		assert.Contains(t, out, "(https://example.com/pr/1)", "expected author block preserved for prefix-related URL, got:\n%s", out)
		assert.Contains(t, out, "(\x1dhttps://example.com/pr/1\x1d)", "expected title block preserved for prefix-related URL, got:\n%s", out)
	})
}

func TestHandleStatusChangeEvent(t *testing.T) {
	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, 4)

	ev := model.NewWebSocketEvent(model.WebsocketEventStatusChange, "", "", "", nil, "")
	ev.Add("user_id", "u-1")
	ev.Add("status", "online")

	m.handleStatusChangeEvent(ev)

	got := <-m.eventChan
	sc, ok := got.Data.(*bridge.StatusChangeEvent)
	assert.True(t, ok)
	assert.Equal(t, "u-1", sc.UserID)
	assert.Equal(t, "online", sc.Status)

	// Falls back to broadcast UserId when data["user_id"] is absent.
	evBroadcast := model.NewWebSocketEvent(model.WebsocketEventStatusChange, "", "", "u-2", nil, "")
	evBroadcast.Add("status", "away")

	m.handleStatusChangeEvent(evBroadcast)

	got = <-m.eventChan
	sc, ok = got.Data.(*bridge.StatusChangeEvent)
	assert.True(t, ok)
	assert.Equal(t, "u-2", sc.UserID)
	assert.Equal(t, "away", sc.Status)

	// Ignores events with no user_id.
	evEmpty := model.NewWebSocketEvent(model.WebsocketEventStatusChange, "", "", "", nil, "")
	evEmpty.Add("status", "offline")

	m.handleStatusChangeEvent(evEmpty)
	assert.Empty(t, m.eventChan)
}

func TestHandleWsActionUserUpdated(t *testing.T) {
	m := newTestMattermost(t)
	m.initialLoginDone.Store(true)
	m.mc = matterclient.New("", "", "", "", "")
	m.mc.User = &model.User{Id: "me-id", Username: "testuser", Nickname: "testuser"}
	m.eventChan = make(chan *bridge.Event, 4)

	// Fast path: decoded *model.User payload avoids mapstructure.Decode and redundant m.mc.UpdateUser.
	user := &model.User{
		Id:        "u-fast",
		Username:  "alice",
		FirstName: "Alice",
		LastName:  "Smith",
		IsBot:     true,
	}

	evPtr := model.NewWebSocketEvent(model.WebsocketEventUserUpdated, "", "", "", nil, "")
	evPtr.Add("user", user)

	m.handleWsActionUserUpdated(evPtr, logger)

	got := <-m.eventChan
	ue, ok := got.Data.(*bridge.UserUpdateEvent)
	assert.True(t, ok)
	assert.Equal(t, "u-fast", ue.User.User)
	assert.Equal(t, "alice", ue.User.Nick)
	assert.Contains(t, ue.User.Roles, "bot")
	assert.Nil(t, m.mc.GetUsers()["u-fast"])

	// Nil *model.User is safely ignored.
	evNil := model.NewWebSocketEvent(model.WebsocketEventUserUpdated, "", "", "", nil, "")
	evNil.Add("user", (*model.User)(nil))

	m.handleWsActionUserUpdated(evNil, logger)
	assert.Empty(t, m.eventChan)

	// Fallback path: map[string]any still decodes via Decode and updates cache.
	evMap := model.NewWebSocketEvent(model.WebsocketEventUserUpdated, "", "", "", nil, "")
	evMap.Add("user", map[string]any{
		"id":       "u-map",
		"username": "bob",
	})

	m.handleWsActionUserUpdated(evMap, logger)

	got = <-m.eventChan
	ue, ok = got.Data.(*bridge.UserUpdateEvent)
	assert.True(t, ok)
	assert.Equal(t, "u-map", ue.User.User)
	assert.Equal(t, "bob", ue.User.Nick)
	assert.NotNil(t, m.mc.GetUsers()["u-map"])
}

func TestCreateUserBotRolesAndUserDetails(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mattermost]\nDirectoryURL = \"https://dir.example/people/{username}?q={firstname}+{lastname}&e={email}\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	m := newTestMattermost(t)
	m.mc = matterclient.New("", "", "", "", "")
	m.mc.Client = model.NewAPIv4Client("https://mm.example")
	m.mc.User = &model.User{Id: "me-id", Username: "testuser", Nickname: "testuser"}
	m.cfg = cfg

	regID := "abcdefghijklmnopqrstuvwxyz"
	botID := "zyxwvutsrqponmlkjihgfedcba"

	regUser := &model.User{
		Id:        regID,
		Username:  "jdoe",
		FirstName: "Jane",
		LastName:  "Doe",
		Email:     "jane+dev@example.com",
		Position:  "Staff Engineer",
		Roles:     "system_user",
	}
	m.mc.UpdateUser(regUser)

	// createUser should not eagerly populate WHOIS-only Email, Directory, Position, or Photo.
	regular := m.createUser(regUser)
	assert.Equal(t, "system_user", regular.Roles)
	assert.Empty(t, regular.Email)
	assert.Empty(t, regular.Directory)
	assert.Empty(t, regular.Position)
	assert.Empty(t, regular.Photo)

	// UserDetails resolves Email, Directory, Position, and Photo on demand for WHOIS.
	details := m.UserDetails(context.Background(), regID)
	assert.Equal(t, "jane+dev@example.com", details.Email)
	assert.Equal(t, "https://dir.example/people/jdoe?q=Jane+Doe&e=jane%2Bdev%40example.com", details.Directory)
	assert.Equal(t, "Staff Engineer", details.Position)
	assert.Equal(t, "https://mm.example/api/v4/users/"+regID+"/image", details.Photo)

	botByFlagUser := &model.User{Id: botID, Username: "bot1", IsBot: true, Email: "bot@example.com", Position: "Bot", Roles: "system_user"}
	m.mc.UpdateUser(botByFlagUser)

	botByFlag := m.createUser(botByFlagUser)
	assert.Equal(t, "system_user bot", botByFlag.Roles)

	// Bots keep Photo in UserDetails, but omit Email, Directory, and Position.
	botDetails := m.UserDetails(context.Background(), botID)
	assert.Empty(t, botDetails.Email)
	assert.Empty(t, botDetails.Directory)
	assert.Empty(t, botDetails.Position)
	assert.Equal(t, "https://mm.example/api/v4/users/"+botID+"/image", botDetails.Photo)

	botByAuth := m.createUser(&model.User{Id: "u-bot2", Username: "bot2", AuthService: "bot", Roles: "system_user"})
	assert.Equal(t, "system_user bot", botByAuth.Roles)

	botByRole := m.createUser(&model.User{Id: "u-bot3", Username: "bot3", Roles: "system_bot"})
	assert.Equal(t, "system_bot bot", botByRole.Roles)

	// Invalid user IDs safely return empty details.
	assert.Equal(t, bridge.UserDetails{}, m.UserDetails(context.Background(), "not-a-valid-id"))
}

func TestMattermostOnDemandCustomStatusUsesSelfTimezone(t *testing.T) {
	m := newTestMattermost(t)
	m.mc = matterclient.New("", "", "", "", "")
	m.mc.User = &model.User{
		Id:       "me-id",
		Username: "me",
		Timezone: model.StringMap{
			"useAutomaticTimezone": "true",
			"automaticTimezone":    "Australia/Sydney",
		},
	}

	// Pick a December timestamp at least a year in the future so GetUserRawCustomStatus's
	// UTC expiry check always treats it as active while DST offsets stay deterministic.
	now := time.Date(time.Now().UTC().Year()+1, 12, 18, 2, 0, 0, 0, time.UTC) // 13:00 AEDT
	expFuture := now.Add(4 * time.Hour)                                       // 17:00 AEDT, 01:00 EST

	m.mc.UpdateUser(&model.User{
		Id:       "u-remote",
		Username: "alice",
		Timezone: model.StringMap{
			"useAutomaticTimezone": "true",
			"automaticTimezone":    "America/New_York",
		},
		Props: model.StringMap{
			"customStatus": `{"emoji":"palm_tree","text":"Lunch","duration":"today","expires_at":"` + expFuture.Format(time.RFC3339) + `"}`,
		},
	})

	assert.Equal(
		t,
		":palm_tree: Lunch (Until Today at 17:00, local time: 01:00)",
		m.formatCustomStatus("u-remote", m.mc.GetUserTimezone("u-remote"), now),
	)
}

func TestHandleTypingEventSkipsWhenDisabled(t *testing.T) {
	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, 4)

	ev := model.NewWebSocketEvent(model.WebsocketEventTyping, "", "ch-1", "u-1", nil, "")
	ev.Add("user_id", "u-1")

	m.handleTypingEvent(context.Background(), ev, logger)
	assert.Empty(t, m.eventChan)
}

func TestFormatMessagePlainAndEdited(t *testing.T) {
	m := newTestMattermost(t)

	plain := &model.Post{Id: "p1", Message: "hello world\r\n"}
	assert.Equal(t, "hello world", m.formatMessage(context.Background(), plain, string(model.WebsocketEventPosted), logger))

	edited := &model.Post{
		Id:       "p2",
		Message:  "fixed typo\n",
		EditAt:   1000,
		UpdateAt: 2000,
	}
	assert.Equal(t, "fixed typo \x1d(edited)\x1d", m.formatMessage(context.Background(), edited, string(model.WebsocketEventPostEdited), logger))

	action := &model.Post{Id: "p3", Type: "me", Message: "waves\n"}
	assert.Equal(t, "\x01ACTION waves\x01", m.formatMessage(context.Background(), action, string(model.WebsocketEventPosted), logger))
}

func TestFormatMessageActionAndSuffixDelegation(t *testing.T) {
	m := newTestMattermost(t)
	m.msgParentCache, _ = lru.New[string, CachedPost](8)
	m.msgParentCache.Add("root-1", CachedPost{ReplyMsg: " (re @alice: root)"})

	ctx := context.Background()

	// Single-line /me trims trailing CRLF and keeps edit/pin/delete suffixes inside CTCP ACTION.
	crlfAction := &model.Post{Id: "a1", Type: "me", Message: "waves\r\n"}
	assert.Equal(t, "\x01ACTION waves\x01", m.formatMessage(ctx, crlfAction, string(model.WebsocketEventPosted), logger))

	editedAction := &model.Post{
		Id:       "a2",
		Type:     "me",
		Message:  "waves\r\n",
		EditAt:   1000,
		UpdateAt: 2000,
	}
	assert.Equal(t, "\x01ACTION waves \x1d(edited)\x1d\x01", m.formatMessage(ctx, editedAction, string(model.WebsocketEventPostEdited), logger))

	// Multiline /me preserves a single whole CTCP ACTION envelope spanning all lines
	// (including reply context and action suffixes) so mm-go-irckit unwraps/rewraps every line cleanly.
	multiAction := &model.Post{Id: "a3", Type: "me", Message: "line one\nline two\n"}
	assert.Equal(t, "\x01ACTION line one\nline two\x01", m.formatMessage(ctx, multiAction, string(model.WebsocketEventPosted), logger))

	multiReplyEdited := &model.Post{
		Id:       "a4",
		RootId:   "root-1",
		Type:     "me",
		Message:  "line one\nline two\r\n",
		EditAt:   1000,
		UpdateAt: 2000,
	}
	assert.Equal(
		t,
		"\x01ACTION line one\nline two (re @alice: root) \x1d(edited)\x1d\x01",
		m.formatMessage(ctx, multiReplyEdited, string(model.WebsocketEventPostEdited), logger),
	)

	// Empty/whitespace-only /me omits a bogus "\x01ACTION \x01" wrapper and strips leading space on delete tombstones.
	emptyAction := &model.Post{Id: "a5", Type: "me", Message: "  \r\n"}
	assert.Empty(t, m.formatMessage(ctx, emptyAction, string(model.WebsocketEventPosted), logger))
	assert.Equal(t, "\x1d(deleted)\x1d", m.formatMessage(ctx, emptyAction, string(model.WebsocketEventPostDeleted), logger))

	// Empty plain deleted post strips leading space on the deleted suffix.
	emptyDeleted := &model.Post{Id: "p-del", Message: ""}
	assert.Equal(t, "\x1d(deleted)\x1d", m.formatMessage(ctx, emptyDeleted, string(model.WebsocketEventPostDeleted), logger))

	// /me post with attachments must not append a stray AttachmentMarkerEnd after \x01.
	actionWithAttach := &model.Post{Id: "a6", Type: "me", Message: "shares a link", EditAt: 1000, UpdateAt: 2000}
	actionWithAttach.AddProp(model.PostPropsAttachments, []*model.MessageAttachment{{Text: "preview"}})
	assert.Equal(t, "\x01ACTION shares a link\x01", m.formatMessage(ctx, actionWithAttach, string(model.WebsocketEventPosted), logger))
	assert.Equal(t, "\x01ACTION shares a link \x1d(edited)\x1d\x01", m.formatMessage(ctx, actionWithAttach, string(model.WebsocketEventPostEdited), logger))

	// Non-/me post with attachment still appends suffix before AttachmentMarkerEnd.
	attachEdited := &model.Post{
		Id:       "p-att",
		Message:  "see below",
		EditAt:   1000,
		UpdateAt: 2000,
	}
	attachEdited.AddProp(model.PostPropsAttachments, []*model.MessageAttachment{{Text: "attachment body"}})
	gotAttach := m.formatMessage(ctx, attachEdited, string(model.WebsocketEventPostEdited), logger)
	assert.Contains(t, gotAttach, utils.AttachmentMarkerStart)
	assert.True(t, strings.HasSuffix(gotAttach, " \x1d(edited)\x1d"+utils.AttachmentMarkerEnd), "unexpected attachment output: %q", gotAttach)

	// Multiline /me with permalink preview wraps each action line individually so
	// trailing preview lines never leave an unterminated CTCP ACTION or stray \x01.
	previewMeta := &model.PostMetadata{
		Embeds: []*model.PostEmbed{
			{
				Type: "permalink",
				Data: map[string]any{
					"post": map[string]any{
						"message":    "original post",
						"user_id":    "bob",
						"channel_id": "#general",
					},
				},
			},
		},
	}
	multiActionPreview := &model.Post{
		Id:       "a7",
		RootId:   "root-1",
		Type:     "me",
		Message:  "check this out:\r\nhttps://mm.example.com/team/pl/xyz\r\n",
		EditAt:   1000,
		UpdateAt: 2000,
		Metadata: previewMeta,
	}
	gotPreview := m.formatMessage(ctx, multiActionPreview, string(model.WebsocketEventPostEdited), logger)
	assert.Equal(
		t,
		"\x01ACTION check this out:\x01\n"+
			"\x01ACTION https://mm.example.com/team/pl/xyz (re @alice: root) \x1d(edited)\x1d\x01\n"+
			"| \x02@bob\x02 wrote in \x1d#general\x1d:\n"+
			"| original post",
		gotPreview,
	)

	// Empty deleted /me with permalink preview still strips leading space on the deleted suffix.
	emptyActionPreview := &model.Post{
		Id:       "a8",
		Type:     "me",
		Message:  "",
		Metadata: previewMeta,
	}
	assert.Equal(
		t,
		"\x1d(deleted)\x1d\n| \x02@bob\x02 wrote in \x1d#general\x1d:\n| original post",
		m.formatMessage(ctx, emptyActionPreview, string(model.WebsocketEventPostDeleted), logger),
	)
}

func TestHandleWsActionChannelUpdatedPreservesTeamPrefix(t *testing.T) {
	newClientWithTeams := func() *matterclient.Client {
		mc := matterclient.New("", "", "", "", "")
		mc.Team = &matterclient.Team{
			ID:   "team-main",
			Team: &model.Team{Id: "team-main", Name: "core"},
		}
		mc.OtherTeams = map[string]*matterclient.Team{
			"team-main": mc.Team,
			"team-sec": {
				ID:   "team-sec",
				Team: &model.Team{Id: "team-sec", Name: "ops"},
			},
		}

		return mc
	}

	makeUpdatedEvent := func(ch *model.Channel) *model.WebSocketEvent {
		raw, err := json.Marshal(ch)
		if err != nil {
			t.Fatal(err)
		}

		ev := model.NewWebSocketEvent(model.WebsocketEventChannelUpdated, ch.TeamId, ch.Id, "", nil, "")
		ev.Add("channel", string(raw))

		return ev
	}

	t.Run("secondary team keeps team prefix and main team stays unprefixed by default", func(t *testing.T) {
		m := newTestMattermost(t)
		m.mc = newClientWithTeams()
		m.eventChan = make(chan *bridge.Event, 4)

		m.handleWsActionChannelUpdated(context.Background(), makeUpdatedEvent(&model.Channel{
			Id:          "ch-sec",
			TeamId:      "team-sec",
			Type:        model.ChannelTypeOpen,
			Name:        "alerts",
			DisplayName: "Alerts",
			Header:      "Updated topic",
		}), nil, logger)

		m.handleWsActionChannelUpdated(context.Background(), makeUpdatedEvent(&model.Channel{
			Id:          "ch-main",
			TeamId:      "team-main",
			Type:        model.ChannelTypeOpen,
			Name:        "general",
			DisplayName: "General",
		}), nil, logger)

		assert.Len(t, m.eventChan, 2)

		evSec := <-m.eventChan
		updSec, ok := evSec.Data.(*bridge.ChannelUpdateEvent)
		assert.True(t, ok)
		assert.Equal(t, "ops/alerts", updSec.Name)

		evMain := <-m.eventChan
		updMain, ok := evMain.Data.(*bridge.ChannelUpdateEvent)
		assert.True(t, ok)
		assert.Equal(t, "general", updMain.Name)
	})

	t.Run("PrefixMainTeam prefixes main team channel updates", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

		err := os.WriteFile(cfgPath, []byte("[mattermost]\nPrefixMainTeam = true\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
		if err != nil {
			t.Fatal(err)
		}

		m := newTestMattermost(t)
		m.cfg = cfg
		m.mc = newClientWithTeams()
		m.eventChan = make(chan *bridge.Event, 2)

		m.handleWsActionChannelUpdated(context.Background(), makeUpdatedEvent(&model.Channel{
			Id:          "ch-main",
			TeamId:      "team-main",
			Type:        model.ChannelTypeOpen,
			Name:        "general",
			DisplayName: "General",
		}), nil, logger)

		assert.Len(t, m.eventChan, 1)

		ev := <-m.eventChan
		upd, ok := ev.Data.(*bridge.ChannelUpdateEvent)
		assert.True(t, ok)
		assert.Equal(t, "core/general", upd.Name)
	})
}

func BenchmarkCreateUserWithDirectoryURL(b *testing.B) {
	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mattermost]\nDirectoryURL = \"https://dir.example/people/{username}?q={email}\"\n"), 0o600)
	if err != nil {
		b.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	m := &Mattermost{
		mc: &matterclient.Client{
			User:  &model.User{Id: "me-id", Username: "me"},
			Users: &matterclient.UsersCache{},
		},
		cfg: cfg,
	}
	u := &model.User{
		Id:        "u-1234567890",
		Username:  "jdoe",
		FirstName: "Jane",
		LastName:  "Doe",
		Email:     "jane@example.com",
		Roles:     "system_user",
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = m.createUser(u)
	}
}

func BenchmarkFormatMessagePlain(b *testing.B) {
	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	m := &Mattermost{
		mc: &matterclient.Client{
			User:  &model.User{Id: "me-id", Username: "me"},
			Users: &matterclient.UsersCache{},
		},
		cfg: cfg,
	}
	post := &model.Post{Id: "p1", Message: "Hey team, the release build is green."}
	logEntry := logrus.NewEntry(logrus.New())
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = m.formatMessage(ctx, post, string(model.WebsocketEventPosted), logEntry)
	}
}

func BenchmarkHandleStatusChangeEvent(b *testing.B) {
	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	m := &Mattermost{
		mc:        &matterclient.Client{User: &model.User{Id: "me-id"}},
		cfg:       cfg,
		eventChan: make(chan *bridge.Event, 1),
	}
	ev := model.NewWebSocketEvent(model.WebsocketEventStatusChange, "", "", "", nil, "")
	ev.Add("user_id", "u-1")
	ev.Add("status", "online")

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		m.handleStatusChangeEvent(ev)
		<-m.eventChan
	}
}

func TestMattermostSelfAndTeamReadRaceAndListGroupDM(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mainTeam := &matterclient.Team{
		ID:   "team-main",
		Team: &model.Team{Id: "team-main", Name: "main"},
	}
	otherTeam := &matterclient.Team{
		ID:   "team-other",
		Team: &model.Team{Id: "team-other", Name: "other"},
	}

	groupCh := &model.Channel{
		Id:          "ch-group-1",
		Type:        model.ChannelTypeGroup,
		TeamId:      "",
		Name:        "0123456789abcdef0123456789abcdef01234567",
		DisplayName: "alice, bob",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/api/v4/channels/ch-group-1" {
			_ = json.NewEncoder(w).Encode(groupCh)
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	mc := matterclient.New("", "", "", "", "")
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.User = &model.User{Id: "u-me", Username: "me", Nickname: "MeNick"}
	mc.Team = mainTeam
	mc.OtherTeams = map[string]*matterclient.Team{
		"team-main":  mainTeam,
		"team-other": otherTeam,
	}

	m := &Mattermost{
		mc:  mc,
		cfg: cfg,
	}

	// Concurrent reads via GetMe / createUser / GetChannel must not race with mc.Lock() writes.
	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range 100 {
			mc.Lock()
			mc.User = &model.User{
				Id:          "u-me",
				Username:    "me",
				Nickname:    fmt.Sprintf("nick%d", i),
				NotifyProps: map[string]string{"mention_keys": "deploy"},
			}
			mc.Team = mainTeam
			mc.Unlock()
		}
	})

	wg.Go(func() {
		other := &model.User{Id: "u-other", Username: "bob"}

		for range 100 {
			me := m.GetMe()
			assert.Equal(t, "u-me", me.User)

			_ = m.createUser(other)
			_, _ = m.GetChannel(context.Background(), "me")
		}
	})

	wg.Wait()

	// listChannelName must format teamless Group DMs cleanly instead of "/<hash>".
	mainCh := &model.Channel{
		Id:     "ch-main-1",
		Type:   model.ChannelTypeOpen,
		TeamId: "team-main",
		Name:   "town-square",
	}
	otherCh := &model.Channel{
		Id:     "ch-other-1",
		Type:   model.ChannelTypeOpen,
		TeamId: "team-other",
		Name:   "ops",
	}
	orphanCh := &model.Channel{
		Id:     "ch-orphan-1",
		Type:   model.ChannelTypeOpen,
		TeamId: "",
		Name:   "orphan",
	}

	groupListName := m.listChannelName(context.Background(), groupCh, "team-main")
	assert.True(t, strings.HasPrefix(groupListName, "#"), "group DM name must start with '#': %q", groupListName)
	assert.False(t, strings.HasPrefix(groupListName, "/"), "group DM name must not start with '/': %q", groupListName)
	assert.Equal(t, "#town-square", m.listChannelName(context.Background(), mainCh, "team-main"))
	assert.Equal(t, "other/ops", m.listChannelName(context.Background(), otherCh, "team-main"))
	assert.Equal(t, "#orphan", m.listChannelName(context.Background(), orphanCh, "team-main"))
}

func TestMattermostLogExcludeUsers(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("EnableTyping = true\n\n[mattermost]\nLogExcludeUsers = [\"is-flux-bot\", \"ci-webhook\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	ch := &model.Channel{Id: "ch-1", Name: "ops", TeamId: "team-1", Type: model.ChannelTypeOpen}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/api/v4/channels/ch-1" {
			_ = json.NewEncoder(w).Encode(ch)
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	mc := matterclient.New("", "", "", "", "")
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.User = &model.User{Id: "me-id000000000000000000000", Username: "me"}
	mc.Team = &matterclient.Team{ID: "team-1", Team: &model.Team{Id: "team-1", Name: "main"}}
	mc.UpdateUser(&model.User{Id: "55n7z5xprfrj5qza7m1rqj7zpe", Username: "is-flux-bot"})
	mc.UpdateUser(&model.User{Id: "11111111111111111111111111", Username: "alice"})
	_ = mc.GetChannel(t.Context(), ch.Id)

	m := newTestMattermost(t)
	m.initialLoginDone.Store(true)
	m.cfg = cfg
	m.mc = mc
	m.eventChan = make(chan *bridge.Event, 8)

	var logBuf bytes.Buffer

	testLog := logrus.New()
	testLog.SetOutput(&logBuf)
	testLog.SetLevel(logrus.TraceLevel)
	entry := logrus.NewEntry(testLog)

	// Posted event from excluded user (matched via cached username and sender_name) emits no debug/trace logs,
	// while still delivering the message event.
	botPost := &model.Post{
		Id:        "post-bot-1",
		ChannelId: "ch-1",
		UserId:    "55n7z5xprfrj5qza7m1rqj7zpe",
		Message:   "noisy reconciliation error",
	}
	botRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-1", "ch-1", "", nil, "")
	botRaw.Add("sender_name", "@is-flux-bot")
	botRaw.Add("channel_type", string(model.ChannelTypeOpen))
	botRaw.Add("post", botPost)

	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: botRaw, Post: botPost}}, entry)
	assert.Empty(t, logBuf.String())

	got := <-m.eventChan
	cm, ok := got.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "noisy reconciliation error", cm.Text)

	// Webhook post with excluded override_username is also suppressed.
	hookPost := &model.Post{
		Id:        "post-hook-1",
		ChannelId: "ch-1",
		UserId:    "11111111111111111111111111",
		Message:   "webhook noise",
		Props:     model.StringInterface{"override_username": "ci-webhook"},
	}
	hookRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-1", "ch-1", "", nil, "")
	hookRaw.Add("channel_type", string(model.ChannelTypeOpen))
	hookRaw.Add("post", hookPost)

	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: hookRaw, Post: hookPost}}, entry)
	assert.Empty(t, logBuf.String())
	<-m.eventChan

	// Typing and user_updated events for excluded user are suppressed at trace level too.
	typingRaw := model.NewWebSocketEvent(model.WebsocketEventTyping, "team-1", "ch-1", "", nil, "")
	typingRaw.Add("user_id", "55n7z5xprfrj5qza7m1rqj7zpe")
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: typingRaw}}, entry)
	assert.Empty(t, logBuf.String())
	<-m.eventChan

	userUpdRaw := model.NewWebSocketEvent(model.WebsocketEventUserUpdated, "", "", "", nil, "")
	userUpdRaw.Add("user", &model.User{Id: "55n7z5xprfrj5qza7m1rqj7zpe", Username: "is-flux-bot"})
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: userUpdRaw}}, entry)
	assert.Empty(t, logBuf.String())
	<-m.eventChan

	// Non-excluded user is still logged normally.
	alicePost := &model.Post{
		Id:        "post-alice-1",
		ChannelId: "ch-1",
		UserId:    "11111111111111111111111111",
		Message:   "hello team",
	}
	aliceRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-1", "ch-1", "", nil, "")
	aliceRaw.Add("sender_name", "@alice")
	aliceRaw.Add("channel_type", string(model.ChannelTypeOpen))
	aliceRaw.Add("post", alicePost)

	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: aliceRaw, Post: alicePost}}, entry)
	assert.Contains(t, logBuf.String(), "WsRcvr")
	assert.Contains(t, logBuf.String(), "user alice sent")
	<-m.eventChan
}

func TestMattermostLogExcludeChannels(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("[mattermost]\nLogExcludeChannels = [\"#is-flux-notifications\"]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mc := matterclient.New("", "", "", "", "")
	mc.User = &model.User{Id: "me-id000000000000000000000", Username: "me"}
	mc.Team = &matterclient.Team{ID: "team-1", Team: &model.Team{Id: "team-1", Name: "main"}}
	mc.UpdateUser(&model.User{Id: "11111111111111111111111111", Username: "alice"})

	m := newTestMattermost(t)
	m.cfg = cfg
	m.mc = mc
	m.eventChan = make(chan *bridge.Event, 8)

	var logBuf bytes.Buffer

	testLog := logrus.New()
	testLog.SetOutput(&logBuf)
	testLog.SetLevel(logrus.TraceLevel)
	entry := logrus.NewEntry(testLog)

	// Normal post in excluded channel produces zero debug/trace logs but still delivers the event.
	noisyPost := &model.Post{
		Id:        "post-flux-1",
		ChannelId: "ch-flux",
		UserId:    "11111111111111111111111111",
		Message:   "reconcile failed",
	}
	noisyRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-1", "ch-flux", "", nil, "")
	noisyRaw.Add("channel_name", "is-flux-notifications")
	noisyRaw.Add("channel_type", string(model.ChannelTypeOpen))
	noisyRaw.Add("post", noisyPost)

	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: noisyRaw, Post: noisyPost}}, entry)
	assert.Empty(t, logBuf.String())

	got := <-m.eventChan
	cm, ok := got.Data.(*bridge.ChannelMessageEvent)
	assert.True(t, ok)
	assert.Equal(t, "reconcile failed", cm.Text)

	// System header change in the SAME excluded channel MUST still log.
	headerPost := &model.Post{
		Id:        "post-flux-hdr",
		ChannelId: "ch-flux",
		UserId:    "11111111111111111111111111",
		Type:      model.PostTypeHeaderChange,
		Message:   "alice updated the channel header",
		Props:     model.StringInterface{"new_header": "Flux alerts"},
	}
	headerRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-1", "ch-flux", "", nil, "")
	headerRaw.Add("channel_name", "is-flux-notifications")
	headerRaw.Add("channel_type", string(model.ChannelTypeOpen))
	headerRaw.Add("post", headerPost)

	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: headerRaw, Post: headerPost}}, entry)
	assert.Contains(t, logBuf.String(), "WsRcvr")
	<-m.eventChan

	// Join event (user_added) in the SAME excluded channel MUST still log.
	logBuf.Reset()

	joinRaw := model.NewWebSocketEvent(model.WebsocketEventUserAdded, "team-1", "ch-flux", "", nil, "")
	joinRaw.Add("user_id", "11111111111111111111111111")
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: joinRaw}}, entry)
	assert.Contains(t, logBuf.String(), "WsRcvr")
	<-m.eventChan

	// Regular post in a non-excluded channel MUST still log.
	logBuf.Reset()

	otherPost := &model.Post{
		Id:        "post-ops-1",
		ChannelId: "ch-ops",
		UserId:    "11111111111111111111111111",
		Message:   "hello ops",
	}
	otherRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-1", "ch-ops", "", nil, "")
	otherRaw.Add("channel_name", "ops")
	otherRaw.Add("channel_type", string(model.ChannelTypeOpen))
	otherRaw.Add("post", otherPost)

	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: otherRaw, Post: otherPost}}, entry)
	assert.Contains(t, logBuf.String(), "WsRcvr")
	assert.Contains(t, logBuf.String(), "user alice sent")
	<-m.eventChan
}

func newMattermostExclusionFixture(t *testing.T, tomlCfg string) (*Mattermost, *bytes.Buffer, *logrus.Entry) {
	t.Helper()

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(tomlCfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("test", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	mainTeam := &matterclient.Team{ID: "team-main", Team: &model.Team{Id: "team-main", Name: "main"}}
	otherTeam := &matterclient.Team{ID: "team-other", Team: &model.Team{Id: "team-other", Name: "other"}}

	const (
		meID    = "me000000000000000000000000"
		botID   = "55n7z5xprfrj5qza7m1rqj7zpe"
		aliceID = "11111111111111111111111111"
		dmChID  = "dm000000000000000000000001"
		gmChID  = "gm000000000000000000000001"
		otherTS = "ch000000000000000000000002"
		otherOp = "ch000000000000000000000003"
		mainTS  = "ch000000000000000000000001"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api/v4/channels/" + mainTS:
			_ = json.NewEncoder(w).Encode(&model.Channel{Id: mainTS, TeamId: "team-main", Name: "town-square", Type: model.ChannelTypeOpen})
		case "/api/v4/channels/" + otherTS:
			_ = json.NewEncoder(w).Encode(&model.Channel{Id: otherTS, TeamId: "team-other", Name: "town-square", Type: model.ChannelTypeOpen})
		case "/api/v4/channels/" + otherOp:
			_ = json.NewEncoder(w).Encode(&model.Channel{Id: otherOp, TeamId: "team-other", Name: "ops", Type: model.ChannelTypeOpen})
		case "/api/v4/channels/" + dmChID:
			_ = json.NewEncoder(w).Encode(&model.Channel{Id: dmChID, Name: botID + "__" + meID, Type: model.ChannelTypeDirect})
		case "/api/v4/channels/" + gmChID:
			_ = json.NewEncoder(w).Encode(&model.Channel{Id: gmChID, Name: "gmhash", DisplayName: "alice, bob, carol", Type: model.ChannelTypeGroup})
		case "/api/v4/users/" + botID:
			_, _ = w.Write([]byte(`{"id":"` + botID + `","username":"is-flux-bot"}`))
		case "/api/v4/users/" + aliceID:
			_, _ = w.Write([]byte(`{"id":"` + aliceID + `","username":"alice"}`))
		case "/api/v4/users/status/ids":
			_ = json.NewEncoder(w).Encode([]*model.Status{{UserId: botID, Status: model.StatusOnline, LastActivityAt: time.Now().UnixMilli()}})
		case "/api/v4/files/f1/link":
			_, _ = w.Write([]byte(`{"link":"https://chat.example/files/f1"}`))
		case "/api/v4/files/f1/info":
			_ = json.NewEncoder(w).Encode(&model.FileInfo{Id: "f1", Name: "artifact.txt", Size: 12})
		case "/api/v4/channels/members/" + meID + "/view":
			_ = json.NewEncoder(w).Encode(&model.ChannelViewResponse{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	mc := matterclient.New("", "", "", "", "")
	mc.Client = model.NewAPIv4Client(srv.URL)
	mc.User = &model.User{Id: meID, Username: "me"}
	mc.Team = mainTeam
	mc.OtherTeams = map[string]*matterclient.Team{"team-main": mainTeam, "team-other": otherTeam}
	mc.UpdateUser(&model.User{Id: aliceID, Username: "alice"})
	// Populate channel cache via GetChannel.
	_ = mc.GetChannel(t.Context(), mainTS)
	_ = mc.GetChannel(t.Context(), otherTS)
	_ = mc.GetChannel(t.Context(), otherOp)
	_ = mc.GetChannel(t.Context(), dmChID)
	_ = mc.GetChannel(t.Context(), gmChID)

	m := newTestMattermost(t)
	m.cfg = cfg
	m.mc = mc
	m.instanceTag = "inst-1"
	m.eventChan = make(chan *bridge.Event, 16)
	m.msgParentCache, _ = lru.New[string, CachedPost](16)
	m.msgLastSentCache, _ = lru.New[string, lastSentEntry](16)
	m.msgParentCache.Add("root-1", CachedPost{ReplyMsg: " (re @alice: hi)"})

	logBuf := &bytes.Buffer{}
	testLog := logrus.New()
	testLog.SetOutput(logBuf)
	testLog.SetLevel(logrus.TraceLevel)
	entry := logrus.NewEntry(testLog)

	return m, logBuf, entry
}

func TestMattermostLogExcludeJSONMultiTeamGMAndDMGuard(t *testing.T) {
	m, logBuf, entry := newMattermostExclusionFixture(t, `
EnableTyping = true

[mattermost]
LogExcludeUsers = ["is-flux-bot", "ci-webhook"]
LogExcludeChannels = ["#town-square", "#other/ops", "#alice-bob-carol", "dm000000000000000000000001"]
`)

	brCfg := &m.cfg.Current().Mattermost.Bridge

	// Multi-team: #town-square excludes main team's town-square, NOT other/town-square; #other/ops excludes other/ops.
	assert.True(t, m.isLogExcludedChannelWithCfg(t.Context(), brCfg, "ch000000000000000000000001"))
	assert.False(t, m.isLogExcludedChannelWithCfg(t.Context(), brCfg, "ch000000000000000000000002", "town-square"))
	assert.True(t, m.isLogExcludedChannelWithCfg(t.Context(), brCfg, "ch000000000000000000000003"))

	// Group DM matches normalized display name (#alice-bob-carol); 1:1 DM is never excluded by LogExcludeChannels.
	assert.True(t, m.isLogExcludedChannelWithCfg(t.Context(), brCfg, "gm000000000000000000000001"))
	assert.False(t, m.isLogExcludedChannelWithCfg(t.Context(), brCfg, "dm000000000000000000000001"))

	// JSON-string data["post"] (ephemeral_message with Post == nil), data["reaction"], and map/JSON data["user"].
	ephRaw := model.NewWebSocketEvent(model.WebsocketEventEphemeralMessage, "team-main", "ch000000000000000000000001", "", nil, "")
	ephRaw.Add("post", `{"id":"eph1","channel_id":"ch000000000000000000000001","user_id":"11111111111111111111111111","message":"ephemeral"}`)
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: ephRaw}}, entry)

	reactRaw := model.NewWebSocketEvent(model.WebsocketEventReactionAdded, "team-main", "ch000000000000000000000001", "", nil, "")
	reactRaw.Add("reaction", `{"user_id":"11111111111111111111111111","post_id":"root-1","emoji_name":"+1"}`)
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: reactRaw}}, entry)

	userMapRaw := model.NewWebSocketEvent(model.WebsocketEventUserUpdated, "", "", "", nil, "")
	userMapRaw.Add("user", map[string]any{"id": "55n7z5xprfrj5qza7m1rqj7zpe", "username": "is-flux-bot"})
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: userMapRaw}}, entry)

	// broadcast.UserId fallback on typing suppresses excluded user.
	bTypingRaw := model.NewWebSocketEvent(model.WebsocketEventTyping, "team-main", "ch000000000000000000000002", "55n7z5xprfrj5qza7m1rqj7zpe", nil, "")
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: bTypingRaw}}, entry)

	// CRT thread_updated, channel_viewed, and multiple_channels_viewed suppress excluded channels.
	threadRaw := model.NewWebSocketEvent(model.WebsocketEventThreadUpdated, "team-main", "ch000000000000000000000001", "", nil, "")
	threadRaw.Add("thread", `{"post":{"id":"t1","channel_id":"ch000000000000000000000001","user_id":"11111111111111111111111111","message":"thread noise"}}`)
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: threadRaw}}, entry)

	viewedRaw := model.NewWebSocketEvent("channel_viewed", "team-main", "", "", nil, "")
	viewedRaw.Add("channel_id", "ch000000000000000000000001")
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: viewedRaw}}, entry)

	multiViewedRaw := model.NewWebSocketEvent(model.WebsocketEventMultipleChannelsViewed, "team-main", "", "", nil, "")
	multiViewedRaw.Add("channel_times", map[string]any{"ch000000000000000000000001": float64(1234)})
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: multiViewedRaw}}, entry)

	assert.Empty(t, logBuf.String())

	// multiple_channels_viewed with a non-excluded channel MUST still log.
	mixedViewedRaw := model.NewWebSocketEvent(model.WebsocketEventMultipleChannelsViewed, "team-main", "", "", nil, "")
	mixedViewedRaw.Add("channel_times", map[string]any{
		"ch000000000000000000000001": float64(1234),
		"ch000000000000000000000002": float64(1235),
	})
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: mixedViewedRaw}}, entry)
	assert.Contains(t, logBuf.String(), "WsRecvr")

	logBuf.Reset()

	// Non-excluded other/town-square post MUST still log!
	otherPost := &model.Post{Id: "p-other", ChannelId: "ch000000000000000000000002", UserId: "11111111111111111111111111", Message: "other team town-square"}
	otherRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-other", "ch000000000000000000000002", "", nil, "")
	otherRaw.Add("channel_name", "town-square")
	otherRaw.Add("channel_type", string(model.ChannelTypeOpen))
	otherRaw.Add("post", otherPost)
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: otherRaw, Post: otherPost}}, entry)
	assert.Contains(t, logBuf.String(), "WsRcvr")
}

func TestMattermostLogExcludeHandlersWebhookFilesAndReplayScope(t *testing.T) {
	m, logBuf, entry := newMattermostExclusionFixture(t, `
EnableTyping = true

[mattermost]
LogExcludeUsers = ["is-flux-bot", "ci-webhook"]
LogExcludeChannels = ["#town-square"]
`)

	prevLogger := logger
	logger = entry

	t.Cleanup(func() {
		logger = prevLogger
	})

	// Hyphenated webhook override_username with file attachment suppresses buildFileEvent log even when
	// validIRCNickRegExp keeps alice as ghost, while still emitting both message and file events.
	hookFilePost := &model.Post{
		Id:        "file1",
		ChannelId: "ch000000000000000000000002",
		UserId:    "11111111111111111111111111",
		Message:   "ci artifact",
		FileIds:   []string{"f1"},
		Props:     model.StringInterface{"override_username": "ci-webhook"},
		Metadata:  &model.PostMetadata{Files: []*model.FileInfo{{Id: "f1", Name: "artifact.txt", Size: 12}}},
	}
	hookFileRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-other", "ch000000000000000000000002", "", nil, "")
	hookFileRaw.Add("channel_type", string(model.ChannelTypeOpen))
	hookFileRaw.Add("post", hookFilePost)
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: hookFileRaw, Post: hookFilePost}}, entry)
	assert.Empty(t, logBuf.String())
	assert.Equal(t, "channel_message", (<-m.eventChan).Type)
	assert.Equal(t, "file_event", (<-m.eventChan).Type)

	// Uncached excluded user posting with a non-excluded override_username resolves via GetUser
	// before override_username replaces ghost, suppressing override and post logs.
	uncachedBotPost := &model.Post{
		Id:        "p-uncached",
		ChannelId: "ch000000000000000000000002",
		UserId:    "55n7z5xprfrj5qza7m1rqj7zpe",
		Message:   "uncached bot hook",
		Props:     model.StringInterface{"override_username": "customhook"},
	}
	uncachedRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-other", "ch000000000000000000000002", "", nil, "")
	uncachedRaw.Add("channel_type", string(model.ChannelTypeOpen))
	uncachedRaw.Add("post", uncachedBotPost)
	m.handleWsActionPost(t.Context(), uncachedRaw, uncachedBotPost, nil, entry)
	assert.NotContains(t, logBuf.String(), "found override username")
	assert.NotContains(t, logBuf.String(), "user customhook sent")

	logBuf.Reset()

	// Once cached by the first post, subsequent posts from the same user emit zero logs.
	m.handleWsActionPost(t.Context(), uncachedRaw, uncachedBotPost, nil, entry)

	// wsActionPostSkip suppresses its traces for excluded channel.
	ownPost := &model.Post{
		Id:        "p-own",
		ChannelId: "ch000000000000000000000001",
		UserId:    "me000000000000000000000000",
		RootId:    "root-1",
		Message:   "own echo in excluded channel",
		Props:     model.StringInterface{"matterircd_me000000000000000000000000": "inst-1"},
	}
	ownRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", "ch000000000000000000000001", "", nil, "")
	ownRaw.Add("channel_type", string(model.ChannelTypeOpen))
	ownRaw.Add("post", ownPost)
	m.processWsWorkItem(t.Context(), wsWorkItem{msg: &matterclient.Message{Raw: ownRaw, Post: ownPost}}, entry)
	assert.Empty(t, logBuf.String())

	// formatMessage suppresses replay reply-cache traces for excluded channels/users,
	// while keeping scrollback, search, and details logged.
	excludedReply := &model.Post{
		Id:        "p-reply",
		ChannelId: "ch000000000000000000000001",
		UserId:    "55n7z5xprfrj5qza7m1rqj7zpe",
		RootId:    "root-1",
		Message:   "replayed reply",
	}
	_ = m.formatMessage(t.Context(), excludedReply, "replay", entry)
	assert.Empty(t, logBuf.String())

	for _, eventType := range []string{"scrollback", "search", "details"} {
		logBuf.Reset()

		_ = m.formatMessage(t.Context(), excludedReply, eventType, entry)
		assert.Contains(t, logBuf.String(), "Found saved reply for parent post root-1", eventType)
	}
}

func TestMattermostLogExcludeFollowUpFixes(t *testing.T) {
	m, logBuf, entry := newMattermostExclusionFixture(t, `
EnableTyping = true

[mattermost]
LogExcludeUsers = ["me", "is-flux-bot"]
LogExcludeChannels = ["#town-square"]
`)
	m.mc.UpdateUser(&model.User{Id: "me000000000000000000000000", Username: "me"})

	prevLogger := logger
	logger = entry

	t.Cleanup(func() {
		logger = prevLogger
	})

	// 1. broadcast.UserId (recipient) must NOT suppress events when data["user_id"] is present and non-excluded.
	for _, evType := range []model.WebsocketEventType{
		model.WebsocketEventStatusChange,
		model.WebsocketEventTyping,
		model.WebsocketEventLeaveTeam,
		model.WebsocketEventUserRemoved,
	} {
		raw := model.NewWebSocketEvent(evType, "team-other", "ch000000000000000000000002", "me000000000000000000000000", nil, "")
		raw.Add("user_id", "11111111111111111111111111")
		assert.False(t, m.isLogExcludedWsMessageWithUser(t.Context(), &matterclient.Message{Raw: raw}, wsUserSummary{}), evType)
	}

	// Empty data["user_id"] still falls back to broadcast.UserId for actor-less events.
	fallbackRaw := model.NewWebSocketEvent(model.WebsocketEventTyping, "team-other", "ch000000000000000000000002", "me000000000000000000000000", nil, "")
	assert.True(t, m.isLogExcludedWsMessageWithUser(t.Context(), &matterclient.Message{Raw: fallbackRaw}, wsUserSummary{}))

	// 2. formatMessage with nil data or nil logger (plain, cached reply, and uncached reply) must not panic;
	// nil receiver mainTeamID must not panic.
	assert.Empty(t, m.formatMessage(t.Context(), nil, "posted", nil))

	plainPost := &model.Post{Id: "p-plain", ChannelId: "ch000000000000000000000002", UserId: "11111111111111111111111111", Message: "hello"}
	assert.Equal(t, "hello", m.formatMessage(t.Context(), plainPost, "posted", nil))

	cachedReplyPost := &model.Post{Id: "p-reply-nil", ChannelId: "ch000000000000000000000002", UserId: "11111111111111111111111111", RootId: "root-1", Message: "reply"}
	assert.Contains(t, m.formatMessage(t.Context(), cachedReplyPost, "posted", nil), "reply")

	uncachedReplyPost := &model.Post{Id: "p-reply-miss", ChannelId: "ch000000000000000000000002", UserId: "11111111111111111111111111", RootId: "missing-root", Message: "reply"}
	assert.Equal(t, "reply", m.formatMessage(t.Context(), uncachedReplyPost, "posted", nil))

	var nilMM *Mattermost
	assert.Empty(t, nilMM.mainTeamID())

	// 3. Replaying a webhook override_username reply post with an uncached p.UserId must stay cache-only
	// and never issue a blocking REST GET /api/v4/users/{id} call.
	var userHits atomic.Int32

	hitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v4/users/") {
			userHits.Add(1)
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer hitSrv.Close()

	m.mc.Client = model.NewAPIv4Client(hitSrv.URL)

	logBuf.Reset()

	replayPost := &model.Post{
		Id:        "p-hook-replay",
		ChannelId: "ch000000000000000000000002",
		UserId:    "uncached000000000000000001",
		RootId:    "root-1",
		Message:   "webhook reply",
		Props:     model.StringInterface{"override_username": "deploybot"},
	}
	ev := m.postToEvent(t.Context(), replayPost, eventTypeReplay, &postBatchCache{})
	assert.NotNil(t, ev)
	assert.Zero(t, userHits.Load())
}

func TestMattermostHandleFileEventAndEmptyMessageDebugLogs(t *testing.T) {
	m, logBuf, entry := newMattermostExclusionFixture(t, "")

	prevLogger := logger
	logger = entry

	t.Cleanup(func() {
		logger = prevLogger
	})

	const (
		channelID = "ch000000000000000000000002"
		userID    = "11111111111111111111111111"
	)

	// File-only post with 1 file logs singular "1 file" and suppresses empty `user ... sent ""`.
	singleFilePost := &model.Post{
		Id:        "p-file-1",
		ChannelId: channelID,
		UserId:    userID,
		FileIds:   []string{"f1"},
		Metadata:  &model.PostMetadata{Files: []*model.FileInfo{{Id: "f1", Name: "report.txt", Size: 12}}},
	}
	singleFileRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-other", channelID, "", nil, "")
	singleFileRaw.Add("channel_type", string(model.ChannelTypeOpen))
	singleFileRaw.Add("post", singleFilePost)

	m.handleWsActionPost(t.Context(), singleFileRaw, singleFilePost, nil, entry)
	assert.Contains(t, logBuf.String(), `handleFileEvent: user alice sent 1 file model.StringArray{\"f1\"}`)
	assert.NotContains(t, logBuf.String(), `msg="user alice sent`)
	assert.Equal(t, "channel_message", (<-m.eventChan).Type)
	assert.Equal(t, "file_event", (<-m.eventChan).Type)

	logBuf.Reset()

	// Post with 2 files and a caption logs plural "2 files" and the non-empty message.
	twoFilesPost := &model.Post{
		Id:        "p-file-2",
		ChannelId: channelID,
		UserId:    userID,
		Message:   "two artifacts",
		FileIds:   []string{"f1", "f2"},
		Metadata: &model.PostMetadata{
			Files: []*model.FileInfo{
				{Id: "f1", Name: "a.txt", Size: 10},
				{Id: "f2", Name: "b.txt", Size: 20},
			},
		},
	}
	twoFilesRaw := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-other", channelID, "", nil, "")
	twoFilesRaw.Add("channel_type", string(model.ChannelTypeOpen))
	twoFilesRaw.Add("post", twoFilesPost)

	m.handleWsActionPost(t.Context(), twoFilesRaw, twoFilesPost, nil, entry)
	assert.Contains(t, logBuf.String(), `handleFileEvent: user alice sent 2 files model.StringArray{\"f1\", \"f2\"}`)
	assert.Contains(t, logBuf.String(), `user alice sent \"two artifacts\"`)
	assert.Equal(t, "channel_message", (<-m.eventChan).Type)
	assert.Equal(t, "file_event", (<-m.eventChan).Type)
}

func TestConvertFilesInfoDimensions(t *testing.T) {
	files := convertFilesInfo([]*matterclient.FileInfo{
		{
			Name:     "photo.jpg",
			Size:     274 * 1024,
			URL:      "https://chat.example/api/v4/files/f1",
			MimeType: "image/jpeg",
			Width:    1536,
			Height:   2040,
		},
		{
			Name:     "notes.pdf",
			Size:     12 * 1024,
			URL:      "https://chat.example/api/v4/files/f2",
			MimeType: "application/pdf",
		},
	})
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	assert.Equal(t, 1536, files[0].Width)
	assert.Equal(t, 2040, files[0].Height)
	assert.Equal(t, 0, files[1].Width)
	assert.Equal(t, 0, files[1].Height)

	// End-to-end check through GetFilesInfoFromPost -> matterclient -> convertFilesInfo.
	m := &Mattermost{mc: &matterclient.Client{Credentials: &matterclient.Credentials{Server: "chat.example"}}}

	postFiles := m.GetFilesInfoFromPost(t.Context(), &model.Post{
		FileIds: []string{"f1"},
		Metadata: &model.PostMetadata{
			Files: []*model.FileInfo{{
				Id:       "f1",
				Name:     "photo.jpg",
				Size:     274 * 1024,
				MimeType: "image/jpeg",
				Width:    1536,
				Height:   2040,
			}},
		},
	})
	if len(postFiles) != 1 {
		t.Fatalf("expected 1 post file, got %d", len(postFiles))
	}

	assert.Equal(t, 1536, postFiles[0].Width)
	assert.Equal(t, 2040, postFiles[0].Height)
}

func TestMattermostRedactMessageLogs(t *testing.T) {
	const (
		channelID = "ch000000000000000000000002"
		userID    = "11111111111111111111111111"
		secretMsg = "top-secret-mattermost-body"
		secretEmo = "secret_custom_emoji"
	)

	m, logBuf, entry := newMattermostExclusionFixture(t, "RedactMessageLogs = \"content\"\n")
	entry.Logger.SetLevel(logrus.TraceLevel)

	prevLogger := logger
	logger = entry

	t.Cleanup(func() { logger = prevLogger })

	post := &model.Post{
		Id:        "p-redact-1",
		ChannelId: channelID,
		UserId:    userID,
		Message:   secretMsg,
		Props:     model.StringInterface{"addedUsername": "secret-invitee"},
	}
	rawEv := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-other", channelID, userID, nil, "").SetSequence(42)
	rawEv.Add("channel_type", string(model.ChannelTypeOpen))
	rawEv.Add("post", `{"id":"p-redact-1","message":"`+secretMsg+`"}`)

	// 1. logWsWorkItem at debug and trace levels must redact raw payload while preserving metadata.
	m.logWsWorkItem(t.Context(), &matterclient.Message{Raw: rawEv}, logrus.DebugLevel, entry)
	m.logWsWorkItem(t.Context(), &matterclient.Message{Raw: rawEv}, logrus.TraceLevel, entry)
	assert.NotContains(t, logBuf.String(), secretMsg)
	assert.Contains(t, logBuf.String(), "event=posted")
	assert.Contains(t, logBuf.String(), "seq=42")
	assert.Contains(t, logBuf.String(), "[redacted]")

	// 2. handleWsActionPost, traceSkippedOwnReaction, traceJoinLeaveExtraProps, and decode errors redact content.
	logBuf.Reset()
	m.handleWsActionPost(t.Context(), rawEv, post, nil, entry)
	m.traceSkippedOwnReaction(t.Context(), &m.cfg.Current().Mattermost.Bridge, rawEv, model.Reaction{EmojiName: secretEmo}, entry)
	m.traceJoinLeaveExtraProps(post.Props, false, entry)

	badPostEv := model.NewWebSocketEvent(model.WebsocketEventPosted, "", channelID, "", nil, "")
	badPostEv.Add("post", "{not-json:"+secretMsg)
	_, _ = decodeWsPost(badPostEv, nil, true, entry)

	badReactEv := model.NewWebSocketEvent(model.WebsocketEventReactionAdded, "", channelID, "", nil, "")
	badReactEv.Add("reaction", "{not-json:"+secretEmo)
	_, _ = decodeWsReaction(badReactEv, true, entry)

	out := logBuf.String()
	assert.NotContains(t, out, secretMsg)
	assert.NotContains(t, out, secretEmo)
	assert.NotContains(t, out, "secret-invitee")
	assert.Contains(t, out, "[redacted,")

	// 3. Error helpers, cached reply traces, nil logger safety, and disabled mode.
	logBuf.Reset()
	m.msgParentCache.Add("root-red", CachedPost{ReplyMsg: " (re @alice: " + secretMsg + ")"})
	_ = m.formatMessageLogged(t.Context(), &model.Post{Id: "p-child", ChannelId: channelID, UserId: userID, RootId: "root-red", Message: "child"}, "posted", false, entry)
	m.logUnresolvedDM("dm", rawEv, entry)
	m.logReactionPostLookupError(model.Reaction{PostId: "p1", ChannelId: channelID, UserId: userID, EmojiName: secretEmo}, errors.New(secretMsg), entry)
	m.logParentPostLookupError(post, errors.New(secretMsg), entry)
	m.logUnresolvedDM("dm", rawEv, nil)
	m.logReactionPostLookupError(model.Reaction{EmojiName: secretEmo}, errors.New(secretMsg), nil)
	m.logParentPostLookupError(post, errors.New(secretMsg), nil)

	helperOut := logBuf.String()
	assert.NotContains(t, helperOut, secretMsg)
	assert.NotContains(t, helperOut, secretEmo)
	assert.Contains(t, helperOut, "Found saved reply for parent post root-red, using:[redacted,")
	assert.Contains(t, helperOut, "dm: couldn't resolve sender or receiver: event=posted")
	assert.Contains(t, helperOut, "Unable to get post info for reaction post=p1")
	assert.Contains(t, helperOut, "Unable to get parent post for post id=p-redact-1")

	assert.Equal(t, "<nil>", formatRedactedWsEvent(nil))
	assert.Equal(t, "<nil>", formatRedactedMattermostPost(nil))
	assert.Equal(t, "[redacted, 12B]", m.redactErr(errors.New("secret error")).Error())

	mOff, offBuf, offEntry := newMattermostExclusionFixture(t, "RedactMessageLogs = \"off\"\n")
	offEntry.Logger.SetLevel(logrus.TraceLevel)
	mOff.logWsWorkItem(t.Context(), &matterclient.Message{Raw: rawEv}, logrus.DebugLevel, offEntry)
	assert.Contains(t, offBuf.String(), secretMsg)
}
