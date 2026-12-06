//go:build signal

package signal

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"strings"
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
}

func xorMask(dst, mask []byte) {
	for i := range dst {
		dst[i] ^= mask[i]
	}
}

func feistelMask(round byte, in []byte, n int) []byte {
	out := make([]byte, 0, n+sha256.Size)
	buf := make([]byte, 2+len(in))
	buf[0] = round
	copy(buf[2:], in)

	for ctr := byte(0); len(out) < n; ctr++ {
		buf[1] = ctr
		sum := sha256.Sum256(buf)
		out = append(out, sum[:]...)
	}

	return out[:n]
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
		xorMask(b, feistelMask(1, h, len(b)))
		xorMask(h, feistelMask(2, b, signalIDFeistelHead))
		xorMask(b, feistelMask(3, h, len(b)))
		xorMask(h, feistelMask(4, b, signalIDFeistelHead))

		return
	}

	xorMask(h, feistelMask(4, b, signalIDFeistelHead))
	xorMask(b, feistelMask(3, h, len(b)))
	xorMask(h, feistelMask(2, b, signalIDFeistelHead))
	xorMask(b, feistelMask(1, h, len(b)))
}

func msgFingerprint(convID, authorACI string) [4]byte {
	key := convID
	if authorACI != "" {
		key = convID + "\x00" + authorACI
	}

	sum := sha256.Sum256([]byte(key))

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

	s := strings.ToLower(strings.TrimSpace(encoded))
	if len(s) != signalIDEncodedLn {
		return 0, zero, false
	}

	raw, err := signalIDEncoding.DecodeString(s)
	if err != nil || len(raw) != signalIDPayloadSz {
		return 0, zero, false
	}

	mixSignalPayload(raw, false)

	var be8 [8]byte
	copy(be8[2:], raw[:6])

	ts := binary.BigEndian.Uint64(be8[:])

	var fp [4]byte
	copy(fp[:], raw[6:])

	return ts, fp, true
}
