package irckit

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

type redactTestBridge struct {
	replayTestBridge

	lastDMText string
	pingErr    error
	joinErr    error
}

func (b *redactTestBridge) Ping(_ context.Context, _ ...string) error { return b.pingErr }

func (b *redactTestBridge) Join(_ context.Context, _ string) (string, string, error) {
	return "", "", b.joinErr
}

func (b *redactTestBridge) MsgUser(_ context.Context, _, text string) (string, error) {
	b.lastDMText = text

	return "dm-msg-1", nil
}

func (b *redactTestBridge) GetChannelID(_ context.Context, _, _ string) string { return "dm-ch-1" }
func (b *redactTestBridge) GetDMChannelID(_ context.Context, _ string) string  { return "dm-ch-1" }
func (b *redactTestBridge) Topic(_ context.Context, _ string) string           { return "" }
func (b *redactTestBridge) StatusUser(_ context.Context, _ string) (string, error) {
	return "online", nil
}
func (b *redactTestBridge) IsOnline(_ string) bool                       { return true }
func (b *redactTestBridge) GetPostSizeLimit() int                        { return 4000 }
func (b *redactTestBridge) UpdateLastViewed(_ context.Context, _ string) {}

type seqDecodeConn struct {
	idx  int
	msgs []*irc.Message
}

func (c *seqDecodeConn) Encode(_ *irc.Message) error        { return nil }
func (c *seqDecodeConn) Close() error                       { return nil }
func (c *seqDecodeConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *seqDecodeConn) LocalAddr() net.Addr                { return nil }
func (c *seqDecodeConn) RemoteAddr() net.Addr               { return nil }
func (c *seqDecodeConn) ResolveHost() string                { return "localhost" }

func (c *seqDecodeConn) Decode() (*irc.Message, error) {
	if c.idx < len(c.msgs) {
		m := c.msgs[c.idx]
		c.idx++

		return m, nil
	}

	return nil, io.EOF
}

type errDecodeConn struct {
	step int
	msg  *irc.Message
	err  error
}

func (c *errDecodeConn) Encode(_ *irc.Message) error        { return nil }
func (c *errDecodeConn) Close() error                       { return nil }
func (c *errDecodeConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *errDecodeConn) LocalAddr() net.Addr                { return nil }
func (c *errDecodeConn) RemoteAddr() net.Addr               { return nil }
func (c *errDecodeConn) ResolveHost() string                { return "localhost" }

func (c *errDecodeConn) Decode() (*irc.Message, error) {
	c.step++
	if c.step == 1 {
		return c.msg, c.err
	}

	return nil, io.EOF
}

