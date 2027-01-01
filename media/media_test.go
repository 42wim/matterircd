package media

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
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
	"github.com/sirupsen/logrus"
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

func TestSanitizeFilenameAndNormalizeContentType(t *testing.T) {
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
		{name: "space after dot derives mime ext", in: "v1.0 final draft", contentType: "application/pdf", want: "v1.0 final draft.pdf"},
		{name: "long filename truncated", in: strings.Repeat("a", 200) + ".png", contentType: "image/png", want: strings.Repeat("a", 116) + ".png"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SanitizeFilename(tc.in, tc.contentType))
		})
	}

	// Oversized extension must not bypass maxSanitizedFilenameLen.
	hugeExt := SanitizeFilename("a."+strings.Repeat("b", 300), "image/png")
	assert.LessOrEqual(t, len(hugeExt), maxSanitizedFilenameLen)
	assert.True(t, strings.HasSuffix(hugeExt, ".png"))

	// Malformed MIME types must be rejected instead of echoed verbatim.
	assert.Equal(t, "image/jpeg", NormalizeContentType("IMAGE/JPEG; charset=binary"))
	assert.Equal(t, "image/jpeg", NormalizeContentType("image/jpeg; bad==param"))
	assert.Empty(t, NormalizeContentType("not-a-mime"))
	assert.Empty(t, NormalizeContentType("image/jpeg, text/html"))
	assert.Empty(t, NormalizeContentType("text/html\x00; charset=utf-8"))
}

func TestSaveFileSafeCollisionsAndSymlinkProtection(t *testing.T) {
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

	// Pre-existing symlink at next candidate must not be followed or overwritten.
	outside := filepath.Join(t.TempDir(), "victim.txt")

	err = os.WriteFile(outside, []byte("untouched"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(outside, filepath.Join(dir, "photo-1.jpg"))
	if err != nil {
		t.Fatal(err)
	}

	p2, err := SaveFile(dir, "photo.jpg", "image/jpeg", []byte("two"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, filepath.Join(dir, "photo-2.jpg"), p2)

	victimData, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("untouched"), victimData)

	_, err = SaveFile("", "photo.jpg", "image/jpeg", []byte("x"))
	if err == nil {
		t.Fatal("expected error when dir is empty")
	}
}

func TestManagerServeHTTPCacheCoalescingRangesAndHead(t *testing.T) {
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
		Filename:    "my photo café.jpg",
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

	// Two concurrent requests coalesce into a single upstream fetch.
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
			assert.Equal(t, "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'", resp.Header.Get("Content-Security-Policy"))
			assert.Equal(t, "private, no-store", resp.Header.Get("Cache-Control"))
			assert.Equal(t, "image/jpeg", resp.Header.Get("Content-Type"))
			assert.Contains(t, resp.Header.Get("Content-Disposition"), "inline")

			bodies[i], errs[i] = io.ReadAll(resp.Body)
		})
	}

	<-started
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent fetch errors: %v, %v", errs[0], errs[1])
	}

	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, jpegBytes, bodies[0])
	assert.Equal(t, jpegBytes, bodies[1])

	// Subsequent GET, HEAD, and token-only path hit cache cleanly.
	status, _, body := doTestRequest(t, http.MethodGet, ts.URL+"/media/"+token, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, jpegBytes, body)
	assert.Equal(t, int32(1), calls.Load())

	headStatus, _, headBody := doTestRequest(t, http.MethodHead, mediaURL, nil)
	assert.Equal(t, http.StatusOK, headStatus)
	assert.Empty(t, headBody)

	// Range request returns 206 Partial Content.
	rangeStatus, _, rangeBody := doTestRequest(t, http.MethodGet, mediaURL, map[string]string{"Range": "bytes=0-3"})
	assert.Equal(t, http.StatusPartialContent, rangeStatus)
	assert.Equal(t, jpegBytes[:4], rangeBody)

	// 0-byte attachment returning (nil, nil) is cached instead of re-downloaded.
	var emptyCalls atomic.Int32

	_, emptyURL, ok := mgr.Register("whatsapp-1", bridge.MediaEntry{
		Filename:    "empty.txt",
		ContentType: "text/plain",
		Download: func(context.Context) ([]byte, error) {
			emptyCalls.Add(1)

			return nil, nil
		},
	})
	if !ok {
		t.Fatal("expected empty Register to succeed")
	}

	s1, hdr1, b1 := doTestRequest(t, http.MethodGet, emptyURL, nil)
	s2, _, b2 := doTestRequest(t, http.MethodGet, emptyURL, nil)
	assert.Equal(t, http.StatusOK, s1)
	assert.Equal(t, http.StatusOK, s2)
	assert.Equal(t, "default-src 'none'; frame-ancestors 'none'; sandbox", hdr1.Get("Content-Security-Policy"))
	assert.Empty(t, b1)
	assert.Empty(t, b2)
	assert.Equal(t, int32(1), emptyCalls.Load())
}

