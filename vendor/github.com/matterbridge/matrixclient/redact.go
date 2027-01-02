package matrixclient

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"maunium.net/go/mautrix/id"

	"github.com/sirupsen/logrus"
)

const (
	redactLevelOff     int32 = 0
	redactLevelContent int32 = 1
	redactLevelUsers   int32 = 2
	redactLevelAll     int32 = 3

	redactedMarker = "[redacted]"
)

type redactedBytesError int

func (e redactedBytesError) Error() string {
	return redactPayloadBytes(int(e))
}

type sanitizedError struct {
	err error
	msg string
}

func (e sanitizedError) Error() string { return e.msg }
func (e sanitizedError) Unwrap() error { return e.err }

func entryEnabled(entry *logrus.Entry, level logrus.Level) bool {
	return entry != nil && entry.Logger != nil && entry.Logger.IsLevelEnabled(level)
}

func parseRedactLogLevel(level string) (int32, bool) {
	norm := strings.ToLower(strings.TrimSpace(level))
	switch norm {
	case "", "off":
		return redactLevelOff, true
	case "content":
		return redactLevelContent, true
	case "users":
		return redactLevelUsers, true
	case "all":
		return redactLevelAll, true
	}

	if len(norm) >= 4 {
		b, err := strconv.ParseBool(norm)
		if err == nil {
			if b {
				return redactLevelContent, true
			}

			return redactLevelOff, true
		}
	}

	// Fail safe to strictest level so a typo never leaks more than intended.
	return redactLevelAll, false
}

func redactLevelFromAtomic(a *atomic.Int32) int32 {
	if a == nil {
		return redactLevelOff
	}

	return a.Load()
}

func redactPayloadBytes(n int) string {
	if n < 0 {
		n = 0
	}

	var buf [32]byte

	b := append(buf[:0], "[redacted, "...)
	b = strconv.AppendInt(b, int64(n), 10)
	b = append(b, "B]"...)

	return string(b)
}

// sanitizeURLString strips query strings, fragments, and authority userinfo
// without parsing the full URL (0 allocs when no userinfo is present).
func sanitizeURLString(raw string) string {
	if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
		raw = raw[:idx]
	}

	authStart := -1
	if schemeEnd := strings.Index(raw, "://"); schemeEnd >= 0 {
		authStart = schemeEnd + 3
	} else if strings.HasPrefix(raw, "//") {
		authStart = 2
	}

	if authStart < 0 {
		return raw
	}

	auth := raw[authStart:]
	if slash := strings.IndexByte(auth, '/'); slash >= 0 {
		auth = auth[:slash]
	}

	if at := strings.LastIndexByte(auth, '@'); at >= 0 {
		return raw[:authStart] + raw[authStart+at+1:]
	}

	return raw
}

// sanitizeRequestError strips query strings, fragments, and userinfo from any
// *url.Error in err while preserving outer error wrappers (e.g. mautrix.HTTPError)
// and errors.Join trees.
func sanitizeRequestError(err error) error {
	if err == nil {
		return nil
	}

	urlErr, ok := err.(*url.Error)
	if ok && urlErr != nil && !hasDirtyURLError(urlErr.Err) {
		cleanURL := sanitizeURLString(urlErr.URL)
		if cleanURL == urlErr.URL {
			return err
		}

		cp := *urlErr
		cp.URL = cleanURL

		return &cp
	}

	if !hasDirtyURLError(err) {
		return err
	}

	return sanitizedError{
		err: err,
		msg: replaceDirtyURLs(err, err.Error()),
	}
}

func hasDirtyURLError(err error) bool {
	if err == nil {
		return false
	}

	urlErr, ok := err.(*url.Error)
	if ok {
		if urlErr == nil {
			return false
		}

		if sanitizeURLString(urlErr.URL) != urlErr.URL {
			return true
		}

		return hasDirtyURLError(urlErr.Err)
	}

	multi, ok := err.(interface{ Unwrap() []error })
	if ok {
		return slices.ContainsFunc(multi.Unwrap(), hasDirtyURLError)
	}

	single, ok := err.(interface{ Unwrap() error })
	if ok {
		return hasDirtyURLError(single.Unwrap())
	}

	return false
}

func replaceDirtyURLs(err error, msg string) string {
	if err == nil {
		return msg
	}

	urlErr, ok := err.(*url.Error)
	if ok {
		if urlErr == nil {
			return msg
		}

		cleanURL := sanitizeURLString(urlErr.URL)
		if cleanURL != urlErr.URL {
			msg = replaceDirtyURL(msg, urlErr.URL, cleanURL)
		}

		return replaceDirtyURLs(urlErr.Err, msg)
	}

	multi, ok := err.(interface{ Unwrap() []error })
	if ok {
		for _, sub := range multi.Unwrap() {
			msg = replaceDirtyURLs(sub, msg)
		}

		return msg
	}

	single, ok := err.(interface{ Unwrap() error })
	if ok {
		return replaceDirtyURLs(single.Unwrap(), msg)
	}

	return msg
}

func replaceDirtyURL(msg, rawURL, cleanURL string) string {
	quotedRaw := strconv.Quote(rawURL)
	if strings.Contains(msg, quotedRaw) {
		msg = strings.ReplaceAll(msg, quotedRaw, strconv.Quote(cleanURL))
	}

	var b strings.Builder

	start := 0
	for {
		idx := strings.Index(msg[start:], rawURL)
		if idx < 0 {
			if b.Len() == 0 {
				return msg
			}

			b.WriteString(msg[start:])

			return b.String()
		}

		abs := start + idx
		end := abs + len(rawURL)

		if end < len(msg) && isURLContinuationByte(msg[end]) {
			if b.Len() > 0 {
				b.WriteString(msg[start:end])
			}

			start = end

			continue
		}

		if b.Len() == 0 {
			b.Grow(len(msg))
			b.WriteString(msg[:abs])
		} else {
			b.WriteString(msg[start:abs])
		}

		b.WriteString(cleanURL)

		start = end
	}
}

