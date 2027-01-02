package whatsappclient

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"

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
		{"bad", redactLevelAll, true},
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

func TestWALogrusAdapterRedactsOnlyAtAll(t *testing.T) {
	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.SetLogAPICalls("debug")

	root := newWALogger(c.apiLogger, "whatsmeow", &c.redactLogs)
	recv := root.Sub("Recv")
	qr := root.Sub("QRChannel")

	node := &waBinary.Node{
		Tag: "message",
		Attrs: waBinary.Attrs{
			"from":   "15551234567@s.whatsapp.net",
			"notify": "Alice PushName",
		},
	}

	// "off", "content", "users": SDK adapter preserves output (except QRChannel, always redacted).
	for _, lvl := range []string{"off", "content", "users"} {
		apiBuf.Reset()
		c.SetRedactMessageLogs(lvl)

		recv.Debugf("%s", node)
		root.Warnf("Push name of %s changed to %s", "15551234567@s.whatsapp.net", "Alice PushName")
		qr.Debugf("Emitting QR code %s", "qr-raw-secret")

		out := apiBuf.String()
		if !strings.Contains(out, "Alice PushName") || !strings.Contains(out, "15551234567@s.whatsapp.net") {
			t.Fatalf("level %q should retain whatsmeow SDK output:\n%s", lvl, out)
		}

		if strings.Contains(out, "qr-raw-secret") {
			t.Fatalf("level %q leaked QR code:\n%s", lvl, out)
		}
	}

	// "all": SDK adapter redacts node stanzas (preserving tag only) and all other SDK lines.
	apiBuf.Reset()
	c.SetRedactMessageLogs("all")

	recv.Debugf("%s", node)
	root.Warnf("Push name of %s changed to %s", "15551234567@s.whatsapp.net", "Alice PushName")
	root.Errorf("Failed to handle stream error %s", node)

	out := apiBuf.String()
	for _, sensitive := range []string{"Alice PushName", "15551234567@s.whatsapp.net"} {
		if strings.Contains(out, sensitive) {
			t.Fatalf("level all leaked %q via SDK adapter:\n%s", sensitive, out)
		}
	}

	if !strings.Contains(out, "[whatsmeow/Recv] <message> [redacted]") || !strings.Contains(out, "[whatsmeow] [redacted]") {
		t.Fatalf("level all expected tag-only redacted SDK logs:\n%s", out)
	}
}

func TestRedactPhoneJIDAndAPIErrors(t *testing.T) {
	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)

	phoneJID := types.NewJID("15551234567", types.DefaultUserServer)
	lidJID := types.NewJID("99887766", types.HiddenUserServer)
	groupJID := types.NewJID("1203630001", types.GroupServer)

	c.SetRedactMessageLogs("off")

	if got := c.redactJID(phoneJID); got != "15551234567@s.whatsapp.net" {
		t.Fatalf("off level should keep phone JID, got %q", got)
	}

	c.SetRedactMessageLogs("content")

	if got := c.redactJID(phoneJID); got != redactedMarker {
		t.Fatalf("content level should redact phone JID, got %q", got)
	}

	if got := c.redactJID(lidJID); got != "99887766@lid" {
		t.Fatalf("content level should preserve opaque LID, got %q", got)
	}

	if got := c.redactJID(groupJID); got != "1203630001@g.us" {
		t.Fatalf("content level should preserve opaque group JID, got %q", got)
	}

	if got := c.redactCacheKey(phoneJID, "15551234567@s.whatsapp.net:MSG-1"); got != "[redacted]:MSG-1" {
		t.Fatalf("content level should redact phone prefix in cacheKey, got %q", got)
	}

	// Device-qualified AD-JID cache key must strip the whole JID including device suffix.
	adJID := types.NewADJID("15551234567", 0, 2)
	if got := c.redactCacheKey(adJID, "15551234567:2@s.whatsapp.net:MSG-2"); got != "[redacted]:MSG-2" {
		t.Fatalf("content level corrupted AD-JID cacheKey, got %q", got)
	}

	// Legacy (@c.us) and hosted (@hosted) phone JIDs must also be redacted.
	legacyJID := types.NewJID("15551234567", types.LegacyUserServer)
	hostedJID := types.NewJID("15551234567", types.HostedServer)

	if got := c.redactJID(legacyJID); got != redactedMarker {
		t.Fatalf("content level leaked @c.us JID, got %q", got)
	}

	if got := c.redactJID(hostedJID); got != redactedMarker {
		t.Fatalf("content level leaked @hosted JID, got %q", got)
	}

	if got := c.redactCacheKey(legacyJID, "15551234567@c.us:MSG-3"); got != "[redacted]:MSG-3" {
		t.Fatalf("content level leaked @c.us cacheKey, got %q", got)
	}

	c.logAPICallOnly("GetUserInfo", 0, time.Now(), errors.New("no LID found for 15551234567@s.whatsapp.net"))

	out := apiBuf.String()
	if strings.Contains(out, "15551234567") || !strings.Contains(out, "[redacted,") {
		t.Fatalf("content level should redact API error containing phone JID: %q", out)
	}

	// Nil-entry waLogrusAdapter must never panic.
	nilAdapter := newWALogger(nil, "whatsmeow")
	nilAdapter.Debugf("test %s", "val")
	nilAdapter.Infof("test %s", "val")
	nilAdapter.Warnf("test %s", "val")
	nilAdapter.Errorf("test %s", "val")
}

func TestWhatsAppRedactionAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(io.Discard)
	c.rootAPILogger.SetLevel(logrus.ErrorLevel)
	c.SetRedactMessageLogs("all")

	start := time.Now()

	allocs := testing.AllocsPerRun(100, func() {
		c.logAPICallOnly("GetUserInfo", 0, start, nil)
	})
	if allocs != 0 {
		t.Fatalf("disabled logAPICallOnly allocated %.1f times, want 0", allocs)
	}

	adapter := newWALoggerWithModule(c.apiLogger, "whatsmeow/Recv", &c.redactLogs)

	allocs = testing.AllocsPerRun(100, func() {
		adapter.Debugf("disabled message")
	})
	if allocs != 0 {
		t.Fatalf("disabled waLogrusAdapter.Debugf allocated %.1f times, want 0", allocs)
	}

	// Non-node redacted line uses precomputed string (0 allocs).
	allocs = testing.AllocsPerRun(100, func() {
		_ = adapter.formatRedacted()
	})
	if allocs != 0 {
		t.Fatalf("waLogrusAdapter.formatRedacted(non-node) allocated %.1f times, want 0", allocs)
	}

	node := &waBinary.Node{Tag: "message"}
	nodeArgs := []any{node}

	allocs = testing.AllocsPerRun(100, func() {
		_ = adapter.formatRedacted(nodeArgs...)
	})
	if allocs > 1 {
		t.Fatalf("waLogrusAdapter.formatRedacted(node) allocated %.1f times, want <= 1", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactPayloadBytes(98765)
	})
	if allocs > 1 {
		t.Fatalf("redactPayloadBytes allocated %.1f times, want <= 1", allocs)
	}
}

func TestWhatsAppSetRedactMessageLogsConcurrent(t *testing.T) {
	c := New(Credentials{})
	c.rootLogger.SetOutput(io.Discard)
	c.rootAPILogger.SetOutput(io.Discard)
	c.SetLogAPICalls("debug")

	recv := newWALogger(c.apiLogger, "whatsmeow", &c.redactLogs).Sub("Recv")
	node := &waBinary.Node{Tag: "message"}
	levels := []string{"off", "content", "users", "all"}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for i := range 100 {
				c.SetRedactMessageLogs(levels[(id+i)%len(levels)])
				recv.Debugf("%s", node)
				c.logAPICallOnly("GetUserInfo", 0, time.Now(), nil)
			}
		}(g)
	}

	wg.Wait()
}
