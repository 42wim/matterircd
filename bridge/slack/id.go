package slack

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

const (
	slackIDAlphabet    = "0123456789abcdefghijklmnopqrstuv"
	slackIDMinPayload  = 21 // ceil(21*8/5) = 34 base32 chars (uniform for <=11-char channels)
	slackIDMinLen      = 34
	slackIDMaxLen      = 80
	slackIDFeistelHead = 4

	slackIDVerCompact = 0x01
	slackIDVerRaw     = 0x02

	microsPerSec = 1_000_000
)

var slackIDEncoding = base32.NewEncoding(slackIDAlphabet).WithPadding(base32.NoPadding)

func parseStandardSlackTS(ts string) (uint64, bool) {
	secStr, fracStr, found := strings.Cut(ts, ".")
	if !found || len(fracStr) != 6 {
		return 0, false
	}

	sec, err := strconv.ParseUint(secStr, 10, 64)
	if err != nil || (len(secStr) > 1 && secStr[0] == '0') {
		return 0, false
	}

	usec, err := strconv.ParseUint(fracStr, 10, 64)
	if err != nil || usec >= microsPerSec {
		return 0, false
	}

	if sec > (math.MaxUint64-(microsPerSec-1))/microsPerSec {
		return 0, false
	}

	return sec*microsPerSec + usec, true
}

func xorFeistelMask(dst []byte, round byte, in []byte) {
	var stackBuf [128]byte

	var buf []byte
	if 2+len(in) <= len(stackBuf) {
		buf = stackBuf[:2+len(in)]
	} else {
		buf = make([]byte, 2+len(in))
	}

	buf[0] = round
	copy(buf[2:], in)

	offset := 0
	for ctr := byte(0); offset < len(dst); ctr++ {
		buf[1] = ctr
		sum := sha256.Sum256(buf)

		chunk := min(len(sum), len(dst)-offset)
		for i := range chunk {
			dst[offset+i] ^= sum[i]
		}

		offset += chunk
	}
}

// mixSlackPayload applies (or reverses) a deterministic 4-round Feistel mix so
// encoded IDs appear uniform rather than sharing fixed headers or padding.
func mixSlackPayload(data []byte, forward bool) {
	if len(data) <= slackIDFeistelHead {
		return
	}

	h := data[:slackIDFeistelHead]
	b := data[slackIDFeistelHead:]

	if forward {
		xorFeistelMask(b, 1, h)
		xorFeistelMask(h, 2, b)
		xorFeistelMask(b, 3, h)
		xorFeistelMask(h, 4, b)

		return
	}

	xorFeistelMask(h, 4, b)
	xorFeistelMask(b, 3, h)
	xorFeistelMask(h, 2, b)
	xorFeistelMask(b, 1, h)
}

func allocSlackPayload(stackBuf *[64]byte, n int) []byte {
	if n <= len(stackBuf) {
		return stackBuf[:n]
	}

	return make([]byte, n)
}

// encodeSlackID reversibly encodes a Slack (channelID, ts) pair into a
// lowercase [0-9a-v] identifier (34-80 chars).
func encodeSlackID(channelID, ts string) string {
	if channelID == "" || ts == "" || len(channelID) > 255 {
		return ""
	}

	var (
		payloadBuf [64]byte
		payload    []byte
	)

	if totalUsec, ok := parseStandardSlackTS(ts); ok {
		payload = allocSlackPayload(&payloadBuf, max(10+len(channelID), slackIDMinPayload))
		payload[0] = slackIDVerCompact
		binary.BigEndian.PutUint64(payload[1:9], totalUsec)
		payload[9] = byte(len(channelID)) //nolint:gosec // length checked <= 255
		copy(payload[10:], channelID)
	} else {
		if len(ts) > 255 {
			return ""
		}

		payload = allocSlackPayload(&payloadBuf, max(3+len(channelID)+len(ts), slackIDMinPayload))
		payload[0] = slackIDVerRaw
		payload[1] = byte(len(channelID)) //nolint:gosec // length checked <= 255
		payload[2] = byte(len(ts))        //nolint:gosec // length checked <= 255
		copy(payload[3:], channelID)
		copy(payload[3+len(channelID):], ts)
	}

	mixSlackPayload(payload, true)

	encLen := slackIDEncoding.EncodedLen(len(payload))
	if encLen > slackIDMaxLen {
		return ""
	}

	var encBuf [slackIDMaxLen]byte
	slackIDEncoding.Encode(encBuf[:encLen], payload)

	return string(encBuf[:encLen])
}

func isAllZero(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}

	return true
}