func isURLContinuationByte(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '"', '\'', ')', ']', '}', ',', ';', ':':
		return false
	default:
		return true
	}
}

func redactErrValue(level int32, err error) error {
	if err == nil {
		return nil
	}

	if level >= redactLevelContent {
		return redactedBytesError(len(err.Error()))
	}

	return sanitizeRequestError(err)
}

// redactMatrixAPIPath sanitizes sensitive Matrix REST path segments while
// preserving opaque room/event IDs and endpoint structure. Callers should pass
// req.URL.EscapedPath() so percent-encoded slashes (%2F) stay within a segment:
//   - >= content: /media/.../download/<hs>/<fileID>, /media/.../thumbnail/<hs>/<fileID>, /media/.../upload/<hs>/<fileID>
//   - >= users:   /profile/<mxid>/..., /presence/<mxid>/..., /user/<mxid>/..., /users/<mxid>/..., /typing/<mxid>, /state/m.room.member/<mxid>
//   - >= all:     /join/<roomIDOrAlias>, /knock/<roomIDOrAlias>, /directory/room/<alias>, /room_summary/<alias>
func redactMatrixAPIPath(level int32, path string) string {
	if level < redactLevelContent || path == "" || strings.HasSuffix(path, "/sync") {
		return path
	}

	if strings.Contains(path, "/media/") {
		for _, marker := range [...]string{"/download/", "/thumbnail/", "/upload/"} {
			if idx := strings.Index(path, marker); idx >= 0 && idx+len(marker) < len(path) {
				return path[:idx+len(marker)] + redactedMarker
			}
		}

		return path
	}

	if level >= redactLevelUsers {
		for _, marker := range [...]string{"/profile/", "/presence/", "/user/", "/users/", "/typing/", "/state/m.room.member/"} {
			if idx := strings.Index(path, marker); idx >= 0 {
				return redactPathSegmentAfter(path, idx+len(marker))
			}
		}
	}

	if level >= redactLevelAll {
		for _, marker := range [...]string{"/join/", "/knock/", "/directory/room/", "/room_summary/"} {
			if idx := strings.Index(path, marker); idx >= 0 {
				return redactPathSegmentAfter(path, idx+len(marker))
			}
		}
	}

	return path
}

func redactPathSegmentAfter(path string, start int) string {
	if start >= len(path) {
		return path
	}

	end := strings.IndexByte(path[start:], '/')
	if end < 0 {
		return path[:start] + redactedMarker
	}

	return path[:start] + redactedMarker + path[start+end:]
}

func (c *Client) redactLevel() int32 {
	if c == nil {
		return redactLevelOff
	}

	return c.redactLogs.Load()
}

func (c *Client) debugEnabled() bool {
	return c != nil && entryEnabled(c.logger, logrus.DebugLevel)
}

func (c *Client) warnEnabled() bool {
	return c != nil && entryEnabled(c.logger, logrus.WarnLevel)
}

func (c *Client) redactUser(s string) string {
	if c.redactLevel() < redactLevelUsers || s == "" {
		return s
	}

	return redactedMarker
}

func (c *Client) redactErr(err error) error {
	return redactErrValue(c.redactLevel(), err)
}

// redactRoomDisplayNameLocked returns a log-safe room label when both c's lock
// and ch's lock are at least read-locked by the caller.
func (c *Client) redactRoomDisplayNameLocked(roomID id.RoomID, ch *Channel) string {
	level := c.redactLevel()
	if level >= redactLevelAll {
		return redactedMarker
	}

	if ch == nil {
		if level >= redactLevelUsers {
			return redactedMarker
		}

		return string(roomID)
	}

	if level >= redactLevelUsers {
		isDM := ch.IsDirect || len(c.dmChannels[roomID]) > 0
		isUnnamed := ch.Name == "" && ch.Alias == ""

		if isDM || isUnnamed {
			return redactedMarker
		}
	}

	return c.displayNameLocked(roomID, ch)
}

// redactRoomLabel returns a log-safe room label for roomID in a single read-lock
// critical section without leaking DM/member display names at "users" or any
// room names/aliases at "all".
func (c *Client) redactRoomLabel(roomID id.RoomID) string {
	level := c.redactLevel()
	if level >= redactLevelAll {
		return redactedMarker
	}

	c.RLock()
	defer c.RUnlock()

	ch, ok := c.channels[roomID]
	if !ok || ch == nil {
		if level >= redactLevelUsers {
			return redactedMarker
		}

		return string(roomID)
	}

	ch.RLock()
	defer ch.RUnlock()

	return c.redactRoomDisplayNameLocked(roomID, ch)
}

// SetRedactMessageLogs configures sensitive log redaction ("off", "content",
// "users", "all"; boolean aliases "false"/"true" are also accepted). Invalid
// non-empty values log a warning and fail safe to "all".
func (c *Client) SetRedactMessageLogs(level string) {
	if c == nil {
		return
	}

	parsed, ok := parseRedactLogLevel(level)
	c.redactLogs.Store(parsed)

	if !ok && c.warnEnabled() {
		c.logger.Warnf("Failed to parse specified redact-message-logs level '%s': defaulting to 'all'", level)
	}
}
