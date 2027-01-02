package irckit

import (
	"bytes"
	"context"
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
		"123456789@hosted.lid",
		"120363012345678901@g.us",
	}

	for _, id := range opaqueIDs {
		for _, lvl := range []config.RedactLogLevel{config.RedactLogOff, config.RedactLogContent, config.RedactLogUsers, config.RedactLogAll} {
			assert.Equal(t, id, redactLogID(lvl, id), "opaque id=%q lvl=%s", id, lvl)
		}
	}

	// Hard PII (phones, Teams PSTN phone MRIs, WhatsApp phone JIDs, emails) redact at "content" as length markers and at "users"+ as u:<8hex>.
	hardPIIUsers := []string{
		"+61412345678",
		"4:+61412345678",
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

	// Matrix MXID preserves homeserver domain at "users" and redacts both localpart and homeserver at "all".
	mxid := "@alice:matrix.corp.example"
	assert.Equal(t, mxid, redactLogID(config.RedactLogContent, mxid))
	assert.Equal(t, "@"+config.RedactLogUser(config.RedactLogUsers, "alice")+":matrix.corp.example", redactLogID(config.RedactLogUsers, mxid))
	assert.Equal(t, "@"+config.RedactLogUser(config.RedactLogAll, "alice")+":"+config.RedactLogHost(config.RedactLogAll, "matrix.corp.example"), redactLogID(config.RedactLogAll, mxid))

	// Consumer Teams MRIs redact at "users"+.
	for _, id := range []string{"8:live:alice.handle", "19:8:live:alice_8:live:bob@unq.gbl.spaces"} {
		assert.Equal(t, id, redactLogID(config.RedactLogContent, id))
		assert.Equal(t, config.RedactLogUser(config.RedactLogUsers, id), redactLogID(config.RedactLogUsers, id))
	}

	// Matrix room ID, room alias, and v1/v2 event IDs redact homeserver/room info at "all".
	roomID := "!secretRoom:matrix.corp.example"
	assert.Equal(t, roomID, redactLogID(config.RedactLogUsers, roomID))
	assert.Equal(t, config.RedactLogChannel(config.RedactLogAll, roomID), redactLogID(config.RedactLogAll, roomID))

	roomAlias := "#secret-alias:matrix.corp.example"
	assert.Equal(t, roomAlias, redactLogID(config.RedactLogUsers, roomAlias))
	assert.Equal(t, config.RedactLogChannel(config.RedactLogAll, roomAlias), redactLogID(config.RedactLogAll, roomAlias))

	matrixEvt := "$evt123:matrix.corp.example"
	assert.Equal(t, matrixEvt, redactLogID(config.RedactLogUsers, matrixEvt))
	assert.Equal(t, "$evt123:"+config.RedactLogHost(config.RedactLogAll, "matrix.corp.example"), redactLogID(config.RedactLogAll, matrixEvt))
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

	logBuf.Reset()
	uAll.logOutboundMessageOpts(&irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.corp.example"},
		Command:  irc.NOTICE,
		Params:   []string{"me"},
		Trailing: "*** private notice body",
	}, false, outboundLogOpts{redactNotice: true})
	assert.Contains(t, logBuf.String(), ":"+aliceUserTok+"!"+aliceIdentTok+"@"+hostTok+" NOTICE "+meTok+" :*** [redacted,")
	assert.NotContains(t, logBuf.String(), "alice")
	assert.NotContains(t, logBuf.String(), "private notice body")

	// 5b. ERR_ERRONEUSNICKNAME (432) preserves static message but redacts raw backend error trailing.
	logBuf.Reset()
	uAll.logOutboundMessage(&irc.Message{
		Prefix:   uAll.Srv.Prefix(),
		Command:  irc.ERR_ERRONEUSNICKNAME,
		Params:   []string{"me", "badnick"},
		Trailing: "Erroneous nickname",
	}, false)
	assert.Contains(t, logBuf.String(), "432 "+meTok+" "+config.RedactLogUser(config.RedactLogAll, "badnick")+" :Erroneous nickname")
	assert.NotContains(t, logBuf.String(), "badnick")

	logBuf.Reset()
	uAll.logOutboundMessage(&irc.Message{
		Prefix:   uAll.Srv.Prefix(),
		Command:  irc.ERR_ERRONEUSNICKNAME,
		Params:   []string{"me", "badnick"},
		Trailing: `HTTP 400: username "badnick" already reserved by Alice Corp`,
	}, false)
	assert.Contains(t, logBuf.String(), "432 "+meTok+" "+config.RedactLogUser(config.RedactLogAll, "badnick")+" :[redacted,")
	assert.NotContains(t, logBuf.String(), "badnick")
	assert.NotContains(t, logBuf.String(), "Alice Corp")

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
	srv.logDecodedCommandOutcome(uAll, irc.PRIVMSG, origMsg, origMsg, origMsg, *origMsg, config.RedactLogOff, errors.New("boom secret"))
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
	assert.Equal(t, "https://"+hostTok+"/v1/chat", config.RedactLogURLHost(config.RedactLogAll, "https://llm.internal.corp:8443/v1/chat"))
	assert.Equal(t, "https://llm.internal.corp:8443/v1/chat", config.RedactLogURLHost(config.RedactLogUsers, "https://llm.internal.corp:8443/v1/chat"))
	assert.Equal(t, "<invalid-url>", config.RedactLogURLHost(config.RedactLogAll, "<invalid-url>"))
	assert.Equal(t, "mattermost:"+aliceTok, redactBucketNameForLog(config.RedactLogUsers, "mattermost:alice"))
	assert.Equal(t, "mattermost:alice", redactBucketNameForLog(config.RedactLogContent, "mattermost:alice"))

	br := &replayTestBridge{protocol: serviceMattermost}
	uAll, _ := newRecordingTestUserBridge(t, "RedactMessageLogs = \"all\"\n", br)
	assert.Equal(t, "@"+aliceTok, uAll.redactAIContextLabelForLog(config.RedactLogUsers, "@alice"))
	assert.Equal(t, "#"+chanTok, uAll.redactAIContextLabelForLog(config.RedactLogAll, "#secret-project"))
	assert.Equal(t, "thread q3kz9abcdef", uAll.redactAIContextLabelForLog(config.RedactLogAll, "thread q3kz9abcdef"))
	assert.Equal(t, "thread evt123:"+config.RedactLogHost(config.RedactLogAll, "matrix.corp.example"), uAll.redactAIContextLabelForLog(config.RedactLogAll, "thread evt123:matrix.corp.example"))
	assert.Equal(t, "thread evt123:matrix.corp.example", uAll.redactAIContextLabelForLog(config.RedactLogUsers, "thread evt123:matrix.corp.example"))
	assert.True(t, strings.HasPrefix(uAll.redactAIContextLabelForLog(config.RedactLogContent, "@+61412345678"), "@[redacted, "))
	assert.NotContains(t, uAll.redactAIContextLabelForLog(config.RedactLogContent, "@+61412345678"), "61412345678")
	assert.NotContains(t, uAll.redactAIContextLabelForLog(config.RedactLogContent, "@alice@corp.example"), "corp.example")
	assert.Equal(t, []string{"#" + chanTok, "&messages"}, uAll.redactJoinTargetsForLog([]string{"#secret-project", "&messages"}))
}

