package media

import (
	"mime"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	maxSanitizedFilenameLen = 120
	maxSanitizedExtLen      = 16
	mimeTextPlain           = "text/plain"
	mimeOctetStream         = "application/octet-stream"
	mimeApplicationPDF      = "application/pdf"
)

// deterministicMIMEExts avoids platform-dependent /etc/mime.types quirks
// (such as image/jpeg resolving to ".jpe" or ".jfif").
var deterministicMIMEExts = map[string]string{
	"image/jpeg":       ".jpg",
	"image/png":        ".png",
	"image/gif":        ".gif",
	"image/webp":       ".webp",
	"image/avif":       ".avif",
	"image/bmp":        ".bmp",
	"image/svg+xml":    ".svg",
	"video/mp4":        ".mp4",
	"video/webm":       ".webm",
	"video/quicktime":  ".mov",
	"video/ogg":        ".ogv",
	"audio/ogg":        ".ogg",
	"audio/opus":       ".opus",
	"audio/mpeg":       ".mp3",
	"audio/mp4":        ".m4a",
	"audio/aac":        ".aac",
	"audio/wav":        ".wav",
	"audio/webm":       ".weba",
	"audio/flac":       ".flac",
	mimeApplicationPDF: ".pdf",
	mimeTextPlain:      ".txt",
	"text/csv":         ".csv",
	"text/markdown":    ".md",
	"application/zip":  ".zip",
}

// safeInlineMIMEs lists content types that browsers can render inline safely
// alongside X-Content-Type-Options: nosniff and restrictive CSP headers.
// Active or scriptable formats (HTML, SVG, XML, JS) are intentionally excluded.
var safeInlineMIMEs = map[string]struct{}{
	"image/jpeg":       {},
	"image/png":        {},
	"image/gif":        {},
	"image/webp":       {},
	"image/avif":       {},
	"image/bmp":        {},
	"image/x-icon":     {},
	"audio/mpeg":       {},
	"audio/ogg":        {},
	"audio/opus":       {},
	"audio/wav":        {},
	"audio/webm":       {},
	"audio/mp4":        {},
	"audio/aac":        {},
	"audio/flac":       {},
	"video/mp4":        {},
	"video/webm":       {},
	"video/ogg":        {},
	"video/quicktime":  {},
	mimeApplicationPDF: {},
	mimeTextPlain:      {},
}

// NormalizeContentType extracts the canonical lowercase MIME media type (without
// parameters), returning "" if contentType is not a valid RFC 2045 type/subtype.
func NormalizeContentType(contentType string) string {
	trimmed := strings.TrimSpace(contentType)
	if trimmed == "" {
		return ""
	}

	mt, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		base, _, ok := strings.Cut(trimmed, ";")
		if !ok {
			return ""
		}

		mt, _, err = mime.ParseMediaType(strings.TrimSpace(base))
		if err != nil {
			return ""
		}
	}

	mt = strings.ToLower(strings.TrimSpace(mt))

	typ, sub, ok := strings.Cut(mt, "/")
	if !ok || typ == "" || sub == "" || strings.ContainsRune(sub, '/') {
		return ""
	}

	return mt
}

// IsSafeInlineMIME reports whether contentType may be served with
// Content-Disposition: inline.
func IsSafeInlineMIME(contentType string) bool {
	mt := NormalizeContentType(contentType)
	_, ok := safeInlineMIMEs[mt]

	return ok
}

// ExtensionForMIME returns a safe leading-dot file extension for contentType,
// or "" if none is known.
func ExtensionForMIME(contentType string) string {
	mt := NormalizeContentType(contentType)
	if mt == "" || mt == mimeOctetStream {
		return ""
	}

	if ext, ok := deterministicMIMEExts[mt]; ok {
		return ext
	}

	exts, err := mime.ExtensionsByType(mt)
	if err != nil || len(exts) == 0 {
		return ""
	}

	for _, raw := range exts {
		ext := strings.ToLower(strings.TrimSpace(raw))
		if isSafeMIMEExt(ext) {
			return ext
		}
	}

	return ""
}

func isSafeMIMEExt(ext string) bool {
	if len(ext) < 2 || len(ext) > 12 || ext[0] != '.' {
		return false
	}

	for i := 1; i < len(ext); i++ {
		c := ext[i]
		isLowerAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'

		if !isLowerAlpha && !isDigit && c != '-' && c != '_' {
			return false
		}
	}

	return true
}

func splitSanitizedExt(name string) (string, string) {
	ext := filepath.Ext(name)
	if ext == "" || ext == "." || len(ext) > maxSanitizedExtLen || strings.ContainsRune(ext, ' ') {
		return name, ""
	}

	return strings.TrimSuffix(name, ext), ext
}

func isWindowsReservedName(stem string) bool {
	base, _, _ := strings.Cut(stem, ".")
	base = strings.ToUpper(strings.TrimRight(base, " ."))

	switch base {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// SanitizeFilename returns a single-component, filesystem- and URL-safe filename,
// deriving an extension from contentType when name is empty or extensionless.
func SanitizeFilename(name, contentType string) string {
	// Normalize both POSIX and Windows separators before taking the base component.
	normalized := strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	if idx := strings.LastIndexByte(normalized, '/'); idx >= 0 {
		normalized = normalized[idx+1:]
	}

	cleaned := scrubFilenameChars(normalized)
	cleaned = strings.TrimLeft(cleaned, ". ")
	cleaned = strings.TrimRight(cleaned, ". ")

	if cleaned == "" || cleaned == "." || cleaned == ".." {
		ext := ExtensionForMIME(contentType)
		if ext == "" {
			return "attachment.bin"
		}

		return "attachment" + ext
	}

	stem, ext := splitSanitizedExt(cleaned)

	if ext == "" {
		if derived := ExtensionForMIME(contentType); derived != "" {
			ext = derived
		}
	}

	if isWindowsReservedName(stem) {
		stem = "_" + stem
	}

	if len(stem)+len(ext) > maxSanitizedFilenameLen {
		maxStem := max(maxSanitizedFilenameLen-len(ext), 1)
		stem = truncateUTF8(stem, maxStem)
		stem = strings.TrimRight(stem, ". ")

		if stem == "" {
			stem = "attachment"
		}
	}

	return stem + ext
}

func scrubFilenameChars(s string) string {
	var b strings.Builder

	b.Grow(len(s))

	lastSpace := false

	for _, r := range s {
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			continue
		}

		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			b.WriteByte('_')

			lastSpace = false
		default:
			if unicode.IsSpace(r) {
				if !lastSpace {
					b.WriteByte(' ')

					lastSpace = true
				}
			} else {
				b.WriteRune(r)

				lastSpace = false
			}
		}
	}

	return strings.TrimSpace(b.String())
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}

	var b strings.Builder

	b.Grow(maxBytes)

	for _, r := range s {
		if b.Len()+len(string(r)) > maxBytes {
			break
		}

		b.WriteRune(r)
	}

	return b.String()
}
