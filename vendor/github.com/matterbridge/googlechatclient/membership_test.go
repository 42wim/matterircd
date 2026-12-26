package googlechatclient

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type membershipRoundTripFunc func(*http.Request) (*http.Response, error)

func (f membershipRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeProtoTestResponse(body []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func newTestMembershipClient(rt membershipRoundTripFunc) *Client {
	c := New(Credentials{})
	c.User = &User{ID: "u-me", DisplayName: "Me"}
	c.httpClient = &http.Client{Transport: rt}

	return c
}

func buildProtoReadState(membershipState, hideTimeUsec, lastHeadUsec uint64) []byte {
	var rs []byte
	if hideTimeUsec > 0 {
		rs = appendVarintField(rs, 9, hideTimeUsec)
	}

	if membershipState != 0 {
		rs = appendVarintField(rs, 16, membershipState)
	}

	if lastHeadUsec > 0 {
		rs = appendVarintField(rs, 29, lastHeadUsec)
	}

	return rs
}

func buildProtoMembership(ref protoGroupRef, userID string, state, role uint64) []byte {
	mid := appendBytesField(nil, 1, encodeMemberID(userID, ""))
	mid = appendBytesField(mid, 3, encodeGroupID(ref))

	m := appendBytesField(nil, 1, mid)
	if state != 0 {
		m = appendVarintField(m, 3, state)
	}

	if role != 0 {
		m = appendVarintField(m, 5, role)
	}

	return m
}

func buildProtoGetGroupResp(ref protoGroupRef, name string, attrType, membershipState uint64, memberIDs []string) []byte {
	g := appendBytesField(nil, 1, encodeGroupID(ref))
	g = appendStringField(g, 2, name)

	if attrType != 0 {
		g = appendVarintField(g, 33, attrType)
	}

	if rs := buildProtoReadState(membershipState, 0, 0); len(rs) > 0 {
		g = appendBytesField(g, 12, rs)
	}

	resp := appendBytesField(nil, 1, g)
	for _, uid := range memberIDs {
		resp = appendBytesField(resp, 7, encodeMemberID(uid, ""))
	}

	return resp
}

func buildProtoListMembersResp(ref protoGroupRef, memberIDs []string) []byte {
	var resp []byte
	for _, uid := range memberIDs {
		resp = appendBytesField(resp, 1, buildProtoMembership(ref, uid, protoMembershipJoined, 0))
	}

	return resp
}

func buildProtoWorldResp(items [][]byte, hasMore bool) []byte {
	var section []byte
	for _, item := range items {
		section = appendBytesField(section, 2, item)
	}

	if hasMore {
		section = appendVarintField(section, 5, 1)
	}

	return appendBytesField(nil, 1, section)
}

func buildProtoWorldItem(ref protoGroupRef, name string, attrType, membershipState uint64, previewUserIDs []string) []byte {
	item := appendBytesField(nil, 1, encodeGroupID(ref))
	item = appendStringField(item, 10, name)

	if attrType != 0 {
		item = appendVarintField(item, 27, attrType)
	}

	if rs := buildProtoReadState(membershipState, 0, 0); len(rs) > 0 {
		item = appendBytesField(item, 4, rs)
	}

	if len(previewUserIDs) > 0 {
		var nameUsers []byte
		for _, uid := range previewUserIDs {
			nameUsers = appendBytesField(nameUsers, 1, encodeUserID(uid))
		}

		item = appendBytesField(item, 18, nameUsers)
	}

	return item
}

func TestIsChannelMemberSelfUsesJoinedChannelsWithoutRoster(t *testing.T) {
	c := newTestMembershipClient(nil)

	// Space joined via paginated_world where preview members do not contain self
	// (e.g., large >2000-member Space or before list_members runs).
	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space-large",
		Type:            ConversationSpace,
		DisplayName:     "Large Space",
		Members:         []string{"u-alice", "u-bob"},
		MembershipState: protoMembershipJoined,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space-invited",
		Type:            ConversationSpace,
		DisplayName:     "Invited Space",
		Members:         []string{"u-me", "u-alice"},
		MembershipState: protoMembershipInvited,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space-not-member",
		Type:            ConversationSpace,
		DisplayName:     "Preview Space",
		Members:         []string{"u-me", "u-alice"},
		MembershipState: protoMembershipNotAMember,
	})
	c.Users.mu.Unlock()

	if !c.IsChannelMember("space-large", "u-me") {
		t.Fatal("expected self to be a member of space-large via joinedChannels without full roster")
	}

	if !c.IsChannelMember("space-large", "u-alice") {
		t.Fatal("expected non-self user u-alice to be checked via channelMembers")
	}

	if c.IsChannelMember("space-large", "u-charlie") {
		t.Fatal("expected unknown non-self user u-charlie not to be reported as member")
	}

	if c.IsChannelMember("space-invited", "u-me") {
		t.Fatal("expected invited-only space not to report self as joined member")
	}

	if c.IsChannelMember("space-not-member", "u-me") {
		t.Fatal("expected NotAMember space not to report self as joined member")
	}
}

