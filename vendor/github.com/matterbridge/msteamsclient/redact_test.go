package msteamsclient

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
		{"invalid", redactLevelAll, true},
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

func TestTraceMessageAttachmentsRedaction(t *testing.T) {
	const (
		rawFiles = `[{"title":"confidential-payroll.xlsx","objectUrl":"https://contoso.sharepoint.com/payroll.xlsx"}]`
		imgName  = "private-diagram.png"
		imgURL   = "https://asm.teams.microsoft.com/img?token=tok123"
	)

	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.TraceLevel)

	atts := []Attachment{{ID: "att-1", Name: imgName, ContentType: "image/png", Width: 640, Height: 480, URL: imgURL}}

	// "off": raw JSON & image fields preserved.
	c.SetRedactMessageLogs("off")
	c.traceMessageAttachments("m-1", rawFiles, atts)

	out := buf.String()
	if !strings.Contains(out, "confidential-payroll.xlsx") || !strings.Contains(out, imgName) || !strings.Contains(out, imgURL) {
		t.Fatalf("off level should preserve attachment trace: %s", out)
	}

	// "content": raw JSON, image name, and URL redacted; metadata kept.
	buf.Reset()
	c.SetRedactMessageLogs("content")
	c.traceMessageAttachments("m-1", rawFiles, atts)

	out = buf.String()
	for _, sensitive := range []string{"confidential-payroll.xlsx", "sharepoint.com", imgName, "tok123"} {
		if strings.Contains(out, sensitive) {
			t.Fatalf("content level leaked %q: %s", sensitive, out)
		}
	}

	if !strings.Contains(out, "Message m-1 properties.files: [redacted,") || !strings.Contains(out, `id="att-1"`) {
		t.Fatalf("content level should retain message/attachment IDs: %s", out)
	}
}

func TestTrouterFrameAndURLRedaction(t *testing.T) {
	const (
		rawFrame = "unhandled-confidential-frame-payload"
		rawEvent = `{"name":"trouter.connected","args":[{"note":"private-session"}]}`
		rawURL   = "/v1/users/ME/conversations/19:conv@thread.v2/messages?auth=query-val"
	)

	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.TraceLevel)

	sess := &trouterSession{heartbeatSec: 30}

	// "off": query string still stripped on Trouter message URL; frame payload kept.
	c.SetRedactMessageLogs("off")
	_ = c.handleSocketIOFrame(t.Context(), sess, rawFrame)
	_ = c.handleTrouterMessageFrame(sess, `{"id":0,"method":"POST","url":"`+rawURL+`"}`)

	out := buf.String()
	if strings.Contains(out, "query-val") {
		t.Fatalf("off level leaked Trouter URL query string: %s", out)
	}

	if !strings.Contains(out, rawFrame) || !strings.Contains(out, "/v1/users/ME/conversations/19:conv@thread.v2/messages") {
		t.Fatalf("off level missing expected frame/path: %s", out)
	}

	// "content": raw frames redacted; path without query kept.
	buf.Reset()
	c.SetRedactMessageLogs("content")
	_ = c.handleSocketIOFrame(t.Context(), sess, rawFrame)
	_ = c.handleSocketIOFrame(t.Context(), sess, "6:::ack-payload-data")
	_ = c.handleSocketIOEventFrame(t.Context(), sess, "", rawEvent)
	_ = c.handleTrouterMessageFrame(sess, `{"id":0,"method":"POST","url":"`+rawURL+`"}`)

	out = buf.String()
	for _, sensitive := range []string{rawFrame, "ack-payload-data", "private-session", "query-val"} {
		if strings.Contains(out, sensitive) {
			t.Fatalf("content level leaked %q: %s", sensitive, out)
		}
	}

	// "all": Trouter URL path also redacted.
	buf.Reset()
	c.SetRedactMessageLogs("all")
	_ = c.handleTrouterMessageFrame(sess, `{"id":0,"method":"POST","url":"`+rawURL+`"}`)

	out = buf.String()
	if strings.Contains(out, "19:conv@thread.v2") || !strings.Contains(out, "url=[redacted,") {
		t.Fatalf("all level should redact Trouter URL path: %s", out)
	}
}

