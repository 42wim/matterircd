package irckit

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

func TestRedactLogIDPreservesOpaqueAndRedactsHumanBearing(t *testing.T) {
	opaqueIDs := []string{
		"m45ssk4t4bfwufbghxnmj89d4a",
		"m45ssk4t4bfwufbghxnmj89d4a__bqfd9ihsb3ncu8dyqujge3emhr",
		"U0123ABCDE",
		"C0123ABCDE",
		"D0123ABCDE",
		"112918419302453837700",
		"AAAA3oYdFQ4",
		"8708ef7a-defd-42fa-982c-b9e7c3de28f3",
		"Q+s778Xb7FTVfP5vC27GvDNoKYxDZA18XyP/QfzAvtA=",
		"8:orgid:11111111-2222-3333-4444-555555555555",
		"19:abcdef0123456789@thread.tacv2",
		"123456789@lid",
		"120363012345678901@g.us",
	}

	for _, id := range opaqueIDs {
		for _, lvl := range []config.RedactLogLevel{config.RedactLogOff, config.RedactLogContent, config.RedactLogUsers, config.RedactLogAll} {
			assert.Equal(t, id, redactLogID(lvl, id), "opaque id=%q lvl=%s", id, lvl)
		}
	}

	// Hard PII (phones, WhatsApp phone JIDs, emails) redact at "content" as length markers and at "users"+ as u:<8hex>.
	hardPIIUsers := []string{
		"+61412345678",
		"61412345678@s.whatsapp.net",
		"61412345678@c.us",
		"61412345678@hosted",
		"alice.smith@corp.example.com",
	}
	for _, id := range hardPIIUsers {
		assert.Equal(t, id, redactLogID(config.RedactLogOff, id))
		assert.True(t, strings.HasPrefix(redactLogID(config.RedactLogContent, id), "[redacted, "), "content id=%q", id)
		assert.True(t, strings.HasPrefix(redactLogID(config.RedactLogUsers, id), "u:"), "users id=%q", id)
		assert.Equal(t, config.RedactLogUser(config.RedactLogAll, id), redactLogID(config.RedactLogAll, id), "all id=%q", id)
	}

	// Legacy WhatsApp creator-phone group JID redacts at "content" and becomes c:<8hex> at "all".
	legacyGroup := "61412345678-1700000000@g.us"
	assert.Equal(t, legacyGroup, redactLogID(config.RedactLogOff, legacyGroup))
	assert.True(t, strings.HasPrefix(redactLogID(config.RedactLogContent, legacyGroup), "[redacted, "))
	assert.True(t, strings.HasPrefix(redactLogID(config.RedactLogUsers, legacyGroup), "[redacted, "))
	assert.Equal(t, config.RedactLogChannel(config.RedactLogAll, legacyGroup), redactLogID(config.RedactLogAll, legacyGroup))

	// Matrix MXID and consumer Teams MRIs redact at "users"+.
	for _, id := range []string{"@alice:matrix.corp.example", "8:live:alice.handle", "19:8:live:alice_8:live:bob@unq.gbl.spaces"} {
		assert.Equal(t, id, redactLogID(config.RedactLogContent, id))
		assert.Equal(t, config.RedactLogUser(config.RedactLogUsers, id), redactLogID(config.RedactLogUsers, id))
	}

	// Matrix room ID with homeserver redacts at "all".
	roomID := "!secretRoom:matrix.corp.example"
	assert.Equal(t, roomID, redactLogID(config.RedactLogUsers, roomID))
	assert.Equal(t, config.RedactLogChannel(config.RedactLogAll, roomID), redactLogID(config.RedactLogAll, roomID))
}

