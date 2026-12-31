package matrix

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/matrixclient"
	"github.com/stretchr/testify/assert"
)

var _ bridge.APIStatsProvider = (*Matrix)(nil)

func TestMatrixGetAPIStats(t *testing.T) {
	var nilBridge *Matrix
	assert.Equal(t, bridge.APIStats{}, nilBridge.GetAPIStats())
	assert.Equal(t, bridge.APIStats{}, (&Matrix{}).GetAPIStats())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/account/whoami"):
			_, _ = io.WriteString(w, `{"user_id":"@alice:example.com","device_id":"DEV1"}`)
		case strings.HasSuffix(r.URL.Path, "/sync"):
			<-r.Context().Done()
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()

	mc, err := matrixclient.New(t.Context(), matrixclient.Credentials{
		Server: srv.URL,
		Token:  "tok1",
	}, nil)
	if err != nil {
		t.Fatalf("matrixclient.New: %v", err)
	}

	// Stop background sync/presence loops before comparing two separate snapshots.
	mc.Logout()

	m := &Matrix{mc: mc}
	got := m.GetAPIStats()
	want := mc.APIStats()

	assert.GreaterOrEqual(t, got.Calls, int64(1))
	assert.Equal(t, bridge.APIStats{
		Calls:      want.Calls,
		Errors:     want.Errors,
		RateLimits: want.RateLimits,
		TotalMs:    want.TotalMs,
	}, got)
}
