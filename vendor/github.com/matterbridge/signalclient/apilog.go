//go:build signal

package signalclient

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"

	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/rs/zerolog"
	"github.com/sirupsen/logrus"
)

func newLoggers() (*logrus.Logger, *logrus.Logger) {
	// Logger for signalclient internals (matching matterclient's PrefixPadding: 13).
	rootLogger := logrus.New()
	rootLogger.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: 13,
		DisableColors: false,
		FullTimestamp: true,
	})

	// Logger for signalmeow / Signal API calls (matching matterclient's PrefixPadding: 18 and default ErrorLevel).
	rootAPILogger := logrus.New()
	rootAPILogger.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: 18,
		DisableColors: false,
		FullTimestamp: true,
	})
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

// logrusWriter forwards zerolog output from signalmeow into signalclient's API logrus logger.
type logrusWriter struct {
	entry *logrus.Entry
}

func (w logrusWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if msg != "" {
		w.entry.Debug(msg)
	}

	return len(p), nil
}

func (w logrusWriter) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if msg == "" {
		return len(p), nil
	}

	switch level {
	case zerolog.TraceLevel:
		w.entry.Trace(msg)
	case zerolog.DebugLevel:
		w.entry.Debug(msg)
	case zerolog.InfoLevel:
		w.entry.Info(msg)
	case zerolog.WarnLevel:
		w.entry.Warn(msg)
	case zerolog.ErrorLevel, zerolog.FatalLevel, zerolog.PanicLevel:
		w.entry.Error(msg)
	default:
		w.entry.Debug(msg)
	}

	return len(p), nil
}

func newZerologger(apiEntry *logrus.Entry) zerolog.Logger {
	var w io.Writer = logrusWriter{entry: apiEntry}

	return zerolog.New(w)
}

const (
	maxAPIRetries  = 3
	baseAPIBackoff = time.Second
	maxRetryAfter  = 30 * time.Second
)

func (c *Client) logAPICall(op string, attempt int, start time.Time, err error) {
	if c.apiLogger == nil {
		return
	}

	dur := time.Since(start).Round(time.Millisecond)

	if err != nil {
		if op == "RetrieveGroupByID" && strings.Contains(err.Error(), "status: 403") {
			c.apiLogger.Debugf("%s #%d forbidden (%s): %v", op, attempt, dur, err)

			return
		}

		c.apiLogger.Errorf("%s #%d failed (%s): %v", op, attempt, dur, err)

		return
	}

	c.apiLogger.Warnf("%s #%d (%s)", op, attempt, dur)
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
		err = fn()
		if err == nil {
			c.logAPICall(op, attempt, start, nil)

			return nil
		}

		if ctx.Err() != nil || attempt == maxAPIRetries {
			break
		}

		wait, retryable := retryBackoff(err, attempt)
		if !retryable {
			break
		}

		if c.apiLogger != nil {
			c.apiLogger.Warnf("%s #%d retryable error, retrying in %s: %v", op, attempt, wait.Round(time.Millisecond), err)
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			c.logAPICall(op, attempt, start, ctx.Err())

			return ctx.Err()
		case <-timer.C:
		}
	}

	c.logAPICall(op, attempt, start, err)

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
