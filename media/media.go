package media

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
)

const (
	mediaPathPrefix        = "/media/"
	tokenByteLen           = 24
	downloadTimeout        = 60 * time.Second
	sweepInterval          = time.Minute
	maxConcurrentDownloads = 16
)

type inFlightDownload struct {
	done    chan struct{}
	cancel  context.CancelFunc
	maxSize int64
	waiters int
	data    []byte
	err     error
}

type cachedEntry struct {
	token       string
	owner       string
	safeName    string
	contentType string
	size        int64
	createdAt   time.Time
	expiresAt   time.Time
	download    func(ctx context.Context) ([]byte, error)

	data     []byte
	inFlight *inFlightDownload

	entryElem *list.Element
	byteElem  *list.Element
}

type ownerState struct {
	//nolint:containedctx // Per-bridge-session cancellation scope revoked on Logout.
	ctx    context.Context
	cancel context.CancelFunc
	tokens map[string]struct{}
}

// Manager implements bridge.MediaRegistrar and serves registered attachments
// over HTTP/HTTPS on demand with bounded LRU caching and TTL eviction.
type Manager struct {
	logger     *logrus.Entry
	redactLogs atomic.Bool

	srvMu     sync.Mutex
	srv       *http.Server
	ln        net.Listener
	serveDone chan struct{}
	srvCfg    serverListenConfig
	tlsCloser func()
	listenAdr string

	mu            sync.Mutex
	enabled       bool
	baseURL       string
	ttl           time.Duration
	maxSize       int64
	maxEntries    int
	maxCacheBytes int64
	cachedBytes   int64

	//nolint:containedctx // Lifecycle context for active download workers and sweeper.
	sessionCtx    context.Context
	sessionCancel context.CancelFunc
	sweepCancel   context.CancelFunc

	entries  map[string]*cachedEntry
	entryLRU *list.List
	byteLRU  *list.List
	owners   map[string]*ownerState

	dlSem chan struct{}
	wg    sync.WaitGroup
}

// NewManager creates a new disabled media Manager.
func NewManager(log *logrus.Entry) *Manager {
	ctx, cancel := context.WithCancel(context.Background())

	return &Manager{
		logger:        log,
		ttl:           config.DefaultMediaTTL,
		maxSize:       config.DefaultMediaMaxSize,
		maxEntries:    config.DefaultMediaMaxCacheEntries,
		maxCacheBytes: config.DefaultMediaMaxCacheBytes,
		sessionCtx:    ctx,
		sessionCancel: cancel,
		entries:       make(map[string]*cachedEntry),
		entryLRU:      list.New(),
		byteLRU:       list.New(),
		owners:        make(map[string]*ownerState),
		dlSem:         make(chan struct{}, maxConcurrentDownloads),
	}
}

// SetRedactMessageLogs controls whether attachment filenames and download error
// details are redacted in media manager logs. Safe to call concurrently.
func (m *Manager) SetRedactMessageLogs(redact bool) {
	if m == nil {
		return
	}

	m.redactLogs.Store(redact)
}

// Configure updates registry limits and enabled state without binding a new
// network listener (useful for httptest-based tests). When disabling, any
// previously started listener is also shut down cleanly.
func (m *Manager) Configure(mc config.MediaConfig) {
	m.srvMu.Lock()
	defer m.srvMu.Unlock()

	m.mu.Lock()
	m.applyRegistryConfigLocked(mc, m.listenAdr)

	if mc.Enabled {
		m.ensureSweeperLocked()
	}

	m.mu.Unlock()

	if !mc.Enabled {
		m.stopListenerOnlyLocked()
		m.wg.Wait()
	}
}