func TestTieredOutboundWireRedaction(t *testing.T) {
	prevLogger := logger

	t.Cleanup(func() { SetLogger(prevLogger) })

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.TraceLevel)
	SetLogger(logrus.NewEntry(l))

	br := &replayTestBridge{protocol: serviceMattermost}
	uUsers, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"users\"\n", br)
	uAll, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"all\"\n", br)

	aliceUserTok := config.RedactLogUser(config.RedactLogUsers, "alice")
	aliceIdentTok := config.RedactLogUser(config.RedactLogUsers, "u-alice")
	meTok := config.RedactLogUser(config.RedactLogUsers, "me")
	bobTok := config.RedactLogUser(config.RedactLogUsers, "bob")
	chanTok := config.RedactLogChannel(config.RedactLogAll, "#secret-room")
	hostTok := config.RedactLogHost(config.RedactLogAll, "chat.corp.example")

	// 1. Standard PRIVMSG: "users" redacts nick+ident, preserves #channel and host; "all" redacts channel+host too.
	privMsg := &irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.corp.example"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#secret-room"},
		Trailing: "top-secret-body",
	}

	logBuf.Reset()
	uUsers.logOutboundMessage(privMsg, false)

	outUsers := logBuf.String()
	assert.Contains(t, outUsers, ":"+aliceUserTok+"!"+aliceIdentTok+"@chat.corp.example PRIVMSG #secret-room :[redacted, 15B]")
	assert.NotContains(t, outUsers, "alice")
	assert.NotContains(t, outUsers, "top-secret-body")

	logBuf.Reset()
	uAll.logOutboundMessage(privMsg, false)

	outAll := logBuf.String()
	assert.Contains(t, outAll, ":"+aliceUserTok+"!"+aliceIdentTok+"@"+hostTok+" PRIVMSG "+chanTok+" :[redacted, 15B]")
	assert.NotContains(t, outAll, "secret-room")
	assert.NotContains(t, outAll, "chat.corp.example")

	// 2. IRCv3 @time tagged PRIVMSG and @+typing TAGMSG rewrite embedded prefix.
	taggedPriv := &irc.Message{
		Command:  "@time=2027-01-02T10:00:00.000Z :alice!u-alice@chat.corp.example PRIVMSG",
		Params:   []string{"#secret-room"},
		Trailing: "tagged-secret",
	}

	logBuf.Reset()
	uAll.logOutboundMessage(taggedPriv, false)
	assert.Contains(t, logBuf.String(), "@time=2027-01-02T10:00:00.000Z :"+aliceUserTok+"!"+aliceIdentTok+"@"+hostTok+" PRIVMSG "+chanTok+" :[redacted, 13B]")

	typingMsg := &irc.Message{
		Command: "@+typing=active :alice!u-alice@chat.corp.example TAGMSG",
		Params:  []string{"me"},
	}

	logBuf.Reset()
	uAll.logOutboundMessage(typingMsg, false)
	assert.Contains(t, logBuf.String(), "@+typing=active :"+aliceUserTok+"!"+aliceIdentTok+"@"+hostTok+" TAGMSG "+meTok)

	// 3. &messages composite senders: nick/#channel AND collapsed DM nick/otherNick, keeping &messages and matterircd readable.
	compChan := &irc.Message{
		Prefix:   &irc.Prefix{Name: "alice/#secret-room", User: "alice/#secret-room", Host: uAll.Srv.Name()},
		Command:  irc.PRIVMSG,
		Params:   []string{"&messages"},
		Trailing: "unjoined-body",
	}

	logBuf.Reset()
	uAll.logOutboundMessage(compChan, false)
	assert.Contains(t, logBuf.String(), ":"+aliceUserTok+"/"+chanTok+"!"+aliceUserTok+"/"+chanTok+"@"+uAll.Srv.Name()+" PRIVMSG &messages :[redacted, 13B]")
	assert.NotContains(t, logBuf.String(), "alice")
	assert.NotContains(t, logBuf.String(), "secret-room")

	compDM := &irc.Message{
		Prefix:   &irc.Prefix{Name: "alice/bob", User: "alice/bob", Host: uUsers.Srv.Name()},
		Command:  irc.PRIVMSG,
		Params:   []string{"&messages"},
		Trailing: "collapsed-dm",
	}

	logBuf.Reset()
	uUsers.logOutboundMessage(compDM, false)
	assert.Contains(t, logBuf.String(), ":"+aliceUserTok+"/"+bobTok+"!"+aliceUserTok+"/"+bobTok+"@"+uUsers.Srv.Name()+" PRIVMSG &messages :[redacted, 12B]")
	assert.NotContains(t, logBuf.String(), "alice")
	assert.NotContains(t, logBuf.String(), "bob")

	// 4. Server, protocol-server, service-bot, and &users/&messages origins stay readable.
	srvNotice := &irc.Message{
		Prefix:   &irc.Prefix{Name: "Mattermost"},
		Command:  irc.NOTICE,
		Params:   []string{"*"},
		Trailing: "*** login OK (took 1.23s)",
	}

	logBuf.Reset()
	uAll.logOutboundMessage(srvNotice, false)
	assert.Contains(t, logBuf.String(), ":Mattermost NOTICE * :*** login OK (took 1.23s)")

	svcMsg := &irc.Message{
		Prefix:   &irc.Prefix{Name: serviceMattermost, User: serviceMattermost, Host: serviceName},
		Command:  irc.NOTICE,
		Params:   []string{"me"},
		Trailing: "service info",
	}

	logBuf.Reset()
	uAll.logOutboundMessage(svcMsg, false)
	assert.Contains(t, logBuf.String(), ":mattermost!mattermost@service NOTICE "+meTok+" :service info")

	// 5. opts.redactedTrailing and opts.redactNotice STILL pseudonymize Prefix and Params[0] at "users"/"all".
	logBuf.Reset()
	uAll.logOutboundMessageOpts(&irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.corp.example"},
		Command:  irc.NOTICE,
		Params:   []string{"me"},
		Trailing: "\x01PING secret\x01",
	}, false, outboundLogOpts{redactedTrailing: "\x01PING [redacted, 6B]\x01"})
	assert.Contains(t, logBuf.String(), ":"+aliceUserTok+"!"+aliceIdentTok+"@"+hostTok+" NOTICE "+meTok)
	assert.NotContains(t, logBuf.String(), "alice")
	assert.NotContains(t, logBuf.String(), " me ")

	// 6. Channel rename NOTICE from server targeting #secret-room redacts trailing AND channel target.
	logBuf.Reset()
	uAll.logOutboundMessage(&irc.Message{
		Prefix:   uAll.Srv.Prefix(),
		Command:  irc.NOTICE,
		Params:   []string{"#secret-room"},
		Trailing: "[SERVER NOTICE] You have been joined here because an existing channel was renamed to #secret-room (Display Name: Secret Room).",
	}, false)
	assert.NotContains(t, logBuf.String(), "secret-room")
	assert.NotContains(t, logBuf.String(), "Secret Room")
	assert.Contains(t, logBuf.String(), "NOTICE "+chanTok+" :[redacted,")

	// 7. Key IRC numerics: 001, 303, 311, 319, 332 (channel + DM), 341, 352, 353 (mode prefixes + service bot), 366, 401.
	numerics := []*irc.Message{
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_WELCOME, Params: []string{"me"}, Trailing: "Welcome! alice!u-alice@chat.corp.example"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_ISON, Params: []string{"me"}, Trailing: "alice mattermost bob"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_WHOISUSER, Params: []string{"me", "alice", "u-alice", "chat.corp.example", "*"}, Trailing: "Alice Real"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_WHOISUSER, Params: []string{"me", "mattermost", "mattermost", "service", "*"}, Trailing: "Service Bot"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_WHOISCHANNELS, Params: []string{"me", "alice"}, Trailing: "@#secret-room &messages &users"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_TOPIC, Params: []string{"me", "#secret-room"}, Trailing: "Secret Topic"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_TOPIC, Params: []string{"me", "alice"}, Trailing: "DM Topic"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_INVITING, Params: []string{"me", "bob", "#secret-room"}},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_WHOREPLY, Params: []string{"me", "#secret-room", "u-alice", "chat.corp.example", "matterircd", "alice", "H"}, Trailing: "0 Alice Real"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_NAMREPLY, Params: []string{"me", "=", "#secret-room"}, Trailing: "@alice +bob mattermost"},
		{Prefix: uAll.Srv.Prefix(), Command: irc.RPL_ENDOFNAMES, Params: []string{"me", "&users"}, Trailing: "End of /NAMES list."},
		{Prefix: uAll.Srv.Prefix(), Command: irc.ERR_NOSUCHNICK, Params: []string{"me", "bob"}, Trailing: "No such nick/channel"},
	}

	logBuf.Reset()

	for _, m := range numerics {
		uAll.logOutboundMessage(m, false)
	}

	numOut := logBuf.String()
	assert.Contains(t, numOut, "001 "+meTok+" :Welcome! "+aliceUserTok+"!"+aliceIdentTok+"@"+hostTok)
	assert.Contains(t, numOut, "303 "+meTok+" :"+aliceUserTok+" mattermost "+bobTok)
	assert.Contains(t, numOut, "311 "+meTok+" "+aliceUserTok+" "+aliceIdentTok+" "+hostTok+" * :[redacted, 10B]")
	assert.Contains(t, numOut, "311 "+meTok+" "+serviceMattermost+" "+serviceMattermost+" service * :[redacted, 11B]")
	assert.Contains(t, numOut, "319 "+meTok+" "+aliceUserTok+" :@"+chanTok+" &messages &users")
	assert.Contains(t, numOut, "332 "+meTok+" "+chanTok+" :[redacted, 12B]")
	assert.Contains(t, numOut, "332 "+meTok+" "+aliceUserTok+" :[redacted, 8B]")
	assert.Contains(t, numOut, "341 "+meTok+" "+bobTok+" "+chanTok)
	assert.Contains(t, numOut, "352 "+meTok+" "+chanTok+" "+aliceIdentTok+" "+hostTok+" matterircd "+aliceUserTok+" H :0 [redacted, 10B]")
	assert.Contains(t, numOut, "353 "+meTok+" = "+chanTok+" :@"+aliceUserTok+" +"+bobTok+" mattermost")
	assert.Contains(t, numOut, "366 "+meTok+" &users :End of /NAMES list.")
	assert.Contains(t, numOut, "401 "+meTok+" "+bobTok)
	assert.NotContains(t, numOut, "alice")
	assert.NotContains(t, numOut, "bob")
	assert.NotContains(t, numOut, "secret-room")
	assert.NotContains(t, numOut, "chat.corp.example")

	// 8. Non-service sender triggering isSensitiveServiceMsg still pseudonymizes msg.Name.
	logBuf.Reset()
	uUsers.logOutboundMessage(&irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.corp.example"},
		Command:  irc.NOTICE,
		Params:   []string{"me"},
		Trailing: "please visit and enter code 123456",
	}, false)
	assert.Contains(t, logBuf.String(), "-> NOTICE "+aliceUserTok+" [credentials redacted]")
	assert.NotContains(t, logBuf.String(), "alice")

	// 9. Trace-only commands skip redaction/logging when logger is at DebugLevel.
	l.SetLevel(logrus.DebugLevel)
	logBuf.Reset()
	uAll.logOutboundMessage(&irc.Message{
		Prefix:   uAll.Srv.Prefix(),
		Command:  irc.RPL_NAMREPLY,
		Params:   []string{"me", "=", "#secret-room"},
		Trailing: "@alice +bob",
	}, false)
	assert.Empty(t, logBuf.String())
}

