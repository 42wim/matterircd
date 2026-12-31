package matterclient

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type apiStatsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f apiStatsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newSeqMatterRoundTripper(seq *atomic.Int32, errNet error) http.RoundTripper {
	return apiStatsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		time.Sleep(2 * time.Millisecond)

		switch seq.Add(1) {
		case 1:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 2:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 3:
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 4:
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		default:
			return nil, errNet
		}
	})
}

func doTestMatterRoundTrip(rt http.RoundTripper, rawURL string) error {
	req, err := http.NewRequest(http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return err
	}

	resp, rtErr := rt.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	return rtErr
}

func TestClientAPIStatsNilAndZero(t *testing.T) {
	var nilClient *Client
	if got := nilClient.APIStats(); got != (APIStats{}) {
		t.Fatalf("nil Client.APIStats() = %+v, want zero", got)
	}

	c := &Client{}
	if got := c.APIStats(); got != (APIStats{}) {
		t.Fatalf("zero Client.APIStats() = %+v, want zero", got)
	}
}

func TestTimedTransportRecordsAPIStats(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	errNet := errors.New("dial timeout")

	var seq atomic.Int32

	makeBase := func() http.RoundTripper {
		return newSeqMatterRoundTripper(&seq, errNet)
	}

	tr := &timedTransport{
		base:    makeBase(),
		newBase: makeBase,
		logger:  c.apiLogger,
		stats:   &c.apiStats,
	}

	for i := range 5 {
		if i == 3 {
			tr.ResetConnections()
		}

		rtErr := doTestMatterRoundTrip(tr, "https://chat.example.com/api/v4/users/me")
		if i == 4 && !errors.Is(rtErr, errNet) {
			t.Fatalf("call 5 error = %v, want %v", rtErr, errNet)
		}
	}

	got := c.APIStats()
	if got.Calls != 5 || got.Errors != 4 || got.RateLimits != 1 || got.TotalMs < 5 {
		t.Fatalf("unexpected APIStats: %+v", got)
	}
}

func TestNewAPIv4ClientWiresAPIStatsAndConcurrentReads(t *testing.T) {
	c := New("user", "pass", "team", "chat.example.com", "")
	apiClient := c.newAPIv4Client(true)

	tr, ok := apiClient.HTTPClient.Transport.(*timedTransport)
	if !ok {
		t.Fatalf("expected *timedTransport, got %T", apiClient.HTTPClient.Transport)
	}

	if tr.stats != &c.apiStats {
		t.Fatal("expected newAPIv4Client transport to share Client.apiStats")
	}

	tr.base = apiStatsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	tr.newBase = nil

	c.Lock()
	c.Client = apiClient
	c.Unlock()

	probeClient, cleanup := c.newServerAliveClient()
	if cleanup != nil {
		defer cleanup()
	}

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 25 {
				_ = doTestMatterRoundTrip(probeClient.HTTPClient.Transport, "https://chat.example.com/api/v4/system/ping")
				_ = c.APIStats()
			}
		})
	}

	wg.Wait()

	got := c.APIStats()
	if got.Calls != 100 || got.Errors != 0 || got.RateLimits != 0 {
		t.Fatalf("unexpected concurrent APIStats: %+v", got)
	}
}

func TestAPIStatsSubMillisecondAccumulation(t *testing.T) {
	var counters apiStatsCounters
	for range 5 {
		counters.recordHTTP(400*time.Microsecond, &http.Response{StatusCode: http.StatusOK}, nil)
	}

	if got := counters.snapshot(); got.Calls != 5 || got.TotalMs != 2 {
		t.Fatalf("sub-millisecond snapshot = %+v, want Calls=5 TotalMs=2", got)
	}
}
