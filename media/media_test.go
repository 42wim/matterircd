package media

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	"github.com/stretchr/testify/assert"
)

func doTestRequest(t *testing.T, method, rawURL string, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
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

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		name        string
		in          string
		contentType string
		want        string
	}{
		{name: "simple", in: "photo.jpg", contentType: "image/jpeg", want: "photo.jpg"},
		{name: "path traversal posix", in: "../../etc/passwd", contentType: "text/plain", want: "passwd.txt"},
		{name: "path traversal windows", in: `..\..\secret\doc.pdf`, contentType: "application/pdf", want: "doc.pdf"},
		{name: "empty with jpeg", in: "", contentType: "image/jpeg; charset=binary", want: "attachment.jpg"},
		{name: "empty unknown mime", in: "", contentType: "application/octet-stream", want: "attachment.bin"},
		{name: "leading dots and spaces", in: "  ...hidden.png  ", contentType: "image/png", want: "hidden.png"},
		{name: "control and unsafe chars", in: "my\x00file:name*?.pdf", contentType: "application/pdf", want: "myfile_name__.pdf"},
		{name: "extensionless with audio", in: "voice note", contentType: "audio/ogg; codecs=opus", want: "voice note.ogg"},
		{name: "long filename truncated", in: strings.Repeat("a", 200) + ".png", contentType: "image/png", want: strings.Repeat("a", 116) + ".png"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SanitizeFilename(tc.in, tc.contentType))
		})
	}
}

func TestSaveFileSafeAndCollisionHandling(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "downloads")

	p1, err := SaveFile(dir, "../../evil/photo.jpg", "image/jpeg", []byte("one"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, filepath.Join(dir, "photo.jpg"), p1)

	info, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	p2, err := SaveFile(dir, "photo.jpg", "image/jpeg", []byte("two"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, filepath.Join(dir, "photo-1.jpg"), p2)

	b1, err := os.ReadFile(p1)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("one"), b1)

	b2, err := os.ReadFile(p2)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("two"), b2)

	_, err = SaveFile("", "photo.jpg", "image/jpeg", []byte("x"))
	if err == nil {
		t.Fatal("expected error when dir is empty")
	}
}

func TestManagerServeHTTPCacheCoalescingAndRanges(t *testing.T) {
	mgr := NewManager(nil)
	defer mgr.Stop()

	ts := httptest.NewServer(mgr)
	defer ts.Close()

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         1024,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	var calls atomic.Int32

	release := make(chan struct{})
	started := make(chan struct{}, 2)
	jpegBytes := []byte("\xff\xd8\xff\xe0hello-jpeg-payload")

	token, mediaURL, ok := mgr.Register("whatsapp-1", bridge.MediaEntry{
		Filename:    "my photo.jpg",
		ContentType: "image/jpeg",
		Size:        int64(len(jpegBytes)),
		Download: func(ctx context.Context) ([]byte, error) {
			calls.Add(1)

			started <- struct{}{}

			select {
			case <-release:
				return jpegBytes, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	if !ok || token == "" {
		t.Fatal("expected Register to succeed")
	}

	assert.True(t, strings.HasPrefix(mediaURL, ts.URL+"/media/"+token+"/"))

	// Two concurrent requests coalesce into one upstream download.
	var wg sync.WaitGroup

	bodies := make([][]byte, 2)
	errs := make([]error, 2)

	for i := range 2 {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, mediaURL, nil)
			if err != nil {
				errs[i] = err

				return
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs[i] = err

				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				errs[i] = errors.New(resp.Status)

				return
			}

			assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
			assert.Equal(t, "default-src 'none'; sandbox", resp.Header.Get("Content-Security-Policy"))
			assert.Equal(t, "private, no-store", resp.Header.Get("Cache-Control"))
			assert.Equal(t, "image/jpeg", resp.Header.Get("Content-Type"))
			assert.Contains(t, resp.Header.Get("Content-Disposition"), "inline")

			bodies[i], errs[i] = io.ReadAll(resp.Body)
		})
	}

	<-started
	close(release)
	wg.Wait()

	if errs[0] != nil {
		t.Fatal(errs[0])
	}

	if errs[1] != nil {
		t.Fatal(errs[1])
	}

	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, jpegBytes, bodies[0])
	assert.Equal(t, jpegBytes, bodies[1])

	// Subsequent request hits in-memory cache without re-downloading.
	status, _, body := doTestRequest(t, http.MethodGet, mediaURL, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, jpegBytes, body)
	assert.Equal(t, int32(1), calls.Load())

	// Range request (used by video/audio players) returns 206 Partial Content.
	rangeStatus, _, rangeBody := doTestRequest(t, http.MethodGet, mediaURL, map[string]string{"Range": "bytes=0-3"})
	assert.Equal(t, http.StatusPartialContent, rangeStatus)
	assert.Equal(t, jpegBytes[:4], rangeBody)
}

