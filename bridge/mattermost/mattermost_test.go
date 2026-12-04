package mattermost

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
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

	assert.Equal(t, testChannelID, postEventChannelID(ev))

	// Explicit broadcast channel_id takes precedence.
	evWithBroadcast := model.NewWebSocketEvent(model.WebsocketEventPosted, "", "broadcast-ch", "", nil, "")
	evWithBroadcast.Add("post", string(rawPost))

	assert.Equal(t, "broadcast-ch", postEventChannelID(evWithBroadcast))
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
	item2 := <-workChan
	itemOther := <-workChan

	// Run item2, itemBad, and itemOther sequentially on the same goroutine before item1 finishes:
	// item2 must park without blocking the worker, and itemOther must emit immediately.
	m.handleWsActionPost(ctx, item2.msg.Raw, item2.turn, logger)
	m.handleWsActionPost(ctx, itemBad.msg.Raw, itemBad.turn, logger)
	m.handleWsActionPost(ctx, itemOther.msg.Raw, itemOther.turn, logger)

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

	m.handleWsActionPost(ctx, item1.msg.Raw, item1.turn, logger)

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
