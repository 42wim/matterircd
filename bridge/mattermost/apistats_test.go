package mattermost

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/matterclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*Mattermost)(nil)

func TestMattermostGetAPIStats(t *testing.T) {
	var nilBridge *Mattermost
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&Mattermost{}).GetAPIStats())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Version-Id", "10.0.0")

		if r.URL.Path == "/api/v4/users/logout" {
			_, _ = io.WriteString(w, `{"status":"OK"}`)

			return
		}

		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"id":"api.context.session_expired.app_error","message":"Invalid session","status_code":401}`)
	}))
	defer srv.Close()

	mc := matterclient.New("alice", "token=badtok", "team", strings.TrimPrefix(srv.URL, "http://"), "")
	mc.NoTLS = true
	_ = mc.Login(t.Context())

	m := &Mattermost{mc: mc}
	got := m.GetAPIStats()
	want := mc.APIStats()

	assert.GreaterOrEqual(t, got.Calls, int64(2))
	assert.GreaterOrEqual(t, got.Errors, int64(1))
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, got)
}
