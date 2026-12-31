package utils

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"mime"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
)

// IRCColor represents a pre-parsed IRC color for fast distance calculations.
type IRCColor struct {
	Code    string
	R, G, B int
}

// ProcessMessageOpts holds the configuration for text processing
type ProcessMessageOpts struct {
	DisableEmoji bool
	CustomEmoji  map[string]string

	DisableMarkdown    bool
	SyntaxHighlighting string
	CodeBlockPrefix    string
	CodeBlockSeparator string
	BlockquoteChar     string
	InlineCodeChar     string
	LinkText           string
	LinkURL            string
	Unicode            bool

	PreserveNewLines string // "all" (default), "max-one", or "none" / "zero"
}

// SummaryOpts holds configuration for shortening and summarizing text.
type SummaryOpts struct {
	DisableEmoji bool
	CustomEmoji  map[string]string

	DisableMarkdown bool
	BlockquoteChar  string
	InlineCodeChar  string
	LinkText        string
	LinkURL         string
	MaxLength       int
	UncountedPrefix string
	Unicode         bool
}

// Reuse bytes.Buffer for Chroma to prevent large chunk allocations
var chromaBufPool = sync.Pool{
	New: func() any {
		// Pre-allocate 1KB to handle most code blocks without slice growth
		return bytes.NewBuffer(make([]byte, 0, 1024))
	},
}

// Precalculate the palette on first access and cache the returned slice.
var getIRCPalette = sync.OnceValue(func() []IRCColor {
	// 00-98 raw hex codes
	rawColors := []string{
		// 00-15
		"FFFFFF", "000000", "00007F", "009300", "FF0000", "7F0000", "9C009C", "FC7F00",
		"FFFF00", "00FC00", "009393", "00FFFF", "0000FC", "FF00FF", "7F7F7F", "D2D2D2",
		// 16-31
		"470000", "472100", "474700", "324700", "004700", "00472C", "004747", "002747",
		"000047", "2E0047", "470047", "47002A", "740000", "743A00", "747400", "517400",
		// 32-47
		"007400", "007449", "007474", "004074", "000074", "4B0074", "740074", "740045",
		"B50000", "B56300", "B5B500", "7DB500", "00B500", "00B571", "00B5B5", "0063B5",
		// 48-63
		"0000B5", "7500B5", "B500B5", "B5006B", "FF0000", "FF8C00", "FFFF00", "B2FF00",
		"00FF00", "00FFA0", "00FFFF", "008CFF", "0000FF", "A500FF", "FF00FF", "FF0098",
		// 64-79
		"FF5959", "FFB459", "FFFF71", "CFFF60", "6FFF6F", "65FFC9", "6DFFFF", "59B4FF",
		"5959FF", "C459FF", "FF66FF", "FF59BC", "FF9C9C", "FFD39C", "FFFF9C", "E2FF9C",
		// 80-95
		"9CFF9C", "9CFFDB", "9CFFFF", "9CD3FF", "9C9CFF", "DC9CFF", "FF9CFF", "FF94D3",
		"000000", "131313", "282828", "363636", "4D4D4D", "656565", "818181", "9F9F9F",
		// 96-98
		"BCBCBC", "E2E2E2", "FFFFFF",
	}

	// Use a map to track and exclude duplicates.
	// Because we iterate from 0 to 98, standard codes (0-15) are saved first.
	seenHex := make(map[string]bool)

	var palette []IRCColor

	for i, hex := range rawColors {
		if seenHex[hex] {
			continue
		}

		seenHex[hex] = true

		r, _ := strconv.ParseInt(hex[0:2], 16, 32)
		g, _ := strconv.ParseInt(hex[2:4], 16, 32)
		b, _ := strconv.ParseInt(hex[4:6], 16, 32)

		palette = append(palette, IRCColor{
			Code: fmt.Sprintf("%02d", i),
			R:    int(r), G: int(g), B: int(b),
		})
	}

	return palette
})

// FindClosestIRCColor uses the precalculated palette to quickly find the nearest match.
func FindClosestIRCColor(hexColor string) string {
	palette := getIRCPalette()

	hexColor = strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(hexColor), "#"))
	if len(hexColor) == 3 {
		hexColor = string([]byte{
			hexColor[0], hexColor[0],
			hexColor[1], hexColor[1],
			hexColor[2], hexColor[2],
		})
	}

	if len(hexColor) != 6 {
		return "01"
	}

	r64, rErr := strconv.ParseInt(hexColor[0:2], 16, 32)
	g64, gErr := strconv.ParseInt(hexColor[2:4], 16, 32)
	b64, bErr := strconv.ParseInt(hexColor[4:6], 16, 32)

	if rErr != nil || gErr != nil || bErr != nil {
		return "01"
	}

	r1, g1, b1 := int(r64), int(g64), int(b64)

	minDist := math.MaxInt32
	bestCode := "01"

	for _, c := range palette {
		// Calculate the mean red level to adjust weights dynamically
		rMean := (r1 + c.R) / 2

		rDiff := r1 - c.R
		gDiff := g1 - c.G
		bDiff := b1 - c.B

		// "Redmean" perceptual distance approximation.
		// This heavily weights Green (which controls perceived luminosity) and
		// dynamically scales Red/Blue weighting based on how bright the red channel is.
		dist := (((512 + rMean) * rDiff * rDiff) >> 8) + (4 * gDiff * gDiff) + (((767 - rMean) * bDiff * bDiff) >> 8)

		if dist == 0 {
			return c.Code
		}

		if dist < minDist {
			minDist = dist
			bestCode = c.Code
		}
	}

	return bestCode
}

// NormalizeHexColor converts "#RRGGBB", "RRGGBB", "#RGB", "rgb(r, g, b)", or
// "rgba(r, g, b, a)" (with optional trailing "!important") into an uppercase
// 6-character hex string ("RRGGBB"), or "" if invalid or fully transparent.
func NormalizeHexColor(raw string) string {
	s := trimCSSImportant(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}

	if len(s) > 5 && s[len(s)-1] == ')' {
		if strings.EqualFold(s[:4], "rgb(") {
			return parseRGBToHex(s[4:len(s)-1], false)
		}

		if len(s) > 6 && strings.EqualFold(s[:5], "rgba(") {
			return parseRGBToHex(s[5:len(s)-1], true)
		}
	}

	s = strings.TrimPrefix(s, "#")

	var buf [6]byte

	switch len(s) {
	case 3:
		for i := range 3 {
			ch, ok := upperHexByte(s[i])
			if !ok {
				return ""
			}

			buf[i*2] = ch
			buf[i*2+1] = ch
		}
	case 6:
		changed := false

		for i := range 6 {
			ch, ok := upperHexByte(s[i])
			if !ok {
				return ""
			}

			if ch != s[i] {
				changed = true
			}

			buf[i] = ch
		}

		if !changed {
			return s
		}
	default:
		return ""
	}

	return string(buf[:])
}

func trimCSSImportant(s string) string {
	const suffix = "!important"

	if len(s) >= len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix) {
		return strings.TrimSpace(s[:len(s)-len(suffix)])
	}

	return s
}

func upperHexByte(ch byte) (byte, bool) {
	switch {
	case ch >= '0' && ch <= '9', ch >= 'A' && ch <= 'F':
		return ch, true
	case ch >= 'a' && ch <= 'f':
		return ch - ('a' - 'A'), true
	default:
		return 0, false
	}
}

func parseRGBChannel(s string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v < 0 || v > 255 {
		return 0, false
	}

	return v, true
}

func parseRGBToHex(inner string, hasAlpha bool) string {
	const hexDigits = "0123456789ABCDEF"

	rStr, rest, ok := strings.Cut(inner, ",")
	if !ok {
		return ""
	}

	gStr, rest, ok := strings.Cut(rest, ",")
	if !ok {
		return ""
	}

	bStr := rest
	if hasAlpha {
		var aStr string

		bStr, aStr, ok = strings.Cut(rest, ",")
		if !ok {
			return ""
		}

		alpha, err := strconv.ParseFloat(strings.TrimSpace(aStr), 64)
		if err != nil || !(alpha > 0) {
			return ""
		}
	} else if strings.ContainsRune(rest, ',') {
		return ""
	}

	r, ok := parseRGBChannel(rStr)
	if !ok {
		return ""
	}

	g, ok := parseRGBChannel(gStr)
	if !ok {
		return ""
	}

	b, ok := parseRGBChannel(bStr)
	if !ok {
		return ""
	}

	buf := [6]byte{
		hexDigits[r>>4], hexDigits[r&0x0F],
		hexDigits[g>>4], hexDigits[g&0x0F],
		hexDigits[b>>4], hexDigits[b&0x0F],
	}

	return string(buf[:])
}

func isUnreadableThemeGray(hex string) bool {
	r := hexPairToByte(hex[0], hex[1])
	g := hexPairToByte(hex[2], hex[3])
	b := hexPairToByte(hex[4], hex[5])

	maxC := max(r, g, b)
	minC := min(r, g, b)

	if maxC-minC >= 16 {
		return false
	}

	lum := (299*r + 587*g + 114*b) / 1000

	return lum <= 40 || lum >= 235
}

func hexPairToByte(hi, lo byte) int {
	return hexNibble(hi)<<4 | hexNibble(lo)
}

func hexNibble(ch byte) int {
	if ch >= '0' && ch <= '9' {
		return int(ch - '0')
	}

	return int(ch-'A') + 10
}

// FormatIRCFontColor maps an RGB/hex color string to IRC open/close color codes:
// "\x04RRGGBB" / "\x04" when enableHex is true, or "\x03NN" / "\x03" via
// FindClosestIRCColor otherwise. Filters near-black/near-white default theme
// grays that become unreadable on dark or light IRC terminals.
func FormatIRCFontColor(raw string, enableHex bool) (string, string) {
	hex := NormalizeHexColor(raw)
	if hex == "" || isUnreadableThemeGray(hex) {
		return "", ""
	}

	if enableHex {
		return "\x04" + hex, "\x04"
	}

	return "\x03" + FindClosestIRCColor(hex), "\x03"
}

// FormatAndShortenSummary formats markdown/emoji, collapses newlines, and shortens text.
func FormatAndShortenSummary(text string, opts SummaryOpts) string {
	if text == "" {
		return ""
	}

	text = formatSummaryText(text, opts)

	if opts.MaxLength <= 0 || len(text) <= opts.MaxLength {
		return text
	}

	ellipsis := "..."
	if opts.Unicode {
		ellipsis = "…"
	}

	var b strings.Builder
	b.Grow(opts.MaxLength + 16)
	currentLimit := opts.MaxLength

	msg := text
	for len(msg) > 0 {
		if b.Len() >= currentLimit {
			break
		}

		idx := strings.IndexAny(msg, " \t")
		switch idx {
		case -1:
			processSummaryWord(&b, msg, opts.UncountedPrefix, ellipsis, &currentLimit)
			msg = ""
		case 0:
			if b.Len() < currentLimit {
				b.WriteByte(msg[0])
			}

			msg = msg[1:]
		default:
			processSummaryWord(&b, msg[:idx], opts.UncountedPrefix, ellipsis, &currentLimit)
			msg = msg[idx:]
		}
	}

	// Only append ellipsis if we actually cut the message short
	if len(msg) > 0 {
		b.WriteByte('\x0f')
		b.WriteByte(' ')
		b.WriteString(ellipsis)
	}

	return b.String()
}

var summaryCRReplacer = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// formatSummaryText formats multi-line summary text per line before collapsing
// newlines into spaces so block-level constructs (e.g. headings) do not bleed
// across lines, while rendering fenced code blocks as inline code.
//
//nolint:funlen,gocognit,gocyclo
func formatSummaryText(text string, opts SummaryOpts) string {
	if strings.IndexByte(text, '\r') >= 0 {
		text = summaryCRReplacer.Replace(text)
	}

	if !strings.ContainsRune(text, '\n') {
		return formatMarkdownAndEmoji(
			text,
			opts.DisableMarkdown,
			opts.DisableEmoji,
			opts.BlockquoteChar,
			opts.InlineCodeChar,
			opts.LinkText,
			opts.LinkURL,
			opts.CustomEmoji,
			opts.Unicode,
		)
	}

	if opts.DisableMarkdown {
		text = strings.ReplaceAll(text, "\n", " ")
		if !opts.DisableEmoji {
			text = EmojiReplaceAliases(text, opts.CustomEmoji)
		}

		return text
	}

	var (
		b          strings.Builder
		codeBuf    strings.Builder
		inCode     bool
		codeMarker string
		codeStart  string
		codeEnd    string
	)

	earlyLimit := 0
	if opts.MaxLength > 0 && opts.UncountedPrefix == "" {
		earlyLimit = opts.MaxLength
	}

	if earlyLimit > 0 {
		b.Grow(min(len(text)+32, earlyLimit+64))
	} else {
		b.Grow(len(text) + 32)
	}

	first := true
	writePart := func(part string) {
		if !first {
			b.WriteByte(' ')
		}

		first = false

		b.WriteString(part)
	}

	flushCode := func() {
		if codeStart == "" {
			codeStart, codeEnd = inlineCodeDelims(opts.InlineCodeChar)
		}

		writePart(codeStart + codeBuf.String() + codeEnd)
		codeBuf.Reset()
	}

	for text != "" {
		line, rest, _ := strings.Cut(text, "\n")
		text = rest
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)

		if inCode {
			if closeIdx, closeEnd, _ := findCodeBlockClose(line, trimmed, codeMarker); closeIdx >= 0 {
				inCode = false

				appendNonEmptySummaryCode(&codeBuf, line[:closeIdx], earlyLimit, b.Len())
				flushCode()
				writeSummaryTrailing(line[closeEnd:], writePart, opts)

				if earlyLimit > 0 && b.Len() >= earlyLimit && text != "" {
					b.WriteByte(' ')

					break
				}

				continue
			}

			if earlyLimit > 0 && b.Len()+codeBuf.Len() >= earlyLimit {
				inCode = false

				flushCode()
				b.WriteByte(' ')

				break
			}

			appendSummaryCodeLine(&codeBuf, line, earlyLimit, b.Len())

			continue
		}

		if marker, lang, ok := parseCodeFenceOpen(trimmed); ok {
			codeMarker = marker
			inCode = true

			if lang != "" {
				codeBuf.WriteString(lang)
			}

			continue
		}

		writePart(formatMarkdownAndEmoji(line, false, opts.DisableEmoji, opts.BlockquoteChar, opts.InlineCodeChar, opts.LinkText, opts.LinkURL, opts.CustomEmoji, opts.Unicode))

		if earlyLimit > 0 && b.Len() >= earlyLimit && text != "" {
			b.WriteByte(' ')

			break
		}
	}

	if inCode {
		flushCode()
	}

	return b.String()
}

func appendNonEmptySummaryCode(codeBuf *strings.Builder, raw string, earlyLimit, writtenLen int) {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		appendSummaryCodeLine(codeBuf, trimmed, earlyLimit, writtenLen)
	}
}

func writeSummaryTrailing(raw string, writePart func(string), opts SummaryOpts) {
	if trailing := strings.TrimSpace(raw); trailing != "" {
		writePart(formatMarkdownAndEmoji(trailing, false, opts.DisableEmoji, opts.BlockquoteChar, opts.InlineCodeChar, opts.LinkText, opts.LinkURL, opts.CustomEmoji, opts.Unicode))
	}
}

func appendSummaryCodeLine(codeBuf *strings.Builder, line string, earlyLimit, writtenLen int) {
	if codeBuf.Len() > 0 {
		codeBuf.WriteByte(' ')
	}

	if earlyLimit > 0 {
		remainingBudget := max(earlyLimit-writtenLen-codeBuf.Len(), 0) + 64
		if len(line) > remainingBudget {
			cut := remainingBudget
			for cut > 0 && (line[cut]&0xC0) == 0x80 {
				cut--
			}

			line = line[:cut]
		}
	}

	codeBuf.WriteString(line)
}

// FormatFullCodeBlock handles syntax highlighting entirely in-memory and yields lines
func FormatFullCodeBlock(text, lexer, indent string, opts ProcessMessageOpts, yield func(string)) {
	// Prepend the block's leading markdown indentation to the IRC prefix
	prefix := indent + opts.CodeBlockPrefix

	if text == "" {
		yield(prefix + " ")
		return
	}

	if lexer != "" {
		yield(prefix + "\x16" + lexer + "\x16")
	}

	mayHaveGridTable := opts.Unicode && !opts.DisableMarkdown && (strings.Contains(text, "+-") || strings.Contains(text, "+="))
	if opts.SyntaxHighlighting == "" && !mayHaveGridTable {
		emitLines(text, prefix, yield)

		return
	}

	normLexer := normalizeLexer(lexer)

	var (
		chromaLexer chroma.Lexer
		hasLexer    bool
		lexerLoaded bool
	)

	loadLexer := func() (chroma.Lexer, bool) {
		if !lexerLoaded {
			_, chromaLexer, hasLexer = lookupChromaLexer(normLexer)
			lexerLoaded = true
		}

		return chromaLexer, hasLexer
	}

	if mayHaveGridTable && isASCIIGridTableLexerWithLookup(normLexer, loadLexer) {
		if emitASCIIGridTables(text, prefix, func(seg string) {
			if opts.SyntaxHighlighting == "" {
				emitLines(seg, prefix, yield)

				return
			}

			l, ok := loadLexer()
			highlightAndEmitCodeBlock(seg, l, ok, prefix, opts, yield)
		}, yield) {
			return
		}
	}

	if opts.SyntaxHighlighting == "" {
		emitLines(text, prefix, yield)

		return
	}

	l, ok := loadLexer()
	highlightAndEmitCodeBlock(text, l, ok, prefix, opts, yield)
}

type chromaThemeCacheKey struct {
	formatter string
	style     string
}

const (
	maxChromaThemeCache = 64
	chromaFormatterTTY  = "terminal"
)

var (
	chromaThemeMu    sync.RWMutex
	chromaThemeCache = make(map[chromaThemeCacheKey]map[chroma.TokenType]string)
)

func isTerminalChromaFormatter(name string) bool {
	switch name {
	case chromaFormatterTTY, "terminal8", "terminal16", "terminal256", "terminal16m":
		return true
	default:
		return false
	}
}

func styleTypesWithDefaults(s *chroma.Style) []chroma.TokenType {
	types := s.Types()

	var hasText, hasBG bool

	for _, tt := range types {
		switch tt {
		case chroma.Text:
			hasText = true
		case chroma.Background:
			hasBG = true
		}
	}

	if !hasText {
		types = append(types, chroma.Text)
	}

	if !hasBG {
		types = append(types, chroma.Background)
	}

	return types
}

func getTerminalChromaTheme(formatterName, styleName string, f chroma.Formatter, s *chroma.Style) map[chroma.TokenType]string {
	key := chromaThemeCacheKey{formatter: formatterName, style: styleName}

	chromaThemeMu.RLock()

	cached := chromaThemeCache[key]

	chromaThemeMu.RUnlock()

	if cached != nil {
		return cached
	}

	types := styleTypesWithDefaults(s)

	probeTokens := make([]chroma.Token, len(types))
	for i, tt := range types {
		probeTokens[i] = chroma.Token{Type: tt, Value: "\x00"}
	}

	var tmp bytes.Buffer

	err := f.Format(&tmp, s, chroma.Literator(probeTokens...))
	if err != nil {
		return nil
	}

	parts := strings.Split(tmp.String(), "\x00")
	if len(parts) != len(types)+1 {
		return nil
	}

	theme := make(map[chroma.TokenType]string, len(types))
	for i, tt := range types {
		seg := parts[i]
		if i > 0 {
			seg = strings.TrimPrefix(seg, "\x1b[0m")
		}

		theme[tt] = seg
	}

	chromaThemeMu.Lock()

	if len(chromaThemeCache) < maxChromaThemeCache {
		chromaThemeCache[key] = theme
	}

	chromaThemeMu.Unlock()

	return theme
}

func lookupChromaThemeColor(theme map[chroma.TokenType]string, tt chroma.TokenType) string {
	if clr, ok := theme[tt]; ok {
		return clr
	}

	if clr, ok := theme[tt.SubCategory()]; ok {
		return clr
	}

	if clr, ok := theme[tt.Category()]; ok {
		return clr
	}

	if clr, ok := theme[chroma.Text]; ok {
		return clr
	}

	return theme[chroma.Background]
}

func writeChromaToken(buf *bytes.Buffer, formatting, text, resetSeq string) {
	if formatting == "" {
		buf.WriteString(text)

		return
	}

	start := 0
	for start < len(text) {
		nlOff := strings.IndexByte(text[start:], '\n')
		if nlOff < 0 {
			buf.WriteString(formatting)
			buf.WriteString(text[start:])
			buf.WriteString(resetSeq)

			return
		}

		nlPos := start + nlOff
		lineEnd := nlPos

		if lineEnd > start && text[lineEnd-1] == '\r' {
			lineEnd--
		}

		buf.WriteString(formatting)
		buf.WriteString(text[start:lineEnd])
		buf.WriteString(resetSeq)
		buf.WriteString(text[lineEnd : nlPos+1])
		start = nlPos + 1
	}
}

func formatTerminalChroma(buf *bytes.Buffer, theme map[chroma.TokenType]string, it chroma.Iterator) {
	for token := it(); token != chroma.EOF; token = it() {
		clr := lookupChromaThemeColor(theme, token.Type)
		writeChromaToken(buf, clr, token.Value, "\x1b[0m")
	}
}

const maxHighlightBytes = 64 * 1024

func highlightChromaIntoBuffer(buf *bytes.Buffer, text string, l chroma.Lexer, formatter, style string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("chroma panic: %v", r)
		}
	}()

	f := formatters.Get(formatter)
	if f == nil {
		f = formatters.Fallback
	}

	s := styles.Get(style)
	if s == nil {
		s = styles.Fallback
	}

	it, err := l.Tokenise(nil, text)
	if err != nil {
		return err
	}

	if isTerminalChromaFormatter(formatter) {
		if theme := getTerminalChromaTheme(formatter, s.Name, f, s); theme != nil {
			formatTerminalChroma(buf, theme, it)

			return nil
		}
	}

	return f.Format(buf, s, it)
}

func trimHighlightedTrailingNewline(buf *bytes.Buffer, formatter string) {
	bs := buf.Bytes()

	// Determine which reset sequence to look for based on the formatter
	resetSeq := "\x1b[0m" // Default for terminal* formatters
	if strings.HasPrefix(formatter, "mirc") {
		resetSeq = "\x0f"
	}

	hasReset := bytes.HasSuffix(bs, []byte(resetSeq))

	end := len(bs)
	if hasReset {
		end -= len(resetSeq)
	}

	// Work around https://github.com/alecthomas/chroma/issues/716
	// Safely strip the trailing newline without touching the linePrefix
	if end > 0 && bs[end-1] == '\n' {
		end--
		// Also safely handle \r\n just in case
		if end > 0 && bs[end-1] == '\r' {
			end--
		}
	}

	buf.Truncate(end)

	if hasReset {
		buf.WriteString(resetSeq)
	}
}

func highlightAndEmitCodeBlock(text string, l chroma.Lexer, hasLexer bool, prefix string, opts ProcessMessageOpts, yield func(string)) {
	if opts.SyntaxHighlighting == "" || !hasLexer || l == nil || len(text) > maxHighlightBytes || l.Config().Name == lexers.Fallback.Config().Name || l.Config().Name == "plaintext" {
		emitLines(text, prefix, yield)

		return
	}

	formatter, style := "terminal256", "pygments"
	if idx := strings.IndexByte(opts.SyntaxHighlighting, ':'); idx >= 0 {
		formatter = opts.SyntaxHighlighting[:idx]
		style = opts.SyntaxHighlighting[idx+1:]
	}

	bufInter := chromaBufPool.Get()

	buf, ok := bufInter.(*bytes.Buffer)
	if !ok {
		// Fallback just in case the pool returns something unexpected
		buf = bytes.NewBuffer(make([]byte, 0, 1024))
	}

	defer func() {
		// Prevent memory leaks from massive pasted code blocks.
		// If the buffer grew beyond 64KB, let the garbage collector claim it.
		if buf.Cap() <= 64*1024 {
			buf.Reset()
			chromaBufPool.Put(buf)
		}
	}()

	err := highlightChromaIntoBuffer(buf, text, l, formatter, style)
	if err != nil {
		// Fallback
		emitLines(text, prefix, yield)

		return
	}

	trimHighlightedTrailingNewline(buf, formatter)
	emitLinesBytes(buf.Bytes(), prefix, yield)
}

