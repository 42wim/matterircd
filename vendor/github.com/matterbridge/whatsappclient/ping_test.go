package whatsappclient

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWhatsAppClientPingAndAPILogging(t *testing.T) {
	var apiLogBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiLogBuf)
	c.SetLogAPICalls("warn")

	// Disconnected client fails fast.
	err := c.Ping(t.Context())
	if err == nil {
		t.Fatal("expected Ping error when disconnected")
	}

	// Canceled ctx fails fast.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err = c.WsPing(canceledCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	c.connected.Store(true)

	// Successful active keepalive IQ probe.
	c.keepAliveFunc = func(context.Context) (bool, bool) {
		return true, true
	}

	err = c.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	if !strings.Contains(apiLogBuf.String(), "Ping #0") {
		t.Fatalf("expected API log entry for Ping, got %q", apiLogBuf.String())
	}

	// Failed keepalive IQ probe returns error.
	c.keepAliveFunc = func(context.Context) (bool, bool) {
		return false, true
	}

	err = c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected WsPing error on failed keepalive")
	}

	// Mid-ping disconnect must fail even if whatsmeow's SendKeepAlive unblocks with true.
	c.keepAliveFunc = func(context.Context) (bool, bool) {
		c.connected.Store(false)

		return true, true
	}

	err = c.WsPing(t.Context())
	if err == nil {
		t.Fatal("expected WsPing error when connection drops mid-ping")
	}

	c.connected.Store(true)

	// Context timeout surfaces DeadlineExceeded.
	c.keepAliveFunc = func(ctx context.Context) (bool, bool) {
		<-ctx.Done()

		return false, false
	}

	timeoutCtx, timeoutCancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	err = c.WsPing(timeoutCtx)

	timeoutCancel()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}

func TestWALogrusAdapterWebSocketNodeLogging(t *testing.T) {
	var apiLogBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiLogBuf)

	waLog := newWALogger(c.apiLogger, "whatsmeow")
	recvLog := waLog.Sub("Recv")
	qrLog := waLog.Sub("QRChannel")

	// Default error level drops debug WebSocket node logs.
	recvLog.Debugf("<iq id='1' type='result'/>")

	if apiLogBuf.Len() != 0 {
		t.Fatalf("expected no debug output at error level, got %q", apiLogBuf.String())
	}

	// Debug API level logs WebSocket nodes while redacting QR payloads.
	c.SetLogAPICalls("debug")
	recvLog.Debugf("<iq id='2' type='result'/>")
	qrLog.Debugf("Emitting QR code secret-pairing-code")

	logs := apiLogBuf.String()
	if !strings.Contains(logs, "[whatsmeow/Recv] <iq id='2' type='result'/>") {
		t.Fatalf("expected whatsmeow Recv node debug log, got %q", logs)
	}

	if strings.Contains(logs, "secret-pairing-code") || !strings.Contains(logs, "Emitting QR code [redacted]") {
		t.Fatalf("expected QR code to be redacted, got %q", logs)
	}
}
