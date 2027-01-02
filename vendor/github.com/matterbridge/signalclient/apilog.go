//go:build signal

package signalclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"

	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/rs/zerolog"
	"github.com/sirupsen/logrus"
)

const (
	logPrefix    = "signalclient"
	apiLogPrefix = "signalclient: API"

	signalmeowPrefix       = "signalmeow"
	startReceiveLoopsScope = "start receive loops"
	authedWSDisconnected   = "Authed websocket disconnected"
	unauthedWSDisconnected = "Unauthed websocket disconnected"
	wsPingFailedMsg        = "Failed to send ping"

	jsonFieldAction  = "action"
	jsonFieldLoop    = "loop"
	jsonFieldHandler = "handler"
)

type wsLifecycleKind uint8

const (
	wsLifecycleNone wsLifecycleKind = iota
	wsLifecycleOther
	wsLifecycleDisconnect
	wsLifecyclePingFailed
)

var (
	zerologMessageKeyPrefix = []byte(`"message":"`)

	// wsLifecycleMessages enumerates signalmeow WebSocket lifecycle messages
	// routed to signalclient's base logger instead of the API logger.
	wsLifecycleMessages = map[string]wsLifecycleKind{
		authedWSDisconnected:   wsLifecycleDisconnect,
		unauthedWSDisconnected: wsLifecycleDisconnect,
		wsPingFailedMsg:        wsLifecyclePingFailed,

		"Unauthed websocket connecting":                                     wsLifecycleOther,
		"Authed websocket connecting":                                       wsLifecycleOther,
		"Authed websocket connected":                                        wsLifecycleOther,
		"Unauthed websocket connected":                                      wsLifecycleOther,
		"Both websockets connected":                                         wsLifecycleOther,
		"Authed websocket logged out":                                       wsLifecycleOther,
		"Unauthed websocket logged out ** THIS SHOULD BE IMPOSSIBLE **":     wsLifecycleOther,
		"Authed websocket error":                                            wsLifecycleOther,
		"Unauthed websocket error":                                          wsLifecycleOther,
		"Authed websocket fatal error":                                      wsLifecycleOther,
		"Unauthed websocket fatal error":                                    wsLifecycleOther,
		"Authed websocket clean shutdown":                                   wsLifecycleOther,
		"Unauthed websocket clean shutdown":                                 wsLifecycleOther,
		"Sending connection status":                                         wsLifecycleOther,
		"Context done, exiting websocket status loop":                       wsLifecycleOther,
		"Status channel didn't accept status":                               wsLifecycleOther,
		"ctx done, stopping request loop":                                   wsLifecycleOther,
		"incomingRequestChan closed, stopping request loop":                 wsLifecycleOther,
		"Failed to connect, waiting to retry...":                            wsLifecycleOther,
		"ctx done, stopping connection loop":                                wsLifecycleOther,
		"Signal server sent alerts when opening websocket":                  wsLifecycleOther,
		"readLoop exited":                                                   wsLifecycleOther,
		"writeLoop exited":                                                  wsLifecycleOther,
		"Ping timeout count exceeded, closing websocket":                    wsLifecycleOther,
		"Error closing websocket after ping timeout":                        wsLifecycleOther,
		"Recovered from ping error":                                         wsLifecycleOther,
		"Sent keepalive":                                                    wsLifecycleOther,
		"Finished preparing connection, waiting for loop context to finish": wsLifecycleOther,
		"Read or write loop exited":                                         wsLifecycleOther,
		"Finished websocket cleanup":                                        wsLifecycleOther,
		"Too many errors, stopping connection loop":                         wsLifecycleOther,
		"readLoop context canceled":                                         wsLifecycleOther,
		"readLoop received StatusNormalClosure":                             wsLifecycleOther,
	}
)

func newPrefixedLogger(prefix string) *logrus.Logger {
	l := logrus.New()
	l.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: len(prefix) + 1,
		DisableColors: false,
		FullTimestamp: true,
	})

	return l
}