// FormatMarkdownAndEmoji applies Markdown formatting and Emoji alias replacement.
// It utilizes a fast-path single-pass check to bypass processing entirely if no
// trigger characters are present, drastically reducing allocations and CPU usage.
func FormatMarkdownAndEmoji(msg string, disableMarkdown bool, disableEmoji bool, blockQuoteChar string, inlineCode string, customEmoji map[string]string, useUnicode ...bool) string {
	enableUnicode := len(useUnicode) > 0 && useUnicode[0]

	return formatMarkdownAndEmoji(msg, disableMarkdown, disableEmoji, blockQuoteChar, inlineCode, defaultLinkText, "", customEmoji, enableUnicode)
}

// FormatMarkdownAndEmojiWithOpts applies Markdown formatting and Emoji alias
// replacement using ProcessMessageOpts (including custom link styling).
func FormatMarkdownAndEmojiWithOpts(msg string, opts ProcessMessageOpts) string {
	return formatMarkdownAndEmojiWithList(msg, opts, true, false)
}

func formatMarkdownAndEmojiWithList(msg string, opts ProcessMessageOpts, allowUnorderedList, inDiffBlock bool) string {
	if !opts.DisableMarkdown {
		return markdown2ircWithListAndEmoji(msg, opts.BlockquoteChar, opts.InlineCodeChar, opts.LinkText, opts.LinkURL, opts.Unicode, allowUnorderedList, inDiffBlock, opts.DisableEmoji, opts.CustomEmoji)
	}

	if !opts.DisableEmoji {
		msg = EmojiReplaceAliases(msg, opts.CustomEmoji)
	}

	return msg
}

func formatMarkdownAndEmoji(msg string, disableMarkdown, disableEmoji bool, blockQuoteChar, inlineCode, linkText, linkURL string, customEmoji map[string]string, enableUnicode bool) string {
	if !disableMarkdown {
		return markdown2ircWithListAndEmoji(msg, blockQuoteChar, inlineCode, linkText, linkURL, enableUnicode, true, false, disableEmoji, customEmoji)
	}

	if !disableEmoji {
		msg = EmojiReplaceAliases(msg, customEmoji)
	}

	return msg
}

func ircEmphasisMarkdown(c byte) (string, bool) {
	switch c {
	case '\x02':
		return "**", true // Bold      0x02
	case '\x1d':
		return "_", true // Italics   0x1D
	case '\x1e':
		return "~~", true // Strikethr 0x1E
	case '\x11':
		return "`", true // Monospace 0x11
	default:
		return "", false
	}
}

var (
	ircControlByte = [256]bool{
		'\x02': true, '\x03': true, '\x04': true, '\x0f': true,
		'\x11': true, '\x16': true, '\x1d': true, '\x1e': true, '\x1f': true,
	}
	ircEmphasisByte = [256]bool{
		'\x02': true, '\x0f': true, '\x11': true, '\x16': true,
		'\x1d': true, '\x1e': true,
	}
	inlineMarkdownByte = [256]bool{
		'*': true, '_': true, '`': true, '~': true, '[': true, '\\': true,
	}
)

func hasIRCControl(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 && ircControlByte[b] {
			return true
		}
	}

	return false
}

func hasIRCEmphasis(s string, includeUnderline bool) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 && (ircEmphasisByte[b] || (includeUnderline && b == '\x1f')) {
			return true
		}
	}

	return false
}

func hasCodeOrEscape(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case '`', '\\', '\x00':
			return true
		}
	}

	return false
}

func hasInlineMarkdownTrigger(s string) bool {
	for i := range len(s) {
		if inlineMarkdownByte[s[i]] {
			return true
		}
	}

	return false
}

// Irc2Markdown converts IRC formatting back to Markdown, handling links and text styles.
//
//nolint:funlen,gocyclo,gocognit
func Irc2Markdown(msg string) string {
	if !hasIRCControl(msg) {
		return msg
	}

	// Only pre-strip colors before reverseLinks when underline links may be present;
	// otherwise strip colors inline in the single builder pass below.
	if strings.IndexByte(msg, '\x1f') >= 0 {
		if strings.IndexByte(msg, '\x03') >= 0 {
			msg = stripIrcColors(msg)
		}

		if strings.IndexByte(msg, '\x04') >= 0 {
			msg = stripHexColors(msg)
		}

		msg = reverseLinks(msg)

		// Fast path exit if only colors/links were present and stripped
		if !hasIRCEmphasis(msg, true) {
			return msg
		}
	} else if !hasIRCEmphasis(msg, false) {
		// Colors only: single-pass strip.
		return stripIRCFormatting(msg)
	}

	var (
		b        strings.Builder
		stack    [4]byte
		stackLen int
	)

	b.Grow(len(msg) + 16)

	for i := 0; i < len(msg); {
		char := msg[i]

		switch char {
		case '\x03':
			i = skipIRCColorDigits(msg, i+1)

			continue
		case '\x04':
			i = skipIRCHexDigits(msg, i+1)

			continue
		case '\x1f', '\x16':
			// Strip or ignore unsupported IRC formatting / emphasis
			i++

			continue
		case '\x0f':
			// IRC reset so close off any current formatting / emphasis (LIFO)
			for k := stackLen - 1; k >= 0; k-- {
				if emp, ok := ircEmphasisMarkdown(stack[k]); ok {
					b.WriteString(emp)
				}
			}

			stackLen = 0
			i++

			continue
		}

		emp, ok := ircEmphasisMarkdown(char)
		if !ok {
			b.WriteByte(char)

			i++

			continue
		}

		// Skip empty toggle pairs (e.g. \x02\x02 color guards), whether or not
		// the emphasis code is currently open on the stack.
		if i+1 < len(msg) && msg[i+1] == char {
			i += 2

			continue
		}

		// Closing emphasis: if active, remove the most-recent matching entry
		found := -1

		for k := stackLen - 1; k >= 0; k-- {
			if stack[k] == char {
				found = k

				break
			}
		}

		// Supported formatting character
		b.WriteString(emp)

		if found >= 0 {
			copy(stack[found:stackLen-1], stack[found+1:stackLen])
			stackLen--
		} else if stackLen < len(stack) {
			stack[stackLen] = char
			stackLen++
		}

		i++
	}

	// Close off any remaining open formatting / emphasis (LIFO)
	for k := stackLen - 1; k >= 0; k-- {
		if emp, ok := ircEmphasisMarkdown(stack[k]); ok {
			b.WriteString(emp)
		}
	}

	return b.String()
}

func isReverseLinkURL(url string) bool {
	if url == "" || strings.ContainsAny(url, " \t\r\n") {
		return false
	}

	return strings.Contains(url, "://") || strings.HasPrefix(url, "mailto:") || strings.HasPrefix(url, "www.")
}

func findNextWhitespace(s string, from int) int {
	for i := from; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			return i
		}
	}

	return len(s)
}

func findNextNonItalic(s string, from int) int {
	for i := from; i < len(s); i++ {
		if s[i] != '\x1d' {
			return i
		}
	}

	return len(s)
}

func hasPrefixIgnoringItalic(s, prefix string) bool {
	pi := 0
	for i := 0; i < len(s) && pi < len(prefix); i++ {
		if s[i] == '\x1d' {
			continue
		}

		if s[i] != prefix[pi] {
			return false
		}

		pi++
	}

	return pi == len(prefix)
}

// findNextSchemeIgnoringItalic finds the next "://" in s starting at or after
// from while skipping '\x1d' bytes, returning its [start, end) range or (-1, -1).
func findNextSchemeIgnoringItalic(s string, from int) (int, int) {
	for i := from; i < len(s); {
		if s[i] != ':' {
			i++

			continue
		}

		j := i + 1
		for j < len(s) && s[j] == '\x1d' {
			j++
		}

		if j >= len(s) || s[j] != '/' {
			i = j

			continue
		}

		k := j + 1
		for k < len(s) && s[k] == '\x1d' {
			k++
		}

		if k >= len(s) || s[k] != '/' {
			i = k

			continue
		}

		return i, k + 1
	}

	return -1, -1
}

type reverseLinkScanner struct {
	msg           string
	nextWS        int
	nextNonItalic int
	schemeCursor  int
	schemeStart   int
	schemeEnd     int
}

func newReverseLinkScanner(msg string) reverseLinkScanner {
	return reverseLinkScanner{
		msg:           msg,
		nextWS:        -1,
		nextNonItalic: -1,
		schemeStart:   -1,
		schemeEnd:     -1,
	}
}

// maybeReverseLinkURL checks in O(1) amortized time whether msg[urlStart:urlEnd]
// can satisfy isReverseLinkURL after stripping '\x1d', preventing O(N^2) work
// on nested "\x1ftext\x1f(" prefixes that fail validation.
func (s *reverseLinkScanner) maybeReverseLinkURL(urlStart, urlEnd int) bool {
	if urlStart >= urlEnd {
		return false
	}

	if s.nextWS < urlStart {
		s.nextWS = findNextWhitespace(s.msg, urlStart)
	}

	if s.nextWS < urlEnd {
		return false
	}

	if s.nextNonItalic < urlStart {
		s.nextNonItalic = findNextNonItalic(s.msg, urlStart)
	}

	if s.nextNonItalic >= urlEnd {
		return false
	}

	if s.schemeStart < urlStart && s.schemeCursor < len(s.msg) {
		s.schemeCursor = max(s.schemeCursor, urlStart)
		s.schemeStart, s.schemeEnd = findNextSchemeIgnoringItalic(s.msg, s.schemeCursor)

		if s.schemeStart < 0 {
			s.schemeCursor = len(s.msg)
		} else {
			s.schemeCursor = s.schemeStart
		}
	}

	if s.schemeStart >= urlStart && s.schemeEnd <= urlEnd {
		return true
	}

	trimmed := s.msg[s.nextNonItalic:urlEnd]

	return hasPrefixIgnoringItalic(trimmed, "mailto:") || hasPrefixIgnoringItalic(trimmed, "www.")
}

// reverseLinks converts IRC formatted links \x1ftext\x1f (url) back to [text](url)
//
//nolint:funlen,gocyclo
func reverseLinks(msg string) string {
	var b strings.Builder

	pm := newParenMatcher(msg)
	scanner := newReverseLinkScanner(msg)
	start := 0
	i := 0

	for i < len(msg) {
		idx := strings.IndexByte(msg[i:], '\x1f')
		if idx == -1 {
			break
		}

		absIdx := i + idx

		closeIdx := strings.IndexByte(msg[absIdx+1:], '\x1f')
		if closeIdx == -1 {
			break
		}

		absCloseIdx := absIdx + 1 + closeIdx
		if absCloseIdx == absIdx+1 {
			i = absCloseIdx + 1

			continue
		}

		// Only spaces or non-breaking spaces (\u00a0) are allowed between \x1f and '('.
		pos := absCloseIdx + 1
		for pos < len(msg) {
			if msg[pos] == ' ' {
				pos++

				continue
			}

			if pos+1 < len(msg) && msg[pos] == 0xc2 && msg[pos+1] == 0xa0 {
				pos += 2

				continue
			}

			break
		}

		if pos >= len(msg) || msg[pos] != '(' {
			i = absCloseIdx + 1

			continue
		}

		absParenStart := pos

		absParenEnd := pm.match(absParenStart)
		if absParenEnd == -1 || !scanner.maybeReverseLinkURL(absParenStart+1, absParenEnd) {
			i = absCloseIdx + 1

			continue
		}

		text := msg[absIdx+1 : absCloseIdx]
		rawURL := msg[absParenStart+1 : absParenEnd]

		url := rawURL
		if strings.IndexByte(rawURL, '\x1d') >= 0 {
			url = strings.ReplaceAll(rawURL, "\x1d", "")
		}

		if !isReverseLinkURL(url) {
			i = absCloseIdx + 1

			continue
		}

		if start == 0 {
			b.Grow(len(msg))
		}

		b.WriteString(msg[start:absIdx])

		b.WriteString("[")
		b.WriteString(text)
		b.WriteString("](")
		b.WriteString(url)
		b.WriteString(")")

		start = absParenEnd + 1
		i = start
	}

	if start == 0 {
		return msg
	}

	b.WriteString(msg[start:])

	return b.String()
}

// stripIrcColors removes \x03 and following numbers/commas without allocations
func stripIrcColors(msg string) string {
	idx := strings.IndexByte(msg, '\x03')
	if idx == -1 {
		return msg
	}

	var b strings.Builder

	b.Grow(len(msg))

	start := 0
	i := idx

	for i < len(msg) {
		if msg[i] != '\x03' {
			i++

			continue
		}

		b.WriteString(msg[start:i])

		i = skipIRCColorDigits(msg, i+1)
		start = i
	}

	b.WriteString(msg[start:])

	return b.String()
}

// stripHexColors removes \x04RRGGBB hex color codes without allocations
func stripHexColors(msg string) string {
	idx := strings.IndexByte(msg, '\x04')
	if idx == -1 {
		return msg
	}

	var b strings.Builder

	b.Grow(len(msg))

	start := 0
	i := idx

	for i < len(msg) {
		if msg[i] != '\x04' {
			i++

			continue
		}

		b.WriteString(msg[start:i])

		i = skipIRCHexDigits(msg, i+1)
		start = i
	}

	b.WriteString(msg[start:])

	return b.String()
}

const (
	AttachmentMarkerStart = "\x00<ATTM>\x00"
	AttachmentMarkerEnd   = "\x00</ATTM>\x00"
	// ReplyContextStartByte is the raw byte of ReplyContextStartMarker.
	ReplyContextStartByte = '\x1a'
	// ReplyContextStartMarker delimits the start of a colored reply context across
	// wrapping and ProcessMessageText formatting, and is stripped before output.
	ReplyContextStartMarker = "\x1a"
	// ReplyContextEndByte is the raw byte of ReplyContextEndMarker.
	ReplyContextEndByte = '\x1c'
	// ReplyContextEndMarker delimits the end of a colored reply context across
	// wrapping and ProcessMessageText formatting, and is stripped before output.
	ReplyContextEndMarker = "\x1c"
)

// ProcessMessageText abstracts the parsing loop, multi-line code handling,
// and formatting. It uses a zero-allocation callback (yield) to return lines.
//
//nolint:funlen,gocognit,gocyclo
func ProcessMessageText(text string, opts ProcessMessageOpts, yield func(line string)) {
	if text == "" {
		return
	}

	var (
		codeBuilder       strings.Builder
		emptyLines        int
		hasContent        bool
		lastBlockWasCode  bool
		inCodeBlock       bool
		inQuotedCodeBlock bool
		inAttachment      bool
		codeBlockMarker   string
		lexer             string
		currentIndent     string // Tracks leading whitespace for nested blocks
		tbl               tableParser
		listTracker       unorderedListTracker
		remainingText     string
		lastQuotePrefix   string
	)

	emitLine := func(l string) {
		curQuotePrefix := ""

		if !opts.DisableMarkdown {
			if qp, _, hasQuote, _ := parseMarkdownQuotePrefix(l, opts.BlockquoteChar); hasQuote {
				curQuotePrefix = strings.TrimRightFunc(qp, unicode.IsSpace)
			}
		}

		flushEmptyLines(emptyLines, opts.PreserveNewLines, hasContent, emptyLineQuotePrefix(lastQuotePrefix, curQuotePrefix, opts.BlockquoteChar), yield)
		emptyLines = 0
		hasContent = true
		lastBlockWasCode = false
		lastQuotePrefix = curQuotePrefix

		var allowList, inDiff bool
		if !opts.DisableMarkdown {
			allowList, inDiff = listTracker.checkLine(l, remainingText, opts.BlockquoteChar)
		}

		yield(formatMarkdownAndEmojiWithList(l, opts, allowList, inDiff))
	}

	flushTable := func() bool {
		rawHeaderLine := tbl.rawHeaderLine
		tableQuoted := tbl.quoted
		tablePrefix := tbl.prefix

		if tbl.flush(opts, emitLine, yield) {
			hasContent = true
			lastBlockWasCode = false

			if tableQuoted {
				lastQuotePrefix = strings.TrimRightFunc(tablePrefix, unicode.IsSpace)
			} else {
				lastQuotePrefix = ""
			}

			listTracker.onEmbeddedBlock(rawHeaderLine, opts.BlockquoteChar)

			return true
		}

		return false
	}

	flushCodeBlock := func() {
		if !inCodeBlock {
			return
		}

		inCodeBlock = false
		inQuotedCodeBlock = false
		lastBlockWasCode = true
		hasContent = true
		lastQuotePrefix = ""

		FormatFullCodeBlock(codeBuilder.String(), lexer, currentIndent, opts, yield)
		codeBuilder.Reset()
	}

	hasAttachmentMarkers := strings.IndexByte(text, '\x00') >= 0

	for text != "" {
		remainingText = text
		line, rest, _ := strings.Cut(text, "\n")
		text = rest

		origLine := line // Keep original to preserve \r and precise indentation
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)

		if hasAttachmentMarkers && strings.Contains(line, AttachmentMarkerStart) {
			flushTable()
			flushCodeBlock()

			line = strings.ReplaceAll(line, AttachmentMarkerStart, "")
			inAttachment = true
			trimmed = strings.TrimSpace(line)

			// If the line was solely the marker, strip it completely
			if trimmed == "" {
				continue
			}
		}

		wasInAttachment := inAttachment

		if hasAttachmentMarkers && strings.Contains(line, AttachmentMarkerEnd) {
			line = strings.ReplaceAll(line, AttachmentMarkerEnd, "")
			inAttachment = false
			trimmed = strings.TrimSpace(line)

			if trimmed == "" {
				continue
			}
		}

		// Bypass Markdown/Emoji parsing for lines originating from message attachments
		if inAttachment || wasInAttachment {
			flushTable()
			listTracker.reset()

			if trimmed == "" {
				emptyLines++
			} else {
				flushEmptyLines(emptyLines, opts.PreserveNewLines, hasContent, "", yield)
				emptyLines = 0
				hasContent = true
				lastBlockWasCode = false
				lastQuotePrefix = ""

				yield(line)
			}

			continue
		}

		if inCodeBlock { //nolint:nestif
			if inQuotedCodeBlock {
				if _, qrest, ok := splitQuotePrefix(line, opts.BlockquoteChar, opts.InlineCodeChar); ok {
					line = qrest
					origLine = qrest
					trimmed = strings.TrimSpace(line)
				}
			}

			closeIdx, closeEnd, isPrefixClose := findCodeBlockClose(line, trimmed, codeBlockMarker)
			if closeIdx >= 0 {
				if !isPrefixClose && strings.TrimSpace(line[:closeIdx]) != "" {
					contentBefore := origLine
					if idxOrig := strings.LastIndex(contentBefore, codeBlockMarker); idxOrig >= 0 {
						for idxOrig > 0 && contentBefore[idxOrig-1] == codeBlockMarker[0] {
							idxOrig--
						}

						contentBefore = contentBefore[:idxOrig]
					}

					if currentIndent != "" && strings.HasPrefix(contentBefore, currentIndent) {
						contentBefore = contentBefore[len(currentIndent):]
					}

					if codeBuilder.Len() > 0 {
						codeBuilder.WriteByte('\n')
					}

					codeBuilder.WriteString(contentBefore)
				}

				wasQuotedCodeBlock := inQuotedCodeBlock
				inCodeBlock = false
				inQuotedCodeBlock = false
				lastBlockWasCode = true
				hasContent = true

				if wasQuotedCodeBlock {
					lastQuotePrefix = strings.TrimRightFunc(currentIndent, unicode.IsSpace)
				} else {
					lastQuotePrefix = ""
				}

				FormatFullCodeBlock(codeBuilder.String(), lexer, currentIndent, opts, yield)
				codeBuilder.Reset() // Frees builder state for next block

				trailing := strings.TrimSpace(line[closeEnd:])
				if trailing != "" {
					lastBlockWasCode = false
					lastQuotePrefix = ""
					trailing = FormatMarkdownAndEmojiWithOpts(trailing, opts)

					yield(trailing)
				}
			} else {
				if codeBuilder.Len() > 0 {
					codeBuilder.WriteByte('\n')
				}
				// Strip the structural leading whitespace to prevent double-indentation
				contentLine := origLine
				if currentIndent != "" && strings.HasPrefix(contentLine, currentIndent) {
					contentLine = contentLine[len(currentIndent):]
				}

				codeBuilder.WriteString(contentLine)
			}

			continue
		}

		if tbl.consume(line, trimmed, opts, emitLine, flushTable, func() {
			curQuotePrefix := ""
			if tbl.quoted {
				curQuotePrefix = strings.TrimRightFunc(tbl.prefix, unicode.IsSpace)
			}

			flushEmptyLines(emptyLines, opts.PreserveNewLines, hasContent, emptyLineQuotePrefix(lastQuotePrefix, curQuotePrefix, opts.BlockquoteChar), yield)
			emptyLines = 0
		}) {
			continue
		}

		remainingText = text

		formattedQuotePrefix := ""
		fenceTrimmed := trimmed

		if !opts.DisableMarkdown && (strings.IndexByte(trimmed, '`') >= 0 || strings.IndexByte(trimmed, '~') >= 0) {
			if qp, qrest, ok := splitQuotePrefix(line, opts.BlockquoteChar, opts.InlineCodeChar); ok {
				formattedQuotePrefix = qp
				fenceTrimmed = strings.TrimSpace(qrest)
			}
		}

		if marker, fenceLexer, ok := parseCodeFenceOpen(fenceTrimmed); ok { //nolint:nestif
			if formattedQuotePrefix != "" {
				inQuotedCodeBlock = true
				currentIndent = formattedQuotePrefix
			} else {
				inQuotedCodeBlock = false
				// Capture the leading whitespace to use as indentation for the whole block
				idx := strings.Index(line, marker)
				if idx >= 0 {
					currentIndent = line[:idx]
				} else {
					currentIndent = ""
				}
			}

			inCodeBlock = true
			codeBlockMarker = marker
			lexer = fenceLexer

			listTracker.onEmbeddedBlock(line, opts.BlockquoteChar)

			// Logic for back-to-back code blocks
			if lastBlockWasCode && opts.CodeBlockSeparator != "" {
				yield(currentIndent + opts.CodeBlockSeparator)
			} else if !lastBlockWasCode {
				curQuotePrefix := ""
				if inQuotedCodeBlock {
					curQuotePrefix = strings.TrimRightFunc(formattedQuotePrefix, unicode.IsSpace)
				}

				// Flush empty lines if they weren't between code blocks
				flushEmptyLines(emptyLines, opts.PreserveNewLines, hasContent, emptyLineQuotePrefix(lastQuotePrefix, curQuotePrefix, opts.BlockquoteChar), yield)
			}

			// Reset slice length without freeing memory
			emptyLines = 0

			codeBuilder.Grow(256)

			continue
		}

		if trimmed == "" {
			// Buffer empty lines
			emptyLines++

			listTracker.onBlankLine(line)
		} else if text == "" || !tbl.tryStart(line, opts) {
			emitLine(line)
		}
	}

	// Flush remaining state if EOF reached
	remainingText = ""

	flushTable()

	if inCodeBlock {
		flushCodeBlock()
	} else if opts.PreserveNewLines == "all" || opts.PreserveNewLines == "" {
		for range emptyLines {
			yield("")
		}
	}
}

