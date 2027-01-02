package matterclient

import (
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/mattermost/mattermost/server/public/model"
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
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "off", "false":
		return redactLevelOff, true
	case "content", "true":
		return redactLevelContent, true
	case "users":
		return redactLevelUsers, true
	case "all":
		return redactLevelAll, true
	default:
		// Fail safe to strictest level so a typo never leaks more than intended.
		return redactLevelAll, false
	}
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

func redactContentValue(level int32, s string) string {
	if level < redactLevelContent || s == "" {
		return s
	}

	return redactPayloadBytes(len(s))
}

func redactUserValue(level int32, s string) string {
	if level < redactLevelUsers || s == "" {
		return s
	}

	return redactedMarker
}

func redactChannelValue(level int32, s string) string {
	if level < redactLevelAll || s == "" {
		return s
	}

	return redactedMarker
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

// redactAPIPath sanitizes sensitive Mattermost REST path segments according to
// level while preserving opaque IDs and endpoint templates. Callers should pass
// req.URL.EscapedPath() so percent-encoded slashes (%2F) do not split segments:
//   - >= content: /reactions/<emoji_name>, /emoji/name/<emoji_name>
//   - >= users:   /users/username/<username>, /users/email/<email>
//   - >= all:     /channels/name/<name>, /teams/name/<name>
func redactAPIPath(level int32, path string) string {
	if level < redactLevelContent || path == "" {
		return path
	}

	path = redactAllPathSegmentsAfter(path, "/reactions/")
	path = redactAllPathSegmentsAfter(path, "/emoji/name/")

	if level >= redactLevelUsers {
		path = redactAllPathSegmentsAfter(path, "/users/username/")
		path = redactAllPathSegmentsAfter(path, "/users/email/")
	}

	if level >= redactLevelAll {
		path = redactAllPathSegmentsAfter(path, "/channels/name/")
		path = redactAllPathSegmentsAfter(path, "/teams/name/")
	}

	return path
}

func redactAllPathSegmentsAfter(path, marker string) string {
	searchFrom := 0
	for searchFrom < len(path) {
		rel := strings.Index(path[searchFrom:], marker)
		if rel < 0 {
			return path
		}

		start := searchFrom + rel + len(marker)
		if start >= len(path) {
			return path
		}

		end := strings.IndexByte(path[start:], '/')
		if end < 0 {
			return path[:start] + redactedMarker
		}

		path = path[:start] + redactedMarker + path[start+end:]
		searchFrom = start + len(redactedMarker)
	}

	return path
}

func (m *Client) redactLevel() int32 {
	if m == nil {
		return redactLevelOff
	}

	return m.redactLogs.Load()
}

func (m *Client) debugEnabled() bool {
	return m != nil && entryEnabled(m.logger, logrus.DebugLevel)
}

func (m *Client) apiDebugEnabled() bool {
	return m != nil && entryEnabled(m.apiLogger, logrus.DebugLevel)
}

func (m *Client) logAPIDebugChannelQuery(op, channelID, channelName, query string, retryCount int) {
	if m.apiDebugEnabled() {
		m.apiLogger.Debugf("%s: DoAPIGet: %s: query %s #%d", op, m.redactChannelName(channelID, channelName), query, retryCount)
	}
}

func (m *Client) logAPIDebugChannelUser(op, channelID, channelName, userID, userName string, retryCount int) {
	if m.apiDebugEnabled() {
		m.apiLogger.Debugf("%s: Channel %s (%s), User: %s (%s) #%d", op, m.redactChannelName(channelID, channelName), channelID, m.redactUser(userName), userID, retryCount)
	}
}

func (m *Client) logAPIDebugUsername(op, username string, retryCount int) {
	if m.apiDebugEnabled() {
		m.apiLogger.Debugf("%s: User: %s #%d", op, m.redactUser(username), retryCount)
	}
}

func (m *Client) logDebugUserNotFound(username string) {
	if m.debugEnabled() {
		m.logger.Debugf("GetUserByUsername: %s not found as username, attempting lookup by User ID", m.redactUser(username))
	}
}

func (m *Client) logDebugUserLookupFailed(username string, err error) {
	if m.debugEnabled() {
		m.logger.Debugf("GetUserByUsername failed to fetch missing user %s: %v", m.redactUser(username), m.redactErr(err))
	}
}

func (m *Client) redactContent(s string) string {
	return redactContentValue(m.redactLevel(), s)
}

func (m *Client) redactLogin(s string) string {
	if m.redactLevel() < redactLevelContent || s == "" {
		return s
	}

	return redactedMarker
}

func (m *Client) redactUser(s string) string {
	return redactUserValue(m.redactLevel(), s)
}

func (m *Client) redactTeam(s string) string {
	return redactChannelValue(m.redactLevel(), s)
}

func (m *Client) redactChannelName(channelID, name string) string {
	level := m.redactLevel()
	if level < redactLevelUsers || name == "" {
		return name
	}

	if level >= redactLevelAll {
		return redactedMarker
	}

	// At "users" level, DM/GM channel names contain member usernames.
	if m != nil && m.Users != nil {
		if ch := m.GetCachedChannel(channelID); ch != nil &&
			(ch.Type == model.ChannelTypeDirect || ch.Type == model.ChannelTypeGroup) {
			return redactedMarker
		}
	}

	return name
}

func (m *Client) redactErr(err error) error {
	return redactErrValue(m.redactLevel(), err)
}

// SetRedactMessageLogs configures sensitive log redaction ("off", "content",
// "users", "all"; boolean aliases "false"/"true" are also accepted). Invalid
// non-empty values log a warning and fail safe to "all".
func (m *Client) SetRedactMessageLogs(level string) {
	if m == nil {
		return
	}

	parsed, ok := parseRedactLogLevel(level)
	m.redactLogs.Store(parsed)

	if !ok && entryEnabled(m.logger, logrus.WarnLevel) {
		m.logger.Warnf("Failed to parse specified redact-message-logs level '%s': defaulting to 'all'", level)
	}
}

func (m *Client) logWsEvent(event *model.WebSocketEvent, logLevel logrus.Level) {
	if !entryEnabled(m.logger, logLevel) {
		return
	}

	level := m.redactLevel()
	userInfo := formatWsEventUserInfo(level, event.GetData())

	if level >= redactLevelContent {
		broadcast := event.GetBroadcast()

		var channelID, userID, teamID string
		if broadcast != nil {
			channelID = broadcast.ChannelId
			userID = broadcast.UserId
			teamID = broadcast.TeamId
		}

		if logLevel == logrus.TraceLevel {
			m.logger.Tracef("WsReceiver event%s: event=%s channel=%s user=%s team=%s seq=%d %s",
				userInfo, event.EventType(), channelID, userID, teamID, event.GetSequence(), redactedMarker)
		} else {
			m.logger.Debugf("WsReceiver event%s: event=%s channel=%s user=%s team=%s seq=%d %s",
				userInfo, event.EventType(), channelID, userID, teamID, event.GetSequence(), redactedMarker)
		}

		return
	}

	if logLevel == logrus.TraceLevel {
		m.logger.Tracef("WsReceiver event%s: %#v", userInfo, event)
	} else {
		m.logger.Debugf("WsReceiver event%s: %#v", userInfo, event)
	}
}

func formatWsEventUserInfo(level int32, data map[string]any) string {
	if userPtr, ok := data["user"].(*model.User); ok && userPtr != nil {
		if userPtr.Username != "" {
			if level >= redactLevelUsers {
				return " [UserID: " + userPtr.Id + "]"
			}

			return " [User: " + userPtr.Username + " (ID: " + userPtr.Id + ")]"
		}

		return ""
	}

	if userStr, ok := data["user"].(string); ok && userStr != "" {
		var summary struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		}

		_ = json.Unmarshal([]byte(userStr), &summary)
		if summary.Username != "" {
			if level >= redactLevelUsers {
				return " [UserID: " + summary.ID + "]"
			}

			return " [User: " + summary.Username + " (ID: " + summary.ID + ")]"
		}

		return ""
	}

	if userID, ok := data["user_id"].(string); ok && userID != "" {
		return " [UserID: " + userID + "]"
	}

	return ""
}

func (m *Client) logWsResponse(response *model.WebSocketResponse, isPong bool) {
	logLevel := logrus.DebugLevel
	if isPong {
		logLevel = logrus.TraceLevel
	}

	if !entryEnabled(m.logger, logLevel) {
		return
	}

	level := m.redactLevel()
	if level >= redactLevelContent {
		var errVal any
		if response.Error != nil {
			errVal = redactErrValue(level, response.Error)
		}

		if isPong {
			m.logger.Tracef("WsReceiver response: status=%s seq_reply=%d data_keys=%d err=%v %s",
				response.Status, response.SeqReply, len(response.Data), errVal, redactedMarker)
		} else {
			m.logger.Debugf("WsReceiver response: status=%s seq_reply=%d data_keys=%d err=%v %s",
				response.Status, response.SeqReply, len(response.Data), errVal, redactedMarker)
		}

		return
	}

	if isPong {
		m.logger.Tracef("WsReceiver response: %#v", response)
	} else {
		m.logger.Debugf("WsReceiver response: %#v", response)
	}
}