func (m *Manager) applyRegistryConfigLocked(mc config.MediaConfig, actualAddr string) {
	ttl := mc.TTL
	if ttl <= 0 {
		ttl = config.DefaultMediaTTL
	}

	maxSize := mc.MaxSize
	if maxSize <= 0 {
		maxSize = config.DefaultMediaMaxSize
	}

	maxEntries := mc.MaxCacheEntries
	if maxEntries <= 0 {
		maxEntries = config.DefaultMediaMaxCacheEntries
	}

	maxCacheBytes := mc.MaxCacheBytes
	if maxCacheBytes <= 0 {
		maxCacheBytes = config.DefaultMediaMaxCacheBytes
	}

	baseURL := strings.TrimRight(strings.TrimSpace(mc.BaseURL), "/")
	if baseURL == "" {
		bind := actualAddr
		if bind == "" {
			bind = mc.Bind
		}

		if bind == "" {
			bind = config.DefaultMediaBind
		}

		baseURL = deriveBaseURL(bind, mc.TLS)
	}

	m.ttl = ttl
	m.maxSize = maxSize
	m.maxEntries = maxEntries
	m.maxCacheBytes = maxCacheBytes
	m.baseURL = baseURL

	if !mc.Enabled {
		m.disableLocked()

		return
	}

	if !m.enabled {
		m.sessionCtx, m.sessionCancel = context.WithCancel(context.Background())
		m.enabled = true
	}

	m.pruneOversizedPayloadsLocked()
	m.evictExcessLocked()
}

func (m *Manager) pruneOversizedPayloadsLocked() {
	for elem := m.byteLRU.Front(); elem != nil; {
		next := elem.Next()

		ce, _ := elem.Value.(*cachedEntry)
		if ce != nil && int64(len(ce.data)) > m.maxSize {
			if ce.size < int64(len(ce.data)) {
				ce.size = int64(len(ce.data))
			}

			m.clearPayloadLocked(ce)
		}

		elem = next
	}
}

func (m *Manager) disableLocked() {
	m.enabled = false

	if m.sweepCancel != nil {
		m.sweepCancel()
		m.sweepCancel = nil
	}

	if m.sessionCancel != nil {
		m.sessionCancel()
	}

	for _, ce := range m.entries {
		if ce.inFlight != nil && ce.inFlight.cancel != nil {
			ce.inFlight.cancel()
		}
	}

	for owner, st := range m.owners {
		st.cancel()
		delete(m.owners, owner)
	}

	clear(m.entries)
	m.entryLRU.Init()
	m.byteLRU.Init()
	m.cachedBytes = 0
}

// Enabled reports whether the media HTTP server is currently enabled.
func (m *Manager) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.enabled
}

// Register adds a lazily downloadable attachment and returns its token and URL.
func (m *Manager) Register(owner string, entry bridge.MediaEntry) (string, string, bool) {
	if entry.Download == nil {
		return "", "", false
	}

	token, err := generateToken()
	if err != nil {
		if m.logger != nil {
			m.logger.WithError(err).Error("media: failed to generate random token")
		}

		return "", "", false
	}

	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.enabled {
		return "", "", false
	}

	expiresAt := now.Add(m.ttl)
	if !entry.ExpiresAt.IsZero() && entry.ExpiresAt.Before(expiresAt) {
		expiresAt = entry.ExpiresAt
	}

	if !expiresAt.After(now) {
		return "", "", false
	}

	safeName := SanitizeFilename(entry.Filename, entry.ContentType)
	ce := &cachedEntry{
		token:       token,
		owner:       owner,
		safeName:    safeName,
		contentType: NormalizeContentType(entry.ContentType),
		size:        entry.Size,
		createdAt:   now,
		expiresAt:   expiresAt,
		download:    entry.Download,
	}

	ce.entryElem = m.entryLRU.PushFront(ce)
	m.entries[token] = ce

	if owner != "" {
		st := m.ensureOwnerLocked(owner)
		st.tokens[token] = struct{}{}
	}

	m.evictExcessLocked()

	return token, m.buildURLLocked(token, safeName), true
}

