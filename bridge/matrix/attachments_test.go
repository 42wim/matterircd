package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/media"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/matterbridge/matrixclient"
	"github.com/stretchr/testify/assert"
)

func doMatrixMediaGet(t *testing.T, rawURL string) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, resp.Header.Clone(), body
}

func newTestMediaManager(t *testing.T) (*media.Manager, string) {
	t.Helper()

	mgr := media.NewManager(nil)
	t.Cleanup(mgr.Stop)

	ts := httptest.NewServer(mgr)
	t.Cleanup(ts.Close)

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         1024 * 1024,
		MaxCacheEntries: 32,
		MaxCacheBytes:   4 * 1024 * 1024,
	})

	return mgr, ts.URL
}

func newTestEncryptedFile(t *testing.T, mxc id.ContentURIString, plaintext []byte) (*event.EncryptedFileInfo, []byte) {
	t.Helper()

	ef := attachment.NewEncryptedFile()

	ciphertext := append([]byte(nil), plaintext...)
	ef.EncryptInPlace(ciphertext)

	info := &event.EncryptedFileInfo{
		EncryptedFile: *ef,
		URL:           mxc,
	}

	return info, ciphertext
}

func TestMatrixEncryptedFileHTTPProxyTokenReuseAndDownload(t *testing.T) {
	mgr, baseURL := newTestMediaManager(t)

	plaintext := []byte("\x89PNG\r\n\x1a\nsecret-matrix-e2ee-image")
	mxc := id.ContentURIString("mxc://example.org/enc123")
	encInfo, ciphertext := newTestEncryptedFile(t, mxc, plaintext)

	var decryptCalls atomic.Int32

	m := &Matrix{
		cfg: loadTestConfig(t, ""),
		ctx: context.Background(),
		downloadEncryptedFn: func(ctx context.Context, ef *event.EncryptedFileInfo) ([]byte, error) {
			decryptCalls.Add(1)

			buf := append([]byte(nil), ciphertext...)

			err := ef.DecryptInPlace(buf)
			if err != nil {
				return nil, err
			}

			return buf, nil
		},
	}
	m.SetMediaRegistrar(mgr)

	msg := &matrixclient.Message{
		EventID:  "$encEvent1",
		FileName: "secret.png",
		Text:     "secret.png",
		File:     encInfo,
		Info:     &event.FileInfo{MimeType: "image/png", Size: len(plaintext), Width: 1536, Height: 2040},
	}

	f1 := m.fileFromMessage(msg)
	if f1 == nil {
		t.Fatal("expected bridge.File for encrypted attachment")
	}

	assert.True(t, strings.HasPrefix(f1.URL, baseURL+"/media/"), "got URL %q", f1.URL)
	assert.Contains(t, f1.Name, "secret.png")
	assert.Equal(t, "image/png", f1.MimeType)
	assert.Equal(t, 1536, f1.Width)
	assert.Equal(t, 2040, f1.Height)
	assert.Equal(t, int64(len(plaintext)), f1.Size)

	// Calling fileFromMessage again (e.g. scrollback/replay) must reuse the live token.
	f2 := m.fileFromMessage(msg)
	if f2 == nil {
		t.Fatal("expected bridge.File on second call")
	}

	assert.Equal(t, f1.URL, f2.URL)

	// HTTP GET must lazily decrypt and serve plaintext.
	status, hdr, body := doMatrixMediaGet(t, f1.URL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, plaintext, body)
	assert.Equal(t, "image/png", hdr.Get("Content-Type"))
	assert.Equal(t, int32(1), decryptCalls.Load())

	// ListAttachments and DownloadAttachment accept both "$id" and "id" without "$".
	infos, err := m.ListAttachments(context.Background(), "encEvent1")
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(infos))
	}

	assert.Equal(t, "secret.png", infos[0].Filename)
	assert.Equal(t, "image/png", infos[0].ContentType)
	assert.Equal(t, 1536, infos[0].Width)
	assert.Equal(t, 2040, infos[0].Height)
	assert.Equal(t, f1.URL, infos[0].URL)

	info, gotData, err := m.DownloadAttachment(context.Background(), "encEvent1", 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "secret.png", info.Filename)
	assert.Equal(t, 1536, info.Width)
	assert.Equal(t, 2040, info.Height)
	assert.Equal(t, plaintext, gotData)
	assert.Equal(t, int32(2), decryptCalls.Load())
}