func TestRedactOutboundWireMessages(t *testing.T) {
	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch-1", Name: "secret-proj"}},
	}
	u, rc := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\nServerTime = true\n", br)
	u.setBridgeLocked(br)

	logBuf := setupTraceLogBuffer(t)

	cases := []struct {
		name           string
		msg            *irc.Message
		wireContains   string
		logMustContain []string
		logMustNotHave []string
	}{
		{
			name: "channel PRIVMSG redacted in log but preserved on wire",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.PRIVMSG,
				Params:   []string{"#secret-proj"},
				Trailing: "confidential Q4 merger numbers",
			},
			wireContains:   "confidential Q4 merger numbers",
			logMustContain: []string{":alice!u-alice@chat.example PRIVMSG #secret-proj :[redacted, 30B]"},
			logMustNotHave: []string{"confidential", "merger"},
		},
		{
			name: "IRCv3 server-time tagged PRIVMSG redacted while preserving tag and prefix",
			msg: &irc.Message{
				Command:  "@time=2026-06-01T12:00:00.000Z :alice!u-alice@chat.example PRIVMSG",
				Params:   []string{"#secret-proj"},
				Trailing: "tagged secret payload",
			},
			wireContains:   "tagged secret payload",
			logMustContain: []string{"@time=2026-06-01T12:00:00.000Z :alice!u-alice@chat.example PRIVMSG #secret-proj :[redacted, 21B]"},
			logMustNotHave: []string{"tagged secret payload"},
		},
		{
			name: "service-bot PRIVMSG (AI summary / search output) redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "mattermost", User: "mattermost", Host: serviceName},
				Command:  irc.PRIVMSG,
				Params:   []string{"me"},
				Trailing: "Summary: CEO discussed layoff plans",
			},
			wireContains:   "Summary: CEO discussed layoff plans",
			logMustContain: []string{"PRIVMSG me :[redacted, 35B]"},
			logMustNotHave: []string{"CEO", "layoff"},
		},
		{
			name: "service-bot credential PRIVMSG still uses credential redaction",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "signal", User: "signal", Host: serviceName},
				Command:  irc.PRIVMSG,
				Params:   []string{"me"},
				Trailing: "Signal device linked. Save this login password: super-secret-pass",
			},
			wireContains:   "super-secret-pass",
			logMustContain: []string{"-> PRIVMSG signal [credentials redacted]"},
			logMustNotHave: []string{"super-secret-pass"},
		},
		{
			name: "ghost NOTICE (@channel mention / m.notice) redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "bob", User: "u-bob", Host: "chat.example"},
				Command:  irc.NOTICE,
				Params:   []string{"#secret-proj"},
				Trailing: "@channel production DB password rotated",
			},
			wireContains:   "production DB password rotated",
			logMustContain: []string{"NOTICE #secret-proj :[redacted, 39B]"},
			logMustNotHave: []string{"production DB password"},
		},
		{
			name: "remote user literally named system sending NOTICE is redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: systemUser, User: "u-real-sys", Host: "chat.example"},
				Command:  irc.NOTICE,
				Params:   []string{"#secret-proj"},
				Trailing: "private notice from remote user named system",
			},
			wireContains:   "private notice from remote user named system",
			logMustContain: []string{"NOTICE #secret-proj :[redacted, 44B]"},
			logMustNotHave: []string{"private notice from remote user"},
		},
		{
			name: "username-only remote sender with empty ident and host sending NOTICE is redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "alice"},
				Command:  irc.NOTICE,
				Params:   []string{"#secret-proj"},
				Trailing: "private notice from username-only rocketchat sender",
			},
			wireContains:   "private notice from username-only rocketchat sender",
			logMustContain: []string{"NOTICE #secret-proj :[redacted, 51B]"},
			logMustNotHave: []string{"private notice from username-only"},
		},
		{
			name: "username-only remote sender named Rocket.Chat targeting channel is redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"#secret-proj"},
				Trailing: "spoofed protocol name channel notice",
			},
			wireContains:   "spoofed protocol name channel notice",
			logMustContain: []string{"NOTICE #secret-proj :[redacted, 36B]"},
			logMustNotHave: []string{"spoofed protocol name"},
		},
		{
			name: "protocol server NOTICE targeting global * preserved intact",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Reconnected to Rocket.Chat",
			},
			wireContains:   "Reconnected to Rocket.Chat",
			logMustContain: []string{"*** Reconnected to Rocket.Chat"},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "SESSION EXPIRED notice preserves transition and uptime while redacting error reason",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** \x02\x0304SESSION EXPIRED\x03\x02: Disconnected from Rocket.Chat (HTTP 401 https://secret.internal/api?token=abc) — please re-authenticate (up 2h5m)",
			},
			wireContains:   "https://secret.internal/api?token=abc",
			logMustContain: []string{"Disconnected from Rocket.Chat ([redacted, 46B]) — please re-authenticate (up 2h5m)"},
			logMustNotHave: []string{"secret.internal", "token=abc"},
		},
		{
			name: "SESSION EXPIRED notice without reason preserved intact",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** \x02\x0304SESSION EXPIRED\x03\x02: Disconnected from Rocket.Chat — please re-authenticate (up 2h5m)",
			},
			wireContains:   "Disconnected from Rocket.Chat — please re-authenticate (up 2h5m)",
			logMustContain: []string{"Disconnected from Rocket.Chat — please re-authenticate (up 2h5m)"},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "Disconnected notice fallback conservatively redacts untrusted parenthesized detail containing '; up '",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Disconnected from Rocket.Chat (ws error https://secret.internal/ws; up 2h5m), reconnecting...",
			},
			wireContains:   "https://secret.internal/ws",
			logMustContain: []string{"*** Disconnected from Rocket.Chat ([redacted, 44B]), reconnecting..."},
			logMustNotHave: []string{"secret.internal"},
		},
		{
			name: "Disconnected notice redacts reason even when starting with up",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Disconnected from Rocket.Chat (up stream failed https://secret), reconnecting...",
			},
			wireContains:   "https://secret",
			logMustContain: []string{"*** Disconnected from Rocket.Chat ([redacted, 31B]), reconnecting..."},
			logMustNotHave: []string{"https://secret"},
		},
		{
			name: "Disconnected notice with uptime only preserved intact",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Disconnected from Rocket.Chat (up 2h5m), reconnecting...",
			},
			wireContains:   "Disconnected from Rocket.Chat (up 2h5m), reconnecting...",
			logMustContain: []string{"*** Disconnected from Rocket.Chat (up 2h5m), reconnecting..."},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "Disconnected notice embedding Remote status marker still redacts disconnect reason",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Disconnected from Rocket.Chat (HTTP 401 token=SECRET Remote status: away), reconnecting...",
			},
			wireContains:   "token=SECRET",
			logMustContain: []string{"*** Disconnected from Rocket.Chat ([redacted, 41B]), reconnecting..."},
			logMustNotHave: []string{"token=SECRET", "Remote status: away"},
		},
		{
			name: "Disconnected notice with backend '; up ' token suffix redacts entire detail",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Disconnected from Rocket.Chat (HTTP 401; up token=SECRET), reconnecting...",
			},
			wireContains:   "token=SECRET",
			logMustContain: []string{"*** Disconnected from Rocket.Chat ([redacted, 25B]), reconnecting..."},
			logMustNotHave: []string{"token=SECRET", "HTTP 401"},
		},
		{
			name: "Disconnected notice with backend bare digits after '; up ' redacts entire detail",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Disconnected from Rocket.Chat (HTTP 401; up 123456), reconnecting...",
			},
			wireContains:   "123456",
			logMustContain: []string{"*** Disconnected from Rocket.Chat ([redacted, 19B]), reconnecting..."},
			logMustNotHave: []string{"123456", "HTTP 401"},
		},
		{
			name: "Disconnected notice with bare digits after 'up ' is redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Disconnected from Rocket.Chat (up 123456), reconnecting...",
			},
			wireContains:   "123456",
			logMustContain: []string{"*** Disconnected from Rocket.Chat ([redacted, 9B]), reconnecting..."},
			logMustNotHave: []string{"123456"},
		},
		{
			name: "SESSION EXPIRED notice embedding delimiter inside backend reason splits at final delimiter",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "Rocket.Chat"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** \x02\x0304SESSION EXPIRED\x03\x02: Disconnected from Rocket.Chat (HTTP 401 — please re-authenticate token=SECRET) — please re-authenticate (up 2h5m)",
			},
			wireContains:   "token=SECRET",
			logMustContain: []string{"Disconnected from Rocket.Chat ([redacted, 48B]) — please re-authenticate (up 2h5m)"},
			logMustNotHave: []string{"token=SECRET", "HTTP 401"},
		},
		{
			name: "remote user on host literally named service sending NOTICE is redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "alice", User: "alice", Host: serviceName},
				Command:  irc.NOTICE,
				Params:   []string{"#secret-proj"},
				Trailing: "private notice from matrix host named service",
			},
			wireContains:   "private notice from matrix host named service",
			logMustContain: []string{"NOTICE #secret-proj :[redacted, 45B]"},
			logMustNotHave: []string{"private notice from matrix"},
		},
		{
			name: "genuine service-bot NOTICE preserved intact",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "mattermost", User: "mattermost", Host: serviceName},
				Command:  irc.NOTICE,
				Params:   []string{"me"},
				Trailing: "Login OK",
			},
			wireContains:   "Login OK",
			logMustContain: []string{"NOTICE me :Login OK"},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "operational server CTCP PING NOTICE reply intentionally preserved",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.NOTICE,
				Params:   []string{"me"},
				Trailing: "\x01PING 1700000000\x01",
			},
			wireContains:   "\x01PING 1700000000\x01",
			logMustContain: []string{"PING 1700000000"},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "operational server NOTICE preserved intact",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Reconnected to Mattermost (was offline for 12s)",
			},
			wireContains:   "Reconnected to Mattermost",
			logMustContain: []string{"*** Reconnected to Mattermost (was offline for 12s)"},
		},
		{
			name: "Remote status server NOTICE without custom text preserved",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Remote status: \x02\x0303online\x03\x02",
			},
			wireContains:   "Remote status:",
			logMustContain: []string{"Remote status:"},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "Remote status server NOTICE with online custom text preserves base status and redacts note",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Remote status: \x02\x0303online\x03\x02: At oncology appointment",
			},
			wireContains:   "At oncology appointment",
			logMustContain: []string{"*** Remote status: online: [redacted, 23B]"},
			logMustNotHave: []string{"oncology", "appointment"},
		},
		{
			name: "Remote status server NOTICE with online local-time custom text redacts suffix",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Remote status: \x02\x0303online\x03\x02 (local time: 14:30): Merger call",
			},
			wireContains:   "Merger call",
			logMustContain: []string{"*** Remote status: online: [redacted, 32B]"},
			logMustNotHave: []string{"Merger call"},
		},
		{
			name: "Remote status server NOTICE with active custom text redacts note",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Remote status: active: Secret board review",
			},
			wireContains:   "Secret board review",
			logMustContain: []string{"*** Remote status: active: [redacted, 19B]"},
			logMustNotHave: []string{"Secret board review"},
		},
		{
			name: "Remote status server NOTICE with away custom text preserves base status and redacts note",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.NOTICE,
				Params:   []string{"*"},
				Trailing: "*** Remote status: \x02\x0353away\x03\x02: At oncology appointment",
			},
			wireContains:   "At oncology appointment",
			logMustContain: []string{"*** Remote status: away: [redacted, 23B]"},
			logMustNotHave: []string{"oncology", "appointment"},
		},
		{
			name: "TOPIC redacts channel topic",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.TOPIC,
				Params:   []string{"#secret-proj"},
				Trailing: "Updated secret roadmap",
			},
			wireContains:   "Updated secret roadmap",
			logMustContain: []string{"TOPIC #secret-proj :[redacted, 22B]"},
			logMustNotHave: []string{"secret roadmap"},
		},
		{
			name: "RPL_TOPIC (332) redacts topic",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.RPL_TOPIC,
				Params:   []string{"me", "#secret-proj"},
				Trailing: "Acquisition codename: Phoenix",
			},
			wireContains:   "Acquisition codename: Phoenix",
			logMustContain: []string{"332 me #secret-proj :[redacted, 29B]"},
			logMustNotHave: []string{"Acquisition", "Phoenix"},
		},
		{
			name: "RPL_LIST (322) redacts channel topic",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.RPL_LIST,
				Params:   []string{"me", "#secret-proj", "0"},
				Trailing: "Board meeting notes URL",
			},
			wireContains:   "Board meeting notes URL",
			logMustContain: []string{"322 me #secret-proj 0 :[redacted, 23B]"},
			logMustNotHave: []string{"Board meeting"},
		},
		{
			name: "RPL_AWAY (301) redacts custom away note",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.RPL_AWAY,
				Params:   []string{"me", "alice"},
				Trailing: "away: medical leave until Friday",
			},
			wireContains:   "medical leave until Friday",
			logMustContain: []string{"301 me alice :[redacted, 32B]"},
			logMustNotHave: []string{"medical leave"},
		},
		{
			name: "RPL_WHOISUSER (311) redacts real name",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.RPL_WHOISUSER,
				Params:   []string{"me", "alice", "u-alice", "chat.example", "*"},
				Trailing: "Alice Confidential Name",
			},
			wireContains:   "Alice Confidential Name",
			logMustContain: []string{"311 me alice u-alice chat.example * :[redacted, 23B]"},
			logMustNotHave: []string{"Confidential Name"},
		},
		{
			name: "RPL_WHOREPLY (352) redacts real name while preserving hop count",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.RPL_WHOREPLY,
				Params:   []string{"me", "#secret-proj", "u-alice", "chat.example", "matterircd", "alice", "H"},
				Trailing: "0 Alice Private Name",
			},
			wireContains:   "0 Alice Private Name",
			logMustContain: []string{"352 me #secret-proj u-alice chat.example matterircd alice H :0 [redacted, 18B]"},
			logMustNotHave: []string{"Alice Private Name"},
		},
		{
			name: "RPL_WHOREPLY (352) with empty real name untouched",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.RPL_WHOREPLY,
				Params:   []string{"me", "#secret-proj", "u-alice", "chat.example", "matterircd", "alice", "H"},
				Trailing: "0 ",
			},
			wireContains:   ":0",
			logMustContain: []string{"352 me #secret-proj u-alice chat.example matterircd alice H :0"},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "RPL_WHOISSPECIAL (320) redacts PII with label and custom status, preserves secure: verified",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  RPL_WHOISSPECIAL,
				Params:   []string{"me", "alice"},
				Trailing: "email: alice.private@corp.example",
			},
			wireContains:   "alice.private@corp.example",
			logMustContain: []string{"320 me alice :email: [redacted, 26B]"},
			logMustNotHave: []string{"alice.private@corp.example"},
		},
		{
			name: "RPL_WHOISSPECIAL (320) keeps secure: verified intact",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  RPL_WHOISSPECIAL,
				Params:   []string{"me", "alice"},
				Trailing: "secure: verified",
			},
			wireContains:   "secure: verified",
			logMustContain: []string{"320 me alice :secure: verified"},
			logMustNotHave: []string{"[redacted"},
		},
		{
			name: "RPL_WHOISSPECIAL (320) redacts online custom status",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  RPL_WHOISSPECIAL,
				Params:   []string{"me", "alice"},
				Trailing: "online: Interviewing candidate Jane Doe",
			},
			wireContains:   "Interviewing candidate Jane Doe",
			logMustContain: []string{"320 me alice :[redacted, 39B]"},
			logMustNotHave: []string{"Interviewing", "Jane Doe"},
		},
		{
			name: "PART reason redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.PART,
				Params:   []string{"#secret-proj"},
				Trailing: "leaving after incident review",
			},
			wireContains:   "leaving after incident review",
			logMustContain: []string{"PART #secret-proj :[redacted, 29B]"},
			logMustNotHave: []string{"incident review"},
		},
		{
			name: "QUIT reason redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.QUIT,
				Trailing: "private medical emergency",
			},
			wireContains:   "private medical emergency",
			logMustContain: []string{"QUIT :[redacted, 25B]"},
			logMustNotHave: []string{"medical emergency"},
		},
		{
			name: "KICK reason redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.KICK,
				Params:   []string{"#secret-proj", "bob"},
				Trailing: "shared confidential credentials",
			},
			wireContains:   "shared confidential credentials",
			logMustContain: []string{"KICK #secret-proj bob :[redacted, 31B]"},
			logMustNotHave: []string{"confidential credentials"},
		},
		{
			name: "ERR_CHANOPRIVSNEEDED (482) redacts topic backend error text",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CHANOPRIVSNEEDED,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `Rocket.Chat HTTP 400: rejected topic "secret merger plan"`,
			},
			wireContains:   "secret merger plan",
			logMustContain: []string{"482 me #secret-proj :[redacted, 57B]"},
			logMustNotHave: []string{"secret merger plan", "Rocket.Chat HTTP 400"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts embedded msg snippet and backend cause even with quotes",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `msg "he said \"launch now\"!" could not be sent: msteamsclient: HTTP 400: {"body":"launch now"}`,
			},
			wireContains:   `launch now`,
			logMustContain: []string{"404 me #secret-proj :msg [redacted, 23B] could not be sent: [redacted, 46B]"},
			logMustNotHave: []string{"launch now", "msteamsclient"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts failed edit snippet and backend cause",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `msg "revised acquisition offer" could not be modified: HTTP 403 echoing acquisition offer`,
			},
			wireContains:   "revised acquisition offer",
			logMustContain: []string{"404 me #secret-proj :msg [redacted, 25B] could not be modified: [redacted, 34B]"},
			logMustNotHave: []string{"acquisition offer", "HTTP 403"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts failed edit snippet and preserves static local cause",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `msg "revised acquisition offer" could not be modified: no previous message found to modify`,
			},
			wireContains:   "revised acquisition offer",
			logMustContain: []string{"404 me #secret-proj :msg [redacted, 25B] could not be modified: no previous message found to modify"},
			logMustNotHave: []string{"acquisition offer"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts delete, thread-reply, and quote backend errors",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `could not delete message: HTTP 500 {"text":"secret deleted body"}`,
			},
			wireContains:   "secret deleted body",
			logMustContain: []string{"404 me #secret-proj :could not delete message: [redacted, 39B]"},
			logMustNotHave: []string{"secret deleted body"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts thread reply parenthesized fallback containing colon",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `could not reply to thread @@abc (rocketchat REST 400 (private-code): rejected), sending as regular message`,
			},
			wireContains:   "private-code",
			logMustContain: []string{"404 me #secret-proj :could not reply to thread @@abc ([redacted, 44B]), sending as regular message"},
			logMustNotHave: []string{"private-code", "rocketchat REST 400", "rejected"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts colon-delimited thread reply backend error",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `could not reply to thread @@abc: HTTP 400 secret body`,
			},
			wireContains:   "HTTP 400 secret body",
			logMustContain: []string{"404 me #secret-proj :could not reply to thread @@abc: [redacted, 20B]"},
			logMustNotHave: []string{"secret body"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts quote post backend error",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `could not quote post @@abc: HTTP 404 secret body`,
			},
			wireContains:   "HTTP 404 secret body",
			logMustContain: []string{"404 me #secret-proj :could not quote post @@abc: [redacted, 20B]"},
			logMustNotHave: []string{"secret body"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts failed reaction emoji and remote cause",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: "reaction: project-phoenix-launch could not be added: server error",
			},
			wireContains:   "project-phoenix-launch",
			logMustContain: []string{"404 me #secret-proj :reaction: [redacted, 22B] could not be added: [redacted, 12B]"},
			logMustNotHave: []string{"project-phoenix-launch", "server error"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts msteamsclient wrapped reaction add error",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `reaction: wave could not be added: msteamsclient: add reaction "secret-teams-key" on 12345: HTTP 400`,
			},
			wireContains:   "secret-teams-key",
			logMustContain: []string{"404 me #secret-proj :reaction: [redacted, 4B] could not be added: [redacted, 65B]"},
			logMustNotHave: []string{"wave", "secret-teams-key"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts msteamsclient wrapped reaction remove error",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `reaction: wave could not be removed: msteamsclient: remove reaction "secret-teams-key" on 12345: HTTP 400`,
			},
			wireContains:   "secret-teams-key",
			logMustContain: []string{"404 me #secret-proj :reaction: [redacted, 4B] could not be removed: [redacted, 68B]"},
			logMustNotHave: []string{"wave", "secret-teams-key"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts failed reaction removal emoji and preserves cause",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: "reaction: secret-flag could not be removed: no previous received message found",
			},
			wireContains:   "secret-flag",
			logMustContain: []string{"404 me #secret-proj :reaction: [redacted, 11B] could not be removed: no previous received message found"},
			logMustNotHave: []string{"secret-flag"},
		},
		{
			name: "synthetic system service NOTICE (Slackbot/webhook) redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: systemUser, User: systemUser, Host: serviceName},
				Command:  irc.NOTICE,
				Params:   []string{"#secret-proj"},
				Trailing: "\x1d@channel webhook secret alert\x1d",
			},
			wireContains:   "webhook secret alert",
			logMustContain: []string{"NOTICE #secret-proj :[redacted, 31B]"},
			logMustNotHave: []string{"webhook secret alert"},
		},
		{
			name: "synthetic system bare prefix NOTICE redacted",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: systemUser},
				Command:  irc.NOTICE,
				Params:   []string{"#secret-proj"},
				Trailing: "\x1d@here unattributed bot secret\x1d",
			},
			wireContains:   "unattributed bot secret",
			logMustContain: []string{"NOTICE #secret-proj :[redacted, 31B]"},
			logMustNotHave: []string{"unattributed bot secret"},
		},
		{
			name: "ERR_CANNOTSENDTOCHAN (404) redacts failed edit snippet containing sent-suffix",
			msg: &irc.Message{
				Prefix:   &irc.Prefix{Name: "matterircd"},
				Command:  irc.ERR_CANNOTSENDTOCHAN,
				Params:   []string{"me", "#secret-proj"},
				Trailing: `msg "a" could not be sent: SECRET" could not be modified: permission denied`,
			},
			wireContains:   "SECRET",
			logMustContain: []string{"404 me #secret-proj :msg [redacted, 28B] could not be modified: [redacted, 17B]"},
			logMustNotHave: []string{"SECRET", "permission denied"},
		},
		{
			name: "JOIN metadata preserved untouched",
			msg: &irc.Message{
				Prefix:  &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command: irc.JOIN,
				Params:  []string{"#secret-proj"},
			},
			wireContains:   "JOIN #secret-proj",
			logMustContain: []string{"JOIN #secret-proj"},
			logMustNotHave: []string{"[redacted"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()

			_ = rc.take()

			err := u.Encode(tc.msg)
			if err != nil {
				t.Fatal(err)
			}

			wire := rc.take()
			assert.Contains(t, wire, tc.wireContains)

			logged := logBuf.String()
			for _, want := range tc.logMustContain {
				assert.Contains(t, logged, want)
			}

			for _, forbid := range tc.logMustNotHave {
				assert.NotContains(t, logged, forbid)
			}
		})
	}
}

