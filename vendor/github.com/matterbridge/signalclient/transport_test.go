//go:build signal

package signalclient

import (
	"net/http"
	"testing"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"
)

func TestNewSignalTransport(t *testing.T) {
	tr := newSignalTransport()

	if tr.TLSClientConfig != web.SignalTLSConfig {
		t.Fatal("expected SignalTLSConfig root pinning to be preserved")
	}

	if !tr.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 to be enabled")
	}

	if tr.Proxy == nil {
		t.Fatal("expected ProxyFromEnvironment to be configured")
	}

	if tr.DialContext == nil {
		t.Fatal("expected custom DialContext with timeout and TCP keepalive")
	}

	if tr.TLSHandshakeTimeout != signalDialTimeout ||
		tr.ResponseHeaderTimeout != signalResponseHeaderTimeout ||
		tr.IdleConnTimeout != signalIdleConnTimeout {
		t.Fatalf("unexpected timeouts: tls=%s hdr=%s idle=%s",
			tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout, tr.IdleConnTimeout)
	}

	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != signalH2SendPing || tr.HTTP2.PingTimeout != signalH2PingTimeout {
		t.Fatalf("unexpected HTTP2 config: %#v", tr.HTTP2)
	}

	if signalDialTimeout != 15*time.Second ||
		signalResponseHeaderTimeout != 30*time.Second ||
		signalKeepAlive != 30*time.Second {
		t.Fatal("unexpected dial/header/keepalive timeout defaults")
	}
}

func TestConfigureSignalNetwork(t *testing.T) {
	configureSignalNetwork()

	if web.WebsocketPingTimeoutLimit != signalPingTimeoutLimit {
		t.Fatalf("expected WebsocketPingTimeoutLimit=%d, got %d", signalPingTimeoutLimit, web.WebsocketPingTimeoutLimit)
	}

	gotMain, ok := web.SignalHTTPClient.Transport.(*signalAttachmentLimitTransport)
	if !ok {
		t.Fatalf("expected *signalAttachmentLimitTransport on SignalHTTPClient, got %#v", web.SignalHTTPClient.Transport)
	}

	baseMain, ok := gotMain.base.(*http.Transport)
	if !ok || baseMain.DialContext == nil || baseMain.HTTP2 == nil {
		t.Fatalf("expected tuned *http.Transport behind SignalHTTPClient, got %#v", gotMain.base)
	}

	if web.SignalUploadHTTPClient.Transport != baseMain {
		t.Fatal("expected SignalUploadHTTPClient to share tuned base transport")
	}

	// Subsequent calls must be idempotent and not overwrite custom transports.
	custom := &http.Transport{}
	prevMain := web.SignalHTTPClient.Transport
	web.SignalHTTPClient.Transport = custom

	t.Cleanup(func() {
		web.SignalHTTPClient.Transport = prevMain
	})

	configureSignalNetwork()

	if web.SignalHTTPClient.Transport != custom {
		t.Fatal("configureSignalNetwork must be idempotent once initialized")
	}
}
