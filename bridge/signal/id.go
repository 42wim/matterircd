//go:build signal

package signal

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"strings"
	"time"
)

const (
	signalIDAlphabet    = "0123456789abcdefghijklmnopqrstuv"
	signalIDPayloadSz   = 10 // 6-byte uint48 timestampMs + 4-byte sha256(convID)[:4]
	signalIDEncodedLn   = 16 // (10*8/5) = 16
	signalIDFeistelHead = 4
	maxUint48           = (uint64(1) << 48) - 1
)

var signalIDEncoding = base32.NewEncoding(signalIDAlphabet).WithPadding(base32.NoPadding)

type msgMeta struct {
	convID    string
	timestamp uint64
	authorACI string
	isGroup   bool
	deleted   bool
	expiresAt time.Time
}

type lastSentEntry struct {
	text      string
	expiresAt time.Time
}

func xorFeistelRound(dst []byte, round byte, in []byte) {
	var buf [2 + signalIDPayloadSz]byte

	buf[0] = round
	n := copy(buf[2:], in)
	inBuf := buf[:2+n]

	for off, ctr := 0, byte(0); off < len(dst); ctr++ {
		inBuf[1] = ctr
		sum := sha256.Sum256(inBuf)
		copied := min(len(dst)-off, len(sum))

		for i := range copied {
			dst[off+i] ^= sum[i]
		}

		off += copied
	}
}

// mixSignalPayload applies (or reverses) a deterministic 4-round Feistel mix so
// encoded IDs appear uniform rather than sharing timestamp prefixes.
func mixSignalPayload(data []byte, forward bool) {
	if len(data) <= signalIDFeistelHead {
		return
	}

	h := data[:signalIDFeistelHead]
	b := data[signalIDFeistelHead:]

	if forward {
		xorFeistelRound(b, 1, h)
		xorFeistelRound(h, 2, b)
		xorFeistelRound(b, 3, h)
		xorFeistelRound(h, 4, b)

		return
	}

	xorFeistelRound(h, 4, b)
	xorFeistelRound(b, 3, h)
	xorFeistelRound(h, 2, b)
	xorFeistelRound(b, 1, h)
}

func msgFingerprint(convID, authorACI string) [4]byte {
	var sum [sha256.Size]byte

	need := len(convID)
	if authorACI != "" {
		need += 1 + len(authorACI)
	}

	if need <= 128 {
		var buf [128]byte

		n := copy(buf[:], convID)
		if authorACI != "" {
			buf[n] = 0
			n += 1 + copy(buf[n+1:], authorACI)
		}

		sum = sha256.Sum256(buf[:n])
	} else {
		key := convID
		if authorACI != "" {
			key = convID + "\x00" + authorACI
		}

		sum = sha256.Sum256([]byte(key))
	}

	var out [4]byte
	copy(out[:], sum[:4])

	return out
}

// encodeSignalID packs a Signal (conversationID, authorACI, timestampMs) tuple into
// a fixed 16-character lowercase identifier ([0-9a-v]{16}), matching bridge/msteams.
func encodeSignalID(convID, authorACI string, ts uint64) string {
	if convID == "" || ts == 0 || ts > maxUint48 {
		return ""
	}

	var be8 [8]byte
	binary.BigEndian.PutUint64(be8[:], ts)

	var buf [signalIDPayloadSz]byte
	copy(buf[:6], be8[2:])

	fp := msgFingerprint(convID, authorACI)
	copy(buf[6:], fp[:])

	mixSignalPayload(buf[:], true)

	return signalIDEncoding.EncodeToString(buf[:])
}

// decodeSignalID decodes a 16-char [0-9a-v]{16} identifier into its millisecond
// timestamp and 32-bit conversation fingerprint.
func decodeSignalID(encoded string) (uint64, [4]byte, bool) {
	var zero [4]byte

	s := strings.TrimSpace(encoded)
	if len(s) != signalIDEncodedLn {
		return 0, zero, false
	}

	var lower [signalIDEncodedLn]byte

	for i := range signalIDEncodedLn {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}

		lower[i] = c
	}

	var raw [signalIDPayloadSz]byte

	n, err := signalIDEncoding.Decode(raw[:], lower[:])
	if err != nil || n != signalIDPayloadSz {
		return 0, zero, false
	}

	mixSignalPayload(raw[:], false)

	var be8 [8]byte
	copy(be8[2:], raw[:6])

	ts := binary.BigEndian.Uint64(be8[:])

	var fp [4]byte
	copy(fp[:], raw[6:])

	return ts, fp, true
}
