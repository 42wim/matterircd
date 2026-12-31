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

func (w logrusWriter) Write(p []byte) (int, error) {
	if !w.entry.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return len(p), nil
	}

	msg := strings.TrimSpace(string(p))
	if msg != "" {
		w.entry.Debug(msg)
	}

	return len(p), nil
}

func (w logrusWriter) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	var target logrus.Level

	switch level {
	case zerolog.TraceLevel:
		target = logrus.TraceLevel
	case zerolog.DebugLevel:
		target = logrus.DebugLevel
	case zerolog.InfoLevel:
		target = logrus.InfoLevel
	case zerolog.WarnLevel:
		target = logrus.WarnLevel
	case zerolog.ErrorLevel, zerolog.FatalLevel, zerolog.PanicLevel:
		target = logrus.ErrorLevel
	default:
		target = logrus.DebugLevel
	}

	if !w.entry.Logger.IsLevelEnabled(target) {
		return len(p), nil
	}

	msg := strings.TrimSpace(string(p))
	if msg == "" {
		return len(p), nil
	}

	w.entry.Log(target, msg)

	return len(p), nil
}

func newZerologger(apiEntry *logrus.Entry) zerolog.Logger {
	var w io.Writer = logrusWriter{entry: apiEntry}

	lvl := zerolog.ErrorLevel
	if apiEntry != nil && apiEntry.Logger != nil {
		lvl = logrusToZerologLevel(apiEntry.Logger.GetLevel())
	}

	return zerolog.New(w).Level(lvl)
}

func (c *Client) withLogCtx(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}

	if c.apiLogger == nil {
		return ctx
	}

	return newZerologger(c.apiLogger).WithContext(ctx)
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

		if c.apiLogger != nil {
			c.apiLogger.Warnf("%s #%d retryable error, retrying in %s: %v", op, attempt, wait.Round(time.Millisecond), err)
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