func TestManagerServeHTTPSecurityErrorsPanicAndInFlightRevoke(t *testing.T) {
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
	assert.Equal(t, "default-src 'none'; frame-ancestors 'none'; sandbox", svgHdr.Get("Content-Security-Policy"))

	// Unknown-size oversized attachment returns 413 and caches size so retry skips download.
	var bigCalls atomic.Int32

	_, bigURL, ok := mgr.Register("whatsapp-1", bridge.MediaEntry{
		Filename:    "huge.bin",
		ContentType: "application/octet-stream",
		Download: func(context.Context) ([]byte, error) {
			bigCalls.Add(1)

			return bytes.Repeat([]byte("x"), 2048), nil
		},
	})
	if !ok {
		t.Fatal("expected big Register to succeed")
	}

	bigStatus1, _, _ := doTestRequest(t, http.MethodGet, bigURL, nil)
	bigStatus2, _, _ := doTestRequest(t, http.MethodGet, bigURL, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, bigStatus1)
	assert.Equal(t, http.StatusRequestEntityTooLarge, bigStatus2)
	assert.Equal(t, int32(1), bigCalls.Load())

	// Panic inside dlFn is recovered and mapped to 502 instead of crashing the server.
	_, panicURL, ok := mgr.Register("whatsapp-1", bridge.MediaEntry{
		Filename: "boom.bin",
		Download: func(context.Context) ([]byte, error) { panic("boom") },
	})
	if !ok {
		t.Fatal("expected panic Register to succeed")
	}

	panicStatus, _, _ := doTestRequest(t, http.MethodGet, panicURL, nil)
	assert.Equal(t, http.StatusBadGateway, panicStatus)

	// Disallowed method, trailing slash, nested slash, and spoofed filename return 405/404.
	postStatus, _, _ := doTestRequest(t, http.MethodPost, svgURL, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, postStatus)

	for _, bad := range []string{
		ts.URL + "/media/" + tok + "/",
		ts.URL + "/media/" + tok + "/a/b",
		ts.URL + "/media/" + tok + "/spoofed.exe",
	} {
		st, _, _ := doTestRequest(t, http.MethodGet, bad, nil)
		assert.Equal(t, http.StatusNotFound, st, bad)
	}

	// Revoking a single token while download is in-flight aborts it and returns 404 (not 200).
	started := make(chan struct{})

	revTok, revURL, ok := mgr.Register("whatsapp-1", bridge.MediaEntry{
		Filename: "secret.txt",
		Download: func(ctx context.Context) ([]byte, error) {
			close(started)
			<-ctx.Done()

			return []byte("must-not-be-served"), nil
		},
	})
	if !ok {
		t.Fatal("expected revocable Register to succeed")
	}

	done := make(chan int, 1)

	go func() {
		st, _, _ := doTestRequest(t, http.MethodGet, revURL, nil)
		done <- st
	}()

	<-started
	mgr.Revoke(revTok)
	assert.Equal(t, http.StatusNotFound, <-done)

	// Owner revocation invalidates remaining tokens for that owner immediately.
	mgr.RevokeOwner("whatsapp-1")

	_, stillValid := mgr.URL(tok)
	assert.False(t, stillValid)

	revokedStatus, _, _ := doTestRequest(t, http.MethodGet, svgURL, nil)
	assert.Equal(t, http.StatusNotFound, revokedStatus)

	// In-flight SetExpiry to past cancels download and returns 404; live MaxSize
	// reduction rejects an already-cached entry with 413.
	expStarted := make(chan struct{})

	expTok, expURL, ok := mgr.Register("whatsapp-2", bridge.MediaEntry{
		Filename: "disappearing.txt",
		Download: func(ctx context.Context) ([]byte, error) {
			close(expStarted)
			<-ctx.Done()

			return []byte("expired-payload"), nil
		},
	})
	if !ok {
		t.Fatal("expected disappearing Register to succeed")
	}

	expDone := make(chan int, 1)

	go func() {
		st, _, _ := doTestRequest(t, http.MethodGet, expURL, nil)
		expDone <- st
	}()

	<-expStarted
	mgr.SetExpiry(expTok, time.Now().Add(-time.Second))
	assert.Equal(t, http.StatusNotFound, <-expDone)

	_, cachedURL, ok := mgr.Register("whatsapp-2", bridge.MediaEntry{
		Filename: "shrink.txt",
		Download: func(context.Context) ([]byte, error) { return bytes.Repeat([]byte("a"), 200), nil },
	})
	if !ok {
		t.Fatal("expected shrink Register to succeed")
	}

	okStatus, _, _ := doTestRequest(t, http.MethodGet, cachedURL, nil)
	assert.Equal(t, http.StatusOK, okStatus)

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         100,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	tooBigStatus, _, _ := doTestRequest(t, http.MethodGet, cachedURL, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, tooBigStatus)
}