func TestRedactInboundWireMessages(t *testing.T) {
	uNoRedact, _ := newRecordingTestUserBridge(t, "debug = true\nRedactMessageLogs = \"off\"\n", &replayTestBridge{protocol: serviceMattermost})
	uNoRedact.setBridgeLocked(nil)
	uNoRedact.createLoginServices()

	uRedact, _ := newRecordingTestUserBridge(t, "debug = true\nRedactMessageLogs = \"content\"\n", &replayTestBridge{protocol: serviceMattermost})
	uRedact.setBridgeLocked(nil)
	uRedact.createLoginServices()

	t.Run("disabled preserves verbatim payloads while keeping credential redaction", func(t *testing.T) {
		msg := &irc.Message{Command: irc.PRIVMSG, Params: []string{"#ops"}, Trailing: "hello world"}
		assert.Equal(t, "<- PRIVMSG #ops :hello world", uNoRedact.incomingLogLineFor(msg))
		assert.Same(t, msg, uNoRedact.redactIncomingMsgForLog(msg))

		passMsg := &irc.Message{Command: irc.PASS, Params: []string{"s3cr3t"}}
		assert.Equal(t, "<- PASS [redacted]", uNoRedact.incomingLogLineFor(passMsg))

		loginMsg := &irc.Message{Command: irc.PRIVMSG, Params: []string{"mattermost"}, Trailing: "login srv team user s3cr3t"}
		assert.Equal(t, "<- PRIVMSG mattermost :login [redacted]", uNoRedact.incomingLogLineFor(loginMsg))

		emptyCmdPass := &irc.Message{Command: "", Params: []string{irc.PASS, "s3cr3t"}}
		assert.Equal(t, "<-  <redacted> <redacted>", uNoRedact.incomingLogLineFor(emptyCmdPass))
		assert.NotContains(t, uNoRedact.incomingLogLineFor(emptyCmdPass), "s3cr3t")

		orphanTagLogin := irc.ParseMessage("@label=x :login srv team user s3cr3t")
		assert.Equal(t, "<- @label=x :<redacted>", uNoRedact.incomingLogLineFor(orphanTagLogin))
		assert.NotContains(t, uNoRedact.incomingLogLineFor(orphanTagLogin), "s3cr3t")

		leadingSpacePass := irc.ParseMessage(" PASS s3cr3t")
		assert.Equal(t, "<- <redacted>", uNoRedact.incomingLogLineFor(leadingSpacePass))
		assert.NotContains(t, uNoRedact.incomingLogLineFor(leadingSpacePass), "S3CR3T")
		assert.Equal(t, "<redacted>", uNoRedact.redactIncomingMsgForLog(leadingSpacePass).Command)

		leadingSpacePrivmsg := irc.ParseMessage(" PRIVMSG #ops :private text")
		assert.Equal(t, "<- <redacted>", uNoRedact.incomingLogLineFor(leadingSpacePrivmsg))
		assert.NotContains(t, uNoRedact.incomingLogLineFor(leadingSpacePrivmsg), "PRIVATE")

		tabPass := irc.ParseMessage("PASS\ts3cr3t")
		assert.Equal(t, "<- <redacted>", uNoRedact.incomingLogLineFor(tabPass))
		assert.NotContains(t, uNoRedact.incomingLogLineFor(tabPass), "S3CR3T")
	})

	cases := []struct {
		name           string
		msg            *irc.Message
		wantLine       string
		wantTrailing   string
		mustNotContain []string
	}{
		{
			name:           "channel PRIVMSG",
			msg:            &irc.Message{Command: irc.PRIVMSG, Params: []string{"#eng"}, Trailing: "secret salary info"},
			wantLine:       "<- PRIVMSG #eng :[redacted, 18B]",
			wantTrailing:   "[redacted, 18B]",
			mustNotContain: []string{"secret", "salary"},
		},
		{
			name:           "uncolonized multi-param PRIVMSG",
			msg:            &irc.Message{Command: irc.PRIVMSG, Params: []string{"#eng", "secret", "words"}},
			wantLine:       "<- PRIVMSG #eng :[redacted, 12B]",
			wantTrailing:   "[redacted, 12B]",
			mustNotContain: []string{"secret", "words"},
		},
		{
			name:           "IRCv3 tagged PRIVMSG redacts unknown client tag values",
			msg:            &irc.Message{Command: "@+client-tag=abc", Params: []string{irc.PRIVMSG, "#eng"}, Trailing: "confidential note"},
			wantLine:       "<- @+client-tag=[redacted, 3B] PRIVMSG #eng :[redacted, 17B]",
			wantTrailing:   "[redacted, 17B]",
			mustNotContain: []string{"abc", "confidential"},
		},
		{
			name:           "service-bot login keeps strict credential redaction",
			msg:            &irc.Message{Command: irc.PRIVMSG, Params: []string{"mattermost"}, Trailing: "login srv team user topsecretpass"},
			wantLine:       "<- PRIVMSG mattermost :login [redacted]",
			wantTrailing:   "login [redacted]",
			mustNotContain: []string{"topsecretpass"},
		},
		{
			name:           "service-bot zero-arg known command preserved",
			msg:            &irc.Message{Command: irc.PRIVMSG, Params: []string{"mattermost"}, Trailing: "logout"},
			wantLine:       "<- PRIVMSG mattermost :logout",
			wantTrailing:   "logout",
			mustNotContain: []string{"[redacted"},
		},
		{
			name:           "service-bot search preserves verb and redacts query",
			msg:            &irc.Message{Command: irc.PRIVMSG, Params: []string{"service"}, Trailing: "search insider trading memo"},
			wantLine:       "<- PRIVMSG service :search [redacted, 20B]",
			wantTrailing:   "search [redacted, 20B]",
			mustNotContain: []string{"insider", "trading", "memo"},
		},
		{
			name:           "service-bot formatted verb redacts args",
			msg:            &irc.Message{Command: irc.PRIVMSG, Params: []string{"signal"}, Trailing: "\x02link\x02 phone +15551234567"},
			wantLine:       "<- PRIVMSG signal :link [redacted, 18B]",
			wantTrailing:   "link [redacted, 18B]",
			mustNotContain: []string{"15551234567"},
		},
		{
			name:           "service-bot unknown verb (accidental chat message) fully redacted",
			msg:            &irc.Message{Command: irc.PRIVMSG, Params: []string{"mattermost"}, Trailing: "oops private message in service window"},
			wantLine:       "<- PRIVMSG mattermost :[redacted, 38B]",
			wantTrailing:   "[redacted, 38B]",
			mustNotContain: []string{"oops", "private", "window"},
		},
		{
			name:           "NOTICE redacted",
			msg:            &irc.Message{Command: irc.NOTICE, Params: []string{"alice"}, Trailing: "private notice body"},
			wantLine:       "<- NOTICE alice :[redacted, 19B]",
			wantTrailing:   "[redacted, 19B]",
			mustNotContain: []string{"private notice"},
		},
		{
			name:           "TOPIC set redacted",
			msg:            &irc.Message{Command: irc.TOPIC, Params: []string{"#eng"}, Trailing: "secret launch date"},
			wantLine:       "<- TOPIC #eng :[redacted, 18B]",
			wantTrailing:   "[redacted, 18B]",
			mustNotContain: []string{"secret launch"},
		},
		{
			name:           "TOPIC query untouched",
			msg:            &irc.Message{Command: irc.TOPIC, Params: []string{"#eng"}},
			wantLine:       "<- TOPIC #eng",
			wantTrailing:   "",
			mustNotContain: []string{"[redacted"},
		},
		{
			name:           "AWAY with reason redacted",
			msg:            &irc.Message{Command: irc.AWAY, Trailing: "at therapist"},
			wantLine:       "<- AWAY :[redacted, 12B]",
			wantTrailing:   "[redacted, 12B]",
			mustNotContain: []string{"therapist"},
		},
		{
			name:           "AWAY uncolonized param redacted",
			msg:            &irc.Message{Command: irc.AWAY, Params: []string{"doctor"}},
			wantLine:       "<- AWAY :[redacted, 6B]",
			wantTrailing:   "[redacted, 6B]",
			mustNotContain: []string{"doctor"},
		},
		{
			name:           "AWAY without reason (unaway) untouched",
			msg:            &irc.Message{Command: irc.AWAY},
			wantLine:       "<- AWAY",
			wantTrailing:   "",
			mustNotContain: []string{"[redacted"},
		},
		{
			name:           "PART with reason redacted",
			msg:            &irc.Message{Command: irc.PART, Params: []string{"#eng"}, Trailing: "resigning tomorrow"},
			wantLine:       "<- PART #eng :[redacted, 18B]",
			wantTrailing:   "[redacted, 18B]",
			mustNotContain: []string{"resigning"},
		},
		{
			name:           "PART without reason untouched",
			msg:            &irc.Message{Command: irc.PART, Params: []string{"#eng"}},
			wantLine:       "<- PART #eng",
			wantTrailing:   "",
			mustNotContain: []string{"[redacted"},
		},
		{
			name:           "QUIT with reason redacted",
			msg:            &irc.Message{Command: irc.QUIT, Trailing: "going to ER"},
			wantLine:       "<- QUIT :[redacted, 11B]",
			wantTrailing:   "[redacted, 11B]",
			mustNotContain: []string{"going to ER"},
		},
		{
			name:           "KICK with reason redacted",
			msg:            &irc.Message{Command: irc.KICK, Params: []string{"#eng", "bob"}, Trailing: "leaked customer PII"},
			wantLine:       "<- KICK #eng bob :[redacted, 19B]",
			wantTrailing:   "[redacted, 19B]",
			mustNotContain: []string{"customer PII"},
		},
		{
			name:           "USER with real name redacted",
			msg:            &irc.Message{Command: irc.USER, Params: []string{"alice", "0", "*"}, Trailing: "Alice Private Name"},
			wantLine:       "<- USER alice 0 * :[redacted, 18B]",
			wantTrailing:   "[redacted, 18B]",
			mustNotContain: []string{"Alice Private Name"},
		},
		{
			name:           "USER with uncolonized real name param redacted",
			msg:            &irc.Message{Command: irc.USER, Params: []string{"alice", "0", "*", "AlicePrivate"}},
			wantLine:       "<- USER alice 0 * :[redacted, 12B]",
			wantTrailing:   "[redacted, 12B]",
			mustNotContain: []string{"AlicePrivate"},
		},
		{
			name:           "USER without real name untouched",
			msg:            &irc.Message{Command: irc.USER, Params: []string{"alice", "0", "*"}},
			wantLine:       "<- USER alice 0 *",
			wantTrailing:   "",
			mustNotContain: []string{"[redacted"},
		},
		{
			name:           "malformed double-space IRCv3 tagged PRIVMSG redacted",
			msg:            irc.ParseMessage("@label=x  PRIVMSG #eng :private tagged secret"),
			wantLine:       "<- @label=[redacted, 1B] PRIVMSG #eng :[redacted, 21B]",
			wantTrailing:   "[redacted, 21B]",
			mustNotContain: []string{"private tagged secret"},
		},
		{
			name:           "malformed double-space IRCv3 tagged PASS keeps credential redaction",
			msg:            irc.ParseMessage("@label=x  PASS supersecret"),
			wantLine:       "<- PASS [redacted]",
			wantTrailing:   "",
			mustNotContain: []string{"supersecret"},
		},
		{
			name:           "malformed double-space IRCv3 tagged service-bot login keeps credential redaction",
			msg:            irc.ParseMessage("@label=x  PRIVMSG mattermost :login srv team user supersecret"),
			wantLine:       "<- PRIVMSG mattermost :login [redacted]",
			wantTrailing:   "login [redacted]",
			mustNotContain: []string{"supersecret"},
		},
		{
			name:           "malformed IRCv3 tagged frame without command fails closed",
			msg:            irc.ParseMessage("@label=x :private orphan trailing"),
			wantLine:       "<- @label=[redacted, 1B] :<redacted>",
			wantTrailing:   "<redacted>",
			mustNotContain: []string{"private orphan trailing"},
		},
		{
			name:           "malformed double-space IRCv3 tagged unknown command fails closed",
			msg:            irc.ParseMessage("@label=x  UNKNOWNCMD #eng :private unknown trailing"),
			wantLine:       "<- @label=[redacted, 1B] [redacted, 10B] [redacted, 4B] :[redacted, 24B]",
			wantTrailing:   "[redacted, 24B]",
			mustNotContain: []string{"UNKNOWNCMD", "private unknown trailing"},
		},
		{
			name:           "post-strip empty-command malformed frame fails closed",
			msg:            &irc.Message{Command: "", Params: []string{irc.PRIVMSG, "#eng"}, Trailing: "post-strip secret"},
			wantLine:       "<-  <redacted> <redacted> :<redacted>",
			wantTrailing:   "<redacted>",
			mustNotContain: []string{"post-strip secret"},
		},
		{
			name:           "leading-space malformed PRIVMSG fails closed",
			msg:            irc.ParseMessage(" PRIVMSG #eng :secret leading-space body"),
			wantLine:       "<- <redacted>",
			wantTrailing:   "",
			mustNotContain: []string{"SECRET", "LEADING-SPACE"},
		},
		{
			name:           "leading-space malformed PASS fails closed",
			msg:            irc.ParseMessage(" PASS supersecret"),
			wantLine:       "<- <redacted>",
			wantTrailing:   "",
			mustNotContain: []string{"SUPERSECRET"},
		},
		{
			name:           "PASS stays credential redacted",
			msg:            &irc.Message{Command: irc.PASS, Params: []string{"supersecret"}},
			wantLine:       "<- PASS [redacted]",
			wantTrailing:   "",
			mustNotContain: []string{"supersecret"},
		},
		{
			name:           "JOIN untouched",
			msg:            &irc.Message{Command: irc.JOIN, Params: []string{"#eng"}},
			wantLine:       "<- JOIN #eng",
			wantTrailing:   "",
			mustNotContain: []string{"[redacted"},
		},
		{
			name:           "JOIN colon-prefixed sole channel untouched",
			msg:            &irc.Message{Command: irc.JOIN, Trailing: "#eng"},
			wantLine:       "<- JOIN :#eng",
			wantTrailing:   "#eng",
			mustNotContain: []string{"[redacted"},
		},
		{
			name:           "JOIN malformed trailing-only with whitespace key redacted",
			msg:            irc.ParseMessage("JOIN :#eng secretkey"),
			wantLine:       "<- JOIN :[redacted, 14B]",
			wantTrailing:   "[redacted, 14B]",
			mustNotContain: []string{"secretkey"},
		},
		{
			name:           "JOIN with channel key redacted",
			msg:            irc.ParseMessage("JOIN #eng secretkey"),
			wantLine:       "<- JOIN #eng :[redacted, 9B]",
			wantTrailing:   "[redacted, 9B]",
			mustNotContain: []string{"secretkey"},
		},
		{
			name:           "JOIN comma-separated channels and keys redacted",
			msg:            irc.ParseMessage("JOIN #eng,#ops key1,key2"),
			wantLine:       "<- JOIN #eng,#ops :[redacted, 9B]",
			wantTrailing:   "[redacted, 9B]",
			mustNotContain: []string{"key1", "key2"},
		},
		{
			name:           "IRCv3 tagged JOIN with key redacted",
			msg:            irc.ParseMessage("@+client-tag=1 JOIN #eng secretkey"),
			wantLine:       "<- @+client-tag=[redacted, 1B] JOIN #eng :[redacted, 9B]",
			wantTrailing:   "[redacted, 9B]",
			mustNotContain: []string{"secretkey"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origTrailing := tc.msg.Trailing
			origParamsLen := len(tc.msg.Params)

			line := uRedact.incomingLogLineFor(tc.msg)
			assert.Equal(t, tc.wantLine, line)

			redacted := uRedact.redactIncomingMsgForLog(tc.msg)
			assert.Equal(t, tc.wantTrailing, redacted.Trailing)

			// Original message must never be mutated in place.
			assert.Equal(t, origTrailing, tc.msg.Trailing)
			assert.Len(t, tc.msg.Params, origParamsLen)

			for _, forbid := range tc.mustNotContain {
				assert.NotContains(t, line, forbid)
				assert.NotContains(t, redacted.String(), forbid)
			}
		})
	}
}