func parseCodeFenceOpen(s string) (string, string, bool) {
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return "", "", false
	}

	fenceChar := s[0]
	n := 0

	for n < len(s) && s[n] == fenceChar {
		n++
	}

	if n < 3 {
		return "", "", false
	}

	// CommonMark forbids backticks in backtick fence info strings so single-line
	// inline code spans like ```foo``` are not treated as unclosed code blocks.
	if fenceChar == '`' && strings.ContainsRune(s[n:], '`') {
		return "", "", false
	}

	return s[:n], strings.TrimSpace(s[n:]), true
}

func findCodeBlockClose(line, trimmed, marker string) (int, int, bool) {
	fenceChar := marker[0]
	isPrefix := strings.HasPrefix(trimmed, marker)

	var idx int
	if isPrefix {
		idx = strings.Index(line, marker)
	} else {
		idx = strings.LastIndex(line, marker)
		if idx < 0 {
			return -1, -1, false
		}

		for idx > 0 && line[idx-1] == fenceChar {
			idx--
		}

		// Do not treat diff-prefixed fence lines (e.g. "-```", "-  ```", "+```") as inline closes
		if before := strings.TrimSpace(line[:idx]); before == "-" || before == "+" {
			return -1, -1, false
		}
	}

	end := idx + len(marker)
	for end < len(line) && line[end] == fenceChar {
		end++
	}

	after := strings.TrimSpace(line[end:])
	if after != "" && !strings.HasPrefix(after, "\x1d(") && !hasReplyContextPrefix(after) {
		return -1, -1, false
	}

	return idx, end, isPrefix
}

func splitQuotePrefix(line, blockQuoteChar, inlineCodeChar string) (string, string, bool) {
	trimmedText := strings.TrimLeft(line, " \t")

	if blockQuoteChar != "" && blockQuoteChar != BlockQuoteCharDefault && strings.HasPrefix(trimmedText, blockQuoteChar) {
		var pre strings.Builder

		idx := 0
		for strings.HasPrefix(trimmedText[idx:], blockQuoteChar) {
			pre.WriteString(blockQuoteChar)
			idx += len(blockQuoteChar)

			if idx < len(trimmedText) && trimmedText[idx] == ' ' {
				idx++
			}
		}

		return pre.String(), trimmedText[idx:], true
	}

	if !strings.HasPrefix(trimmedText, BlockQuoteCharDefault) {
		return "", line, false
	}

	leading := len(line) - len(trimmedText)
	idx := 0

ParseLoop:
	for idx < len(trimmedText) {
		switch trimmedText[idx] {
		case '>':
			idx++
			if idx < len(trimmedText) && trimmedText[idx] == ' ' {
				idx++
			}
		case ' ', '\t':
			idx++
		default:
			break ParseLoop
		}
	}

	bq := blockQuoteChar
	if bq == "" {
		bq = BlockQuoteCharDefault
	}

	return Markdown2irc(line[:leading+idx], bq, inlineCodeChar), trimmedText[idx:], true
}

func checkWordBoundaryStart(s string, idx int) bool {
	if idx == 0 {
		return true
	}

	return !isWordChar(s[idx-1]) // Must transition from a non-word char
}

func checkWordBoundaryEnd(s string, idx int) bool {
	if idx == len(s) {
		return true
	}

	return !isWordChar(s[idx]) // Must transition to a non-word char
}

func emitLines(text, prefix string, yield func(string)) {
	for text != "" {
		line, rest, _ := strings.Cut(text, "\n")
		line = strings.TrimSuffix(line, "\r")

		// Skip allocation completely if no prefix is needed
		if prefix == "" {
			yield(line)
		} else {
			yield(prefix + line)
		}

		text = rest
	}
}

func emitLinesBytes(bs []byte, prefix string, yield func(string)) {
	for len(bs) > 0 {
		var line []byte

		if idx := bytes.IndexByte(bs, '\n'); idx >= 0 {
			line = bs[:idx]
			bs = bs[idx+1:]
		} else {
			line = bs
			bs = nil
		}

		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}

		if prefix == "" {
			yield(string(line))
		} else {
			var b strings.Builder
			b.Grow(len(prefix) + len(line))
			b.WriteString(prefix)
			b.Write(line)
			yield(b.String())
		}
	}
}

// isWordChar mimics ASCII \w (letters, digits, and underscores)
func isWordChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '_'
}

func snapBeforeIRCToken(s string, pos int) int {
	if pos <= 0 || pos >= len(s) {
		return pos
	}

	start := max(pos-14, 0)
	for k := pos - 1; k >= start; k-- {
		if s[k] == '\x03' || s[k] == '\x04' {
			if nextIRCTokenEnd(s, k) > pos {
				return k
			}

			return pos
		}
	}

	return pos
}

func hasOpenIRCFormatting(s string) bool {
	open := false

	for i := range len(s) {
		switch s[i] {
		case '\x0f':
			open = false
		case '\x02', '\x03', '\x04', '\x11', '\x16', '\x1d', '\x1e', '\x1f':
			open = true
		}
	}

	return open
}

func processSummaryWord(b *strings.Builder, word, uncounted, ellipsis string, currentLimit *int) {
	if uncounted != "" && strings.HasPrefix(word, uncounted) {
		*currentLimit += len(word) + 1
		b.WriteString(word)

		return
	}

	if len(word) > *currentLimit {
		cut := min(*currentLimit*2/3, len(word))

		// UTF-8 boundary check to avoid splitting runes
		for cut > 0 && (word[cut]&0xC0) == 0x80 {
			cut--
		}

		// IRC token boundary check to avoid splitting \x03NN,MM or \x04RRGGBB sequences
		cut = snapBeforeIRCToken(word, cut)

		b.WriteString(word[:cut])

		if hasOpenIRCFormatting(b.String()) {
			b.WriteByte('\x0f')
		}

		b.WriteByte('[')
		b.WriteString(ellipsis)
		b.WriteByte(']')
	} else {
		b.WriteString(word)
	}
}

// replacePattern simulates greedy regex matching like \*\*([^\*]+)\*\*
//
//nolint:funlen,gocyclo
func replacePattern(s string, delim string, ircStart, ircEnd string, checkWordBoundary bool) string {
	delimLen := len(delim)
	delimByte := delim[0] // '*' or '_'

	var b strings.Builder

	start := 0
	i := 0

	for i < len(s) {
		idx := strings.Index(s[i:], delim)
		if idx == -1 {
			break
		}

		absoluteIdx := i + idx

		// Ensure it's exactly the length we want (e.g., "**" shouldn't match "***")
		if absoluteIdx > 0 && s[absoluteIdx-1] == delimByte {
			i = absoluteIdx + 1
			continue
		}

		if absoluteIdx+delimLen < len(s) && s[absoluteIdx+delimLen] == delimByte {
			i = absoluteIdx + 1
			continue
		}

		if checkWordBoundary && !checkWordBoundaryStart(s, absoluteIdx) {
			i = absoluteIdx + 1
			continue
		}

		// Find the closing delimiter
		searchStart := absoluteIdx + delimLen

		closeIdx := strings.Index(s[searchStart:], delim)
		if closeIdx == -1 {
			break
		}

		absoluteCloseIdx := searchStart + closeIdx

		// Ensure closing delimiter is exact length
		if absoluteCloseIdx+delimLen < len(s) && s[absoluteCloseIdx+delimLen] == delimByte {
			i = absoluteCloseIdx + 1
			continue
		}

		// Ensure inner string doesn't contain the delimiter character
		inner := s[searchStart:absoluteCloseIdx]
		if strings.IndexByte(inner, delimByte) != -1 {
			i = absoluteIdx + 1
			continue
		}

		if checkWordBoundary && !checkWordBoundaryEnd(s, absoluteCloseIdx+delimLen) {
			i = absoluteIdx + 1
			continue
		}

		// Lazy allocation only if we successfully found a valid pair
		if start == 0 {
			b.Grow(len(s) + 32)
		}

		b.WriteString(s[start:absoluteIdx])
		b.WriteString(ircStart)
		b.WriteString(inner)
		b.WriteString(ircEnd)

		start = absoluteCloseIdx + delimLen
		i = start
	}

	if start == 0 {
		return s // Zero allocations if no matches were made
	}

	b.WriteString(s[start:])

	return b.String()
}

const (
	BlockQuoteCharDefault   = ">"
	horizontalRuleLine      = "━━━━━━━━━━━━━━━━━━━━"
	horizontalRuleLineASCII = "--------------------"
)

type tableAlign uint8

const (
	tableAlignLeft tableAlign = iota
	tableAlignCenter
	tableAlignRight
)

type tableBoxChars struct {
	topLeft, topMid, topRight string
	midLeft, midMid, midRight string
	botLeft, botMid, botRight string
	horiz, vert               string
}

var (
	unorderedListBullets      = [3]string{"• ", "◦ ", "▪ "}
	unorderedListBulletsASCII = [3]string{"* ", "- ", "+ "}

	headingMarkers      = [6]string{"═══", "━━", "──", "─", "┄", "·"}
	headingMarkersASCII = [6]string{"===", "==", "--", "-", "..", "."}

	tableBoxUnicode = tableBoxChars{
		"┌", "┬", "┐",
		"├", "┼", "┤",
		"└", "┴", "┘",
		"─", "│",
	}
	tableBoxASCII = tableBoxChars{
		"+", "+", "+",
		"+", "+", "+",
		"+", "+", "+",
		"-", "|",
	}
)

func isASCIIPunctuation(c byte) bool {
	return (c >= '!' && c <= '/') ||
		(c >= ':' && c <= '@') ||
		(c >= '[' && c <= '`') ||
		(c >= '{' && c <= '~')
}

func inlineCodeDelims(inlineCode string) (string, string) {
	inlineCodeStart := "\x0f`\x11\x02\x030,14"
	inlineCodeEnd := "\x11\x0f`"

	if inlineCode != "" {
		inlineCodeStart = inlineCode
		// Remove fence if not present
		if !strings.Contains(inlineCode, "`") {
			inlineCodeEnd = "\x11\x0f"
		}
	}

	return inlineCodeStart, inlineCodeEnd
}

type mdToken struct {
	prefix     string
	body       string
	suffix     string
	guardColor bool
}

func appendToken(b *strings.Builder, tokens []mdToken, totalLen int, before string, tok mdToken) []mdToken {
	if len(tokens) == 0 {
		b.Grow(totalLen + 32)
	}

	b.WriteString(before)

	id := len(tokens)
	tokens = append(tokens, tok)

	b.WriteByte('\x00')
	b.WriteString(strconv.Itoa(id))
	b.WriteByte('\x00')

	return tokens
}

type backtickMatcher struct {
	built   bool
	runs    map[int][]int
	cursors map[int]int
}

func (m *backtickMatcher) build(msg string, from int) {
	m.built = true
	m.runs = make(map[int][]int)
	m.cursors = make(map[int]int)

	for i := from; i < len(msg); {
		idx := strings.IndexByte(msg[i:], '`')
		if idx < 0 {
			break
		}

		pos := i + idx
		end := pos + 1

		for end < len(msg) && msg[end] == '`' {
			end++
		}

		runLen := end - pos
		m.runs[runLen] = append(m.runs[runLen], pos)
		i = end
	}
}

func (m *backtickMatcher) findClosing(afterPos, runLen int) int {
	positions := m.runs[runLen]
	cur := m.cursors[runLen]

	for cur < len(positions) && positions[cur] < afterPos {
		cur++
	}

	m.cursors[runLen] = cur
	if cur < len(positions) {
		return positions[cur]
	}

	return -1
}

func trimCodeSpanSpaces(code string) string {
	if len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.Trim(code, " ") != "" {
		return code[1 : len(code)-1]
	}

	return code
}

// parseCodeSpan parses a CommonMark inline code span starting at msg[i] == '`',
// returning the inner code, the index after the closing backticks, and whether a match was found.
func parseCodeSpan(msg string, i int) (string, int, bool) {
	return parseCodeSpanWithMatcher(msg, i, nil)
}

func parseCodeSpanWithMatcher(msg string, i int, matcher *backtickMatcher) (string, int, bool) {
	runLen := 1
	for i+runLen < len(msg) && msg[i+runLen] == '`' {
		runLen++
	}

	afterOpen := i + runLen

	if matcher != nil && matcher.built {
		closePos := matcher.findClosing(afterOpen, runLen)
		if closePos < 0 {
			return "", afterOpen, false
		}

		return trimCodeSpanSpaces(msg[afterOpen:closePos]), closePos + runLen, true
	}

	sawOtherBacktick := false

	for pos := afterOpen; pos < len(msg); {
		idx := strings.IndexByte(msg[pos:], '`')
		if idx == -1 {
			break
		}

		sawOtherBacktick = true
		pos += idx
		end := pos + 1

		for end < len(msg) && msg[end] == '`' {
			end++
		}

		if end-pos == runLen {
			return trimCodeSpanSpaces(msg[afterOpen:pos]), end, true
		}

		pos = end
	}

	if matcher != nil && sawOtherBacktick {
		matcher.build(msg, afterOpen)
	}

	return "", afterOpen, false
}

// tokenizeCodeAndEscapes replaces inline code spans (`...`), backslash-escaped
// ASCII punctuation (\*), and literal NUL bytes with indexed placeholders.
//
//nolint:funlen
func tokenizeCodeAndEscapes(msg, inlineCode string, tokens []mdToken) (string, []mdToken) {
	if !hasCodeOrEscape(msg) {
		return msg, tokens
	}

	var (
		b                  strings.Builder
		codeStart, codeEnd string
		btMatcher          backtickMatcher
		start, i           int
	)

	for i < len(msg) {
		switch msg[i] {
		case '\x00':
			tokens = appendToken(&b, tokens, len(msg), msg[start:i], mdToken{body: "\x00"})

			i++
			start = i
		case '\\':
			if i+1 < len(msg) && isASCIIPunctuation(msg[i+1]) {
				tokens = appendToken(&b, tokens, len(msg), msg[start:i], mdToken{body: msg[i+1 : i+2]})

				i += 2
				start = i

				continue
			}

			i++
		case '`':
			code, nextIdx, ok := parseCodeSpanWithMatcher(msg, i, &btMatcher)
			if !ok {
				i = nextIdx

				continue
			}

			if codeStart == "" {
				codeStart, codeEnd = inlineCodeDelims(inlineCode)
			}

			tokens = appendToken(&b, tokens, len(msg), msg[start:i], mdToken{
				prefix: codeStart,
				body:   code,
				suffix: codeEnd,
			})

			i = nextIdx
			start = i
		default:
			i++
		}
	}

	if len(tokens) == 0 {
		return msg, tokens
	}

	b.WriteString(msg[start:])

	return b.String(), tokens
}

func findMatchingParen(s string, start int) int {
	depth := 1

	for i := start; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}

	return -1
}

// parenMatcher resolves matching closing ')' positions in O(N) amortized time.
// Normal inputs use the zero-allocation linear scan; on the first unmatched '('
// or once cumulative scanning exceeds len(s), it builds a single O(N) index so
// subsequent lookups are O(1).
type parenMatcher struct {
	s          string
	lastClose  int
	scanned    int
	indexed    bool
	closeOfPos map[int]int
}

func newParenMatcher(s string) parenMatcher {
	return parenMatcher{
		s:         s,
		lastClose: strings.LastIndexByte(s, ')'),
	}
}

func (pm *parenMatcher) match(openIdx int) int {
	start := openIdx + 1
	if start > pm.lastClose {
		return -1
	}

	if pm.indexed {
		if closeIdx, ok := pm.closeOfPos[openIdx]; ok {
			return closeIdx
		}

		return -1
	}

	closeIdx := findMatchingParen(pm.s, start)
	if closeIdx != -1 {
		pm.scanned += closeIdx - start + 1
		if pm.scanned > len(pm.s) {
			pm.buildIndex()
		}

		return closeIdx
	}

	pm.buildIndex()

	return -1
}

func (pm *parenMatcher) buildIndex() {
	pm.indexed = true
	pm.closeOfPos = make(map[int]int)

	var stack []int

	for i := range len(pm.s) {
		switch pm.s[i] {
		case '(':
			stack = append(stack, i)
		case ')':
			if n := len(stack); n > 0 {
				openIdx := stack[n-1]
				stack = stack[:n-1]
				pm.closeOfPos[openIdx] = i
			}
		}
	}
}

const defaultLinkText = "\x1f"

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func skipIRCColorDigits(s string, i int) int {
	start := i

	for n := 0; n < 2 && i < len(s) && s[i] >= '0' && s[i] <= '9'; n++ {
		i++
	}

	if i > start && i+1 < len(s) && s[i] == ',' && s[i+1] >= '0' && s[i+1] <= '9' {
		i++

		for n := 0; n < 2 && i < len(s) && s[i] >= '0' && s[i] <= '9'; n++ {
			i++
		}
	}

	return i
}

// trimLeadingIRCColor strips any reply-context start marker and color code
// opening a colored reply context.
func trimLeadingIRCColor(s string) string {
	if s != "" && s[0] == ReplyContextStartByte {
		s = s[1:]
	}

	if s == "" || s[0] != '\x03' {
		return s
	}

	return s[skipIRCColorDigits(s, 1):]
}

func hasReplyContextPrefix(s string) bool {
	s = trimLeadingIRCColor(s)
	if strings.HasPrefix(s, "(re @") || strings.HasPrefix(s, "(re: ") {
		return true
	}

	if strings.HasPrefix(s, "(re ") {
		if colon := strings.IndexByte(s[4:], ':'); colon > 0 {
			return strings.Contains(s[4:4+colon], ", @")
		}
	}

	return false
}

func startsWithIRCColorCode(s string) bool {
	if s == "" {
		return false
	}

	switch s[0] {
	case '\x03':
		return skipIRCColorDigits(s, 1) > 1
	case '\x04':
		return skipIRCHexDigits(s, 1) > 1
	default:
		return false
	}
}

func writeIRCColorWithGuard(b *strings.Builder, color, next string) {
	b.WriteString(color)

	if needsColorOpenGuard(color, next) {
		b.WriteString("\x02\x02")
	}
}

// WriteIRCColor writes color (plus a zero-width \x02\x02 guard when next would
// otherwise continue the color code) into b unless next already starts with an
// IRC color code.
func WriteIRCColor(b *strings.Builder, color, next string) {
	if color == "" || startsWithIRCColorCode(next) {
		return
	}

	writeIRCColorWithGuard(b, color, next)
}

// PrependIRCColor prepends color to s unless s already opens with an IRC color
// code, inserting a zero-width \x02\x02 guard when s would otherwise continue
// the color code (e.g. ",5" after a two-digit foreground code like "\x0314").
func PrependIRCColor(color, s string) string {
	if color == "" || startsWithIRCColorCode(s) {
		return s
	}

	if needsColorOpenGuard(color, s) {
		return color + "\x02\x02" + s
	}

	return color + s
}

func indexFirstIRCColorOrReset(s string) int {
	for i := range len(s) {
		switch s[i] {
		case '\x03', '\x04', '\x0f':
			return i
		}
	}

	return -1
}

type ambientColorRewriter struct {
	s       string
	color   string
	b       strings.Builder
	written int
	changed bool
	hasBG   bool
}

func (r *ambientColorRewriter) flushUpTo(pos int) {
	if !r.changed {
		r.b.Grow(len(r.s) + 16)
		r.changed = true
	}

	r.b.WriteString(r.s[r.written:pos])
}

func (r *ambientColorRewriter) stepMIRC(i int) int {
	end := skipIRCColorDigits(r.s, i+1)
	if end > i+1 {
		if strings.IndexByte(r.s[i+1:end], ',') >= 0 {
			r.hasBG = true
		}

		return end
	}

	hadBG := r.hasBG
	r.hasBG = false

	rest := r.s[end:]
	if rest == "" || rest[0] == '\x0f' || rest[0] == '\x04' || startsWithIRCColorCode(rest) {
		return end
	}

	if hadBG || r.color[0] != '\x03' {
		r.flushUpTo(end)
	} else {
		r.flushUpTo(i)
	}

	if rest[0] != '\x03' {
		writeIRCColorWithGuard(&r.b, r.color, rest)
	}

	r.written = end

	return end
}

func (r *ambientColorRewriter) stepHex(i int) int {
	end := skipIRCHexDigits(r.s, i+1)
	if end > i+1 {
		if strings.IndexByte(r.s[i+1:end], ',') >= 0 {
			r.hasBG = true
		}

		return end
	}

	r.hasBG = false

	rest := r.s[end:]
	if rest == "" || rest[0] == '\x0f' || rest[0] == '\x03' || rest[0] == '\x04' {
		return end
	}

	r.flushUpTo(end)
	writeIRCColorWithGuard(&r.b, r.color, rest)
	r.written = end

	return end
}

func (r *ambientColorRewriter) stepReset(i int) int {
	r.hasBG = false

	rest := r.s[i+1:]
	if rest == "" || rest[0] == '\x0f' || rest[0] == '\x03' || rest[0] == '\x04' {
		return i + 1
	}

	r.flushUpTo(i + 1)
	writeIRCColorWithGuard(&r.b, r.color, rest)

	// Avoid duplicate color after default inline code's closing backtick
	// ("\x11\x0f`" + activeColor emitted by restoreTokens), only when the
	// code after '`' matches r.color exactly (not e.g. "\x0314,5").
	if strings.HasPrefix(rest, "`"+r.color) &&
		r.color[0] == '\x03' && skipIRCColorDigits(rest, 2) == 1+len(r.color) {
		r.b.WriteByte('`')
		r.written = i + 2 + len(r.color)

		return r.written
	}

	r.written = i + 1

	return i + 1
}

// RestoreAmbientIRCColor keeps color active across inner bare color resets
// (\x03, \x04) and full resets (\x0f) in s, preserving inner color spans and
// guarding trailing ",digit" text against being parsed as a background color.
// Returns s without allocating when no reset codes require rewriting.
func RestoreAmbientIRCColor(s, color string) string {
	if color == "" || s == "" {
		return s
	}

	first := indexFirstIRCColorOrReset(s)
	if first < 0 {
		return s
	}

	r := ambientColorRewriter{s: s, color: color}

	for i := first; i < len(s); {
		switch s[i] {
		case '\x03':
			i = r.stepMIRC(i)
		case '\x04':
			i = r.stepHex(i)
		case '\x0f':
			i = r.stepReset(i)
		default:
			i++
		}
	}

	if !r.changed {
		return s
	}

	r.b.WriteString(s[r.written:])

	return r.b.String()
}

func parseIRCColorToken(s string, i int) (string, int) {
	var end int
	if s[i] == '\x03' {
		end = skipIRCColorDigits(s, i+1)
	} else {
		end = skipIRCHexDigits(s, i+1)
	}

	if end == i+1 {
		return "", end
	}

	return s[i:end], end
}

func writePropagatedNewline(b *strings.Builder, s, activeColor string, written, i int) {
	b.WriteString(s[written:i])

	if i > 0 && s[i-1] != '\n' {
		b.WriteByte(activeColor[0])
	}

	b.WriteByte('\n')

	rest := s[i+1:]
	if rest != "" && rest[0] != '\n' && rest[0] != '\x0f' && rest[0] != '\x03' && rest[0] != '\x04' {
		writeIRCColorWithGuard(b, activeColor, rest)
	}
}

// PropagateIRCColorAcrossLines closes any active IRC color before each '\n'
// and reopens it on the following line (with a \x02\x02 guard before ",digit"
// when needed). Returns s without allocating when no open color crosses a newline.
func PropagateIRCColorAcrossLines(s string) string {
	if strings.IndexByte(s, '\n') < 0 || (strings.IndexByte(s, '\x03') < 0 && strings.IndexByte(s, '\x04') < 0) {
		return s
	}

	var (
		b           strings.Builder
		activeColor string
		written     int
		changed     bool
	)

	for i := 0; i < len(s); {
		switch s[i] {
		case '\x03', '\x04':
			activeColor, i = parseIRCColorToken(s, i)
		case '\x0f':
			activeColor = ""
			i++
		case '\n':
			if activeColor != "" {
				if !changed {
					b.Grow(len(s) + 16)

					changed = true
				}

				writePropagatedNewline(&b, s, activeColor, written, i)
				written = i + 1
			}

			i++
		default:
			i++
		}
	}

	if !changed {
		return s
	}

	b.WriteString(s[written:])

	return b.String()
}