func TestManagerExpiryEvictionFastStopAndTLS(t *testing.T) {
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

	// SetExpiry tightens an existing token's expiry deadline.
	expToken, expURL, ok := mgr.Register("signal-1", bridge.MediaEntry{
		Filename:    "ephemeral.txt",
		ContentType: "text/plain",
		Download:    func(context.Context) ([]byte, error) { return []byte("secret"), nil },
	})
	if !ok {
		t.Fatal("expected ephemeral Register to succeed")
	}

	mgr.SetExpiry(expToken, time.Now().Add(35*time.Millisecond))
	time.Sleep(55 * time.Millisecond)

	_, ok = mgr.URL(expToken)
	assert.False(t, ok)

	expStatus, _, _ := doTestRequest(t, http.MethodGet, expURL, nil)
	assert.Equal(t, http.StatusNotFound, expStatus)

	// LRU entry eviction caps registry to MaxCacheEntries = 2 and byte cache <= 16.
	t1, _, _ := mgr.Register("signal-1", bridge.MediaEntry{
		Filename: "1.txt",
		Download: func(context.Context) ([]byte, error) { return []byte("1111111111"), nil },
	})
	t2, u2, _ := mgr.Register("signal-1", bridge.MediaEntry{
		Filename: "2.txt",
		Download: func(context.Context) ([]byte, error) { return []byte("2222222222"), nil },
	})
	t3, u3, _ := mgr.Register("signal-1", bridge.MediaEntry{
		Filename: "3.txt",
		Download: func(context.Context) ([]byte, error) { return []byte("3333333333"), nil },
	})

	_, ok1 := mgr.URL(t1)
	_, ok2 := mgr.URL(t2)
	_, ok3 := mgr.URL(t3)

	assert.False(t, ok1)
	assert.True(t, ok2)
	assert.True(t, ok3)

	s2, _, _ := doTestRequest(t, http.MethodGet, u2, nil)
	s3, _, _ := doTestRequest(t, http.MethodGet, u3, nil)
	assert.Equal(t, http.StatusOK, s2)
	assert.Equal(t, http.StatusOK, s3)

	mgr.mu.Lock()
	cached := mgr.cachedBytes
	mgr.mu.Unlock()
	assert.LessOrEqual(t, cached, int64(16))

	// Stop() cancels blocked downloads promptly instead of stalling httpShutdownTimeout.
	dlStarted := make(chan struct{})

	_, slowURL, ok := mgr.Register("signal-1", bridge.MediaEntry{
		Filename: "slow.bin",
		Download: func(ctx context.Context) ([]byte, error) {
			close(dlStarted)
			<-ctx.Done()

			return nil, ctx.Err()
		},
	})
	if !ok {
		t.Fatal("expected slow Register to succeed")
	}

	reqDone := make(chan struct{})

	go func() {
		defer close(reqDone)

		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, slowURL, nil)
		if reqErr != nil {
			return
		}

		resp, doErr := http.DefaultClient.Do(req)
		if doErr == nil {
			_ = resp.Body.Close()
		}
	}()

	<-dlStarted

	stopStart := time.Now()

	mgr.Stop()
	<-reqDone
	assert.Less(t, time.Since(stopStart), 2*time.Second)
	assert.False(t, mgr.Enabled())
	assert.Empty(t, mgr.ListenAddr())

	// Re-enabling with TLS + LoadCertFn starts HTTPS and calls tlsCloser on Stop().
	cert := generateSelfSignedCert(t)

	var closerCalls atomic.Int32

	err = mgr.ApplyConfig(config.MediaConfig{
		Enabled: true,
		Bind:    "127.0.0.1:0",
		TLS:     true,
	}, TLSFallback{
		LoadCertFn: func(_, _ string) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), func(), error) {
			return func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil },
				func() { closerCalls.Add(1) },
				nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.True(t, mgr.Enabled())
	assert.NotEmpty(t, mgr.ListenAddr())

	mgr.Stop()
	assert.Equal(t, int32(1), closerCalls.Load())
}

func generateSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

