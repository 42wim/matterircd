package rocketchatclient

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/sirupsen/logrus"
)

func TestSetRedactMessageLogsParsing(t *testing.T) {
	var nilClient *Client
	nilClient.SetRedactMessageLogs("all")

	var buf bytes.Buffer

	rootLogger, _ := newLoggers()
	rootLogger.SetOutput(&buf)
	rootLogger.SetLevel(logrus.WarnLevel)

	c := &Client{
		rootLogger: rootLogger,
		logger:     rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
	}

	cases := []struct {
		in      string
		want    int32
		wantWrn bool
	}{
		{"", redactLevelOff, false},
		{"off", redactLevelOff, false},
		{"false", redactLevelOff, false},
		{"content", redactLevelContent, false},
		{"true", redactLevelContent, false},
		{"users", redactLevelUsers, false},
		{"all", redactLevelAll, false},
		{"unknown", redactLevelAll, true},
	}

	for _, tc := range cases {
		buf.Reset()
		c.SetRedactMessageLogs(tc.in)

		if got := c.redactLevel(); got != tc.want {
			t.Fatalf("SetRedactMessageLogs(%q) = %d, want %d", tc.in, got, tc.want)
		}

		hasWarn := strings.Contains(buf.String(), "Failed to parse specified redact-message-logs level")
		if hasWarn != tc.wantWrn {
			t.Fatalf("SetRedactMessageLogs(%q): warn=%v, want %v", tc.in, hasWarn, tc.wantWrn)
		}
	}
}

func TestWithRedactMessageLogsOption(t *testing.T) {
	o := defaultOptions()
	WithRedactMessageLogs("all")(&o)

	if o.redactLogs != "all" {
		t.Fatalf("WithRedactMessageLogs: got %q, want %q", o.redactLogs, "all")
	}
}

func TestParseAPIErrorBoundsNonJSONBody(t *testing.T) {
	longBody := []byte(strings.Repeat("x", maxNonJSONErrorBodyLen+200))

	err := parseAPIError(http.StatusBadGateway, longBody)

	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		t.Fatalf("expected *APIError, got %T", err)
	}

	if len(apiErr.Message) != maxNonJSONErrorBodyLen+3 || !strings.HasSuffix(apiErr.Message, "...") {
		t.Fatalf("expected bounded error body (%d+3), got len=%d", maxNonJSONErrorBodyLen, len(apiErr.Message))
	}
}

func TestSanitizeRequestErrorAndAPILogTransportRedaction(t *testing.T) {
	uErr := &url.Error{
		Op:  "Get",
		URL: "https://rc.example.org/api/v1/chat.search?roomId=r1&searchText=confidential-query",
		Err: errors.New("dial tcp timeout"),
	}

	clean := sanitizeRequestError(uErr)
	if strings.Contains(clean.Error(), "confidential-query") || strings.Contains(clean.Error(), "roomId=") {
		t.Fatalf("sanitizeRequestError leaked query string: %v", clean)
	}

	if !strings.Contains(clean.Error(), "https://rc.example.org/api/v1/chat.search") {
		t.Fatalf("sanitizeRequestError dropped base URL: %v", clean)
	}

	var apiBuf bytes.Buffer

	_, rootAPI := newLoggers()
	rootAPI.SetOutput(&apiBuf)
	rootAPI.SetLevel(logrus.WarnLevel)

	var redactLogs atomic.Int32
	redactLogs.Store(redactLevelContent)

	tr := newAPILogTransport(rcRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("proxy-secret-error-body")
	}), rootAPI.WithFields(logrus.Fields{"prefix": apiLogPrefix}))
	tr.redactLogs = &redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://rc.example.org/api/v1/chat.search", nil)

	resp, _ := tr.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if strings.Contains(apiBuf.String(), "proxy-secret-error-body") || !strings.Contains(apiBuf.String(), "[redacted,") {
		t.Fatalf("apiLogTransport did not redact error:\n%s", apiBuf.String())
	}
}

type rcRoundTripFunc func(*http.Request) (*http.Response, error)

