package googlechatclient

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sirupsen/logrus"
)

type pingRoundTripFunc func(*http.Request) (*http.Response, error)

func (f pingRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestGoogleChatPingClient(fn pingRoundTripFunc) *Client {
	c := New(Credentials{})
	c.httpClient = &http.Client{Transport: fn}

	return c
}

func TestGoogleChatWsPingSendsIdleStreamPingToActiveSID(t *testing.T) {
	var (
		gotPath string
		gotSID  string
		gotBody string
	)

	c := newTestGoogleChatPingClient(func(req *http.Request) (*http.Response, error) {
		gotPath = req.URL.Path
		gotSID = req.URL.Query().Get("SID")

		bodyBytes, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}

		gotBody = string(bodyBytes)

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})

	sess := &webChannelSession{
		sid:       "SID-TEST-123",
		sessionID: "CSESS-456",
	}
	sess.rid.Store(1)
	c.setActiveSession(sess)
	c.wsConnected.Store(true)

	var apiLogBuf bytes.Buffer

	c.apiLogger.Logger.SetOutput(&apiLogBuf)
	c.apiLogger.Logger.SetLevel(logrus.TraceLevel)

	err := c.WsPing(t.Context())
	if err != nil {
		t.Fatalf("WsPing failed: %v", err)
	}

	if gotPath != "/webchannel/events_encoded" || gotSID != "SID-TEST-123" {
		t.Fatalf("unexpected WebChannel ping target: path=%q sid=%q", gotPath, gotSID)
	}

	form, err := url.ParseQuery(gotBody)
	if err != nil {
		t.Fatalf("parse form body: %v", err)
	}

	var envelope struct {
		Data string `json:"data"`
	}

	err = json.Unmarshal([]byte(form.Get("req0___data__")), &envelope)
	if err != nil {
		t.Fatalf("unmarshal req0___data__: %v", err)
	}

	rawProto, err := base64.StdEncoding.DecodeString(envelope.Data)
	if err != nil {
		t.Fatalf("decode base64 ping payload: %v", err)
	}

	wantProto := encodeStreamPingRequest(false)
	if !bytes.Equal(rawProto, wantProto) {
		t.Fatalf("WsPing payload mismatch: got %x, want idle ping %x", rawProto, wantProto)
	}

	logOutput := apiLogBuf.String()
	if !strings.Contains(logOutput, "webchannel send: ws_ping") {
		t.Fatalf("expected trace log for ws_ping kind, got %q", logOutput)
	}

	if !strings.Contains(logOutput, "WsPing (") {
		t.Fatalf("expected WsPing warn log entry, got %q", logOutput)
	}
}

func TestGoogleChatWsPingErrorCases(t *testing.T) {
	// Pre-canceled context returns immediately.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	c := New(Credentials{})

	err := c.WsPing(canceledCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Disconnected WebChannel returns error.
	err = c.WsPing(t.Context())
	if err == nil || !strings.Contains(err.Error(), "webchannel not connected") {
		t.Fatalf("expected webchannel not connected error, got %v", err)
	}

	// Unknown SID / HTTP 400 from Google WebChannel propagates error.
	c400 := newTestGoogleChatPingClient(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("Unknown SID")),
		}, nil
	})
	c400.setActiveSession(&webChannelSession{sid: "EXPIRED-SID"})
	c400.wsConnected.Store(true)

	err = c400.WsPing(t.Context())
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected HTTP 400 error on expired SID, got %v", err)
	}

	// Session-expired client returns ErrAuthExpired while still active.
	c400.sessionExpired.Store(true)

	err = c400.WsPing(t.Context())
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}

	// Aborted client returns not connected (even if sessionExpired is also set), matching HttpPing.
	c400.aborted.Store(true)

	err = c400.WsPing(t.Context())
	if err == nil || !strings.Contains(err.Error(), "webchannel not connected") {
		t.Fatalf("expected webchannel not connected after abort, got %v", err)
	}
}

func TestGoogleChatWsPingPollFallback(t *testing.T) {
	var restHits atomic.Int32

	cPoll := newTestGoogleChatPingClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/get_self_user_status" {
			t.Fatalf("expected /api/get_self_user_status, got %s", req.URL.Path)
		}

		restHits.Add(1)

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})
	cPoll.PollFallback = true

	err := cPoll.WsPing(t.Context())
	if err == nil || !strings.Contains(err.Error(), "poll loop not connected") {
		t.Fatalf("expected poll loop not connected, got %v", err)
	}

	cPoll.wsConnected.Store(true)

	err = cPoll.WsPing(t.Context())
	if err != nil {
		t.Fatalf("PollFallback WsPing failed: %v", err)
	}

	if restHits.Load() != 1 {
		t.Fatalf("expected 1 REST hit in PollFallback mode, got %d", restHits.Load())
	}
}

func TestGoogleChatWsPingConcurrentWithSessionTeardown(t *testing.T) {
	c := newTestGoogleChatPingClient(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})

	sess := &webChannelSession{sid: "SID-RACE"}
	c.setActiveSession(sess)
	c.wsConnected.Store(true)

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 25 {
				_ = c.WsPing(t.Context())
			}
		})
	}

	wg.Go(func() {
		for i := range 25 {
			if i%2 == 0 {
				c.wsConnected.Store(false)
				c.setActiveSession(nil)
			} else {
				c.setActiveSession(sess)
				c.wsConnected.Store(true)
			}
		}
	})

	wg.Wait()
}

func TestGoogleChatHttpPingAndPingParity(t *testing.T) {
	var hits atomic.Int32

	c := newTestGoogleChatPingClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/get_self_user_status" {
			t.Fatalf("unexpected path %q", req.URL.Path)
		}

		hits.Add(1)

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	err := c.HttpPing(canceledCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	err = c.HttpPing(t.Context())
	if err != nil {
		t.Fatalf("HttpPing failed: %v", err)
	}

	err = c.Ping(t.Context())
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	if hits.Load() != 2 {
		t.Fatalf("expected 2 REST hits, got %d", hits.Load())
	}

	c.sessionExpired.Store(true)

	err = c.HttpPing(t.Context())
	if !errors.Is(err, ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired when session expired, got %v", err)
	}

	c.aborted.Store(true)

	err = c.HttpPing(t.Context())
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("expected not connected after abort, got %v", err)
	}
}
