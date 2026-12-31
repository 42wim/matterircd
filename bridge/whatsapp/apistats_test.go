package whatsapp

import (
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/whatsappclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*WhatsApp)(nil)

func TestWhatsAppGetAPIStats(t *testing.T) {
	var nilBridge *WhatsApp
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&WhatsApp{}).GetAPIStats())

	wc := whatsappclient.New(whatsappclient.Credentials{})
	w := &WhatsApp{wc: wc}

	want := wc.APIStats()
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, w.GetAPIStats())
}
