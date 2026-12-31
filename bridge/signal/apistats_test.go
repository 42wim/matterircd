//go:build signal

package signal

import (
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/signalclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*Signal)(nil)

func TestSignalGetAPIStats(t *testing.T) {
	var nilBridge *Signal
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&Signal{}).GetAPIStats())

	sc := signalclient.New(signalclient.Credentials{})
	s := &Signal{sc: sc}

	want := sc.APIStats()
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, s.GetAPIStats())
}
