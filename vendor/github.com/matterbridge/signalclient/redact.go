//go:build signal

package signalclient

import (
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/sirupsen/logrus"
)

const (
	redactLevelOff     int32 = 0
	redactLevelContent int32 = 1
	redactLevelUsers   int32 = 2
	redactLevelAll     int32 = 3
)

type redactedBytesError int

func (e redactedBytesError) Error() string {
	return redactPayloadBytes(int(e))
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

func redactErrValue(level int32, err error) error {
	if level < redactLevelContent || err == nil {
		return err
	}

	return redactedBytesError(len(err.Error()))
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
