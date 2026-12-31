package whatsappclient

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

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

func TestIsRateLimitError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"generic", errors.New("boom"), false},
		{"rate_overlimit", errors.New("server returned rate-overlimit"), true},
		{"rate_overlimit_upper", errors.New("RATE-OVERLIMIT"), true},
		{"status_429_space", errors.New("http status 429"), true},
		{"status_429_colon", errors.New("unexpected status: 429"), true},
		{"status_500", errors.New("unexpected status: 500"), false},
	}

	for _, tc := range cases {
		if got := isRateLimitError(tc.err); got != tc.want {
			t.Fatalf("isRateLimitError(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLogAndRetryAPICallRecordStats(t *testing.T) {
	// Zero-value Client (apiLogger == nil) must still record stats.
	c := &Client{}

	start := time.Now().Add(-3 * time.Millisecond)
	c.logAPICall("Ping", start, nil)
	c.logAPICall("SendPresence", start, errors.New("rate-overlimit"))
	c.logAPICall("GetUserInfo", start, errors.New("iq timeout"))

	got := c.APIStats()
	if got.Calls != 3 || got.Errors != 2 || got.RateLimits != 1 || got.TotalMs < 6 {
		t.Fatalf("unexpected APIStats after logAPICall: %+v", got)
	}

	// retryAPICall counts each attempt, records intermediate rate limits, and
	// excludes backoff sleep from TotalMs.
	beforeRetry := c.APIStats()

	var attempts atomic.Int32

	err := c.retryAPICall(t.Context(), "SendMessage", func() error {
		time.Sleep(2 * time.Millisecond)

		if attempts.Add(1) == 1 {
			return errors.New("rate-overlimit")
		}

		return nil
	})
	if err != nil {
		t.Fatalf("retryAPICall unexpected error: %v", err)
	}

	got = c.APIStats()
	if got.Calls != 5 || got.Errors != 3 || got.RateLimits != 2 {
		t.Fatalf("unexpected APIStats after retryAPICall: %+v", got)
	}

	if retryDeltaMs := got.TotalMs - beforeRetry.TotalMs; retryDeltaMs >= 500 {
		t.Fatalf("expected retry backoff sleep to be excluded from TotalMs, got delta %dms", retryDeltaMs)
	}

	// Canceling context during backoff sleep must not double-count a second attempt.
	cancelCtx, cancel := context.WithCancel(t.Context())

	err = c.retryAPICall(cancelCtx, "SendMessage", func() error {
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()

		return errors.New("status: 429")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	got = c.APIStats()
	if got.Calls != 6 || got.Errors != 4 || got.RateLimits != 3 {
		t.Fatalf("unexpected APIStats after canceled retry: %+v", got)
	}
}

func TestDownloadAttachmentRecordsAPIStats(t *testing.T) {
	c := New(Credentials{})

	var apiLogBuf bytes.Buffer
	c.rootAPILogger.SetOutput(&apiLogBuf)

	// Non-downloadable attachment returns before network I/O and must not count.
	_, err := c.DownloadAttachmentMaxBytes(t.Context(), Attachment{}, 1024)
	if !errors.Is(err, ErrAttachmentNotDownloadable) {
		t.Fatalf("expected ErrAttachmentNotDownloadable, got %v", err)
	}

	att := Attachment{
		Size: 2,
		ref: attachmentRef{handle: &downloadableHandle{
			directPath: "/v/test",
			mediaType:  whatsmeow.MediaImage,
		}},
	}

	// Not logged in (wa == nil && dlFn == nil) returns before network I/O and must not count.
	_, err = c.DownloadAttachmentMaxBytes(t.Context(), att, 1024)
	if err == nil {
		t.Fatal("expected not-logged-in error")
	}

	if got := c.APIStats(); got.Calls != 0 {
		t.Fatalf("expected 0 calls on early rejections, got %+v", got)
	}

	c.downloadAttachmentFunc = func(_ context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
		time.Sleep(2 * time.Millisecond)

		return []byte("ok"), nil
	}

	data, err := c.DownloadAttachmentMaxBytes(t.Context(), att, 1024)
	if err != nil || string(data) != "ok" {
		t.Fatalf("DownloadAttachmentMaxBytes = (%q, %v), want (\"ok\", nil)", data, err)
	}

	// Mid-stream local maxBytes abort counts as a completed CDN call (Errors == 0)
	// and must not emit a default-level ERROR log.
	c.downloadAttachmentFunc = func(ctx context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
		if guard, ok := ctx.Value(attachmentSizeGuardKey{}).(*attachmentSizeGuard); ok && guard != nil {
			guard.trip()
		}

		return nil, ErrAttachmentTooLarge
	}

	_, err = c.DownloadAttachmentMaxBytes(t.Context(), att, 1024)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge, got %v", err)
	}

	got := c.APIStats()
	if got.Calls != 2 || got.Errors != 0 || got.TotalMs < 1 {
		t.Fatalf("unexpected APIStats after downloads: %+v", got)
	}

	if apiLogBuf.Len() != 0 {
		t.Fatalf("expected no default-level ERROR log on local size abort, got %q", apiLogBuf.String())
	}
}

func TestRefreshGroupInfoRecordsAPIStats(t *testing.T) {
	c := New(Credentials{})

	var apiLogBuf bytes.Buffer
	c.rootAPILogger.SetOutput(&apiLogBuf)

	c.getGroupInfoFunc = func(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
		time.Sleep(2 * time.Millisecond)

		return &types.GroupInfo{JID: jid, GroupName: types.GroupName{Name: "Test"}}, nil
	}

	g := c.refreshGroupInfo(t.Context(), types.NewJID("12345", types.GroupServer))
	if g == nil || g.Title != "Test" {
		t.Fatalf("refreshGroupInfo = %+v, want Title=Test", g)
	}

	// Non-fatal background GetGroupInfo failure must count in APIStats.Errors
	// without emitting a default-level ERROR log.
	c.getGroupInfoFunc = func(_ context.Context, _ types.JID) (*types.GroupInfo, error) {
		return nil, context.DeadlineExceeded
	}

	if failed := c.refreshGroupInfo(t.Context(), types.NewJID("12345", types.GroupServer)); failed != nil {
		t.Fatalf("expected nil on failed refreshGroupInfo, got %+v", failed)
	}

	got := c.APIStats()
	if got.Calls != 2 || got.Errors != 1 || got.TotalMs < 1 {
		t.Fatalf("unexpected APIStats after refreshGroupInfo: %+v", got)
	}

	if apiLogBuf.Len() != 0 {
		t.Fatalf("expected no default-level ERROR log on refreshGroupInfo failure, got %q", apiLogBuf.String())
	}
}

func TestAPIStatsSubMillisecondAccumulation(t *testing.T) {
	c := &Client{}
	for range 5 {
		c.recordAPICall(400*time.Microsecond, nil)
	}

	got := c.APIStats()
	if got.Calls != 5 || got.TotalMs != 2 {
		t.Fatalf("APIStats() = %+v, want Calls=5 TotalMs=2", got)
	}
}

func TestClientAPIStatsConcurrent(t *testing.T) {
	c := New(Credentials{})

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 25 {
				c.recordAPICall(time.Millisecond, nil)
				_ = c.APIStats()
			}
		})
	}

	wg.Wait()

	got := c.APIStats()
	if got.Calls != 100 || got.Errors != 0 || got.RateLimits != 0 || got.TotalMs != 100 {
		t.Fatalf("unexpected concurrent APIStats: %+v", got)
	}
}