func newLoggers() (*logrus.Logger, *logrus.Logger) {
	// Logger for signalclient internals.
	rootLogger := newPrefixedLogger(logPrefix)

	// Logger for signalmeow / Signal API calls (default ErrorLevel).
	rootAPILogger := newPrefixedLogger(apiLogPrefix)
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

// logrusWriter forwards zerolog output from signalmeow into signalclient's
// logrus loggers: WebSocket lifecycle events route to wsEntry (signalclient)
// while RPC/HTTP and protocol internals route to apiEntry (signalclient: API).
type logrusWriter struct {
	wsEntry    *logrus.Entry
	apiEntry   *logrus.Entry
	closing    *atomic.Bool
	redactLogs *atomic.Int32
}

func logrusToZerologLevel(l logrus.Level) zerolog.Level {
	switch l {
	case logrus.TraceLevel:
		return zerolog.TraceLevel
	case logrus.DebugLevel:
		return zerolog.DebugLevel
	case logrus.InfoLevel:
		return zerolog.InfoLevel
	case logrus.WarnLevel:
		return zerolog.WarnLevel
	case logrus.ErrorLevel:
		return zerolog.ErrorLevel
	case logrus.FatalLevel:
		return zerolog.FatalLevel
	case logrus.PanicLevel:
		return zerolog.PanicLevel
	default:
		return zerolog.ErrorLevel
	}
}

func zerologToLogrusLevel(level zerolog.Level) logrus.Level {
	switch level {
	case zerolog.TraceLevel:
		return logrus.TraceLevel
	case zerolog.DebugLevel:
		return logrus.DebugLevel
	case zerolog.InfoLevel:
		return logrus.InfoLevel
	case zerolog.WarnLevel:
		return logrus.WarnLevel
	case zerolog.ErrorLevel, zerolog.FatalLevel, zerolog.PanicLevel:
		return logrus.ErrorLevel
	default:
		return logrus.DebugLevel
	}
}

func entryEnabled(entry *logrus.Entry, level logrus.Level) bool {
	return entry != nil && entry.Logger != nil && entry.Logger.IsLevelEnabled(level)
}

func (w logrusWriter) Write(p []byte) (int, error) {
	return w.WriteLevel(zerolog.DebugLevel, p)
}

func (w logrusWriter) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	origLen := len(p)

	trimmed := bytes.TrimSpace(p)
	if len(trimmed) == 0 {
		return origLen, nil
	}

	target := zerologToLogrusLevel(level)

	// Fast exit when no destination logger can emit at target (events are only
	// ever kept at target or downgraded to DebugLevel, never upgraded).
	if !entryEnabled(w.wsEntry, target) && !entryEnabled(w.apiEntry, target) {
		return origLen, nil
	}

	// Fast zero-allocation path when neither WS routing nor benign-disconnect
	// downgrading can apply (entryEnabled(w.apiEntry, target) is already true).
	if w.wsEntry == nil && level != zerolog.ErrorLevel {
		if formatted := w.formatLine(trimmed); formatted != "" {
			w.apiEntry.Log(target, formatted)
		}

		return origLen, nil
	}

	dest := w.apiEntry
	if dest == nil {
		dest = w.wsEntry
	}

	if kind := classifyWSMessage(trimmed); kind != wsLifecycleNone {
		if w.wsEntry != nil {
			dest = w.wsEntry
		}

		target = w.adjustWSLevel(level, target, kind, trimmed)
	}

	if !entryEnabled(dest, target) {
		return origLen, nil
	}

	if formatted := w.formatLine(trimmed); formatted != "" {
		dest.Log(target, formatted)
	}

	return origLen, nil
}

func (w logrusWriter) formatLine(trimmed []byte) string {
	if redactLevelFromAtomic(w.redactLogs) >= redactLevelAll {
		var buf [48]byte

		b := append(buf[:0], "["+signalmeowPrefix+"] [redacted, "...)
		b = strconv.AppendInt(b, int64(len(trimmed)), 10)
		b = append(b, "B]"...)

		return string(b)
	}

	return formatSignalmeowLog(trimmed)
}

func (w logrusWriter) adjustWSLevel(level zerolog.Level, target logrus.Level, kind wsLifecycleKind, p []byte) logrus.Level {
	if level == zerolog.InfoLevel {
		// Demote routine signalmeow WebSocket Info lifecycle chatter to Debug
		// so default INFO logs stay quiet during login, reconnect, and logout.
		return logrus.DebugLevel
	}

	if level != zerolog.ErrorLevel || (kind != wsLifecycleDisconnect && kind != wsLifecyclePingFailed) {
		return target
	}

	var errField struct {
		Error string `json:"error"`
	}

	err := json.Unmarshal(p, &errField)
	if err != nil {
		return target
	}

	if kind == wsLifecycleDisconnect && w.isBenignWSDisconnectError(errField.Error) {
		return logrus.DebugLevel
	}

	if kind == wsLifecyclePingFailed && w.isBenignWSPingError(errField.Error) {
		return logrus.DebugLevel
	}

	return target
}

