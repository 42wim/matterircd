package googlechatclient

import (
	"net/http"
	"sync/atomic"
	"time"
)

// APIStats captures cumulative outbound REST/RPC API call statistics for a
// Client, excluding long-poll WebChannel GET streams.
type APIStats struct {
	Calls      int64
	Errors     int64
	RateLimits int64
	TotalMs    int64
}

type apiStatsCounters struct {
	calls      atomic.Int64
	errors     atomic.Int64
	rateLimits atomic.Int64
	totalNs    atomic.Int64
}

func (s *apiStatsCounters) recordHTTP(d time.Duration, resp *http.Response, err error) {
	if s == nil {
		return
	}

	s.calls.Add(1)

	if d > 0 {
		s.totalNs.Add(d.Nanoseconds())
	}

	if err != nil {
		s.errors.Add(1)

		return
	}

	if resp == nil {
		return
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		s.rateLimits.Add(1)
	}

	if resp.StatusCode >= http.StatusBadRequest {
		s.errors.Add(1)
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

// APIStats returns cumulative outbound REST/RPC API call statistics for this
// client, excluding long-poll WebChannel GET streams.
func (c *Client) APIStats() APIStats {
	if c == nil {
		return APIStats{}
	}

	return c.apiStats.snapshot()
}
