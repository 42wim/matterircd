package mattermost

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/stretchr/testify/assert"
)

func TestMattermostStage1EditDeleteCacheHygiene(t *testing.T) {
	const (
		chID   = "ch000000000000000000000001"
		meID   = "me000000000000000000000000"
		rootID = "rootpost000000000000000001"
		repID  = "replypst000000000000000002"
	)

	// 1. DisableShowOwnModified = true: own edit updates msgLastSentCache + evicts msgParentCache;
	//    own delete evicts BOTH msgParentCache and msgLastSentCache (never re-inserts deleted post).
	m, _, entry := newMattermostExclusionFixture(t, "[mattermost]\nDisableShowOwnModified = true\n")
	m.msgParentCache.Add(repID, CachedPost{ReplyMsg: " (re @alice: original)"})

	post := &model.Post{
		Id:        repID,
		RootId:    rootID,
		ChannelId: chID,
		UserId:    meID,
		Message:   "original reply",
		Props:     model.StringInterface{"matterircd_" + meID: m.instanceTag},
	}

	evPosted := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", chID, "", nil, "")
	assert.True(t, m.wsActionPostSkip(t.Context(), post, evPosted, false, false, entry))
	assert.Len(t, m.GetLastSentMsgs(), 1)
	assert.Contains(t, m.GetLastSentMsgs()[0], "original reply")

	edited := post.Clone()
	edited.Message = "edited reply"
	evEdited := model.NewWebSocketEvent(model.WebsocketEventPostEdited, "team-main", chID, "", nil, "")
	assert.True(t, m.wsActionPostSkip(t.Context(), edited, evEdited, false, false, entry))
	assert.False(t, m.msgParentCache.Contains(repID))
	assert.Contains(t, m.GetLastSentMsgs()[0], "edited reply")

	evDeleted := model.NewWebSocketEvent(model.WebsocketEventPostDeleted, "team-main", chID, "", nil, "")
	assert.True(t, m.wsActionPostSkip(t.Context(), edited, evDeleted, false, false, entry))
	assert.False(t, m.msgParentCache.Contains(repID))
	assert.Empty(t, m.GetLastSentMsgs())

	// 2. DisableShowOwnModified = false (default): own edit refreshes msgLastSentCache; delete evicts it.
	m2, _, entry2 := newMattermostExclusionFixture(t, "")
	assert.True(t, m2.wsActionPostSkip(t.Context(), post, evPosted, false, false, entry2))
	assert.Contains(t, m2.GetLastSentMsgs()[0], "original reply")

	evEdited.Add("channel_type", string(model.ChannelTypeOpen))
	m2.handleWsActionPost(t.Context(), evEdited, edited, nil, entry2)
	assert.Contains(t, m2.GetLastSentMsgs()[0], "edited reply")

	evDeleted.Add("channel_type", string(model.ChannelTypeOpen))
	m2.handleWsActionPost(t.Context(), evDeleted, edited, nil, entry2)
	assert.Empty(t, m2.GetLastSentMsgs())
}

