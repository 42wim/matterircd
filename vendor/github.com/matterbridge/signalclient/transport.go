//go:build signal

package signalclient

import (
	"net"
	"net/http"
	"sync"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"
)

const (
	signalDialTimeout           = 15 * time.Second
	signalResponseHeaderTimeout = 30 * time.Second
	signalKeepAlive             = 30 * time.Second
	signalIdleConnTimeout       = 120 * time.Second
	signalH2SendPing            = 45 * time.Second
	signalH2PingTimeout         = 15 * time.Second
	signalPingTimeoutLimit      = 2
)

var configureSignalNetOnce sync.Once

func newSignalTransport() *http.Transport {
	return &http.Transport{
		TLSClientConfig: web.SignalTLSConfig,
		Proxy:           http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   signalDialTimeout,
			KeepAlive: signalKeepAlive,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       signalIdleConnTimeout,
		TLSHandshakeTimeout:   signalDialTimeout,
		ResponseHeaderTimeout: signalResponseHeaderTimeout,
		ExpectContinueTimeout: time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: signalH2SendPing,
			PingTimeout:     signalH2PingTimeout,
		},
	}
}

// configureSignalNetwork applies bounded dial/TLS timeouts, TCP/HTTP2 keepalives,
// and a tighter WebSocket ping failure threshold to signalmeow's package globals
// once before any Signal connections start.
func configureSignalNetwork() {
	configureSignalNetOnce.Do(func() {
		transport := newSignalTransport()
		web.SignalHTTPClient.Transport = &signalAttachmentLimitTransport{base: transport}
		web.SignalUploadHTTPClient.Transport = transport
		web.WebsocketPingTimeoutLimit = signalPingTimeoutLimit
	})
}
