package config

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strconv"
	"strings"
	"sync"
)

const (
	redactLogStrOff     = "off"
	redactLogStrContent = "content"
	redactLogStrUsers   = "users"
	redactLogStrAll     = "all"
)

// RedactLogLevel controls what categories of sensitive data are redacted from
// matterircd and upstream matterbridge/*client logs.
type RedactLogLevel uint8

const (
	// RedactLogOff disables message log redaction (default).
	RedactLogOff RedactLogLevel = iota
	// RedactLogContent redacts message bodies, topics, statuses, filenames,
	// errors, and hard PII (real names, emails, phone numbers).
	RedactLogContent
	// RedactLogUsers redacts everything in RedactLogContent plus user
	// identifiers (nicks, usernames, MXIDs, DM targets/names).
	RedactLogUsers
	// RedactLogAll redacts everything in RedactLogUsers plus channel/room/team
	// names and third-party SDK debug/trace adapter logs.
	RedactLogAll
)

// String returns the canonical config string for l ("off", "content", "users", or "all").
func (l RedactLogLevel) String() string {
	switch l {
	case RedactLogOff:
		return redactLogStrOff
	case RedactLogContent:
		return redactLogStrContent
	case RedactLogUsers:
		return redactLogStrUsers
	case RedactLogAll:
		return redactLogStrAll
	default:
		return redactLogStrAll
	}
}

// Enabled reports whether any log redaction tier is active (>= content).
func (l RedactLogLevel) Enabled() bool {
	return l >= RedactLogContent
}

// RedactContent reports whether message/content redaction is active (>= content).
func (l RedactLogLevel) RedactContent() bool {
	return l >= RedactLogContent
}

// RedactUsers reports whether user identifier redaction is active (>= users).
func (l RedactLogLevel) RedactUsers() bool {
	return l >= RedactLogUsers
}

// RedactChannels reports whether channel/room/team name redaction is active (all).
func (l RedactLogLevel) RedactChannels() bool {
	return l >= RedactLogAll
}

// RedactSDK reports whether third-party SDK debug/trace adapter redaction is active (all).
func (l RedactLogLevel) RedactSDK() bool {
	return l >= RedactLogAll
}

// ParseRedactLogLevel parses a RedactMessageLogs value ("off", "content",
// "users", "all"; empty string maps to "off"). Unrecognized non-empty values
// return (RedactLogAll, false) so typos fail safe to the strictest tier rather
// than silently leaking content.
func ParseRedactLogLevel(raw string) (RedactLogLevel, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", redactLogStrOff:
		return RedactLogOff, true
	case redactLogStrContent:
		return RedactLogContent, true
	case redactLogStrUsers:
		return RedactLogUsers, true
	case redactLogStrAll:
		return RedactLogAll, true
	default:
		return RedactLogAll, false
	}
}

type redactedLogBytesError int

func (e redactedLogBytesError) Error() string {
	return RedactLogPayloadBytes(int(e))
}

// RedactLogPayload returns a diagnostic redaction marker containing the byte
// length of s (e.g. "[redacted, 84B]"), or "" when s is empty.
func RedactLogPayload(s string) string {
	if s == "" {
		return ""
	}

	return RedactLogPayloadBytes(len(s))
}

// RedactLogPayloadBytes returns a diagnostic redaction marker for a payload of
// n bytes (e.g. "[redacted, 84B]").
func RedactLogPayloadBytes(n int) string {
	if n < 0 {
		n = 0
	}

	var buf [32]byte

	b := append(buf[:0], "[redacted, "...)
	b = strconv.AppendInt(b, int64(n), 10)
	b = append(b, "B]"...)

	return string(b)
}

// RedactLogValue returns s unchanged when redact is false or s is empty;
// otherwise it returns a byte-length redaction marker.
func RedactLogValue(redact bool, s string) string {
	if !redact {
		return s
	}

	return RedactLogPayload(s)
}

// RedactLogError returns err unchanged when redact is false or err is nil;
// otherwise it returns an error carrying only a byte-length redaction marker.
func RedactLogError(redact bool, err error) error {
	if !redact || err == nil {
		return err
	}

	return redactedLogBytesError(len(err.Error()))
}

