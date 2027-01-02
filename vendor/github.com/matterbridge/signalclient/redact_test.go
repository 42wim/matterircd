//go:build signal

package signalclient

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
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

func TestSignalmeowWriterRedactsOnlyAtAll(t *testing.T) {
	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.SetLogAPICalls("trace")

	zlog := newSessionZerologger(c.logger, c.apiLogger, &c.closing, &c.redactLogs)

	for _, lvl := range []string{"off", "content", "users"} {
		apiBuf.Reset()
		c.SetRedactMessageLogs(lvl)
		zlog.Trace().Str("raw_data", "confidential-signal-body").Msg("Raw event data")

		if !strings.Contains(apiBuf.String(), "confidential-signal-body") {
			t.Fatalf("level %q should keep signalmeow SDK trace output: %q", lvl, apiBuf.String())
		}
	}

	apiBuf.Reset()
	c.SetRedactMessageLogs("all")
	zlog.Trace().Str("raw_data", "confidential-signal-body").Msg("Raw event data")

	out := apiBuf.String()
	if strings.Contains(out, "confidential-signal-body") || !strings.Contains(out, "[signalmeow] [redacted,") {
		t.Fatalf("level all should redact signalmeow SDK line: %q", out)
	}
}

func TestFormatFailedRecipientsRedactionLevels(t *testing.T) {
	aci := uuid.New()
	c := New(Credentials{})

	// Simulate real contact loaded via recipientToUser where r.Nickname carries
	// the private address-book real name into User.Username.
	u := recipientToUser(&types.Recipient{
		ACI:         aci,
		E164:        "+15551234567",
		Nickname:    "Alice PrivateNickname",
		ContactName: "Alice Realname",
	}, nil)
	if u == nil {
		t.Fatal("recipientToUser returned nil")
	}

	c.CacheUser(u)

	failures := []signalmeow.FailedSendResult{{
		Recipient: libsignalgo.NewACIServiceID(aci),
		Error:     errors.New("delivery-error-detail"),
	}}

	// "off": contact name and error shown.
	c.SetRedactMessageLogs("off")

	out := c.formatFailedRecipients(failures)
	if !strings.Contains(out, "Alice Realname") || !strings.Contains(out, "delivery-error-detail") {
		t.Fatalf("off level should keep contact name and error: %q", out)
	}

	// "content": contact name, private nickname (Username), phone, and error all redacted; opaque ACI kept.
	for _, lvl := range []string{"content", "users", "all"} {
		c.SetRedactMessageLogs(lvl)

		out = c.formatFailedRecipients(failures)
		for _, leaked := range []string{"Alice Realname", "Alice PrivateNickname", "+15551234567", "delivery-error-detail"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("level %q leaked %q: %q", lvl, leaked, out)
			}
		}

		if !strings.Contains(out, aci.String()) {
			t.Fatalf("level %q should preserve opaque ACI: %q", lvl, out)
		}
	}
}

func TestLogAPICallRedactsErrorAtContent(t *testing.T) {
	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.SetRedactMessageLogs("content")

	c.logAPICallOnly("RetrieveProfile", 0, time.Now(), errors.New("https://cdn.signal.org/secret-path"))

	out := apiBuf.String()
	if strings.Contains(out, "secret-path") || !strings.Contains(out, "RetrieveProfile #0 failed") || !strings.Contains(out, "[redacted,") {
		t.Fatalf("expected redacted API error log, got %q", out)
	}
}

func TestSignalRedactionAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.ErrorLevel)
	c.SetRedactMessageLogs("all")

	start := time.Now()

	allocs := testing.AllocsPerRun(100, func() {
		c.logAPICallOnly("RetrieveProfile", 0, start, nil)
	})
	if allocs != 0 {
		t.Fatalf("disabled logAPICallOnly allocated %.1f times, want 0", allocs)
	}

	w := logrusWriter{wsEntry: c.logger, apiEntry: c.apiLogger, closing: &c.closing, redactLogs: &c.redactLogs}
	payload := []byte(`{"level":"debug","message":"raw secret payload"}`)

	allocs = testing.AllocsPerRun(100, func() {
		_, _ = w.WriteLevel(zerolog.DebugLevel, payload)
	})
	if allocs != 0 {
		t.Fatalf("disabled logrusWriter.WriteLevel allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = w.formatLine(payload)
	})
	if allocs > 1 {
		t.Fatalf("logrusWriter.formatLine(all) allocated %.1f times, want <= 1", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactPayloadBytes(98765)
	})
	if allocs > 1 {
		t.Fatalf("redactPayloadBytes allocated %.1f times, want <= 1", allocs)
	}
}

func TestSignalSetRedactMessageLogsConcurrent(t *testing.T) {
	c := New(Credentials{})
	c.rootLogger.SetOutput(io.Discard)
	c.rootAPILogger.SetOutput(io.Discard)
	c.SetLogAPICalls("trace")

	zlog := newSessionZerologger(c.logger, c.apiLogger, &c.closing, &c.redactLogs)
	levels := []string{"off", "content", "users", "all"}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for i := range 100 {
				c.SetRedactMessageLogs(levels[(id+i)%len(levels)])
				zlog.Trace().Str("raw_data", "secret").Msg("event")
				c.logAPICallOnly("RetrieveProfile", 0, time.Now(), nil)
			}
		}(g)
	}

	wg.Wait()
}