func TestMatrixEncryptedFileDisabledServerFallbackAndUnencryptedNoProxy(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	plaintext := []byte("hello-plain-matrix-file")
	mxcPlain := id.ContentURIString("mxc://example.org/plain42")
	mxcEnc := id.ContentURIString("mxc://example.org/enc42")
	encInfo, ciphertext := newTestEncryptedFile(t, mxcEnc, plaintext)

	m.downloadPlainFn = func(ctx context.Context, uri id.ContentURIString) ([]byte, error) {
		assert.Equal(t, mxcPlain, uri)

		return plaintext, nil
	}
	m.downloadEncryptedFn = func(ctx context.Context, ef *event.EncryptedFileInfo) ([]byte, error) {
		buf := append([]byte(nil), ciphertext...)

		err := ef.DecryptInPlace(buf)
		if err != nil {
			return nil, err
		}

		return buf, nil
	}

	// With media server disabled (nil/disabled registrar), encrypted files fall back to PublicLink,
	// while DownloadAttachment still decrypts on demand.
	disabledMgr := media.NewManager(nil)
	defer disabledMgr.Stop()

	m.SetMediaRegistrar(disabledMgr)

	encFile := m.fileFromMessage(&matrixclient.Message{
		EventID:  "$encDisabled",
		FileName: "doc.bin",
		File:     encInfo,
		Info:     &event.FileInfo{MimeType: "application/octet-stream", Size: len(plaintext)},
	})
	if encFile == nil {
		t.Fatal("expected bridge.File")
	}

	assert.Equal(t, m.mc.PublicLink(mxcEnc), encFile.URL)

	_, gotEnc, err := m.DownloadAttachment(context.Background(), "$encDisabled", 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, plaintext, gotEnc)

	// Even with media server enabled, unencrypted Matrix files keep PublicLink (ProxyOverHTTP=false)
	// while DownloadAttachment still fetches via Download.
	enabledMgr, baseURL := newTestMediaManager(t)
	m.SetMediaRegistrar(enabledMgr)

	plainFile := m.fileFromMessage(&matrixclient.Message{
		EventID:  "$plainEv",
		FileName: "note.txt",
		URL:      mxcPlain,
		Info:     &event.FileInfo{MimeType: "text/plain", Size: len(plaintext)},
	})
	if plainFile == nil {
		t.Fatal("expected bridge.File")
	}

	assert.False(t, strings.HasPrefix(plainFile.URL, baseURL+"/media/"))
	assert.Equal(t, m.mc.PublicLink(mxcPlain), plainFile.URL)

	info, gotPlain, err := m.DownloadAttachment(context.Background(), "$plainEv", 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "note.txt", info.Filename)
	assert.Equal(t, plaintext, gotPlain)
}

