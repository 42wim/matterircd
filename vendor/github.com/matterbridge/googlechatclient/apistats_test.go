package googlechatclient

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type apiStatsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f apiStatsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func doTestRoundTrip(rt http.RoundTripper, method, rawURL string) error {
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

func newFakeGoogleChatStatsRoundTripper(errNet error) http.RoundTripper {
	return apiStatsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		time.Sleep(2 * time.Millisecond)

		switch req.URL.Path {
		case "/api/paginated_world":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case "/RotateCookies":
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		case "/api/list_members":
			return nil, errNet
		case "/webchannel/events_encoded":
			if req.Method == http.MethodGet && hasQueryParam(req.URL.RawQuery, "err", "net") {
				return nil, errNet
			}

			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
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

func TestAPILogTransportRecordsAPIStatsAndExcludesLongPoll(t *testing.T) {
	c := New(Credentials{})

	apiRT, ok := c.httpClient.Transport.(*apiLogTransport)
	if !ok || apiRT.stats != &c.apiStats {
		t.Fatalf("expected httpClient *apiLogTransport sharing Client.apiStats, got %T", c.httpClient.Transport)
	}

	streamRT, ok := c.streamClient.Transport.(*apiLogTransport)
	if !ok || streamRT.stats != nil {
		t.Fatalf("expected streamClient *apiLogTransport without API stats, got %T", c.streamClient.Transport)
	}

	fake := newFakeGoogleChatStatsRoundTripper(errors.New("eof"))
	apiRT.next = fake
	streamRT.next = fake

	excludedReqs := []string{
		"https://chat.google.com/webchannel/events_encoded?VER=8&RID=rpc&TYPE=xmlhttp",
		"https://chat.google.com/webchannel/events_encoded?VER=8&RID=rpc&TYPE=xmlhttp&err=net",
	}

	for _, rawURL := range excludedReqs {
		_ = doTestRoundTrip(streamRT, http.MethodGet, rawURL)
		_ = doTestRoundTrip(apiRT, http.MethodGet, rawURL)
	}

	counted := []struct {
		method string
		url    string
	}{
		{http.MethodPost, "https://chat.google.com/api/paginated_world"},
		{http.MethodPost, "https://accounts.google.com/RotateCookies"},
		{http.MethodPost, "https://chat.google.com/api/list_members"},
		{http.MethodGet, "https://chat.google.com/webchannel/events_encoded?VER=8&RID=0&TYPE=init"},
		{http.MethodPost, "https://chat.google.com/webchannel/events_encoded?VER=8&RID=1&TYPE=xmlhttp"},
		{http.MethodGet, "https://chat.google.com/webchannel/events_encoded?FOO_TYPE=xmlhttp&TYPE=xmlhttp2"},
		{http.MethodPost, "https://chat.google.com/api/unknown"},
	}

	for _, tc := range counted {
		_ = doTestRoundTrip(apiRT, tc.method, tc.url)
	}

	got := c.APIStats()
	if got.Calls != 7 || got.Errors != 3 || got.RateLimits != 1 || got.TotalMs < 7 {
		t.Fatalf("unexpected APIStats: %+v", got)
	}
}

func TestAPILogTransportAPIStatsConcurrent(t *testing.T) {
	c := New(Credentials{})

	apiRT, ok := c.httpClient.Transport.(*apiLogTransport)
	if !ok {
		t.Fatalf("expected *apiLogTransport, got %T", c.httpClient.Transport)
	}

	apiRT.next = apiStatsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 25 {
				_ = doTestRoundTrip(apiRT, http.MethodPost, "https://chat.google.com/api/heartbeat")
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
