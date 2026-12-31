package msteams

import (
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/msteamsclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*MSTeams)(nil)

func TestMSTeamsGetAPIStats(t *testing.T) {
	var nilBridge *MSTeams
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&MSTeams{}).GetAPIStats())

	mc := msteamsclient.New(msteamsclient.Credentials{})
	m := &MSTeams{mc: mc}

	want := mc.APIStats()
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, m.GetAPIStats())
}