func (f rcRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestRocketChatSanitizeWrappersUTF8TruncationAndNilLogger(t *testing.T) {
	sentinel := errors.New("rc sentinel")
	dirtyURL := "https://" + "alice:tokval" + "@rc.example.org/api/v1/chat.search?searchText=secret#frag"
	dirty := &url.Error{Op: "Get", URL: dirtyURL, Err: sentinel}

	wrapped := fmt.Errorf("chat.search (%w): %w", sentinel, dirty)

	sanitized := sanitizeRequestError(wrapped)
	if !strings.Contains(sanitized.Error(), "chat.search") {
		t.Fatalf("wrapped error lost outer context: %s", sanitized.Error())
	}

	if strings.Contains(sanitized.Error(), "tokval") || strings.Contains(sanitized.Error(), "secret") || strings.Contains(sanitized.Error(), "frag") {
		t.Fatalf("wrapped error leaked secret: %s", sanitized.Error())
	}

	if !errors.Is(sanitized, sentinel) {
		t.Fatalf("wrapped error lost sentinel")
	}

	// Multi-byte UTF-8 boundary must never be split into invalid UTF-8.
	utf8Body := []byte(strings.Repeat("a", maxNonJSONErrorBodyLen-1) + "😀trailing")

	truncated := truncateErrorBody(utf8Body)
	if !utf8.ValidString(truncated) {
		t.Fatalf("truncateErrorBody split multi-byte UTF-8 rune: %q", truncated)
	}

	if !strings.HasSuffix(truncated, "...") || len(truncated) > maxNonJSONErrorBodyLen+3 {
		t.Fatalf("unexpected truncated result (len=%d): %q", len(truncated), truncated)
	}

	// Nil-logger apiLogTransport must not panic.
	nilTR := newAPILogTransport(rcRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK}, nil
	}), nil)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://rc.example.org/api/v1/info", nil)

	resp, rtErr := nilTR.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if rtErr != nil {
		t.Fatalf("nil-logger RoundTrip failed: %v", rtErr)
	}
}

func TestRocketChatRedactionAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	_, rootAPI := newLoggers()
	rootAPI.SetOutput(io.Discard)
	rootAPI.SetLevel(logrus.ErrorLevel)

	var redactLogs atomic.Int32
	redactLogs.Store(redactLevelAll)

	okResp := &http.Response{StatusCode: http.StatusOK}
	tr := newAPILogTransport(rcRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), rootAPI.WithFields(logrus.Fields{"prefix": apiLogPrefix}))
	tr.redactLogs = &redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://rc.example.org/api/v1/chat.search", nil)

	allocs := testing.AllocsPerRun(100, func() {
		resp, _ := tr.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
	})
	if allocs != 0 {
		t.Fatalf("disabled apiLogTransport.RoundTrip allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactPayloadBytes(98765)
	})
	if allocs > 1 {
		t.Fatalf("redactPayloadBytes allocated %.1f times, want <= 1", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = sanitizeURLString("https://rc.example.org/api/v1/chat.search?searchText=secret")
	})
	if allocs != 0 {
		t.Fatalf("sanitizeURLString(query) allocated %.1f times, want 0", allocs)
	}
}

func TestRocketChatSetRedactMessageLogsConcurrent(t *testing.T) {
	rootLogger, rootAPI := newLoggers()
	rootLogger.SetOutput(io.Discard)
	rootAPI.SetOutput(io.Discard)
	rootAPI.SetLevel(logrus.WarnLevel)

	c := &Client{
		rootLogger: rootLogger,
		logger:     rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
	}

	okResp := &http.Response{StatusCode: http.StatusOK}
	tr := newAPILogTransport(rcRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), rootAPI.WithFields(logrus.Fields{"prefix": apiLogPrefix}))
	tr.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://rc.example.org/api/v1/chat.search", nil)
	levels := []string{"off", "content", "users", "all"}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for i := range 100 {
				c.SetRedactMessageLogs(levels[(id+i)%len(levels)])

				resp, _ := tr.RoundTrip(req)
				if resp != nil && resp.Body != nil {
					resp.Body.Close()
				}
			}
		}(g)
	}

	wg.Wait()
}
