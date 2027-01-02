package rocketchatclient

import "time"

const (
	defaultDialTimeout       = 10 * time.Second
	defaultSentLRUSize       = 512
	defaultMsgLRUSize        = 2048
	defaultReactionLRUSize   = 1024
	defaultHTTPClientTimeout = 30 * time.Second
)

// Option configures New.
type Option func(*options)

type options struct {
	skipTLSVerify             bool
	noTLS                     bool
	timeout                   time.Duration
	httpTimeout               time.Duration
	userAgent                 string
	logLevel                  string
	logAPICalls               string
	redactLogs                string
	sentLRUSize               int
	msgLRUSize                int
	reactionLRUSize           int
	reconnectMessageSyncLimit time.Duration
	onDisconnect              func(err error)
}

func defaultOptions() options {
	return options{
		timeout:         defaultDialTimeout,
		sentLRUSize:     defaultSentLRUSize,
		msgLRUSize:      defaultMsgLRUSize,
		reactionLRUSize: defaultReactionLRUSize,
	}
}

// WithSkipTLSVerify disables TLS certificate verification for REST and WebSocket connections.
func WithSkipTLSVerify(skip bool) Option {
	return func(o *options) { o.skipTLSVerify = skip }
}

// WithNoTLS forces plain HTTP and WS instead of HTTPS and WSS when no scheme is specified.
func WithNoTLS(noTLS bool) Option {
	return func(o *options) { o.noTLS = noTLS }
}

// WithTimeout sets the dial, TLS handshake, and HTTP request timeout.
func WithTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.timeout = d
			o.httpTimeout = d
		}
	}
}

// WithLogLevel sets the initial log level for rocketchatclient before authentication.
func WithLogLevel(level string) Option {
	return func(o *options) { o.logLevel = level }
}

// WithLogAPICalls sets the initial log level for REST API call logging before authentication.
func WithLogAPICalls(level string) Option {
	return func(o *options) { o.logAPICalls = level }
}

// WithRedactMessageLogs sets the initial sensitive log redaction level before authentication.
func WithRedactMessageLogs(level string) Option {
	return func(o *options) { o.redactLogs = level }
}

// WithUserAgent sets the User-Agent header for REST and WebSocket requests.
func WithUserAgent(ua string) Option {
	return func(o *options) { o.userAgent = ua }
}

// WithLRUSizes overrides the bounded capacities for sent ID, message body, and reaction snapshot caches.
func WithLRUSizes(sentIDs, messages, reactions int) Option {
	return func(o *options) {
		if sentIDs > 0 {
			o.sentLRUSize = sentIDs
		}

		if messages > 0 {
			o.msgLRUSize = messages
		}

		if reactions > 0 {
			o.reactionLRUSize = reactions
		}
	}
}

// WithOnDisconnect sets the callback invoked when the client disconnects due
// to a terminal authentication error (ErrAuthExpired) or a transient DDP drop.
func WithOnDisconnect(f func(err error)) Option {
	return func(o *options) { o.onDisconnect = f }
}

// WithReconnectMessageSyncLimit controls when reconnect recovery fetches missed
// messages via GET /api/v1/chat.syncMessages.
//   - d == 0 (default): always sync missed messages on reconnect.
//   - d > 0: sync missed messages only when downtime is shorter than d; longer
//     outages leave history replay to the Handler's ReconnectHandler.
//   - d < 0: never call chat.syncMessages on reconnect.
func WithReconnectMessageSyncLimit(d time.Duration) Option {
	return func(o *options) { o.reconnectMessageSyncLimit = d }
}
