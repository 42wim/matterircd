package irckit

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
	"github.com/spf13/pflag"
)

const (
	benchHost        = "bench.local"
	benchSender      = "benchsender"
	benchChannelText = "Hello from a busy channel with a thousand ghost users!"
)

type benchBridge struct {
	replayTestBridge
}

func (b *benchBridge) MsgChannel(_ context.Context, _, _ string) (string, error) {
	return "msg-1", nil
}

func newBenchServerAndChannel(b *testing.B, numGhosts int) (Server, *channel, *User) {
	b.Helper()

	prevLogger := logger

	l := logrus.New()
	l.SetOutput(io.Discard)
	SetLogger(logrus.NewEntry(l))
	b.Cleanup(func() {
		SetLogger(prevLogger)
	})

	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(""), 0o600)
	if err != nil {
		b.Fatal(err)
	}

	cfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	srv := NewServer(benchHost)
	br := &benchBridge{replayTestBridge: replayTestBridge{protocol: serviceMattermost, cfg: cfg}}

	realUser := NewUserBridge(nopNetConn{}, srv, cfg, nil)
	realUser.User = "realuser"
	realUser.Nick = "realuser"
	realUser.Me = true
	realUser.br = br
	realUser.loginReady.Store(true)

	ch, ok := srv.Channel("ch-bench").(*channel)
	if !ok {
		b.Fatal("expected *channel")
	}

	_ = ch.Join(realUser)

	ghosts := make([]*User, numGhosts)
	for i := range numGhosts {
		id := fmt.Sprintf("ghost-%04d", i)
		ghosts[i] = &User{
			UserInfo: &bridge.UserInfo{
				User:  id,
				Nick:  id,
				Host:  benchHost,
				Ghost: true,
			},
			channels: map[Channel]struct{}{},
		}
	}

	_ = ch.BatchJoin(ghosts)

	return srv, ch, realUser
}

func BenchmarkChannelSpoofManyGhosts(b *testing.B) {
	_, ch, _ := newBenchServerAndChannel(b, 1000)
	prefix := &irc.Prefix{Name: benchSender, User: benchSender, Host: benchHost}
	text := benchChannelText

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = ch.spoofWithPrefixTime(prefix, text, irc.PRIVMSG, "", 400)
	}
}

func BenchmarkChannelSpoofManyGhostsWithTimeTag(b *testing.B) {
	_, ch, _ := newBenchServerAndChannel(b, 1000)
	prefix := &irc.Prefix{Name: benchSender, User: benchSender, Host: benchHost}
	text := benchChannelText
	timeTag := "@time=2026-12-03T00:00:00.000Z"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = ch.spoofWithPrefixTime(prefix, text, irc.PRIVMSG, timeTag, 400)
	}
}

func BenchmarkChannelSpoofManyGhostsWithServerTimeEnabled(b *testing.B) {
	_, ch, realUser := newBenchServerAndChannel(b, 1000)
	realUser.cfg.Current().ServerTime = true

	realUser.capsMu.Lock()
	if realUser.Caps == nil {
		realUser.Caps = make(map[string]bool)
	}

	realUser.Caps["server-time"] = true
	realUser.capsMu.Unlock()

	if !realUser.HasCapability("server-time") {
		b.Fatal("expected server-time capability to be enabled")
	}

	prefix := &irc.Prefix{Name: benchSender, User: benchSender, Host: benchHost}
	text := benchChannelText
	timeTag := "@time=2026-12-03T00:00:00.000Z"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = ch.spoofWithPrefixTime(prefix, text, irc.PRIVMSG, timeTag, 400)
	}
}

func BenchmarkCmdPrivMsgPlain(b *testing.B) {
	srv, ch, u := newBenchServerAndChannel(b, 100)
	chName := ch.String()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		msg := &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{chName},
			Trailing: "Hey everyone, looks good to merge once CI is green.",
		}
		_ = CmdPrivMsg(srv, u, msg)
	}
}

func BenchmarkCmdPrivMsgFormatted(b *testing.B) {
	srv, ch, u := newBenchServerAndChannel(b, 100)
	chName := ch.String()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		msg := &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{chName},
			Trailing: "Check \x02bold\x02, \x1ditalic\x1d, \x1estrike\x1e, and \x0310color\x03!",
		}
		_ = CmdPrivMsg(srv, u, msg)
	}
}

func BenchmarkServerHasUserManyGhosts(b *testing.B) {
	srv := NewServer(benchHost)

	ghosts := make([]*User, 1000)
	for i := range ghosts {
		ghosts[i] = &User{
			UserInfo: &bridge.UserInfo{
				User:  fmt.Sprintf("uid-%04d", i),
				Nick:  fmt.Sprintf("ghost-%04d", i),
				Host:  benchHost,
				Ghost: true,
			},
			channels: map[Channel]struct{}{},
		}
	}

	srv.BatchAdd(ghosts)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, ok := srv.HasUser("ghost-0500"); !ok {
			b.Fatal("expected ghost-0500 to be found")
		}
	}
}