func TestTieredReviewRegressions(t *testing.T) {
	prevLogger := logger

	t.Cleanup(func() { SetLogger(prevLogger) })

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.TraceLevel)
	SetLogger(logrus.NewEntry(l))

	br := &replayTestBridge{protocol: serviceMattermost}
	uContent, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", br)
	uUsers, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"users\"\n", br)
	uAll, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"all\"\n", br)

	aliceTok := config.RedactLogUser(config.RedactLogAll, "alice")
	bobTok := config.RedactLogUser(config.RedactLogAll, "bob")
	chanTok := config.RedactLogChannel(config.RedactLogAll, "#secret-room")
	hostTok := config.RedactLogHost(config.RedactLogAll, "matrix.corp.example")

	// 1. RFC 2812 colon-prefixed trailing parameters never leak nicks/channels at "users"/"all".
	rfcTrailingCases := []struct {
		name           string
		raw            string
		mustNotContain []string
		mustContain    []string
	}{
		{"WHOIS server :nick", "WHOIS matterircd :alice", []string{"alice"}, []string{"matterircd", ":" + aliceTok}},
		{"WHOIS nick :nick", "WHOIS alice :alice", []string{"alice"}, []string{aliceTok + " :" + aliceTok}},
		{"WHOIS 2 params :nick", "WHOIS matterircd alice :bob", []string{"alice", "bob"}, []string{aliceTok, ":" + bobTok}},
		{"ISON param :nicks", "ISON alice :bob charlie", []string{"alice", "bob", "charlie"}, []string{aliceTok, bobTok}},
		{"INVITE nick :#chan", "INVITE bob :#secret-room", []string{"bob", "secret-room"}, []string{bobTok, ":" + chanTok}},
		{"MODE :nick", "MODE :alice", []string{"alice"}, []string{":" + aliceTok}},
		{"MODE :#chan", "MODE :#secret-room", []string{"secret-room"}, []string{":" + chanTok}},
		{"MODE #chan +o :nick", "MODE #secret-room +o :alice", []string{"secret-room", "alice"}, []string{chanTok, "+o :" + aliceTok}},
		{"WHO :nick", "WHO :alice", []string{"alice"}, []string{":" + aliceTok}},
		{"WHO :#chan", "WHO :#secret-room", []string{"secret-room"}, []string{":" + chanTok}},
		{"TAGMSG :nick", "@+typing=active TAGMSG :alice", []string{"alice"}, []string{"@+typing=active", ":" + aliceTok}},
		{"TAGMSG :#chan", "@+typing=active TAGMSG :#secret-room", []string{"secret-room"}, []string{"@+typing=active", ":" + chanTok}},
		{"NICK with extra trailing", "NICK alice :extra-secret", []string{"alice", "extra-secret"}, []string{aliceTok, "[redacted,"}},
		{"NAMES with extra trailing", "NAMES #secret-room :extra-secret", []string{"secret-room", "extra-secret"}, []string{chanTok, "[redacted,"}},
		{"INVITE with extra trailing", "INVITE bob #secret-room :extra-secret", []string{"bob", "secret-room", "extra-secret"}, []string{bobTok, chanTok, "[redacted,"}},
	}

	for _, tc := range rfcTrailingCases {
		line := uAll.incomingLogLineFor(irc.ParseMessage(tc.raw))
		for _, bad := range tc.mustNotContain {
			assert.NotContains(t, line, bad, "case=%s line=%q", tc.name, line)
		}

		for _, want := range tc.mustContain {
			assert.Contains(t, line, want, "case=%s line=%q", tc.name, line)
		}
	}

	// 2. Multi-space IRCv3 @tags never overwrite the command word or leak targets.
	for _, raw := range []string{
		"@foo=bar  JOIN #secret-room",
		"@foo=bar  PART #secret-room",
		"@foo=bar  TOPIC #secret-room",
		"@foo=bar  PRIVMSG alice",
		"@foo=bar  KICK #secret-room bob",
		"@foo=bar  USER alice0 alice1 corp.example",
	} {
		line := uAll.incomingLogLineFor(irc.ParseMessage(raw))
		assert.NotContains(t, line, "secret-room", "raw=%q line=%q", raw, line)
		assert.NotContains(t, line, "alice", "raw=%q line=%q", raw, line)
		assert.NotContains(t, line, "bob", "raw=%q line=%q", raw, line)
		assert.NotContains(t, line, "corp.example", "raw=%q line=%q", raw, line)
		assert.NotContains(t, line, "bar", "raw=%q line=%q", raw, line)

		// Even direct redactInboundIdentitiesForLog uses actual command offset.
		direct := uAll.redactInboundIdentitiesForLog(irc.ParseMessage(raw), config.RedactLogAll).String()
		assert.NotContains(t, direct, "secret-room", "direct raw=%q line=%q", raw, direct)
		assert.NotContains(t, direct, "alice", "direct raw=%q line=%q", raw, direct)
		assert.NotContains(t, direct, "bob", "direct raw=%q line=%q", raw, direct)
		assert.NotContains(t, direct, "corp.example", "direct raw=%q line=%q", raw, direct)
	}

	// 3. IRCv3 client tags and Matrix thread IDs are redacted across inbound, outbound, and typing logs.
	assert.NotContains(t, uContent.incomingLogLineFor(irc.ParseMessage("@+draft/react=secret_emoji TAGMSG #secret-room")), "secret_emoji")
	assert.NotContains(t, uContent.incomingLogLineFor(irc.ParseMessage("@+draft/channel-context=#hidden-ctx PRIVMSG #general :hi")), "hidden-ctx")
	assert.NotContains(t, uContent.incomingLogLineFor(irc.ParseMessage("@time=secret_pw PRIVMSG #general :hi")), "secret_pw")
	assert.NotContains(t, uContent.incomingLogLineFor(irc.ParseMessage("@+typing=secret_pw TAGMSG #general")), "secret_pw")
	assert.Contains(t, uContent.incomingLogLineFor(irc.ParseMessage("@time=2026-01-02T03:04:05.000Z PRIVMSG #general :hi")), "@time=2026-01-02T03:04:05.000Z")

	// Prefix + tag on sensitive PASS redacts both prefix and secret tag value.
	passWithTag := &irc.Message{
		Prefix:  &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"},
		Command: "@+secret=tok",
		Params:  []string{irc.PASS, "mypass"},
	}
	passLine := uAll.incomingLogLineFor(passWithTag)
	assert.NotContains(t, passLine, "alice")
	assert.NotContains(t, passLine, "tok")
	assert.NotContains(t, passLine, "mypass")
	assert.Contains(t, passLine, "@+secret=[redacted, 3B]")

	// Matrix v1/v2 thread ID in +draft/thread tag and TAGMSG Params[1] redacts homeserver at "all".
	inThreadTag := uAll.incomingLogLineFor(irc.ParseMessage("@+typing=active;+draft/thread=$evt123:matrix.corp.example TAGMSG #secret-room"))
	assert.Contains(t, inThreadTag, "@+typing=active;+draft/thread=$evt123:"+hostTok)
	assert.NotContains(t, inThreadTag, "matrix.corp.example")
	assert.NotContains(t, inThreadTag, "secret-room")

	tagMsgWithParam := uAll.redactInboundIdentitiesForLog(&irc.Message{
		Command: cmdTagMsg,
		Params:  []string{"#secret-room", "$evt123:matrix.corp.example"},
	}, config.RedactLogAll)
	assert.Equal(t, chanTok, tagMsgWithParam.Params[0])
	assert.Equal(t, "$evt123:"+hostTok, tagMsgWithParam.Params[1])

	typingCmd := "@+typing=active;+draft/thread=$evt123:matrix.corp.example :alice!u-alice@matrix.corp.example TAGMSG"
	redactedTyping := uAll.redactTypingCmdForLog(config.RedactLogAll, typingCmd)
	assert.Contains(t, redactedTyping, "+draft/thread=$evt123:"+hostTok)
	assert.NotContains(t, redactedTyping, "alice")
	assert.NotContains(t, redactedTyping, "matrix.corp.example")

	// 4. Trailing-only JOIN/PART never double-redacts [redacted, NB] into bogus channel pseudonyms.
	joinKeyLine := uAll.incomingLogLineFor(irc.ParseMessage("JOIN :#secret-room secretkey"))
	assert.Equal(t, "<- JOIN :[redacted, 22B]", joinKeyLine)

	partReasonLine := uAll.incomingLogLineFor(irc.ParseMessage("PART :#secret-room goodbye"))
	assert.Equal(t, "<- PART :[redacted, 20B]", partReasonLine)

	partChanOnlyAll := uAll.incomingLogLineFor(irc.ParseMessage("PART :#secret-room"))
	assert.Equal(t, "<- PART :"+chanTok, partChanOnlyAll)
	assert.Equal(t, "<- PART :#secret-room", uContent.incomingLogLineFor(irc.ParseMessage("PART :#secret-room")))

	// 5. WhatsApp phone JID in u.ID() is redacted at "content" in logDecodedCommandOutcome and queue drop,
	// and malformed/tagged msg.Command values are redacted on queue drop even at "off".
	srv, ok := uContent.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	uContent.User = "61412345678@s.whatsapp.net"

	logBuf.Reset()

	failMsg := &irc.Message{Command: irc.PRIVMSG, Params: []string{"#general"}, Trailing: "secret"}
	srv.logDecodedCommandOutcome(uContent, irc.PRIVMSG, failMsg, failMsg, failMsg, *failMsg, config.RedactLogOff, errors.New("boom"))
	assert.NotContains(t, logBuf.String(), "61412345678")
	assert.Contains(t, logBuf.String(), "handler error for [redacted, 26B]")

	assert.Equal(t, irc.PRIVMSG, redactDroppedCommandForLog(&irc.Message{Command: irc.PRIVMSG}, config.RedactLogAll))
	assert.Equal(t, redactedParam, redactDroppedCommandForLog(irc.ParseMessage(" PASS supersecret"), config.RedactLogOff))
	assert.True(t, strings.HasPrefix(redactDroppedCommandForLog(irc.ParseMessage(" PASS supersecret"), config.RedactLogContent), "[redacted, "))
	assert.NotContains(t, redactDroppedCommandForLog(irc.ParseMessage("@+secret=val"), config.RedactLogAll), "val")
	assert.Equal(t, redactedParam, redactDroppedCommandForLog(irc.ParseMessage("@+secret=val"), config.RedactLogOff))

	// 5b. Outbound NICK, JOIN, PART, TOPIC, INVITE, KICK, MODE, CAP, 333, and composite &messages senders.
	outboundExtra := []*irc.Message{
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.NICK, Params: []string{"bob"}},
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.NICK, Trailing: "bob"},
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.JOIN, Params: []string{"#secret-room"}},
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.PART, Params: []string{"#secret-room"}, Trailing: "leaving"},
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.TOPIC, Params: []string{"#secret-room"}, Trailing: "new topic"},
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.INVITE, Params: []string{"bob", "#secret-room"}},
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.KICK, Params: []string{"#secret-room", "bob"}, Trailing: "bye"},
		{Prefix: &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}, Command: irc.MODE, Params: []string{"#secret-room", "+o", "bob"}},
		{Prefix: uAll.Srv.Prefix(), Command: "CAP", Params: []string{"alice", "ACK"}, Trailing: "server-time"},
		{Prefix: uAll.Srv.Prefix(), Command: "333", Params: []string{"me", "#secret-room", "alice", "1700000000"}},
		{Prefix: &irc.Prefix{Name: "system/#secret-room", User: "system/#secret-room", Host: "matrix.corp.example"}, Command: irc.PRIVMSG, Params: []string{"&messages"}, Trailing: "sys"},
		{Prefix: &irc.Prefix{Name: "alice/#team/secret-room", User: "alice/#team/secret-room", Host: "matrix.corp.example"}, Command: irc.PRIVMSG, Params: []string{"&messages"}, Trailing: "msg"},
	}
	for _, m := range outboundExtra {
		logBuf.Reset()
		uAll.logOutboundMessage(m, false)

		logged := logBuf.String()
		assert.NotContains(t, logged, "alice", "cmd=%s logged=%q", m.Command, logged)
		assert.NotContains(t, logged, "bob", "cmd=%s logged=%q", m.Command, logged)
		assert.NotContains(t, logged, "secret-room", "cmd=%s logged=%q", m.Command, logged)
		assert.NotContains(t, logged, "matrix.corp.example", "cmd=%s logged=%q", m.Command, logged)
	}

	// 6. DM/GM participant usernames (Slack MpIM, Rocket.Chat GM/DM) and Matrix Space TeamID are redacted.
	mpim := &bridge.ChannelInfo{Name: "mpdm-alice--bob--carol-1", ID: "G01234567", DM: true, DisplayName: "mpdm-alice--bob--carol-1"}
	mpimUsers := formatChannelInfoForLog(config.RedactLogUsers, mpim)
	assert.NotContains(t, mpimUsers, "alice")
	assert.NotContains(t, mpimUsers, "bob")
	assert.Contains(t, mpimUsers, `ID:"G01234567"`)
	assert.NotContains(t, uUsers.formatGMChannelDesc(mpim), "alice")

	rcUnnamedGM := &bridge.ChannelInfo{Name: "dm-alice-bob", ID: "rcRoom123", DM: true}
	assert.NotContains(t, uUsers.formatChannelDesc(t.Context(), br, rcUnnamedGM), "alice")
	assert.NotContains(t, uUsers.formatCachedChannelDesc(br, rcUnnamedGM), "alice")

	rcDMFullName := &bridge.ChannelInfo{Name: "Alice Smith", ID: "rcDM1", DM: true}
	assert.NotContains(t, formatChannelInfoForLog(config.RedactLogContent, rcDMFullName), "Alice Smith")

	mmOpaqueDM := &bridge.ChannelInfo{
		Name: "m45ssk4t4bfwufbghxnmj89d4a__bqfd9ihsb3ncu8dyqujge3emhr",
		ID:   "ch-mm-dm",
		DM:   true,
	}
	assert.Contains(t, formatChannelInfoForLog(config.RedactLogAll, mmOpaqueDM), "m45ssk4t4bfwufbghxnmj89d4a__bqfd9ihsb3ncu8dyqujge3emhr")

	matrixSpaceCh := &bridge.ChannelInfo{
		Name:   "general",
		ID:     "!room1:matrix.corp.example",
		TeamID: "!space1:matrix.corp.example",
	}
	matrixChAll := formatChannelInfoForLog(config.RedactLogAll, matrixSpaceCh)
	assert.NotContains(t, matrixChAll, "matrix.corp.example")
	assert.Contains(t, matrixChAll, `TeamID:"`+config.RedactLogChannel(config.RedactLogAll, "!space1:matrix.corp.example")+`"`)

	// 7. CmdPrivMsg bare @@$... thread ID is redacted at Debug even when RedactMessageLogs="content".
	logBuf.Reset()

	_ = CmdPrivMsg(uContent.Srv, uContent, &irc.Message{
		Command:  irc.PRIVMSG,
		Params:   []string{"#general"},
		Trailing: "@@$my-secret-password",
	})

	assert.NotContains(t, logBuf.String(), "my-secret-password")
	assert.Contains(t, logBuf.String(), "Dropping bare thread ID without message text")

	// 8. isTraceOnlyOutboundCmd handles IRCv3-tagged trace-only commands and case-insensitive +typing=.
	assert.True(t, isTraceOnlyOutboundCmd(&irc.Message{Command: "@time=2026-01-02T03:04:05.000Z :alice!u@h TOPIC"}))
	assert.True(t, isTraceOnlyOutboundCmd(&irc.Message{Command: "@+TYPING=active :alice!u@h TAGMSG"}))
	assert.False(t, isTraceOnlyOutboundCmd(&irc.Message{Command: "@time=2026-01-02T03:04:05.000Z :alice!u@h PRIVMSG"}))

	// 9. Non-mutation invariant: redaction never mutates original wire irc.Message, Prefix, or Params backing array.
	origOutParams := []string{"#secret-room"}
	origOutPrefix := &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"}
	origOut := &irc.Message{
		Prefix:   origOutPrefix,
		Command:  irc.PRIVMSG,
		Params:   origOutParams,
		Trailing: "wire message body",
	}
	uAll.logOutboundMessage(origOut, false)
	assert.Equal(t, "alice", origOut.Name)
	assert.Equal(t, "u-alice", origOut.User)
	assert.Equal(t, "matrix.corp.example", origOut.Host)
	assert.Equal(t, "#secret-room", origOutParams[0])
	assert.Equal(t, "wire message body", origOut.Trailing)

	origInParams := []string{"#secret-room", "bob"}
	origIn := &irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u-alice", Host: "matrix.corp.example"},
		Command:  irc.KICK,
		Params:   origInParams,
		Trailing: "kick reason",
	}
	_ = uAll.incomingLogLineFor(origIn)
	assert.Equal(t, "alice", origIn.Name)
	assert.Equal(t, "#secret-room", origInParams[0])
	assert.Equal(t, "bob", origInParams[1])
	assert.Equal(t, "kick reason", origIn.Trailing)
}