func TestRedactInboundDecodeRunCommandAndCoreLogs(t *testing.T) {
	br := &redactTestBridge{
		replayTestBridge: replayTestBridge{
			protocol: serviceMattermost,
			channels: []*bridge.ChannelInfo{{ID: "ch-1", Name: "secret-proj"}},
		},
	}

	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n[mattermost]\nHideReactions = true\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-redact-core", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	testCfg.Close()

	srv := ServerConfig{Name: "matterircd-test", Version: "test"}.Server()

	s, ok := srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	rec := &captureAuditConn{}
	u := NewUserBridge(nil, srv, testCfg, nil)
	u.Conn = rec
	u.Nick = "me"
	u.User = "me"
	u.Host = "localhost"
	u.setBridgeLocked(br)
	u.createLoginServices()
	u.CreateUserFromInfo(&bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "chat.example", Ghost: true})

	logBuf := setupTraceLogBuffer(t)

	// 1. runDecodedCommand Executed & trace logs redact inbound PRIVMSG.
	logBuf.Reset()
	s.runDecodedCommand(u, cmdJob{
		msg: &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{"alice"},
			Trailing: "top secret DM text",
		},
	})

	assert.Equal(t, "top secret DM text", br.lastDMText)

	logged := logBuf.String()
	assert.Contains(t, logged, "sending message [redacted, 18B] to user u-alice")
	assert.Contains(t, logged, "[redacted, 18B]")
	assert.NotContains(t, logged, "top secret DM text")

	// 1b. Handler error log redacts inbound PRIVMSG too.
	errSrv, ok := ServerConfig{
		Name:    "matterircd-test",
		Version: "test",
		Commands: commands{
			irc.PRIVMSG: {
				Command: irc.PRIVMSG,
				Call: func(_ Server, _ *User, _ *irc.Message) error {
					return errors.New("synthetic send failure")
				},
			},
		},
	}.Server().(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	logBuf.Reset()
	errSrv.runDecodedCommand(u, cmdJob{
		msg: &irc.Message{
			Command:  irc.PRIVMSG,
			Params:   []string{"#secret-proj"},
			Trailing: "failing handler confidential msg",
		},
	})

	logged = logBuf.String()
	assert.Contains(t, logged, "handler error")
	assert.Contains(t, logged, "[redacted, 32B]")
	assert.Contains(t, logged, "[redacted, 22B]")
	assert.NotContains(t, logged, "failing handler confidential msg")
	assert.NotContains(t, logged, "synthetic send failure")

	// Wire error PRIVMSG sent back to the IRC client is not altered by RedactMessageLogs.
	wireMsgs := rec.snapshot()
	if len(wireMsgs) == 0 {
		t.Fatal("expected handler error PRIVMSG on wire")
	}

	assert.Contains(t, wireMsgs[len(wireMsgs)-1].Trailing, "synthetic send failure")
	assert.Contains(t, wireMsgs[len(wireMsgs)-1].Trailing, "failing handler confidential msg")

	// 1c. Decode paste-buffer flush trace log and B: debug log redact inbound PRIVMSG.
	logBuf.Reset()

	seqUser := NewUserBridge(nil, srv, testCfg, nil)
	seqUser.Conn = &seqDecodeConn{
		msgs: []*irc.Message{
			{Command: irc.PRIVMSG, Params: []string{"#secret-proj"}, Trailing: "buffered line one secret"},
			{Command: irc.PART, Params: []string{"#secret-proj"}, Trailing: "secret part reason"},
		},
	}
	seqUser.Nick = "me"

	drainDone := make(chan struct{})

	go func() {
		defer close(drainDone)

		for range seqUser.DecodeCh {
		}
	}()

	seqUser.Decode()
	<-drainDone

	logged = logBuf.String()
	assert.Contains(t, logged, "[redacted, 24B]")
	assert.Contains(t, logged, "[redacted, 18B]")
	assert.NotContains(t, logged, "buffered line one secret")
	assert.NotContains(t, logged, "secret part reason")

	// 2. Decode error path redacts non-nil msg.
	logBuf.Reset()

	errUser := NewUserBridge(nil, srv, testCfg, nil)
	errUser.Conn = &errDecodeConn{
		msg: &irc.Message{Command: irc.PRIVMSG, Params: []string{"#secret-proj"}, Trailing: "decode failure secret"},
		err: errors.New("broken pipe"),
	}
	errUser.Nick = "me"
	errUser.Decode()

	logged = logBuf.String()
	assert.Contains(t, logged, "[redacted, 21B]")
	assert.NotContains(t, logged, "decode failure secret")

	// 3. Duplicate file debug log redacts filename/URL.
	logBuf.Reset()

	ch := srv.Channel("ch-1")
	_ = ch.Join(u)

	fileEv := &bridge.FileEvent{
		ChannelID:   "ch-1",
		ChannelType: "O",
		MessageID:   "post-file-1",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "chat.example"},
		Files: []*bridge.File{
			{Name: "2026-executive-compensation.pdf", URL: "https://files.example/2026-executive-compensation.pdf"},
		},
	}
	u.handleFileEvent(br, 0, fileEv)
	logBuf.Reset()
	u.handleFileEvent(br, 0, fileEv)

	logged = logBuf.String()
	assert.Contains(t, logged, "Skipping duplicate file")
	assert.Contains(t, logged, "[redacted, 31B]")
	assert.NotContains(t, logged, "executive-compensation")

	// 4. Hidden reaction debug log redacts reaction text.
	logBuf.Reset()
	u.logHiddenReaction(br, &bridge.UserInfo{Nick: "alice", User: "u-alice"}, "O", "ch-1", "added reaction: ", "secret-custom-reaction")

	logged = logBuf.String()
	assert.Contains(t, logged, "Not showing reaction: added reaction: [redacted, 22B]")
	assert.NotContains(t, logged, "secret-custom-reaction")

	// 5. handleSelfStatusChangeEvent offline trace log redacts custom status note.
	logBuf.Reset()
	u.handleSelfStatusChangeEventFor(br, &bridge.StatusChangeEvent{
		UserID: "me",
		Status: "offline: In surgery recovery",
	})

	logged = logBuf.String()
	assert.Contains(t, logged, "doing nothing as status offline: [redacted, 19B]")
	assert.NotContains(t, logged, "surgery recovery")

	// 6. traceBridgeEvent redacts all bridge event payload content while keeping metadata.
	events := []*bridge.Event{
		{
			Type: "channel_message",
			Data: &bridge.ChannelMessageEvent{
				ChannelID:   "ch-1",
				ChannelType: "O",
				MessageID:   "m1",
				Sender:      &bridge.UserInfo{Nick: "alice", Email: "alice-secret@example.com"},
				Text:        "secret channel body",
				Files:       []*bridge.File{{Name: "secret.pdf", URL: "https://example/secret.pdf"}},
			},
		},
		{
			Type: "direct_message",
			Data: &bridge.DirectMessageEvent{
				ChannelID: "dm-1",
				MessageID: "m2",
				Sender:    &bridge.UserInfo{Nick: "alice"},
				Receiver:  &bridge.UserInfo{Nick: "me"},
				Text:      "secret DM body",
			},
		},
		{
			Type: "channel_topic",
			Data: &bridge.ChannelTopicEvent{ChannelID: "ch-1", UserID: "u-alice", Text: "secret room topic"},
		},
		{
			Type: "reaction_add",
			Data: &bridge.ReactionAddEvent{ChannelID: "ch-1", MessageID: "m1", Reaction: "secret-emoji", Message: "secret parent snippet"},
		},
		{
			Type: "channel_invite",
			Data: &bridge.ChannelInviteEvent{ChannelID: "ch-2", Name: "board", Reason: "secret board invite reason"},
		},
		{
			Type: "status_change",
			Data: &bridge.StatusChangeEvent{UserID: "u-alice", Status: "away: Dentist visit"},
		},
		{
			Type: "user_update",
			Data: &bridge.UserUpdateEvent{User: &bridge.UserInfo{Nick: "alice", Email: "hidden-email@example.com", Phone: "+15559998888"}},
		},
		{
			Type: "banner_change",
			Data: &bridge.BannerChangeEvent{Text: "confidential internal banner"},
		},
		{
			Type: "future_unknown",
			Data: struct{ Secret string }{Secret: "unknown event secret"},
		},
	}

	logBuf.Reset()

	for _, ev := range events {
		u.traceBridgeEvent(br, ev)
	}

	logged = logBuf.String()
	assert.Contains(t, logged, "eventchan type=channel_message channel=ch-1")
	assert.Contains(t, logged, "eventchan type=direct_message channel=dm-1")
	assert.Contains(t, logged, "eventchan type=channel_topic channel=ch-1")
	assert.Contains(t, logged, "eventchan type=status_change userID=u-alice status=away: [redacted, 13B]")
	assert.Contains(t, logged, "eventchan type=future_unknown")

	for _, secret := range []string{
		"secret channel body",
		"secret.pdf",
		"alice-secret@example.com",
		"secret DM body",
		"secret room topic",
		"secret-emoji",
		"secret parent snippet",
		"secret board invite reason",
		"Dentist visit",
		"hidden-email@example.com",
		"15559998888",
		"confidential internal banner",
		"unknown event secret",
	} {
		assert.NotContains(t, logged, secret)
	}

	// 7. Live reload toggling RedactMessageLogs off restores verbatim debug logging immediately.
	err = os.WriteFile(cfgPath, []byte("debug = true\ntrace = true\nRedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = testCfg.Reload()
	if err != nil {
		t.Fatal(err)
	}

	logBuf.Reset()

	err = u.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#secret-proj"},
		Trailing: "now visible after reload",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, logBuf.String(), "now visible after reload")

	// Ensure helpers stay nil-safe (including ghost / bare User with nil userSession).
	var nilUser *User
	assert.False(t, nilUser.redactMessageLogs())
	assert.False(t, NewUser(nil).redactMessageLogs())
	assert.False(t, (&User{}).redactMessageLogs())
	assert.Nil(t, nilUser.redactOutboundMsgForLog(nil))
	assert.Nil(t, u.redactOutboundMsgForLog(nil))
	assert.Nil(t, redactServerNoticeForLog(nil))
	assert.Nil(t, redactInboundContentMsgWithServiceCheck(nil, nil))
	assert.Equal(t, "<nil>", formatRedactedBridgeEvent(nil))
}