// URL returns the current clickable URL for token if it is registered and unexpired.
func (m *Manager) URL(token string) (string, bool) {
	if token == "" {
		return "", false
	}

	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.enabled {
		return "", false
	}

	ce, ok := m.entries[token]
	if !ok {
		return "", false
	}

	if now.After(ce.expiresAt) {
		m.removeEntryLocked(ce)

		return "", false
	}

	return m.buildURLLocked(ce.token, ce.safeName), true
}

// SetExpiry tightens the expiry deadline for token (or revokes it immediately
// if expiresAt has already elapsed).
func (m *Manager) SetExpiry(token string, expiresAt time.Time) {
	if token == "" || expiresAt.IsZero() {
		return
	}

	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	ce, ok := m.entries[token]
	if !ok {
		return
	}

	if !expiresAt.After(now) {
		m.removeEntryLocked(ce)

		return
	}

	if expiresAt.Before(ce.expiresAt) {
		ce.expiresAt = expiresAt
	}
}

// Revoke deletes a single registered media token and cancels/frees any active fetch or cached bytes.
func (m *Manager) Revoke(token string) {
	if token == "" {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if ce, ok := m.entries[token]; ok {
		m.removeEntryLocked(ce)
	}
}

// RevokeOwner cancels in-flight downloads and purges all tokens belonging to owner.
func (m *Manager) RevokeOwner(owner string) {
	if owner == "" {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	st, ok := m.owners[owner]
	if !ok {
		return
	}

	st.cancel()
	delete(m.owners, owner)

	for token := range st.tokens {
		if ce, exists := m.entries[token]; exists {
			m.removeEntryLocked(ce)
		}
	}
}

func (m *Manager) ensureOwnerLocked(owner string) *ownerState {
	if st, ok := m.owners[owner]; ok {
		return st
	}

	ctx, cancel := context.WithCancel(m.sessionCtx)
	st := &ownerState{
		ctx:    ctx,
		cancel: cancel,
		tokens: make(map[string]struct{}),
	}
	m.owners[owner] = st

	return st
}

func (m *Manager) removeEntryLocked(ce *cachedEntry) {
	delete(m.entries, ce.token)

	if ce.inFlight != nil && ce.inFlight.cancel != nil {
		ce.inFlight.cancel()
	}

	if ce.entryElem != nil {
		m.entryLRU.Remove(ce.entryElem)
		ce.entryElem = nil
	}

	m.clearPayloadLocked(ce)

	if ce.owner != "" {
		if st, ok := m.owners[ce.owner]; ok {
			delete(st.tokens, ce.token)

			if len(st.tokens) == 0 {
				st.cancel()
				delete(m.owners, ce.owner)
			}
		}
	}
}

func (m *Manager) clearPayloadLocked(ce *cachedEntry) {
	if ce.byteElem != nil {
		m.byteLRU.Remove(ce.byteElem)
		ce.byteElem = nil
	}

	if ce.data != nil {
		m.cachedBytes -= int64(len(ce.data))
		if m.cachedBytes < 0 {
			m.cachedBytes = 0
		}

		ce.data = nil
	}
}

func (m *Manager) evictExcessLocked() {
	for m.entryLRU.Len() > m.maxEntries {
		back := m.entryLRU.Back()
		if back == nil {
			break
		}

		ce, _ := back.Value.(*cachedEntry)
		if ce != nil {
			m.removeEntryLocked(ce)
		}
	}

	for m.cachedBytes > m.maxCacheBytes {
		back := m.byteLRU.Back()
		if back == nil {
			break
		}

		ce, _ := back.Value.(*cachedEntry)
		if ce != nil {
			m.clearPayloadLocked(ce)
		}
	}
}

func (m *Manager) sweepExpired() {
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	for _, ce := range m.entries {
		if now.After(ce.expiresAt) {
			m.removeEntryLocked(ce)
		}
	}
}

func (m *Manager) buildURLLocked(token, safeName string) string {
	return m.baseURL + mediaPathPrefix + token + "/" + url.PathEscape(safeName)
}

// ServeHTTP serves GET and HEAD requests for /media/<token>[/<filename>].
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

		return
	}

	token, reqName, ok := parseMediaPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)

		return
	}

	data, meta, status, err := m.fetchForRequest(r.Context(), token, reqName)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}

		writeMediaError(w, r, status)

		return
	}

	contentType := resolveServeContentType(meta.contentType, data)
	disposition := "attachment"

	if IsSafeInlineMIME(contentType) {
		disposition = "inline"
	}

	dispHeader := mime.FormatMediaType(disposition, map[string]string{"filename": meta.safeName})
	if dispHeader == "" {
		dispHeader = disposition
	}

	hdr := w.Header()
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Content-Security-Policy", cspForContentType(contentType))
	hdr.Set("Cache-Control", "private, no-store")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("X-Robots-Tag", "noindex, nofollow")
	hdr.Set("Content-Type", contentType)
	hdr.Set("Content-Disposition", dispHeader)

	http.ServeContent(w, r, meta.safeName, meta.createdAt, bytes.NewReader(data))
}

