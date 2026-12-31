//go:build signal

package signalclient

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"
)

type apiStatsCounters struct {
	calls      atomic.Int64
	errors     atomic.Int64
	rateLimits atomic.Int64
	totalNs    atomic.Int64
}

func (s *apiStatsCounters) record(d time.Duration, err error, rateLimited bool) {
	if s == nil {
		return
	}

	s.calls.Add(1)

	if d > 0 {
		s.totalNs.Add(d.Nanoseconds())
	}

	if err != nil {
		s.errors.Add(1)

		if rateLimited {
			s.rateLimits.Add(1)
		}
	}
}

func (s *apiStatsCounters) snapshot() APIStats {
	if s == nil {
		return APIStats{}
	}

	return APIStats{
		Calls:      s.calls.Load(),
		Errors:     s.errors.Load(),
		RateLimits: s.rateLimits.Load(),
		TotalMs:    s.totalNs.Load() / int64(time.Millisecond),
	}
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}

	_, isCD := errors.AsType[signalmeow.ContactDiscoveryRateLimitError](err)
	if isCD {
		return true
	}

	if errors.Is(err, signalmeow.ErrRateLimited) || errors.Is(err, signalmeow.RateLimitError) {
		return true
	}

	httpErr, isHTTP := errors.AsType[web.HTTPStatusError](err)
	if isHTTP && httpErr.StatusCode == http.StatusTooManyRequests {
		return true
	}

	return strings.Contains(err.Error(), "status: 429")
}

func (c *Client) recordAPICall(d time.Duration, err error) {
	if c == nil {
		return
	}

	c.apiStats.record(d, err, isRateLimitError(err))
}

// APIStats returns cumulative outbound Signal RPC/API call statistics for this client.
func (c *Client) APIStats() APIStats {
	if c == nil {
		return APIStats{}
	}

	return c.apiStats.snapshot()
}
