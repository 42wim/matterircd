package matrixclient

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"

	"github.com/sirupsen/logrus"
)

func TestSetRedactMessageLogsParsing(t *testing.T) {
	var nilClient *Client
	nilClient.SetRedactMessageLogs("all")

	var buf bytes.Buffer

	rootLogger, _ := newLoggers()
	rootLogger.SetOutput(&buf)
	rootLogger.SetLevel(logrus.WarnLevel)

	c := &Client{
		rootLogger: rootLogger,
		logger:     rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
	}

	cases := []struct {
		in      string
		want    int32
		wantWrn bool
	}{
		{"", redactLevelOff, false},
		{"off", redactLevelOff, false},
		{"false", redactLevelOff, false},
		{"content", redactLevelContent, false},
		{"true", redactLevelContent, false},
		{"users", redactLevelUsers, false},
		{"all", redactLevelAll, false},
		{"typo", redactLevelAll, true},
	}

	for _, tc := range cases {
		buf.Reset()
		c.SetRedactMessageLogs(tc.in)

		if got := c.redactLevel(); got != tc.want {
			t.Fatalf("SetRedactMessageLogs(%q) = %d, want %d", tc.in, got, tc.want)
		}

		hasWarn := strings.Contains(buf.String(), "Failed to parse specified redact-message-logs level")
		if hasWarn != tc.wantWrn {
			t.Fatalf("SetRedactMessageLogs(%q): warn=%v, want %v", tc.in, hasWarn, tc.wantWrn)
		}
	}
}

func TestWithRedactMessageLogsOption(t *testing.T) {
	var o options
	WithRedactMessageLogs("users")(&o)

	if o.redactLogs != "users" {
		t.Fatalf("WithRedactMessageLogs: got %q, want %q", o.redactLogs, "users")
	}
}

func TestRedactMatrixAPIPathAndTransportErrors(t *testing.T) {
	const (
		mediaID = "media-file-999"
		mxid    = "@alice:example.org"
		alias   = "#project-secret:example.org"
	)

	var apiBuf bytes.Buffer

	_, rootAPI := newLoggers()
	rootAPI.SetOutput(&apiBuf)
	rootAPI.SetLevel(logrus.WarnLevel)

	var redactLogs atomic.Int32

	rt := withRedactLogs(newAPILogTransport(matrixRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}), rootAPI.WithFields(logrus.Fields{"prefix": apiLogPrefix}), nil), &redactLogs)

	issue := func() string {
		apiBuf.Reset()

		paths := []string{
			"/_matrix/client/v1/media/download/example.org/" + mediaID,
			"/_matrix/client/v3/profile/" + mxid + "/displayname",
			"/_matrix/client/v3/join/" + url.PathEscape(alias),
		}
		for _, p := range paths {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://matrix.example.org"+p, nil)
			resp, _ := rt.RoundTrip(req)

			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
		}

		return apiBuf.String()
	}

	cases := []struct {
		level  int32
		want   []string
		forbid []string
	}{
		{redactLevelOff, []string{mediaID, mxid, url.PathEscape(alias)}, nil},
		{redactLevelContent, []string{"/download/[redacted]", mxid, url.PathEscape(alias)}, []string{mediaID}},
		{redactLevelUsers, []string{"/download/[redacted]", "/profile/[redacted]/displayname", url.PathEscape(alias)}, []string{mediaID, mxid}},
		{redactLevelAll, []string{"/download/[redacted]", "/profile/[redacted]/displayname", "/join/[redacted]"}, []string{mediaID, mxid, alias, url.PathEscape(alias)}},
	}

	for _, tc := range cases {
		redactLogs.Store(tc.level)

		out := issue()
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Fatalf("level %d missing %q:\n%s", tc.level, w, out)
			}
		}

		for _, f := range tc.forbid {
			if strings.Contains(out, f) {
				t.Fatalf("level %d leaked %q:\n%s", tc.level, f, out)
			}
		}
	}

	// Transport error redaction.
	apiBuf.Reset()
	redactLogs.Store(redactLevelContent)

	errRT := withRedactLogs(newAPILogTransport(matrixRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("sensitive-upstream-error")
	}), rootAPI.WithFields(logrus.Fields{"prefix": apiLogPrefix}), nil), &redactLogs)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://matrix.example.org/_matrix/client/v3/sync", nil)

	resp, _ := errRT.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if strings.Contains(apiBuf.String(), "sensitive-upstream-error") || !strings.Contains(apiBuf.String(), "[redacted,") {
		t.Fatalf("transport error not redacted:\n%s", apiBuf.String())
	}
}

