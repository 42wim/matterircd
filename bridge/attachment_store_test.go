package bridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeMediaEntry struct {
	owner     string
	url       string
	expiresAt time.Time
	entry     MediaEntry
}

type fakeMediaRegistrar struct {
	mu      sync.Mutex
	enabled bool
	seq     int
	entries map[string]fakeMediaEntry
}

func newFakeMediaRegistrar(enabled bool) *fakeMediaRegistrar {
	return &fakeMediaRegistrar{
		enabled: enabled,
		entries: make(map[string]fakeMediaEntry),
	}
}

func (f *fakeMediaRegistrar) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.enabled
}

func (f *fakeMediaRegistrar) Register(owner string, entry MediaEntry) (string, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if !f.enabled {
		return "", "", false
	}

	if !entry.ExpiresAt.IsZero() && !entry.ExpiresAt.After(time.Now()) {
		return "", "", false
	}

	f.seq++
	tok := fmt.Sprintf("tok-%d", f.seq)
	u := "http://media.test/media/" + tok + "/" + entry.Filename
	f.entries[tok] = fakeMediaEntry{
		owner:     owner,
		url:       u,
		expiresAt: entry.ExpiresAt,
		entry:     entry,
	}

	return tok, u, true
}

func (f *fakeMediaRegistrar) URL(token string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if !f.enabled {
		return "", false
	}

	e, ok := f.entries[token]
	if !ok {
		return "", false
	}

	if !e.expiresAt.IsZero() && !e.expiresAt.After(time.Now()) {
		delete(f.entries, token)

		return "", false
	}

	return e.url, true
}

func (f *fakeMediaRegistrar) SetExpiry(token string, expiresAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	e, ok := f.entries[token]
	if !ok {
		return
	}

	if !expiresAt.After(time.Now()) {
		delete(f.entries, token)

		return
	}

	if e.expiresAt.IsZero() || expiresAt.Before(e.expiresAt) {
		e.expiresAt = expiresAt
		f.entries[token] = e
	}
}

func (f *fakeMediaRegistrar) Revoke(token string) {
	f.mu.Lock()
	delete(f.entries, token)
	f.mu.Unlock()
}

func (f *fakeMediaRegistrar) RevokeOwner(owner string) {
	f.mu.Lock()
	for tok, e := range f.entries {
		if e.owner == owner {
			delete(f.entries, tok)
		}
	}
	f.mu.Unlock()
}

func (f *fakeMediaRegistrar) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.entries)
}

func sampleStoredAttachments() []StoredAttachment[string] {
	return []StoredAttachment[string]{
		{
			ID:            "handle-1",
			Filename:      "photo.jpg",
			ContentType:   "image/jpeg",
			Size:          2048,
			Width:         1536,
			Height:        2040,
			Downloadable:  true,
			ProxyOverHTTP: true,
			Handle:        "tg-file-1",
		},
		{
			ID:            "handle-2",
			Filename:      "plain.txt",
			ContentType:   "text/plain",
			Size:          128,
			Downloadable:  true,
			ProxyOverHTTP: false,
			Handle:        "tg-file-2",
		},
		{
			ID:            "handle-3",
			Filename:      "meta-only.bin",
			ContentType:   "application/octet-stream",
			Size:          64,
			Downloadable:  false,
			ProxyOverHTTP: true,
			Handle:        "",
		},
	}
}

func TestAttachmentStoreRegisterReuseAndRevoke(t *testing.T) {
	reg := newFakeMediaRegistrar(true)
	store := NewAttachmentStore[string]("telegram", 16)
	store.SetMediaRegistrar(reg)

	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte("payload:" + handle), nil
	}

	atts := sampleStoredAttachments()

	files, fallback := store.RegisterMessage("msg-1", atts, time.Time{}, dlFn)
	if len(files) != 1 || files[0].Name != "photo.jpg" || files[0].URL == "" {
		t.Fatalf("unexpected registered files: %+v", files)
	}

	if len(fallback) != 2 {
		t.Fatalf("expected 2 fallback attachments (non-proxied + non-downloadable), got %d", len(fallback))
	}

	// Re-registering identical metadata + ID reuses the live token.
	files2, _ := store.RegisterMessage("msg-1", atts, time.Time{}, dlFn)
	if len(files2) != 1 || files2[0].URL != files[0].URL || reg.count() != 1 {
		t.Fatalf("expected token reuse (url1=%q url2=%q count=%d)", files[0].URL, files2[0].URL, reg.count())
	}

	// Changing handle ID (e.g. Telegram FileReference refresh) mints a fresh token and revokes the old one.
	refreshed := sampleStoredAttachments()
	refreshed[0].ID = "handle-1-v2"
	refreshed[0].Handle = "tg-file-1-refreshed"

	files3, _ := store.RegisterMessage("msg-1", refreshed, time.Time{}, dlFn)
	if len(files3) != 1 || files3[0].URL == files[0].URL || reg.count() != 1 {
		t.Fatalf("expected fresh token on handle ID change (old=%q new=%q count=%d)", files[0].URL, files3[0].URL, reg.count())
	}

	// RevokeMessage removes cached entry and revokes HTTP token.
	store.RevokeMessage("msg-1")

	if reg.count() != 0 {
		t.Fatalf("expected 0 active tokens after RevokeMessage, got %d", reg.count())
	}

	_, err := store.List("msg-1")
	if !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("List() after revoke = %v, want ErrAttachmentNotFound", err)
	}
}