func hasHexDigits6(s string, i int) bool {
	if i+6 > len(s) {
		return false
	}

	for k := range 6 {
		if !isHexDigit(s[i+k]) {
			return false
		}
	}

	return true
}

func skipIRCHexDigits(s string, i int) int {
	if !hasHexDigits6(s, i) {
		return i
	}

	i += 6
	if i < len(s) && s[i] == ',' && hasHexDigits6(s, i+1) {
		i += 7
	}

	return i
}

// ircFormatClose derives the minimal IRC closing sequence for an opening format
// string: toggle codes (\x02, \x1d, \x1e, \x1f, \x11, \x16) are emitted again
// to toggle off, while mIRC (\x03) and hex (\x04) color codes emit bare color
// resets (\x03 / \x04) so outer formatting is preserved.
func ircFormatClose(open string) string {
	switch open {
	case "":
		return ""
	case defaultLinkText:
		return defaultLinkText
	}

	// Zero-allocation fast paths for single-code formats (e.g. "\x0310", "\x02", "\x04aabbcc").
	switch open[0] {
	case '\x02', '\x1d', '\x1e', '\x1f', '\x11', '\x16':
		if len(open) == 1 {
			return open
		}
	case '\x03':
		if skipIRCColorDigits(open, 1) == len(open) {
			return "\x03"
		}
	case '\x04':
		if skipIRCHexDigits(open, 1) == len(open) {
			return "\x04"
		}
	}

	var b strings.Builder

	hasColor := false
	hasHexColor := false

	for i := 0; i < len(open); {
		switch open[i] {
		case '\x02', '\x1d', '\x1e', '\x1f', '\x11', '\x16':
			b.WriteByte(open[i])

			i++
		case '\x03':
			if !hasColor {
				b.WriteByte('\x03')

				hasColor = true
			}

			i++
			i = skipIRCColorDigits(open, i)
		case '\x04':
			if !hasHexColor {
				b.WriteByte('\x04')

				hasHexColor = true
			}

			i++
			i = skipIRCHexDigits(open, i)
		default:
			i++
		}
	}

	return b.String()
}

type linkFormat struct {
	textOpen, textClose   string
	urlOpen, urlClose     string
	parenOpen, parenClose string
}

// ircLinkParenFormat extracts bold (\x02), italic (\x1d), and color (\x03/\x04)
// codes from a link text format string so they carry onto the URL parentheses.
func ircLinkParenFormat(open string) string {
	switch open {
	case "", defaultLinkText:
		return ""
	}

	// Zero-allocation fast path: if open contains only kept codes, return open directly.
	allKept := true

	for i := 0; i < len(open); {
		switch open[i] {
		case '\x02', '\x1d':
			i++
		case '\x03':
			i = skipIRCColorDigits(open, i+1)
		case '\x04':
			i = skipIRCHexDigits(open, i+1)
		default:
			allKept = false
			i = len(open)
		}
	}

	if allKept {
		return open
	}

	var b strings.Builder

	for i := 0; i < len(open); {
		switch open[i] {
		case '\x02', '\x1d':
			b.WriteByte(open[i])

			i++
		case '\x03':
			end := skipIRCColorDigits(open, i+1)
			b.WriteString(open[i:end])
			i = end
		case '\x04':
			end := skipIRCHexDigits(open, i+1)
			b.WriteString(open[i:end])
			i = end
		default:
			i++
		}
	}

	return b.String()
}

func byteAt(s string, i int) byte {
	if i < 0 || i >= len(s) {
		return 0
	}

	return s[i]
}

func needsColorResetGuard(closeCode string, nextByte byte) bool {
	if closeCode == "" || nextByte == 0 {
		return false
	}

	switch closeCode[len(closeCode)-1] {
	case '\x03':
		return nextByte >= '0' && nextByte <= '9'
	case '\x04':
		return isHexDigit(nextByte)
	default:
		return false
	}
}

func needsColorOpenGuard(openCode, next string) bool {
	if openCode == "" || next == "" {
		return false
	}

	start := max(len(openCode)-14, 0)
	for k := len(openCode) - 1; k >= start; k-- {
		switch openCode[k] {
		case '\x03':
			if skipIRCColorDigits(openCode, k+1) != len(openCode) {
				return false
			}

			return mircColorContinues(openCode[k+1:], next)
		case '\x04':
			if skipIRCHexDigits(openCode, k+1) != len(openCode) {
				return false
			}

			return hexColorContinues(openCode[k+1:], next)
		}
	}

	return false
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func startsCommaDigit(s string) bool {
	return len(s) > 1 && s[0] == ',' && isASCIIDigit(s[1])
}

func mircColorContinues(params, next string) bool {
	switch len(params) {
	case 0:
		return isASCIIDigit(next[0])
	case 1:
		return isASCIIDigit(next[0]) || startsCommaDigit(next)
	case 2:
		return startsCommaDigit(next)
	default:
		commaIdx := strings.IndexByte(params, ',')

		return commaIdx >= 0 && len(params)-commaIdx-1 == 1 && isASCIIDigit(next[0])
	}
}

func hexColorContinues(params, next string) bool {
	switch len(params) {
	case 0:
		return isHexDigit(next[0])
	case 6:
		return next[0] == ',' && hasHexDigits6(next, 1)
	default:
		return false
	}
}

func imageLabelPrefix(useUnicode, hasAlt bool) string {
	if useUnicode {
		if hasAlt {
			return "[🖼️image: "
		}

		return "[🖼️image]"
	}

	if hasAlt {
		return "[image: "
	}

	return "[image]"
}

func colorCodeMayContinue(code string) bool {
	if code == "" {
		return false
	}

	start := max(len(code)-14, 0)
	for k := len(code) - 1; k >= start; k-- {
		switch code[k] {
		case '\x03':
			if skipIRCColorDigits(code, k+1) != len(code) {
				return false
			}

			params := code[k+1:]
			commaIdx := strings.IndexByte(params, ',')

			return commaIdx < 0 || len(params)-commaIdx <= 2
		case '\x04':
			if skipIRCHexDigits(code, k+1) != len(code) {
				return false
			}

			return len(code)-k <= 13
		}
	}

	return false
}

func writeTokenPlaceholder(b *strings.Builder, id int) {
	b.WriteByte('\x00')
	b.WriteString(strconv.Itoa(id))
	b.WriteByte('\x00')
}

func appendGuardColorToken(b *strings.Builder, tokens []mdToken, code string) []mdToken {
	if !colorCodeMayContinue(code) {
		b.WriteString(code)

		return tokens
	}

	id := len(tokens)
	tokens = append(tokens, mdToken{body: code, guardColor: true})

	writeTokenPlaceholder(b, id)

	return tokens
}

func appendLinkOpenToken(b *strings.Builder, tokens []mdToken, code string) []mdToken {
	if code == "" {
		return tokens
	}

	guard := colorCodeMayContinue(code)
	if !guard && !isASCIIAlnum(code[len(code)-1]) {
		b.WriteString(code)

		return tokens
	}

	id := len(tokens)
	tokens = append(tokens, mdToken{body: code, guardColor: guard})

	writeTokenPlaceholder(b, id)

	return tokens
}

func writeLinkOrImage(b *strings.Builder, tokens []mdToken, linkText string, urlID int, resolvedURL string, isImage, useUnicode bool, lf linkFormat) []mdToken {
	if isImage {
		b.WriteString(lf.textOpen)
	} else {
		tokens = appendLinkOpenToken(b, tokens, lf.textOpen)
	}

	switch {
	case isImage && linkText != "":
		b.WriteString(imageLabelPrefix(useUnicode, true))
		b.WriteString(linkText)
		b.WriteByte(']')
	case isImage:
		b.WriteString(imageLabelPrefix(useUnicode, false))
	default:
		b.WriteString(linkText)
	}

	b.WriteString(lf.textClose)
	b.WriteString("\u00a0")

	if lf.parenOpen != "" {
		b.WriteString(lf.parenOpen)
		b.WriteByte('(')
		b.WriteString(lf.parenClose)

		if lf.urlOpen == "" && needsColorResetGuard(lf.parenClose, byteAt(resolvedURL, 0)) {
			b.WriteString("\x02\x02")
		}

		b.WriteString(lf.urlOpen)

		if lf.urlOpen != "" && needsColorOpenGuard(lf.urlOpen, resolvedURL) {
			b.WriteString("\x02\x02")
		}

		writeTokenPlaceholder(b, urlID)
		b.WriteString(lf.urlClose)
		b.WriteString(lf.parenOpen)
		b.WriteByte(')')

		return appendGuardColorToken(b, tokens, lf.parenClose)
	}

	b.WriteString(lf.urlOpen)
	b.WriteByte('(')
	writeTokenPlaceholder(b, urlID)
	b.WriteByte(')')

	return appendGuardColorToken(b, tokens, lf.urlClose)
}

func isRedundantLinkLabel(label, url string) bool {
	if label == url {
		return true
	}

	if rest, ok := strings.CutPrefix(url, "https://"); ok && label == rest {
		return true
	}

	if rest, ok := strings.CutPrefix(url, "http://"); ok && label == rest {
		return true
	}

	if rest, ok := strings.CutPrefix(url, "mailto:"); ok && label == rest {
		return true
	}

	return false
}

func makeLinkFormat(linkTextOpen, linkURLOpen string) linkFormat {
	parenOpen := ircLinkParenFormat(linkTextOpen)

	return linkFormat{
		textOpen:   linkTextOpen,
		textClose:  ircFormatClose(linkTextOpen),
		urlOpen:    linkURLOpen,
		urlClose:   ircFormatClose(linkURLOpen),
		parenOpen:  parenOpen,
		parenClose: ircFormatClose(parenOpen),
	}
}

func wrapIRCFormat(open, text, closeCode string) string {
	if open == "" && closeCode == "" {
		return text
	}

	guard := needsColorOpenGuard(open, text)

	var b strings.Builder

	extra := 0
	if guard {
		extra = 2
	}

	b.Grow(len(open) + extra + len(text) + len(closeCode))
	b.WriteString(open)

	if guard {
		b.WriteString("\x02\x02")
	}

	b.WriteString(text)
	b.WriteString(closeCode)

	return b.String()
}

// NormalizeMimeType returns a concise MIME type suitable for display,
// stripping parameters (such as "; codecs=opus") and resolving bare file
// extensions (such as "pdf" -> "application/pdf") when possible.
func NormalizeMimeType(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}

	if before, _, ok := strings.Cut(s, ";"); ok {
		s = strings.TrimSpace(before)
	}

	if s == "" {
		return ""
	}

	s = strings.ToLower(s)

	if !strings.Contains(s, "/") {
		if resolved := mime.TypeByExtension("." + strings.TrimPrefix(s, ".")); resolved != "" {
			if before, _, ok := strings.Cut(resolved, ";"); ok {
				return strings.ToLower(strings.TrimSpace(before))
			}

			return strings.ToLower(resolved)
		}
	}

	return s
}

// FormatDimensions formats positive pixel dimensions as "1536×2040" (Unicode)
// or "1536x2040" (ASCII), returning "" when either dimension is non-positive.
func FormatDimensions(width, height int, useUnicode bool) string {
	if width <= 0 || height <= 0 {
		return ""
	}

	sep := "x"
	if useUnicode {
		sep = "×"
	}

	return strconv.Itoa(width) + sep + strconv.Itoa(height)
}

// FormatFileLabel formats a bracketed file or attachment label such as
// "[file: report.txt, text/plain, 12 KBytes]", "[📥file: ...]",
// "[attachment: image/jpeg, 72 KBytes]", or "[📎attachment: ...]".
// Empty name, unknown/empty MIME type, and non-positive size are omitted.
func FormatFileLabel(kind, emoji, name, mimeType string, size int64, useUnicode bool) string {
	return FormatFileLabelWithDimensions(kind, emoji, name, mimeType, 0, 0, size, useUnicode)
}

func appendDimensions(dst []byte, width, height int, useUnicode bool) []byte {
	if width <= 0 || height <= 0 {
		return dst
	}

	sep := "x"
	if useUnicode {
		sep = "×"
	}

	dst = strconv.AppendInt(dst, int64(width), 10)
	dst = append(dst, sep...)

	return strconv.AppendInt(dst, int64(height), 10)
}

func appendFileSize(dst []byte, size int64) []byte {
	if size <= 0 {
		return dst
	}

	return append(strconv.AppendInt(dst, max(1, size/1024), 10), " KBytes"...)
}

// FormatFileLabelWithDimensions formats a bracketed file or attachment label
// including positive pixel dimensions right after the MIME type, such as
// "[📥file: photo.jpg, image/jpeg, 1536×2040, 274 KBytes]".
func FormatFileLabelWithDimensions(kind, emoji, name, mimeType string, width, height int, size int64, useUnicode bool) string {
	var (
		parts   [2]string
		dimBuf  [32]byte
		sizeBuf [32]byte
	)

	count := 0
	if name != "" {
		parts[count] = name
		count++
	}

	if mt := NormalizeMimeType(mimeType); mt != "" {
		parts[count] = mt
		count++
	}

	dimB := appendDimensions(dimBuf[:0], width, height, useUnicode)
	sizeB := appendFileSize(sizeBuf[:0], size)

	prefixEmoji := ""
	if useUnicode {
		prefixEmoji = emoji
	}

	var b strings.Builder

	b.Grow(len(prefixEmoji) + len(kind) + len(parts[0]) + len(parts[1]) + len(dimB) + len(sizeB) + 10)
	b.WriteByte('[')
	b.WriteString(prefixEmoji)
	b.WriteString(kind)

	if count == 0 && len(dimB) == 0 && len(sizeB) == 0 {
		b.WriteByte(']')

		return b.String()
	}

	b.WriteString(": ")

	writeDelimitedParts(&b, parts[:count], dimB, sizeB)
	b.WriteByte(']')

	return b.String()
}

func writeDelimitedParts(b *strings.Builder, textParts []string, byteParts ...[]byte) {
	wrote := false

	for _, p := range textParts {
		if wrote {
			b.WriteString(", ")
		}

		b.WriteString(p)

		wrote = true
	}

	for _, p := range byteParts {
		if len(p) == 0 {
			continue
		}

		if wrote {
			b.WriteString(", ")
		}

		b.Write(p)

		wrote = true
	}
}

func writeGuardedIRC(b *strings.Builder, open, text, closeCode string) {
	b.WriteString(open)

	if needsColorOpenGuard(open, text) {
		b.WriteString("\x02\x02")
	}

	b.WriteString(text)
	b.WriteString(closeCode)
}

// FormatLink formats a label and URL using MarkdownLinkText / MarkdownLinkURL
// IRC formatting semantics, matching Markdown links [label](url).
// It assumes standalone or whitespace-delimited placement and does not append
// a trailing color-reset guard for adjacent non-space text.
func FormatLink(label, url, linkText, linkURL string) string {
	if label == "" && url == "" {
		return ""
	}

	lf := makeLinkFormat(linkText, linkURL)

	if url == "" {
		return wrapIRCFormat(lf.textOpen, label, lf.textClose)
	}

	if label == "" {
		return wrapIRCFormat(lf.urlOpen, url, lf.urlClose)
	}

	n := len(lf.textOpen) + len(label) + len(lf.textClose) + len("\u00a0") +
		len(lf.urlOpen) + 2 + len(url) + len(lf.urlClose) + 4
	if lf.parenOpen != "" {
		n += 2 * (len(lf.parenOpen) + len(lf.parenClose))
	}

	var b strings.Builder

	b.Grow(n)
	writeGuardedIRC(&b, lf.textOpen, label, lf.textClose)
	b.WriteString("\u00a0")

	if lf.parenOpen == "" {
		b.WriteString(lf.urlOpen)
		b.WriteByte('(')
		b.WriteString(url)
		b.WriteByte(')')
		b.WriteString(lf.urlClose)

		return b.String()
	}

	b.WriteString(lf.parenOpen)
	b.WriteByte('(')
	b.WriteString(lf.parenClose)

	if lf.urlOpen == "" && needsColorResetGuard(lf.parenClose, url[0]) {
		b.WriteString("\x02\x02")
	}

	writeGuardedIRC(&b, lf.urlOpen, url, lf.urlClose)
	b.WriteString(lf.parenOpen)
	b.WriteByte(')')
	b.WriteString(lf.parenClose)

	return b.String()
}

// replaceLinksAndImages converts Markdown links [text](url) and images ![alt](url),
// storing URLs in tokens so subsequent emphasis passes do not mangle them.
//
//nolint:funlen,gocyclo
func replaceLinksAndImages(msg string, tokens []mdToken, linkTextOpen, linkURLOpen string, useUnicode bool) (string, []mdToken) {
	var b strings.Builder

	lf := makeLinkFormat(linkTextOpen, linkURLOpen)
	start, i := 0, 0
	lastCloseBracket := strings.LastIndexByte(msg, ']')
	pm := newParenMatcher(msg)

	for i < len(msg) && i < lastCloseBracket && i < pm.lastClose {
		idx := strings.IndexByte(msg[i:], '[')
		if idx == -1 {
			break
		}

		openBracket := i + idx
		if openBracket >= lastCloseBracket || openBracket >= pm.lastClose {
			break
		}

		closeOff := strings.IndexByte(msg[openBracket+1:], ']')
		if closeOff == -1 {
			break
		}

		closeBracket := openBracket + 1 + closeOff

		if inner := strings.LastIndexByte(msg[openBracket+1:closeBracket], '['); inner >= 0 {
			i = openBracket + 1 + inner

			continue
		}

		if closeBracket+1 >= len(msg) || msg[closeBracket+1] != '(' {
			i = closeBracket + 1

			continue
		}

		closeParen := pm.match(closeBracket + 1)
		if closeParen == -1 {
			i = closeBracket + 2

			continue
		}

		isImage := openBracket > start && msg[openBracket-1] == '!'
		linkText := msg[openBracket+1 : closeBracket]
		rawURL := msg[closeBracket+2 : closeParen]

		if rawURL == "" || (!isImage && linkText == "") {
			i = closeParen + 1

			continue
		}

		matchStart := openBracket
		if isImage {
			matchStart--
		}

		if start == 0 {
			b.Grow(len(msg) + 32)
		}

		b.WriteString(msg[start:matchStart])

		resolvedURL := restoreTokens(rawURL, tokens, "", "")
		resolvedLabel := restoreTokens(linkText, tokens, "", "")
		urlID := len(tokens)
		tokens = append(tokens, mdToken{body: resolvedURL})

		if !isImage && isRedundantLinkLabel(resolvedLabel, resolvedURL) {
			writeTokenPlaceholder(&b, urlID)
		} else {
			tokens = writeLinkOrImage(&b, tokens, linkText, urlID, resolvedURL, isImage, useUnicode, lf)
		}

		start = closeParen + 1
		i = start
	}

	if start == 0 {
		return msg, tokens
	}

	b.WriteString(msg[start:])

	return b.String(), tokens
}

const (
	ircToggleBold      uint8 = 1 << iota // \x02
	ircToggleItalic                      // \x1d
	ircToggleStrike                      // \x1e
	ircToggleUnderline                   // \x1f
)

func ircToggleBit(c byte) uint8 {
	switch c {
	case '\x02':
		return ircToggleBold
	case '\x1d':
		return ircToggleItalic
	case '\x1e':
		return ircToggleStrike
	case '\x1f':
		return ircToggleUnderline
	default:
		return 0
	}
}

func appendIRCToggles(dst []byte, mask uint8) []byte {
	if mask&ircToggleBold != 0 {
		dst = append(dst, '\x02')
	}

	if mask&ircToggleItalic != 0 {
		dst = append(dst, '\x1d')
	}

	if mask&ircToggleStrike != 0 {
		dst = append(dst, '\x1e')
	}

	if mask&ircToggleUnderline != 0 {
		dst = append(dst, '\x1f')
	}

	return dst
}

func ircToggleMask(s string) uint8 {
	var mask uint8

	for i := 0; i < len(s); {
		switch s[i] {
		case '\x03':
			i = skipIRCColorDigits(s, i+1)
		case '\x04':
			i = skipIRCHexDigits(s, i+1)
		case '\x0f':
			mask = 0
			i++
		default:
			mask ^= ircToggleBit(s[i])
			i++
		}
	}

	return mask
}

func writeIRCToggles(b *strings.Builder, mask uint8) {
	var buf [4]byte

	b.Write(appendIRCToggles(buf[:0], mask))
}

func appendPeekText(dst []byte, src string) []byte {
	rem := cap(dst) - len(dst)
	if rem <= 0 || src == "" {
		return dst
	}

	if len(src) > rem {
		src = src[:rem]
	}

	return append(dst, src...)
}

func peekRestoredPrefix(s string, i int, tokens []mdToken, buf []byte) string {
	if i >= len(s) {
		return ""
	}

	if s[i] != '\x00' && strings.IndexByte(s[i:min(len(s), i+cap(buf))], '\x00') < 0 {
		return s[i:]
	}

	for i < len(s) && len(buf) < cap(buf) {
		if s[i] != '\x00' {
			buf = append(buf, s[i])
			i++

			continue
		}

		endOff := strings.IndexByte(s[i+1:], '\x00')
		if endOff == -1 {
			buf = appendPeekText(buf, s[i:])

			break
		}

		nextIdx := i + endOff + 2

		id, err := strconv.Atoi(s[i+1 : i+1+endOff])
		if err != nil || id < 0 || id >= len(tokens) {
			buf = appendPeekText(buf, s[i:nextIdx])
			i = nextIdx

			continue
		}

		tok := tokens[id]
		buf = appendPeekText(buf, tok.prefix)
		buf = appendPeekText(buf, tok.body)
		buf = appendPeekText(buf, tok.suffix)
		i = nextIdx
	}

	return string(buf)
}

