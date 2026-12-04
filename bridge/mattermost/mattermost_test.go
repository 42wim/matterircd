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

	assert.Nil(t, o.acquire("", done))

	t1 := o.acquire("chA", done)
	t2 := o.acquire("chA", done)
	t3 := o.acquire("chA", done)
	tB := o.acquire("chB", done)

	// Independent channel does not wait on chA.
	assert.True(t, tB.wait(ctx, done))
	tB.release()

	t2Ready := make(chan struct{})

	go func() {
		if t2.wait(ctx, done) {
			close(t2Ready)
		}
	}()

	select {
	case <-t2Ready:
		t.Fatal("t2 proceeded before t1 released")
	case <-time.After(20 * time.Millisecond):
	}

	assert.True(t, t1.wait(ctx, done))
	t1.release()
	<-t2Ready

	// Even if t2 skips without emitting, releasing it unblocks t3.
	t2.release()
	assert.True(t, t3.wait(ctx, done))
	t3.release()

	o.mu.Lock()
	assert.Empty(t, o.tails)
	o.mu.Unlock()
}

func TestChannelOrdererWaitUnblocksOnCancelAndDone(t *testing.T) {
	var o channelOrderer

	done := make(chan struct{})

	t1 := o.acquire("chCancel", done)
	t2 := o.acquire("chCancel", done)
	t3 := o.acquire("chCancel", done)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.False(t, t2.wait(ctx, done))

	close(done)

	assert.False(t, t3.wait(context.Background(), done))
	t2.release()
	t3.release()
	t1.release()

	o.mu.Lock()
	assert.Empty(t, o.tails)
	o.mu.Unlock()
}

func newTestWsPostMessage(t *testing.T, id, text string) *matterclient.Message {
	t.Helper()

	rawPost, err := json.Marshal(&model.Post{
		Id:        id,
		ChannelId: testChannelID,
		UserId:    "user1",
		CreateAt:  1000,
		Message:   text,
	})
	if err != nil {
		t.Fatal(err)
	}

	ev := model.NewWebSocketEvent(model.WebsocketEventPosted, "", testChannelID, "", nil, "")
	ev.Add("post", string(rawPost))

	return &matterclient.Message{Raw: ev}
}

func TestDispatchWsMessagesOrdersSameChannelPosts(t *testing.T) {
	m := newTestMattermost(t)
	m.eventChan = make(chan *bridge.Event, 8)
	m.done = make(chan struct{})
	m.mc.MessageChan = make(chan *matterclient.Message, 8)

	// Send post1, a malformed post (returns early without sending), and post2.
	m.mc.MessageChan <- newTestWsPostMessage(t, "p1", "first")

	badEv := model.NewWebSocketEvent(model.WebsocketEventPosted, "", testChannelID, "", nil, "")
	badEv.Add("post", "{not-json")

	m.mc.MessageChan <- &matterclient.Message{Raw: badEv}

	m.mc.MessageChan <- newTestWsPostMessage(t, "p2", "second")

	ctx, cancel := context.WithCancel(context.Background())
	quitChan := make(chan struct{})
	workChan := make(chan wsWorkItem)

	go m.dispatchWsMessages(ctx, quitChan, workChan)

	item1 := <-workChan
	itemBad := <-workChan
	item2 := <-workChan

	// Run item2 and itemBad concurrently before item1 finishes; item2 must still commit after item1.
	done2 := make(chan struct{})
	go func() {
		defer close(done2)

		m.handleWsActionPost(ctx, item2.msg.Raw, item2.turn, logger)
	}()

	m.handleWsActionPost(ctx, itemBad.msg.Raw, itemBad.turn, logger)

	select {
	case ev := <-m.eventChan:
		t.Fatalf("post 2 committed before post 1: %+v", ev)
	case <-time.After(25 * time.Millisecond):
	}

	m.handleWsActionPost(ctx, item1.msg.Raw, item1.turn, logger)
	<-done2

	cancel()
	close(quitChan)

	ev1 := <-m.eventChan
	ev2 := <-m.eventChan

	assert.Equal(t, []string{"p1", "p2"}, testMessageIDs([]*bridge.Event{ev1, ev2}))
}
