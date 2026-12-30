package bridge

import (
	"context"
	"reflect"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
)

// DefaultAttachmentStoreSize is the default per-bridge LRU capacity for
// cached message attachment handles.
const DefaultAttachmentStoreSize = 512

// StoredAttachment describes a single protocol-specific attachment handle T
// alongside its normalized metadata and download/proxy flags.
//
// Set ID to a handle/content identity key (e.g. CDN ID, mxc URI + hash, or
// refreshed file reference key) whenever handles can rotate or attachments can
// be replaced on edit, ensuring stale HTTP tokens are not reused.
type StoredAttachment[T any] struct {
	ID            string
	Filename      string
	ContentType   string
	Size          int64
	Width         int
	Height        int
	Downloadable  bool
	ProxyOverHTTP bool
	Handle        T
}

type storedAttachmentItem[T any] struct {
	meta  StoredAttachment[T]
	token string
}

type storedAttachmentEntry[T any] struct {
	items     []storedAttachmentItem[T]
	expiresAt time.Time
}

// AttachmentStore manages bounded per-message attachment handles, media HTTP
// server token registration/revocation, disappearing-message TTL expiry, and
// size-guarded on-demand downloads for any chat bridge (such as Signal,
// WhatsApp, Matrix E2EE, Telegram, or Facebook Messenger).
type AttachmentStore[T any] struct {
	protocol string
	capacity int

	regMu sync.RWMutex
	reg   MediaRegistrar

	// opMu serializes mutating operations (RegisterMessage, SetExpiry,
	// RevokeMessage, Purge) to prevent TOCTOU races and post-Purge token
	// resurrection without blocking concurrent List/Download calls.
	opMu sync.Mutex

	// mu guards ownerID and cache. Lock ordering: opMu -> mu; never hold mu
	// while calling into MediaRegistrar or downloadFn.
	mu      sync.Mutex
	ownerID string
	cache   *simplelru.LRU[string, *storedAttachmentEntry[T]]
}

// NewAttachmentStore creates an AttachmentStore scoped to protocol with a
// bounded LRU cache of capacity entries (defaults to DefaultAttachmentStoreSize).
func NewAttachmentStore[T any](protocol string, capacity int) *AttachmentStore[T] {
	if capacity <= 0 {
		capacity = DefaultAttachmentStoreSize
	}

	cache, _ := simplelru.NewLRU[string, *storedAttachmentEntry[T]](capacity, nil)

	return &AttachmentStore[T]{
		protocol: protocol,
		capacity: capacity,
		cache:    cache,
	}
}

// SetMediaRegistrar overrides the MediaRegistrar used by this store.
// When unset (nil), ActiveMediaRegistrar falls back to DefaultMediaRegistrar.
// Changing the active registrar revokes any tokens previously registered on the
// outgoing registrar and clears stale token references from cached entries.
func (s *AttachmentStore[T]) SetMediaRegistrar(r MediaRegistrar) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	oldReg := s.ActiveMediaRegistrar()

	s.regMu.Lock()
	s.reg = r
	s.regMu.Unlock()

	newReg := s.ActiveMediaRegistrar()
	if oldReg == nil || sameRegistrar(oldReg, newReg) {
		return
	}

	s.mu.Lock()
	ownerID := s.ownerID

	if s.cache != nil {
		for _, k := range s.cache.Keys() {
			if entry, ok := s.cache.Peek(k); ok && entry != nil {
				cp := *entry
				cp.items = make([]storedAttachmentItem[T], len(entry.items))

				for i, it := range entry.items {
					it.token = ""
					cp.items[i] = it
				}

				s.cache.Add(k, &cp)
			}
		}
	}
	s.mu.Unlock()

	if ownerID != "" {
		oldReg.RevokeOwner(ownerID)
	}
}

func sameRegistrar(a, b MediaRegistrar) bool {
	if a == nil && b == nil {
		return true
	}

	if a == nil || b == nil {
		return false
	}

	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}

	if va.Kind() == reflect.Pointer {
		return va.Pointer() == vb.Pointer()
	}

	if va.Type().Comparable() {
		return a == b
	}

	return false
}

// ActiveMediaRegistrar returns the explicit registrar override if set, or the
// process-wide DefaultMediaRegistrar.
func (s *AttachmentStore[T]) ActiveMediaRegistrar() MediaRegistrar {
	s.regMu.RLock()
	r := s.reg
	s.regMu.RUnlock()

	if r != nil {
		return r
	}

	return DefaultMediaRegistrar()
}