func TestMattermostStage1GetPostCrossChannelGuard(t *testing.T) {
	const (
		chA    = "ch000000000000000000000001"
		chB    = "ch000000000000000000000002"
		postID = "post0000000000000000000001"
		meID   = "11111111111111111111111111"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if strings.HasSuffix(r.URL.Path, "/posts/"+postID) {
			_, _ = w.Write([]byte(`{"id":"` + postID + `","channel_id":"` + chA + `","user_id":"` + meID + `","message":"secret dm"}`))

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	m, _, _ := newMattermostExclusionFixture(t, "")
	m.mc.Client = model.NewAPIv4Client(srv.URL)

	// Invalid post ID rejected before REST call.
	_, err := m.GetPost(t.Context(), chA, "not-a-valid-id")
	if err == nil {
		t.Fatal("expected error for invalid post ID")
	}

	// Cross-channel quote rejected.
	_, err = m.GetPost(t.Context(), chB, postID)
	if err == nil {
		t.Fatal("expected error for cross-channel post ID")
	}

	// Same-channel quote succeeds.
	qp, err := m.GetPost(t.Context(), chA, postID)
	if err != nil || qp == nil {
		t.Fatalf("expected same-channel GetPost success, got (%+v, %v)", qp, err)
	}

	assert.Equal(t, postID, qp.ID)
	assert.Equal(t, "secret dm", qp.Text)
}

func TestMattermostStage1ChannelLookupJoinPartDMAndListArchived(t *testing.T) {
	const (
		meID    = "me000000000000000000000000"
		botID   = "55n7z5xprfrj5qza7m1rqj7zpe"
		otherOp = "ch000000000000000000000003"
		dmChID  = "dm000000000000000000000001"
		archID  = "ch000000000000000000000099"
	)

	m, _, _ := newMattermostExclusionFixture(t, "")
	dmName := botID + "__" + meID

	// Multi-team team/channel lookup resolves secondary team channel.
	assert.Equal(t, otherOp, m.GetChannelID(t.Context(), "#other/ops", "team-main"))
	assert.Equal(t, otherOp, m.GetChannelID(t.Context(), "other/ops", "team-main"))

	// Explicit #dmName and empty names are rejected.
	assert.Empty(t, m.GetChannelID(t.Context(), "#"+dmName, "team-main"))
	assert.Empty(t, m.GetChannelID(t.Context(), "", "team-main"))
	assert.Empty(t, m.GetChannelID(t.Context(), "#", "team-main"))

	// Unprefixed DM lookup still resolves the DM channel.
	assert.Equal(t, dmChID, m.GetChannelID(t.Context(), dmName, ""))

	// Join and Part reject 1:1 DMs and empty IDs.
	_, _, err := m.Join(t.Context(), "#"+dmName)
	if err == nil {
		t.Fatal("expected Join to reject 1:1 DM")
	}

	err = m.Part(t.Context(), "")
	if err == nil {
		t.Fatal("expected Part to reject empty channel ID")
	}

	err = m.Part(t.Context(), dmChID)
	if err == nil {
		t.Fatal("expected Part to reject 1:1 DM")
	}

	// List excludes soft-deleted/archived channels (DeleteAt > 0).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(r.URL.Path, "/teams/team-main/channels"):
			_, _ = w.Write([]byte(`[{"id":"` + archID + `","team_id":"team-main","name":"archived","type":"O","delete_at":1700000000000},{"id":"ch000000000000000000000098","team_id":"team-main","name":"active","type":"O","header":"live"}]`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	m.mc.Client = model.NewAPIv4Client(srv.URL)

	listed, err := m.List(t.Context())
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}

	assert.Contains(t, listed, "#active")
	assert.NotContains(t, listed, "#archived")
}

func TestMattermostStage1CreateAtChannelDeletedEmptyPostAndDMUser(t *testing.T) {
	const (
		chID    = "ch000000000000000000000001"
		dmChID  = "dm000000000000000000000001"
		meID    = "me000000000000000000000000"
		aliceID = "11111111111111111111111111"
		botID   = "55n7z5xprfrj5qza7m1rqj7zpe"
		ghost   = "99999999999999999999999999"
	)

	m, _, entry := newMattermostExclusionFixture(t, "")

	// 1. Live user_added and user_removed populate non-zero CreateAt.
	evAdd := model.NewWebSocketEvent(model.WebsocketEventUserAdded, "team-main", chID, "", nil, "")
	evAdd.Add("user_id", aliceID)
	m.handleWsActionUserAdded(t.Context(), evAdd, nil, entry)

	addEv := <-m.eventChan
	if data, ok := addEv.Data.(*bridge.ChannelAddEvent); assert.True(t, ok) {
		assert.Positive(t, data.CreateAt)
	}

	evRem := model.NewWebSocketEvent(model.WebsocketEventUserRemoved, "team-main", chID, "", nil, "")
	evRem.Add("user_id", aliceID)
	evRem.Add("remover_id", meID)
	m.handleWsActionUserRemoved(t.Context(), evRem, nil, entry)

	remEv := <-m.eventChan
	if data, ok := remEv.Data.(*bridge.ChannelRemoveEvent); assert.True(t, ok) {
		assert.Positive(t, data.CreateAt)
	}

	// 2. handleWsActionChannelDeleted falls back to broadcast.ChannelId and drops empty IDs.
	evDelEmpty := model.NewWebSocketEvent(model.WebsocketEventChannelDeleted, "team-main", "", "", nil, "")
	m.handleWsActionChannelDeleted(t.Context(), evDelEmpty, nil, entry)
	assert.Empty(t, m.eventChan)

	evDelBcast := model.NewWebSocketEvent(model.WebsocketEventChannelDeleted, "team-main", chID, "", nil, "")
	m.handleWsActionChannelDeleted(t.Context(), evDelBcast, nil, entry)

	delEv := <-m.eventChan
	if data, ok := delEv.Data.(*bridge.ChannelDeleteEvent); assert.True(t, ok) {
		assert.Equal(t, chID, data.ChannelID)
	}

	// 3. Truly empty live post (empty text, no files) is dropped.
	emptyPost := &model.Post{Id: "empty000000000000000000001", ChannelId: chID, UserId: aliceID}
	evEmpty := model.NewWebSocketEvent(model.WebsocketEventPosted, "team-main", chID, "", nil, "")
	evEmpty.Add("channel_type", string(model.ChannelTypeOpen))
	m.handleWsActionPost(t.Context(), evEmpty, emptyPost, nil, entry)
	assert.Empty(t, m.eventChan)

	// 4. DM ephemeral_message without channel_type routes as direct_message.
	ephPost := &model.Post{Id: "ephem000000000000000000001", ChannelId: dmChID, UserId: botID, Message: "only you can see this"}
	evEph := model.NewWebSocketEvent(model.WebsocketEventEphemeralMessage, "", dmChID, "", nil, "")
	m.handleWsActionPost(t.Context(), evEph, ephPost, nil, entry)

	ephEv := <-m.eventChan
	assert.Equal(t, "direct_message", ephEv.Type)

	// 5. GetDMUser returns nil on unresolved peer instead of empty &bridge.UserInfo{}.
	assert.Nil(t, m.GetDMUser(t.Context(), meID+"__"+ghost))
}

func TestMattermostStage1GetServerVersionSkipTLSVerifyAndUserAgent(t *testing.T) {
	var gotUA string

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("X-Version-Id", "10.2.0.1234")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	host := strings.TrimPrefix(srv.URL, "https://")
	m, _, _ := newMattermostExclusionFixture(t, "[mattermost]\nSkipTLSVerify = true\n")

	ver := getServerVersion(t.Context(), m.cfg, bridge.Credentials{Server: host})
	assert.Equal(t, "10.2.0.1234", ver)
	assert.Equal(t, config.UserAgent, gotUA)
}

func TestMattermostStage1ModifyPostParentCacheJoinValidationAndDMHeaderSelf(t *testing.T) {
	const (
		chID    = "ch000000000000000000000001"
		dmChID  = "dm000000000000000000000001"
		meID    = "me000000000000000000000000"
		botID   = "55n7z5xprfrj5qza7m1rqj7zpe"
		rootID  = "rootpost000000000000000001"
		repID   = "replypst000000000000000002"
		ghostID = "99999999999999999999999999"
		badPost = "ghostpst000000000000000003"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/posts/"+repID):
			_, _ = w.Write([]byte(`{"status":"OK"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/posts/"+badPost):
			_, _ = w.Write([]byte(`{"id":"` + badPost + `","channel_id":"` + chID + `","user_id":"` + ghostID + `","message":"hello"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	m, _, entry := newMattermostExclusionFixture(t, "[mattermost]\nPreferNickname = true\n")
	m.mc.Client = model.NewAPIv4Client(srv.URL)

	// 1. ModifyPost delete evicts threaded reply keyed under rootID in msgLastSentCache.
	m.msgLastSentCache.Add(rootID, lastSentEntry{postID: repID, summary: "town-square: reply"})

	err := m.ModifyPost(t.Context(), repID, "")
	if err != nil {
		t.Fatalf("ModifyPost delete failed: %v", err)
	}

	assert.Empty(t, m.GetLastSentMsgs())

	// 2. getCachedPostInfo (via formatMessageLogged) does not poison msgParentCache when post author cannot be resolved.
	replyToBad := &model.Post{Id: "repbad00000000000000000001", ChannelId: chID, RootId: badPost, UserId: meID, Message: "reply"}
	formatted := m.formatMessageLogged(t.Context(), replyToBad, string(model.WebsocketEventPosted), false, entry)
	assert.Equal(t, "reply", formatted)
	assert.False(t, m.msgParentCache.Contains(badPost))

	// 3. Join rejects malformed empty team/channel segments around '/'.
	_, _, err = m.Join(t.Context(), "#/ops")
	if err == nil {
		t.Fatal("expected Join to reject empty team segment")
	}

	_, _, err = m.Join(t.Context(), "#other/")
	if err == nil {
		t.Fatal("expected Join to reject empty channel segment")
	}

	// 4. buildSystemDMEvent matches extraProps["username"] against me.Username (not me.Nick)
	//    so PreferNickname colliding with peer's Username does not misattribute peer's header change to self.
	m.mc.UpdateUser(&model.User{Id: botID, Username: "is-flux-bot"})
	m.mc.Lock()
	m.mc.User.Nickname = "is-flux-bot"
	m.mc.Unlock()

	hdrPost := &model.Post{
		Id:        "hdrpost0000000000000000001",
		ChannelId: dmChID,
		UserId:    meID,
		Type:      model.PostTypeHeaderChange,
		Props: model.StringInterface{
			"username":   "is-flux-bot",
			"new_header": "peer topic",
		},
	}
	evHdr := model.NewWebSocketEvent(model.WebsocketEventPosted, "", dmChID, "", nil, "")
	evHdr.Add("channel_type", string(model.ChannelTypeDirect))
	evHdr.Add("channel_name", botID+"__"+meID)
	m.handleWsActionPost(t.Context(), evHdr, hdrPost, nil, entry)

	dmEv := <-m.eventChan
	if data, ok := dmEv.Data.(*bridge.DirectMessageEvent); assert.True(t, ok) {
		assert.Equal(t, botID, data.Sender.User)
		assert.Equal(t, meID, data.Receiver.User)
	}
}