func cspForContentType(contentType string) string {
	mt := NormalizeContentType(contentType)
	if !IsSafeInlineMIME(mt) {
		return "default-src 'none'; frame-ancestors 'none'; sandbox"
	}

	switch {
	case strings.HasPrefix(mt, "image/"):
		// Safe raster images only (SVG is excluded by IsSafeInlineMIME).
		// Allowing same-origin image + inline styles (without bare sandbox)
		// lets browser ImageDocument viewers shrink-to-fit and click-to-zoom.
		return "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'"
	case strings.HasPrefix(mt, "video/"), strings.HasPrefix(mt, "audio/"):
		return "default-src 'none'; media-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'"
	case mt == mimeApplicationPDF:
		return "default-src 'none'; object-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'"
	default:
		return "default-src 'none'; frame-ancestors 'none'; sandbox"
	}
}

type serveMeta struct {
	safeName    string
	contentType string
	createdAt   time.Time
}

func (m *Manager) fetchForRequest(reqCtx context.Context, token, reqName string) ([]byte, serveMeta, int, error) {
	reqErr := reqCtx.Err()
	if reqErr != nil {
		return nil, serveMeta{}, http.StatusRequestTimeout, reqErr
	}

	m.mu.Lock()

	ce, meta, status, err := m.lookupEntryLocked(token, reqName)
	if err != nil {
		m.mu.Unlock()

		return nil, meta, status, err
	}

	if ce.data != nil {
		if int64(len(ce.data)) > m.maxSize {
			m.mu.Unlock()

			return nil, meta, http.StatusRequestEntityTooLarge, bridge.ErrAttachmentTooLarge
		}

		if ce.byteElem != nil {
			m.byteLRU.MoveToFront(ce.byteElem)
		}

		data := ce.data
		m.mu.Unlock()

		return data, meta, http.StatusOK, nil
	}

	inflight := ce.inFlight
	if inflight == nil {
		// Intentionally derive coalesced fetch context from owner/session lifecycle rather than a single caller.
		inflight = m.startDownloadLocked(ce) //nolint:contextcheck
	}

	inflight.waiters++
	m.mu.Unlock()

	select {
	case <-inflight.done:
		m.releaseWaiter(ce, inflight)

		if inflight.err != nil {
			return nil, meta, statusForDownloadErr(inflight.err), inflight.err
		}

		return inflight.data, meta, http.StatusOK, nil
	case <-reqCtx.Done():
		m.releaseWaiter(ce, inflight)

		return nil, meta, http.StatusRequestTimeout, reqCtx.Err()
	}
}

func (m *Manager) releaseWaiter(ce *cachedEntry, inflight *inFlightDownload) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inflight.waiters--
	if inflight.waiters == 0 && ce.inFlight == inflight {
		ce.inFlight = nil

		if inflight.cancel != nil {
			inflight.cancel()
		}
	}
}