// restoreTokens expands \x00<id>\x00 placeholders, keeping outer IRC toggle
// formatting (\x02, \x1d, \x1e, \x1f) balanced across inline code resets (\x0f)
// and optionally wrapping runs in open/closeCode IRC control codes.
//
//nolint:funlen,gocyclo,gocognit
func restoreTokens(s string, tokens []mdToken, open, closeCode string) string {
	if s == "" || len(tokens) == 0 || strings.IndexByte(s, '\x00') < 0 {
		if s == "" {
			return ""
		}

		if open == "" && closeCode == "" {
			return s
		}

		return open + s + closeCode
	}

	var b strings.Builder
	b.Grow(len(s) + len(open) + len(closeCode) + 32)

	var (
		active      uint8
		activeColor string
		styled      bool
	)

	writeChunk := func(chunk string) {
		if chunk == "" {
			return
		}

		if open != "" && !styled {
			b.WriteString(open)

			styled = true
		}

		for j := 0; j < len(chunk); {
			switch chunk[j] {
			case '\x03':
				end := skipIRCColorDigits(chunk, j+1)
				if end == j+1 {
					activeColor = ""
				} else {
					activeColor = chunk[j:end]
				}

				j = end
			case '\x04':
				end := skipIRCHexDigits(chunk, j+1)
				if end == j+1 {
					activeColor = ""
				} else {
					activeColor = chunk[j:end]
				}

				j = end
			case '\x0f':
				active = 0
				activeColor = ""
				j++
			default:
				if bit := ircToggleBit(chunk[j]); bit != 0 {
					active ^= bit
				}

				j++
			}
		}

		b.WriteString(chunk)
	}

	for i := 0; i < len(s); {
		idx := strings.IndexByte(s[i:], '\x00')
		if idx == -1 {
			writeChunk(s[i:])

			break
		}

		writeChunk(s[i : i+idx])

		pos := i + idx

		endOff := strings.IndexByte(s[pos+1:], '\x00')
		if endOff == -1 {
			writeChunk(s[pos:])

			break
		}

		nextIdx := pos + endOff + 2

		id, err := strconv.Atoi(s[pos+1 : pos+1+endOff])
		if err != nil || id < 0 || id >= len(tokens) {
			writeChunk(s[pos:nextIdx])

			i = nextIdx

			continue
		}

		tok := tokens[id]
		hasReset := strings.IndexByte(tok.prefix, '\x0f') >= 0 ||
			strings.IndexByte(tok.body, '\x0f') >= 0 ||
			strings.IndexByte(tok.suffix, '\x0f') >= 0

		if !hasReset {
			writeChunk(tok.prefix)
			writeChunk(tok.body)
			writeChunk(tok.suffix)

			i = nextIdx

			if tok.guardColor && i < len(s) {
				var peekBuf [8]byte

				if needsColorOpenGuard(tok.body, peekRestoredPrefix(s, i, tokens, peekBuf[:0])) {
					b.WriteString("\x02\x02")
				}
			}

			continue
		}

		// Avoid toggling off an attribute that is already active (e.g. custom
		// inline code starting with \x02 inside bold text or H1/H2 headings).
		currentActive := active
		if styled && open == "\x02" {
			currentActive |= ircToggleBold
		}

		prefix := tok.prefix
		body := tok.body
		suffix := tok.suffix

		for len(prefix) > 0 {
			bit := ircToggleBit(prefix[0])
			if bit == 0 || currentActive&bit == 0 {
				break
			}

			prefix = prefix[1:]
		}

		if prefix == "" {
			for len(body) > 0 {
				bit := ircToggleBit(body[0])
				if bit == 0 || currentActive&bit == 0 {
					break
				}

				body = body[1:]
			}

			if body == "" {
				for len(suffix) > 0 {
					bit := ircToggleBit(suffix[0])
					if bit == 0 || currentActive&bit == 0 {
						break
					}

					suffix = suffix[1:]
				}
			}
		}

		b.WriteString(prefix)
		b.WriteString(body)
		b.WriteString(suffix)

		styled = false
		i = nextIdx

		// Consume immediately-following closing toggles or bare color resets
		// already cleared by \x0f.
		for i < len(s) {
			if bit := ircToggleBit(s[i]); bit != 0 && active&bit != 0 {
				active &^= bit
				i++

				continue
			}

			if s[i] == '\x03' && (i+1 >= len(s) || s[i+1] < '0' || s[i+1] > '9') {
				activeColor = ""
				i++

				continue
			}

			if s[i] == '\x04' && (i+1 >= len(s) || !isHexDigit(s[i+1])) {
				activeColor = ""
				i++

				continue
			}

			break
		}

		// Re-open any still-active toggles and outer color if more content follows.
		if i < len(s) {
			if active != 0 {
				writeIRCToggles(&b, active)
			}

			if activeColor != "" {
				b.WriteString(activeColor)

				var peekBuf [8]byte

				if needsColorOpenGuard(activeColor, peekRestoredPrefix(s, i, tokens, peekBuf[:0])) {
					b.WriteString("\x02\x02")
				}
			}
		}
	}

	if styled {
		b.WriteString(closeCode)
	}

	return b.String()
}

func extractTrailingColorCode(openCode string) string {
	if openCode == "" {
		return ""
	}

	start := max(len(openCode)-14, 0)
	for k := len(openCode) - 1; k >= start; k-- {
		switch openCode[k] {
		case '\x03':
			if end := skipIRCColorDigits(openCode, k+1); end == len(openCode) && end > k+1 {
				return openCode[k:end]
			}

			return ""
		case '\x04':
			if end := skipIRCHexDigits(openCode, k+1); end == len(openCode) && end > k+1 {
				return openCode[k:end]
			}

			return ""
		}
	}

	return ""
}

func formatInlineMarkdownWithEmoji(msg, inlineCode, linkText, linkURL string, bold, useUnicode, disableEmoji bool, customEmoji map[string]string) string {
	return formatInlineMarkdownWithOuter(msg, inlineCode, linkText, linkURL, "", "", bold, useUnicode, disableEmoji, customEmoji)
}

func maybeReplaceEmoji(msg string, disableEmoji bool, customEmoji map[string]string) string {
	if disableEmoji {
		return msg
	}

	return EmojiReplaceAliases(msg, customEmoji)
}

func applyInlineEmphasis(work string, bold bool) string {
	boldItalicStart, boldItalicEnd := "\x02\x1d", "\x1d\x02"
	boldStart, boldEnd := "\x02", "\x02"

	if bold {
		boldItalicStart, boldItalicEnd = "\x1d", "\x1d"
		boldStart, boldEnd = "", ""
	}

	if strings.IndexByte(work, '*') >= 0 {
		work = replacePattern(work, "***", boldItalicStart, boldItalicEnd, false)
		work = replacePattern(work, "**", boldStart, boldEnd, false)
		work = replacePattern(work, "*", "\x1d", "\x1d", false)
	}

	if strings.IndexByte(work, '_') >= 0 {
		work = replacePattern(work, "___", boldItalicStart, boldItalicEnd, true)
		work = replacePattern(work, "__", boldStart, boldEnd, true)
		work = replacePattern(work, "_", "\x1d", "\x1d", true)
	}

	if strings.IndexByte(work, '~') >= 0 {
		work = replacePattern(work, "~~", "\x1e", "\x1e", false)
	}

	return work
}

func formatInlineMarkdownWithOuter(msg, inlineCode, linkText, linkURL, outerOpen, outerClose string, bold, useUnicode, disableEmoji bool, customEmoji map[string]string) string {
	if msg == "" {
		return msg
	}

	if !bold && outerOpen == "" && outerClose == "" && !hasInlineMarkdownTrigger(msg) {
		return maybeReplaceEmoji(msg, disableEmoji, customEmoji)
	}

	var tokenBuf [8]mdToken

	work, tokens := tokenizeCodeAndEscapes(msg, inlineCode, tokenBuf[:0])

	if strings.Contains(work, "](") {
		work, tokens = replaceLinksAndImages(work, tokens, linkText, linkURL, useUnicode)
	}

	work = applyInlineEmphasis(work, bold)
	work = maybeReplaceEmoji(work, disableEmoji, customEmoji)

	if bold {
		return restoreTokens(work, tokens, "\x02", "\x02")
	}

	if outerOpen != "" || outerClose != "" {
		return restoreTokens(outerOpen+work+outerClose, tokens, "", "")
	}

	return restoreTokens(work, tokens, "", "")
}

func trimLeadingSpacesMax3(line string) (string, bool) {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
		if i > 3 {
			return "", false
		}
	}

	if i >= len(line) {
		return "", false
	}

	return line[i:], true
}

// isHorizontalRule checks for CommonMark thematic breaks (3+ matching '-', '*', or '_'
// with optional spaces/tabs and up to 3 leading spaces).
func isHorizontalRule(line string) bool {
	rest, ok := trimLeadingSpacesMax3(line)
	if !ok {
		return false
	}

	marker := rest[0]
	if marker != '-' && marker != '*' && marker != '_' {
		return false
	}

	count := 0

	for i := range len(rest) {
		switch rest[i] {
		case marker:
			count++
		case ' ', '\t':
			// allowed between or after markers
		default:
			return false
		}
	}

	return count >= 3
}

// parseHeading parses an ATX heading (# through ###### at column 0, followed by space/tab).
// Leading spaces are rejected so indented comments (e.g. Terraform/YAML/shell) are not misparsed.
func parseHeading(line string) (int, string, bool) {
	if line == "" || line[0] != '#' {
		return 0, "", false
	}

	hashes := 0
	for hashes < len(line) && line[hashes] == '#' {
		hashes++
	}

	if hashes > 6 || hashes >= len(line) || (line[hashes] != ' ' && line[hashes] != '\t') {
		return 0, "", false
	}

	content := strings.TrimSpace(line[hashes:])
	if content == "" {
		return 0, "", false
	}

	// Strip optional CommonMark closing '#' sequence preceded by space/tab
	trimmedRight := strings.TrimRight(content, "#")
	if len(trimmedRight) < len(content) && (trimmedRight == "" || trimmedRight[len(trimmedRight)-1] == ' ' || trimmedRight[len(trimmedRight)-1] == '\t') {
		content = strings.TrimSpace(trimmedRight)
	}

	return hashes, content, content != ""
}

func isNonTableBlock(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
		return true
	}

	_, _, ok := parseHeading(line)

	return ok
}

// parseUnorderedList parses a Markdown unordered list item (-, *, + followed by space/tab)
// and normalizes the marker to a bullet character based on nesting depth.
func parseUnorderedList(line string, useUnicode bool) (string, string, bool) {
	i, indentWidth := 0, 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		if line[i] == '\t' {
			indentWidth += 2
		} else {
			indentWidth++
		}

		i++
	}

	if i+1 >= len(line) || (line[i] != '-' && line[i] != '*' && line[i] != '+') || (line[i+1] != ' ' && line[i+1] != '\t') {
		return "", "", false
	}

	rest := strings.TrimLeft(line[i+1:], " \t")
	if rest == "" {
		return "", "", false
	}

	bullets := &unorderedListBulletsASCII
	if useUnicode {
		bullets = &unorderedListBullets
	}

	bullet := bullets[(indentWidth/2)%len(bullets)]
	if i == 0 {
		return bullet, rest, true
	}

	return line[:i] + bullet, rest, true
}

func skipInlineSpace(s string, idx int) int {
	for idx < len(s) && (s[idx] == ' ' || s[idx] == '\t') {
		idx++
	}

	return idx
}

// parseMarkdownQuotePrefix splits and formats any leading blockquote prefix on msg.
// It supports both raw '>' markers and pre-replaced blockQuoteChar prefixes.
//
//nolint:funlen,gocyclo,gocognit
func parseMarkdownQuotePrefix(msg, blockQuoteChar string) (string, string, bool, bool) {
	trimmedText := strings.TrimLeft(msg, " \t")
	if trimmedText == "" {
		return "", msg, false, false
	}

	hasCustomBQ := blockQuoteChar != "" && blockQuoteChar != BlockQuoteCharDefault
	isPreReplaced := hasCustomBQ && strings.HasPrefix(trimmedText, blockQuoteChar) &&
		(blockQuoteChar != "|" || !strings.ContainsRune(trimmedText[len(blockQuoteChar):], '|'))

	if !isPreReplaced && trimmedText[0] != '>' {
		return "", msg, false, false
	}

	bqCount := 0
	preTrailingSpace := false
	idx := 0
	changed := false

	if isPreReplaced {
		for strings.HasPrefix(trimmedText[idx:], blockQuoteChar) {
			bqCount++
			idx += len(blockQuoteChar)

			next := skipInlineSpace(trimmedText, idx)
			if strings.HasPrefix(trimmedText[next:], blockQuoteChar) || (next < len(trimmedText) && trimmedText[next] == '>') {
				idx = next

				continue
			}

			if idx < len(trimmedText) && trimmedText[idx] == ' ' {
				preTrailingSpace = true

				idx++
			}

			break
		}
	}

	for idx < len(trimmedText) && trimmedText[idx] == '>' {
		if hasCustomBQ {
			bqCount++

			changed = true
		}

		idx++
		if idx < len(trimmedText) && trimmedText[idx] == ' ' {
			idx++
		}

		if next := skipInlineSpace(trimmedText, idx); next < len(trimmedText) && trimmedText[next] == '>' {
			idx = next
		}
	}

	if !isPreReplaced && !hasCustomBQ {
		return msg[:len(msg)-len(trimmedText)+idx], trimmedText[idx:], true, false
	}

	if bqCount == 1 && !preTrailingSpace {
		return blockQuoteChar, trimmedText[idx:], true, changed
	}

	var pre strings.Builder

	pre.Grow(bqCount*len(blockQuoteChar) + 1)

	for range bqCount {
		pre.WriteString(blockQuoteChar)
	}

	if preTrailingSpace {
		pre.WriteByte(' ')
	}

	return pre.String(), trimmedText[idx:], true, changed
}

func hasMarkdownBlockTrigger(trimmedStart, blockQuoteChar string) bool {
	if trimmedStart == "" {
		return false
	}

	switch trimmedStart[0] {
	case '#', '-', '+', '>', '*', '_':
		return true
	}

	return blockQuoteChar != "" && blockQuoteChar != BlockQuoteCharDefault && strings.HasPrefix(trimmedStart, blockQuoteChar)
}

// splitTrailingActionSuffix separates an appended IRC action suffix
// (e.g. " \x1d(✏️edited)\x1d") from the end of a line.
func splitTrailingActionSuffix(s string) (string, string) {
	if !strings.HasSuffix(s, ")\x1d") {
		return s, ""
	}

	idx := strings.LastIndex(s, "\x1d(")
	if idx <= 0 {
		return s, ""
	}

	body := strings.TrimRight(s[:idx], " \t")
	if body == "" {
		return s, ""
	}

	return body, s[len(body):]
}

func Markdown2irc(msg string, blockQuoteChar string, inlineCode string, useUnicode ...bool) string {
	enableUnicode := len(useUnicode) > 0 && useUnicode[0]

	return markdown2irc(msg, blockQuoteChar, inlineCode, defaultLinkText, "", enableUnicode)
}

func markdown2irc(msg, blockQuoteChar, inlineCode, linkText, linkURL string, enableUnicode bool) string {
	return markdown2ircWithList(msg, blockQuoteChar, inlineCode, linkText, linkURL, enableUnicode, true, false)
}

func markdown2ircWithList(msg, blockQuoteChar, inlineCode, linkText, linkURL string, enableUnicode, allowUnorderedList, inDiffBlock bool) string {
	return markdown2ircWithListAndEmoji(msg, blockQuoteChar, inlineCode, linkText, linkURL, enableUnicode, allowUnorderedList, inDiffBlock, true, nil)
}

func markdown2ircWithListAndEmoji(msg, blockQuoteChar, inlineCode, linkText, linkURL string, enableUnicode, allowUnorderedList, inDiffBlock, disableEmoji bool, customEmoji map[string]string) string {
	if msg == "" {
		return msg
	}

	trimmedStart := strings.TrimLeft(msg, " \t")
	if !hasMarkdownBlockTrigger(trimmedStart, blockQuoteChar) && !hasInlineMarkdownTrigger(msg) {
		return maybeReplaceEmoji(msg, disableEmoji, customEmoji)
	}

	quotePrefix, content, hasQuote, quoteChanged := parseMarkdownQuotePrefix(msg, blockQuoteChar)
	if !hasQuote {
		content = msg
	}

	blockBody, actionSuffix := splitTrailingActionSuffix(content)

	// Horizontal rule (must precede unordered list since "* * *" and "- - -" match both)
	if !inDiffBlock && isHorizontalRule(blockBody) {
		hr := horizontalRuleLineASCII
		if enableUnicode {
			hr = horizontalRuleLine
		}

		return quotePrefix + hr + actionSuffix
	}

	// ATX Heading (# through ######): weighted markers per level, bold text for H1-H2 only
	if level, headingText, ok := parseHeading(blockBody); ok {
		markers := &headingMarkersASCII
		if enableUnicode {
			markers = &headingMarkers
		}

		marker := markers[level-1]
		formatted := formatInlineMarkdownWithEmoji(headingText, inlineCode, linkText, linkURL, level <= 2, enableUnicode, disableEmoji, customEmoji)

		return quotePrefix + marker + " " + formatted + " " + marker + actionSuffix
	}

	// Unordered list (-, *, +)
	if allowUnorderedList {
		if listPrefix, itemText, ok := parseUnorderedList(content, enableUnicode); ok {
			formatted := formatInlineMarkdownWithEmoji(itemText, inlineCode, linkText, linkURL, false, enableUnicode, disableEmoji, customEmoji)

			return quotePrefix + listPrefix + formatted
		}
	}

	formatted := formatInlineMarkdownWithEmoji(content, inlineCode, linkText, linkURL, false, enableUnicode, disableEmoji, customEmoji)
	if !hasQuote {
		return formatted
	}

	if !quoteChanged && formatted == content {
		return msg
	}

	return quotePrefix + formatted
}

const (
	diffBitPlus uint8 = 1 << iota
	diffBitMinus
	diffBitTilde
)

type diffSignals struct {
	plusMask      uint64
	minusMask     uint64
	tildeMask     uint64
	deep          map[int]uint8
	hasDeepDiff   bool
	hasMinusHdr   bool
	hasDiffHeader bool
}

func (s *diffSignals) clone() diffSignals {
	cp := *s
	if len(s.deep) > 0 {
		cp.deep = maps.Clone(s.deep)
	}

	return cp
}

func diffMarkerKind(marker byte) uint8 {
	switch marker {
	case '~':
		return diffBitTilde
	case '+':
		return diffBitPlus
	case '-':
		return diffBitMinus
	}

	return 0
}

func (s *diffSignals) recordDeep(indentWidth int, kind uint8) {
	if s.deep == nil {
		s.deep = make(map[int]uint8)
	}

	flags := s.deep[indentWidth] | kind
	s.deep[indentWidth] = flags

	if flags&(diffBitPlus|diffBitMinus) == (diffBitPlus|diffBitMinus) ||
		flags&(diffBitPlus|diffBitTilde) == (diffBitPlus|diffBitTilde) ||
		flags&(diffBitMinus|diffBitTilde) == (diffBitMinus|diffBitTilde) {
		s.hasDeepDiff = true
	}
}

func (s *diffSignals) record(content string, indentWidth int, hasTab bool, marker byte) {
	if indentWidth == 0 && !hasTab {
		switch {
		case strings.HasPrefix(content, "@@ "):
			s.hasDiffHeader = true
		case strings.HasPrefix(content, "--- "):
			s.hasMinusHdr = true
		case strings.HasPrefix(content, "+++ ") && s.hasMinusHdr:
			s.hasDiffHeader = true
		}
	}

	kind := diffMarkerKind(marker)
	if kind == 0 {
		return
	}

	if indentWidth >= 64 {
		s.recordDeep(indentWidth, kind)

		return
	}

	bit := uint64(1) << indentWidth

	switch kind {
	case diffBitTilde:
		s.tildeMask |= bit
	case diffBitPlus:
		s.plusMask |= bit
	case diffBitMinus:
		s.minusMask |= bit
	}
}

func (s *diffSignals) isDiff() bool {
	return s.hasDiffHeader ||
		s.hasDeepDiff ||
		(s.plusMask&s.minusMask) != 0 ||
		(s.plusMask&s.tildeMask) != 0 ||
		(s.minusMask&s.tildeMask) != 0
}

type unorderedListTracker struct {
	inList         bool
	minIndent      int
	quoteKey       string
	hasQuote       bool
	outerInList    bool
	outerMinIndent int
	signals        diffSignals
	inDiffBlock    bool
	diffChecked    bool
}

func (t *unorderedListTracker) reset() {
	*t = unorderedListTracker{}
}

func (t *unorderedListTracker) resetDiff() {
	t.signals = diffSignals{}
	t.inDiffBlock = false
	t.diffChecked = false
}

func (t *unorderedListTracker) onBlankLine(rawLine string) {
	if t.signals.hasDiffHeader && strings.HasPrefix(rawLine, " ") {
		return
	}

	t.resetDiff()
}

func normalizeQuoteKey(prefix string) string {
	return strings.Trim(prefix, " \t")
}

func measureLeadingIndent(line string) (int, bool) {
	i, indentWidth := 0, 0
	hasTab := false

	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		if line[i] == '\t' {
			hasTab = true
			indentWidth += 2
		} else {
			indentWidth++
		}

		i++
	}

	return indentWidth, hasTab
}

func (t *unorderedListTracker) onEmbeddedBlock(line, blockQuoteChar string) {
	quotePrefix, content, hasQuote, _ := parseMarkdownQuotePrefix(line, blockQuoteChar)
	if !hasQuote {
		content = line
	}

	indentWidth, hasTab := measureLeadingIndent(content)

	if t.inList && hasQuote == t.hasQuote && normalizeQuoteKey(quotePrefix) == t.quoteKey && (hasTab || indentWidth > t.minIndent) {
		t.resetDiff()

		return
	}

	if !t.hasQuote && t.inList && hasQuote {
		lineIndent, lineHasTab := measureLeadingIndent(line)
		if lineHasTab || lineIndent > t.minIndent {
			t.resetDiff()

			return
		}
	}

	t.reset()
}

func isOrderedListItem(trimmed string) bool {
	digits := 0
	for digits < len(trimmed) && digits < 9 && trimmed[digits] >= '0' && trimmed[digits] <= '9' {
		digits++
	}

	if digits == 0 || digits+1 >= len(trimmed) {
		return false
	}

	if trimmed[digits] != '.' && trimmed[digits] != ')' {
		return false
	}

	if trimmed[digits+1] != ' ' && trimmed[digits+1] != '\t' {
		return false
	}

	return strings.TrimLeft(trimmed[digits+1:], " \t") != ""
}

func scanLeadingMarker(line string) (int, bool, byte, bool, bool) {
	i, indentWidth := 0, 0
	hasTab := false

	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		if line[i] == '\t' {
			hasTab = true
			indentWidth += 2
		} else {
			indentWidth++
		}

		i++
	}

	if i >= len(line) {
		return indentWidth, hasTab, 0, false, false
	}

	if isOrderedListItem(line[i:]) {
		return indentWidth, hasTab, 0, false, true
	}

	if i+1 >= len(line) || (line[i+1] != ' ' && line[i+1] != '\t') {
		return indentWidth, hasTab, 0, false, false
	}

	if strings.TrimLeft(line[i+1:], " \t") == "" {
		return indentWidth, hasTab, 0, false, false
	}

	marker := line[i]
	if marker != '-' && marker != '*' && marker != '+' {
		return indentWidth, hasTab, marker, false, false
	}

	blockBody, _ := splitTrailingActionSuffix(line)

	return indentWidth, hasTab, marker, !isHorizontalRule(blockBody), false
}

//nolint:funlen,gocyclo
func (t *unorderedListTracker) scanBlockForDiff(content string, indentWidth int, hasTab bool, marker byte, remaining, blockQuoteChar string) bool {
	signals := t.signals.clone()

	signals.record(content, indentWidth, hasTab, marker)

	if signals.isDiff() {
		return true
	}

	for remaining != "" {
		var nextLine string

		nextLine, remaining, _ = strings.Cut(remaining, "\n")
		nextLine = strings.TrimSuffix(nextLine, "\r")

		if strings.Contains(nextLine, AttachmentMarkerStart) || strings.Contains(nextLine, AttachmentMarkerEnd) {
			break
		}

		if strings.TrimSpace(nextLine) == "" {
			if !t.hasQuote && signals.hasDiffHeader && strings.HasPrefix(nextLine, " ") {
				continue
			}

			break
		}

		nextQP, nextContent, nextHasQuote, _ := parseMarkdownQuotePrefix(nextLine, blockQuoteChar)
		if !nextHasQuote {
			nextContent = nextLine
		}

		if nextHasQuote != t.hasQuote || normalizeQuoteKey(nextQP) != t.quoteKey {
			break
		}

		if strings.TrimSpace(nextContent) == "" {
			if signals.hasDiffHeader && strings.HasPrefix(nextContent, " ") {
				continue
			}

			break
		}

		if _, _, ok := parseCodeFenceOpen(strings.TrimSpace(nextContent)); ok {
			break
		}

		if startsMarkdownTable(nextContent, remaining, t.hasQuote, t.quoteKey, blockQuoteChar) {
			break
		}

		nextIndent, nextHasTab, nextMarker, _, _ := scanLeadingMarker(nextContent)

		signals.record(nextContent, nextIndent, nextHasTab, nextMarker)

		if signals.isDiff() {
			return true
		}
	}

	return false
}