func TestManagerServeHTTPSecurityAndRevocation(t *testing.T) {
	mgr := NewManager(nil)
	defer mgr.Stop()

	ts := httptest.NewServer(mgr)
	defer ts.Close()

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         1024,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	// SVG forces Content-Disposition: attachment.
	tok, svgURL, ok := mgr.Register("whatsapp-1", bridge.MediaEntry{
		Filename:    "icon.svg",
		ContentType: "image/svg+xml",
		Download:    func(context.Context) ([]byte, error) { return []byte("<svg></svg>"), nil },
	})
	if !ok {
		t.Fatal("expected SVG Register to succeed")
	}

	svgStatus, svgHdr, _ := doTestRequest(t, http.MethodGet, svgURL, nil)
	assert.Equal(t, http.StatusOK, svgStatus)
	assert.Contains(t, svgHdr.Get("Content-Disposition"), "attachment")

	// Oversized attachment returns 413 Request Entity Too Large.
	_, bigURL, ok := mgr.Register("whatsapp-1", bridge.MediaEntry{
		Filename:    "huge.bin",
		ContentType: "application/octet-stream",
		Download:    func(context.Context) ([]byte, error) { return bytes.Repeat([]byte("x"), 2048), nil },
	})
	if !ok {
		t.Fatal("expected big Register to succeed")
	}

	bigStatus, _, _ := doTestRequest(t, http.MethodGet, bigURL, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, bigStatus)

	// Disallowed method returns 405.
	postStatus, _, _ := doTestRequest(t, http.MethodPost, svgURL, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, postStatus)

	// Wrong filename segment returns 404.
	wrongStatus, _, _ := doTestRequest(t, http.MethodGet, ts.URL+"/media/"+tok+"/spoofed.exe", nil)
	assert.Equal(t, http.StatusNotFound, wrongStatus)

	// Owner revocation invalidates all tokens for that owner immediately.
	mgr.RevokeOwner("whatsapp-1")

	_, stillValid := mgr.URL(tok)
	assert.False(t, stillValid)

	revokedStatus, _, _ := doTestRequest(t, http.MethodGet, svgURL, nil)
	assert.Equal(t, http.StatusNotFound, revokedStatus)
}

func TestManagerExpiryAndEvictionAndLiveListener(t *testing.T) {
	mgr := NewManager(nil)
	defer mgr.Stop()

	err := mgr.ApplyConfig(config.MediaConfig{
		Enabled:         true,
		Bind:            "127.0.0.1:0",
		TTL:             time.Hour,
		MaxSize:         1024,
		MaxCacheEntries: 2,
		MaxCacheBytes:   16,
	}, TLSFallback{})
	if err != nil {
		t.Fatal(err)
	}

	assert.True(t, mgr.Enabled())
	assert.NotEmpty(t, mgr.ListenAddr())

	// Disappearing message expiry shorter than TTL is honored.
	expToken, expURL, ok := mgr.Register("signal-1", bridge.MediaEntry{
		Filename:    "ephemeral.txt",
		ContentType: "text/plain",
		ExpiresAt:   time.Now().Add(40 * time.Millisecond),
		Download:    func(context.Context) ([]byte, error) { return []byte("secret"), nil },
	})
	if !ok {
		t.Fatal("expected ephemeral Register to succeed")
	}

	time.Sleep(60 * time.Millisecond)

	_, ok = mgr.URL(expToken)
	assert.False(t, ok)

	expStatus, _, _ := doTestRequest(t, http.MethodGet, expURL, nil)
	assert.Equal(t, http.StatusNotFound, expStatus)

	// LRU entry eviction caps registry to MaxCacheEntries = 2.
	t1, _, ok := mgr.Register("signal-1", bridge.MediaEntry{
		Filename: "1.txt",
		Download: func(context.Context) ([]byte, error) { return []byte("1111111111"), nil },
	})
	if !ok {
		t.Fatal("register 1 failed")
	}

	t2, u2, ok := mgr.Register("signal-1", bridge.MediaEntry{
		Filename: "2.txt",
		Download: func(context.Context) ([]byte, error) { return []byte("2222222222"), nil },
	})
	if !ok {
		t.Fatal("register 2 failed")
	}

	t3, u3, ok := mgr.Register("signal-1", bridge.MediaEntry{
		Filename: "3.txt",
		Download: func(context.Context) ([]byte, error) { return []byte("3333333333"), nil },
	})
	if !ok {
		t.Fatal("register 3 failed")
	}

	_, ok1 := mgr.URL(t1)
	_, ok2 := mgr.URL(t2)
	_, ok3 := mgr.URL(t3)

	assert.False(t, ok1)
	assert.True(t, ok2)
	assert.True(t, ok3)

	// Byte cache eviction keeps total cached bytes <= MaxCacheBytes (16).
	s2, _, _ := doTestRequest(t, http.MethodGet, u2, nil)
	assert.Equal(t, http.StatusOK, s2)

	s3, _, _ := doTestRequest(t, http.MethodGet, u3, nil)
	assert.Equal(t, http.StatusOK, s3)

	mgr.mu.Lock()
	cached := mgr.cachedBytes
	mgr.mu.Unlock()
	assert.LessOrEqual(t, cached, int64(16))

	// Disabling via ApplyConfig shuts down server and clears state.
	err = mgr.ApplyConfig(config.MediaConfig{Enabled: false}, TLSFallback{})
	if err != nil {
		t.Fatal(err)
	}

	assert.False(t, mgr.Enabled())
	assert.Empty(t, mgr.ListenAddr())
}
