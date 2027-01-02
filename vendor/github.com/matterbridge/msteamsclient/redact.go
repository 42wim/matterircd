package msteamsclient

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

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
// *url.Error in err while preserving outer error wrappers and errors.Join trees.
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

func truncateString(raw string) string {
	const maxLen = 256

	s := strings.TrimSpace(raw)
	if len(s) <= maxLen {
		return s
	}

	cut := maxLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	var b strings.Builder
	b.Grow(cut + 3)
	b.WriteString(s[:cut])
	b.WriteString("...")

	return b.String()
}

func isDMConversationSegment(seg string) bool {
	return strings.HasPrefix(seg, "8:") ||
		strings.HasPrefix(seg, "8%3A") ||
		strings.HasPrefix(seg, "8%3a") ||
		strings.Contains(seg, "@unq.gbl.spaces") ||
		strings.Contains(seg, "%40unq.gbl.spaces") ||
		strings.HasPrefix(seg, "48:notes") ||
		strings.HasPrefix(seg, "48%3Anotes") ||
		strings.HasPrefix(seg, "48%3anotes")
}

// redactTeamsAPIPath sanitizes sensitive Teams REST path segments according to
// level while preserving endpoint structure:
//   - >= users: /members/<userMRI>, /users/<userMRI>/profilepicturev2, DM /conversations/<id>
//   - >= all:   all /conversations/<id> and /threads/<id> (except "ALL"), /<tenantID>/oauth2/v2.0
func redactTeamsAPIPath(level int32, path string) string {
	if level < redactLevelUsers || path == "" {
		return path
	}

	path = redactSegmentAfter(path, "/members/", nil)

	if idx := strings.Index(path, "/profilepicturev2"); idx > 0 {
		if usersIdx := strings.LastIndex(path[:idx], "/users/"); usersIdx >= 0 {
			start := usersIdx + len("/users/")
			if path[start:idx] != "ME" {
				path = path[:start] + redactedMarker + path[idx:]
			}
		}
	}

	if level >= redactLevelAll {
		path = redactSegmentAfter(path, "/conversations/", func(seg string) bool { return seg != "ALL" })
		path = redactSegmentAfter(path, "/threads/", func(seg string) bool { return seg != "ALL" })

		return redactTeamsOAuthTenant(path)
	}

	path = redactSegmentAfter(path, "/conversations/", isDMConversationSegment)

	return path
}

func redactTeamsOAuthTenant(path string) string {
	oauthIdx := strings.Index(path, "/oauth2/v2.0")
	if oauthIdx <= 1 {
		return path
	}

	slash := strings.LastIndexByte(path[:oauthIdx], '/')
	if slash < 0 {
		return path
	}

	tenant := path[slash+1 : oauthIdx]
	if tenant == "" || tenant == "common" || tenant == "consumers" || tenant == "organizations" {
		return path
	}

	return path[:slash+1] + redactedMarker + path[oauthIdx:]
}

func redactSegmentAfter(path, marker string, match func(seg string) bool) string {
	idx := strings.Index(path, marker)
	if idx < 0 {
		return path
	}

	start := idx + len(marker)
	if start >= len(path) {
		return path
	}

	end := strings.IndexByte(path[start:], '/')

	var seg string
	if end < 0 {
		seg = path[start:]
	} else {
		seg = path[start : start+end]
	}

	if seg == "" || (match != nil && !match(seg)) {
		return path
	}

	if end < 0 {
		return path[:start] + redactedMarker
	}

	return path[:start] + redactedMarker + path[start+end:]
}

func redactTeamsURL(level int32, rawURL string) string {
	clean := sanitizeURLString(rawURL)
	if level < redactLevelUsers || clean == "" {
		return clean
	}

	if schemeEnd := strings.Index(clean, "://"); schemeEnd >= 0 {
		rest := clean[schemeEnd+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			prefixEnd := schemeEnd + 3 + slash

			redactedPath := redactTeamsAPIPath(level, clean[prefixEnd:])
			if redactedPath == clean[prefixEnd:] {
				return clean
			}

			return clean[:prefixEnd] + redactedPath
		}

		return clean
	}

	return redactTeamsAPIPath(level, clean)
}

func redactContentValue(level int32, s string) string {
	if level < redactLevelContent || s == "" {
		return s
	}

	return redactPayloadBytes(len(s))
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

func (c *Client) redactLevel() int32 {
	if c == nil {
		return redactLevelOff
	}

	return c.redactLogs.Load()
}

func (c *Client) debugEnabled() bool {
	return c != nil && entryEnabled(c.logger, logrus.DebugLevel)
}

func (c *Client) traceEnabled() bool {
	return c != nil && entryEnabled(c.logger, logrus.TraceLevel)
}

func (c *Client) warnEnabled() bool {
	return c != nil && entryEnabled(c.logger, logrus.WarnLevel)
}

func (c *Client) redactContent(s string) string {
	return redactContentValue(c.redactLevel(), s)
}

func (c *Client) redactUser(s string) string {
	if c.redactLevel() < redactLevelUsers || s == "" {
		return s
	}

	return redactedMarker
}

func (c *Client) redactChannel(s string) string {
	if c.redactLevel() < redactLevelAll || s == "" {
		return s
	}

	return redactedMarker
}

func (c *Client) redactChannelID(convID string) string {
	level := c.redactLevel()
	if level < redactLevelUsers || convID == "" {
		return convID
	}

	if level >= redactLevelAll || isDMConversationSegment(convID) {
		return redactedMarker
	}

	return convID
}

func (c *Client) redactURLForLog(rawURL string) string {
	return redactTeamsURL(c.redactLevel(), rawURL)
}

func (c *Client) redactFrame(raw string) string {
	if c.redactLevel() >= redactLevelContent {
		return redactPayloadBytes(len(raw))
	}

	return truncateString(raw)
}

func (c *Client) redactTrouterURL(raw string) string {
	clean := sanitizeURLString(raw)
	level := c.redactLevel()

	if level >= redactLevelAll && clean != "" {
		return redactPayloadBytes(len(clean))
	}

	return redactTeamsURL(level, clean)
}

func (c *Client) redactErr(err error) error {
	return redactErrValue(c.redactLevel(), err)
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