func TestMatrixRedactionAndLogoutRevokeMediaTokens(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, nil)
	defer cleanup()

	m.editEventIDs, _ = lru.New[id.EventID, id.EventID](16)
	m.latestEditIDs, _ = lru.New[id.EventID, id.EventID](16)

	mgr, _ := newTestMediaManager(t)
	m.SetMediaRegistrar(mgr)

	plaintext := []byte("secret-bytes")
	enc1, ct1 := newTestEncryptedFile(t, "mxc://example.org/ev1", plaintext)
	enc2, ct2 := newTestEncryptedFile(t, "mxc://example.org/ev2", plaintext)

	m.downloadEncryptedFn = func(ctx context.Context, ef *event.EncryptedFileInfo) ([]byte, error) {
		var buf []byte
		if ef.URL == enc1.URL {
			buf = append([]byte(nil), ct1...)
		} else {
			buf = append([]byte(nil), ct2...)
		}

		err := ef.DecryptInPlace(buf)
		if err != nil {
			return nil, err
		}

		return buf, nil
	}

	f1 := m.fileFromMessage(&matrixclient.Message{
		EventID:  "$redactMe",
		FileName: "one.txt",
		File:     enc1,
		Info:     &event.FileInfo{MimeType: "text/plain", Size: len(plaintext)},
	})
	f2 := m.fileFromMessage(&matrixclient.Message{
		EventID:  "$logoutMe",
		FileName: "two.txt",
		File:     enc2,
		Info:     &event.FileInfo{MimeType: "text/plain", Size: len(plaintext)},
	})

	// Redacting $redactMe revokes its HTTP token and cache entry, leaving $logoutMe alive.
	m.cacheText("$redactMe", "one.txt")
	m.handleRedaction(&matrixclient.Redaction{
		RoomID:     "!room1:example.org",
		TargetID:   "$redactMe",
		TargetType: event.EventMessage,
		Sender:     "@bob:example.org",
	}, false, "")

	status, _, _ := doMatrixMediaGet(t, f1.URL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err := m.ListAttachments(context.Background(), "$redactMe")
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after redaction, got %v", err)
	}

	status, _, body := doMatrixMediaGet(t, f2.URL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, plaintext, body)

	// Logout revokes all remaining tokens for this Matrix session and prevents new registrations.
	err = m.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	status, _, _ = doMatrixMediaGet(t, f2.URL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = m.ListAttachments(context.Background(), "$logoutMe")
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after Logout, got %v", err)
	}

	// Post-logout fileFromMessage must not resurrect an HTTP token.
	f3 := m.fileFromMessage(&matrixclient.Message{
		EventID:  "$afterLogout",
		FileName: "three.txt",
		File:     enc2,
		Info:     &event.FileInfo{MimeType: "text/plain", Size: len(plaintext)},
	})
	assert.Equal(t, m.mc.PublicLink(enc2.URL), f3.URL)

	_, err = m.ListAttachments(context.Background(), "$afterLogout")
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound for post-logout registration, got %v", err)
	}
}

func TestMatrixConcurrentEncryptedDownloadIsRaceFree(t *testing.T) {
	plaintext := bytes.Repeat([]byte("concurrent-decrypt-"), 64)
	mxc := id.ContentURIString("mxc://example.org/concurrent")
	encInfo, ciphertext := newTestEncryptedFile(t, mxc, plaintext)

	m := &Matrix{
		cfg: loadTestConfig(t, ""),
		ctx: context.Background(),
		downloadEncryptedFn: func(ctx context.Context, ef *event.EncryptedFileInfo) ([]byte, error) {
			buf := append([]byte(nil), ciphertext...)

			err := ef.DecryptInPlace(buf)
			if err != nil {
				return nil, err
			}

			return buf, nil
		},
	}

	_ = m.fileFromMessage(&matrixclient.Message{
		EventID:  "$concurrentEv",
		FileName: "big.bin",
		File:     encInfo,
		Info:     &event.FileInfo{MimeType: "application/octet-stream", Size: len(plaintext)},
	})

	const workers = 8

	var wg sync.WaitGroup

	errs := make(chan error, workers)

	for range workers {
		wg.Go(func() {
			_, got, err := m.DownloadAttachment(context.Background(), "$concurrentEv", 0)
			if err != nil {
				errs <- err

				return
			}

			if !bytes.Equal(got, plaintext) {
				errs <- errors.New("decrypted payload mismatch")
			}
		})
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}
}