func TestSanitizeRequestErrorAndAPILogTransportRedaction(t *testing.T) {
	uErr := &url.Error{
		Op:  "Get",
		URL: "https://trouter.teams.microsoft.com/socket.io/1/?surl=connect-param-tok&epid=ep1",
		Err: errors.New("connection reset by peer"),
	}

	clean := sanitizeRequestError(uErr)
	if strings.Contains(clean.Error(), "connect-param-tok") || strings.Contains(clean.Error(), "epid=") {
		t.Fatalf("sanitizeRequestError leaked query params: %v", clean)
	}

	if !strings.Contains(clean.Error(), "https://trouter.teams.microsoft.com/socket.io/1/") {
		t.Fatalf("sanitizeRequestError dropped base URL: %v", clean)
	}

	// Verify apiLogTransport observes live SetRedactMessageLogs toggles.
	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.SetLogAPICalls("warn")
	c.SetRedactMessageLogs("content")

	tr := newAPILogTransport(msteamsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("raw-proxy-err-body")
	}), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://teams.microsoft.com/v1/users/ME", nil)

	resp, _ := tr.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if strings.Contains(apiBuf.String(), "raw-proxy-err-body") || !strings.Contains(apiBuf.String(), "[redacted,") {
		t.Fatalf("apiLogTransport did not redact error: %s", apiBuf.String())
	}
}

type msteamsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f msteamsRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMsTeamsSanitizeRequestErrorAndPathRedaction(t *testing.T) {
	sentinel := errors.New("teams auth sentinel")
	dirtyURL := "https://" + "alice:tokval" + "@trouter.teams.microsoft.com/v1/threads/19:room@thread.v2/members/8:live:alice?surl=tok#frag"
	dirty := &url.Error{Op: "Get", URL: dirtyURL, Err: sentinel}

	wrapped := fmt.Errorf("dial failed (%w): %w", sentinel, dirty)

	sanitized := sanitizeRequestError(wrapped)
	if !strings.Contains(sanitized.Error(), "dial failed") {
		t.Fatalf("wrapped error lost outer context: %s", sanitized.Error())
	}

	for _, leaked := range []string{"tokval", "surl=tok", "frag"} {
		if strings.Contains(sanitized.Error(), leaked) {
			t.Fatalf("wrapped error leaked %q: %s", leaked, sanitized.Error())
		}
	}

	if !errors.Is(sanitized, sentinel) {
		t.Fatalf("wrapped error lost sentinel")
	}

	if got := sanitizeURLForErr("https://" + "alice:tokval" + "@example.com/p?q=1#frag"); got != "https://example.com/p" {
		t.Fatalf("sanitizeURLForErr = %q", got)
	}

	pathChecks := []struct {
		level  int32
		path   string
		forbid string
		want   string
	}{
		{redactLevelUsers, "/v1/threads/19:room@thread.v2/members/8:live:alice", "alice", "19:room@thread.v2"},
		{redactLevelUsers, "/v1/users/ME/conversations/19:u1_u2@unq.gbl.spaces/messages", "unq.gbl.spaces", "/conversations/[redacted]/messages"},
		{redactLevelUsers, "/users/8:live:alice/profilepicturev2", "alice", "/users/[redacted]/profilepicturev2"},
		{redactLevelAll, "/v1/threads/19:room@thread.v2/members/8:live:alice", "19:room@thread.v2", "/threads/[redacted]/members/[redacted]"},
		{redactLevelAll, "/contoso-tenant-id/oauth2/v2.0/token", "contoso-tenant-id", "/[redacted]/oauth2/v2.0/token"},
		{redactLevelAll, "/common/oauth2/v2.0/token", "[redacted]", "/common/oauth2/v2.0/token"},
	}

	for _, tc := range pathChecks {
		got := redactTeamsAPIPath(tc.level, tc.path)
		if strings.Contains(got, tc.forbid) || !strings.Contains(got, tc.want) {
			t.Fatalf("redactTeamsAPIPath(%d, %q) = %q, want %q without %q", tc.level, tc.path, got, tc.want, tc.forbid)
		}
	}
}