func (w logrusWriter) isBenignWSDisconnectError(errText string) bool {
	if errText == "" {
		return false
	}

	if errText == web.ErrForcedReconnect.Error() {
		return true
	}

	if strings.Contains(errText, "received close frame: status = StatusGoingAway and reason = ") ||
		strings.Contains(errText, "received close frame: status = StatusServiceRestart and reason = ") {
		return true
	}

	if strings.Contains(errText, "received close frame: status = StatusNormalClosure and reason = ") &&
		!strings.Contains(errText, `reason = "Ping timeout"`) {
		return true
	}

	if w.closing != nil && w.closing.Load() {
		if strings.Contains(errText, "sent close frame:") ||
			strings.Contains(errText, "use of closed network connection") ||
			strings.Contains(errText, context.Canceled.Error()) {
			return true
		}
	}

	return false
}

func (w logrusWriter) isBenignWSPingError(errText string) bool {
	if strings.Contains(errText, context.Canceled.Error()) {
		return true
	}

	if w.closing != nil && w.closing.Load() {
		return strings.Contains(errText, "sent close frame:") ||
			strings.Contains(errText, "use of closed network connection")
	}

	return false
}

func classifyWSMessage(p []byte) wsLifecycleKind {
	if len(p) < 2 || p[0] != '{' {
		return wsLifecycleNone
	}

	if msgBytes, ok := lastJSONStringField(p, zerologMessageKeyPrefix); ok {
		return wsLifecycleMessages[string(msgBytes)]
	}

	var meta struct {
		Message string `json:"message"`
	}

	err := json.Unmarshal(p, &meta)
	if err != nil {
		return wsLifecycleNone
	}

	return wsLifecycleMessages[meta.Message]
}

// lastJSONStringField extracts an unescaped trailing JSON string field
// (the standard position of zerolog's "message" key) without allocating.
func lastJSONStringField(p, keyPrefix []byte) ([]byte, bool) {
	if len(p) < len(keyPrefix)+3 || p[len(p)-1] != '}' || p[len(p)-2] != '"' {
		return nil, false
	}

	idx := bytes.LastIndex(p, keyPrefix)
	if idx < 1 || (p[idx-1] != ',' && p[idx-1] != '{') {
		return nil, false
	}

	val := p[idx+len(keyPrefix) : len(p)-2]
	if bytes.IndexByte(val, '"') >= 0 || bytes.IndexByte(val, '\\') >= 0 {
		return nil, false
	}

	return val, true
}

func formatSignalmeowLog(p []byte) string {
	if len(p) == 0 {
		return ""
	}

	if p[0] != '{' {
		return "[" + signalmeowPrefix + "] " + string(p)
	}

	var fields map[string]json.RawMessage

	err := json.Unmarshal(p, &fields)
	if err != nil {
		return "[" + signalmeowPrefix + "] " + string(p)
	}

	msg := unquoteJSONString(fields["message"])
	errText := jsonFieldText(fields["error"])
	scope, omitKeys := selectSignalmeowScope(fields)

	delete(fields, "level")
	delete(fields, "time")
	delete(fields, "message")
	delete(fields, "error")

	for _, k := range omitKeys {
		delete(fields, k)
	}

	keys := collectSortedFieldKeys(fields)
	if msg == "" && errText == "" && len(keys) == 0 {
		return ""
	}

	var b strings.Builder

	b.WriteByte('[')
	b.WriteString(signalmeowPrefix)

	if scope != "" {
		b.WriteByte('/')
		b.WriteString(scope)
	}

	b.WriteString("] ")

	switch {
	case msg != "" && errText != "":
		b.WriteString(msg)
		b.WriteString(": ")
		b.WriteString(errText)
	case msg != "":
		b.WriteString(msg)
	case errText != "":
		b.WriteString(errText)
	}

	appendSortedLogFields(&b, fields, keys, msg != "" || errText != "")

	return b.String()
}