func TestTieredInboundWireRedaction(t *testing.T) {
	br := &replayTestBridge{protocol: serviceMattermost}
	uUsers, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"users\"\n", br)
	uAll, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"all\"\n", br)

	hloeungTok := config.RedactLogUser(config.RedactLogUsers, "hloeung")
	aliceTok := config.RedactLogUser(config.RedactLogUsers, "alice")
	bobTok := config.RedactLogUser(config.RedactLogUsers, "bob")
	chanATok := config.RedactLogChannel(config.RedactLogAll, "#secret-a")
	chanBTok := config.RedactLogChannel(config.RedactLogAll, "#secret-b")
	localhostTok := config.RedactLogHost(config.RedactLogAll, "localhost")

	// 1. USER <user> <user> localhost :<real> must redact BOTH params[0] and params[1] at "users"!
	userMsg := &irc.Message{
		Command:  irc.USER,
		Params:   []string{"hloeung", "hloeung", "localhost"},
		Trailing: "Real Name",
	}
	lineUsers := uUsers.incomingLogLineFor(userMsg)
	assert.Equal(t, "<- USER "+hloeungTok+" "+hloeungTok+" localhost :[redacted, 9B]", lineUsers)
	assert.NotContains(t, lineUsers, "hloeung")

	lineAll := uAll.incomingLogLineFor(userMsg)
	assert.Equal(t, "<- USER "+hloeungTok+" "+hloeungTok+" "+localhostTok+" :[redacted, 9B]", lineAll)

	// RFC mode form: USER hloeung 0 * :Real Name keeps "0" and "*".
	userRFC := &irc.Message{
		Command:  irc.USER,
		Params:   []string{"hloeung", "0", "*"},
		Trailing: "Real Name",
	}
	assert.Equal(t, "<- USER "+hloeungTok+" 0 * :[redacted, 9B]", uAll.incomingLogLineFor(userRFC))

	// 2. Comma-separated PRIVMSG targets, service bot target, and @tags-prefixed commands.
	multiPriv := &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"#secret-a,alice,mattermost,&messages"},
		Trailing: "secret text",
	}
	assert.Equal(t, "<- PRIVMSG "+chanATok+","+aliceTok+",mattermost,&messages :[redacted, 11B]", uAll.incomingLogLineFor(multiPriv))

	taggedPriv := &irc.Message{
		Command:  "@+draft/reply=p123",
		Params:   []string{"PRIVMSG", "#secret-a"},
		Trailing: "thread reply",
	}
	assert.Equal(t, "<- @+draft/reply=p123 PRIVMSG "+chanATok+" :[redacted, 12B]", uAll.incomingLogLineFor(taggedPriv))

	// 3. JOIN (params + trailing-only), PART, MODE, NICK, WHO, WHOIS, INVITE, KICK, ISON, PASS with client Prefix.
	assert.Equal(t, "<- JOIN "+chanATok+","+chanBTok+",&messages", uAll.incomingLogLineFor(&irc.Message{
		Command: irc.JOIN,
		Params:  []string{"#secret-a,#secret-b,&messages"},
	}))
	assert.Equal(t, "<- JOIN :"+chanATok+","+chanBTok, uAll.incomingLogLineFor(&irc.Message{
		Command:  irc.JOIN,
		Trailing: "#secret-a,#secret-b",
	}))
	assert.Equal(t, "<- JOIN 0", uAll.incomingLogLineFor(&irc.Message{
		Command: irc.JOIN,
		Params:  []string{"0"},
	}))
	assert.Equal(t, "<- PART "+chanATok+" :[redacted, 7B]", uAll.incomingLogLineFor(&irc.Message{
		Command:  irc.PART,
		Params:   []string{"#secret-a"},
		Trailing: "leaving",
	}))
	assert.Equal(t, "<- MODE "+chanATok+" +o "+aliceTok, uAll.incomingLogLineFor(&irc.Message{
		Command: irc.MODE,
		Params:  []string{"#secret-a", "+o", "alice"},
	}))
	assert.Equal(t, "<- NICK "+aliceTok, uAll.incomingLogLineFor(&irc.Message{
		Command: irc.NICK,
		Params:  []string{"alice"},
	}))
	assert.Equal(t, "<- WHO "+aliceTok, uAll.incomingLogLineFor(&irc.Message{
		Command: irc.WHO,
		Params:  []string{"alice"},
	}))
	assert.Equal(t, "<- WHOIS "+aliceTok+","+bobTok, uAll.incomingLogLineFor(&irc.Message{
		Command: irc.WHOIS,
		Params:  []string{"alice,bob"},
	}))
	assert.Equal(t, "<- INVITE "+bobTok+" "+chanATok, uAll.incomingLogLineFor(&irc.Message{
		Command: irc.INVITE,
		Params:  []string{"bob", "#secret-a"},
	}))
	assert.Equal(t, "<- KICK "+chanATok+" "+aliceTok+","+bobTok+" :[redacted, 6B]", uAll.incomingLogLineFor(&irc.Message{
		Command:  irc.KICK,
		Params:   []string{"#secret-a", "alice,bob"},
		Trailing: "kicked",
	}))
	assert.Equal(t, "<- ISON "+aliceTok+" mattermost "+bobTok, uAll.incomingLogLineFor(&irc.Message{
		Command: irc.ISON,
		Params:  []string{"alice", "mattermost", "bob"},
	}))
	assert.Equal(t, "<- :"+aliceTok+" PASS <redacted>", uAll.incomingLogLineFor(&irc.Message{
		Prefix:  &irc.Prefix{Name: "alice"},
		Command: irc.PASS,
		Params:  []string{"super-secret-pass"},
	}))

	// 4. Server handler error redacts u.ID() and logMsg.
	prevLogger := logger

	t.Cleanup(func() { SetLogger(prevLogger) })

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.DebugLevel)
	SetLogger(logrus.NewEntry(l))

	srv, ok := uAll.Srv.(*server)
	assert.True(t, ok)

	uAll.User = "hloeung"

	origMsg := &irc.Message{Command: irc.PRIVMSG, Params: []string{"#secret-a"}, Trailing: "failing payload"}
	srv.logDecodedCommandOutcome(uAll, irc.PRIVMSG, origMsg, origMsg, origMsg, *origMsg, errors.New("boom secret"))
	assert.Contains(t, logBuf.String(), "handler error for "+hloeungTok)
	assert.Contains(t, logBuf.String(), chanATok)
	assert.NotContains(t, logBuf.String(), "hloeung")
	assert.NotContains(t, logBuf.String(), "secret-a")
	assert.NotContains(t, logBuf.String(), "failing payload")
	assert.NotContains(t, logBuf.String(), "boom secret")
}

