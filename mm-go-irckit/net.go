package irckit

import (
	"bufio"
	"context"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sorcix/irc"
)

const (
	// ircMaxLineLength matches sorcix/irc's maxLength (bytes before "\r\n").
	ircMaxLineLength   = 16384
	ircWriteBufSize    = 16 * 1024
	resolveHostTimeout = 2 * time.Second
)

// Conn abstracts the encoding/decoding and sending/receiving when speaking IRC.
type Conn interface {
	Close() error
	Encode(*irc.Message) error //nolint:inamedparam
	Decode() (*irc.Message, error)

	// ResolveHost returns the resolved host of the RemoteAddr
	ResolveHost() string

	// SetWriteDeadline bounds how long a single write can block.
	SetWriteDeadline(t time.Time) error
}

// bufferedFlusher is optionally implemented by Conn implementations that buffer
// outbound wire bytes and flush bursts to the underlying connection.
type bufferedFlusher interface {
	EncodeBuffered(m *irc.Message) error
	Flush() error
}

type conn struct {
	net.Conn
	*irc.Decoder

	bw *bufio.Writer
}

func newConn(c net.Conn) *conn {
	return &conn{
		Conn:    c,
		Decoder: irc.NewDecoder(c),
		bw:      bufio.NewWriterSize(c, ircWriteBufSize),
	}
}

// Encode formats m directly into the connection write buffer and flushes it in
// a single underlying write, avoiding per-message bytes.Buffer allocations and
// split CRLF writes.
func (c *conn) Encode(m *irc.Message) error {
	err := c.EncodeBuffered(m)
	if err != nil {
		return err
	}

	return c.Flush()
}

// EncodeBuffered formats m into the connection write buffer without flushing.
// Callers must invoke Flush to ensure bytes are written to the network.
func (c *conn) EncodeBuffered(m *irc.Message) error {
	if m == nil {
		return nil
	}

	if c.bw == nil {
		c.bw = bufio.NewWriterSize(c.Conn, ircWriteBufSize)
	}

	return writeIRCMessage(c.bw, m)
}

// Flush writes any buffered bytes to the underlying net.Conn.
func (c *conn) Flush() error {
	if c.bw == nil {
		return nil
	}

	return c.bw.Flush()
}

type ircLineWriter struct {
	bw  *bufio.Writer
	rem int
	err error
}

func (w *ircLineWriter) writeByte(b byte) {
	if w.err != nil || w.rem <= 0 {
		return
	}

	w.err = w.bw.WriteByte(b)
	w.rem--
}

func isDisallowedIRCByte(b byte, disallowSpace bool) bool {
	return b == '\r' || b == '\n' || b == 0 || (disallowSpace && b == ' ')
}

func truncateValidUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}

	if len(s) <= maxBytes {
		return s
	}

	cut := maxBytes
	if !utf8.RuneStart(s[cut]) {
		back := cut - 1
		for back > 0 && cut-back < utf8.UTFMax && !utf8.RuneStart(s[back]) {
			back--
		}

		if _, size := utf8.DecodeRuneInString(s[back:]); size > 1 && back+size > cut {
			cut = back
		}
	}

	return s[:cut]
}

func (w *ircLineWriter) writeString(s string, disallowSpace bool) {
	if w.err != nil || w.rem <= 0 || len(s) == 0 {
		return
	}

	truncated := len(s) > w.rem
	s = truncateValidUTF8Prefix(s, w.rem)

	repl := byte(' ')
	if disallowSpace {
		repl = '_'
	}

	start := 0

	for i := range len(s) {
		if !isDisallowedIRCByte(s[i], disallowSpace) {
			continue
		}

		if i > start {
			_, w.err = w.bw.WriteString(s[start:i])
			w.rem -= i - start

			if w.err != nil || w.rem <= 0 {
				return
			}
		}

		w.writeByte(repl)

		if w.err != nil || w.rem <= 0 {
			return
		}

		start = i + 1
	}

	if start < len(s) {
		_, w.err = w.bw.WriteString(s[start:])
		w.rem -= len(s) - start
	}

	if truncated {
		w.rem = 0
	}
}

// writeIRCMessage writes m in exact sorcix/irc wire format (truncated at
// ircMaxLineLength bytes before "\r\n") directly into bw with zero allocations.
func writeIRCMessage(bw *bufio.Writer, m *irc.Message) error {
	w := ircLineWriter{bw: bw, rem: ircMaxLineLength}

	if p := m.Prefix; p != nil {
		w.writeByte(':')
		w.writeString(p.Name, true)

		if len(p.User) > 0 {
			w.writeByte('!')
			w.writeString(p.User, true)
		}

		if len(p.Host) > 0 {
			w.writeByte('@')
			w.writeString(p.Host, true)
		}

		w.writeByte(' ')
	}

	w.writeString(m.Command, false)

	for _, param := range m.Params {
		w.writeByte(' ')

		if strings.HasPrefix(param, ":") {
			w.writeByte('_')

			param = param[1:]
		}

		w.writeString(param, true)
	}

	if len(m.Trailing) > 0 || m.EmptyTrailing {
		w.writeByte(' ')
		w.writeByte(':')
		w.writeString(m.Trailing, false)
	}

	if w.err != nil {
		return w.err
	}

	_, err := bw.WriteString("\r\n")

	return err
}

// resolveHost will convert an IP to a Hostname, but fall back to IP on error.
func (c *conn) ResolveHost() string {
	if c == nil || c.Conn == nil {
		return ""
	}

	addr := c.RemoteAddr()
	if addr == nil {
		return ""
	}

	s := addr.String()

	ip, _, err := net.SplitHostPort(s)
	if err != nil {
		return s
	}

	ctx, cancel := context.WithTimeout(context.Background(), resolveHostTimeout)
	defer cancel()

	names, err := net.DefaultResolver.LookupAddr(ctx, ip)
	if err != nil || len(names) == 0 {
		return ip
	}

	return strings.TrimSuffix(names[0], ".")
}