func TestRedactSyntheticSystemChannelNotice(t *testing.T) {
	br := &replayTestBridge{
		protocol: serviceSlack,
		channels: []*bridge.ChannelInfo{
			{ID: "ch-1", Name: "secret-proj"},
			{ID: "ch-2", Name: "unjoined-ops"},
		},
	}
	u, rc := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\nServerTime = true\n[slack]\nJoinExclude = [\"ch-2\"]\n", br)
	u.setBridgeLocked(br)
	u.createService(systemUser, "System Service")

	ch := u.Srv.ChannelWithName("ch-1", "#secret-proj")
	_ = ch.Join(u)

	msgCh := u.Srv.Channel("&messages")
	_ = msgCh.Join(u)

	_ = rc.take()

	logBuf := setupTraceLogBuffer(t)

	// 1. Joined channel @channel notice from synthetic system sender (Slackbot/webhook).
	u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-1",
		ChannelType: "O",
		MessageType: "notice",
		MessageID:   "sys-notice-1",
		Sender:      &bridge.UserInfo{Nick: systemUser},
		Text:        "@channel Slackbot confidential payroll reminder",
	})

	wire := rc.take()
	assert.Contains(t, wire, "Slackbot confidential payroll reminder")

	logged := logBuf.String()
	assert.Contains(t, logged, "NOTICE #secret-proj :[redacted, 49B]")
	assert.NotContains(t, logged, "payroll reminder")

	// 2. Unjoined channel routed to &messages as system/#unjoined-ops NOTICE.
	logBuf.Reset()

	u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-2",
		ChannelType: "O",
		MessageType: "notice",
		MessageID:   "sys-notice-2",
		Sender:      &bridge.UserInfo{Nick: systemUser},
		Text:        "@here unjoined webhook secret",
	})

	wire = rc.take()
	assert.Contains(t, wire, "unjoined webhook secret")

	logged = logBuf.String()
	assert.Contains(t, logged, "NOTICE &messages :[redacted, 31B]")
	assert.NotContains(t, logged, "unjoined webhook secret")
}

