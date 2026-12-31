package msteamsclient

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

func newSeqTeamsRoundTripper(seq *atomic.Int32, errNet error) http.RoundTripper {
	return apiStatsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		time.Sleep(2 * time.Millisecond)

		switch seq.Add(1) {
		case 1:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 2:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 3:
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 4:
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		default:
			return nil, errNet
		}
	})
}

func doTestTeamsRoundTrip(rt http.RoundTripper, method, rawURL string) error {
	req, err := http.NewRequest(method, rawURL, http.NoBody)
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

func TestAPILogTransportRecordsAPIStats(t *testing.T) {
	c := New(Credentials{})

	tr, ok := c.httpClient.Transport.(*apiLogTransport)
	if !ok || tr.stats != &c.apiStats {
		t.Fatalf("expected *apiLogTransport sharing Client.apiStats, got %T", c.httpClient.Transport)
	}

	errNet := errors.New("i/o timeout")

	var seq atomic.Int32

	tr.next = newSeqTeamsRoundTripper(&seq, errNet)

	urls := []string{
		"https://teams.example.com/v1/users/ME/conversations",
		"https://teams.example.com/v1/users/ME/endpoints/self/active",
		"https://teams.example.com/v1/users/ME/conversations/c1/messages",
		"https://go.trouter.skype.com/v4/a",
		"https://teams.example.com/v1/users/ME/profile",
	}

	for i, rawURL := range urls {
		rtErr := doTestTeamsRoundTrip(tr, http.MethodPost, rawURL)
		if i == 4 && !errors.Is(rtErr, errNet) {
			t.Fatalf("call 5 error = %v, want %v", rtErr, errNet)
		}
	}

	got := c.APIStats()
	if got.Calls != 5 || got.Errors != 3 || got.RateLimits != 1 || got.TotalMs < 5 {
		t.Fatalf("unexpected APIStats: %+v", got)
	}
}

func TestAPILogTransportAPIStatsConcurrent(t *testing.T) {
	c := New(Credentials{})

	tr, ok := c.httpClient.Transport.(*apiLogTransport)
	if !ok {
		t.Fatalf("expected *apiLogTransport, got %T", c.httpClient.Transport)
	}

	tr.next = apiStatsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 25 {
				_ = doTestTeamsRoundTrip(tr, http.MethodGet, "https://teams.example.com/v1/users/ME/conversations")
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