func startsMarkdownTable(headerContent, remaining string, hasQuote bool, quoteKey, blockQuoteChar string) bool {
	if remaining == "" || !strings.ContainsRune(headerContent, '|') {
		return false
	}

	headerTrimmed := strings.TrimSpace(headerContent)
	if isNonTableBlock(headerTrimmed) || isHorizontalRule(headerTrimmed) {
		return false
	}

	delimLine, _, _ := strings.Cut(remaining, "\n")
	delimLine = strings.TrimSuffix(delimLine, "\r")

	dQP, dContent, dHasQuote, _ := parseMarkdownQuotePrefix(delimLine, blockQuoteChar)
	if !dHasQuote {
		dContent = delimLine
	}

	if dHasQuote != hasQuote || normalizeQuoteKey(dQP) != quoteKey {
		return false
	}

	if !strings.ContainsRune(dContent, '|') {
		return false
	}

	cells, ok := splitTableRow(headerTrimmed)
	if !ok || len(cells) > maxTableCols {
		return false
	}

	rowPart, _ := stripTableTrailingSuffix(strings.TrimSpace(dContent))
	_, isDelim := parseTableDelimiterRow(rowPart, len(cells))

	return isDelim
}

func (t *unorderedListTracker) recordActiveList(indentWidth int, hasTab bool) {
	if !t.inList {
		t.inList = true
		t.minIndent = indentWidth

		return
	}

	if !hasTab && indentWidth < t.minIndent {
		t.minIndent = indentWidth
	}
}

func (t *unorderedListTracker) syncQuoteContext(line, quotePrefix string, hasQuote bool) {
	quoteKey := normalizeQuoteKey(quotePrefix)
	if hasQuote == t.hasQuote && quoteKey == t.quoteKey {
		return
	}

	outerInList := t.outerInList
	outerMinIndent := t.outerMinIndent

	if !t.hasQuote && hasQuote && t.inList {
		lineIndent, lineHasTab := measureLeadingIndent(line)
		if lineHasTab || lineIndent > t.minIndent {
			outerInList = true
			outerMinIndent = t.minIndent
		} else {
			outerInList = false
			outerMinIndent = 0
		}
	} else if t.hasQuote && hasQuote && outerInList {
		lineIndent, lineHasTab := measureLeadingIndent(line)
		if !lineHasTab && lineIndent <= outerMinIndent {
			outerInList = false
			outerMinIndent = 0
		}
	}

	*t = unorderedListTracker{
		quoteKey:       quoteKey,
		hasQuote:       hasQuote,
		outerInList:    outerInList,
		outerMinIndent: outerMinIndent,
	}

	if !hasQuote && outerInList {
		t.inList = true
		t.minIndent = outerMinIndent
		t.outerInList = false
		t.outerMinIndent = 0
	}
}

func (t *unorderedListTracker) ensureDiffChecked(content string, indentWidth int, hasTab bool, marker byte, remaining, blockQuoteChar string) bool {
	if !t.diffChecked {
		t.inDiffBlock = t.scanBlockForDiff(content, indentWidth, hasTab, marker, remaining, blockQuoteChar)
		t.diffChecked = true
	}

	return t.inDiffBlock
}

func (t *unorderedListTracker) consumeNonListLine(content string, indentWidth int, hasTab bool, marker byte, isOrdered bool) {
	if isOrdered && (t.inList || (!hasTab && indentWidth == 0)) {
		t.recordActiveList(indentWidth, hasTab)

		return
	}

	t.signals.record(content, indentWidth, hasTab, marker)

	if t.inList && !hasTab && indentWidth <= t.minIndent {
		t.inList = false
	}
}

func (t *unorderedListTracker) checkLine(line, remaining, blockQuoteChar string) (bool, bool) {
	quotePrefix, content, hasQuote, _ := parseMarkdownQuotePrefix(line, blockQuoteChar)
	if !hasQuote {
		content = line
	}

	t.syncQuoteContext(line, quotePrefix, hasQuote)

	if strings.TrimSpace(content) == "" {
		t.onBlankLine(content)

		return false, false
	}

	indentWidth, hasTab, marker, isList, isOrdered := scanLeadingMarker(content)

	if !isList {
		inDiff := t.inDiffBlock || t.signals.hasDiffHeader
		if !inDiff {
			blockBody, _ := splitTrailingActionSuffix(content)
			if isHorizontalRule(blockBody) {
				inDiff = t.ensureDiffChecked(content, indentWidth, hasTab, marker, remaining, blockQuoteChar)
			}
		}

		t.consumeNonListLine(content, indentWidth, hasTab, marker, isOrdered)

		return false, inDiff
	}

	// Require top-level list items to start at column 0; indented items are only
	// treated as bullets when nested inside an active list.
	if !t.inList && (hasTab || indentWidth > 0) {
		return false, t.inDiffBlock
	}

	if t.ensureDiffChecked(content, indentWidth, hasTab, marker, remaining, blockQuoteChar) {
		return false, true
	}

	t.recordActiveList(indentWidth, hasTab)

	return true, false
}

const (
	maxTableCols     = 64
	maxTableRows     = 500
	maxTableRowWidth = 4096
)

type tableParser struct {
	hasPending    bool
	pendingLine   string
	rawHeaderLine string
	rawLines      []string
	active        bool
	header        []string
	aligns        []tableAlign
	body          [][]string
	prefix        string
	quoted        bool
}

func (p *tableParser) flushRaw(emitLine func(string)) {
	rawLines := p.rawLines
	*p = tableParser{}

	for _, rawLine := range rawLines {
		emitLine(rawLine)
	}
}

func (p *tableParser) flush(opts ProcessMessageOpts, emitLine func(string), yield func(string)) bool {
	if p.hasPending {
		line := p.pendingLine
		*p = tableParser{}

		emitLine(line)

		return false
	}

	if !p.active {
		return false
	}

	header, aligns, body, prefix, rawLines := p.header, p.aligns, p.body, p.prefix, p.rawLines
	*p = tableParser{}

	if !formatTable(header, aligns, body, prefix, opts, yield) {
		for _, rawLine := range rawLines {
			emitLine(rawLine)
		}

		return false
	}

	return true
}

func (p *tableParser) tryStart(line string, opts ProcessMessageOpts) bool {
	if opts.DisableMarkdown || !strings.ContainsRune(line, '|') {
		return false
	}

	prefix, content, quoted := extractTableLine(line, opts)
	if isNonTableBlock(content) || isHorizontalRule(content) {
		return false
	}

	cells, ok := splitTableRow(content)
	if !ok || len(cells) > maxTableCols {
		return false
	}

	p.hasPending = true
	p.pendingLine = line
	p.rawHeaderLine = line
	p.rawLines = []string{line}
	p.header = cells
	p.prefix = prefix
	p.quoted = quoted

	return true
}

func (p *tableParser) consumeBodyRow(line, rowPart, suffix string, emitLine func(string), flushTable func() bool) bool {
	cells, ok := splitTableRow(rowPart)
	if !ok {
		flushTable()

		return false
	}

	if len(cells) > maxTableCols || len(p.body) >= maxTableRows {
		p.flushRaw(emitLine)

		return false
	}

	p.body = append(p.body, cells)
	p.rawLines = append(p.rawLines, line)

	if suffix != "" {
		if flushTable() {
			emitLine(suffix)
		}
	}

	return true
}

func (p *tableParser) consume(line, trimmed string, opts ProcessMessageOpts, emitLine func(string), flushTable func() bool, flushEmpty func()) bool {
	if !p.hasPending && !p.active {
		return false
	}

	if trimmed == "" {
		flushTable()

		return false
	}

	tPrefix, tContent, tQuoted := extractTableLine(line, opts)
	if (tQuoted != p.quoted || (tQuoted && tPrefix != p.prefix)) &&
		!p.tryUpgradePipeQuotedHeader(tQuoted, tPrefix, opts) {
		flushTable()

		return false
	}

	rowPart, suffix := stripTableTrailingSuffix(tContent)

	if p.hasPending {
		aligns, ok := parseTableDelimiterRow(rowPart, len(p.header))
		if !ok {
			flushTable()

			return false
		}

		flushEmpty()

		p.hasPending = false
		p.pendingLine = ""
		p.active = true
		p.aligns = aligns
		p.rawLines = append(p.rawLines, line)

		if suffix != "" {
			if flushTable() {
				emitLine(suffix)
			}
		}

		return true
	}

	if !isNonTableBlock(tContent) {
		return p.consumeBodyRow(line, rowPart, suffix, emitLine, flushTable)
	}

	flushTable()

	return false
}

func (p *tableParser) tryUpgradePipeQuotedHeader(tQuoted bool, tPrefix string, opts ProcessMessageOpts) bool {
	if !p.hasPending || p.quoted || !tQuoted || opts.BlockquoteChar != "|" {
		return false
	}

	qPrefix, qCells, ok := reparsePipeQuotedHeader(p.pendingLine, opts)
	if !ok || qPrefix != tPrefix {
		return false
	}

	p.quoted = true
	p.prefix = qPrefix
	p.header = qCells

	return true
}

// reparsePipeQuotedHeader handles the case where BlockquoteChar is "|" and a caller
// pre-replaced line 1's leading '>' with '|' (e.g. "| | A | B |" or "| > | A | B |"),
// confirmed as a blockquote when line 2 starts with '>'.
func reparsePipeQuotedHeader(line string, opts ProcessMessageOpts) (string, []string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "|") {
		return "", nil, false
	}

	rest := strings.TrimPrefix(trimmed[1:], " ")

	prefix := "|"

	if strings.HasPrefix(strings.TrimLeft(rest, " \t"), BlockQuoteCharDefault) {
		if innerQP, innerRest, ok := splitQuotePrefix(rest, opts.BlockquoteChar, opts.InlineCodeChar); ok {
			prefix += innerQP
			rest = innerRest
		}
	}

	content := strings.TrimSpace(rest)
	if isNonTableBlock(content) || isHorizontalRule(content) {
		return "", nil, false
	}

	cells, ok := splitTableRow(content)
	if !ok || len(cells) > maxTableCols {
		return "", nil, false
	}

	return prefix, cells, true
}

// extractTableLine splits a candidate table row into its leading prefix (blockquote or indent)
// and table content, without misinterpreting leading table pipes when BlockquoteChar is "|".
func extractTableLine(line string, opts ProcessMessageOpts) (string, string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" {
		return "", "", false
	}

	isQuote := strings.HasPrefix(trimmed, BlockQuoteCharDefault) ||
		(opts.BlockquoteChar != "" && opts.BlockquoteChar != BlockQuoteCharDefault &&
			opts.BlockquoteChar != "|" && strings.HasPrefix(trimmed, opts.BlockquoteChar))

	if isQuote {
		if qp, qrest, ok := splitQuotePrefix(line, opts.BlockquoteChar, opts.InlineCodeChar); ok {
			return qp, strings.TrimSpace(qrest), true
		}
	}

	return line[:len(line)-len(trimmed)], strings.TrimSpace(trimmed), false
}

func stripTableTrailingSuffix(line string) (string, string) {
	lastPipe := strings.LastIndexByte(line, '|')
	if lastPipe < 0 {
		return line, ""
	}

	// Only strip trailing suffixes when the row has an outer closing pipe.
	if !strings.HasPrefix(strings.TrimSpace(line), "|") {
		return line, ""
	}

	after := strings.TrimSpace(line[lastPipe+1:])
	if after == "" {
		return line, ""
	}

	if isTableTrailingSuffix(after) {
		return line[:lastPipe+1], after
	}

	return line, ""
}

func isTableTrailingSuffix(after string) bool {
	rest := after
	matched := false

	for strings.HasSuffix(rest, ")\x1d") {
		idx := strings.LastIndex(rest, "\x1d(")
		if idx < 0 {
			break
		}

		rest = strings.TrimSpace(rest[:idx])
		matched = true
	}

	if rest == "" {
		return matched
	}

	trimmed := strings.TrimSuffix(rest, ReplyContextEndMarker)
	trimmed = strings.TrimSuffix(trimmed, "\x03")

	return hasReplyContextPrefix(rest) && strings.HasSuffix(trimmed, ")")
}

// splitTableRow splits a GFM pipe table row into trimmed cells, respecting
// escaped pipes (\|) and inline code spans (`...`).
//
//nolint:funlen,gocyclo
func splitTableRow(line string) ([]string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.ContainsRune(trimmed, '|') {
		return nil, false
	}

	var (
		cells     []string
		cell      strings.Builder
		pipeCount int
	)

	endedOnPipe := false

	for i := 0; i < len(trimmed); {
		endedOnPipe = false

		switch trimmed[i] {
		case '`':
			_, nextIdx, ok := parseCodeSpan(trimmed, i)

			span := trimmed[i:nextIdx]
			if ok {
				span = strings.ReplaceAll(span, `\|`, "|")
			}

			cell.WriteString(span)

			i = nextIdx
		case '\\':
			if i+1 < len(trimmed) && (trimmed[i+1] == '|' || trimmed[i+1] == '\\' || trimmed[i+1] == '`') {
				cell.WriteString(trimmed[i : i+2])

				i += 2

				continue
			}

			cell.WriteByte(trimmed[i])

			i++
		case '|':
			cells = append(cells, strings.TrimSpace(cell.String()))
			cell.Reset()

			pipeCount++
			endedOnPipe = true
			i++
		default:
			cell.WriteByte(trimmed[i])

			i++
		}
	}

	if pipeCount == 0 {
		return nil, false
	}

	cells = append(cells, strings.TrimSpace(cell.String()))

	if trimmed[0] == '|' && cells[0] == "" {
		cells = cells[1:]
	}

	if endedOnPipe && len(cells) > 0 && cells[len(cells)-1] == "" {
		cells = cells[:len(cells)-1]
	}

	return cells, len(cells) > 0
}

func parseTableDelimiterRow(line string, expectedCols int) ([]tableAlign, bool) {
	cells, ok := splitTableRow(line)
	if !ok || len(cells) != expectedCols {
		return nil, false
	}

	aligns := make([]tableAlign, len(cells))

	for i, c := range cells {
		leftColon := strings.HasPrefix(c, ":")
		c = strings.TrimPrefix(c, ":")
		rightColon := strings.HasSuffix(c, ":")
		c = strings.TrimSuffix(c, ":")

		if c == "" || strings.Trim(c, "-") != "" {
			return nil, false
		}

		switch {
		case leftColon && rightColon:
			aligns[i] = tableAlignCenter
		case rightColon:
			aligns[i] = tableAlignRight
		}
	}

	return aligns, true
}

func ircDisplayWidth(s string) int {
	hasColor := strings.IndexByte(s, '\x03') >= 0
	hasHex := strings.IndexByte(s, '\x04') >= 0

	if !hasColor && !hasHex {
		return StringWidth(s)
	}

	width := 0
	start := 0

	for i := 0; i < len(s); {
		switch s[i] {
		case '\x03':
			if i > start {
				width += StringWidth(s[start:i])
			}

			i = skipIRCColorDigits(s, i+1)
			start = i
		case '\x04':
			if i > start {
				width += StringWidth(s[start:i])
			}

			i = skipIRCHexDigits(s, i+1)
			start = i
		default:
			i++
		}
	}

	if start < len(s) {
		width += StringWidth(s[start:])
	}

	return width
}

func formatTableRowCells(row []string, numCols int, colWidths []int, opts ProcessMessageOpts, bold bool) ([]string, []int) {
	fmtCells := make([]string, numCols)
	widths := make([]int, numCols)

	for c := range min(len(row), numCols) {
		if row[c] == "" {
			continue
		}

		cell := formatInlineMarkdownWithEmoji(row[c], opts.InlineCodeChar, opts.LinkText, opts.LinkURL, bold, opts.Unicode, opts.DisableEmoji, opts.CustomEmoji)

		fmtCells[c] = cell
		widths[c] = ircDisplayWidth(cell)
		colWidths[c] = max(colWidths[c], widths[c])
	}

	return fmtCells, widths
}

const (
	repeatSpaces32 = "                                "
	repeatDash32   = "--------------------------------"
	repeatEq32     = "================================"
	repeatBoxH32   = "────────────────────────────────"
	repeatBoxEq32  = "════════════════════════════════"
)

func writeRepeat(b *strings.Builder, s string, count int) {
	if count <= 0 {
		return
	}

	var chunk string

	switch s {
	case " ":
		chunk = repeatSpaces32
	case "-":
		chunk = repeatDash32
	case "=":
		chunk = repeatEq32
	case "─":
		chunk = repeatBoxH32
	case "═":
		chunk = repeatBoxEq32
	}

	if chunk != "" {
		unit := len(s)

		for count > 0 {
			n := min(count, 32)
			b.WriteString(chunk[:n*unit])
			count -= n
		}

		return
	}

	for range count {
		b.WriteString(s)
	}
}

func buildTableBorder(prefix string, colWidths []int, left, horiz, mid, right string) string {
	totalCols := 0
	for _, w := range colWidths {
		totalCols += w + 2
	}

	var b strings.Builder
	b.Grow(len(prefix) + len(left) + len(right) + max(0, len(colWidths)-1)*len(mid) + totalCols*len(horiz))
	b.WriteString(prefix)
	b.WriteString(left)

	for c, w := range colWidths {
		if c > 0 {
			b.WriteString(mid)
		}

		writeRepeat(&b, horiz, w+2)
	}

	b.WriteString(right)

	return b.String()
}

func buildTableRow(prefix string, cells []string, widths, colWidths []int, aligns []tableAlign, vert string) string {
	est := len(prefix) + (len(cells)+1)*len(vert)
	for c, cell := range cells {
		est += len(cell) + 2 + max(0, colWidths[c]-widths[c])
	}

	var b strings.Builder
	b.Grow(est)
	b.WriteString(prefix)
	b.WriteString(vert)

	for c, cell := range cells {
		pad := colWidths[c] - widths[c]
		leftPad, rightPad := 0, pad

		switch aligns[c] {
		case tableAlignRight:
			leftPad, rightPad = pad, 0
		case tableAlignCenter:
			leftPad = pad / 2
			rightPad = pad - leftPad
		}

		b.WriteByte(' ')
		writeRepeat(&b, " ", leftPad)
		b.WriteString(cell)
		writeRepeat(&b, " ", rightPad)
		b.WriteByte(' ')
		b.WriteString(vert)
	}

	return b.String()
}

// formatTable renders a GFM table using Unicode box-drawing characters (or ASCII when
// opts.Unicode is false) and visual-width-aware column padding/alignment.
// It returns false without yielding when the table exceeds safety bounds so callers
// can fall back to emitting raw lines without large padding allocations.
func formatTable(header []string, aligns []tableAlign, body [][]string, prefix string, opts ProcessMessageOpts, yield func(string)) bool {
	numCols := len(header)
	for _, row := range body {
		numCols = max(numCols, len(row))
	}

	if numCols == 0 || numCols > maxTableCols || len(body) > maxTableRows {
		return false
	}

	for len(aligns) < numCols {
		aligns = append(aligns, tableAlignLeft)
	}

	colWidths := make([]int, numCols)
	for i := range colWidths {
		colWidths[i] = 1
	}

	fmtHeader, hdrWidths := formatTableRowCells(header, numCols, colWidths, opts, true)

	fmtBody := make([][]string, len(body))
	bodyWidths := make([][]int, len(body))

	for r, row := range body {
		fmtBody[r], bodyWidths[r] = formatTableRowCells(row, numCols, colWidths, opts, false)
	}

	totalWidth := 1
	for _, w := range colWidths {
		totalWidth += w + 3
		if totalWidth > maxTableRowWidth {
			return false
		}
	}

	box := &tableBoxASCII
	if opts.Unicode {
		box = &tableBoxUnicode
	}

	yield(buildTableBorder(prefix, colWidths, box.topLeft, box.horiz, box.topMid, box.topRight))
	yield(buildTableRow(prefix, fmtHeader, hdrWidths, colWidths, aligns, box.vert))

	if len(fmtBody) > 0 {
		yield(buildTableBorder(prefix, colWidths, box.midLeft, box.horiz, box.midMid, box.midRight))

		for r := range fmtBody {
			yield(buildTableRow(prefix, fmtBody[r], bodyWidths[r], colWidths, aligns, box.vert))
		}
	}

	yield(buildTableBorder(prefix, colWidths, box.botLeft, box.horiz, box.botMid, box.botRight))

	return true
}

// lexerAliases maps code fence language tags used by Mattermost, Microsoft Teams,
// highlight.js (Matrix / Rocket.Chat), and common Markdown conventions to their
// corresponding Chroma v2 lexer names. Tags with no close Chroma lexer (e.g.
// gcode, nohighlight, none) are intentionally omitted so they fall through as unknown.
//
//nolint:goconst
var lexerAliases = map[string]string{
	// Mattermost tags missing from Chroma v2
	"coffescript": "coffeescript",
	"delphi":      "objectpascal",
	"dlang":       "d",
	"gnumake":     "make",
	"less":        "scss",
	"mustache":    "handlebars",
	"objective_c": "objective-c",
	"pascal":      "objectpascal",
	"pgsql":       "postgresql",
	"vbscript":    "vbnet",
	"visualbasic": "vbnet",

	// Teams, highlight.js (Matrix / Rocket.Chat), and common Markdown fence tags
	"conf":         "ini",
	"dos":          "bat",
	"dotenv":       "bash",
	"env":          "bash",
	"json5":        "javascript",
	"jsonc":        "javascript",
	"sh-session":   "bash-session",
	"shellsession": "bash-session",
	"sqlite":       "sql",
	"sqlite3":      "sql",
	"terminal":     "bash-session",
}

type delimiterLexerIndex struct {
	names  map[string]struct{}
	maxLen int
}

// getDelimiterChromaLexers caches lowercased registered Chroma lexer names and
// aliases that contain metadata delimiters (e.g. "common lisp", "go template",
// "1s:enterprise") so normalizeLexer can preserve exact registered names in
// O(1) without triggering Chroma's filename glob scan on fence metadata.
var getDelimiterChromaLexers = sync.OnceValue(func() delimiterLexerIndex {
	m := make(map[string]struct{})
	maxLen := 0

	for _, name := range lexers.Names(true) {
		if strings.ContainsAny(name, " \t\r\n{:,") {
			lower := strings.ToLower(name)
			m[lower] = struct{}{}
			maxLen = max(maxLen, len(lower))
		}
	}

	return delimiterLexerIndex{names: m, maxLen: maxLen}
})

func normalizeLexer(info string) string {
	const metaDelims = " \t\r\n{:,"

	info = strings.TrimSpace(info)
	if info == "" {
		return ""
	}

	if len(info) >= len("language-") && strings.EqualFold(info[:len("language-")], "language-") {
		info = info[len("language-"):]
	} else if len(info) >= len("lang-") && strings.EqualFold(info[:len("lang-")], "lang-") {
		info = info[len("lang-"):]
	}

	idx := strings.IndexAny(info, metaDelims)
	if idx < 0 {
		return info
	}

	delimiterLexers := getDelimiterChromaLexers()
	if len(info) <= delimiterLexers.maxLen {
		if _, ok := delimiterLexers.names[strings.ToLower(info)]; ok {
			return info
		}
	}

	// Preserve the longest registered multiword/delimiter Chroma name
	// followed by a metadata delimiter (e.g. "Go Template{1,3}",
	// `Common Lisp title="example.lisp"`), bounded by maxLen so long
	// fence info lines stay O(1).
	for i := min(len(info)-1, delimiterLexers.maxLen); i > idx; i-- {
		if strings.IndexByte(metaDelims, info[i]) < 0 {
			continue
		}

		if _, ok := delimiterLexers.names[strings.ToLower(info[:i])]; ok {
			return info[:i]
		}
	}

	return info[:idx]
}

type chromaLexerIndex struct {
	byName  map[string]chroma.Lexer
	byAlias map[string]chroma.Lexer
}

type chromaFallbackEntry struct {
	name  string
	lexer chroma.Lexer
	ok    bool
}

const (
	maxChromaFallbackCache    = 512
	maxChromaFallbackLexerLen = 64
)