func TestLeaveChannelAndTouchConversationMembershipTransitions(t *testing.T) {
	c := newTestMembershipClient(func(req *http.Request) (*http.Response, error) {
		return makeProtoTestResponse(nil), nil
	})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space-1",
		IsDMGroup:       false,
		Type:            ConversationSpace,
		DisplayName:     "Eng",
		Members:         []string{"u-me", "u-alice"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.membersSynced["space-1"] = struct{}{}
	c.storeConversationLocked(&Conversation{
		ID:              "dm-1",
		IsDMGroup:       true,
		Type:            ConversationDM,
		Members:         []string{"u-me", "u-alice"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	err := c.LeaveChannel(t.Context(), "space-1")
	if err != nil {
		t.Fatalf("LeaveChannel(space-1) failed: %v", err)
	}

	if c.IsChannelMember("space-1", "u-me") {
		t.Fatal("expected IsChannelMember to be false immediately after LeaveChannel(space-1)")
	}

	if slices.Contains(c.GetChannelMembers("space-1"), "u-me") {
		t.Fatal("expected self removed from space-1 member list on LeaveChannel")
	}

	// Touching a left Space must not clear IsHidden or resurrect joinedChannels.
	if c.touchConversation("space-1", 5000) {
		t.Fatal("expected touchConversation on a left Space to return false")
	}

	if conv := c.GetChannel("space-1"); conv == nil || !conv.IsHidden {
		t.Fatalf("expected left Space to remain IsHidden=true after touchConversation, got %+v", conv)
	}

	if c.IsChannelMember("space-1", "u-me") {
		t.Fatal("expected touchConversation not to restore joinedChannels for a left Space")
	}

	// Hiding a DM removes it from joinedChannels, and an incoming message restores it.
	err = c.LeaveChannel(t.Context(), "dm-1")
	if err != nil {
		t.Fatalf("LeaveChannel(dm-1) failed: %v", err)
	}

	if c.IsChannelMember("dm-1", "u-me") {
		t.Fatal("expected hidden DM not to report joined")
	}

	if !c.touchConversation("dm-1", 6000) {
		t.Fatal("expected touchConversation to report DM was hidden")
	}

	if !c.IsChannelMember("dm-1", "u-me") {
		t.Fatal("expected touchConversation on hidden DM to restore joinedChannels")
	}
}

func TestHandleMembershipChangedUpdatesSelfJoinedChannels(t *testing.T) {
	c := newTestMembershipClient(nil)

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space-2",
		Type:            ConversationSpace,
		DisplayName:     "Ops",
		Members:         []string{"u-me", "u-alice"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	c.handleMembershipChangedBody(&protoEvent{Group: protoGroupRef{ID: "space-2"}}, &protoEventBody{
		Membership: &protoMembership{
			Group:  protoGroupRef{ID: "space-2"},
			UserID: "u-me",
			State:  protoMembershipNotAMember,
		},
	})

	if c.IsChannelMember("space-2", "u-me") {
		t.Fatal("expected self NotAMember event to clear joinedChannels")
	}

	c.handleMembershipChangedBody(&protoEvent{Group: protoGroupRef{ID: "space-2"}}, &protoEventBody{
		Membership: &protoMembership{
			Group:  protoGroupRef{ID: "space-2"},
			UserID: "u-me",
			State:  protoMembershipJoined,
		},
	})

	if !c.IsChannelMember("space-2", "u-me") {
		t.Fatal("expected self Joined event to restore joinedChannels")
	}
}

func TestSyncConversationMetadataSkipsListMembers(t *testing.T) {
	var (
		getGroupCalls    atomic.Int32
		listMembersCalls atomic.Int32
	)

	spaceRef := protoGroupRef{ID: "space-meta", IsDM: false}

	c := newTestMembershipClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/api/get_group"):
			getGroupCalls.Add(1)

			body := buildProtoGetGroupResp(spaceRef, "Meta Space", protoAttrFlatRoom, protoMembershipJoined, []string{"u-alice"})

			return makeProtoTestResponse(body), nil
		case strings.Contains(req.URL.Path, "/api/list_members"):
			listMembersCalls.Add(1)

			return makeProtoTestResponse(nil), nil
		default:
			return makeProtoTestResponse(nil), nil
		}
	})

	conv, err := c.SyncConversationMetadata(t.Context(), "space-meta")
	if err != nil {
		t.Fatalf("SyncConversationMetadata failed: %v", err)
	}

	if conv == nil || conv.DisplayName != "Meta Space" {
		t.Fatalf("unexpected metadata conv: %+v", conv)
	}

	if getGroupCalls.Load() != 1 || listMembersCalls.Load() != 0 {
		t.Fatalf("unexpected RPC counts: get_group=%d list_members=%d", getGroupCalls.Load(), listMembersCalls.Load())
	}

	if !c.IsChannelMember("space-meta", "u-me") {
		t.Fatal("expected IsChannelMember to be true right after SyncConversationMetadata")
	}
}

func TestSyncConversationMetadataNonJoinedAndDMReopen(t *testing.T) {
	notMemberRef := protoGroupRef{ID: "space-preview", IsDM: false}
	dmRef := protoGroupRef{ID: "dm-reopen", IsDM: true}

	c := newTestMembershipClient(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/get_group") {
			// Return a group with nil ReadState and self MembershipState=NotAMember via Memberships.
			g := appendBytesField(nil, 1, encodeGroupID(notMemberRef))
			g = appendStringField(g, 2, "Preview Only")
			g = appendVarintField(g, 33, protoAttrFlatRoom)

			resp := appendBytesField(nil, 1, g)
			resp = appendBytesField(resp, 4, buildProtoMembership(notMemberRef, "u-me", protoMembershipNotAMember, 0))

			return makeProtoTestResponse(resp), nil
		}

		return makeProtoTestResponse(nil), nil
	})

	conv, err := c.SyncConversationMetadata(t.Context(), "space-preview")
	if err != nil {
		t.Fatalf("SyncConversationMetadata(space-preview) failed: %v", err)
	}

	if conv == nil || conv.MembershipState != protoMembershipNotAMember {
		t.Fatalf("unexpected membership state on preview space: %+v", conv)
	}

	if c.IsChannelMember("space-preview", "u-me") {
		t.Fatal("expected preview space with NotAMember to stay out of joinedChannels")
	}

	// Reopening a previously hidden DM via mergeGetGroupResponse with nil ReadState and self Joined membership.
	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:        dmRef.ID,
		IsDMGroup: true,
		Type:      ConversationDM,
		Members:   []string{"u-me", "u-alice"},
		IsHidden:  true,
	})
	c.Users.mu.Unlock()

	reopened := c.mergeGetGroupResponse(dmRef.ID, dmRef, &protoGetGroupResp{
		Group: &protoGroup{Group: dmRef, AttrGroupType: protoAttrOneToOneHumanDM},
		Memberships: []protoMembership{
			{Group: dmRef, UserID: "u-me", State: protoMembershipJoined},
			{Group: dmRef, UserID: "u-alice", State: protoMembershipJoined},
		},
	})
	if reopened == nil || reopened.IsHidden || !c.IsChannelMember(dmRef.ID, "u-me") {
		t.Fatalf("expected hidden DM reopened via Memberships, got %+v", reopened)
	}
}

