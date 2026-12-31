package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waLog "go.mau.fi/whatsmeow/util/log"

	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
)

func newLoggers() (*logrus.Logger, *logrus.Logger) {
	// Logger for whatsappclient internals (matching matterclient's PrefixPadding: 13).
	rootLogger := logrus.New()
	rootLogger.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: 13,
		DisableColors: false,
		FullTimestamp: true,
	})

	// Logger for whatsmeow / WhatsApp API calls (matching matterclient's PrefixPadding: 18 and default ErrorLevel).
	rootAPILogger := logrus.New()
	rootAPILogger.SetFormatter(&prefixed.TextFormatter{
		PrefixPadding: 18,
		DisableColors: false,
		FullTimestamp: true,
	})
	rootAPILogger.SetLevel(logrus.ErrorLevel)

	return rootLogger, rootAPILogger
}

// waLogrusAdapter forwards whatsmeow waLog output into whatsappclient's API logrus logger.
type waLogrusAdapter struct {
	entry  *logrus.Entry
	module string
}

func newWALogger(entry *logrus.Entry, module string) waLog.Logger {
	return &waLogrusAdapter{
		entry:  entry,
		module: module,
	}
}

func (w *waLogrusAdapter) format(msg string, args ...any) string {
	text := fmt.Sprintf(msg, args...)
	if w.module != "" {
		return "[" + w.module + "] " + text
	}

	return text
}

func (w *waLogrusAdapter) Errorf(msg string, args ...any) {
	if !w.entry.Logger.IsLevelEnabled(logrus.ErrorLevel) {
		return
	}

	w.entry.Error(w.format(msg, args...))
}

func (w *waLogrusAdapter) Warnf(msg string, args ...any) {
	if !w.entry.Logger.IsLevelEnabled(logrus.WarnLevel) {
		return
	}

	w.entry.Warn(w.format(msg, args...))
}

func (w *waLogrusAdapter) Infof(msg string, args ...any) {
	if !w.entry.Logger.IsLevelEnabled(logrus.InfoLevel) {
		return
	}

	w.entry.Info(w.format(msg, args...))
}

func (w *waLogrusAdapter) Debugf(msg string, args ...any) {
	if !w.entry.Logger.IsLevelEnabled(logrus.DebugLevel) {
		return
	}

	if strings.HasSuffix(w.module, "/QRChannel") && strings.HasPrefix(msg, "Emitting QR code") {
		w.entry.Debug(w.format("Emitting QR code [redacted]"))

		return
	}

	w.entry.Debug(w.format(msg, args...))
}

func (w *waLogrusAdapter) Sub(module string) waLog.Logger {
	sub := module
	if w.module != "" {
		sub = w.module + "/" + module
	}

	return &waLogrusAdapter{
		entry:  w.entry,
		module: sub,
	}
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
		c.apiLogger.Errorf("%s #%d failed (%s): %v", op, attempt, dur, err)

		return
	}

	c.apiLogger.Warnf("%s #%d (%s)", op, attempt, dur)
}

// retryAPICall executes fn with bounded exponential backoff on transient WhatsApp
// rate limits and 5xx/timeout responses, respecting context cancellation.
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
	if errors.Is(err, whatsmeow.ErrIQTimedOut) || errors.Is(err, whatsmeow.ErrMessageTimedOut) {
		return min(baseAPIBackoff<<attempt, maxRetryAfter), true
	}

	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "rate-overlimit") ||
		strings.Contains(msg, "status 429") ||
		strings.Contains(msg, "status: 429") ||
		strings.Contains(msg, "500") ||
		strings.Contains(msg, "502") ||
		strings.Contains(msg, "503") ||
		strings.Contains(msg, "504") {
		return min(baseAPIBackoff<<attempt, maxRetryAfter), true
	}

	return 0, false
}