var (
	getChromaLexerIndex = sync.OnceValue(func() *chromaLexerIndex {
		reg := lexers.GlobalLexerRegistry.Lexers
		idx := &chromaLexerIndex{
			byName:  make(map[string]chroma.Lexer, len(reg)*2),
			byAlias: make(map[string]chroma.Lexer, len(reg)*4),
		}

		for _, l := range reg {
			cfg := l.Config()
			coalesced := chroma.Coalesce(l)

			idx.byName[cfg.Name] = coalesced
			idx.byName[strings.ToLower(cfg.Name)] = coalesced

			for _, alias := range cfg.Aliases {
				idx.byAlias[alias] = coalesced
				idx.byAlias[strings.ToLower(alias)] = coalesced
			}
		}

		return idx
	})

	chromaFallbackMu    sync.RWMutex
	chromaFallbackCache = make(map[string]chromaFallbackEntry)
	chromaFallbackRing  [maxChromaFallbackCache]string
	chromaFallbackNext  int
)

func (idx *chromaLexerIndex) lookupDirect(name, lower string) chroma.Lexer {
	if l := idx.byName[name]; l != nil {
		return l
	}

	if l := idx.byAlias[name]; l != nil {
		return l
	}

	if lower != name {
		if l := idx.byName[lower]; l != nil {
			return l
		}

		if l := idx.byAlias[lower]; l != nil {
			return l
		}
	}

	return nil
}

func lookupChromaLexer(lexer string) (string, chroma.Lexer, bool) {
	if lexer == "" {
		return "", nil, false
	}

	idx := getChromaLexerIndex()
	lower := strings.ToLower(lexer)

	// Check explicit aliases before lexers.Get so tags like "jsonc", "json5",
	// "env", and "sh-session" resolve deterministically (and in O(1)) instead of
	// falling into Chroma's case-sensitive filename glob scan.
	if alias, ok := lexerAliases[lower]; ok {
		if l := idx.lookupDirect(alias, strings.ToLower(alias)); l != nil {
			return alias, l, true
		}

		if l := lexers.Get(alias); l != nil {
			return alias, chroma.Coalesce(l), true
		}

		return alias, nil, false
	}

	if l := idx.lookupDirect(lexer, lower); l != nil {
		return lexer, l, true
	}

	if len(lexer) > maxChromaFallbackLexerLen {
		return lexer, nil, false
	}

	chromaFallbackMu.RLock()

	cached, exists := chromaFallbackCache[lexer]

	chromaFallbackMu.RUnlock()

	if exists {
		return cached.name, cached.lexer, cached.ok
	}

	key := strings.Clone(lexer)
	entry := chromaFallbackEntry{name: key}

	if l := lexers.Get(key); l != nil {
		entry.lexer = chroma.Coalesce(l)
		entry.ok = true
	} else if lower != key {
		// Retry lowercased for case-sensitive extension fallbacks like "YML" or "CMD".
		lowerKey := strings.Clone(lower)
		if l := lexers.Get(lowerKey); l != nil {
			entry.name = lowerKey
			entry.lexer = chroma.Coalesce(l)
			entry.ok = true
		}
	}

	storeChromaFallbackCache(key, entry)

	return entry.name, entry.lexer, entry.ok
}

func storeChromaFallbackCache(key string, entry chromaFallbackEntry) {
	chromaFallbackMu.Lock()
	if _, already := chromaFallbackCache[key]; !already {
		if old := chromaFallbackRing[chromaFallbackNext]; old != "" {
			delete(chromaFallbackCache, old)
		}

		chromaFallbackRing[chromaFallbackNext] = key
		chromaFallbackNext = (chromaFallbackNext + 1) % maxChromaFallbackCache
		chromaFallbackCache[key] = entry
	}
	chromaFallbackMu.Unlock()
}

func resolveChromaLexer(lexer string) (string, bool) {
	name, _, ok := lookupChromaLexer(lexer)

	return name, ok
}

func isASCIIGridTableLexer(lexer string) bool {
	lexer = normalizeLexer(lexer)

	return isASCIIGridTableLexerWithLookup(lexer, func() (chroma.Lexer, bool) {
		_, l, ok := lookupChromaLexer(lexer)

		return l, ok
	})
}

func isASCIIGridTableLexerWithLookup(normLexer string, loadLexer func() (chroma.Lexer, bool)) bool {
	switch strings.ToLower(normLexer) {
	case "", "text", "txt", "plain", "plaintext", "no-highlight",
		"console", "bash-session", "shell-session", "sh-session", "shellsession", "terminal",
		"shell", "sh", "bash", "zsh", "ksh", "fish",
		"dos", "bat", "batch", "cmd", "powershell", "posh", "pwsh", "ps1",
		"sql", "mysql", "mariadb", "pgsql", "postgres", "postgresql", "plpgsql", "tsql", "t-sql", "sqlite", "sqlite3":
		return true
	default:
		_, ok := loadLexer()

		return !ok
	}
}

func parseASCIIGridBorder(line string) (string, []int, byte, bool) {
	trimmed := strings.TrimRight(line, " \t\r")
	body := strings.TrimLeft(trimmed, " \t")

	if len(body) < 3 || body[0] != '+' || body[len(body)-1] != '+' {
		return "", nil, 0, false
	}

	var fill byte

	cols := []int{0}
	segLen := 0

	for i := 1; i < len(body); i++ {
		switch c := body[i]; c {
		case '+':
			if segLen == 0 {
				return "", nil, 0, false
			}

			cols = append(cols, i)
			segLen = 0
		case '-', '=':
			if fill != 0 && c != fill {
				return "", nil, 0, false
			}

			fill = c
			segLen++
		default:
			return "", nil, 0, false
		}
	}

	if len(cols) < 2 || fill == 0 {
		return "", nil, 0, false
	}

	return trimmed[:len(trimmed)-len(body)], cols, fill, true
}

func matchASCIIGridRow(line, indent string, cols []int) (string, []int, bool) {
	trimmed := strings.TrimRight(line, " \t\r")
	if !strings.HasPrefix(trimmed, indent) {
		return "", nil, false
	}

	body := trimmed[len(indent):]
	if len(body) < 2 || body[0] != '|' || body[len(body)-1] != '|' {
		return "", nil, false
	}

	seps := make([]int, 0, len(cols))
	seps = append(seps, 0)
	col, ci, segStart := 1, 1, 1

	for segStart < len(body) {
		rel := strings.IndexByte(body[segStart:], '|')
		if rel < 0 {
			break
		}

		pos := segStart + rel
		col += StringWidth(body[segStart:pos])

		if ci < len(cols) && col == cols[ci] {
			seps = append(seps, pos)
			ci++
		} else if ci < len(cols) && col > cols[ci] {
			return "", nil, false
		}

		col++
		segStart = pos + 1
	}

	if ci != len(cols) || col-1 != cols[len(cols)-1] || seps[len(seps)-1] != len(body)-1 {
		return "", nil, false
	}

	return body, seps, true
}

func renderASCIIGridBorder(prefix, indent string, cols []int, left, horiz, mid, right string) string {
	var b strings.Builder
	b.Grow(len(prefix) + len(indent) + cols[len(cols)-1]*3 + 4)
	b.WriteString(prefix)
	b.WriteString(indent)
	b.WriteString(left)

	for i := 1; i < len(cols); i++ {
		if i > 1 {
			b.WriteString(mid)
		}

		writeRepeat(&b, horiz, cols[i]-cols[i-1]-1)
	}

	b.WriteString(right)

	return b.String()
}

func renderASCIIGridRow(prefix, indent, body string, seps []int, bold bool) string {
	var b strings.Builder
	b.Grow(len(prefix) + len(indent) + len(body) + len(seps)*4)
	b.WriteString(prefix)
	b.WriteString(indent)

	for i := range len(seps) - 1 {
		b.WriteString("│")

		cell := body[seps[i]+1 : seps[i+1]]
		if !bold {
			b.WriteString(cell)

			continue
		}

		trimmedLeft := strings.TrimLeft(cell, " \t")
		content := strings.TrimRight(trimmedLeft, " \t")

		if content == "" {
			b.WriteString(cell)

			continue
		}

		lead := len(cell) - len(trimmedLeft)
		b.WriteString(cell[:lead])
		b.WriteByte('\x02')
		b.WriteString(content)
		b.WriteByte('\x02')
		b.WriteString(cell[lead+len(content):])
	}

	b.WriteString("│")

	return b.String()
}

func writeASCIIGridFill(b *strings.Builder, fill string) {
	for i := range len(fill) {
		if fill[i] == '=' {
			b.WriteString("═")
		} else {
			b.WriteString("─")
		}
	}
}

func writeASCIIGridTitledSegment(b *strings.Builder, seg string) {
	lead := 0

	for lead < len(seg) && (seg[lead] == '-' || seg[lead] == '=') {
		lead++
	}

	trail := len(seg)

	for trail > lead && (seg[trail-1] == '-' || seg[trail-1] == '=') {
		trail--
	}

	writeASCIIGridFill(b, seg[:lead])
	b.WriteString(seg[lead:trail])
	writeASCIIGridFill(b, seg[trail:])
}

func isASCIIGridBorderFill(b byte) bool {
	return b == '-' || b == '='
}

func isASCIIGridJunction(body string, pos int) bool {
	if pos == 0 || pos == len(body)-1 {
		return true
	}

	prev, next := body[pos-1], body[pos+1]
	prevFill, nextFill := isASCIIGridBorderFill(prev), isASCIIGridBorderFill(next)

	return (prevFill || nextFill) &&
		(prevFill || prev == ' ') &&
		(nextFill || next == ' ')
}

func matchASCIIGridTitledBorder(indent, line string, cols []int) (string, []int, bool) {
	trimmed := strings.TrimRight(line, " \t\r")
	if !strings.HasPrefix(trimmed, indent) {
		return "", nil, false
	}

	body := trimmed[len(indent):]
	if len(body) < 3 || body[0] != '+' || body[len(body)-1] != '+' {
		return "", nil, false
	}

	seps := make([]int, 0, len(cols))
	seps = append(seps, 0)
	col, ci, segStart := 1, 1, 1

	for segStart < len(body) {
		rel := strings.IndexByte(body[segStart:], '+')
		if rel < 0 {
			break
		}

		pos := segStart + rel
		col += StringWidth(body[segStart:pos])

		for ci < len(cols) && cols[ci] < col {
			ci++
		}

		if ci < len(cols) && col == cols[ci] && isASCIIGridJunction(body, pos) {
			seps = append(seps, pos)
			ci++
		}

		col++
		segStart = pos + 1
	}

	if col-1 != cols[len(cols)-1] || seps[len(seps)-1] != len(body)-1 {
		return "", nil, false
	}

	return body, seps, true
}

func renderASCIIGridTitledBorder(prefix, indent, line string, cols []int) (string, bool) {
	body, seps, ok := matchASCIIGridTitledBorder(indent, line, cols)
	if !ok {
		return "", false
	}

	var b strings.Builder
	b.Grow(len(prefix) + len(indent) + len(body)*3)
	b.WriteString(prefix)
	b.WriteString(indent)
	b.WriteString("┌")

	for i := range len(seps) - 1 {
		if i > 0 {
			b.WriteString("┬")
		}

		writeASCIIGridTitledSegment(&b, body[seps[i]+1:seps[i+1]])
	}

	b.WriteString("┐")

	return b.String(), true
}

// emitASCIIGridTables scans a code block for ASCII grid tables (+---+---+ / |...|),
// emitting matched tables as Unicode box-drawing rows (with bold headers) via yield
// and passing surrounding non-table segments to emitPlain.
//
//nolint:funlen,gocyclo,gocognit
func emitASCIIGridTables(text, prefix string, emitPlain, yield func(string)) bool {
	if !strings.Contains(text, "+-") && !strings.Contains(text, "+=") {
		return false
	}

	type gridRow struct {
		isBorder bool
		fill     byte
		body     string
		seps     []int
		rendered string
	}

	lines := strings.Split(text, "\n")
	plainFrom := 0
	found := false

	for i := 0; i < len(lines); {
		indent, cols, topFill, ok := parseASCIIGridBorder(lines[i])
		if !ok {
			i++

			continue
		}

		start := i
		rows := []gridRow{{isBorder: true, fill: topFill}}
		lastBorder := -1
		seenData, hasData := false, false

		if i >= plainFrom+2 {
			if hdrBody, hdrSeps, ok := matchASCIIGridRow(lines[i-1], indent, cols); ok {
				if titledBorder, ok := renderASCIIGridTitledBorder(prefix, indent, lines[i-2], cols); ok {
					start = i - 2
					rows = []gridRow{
						{isBorder: true, rendered: titledBorder},
						{body: hdrBody, seps: hdrSeps},
						{isBorder: true, fill: topFill},
					}
					lastBorder = i
					seenData, hasData = true, true
				}
			}
		}

		end := i + 1

		for j := i + 1; j < len(lines); j++ {
			if bIndent, bCols, bFill, ok := parseASCIIGridBorder(lines[j]); ok && bIndent == indent && slices.Equal(bCols, cols) {
				rows = append(rows, gridRow{isBorder: true, fill: bFill})
				lastBorder = j
				hasData = seenData
				end = j + 1
			} else if body, seps, ok := matchASCIIGridRow(lines[j], indent, cols); ok {
				rows = append(rows, gridRow{body: body, seps: seps})
				seenData = true
				end = j + 1
			} else {
				break
			}
		}

		if lastBorder <= start || !hasData {
			i = end

			continue
		}

		if start > plainFrom {
			emitPlainLines(lines[plainFrom:start], prefix, emitPlain, yield)
		}

		rows = rows[:lastBorder-start+1]
		hasHeader := len(rows) > 3 && !rows[1].isBorder && rows[2].isBorder

		for k, r := range rows {
			switch {
			case r.rendered != "":
				yield(r.rendered)
			case !r.isBorder:
				yield(renderASCIIGridRow(prefix, indent, r.body, r.seps, hasHeader && k == 1))
			case k == 0:
				yield(renderASCIIGridBorder(prefix, indent, cols, "┌", "─", "┬", "┐"))
			case k == len(rows)-1:
				yield(renderASCIIGridBorder(prefix, indent, cols, "└", "─", "┴", "┘"))
			case r.fill == '=':
				yield(renderASCIIGridBorder(prefix, indent, cols, "╞", "═", "╪", "╡"))
			default:
				yield(renderASCIIGridBorder(prefix, indent, cols, "├", "─", "┼", "┤"))
			}
		}

		found = true
		i = lastBorder + 1
		plainFrom = i
	}

	if !found {
		return false
	}

	if plainFrom < len(lines) {
		emitPlain(strings.Join(lines[plainFrom:], "\n"))
	}

	return true
}

func emitPlainLines(segLines []string, prefix string, emitPlain, yield func(string)) {
	nonEmptyEnd := len(segLines)
	for nonEmptyEnd > 0 && strings.TrimSuffix(segLines[nonEmptyEnd-1], "\r") == "" {
		nonEmptyEnd--
	}

	if nonEmptyEnd > 0 {
		emitPlain(strings.Join(segLines[:nonEmptyEnd], "\n"))
	}

	for range len(segLines) - nonEmptyEnd {
		yield(prefix)
	}
}

// WrapMessage soft-wraps msg into lines of at most maxLen bytes, breaking
// only at spaces/newlines. Words longer than maxLen are left unbroken and
// overflow their line rather than being split unless hardLineSplit is enabled.
//
//nolint:funlen,gocyclo,gocognit
func WrapMessage(msg string, maxLen int, hardLineSplit ...bool) string {
	if maxLen <= 0 || len(msg) <= maxLen {
		return msg
	}

	enableHardLineSplit := len(hardLineSplit) > 0 && hardLineSplit[0]

	var (
		b           strings.Builder
		initialized bool
		lastWrite   int
	)

	linePrefix := ""
	prefixEnd := 0
	lineStart := 0
	lineLen := 0
	wordsOnLine := 0
	spaceStart, spaceLen := 0, 0

	i := 0
	for i < len(msg) {
		switch msg[i] {
		case ' ', '\t':
			spaceStart = i
			for i < len(msg) && (msg[i] == ' ' || msg[i] == '\t') {
				i++
			}

			spaceLen = i - spaceStart

		case '\n':
			if initialized {
				b.WriteString(msg[lastWrite : i+1])
				lastWrite = i + 1
			}

			lineLen, spaceLen = 0, 0
			wordsOnLine = 0
			linePrefix = ""
			prefixEnd = 0
			lineStart = i + 1
			i++

		default:
			if lineLen == 0 {
				linePrefix, prefixEnd = getWrapPrefix(msg[i:])
				prefixEnd += i

				if enableHardLineSplit && shouldDropHardSplitPrefix(linePrefix, msg[i:], maxLen) {
					linePrefix = ""
				}
			}

			start := i
			for i < len(msg) && msg[i] != ' ' && msg[i] != '\t' && msg[i] != '\n' {
				i++
			}

			wordLen := i - start
			isContentWord := start >= prefixEnd

			// If this word pushes us over the limit, inject a newline (only if content is already on the line)
			if wordsOnLine > 0 && lineLen+spaceLen+wordLen > maxLen { //nolint:nestif
				if !initialized {
					b.Grow(len(msg) + (len(msg)/maxLen)*2)

					initialized = true
				}

				// Write everything from our last position up to the spaces we are splitting on
				b.WriteString(msg[lastWrite:spaceStart])
				b.WriteByte('\n') // Inject the wrap

				if linePrefix != "" {
					b.WriteString(linePrefix)
				}

				// Skip over the spaces we just wrapped on
				lastWrite = spaceStart + spaceLen

				lineLen = wordLen + len(linePrefix)
				spaceLen = 0

				if isContentWord {
					wordsOnLine = 1
				} else {
					wordsOnLine = 0
				}
			} else {
				lineLen += spaceLen + wordLen
				spaceLen = 0

				if isContentWord {
					wordsOnLine++
				}
			}

			if enableHardLineSplit && lineLen > maxLen {
				if !initialized {
					b.Grow(len(msg) + (len(msg)/maxLen)*2)
					b.WriteString(msg[lastWrite:lineStart])
					lastWrite = lineStart
					initialized = true
				}

				lastWrite, lineLen, wordsOnLine = hardSplitWrapWord(&b, msg, lastWrite, lineStart, i, maxLen, lineLen, wordsOnLine, linePrefix)
			}
		}
	}

	// Fast path: no wraps were ever required, return original string
	if !initialized {
		return msg
	}

	// Flush whatever remains of the string
	b.WriteString(msg[lastWrite:])

	return b.String()
}

func shouldDropHardSplitPrefix(linePrefix, msg string, maxLen int) bool {
	if linePrefix == "" {
		return false
	}

	if len(linePrefix) >= maxLen {
		return true
	}

	if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
		msg = msg[:nl]
	}

	const (
		maxHardSplitHexTokenBytes  = 21 // \x1a + \x04RRGGBB,RRGGBB + \x02\x02 + 4-byte UTF-8 rune
		maxHardSplitMIRCTokenBytes = 13 // \x1a + \x03NN,MM + \x02\x02 + 4-byte UTF-8 rune
		maxHardSplitRuneBytes      = 4  // 4-byte UTF-8 rune
	)

	switch {
	case strings.IndexByte(msg, '\x04') >= 0:
		return len(linePrefix) > min(maxLen/2, maxLen-maxHardSplitHexTokenBytes)
	case strings.IndexByte(msg, '\x03') >= 0:
		return len(linePrefix) > min(maxLen/2, maxLen-maxHardSplitMIRCTokenBytes)
	default:
		return maxLen > 7 && len(linePrefix) > min(maxLen/2, maxLen-maxHardSplitRuneBytes)
	}
}

func openingColorCovering(msg string, minSplit, splitPos int) int {
	scanStart := max(minSplit, splitPos-14)
	for k := splitPos - 1; k >= scanStart; k-- {
		if msg[k] != '\x03' && msg[k] != '\x04' {
			continue
		}

		var end int
		if msg[k] == '\x03' {
			end = skipIRCColorDigits(msg, k+1)
		} else {
			end = skipIRCHexDigits(msg, k+1)
		}

		if end > k+1 && end >= splitPos {
			return k
		}

		return -1
	}

	return -1
}

func hasBoldGuardAt(msg string, pos, wordEnd int) bool {
	return pos+1 < wordEnd && msg[pos] == '\x02' && msg[pos+1] == '\x02'
}

func skipHardSplitColorToken(msg string, pos, wordEnd int) int {
	if msg[pos] == '\x03' {
		pos = skipIRCColorDigits(msg, pos+1)
	} else {
		pos = skipIRCHexDigits(msg, pos+1)
	}

	if hasBoldGuardAt(msg, pos, wordEnd) {
		pos += 2
	}

	return pos
}

func isHardSplitControlByte(c byte) bool {
	return c == '\x03' || c == '\x04' || c == ReplyContextStartByte
}

func advanceOneHardSplitToken(msg string, pos, wordEnd int) int {
	if pos < wordEnd && msg[pos] == ReplyContextStartByte {
		pos++
		if pos >= wordEnd || msg[pos] == ReplyContextStartByte {
			return pos
		}
	}

	if msg[pos] == '\x03' || msg[pos] == '\x04' {
		pos = skipHardSplitColorToken(msg, pos, wordEnd)

		// Stop before another color/sentinel token or bold guard so repeated control codes stay
		// segmented; otherwise include one following rune to avoid an empty color line.
		if pos >= wordEnd || isHardSplitControlByte(msg[pos]) || hasBoldGuardAt(msg, pos, wordEnd) {
			return pos
		}
	} else if hasBoldGuardAt(msg, pos, wordEnd) {
		return pos + 2
	}

	pos++

	for pos < wordEnd && (msg[pos]&0xc0) == 0x80 {
		pos++
	}

	return pos
}

// advancePastHardSplitToken makes bounded forward progress when adjustHardSplitPos
// backs up to minSplit, consuming at least one complete token and then packing
// additional complete tokens while staying within maxPos.
func advancePastHardSplitToken(msg string, minSplit, maxPos, wordEnd int) int {
	splitPos := advanceOneHardSplitToken(msg, minSplit, wordEnd)
	for splitPos < maxPos && splitPos < wordEnd {
		next := advanceOneHardSplitToken(msg, splitPos, wordEnd)
		if next > maxPos {
			break
		}

		splitPos = next
	}

	return splitPos
}

func backOffHardSplitGuard(msg string, minSplit, splitPos, wordEnd int) int {
	if splitPos < wordEnd && msg[splitPos-1] == '\x02' && msg[splitPos] == '\x02' {
		return splitPos - 1
	}

	if splitPos-2 >= minSplit && msg[splitPos-2] == '\x02' && msg[splitPos-1] == '\x02' {
		if back := openingColorCovering(msg, minSplit, splitPos-2); back >= 0 {
			return back
		}
	}

	return splitPos
}

func adjustHardSplitPos(msg string, minSplit, splitPos, wordEnd int) int {
	maxPos := splitPos

	for splitPos > minSplit && (msg[splitPos]&0xc0) == 0x80 {
		splitPos--
	}

	// Avoid splitting inside or right after opening IRC color sequences (\x03... or \x04...),
	// splitting \x02\x02 color-open guards, or detaching a reply-context start sentinel.
	for splitPos > minSplit {
		prev := splitPos
		splitPos = backOffHardSplitGuard(msg, minSplit, splitPos, wordEnd)

		if back := openingColorCovering(msg, minSplit, splitPos); back >= 0 {
			splitPos = back
		}

		if splitPos > minSplit && msg[splitPos-1] == ReplyContextStartByte {
			splitPos--
		}

		if splitPos == prev {
			break
		}
	}

	// Ensure at least one full token/rune advances if the budget is smaller than a rune or color code.
	if splitPos <= minSplit {
		return advancePastHardSplitToken(msg, minSplit, maxPos, wordEnd)
	}

	return splitPos
}