func TestMatrixDownloadMaxSizeEnforcement(t *testing.T) {
	cfg := loadTestConfig(t, "[media]\nMaxSize = 10\n")

	m := &Matrix{
		cfg: cfg,
		ctx: context.Background(),
		downloadPlainFn: func(ctx context.Context, uri id.ContentURIString) ([]byte, error) {
			return bytes.Repeat([]byte("a"), 20), nil
		},
	}

	// Declared oversized attachment is rejected before download.
	_ = m.fileFromMessage(&matrixclient.Message{
		EventID:  "$declaredBig",
		FileName: "huge.bin",
		URL:      "mxc://example.org/huge",
		Info:     &event.FileInfo{MimeType: "application/octet-stream", Size: 100},
	})

	_, _, err := m.DownloadAttachment(context.Background(), "$declaredBig", 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge for declared size, got %v", err)
	}

	// Undeclared oversized payload is rejected after download.
	_ = m.fileFromMessage(&matrixclient.Message{
		EventID:  "$actualBig",
		FileName: "sneaky.bin",
		URL:      "mxc://example.org/sneaky",
		Info:     &event.FileInfo{MimeType: "application/octet-stream", Size: 5},
	})

	_, _, err = m.DownloadAttachment(context.Background(), "$actualBig", 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge for actual size, got %v", err)
	}
}

func TestMatrixHydrateAttachmentFromHomeserverEvent(t *testing.T) {
	payload := []byte("hydrated-from-rest-event")

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/_matrix/client/v3/rooms/!room1:example.org/event/$hydratedEv":
			raw, err := json.Marshal(map[string]any{
				"type":             "m.room.message",
				"event_id":         "$hydratedEv",
				"room_id":          "!room1:example.org",
				"sender":           "@bob:example.org",
				"origin_server_ts": 1700000000000,
				"content": map[string]any{
					"msgtype": "m.file",
					"body":    "report.txt",
					"url":     "mxc://example.org/restfile1",
					"info": map[string]any{
						"mimetype": "image/jpeg",
						"size":     len(payload),
						"w":        1536,
						"h":        2040,
					},
				},
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)

				return true
			}

			_, _ = w.Write(raw)

			return true
		case "/_matrix/client/v1/media/download/example.org/restfile1":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(payload)

			return true
		default:
			return false
		}
	})
	defer cleanup()

	// Seed msgRoomCache only (simulating an attachment evicted from AttachmentStore LRU).
	m.msgRoomCache.Add("$hydratedEv", "!room1:example.org")

	infos, err := m.ListAttachments(context.Background(), "$hydratedEv")
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 hydrated attachment, got %d", len(infos))
	}

	assert.Equal(t, "report.txt", infos[0].Filename)
	assert.Equal(t, "image/jpeg", infos[0].ContentType)
	assert.Equal(t, 1536, infos[0].Width)
	assert.Equal(t, 2040, infos[0].Height)

	_, got, err := m.DownloadAttachment(context.Background(), "hydratedEv", 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, payload, got)
}

func TestMatrixLogoutCancelsInFlightDownload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	started := make(chan struct{})

	m := &Matrix{
		cfg:    loadTestConfig(t, ""),
		ctx:    ctx,
		cancel: cancel,
		downloadPlainFn: func(dlCtx context.Context, _ id.ContentURIString) ([]byte, error) {
			close(started)
			<-dlCtx.Done()

			return nil, dlCtx.Err()
		},
	}

	_ = m.fileFromMessage(&matrixclient.Message{
		EventID:  "$inflight",
		FileName: "slow.bin",
		URL:      "mxc://example.org/slow",
		Info:     &event.FileInfo{MimeType: "application/octet-stream", Size: 16},
	})

	errCh := make(chan error, 1)

	go func() {
		_, _, err := m.DownloadAttachment(context.Background(), "$inflight", 0)
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("download did not start")
	}

	err := m.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	select {
	case dlErr := <-errCh:
		if !errors.Is(dlErr, context.Canceled) {
			t.Fatalf("expected context.Canceled after Logout, got %v", dlErr)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight download did not unblock on Logout")
	}
}

