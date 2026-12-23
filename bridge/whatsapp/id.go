package whatsapp

import (
	"crypto/sha256"
	"encoding/base32"
	"strings"
	"time"
)

const (
	whatsappIDAlphabet  = "0123456789abcdefghijklmnopqrstuv"
	whatsappIDPayloadSz = 10 // 80-bit SHA-256 prefix
	whatsappIDEncodedLn = 16 // (10*8/5) = 16
)

var whatsappIDEncoding = base32.NewEncoding(whatsappIDAlphabet).WithPadding(base32.NoPadding)

type msgMeta struct {
	convID    string
	waMsgID   string
	authorJID string
	isGroup   bool
	expiresAt time.Time
}

type lastSentEntry struct {
	text      string
	expiresAt time.Time
}

// encodeWhatsAppID hashes a (convID, waMsgID) pair into a deterministic
// 16-character lowercase base32 identifier ([0-9a-v]{16}), matching
// mm-go-irckit's modifyIDPattern and bridge/signal.
func encodeWhatsAppID(convID, waMsgID string) string {
	if convID == "" || waMsgID == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(convID + "\x00" + waMsgID))

	return whatsappIDEncoding.EncodeToString(sum[:whatsappIDPayloadSz])
}

// isValidWhatsAppID reports whether s is a valid 16-char [0-9a-v]{16} identifier.
func isValidWhatsAppID(s string) bool {
	if len(s) != whatsappIDEncodedLn {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'v') {
			return false
		}
	}

	return true
}

func cleanWhatsAppID(raw string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@@"))
}
