package rocketchatclient

import (
	"cmp"
	"slices"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

type seenMessageMeta struct {
	text     string
	editedAt int64
	pinned   bool
}

type statusVerification struct {
	at       int64
	activity int64
}

type stateCache struct {
	mu sync.RWMutex

	usersByID         map[string]*User
	usersByName       map[string]*User
	lastActivity      map[string]int64
	liveActivity      map[string]bool
	statusRESTFetched map[string]int64
	statusVerified    map[string]statusVerification
	roomsByID         map[string]*Room
	subsByRoomID      map[string]*Subscription
	roomRoles         map[string]map[string][]string
	roomMembers       map[string][]string
	invitations       map[string]Invitation

	sentIDs       *lru.Cache[string, struct{}]
	seenMsgs      *lru.Cache[string, seenMessageMeta]
	msgCache      *lru.Cache[string, *Message]
	reactionCache *lru.Cache[string, map[string][]string]
}

func newStateCache(sentSize, msgSize, reactionSize int) (*stateCache, error) {
	sentIDs, err := lru.New[string, struct{}](sentSize)
	if err != nil {
		return nil, err
	}

	seenMsgs, err := lru.New[string, seenMessageMeta](msgSize)
	if err != nil {
		return nil, err
	}

	msgCache, err := lru.New[string, *Message](msgSize)
	if err != nil {
		return nil, err
	}

	reactionCache, err := lru.New[string, map[string][]string](reactionSize)
	if err != nil {
		return nil, err
	}

	return &stateCache{
		usersByID:         make(map[string]*User),
		usersByName:       make(map[string]*User),
		lastActivity:      make(map[string]int64),
		liveActivity:      make(map[string]bool),
		statusRESTFetched: make(map[string]int64),
		statusVerified:    make(map[string]statusVerification),
		roomsByID:         make(map[string]*Room),
		subsByRoomID:      make(map[string]*Subscription),
		roomRoles:         make(map[string]map[string][]string),
		roomMembers:       make(map[string][]string),
		invitations:       make(map[string]Invitation),
		sentIDs:           sentIDs,
		seenMsgs:          seenMsgs,
		msgCache:          msgCache,
		reactionCache:     reactionCache,
	}, nil
}

func (sc *stateCache) purge() {
	if sc == nil {
		return
	}

	sc.mu.Lock()
	clear(sc.usersByID)
	clear(sc.usersByName)
	clear(sc.lastActivity)
	clear(sc.liveActivity)
	clear(sc.statusRESTFetched)
	clear(sc.statusVerified)
	clear(sc.roomsByID)
	clear(sc.subsByRoomID)
	clear(sc.roomRoles)
	clear(sc.roomMembers)
	clear(sc.invitations)
	sc.mu.Unlock()

	if sc.sentIDs != nil {
		sc.sentIDs.Purge()
	}

	if sc.seenMsgs != nil {
		sc.seenMsgs.Purge()
	}

	if sc.msgCache != nil {
		sc.msgCache.Purge()
	}

	if sc.reactionCache != nil {
		sc.reactionCache.Purge()
	}
}

func cloneUser(u *User) *User {
	if u == nil {
		return nil
	}

	cp := *u
	if u.Roles != nil {
		cp.Roles = slices.Clone(u.Roles)
	}

	if u.Emails != nil {
		cp.Emails = slices.Clone(u.Emails)
	}

	return &cp
}

func cloneRoom(r *Room) *Room {
	if r == nil {
		return nil
	}

	cp := *r
	if r.UIDs != nil {
		cp.UIDs = slices.Clone(r.UIDs)
	}

	if r.Usernames != nil {
		cp.Usernames = slices.Clone(r.Usernames)
	}

	if r.Owner != nil {
		owner := *r.Owner
		cp.Owner = &owner
	}

	return &cp
}

func cloneSubscription(s *Subscription) *Subscription {
	if s == nil {
		return nil
	}

	cp := *s
	if s.Roles != nil {
		cp.Roles = slices.Clone(s.Roles)
	}

	if s.User != nil {
		u := *s.User
		cp.User = &u
	}

	return &cp
}

func (sc *stateCache) upsertUser(u *User) {
	if u == nil || u.ID == "" {
		return
	}

	cp := cloneUser(u)

	sc.mu.Lock()
	defer sc.mu.Unlock()

	sc.upsertUserLocked(cp)
}

func (sc *stateCache) upsertUsers(users []User) {
	if len(users) == 0 {
		return
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	for i := range users {
		if users[i].ID == "" {
			continue
		}

		sc.upsertUserLocked(cloneUser(&users[i]))
	}
}

func (sc *stateCache) upsertActiveUsers(users []User) {
	if len(users) == 0 {
		return
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	for i := range users {
		if users[i].ID == "" || (users[i].HasActive && !users[i].Active) {
			continue
		}

		sc.upsertUserLocked(cloneUser(&users[i]))
	}
}

func (sc *stateCache) mergePrevUserLocked(prev, cp *User) {
	cp.Username = cmp.Or(cp.Username, prev.Username)
	cp.Name = cmp.Or(cp.Name, prev.Name)
	cp.Status = cmp.Or(cp.Status, prev.Status)
	cp.Type = cmp.Or(cp.Type, prev.Type)

	if prev.Username != "" && prev.Username != cp.Username {
		delete(sc.usersByName, prev.Username)
	}

	if len(cp.Emails) == 0 && len(prev.Emails) > 0 {
		cp.Emails = slices.Clone(prev.Emails)
	}

	if len(cp.Roles) == 0 && len(prev.Roles) > 0 {
		cp.Roles = slices.Clone(prev.Roles)
	}

	if !cp.HasActive && prev.HasActive {
		cp.Active = prev.Active
		cp.HasActive = true
	}

	if !cp.HasUTCOffset && prev.HasUTCOffset {
		cp.UTCOffset = prev.UTCOffset
		cp.HasUTCOffset = true
	}

	if cp.LastLogin.Time.IsZero() && !prev.LastLogin.Time.IsZero() {
		cp.LastLogin = prev.LastLogin
	}
}

func (sc *stateCache) upsertUserLocked(cp *User) {
	if prev, ok := sc.usersByID[cp.ID]; ok {
		sc.mergePrevUserLocked(prev, cp)
	}

	sc.usersByID[cp.ID] = cp

	if cp.Username != "" {
		sc.usersByName[cp.Username] = cp
	}

	if !cp.LastLogin.Time.IsZero() {
		sc.recordBulkActivityLocked(cp.ID, cp.LastLogin.Time.UnixMilli())
	}
}

func (sc *stateCache) recordBulkActivityLocked(userID string, tsMillis int64) {
	if userID == "" || tsMillis <= 0 {
		return
	}

	if tsMillis > sc.lastActivity[userID] {
		sc.lastActivity[userID] = tsMillis
		delete(sc.liveActivity, userID)
	}
}

func (sc *stateCache) recordLiveActivityLocked(userID string, tsMillis int64) {
	if userID == "" || tsMillis <= 0 {
		return
	}

	if tsMillis >= sc.lastActivity[userID] {
		sc.lastActivity[userID] = tsMillis
		sc.liveActivity[userID] = true
	}
}

func (sc *stateCache) recordUserActivity(userID string, tsMillis int64) {
	if userID == "" || tsMillis <= 0 {
		return
	}

	sc.mu.Lock()
	sc.recordLiveActivityLocked(userID, tsMillis)
	sc.mu.Unlock()
}

func (sc *stateCache) recordUserActivityByUsername(username string, tsMillis int64) {
	if username == "" || tsMillis <= 0 {
		return
	}

	sc.mu.Lock()
	if u, ok := sc.usersByName[username]; ok && u != nil && u.ID != "" {
		sc.recordLiveActivityLocked(u.ID, tsMillis)
	}
	sc.mu.Unlock()
}

func (sc *stateCache) userLastActivity(userID string) int64 {
	if userID == "" {
		return 0
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	return sc.lastActivity[userID]
}

func (sc *stateCache) markStatusVerifiedLocked(userID string) {
	if userID == "" {
		return
	}

	activity := sc.lastActivity[userID]
	if activity <= 0 {
		return
	}

	sc.statusVerified[userID] = statusVerification{
		at:       time.Now().Unix(),
		activity: activity,
	}
}

func (sc *stateCache) storeFetchedUser(u *User) *User {
	if u == nil || u.ID == "" {
		return cloneUser(u)
	}

	hasFreshLastLogin := !u.LastLogin.Time.IsZero()
	cp := cloneUser(u)

	sc.mu.Lock()
	defer sc.mu.Unlock()

	sc.upsertUserLocked(cp)
	sc.statusRESTFetched[cp.ID] = time.Now().Unix()

	if hasFreshLastLogin || sc.liveActivity[cp.ID] {
		sc.markStatusVerifiedLocked(cp.ID)
	}

	return cloneUser(cp)
}

func (sc *stateCache) statusVerifiedAt(userID string) int64 {
	if userID == "" {
		return 0
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	verified := sc.statusVerified[userID]
	if verified.at == 0 || verified.activity != sc.lastActivity[userID] {
		return 0
	}

	return verified.at
}

func (sc *stateCache) reserveStatusFetch(userID string, minInterval time.Duration) (*User, bool, bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	cached, hasCached := sc.usersByID[userID]
	lastREST := sc.statusRESTFetched[userID]

	if hasCached && lastREST > 0 && time.Since(time.Unix(lastREST, 0)) <= minInterval {
		return cloneUser(cached), true, false
	}

	sc.statusRESTFetched[userID] = time.Now().Unix()

	if hasCached {
		return cloneUser(cached), true, true
	}

	return nil, false, true
}

func (sc *stateCache) clearStatusFetch(userID string) {
	if userID == "" {
		return
	}

	sc.mu.Lock()
	delete(sc.statusRESTFetched, userID)
	sc.mu.Unlock()
}

func (sc *stateCache) seedUserRef(ref UserRef) {
	if ref.ID == "" || ref.Username == "" || ref.ID == "all" || ref.ID == "here" {
		return
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	if _, ok := sc.usersByID[ref.ID]; ok {
		return
	}

	u := &User{
		ID:       ref.ID,
		Username: ref.Username,
		Name:     ref.Name,
	}

	sc.usersByID[u.ID] = u
	sc.usersByName[u.Username] = u
}

func (sc *stateCache) updateUserPresence(userID, username, status, statusText string, hasStatusText bool) (bool, *User) {
	if userID == "" {
		return false, nil
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	// Ignore unknown users from the global stream-notify-logged firehose so large
	// servers do not grow usersByID/usersByName/lastActivity unboundedly.
	u, ok := sc.usersByID[userID]
	if !ok {
		return false, nil
	}

	prev := u.Status
	u.Status = status

	if status == StatusOnline || prev == StatusOnline {
		sc.recordLiveActivityLocked(userID, time.Now().UnixMilli())
		sc.markStatusVerifiedLocked(userID)
	} else if sc.liveActivity[userID] {
		sc.markStatusVerifiedLocked(userID)
	}

	if hasStatusText {
		u.StatusText = statusText
	}

	var updated *User

	if username != "" && u.Username != username {
		if u.Username != "" && sc.usersByName[u.Username] == u {
			delete(sc.usersByName, u.Username)
		}

		u.Username = username
		sc.usersByName[username] = u
		updated = cloneUser(u)
	}

	return prev != status, updated
}

func (sc *stateCache) updateUserName(userID, name, username string) (*User, bool) {
	if userID == "" {
		return nil, false
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	u, ok := sc.usersByID[userID]
	if !ok {
		return nil, false
	}

	changed := false

	if name != "" && u.Name != name {
		u.Name = name
		changed = true
	}

	if username != "" && u.Username != username {
		if u.Username != "" && sc.usersByName[u.Username] == u {
			delete(sc.usersByName, u.Username)
		}

		u.Username = username
		sc.usersByName[username] = u
		changed = true
	}

	if !changed {
		return nil, false
	}

	return cloneUser(u), true
}

func (sc *stateCache) upsertRoom(r *Room) {
	if r == nil || r.ID == "" {
		return
	}

	cp := cloneRoom(r)

	sc.mu.Lock()
	sc.roomsByID[cp.ID] = cp
	sc.mu.Unlock()
}

func (sc *stateCache) removeRoom(roomID string) {
	if roomID == "" {
		return
	}

	sc.mu.Lock()
	delete(sc.roomsByID, roomID)
	delete(sc.subsByRoomID, roomID)
	delete(sc.roomRoles, roomID)
	delete(sc.roomMembers, roomID)
	delete(sc.invitations, roomID)
	sc.mu.Unlock()
}

func (sc *stateCache) upsertSubscription(s *Subscription) bool {
	if s == nil || s.RoomID == "" {
		return false
	}

	cp := cloneSubscription(s)

	sc.mu.Lock()
	_, existed := sc.subsByRoomID[cp.RoomID]
	sc.subsByRoomID[cp.RoomID] = cp
	ensureRoomFromSubLocked(sc.roomsByID, cp)
	delete(sc.invitations, cp.RoomID)
	sc.mu.Unlock()

	return existed
}

func (sc *stateCache) seedSubscription(s *Subscription) {
	if s == nil || s.RoomID == "" {
		return
	}

	cp := cloneSubscription(s)

	sc.mu.Lock()
	defer sc.mu.Unlock()

	if _, exists := sc.subsByRoomID[cp.RoomID]; exists {
		return
	}

	sc.subsByRoomID[cp.RoomID] = cp
	ensureRoomFromSubLocked(sc.roomsByID, cp)
	delete(sc.invitations, cp.RoomID)
}

func ensureRoomFromSubLocked(rooms map[string]*Room, s *Subscription) {
	if s == nil || s.RoomID == "" {
		return
	}

	if existing, ok := rooms[s.RoomID]; ok && existing != nil {
		if existing.Name == "" && s.Name != "" {
			existing.Name = s.Name
		}

		if existing.FName == "" && s.FName != "" {
			existing.FName = s.FName
		}

		if existing.Type == "" && s.Type != "" {
			existing.Type = s.Type
		}

		if s.LastRoomAt.Time.After(existing.LastMessage.Time) {
			existing.LastMessage = s.LastRoomAt
		}

		return
	}

	lastMsg := s.LastRoomAt
	if lastMsg.Time.IsZero() {
		lastMsg = s.UpdatedAt
	}

	if lastMsg.Time.IsZero() {
		lastMsg = s.Timestamp
	}

	room := &Room{
		ID:          s.RoomID,
		Type:        s.Type,
		Name:        s.Name,
		FName:       s.FName,
		LastMessage: lastMsg,
		UpdatedAt:   s.UpdatedAt,
	}

	if s.User != nil {
		u := *s.User
		room.Owner = &u
	}

	rooms[s.RoomID] = room
}

func (sc *stateCache) removeSubscription(roomID string) {
	if roomID == "" {
		return
	}

	sc.mu.Lock()
	delete(sc.subsByRoomID, roomID)
	delete(sc.roomRoles, roomID)
	delete(sc.roomMembers, roomID)
	sc.mu.Unlock()
}

func (sc *stateCache) setRoomMembers(roomID string, members []*User) {
	if roomID == "" {
		return
	}

	uids := make([]string, 0, len(members))
	seen := make(map[string]struct{}, len(members))

	for _, m := range members {
		if m == nil || m.ID == "" {
			continue
		}

		if _, exists := seen[m.ID]; exists {
			continue
		}

		seen[m.ID] = struct{}{}
		uids = append(uids, m.ID)
	}

	sc.mu.Lock()
	sc.roomMembers[roomID] = uids
	sc.mu.Unlock()
}

func (sc *stateCache) addRoomMember(roomID, userID string) {
	if roomID == "" || userID == "" {
		return
	}

	sc.mu.Lock()
	if uids, cached := sc.roomMembers[roomID]; cached && !slices.Contains(uids, userID) {
		sc.roomMembers[roomID] = append(uids, userID)
	}
	sc.mu.Unlock()
}

func (sc *stateCache) removeRoomMember(roomID, userID string) {
	if roomID == "" || userID == "" {
		return
	}

	sc.mu.Lock()
	if uids, cached := sc.roomMembers[roomID]; cached {
		sc.roomMembers[roomID] = slices.DeleteFunc(uids, func(id string) bool {
			return id == userID
		})
	}
	sc.mu.Unlock()
}

func (sc *stateCache) roomHasCachedMember(roomID, userID string) bool {
	if roomID == "" || userID == "" {
		return false
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	uids, ok := sc.roomMembers[roomID]

	return ok && slices.Contains(uids, userID)
}

func (sc *stateCache) roomMemberIDs(roomID string) ([]string, bool) {
	if roomID == "" {
		return nil, false
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	uids, ok := sc.roomMembers[roomID]
	if !ok {
		return nil, false
	}

	return slices.Clone(uids), true
}

func (sc *stateCache) roomMemberUsers(roomID string) ([]*User, bool) {
	if roomID == "" {
		return nil, false
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	uids, ok := sc.roomMembers[roomID]
	if !ok {
		return nil, false
	}

	out := make([]*User, 0, len(uids))
	for _, uid := range uids {
		if u, found := sc.usersByID[uid]; found && u != nil {
			out = append(out, cloneUser(u))
		}
	}

	return out, true
}

func (sc *stateCache) invalidateRoomMembers() {
	sc.mu.Lock()
	clear(sc.roomMembers)
	sc.mu.Unlock()
}

func (sc *stateCache) recordRoomLastMessage(roomID string, ts time.Time) {
	if roomID == "" || ts.IsZero() {
		return
	}

	sc.mu.Lock()
	if room, ok := sc.roomsByID[roomID]; ok && room != nil && ts.After(room.LastMessage.Time) {
		room.LastMessage = Timestamp{Time: ts}
	}
	sc.mu.Unlock()
}

func (sc *stateCache) markRoomRead(roomID string, seenAt time.Time) {
	if roomID == "" {
		return
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	sub, ok := sc.subsByRoomID[roomID]
	if !ok || sub == nil {
		return
	}

	if seenAt.After(sub.LastSeen.Time) {
		sub.LastSeen = Timestamp{Time: seenAt}
	}

	sub.Alert = false
	sub.Unread = 0
}

func (sc *stateCache) hydrateRoomsAndSubs(rooms []Room, subs []Subscription) []string {
	nextRooms := make(map[string]*Room, len(rooms))
	for i := range rooms {
		if rooms[i].ID == "" {
			continue
		}

		nextRooms[rooms[i].ID] = cloneRoom(&rooms[i])
	}

	nextSubs := make(map[string]*Subscription, len(subs))
	for i := range subs {
		if subs[i].RoomID == "" {
			continue
		}

		cp := cloneSubscription(&subs[i])
		nextSubs[cp.RoomID] = cp
		ensureRoomFromSubLocked(nextRooms, cp)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	var removedSubs []string

	for roomID := range sc.subsByRoomID {
		if _, ok := nextSubs[roomID]; !ok {
			removedSubs = append(removedSubs, roomID)
		}
	}

	sc.roomsByID = nextRooms
	sc.subsByRoomID = nextSubs

	for roomID := range nextSubs {
		delete(sc.invitations, roomID)
	}

	for roomID := range sc.roomRoles {
		if _, ok := nextSubs[roomID]; !ok {
			delete(sc.roomRoles, roomID)
		}
	}

	for roomID := range sc.roomMembers {
		if _, ok := nextSubs[roomID]; !ok {
			delete(sc.roomMembers, roomID)
		}
	}

	return removedSubs
}

func (sc *stateCache) user(id string) (*User, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	u, ok := sc.usersByID[id]
	if !ok {
		return nil, false
	}

	return cloneUser(u), true
}

func (sc *stateCache) userByUsername(username string) (*User, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	u, ok := sc.usersByName[username]
	if !ok {
		return nil, false
	}

	return cloneUser(u), true
}

func (sc *stateCache) users() []*User {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	out := make([]*User, 0, len(sc.usersByID))
	for _, u := range sc.usersByID {
		out = append(out, cloneUser(u))
	}

	return out
}

func (sc *stateCache) forEachUser(fn func(User) bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	for _, u := range sc.usersByID {
		if u == nil {
			continue
		}

		if !fn(*u) {
			return
		}
	}
}

func (sc *stateCache) userStatuses() map[string]string {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	out := make(map[string]string, len(sc.usersByID))
	for _, u := range sc.usersByID {
		if u != nil && u.Status != "" {
			out[u.ID] = u.Status
		}
	}

	return out
}

func (sc *stateCache) userCount() int {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	return len(sc.usersByID)
}

func (sc *stateCache) userHasRole(id, role string) bool {
	if id == "" || role == "" {
		return false
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	u, ok := sc.usersByID[id]
	if !ok || u == nil {
		return false
	}

	return slices.Contains(u.Roles, role)
}

func (sc *stateCache) room(id string) (*Room, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	r, ok := sc.roomsByID[id]
	if !ok {
		return nil, false
	}

	return cloneRoom(r), true
}

func (sc *stateCache) rooms() []*Room {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	out := make([]*Room, 0, len(sc.roomsByID))
	for _, r := range sc.roomsByID {
		out = append(out, cloneRoom(r))
	}

	return out
}

func (sc *stateCache) hasSubscription(roomID string) bool {
	if roomID == "" {
		return false
	}

	sc.mu.RLock()
	_, ok := sc.subsByRoomID[roomID]
	sc.mu.RUnlock()

	return ok
}

func (sc *stateCache) subscription(roomID string) (*Subscription, bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	s, ok := sc.subsByRoomID[roomID]
	if !ok {
		return nil, false
	}

	return cloneSubscription(s), true
}

func (sc *stateCache) subscriptions() []*Subscription {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	out := make([]*Subscription, 0, len(sc.subsByRoomID))
	for _, s := range sc.subsByRoomID {
		out = append(out, cloneSubscription(s))
	}

	return out
}

func (sc *stateCache) setRoomRoles(roomID string, roles []RoomRole) {
	if roomID == "" {
		return
	}

	byUser := make(map[string][]string, len(roles))
	for i := range roles {
		if roles[i].User.ID == "" || len(roles[i].Roles) == 0 {
			continue
		}

		byUser[roles[i].User.ID] = slices.Clone(roles[i].Roles)
	}

	sc.mu.Lock()
	sc.roomRoles[roomID] = byUser
	sc.mu.Unlock()
}

func (sc *stateCache) roomUserRoles(roomID, userID string) []string {
	if roomID == "" || userID == "" {
		return nil
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	if byUser, ok := sc.roomRoles[roomID]; ok {
		if roles, exists := byUser[userID]; exists {
			return slices.Clone(roles)
		}
	}

	// Fallback to the self subscription roles if roomRoles wasn't fetched separately.
	if sub, ok := sc.subsByRoomID[roomID]; ok && sub.User != nil && sub.User.ID == userID && len(sub.Roles) > 0 {
		return slices.Clone(sub.Roles)
	}

	return nil
}

func (sc *stateCache) roomUserHasRole(roomID, userID, role string) bool {
	if roomID == "" || userID == "" || role == "" {
		return false
	}

	sc.mu.RLock()
	defer sc.mu.RUnlock()

	if byUser, ok := sc.roomRoles[roomID]; ok {
		if roles, exists := byUser[userID]; exists {
			return slices.Contains(roles, role)
		}
	}

	// Fallback to the self subscription roles if roomRoles wasn't fetched separately.
	if sub, ok := sc.subsByRoomID[roomID]; ok && sub.User != nil && sub.User.ID == userID && len(sub.Roles) > 0 {
		return slices.Contains(sub.Roles, role)
	}

	return false
}

func (sc *stateCache) updateRoomTopic(roomID, topic string) (*Room, bool) {
	if roomID == "" {
		return nil, false
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	r, ok := sc.roomsByID[roomID]
	if !ok {
		return nil, false
	}

	r.Topic = topic

	return cloneRoom(r), true
}

func (sc *stateCache) updateRoomName(roomID, name string) (*Room, bool) {
	if roomID == "" || name == "" {
		return nil, false
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	r, ok := sc.roomsByID[roomID]
	if !ok {
		return nil, false
	}

	r.Name = name

	return cloneRoom(r), true
}

func (sc *stateCache) invitationsSnapshot() []Invitation {
	sc.mu.RLock()
	defer sc.mu.RUnlock()

	out := make([]Invitation, 0, len(sc.invitations))
	for _, inv := range sc.invitations {
		out = append(out, inv)
	}

	return out
}

func (sc *stateCache) markSent(key string) {
	sc.sentIDs.Add(key, struct{}{})
}

func (sc *stateCache) unmarkSent(key string) {
	sc.sentIDs.Remove(key)
}

func (sc *stateCache) consumeSent(key string) bool {
	if sc.sentIDs.Contains(key) {
		sc.sentIDs.Remove(key)

		return true
	}

	return false
}

func (sc *stateCache) cacheMessage(msg *Message) {
	if msg == nil || msg.ID == "" {
		return
	}

	cp := *msg
	sc.msgCache.Add(msg.ID, &cp)
}

func (sc *stateCache) cachedMessage(id string) (*Message, bool) {
	if id == "" {
		return nil, false
	}

	msg, ok := sc.msgCache.Get(id)
	if !ok || msg == nil {
		return nil, false
	}

	cp := *msg

	return &cp, true
}

// seedSeenMessage records a message fetched via REST history/GetMessage if not
// already tracked, so subsequent reactions/edits on pre-login messages diff
// against the known state instead of emitting duplicate OnMessage events.
func (sc *stateCache) seedSeenMessage(msg *Message) {
	if msg == nil || msg.ID == "" {
		return
	}

	if _, seen := sc.seenMsgs.Get(msg.ID); seen {
		return
	}

	sc.recordSeenMessage(msg)
	sc.seedReactions(msg.ID, msg.Reactions)
}

func (sc *stateCache) recordSeenMessage(msg *Message) (seenMessageMeta, bool) {
	if msg == nil || msg.ID == "" {
		return seenMessageMeta{}, false
	}

	var editedAt int64
	if msg.EditedAt != nil && !msg.EditedAt.Time.IsZero() {
		editedAt = msg.EditedAt.Time.UnixNano()
	}

	prev, seen := sc.seenMsgs.Get(msg.ID)
	sc.seenMsgs.Add(msg.ID, seenMessageMeta{
		text:     msg.Text,
		editedAt: editedAt,
		pinned:   msg.Pinned,
	})

	return prev, seen
}

func (sc *stateCache) forgetMessage(msgID string) {
	if msgID == "" {
		return
	}

	sc.msgCache.Remove(msgID)
	sc.seenMsgs.Remove(msgID)
	sc.reactionCache.Remove(msgID)
}

func snapshotReactions(incoming map[string]ReactionSet) map[string][]string {
	if len(incoming) == 0 {
		return nil
	}

	snap := make(map[string][]string, len(incoming))
	for emoji, set := range incoming {
		if len(set.Usernames) == 0 {
			continue
		}

		snap[emoji] = slices.Clone(set.Usernames)
	}

	if len(snap) == 0 {
		return nil
	}

	return snap
}

func (sc *stateCache) seedReactions(msgID string, incoming map[string]ReactionSet) {
	if msgID == "" {
		return
	}

	snap := snapshotReactions(incoming)
	if snap == nil {
		sc.reactionCache.Remove(msgID)

		return
	}

	sc.reactionCache.Add(msgID, snap)
}

func (sc *stateCache) appendReactionDiff(events []ReactionEvent, roomID, msgID string, from, against map[string][]string, added bool) []ReactionEvent {
	for emoji, users := range from {
		var other []string
		if against != nil {
			other = against[emoji]
		}

		for _, uname := range users {
			if slices.Contains(other, uname) {
				continue
			}

			uid := ""
			if u, ok := sc.userByUsername(uname); ok {
				uid = u.ID
			}

			events = append(events, ReactionEvent{
				RoomID:    roomID,
				MessageID: msgID,
				UserID:    uid,
				Username:  uname,
				Emoji:     emoji,
				Added:     added,
			})
		}
	}

	return events
}

func (sc *stateCache) diffReactions(roomID, msgID string, incoming map[string]ReactionSet) []ReactionEvent {
	if msgID == "" {
		return nil
	}

	prev, _ := sc.reactionCache.Get(msgID)
	next := snapshotReactions(incoming)

	if next == nil {
		sc.reactionCache.Remove(msgID)
	} else {
		sc.reactionCache.Add(msgID, next)
	}

	var events []ReactionEvent

	events = sc.appendReactionDiff(events, roomID, msgID, prev, next, false)
	events = sc.appendReactionDiff(events, roomID, msgID, next, prev, true)

	return events
}