// LogPseudonymizer derives deterministic, non-reversible, domain-separated
// short HMAC-SHA256 pseudonyms (e.g. "u:a1b2c3d4", "#c:9e01f4b2", "t:3c8d10ef")
// scoped to a single session or process.
//
// The zero value is ready for concurrent use and initializes its random key
// lazily on first pseudonymization call, incurring zero syscalls and zero
// allocations when user/channel redaction is disabled.
//
// A LogPseudonymizer must not be copied by value (copying before first use
// causes independent keys to be generated, breaking pseudonym correlation).
type LogPseudonymizer struct {
	once sync.Once
	ipad [sha256.BlockSize]byte
	opad [sha256.BlockSize]byte
}

var defaultLogPseudonymizer LogPseudonymizer

// NewLogPseudonymizer returns a new session-scoped LogPseudonymizer whose
// random 256-bit HMAC key is initialized lazily on first use.
func NewLogPseudonymizer() *LogPseudonymizer {
	return &LogPseudonymizer{}
}

// NewLogPseudonymizerWithKey returns a LogPseudonymizer keyed with key (per
// RFC 2104 HMAC-SHA256). Intended for deterministic tests.
func NewLogPseudonymizerWithKey(key []byte) *LogPseudonymizer {
	p := &LogPseudonymizer{}
	p.once.Do(func() {
		p.initPads(key)
	})

	return p
}

func (p *LogPseudonymizer) initKey() {
	p.once.Do(func() {
		var key [32]byte

		_, _ = rand.Read(key[:])
		p.initPads(key[:])
	})
}

func (p *LogPseudonymizer) initPads(key []byte) {
	var k [sha256.BlockSize]byte

	if len(key) > sha256.BlockSize {
		sum := sha256.Sum256(key)
		copy(k[:], sum[:])
	} else {
		copy(k[:], key)
	}

	for i := range sha256.BlockSize {
		p.ipad[i] = k[i] ^ 0x36
		p.opad[i] = k[i] ^ 0x5c
	}
}

func (p *LogPseudonymizer) mac4(domain byte, raw string) [4]byte {
	p.initKey()

	const maxStackRaw = 256 - sha256.BlockSize - 2

	var inner [sha256.Size]byte

	if len(raw) <= maxStackRaw {
		var buf [256]byte

		copy(buf[:sha256.BlockSize], p.ipad[:])
		buf[sha256.BlockSize] = domain
		buf[sha256.BlockSize+1] = 0
		copy(buf[sha256.BlockSize+2:], raw)

		inner = sha256.Sum256(buf[:sha256.BlockSize+2+len(raw)])
	} else {
		sep := [2]byte{domain, 0}

		h := sha256.New()
		_, _ = h.Write(p.ipad[:])
		_, _ = h.Write(sep[:])
		_, _ = io.WriteString(h, raw)
		h.Sum(inner[:0])
	}

	var outer [sha256.BlockSize + sha256.Size]byte

	copy(outer[:sha256.BlockSize], p.opad[:])
	copy(outer[sha256.BlockSize:], inner[:])

	mac := sha256.Sum256(outer[:])

	return [4]byte{mac[0], mac[1], mac[2], mac[3]}
}

func (p *LogPseudonymizer) formatToken(prefix, domain, sigil byte, raw string) string {
	if p == nil {
		p = &defaultLogPseudonymizer
	}

	mac := p.mac4(domain, raw)

	var out [11]byte

	pos := 0
	if sigil != 0 {
		out[pos] = sigil
		pos++
	}

	out[pos] = prefix
	out[pos+1] = ':'
	hex.Encode(out[pos+2:pos+10], mac[:])

	return string(out[:pos+10])
}

// User returns user unchanged when !level.RedactUsers() or user is empty;
// otherwise it returns a per-session pseudonym ("u:<8hex>").
func (p *LogPseudonymizer) User(level RedactLogLevel, user string) string {
	if !level.RedactUsers() || user == "" {
		return user
	}

	return p.formatToken('u', 'u', 0, user)
}

// Channel returns ch unchanged when !level.RedactChannels() or ch is empty;
// otherwise it returns a per-session pseudonym ("c:<8hex>"), preserving any
// leading IRC channel sigil ('#' or '&') while hashing the underlying name so
// "#general" and "general" correlate to the same tag.
func (p *LogPseudonymizer) Channel(level RedactLogLevel, ch string) string {
	if !level.RedactChannels() || ch == "" {
		return ch
	}

	var sigil byte

	base := ch
	if ch[0] == '#' || ch[0] == '&' {
		if len(ch) == 1 {
			return ch
		}

		sigil = ch[0]
		base = ch[1:]
	}

	return p.formatToken('c', 'c', sigil, base)
}