func TestMatrixModifyPostDeleteRevokesAttachment(t *testing.T) {
	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{},
			},
		},
	}

	var redactCalled atomic.Bool

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/rooms/!room1:example.org/redact/$delMe/") {
			redactCalled.Store(true)

			_, _ = w.Write([]byte(`{"event_id":"$redaction1"}`))

			return true
		}

		return false
	})
	defer cleanup()

	mgr, baseURL := newTestMediaManager(t)
	m.SetMediaRegistrar(mgr)

	plaintext := []byte("delete-me-secret")
	encInfo, ct := newTestEncryptedFile(t, "mxc://example.org/delme", plaintext)
	m.downloadEncryptedFn = func(_ context.Context, ef *event.EncryptedFileInfo) ([]byte, error) {
		buf := append([]byte(nil), ct...)

		err := ef.DecryptInPlace(buf)
		if err != nil {
			return nil, err
		}

		return buf, nil
	}

	m.msgRoomCache.Add("$delMe", "!room1:example.org")

	f := m.fileFromMessage(&matrixclient.Message{
		EventID:  "$delMe",
		FileName: "secret.txt",
		File:     encInfo,
		Info:     &event.FileInfo{MimeType: "text/plain", Size: len(plaintext)},
	})
	if f == nil || !strings.HasPrefix(f.URL, baseURL+"/media/") {
		t.Fatalf("expected HTTP media URL, got %+v", f)
	}

	// Empty eventID must not mint an untrackable HTTP token.
	emptyEvFile := m.fileFromMessage(&matrixclient.Message{
		EventID:  "",
		FileName: "no-id.txt",
		File:     encInfo,
		Info:     &event.FileInfo{MimeType: "text/plain", Size: len(plaintext)},
	})
	if emptyEvFile == nil {
		t.Fatal("expected bridge.File fallback for empty eventID")
	}

	assert.Equal(t, m.mc.PublicLink(encInfo.URL), emptyEvFile.URL)

	err := m.ModifyPost(context.Background(), "$delMe", "")
	if err != nil {
		t.Fatal(err)
	}

	assert.True(t, redactCalled.Load())

	status, _, _ := doMatrixMediaGet(t, f.URL)
	assert.Equal(t, http.StatusNotFound, status)

	_, err = m.ListAttachments(context.Background(), "$delMe")
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound after ModifyPost delete, got %v", err)
	}
}

func TestMatrixHydrateEncryptedRoomOfFallbackAndRedactedSkips(t *testing.T) {
	plaintext := []byte("hydrated-encrypted-payload")
	mxc := id.ContentURIString("mxc://example.org/encRest1")
	encInfo, ciphertext := newTestEncryptedFile(t, mxc, plaintext)

	syncPayload := map[string]any{
		"next_batch": "s1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/_matrix/client/v3/rooms/!room1:example.org/event/$encCold":
			raw, err := json.Marshal(map[string]any{
				"type":             "m.room.message",
				"event_id":         "$encCold",
				"room_id":          "!room1:example.org",
				"sender":           "@bob:example.org",
				"origin_server_ts": 1700000000000,
				"content": map[string]any{
					"msgtype":  "m.file",
					"body":     "cipher.bin",
					"filename": "cipher.bin",
					"file":     encInfo,
					"info": map[string]any{
						"mimetype": "application/octet-stream",
						"size":     len(plaintext),
					},
				},
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)

				return true
			}

			_, _ = w.Write(raw)

			return true
		case "/_matrix/client/v3/rooms/!room1:example.org/event/$redactedRest":
			raw, err := json.Marshal(map[string]any{
				"type":             "m.room.message",
				"event_id":         "$redactedRest",
				"room_id":          "!room1:example.org",
				"sender":           "@bob:example.org",
				"origin_server_ts": 1700000000001,
				"content": map[string]any{
					"msgtype": "m.file",
					"body":    "stale.txt",
					"url":     "mxc://example.org/stale",
				},
				"unsigned": map[string]any{
					"redacted_because": map[string]any{
						"type":     "m.room.redaction",
						"event_id": "$red1",
					},
				},
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)

				return true
			}

			_, _ = w.Write(raw)

			return true
		case "/_matrix/client/v3/rooms/!room1:example.org/event/$undecryptable":
			_, _ = w.Write([]byte(`{"type":"m.room.encrypted","event_id":"$undecryptable","room_id":"!room1:example.org","sender":"@bob:example.org","content":{}}`))

			return true
		case "/_matrix/client/v1/media/download/example.org/encRest1":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(ciphertext)

			return true
		default:
			return false
		}
	})
	defer cleanup()

	mgr, baseURL := newTestMediaManager(t)
	m.SetMediaRegistrar(mgr)

	// msgRoomCache is intentionally cold: roomOf must locate $encCold in !room1:example.org,
	// hydrate the encrypted attachment, mint an HTTP URL, and serve decrypted bytes.
	infos, err := m.ListAttachments(context.Background(), "$encCold")
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 hydrated encrypted attachment, got %d", len(infos))
	}

	assert.Equal(t, "cipher.bin", infos[0].Filename)
	assert.True(t, strings.HasPrefix(infos[0].URL, baseURL+"/media/"), "got URL %q", infos[0].URL)

	status, _, body := doMatrixMediaGet(t, infos[0].URL)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, plaintext, body)

	_, got, err := m.DownloadAttachment(context.Background(), "encCold", 0)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, plaintext, got)

	// Redacted events and undecryptable m.room.encrypted events must not hydrate.
	m.msgRoomCache.Add("$redactedRest", "!room1:example.org")

	_, err = m.ListAttachments(context.Background(), "$redactedRest")
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound for redacted event, got %v", err)
	}

	m.msgRoomCache.Add("$undecryptable", "!room1:example.org")

	_, err = m.ListAttachments(context.Background(), "$undecryptable")
	if !errors.Is(err, bridge.ErrAttachmentNotFound) {
		t.Fatalf("expected ErrAttachmentNotFound for undecryptable event, got %v", err)
	}
}