type nickDMTestBridge struct {
	replayTestBridge
}

func (b *nickDMTestBridge) IsDMChannelName(name string) bool {
	return name == "alice" || name == "Alice Smith"
}

func (b *nickDMTestBridge) GetDMOtherUserID(channelName, _ string) (string, bool) {
	if channelName == "alice" {
		return "alice", true
	}

	return "", false
}

func TestTieredReviewRegressionsRound2(t *testing.T) {
	prevLogger := logger

	t.Cleanup(func() { SetLogger(prevLogger) })

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.TraceLevel)
	SetLogger(logrus.NewEntry(l))

	br := &replayTestBridge{protocol: serviceMattermost}
	uOff, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"off\"\n", br)
	uContent, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", br)
	uUsers, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"users\"\n", br)
	uAll, rcAll := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"all\"\n", br)

	aliceTok := config.RedactLogUser(config.RedactLogAll, "alice")
	bobTok := config.RedactLogUser(config.RedactLogAll, "bob")
	chanTok := config.RedactLogChannel(config.RedactLogAll, "#secret-room")

	// 1. Blocker #1: redactDecodedMsgForLog never mutates credMsg on wire or double-hashes/double-redacts at Debug.
	srvAll, ok := uAll.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srvAll.commands = commands{
		irc.PASS: {
			Command: irc.PASS,
			Call:    func(_ Server, _ *User, _ *irc.Message) error { return errors.New("pass failed") },
		},
		"@+secret=tok": {
			Command: "@+secret=tok",
			Call:    func(_ Server, _ *User, _ *irc.Message) error { return nil },
		},
	}

	_ = rcAll.take()

	logBuf.Reset()

	passWithPrefix := &irc.Message{
		Prefix:  &irc.Prefix{Name: "alice", User: "u-alice", Host: "chat.corp.example"},
		Command: irc.PASS,
		Params:  []string{"supersecret"},
	}
	credPass := redactIncomingMsg(passWithPrefix)
	logPass := redactDecodedMsgForLog(uAll, passWithPrefix, credPass, *credPass, config.RedactLogAll)
	assert.NotSame(t, credPass, logPass, "redactDecodedMsgForLog must not alias credMsg when redacting")
	assert.Equal(t, "alice", credPass.Name, "credMsg Prefix must remain unmutated for wireErrMsg")
	assert.Equal(t, aliceTok, logPass.Name, "logMsg Prefix must be single-hashed")
	assert.NotEqual(t, config.RedactLogUser(config.RedactLogAll, aliceTok), logPass.Name, "must not double-hash pseudonym")

	srvAll.runDecodedCommand(uAll, cmdJob{msg: passWithPrefix})

	wire := rcAll.take()
	assert.NotContains(t, wire, aliceTok, "wireErrMsg must not leak log pseudonyms")
	assert.NotContains(t, wire, "supersecret")

	// Orphan tag-only malformed frame at Debug must not mutate credMsg or double-redact [redacted, 3B] -> [redacted, 14B].
	orphanTag := irc.ParseMessage("@+secret=tok :orphan")
	credOrphan := redactIncomingMsg(orphanTag)
	logOrphan := redactDecodedMsgForLog(uAll, orphanTag, credOrphan, *credOrphan, config.RedactLogAll)
	assert.NotSame(t, credOrphan, logOrphan)
	assert.Equal(t, "@+secret=tok", credOrphan.Command)
	assert.Equal(t, "@+secret=[redacted, 3B]", logOrphan.Command)

	logBuf.Reset()
	srvAll.runDecodedCommand(uAll, cmdJob{msg: orphanTag})
	assert.Contains(t, logBuf.String(), "@+secret=[redacted, 3B]")
	assert.NotContains(t, logBuf.String(), "[redacted, 14B]")

	// 2. Blocker #2: Outbound IRCv3-tagged message with redacted tag value still redacts Params[0].
	logBuf.Reset()
	uAll.logOutboundMessage(&irc.Message{
		Command:  "@+client-tag=secret :alice!u-alice@chat.corp.example PRIVMSG",
		Params:   []string{"#secret-room"},
		Trailing: "hello",
	}, false)

	logged := logBuf.String()
	assert.Contains(t, logged, "@+client-tag=[redacted, 6B]")
	assert.Contains(t, logged, "PRIVMSG "+chanTok)
	assert.NotContains(t, logged, "secret-room")
	assert.NotContains(t, logged, "alice")

	logBuf.Reset()
	uUsers.logOutboundMessage(&irc.Message{
		Command: "@+typing=active;+draft/thread=61412345678-1700000000@g.us :alice!u-alice@chat.corp.example TAGMSG",
		Params:  []string{"bob"},
	}, false)

	logged = logBuf.String()
	assert.Contains(t, logged, "TAGMSG "+bobTok)
	assert.NotContains(t, logged, "bob")
	assert.NotContains(t, logged, "61412345678")

	// 3. Major #3: Post-strip TAGMSG Params[1] redacts \s and phone/email across content, users, and all without double-redaction.
	tagMsgEscSpace := &irc.Message{Command: cmdTagMsg, Params: []string{"#secret-room", `secret\s1`, "extra"}}
	assert.Equal(t, "[redacted, 9B]", redactDecodedMsgForLog(uContent, tagMsgEscSpace, tagMsgEscSpace, *tagMsgEscSpace, config.RedactLogContent).Params[1])
	assert.Equal(t, "[redacted, 5B]", redactDecodedMsgForLog(uContent, tagMsgEscSpace, tagMsgEscSpace, *tagMsgEscSpace, config.RedactLogContent).Params[2])
	assert.Equal(t, "[redacted, 9B]", redactDecodedMsgForLog(uAll, tagMsgEscSpace, tagMsgEscSpace, *tagMsgEscSpace, config.RedactLogAll).Params[1])

	tagMsgPhone := &irc.Message{Command: cmdTagMsg, Params: []string{"#secret-room", "+61412345678"}}
	assert.Equal(t, "[redacted, 12B]", redactDecodedMsgForLog(uContent, tagMsgPhone, tagMsgPhone, *tagMsgPhone, config.RedactLogContent).Params[1])
	assert.Equal(t, config.RedactLogUser(config.RedactLogAll, "+61412345678"), redactDecodedMsgForLog(uAll, tagMsgPhone, tagMsgPhone, *tagMsgPhone, config.RedactLogAll).Params[1])

	// 4. Major #5: WhatsApp phone number in Ident is redacted at "content" on outbound wire, handleTyping, 311, and 352.
	logBuf.Reset()
	uContent.logOutboundMessage(&irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "+61412345678", Host: "whatsapp"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#general"},
		Trailing: "hi",
	}, false)
	assert.NotContains(t, logBuf.String(), "61412345678")
	assert.Contains(t, logBuf.String(), ":alice![redacted, 12B]@whatsapp")

	assert.NotContains(t, uContent.redactTypingCmdForLog(config.RedactLogContent, "@+typing=active :alice!+61412345678@whatsapp TAGMSG"), "61412345678")

	logBuf.Reset()
	uContent.logOutboundMessage(&irc.Message{
		Prefix:   uContent.Srv.Prefix(),
		Command:  irc.RPL_WHOISUSER,
		Params:   []string{"me", "alice", "+61412345678", "whatsapp", "*"},
		Trailing: "Alice Real",
	}, false)
	assert.NotContains(t, logBuf.String(), "61412345678")

	logBuf.Reset()
	uContent.logOutboundMessage(&irc.Message{
		Prefix:   uContent.Srv.Prefix(),
		Command:  irc.RPL_WHOREPLY,
		Params:   []string{"me", "#general", "+61412345678", "whatsapp", "matterircd", "alice", "H"},
		Trailing: "0 Alice Real",
	}, false)
	assert.NotContains(t, logBuf.String(), "61412345678")

	// 5. Major #6: MSTeams PSTN DM conversation ID (19:..._4:+<phone>@unq.gbl.spaces) redacts at all enabled tiers.
	teamsPSTNDM := "19:8:orgid:11111111-2222-3333-4444-555555555555_4:+61412345678@unq.gbl.spaces"
	assert.NotContains(t, redactLogID(config.RedactLogContent, teamsPSTNDM), "61412345678")
	assert.True(t, strings.HasPrefix(redactLogID(config.RedactLogContent, teamsPSTNDM), "[redacted, "))
	assert.Equal(t, config.RedactLogUser(config.RedactLogUsers, teamsPSTNDM), redactLogID(config.RedactLogUsers, teamsPSTNDM))

	// 6. Major #8: Signal/WhatsApp nick DM fallback, direct ChannelInviteEvent at "content", and mpdm-/dm- GM channels at "users".
	nickBr := &nickDMTestBridge{replayTestBridge: replayTestBridge{protocol: serviceSignal}}
	nickDM := &bridge.ChannelInfo{ID: "8708ef7a-defd-42fa-982c-b9e7c3de28f3", Name: "alice", DM: true}
	assert.NotContains(t, uUsers.formatChannelDesc(t.Context(), nickBr, nickDM), "alice")
	assert.NotContains(t, uUsers.formatCachedChannelDesc(nickBr, nickDM), "alice")

	rcFallbackDM := &bridge.ChannelInfo{ID: "rc-dm-id", Name: "Alice Smith", DM: true}
	assert.NotContains(t, uContent.formatCachedChannelDesc(nickBr, rcFallbackDM), "Alice Smith")

	directInvite := &bridge.Event{
		Type: "channel_invite",
		Data: &bridge.ChannelInviteEvent{ChannelID: "dm-1", Name: "Alice Smith", Direct: true},
	}
	assert.NotContains(t, formatRedactedBridgeEventWithLevel(config.RedactLogContent, directInvite), "Alice Smith")

	assert.Equal(t, "#"+config.RedactLogUser(config.RedactLogUsers, "mpdm-alice--bob-1"), redactLogChannel(config.RedactLogUsers, "#mpdm-alice--bob-1"))
	assert.Equal(t, "#"+config.RedactLogUser(config.RedactLogUsers, "dm-alice-bob"), redactLogChannel(config.RedactLogUsers, "#dm-alice-bob"))
	assert.Equal(t, "#general", redactLogChannel(config.RedactLogUsers, "#general"))

	// 7. Minors #9-#12 & nits: time-tag validation, valueless tags, 15B fixed-point, NAMES target, AUTHENTICATE, WHOWAS/USERHOST/MONITOR, join/login PII, hasTypingTag, empty-nick prefix, nil outbound.
	assert.False(t, isSafeIRCv3TimeTag("+61412345678"))
	assert.False(t, isSafeIRCv3TimeTag("4111-1111-1111-1111"))
	assert.True(t, isSafeIRCv3TimeTag("2026-01-02T03:04:05.000Z"))
	assert.NotContains(t, redactIRCv3TagsForLog(config.RedactLogContent, "@+secret-payload"), "secret-payload")
	assert.Equal(t, "@bot", redactIRCv3TagsForLog(config.RedactLogAll, "@bot"))

	assert.Equal(t, "<- JOIN :[redacted, 15B]", uAll.incomingLogLineFor(irc.ParseMessage("JOIN :[redacted, 15B]")))
	assert.NotContains(t, uAll.incomingLogLineFor(irc.ParseMessage("NAMES #secret-room secret.corp.server")), "secret.corp.server")

	assert.Equal(t, "<- AUTHENTICATE [redacted]", uOff.incomingLogLineFor(irc.ParseMessage("AUTHENTICATE dXNlcjpwYXNz")))
	assert.NotContains(t, uUsers.incomingLogLineFor(irc.ParseMessage("WHOWAS alice")), "alice")
	assert.NotContains(t, uUsers.incomingLogLineFor(irc.ParseMessage("USERHOST alice bob")), "alice")
	assert.NotContains(t, uUsers.incomingLogLineFor(irc.ParseMessage("MONITOR + alice,bob")), "bob")

	assert.True(t, strings.HasPrefix(uContent.redactJoinTargetForLog("+61412345678"), "[redacted, "))
	assert.NotContains(t, uContent.redactLoginFieldForLog(config.RedactLogContent, "https://user:secret@mm.corp.example/api?k=1", true), "secret")
	assert.NotContains(t, uContent.redactLoginFieldForLog(config.RedactLogContent, "alice@corp.example", false), "corp.example")

	assert.False(t, hasTypingTag("@foo+typing=1 :alice!u@h PRIVMSG"))
	assert.False(t, uAll.isSafeLogPrefixOrigin("", "alice", "chat.corp.example"))
	uAll.logOutboundMessageOpts(nil, false, outboundLogOpts{})

	// 8. Matrix v1/v2 homeserver domains in event/thread IDs: preserved at "users", redacted at "all".
	matrixHostTok := config.RedactLogHost(config.RedactLogAll, "matrix.corp.example")
	matrixMsgEv := &bridge.Event{
		Type: "channel_message",
		Data: &bridge.ChannelMessageEvent{
			ChannelID: "!room1:matrix.corp.example",
			MessageID: "$evt123:matrix.corp.example",
			ParentID:  "$root99:matrix.corp.example",
			Sender:    &bridge.UserInfo{Nick: "alice"},
			Text:      "hello",
		},
	}

	evUsers := formatRedactedBridgeEventWithLevel(config.RedactLogUsers, matrixMsgEv)
	assert.Contains(t, evUsers, "msgID=$evt123:matrix.corp.example")
	assert.Contains(t, evUsers, "parentID=$root99:matrix.corp.example")
	assert.NotContains(t, evUsers, "alice")

	evAll := formatRedactedBridgeEventWithLevel(config.RedactLogAll, matrixMsgEv)
	assert.Contains(t, evAll, "msgID=$evt123:"+matrixHostTok)
	assert.Contains(t, evAll, "parentID=$root99:"+matrixHostTok)
	assert.NotContains(t, evAll, "matrix.corp.example")

	assert.Equal(t, "@@$evt123:matrix.corp.example", redactPostIDHostForLog(config.RedactLogUsers, "@@$evt123:matrix.corp.example"))
	assert.Equal(t, "@@$evt123:"+matrixHostTok, redactPostIDHostForLog(config.RedactLogAll, "@@$evt123:matrix.corp.example"))

	replyErrUsers, changedUsers := redactDeliveryErrorTrailing(config.RedactLogUsers, "could not reply to thread evt123:matrix.corp.example: upstream boom")
	assert.True(t, changedUsers)
	assert.Contains(t, replyErrUsers, "evt123:matrix.corp.example")
	assert.NotContains(t, replyErrUsers, "upstream boom")

	replyErrAll, changedAll := redactDeliveryErrorTrailing(config.RedactLogAll, "could not reply to thread evt123:matrix.corp.example: upstream boom")
	assert.True(t, changedAll)
	assert.Contains(t, replyErrAll, "evt123:"+matrixHostTok)
	assert.NotContains(t, replyErrAll, "matrix.corp.example")

	quoteErrAll, changedQuote := redactDeliveryErrorTrailing(config.RedactLogAll, "could not quote post evt123:matrix.corp.example: upstream boom")
	assert.True(t, changedQuote)
	assert.Contains(t, quoteErrAll, "evt123:"+matrixHostTok)
	assert.NotContains(t, quoteErrAll, "matrix.corp.example")
}