func (s *AttachmentStore[T]) getOwnerID() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ownerID == "" {
		s.ownerID = NextMediaOwnerID(s.protocol)
	}

	return s.ownerID
}

func (s *AttachmentStore[T]) effectiveCapacity() int {
	if s.capacity <= 0 {
		return DefaultAttachmentStoreSize
	}

	return s.capacity
}

func (s *AttachmentStore[T]) ensureCacheLocked() *simplelru.LRU[string, *storedAttachmentEntry[T]] {
	if s.cache == nil {
		s.cache, _ = simplelru.NewLRU[string, *storedAttachmentEntry[T]](s.effectiveCapacity(), nil)
	}

	return s.cache
}

// RegisterMessage caches attachments for msgID and, when the media HTTP server
// is enabled, registers downloadable attachments with ProxyOverHTTP=true to
// return clickable bridge.File entries. Any attachment not registered with the
// HTTP server is returned in fallback so the bridge can render inline metadata
// or its native URL. Existing live tokens for identical msgID attachments are
// reused (e.g. across scrollback/replay) rather than minting duplicates.
//
// If msgID already carries a disappearing-message expiry and expiresAt is zero,
// the existing expiry is preserved. If expiresAt is already in the past, any
// existing entry is revoked and (nil, nil) is returned.
func (s *AttachmentStore[T]) RegisterMessage(
	msgID string,
	atts []StoredAttachment[T],
	expiresAt time.Time,
	downloadFn func(ctx context.Context, handle T) ([]byte, error),
) ([]*File, []StoredAttachment[T]) {
	if len(atts) == 0 {
		return nil, nil
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	prev := s.peekEntry(msgID)
	if prev != nil && !prev.expiresAt.IsZero() && (expiresAt.IsZero() || prev.expiresAt.Before(expiresAt)) {
		expiresAt = prev.expiresAt
	}

	if !expiresAt.IsZero() && !expiresAt.After(time.Now()) {
		s.revokeMessageLocked(msgID)

		return nil, nil
	}

	reg := s.ActiveMediaRegistrar()
	mediaEnabled := reg != nil && reg.Enabled() && downloadFn != nil
	ownerID := s.getOwnerID()

	items, files, fallback, reused := s.buildRegisteredItems(reg, mediaEnabled, ownerID, prev, atts, expiresAt, downloadFn)

	if msgID != "" {
		s.replaceEntryLocked(reg, msgID, &storedAttachmentEntry[T]{
			items:     items,
			expiresAt: expiresAt,
		}, reused)
	}

	return files, fallback
}

func (s *AttachmentStore[T]) buildRegisteredItems(
	reg MediaRegistrar,
	mediaEnabled bool,
	ownerID string,
	prev *storedAttachmentEntry[T],
	atts []StoredAttachment[T],
	expiresAt time.Time,
	downloadFn func(ctx context.Context, handle T) ([]byte, error),
) ([]storedAttachmentItem[T], []*File, []StoredAttachment[T], map[string]struct{}) {
	items := make([]storedAttachmentItem[T], 0, len(atts))

	var (
		files    []*File
		fallback []StoredAttachment[T]
		reused   map[string]struct{}
	)

	for i, att := range atts {
		item := storedAttachmentItem[T]{meta: att}

		if mediaEnabled && att.Downloadable && att.ProxyOverHTTP {
			token, url, ok := s.reuseOrRegisterItem(reg, ownerID, prev, i, att, expiresAt, downloadFn)
			if ok {
				item.token = token

				if reused == nil {
					reused = make(map[string]struct{}, len(atts))
				}

				reused[token] = struct{}{}

				files = append(files, &File{
					Name:     att.Filename,
					Size:     att.Size,
					URL:      url,
					MimeType: att.ContentType,
					Width:    att.Width,
					Height:   att.Height,
				})
				items = append(items, item)

				continue
			}
		}

		fallback = append(fallback, att)
		items = append(items, item)
	}

	return items, files, fallback, reused
}

func (s *AttachmentStore[T]) reuseOrRegisterItem(
	reg MediaRegistrar,
	ownerID string,
	prev *storedAttachmentEntry[T],
	index int,
	att StoredAttachment[T],
	expiresAt time.Time,
	downloadFn func(ctx context.Context, handle T) ([]byte, error),
) (string, string, bool) {
	if prev != nil && index < len(prev.items) {
		p := prev.items[index]
		if p.token != "" &&
			p.meta.ID == att.ID &&
			p.meta.Filename == att.Filename &&
			p.meta.ContentType == att.ContentType &&
			p.meta.Size == att.Size &&
			prev.expiresAt.Equal(expiresAt) {
			if url, valid := reg.URL(p.token); valid {
				return p.token, url, true
			}
		}
	}

	handle := att.Handle

	return reg.Register(ownerID, MediaEntry{
		Filename:    att.Filename,
		ContentType: att.ContentType,
		Size:        att.Size,
		ExpiresAt:   expiresAt,
		Download: func(ctx context.Context) ([]byte, error) {
			return downloadFn(ctx, handle)
		},
	})
}

func (s *AttachmentStore[T]) peekEntry(msgID string) *storedAttachmentEntry[T] {
	if msgID == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cache == nil {
		return nil
	}

	entry, _ := s.cache.Peek(msgID)

	return entry
}

func (s *AttachmentStore[T]) replaceEntryLocked(
	reg MediaRegistrar,
	msgID string,
	entry *storedAttachmentEntry[T],
	keepTokens map[string]struct{},
) {
	var staleTokens []string

	s.mu.Lock()
	cache := s.ensureCacheLocked()

	if prev, ok := cache.Peek(msgID); ok && prev != nil {
		staleTokens = appendUnusedTokens(staleTokens, prev.items, keepTokens)
	} else {
		capSize := s.effectiveCapacity()
		for cache.Len() >= capSize {
			_, evicted, ok := cache.RemoveOldest()
			if !ok {
				break
			}

			if evicted != nil {
				staleTokens = appendUnusedTokens(staleTokens, evicted.items, keepTokens)
			}
		}
	}

	cache.Add(msgID, entry)
	s.mu.Unlock()

	if reg != nil {
		for _, tok := range staleTokens {
			reg.Revoke(tok)
		}
	}
}

func appendUnusedTokens[T any](dst []string, items []storedAttachmentItem[T], keep map[string]struct{}) []string {
	for _, it := range items {
		if it.token == "" {
			continue
		}

		if _, kept := keep[it.token]; !kept {
			dst = append(dst, it.token)
		}
	}

	return dst
}

// SetExpiry updates the disappearing-message expiry deadline for msgID and
// propagates the tightened deadline to MediaRegistrar. If expiresAt is already
// in the past, the message's attachments and HTTP tokens are revoked immediately.
func (s *AttachmentStore[T]) SetExpiry(msgID string, expiresAt time.Time) {
	if msgID == "" || expiresAt.IsZero() {
		return
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	if !expiresAt.After(time.Now()) {
		s.revokeMessageLocked(msgID)

		return
	}

	var tokens []string

	s.mu.Lock()
	if s.cache == nil {
		s.mu.Unlock()

		return
	}

	entry, ok := s.cache.Peek(msgID)
	if !ok || entry == nil || (!entry.expiresAt.IsZero() && !expiresAt.Before(entry.expiresAt)) {
		s.mu.Unlock()

		return
	}

	cp := *entry
	cp.expiresAt = expiresAt
	s.cache.Add(msgID, &cp)

	tokens = appendUnusedTokens(tokens, cp.items, nil)
	s.mu.Unlock()

	if len(tokens) > 0 {
		if reg := s.ActiveMediaRegistrar(); reg != nil {
			for _, tok := range tokens {
				reg.SetExpiry(tok, expiresAt)
			}
		}
	}
}

// RevokeMessage removes msgID from the cache and revokes any registered HTTP tokens.
func (s *AttachmentStore[T]) RevokeMessage(msgID string) {
	if msgID == "" {
		return
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.revokeMessageLocked(msgID)
}

func (s *AttachmentStore[T]) revokeMessageLocked(msgID string) {
	if msgID == "" {
		return
	}

	var tokens []string

	s.mu.Lock()
	if s.cache != nil {
		if prev, ok := s.cache.Peek(msgID); ok && prev != nil {
			tokens = appendUnusedTokens(tokens, prev.items, nil)

			s.cache.Remove(msgID)
		}
	}
	s.mu.Unlock()

	if len(tokens) > 0 {
		if reg := s.ActiveMediaRegistrar(); reg != nil {
			for _, tok := range tokens {
				reg.Revoke(tok)
			}
		}
	}
}

// Purge clears all cached message attachments and revokes all HTTP media tokens
// belonging to this bridge session (called on Logout).
func (s *AttachmentStore[T]) Purge() {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	if s.cache != nil {
		s.cache.Purge()
	}

	ownerID := s.ownerID
	s.mu.Unlock()

	if ownerID != "" {
		if reg := s.ActiveMediaRegistrar(); reg != nil {
			reg.RevokeOwner(ownerID)
		}
	}
}

func (s *AttachmentStore[T]) getEntry(msgID string) (*storedAttachmentEntry[T], error) {
	if msgID == "" {
		return nil, ErrAttachmentNotFound
	}

	var (
		entry         *storedAttachmentEntry[T]
		ok            bool
		expired       bool
		expiredTokens []string
	)

	s.mu.Lock()
	if s.cache != nil {
		if peeked, exists := s.cache.Peek(msgID); exists && peeked != nil {
			if !peeked.expiresAt.IsZero() && !peeked.expiresAt.After(time.Now()) {
				expired = true
				expiredTokens = appendUnusedTokens(expiredTokens, peeked.items, nil)

				s.cache.Remove(msgID)
			} else {
				entry, ok = s.cache.Get(msgID)
			}
		}
	}
	s.mu.Unlock()

	if expired {
		if len(expiredTokens) > 0 {
			if reg := s.ActiveMediaRegistrar(); reg != nil {
				for _, tok := range expiredTokens {
					reg.Revoke(tok)
				}
			}
		}

		return nil, ErrAttachmentExpired
	}

	if !ok || entry == nil || len(entry.items) == 0 {
		return nil, ErrAttachmentNotFound
	}

	return entry, nil
}

// List returns AttachmentInfo entries for msgID, including live HTTP URLs when
// registered with an active MediaRegistrar.
func (s *AttachmentStore[T]) List(msgID string) ([]AttachmentInfo, error) {
	entry, err := s.getEntry(msgID)
	if err != nil {
		return nil, err
	}

	reg := s.ActiveMediaRegistrar()
	infos := make([]AttachmentInfo, 0, len(entry.items))

	for i, it := range entry.items {
		url := ""
		if reg != nil && it.token != "" {
			url, _ = reg.URL(it.token)
		}

		infos = append(infos, AttachmentInfo{
			Index:       i,
			Filename:    it.meta.Filename,
			ContentType: it.meta.ContentType,
			Size:        it.meta.Size,
			Width:       it.meta.Width,
			Height:      it.meta.Height,
			URL:         url,
		})
	}

	return infos, nil
}

// Download validates message/index presence, expiry, downloadability, and
// maxSize before and after invoking downloadFn.
func (s *AttachmentStore[T]) Download(
	ctx context.Context,
	msgID string,
	index int,
	maxSize int64,
	downloadFn func(ctx context.Context, handle T) ([]byte, error),
) (AttachmentInfo, []byte, error) {
	entry, err := s.getEntry(msgID)
	if err != nil {
		return AttachmentInfo{}, nil, err
	}

	if index < 0 || index >= len(entry.items) {
		return AttachmentInfo{}, nil, ErrAttachmentNotFound
	}

	it := entry.items[index]

	url := ""
	if reg := s.ActiveMediaRegistrar(); reg != nil && it.token != "" {
		url, _ = reg.URL(it.token)
	}

	info := AttachmentInfo{
		Index:       index,
		Filename:    it.meta.Filename,
		ContentType: it.meta.ContentType,
		Size:        it.meta.Size,
		Width:       it.meta.Width,
		Height:      it.meta.Height,
		URL:         url,
	}

	if !it.meta.Downloadable || downloadFn == nil {
		return info, nil, ErrAttachmentNotAvailable
	}

	if maxSize > 0 && it.meta.Size > maxSize {
		return info, nil, ErrAttachmentTooLarge
	}

	dlCtx := WithMaxAttachmentBytes(ctx, maxSize)

	data, err := downloadFn(dlCtx, it.meta.Handle)
	if err != nil {
		return info, nil, err
	}

	// Re-check expiry/revocation after download so disappearing or deleted
	// attachments are not written to disk if they expired mid-download.
	_, err = s.getEntry(msgID)
	if err != nil {
		return info, nil, err
	}

	if maxSize > 0 && int64(len(data)) > maxSize {
		return info, nil, ErrAttachmentTooLarge
	}

	return info, data, nil
}