func (m *Manager) lookupEntryLocked(token, reqName string) (*cachedEntry, serveMeta, int, error) {
	if !m.enabled {
		return nil, serveMeta{}, http.StatusNotFound, bridge.ErrAttachmentNotFound
	}

	ce, ok := m.entries[token]
	if !ok {
		return nil, serveMeta{}, http.StatusNotFound, bridge.ErrAttachmentNotFound
	}

	if time.Now().After(ce.expiresAt) {
		m.removeEntryLocked(ce)

		return nil, serveMeta{}, http.StatusNotFound, bridge.ErrAttachmentExpired
	}

	if reqName != "" && reqName != ce.safeName {
		return nil, serveMeta{}, http.StatusNotFound, bridge.ErrAttachmentNotFound
	}

	meta := serveMeta{
		safeName:    ce.safeName,
		contentType: ce.contentType,
		createdAt:   ce.createdAt,
	}

	if ce.size > 0 && ce.size > m.maxSize {
		return nil, meta, http.StatusRequestEntityTooLarge, bridge.ErrAttachmentTooLarge
	}

	if ce.entryElem != nil {
		m.entryLRU.MoveToFront(ce.entryElem)
	}

	return ce, meta, http.StatusOK, nil
}

func (m *Manager) startDownloadLocked(ce *cachedEntry) *inFlightDownload {
	parentCtx := m.sessionCtx
	if ce.owner != "" {
		if st, ok := m.owners[ce.owner]; ok {
			parentCtx = st.ctx
		}
	}

	timeout := downloadTimeout
	if remaining := time.Until(ce.expiresAt); remaining < timeout {
		timeout = max(remaining, 0)
	}

	dlCtx, cancel := context.WithTimeout(parentCtx, timeout)
	dlCtx = bridge.WithMaxAttachmentBytes(dlCtx, m.maxSize)

	inflight := &inFlightDownload{
		done:    make(chan struct{}),
		cancel:  cancel,
		maxSize: m.maxSize,
	}
	ce.inFlight = inflight

	dlFn := ce.download
	token := ce.token

	m.wg.Go(func() {
		defer close(inflight.done)
		defer cancel()

		m.runDownload(dlCtx, token, ce, inflight, dlFn)
	})

	return inflight
}

func (m *Manager) runDownload(
	dlCtx context.Context,
	token string,
	ce *cachedEntry,
	inflight *inFlightDownload,
	dlFn func(ctx context.Context) ([]byte, error),
) {
	defer func() {
		if r := recover(); r != nil {
			if m.logger != nil {
				if m.redactLogs.Load() {
					m.logger.Errorf("media: panic downloading attachment %s: %s", config.RedactLogPayload(ce.safeName), config.RedactLogPayload(fmt.Sprint(r)))
				} else {
					m.logger.Errorf("media: panic downloading attachment %q: %v", ce.safeName, r)
				}
			}

			m.finishDownload(token, ce, inflight, nil, fmt.Errorf("download panic: %v", r))
		}
	}()

	if dlCtx.Err() != nil {
		m.finishDownload(token, ce, inflight, nil, dlCtx.Err())

		return
	}

	select {
	case m.dlSem <- struct{}{}:
		defer func() { <-m.dlSem }()
	case <-dlCtx.Done():
		m.finishDownload(token, ce, inflight, nil, dlCtx.Err())

		return
	}

	if dlCtx.Err() != nil {
		m.finishDownload(token, ce, inflight, nil, dlCtx.Err())

		return
	}

	data, err := dlFn(dlCtx)
	m.finishDownload(token, ce, inflight, data, err)
}