type matrixDMTestBridge struct {
	replayTestBridge

	dmUsers      map[string]*bridge.UserInfo
	otherID      map[string]string
	postChannels map[string]string
}

func (b *matrixDMTestBridge) IsDMChannelName(name string) bool {
	_, ok := b.otherID[name]
	if ok {
		return true
	}

	_, ok = b.dmUsers[name]

	return ok
}

func (b *matrixDMTestBridge) GetDMUser(_ context.Context, channelName string) *bridge.UserInfo {
	return b.dmUsers[channelName]
}

func (b *matrixDMTestBridge) GetDMOtherUserID(channelName, _ string) (string, bool) {
	id, ok := b.otherID[channelName]

	return id, ok
}

func (b *matrixDMTestBridge) NormalizePostID(id string) string {
	return id
}

func (b *matrixDMTestBridge) GetPostChannelID(_ context.Context, postID string) string {
	return b.postChannels[postID]
}

func TestTieredReviewRegressionsRound3(t *testing.T) {
	prevLogger := logger

	t.Cleanup(func() { SetLogger(prevLogger) })

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.TraceLevel)
	SetLogger(logrus.NewEntry(l))

	br := &replayTestBridge{protocol: serviceMattermost}
	matrixBr := &matrixDMTestBridge{
		replayTestBridge: replayTestBridge{protocol: serviceMatrix},
		dmUsers: map[string]*bridge.UserInfo{
			"!dm1:matrix.corp.example": {Nick: "alice", User: "~alice/matrix.corp.example"},
			"alice":                    {Nick: "alice", User: "alice"},
		},
		otherID: map[string]string{
			"!dm1:matrix.corp.example": "~alice/matrix.corp.example",
		},
		postChannels: map[string]string{
			"evt123:matrix.corp.example": "!other:matrix.corp.example",
		},
	}
	uContent, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", br)
	uUsers, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"users\"\n", br)
	uAll, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"all\"\n", br)

	uContent.setBridgeLocked(matrixBr)
	uUsers.setBridgeLocked(matrixBr)
	uAll.setBridgeLocked(matrixBr)

	aliceTok := config.RedactLogUser(config.RedactLogAll, "alice")
	aliceSubTok := config.RedactLogUser(config.RedactLogAll, "alice/sub")
	matrixHostTok := config.RedactLogHost(config.RedactLogAll, "matrix.corp.example")
	matrixPortTok := config.RedactLogHost(config.RedactLogAll, "matrix.corp.example:8448")

	// 1. Major #1: Matrix ~<localpart>/<homeserver> user IDs redact localpart at "users" and homeserver at "all".
	assert.Equal(t, "~alice/matrix.corp.example", redactLogID(config.RedactLogContent, "~alice/matrix.corp.example"))
	assert.Equal(t, "~"+aliceTok+"/matrix.corp.example", redactLogID(config.RedactLogUsers, "~alice/matrix.corp.example"))
	assert.Equal(t, "~"+aliceTok+"/"+matrixHostTok, redactLogID(config.RedactLogAll, "~alice/matrix.corp.example"))
	assert.Equal(t, "~"+aliceSubTok+"/matrix.corp.example", redactLogID(config.RedactLogUsers, "~alice/sub/matrix.corp.example"))
	assert.Equal(t, "~"+aliceSubTok+"/"+matrixHostTok, redactLogID(config.RedactLogAll, "~alice/sub/matrix.corp.example"))
	assert.Equal(t, "~"+aliceTok+"/matrix.corp.example:8448", redactLogID(config.RedactLogUsers, "~alice/matrix.corp.example:8448"))
	assert.Equal(t, "~"+aliceTok+"/"+matrixPortTok, redactLogID(config.RedactLogAll, "~alice/matrix.corp.example:8448"))
	assert.Equal(t, config.RedactLogUser(config.RedactLogUsers, "~alice"), redactLogID(config.RedactLogUsers, "~alice"))

	// u.redactLogUserID keeps Matrix homeserver visible at "users" and correlates with redactLogID at both tiers.
	assert.Equal(t, "~"+aliceTok+"/matrix.corp.example", uUsers.redactLogUserID(config.RedactLogUsers, "~alice/matrix.corp.example"))
	assert.Equal(t, "~"+aliceTok+"/"+matrixHostTok, uAll.redactLogUserID(config.RedactLogAll, "~alice/matrix.corp.example"))
	assert.Equal(t, "@"+aliceTok+":matrix.corp.example", uUsers.redactLogUserID(config.RedactLogUsers, "@alice:matrix.corp.example"))
	assert.Equal(t, "@"+aliceTok+":"+matrixHostTok, uAll.redactLogUserID(config.RedactLogAll, "@alice:matrix.corp.example"))

	// formatDMChannelDesc (including user == channelName fallback) and formatCachedDMChannelDesc redact Matrix ~local/host.
	matrixDM := &bridge.ChannelInfo{ID: "!dm1:matrix.corp.example", Name: "!dm1:matrix.corp.example", DM: true}

	dmDescUsers := uUsers.formatDMChannelDesc(t.Context(), matrixBr, matrixDM)
	assert.Contains(t, dmDescUsers, "~"+aliceTok+"/matrix.corp.example")
	assert.NotContains(t, dmDescUsers, "alice")

	dmDescAll := uAll.formatDMChannelDesc(t.Context(), matrixBr, matrixDM)
	assert.Contains(t, dmDescAll, "~"+aliceTok+"/"+matrixHostTok)
	assert.NotContains(t, dmDescAll, "alice")
	assert.NotContains(t, dmDescAll, "matrix.corp.example")

	cachedDMUsers := uUsers.formatCachedDMChannelDesc(matrixBr, matrixDM)
	assert.Contains(t, cachedDMUsers, "~"+aliceTok+"/matrix.corp.example")
	assert.NotContains(t, cachedDMUsers, "alice")

	cachedDMAll := uAll.formatCachedDMChannelDesc(matrixBr, matrixDM)
	assert.Contains(t, cachedDMAll, "~"+aliceTok+"/"+matrixHostTok)
	assert.NotContains(t, cachedDMAll, "matrix.corp.example")

	nickMatchDM := &bridge.ChannelInfo{ID: "sig-dm-uuid", Name: "alice", DM: true}
	assert.NotContains(t, uUsers.formatDMChannelDesc(t.Context(), matrixBr, nickMatchDM), "alice")

	// StatusChangeEvent and ChannelTopicEvent carrying Matrix ~local/host userIDs.
	statusEv := &bridge.Event{Type: "status_change", Data: &bridge.StatusChangeEvent{UserID: "~alice/matrix.corp.example", Status: "online"}}
	assert.Contains(t, formatRedactedBridgeEventWithLevel(config.RedactLogContent, statusEv), "~alice/matrix.corp.example")
	assert.Contains(t, formatRedactedBridgeEventWithLevel(config.RedactLogUsers, statusEv), "~"+aliceTok+"/matrix.corp.example")
	assert.NotContains(t, formatRedactedBridgeEventWithLevel(config.RedactLogUsers, statusEv), "alice")
	assert.Contains(t, formatRedactedBridgeEventWithLevel(config.RedactLogAll, statusEv), "~"+aliceTok+"/"+matrixHostTok)
	assert.NotContains(t, formatRedactedBridgeEventWithLevel(config.RedactLogAll, statusEv), "matrix.corp.example")

	topicEv := &bridge.Event{Type: "channel_topic", Data: &bridge.ChannelTopicEvent{ChannelID: "!room1:matrix.corp.example", UserID: "~alice/matrix.corp.example", Text: "secret"}}
	assert.Contains(t, formatRedactedBridgeEventWithLevel(config.RedactLogUsers, topicEv), "userID=~"+aliceTok+"/matrix.corp.example")
	assert.Contains(t, formatRedactedBridgeEventWithLevel(config.RedactLogAll, topicEv), "userID=~"+aliceTok+"/"+matrixHostTok)
	assert.NotContains(t, formatRedactedBridgeEventWithLevel(config.RedactLogAll, topicEv), "matrix.corp.example")

	// 2. Major #2: redactThreadOrReplyIDForLog handles stripped Matrix v1/v2 event IDs, @@ prefixes, and resolveThreadTarget.
	assert.Equal(t, "evt123:matrix.corp.example", redactThreadOrReplyIDForLog(config.RedactLogUsers, "evt123:matrix.corp.example"))
	assert.Equal(t, "evt123:"+matrixHostTok, redactThreadOrReplyIDForLog(config.RedactLogAll, "evt123:matrix.corp.example"))
	assert.Equal(t, "@@evt123:matrix.corp.example", redactThreadOrReplyIDForLog(config.RedactLogUsers, "@@evt123:matrix.corp.example"))
	assert.Equal(t, "@@evt123:"+matrixHostTok, redactThreadOrReplyIDForLog(config.RedactLogAll, "@@evt123:matrix.corp.example"))
	assert.Equal(t, "@@$evt123:matrix.corp.example", redactThreadOrReplyIDForLog(config.RedactLogUsers, "@@$evt123:matrix.corp.example"))
	assert.Equal(t, "@@$evt123:"+matrixHostTok, redactThreadOrReplyIDForLog(config.RedactLogAll, "@@$evt123:matrix.corp.example"))
	assert.Equal(t, "@@[redacted, 12B]", redactThreadOrReplyIDForLog(config.RedactLogContent, "@@+61412345678"))
	assert.Equal(t, "@@"+config.RedactLogUser(config.RedactLogUsers, "+61412345678"), redactThreadOrReplyIDForLog(config.RedactLogUsers, "@@+61412345678"))

	assert.Contains(t, uUsers.incomingLogLineFor(irc.ParseMessage("@+draft/thread=evt123:matrix.corp.example TAGMSG #room")), "evt123:matrix.corp.example")
	assert.NotContains(t, uAll.incomingLogLineFor(irc.ParseMessage("@+draft/thread=evt123:matrix.corp.example TAGMSG #room")), "matrix.corp.example")
	assert.Contains(t, uAll.incomingLogLineFor(irc.ParseMessage("@+draft/thread=evt123:matrix.corp.example TAGMSG #room")), "evt123:"+matrixHostTok)

	assert.Contains(t, uUsers.incomingLogLineFor(irc.ParseMessage("@+draft/reply=evt123:matrix.corp.example PRIVMSG #room :hi")), "evt123:matrix.corp.example")
	assert.NotContains(t, uAll.incomingLogLineFor(irc.ParseMessage("@+draft/reply=evt123:matrix.corp.example PRIVMSG #room :hi")), "matrix.corp.example")
	assert.Contains(t, uAll.incomingLogLineFor(irc.ParseMessage("@+draft/reply=evt123:matrix.corp.example PRIVMSG #room :hi")), "evt123:"+matrixHostTok)

	assert.Contains(t, uUsers.incomingLogLineFor(irc.ParseMessage("@+draft/thread=@@evt123:matrix.corp.example TAGMSG #room")), "@@evt123:matrix.corp.example")
	assert.NotContains(t, uAll.incomingLogLineFor(irc.ParseMessage("@+draft/thread=@@evt123:matrix.corp.example TAGMSG #room")), "matrix.corp.example")

	// resolveThreadTarget trace logging redacts whitespace/phone payloads at "content" and Matrix hosts at "all".
	logBuf.Reset()

	_, _ = resolveThreadTarget(uContent.Srv, uContent, "#general", `secret\s1`)
	_, _ = resolveThreadTarget(uContent.Srv, uContent, "#general", "+61412345678")

	assert.NotContains(t, logBuf.String(), `secret\s1`)
	assert.NotContains(t, logBuf.String(), "61412345678")

	logBuf.Reset()

	_, _ = resolveThreadTarget(uUsers.Srv, uUsers, "#general", "evt123:matrix.corp.example")

	assert.Contains(t, logBuf.String(), "evt123:matrix.corp.example")

	logBuf.Reset()

	_, _ = resolveThreadTarget(uAll.Srv, uAll, "#general", "evt123:matrix.corp.example")

	assert.Contains(t, logBuf.String(), "evt123:"+matrixHostTok)
	assert.NotContains(t, logBuf.String(), "matrix.corp.example")

	// 3. Major #3: 319 RPL_WHOISCHANNELS redacts mpdm-/dm- GM names (case-insensitively) at "users" while preserving regular channels.
	logBuf.Reset()
	uUsers.logOutboundMessage(&irc.Message{
		Prefix:   uUsers.Srv.Prefix(),
		Command:  irc.RPL_WHOISCHANNELS,
		Params:   []string{"me", "alice"},
		Trailing: "@#general #mpdm-alice--bob-1 #dm-alice-bob #MPDM-carol--dave #DM-erin-frank",
	}, false)

	whoisChans := logBuf.String()
	assert.Contains(t, whoisChans, "@#general")
	assert.NotContains(t, whoisChans, "alice")
	assert.NotContains(t, whoisChans, "bob")
	assert.NotContains(t, whoisChans, "carol")
	assert.NotContains(t, whoisChans, "dave")
	assert.NotContains(t, whoisChans, "erin")
	assert.NotContains(t, whoisChans, "frank")

	// 4. Minor #5: Prefixed sensitive/malformed incoming frames redact hard PII in Prefix at "content".
	malformedPrefixed := &irc.Message{
		Prefix:  &irc.Prefix{Name: "+61412345678", User: "alice@corp.example", Host: "whatsapp"},
		Command: "PRIVMSG bad\tcmd",
	}
	malformedLine := uContent.incomingLogLineFor(malformedPrefixed)
	assert.NotContains(t, malformedLine, "61412345678")
	assert.NotContains(t, malformedLine, "alice@corp.example")

	prefixedPass := &irc.Message{
		Prefix:  &irc.Prefix{Name: "alice", User: "+61412345678", Host: "whatsapp"},
		Command: irc.PASS,
		Params:  []string{"super-secret"},
	}
	credPass := redactIncomingMsg(prefixedPass)
	decodedPass := redactDecodedMsgForLog(uContent, prefixedPass, credPass, *prefixedPass, config.RedactLogContent)
	assert.NotSame(t, credPass, decodedPass)
	assert.Equal(t, "+61412345678", credPass.User, "credMsg must not be mutated")
	assert.Equal(t, "[redacted, 12B]", decodedPass.User)

	// 5. Minor #6: Empty-value key= IRCv3 tags redact unknown keys while preserving safe valueless tags.
	assert.Equal(t, "@[redacted, 16B]", redactIRCv3TagsForLog(config.RedactLogContent, "@+secret-payload="))
	assert.Equal(t, "@bot=", redactIRCv3TagsForLog(config.RedactLogAll, "@bot="))
	assert.Equal(t, "@+bot=", redactIRCv3TagsForLog(config.RedactLogAll, "@+bot="))
}

