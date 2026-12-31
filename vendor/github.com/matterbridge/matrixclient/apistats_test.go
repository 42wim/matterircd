package matrixclient

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type apiStatsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f apiStatsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func doTestMatrixRoundTrip(rt http.RoundTripper, rawURL string) error {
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

func newFakeMatrixStatsRoundTripper(errNet error) http.RoundTripper {
	return apiStatsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		time.Sleep(2 * time.Millisecond)

		switch req.URL.Path {
		case "/_matrix/client/v3/sync":
			switch req.URL.RawQuery {
			case "err=net":
				return nil, errNet
			case "err=429":
				return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			default:
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
		case "/_matrix/client/v3/account/whoami":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case "/_matrix/client/v3/profile/@a:example.com":
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case "/_matrix/client/v3/rooms/!r/send/m.room.message/1":
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case "/_matrix/client/v3/keys/query":
			return nil, errNet
		default:
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
	})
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

func TestAPILogTransportRecordsAPIStatsAndExcludesSync(t *testing.T) {
	_, rootAPILogger := newLoggers()
	apiLogger := rootAPILogger.WithField("prefix", "test")

	c := &Client{}
	fake := newFakeMatrixStatsRoundTripper(errors.New("connection reset"))
	rt := withAPIStats(newAPILogTransport(fake, apiLogger, &c.syncDuration, &c.authToken), &c.apiStats)

	urls := []string{
		"https://matrix.example.com/_matrix/client/v3/sync",
		"https://matrix.example.com/_matrix/client/v3/sync?err=429",
		"https://matrix.example.com/_matrix/client/v3/sync?err=net",
		"https://matrix.example.com/_matrix/client/v3/account/whoami",
		"https://matrix.example.com/_matrix/client/v3/profile/@a:example.com",
		"https://matrix.example.com/_matrix/client/v3/rooms/!r/send/m.room.message/1",
		"https://matrix.example.com/_matrix/client/v3/keys/query",
		"https://matrix.example.com/_matrix/client/v3/filter",
	}

	for _, rawURL := range urls {
		_ = doTestMatrixRoundTrip(rt, rawURL)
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
	rt := withAPIStats(newAPILogTransport(fake, apiLogger, nil), &c.apiStats)

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 25 {
				_ = doTestMatrixRoundTrip(rt, "https://matrix.example.com/_matrix/client/v3/account/whoami")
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

	c, err := New(t.Context(), Credentials{
		Server: srv.URL,
		Token:  "tok1",
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Logout()

	tr, ok := c.mc.Client.Transport.(*apiLogTransport)
	if !ok || tr.stats != &c.apiStats {
		t.Fatalf("expected New to wire Client.apiStats onto mc.Client.Transport, got %T", c.mc.Client.Transport)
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