func (m *Manager) logDownloadError(safeName string, err error) {
	if m.logger == nil || errors.Is(err, context.Canceled) {
		return
	}

	if m.redactLogs.Load() {
		m.logger.WithError(config.RedactLogError(true, err)).Warnf("media: failed to download attachment %s", config.RedactLogPayload(safeName))

		return
	}

	m.logger.WithError(err).Warnf("media: failed to download attachment %q", safeName)
}

func (m *Manager) finishDownload(token string, ce *cachedEntry, inflight *inFlightDownload, data []byte, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if ce.inFlight == inflight {
		ce.inFlight = nil
	}

	current, ok := m.entries[token]
	if !m.enabled || !ok || current != ce {
		inflight.err = bridge.ErrAttachmentNotFound

		return
	}

	if time.Now().After(ce.expiresAt) {
		m.removeEntryLocked(ce)

		inflight.err = bridge.ErrAttachmentExpired

		return
	}

	if err != nil {
		if errors.Is(err, bridge.ErrAttachmentTooLarge) && inflight.maxSize > 0 && ce.size <= inflight.maxSize {
			ce.size = oversizedHint(inflight.maxSize)
		}

		inflight.err = err
		m.logDownloadError(ce.safeName, err)

		return
	}

	if int64(len(data)) > m.maxSize {
		ce.size = int64(len(data))
		inflight.err = bridge.ErrAttachmentTooLarge

		return
	}

	if data == nil {
		data = []byte{}
	}

	inflight.data = data

	if int64(len(data)) <= m.maxCacheBytes {
		m.clearPayloadLocked(ce)
		ce.data = data
		ce.byteElem = m.byteLRU.PushFront(ce)
		m.cachedBytes += int64(len(data))
		m.evictExcessLocked()
	}
}

func oversizedHint(maxSize int64) int64 {
	if maxSize < math.MaxInt64 {
		return maxSize + 1
	}

	return math.MaxInt64
}

func parseMediaPath(path string) (string, string, bool) {
	rest, ok := strings.CutPrefix(path, mediaPathPrefix)
	if !ok || rest == "" {
		return "", "", false
	}

	token, name, hasSlash := strings.Cut(rest, "/")
	if token == "" {
		return "", "", false
	}

	if !hasSlash {
		return token, "", true
	}

	if name == "" || strings.ContainsRune(name, '/') {
		return "", "", false
	}

	return token, name, true
}

func resolveServeContentType(declared string, data []byte) string {
	mt := NormalizeContentType(declared)
	if mt == "" || mt == mimeOctetStream {
		detected := NormalizeContentType(http.DetectContentType(data))
		if detected != "" {
			mt = detected
		}
	}

	if mt == "" {
		return mimeOctetStream
	}

	if mt == mimeTextPlain {
		return mimeTextPlain + "; charset=utf-8"
	}

	return mt
}

func statusForDownloadErr(err error) int {
	switch {
	case errors.Is(err, bridge.ErrAttachmentTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, bridge.ErrAttachmentNotFound), errors.Is(err, bridge.ErrAttachmentExpired):
		return http.StatusNotFound
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	default:
		return http.StatusBadGateway
	}
}

func writeMediaError(w http.ResponseWriter, r *http.Request, status int) {
	switch status {
	case http.StatusNotFound:
		http.NotFound(w, r)
	case http.StatusRequestEntityTooLarge:
		http.Error(w, "attachment exceeds maximum configured size", status)
	case http.StatusGatewayTimeout:
		http.Error(w, "timed out downloading attachment", status)
	default:
		http.Error(w, "failed to download attachment", status)
	}
}

func generateToken() (string, error) {
	var buf [tokenByteLen]byte

	_, err := rand.Read(buf[:])
	if err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func deriveBaseURL(bind string, useTLS bool) string {
	scheme := "http"
	if useTLS {
		scheme = "https"
	}

	host, port, err := net.SplitHostPort(bind)
	if err != nil {
		return scheme + "://" + bind
	}

	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}

	return scheme + "://" + net.JoinHostPort(host, port)
}
