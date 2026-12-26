package bridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeMediaRegistrar struct {
	mu      sync.Mutex
	enabled bool
	seq     int
	entries map[string]struct {
		owner string
		url   string
		entry MediaEntry
	}
}

func newFakeMediaRegistrar(enabled bool) *fakeMediaRegistrar {
	return &fakeMediaRegistrar{
		enabled: enabled,
		entries: make(map[string]struct {
			owner string
			url   string
			entry MediaEntry
		}),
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

	f.seq++
	tok := fmt.Sprintf("tok-%d", f.seq)
	u := "http://media.test/media/" + tok + "/" + entry.Filename
	f.entries[tok] = struct {
		owner string
		url   string
		entry MediaEntry
	}{owner: owner, url: u, entry: entry}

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

	return e.url, true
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
			Filename:      "photo.jpg",
			ContentType:   "image/jpeg",
			Size:          2048,
			Downloadable:  true,
			ProxyOverHTTP: true,
			Handle:        "tg-file-1",
		},
		{
			Filename:      "plain.txt",
			ContentType:   "text/plain",
			Size:          128,
			Downloadable:  true,
			ProxyOverHTTP: false,
			Handle:        "tg-file-2",
		},
		{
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

	// Re-registering identical metadata reuses the live token instead of minting a duplicate.
	files2, _ := store.RegisterMessage("msg-1", atts, time.Time{}, dlFn)
	if len(files2) != 1 || files2[0].URL != files[0].URL || reg.count() != 1 {
		t.Fatalf("expected token reuse (url1=%q url2=%q count=%d)", files[0].URL, files2[0].URL, reg.count())
	}

	// List returns all 3 attachments; only index 0 has an HTTP URL.
	infos, err := store.List("msg-1")
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 3 || infos[0].URL != files[0].URL || infos[1].URL != "" || infos[2].URL != "" {
		t.Fatalf("unexpected List() result: %+v", infos)
	}

	// RevokeMessage removes cached entry and revokes HTTP token.
	store.RevokeMessage("msg-1")

	if reg.count() != 0 {
		t.Fatalf("expected 0 active tokens after RevokeMessage, got %d", reg.count())
	}

	_, err = store.List("msg-1")
	if !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("List() after revoke = %v, want ErrAttachmentNotFound", err)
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

	// Non-downloadable item returns ErrAttachmentNotAvailable.
	_, _, err = store.Download(context.Background(), "msg-1", 2, 4096, dlFn)
	if !errors.Is(err, ErrAttachmentNotAvailable) {
		t.Fatalf("Download(2) error = %v, want ErrAttachmentNotAvailable", err)
	}

	// Out-of-range index returns ErrAttachmentNotFound.
	_, _, err = store.Download(context.Background(), "msg-1", 9, 4096, dlFn)
	if !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("Download(9) error = %v, want ErrAttachmentNotFound", err)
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

func TestAttachmentStoreExpiryAndPurge(t *testing.T) {
	reg := newFakeMediaRegistrar(true)
	store := NewAttachmentStore[string]("messenger", 16)
	store.SetMediaRegistrar(reg)

	dlFn := func(_ context.Context, handle string) ([]byte, error) {
		return []byte(handle), nil
	}

	att := []StoredAttachment[string]{
		{
			Filename:      "ephemeral.png",
			ContentType:   "image/png",
			Size:          100,
			Downloadable:  true,
			ProxyOverHTTP: true,
			Handle:        "h1",
		},
	}

	store.RegisterMessage("exp-1", att, time.Now().Add(30*time.Millisecond), dlFn)
	store.RegisterMessage("keep-1", att, time.Time{}, dlFn)

	time.Sleep(50 * time.Millisecond)

	_, err := store.List("exp-1")
	if !errors.Is(err, ErrAttachmentExpired) {
		t.Fatalf("expected ErrAttachmentExpired, got %v", err)
	}

	if reg.count() != 1 {
		t.Fatalf("expected expired message token to be revoked (remaining=%d)", reg.count())
	}

	// Purge on logout revokes all remaining owner tokens.
	store.Purge()

	if reg.count() != 0 {
		t.Fatalf("expected 0 tokens after Purge, got %d", reg.count())
	}

	_, err = store.List("keep-1")
	if !errors.Is(err, ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after Purge, got %v", err)
	}
}