func TestMatrixPreDownloadMaxSizeEnforcement(t *testing.T) {
	plaintext := bytes.Repeat([]byte("M"), 512)
	mxcPlain := id.ContentURIString("mxc://example.org/plain512")
	mxcEnc := id.ContentURIString("mxc://example.org/enc512")
	encInfo, ciphertext := newTestEncryptedFile(t, mxcEnc, plaintext)

	var srvHits atomic.Int32

	syncPayload := map[string]any{
		"next_batch": "b1",
		"rooms": map[string]any{
			"join": map[string]any{
				"!room1:example.org": map[string]any{},
			},
		},
	}

	m, cleanup := newTestMatrixWithSync(t, syncPayload, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/plain512"):
			srvHits.Add(1)
			w.Header().Set("Content-Length", "512")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(plaintext)

			return true
		case strings.HasSuffix(r.URL.Path, "/enc512"):
			srvHits.Add(1)
			w.Header().Set("Content-Length", "512")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(ciphertext)

			return true
		default:
			return false
		}
	})
	defer cleanup()

	m.cfg = loadTestConfig(t, "[media]\nMaxSize = \"256B\"\n")

	mgr := media.NewManager(nil)
	t.Cleanup(mgr.Stop)

	ts := httptest.NewServer(mgr)
	t.Cleanup(ts.Close)

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         256,
		MaxCacheEntries: 16,
		MaxCacheBytes:   4096,
	})
	m.SetMediaRegistrar(mgr)

	// Register both plain and encrypted attachments with spoofed Size=0.
	_ = m.registerAttachment("$plainSpoof", "plain.bin", "application/octet-stream", 0, 0, 0, mxcPlain, nil)
	encURL := m.registerAttachment("$encSpoof", "enc.bin", "application/octet-stream", 0, 0, 0, mxcEnc, encInfo)

	// Direct DownloadAttachment enforces MaxSize pre-download via matrixclient.DownloadMaxBytes.
	_, _, err := m.DownloadAttachment(context.Background(), "$plainSpoof", 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("plain DownloadAttachment: got %v, want ErrAttachmentTooLarge", err)
	}

	_, _, err = m.DownloadAttachment(context.Background(), "$encSpoof", 0)
	if !errors.Is(err, bridge.ErrAttachmentTooLarge) {
		t.Fatalf("encrypted DownloadAttachment: got %v, want ErrAttachmentTooLarge", err)
	}

	// HTTP proxy path also receives MaxSize via context and returns 413.
	st, _, _ := doMatrixMediaGet(t, encURL)
	assert.Equal(t, http.StatusRequestEntityTooLarge, st)
	assert.Equal(t, int32(3), srvHits.Load())
}