// Team returns team unchanged when !level.RedactChannels() or team is empty;
// otherwise it returns a per-session pseudonym ("t:<8hex>").
func (p *LogPseudonymizer) Team(level RedactLogLevel, team string) string {
	if !level.RedactChannels() || team == "" {
		return team
	}

	return p.formatToken('t', 't', 0, team)
}

// Host returns host unchanged when !level.RedactChannels() or host is empty;
// otherwise it returns a per-session pseudonym ("h:<8hex>").
func (p *LogPseudonymizer) Host(level RedactLogLevel, host string) string {
	if !level.RedactChannels() || host == "" {
		return host
	}

	return p.formatToken('h', 'h', 0, host)
}

// RedactLogUser returns user pseudonymized via the process-default
// LogPseudonymizer when level.RedactUsers() is true.
func RedactLogUser(level RedactLogLevel, user string) string {
	return defaultLogPseudonymizer.User(level, user)
}

// RedactLogChannel returns ch pseudonymized via the process-default
// LogPseudonymizer when level.RedactChannels() is true.
func RedactLogChannel(level RedactLogLevel, ch string) string {
	return defaultLogPseudonymizer.Channel(level, ch)
}

// RedactLogTeam returns team pseudonymized via the process-default
// LogPseudonymizer when level.RedactChannels() is true.
func RedactLogTeam(level RedactLogLevel, team string) string {
	return defaultLogPseudonymizer.Team(level, team)
}

// RedactLogHost returns host pseudonymized via the process-default
// LogPseudonymizer when level.RedactChannels() is true.
func RedactLogHost(level RedactLogLevel, host string) string {
	return defaultLogPseudonymizer.Host(level, host)
}

// RedactLogURLHost pseudonymizes the authority (host[:port]) segment of a URL
// at RedactLogAll (and redacts embedded Vertex "/projects/<project>/" path
// segments), while defensively stripping any accidental userinfo, query, or
// fragment whenever redaction is enabled and leaving "<invalid-url>" readable.
func RedactLogURLHost(level RedactLogLevel, rawURL string) string {
	if !level.Enabled() || rawURL == "" || rawURL == "<invalid-url>" {
		return rawURL
	}

	scheme, rest, ok := strings.Cut(rawURL, "://")
	if !ok {
		if level.RedactChannels() {
			return RedactLogHost(level, rawURL)
		}

		return rawURL
	}

	if rest == "" {
		return rawURL
	}

	authority := rest
	tail := ""

	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		authority = rest[:idx]
		tail = rest[idx:]
	}

	stripped := false

	if q := strings.IndexAny(tail, "?#"); q >= 0 {
		tail = tail[:q]
		stripped = true
	}

	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
		stripped = true
	}

	if authority == "" {
		redactedTail := RedactLogAIModel(level, tail)
		if stripped || redactedTail != tail {
			return scheme + "://" + redactedTail
		}

		return rawURL
	}

	if !level.RedactChannels() {
		if stripped {
			return scheme + "://" + authority + tail
		}

		return rawURL
	}

	return scheme + "://" + RedactLogHost(level, authority) + RedactLogAIModel(level, tail)
}

func indexProjectsSegmentFrom(s string, start int) int {
	const seg = "projects/"

	for i := start; i+len(seg) <= len(s); i++ {
		if (i == 0 || s[i-1] == '/') && strings.EqualFold(s[i:i+len(seg)], seg) {
			return i
		}
	}

	return -1
}

// RedactLogAIModel pseudonymizes the GCP project segment inside Vertex AI
// resource paths ("projects/<project>/..." or ".../projects/<project>/...")
// at RedactLogAll while leaving standard model names untouched (zero-alloc).
func RedactLogAIModel(level RedactLogLevel, model string) string {
	if !level.RedactChannels() || model == "" {
		return model
	}

	trimmed := strings.TrimSpace(model)
	if len(trimmed) < len("projects/a") {
		return model
	}

	const seg = "projects/"

	searchFrom := 0
	for {
		idx := indexProjectsSegmentFrom(trimmed, searchFrom)
		if idx < 0 {
			return model
		}

		afterStart := idx + len(seg)
		after := trimmed[afterStart:]
		proj, rest, hasSlash := strings.Cut(after, "/")

		if proj == "" {
			searchFrom = afterStart

			continue
		}

		prefix := trimmed[:afterStart]
		if !hasSlash {
			return prefix + RedactLogTeam(level, proj)
		}

		return prefix + RedactLogTeam(level, proj) + "/" + rest
	}
}