func decodeCompactSlackID(raw []byte) (string, string, bool) {
	chLen := int(raw[9])
	if chLen == 0 || 10+chLen > len(raw) || !isAllZero(raw[10+chLen:]) {
		return "", "", false
	}

	totalUsec := binary.BigEndian.Uint64(raw[1:9])
	channelID := string(raw[10 : 10+chLen])

	var tsBuf [32]byte

	b := strconv.AppendUint(tsBuf[:0], totalUsec/microsPerSec, 10)
	b = append(b, '.')

	usec := totalUsec % microsPerSec
	for div := uint64(100_000); div >= 1; div /= 10 {
		b = append(b, byte('0'+(usec/div)%10))
	}

	return channelID, string(b), true
}

func decodeRawSlackID(raw []byte) (string, string, bool) {
	chLen := int(raw[1])
	tsLen := int(raw[2])

	if chLen == 0 || tsLen == 0 || 3+chLen+tsLen > len(raw) || !isAllZero(raw[3+chLen+tsLen:]) {
		return "", "", false
	}

	channelID := string(raw[3 : 3+chLen])
	ts := string(raw[3+chLen : 3+chLen+tsLen])

	return channelID, ts, true
}

// decodeSlackID reverses an identifier produced by encodeSlackID back into
// its Slack channelID and message timestamp. Legacy "sl"-prefixed IDs are also
// accepted as a fallback for backwards compatibility.
func decodeSlackID(postID string) (string, string, bool) {
	postID = strings.ToLower(postID)
	if ch, ts, ok := decodeSlackIDCore(postID); ok {
		return ch, ts, true
	}

	if strings.HasPrefix(postID, "sl") {
		return decodeSlackIDCore(postID[2:])
	}

	return "", "", false
}

func decodeSlackIDCore(postID string) (string, string, bool) {
	if len(postID) < slackIDMinLen || len(postID) > slackIDMaxLen {
		return "", "", false
	}

	var (
		srcBuf [slackIDMaxLen]byte
		rawBuf [64]byte
	)

	copy(srcBuf[:], postID)

	n, err := slackIDEncoding.Decode(rawBuf[:], srcBuf[:len(postID)])
	if err != nil || n < slackIDMinPayload {
		return "", "", false
	}

	raw := rawBuf[:n]
	mixSlackPayload(raw, false)

	switch raw[0] {
	case slackIDVerCompact:
		return decodeCompactSlackID(raw)
	case slackIDVerRaw:
		return decodeRawSlackID(raw)
	default:
		return "", "", false
	}
}

func formatSlackArchiveURL(teamDomain, channelID, ts, rootTS string) string {
	if teamDomain == "" || channelID == "" || ts == "" {
		return ""
	}

	ch := strings.ToUpper(channelID)
	pTS := strings.ReplaceAll(ts, ".", "")
	archiveURL := fmt.Sprintf("https://%s.slack.com/archives/%s/p%s", teamDomain, ch, pTS)

	if rootTS != "" && rootTS != ts {
		return archiveURL + "?thread_ts=" + rootTS + "&cid=" + ch
	}

	return archiveURL
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func parseSlackArchiveURL(rawURL string) (string, string, bool) {
	if !strings.Contains(rawURL, "/archives/") {
		return "", "", false
	}

	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" && u.Scheme != "http" {
		return "", "", false
	}

	if !strings.HasSuffix(strings.ToLower(u.Hostname()), ".slack.com") {
		return "", "", false
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "archives" || parts[1] == "" || !strings.HasPrefix(parts[2], "p") {
		return "", "", false
	}

	rawTS := parts[2][1:]
	if len(rawTS) <= 6 || !isASCIIDigits(rawTS) {
		return "", "", false
	}

	ts := rawTS[:len(rawTS)-6] + "." + rawTS[len(rawTS)-6:]

	return parts[1], ts, true
}

func threadTSFromPermalink(rawURL string) string {
	if rawURL == "" {
		return ""
	}

	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}

	return u.Query().Get("thread_ts")
}

func slackTSMillisOK(ts string) (int64, bool) {
	if totalUsec, ok := parseStandardSlackTS(ts); ok {
		return int64(totalUsec / 1000), true //nolint:gosec // bounded timestamp value
	}

	var sec, usec int64

	n, err := fmt.Sscanf(ts, "%d.%d", &sec, &usec)
	if err != nil || n != 2 || sec < 0 || usec < 0 {
		return 0, false
	}

	return sec*1000 + usec/1000, true
}

func slackTSMillis(ts string) int64 {
	ms, _ := slackTSMillisOK(ts)

	return ms
}
