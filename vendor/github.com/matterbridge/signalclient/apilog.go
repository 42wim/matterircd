//go:build signal

package signalclient

import (
	"io"
	"strings"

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