func selectSignalmeowScope(fields map[string]json.RawMessage) (string, []string) {
	if comp := unquoteJSONString(fields["component"]); comp != "" {
		return comp, []string{"component"}
	}

	action := unquoteJSONString(fields[jsonFieldAction])
	if action != "" && action != startReceiveLoopsScope {
		return action, []string{jsonFieldAction}
	}

	if loop := unquoteJSONString(fields[jsonFieldLoop]); loop != "" {
		if action == startReceiveLoopsScope {
			return loop, []string{jsonFieldLoop, jsonFieldAction}
		}

		return loop, []string{jsonFieldLoop}
	}

	if handler := unquoteJSONString(fields[jsonFieldHandler]); handler != "" {
		if action == startReceiveLoopsScope {
			return handler, []string{jsonFieldHandler, jsonFieldAction}
		}

		return handler, []string{jsonFieldHandler}
	}

	if action != "" {
		return action, []string{jsonFieldAction}
	}

	return "", nil
}

func unquoteJSONString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return ""
	}

	var s string

	err := json.Unmarshal(trimmed, &s)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(s)
}

func jsonFieldText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}

	if trimmed[0] == '"' {
		return unquoteJSONString(trimmed)
	}

	return string(trimmed)
}

func collectSortedFieldKeys(fields map[string]json.RawMessage) []string {
	if len(fields) == 0 {
		return nil
	}

	keys := make([]string, 0, len(fields))
	for k, raw := range fields {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) {
			continue
		}

		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}

func appendSortedLogFields(b *strings.Builder, fields map[string]json.RawMessage, keys []string, hasBody bool) {
	if len(keys) == 0 {
		return
	}

	if hasBody {
		b.WriteString(" (")
	}

	for i, k := range keys {
		if i > 0 {
			b.WriteByte(' ')
		}

		b.WriteString(k)
		b.WriteByte('=')
		writeFormattedJSONValue(b, fields[k])
	}

	if hasBody {
		b.WriteByte(')')
	}
}

func writeFormattedJSONValue(b *strings.Builder, raw json.RawMessage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}

	if trimmed[0] == '"' {
		var s string

		err := json.Unmarshal(trimmed, &s)
		if err == nil {
			if needsFieldQuotes(s) {
				b.WriteString(strconv.Quote(s))
			} else {
				b.WriteString(s)
			}

			return
		}
	}

	b.Write(trimmed)
}

func needsFieldQuotes(s string) bool {
	if s == "" {
		return true
	}

	for i := range len(s) {
		c := s[i]
		if c <= ' ' || c == '"' || c == '=' || c == '(' || c == ')' || c == 0x7f {
			return true
		}
	}

	return false
}

func effectiveSessionZerologLevel(wsEntry, apiEntry *logrus.Entry) zerolog.Level {
	lvl := zerolog.ErrorLevel
	hasLevel := false

	if apiEntry != nil && apiEntry.Logger != nil {
		lvl = logrusToZerologLevel(apiEntry.Logger.GetLevel())
		hasLevel = true
	}

	if wsEntry != nil && wsEntry.Logger != nil {
		wsLvl := logrusToZerologLevel(wsEntry.Logger.GetLevel())
		if wsLvl == zerolog.InfoLevel {
			// Routine signalmeow WS Info chatter is demoted to Debug, so at
			// default InfoLevel wsEntry only emits Warn and above.
			wsLvl = zerolog.WarnLevel
		}

		if !hasLevel || wsLvl < lvl {
			lvl = wsLvl
		}
	}

	return lvl
}

func newZerologger(apiEntry *logrus.Entry, redactLogs ...*atomic.Int32) zerolog.Logger {
	var rl *atomic.Int32
	if len(redactLogs) > 0 {
		rl = redactLogs[0]
	}

	var w io.Writer = logrusWriter{apiEntry: apiEntry, redactLogs: rl}

	lvl := zerolog.ErrorLevel
	if apiEntry != nil && apiEntry.Logger != nil {
		lvl = logrusToZerologLevel(apiEntry.Logger.GetLevel())
	}

	return zerolog.New(w).Level(lvl)
}