func TestAttachmentStorePreservesDimensions(t *testing.T) {
	reg := newFakeMediaRegistrar(true)
	store := NewAttachmentStore[string]("telegram", 16)
	store.SetMediaRegistrar(reg)

	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte("payload:" + handle), nil
	}

	files, _ := store.RegisterMessage("msg-dim", sampleStoredAttachments(), time.Time{}, dlFn)
	if len(files) != 1 || files[0].Width != 1536 || files[0].Height != 2040 {
		t.Fatalf("unexpected registered file dimensions: %+v", files)
	}

	listed, err := store.List("msg-dim")
	if err != nil || len(listed) != 3 || listed[0].Width != 1536 || listed[0].Height != 2040 {
		t.Fatalf("unexpected List() dimensions: err=%v listed=%+v", err, listed)
	}

	dlInfo, _, err := store.Download(context.Background(), "msg-dim", 0, 0, dlFn)
	if err != nil || dlInfo.Width != 1536 || dlInfo.Height != 2040 {
		t.Fatalf("unexpected Download() dimensions: err=%v info=%+v", err, dlInfo)
	}
}

func TestAttachmentStoreDownloadAndSizeGuards(t *testing.T) {
	reg := newFakeMediaRegistrar(true)
	store := NewAttachmentStore[string]("telegram", 16)
	store.SetMediaRegistrar(reg)

	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte("payload:" + handle), nil
	}

	store.RegisterMessage("msg-1", sampleStoredAttachments(), time.Time{}, dlFn)

	// Download succeeds for both proxied (index 0) and non-proxied downloadable (index 1).
	_, data0, err := store.Download(context.Background(), "msg-1", 0, 4096, dlFn)
	if err != nil || string(data0) != "payload:tg-file-1" {
		t.Fatalf("Download(0) = (%q, %v)", data0, err)
	}

	_, data1, err := store.Download(context.Background(), "msg-1", 1, 4096, dlFn)
	if err != nil || string(data1) != "payload:tg-file-2" {
		t.Fatalf("Download(1) = (%q, %v)", data1, err)
	}

	// Non-downloadable item and nil downloadFn return ErrAttachmentNotAvailable.
	_, _, err = store.Download(context.Background(), "msg-1", 2, 4096, dlFn)
	if !errors.Is(err, ErrAttachmentNotAvailable) {
		t.Fatalf("Download(2) error = %v, want ErrAttachmentNotAvailable", err)
	}

	_, _, err = store.Download(context.Background(), "msg-1", 0, 4096, nil)
	if !errors.Is(err, ErrAttachmentNotAvailable) {
		t.Fatalf("Download(nil fn) error = %v, want ErrAttachmentNotAvailable", err)
	}

	// Out-of-range indices return ErrAttachmentNotFound.
	for _, idx := range []int{-1, 9} {
		_, _, err = store.Download(context.Background(), "msg-1", idx, 4096, dlFn)
		if !errors.Is(err, ErrAttachmentNotFound) {
			t.Fatalf("Download(%d) error = %v, want ErrAttachmentNotFound", idx, err)
		}
	}

	// Size limit enforced before and after download.
	_, _, err = store.Download(context.Background(), "msg-1", 0, 1024, dlFn)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("declared size cap error = %v, want ErrAttachmentTooLarge", err)
	}

	_, _, err = store.Download(context.Background(), "msg-1", 1, 4, dlFn)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("actual size cap error = %v, want ErrAttachmentTooLarge", err)
	}
}

