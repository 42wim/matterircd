package slack

import (
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/slackclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*Slack)(nil)

func TestSlackGetAPIStats(t *testing.T) {
	var nilBridge *Slack
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&Slack{}).GetAPIStats())

	sc := slackclient.New(slackclient.Credentials{})
	s := &Slack{sc: sc}

	want := sc.APIStats()
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, s.GetAPIStats())
}
