package matrixclient

import (
	"context"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Crypto adds end-to-end encryption support to a client. The e2ee subpackage
// provides an implementation, it is kept separate as it needs cgo (sqlite)
// and the goolm build tag (or libolm) which not every user wants.
type Crypto interface {
	mautrix.CryptoHelper

	Close() error
}

// DecryptFailureNotifier is optionally implemented by a Crypto that reports
// the messages it gave up decrypting, which are then never delivered. Without
// it the client expires the ordering data of undelivered encrypted messages by age.
type DecryptFailureNotifier interface {
	OnDecryptFailure(f func(ev *event.Event, err error))
}

// FingerprintProvider is optionally implemented by a Crypto that can report the
// fingerprint of the device's Ed25519 signing key, see Client.Fingerprint.
type FingerprintProvider interface {
	Fingerprint() string
}

// DeviceVerifier is optionally implemented by a Crypto that can report whether
// our device is verified and trusted, see Client.DeviceVerified.
type DeviceVerifier interface {
	DeviceVerified(ctx context.Context) (bool, error)
}

// ConfirmingDeviceVerifier is optionally implemented by a Crypto that accepts a
// caller-supplied server confirmation function so Client can reuse a recent
// server-side GetDeviceInfo check (such as applyDeviceName during login)
// without repeating GET /_matrix/client/v3/devices/<id>.
type ConfirmingDeviceVerifier interface {
	DeviceVerifiedWithConfirm(ctx context.Context, confirm func(context.Context) error) (bool, error)
}

// UserVerifier is optionally implemented by a Crypto that can report whether
// another user is cross-signing verified by us, see Client.UserVerified.
type UserVerifier interface {
	UserVerified(ctx context.Context, userID id.UserID) (bool, error)
}

// CryptoFactory creates a Crypto for mc. The returned Crypto is responsible for
// logging in with login, so that the device that owns the stored keys is reused.
type CryptoFactory func(mc *mautrix.Client, login *mautrix.ReqLogin) (Crypto, error)

// Option configures New.
type Option func(*options)

type options struct {
	crypto          CryptoFactory
	defaultProvider string
	nameResolved    func(roomID id.RoomID, name string)
	onDisconnect    func(err error)
	logLevel        string
	apiLogLevel     string
	redactLogs      string
	skipTLSVerify   bool
	timeout         time.Duration
	userAgent       string
}

// WithCrypto enables end-to-end encryption, see the e2ee subpackage.
func WithCrypto(f CryptoFactory) Option {
	return func(o *options) { o.crypto = f }
}

// WithDefaultProvider sets the homeserver that is left out of room names: aliases on
// it are reported without the "/provider" suffix by Rooms, and Join appends it to
// aliases that have none.
func WithDefaultProvider(provider string) Option {
	return func(o *options) { o.defaultProvider = provider }
}

// WithRoomNameResolved sets the callback for room names healed in the background,
// the counterpart of matterclient's OnChannelNameResolved. A room that was listed
// without a name or alias is reported once it has one, unless a RoomNameHandler
// rename already reported it. It is installed before syncing starts, and is
// called one at a time and must not block.
func WithRoomNameResolved(f func(roomID id.RoomID, name string)) Option {
	return func(o *options) { o.nameResolved = f }
}

// WithOnDisconnect sets the callback invoked when the client disconnects due
// to a terminal authentication error (ErrAuthExpired) or sync disconnect.
func WithOnDisconnect(f func(err error)) Option {
	return func(o *options) { o.onDisconnect = f }
}

// WithSkipTLSVerify disables verification of the homeserver certificate.
func WithSkipTLSVerify(skip bool) Option {
	return func(o *options) { o.skipTLSVerify = skip }
}

// WithTimeout sets the dial and TLS handshake timeout (5 seconds by default),
// and raises the API response header timeout when larger than its 30 second default.
func WithTimeout(d time.Duration) Option {
	return func(o *options) { o.timeout = d }
}

// WithUserAgent sets the User-Agent header of the API requests.
func WithUserAgent(ua string) Option {
	return func(o *options) { o.userAgent = ua }
}

// WithLogLevel sets the initial log level of matrixclient before login and
// initial sync begin, matching SetLogLevel.
func WithLogLevel(level string) Option {
	return func(o *options) { o.logLevel = level }
}

// WithLogAPICalls sets the initial log level of Matrix API call logging before
// login and initial sync begin, matching SetLogAPICalls.
func WithLogAPICalls(level string) Option {
	return func(o *options) { o.apiLogLevel = level }
}

// WithRedactMessageLogs sets the initial sensitive log redaction level before
// login and initial sync begin, matching SetRedactMessageLogs.
func WithRedactMessageLogs(level string) Option {
	return func(o *options) { o.redactLogs = level }
}