func TestAttachmentStoreSetExpiryLRUEvictionAndEdgeCases(t *testing.T) {
	reg := newFakeMediaRegistrar(true)
	store := NewAttachmentStore[string]("messenger", 2)
	store.SetMediaRegistrar(reg)

	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte(handle), nil
	}

	makeAtt := func(id string) []StoredAttachment[string] {
		return []StoredAttachment[string]{
			{
				ID:            id,
				Filename:      id + ".png",
				ContentType:   "image/png",
				Size:          100,
				Downloadable:  true,
				ProxyOverHTTP: true,
				Handle:        id,
			},
		}
	}

	// SetExpiry propagates tightened deadline to MediaRegistrar.
	store.RegisterMessage("msg-exp", makeAtt("a1"), time.Time{}, dlFn)
	store.SetExpiry("msg-exp", time.Now().Add(150*time.Millisecond))

	// Re-registering with zero or looser expiresAt preserves the tightened disappearing deadline.
	reusedFiles, _ := store.RegisterMessage("msg-exp", makeAtt("a1"), time.Time{}, dlFn)
	if len(reusedFiles) != 1 || reg.count() != 1 {
		t.Fatalf("expected live token reuse on zero-expiry re-register, got len=%d count=%d", len(reusedFiles), reg.count())
	}

	looserFiles, _ := store.RegisterMessage("msg-exp", makeAtt("a1"), time.Now().Add(time.Hour), dlFn)
	if len(looserFiles) != 1 || looserFiles[0].URL != reusedFiles[0].URL || reg.count() != 1 {
		t.Fatalf("expected looser expiresAt not to loosen prior deadline or mint new token")
	}

	time.Sleep(200 * time.Millisecond)

	// MediaRegistrar token itself expired even before calling store.List.
	if _, ok := reg.URL("tok-1"); ok {
		t.Fatal("expected MediaRegistrar token to expire via SetExpiry")
	}

	_, err := store.List("msg-exp")
	if !errors.Is(err, ErrAttachmentExpired) {
		t.Fatalf("expected ErrAttachmentExpired, got %v", err)
	}

	// Already-expired RegisterMessage returns (nil, nil) and does not cache.
	files, fallback := store.RegisterMessage("already-expired", makeAtt("old"), time.Now().Add(-time.Second), dlFn)
	if len(files) != 0 || len(fallback) != 0 {
		t.Fatalf("expected expired RegisterMessage to drop attachments, got (%v, %v)", files, fallback)
	}
}

func TestAttachmentStoreLRUEvictionAndDisabledRegistrar(t *testing.T) {
	reg := newFakeMediaRegistrar(true)
	store := NewAttachmentStore[string]("messenger", 2)
	store.SetMediaRegistrar(reg)

	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte(handle), nil
	}

	makeAtt := func(id string) []StoredAttachment[string] {
		return []StoredAttachment[string]{
			{
				ID:            id,
				Filename:      id + ".png",
				ContentType:   "image/png",
				Size:          100,
				Downloadable:  true,
				ProxyOverHTTP: true,
				Handle:        id,
			},
		}
	}

	// LRU capacity eviction revokes evicted message's HTTP token immediately.
	store.RegisterMessage("m1", makeAtt("m1"), time.Time{}, dlFn)
	store.RegisterMessage("m2", makeAtt("m2"), time.Time{}, dlFn)
	store.RegisterMessage("m3", makeAtt("m3"), time.Time{}, dlFn)

	if reg.count() != 2 {
		t.Fatalf("expected LRU eviction to cap active tokens at 2, got %d", reg.count())
	}

	// SetExpiry with past timestamp immediately revokes token and entry.
	store.SetExpiry("m2", time.Now().Add(-time.Second))

	if reg.count() != 1 {
		t.Fatalf("expected past SetExpiry to revoke m2 immediately, got count=%d", reg.count())
	}

	// Purge revokes remaining owner tokens.
	store.Purge()

	if reg.count() != 0 {
		t.Fatalf("expected 0 tokens after Purge, got %d", reg.count())
	}

	// Disabled registrar keeps attachments in fallback while Download still works.
	disabledStore := NewAttachmentStore[string]("whatsapp", 8)
	disabledStore.SetMediaRegistrar(newFakeMediaRegistrar(false))

	dFiles, dFallback := disabledStore.RegisterMessage("d1", makeAtt("d1"), time.Time{}, dlFn)
	if len(dFiles) != 0 || len(dFallback) != 1 {
		t.Fatalf("expected fallback when registrar disabled, got (%d, %d)", len(dFiles), len(dFallback))
	}

	info, data, err := disabledStore.Download(context.Background(), "d1", 0, 1024, dlFn)
	if err != nil || info.URL != "" || string(data) != "d1" {
		t.Fatalf("Download() with disabled registrar = (%+v, %q, %v)", info, data, err)
	}
}

