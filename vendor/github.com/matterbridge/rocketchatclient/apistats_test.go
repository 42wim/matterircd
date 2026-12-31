package rocketchatclient

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
	_, rootAPILogger := newLoggers()
	apiLogger := rootAPILogger.WithField("prefix", "test")

	c := &Client{}
	errNet := errors.New("connection refused")

	var seq atomic.Int32

	fake := apiStatsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		time.Sleep(2 * time.Millisecond)

		switch seq.Add(1) {
		case 1:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 2:
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 3:
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case 4:
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		default:
			return nil, errNet
		}
	})

	rt := newAPILogTransport(fake, apiLogger, &c.apiStats)

	for i := range 5 {
		req, err := http.NewRequest(http.MethodGet, "https://rc.example.com/api/v1/me", http.NoBody)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		resp, rtErr := rt.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}

		if i == 4 && !errors.Is(rtErr, errNet) {
			t.Fatalf("call 5 error = %v, want %v", rtErr, errNet)
		}
	}

	got := c.APIStats()
	if got.Calls != 5 || got.Errors != 4 || got.RateLimits != 1 || got.TotalMs < 5 {
		t.Fatalf("unexpected APIStats: %+v", got)
	}
}

func TestAPILogTransportAPIStatsConcurrent(t *testing.T) {
	_, rootAPILogger := newLoggers()
	apiLogger := rootAPILogger.WithField("prefix", "test")

	c := &Client{}
	fake := apiStatsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	rt := newAPILogTransport(fake, apiLogger, &c.apiStats)

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 25 {
				req, _ := http.NewRequest(http.MethodGet, "https://rc.example.com/api/v1/info", http.NoBody)

				resp, err := rt.RoundTrip(req)
				if err == nil && resp != nil && resp.Body != nil {
					_ = resp.Body.Close()
				}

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

func TestNewWiresAPIStatsAndSubMillisecondAccumulation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/api/v1/me" {
			_, _ = io.WriteString(w, `{"_id":"u1","username":"alice","success":true}`)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c, err := New(t.Context(), Credentials{
		Server: strings.TrimPrefix(srv.URL, "http://"),
		Token:  "u1:tok1",
		NoTLS:  true,
	}, &recordingHandler{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Logout()

	tr, ok := c.httpClient.Transport.(*apiLogTransport)
	if !ok || tr.stats != &c.apiStats {
		t.Fatalf("expected New to wire Client.apiStats onto httpClient.Transport, got %T", c.httpClient.Transport)
	}

	if got := c.APIStats(); got.Calls < 1 || got.Errors != 0 {
		t.Fatalf("expected >=1 successful login call in APIStats, got %+v", got)
	}

	var counters apiStatsCounters
	for range 5 {
		counters.recordHTTP(400*time.Microsecond, &http.Response{StatusCode: http.StatusOK}, nil)
	}

	if got := counters.snapshot(); got.Calls != 5 || got.TotalMs != 2 {
		t.Fatalf("sub-millisecond snapshot = %+v, want Calls=5 TotalMs=2", got)
	}
}