func TestTieredReviewRegressionsRound4(t *testing.T) {
	prevLogger := logger

	t.Cleanup(func() { SetLogger(prevLogger) })

	var logBuf bytes.Buffer

	l := logrus.New()
	l.SetOutput(&logBuf)
	l.SetLevel(logrus.TraceLevel)
	SetLogger(logrus.NewEntry(l))

	br := &replayTestBridge{protocol: serviceMattermost}
	uOff, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"off\"\n", br)
	uContent, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"content\"\n", br)
	uUsers, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"users\"\n", br)
	uAll, _ := newRecordingTestUserBridge(t, "debug = true\ntrace = true\nRedactMessageLogs = \"all\"\n", br)

	// 1. Major #1: redactThreadOrReplyIDForLog is a no-op when RedactMessageLogs="off".
	assert.Equal(t, `bad\sid`, redactThreadOrReplyIDForLog(config.RedactLogOff, `bad\sid`))
	assert.Equal(t, "bad id", redactThreadOrReplyIDForLog(config.RedactLogOff, "bad id"))

	// 2. Major #2: protocolServerName / serverName / isSafeLogPrefixOrigin do not panic when Srv or UserBridge is nil.
	nilSrvUser := NewUser(newConn(&recordNetConn{}))
	ghostUser := NewUser(nil)

	assert.NotPanics(t, func() {
		assert.Empty(t, nilSrvUser.serverName())
		assert.Empty(t, nilSrvUser.protocolServerName())
		assert.Empty(t, nilSrvUser.protocolServerNameLockFree())
		assert.False(t, nilSrvUser.isSafeLogPrefixOrigin("alice", "", ""))
		redactedNilSrv := nilSrvUser.redactOutboundIdentitiesForLog(&irc.Message{
			Prefix:   &irc.Prefix{Name: "alice"},
			Command:  irc.PRIVMSG,
			Params:   []string{"me"},
			Trailing: "hi",
		}, config.RedactLogUsers)
		assert.NotContains(t, redactedNilSrv.String(), "alice")

		assert.Empty(t, ghostUser.serverName())
		assert.Empty(t, ghostUser.protocolServerName())
		assert.Empty(t, ghostUser.protocolServerNameLockFree())
		assert.False(t, ghostUser.isSafeLogPrefixOrigin("alice", "", ""))
	})

	// 3. Major #3: Unknown/IRCv3 commands and tab-corrupted :prefix\tCMD frames fail closed across all tiers.
	for _, tc := range []struct {
		raw            string
		mustNotContain []string
	}{
		{"SETNAME :Alice Smith", []string{"Alice Smith"}},
		{"MARKREAD alice timestamp=2026-01-02T03:04:05.000Z", []string{"alice", "2026-01-02"}},
		{"CHATHISTORY LATEST #secret-room * 50", []string{"secret-room", "LATEST"}},
		{"OPER admin supersecret", []string{"admin", "supersecret"}},
		{"PRVMSG #secret-room :top secret", []string{"secret-room", "top secret"}},
		{"@time=2026-01-02T03:04:05.000Z SETNAME :Alice Smith", []string{"Alice Smith"}},
	} {
		msg := irc.ParseMessage(tc.raw)
		for _, u := range []*User{uContent, uUsers, uAll} {
			line := u.incomingLogLineFor(msg)
			for _, bad := range tc.mustNotContain {
				assert.NotContains(t, line, bad, "raw=%q", tc.raw)
			}
		}
	}

	tabFrame := irc.ParseMessage(":alice!u@h\tPRIVMSG #secret-room :top secret")
	for _, u := range []*User{uOff, uContent, uUsers, uAll} {
		line := u.incomingLogLineFor(tabFrame)
		assert.NotContains(t, line, "secret-room")
		assert.NotContains(t, line, "top secret")
		assert.NotContains(t, line, "h\tPRIVMSG")
	}

	// 4. Major #4: Hard PII targets/senders redact at "content" (and #phone-group at "content"/"users").
	for _, tc := range []struct {
		raw string
		bad string
	}{
		{"PRIVMSG +61412345678 :hi", "61412345678"},
		{"PRIVMSG alice.smith@corp.example :hi", "alice.smith@corp.example"},
		{"PRIVMSG 61412345678@s.whatsapp.net :hi", "61412345678"},
		{"JOIN 61412345678-1700000000@g.us", "61412345678"},
		{"JOIN #61412345678-1700000000@g.us", "61412345678"},
		{"TAGMSG @@+61412345678", "61412345678"},
		{"USER alice@corp.example 0 * :Alice", "alice@corp.example"},
		{"WHOIS +61412345678", "61412345678"},
		{"ISON :+61412345678 +61498765432", "61498765432"},
	} {
		msg := irc.ParseMessage(tc.raw)
		assert.NotContains(t, uContent.incomingLogLineFor(msg), tc.bad, "incoming raw=%q", tc.raw)
		assert.NotContains(t, redactDecodedMsgForLog(uContent, msg, msg, *msg, config.RedactLogContent).String(), tc.bad, "decoded raw=%q", tc.raw)
	}

	for _, outMsg := range []*irc.Message{
		{Prefix: uContent.Srv.Prefix(), Command: irc.RPL_WELCOME, Params: []string{"me"}, Trailing: "Welcome! alice!+61412345678@127.0.0.1"},
		{Prefix: uContent.Srv.Prefix(), Command: irc.ERR_NOSUCHNICK, Params: []string{"me", "+61412345678"}, Trailing: "No such nick/channel"},
		{Prefix: uContent.Srv.Prefix(), Command: irc.ERR_NOSUCHCHANNEL, Params: []string{"me", "61412345678-1700000000@g.us"}, Trailing: "No such channel"},
		{Prefix: uContent.Srv.Prefix(), Command: irc.ERR_CANNOTSENDTOCHAN, Params: []string{"me", "61412345678@s.whatsapp.net"}, Trailing: `msg "hi" could not be sent: boom`},
		{Prefix: &irc.Prefix{Name: "+61412345678", User: "+61412345678", Host: "whatsapp"}, Command: irc.NOTICE, Params: []string{"me"}, Trailing: "Go to example and enter code 1234"},
	} {
		logBuf.Reset()
		uContent.logOutboundMessage(outMsg, false)
		assert.NotContains(t, logBuf.String(), "61412345678", "cmd=%s", outMsg.Command)
	}

	assert.NotContains(t, uContent.redactJoinTargetForLog("#61412345678-1700000000@g.us"), "61412345678")
	assert.NotContains(t, uUsers.redactJoinTargetForLog("#61412345678-1700000000@g.us"), "61412345678")
	assert.NotContains(t, uContent.redactJoinTargetForLog("#+61412345678"), "61412345678")
	assert.Equal(t, "#alias:matrix.corp.example", uUsers.redactJoinTargetForLog("#alias:matrix.corp.example"))
	assert.NotContains(t, uContent.redactLogTarget(config.RedactLogContent, "+61412345678"), "61412345678")
	assert.NotContains(t, uContent.redactAIContextLabelForLog(config.RedactLogContent, "alice@corp.example"), "alice@corp.example")

	// 5. Major #5: Mid-command config reload ("content" -> "all") re-redacts logMsg in logDecodedCommandOutcome.
	srvAll, ok := uAll.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	cmdMsg := &irc.Message{Command: irc.PRIVMSG, Params: []string{"#secret-reload"}, Trailing: "hello world"}
	preAtContent := redactDecodedMsgForLog(uContent, cmdMsg, cmdMsg, *cmdMsg, config.RedactLogContent)
	assert.Equal(t, "#secret-reload", preAtContent.Params[0])

	logBuf.Reset()
	srvAll.logDecodedCommandOutcome(uAll, irc.PRIVMSG, cmdMsg, cmdMsg, preAtContent, *cmdMsg, config.RedactLogContent, errors.New("boom"))
	assert.NotContains(t, logBuf.String(), "secret-reload")
	assert.NotContains(t, logBuf.String(), "hello world")

	// 6. Major #6: formatChannelInfoForLog redacts DisplayName on non-DM participant-named Group DMs.
	gmCh := &bridge.ChannelInfo{Name: "dm-alice-bob", ID: "gchat-gm-1", DM: false, Private: true, DisplayName: "Alice Smith, Bob Jones"}
	assert.NotContains(t, formatChannelInfoForLog(config.RedactLogContent, gmCh), "Alice Smith")
	assert.NotContains(t, formatChannelInfoForLog(config.RedactLogUsers, gmCh), "Alice Smith")
	assert.NotContains(t, formatChannelInfoForLog(config.RedactLogUsers, gmCh), "Bob Jones")
	assert.NotContains(t, formatChannelInfoForLog(config.RedactLogUsers, gmCh), "dm-alice-bob")

	// 7. Major #7: Extra middle params and whitespace-bearing trailing on WHO/INVITE/MODE/NAMES/MONITOR.
	for _, tc := range []struct {
		raw  string
		bad  string
		keep string
	}{
		{"WHO #general alice", "alice", "#general"},
		{"INVITE alice #general bob", "bob", "#general"},
		{"MODE #general alice", "alice", "#general"},
		{"MONITOR alice", "alice", "MONITOR"},
		{"MODE :#general +o alice", "alice", "MODE"},
		{"WHO :#general alice", "alice", "WHO"},
		{"INVITE alice :#general bob", "bob", "INVITE"},
		{"NAMES :#general extra", "extra", "NAMES"},
	} {
		line := uUsers.incomingLogLineFor(irc.ParseMessage(tc.raw))
		assert.NotContains(t, line, tc.bad, "raw=%q", tc.raw)
		assert.Contains(t, line, tc.keep, "raw=%q", tc.raw)
	}

	assert.Contains(t, uUsers.incomingLogLineFor(irc.ParseMessage("WHO #general o")), "WHO #general o")
	assert.Contains(t, uUsers.incomingLogLineFor(irc.ParseMessage("MODE #general +b")), "MODE #general +b")

	// 8. Minors #11-#14 & Nit #3: ambiguous 404 Matrix hosts, & mode prefix on 319, capLen Matrix ident, Prefix.Host hard PII, invalid regex pattern.
	ambig := `ambiguous ID "evt123:" matches: evt123:matrix.corp.example, evt123:partner.example (use more characters)`
	_, ambigUsersChanged := redactDeliveryErrorTrailing(config.RedactLogUsers, ambig)
	assert.False(t, ambigUsersChanged)

	ambigAll, ambigAllChanged := redactDeliveryErrorTrailing(config.RedactLogAll, ambig)
	assert.True(t, ambigAllChanged)
	assert.NotContains(t, ambigAll, "matrix.corp.example")
	assert.NotContains(t, ambigAll, "partner.example")
	assert.Contains(t, ambigAll, config.RedactLogHost(config.RedactLogAll, "matrix.corp.example"))

	chanSecretTok := config.RedactLogChannel(config.RedactLogAll, "#secret-room")

	assert.NotContains(t, redactChannelListSpace(config.RedactLogUsers, "&#mpdm-alice--bob-1 &messages @&messages"), "alice")
	assert.Contains(t, redactChannelListSpace(config.RedactLogUsers, "&#mpdm-alice--bob-1 &messages @&messages"), "&messages")
	assert.Equal(t, "&"+chanSecretTok+" &messages @&messages", redactChannelListSpace(config.RedactLogAll, "&#secret-room &messages @&messages"))

	capIdent := "~dept/alice.very.long.localpart^h0123456789ab"
	assert.NotContains(t, redactLogID(config.RedactLogUsers, capIdent), "alice")
	assert.Equal(t, config.RedactLogUser(config.RedactLogUsers, capIdent), redactLogID(config.RedactLogUsers, capIdent))

	assert.NotContains(t, uContent.incomingLogLineFor(irc.ParseMessage(":alice!u@+61412345678 PRIVMSG #general :hi")), "61412345678")
	assert.NotContains(t, uContent.incomingLogLineFor(irc.ParseMessage(":alice!u@alice@corp.example PRIVMSG #general :hi")), "alice@corp.example")

	logBuf.Reset()
	assert.False(t, uContent.stringInRegexp("general", []string{"[unclosed-secret-regex"}))
	assert.NotContains(t, logBuf.String(), "unclosed-secret-regex")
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

	// Trace-only inbound PING in runDecodedCommand allocates 0 times at DebugLevel even with RedactMessageLogs="all".
	srvAll, ok := uAll.Srv.(*server)
	if !ok {
		t.Fatal("expected *server")
	}

	srvAll.commands = commands{
		irc.PING: {
			Command: irc.PING,
			Call:    func(_ Server, _ *User, _ *irc.Message) error { return nil },
		},
	}

	pingJob := cmdJob{msg: &irc.Message{Command: irc.PING, Params: []string{"matterircd"}}}
	allocs = testing.AllocsPerRun(100, func() {
		srvAll.runDecodedCommand(uAll, pingJob)
	})
	assert.Zero(t, allocs, "trace-only PING in runDecodedCommand at DebugLevel")

	// isTraceOnlyOutboundCmd allocates 0 times for standard and @time-tagged non-trace messages.
	taggedOut := &irc.Message{Command: "@time=2026-01-02T03:04:05.000Z :alice!u@h PRIVMSG"}
	allocs = testing.AllocsPerRun(100, func() {
		_ = isTraceOnlyOutboundCmd(outMsg)
		_ = isTraceOnlyOutboundCmd(taggedOut)
	})
	assert.Zero(t, allocs, "isTraceOnlyOutboundCmd zero-alloc")

	// Opaque ID fast path (including uppercase Slack, Google Chat, Signal base64) and safe IRCv3 tags allocate 0 times even at "all".
	uContent, _ := newRecordingTestUserBridge(t, "RedactMessageLogs = \"content\"\n", br)

	allocs = testing.AllocsPerRun(100, func() {
		_ = redactLogID(config.RedactLogAll, "m45ssk4t4bfwufbghxnmj89d4a")
		_ = redactLogID(config.RedactLogAll, "U0123ABCDE")
		_ = redactLogID(config.RedactLogAll, "AAAA3oYdFQ4")
		_ = redactLogID(config.RedactLogAll, "Q+s778Xb7FTVfP5vC27GvDNoKYxDZA18XyP/QfzAvtA=")
		_ = redactIRCv3TagsForLog(config.RedactLogAll, "@time=2026-01-02T03:04:05.000Z")
		_ = redactIRCv3TagsForLog(config.RedactLogAll, "@+typing=active;+draft/thread=U0123ABCDE")
		_ = redactIRCv3TagsForLog(config.RedactLogAll, "@bot=")
		_ = redactThreadOrReplyIDForLog(config.RedactLogOff, `bad\sid`)
		_ = redactThreadOrReplyIDForLog(config.RedactLogAll, "U0123ABCDE")
		_ = redactChannelListSpace(config.RedactLogUsers, "@#general +#random")
		_ = uContent.redactOutboundContentPII(outMsg, config.RedactLogContent, false)

		owned := false
		_ = redactInboundContentPII(inMsg, config.RedactLogContent, &owned, true)
		_ = uOff.redactOutboundIdentitiesForLog(outMsg, config.RedactLogOff)
		_ = uOff.redactInboundIdentitiesForLog(inMsg, config.RedactLogOff)
	})
	assert.Zero(t, allocs, "opaque ID, safe tags, non-PII content pass & disabled identity helpers")
}
