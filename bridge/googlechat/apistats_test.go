package googlechat

import (
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/googlechatclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*GoogleChat)(nil)

func TestGoogleChatGetAPIStats(t *testing.T) {
	var nilBridge *GoogleChat
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&GoogleChat{}).GetAPIStats())

	gc := googlechatclient.New(googlechatclient.Credentials{})
	g := &GoogleChat{gc: gc}

	want := gc.APIStats()
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, g.GetAPIStats())
}
