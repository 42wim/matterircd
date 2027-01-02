//go:build !signal

package signal

import (
	"context"
	"errors"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/matterbridge/signalclient"
)

var _ bridge.RedactLogSetter = (*signalclient.Client)(nil)

// ErrNotCompiled is returned when matterircd was built without -tags signal.
var ErrNotCompiled = errors.New("signal support is not enabled in this build: rebuild with make libsignal && make build-signal")

// Enabled reports whether Signal support was compiled into this binary.
func Enabled() bool {
	return false
}

// New returns ErrNotCompiled when built without -tags signal.
func New(
	_ context.Context,
	_ *config.Config,
	_ bridge.Credentials,
	_ chan *bridge.Event,
	_ func(),
	_ func(error),
) (bridge.Bridger, *signalclient.Client, error) {
	return nil, nil, ErrNotCompiled
}

// Link returns ErrNotCompiled when built without -tags signal.
func Link(
	_ context.Context,
	_ *config.Config,
	_ string,
	_ func(string),
) (*signalclient.User, string, error) {
	return nil, "", ErrNotCompiled
}
