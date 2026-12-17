package irckit

import (
	"bytes"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sorcix/irc"
	"github.com/stretchr/testify/assert"
)

type countingNetConn struct {
	net.Conn

	mu            sync.Mutex
	buf           bytes.Buffer
	writeCalls    int
	deadlineCalls int
	closed        bool
}

func (c *countingNetConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.writeCalls++

	return c.buf.Write(p)
}

func (c *countingNetConn) SetWriteDeadline(time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.deadlineCalls++

	return nil
}

func (c *countingNetConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true

	return nil
}

func (c *countingNetConn) snapshot() (string, int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.buf.String(), c.writeCalls, c.deadlineCalls
}

func TestWriteIRCMessageMatchesSorcix(t *testing.T) {
	cases := []*irc.Message{
		{
			Command: irc.PING,
			Params:  []string{"matterircd"},
		},
		{
			Prefix:   &irc.Prefix{Name: "matterircd"},
			Command:  irc.RPL_NAMREPLY,
			Params:   []string{"me", "=", "#general"},
			Trailing: "alice bob charlie",
		},
		{
			Prefix:   &irc.Prefix{Name: "alice", User: "u123", Host: "mm.example"},
			Command:  irc.PRIVMSG,
			Params:   []string{"#general"},
			Trailing: "hello world",
		},
		{
			Prefix:        &irc.Prefix{Name: "alice", Host: "mm.example"},
			Command:       irc.NOTICE,
			Params:        []string{"*"},
			EmptyTrailing: true,
		},
		{
			Prefix:   &irc.Prefix{Name: "alice", User: "u123"},
			Command:  "@time=2026-12-18T00:00:00.000Z PRIVMSG",
			Params:   []string{"#general"},
			Trailing: "tagged message",
		},
		{
			Prefix:   &irc.Prefix{Name: "matterircd"},
			Command:  irc.RPL_WHOREPLY,
			Params:   []string{"me", "#general", "u1", "host", "srv", "alice", "H"},
			Trailing: "0 Alice Smith",
		},
		{
			Prefix:   &irc.Prefix{Name: "alice", User: "u123", Host: "mm.example"},
			Command:  irc.PRIVMSG,
			Params:   []string{"#general"},
			Trailing: strings.Repeat("x", ircMaxLineLength+500),
		},
	}

	for _, msg := range cases {
		var expected bytes.Buffer

		err := irc.NewEncoder(&expected).Encode(msg)
		if err != nil {
			t.Fatalf("sorcix Encode failed: %v", err)
		}

		nc := &countingNetConn{}
		c := newConn(nc)

		err = c.Encode(msg)
		if err != nil {
			t.Fatalf("conn.Encode failed: %v", err)
		}

		got, writes, _ := nc.snapshot()
		assert.Equal(t, expected.String(), got)
		// Single message should be flushed in one underlying Write (message + CRLF together).
		if len(expected.Bytes()) <= ircWriteBufSize {
			assert.Equal(t, 1, writes)
		}
	}
}

func TestSyncEncodeAndEncodeLinesCoalesceWrites(t *testing.T) {
	nc := &countingNetConn{}
	u := NewUserNet(nc)

	msgs := make([]*irc.Message, 20)
	for i := range msgs {
		msgs[i] = &irc.Message{
			Prefix:   &irc.Prefix{Name: "matterircd"},
			Command:  irc.RPL_NAMREPLY,
			Params:   []string{"me", "=", "#general"},
			Trailing: "alice bob",
		}
	}

	err := u.Encode(msgs...)
	if err != nil {
		t.Fatal(err)
	}

	got, writes, deadlines := nc.snapshot()
	assert.Equal(t, 20, strings.Count(got, "\r\n"))
	assert.Equal(t, 1, writes)
	assert.Equal(t, 1, deadlines)

	nc2 := &countingNetConn{}
	u2 := NewUserNet(nc2)

	err = u2.encodeLines(irc.Message{
		Prefix:  &irc.Prefix{Name: "alice", User: "u1", Host: "host"},
		Command: irc.PRIVMSG,
		Params:  []string{"#general"},
	}, "line1\nline2\nline3\nline4", false)
	if err != nil {
		t.Fatal(err)
	}

	got2, writes2, deadlines2 := nc2.snapshot()
	assert.Equal(t, 4, strings.Count(got2, "\r\n"))
	assert.Equal(t, 1, writes2)
	assert.Equal(t, 1, deadlines2)
}

func TestAsyncWriteLoopFlushBarrierAndMutationSafety(t *testing.T) {
	nc := &countingNetConn{}
	u := NewUserNet(nc)
	u.startWriteLoopWithSize(128)

	t.Cleanup(func() {
		done, ok := u.stopWriteLoop()
		if ok {
			<-done
		}
	})

	// Mutating Prefix and Params right after Encode must not corrupt queued items
	// for both inline (<=3) and heap (>3) param counts.
	prefix := &irc.Prefix{Name: "alice", User: "u1", Host: "host"}
	inlineParams := []string{"#general"}
	manyParams := []string{"me", "#general", "u1", "host", "srv", "alice", "H"}

	err := u.Encode(&irc.Message{
		Prefix:   prefix,
		Command:  irc.PRIVMSG,
		Params:   inlineParams,
		Trailing: "hello\r\n",
	})
	if err != nil {
		t.Fatal(err)
	}

	err = u.Encode(&irc.Message{
		Prefix:   prefix,
		Command:  irc.RPL_WHOREPLY,
		Params:   manyParams,
		Trailing: "0 Alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	prefix.Name = "mutated"
	inlineParams[0] = "#mutated"
	manyParams[5] = "mutated"

	// flushOutbound barrier must flush buffered bytes to nc before returning.
	err = u.flushOutbound()
	if err != nil {
		t.Fatal(err)
	}

	got, _, _ := nc.snapshot()
	assert.Contains(t, got, ":alice!u1@host PRIVMSG #general :hello\r\n")
	assert.Contains(t, got, ":alice!u1@host 352 me #general u1 host srv alice H :0 Alice\r\n")
	assert.NotContains(t, got, "mutated")
}

func BenchmarkAsyncWriteLoopBurst(b *testing.B) {
	u := NewUserNet(nopNetConn{})
	u.startWriteLoopWithSize(writeQueueSize)

	defer func() {
		done, ok := u.stopWriteLoop()
		if ok {
			<-done
		}
	}()

	msg := &irc.Message{
		Prefix:   &irc.Prefix{Name: "alice", User: "u1", Host: "mm.example"},
		Command:  irc.PRIVMSG,
		Params:   []string{"#general"},
		Trailing: "hello world from benchmark",
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		err := u.Encode(msg)
		if err != nil {
			b.Fatal(err)
		}
	}

	b.StopTimer()

	err := u.flushOutbound()
	if err != nil {
		b.Fatal(err)
	}
}
