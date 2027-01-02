package googlechatclient

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"
)

func TestSetRedactMessageLogsParsing(t *testing.T) {
	var nilClient *Client
	nilClient.SetRedactMessageLogs("all")

	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.WarnLevel)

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

func TestLogAccountIdentityAndUploadMetadataRedaction(t *testing.T) {
	const (
		email    = "alice.private@example.com"
		orgName  = "Acme Secret Org"
		fileName = "confidential-q4-plan.pdf"
	)

	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.TraceLevel)

	// Email PII redacted starting at "content".
	c.User = &User{ID: "12345", Email: email}

	c.SetRedactMessageLogs("off")
	c.logAccountIdentity()
	c.traceUploadMetadata(fileName, []byte{0x08, 0x01})

	if !strings.Contains(buf.String(), email) || !strings.Contains(buf.String(), fileName) {
		t.Fatalf("off level should retain email and filename:\n%s", buf.String())
	}

	buf.Reset()
	c.SetRedactMessageLogs("content")
	c.logAccountIdentity()
	c.traceUploadMetadata(fileName, []byte{0x08, 0x01})

	out := buf.String()
	if strings.Contains(out, email) || strings.Contains(out, fileName) {
		t.Fatalf("content level leaked email or filename:\n%s", out)
	}

	if !strings.Contains(out, "id: 12345") || !strings.Contains(out, "found our account [redacted] (id: 12345)") || !strings.Contains(out, "[redacted,") {
		t.Fatalf("content level should retain opaque ID and redaction markers without email length:\n%s", out)
	}

	// OrganizationName retained at "users", redacted at "all".
	c.User = &User{ID: "12345", OrganizationName: orgName, OrganizationID: "org-9"}

	buf.Reset()
	c.SetRedactMessageLogs("users")
	c.logAccountIdentity()

	if !strings.Contains(buf.String(), orgName) {
		t.Fatalf("users level should preserve organization name:\n%s", buf.String())
	}

	buf.Reset()
	c.SetRedactMessageLogs("all")
	c.logAccountIdentity()

	if strings.Contains(buf.String(), orgName) || !strings.Contains(buf.String(), "id: org-9") {
		t.Fatalf("all level should redact organization name while keeping org ID:\n%s", buf.String())
	}
}

func TestAPILogTransportRedactsErrors(t *testing.T) {
	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.SetLogAPICalls("warn")
	c.SetRedactMessageLogs("content")

	tr := newAPILogTransport(gchatRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("upstream-proxy-detail-secret")
	}), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://chat.google.com/api/create_topic", nil)

	resp, _ := tr.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if strings.Contains(apiBuf.String(), "upstream-proxy-detail-secret") || !strings.Contains(apiBuf.String(), "[redacted,") {
		t.Fatalf("apiLogTransport did not redact error:\n%s", apiBuf.String())
	}
}

type gchatRoundTripFunc func(*http.Request) (*http.Response, error)

func (f gchatRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGoogleChatSanitizeRequestErrorPreservesWrappersAndSentinels(t *testing.T) {
	dirtyURL := "https://" + "alice:tokval" + "@chat.google.com/webchannel/register?SID=secret-sid#frag"
	dirty := &url.Error{Op: "Post", URL: dirtyURL, Err: ErrAuthExpired}

	wrapped := fmt.Errorf("register: %w", dirty)

	sanitized := sanitizeRequestError(wrapped)
	if !strings.Contains(sanitized.Error(), "register:") {
		t.Fatalf("wrapped error lost outer context: %s", sanitized.Error())
	}

	if strings.Contains(sanitized.Error(), "secret-sid") || strings.Contains(sanitized.Error(), "tokval") || strings.Contains(sanitized.Error(), "frag") {
		t.Fatalf("wrapped error leaked URL secret: %s", sanitized.Error())
	}

	if !errors.Is(sanitized, ErrAuthExpired) {
		t.Fatalf("wrapped error lost ErrAuthExpired sentinel")
	}

	// Clean *url.Error wrapped in fmt.Errorf must be returned untouched (0 allocs).
	cleanWrapped := fmt.Errorf("paginated_world: %w", &url.Error{
		Op:  "Post",
		URL: "https://chat.google.com/api/paginated_world",
		Err: errors.New("eof"),
	})

	gotClean := sanitizeRequestError(cleanWrapped)
	if gotClean != cleanWrapped {
		t.Fatalf("clean wrapped *url.Error was unexpectedly replaced: %v", gotClean)
	}

	// /mole/world redirect redacts SSO host/path at "all".
	var logBuf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&logBuf)
	c.rootLogger.SetLevel(logrus.DebugLevel)
	c.SetRedactMessageLogs("all")
	c.initHTTPClients()
	c.httpClient.Transport = gchatRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": {"https://sso.corp-secret.example/idp/login?relay=tok"}},
			Body:       http.NoBody,
		}, nil
	})

	_ = c.refreshXSRFToken(t.Context())

	if strings.Contains(logBuf.String(), "corp-secret.example") || !strings.Contains(logBuf.String(), "redirected (302) to [redacted]") {
		t.Fatalf("all level leaked redirect target: %s", logBuf.String())
	}

	// Nil-logger apiLogTransport must not panic.
	nilTR := newAPILogTransport(gchatRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK}, nil
	}), nil)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://chat.google.com/api/heartbeat", nil)

	resp, rtErr := nilTR.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if rtErr != nil {
		t.Fatalf("nil-logger RoundTrip failed: %v", rtErr)
	}
}

func TestGoogleChatRedactionAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.ErrorLevel)
	c.SetRedactMessageLogs("all")

	okResp := &http.Response{StatusCode: http.StatusOK}
	tr := newAPILogTransport(gchatRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	for _, rawURL := range []string{
		"https://chat.google.com/api/create_topic",
		"https://chat.google.com/api/heartbeat",
		"https://accounts.google.com/RotateCookies",
	} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, rawURL, nil)

		allocs := testing.AllocsPerRun(100, func() {
			resp, _ := tr.RoundTrip(req)
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
		})
		if allocs != 0 {
			t.Fatalf("disabled apiLogTransport.RoundTrip(%s) allocated %.1f times, want 0", rawURL, allocs)
		}
	}

	allocs := testing.AllocsPerRun(100, func() {
		_ = redactPayloadBytes(99999)
	})
	if allocs > 1 {
		t.Fatalf("redactPayloadBytes allocated %.1f times, want <= 1", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = sanitizeURLString("https://chat.google.com/webchannel/register?SID=abc")
	})
	if allocs != 0 {
		t.Fatalf("sanitizeURLString(query) allocated %.1f times, want 0", allocs)
	}
}

func TestGoogleChatSetRedactMessageLogsConcurrent(t *testing.T) {
	c := New(Credentials{})
	c.rootLogger.SetOutput(io.Discard)
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.WarnLevel)

	okResp := &http.Response{StatusCode: http.StatusOK}
	tr := newAPILogTransport(gchatRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://chat.google.com/api/create_topic", nil)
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