func BenchmarkBeginEndChannelDispatch(b *testing.B) {
	_, _, u := newBenchServerAndChannel(b, 10)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		u.pendingReplayMu.Lock()
		tok := u.beginChannelDispatchLocked("ch-bench")
		u.pendingReplayMu.Unlock()

		u.endChannelDispatch(tok)
	}
}

func BenchmarkIsBareQuoteRefReply(b *testing.B) {
	msg := "@@abcdefghijklmnopqrstuvwxyz Hey everyone, looks good to merge once CI is green and tests pass."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if isBareQuoteRef(msg) {
			b.Fatal("expected non-bare quote ref")
		}
	}
}

func BenchmarkChannelID(b *testing.B) {
	_, ch, _ := newBenchServerAndChannel(b, 10)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if ch.ID() == "" {
			b.Fatal("expected non-empty channel ID")
		}
	}
}

func BenchmarkServerPrefix(b *testing.B) {
	srv := NewServer(benchHost)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if srv.Prefix() == nil {
			b.Fatal("expected prefix")
		}
	}
}

func BenchmarkParseCommandStringLong(b *testing.B) {
	line := `login mattermost.example.com teamname alice "very-long-session-cookie-value-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		args, err := parseCommandString(line)
		if err != nil || len(args) != 5 {
			b.Fatal("unexpected parse result")
		}
	}
}

func BenchmarkSanitizeIRCTrailingPlain(b *testing.B) {
	s := "Regular IRC trailing message without CR, LF, or NUL bytes."

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if sanitizeIRCTrailing(s) == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkChannelSpoofMultilineServerTime(b *testing.B) {
	_, ch, realUser := newBenchServerAndChannel(b, 100)
	realUser.cfg.Current().ServerTime = true

	realUser.capsMu.Lock()
	if realUser.Caps == nil {
		realUser.Caps = make(map[string]bool)
	}

	realUser.Caps["server-time"] = true
	realUser.capsMu.Unlock()

	prefix := &irc.Prefix{Name: benchSender, User: benchSender, Host: benchHost}
	timeTag := "@time=2026-12-03T00:00:00.000Z"
	lines := []string{
		"| package main",
		"| import \"fmt\"",
		"| func main() {",
		"|     for i := range 10 {",
		"|         fmt.Println(i)",
		"|     }",
		"| }",
		"| // done",
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = spoofChannelLinesWithPrefixTime(ch, prefix, lines, irc.PRIVMSG, timeTag)
	}
}

type benchLegacyChannelUsersBridge struct {
	replayTestBridge

	memberIDs []string
}

func (b *benchLegacyChannelUsersBridge) GetChannelUsers(_ context.Context, _ string) ([]*bridge.UserInfo, error) {
	users := make([]*bridge.UserInfo, 0, len(b.memberIDs))
	for _, id := range b.memberIDs {
		users = append(users, &bridge.UserInfo{
			User:     id,
			Nick:     id,
			Username: id,
			Host:     benchHost,
			Real:     "First Last",
			Roles:    "system_user",
		})
	}

	return users, nil
}

type benchUserIDsChannelBridge struct {
	replayTestBridge

	memberIDs []string
}

func (b *benchUserIDsChannelBridge) GetChannelUserIDs(_ context.Context, _ string) ([]string, error) {
	return b.memberIDs, nil
}

func setupSyncChannelBench(b *testing.B, numGhosts int, useIDs bool) (*User, bridge.Bridger) {
	b.Helper()

	srv, _, realUser := newBenchServerAndChannel(b, 0)

	memberIDs := make([]string, numGhosts)
	ghosts := make([]*User, numGhosts)

	for i := range numGhosts {
		id := fmt.Sprintf("u%025d", i)
		memberIDs[i] = id
		ghosts[i] = &User{
			UserInfo: &bridge.UserInfo{
				User:  id,
				Nick:  fmt.Sprintf("user%03d", i),
				Host:  benchHost,
				Ghost: true,
			},
			channels: map[Channel]struct{}{},
		}
	}

	srv.BatchAdd(ghosts)

	var br bridge.Bridger
	if useIDs {
		br = &benchUserIDsChannelBridge{
			replayTestBridge: replayTestBridge{protocol: serviceMattermost, cfg: realUser.cfg},
			memberIDs:        memberIDs,
		}
	} else {
		br = &benchLegacyChannelUsersBridge{
			replayTestBridge: replayTestBridge{protocol: serviceMattermost, cfg: realUser.cfg},
			memberIDs:        memberIDs,
		}
	}

	realUser.br = br

	return realUser, br
}

func BenchmarkSyncChannelForKnownGhosts500Legacy(b *testing.B) {
	u, br := setupSyncChannelBench(b, 500, false)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		err := u.syncChannelFor(ctx, br, "ch-bench", "#bench")
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSyncChannelForKnownGhosts500UserIDs(b *testing.B) {
	u, br := setupSyncChannelBench(b, 500, true)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		err := u.syncChannelFor(ctx, br, "ch-bench", "#bench")
		if err != nil {
			b.Fatal(err)
		}
	}
}