func TestTieredBridgeEventsChannelInfoAndHelpers(t *testing.T) {
	aliceTok := config.RedactLogUser(config.RedactLogUsers, "alice")
	bobTok := config.RedactLogUser(config.RedactLogUsers, "bob")
	chanTok := config.RedactLogChannel(config.RedactLogAll, "secret-project")
	hostTok := config.RedactLogHost(config.RedactLogAll, "llm.internal.corp:8443")

	// Bridge event trace keeps opaque IDs, pseudonymizes human names at "users"/"all".
	dmEv := &bridge.Event{
		Type: "direct_message",
		Data: &bridge.DirectMessageEvent{
			ChannelID: "m45ssk4t4bfwufbghxnmj89d4a",
			MessageID: "msg-1",
			Sender:    &bridge.UserInfo{Nick: "alice"},
			Receiver:  &bridge.UserInfo{Nick: "bob"},
			Text:      "private dm text",
		},
	}
	dmContent := formatRedactedBridgeEventWithLevel(config.RedactLogContent, dmEv)
	assert.Contains(t, dmContent, "channel=m45ssk4t4bfwufbghxnmj89d4a")
	assert.Contains(t, dmContent, "sender=alice")
	assert.NotContains(t, dmContent, "private dm text")

	dmUsers := formatRedactedBridgeEventWithLevel(config.RedactLogUsers, dmEv)
	assert.Contains(t, dmUsers, "channel=m45ssk4t4bfwufbghxnmj89d4a")
	assert.Contains(t, dmUsers, "sender="+aliceTok)
	assert.Contains(t, dmUsers, "receiver="+bobTok)
	assert.NotContains(t, dmUsers, "alice")
	assert.NotContains(t, dmUsers, "bob")

	inviteEv := &bridge.Event{
		Type: "channel_invite",
		Data: &bridge.ChannelInviteEvent{
			ChannelID: "!room1:corp.example",
			Name:      "secret-project",
			Direct:    false,
			Inviter:   &bridge.UserInfo{Nick: "alice"},
			Reason:    "join us",
		},
	}
	inviteAll := formatRedactedBridgeEventWithLevel(config.RedactLogAll, inviteEv)
	assert.Contains(t, inviteAll, "name="+chanTok)
	assert.Contains(t, inviteAll, "inviter="+aliceTok)
	assert.NotContains(t, inviteAll, "secret-project")
	assert.NotContains(t, inviteAll, "corp.example")
	assert.NotContains(t, inviteAll, "join us")

	// formatChannelInfoForLog preserves opaque IDs, redacts DM DisplayName at "content"+ and channel names at "all".
	chInfo := &bridge.ChannelInfo{
		Name:        "secret-project",
		ID:          "AAQARrtBpnQ",
		TeamID:      "sqmc4sz45prypmkfctwynm5yjr",
		Private:     true,
		DisplayName: "Secret Project",
	}
	chUsers := formatChannelInfoForLog(config.RedactLogUsers, chInfo)
	assert.Contains(t, chUsers, `Name:"secret-project"`)
	assert.Contains(t, chUsers, `ID:"AAQARrtBpnQ"`)

	chAll := formatChannelInfoForLog(config.RedactLogAll, chInfo)
	assert.Contains(t, chAll, `Name:"`+chanTok+`"`)
	assert.Contains(t, chAll, `ID:"AAQARrtBpnQ"`)
	assert.Contains(t, chAll, `TeamID:"sqmc4sz45prypmkfctwynm5yjr"`)
	assert.NotContains(t, chAll, "Secret Project")

	dmInfo := &bridge.ChannelInfo{
		Name:        "61412345678@s.whatsapp.net",
		ID:          "61412345678@s.whatsapp.net",
		DM:          true,
		DisplayName: "Alice Smith",
	}
	dmInfoContent := formatChannelInfoForLog(config.RedactLogContent, dmInfo)
	assert.NotContains(t, dmInfoContent, "61412345678")
	assert.NotContains(t, dmInfoContent, "Alice Smith")

	// URL host, bucket name, and AI context label helpers.
	assert.Equal(t, "https://"+hostTok+"/v1/chat", redactURLHostForLog(config.RedactLogAll, "https://llm.internal.corp:8443/v1/chat"))
	assert.Equal(t, "https://llm.internal.corp:8443/v1/chat", redactURLHostForLog(config.RedactLogUsers, "https://llm.internal.corp:8443/v1/chat"))
	assert.Equal(t, "mattermost:"+aliceTok, redactBucketNameForLog(config.RedactLogUsers, "mattermost:alice"))
	assert.Equal(t, "mattermost:alice", redactBucketNameForLog(config.RedactLogContent, "mattermost:alice"))

	br := &replayTestBridge{protocol: serviceMattermost}
	uAll, _ := newRecordingTestUserBridge(t, "RedactMessageLogs = \"all\"\n", br)
	assert.Equal(t, "@"+aliceTok, uAll.redactAIContextLabelForLog(config.RedactLogUsers, "@alice"))
	assert.Equal(t, "#"+chanTok, uAll.redactAIContextLabelForLog(config.RedactLogAll, "#secret-project"))
	assert.Equal(t, []string{"#" + chanTok, "&messages"}, uAll.redactJoinTargetsForLog([]string{"#secret-project", "&messages"}))
}