func TestRedactBannerChangeEventOutboundNotice(t *testing.T) {
	for _, proto := range []string{serviceMattermost, serviceMatrix} {
		t.Run(proto, func(t *testing.T) {
			br := &replayTestBridge{protocol: proto}
			u, rc := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", br)
			u.setBridgeLocked(br)
			u.createLoginServices()

			_ = rc.take()

			logBuf := setupTraceLogBuffer(t)

			u.handleBannerChangeEvent(&bridge.BannerChangeEvent{Text: "Confidential Q4 acquisition announcement"})

			wire := rc.take()
			assert.Contains(t, wire, "Confidential Q4 acquisition announcement")

			logged := logBuf.String()
			assert.Contains(t, logged, "NOTICE * :*** [redacted, 40B]")
			assert.NotContains(t, logged, "Confidential Q4 acquisition")
		})
	}

	t.Run("async writeLoop preserves wire order, trims empty banner, and skips log on stopped writer", func(t *testing.T) {
		br := &replayTestBridge{protocol: serviceMattermost}
		u, rc := newRecordingTestUserBridge(t, "debug = true\nRedactMessageLogs = \"content\"\n", br)
		u.setBridgeLocked(br)
		u.startWriteLoop()

		t.Cleanup(func() {
			if done, ok := u.stopWriteLoop(); ok {
				<-done
			}
		})

		logBuf := setupTraceLogBuffer(t)

		u.sendServerNotice("Reconnected to Mattermost")
		u.handleBannerChangeEvent(&bridge.BannerChangeEvent{Text: "Confidential async banner"})
		u.handleBannerChangeEvent(&bridge.BannerChangeEvent{Text: "   "})

		flushed := make(chan struct{})

		u.afterOutboundFlush(func(_ error) { close(flushed) })
		<-flushed

		wire := rc.take()
		assert.Contains(t, wire, "Confidential async banner")

		logged := logBuf.String()
		reconnIdx := strings.Index(logged, "Reconnected to Mattermost")
		bannerIdx := strings.Index(logged, "NOTICE * :*** [redacted, 25B]")

		assert.GreaterOrEqual(t, reconnIdx, 0)
		assert.Greater(t, bannerIdx, reconnIdx)
		assert.NotContains(t, logged, "Confidential async banner")
		assert.Contains(t, logged, "NOTICE * :***\\\"")

		// Stopped writeLoop must not emit a false outbound log line.
		if done, ok := u.stopWriteLoop(); ok {
			<-done
		}

		logBuf.Reset()
		u.handleBannerChangeEvent(&bridge.BannerChangeEvent{Text: "Dropped after close"})
		assert.Empty(t, logBuf.String())
	})
}

func TestRedactServiceBotNickCollisionWithRemoteUser(t *testing.T) {
	br := &replayTestBridge{protocol: serviceSlack}
	u, _ := newRecordingTestUserBridge(t, "debug = true\nRedactMessageLogs = \"content\"\n", br)
	u.setBridgeLocked(br)
	u.createLoginServices()
	u.pruneInactiveServices(serviceSlack)

	// Real remote colleague whose nick collides with an inactive service bot name.
	u.CreateUserFromInfo(&bridge.UserInfo{
		Nick:     "signal",
		Username: "signal",
		User:     "U-COLLIDE",
		Host:     "slack.com",
		Ghost:    true,
	})

	// DM to remote user named "signal" starting with a service command word must NOT leak the word.
	line1 := u.incomingLogLineFor(&irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"signal"},
		Trailing: "details about the layoff",
	})
	assert.Equal(t, "<- PRIVMSG signal :[redacted, 24B]", line1)
	assert.NotContains(t, line1, "details")

	line2 := u.incomingLogLineFor(&irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"signal"},
		Trailing: "summary",
	})
	assert.Equal(t, "<- PRIVMSG signal :[redacted, 7B]", line2)
	assert.NotContains(t, line2, "summary")

	// Active service bot still preserves known command verbs and redacts args.
	lineSvc := u.incomingLogLineFor(&irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"slack"},
		Trailing: "search secret merger",
	})
	assert.Equal(t, "<- PRIVMSG slack :search [redacted, 13B]", lineSvc)
	assert.NotContains(t, lineSvc, "secret merger")
}