func waitForMemberSyncWaiters(c *Client, convID string, want int) {
	for {
		c.memberSyncMu.Lock()
		call := c.memberSyncInFlight[convID]
		waiters := 0

		if call != nil {
			waiters = call.waiters
		}

		c.memberSyncMu.Unlock()

		if waiters >= want {
			return
		}
	}
}

func TestSyncConversationMembersDeduplicatesAndCaches(t *testing.T) {
	var listMembersCalls atomic.Int32

	spaceRef := protoGroupRef{ID: "space-sync", IsDM: false}
	listStarted := make(chan struct{})
	releaseList := make(chan struct{})

	c := newTestMembershipClient(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/list_members") {
			if listMembersCalls.Add(1) == 1 {
				close(listStarted)
				<-releaseList
			}

			body := buildProtoListMembersResp(spaceRef, []string{"u-me", "u-alice", "u-bob"})

			return makeProtoTestResponse(body), nil
		}

		return makeProtoTestResponse(nil), nil
	})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space-sync",
		Type:            ConversationSpace,
		DisplayName:     "Sync Space",
		Members:         []string{"u-alice"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	var (
		wg         sync.WaitGroup
		res        = make([][]string, 2)
		err0, err1 error
	)

	wg.Go(func() {
		res[0], err0 = c.SyncConversationMembers(t.Context(), "space-sync")
	})

	<-listStarted

	wg.Go(func() {
		res[1], err1 = c.SyncConversationMembers(t.Context(), "space-sync")
	})

	waitForMemberSyncWaiters(c, "space-sync", 1)

	close(releaseList)
	wg.Wait()

	if err0 != nil || err1 != nil {
		t.Fatalf("SyncConversationMembers errors: %v / %v", err0, err1)
	}

	if listMembersCalls.Load() != 1 {
		t.Fatalf("concurrent SyncConversationMembers should deduplicate list_members, got %d calls", listMembersCalls.Load())
	}

	if len(res[0]) != 3 || len(res[1]) != 3 {
		t.Fatalf("expected 3 members from both callers, got %v and %v", res[0], res[1])
	}

	cached, err := c.SyncConversationMembers(t.Context(), "space-sync")
	if err != nil {
		t.Fatalf("cached SyncConversationMembers failed: %v", err)
	}

	if len(cached) != 3 || listMembersCalls.Load() != 1 {
		t.Fatalf("expected cached roster without extra list_members, got len=%d calls=%d", len(cached), listMembersCalls.Load())
	}
}