func TestTieredRedactionZeroAllocWhenDisabled(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	prevLogger := logger

	t.Cleanup(func() { SetLogger(prevLogger) })

	l := logrus.New()
	l.SetOutput(io.Discard)
	l.SetLevel(logrus.InfoLevel)
	SetLogger(logrus.NewEntry(l))

	br := &replayTestBridge{protocol: serviceMattermost}
	uOff, _ := newRecordingTestUserBridge(t, "RedactMessageLogs = \"off\"\n", br)
	uAll, _ := newRecordingTestUserBridge(t, "RedactMessageLogs = \"all\"\n", br)

	outMsg := &irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.corp.example"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#secret-room"},
		Trailing: "hello world",
	}
	inMsg := &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"#secret-room"},
		Trailing: "hello world",
	}

	// InfoLevel + RedactMessageLogs="all" allocates 0 times on outbound wire hot path.
	allocs := testing.AllocsPerRun(100, func() {
		uAll.logOutboundMessage(outMsg, false)
	})
	assert.Zero(t, allocs, "outbound wire at InfoLevel")

	// Trace-only command at DebugLevel allocates 0 times even with RedactMessageLogs="all".
	l.SetLevel(logrus.DebugLevel)

	namesMsg := &irc.Message{
		Prefix:   uAll.Srv.Prefix(),
		Command:  irc.RPL_NAMREPLY,
		Params:   []string{"me", "=", "#secret-room"},
		Trailing: "@alice +bob",
	}

	allocs = testing.AllocsPerRun(100, func() {
		uAll.logOutboundMessage(namesMsg, false)
	})
	assert.Zero(t, allocs, "trace-only 353 at DebugLevel")

	// Opaque ID fast path allocates 0 times even at "all".
	allocs = testing.AllocsPerRun(100, func() {
		_ = redactLogID(config.RedactLogAll, "m45ssk4t4bfwufbghxnmj89d4a")
		_ = uOff.redactOutboundIdentitiesForLog(outMsg, config.RedactLogOff)
		_ = uOff.redactInboundIdentitiesForLog(inMsg, config.RedactLogOff)
	})
	assert.Zero(t, allocs, "opaque ID & disabled identity helpers")
}