func TestCSPForContentTypeAndTLSFallbackPrecedence(t *testing.T) {
	assert.Equal(t,
		"default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'",
		cspForContentType("IMAGE/JPEG; charset=binary"),
	)
	assert.Equal(t,
		"default-src 'none'; media-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'",
		cspForContentType("video/mp4"),
	)
	assert.Equal(t,
		"default-src 'none'; media-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'",
		cspForContentType("audio/ogg"),
	)
	assert.Equal(t,
		"default-src 'none'; object-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'",
		cspForContentType("application/pdf"),
	)
	assert.Equal(t, "default-src 'none'; frame-ancestors 'none'; sandbox", cspForContentType("text/plain; charset=utf-8"))
	assert.Equal(t, "default-src 'none'; frame-ancestors 'none'; sandbox", cspForContentType("image/svg+xml"))

	// TLSFallback precedence: [media] TLSCert/TLSKey > global TLSCert/TLSKey > <TLSDir>/cert.pem & key.pem > ./cert.pem & ./key.pem.
	fromDefault := resolveListenConfig(config.MediaConfig{TLS: true}, TLSFallback{})
	assert.Equal(t, "cert.pem", fromDefault.certPath)
	assert.Equal(t, "key.pem", fromDefault.keyPath)

	fromDir := resolveListenConfig(config.MediaConfig{TLS: true}, TLSFallback{Dir: "/etc/matterircd"})
	assert.Equal(t, filepath.Join("/etc/matterircd", "cert.pem"), fromDir.certPath)
	assert.Equal(t, filepath.Join("/etc/matterircd", "key.pem"), fromDir.keyPath)

	fromGlobal := resolveListenConfig(config.MediaConfig{TLS: true}, TLSFallback{
		Dir:  "/etc/matterircd",
		Cert: "/etc/ssl/global.crt",
		Key:  "/etc/ssl/global.key",
	})
	assert.Equal(t, "/etc/ssl/global.crt", fromGlobal.certPath)
	assert.Equal(t, "/etc/ssl/global.key", fromGlobal.keyPath)

	fromMedia := resolveListenConfig(config.MediaConfig{
		TLS:     true,
		TLSCert: "/etc/ssl/media.crt",
		TLSKey:  "/etc/ssl/media.key",
	}, TLSFallback{
		Dir:  "/etc/matterircd",
		Cert: "/etc/ssl/global.crt",
		Key:  "/etc/ssl/global.key",
	})
	assert.Equal(t, "/etc/ssl/media.crt", fromMedia.certPath)
	assert.Equal(t, "/etc/ssl/media.key", fromMedia.keyPath)
}

func TestSanitizeFilenameWindowsReservedAndSafeMIMEExt(t *testing.T) {
	tests := []struct {
		in          string
		contentType string
		want        string
	}{
		{in: "CON", contentType: "text/plain", want: "_CON.txt"},
		{in: "con.txt", contentType: "text/plain", want: "_con.txt"},
		{in: "nul", contentType: "application/octet-stream", want: "_nul"},
		{in: "PRN.pdf", contentType: "application/pdf", want: "_PRN.pdf"},
		{in: "AUX.tar.gz", contentType: "application/gzip", want: "_AUX.tar.gz"},
		{in: "com1.log", contentType: "text/plain", want: "_com1.log"},
		{in: "LPT9", contentType: "text/plain", want: "_LPT9.txt"},
		{in: "CON .txt", contentType: "text/plain", want: "_CON .txt"},
		{in: "console.txt", contentType: "text/plain", want: "console.txt"},
		{in: "COM10.txt", contentType: "text/plain", want: "COM10.txt"},
		{in: "null.json", contentType: "application/json", want: "null.json"},
	}

	for _, tc := range tests {
		assert.Equal(t, tc.want, SanitizeFilename(tc.in, tc.contentType), tc.in)
	}

	for _, valid := range []string{".jpg", ".tar", ".7z", ".x-custom", ".foo_bar"} {
		assert.True(t, isSafeMIMEExt(valid), valid)
	}

	for _, invalid := range []string{"", ".", "jpg", ".a/b", `.a\b`, ".a b", ".a..b", ".JPG", "." + strings.Repeat("x", 12)} {
		assert.False(t, isSafeMIMEExt(invalid), invalid)
	}
}