func TestSyncConversationMembersLeaderCancelHandoffAndLeaveRace(t *testing.T) {
	var listMembersCalls atomic.Int32

	spaceRef := protoGroupRef{ID: "space-handoff", IsDM: false}
	firstStarted := make(chan struct{})

	c := newTestMembershipClient(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/list_members") {
			if listMembersCalls.Add(1) == 1 {
				close(firstStarted)
				<-req.Context().Done()

				return nil, req.Context().Err()
			}

			body := buildProtoListMembersResp(spaceRef, []string{"u-me", "u-alice"})

			return makeProtoTestResponse(body), nil
		}

		return makeProtoTestResponse(nil), nil
	})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              spaceRef.ID,
		Type:            ConversationSpace,
		DisplayName:     "Handoff Space",
		Members:         []string{"u-alice"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	leaderCtx, cancelLeader := context.WithCancel(t.Context())

	var (
		wg               sync.WaitGroup
		leaderErr        error
		waiterErr        error
		waiterMemberList []string
	)

	wg.Go(func() {
		_, leaderErr = c.SyncConversationMembers(leaderCtx, spaceRef.ID)
	})

	<-firstStarted

	wg.Go(func() {
		waiterMemberList, waiterErr = c.SyncConversationMembers(t.Context(), spaceRef.ID)
	})

	waitForMemberSyncWaiters(c, spaceRef.ID, 1)

	cancelLeader()
	wg.Wait()

	if leaderErr == nil {
		t.Fatal("expected canceled leader to return error")
	}

	if waiterErr != nil || len(waiterMemberList) != 2 {
		t.Fatalf("expected healthy waiter to take over after leader cancellation, got members=%v err=%v", waiterMemberList, waiterErr)
	}

	// Verify LeaveChannel racing with an in-flight list_members does not store stale membersSynced.
	leaveRef := protoGroupRef{ID: "space-leave-race", IsDM: false}
	leaveFetchStarted := make(chan struct{})
	releaseLeaveFetch := make(chan struct{})

	c2 := newTestMembershipClient(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/list_members") {
			close(leaveFetchStarted)
			<-releaseLeaveFetch

			body := buildProtoListMembersResp(leaveRef, []string{"u-me", "u-alice"})

			return makeProtoTestResponse(body), nil
		}

		return makeProtoTestResponse(nil), nil
	})

	c2.Users.mu.Lock()
	c2.storeConversationLocked(&Conversation{
		ID:              leaveRef.ID,
		Type:            ConversationSpace,
		DisplayName:     "Race Space",
		Members:         []string{"u-me", "u-alice"},
		MembershipState: protoMembershipJoined,
	})
	c2.Users.mu.Unlock()

	var raceWG sync.WaitGroup

	raceWG.Go(func() {
		_, _ = c2.SyncConversationMembers(t.Context(), leaveRef.ID)
	})

	<-leaveFetchStarted

	err := c2.LeaveChannel(t.Context(), leaveRef.ID)
	if err != nil {
		t.Fatalf("LeaveChannel failed: %v", err)
	}

	close(releaseLeaveFetch)
	raceWG.Wait()

	c2.Users.mu.RLock()
	_, synced := c2.Users.membersSynced[leaveRef.ID]
	c2.Users.mu.RUnlock()

	if synced {
		t.Fatal("stale in-flight list_members must not mark membersSynced after LeaveChannel")
	}

	if slices.Contains(c2.GetChannelMembers(leaveRef.ID), "u-me") {
		t.Fatal("stale in-flight list_members must not re-add self after LeaveChannel")
	}
}