func TestRedactConcurrentReloadAndEncodeDecode(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("debug = true\nRedactMessageLogs = \"content\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-redact-race", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	testCfg.Close()

	srv := ServerConfig{Name: "matterircd-test", Version: "test"}.Server()
	u := NewUserBridge(nil, srv, testCfg, nil)
	u.Conn = &captureAuditConn{}
	u.Nick = "me"

	_ = setupTraceLogBuffer(t)

	var wg sync.WaitGroup

	wg.Add(3)

	go func() {
		defer wg.Done()

		for i := range 20 {
			content := "debug = true\nRedactMessageLogs = \"content\"\n"
			if i%2 == 1 {
				content = "debug = true\nRedactMessageLogs = \"off\"\n"
			}

			_ = os.WriteFile(cfgPath, []byte(content), 0o600)
			_ = testCfg.Reload()
		}
	}()

	go func() {
		defer wg.Done()

		for range 50 {
			_ = u.Encode(&irc.Message{
				Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
				Command:  irc.PRIVMSG,
				Params:   []string{"#eng"},
				Trailing: "concurrent payload",
			})
		}
	}()

	go func() {
		defer wg.Done()

		for range 50 {
			_ = u.incomingLogLineFor(&irc.Message{
				Command:  irc.PRIVMSG,
				Params:   []string{"#eng"},
				Trailing: "concurrent inbound",
			})
		}
	}()

	wg.Wait()
}

func TestRedactOutboundRespectsLogExcludeSkipLog(t *testing.T) {
	br := &replayTestBridge{
		protocol: serviceMattermost,
		channels: []*bridge.ChannelInfo{{ID: "ch-bot", Name: "noisy-bot"}},
	}
	u, rc := newRecordingTestUserBridge(t, "debug = true\nRedactMessageLogs = \"content\"\n[mattermost]\nLogExcludeChannels = [\"#noisy-bot\"]\n", br)
	u.setBridgeLocked(br)

	ch := u.Srv.ChannelWithName("ch-bot", "#noisy-bot")
	_ = ch.Join(u)
	_ = rc.take()

	logBuf := setupTraceLogBuffer(t)

	// Excluded channel suppresses log lines completely (even with RedactMessageLogs="content").
	u.handleChannelMessageEvent(br, 0, &bridge.ChannelMessageEvent{
		ChannelID:   "ch-bot",
		ChannelType: "O",
		Sender:      &bridge.UserInfo{Nick: "alice", Username: "alice", User: "u-alice", Host: "chat.example"},
		Text:        "excluded noisy payload",
		MessageID:   "m-excl-1",
	})
	assert.Contains(t, rc.take(), "excluded noisy payload")
	assert.NotContains(t, logBuf.String(), "PRIVMSG")
	assert.NotContains(t, logBuf.String(), "excluded noisy payload")
}

func TestRedactRunDecodedCommandLiveEnableAndMalformed(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte("debug = true\ntrace = true\nRedactMessageLogs = \"off\"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("test-redact-inflight", pflag.ContinueOnError))
	if err != nil {
		t.Fatal(err)
	}

	testCfg.Close()

	enableRedaction := func(t *testing.T) {
		t.Helper()

		writeErr := os.WriteFile(cfgPath, []byte("debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n"), 0o600)
		if writeErr != nil {
			t.Fatal(writeErr)
		}

		reloadErr := testCfg.Reload()
		if reloadErr != nil {
			t.Fatal(reloadErr)
		}
	}

	disableRedaction := func(t *testing.T) {
		t.Helper()

		writeErr := os.WriteFile(cfgPath, []byte("debug = true\ntrace = true\nRedactMessageLogs = \"off\"\n"), 0o600)
		if writeErr != nil {
			t.Fatal(writeErr)
		}

		reloadErr := testCfg.Reload()
		if reloadErr != nil {
			t.Fatal(reloadErr)
		}
	}

	logBuf := setupTraceLogBuffer(t)

	t.Run("live-enabling during handler execution redacts Executed log and ignores in-place Trailing mutation", func(t *testing.T) {
		disableRedaction(t)

		srv, ok := ServerConfig{
			Name:    "matterircd-test",
			Version: "test",
			Commands: commands{
				irc.PRIVMSG: {
					Command: irc.PRIVMSG,
					Call: func(_ Server, _ *User, msg *irc.Message) error {
						enableRedaction(t)

						msg.Trailing = "mutated by handler"

						return nil
					},
				},
			},
		}.Server().(*server)
		if !ok {
			t.Fatal("expected *server")
		}

		u := NewUserBridge(nil, srv, testCfg, nil)
		u.Conn = &captureAuditConn{}
		u.Nick = "me"

		logBuf.Reset()
		srv.runDecodedCommand(u, cmdJob{
			msg: &irc.Message{
				Command:  irc.PRIVMSG,
				Params:   []string{"#secret-proj"},
				Trailing: "in-flight secret before reload",
			},
		})

		logged := logBuf.String()
		assert.Contains(t, logged, "Executed")
		assert.Contains(t, logged, "[redacted, 30B]")
		assert.NotContains(t, logged, "in-flight secret before reload")
		assert.NotContains(t, logged, "mutated by handler")
	})

	t.Run("live-enabling during failing handler redacts Executed and handler error logs while keeping wire error", func(t *testing.T) {
		disableRedaction(t)

		srv, ok := ServerConfig{
			Name:    "matterircd-test",
			Version: "test",
			Commands: commands{
				irc.PRIVMSG: {
					Command: irc.PRIVMSG,
					Call: func(_ Server, _ *User, _ *irc.Message) error {
						enableRedaction(t)

						return errors.New("synthetic reload failure")
					},
				},
			},
		}.Server().(*server)
		if !ok {
			t.Fatal("expected *server")
		}

		rec := &captureAuditConn{}
		u := NewUserBridge(nil, srv, testCfg, nil)
		u.Conn = rec
		u.Nick = "me"

		logBuf.Reset()
		srv.runDecodedCommand(u, cmdJob{
			msg: &irc.Message{
				Command:  irc.PRIVMSG,
				Params:   []string{"#secret-proj"},
				Trailing: "failing in-flight secret",
			},
		})

		logged := logBuf.String()
		assert.Contains(t, logged, "Executed")
		assert.Contains(t, logged, "handler error")
		assert.Contains(t, logged, "[redacted, 24B]")
		assert.NotContains(t, logged, "failing in-flight secret")
		assert.NotContains(t, logged, "synthetic reload failure")

		wireMsgs := rec.snapshot()
		if len(wireMsgs) == 0 {
			t.Fatal("expected handler error PRIVMSG on wire")
		}

		assert.Contains(t, wireMsgs[len(wireMsgs)-1].Trailing, "synthetic reload failure")
		assert.Contains(t, wireMsgs[len(wireMsgs)-1].Trailing, "failing in-flight secret")
	})

	t.Run("post-strip empty-command frame in runDecodedCommand fails closed with redaction enabled and disabled", func(t *testing.T) {
		for _, redactEnabled := range []bool{false, true} {
			if redactEnabled {
				enableRedaction(t)
			} else {
				disableRedaction(t)
			}

			srv, ok := ServerConfig{Name: "matterircd-test", Version: "test"}.Server().(*server)
			if !ok {
				t.Fatal("expected *server")
			}

			u := NewUserBridge(nil, srv, testCfg, nil)
			u.Conn = &captureAuditConn{}
			u.Nick = "me"

			// Simulate server.handle tag stripping on "@label=x  PRIVMSG mattermost :login srv team user supersecret".
			logBuf.Reset()
			srv.runDecodedCommand(u, cmdJob{
				msg: &irc.Message{
					Command:  "",
					Params:   []string{irc.PRIVMSG, serviceMattermost},
					Trailing: "login srv team user supersecret",
				},
			})

			logged := logBuf.String()
			assert.Contains(t, logged, "Executed")
			assert.Contains(t, logged, "<redacted>")
			assert.Contains(t, logged, "unknown command")
			assert.NotContains(t, logged, "supersecret")

			// Simulate server.handle tag stripping on "@label=x  PASS supersecret".
			logBuf.Reset()
			srv.runDecodedCommand(u, cmdJob{
				msg: &irc.Message{
					Command: "",
					Params:  []string{irc.PASS, "supersecret"},
				},
			})

			logged = logBuf.String()
			assert.Contains(t, logged, "Executed")
			assert.Contains(t, logged, "<redacted>")
			assert.NotContains(t, logged, "supersecret")

			// Leading-space frames store the whole uppercased line in Command.
			logBuf.Reset()
			srv.runDecodedCommand(u, cmdJob{
				msg: irc.ParseMessage(" PASS supersecret"),
			})

			logged = logBuf.String()
			assert.Contains(t, logged, "Executed")
			assert.Contains(t, logged, "<redacted>")
			assert.NotContains(t, logged, "SUPERSECRET")

			logBuf.Reset()
			srv.runDecodedCommand(u, cmdJob{
				msg: irc.ParseMessage(" PRIVMSG #ops :private leading space"),
			})

			logged = logBuf.String()
			assert.Contains(t, logged, "Executed")
			assert.Contains(t, logged, "<redacted>")
			assert.NotContains(t, logged, "PRIVATE LEADING SPACE")
		}
	})

	t.Run("JOIN channel key redacted in runDecodedCommand Executed log", func(t *testing.T) {
		enableRedaction(t)

		srv, ok := ServerConfig{Name: "matterircd-test", Version: "test"}.Server().(*server)
		if !ok {
			t.Fatal("expected *server")
		}

		u := NewUserBridge(nil, srv, testCfg, nil)
		u.Conn = &captureAuditConn{}
		u.Nick = "me"

		logBuf.Reset()
		srv.runDecodedCommand(u, cmdJob{
			msg: irc.ParseMessage("JOIN #secret-room super-secret-key"),
		})

		logged := logBuf.String()
		assert.Contains(t, logged, "Executed")
		assert.Contains(t, logged, "#secret-room")
		assert.Contains(t, logged, "[redacted, 16B]")
		assert.NotContains(t, logged, "super-secret-key")
	})
}

func TestRedactCTCPPingArgsAndGhostSpoofNotices(t *testing.T) {
	br := &replayTestBridge{
		protocol: serviceSlack,
		channels: []*bridge.ChannelInfo{{ID: "ch-1", Name: "secret-proj"}},
	}
	u, rc := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", br)
	u.setBridgeLocked(br)
	u.createLoginServices()
	u.pruneInactiveServices(serviceSlack)

	// Ghost colliding with inactive service bot on a host literally named "service".
	u.CreateUserFromInfo(&bridge.UserInfo{
		Nick:     serviceSignal,
		Username: serviceSignal,
		User:     serviceSignal,
		Host:     serviceName,
		Ghost:    true,
	})

	logBuf := setupTraceLogBuffer(t)

	// 1. Ghost colliding with inactive service bot on host "service" must be redacted.
	_ = rc.take()

	err := u.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceSignal, User: serviceSignal, Host: serviceName},
		Command:  irc.NOTICE,
		Params:   []string{"#secret-proj"},
		Trailing: "spoofed signal on service host",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc.take(), "spoofed signal on service host")
	assert.Contains(t, logBuf.String(), "NOTICE #secret-proj :[redacted, 30B]")
	assert.NotContains(t, logBuf.String(), "spoofed signal on service host")

	// Also redact a DM NOTICE from an inactive service bot name on host "service".
	logBuf.Reset()

	_ = rc.take()

	err = u.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: serviceSignal, User: serviceSignal, Host: serviceName},
		Command:  irc.NOTICE,
		Params:   []string{u.getNick()},
		Trailing: "spoofed signal DM on service host",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rc.take(), "spoofed signal DM on service host")
	assert.Contains(t, logBuf.String(), "NOTICE testalice :[redacted, 33B]")
	assert.NotContains(t, logBuf.String(), "spoofed signal DM on service host")

	// 2. Username-only ghost colliding with a custom local IRC server name targeting a channel must be redacted,
	// while a genuine server notice targeting "*" stays unredacted.
	customSrv := NewServer("custom-irc")
	rcCustom := &recordNetConn{}
	uCustom := NewUserBridge(nopNetConn{}, customSrv, u.cfg, nil)
	uCustom.Conn = newConn(rcCustom)
	uCustom.Nick = testBridgeUser
	uCustom.User = testBridgeUser
	uCustom.setBridgeLocked(br)
	uCustom.CreateUserFromInfo(&bridge.UserInfo{
		Nick:     customSrv.Name(),
		Username: customSrv.Name(),
		Ghost:    true,
	})

	logBuf.Reset()

	_ = rcCustom.take()

	err = uCustom.Encode(&irc.Message{
		Prefix:   &irc.Prefix{Name: customSrv.Name()},
		Command:  irc.NOTICE,
		Params:   []string{"#secret-proj"},
		Trailing: "spoofed server-name ghost notice",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rcCustom.take(), "spoofed server-name ghost notice")
	assert.Contains(t, logBuf.String(), "NOTICE #secret-proj :[redacted, 32B]")
	assert.NotContains(t, logBuf.String(), "spoofed server-name ghost notice")

	logBuf.Reset()

	_ = rcCustom.take()

	err = uCustom.Encode(&irc.Message{
		Prefix:   customSrv.Prefix(),
		Command:  irc.NOTICE,
		Params:   []string{"*"},
		Trailing: "*** Server notice preserved",
	})
	if err != nil {
		t.Fatal(err)
	}

	assert.Contains(t, rcCustom.take(), "*** Server notice preserved")
	assert.Contains(t, logBuf.String(), "*** Server notice preserved")
	assert.NotContains(t, logBuf.String(), "[redacted")

	// 3. parseCTCP: client-supplied CTCP PING argument is redacted in logs while wire reply stays intact.
	uClean, rcClean := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", br)
	uClean.setBridgeLocked(br)
	uClean.createLoginServices()

	_ = rcClean.take()

	logBuf.Reset()
	assert.True(t, parseCTCP(uClean.Srv, uClean, uClean.Srv.Name(), "\x01PING confidential-client-payload\x01"))
	assert.Contains(t, rcClean.take(), "\x01PING confidential-client-payload\x01")
	assert.Contains(t, logBuf.String(), "NOTICE testalice :[redacted, 34B]")
	assert.NotContains(t, logBuf.String(), "confidential-client-payload")

	// 4. parseCTCP: bare CTCP PING (server-generated timestamp) and CTCP VERSION remain unredacted.
	logBuf.Reset()
	assert.True(t, parseCTCP(uClean.Srv, uClean, uClean.Srv.Name(), "\x01PING\x01"))
	assert.Contains(t, rcClean.take(), "\x01PING ")
	assert.Contains(t, logBuf.String(), "PING ")
	assert.NotContains(t, logBuf.String(), "[redacted")

	logBuf.Reset()
	assert.True(t, parseCTCP(uClean.Srv, uClean, uClean.Srv.Name(), "\x01VERSION\x01"))
	assert.Contains(t, rcClean.take(), "\x01VERSION ")
	assert.Contains(t, logBuf.String(), "VERSION ")
	assert.NotContains(t, logBuf.String(), "[redacted")
}

