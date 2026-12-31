package rocketchat

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/rocketchatclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*RocketChat)(nil)

func TestRocketChatGetAPIStats(t *testing.T) {
	var nilBridge *RocketChat
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&RocketChat{}).GetAPIStats())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/api/v1/me" {
			_, _ = io.WriteString(w, `{"_id":"u1","username":"alice","success":true}`)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	rc, err := rocketchatclient.New(t.Context(), rocketchatclient.Credentials{
		Server: strings.TrimPrefix(srv.URL, "http://"),
		Token:  "u1:tok1",
		NoTLS:  true,
	}, nil)
	if err != nil {
		t.Fatalf("rocketchatclient.New: %v", err)
	}

	// Stop background DDP/REST loops before comparing two separate snapshots.
	rc.Logout()

	r := &RocketChat{rc: rc}
	got := r.GetAPIStats()
	want := rc.APIStats()

	assert.GreaterOrEqual(t, got.Calls, int64(1))
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, got)
}