func hardSplitWrapWord(b *strings.Builder, msg string, lastWrite, lineStart, wordEnd, maxLen, lineLen, wordsOnLine int, linePrefix string) (int, int, int) {
	for lineLen > maxLen {
		chunkLimit := maxLen
		minSplit := lastWrite

		if lastWrite != lineStart {
			chunkLimit = max(1, maxLen-len(linePrefix))
		} else if linePrefix != "" && strings.HasPrefix(msg[lastWrite:], linePrefix) {
			minSplit = lastWrite + len(linePrefix)
		}

		splitPos := lastWrite + chunkLimit
		if splitPos >= wordEnd {
			break
		}

		splitPos = adjustHardSplitPos(msg, minSplit, splitPos, wordEnd)
		if splitPos >= wordEnd {
			break
		}

		b.WriteString(msg[lastWrite:splitPos])
		b.WriteByte('\n')

		if linePrefix != "" {
			b.WriteString(linePrefix)
		}

		lastWrite = splitPos
		lineLen = (wordEnd - splitPos) + len(linePrefix)
		wordsOnLine = 1
	}

	return lastWrite, lineLen, wordsOnLine
}

func startsWithWrapSpace(s string, i int) bool {
	if i >= len(s) {
		return false
	}

	return s[i] == ' ' || s[i] == '\t' || (i+1 < len(s) && s[i] == 0xc2 && s[i+1] == 0xa0)
}

//nolint:funlen,gocyclo,gocognit
func getWrapPrefix(s string) (string, int) {
	idx := 0

	// Skip bracketed prefix tags if present (e.g. timestamp "[2006-01-02 15:04]" or thread tag "[↪@@...]")
	for idx < len(s) {
		tagStart := idx
		if s[tagStart] == '\x03' {
			tagStart = skipIRCColorDigits(s, tagStart+1)
		}

		if tagStart >= len(s) || s[tagStart] != '[' {
			break
		}

		searchEnd := len(s)
		if nlIdx := strings.IndexByte(s[tagStart:], '\n'); nlIdx >= 0 {
			searchEnd = tagStart + nlIdx
		}

		closeIdx := strings.IndexByte(s[tagStart:searchEnd], ']')
		if closeIdx < 0 || closeIdx > 200 {
			break
		}

		idx = tagStart + closeIdx + 1
		if idx < len(s) && (s[idx] == '\x0f' || (s[idx] == '\x03' && (idx+1 >= len(s) || s[idx+1] < '0' || s[idx+1] > '9'))) {
			idx++
		}

		for idx < len(s) && (s[idx] == ' ' || s[idx] == '\t') {
			idx++
		}
	}

	rem := s[idx:]
	limit := min(len(rem), 32)
	sub := rem[:limit]

	i := 0
	hasBarColor := false

	for i < len(sub) {
		switch sub[i] {
		case '\x02':
			i++
		case '\x03':
			next := skipIRCColorDigits(sub, i+1)
			hasBarColor = next > i+1
			i = next
		case '\x04':
			next := skipIRCHexDigits(sub, i+1)
			hasBarColor = next > i+1
			i = next
		default:
			goto checkBar
		}
	}

checkBar:
	if i >= len(sub) {
		return "", idx
	}

	var barLen int

	switch {
	case sub[i] == '|':
		barLen = 1
	case strings.HasPrefix(sub[i:], "🮇"):
		barLen = len("🮇")
	case strings.HasPrefix(sub[i:], "│"):
		barLen = len("│")
	case strings.HasPrefix(sub[i:], "┃"):
		barLen = len("┃")
	case strings.HasPrefix(sub[i:], "▕"):
		barLen = len("▕")
	default:
		return "", idx
	}

	end := idx + i + barLen
	seenSpace := false
	barClosed := !hasBarColor

	for end < len(s) {
		switch {
		case s[end] == '\x0f':
			barClosed = true
			end++
		case s[end] == ' ' || s[end] == '\t':
			seenSpace = true
			end++
		case s[end] == '\x03', s[end] == '\x04':
			var next int
			if s[end] == '\x03' {
				next = skipIRCColorDigits(s, end+1)
			} else {
				next = skipIRCHexDigits(s, end+1)
			}

			if next == end+1 {
				barClosed = true
				end = next

				continue
			}

			if !hasBarColor || seenSpace || !startsWithWrapSpace(s, next) {
				if !barClosed {
					return "", idx
				}

				return s[idx:end], end
			}

			barClosed = true
			end = next
		case end+1 < len(s) && s[end] == 0xc2 && s[end+1] == 0xa0:
			seenSpace = true
			end += 2
		default:
			return s[idx:end], end
		}
	}

	return s[idx:end], end
}

func quotePrefixDepth(prefix, blockQuoteChar string) int {
	marker := strings.TrimSpace(blockQuoteChar)
	if marker == "" {
		marker = BlockQuoteCharDefault
	}

	depth := 0
	rest := prefix

	for {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if rest == "" {
			return depth
		}

		if strings.HasPrefix(rest, marker) {
			depth++
			rest = rest[len(marker):]

			continue
		}

		if marker != BlockQuoteCharDefault && strings.HasPrefix(rest, BlockQuoteCharDefault) {
			depth++
			rest = rest[len(BlockQuoteCharDefault):]

			continue
		}

		return 0
	}
}

func emptyLineQuotePrefix(prevQuotePrefix, curQuotePrefix, blockQuoteChar string) string {
	if prevQuotePrefix == "" || curQuotePrefix == "" {
		return ""
	}

	if curQuotePrefix == prevQuotePrefix {
		return prevQuotePrefix
	}

	prevDepth := quotePrefixDepth(prevQuotePrefix, blockQuoteChar)
	curDepth := quotePrefixDepth(curQuotePrefix, blockQuoteChar)

	if prevDepth == 0 || curDepth == 0 {
		return ""
	}

	if prevDepth < curDepth {
		return prevQuotePrefix
	}

	if curDepth < prevDepth {
		return curQuotePrefix
	}

	prevIndent := len(prevQuotePrefix) - len(strings.TrimLeftFunc(prevQuotePrefix, unicode.IsSpace))
	curIndent := len(curQuotePrefix) - len(strings.TrimLeftFunc(curQuotePrefix, unicode.IsSpace))

	if curIndent < prevIndent {
		return curQuotePrefix
	}

	return prevQuotePrefix
}

func flushEmptyLines(count int, mode string, hasContent bool, emptyLine string, yield func(line string)) {
	if count == 0 {
		return
	}

	switch mode {
	case "none", "zero":
		return

	case "max-one":
		if hasContent {
			yield(emptyLine)
		}

	default: // "all"
		for range count {
			yield(emptyLine)
		}
	}
}

func matchMentionWord(text string, start int, word string) int {
	end := start + len(word)
	if end <= len(text) && strings.EqualFold(text[start:end], word) && checkWordBoundaryEnd(text, end) {
		return len(word)
	}

	return 0
}

func matchDefaultMention(text string, start int) int {
	if start >= len(text) {
		return 0
	}

	switch text[start] | 0x20 {
	case 'c':
		return matchMentionWord(text, start, "channel")
	case 'e':
		return matchMentionWord(text, start, "everyone")
	case 'h':
		return matchMentionWord(text, start, "here")
	case 'a':
		return matchMentionWord(text, start, "all")
	case 'r':
		return matchMentionWord(text, start, "room")
	default:
		return 0
	}
}

// SanitizeDefaultMentions defangs @channel, @all, @here, @everyone, and Matrix @room mentions to prevent
// unwanted highlights in IRC clients. When useUnicode is enabled, it inserts a
// Zero-Width Non-Joiner (ZWNJ) after the '@'. When disabled, it inserts a hyphen.
func SanitizeDefaultMentions(text string, useUnicode bool) string {
	firstAt := strings.IndexByte(text, '@')
	if firstAt < 0 {
		return text
	}

	separator := "@-"
	if useUnicode {
		separator = "@\u200c"
	}

	var (
		sb   strings.Builder
		last int
	)

	for i := firstAt; i < len(text); {
		off := strings.IndexByte(text[i:], '@')
		if off < 0 {
			break
		}

		i += off

		if i > 0 && (isWordChar(text[i-1]) || text[i-1] == '.' || text[i-1] == '-' || text[i-1] == '+') {
			i++

			continue
		}

		matchedLen := matchDefaultMention(text, i+1)
		if matchedLen == 0 {
			i++

			continue
		}

		if last == 0 {
			sb.Grow(len(text) + 16)
		}

		sb.WriteString(text[last:i])
		sb.WriteString(separator)
		sb.WriteString(text[i+1 : i+1+matchedLen])

		i += 1 + matchedLen
		last = i
	}

	if last == 0 {
		return text
	}

	sb.WriteString(text[last:])

	return sb.String()
}

func isPrintableASCII(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b >= 0x7f {
			return false
		}
	}

	return true
}

func isSimplePrintableASCIIRune(r rune) bool {
	return r >= 0x20 && r < 0x7f && r != '#' && r != '*' && (r < '0' || r > '9')
}

// StringWidth returns the visual cell width of a string in a monospace terminal,
// accounting for East Asian wide characters, combining marks, format characters,
// regional indicator pairs (flags), and emoji sequences.
//
//nolint:funlen
func StringWidth(s string) int {
	if isPrintableASCII(s) {
		return len(s)
	}

	width := 0
	inZWJ := false
	inRI := false
	prevWasEmoji := false
	prevEmojiNarrow := false
	prevWideFallback := false

	for _, r := range s {
		if isSimplePrintableASCIIRune(r) {
			width++
			inZWJ = false
			inRI = false
			prevWasEmoji = false
			prevEmojiNarrow = false
			prevWideFallback = false

			continue
		}

		if r == '\u200d' {
			if prevWasEmoji {
				inZWJ = true
			}

			prevWideFallback = false

			continue
		}

		if isZeroWidth(r) {
			added, narrow := checkEmojiPresentationUpgrade(r, prevEmojiNarrow)
			sub, fallback := checkTextPresentation(r, prevWideFallback)

			width += added - sub
			prevEmojiNarrow = narrow
			prevWideFallback = fallback

			if added > 0 {
				prevWasEmoji = true
			} else if r == '\ufe0e' {
				prevWasEmoji = false
				prevEmojiNarrow = false
			}

			continue
		}

		if inZWJ {
			inZWJ = false

			if isEmoji(r) {
				prevWasEmoji = true
				prevEmojiNarrow = false
				prevWideFallback = false

				continue
			}
		}

		if isRegionalIndicator(r) {
			delta, nextRI := stepRegionalIndicator(inRI)

			inRI = nextRI
			width += delta
			prevWasEmoji = true
			prevEmojiNarrow = false
			prevWideFallback = false

			continue
		}

		inRI = false

		if isWide(r) {
			width += 2
			prevWasEmoji = isEmoji(r)
			prevEmojiNarrow = false
			prevWideFallback = isWideFallback(r)

			continue
		}

		width++
		prevWasEmoji = isEmoji(r)
		prevEmojiNarrow = prevWasEmoji
		prevWideFallback = false
	}

	return width
}

func checkEmojiPresentationUpgrade(r rune, prevEmojiNarrow bool) (int, bool) {
	if (r == '\ufe0f' || r == 0x20e3 || isFitzpatrickModifier(r)) && prevEmojiNarrow {
		return 1, false
	}

	return 0, prevEmojiNarrow
}

func checkTextPresentation(r rune, prevWideFallback bool) (int, bool) {
	if r == '\ufe0e' && prevWideFallback {
		return 1, false
	}

	if r == '\ufe0f' {
		return 0, false
	}

	return 0, prevWideFallback
}

func isFitzpatrickModifier(r rune) bool {
	return r >= 0x1f3fb && r <= 0x1f3ff
}

func isRegionalIndicator(r rune) bool {
	return r >= 0x1f1e6 && r <= 0x1f1ff
}

//nolint:gocyclo
func isZeroWidth(r rune) bool {
	if r < 0x20 || (r >= 0x7f && r < 0xa0) || r == 0xad {
		return true
	}

	// Combining characters (Mn, Me) and invisible format characters (Cf, e.g. \u200B and tag characters)
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return true
	}

	// Medial and trailing Hangul Jamo (Jungseong U+1160..U+11A7 and Jongseong U+11A8..U+11FF)
	// and Hangul Jamo Extended-B (U+D7B0..U+D7C6, U+D7CB..U+D7FB)
	if (r >= 0x1160 && r <= 0x11ff) || (r >= 0xd7b0 && r <= 0xd7c6) || (r >= 0xd7cb && r <= 0xd7fb) {
		return true
	}

	// Emoji skin tone modifiers (Fitzpatrick types 1-6)
	if isFitzpatrickModifier(r) {
		return true
	}

	// Variation selectors (VS1-VS16 and VS17-VS256)
	if (r >= 0xfe00 && r <= 0xfe0f) || (r >= 0xe0100 && r <= 0xe01ef) {
		return true
	}

	return false
}

func isWide(r rune) bool {
	return isCJK(r) || isEmojiWide(r)
}

func isWideFallback(r rune) bool {
	return r == 0x203c || r == 0x2049
}

//nolint:gocyclo
func isCJK(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115f:
		return true
	case r >= 0x2e80 && r <= 0xa4cf && r != 0x303f:
		return true
	case r >= 0xac00 && r <= 0xd7a3:
		return true
	case r >= 0xf900 && r <= 0xfaff:
		return true
	case r >= 0xfe10 && r <= 0xfe19:
		return true
	case r >= 0xfe30 && r <= 0xfe6f:
		return true
	case r >= 0xff01 && r <= 0xff60:
		return true
	case r >= 0xffe0 && r <= 0xffe6:
		return true
	case r >= 0x1b000 && r <= 0x1b2ff: // Supplementary Kana, Small Kana Extension, Nushu (e.g. U+1B001)
		return true
	case r >= 0x1f200 && r <= 0x1f2ff: // Enclosed Ideographic Supplement
		return true
	case r >= 0x20000 && r <= 0x3fffd: // Plane 2 & Plane 3 CJK Extensions (e.g. 𠀀 U+20000)
		return true
	default:
		return false
	}
}

//nolint:gocyclo
func isEmoji(r rune) bool {
	switch {
	case (r >= '0' && r <= '9') || r == '#' || r == '*':
		return true
	case r == 0xa9 || r == 0xae || r == 0x203c || r == 0x2049 || r == 0x2122 || r == 0x2139:
		return true
	case r >= 0x2194 && r <= 0x21aa:
		return true
	case r >= 0x2300 && r <= 0x27bf:
		return true
	case r >= 0x2934 && r <= 0x2b55:
		return true
	case r == 0x3030 || r == 0x303d || r == 0x3297 || r == 0x3299:
		return true
	case r >= 0x1f000 && r <= 0x1faff:
		return true
	default:
		return false
	}
}

//nolint:funlen,gocyclo
func isEmojiWide(r rune) bool {
	// Standalone wide symbols in SMP
	if r == 0x1f004 || r == 0x1f0cf || r == 0x1f18e || (r >= 0x1f191 && r <= 0x1f19a) {
		return true
	}

	// SMP emoji block (U+1F300..U+1FAFF) excluding text-default symbols
	if r >= 0x1f300 && r <= 0x1faff {
		return !isSMPTextDefault(r)
	}

	// BMP symbols with Emoji_Presentation = Yes (or wide terminal emoji fallback)
	switch {
	case isWideFallback(r):
		return true
	case r == 0x231a || r == 0x231b:
		return true
	case r >= 0x23e9 && r <= 0x23ec:
		return true
	case r == 0x23f0 || r == 0x23f3:
		return true
	case r == 0x25fd || r == 0x25fe:
		return true
	case r == 0x2614 || r == 0x2615:
		return true
	case r >= 0x2648 && r <= 0x2653:
		return true
	case r == 0x267f || r == 0x2693 || r == 0x26a1:
		return true
	case r == 0x26aa || r == 0x26ab || r == 0x26bd || r == 0x26be:
		return true
	case r == 0x26c4 || r == 0x26c5 || r == 0x26ce || r == 0x26d4:
		return true
	case r == 0x26ea || r == 0x26f2 || r == 0x26f3 || r == 0x26f5:
		return true
	case r == 0x26fa || r == 0x26fd:
		return true
	case r == 0x2705: // ✅ U+2705
		return true
	case r == 0x270a || r == 0x270b:
		return true
	case r == 0x2728:
		return true
	case r == 0x274c || r == 0x274e:
		return true
	case (r >= 0x2753 && r <= 0x2755) || r == 0x2757:
		return true
	case r >= 0x2795 && r <= 0x2797:
		return true
	case r == 0x27b0 || r == 0x27bf:
		return true
	case r == 0x2b1b || r == 0x2b1c || r == 0x2b50 || r == 0x2b55:
		return true
	default:
		return false
	}
}

// isSMPTextDefault identifies SMP symbols that default to text presentation
// (Emoji_Presentation = No) unless followed by U+FE0F.
//
//nolint:gocyclo
func isSMPTextDefault(r rune) bool {
	switch {
	case r >= 0x1f321 && r <= 0x1f32c: // Weather (e.g. 🌡)
		return true
	case r == 0x1f336 || r == 0x1f37d: // 🌶, 🍽
		return true
	case r >= 0x1f394 && r <= 0x1f39f: // Badges, media controls
		return true
	case r >= 0x1f3cb && r <= 0x1f3ce: // Sports, vehicles
		return true
	case r >= 0x1f3d4 && r <= 0x1f3df: // Outdoor / buildings
		return true
	case r == 0x1f3f3 || r == 0x1f3f5 || r == 0x1f3f7: // 🏳, 🏵, 🏷
		return true
	case r == 0x1f43f || r == 0x1f441 || r == 0x1f4fd: // 🐿, 👁, 📽
		return true
	case r >= 0x1f549 && r <= 0x1f54a: // 🕉, 🕊
		return true
	case (r >= 0x1f56f && r <= 0x1f570) || (r >= 0x1f573 && r <= 0x1f579): // 🕯, 🕰, 🕹, etc.
		return true
	case r == 0x1f587 || (r >= 0x1f58a && r <= 0x1f58d) || r == 0x1f590: // 🖇, 🖊, 🖐
		return true
	case r == 0x1f5a5 || r == 0x1f5a8 || r == 0x1f5b1 || r == 0x1f5b2 || r == 0x1f5bc: // 🖥 U+1F5A5, 🖨, 🖱, 🖼
		return true
	case (r >= 0x1f5c2 && r <= 0x1f5c4) || (r >= 0x1f5d1 && r <= 0x1f5d3): // Office stationery
		return true
	case (r >= 0x1f5dc && r <= 0x1f5de) || r == 0x1f5e1 || r == 0x1f5e3 || r == 0x1f5e8 || r == 0x1f5ef || r == 0x1f5f3 || r == 0x1f5fa:
		return true
	default:
		return false
	}
}

func stepRegionalIndicator(inRI bool) (int, bool) {
	if inRI {
		return 0, false
	}

	return 2, true
}

// ActionSuffixKind identifies a message state suffix appended to IRC messages.
type ActionSuffixKind string

const (
	SuffixEdited    ActionSuffixKind = "edited"
	SuffixPinned    ActionSuffixKind = "pinned"
	SuffixUnpinned  ActionSuffixKind = "unpinned"
	SuffixUpdated   ActionSuffixKind = "updated"
	SuffixDeleted   ActionSuffixKind = "deleted"
	SuffixEncrypted ActionSuffixKind = "encrypted"
)

// FormatActionSuffix returns the italicized IRC suffix for a message state change.
func FormatActionSuffix(kind ActionSuffixKind, useUnicode bool) string {
	switch kind {
	case SuffixEdited:
		if useUnicode {
			return " \x1d(✏️edited)\x1d"
		}

		return " \x1d(edited)\x1d"
	case SuffixPinned:
		if useUnicode {
			return " \x1d(📌pinned)\x1d"
		}

		return " \x1d(pinned)\x1d"
	case SuffixUnpinned:
		if useUnicode {
			return " \x1d(📌unpinned)\x1d"
		}

		return " \x1d(unpinned)\x1d"
	case SuffixUpdated:
		if useUnicode {
			return " \x1d(🔄updated)\x1d"
		}

		return " \x1d(updated)\x1d"
	case SuffixDeleted:
		if useUnicode {
			return " \x1d(🗑️deleted)\x1d"
		}

		return " \x1d(deleted)\x1d"
	case SuffixEncrypted:
		if useUnicode {
			return " \x1d(🔒encrypted)\x1d"
		}

		return " \x1d(encrypted)\x1d"
	default:
		return ""
	}
}

// AppendMessageSuffix appends a formatted suffix (such as a reply context or action suffix)
// to msg, stripping trailing newlines and placing CTCP ACTION suffixes inside \x01.
func AppendMessageSuffix(msg, suffix string) string {
	msg = strings.TrimRight(msg, "\r\n")
	if suffix == "" {
		return msg
	}

	if strings.HasPrefix(msg, "\x01ACTION ") && strings.HasSuffix(msg, "\x01") &&
		strings.IndexByte(msg[8:len(msg)-1], '\x01') < 0 {
		return msg[:len(msg)-1] + suffix + "\x01"
	}

	if msg == "" {
		return strings.TrimLeft(suffix, " ")
	}

	return msg + suffix
}

// FormatLastOnline formats a Unix timestamp (seconds) as a human-readable
// "Last online ..." or "Last activity ..." string for WHOIS output.
func FormatLastOnline(lastActivity int64, isOnline ...bool) string {
	if lastActivity <= 0 {
		return ""
	}

	label := "Last online"
	if len(isOnline) > 0 && isOnline[0] {
		label = "Last activity"
	}

	diff := max(0, time.Now().Unix()-lastActivity)

	switch {
	case diff < 45:
		return label + " just now"
	case diff < 3300: // < 55 minutes
		mins := max(1, (diff+30)/60)
		if mins == 1 {
			return label + " 1 min. ago"
		}

		return fmt.Sprintf("%s %d mins. ago", label, mins)
	case diff < 84600: // < 23.5 hours
		hours := (diff + 1800) / 3600
		if hours == 1 {
			return label + " 1 hr. ago"
		}

		return fmt.Sprintf("%s %d hr. ago", label, hours)
	case diff < 30*86400:
		days := (diff + 43200) / 86400
		if days == 1 {
			return label + " 1 day ago"
		}

		return fmt.Sprintf("%s %d days ago", label, days)
	default:
		return fmt.Sprintf("%s %s", label, time.Unix(lastActivity, 0).Format("2006-01-02"))
	}
}

// ExpandDirectoryURL expands {nick}, {username}, {email}, {firstname}, and {lastname}
// placeholders in a DirectoryURL template, escaping them appropriately for the
// path and query components.
func ExpandDirectoryURL(tmpl, nick, username string, extra ...string) string {
	if tmpl == "" {
		return ""
	}

	var email, firstName, lastName string
	if len(extra) > 0 {
		email = extra[0]
	}

	if len(extra) > 1 {
		firstName = extra[1]
	}

	if len(extra) > 2 {
		lastName = extra[2]
	}

	pathPart, queryPart, hasQuery := strings.Cut(tmpl, "?")
	result := expandDirectoryPart(pathPart, nick, username, email, firstName, lastName, neturl.PathEscape)

	if hasQuery {
		result += "?" + expandDirectoryPart(queryPart, nick, username, email, firstName, lastName, neturl.QueryEscape)
	}

	return result
}

func expandDirectoryPart(part, nick, username, email, firstName, lastName string, escape func(string) string) string {
	if strings.Contains(part, "{username}") {
		part = strings.ReplaceAll(part, "{username}", escape(username))
	}

	if strings.Contains(part, "{nick}") {
		part = strings.ReplaceAll(part, "{nick}", escape(nick))
	}

	if strings.Contains(part, "{email}") {
		part = strings.ReplaceAll(part, "{email}", escape(email))
	}

	if strings.Contains(part, "{firstname}") {
		part = strings.ReplaceAll(part, "{firstname}", escape(firstName))
	}

	if strings.Contains(part, "{lastname}") {
		part = strings.ReplaceAll(part, "{lastname}", escape(lastName))
	}

	return part
}