func TestRedactErrorBearingServerNotices(t *testing.T) {
	br := &replayTestBridge{protocol: serviceRocketChat}
	u, rc := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n[rocketchat]\nDisconnectNoticeGrace = \"0s\"\n", br)
	u.setBridgeLocked(br)
	u.createLoginServices()
	u.connState.Store(connStateConnected)

	_ = rc.take()

	logBuf := setupTraceLogBuffer(t)

	// 1. respondServiceRedacted with nil toUser (PASS/auto-login error notice) redacts log while keeping wire reply.
	u.respondServiceRedacted(nil, `rocketchat login failed: https://secret.internal/api/v1/login body={"err":"bad"}`, serviceRocketChat)

	wire := rc.take()
	assert.Contains(t, wire, "https://secret.internal/api/v1/login")

	logged := logBuf.String()
	assert.Contains(t, logged, ":Rocket.Chat NOTICE * :*** [redacted, 80B]")
	assert.NotContains(t, logged, "secret.internal")
	assert.NotContains(t, logged, `"err":"bad"`)

	// 2. handleBridgeDisconnect redacts reason while keeping real producer-supplied uptime metadata (grace = 0s).
	logBuf.Reset()

	_ = rc.take()

	u.connMu.Lock()
	u.connectedSince = time.Now().Add(-2*time.Hour - 5*time.Minute)
	u.connMu.Unlock()

	u.handleBridgeDisconnect(serviceRocketChat, "ws dial https://secret.internal/ws failed", false)

	wire = rc.take()
	assert.Contains(t, wire, "https://secret.internal/ws")

	logged = logBuf.String()
	assert.Contains(t, logged, "Disconnected from Rocket.Chat ([redacted, 41B]; up 2h5m), reconnecting...")
	assert.NotContains(t, logged, "secret.internal")

	// 2b. When uptime is zero, backend reason ending in "; up 5m" is still redacted in full.
	uZeroUp, rcZeroUp := newRecordingTestUserBridge(t, "debug = true\nRedactMessageLogs = \"content\"\n[rocketchat]\nDisconnectNoticeGrace = \"0s\"\n", br)
	uZeroUp.setBridgeLocked(br)
	uZeroUp.connState.Store(connStateConnected)

	_ = rcZeroUp.take()

	logBuf.Reset()
	uZeroUp.handleBridgeDisconnect(serviceRocketChat, "HTTP 401; up 5m", false)
	assert.Contains(t, rcZeroUp.take(), "HTTP 401; up 5m")
	assert.Contains(t, logBuf.String(), "Disconnected from Rocket.Chat ([redacted, 15B]), reconnecting...")
	assert.NotContains(t, logBuf.String(), "HTTP 401")
	assert.NotContains(t, logBuf.String(), "; up 5m")

	// 3. handleBridgeAuthExpired redacts reason while keeping SESSION EXPIRED transition metadata.
	logBuf.Reset()

	_ = rc.take()

	u.handleBridgeAuthExpired(serviceRocketChat, "HTTP 401 https://secret.internal/auth?key=xyz")

	wire = rc.take()
	assert.Contains(t, wire, "https://secret.internal/auth?key=xyz")

	logged = logBuf.String()
	assert.Contains(t, logged, "Disconnected from Rocket.Chat ([redacted, 45B]) — please re-authenticate")
	assert.NotContains(t, logged, "secret.internal")
	assert.NotContains(t, logged, "key=xyz")

	// 4. Deferred disconnect debug log also redacts reason when DisconnectNoticeGrace > 0.
	uGrace, _ := newRecordingTestUserBridge(t, "debug = true\nRedactMessageLogs = \"content\"\n[rocketchat]\nDisconnectNoticeGrace = \"30s\"\n", br)
	uGrace.setBridgeLocked(br)
	uGrace.connState.Store(connStateConnected)
	t.Cleanup(uGrace.cancelDisconnectTimer)

	logBuf.Reset()
	uGrace.handleBridgeDisconnect(serviceRocketChat, "ws dial https://secret.deferred/ws failed", false)

	logged = logBuf.String()
	assert.Contains(t, logged, "Disconnected from Rocket.Chat ([redacted, 41B]), reconnecting... (deferring IRC notice for 30s)")
	assert.NotContains(t, logged, "secret.deferred")

	// 5. Failed CTCP PING redacts upstream error while preserving protocol name.
	errBr := &redactTestBridge{
		replayTestBridge: replayTestBridge{protocol: serviceMatrix},
		pingErr:          errors.New(`mautrix HTTP 500: {"err":"secret-whoami-body"}`),
		joinErr:          errors.New(`HTTP 403: {"secret":"join-denied-body"}`),
	}
	uErr, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", &errBr.replayTestBridge)
	uErr.setBridgeLocked(errBr)
	uErr.createLoginServices()

	logBuf.Reset()
	assert.True(t, parseCTCP(uErr.Srv, uErr, serviceMatrix, "\x01PING\x01"))
	assert.Contains(t, logBuf.String(), "CTCP PING failed for matrix: [redacted, 46B]")
	assert.NotContains(t, logBuf.String(), "secret-whoami-body")

	// 6. Malformed JOIN target and join error are redacted in CmdJoin, outbound 473 param, and handshake target helpers.
	logBuf.Reset()

	_ = CmdJoin(uErr.Srv, uErr, &irc.Message{Command: irc.JOIN, Params: []string{"#eng secret-join-key"}})

	assert.Contains(t, logBuf.String(), "Cannot join channel [redacted, 19B], id , err: [redacted, 39B]")
	assert.Contains(t, logBuf.String(), "473 testalice [redacted, 20B] :Cannot join channel (+i)")
	assert.NotContains(t, logBuf.String(), "secret-join-key")
	assert.NotContains(t, logBuf.String(), "join-denied-body")
	assert.Equal(t, []string{"#eng", "[redacted, 20B]"}, uErr.redactJoinTargetsForLog([]string{"#eng", "#eng secret-join-key"}))

	// 7. Rejected PASS/auto-login server notice (toUser == nil) redacts user-supplied server/URL credentials.
	logBuf.Reset()

	_ = rc.take()

	u.respondDisallowedServer(nil, "https://user:supersecret@evil.example?token=xyz", serviceRocketChat)

	wire = rc.take()
	assert.Contains(t, wire, "https://user:supersecret@evil.example?token=xyz")

	logged = logBuf.String()
	assert.Contains(t, logged, ":Rocket.Chat NOTICE * :*** not allowed to connect to [redacted, 47B]")
	assert.NotContains(t, logged, "supersecret")
	assert.NotContains(t, logged, "token=xyz")
}

func newBenchRedactUser(b *testing.B, toml string, cmds commands) (*server, *User) {
	b.Helper()

	cfgPath := filepath.Join(b.TempDir(), "matterircd.toml")

	err := os.WriteFile(cfgPath, []byte(toml), 0o600)
	if err != nil {
		b.Fatal(err)
	}

	testCfg, err := config.Load(cfgPath, pflag.NewFlagSet("bench-redact", pflag.ContinueOnError))
	if err != nil {
		b.Fatal(err)
	}

	testCfg.Close()

	srv, ok := ServerConfig{Name: "matterircd-bench", Version: "test", Commands: cmds}.Server().(*server)
	if !ok {
		b.Fatal("expected *server")
	}

	u := NewUserBridge(nil, srv, testCfg, nil)
	u.Conn = &captureAuditConn{}
	u.Nick = "me"

	return srv, u
}

func BenchmarkRedactionHotPaths(b *testing.B) {
	prevLogger := logger

	b.Cleanup(func() { SetLogger(prevLogger) })

	tiers := []struct {
		name  string
		level config.RedactLogLevel
		toml  string
	}{
		{name: "off", level: config.RedactLogOff, toml: "RedactMessageLogs = \"off\"\n"},
		{name: "content", level: config.RedactLogContent, toml: "RedactMessageLogs = \"content\"\n"},
		{name: "users", level: config.RedactLogUsers, toml: "RedactMessageLogs = \"users\"\n"},
		{name: "all", level: config.RedactLogAll, toml: "RedactMessageLogs = \"all\"\n"},
	}

	for _, tier := range tiers {
		for _, lvl := range []struct {
			name  string
			level logrus.Level
		}{
			{name: "info", level: logrus.InfoLevel},
			{name: "debug", level: logrus.DebugLevel},
		} {
			b.Run("outbound_"+lvl.name+"_"+tier.name, func(b *testing.B) {
				_, u := newBenchRedactUser(b, tier.toml, nil)

				l := logrus.New()
				l.SetOutput(io.Discard)
				l.SetLevel(lvl.level)
				SetLogger(logrus.NewEntry(l))

				msg := &irc.Message{
					Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.example"},
					Command:  irc.PRIVMSG,
					Params:   []string{"#general"},
					Trailing: "hello world this is a typical chat message payload for benchmarking",
				}

				b.ReportAllocs()
				b.ResetTimer()

				for range b.N {
					u.logOutboundMessage(msg, false)
				}
			})

			b.Run("inbound_"+lvl.name+"_"+tier.name, func(b *testing.B) {
				_, u := newBenchRedactUser(b, tier.toml, nil)

				l := logrus.New()
				l.SetOutput(io.Discard)
				l.SetLevel(lvl.level)
				SetLogger(logrus.NewEntry(l))

				msg := &irc.Message{
					Command:  irc.PRIVMSG,
					Params:   []string{"#general"},
					Trailing: "hello world this is a typical chat message payload for benchmarking",
				}

				b.ReportAllocs()
				b.ResetTimer()

				for range b.N {
					if logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
						_ = u.incomingLogLineFor(msg)
					}
				}
			})

			b.Run("runDecodedCommand_"+lvl.name+"_"+tier.name, func(b *testing.B) {
				srv, u := newBenchRedactUser(b, tier.toml, commands{
					irc.PRIVMSG: {
						Command: irc.PRIVMSG,
						Call:    func(_ Server, _ *User, _ *irc.Message) error { return nil },
					},
				})

				l := logrus.New()
				l.SetOutput(io.Discard)
				l.SetLevel(lvl.level)
				SetLogger(logrus.NewEntry(l))

				job := cmdJob{
					msg: &irc.Message{
						Command:  irc.PRIVMSG,
						Params:   []string{"#general"},
						Trailing: "hello world this is a typical chat message payload for benchmarking",
					},
				}

				b.ReportAllocs()
				b.ResetTimer()

				for range b.N {
					srv.runDecodedCommand(u, job)
				}
			})
		}

		b.Run("outbound_trace_only_353_debug_"+tier.name, func(b *testing.B) {
			_, u := newBenchRedactUser(b, tier.toml, nil)

			l := logrus.New()
			l.SetOutput(io.Discard)
			l.SetLevel(logrus.DebugLevel)
			SetLogger(logrus.NewEntry(l))

			msg := &irc.Message{
				Prefix:   u.Srv.Prefix(),
				Command:  irc.RPL_NAMREPLY,
				Params:   []string{"me", "=", "#general"},
				Trailing: "@alice +bob charlie",
			}

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				u.logOutboundMessage(msg, false)
			}
		})

		b.Run("runDecodedCommand_trace_only_ping_debug_"+tier.name, func(b *testing.B) {
			srv, u := newBenchRedactUser(b, tier.toml, commands{
				irc.PING: {
					Command: irc.PING,
					Call:    func(_ Server, _ *User, _ *irc.Message) error { return nil },
				},
			})

			l := logrus.New()
			l.SetOutput(io.Discard)
			l.SetLevel(logrus.DebugLevel)
			SetLogger(logrus.NewEntry(l))

			job := cmdJob{
				msg: &irc.Message{
					Command: irc.PING,
					Params:  []string{"matterircd"},
				},
			}

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				srv.runDecodedCommand(u, job)
			}
		})

		b.Run("redactLogID_uppercase_opaque_"+tier.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				_ = redactLogID(tier.level, "U0123ABCDE")
			}
		})
	}
}