func newSessionZerologger(wsEntry, apiEntry *logrus.Entry, closing *atomic.Bool, redactLogs ...*atomic.Int32) zerolog.Logger {
	var rl *atomic.Int32
	if len(redactLogs) > 0 {
		rl = redactLogs[0]
	}

	var w io.Writer = logrusWriter{
		wsEntry:    wsEntry,
		apiEntry:   apiEntry,
		closing:    closing,
		redactLogs: rl,
	}

	return zerolog.New(w).Level(effectiveSessionZerologLevel(wsEntry, apiEntry))
}

func (c *Client) withLogCtx(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}

	if c.apiLogger == nil {
		return ctx
	}

	return newZerologger(c.apiLogger, &c.redactLogs).WithContext(ctx)
}

const (
	maxAPIRetries  = 3
	baseAPIBackoff = time.Second
	maxRetryAfter  = 30 * time.Second
)

func (c *Client) logAPICall(op string, start time.Time, err error) {
	c.recordAPICall(time.Since(start), err)
	c.logAPICallOnly(op, 0, start, err)
}

func (c *Client) logAPICallOnly(op string, attempt int, start time.Time, err error) {
	if c.apiLogger == nil {
		return
	}

	if err != nil {
		if op == "RetrieveGroupByID" && strings.Contains(err.Error(), "status: 403") {
			if entryEnabled(c.apiLogger, logrus.DebugLevel) {
				c.apiLogger.Debugf("%s #%d forbidden (%s): %v", op, attempt, time.Since(start).Round(time.Millisecond), c.redactErr(err))
			}

			return
		}

		if entryEnabled(c.apiLogger, logrus.ErrorLevel) {
			c.apiLogger.Errorf("%s #%d failed (%s): %v", op, attempt, time.Since(start).Round(time.Millisecond), c.redactErr(err))
		}

		return
	}

	if entryEnabled(c.apiLogger, logrus.WarnLevel) {
		c.apiLogger.Warnf("%s #%d (%s)", op, attempt, time.Since(start).Round(time.Millisecond))
	}
}

// retryAPICall executes fn with bounded exponential backoff on Signal HTTP 429
// rate limits and transient 5xx responses, respecting context cancellation.
func (c *Client) retryAPICall(ctx context.Context, op string, fn func() error) error {
	start := time.Now()

	var (
		err     error
		attempt int
	)

	for attempt = range maxAPIRetries + 1 {
		attemptStart := time.Now()

		err = fn()
		c.recordAPICall(time.Since(attemptStart), err)

		if err == nil {
			c.logAPICallOnly(op, attempt, start, nil)

			return nil
		}

		if ctx.Err() != nil || attempt == maxAPIRetries {
			break
		}

		wait, retryable := retryBackoff(err, attempt)
		if !retryable {
			break
		}

		if entryEnabled(c.apiLogger, logrus.WarnLevel) {
			c.apiLogger.Warnf("%s #%d retryable error, retrying in %s: %v", op, attempt, wait.Round(time.Millisecond), c.redactErr(err))
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			c.logAPICallOnly(op, attempt, start, ctx.Err())

			return ctx.Err()
		case <-timer.C:
		}
	}

	c.logAPICallOnly(op, attempt, start, err)

	return err
}

func retryBackoff(err error, attempt int) (time.Duration, bool) {
	var cdErr signalmeow.ContactDiscoveryRateLimitError
	if errors.As(err, &cdErr) && cdErr.RetryAfter > 0 {
		return min(cdErr.RetryAfter, maxRetryAfter), true
	}

	if errors.Is(err, signalmeow.ErrRateLimited) || errors.Is(err, signalmeow.RateLimitError) {
		return min(baseAPIBackoff<<attempt, maxRetryAfter), true
	}

	msg := err.Error()
	if strings.Contains(msg, "status: 429") ||
		strings.Contains(msg, "status: 500") ||
		strings.Contains(msg, "status: 502") ||
		strings.Contains(msg, "status: 503") ||
		strings.Contains(msg, "status: 504") ||
		strings.Contains(msg, "sending: 500") ||
		strings.Contains(msg, "sending: 502") ||
		strings.Contains(msg, "sending: 503") ||
		strings.Contains(msg, "sending: 504") {
		return min(baseAPIBackoff<<attempt, maxRetryAfter), true
	}

	return 0, false
}