func TestSaveFileAtomicRootCollisionMatchingAndDirectFallback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "downloads")

	// Collision splitting must match SanitizeFilename: "v1.0 final draft" has no extension.
	p1, err := SaveFile(dir, "v1.0 final draft", "application/octet-stream", []byte("draft1"))
	if err != nil {
		t.Fatal(err)
	}

	p2, err := SaveFile(dir, "v1.0 final draft", "application/octet-stream", []byte("draft2"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, filepath.Join(dir, "v1.0 final draft"), p1)
	assert.Equal(t, filepath.Join(dir, "v1.0 final draft-1"), p2)

	// No hidden temporary files should remain after SaveFile completes.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".matterircd-tmp-"), "leaked temp file: %s", e.Name())
	}

	// Direct root fallback skips existing files and symlinks while enforcing mode 0600.
	outside := filepath.Join(t.TempDir(), "victim-direct.txt")

	err = os.WriteFile(outside, []byte("untouched"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(outside, filepath.Join(dir, "direct.txt"))
	if err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	name, err := writeUniqueFileDirect(root, "direct", ".txt", []byte("safe"))
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "direct-1.txt", name)

	victim, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, []byte("untouched"), victim)
}

func TestApplyConfigPreservesHealthyServerAndTokensOnReloadFailure(t *testing.T) {
	mgr := NewManager(nil)
	defer mgr.Stop()

	err := mgr.ApplyConfig(config.MediaConfig{
		Enabled:         true,
		Bind:            "127.0.0.1:0",
		TTL:             time.Hour,
		MaxSize:         1024,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	}, TLSFallback{})
	if err != nil {
		t.Fatal(err)
	}

	origAddr := mgr.ListenAddr()

	tok, origURL, ok := mgr.Register("signal-reload", bridge.MediaEntry{
		Filename:    "keep.txt",
		ContentType: "text/plain",
		Download:    func(context.Context) ([]byte, error) { return []byte("still-alive"), nil },
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	status, _, body := doTestRequest(t, http.MethodGet, origURL, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("still-alive"), body)

	// Failed TLS reload on the same address must keep the healthy listener and tokens intact.
	err = mgr.ApplyConfig(config.MediaConfig{
		Enabled: true,
		Bind:    origAddr,
		TLS:     true,
		TLSCert: filepath.Join(t.TempDir(), "missing-cert.pem"),
		TLSKey:  filepath.Join(t.TempDir(), "missing-key.pem"),
	}, TLSFallback{})
	if err == nil {
		t.Fatal("expected TLS reload with missing cert to fail")
	}

	assert.True(t, mgr.Enabled())
	assert.Equal(t, origAddr, mgr.ListenAddr())

	status, _, body = doTestRequest(t, http.MethodGet, origURL, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("still-alive"), body)

	// Failed bind to an occupied port must also preserve the healthy listener and tokens.
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busyLn.Close()

	err = mgr.ApplyConfig(config.MediaConfig{
		Enabled: true,
		Bind:    busyLn.Addr().String(),
	}, TLSFallback{})
	if err == nil {
		t.Fatal("expected reload onto occupied port to fail")
	}

	assert.True(t, mgr.Enabled())
	assert.Equal(t, origAddr, mgr.ListenAddr())

	status, _, body = doTestRequest(t, http.MethodGet, origURL, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("still-alive"), body)

	// Valid restart on a new address preserves registered tokens.
	err = mgr.ApplyConfig(config.MediaConfig{
		Enabled:         true,
		Bind:            "127.0.0.1:0",
		TTL:             time.Hour,
		MaxSize:         1024,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	}, TLSFallback{})
	if err != nil {
		t.Fatal(err)
	}

	newURL, ok := mgr.URL(tok)
	assert.True(t, ok)

	status, _, body = doTestRequest(t, http.MethodGet, newURL, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("still-alive"), body)
}

func TestManagerCancelsOrphanedDownload(t *testing.T) {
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

	// Single disconnected client aborts the orphaned upstream download, and a subsequent retry succeeds.
	var (
		orphanCalls atomic.Int32
		started1    = make(chan struct{})
		canceled1   = make(chan struct{})
	)

	_, orphanURL, ok := mgr.Register("wa-orphan", bridge.MediaEntry{
		Filename:    "orphan.txt",
		ContentType: "text/plain",
		Download: func(ctx context.Context) ([]byte, error) {
			if orphanCalls.Add(1) == 1 {
				close(started1)
				<-ctx.Done()
				close(canceled1)

				return nil, ctx.Err()
			}

			return []byte("retry-ok"), nil
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, orphanURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	reqDone := make(chan struct{})

	go func() {
		defer close(reqDone)

		resp, doErr := http.DefaultClient.Do(req)
		if doErr == nil {
			_ = resp.Body.Close()
		}
	}()

	<-started1
	cancelReq()
	<-reqDone

	select {
	case <-canceled1:
	case <-time.After(2 * time.Second):
		t.Fatal("orphaned download was not canceled after sole waiter disconnected")
	}

	status, _, body := doTestRequest(t, http.MethodGet, orphanURL, nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []byte("retry-ok"), body)
	assert.Equal(t, int32(2), orphanCalls.Load())

	// Pre-canceled caller context must not trigger dlFn.
	var preCancelCalls atomic.Int32

	preTok, _, ok := mgr.Register("wa-precancel", bridge.MediaEntry{
		Filename: "never.txt",
		Download: func(context.Context) ([]byte, error) {
			preCancelCalls.Add(1)

			return []byte("x"), nil
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	deadCtx, deadCancel := context.WithCancel(context.Background())
	deadCancel()

	_, _, st, fetchErr := mgr.fetchForRequest(deadCtx, preTok, "never.txt")
	assert.Equal(t, http.StatusRequestTimeout, st)

	if !errors.Is(fetchErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", fetchErr)
	}

	assert.Zero(t, preCancelCalls.Load())
}

func TestManagerCoalescedWaiterSurvivesPeerDisconnect(t *testing.T) {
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

	// Coalesced download stays alive when one of two waiters disconnects.
	var (
		coalCalls atomic.Int32
		coalStart = make(chan struct{})
		coalGo    = make(chan struct{})
	)

	coalTok, coalURL, ok := mgr.Register("wa-coal", bridge.MediaEntry{
		Filename:    "shared.txt",
		ContentType: "text/plain",
		Download: func(ctx context.Context) ([]byte, error) {
			coalCalls.Add(1)
			close(coalStart)

			select {
			case <-coalGo:
				return []byte("shared-ok"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	c1Ctx, cancel1 := context.WithCancel(context.Background())

	req1, err := http.NewRequestWithContext(c1Ctx, http.MethodGet, coalURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	w1Done := make(chan struct{})

	go func() {
		defer close(w1Done)

		resp, doErr := http.DefaultClient.Do(req1)
		if doErr == nil {
			_ = resp.Body.Close()
		}
	}()

	<-coalStart

	w2Status := make(chan int, 1)
	w2Body := make(chan []byte, 1)

	go func() {
		st, _, b := doTestRequest(t, http.MethodGet, coalURL, nil)
		w2Status <- st

		w2Body <- b
	}()

	assert.Eventually(t, func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()

		ce := mgr.entries[coalTok]

		return ce != nil && ce.inFlight != nil && ce.inFlight.waiters == 2
	}, 2*time.Second, 5*time.Millisecond)

	cancel1()
	<-w1Done

	assert.Eventually(t, func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()

		ce := mgr.entries[coalTok]

		return ce != nil && ce.inFlight != nil && ce.inFlight.waiters == 1
	}, 2*time.Second, 5*time.Millisecond)

	close(coalGo)

	assert.Equal(t, http.StatusOK, <-w2Status)
	assert.Equal(t, []byte("shared-ok"), <-w2Body)
	assert.Equal(t, int32(1), coalCalls.Load())
}

func TestManagerConfigureStartsSweeperAndPrunesOversizedCachedPayloads(t *testing.T) {
	mgr := NewManager(nil)
	defer mgr.Stop()

	ts := httptest.NewServer(mgr)
	defer ts.Close()

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         500,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	mgr.mu.Lock()
	hasSweeper := mgr.sweepCancel != nil
	mgr.mu.Unlock()
	assert.True(t, hasSweeper, "Configure(Enabled: true) should start periodic sweeper")

	var dlCalls atomic.Int32

	_, mediaURL, ok := mgr.Register("wa-prune", bridge.MediaEntry{
		Filename:    "prune.bin",
		ContentType: "application/octet-stream",
		Download: func(context.Context) ([]byte, error) {
			dlCalls.Add(1)

			return bytes.Repeat([]byte("z"), 250), nil
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	st, _, _ := doTestRequest(t, http.MethodGet, mediaURL, nil)
	assert.Equal(t, http.StatusOK, st)

	mgr.mu.Lock()
	cachedBefore := mgr.cachedBytes
	mgr.mu.Unlock()
	assert.Equal(t, int64(250), cachedBefore)

	// Shrinking MaxSize below 250 must immediately prune cached bytes and record size
	// so future GETs return 413 without re-downloading.
	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         100,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	mgr.mu.Lock()
	cachedAfter := mgr.cachedBytes
	mgr.mu.Unlock()
	assert.Zero(t, cachedAfter)

	st, _, _ = doTestRequest(t, http.MethodGet, mediaURL, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, st)
	assert.Equal(t, int32(1), dlCalls.Load())
}

func TestApplyConfigSamePortTLSUpgradeWildcardConflictAndCloserCleanup(t *testing.T) {
	assert.True(t, bindsMayConflict("127.0.0.1:8080", "127.0.0.1:8080", "127.0.0.1:8080"))
	assert.True(t, bindsMayConflict("127.0.0.1:8080", "127.0.0.1:8080", "0.0.0.0:8080"))
	assert.True(t, bindsMayConflict("127.0.0.1:8080", "127.0.0.1:8080", ":8080"))
	assert.True(t, bindsMayConflict(":8080", "[::]:8080", "127.0.0.1:8080"))
	assert.False(t, bindsMayConflict("127.0.0.1:8080", "127.0.0.1:8080", "127.0.0.1:8081"))
	assert.False(t, bindsMayConflict("127.0.0.1:8080", "127.0.0.1:8080", "127.0.0.1:0"))
	assert.False(t, bindsMayConflict("127.0.0.1:8080", "127.0.0.1:8080", "not-a-hostport"))

	mgr := NewManager(nil)
	defer mgr.Stop()

	err := mgr.ApplyConfig(config.MediaConfig{
		Enabled: true,
		Bind:    "127.0.0.1:0",
		TTL:     time.Hour,
		MaxSize: 1024,
	}, TLSFallback{})
	if err != nil {
		t.Fatal(err)
	}

	origAddr := mgr.ListenAddr()

	tok, _, ok := mgr.Register("tls-upgrade", bridge.MediaEntry{
		Filename:    "upgraded.txt",
		ContentType: "text/plain",
		Download:    func(context.Context) ([]byte, error) { return []byte("tls-ok"), nil },
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	// Same-port HTTP -> HTTPS upgrade rebinds cleanly while keeping tokens intact.
	cert := generateSelfSignedCert(t)

	var activeCloserCalls atomic.Int32

	err = mgr.ApplyConfig(config.MediaConfig{
		Enabled: true,
		Bind:    origAddr,
		TLS:     true,
		TTL:     time.Hour,
		MaxSize: 1024,
	}, TLSFallback{
		LoadCertFn: func(_, _ string) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), func(), error) {
			return func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil },
				func() { activeCloserCalls.Add(1) },
				nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, origAddr, mgr.ListenAddr())

	httpsURL, ok := mgr.URL(tok)
	assert.True(t, ok)
	assert.True(t, strings.HasPrefix(httpsURL, "https://"))

	httpsClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test cert
		},
	}
	defer httpsClient.CloseIdleConnections()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, httpsURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := httpsClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, []byte("tls-ok"), body)

	// Failed TLS reload onto an occupied port must close the newly loaded tlsCloser
	// without disturbing the healthy HTTPS listener.
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busyLn.Close()

	var failedCloserCalls atomic.Int32

	err = mgr.ApplyConfig(config.MediaConfig{
		Enabled: true,
		Bind:    busyLn.Addr().String(),
		TLS:     true,
	}, TLSFallback{
		LoadCertFn: func(_, _ string) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), func(), error) {
			return func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil },
				func() { failedCloserCalls.Add(1) },
				nil
		},
	})
	if err == nil {
		t.Fatal("expected occupied-port TLS reload to fail")
	}

	assert.Equal(t, int32(1), failedCloserCalls.Load())
	assert.Zero(t, activeCloserCalls.Load())
	assert.Equal(t, origAddr, mgr.ListenAddr())
}

func TestManagerPropagatesMaxAttachmentBytesAndCachesTooLargeUntilRaised(t *testing.T) {
	mgr := NewManager(nil)
	defer mgr.Stop()

	ts := httptest.NewServer(mgr)
	defer ts.Close()

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         100,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	var (
		calls   atomic.Int32
		seenMax atomic.Int64
	)

	_, mediaURL, ok := mgr.Register("matrix-max", bridge.MediaEntry{
		Filename:    "spoofed.bin",
		ContentType: "application/octet-stream",
		Size:        0, // spoofed unknown size
		Download: func(ctx context.Context) ([]byte, error) {
			calls.Add(1)

			maxBytes := bridge.MaxAttachmentBytes(ctx)
			seenMax.Store(maxBytes)

			if maxBytes > 0 && maxBytes < 250 {
				return nil, bridge.ErrAttachmentTooLarge
			}

			return bytes.Repeat([]byte("Q"), 250), nil
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	// First GET passes MaxSize=100 via context, aborts pre-download, and maps to 413.
	st1, _, _ := doTestRequest(t, http.MethodGet, mediaURL, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, st1)
	assert.Equal(t, int64(100), seenMax.Load())
	assert.Equal(t, int32(1), calls.Load())

	// Second GET while MaxSize is still 100 short-circuits to 413 without re-calling dlFn.
	st2, _, _ := doTestRequest(t, http.MethodGet, mediaURL, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, st2)
	assert.Equal(t, int32(1), calls.Load())

	// Raising MaxSize above 250 allows a fresh download with the updated context limit.
	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         500,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	st3, _, body := doTestRequest(t, http.MethodGet, mediaURL, nil)
	assert.Equal(t, http.StatusOK, st3)
	assert.Len(t, body, 250)
	assert.Equal(t, int64(500), seenMax.Load())
	assert.Equal(t, int32(2), calls.Load())
}

func TestManagerInFlightMaxSizeRaiseDoesNotPoisonOversizedHint(t *testing.T) {
	mgr := NewManager(nil)
	defer mgr.Stop()

	ts := httptest.NewServer(mgr)
	defer ts.Close()

	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         100,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	started := make(chan struct{})
	release := make(chan struct{})

	var calls atomic.Int32

	_, mediaURL, ok := mgr.Register("matrix-inflight", bridge.MediaEntry{
		Filename:    "inflight.bin",
		ContentType: "application/octet-stream",
		Size:        0,
		Download: func(ctx context.Context) ([]byte, error) {
			n := calls.Add(1)
			if n == 1 {
				close(started)
				<-release
			}

			maxBytes := bridge.MaxAttachmentBytes(ctx)
			if maxBytes > 0 && maxBytes < 250 {
				return nil, bridge.ErrAttachmentTooLarge
			}

			return bytes.Repeat([]byte("R"), 250), nil
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	firstStatus := make(chan int, 1)

	go func() {
		st, _, _ := doTestRequest(t, http.MethodGet, mediaURL, nil)
		firstStatus <- st
	}()

	<-started

	// Raise MaxSize while the first download (started with MaxSize=100) is still in flight.
	mgr.Configure(config.MediaConfig{
		Enabled:         true,
		BaseURL:         ts.URL,
		TTL:             time.Hour,
		MaxSize:         500,
		MaxCacheEntries: 10,
		MaxCacheBytes:   2048,
	})

	close(release)

	assert.Equal(t, http.StatusRequestEntityTooLarge, <-firstStatus)

	// Next request under raised MaxSize=500 must NOT be poisoned by oversizedHint(500).
	st2, _, body := doTestRequest(t, http.MethodGet, mediaURL, nil)
	assert.Equal(t, http.StatusOK, st2)
	assert.Len(t, body, 250)
	assert.Equal(t, int32(2), calls.Load())
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.buf.Reset()
}

func TestManagerRedactMessageLogs(t *testing.T) {
	var logBuf syncLogBuffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.DebugLevel)

	mgr := NewManager(logrus.NewEntry(l))
	defer mgr.Stop()

	ts := httptest.NewServer(mgr)
	defer ts.Close()

	mgr.Configure(config.MediaConfig{
		Enabled: true,
		BaseURL: ts.URL,
		TTL:     time.Hour,
		MaxSize: 1024,
	})

	_, failURL, ok := mgr.Register("test-redact-fail", bridge.MediaEntry{
		Filename:    "secret-payroll.pdf",
		ContentType: "application/pdf",
		Download: func(_ context.Context) ([]byte, error) {
			return nil, errors.New("upstream leaked body: confidential salary table")
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	_, panicURL, ok := mgr.Register("test-redact-panic", bridge.MediaEntry{
		Filename:    "secret-merger.docx",
		ContentType: "application/octet-stream",
		Download: func(_ context.Context) ([]byte, error) {
			panic("secret panic payload: project-omega")
		},
	})
	if !ok {
		t.Fatal("expected Register to succeed")
	}

	// Enabled: filenames, error messages, and panic values are redacted.
	mgr.SetRedactMessageLogs(true)

	st, _, _ := doTestRequest(t, http.MethodGet, failURL, nil)
	assert.Equal(t, http.StatusBadGateway, st)

	failOut := logBuf.String()
	assert.NotContains(t, failOut, "secret-payroll.pdf")
	assert.NotContains(t, failOut, "confidential salary table")
	assert.Contains(t, failOut, "[redacted,")

	logBuf.Reset()

	st, _, _ = doTestRequest(t, http.MethodGet, panicURL, nil)
	assert.Equal(t, http.StatusBadGateway, st)

	panicOut := logBuf.String()
	assert.NotContains(t, panicOut, "secret-merger.docx")
	assert.NotContains(t, panicOut, "project-omega")
	assert.Contains(t, panicOut, "[redacted,")

	// Live toggle back to false restores verbatim logging.
	logBuf.Reset()
	mgr.SetRedactMessageLogs(false)

	st, _, _ = doTestRequest(t, http.MethodGet, failURL, nil)
	assert.Equal(t, http.StatusBadGateway, st)

	plainOut := logBuf.String()
	assert.Contains(t, plainOut, "secret-payroll.pdf")
	assert.Contains(t, plainOut, "confidential salary table")
}
