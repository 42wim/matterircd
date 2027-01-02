package slackclient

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
	"time"

	"github.com/sirupsen/logrus"
	"github.com/slack-go/slack"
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

func TestSlackLogAdapterRedactsOnlyAtAll(t *testing.T) {
	const rawLine = "Sending request: text=confidential-body&token=xoxb-hidden"

	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.rootAPILogger.SetLevel(logrus.TraceLevel)

	adapter := slackLogAdapter{logger: c.apiLogger, redactLogs: &c.redactLogs}

	for _, level := range []string{"off", "content", "users"} {
		apiBuf.Reset()
		c.SetRedactMessageLogs(level)

		err := adapter.Output(2, rawLine+"\n")
		if err != nil {
			t.Fatalf("Output(%s): %v", level, err)
		}

		if !strings.Contains(apiBuf.String(), rawLine) {
			t.Fatalf("level %q should keep SDK trace line, got %q", level, apiBuf.String())
		}
	}

	apiBuf.Reset()
	c.SetRedactMessageLogs("all")

	err := adapter.Output(2, rawLine+"\n")
	if err != nil {
		t.Fatalf("Output(all): %v", err)
	}

	out := apiBuf.String()
	if strings.Contains(out, "confidential-body") || !strings.Contains(out, "slack SDK: [redacted,") {
		t.Fatalf("level all should redact SDK trace line, got %q", out)
	}
}

func TestHTTPClientDoSanitizesQueryAndRedactsErrors(t *testing.T) {
	const (
		queryToken = "ticket-value-xyz"
		errDetail  = "proxy-backend-detail"
	)

	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.rootAPILogger.SetLevel(logrus.WarnLevel)

	hc := newHTTPClient("d=cookie-secret", time.Second, c.logger, c.apiLogger)
	hc.redactLogs = &c.redactLogs
	hc.c.Transport = slackRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New(errDetail)
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://slack.com/api/chat.getPermalink?token="+queryToken, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	// Even at "off", query string must be stripped from logged *url.Error.
	c.SetRedactMessageLogs("off")

	resp, _ := hc.Do(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	out := apiBuf.String()
	if strings.Contains(out, queryToken) {
		t.Fatalf("off level leaked URL query string: %q", out)
	}

	if !strings.Contains(out, errDetail) {
		t.Fatalf("off level should retain non-URL error detail: %q", out)
	}

	// At "content", full error detail is redacted.
	apiBuf.Reset()
	c.SetRedactMessageLogs("content")

	resp, _ = hc.Do(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	out = apiBuf.String()
	if strings.Contains(out, queryToken) || strings.Contains(out, errDetail) || !strings.Contains(out, "[redacted,") {
		t.Fatalf("content level should redact transport error: %q", out)
	}
}

func TestSlackTeamRedactionAtAll(t *testing.T) {
	c := New(Credentials{})
	c.info = &slack.Info{Team: &slack.Team{ID: "T1", Name: "acme-corp"}}

	for _, lvl := range []string{"off", "content", "users"} {
		c.SetRedactMessageLogs(lvl)

		if got := c.teamLogSuffix(); got != " in team acme-corp" {
			t.Fatalf("level %q: teamLogSuffix() = %q", lvl, got)
		}
	}

	c.SetRedactMessageLogs("all")

	if got := c.teamLogSuffix(); got != " in team [redacted]" {
		t.Fatalf("level all: teamLogSuffix() = %q", got)
	}
}

type slackRoundTripFunc func(*http.Request) (*http.Response, error)

func (f slackRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSlackSanitizeRequestErrorAndNilLoggers(t *testing.T) {
	sentinel := errors.New("slack sentinel")

	dirtyURL := "https://" + "alice:tokval" + "@slack.com/api/rtm.connect?token=xoxb-secret#frag"
	dirty := &url.Error{Op: "Get", URL: dirtyURL, Err: sentinel}

	wrapped := fmt.Errorf("rtm connect (%w): %w", sentinel, dirty)

	sanitized := sanitizeRequestError(wrapped)
	if !strings.Contains(sanitized.Error(), "rtm connect") {
		t.Fatalf("wrapped error lost outer context: %s", sanitized.Error())
	}

	if strings.Contains(sanitized.Error(), "tokval") || strings.Contains(sanitized.Error(), "xoxb-secret") || strings.Contains(sanitized.Error(), "frag") {
		t.Fatalf("wrapped error leaked URL secret: %s", sanitized.Error())
	}

	if !errors.Is(sanitized, sentinel) {
		t.Fatalf("wrapped error lost sentinel")
	}

	// Nil loggers must not panic in slackLogAdapter or httpClient.Do.
	var nilAdapter slackLogAdapter

	outErr := nilAdapter.Output(2, "line")
	if outErr != nil {
		t.Fatalf("nil slackLogAdapter.Output: %v", outErr)
	}

	hc := newHTTPClient("", time.Second, nil, nil)
	hc.c.Transport = slackRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK}, nil
	})

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://slack.com/api/auth.test", nil)

	resp, doErr := hc.Do(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if doErr != nil {
		t.Fatalf("nil-logger hc.Do: %v", doErr)
	}
}

func TestSlackRedactionAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.ErrorLevel)
	c.SetRedactMessageLogs("all")

	okResp := &http.Response{StatusCode: http.StatusOK}
	errBoom := errors.New("boom")

	hcDisabled := newHTTPClient("", time.Second, c.logger, c.apiLogger)
	hcDisabled.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://slack.com/api/auth.test", nil)

	allocs := testing.AllocsPerRun(100, func() {
		hcDisabled.logAPIResult(req, okResp, nil, time.Millisecond)
	})
	if allocs != 0 {
		t.Fatalf("disabled logAPIResult(ok) allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		hcDisabled.logAPIResult(req, nil, errBoom, time.Millisecond)
	})
	if allocs != 0 {
		t.Fatalf("disabled logAPIResult(err) allocated %.1f times, want 0", allocs)
	}

	adapter := slackLogAdapter{logger: c.apiLogger, redactLogs: &c.redactLogs}

	allocs = testing.AllocsPerRun(100, func() {
		_ = adapter.Output(2, "Sending request: text=secret\n")
	})
	if allocs != 0 {
		t.Fatalf("disabled slackLogAdapter.Output allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactPayloadBytes(98765)
	})
	if allocs > 1 {
		t.Fatalf("redactPayloadBytes allocated %.1f times, want <= 1", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = sanitizeURLString("https://slack.com/api/chat.postMessage?token=xoxb")
	})
	if allocs != 0 {
		t.Fatalf("sanitizeURLString(query) allocated %.1f times, want 0", allocs)
	}
}

func TestSlackSetRedactMessageLogsConcurrent(t *testing.T) {
	c := New(Credentials{})
	c.rootLogger.SetOutput(io.Discard)
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.TraceLevel)

	hc := newHTTPClient("", time.Second, c.logger, c.apiLogger)
	hc.redactLogs = &c.redactLogs
	hc.c.Transport = slackRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK}, nil
	})

	adapter := slackLogAdapter{logger: c.apiLogger, redactLogs: &c.redactLogs}
	levels := []string{"off", "content", "users", "all"}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for i := range 100 {
				c.SetRedactMessageLogs(levels[(id+i)%len(levels)])

				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://slack.com/api/auth.test", nil)

				resp, _ := hc.Do(req)
				if resp != nil && resp.Body != nil {
					resp.Body.Close()
				}

				_ = adapter.Output(2, "sdk trace line\n")
			}
		}(g)
	}

	wg.Wait()
}