func TestRedactRoomLabelAndHandleRetry(t *testing.T) {
	var buf bytes.Buffer

	rootLogger, _ := newLoggers()
	rootLogger.SetOutput(&buf)
	rootLogger.SetLevel(logrus.WarnLevel)

	dmRoom := id.RoomID("!dm:example.org")
	namedRoom := id.RoomID("!proj:example.org")

	c := &Client{
		rootLogger: rootLogger,
		logger:     rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
		channels: map[id.RoomID]*Channel{
			dmRoom:    {ID: dmRoom, Name: "Alice Peer"},
			namedRoom: {ID: namedRoom, Name: "project-phoenix"},
		},
		dmChannels: map[id.RoomID][]id.UserID{
			dmRoom: {"@alice:example.org"},
		},
	}

	// "content": both DM and named room labels retained.
	c.SetRedactMessageLogs("content")

	if got := c.redactRoomLabel(namedRoom); !strings.Contains(got, "project-phoenix") {
		t.Fatalf("content level should retain named room, got %q", got)
	}

	// "users": DM label redacted, named non-DM room preserved.
	c.SetRedactMessageLogs("users")

	if got := c.redactRoomLabel(dmRoom); got != redactedMarker {
		t.Fatalf("users level should redact DM label, got %q", got)
	}

	if got := c.redactRoomLabel(namedRoom); !strings.Contains(got, "project-phoenix") {
		t.Fatalf("users level should retain named room, got %q", got)
	}

	// "all": named room redacted too.
	c.SetRedactMessageLogs("all")

	if got := c.redactRoomLabel(namedRoom); got != redactedMarker {
		t.Fatalf("all level should redact named room, got %q", got)
	}

	// HandleRetry redacts error details at >= content.
	c.SetRedactMessageLogs("content")

	_, _ = c.HandleRetry(t.Context(), "Upload", errors.New("POST /upload?filename=confidential.pdf: timeout"), 0, 1)

	if strings.Contains(buf.String(), "confidential.pdf") || !strings.Contains(buf.String(), "[redacted,") {
		t.Fatalf("HandleRetry leaked filename in error: %q", buf.String())
	}
}

type matrixRoundTripFunc func(*http.Request) (*http.Response, error)

func (f matrixRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMatrixSanitizeRequestErrorExpandedPathsAndNilLogger(t *testing.T) {
	// mautrix.HTTPError wrapping *url.Error must keep HTTPError type and context.
	rawURL := "https://" + "alice:tokval" + "@matrix.example.org/_matrix/client/v3/sync?since=tok#frag"
	innerURL := &url.Error{Op: "Get", URL: rawURL, Err: errors.New("eof")}
	httpErr := mautrix.HTTPError{
		Message:      "request error",
		WrappedError: innerURL,
	}

	sanitized := sanitizeRequestError(httpErr)
	if !strings.Contains(sanitized.Error(), "request error") {
		t.Fatalf("mautrix.HTTPError wrapper lost: %s", sanitized.Error())
	}

	if strings.Contains(sanitized.Error(), "tokval") || strings.Contains(sanitized.Error(), "since=tok") || strings.Contains(sanitized.Error(), "frag") {
		t.Fatalf("mautrix.HTTPError leaked secret: %s", sanitized.Error())
	}

	_, ok := errors.AsType[mautrix.HTTPError](sanitized)
	if !ok {
		t.Fatalf("errors.AsType[mautrix.HTTPError] failed after sanitizeRequestError")
	}

	// errors.Join preserves siblings.
	joined := errors.Join(fmt.Errorf("name: %w", innerURL), errors.New("alias failed"))

	sanitizedJoined := sanitizeRequestError(joined)
	if !strings.Contains(sanitizedJoined.Error(), "alias failed") || strings.Contains(sanitizedJoined.Error(), "since=tok") {
		t.Fatalf("errors.Join sanitization failed: %s", sanitizedJoined.Error())
	}

	// Additional Matrix API paths + %2F-encoded alias.
	pathCases := []struct {
		level int32
		path  string
		want  string
	}{
		{redactLevelContent, "/_matrix/client/v1/media/thumbnail/example.org/file99", "/_matrix/client/v1/media/thumbnail/[redacted]"},
		{redactLevelContent, "/_matrix/media/v3/upload/example.org/file99", "/_matrix/media/v3/upload/[redacted]"},
		{redactLevelContent, "/_matrix/media/v3/upload", "/_matrix/media/v3/upload"},
		{redactLevelUsers, "/_matrix/client/v3/rooms/!r:ex/state/m.room.member/@alice:ex", "/_matrix/client/v3/rooms/!r:ex/state/m.room.member/[redacted]"},
		{redactLevelUsers, "/_matrix/client/v3/users/@alice:ex/status", "/_matrix/client/v3/users/[redacted]/status"},
		{redactLevelAll, "/_matrix/client/v3/directory/room/%23sec%2Fret:ex", "/_matrix/client/v3/directory/room/[redacted]"},
		{redactLevelAll, "/_matrix/client/v3/knock/%23sec:ex", "/_matrix/client/v3/knock/[redacted]"},
		{redactLevelAll, "/_matrix/client/v1/room_summary/%23sec:ex", "/_matrix/client/v1/room_summary/[redacted]"},
	}

	for _, tc := range pathCases {
		if got := redactMatrixAPIPath(tc.level, tc.path); got != tc.want {
			t.Fatalf("redactMatrixAPIPath(%d, %q) = %q, want %q", tc.level, tc.path, got, tc.want)
		}
	}

	// IsDirect flag alone (without dmChannels entry) must still redact at "users".
	directRoom := id.RoomID("!direct:example.org")
	c := &Client{
		channels: map[id.RoomID]*Channel{
			directRoom: {ID: directRoom, Name: "Bob Direct", IsDirect: true},
		},
	}
	c.SetRedactMessageLogs("users")

	if got := c.redactRoomLabel(directRoom); got != redactedMarker {
		t.Fatalf("IsDirect room leaked at users level: %q", got)
	}

	// Nil-logger apiLogTransport must never panic.
	nilRT := newAPILogTransport(matrixRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}), nil, nil)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://matrix.example.org/_matrix/client/v3/sync", nil)

	resp, rtErr := nilRT.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if rtErr != nil {
		t.Fatalf("nil-logger RoundTrip failed: %v", rtErr)
	}
}

func TestMatrixRedactionAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	_, rootAPI := newLoggers()
	rootAPI.SetOutput(io.Discard)
	rootAPI.SetLevel(logrus.ErrorLevel)

	var redactLogs atomic.Int32
	redactLogs.Store(redactLevelAll)

	okResp := &http.Response{StatusCode: http.StatusOK}
	rt := withRedactLogs(newAPILogTransport(matrixRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), rootAPI.WithFields(logrus.Fields{"prefix": apiLogPrefix}), nil), &redactLogs)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://matrix.example.org/_matrix/client/v3/profile/@alice:ex/displayname", nil)

	allocs := testing.AllocsPerRun(100, func() {
		resp, _ := rt.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
	})
	if allocs != 0 {
		t.Fatalf("disabled apiLogTransport.RoundTrip allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactMatrixAPIPath(redactLevelAll, "/_matrix/client/v3/sync")
	})
	if allocs != 0 {
		t.Fatalf("redactMatrixAPIPath(/sync) allocated %.1f times, want 0", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactPayloadBytes(98765)
	})
	if allocs > 1 {
		t.Fatalf("redactPayloadBytes allocated %.1f times, want <= 1", allocs)
	}

	allocs = testing.AllocsPerRun(100, func() {
		_ = sanitizeURLString("https://matrix.example.org/_matrix/client/v3/profile/@alice:ex?access_token=s")
	})
	if allocs != 0 {
		t.Fatalf("sanitizeURLString(@in-path+query) allocated %.1f times, want 0", allocs)
	}
}

func TestMatrixSetRedactMessageLogsConcurrent(t *testing.T) {
	rootLogger, rootAPI := newLoggers()
	rootLogger.SetOutput(io.Discard)
	rootAPI.SetOutput(io.Discard)
	rootAPI.SetLevel(logrus.WarnLevel)

	roomID := id.RoomID("!r:example.org")
	c := &Client{
		rootLogger: rootLogger,
		logger:     rootLogger.WithFields(logrus.Fields{"prefix": logPrefix}),
		channels: map[id.RoomID]*Channel{
			roomID: {ID: roomID, Name: "general"},
		},
	}

	okResp := &http.Response{StatusCode: http.StatusOK}
	rt := withRedactLogs(newAPILogTransport(matrixRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return okResp, nil
	}), rootAPI.WithFields(logrus.Fields{"prefix": apiLogPrefix}), nil), &c.redactLogs)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://matrix.example.org/_matrix/client/v3/profile/@alice:ex", nil)
	levels := []string{"off", "content", "users", "all"}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for i := range 100 {
				c.SetRedactMessageLogs(levels[(id+i)%len(levels)])

				resp, _ := rt.RoundTrip(req)
				if resp != nil && resp.Body != nil {
					resp.Body.Close()
				}

				_ = c.redactRoomLabel(roomID)
			}
		}(g)
	}

	wg.Wait()
}