func TestUpdateChannelsReconcilesLeftSpacesPreservingConcurrentJoins(t *testing.T) {
	keptRef := protoGroupRef{ID: "space-kept", IsDM: false}

	var c *Client

	c = newTestMembershipClient(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/paginated_world") {
			// Simulate a concurrent self-join arriving while paginated_world is in flight.
			c.addChannelMemberLocal("space-concurrent", "u-me", false)

			item := buildProtoWorldItem(keptRef, "Kept Space", protoAttrFlatRoom, protoMembershipJoined, []string{"u-me", "u-alice"})

			return makeProtoTestResponse(buildProtoWorldResp([][]byte{item}, false)), nil
		}

		return makeProtoTestResponse(nil), nil
	})

	c.Users.mu.Lock()
	c.storeConversationLocked(&Conversation{
		ID:              "space-left-offline",
		Type:            ConversationSpace,
		DisplayName:     "Old Space",
		Members:         []string{"u-me"},
		MembershipState: protoMembershipJoined,
	})
	c.storeConversationLocked(&Conversation{
		ID:              "space-kept",
		Type:            ConversationSpace,
		DisplayName:     "Kept Space",
		Members:         []string{"u-me", "u-alice"},
		MembershipState: protoMembershipJoined,
	})
	c.Users.mu.Unlock()

	err := c.UpdateChannels(context.Background())
	if err != nil {
		t.Fatalf("UpdateChannels failed: %v", err)
	}

	if c.IsChannelMember("space-left-offline", "u-me") {
		t.Fatal("expected space left offline to be pruned from joinedChannels after full paginated_world sync")
	}

	if c.touchConversation("space-left-offline", 9000) || c.IsChannelMember("space-left-offline", "u-me") {
		t.Fatal("expected space pruned during full paginated_world sync not to be resurrected by touchConversation")
	}

	if !c.IsChannelMember("space-kept", "u-me") {
		t.Fatal("expected space-kept to remain joined")
	}

	if !c.IsChannelMember("space-concurrent", "u-me") {
		t.Fatal("expected concurrently joined space not to be pruned by UpdateChannels reconciliation")
	}
}