func TestAttachmentStoreMidDownloadRevokeAndRegistrarSwap(t *testing.T) {
	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte(handle), nil
	}

	makeAtt := func(id string) []StoredAttachment[string] {
		return []StoredAttachment[string]{
			{
				ID:            id,
				Filename:      id + ".png",
				ContentType:   "image/png",
				Size:          100,
				Downloadable:  true,
				ProxyOverHTTP: true,
				Handle:        id,
			},
		}
	}

	// Revoking a message mid-download causes Download to fail instead of returning deleted bytes.
	revReg := newFakeMediaRegistrar(true)
	revStore := NewAttachmentStore[string]("signal", 8)
	revStore.SetMediaRegistrar(revReg)
	revStore.RegisterMessage("mid-rev", makeAtt("mid"), time.Time{}, dlFn)

	_, _, err := revStore.Download(context.Background(), "mid-rev", 0, 1024, func(_ context.Context, _ string) ([]byte, error) {
		revStore.RevokeMessage("mid-rev")

		return []byte("deleted-payload"), nil
	})
	if !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("mid-download revoke error = %v, want ErrAttachmentNotFound", err)
	}

	// Swapping MediaRegistrar revokes tokens on the outgoing registrar.
	regA := newFakeMediaRegistrar(true)
	regB := newFakeMediaRegistrar(true)
	swapStore := NewAttachmentStore[string]("telegram", 8)
	swapStore.SetMediaRegistrar(regA)
	swapStore.RegisterMessage("s1", makeAtt("s1"), time.Time{}, dlFn)

	if regA.count() != 1 {
		t.Fatalf("expected 1 token on regA, got %d", regA.count())
	}

	swapStore.SetMediaRegistrar(regB)

	if regA.count() != 0 {
		t.Fatalf("expected regA tokens revoked on swap, got %d", regA.count())
	}

	infosAfterSwap, err := swapStore.List("s1")
	if err != nil || len(infosAfterSwap) != 1 || infosAfterSwap[0].URL != "" {
		t.Fatalf("expected cached entry preserved with cleared token URL after swap, got (%+v, %v)", infosAfterSwap, err)
	}
}

func TestAttachmentStoreConcurrentRegisterAndPurge(t *testing.T) {
	reg := newFakeMediaRegistrar(true)
	store := &AttachmentStore[string]{} // verify zero-value safety too
	store.SetMediaRegistrar(reg)

	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte(handle), nil
	}

	att := []StoredAttachment[string]{
		{
			ID:            "c1",
			Filename:      "c.jpg",
			ContentType:   "image/jpeg",
			Size:          50,
			Downloadable:  true,
			ProxyOverHTTP: true,
			Handle:        "h",
		},
	}

	var wg sync.WaitGroup

	for i := range 8 {
		wg.Go(func() {
			msgID := fmt.Sprintf("msg-%d", i%3)

			for range 25 {
				store.RegisterMessage(msgID, att, time.Time{}, dlFn)
				store.SetExpiry(msgID, time.Now().Add(time.Minute))
				_, _ = store.List(msgID)
				store.Purge()
			}
		})
	}

	wg.Wait()
	store.Purge()

	if reg.count() != 0 {
		t.Fatalf("expected 0 tokens after final Purge, got %d", reg.count())
	}
}

func TestAttachmentStorePropagatesMaxAttachmentBytesInContext(t *testing.T) {
	if got := MaxAttachmentBytes(nil); got != 0 { //nolint:staticcheck // verify nil-context safety
		t.Fatalf("MaxAttachmentBytes(nil) = %d, want 0", got)
	}

	if got := WithMaxAttachmentBytes(nil, 100); got != nil { //nolint:staticcheck // verify nil-context safety
		t.Fatalf("WithMaxAttachmentBytes(nil, 100) = %v, want nil", got)
	}

	if got := MaxAttachmentBytes(context.Background()); got != 0 {
		t.Fatalf("MaxAttachmentBytes(background) = %d, want 0", got)
	}

	if got := MaxAttachmentBytes(WithMaxAttachmentBytes(context.Background(), -5)); got != 0 {
		t.Fatalf("MaxAttachmentBytes(-5) = %d, want 0", got)
	}

	store := NewAttachmentStore[string]("test", 10)
	store.RegisterMessage("m1", []StoredAttachment[string]{
		{
			ID:           "a1",
			Filename:     "doc.pdf",
			ContentType:  "application/pdf",
			Size:         0,
			Downloadable: true,
			Handle:       "h1",
		},
	}, time.Time{}, nil)

	var seenMax int64

	_, _, err := store.Download(context.Background(), "m1", 0, 4096, func(ctx context.Context, _ string) ([]byte, error) {
		seenMax = MaxAttachmentBytes(ctx)

		return nil, ErrAttachmentTooLarge
	})
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge, got %v", err)
	}

	if seenMax != 4096 {
		t.Fatalf("downloadFn saw MaxAttachmentBytes=%d, want 4096", seenMax)
	}
}
