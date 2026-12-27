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

	ext := strings.ToLower(strings.TrimSpace(exts[0]))
	if !strings.HasPrefix(ext, ".") || len(ext) > 12 {
		return ""
	}

	return ext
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

	ext := filepath.Ext(cleaned)
	if len(ext) > maxSanitizedExtLen || strings.ContainsRune(ext, ' ') {
		ext = ""
	}

	stem := strings.TrimSuffix(cleaned, ext)

	if ext == "" {
		if derived := ExtensionForMIME(contentType); derived != "" {
			ext = derived
		}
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