func TestMsTeamsIdentityChannelAndNilLoggerRedaction(t *testing.T) {
	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.InfoLevel)
	c.User = &User{MRI: "8:live:alice_personal", TenantID: "contoso.onmicrosoft.com"}

	c.SetRedactMessageLogs("users")
	c.logAuthenticatedIdentity()

	if strings.Contains(buf.String(), "alice_personal") || !strings.Contains(buf.String(), "contoso.onmicrosoft.com") {
		t.Fatalf("users level identity log unexpected: %s", buf.String())
	}

	buf.Reset()
	c.SetRedactMessageLogs("all")
	c.logAuthenticatedIdentity()

	if strings.Contains(buf.String(), "alice_personal") || strings.Contains(buf.String(), "contoso.onmicrosoft.com") {
		t.Fatalf("all level leaked MRI or tenant: %s", buf.String())
	}

	// emitMessage redacts DM channel at users and group channel at all.
	buf.Reset()

	c.MessageChan = make(chan *Message) // unbuffered, always full
	c.SetRedactMessageLogs("users")
	c.emitMessage(&Message{Type: EventPosted, Channel: "19:u1_u2@unq.gbl.spaces"})

	if strings.Contains(buf.String(), "unq.gbl.spaces") {
		t.Fatalf("emitMessage leaked DM channel at users: %s", buf.String())
	}

	buf.Reset()
	c.SetRedactMessageLogs("all")
	c.emitMessage(&Message{Type: EventPosted, Channel: "19:team-secret@thread.v2"})

	if strings.Contains(buf.String(), "team-secret") {
		t.Fatalf("emitMessage leaked channel at all: %s", buf.String())
	}

	// Nil-logger apiLogTransport must not panic.
	nilTR := newAPILogTransport(msteamsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK}, nil
	}), nil)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://teams.microsoft.com/v1/users/ME", nil)

	resp, rtErr := nilTR.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if rtErr != nil {
		t.Fatalf("nil-logger RoundTrip failed: %v", rtErr)
	}
}

func TestMsTeamsRedactionAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	c := New(Credentials{})
	c.rootLogger.SetOutput(io.Discard)
	c.rootLogger.SetLevel(logrus.InfoLevel)
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.ErrorLevel)
	c.SetRedactMessageLogs("all")

	okResp := &http.Response{StatusCode: http.StatusOK}
	tr := newAPILogTransport(msteamsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://teams.microsoft.com/v1/users/ME/conversations/19:room@thread.v2/messages", nil)

	allocs := testing.AllocsPerRun(100, func() {
		resp, _ := tr.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
	})
	if allocs != 0 {
		t.Fatalf("disabled apiLogTransport.RoundTrip allocated %.1f times, want 0", allocs)
	}

	sess := &trouterSession{heartbeatSec: 30}

	allocs = testing.AllocsPerRun(100, func() {
		_ = c.handleSocketIOFrame(t.Context(), sess, "unhandled-payload")
	})
	if allocs != 0 {
		t.Fatalf("disabled handleSocketIOFrame(unhandled) allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = c.handleSocketIOFrame(t.Context(), sess, "6:::ack")
	})
	if allocs != 0 {
		t.Fatalf("disabled handleSocketIOFrame(ack) allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactPayloadBytes(654321)
	})
	if allocs > 1 {
		t.Fatalf("redactPayloadBytes allocated %.1f times, want <= 1", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = sanitizeURLString("https://trouter.teams.microsoft.com/v4/a?epid=1")
	})
	if allocs != 0 {
		t.Fatalf("sanitizeURLString(query) allocated %.1f times, want 0", allocs)
	}

	c.SetRedactMessageLogs("off")

	allocs = testing.AllocsPerRun(100, func() {
		_ = c.redactFrame("short trouter frame")
	})
	if allocs != 0 {
		t.Fatalf("redactFrame(off, short) allocated %.1f times, want 0", allocs)
	}
}

func TestMsTeamsSetRedactMessageLogsConcurrent(t *testing.T) {
	c := New(Credentials{})
	c.rootLogger.SetOutput(io.Discard)
	c.rootLogger.SetLevel(logrus.TraceLevel)
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.WarnLevel)

	okResp := &http.Response{StatusCode: http.StatusOK}
	tr := newAPILogTransport(msteamsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://teams.microsoft.com/v1/threads/19:r@thread.v2/members/8:live:alice", nil)
	sess := &trouterSession{heartbeatSec: 30}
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

				_ = c.handleSocketIOFrame(t.Context(), sess, "6:::ack-data")
			}
		}(g)
	}

	wg.Wait()
}
