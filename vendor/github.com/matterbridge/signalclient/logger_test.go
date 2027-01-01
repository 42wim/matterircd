//go:build signal

package signalclient

import (
	"bytes"
	"strings"
	"testing"

	prefixed "github.com/matterbridge/logrus-prefixed-formatter"
	"github.com/sirupsen/logrus"
)

func TestNewLoggersPrefixPadding(t *testing.T) {
	t.Parallel()

	rootLogger, rootAPILogger := newLoggers()
	if got := rootAPILogger.GetLevel(); got != logrus.ErrorLevel {
		t.Fatalf("rootAPILogger level = %s, want %s", got, logrus.ErrorLevel)
	}

	for _, tc := range []struct {
		name   string
		logger *logrus.Logger
		prefix string
	}{
		{"root", rootLogger, logPrefix},
		{"api", rootAPILogger, apiLogPrefix},
	} {
		tf, ok := tc.logger.Formatter.(*prefixed.TextFormatter)
		if !ok {
			t.Fatalf("%s formatter = %T, want *prefixed.TextFormatter", tc.name, tc.logger.Formatter)
		}

		if want := len(tc.prefix) + 1; tf.PrefixPadding != want {
			t.Fatalf("%s PrefixPadding = %d, want %d", tc.name, tf.PrefixPadding, want)
		}

		var buf bytes.Buffer

		tf.ForceFormatting = true
		tf.DisableColors = true

		tc.logger.SetLevel(logrus.InfoLevel)
		tc.logger.SetOutput(&buf)
		tc.logger.WithField("prefix", tc.prefix).Info("hello")

		out := buf.String()
		if want := " " + tc.prefix + ": hello\n"; !strings.Contains(out, want) {
			t.Fatalf("%s log output %q does not contain %q", tc.name, out, want)
		}

		if strings.Contains(out, "%!(EXTRA") {
			t.Fatalf("%s log output %q contains extra format verb artifact", tc.name, out)
		}
	}
}
