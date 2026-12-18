package formatters

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/alecthomas/chroma/v2"
)

// mIRC extended color codes
var mIRC100 = Register("mirc100", chroma.FormatterFunc(mIRCExtendedColorFormatter))

// mIRC16m is a true-colour formatter.
var mIRC16m = Register("mirc16m", chroma.FormatterFunc(mIRCHexColorFormatter))

// Print the text with the given formatting, resetting the formatting at the end
// of each line and resuming it on the next line.
//
// This way, a pager (like https://github.com/walles/moar for example) can show
// any line in the output by itself, and it will get the right formatting.
func mIRCwriteToken(w io.Writer, formatting string, text string) {
	if formatting == "" {
		_, _ = io.WriteString(w, text)
		return
	}

	start := 0
	for start < len(text) {
		nlOff := strings.IndexByte(text[start:], '\n')
		if nlOff < 0 {
			_, _ = io.WriteString(w, formatting)
			_, _ = io.WriteString(w, text[start:])
			_, _ = io.WriteString(w, "\x0f")
			return
		}

		nlPos := start + nlOff
		lineEnd := nlPos
		if lineEnd > start && text[lineEnd-1] == '\r' {
			lineEnd--
		}

		_, _ = io.WriteString(w, formatting)
		_, _ = io.WriteString(w, text[start:lineEnd])
		_, _ = io.WriteString(w, "\x0f")
		_, _ = io.WriteString(w, text[lineEnd:nlPos+1])
		start = nlPos + 1
	}
}

// mIRCColor represents a pre-parsed IRC color for fast distance calculations.
type mIRCColor struct {
	Code    string
	R, G, B int
}

type mIRCThemeKey struct {
	style *chroma.Style
	hex   bool
}

const maxMIRCThemeCache = 128

var (
	// mIRCprecalculatedPalette will hold our unique colors
	mIRCprecalculatedPalette []mIRCColor
	mIRCpaletteOnce          sync.Once

	mIRCThemeMu    sync.RWMutex
	mIRCThemeCache = make(map[mIRCThemeKey]map[chroma.TokenType]string)
)

func mIRCinitializePalette() {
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

	for i, hex := range rawColors {
		if seenHex[hex] {
			continue
		}

		seenHex[hex] = true

		r, _ := strconv.ParseInt(hex[0:2], 16, 32)
		g, _ := strconv.ParseInt(hex[2:4], 16, 32)
		b, _ := strconv.ParseInt(hex[4:6], 16, 32)

		mIRCprecalculatedPalette = append(mIRCprecalculatedPalette, mIRCColor{
			Code: fmt.Sprintf("%02d", i),
			R:    int(r), G: int(g), B: int(b),
		})
	}
}

func findClosestIRCColorRGB(r1, g1, b1 int) string {
	mIRCpaletteOnce.Do(mIRCinitializePalette)

	minDist := math.MaxInt32
	bestCode := "01"

	for _, c := range mIRCprecalculatedPalette {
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

// FindClosestIRCColor uses the precalculated palette to quickly find the nearest match.
func findClosestIRCColor(hexColor string) string {
	hexColor = strings.ToUpper(strings.TrimPrefix(hexColor, "#"))
	if len(hexColor) != 6 {
		return "01"
	}

	r64, _ := strconv.ParseInt(hexColor[0:2], 16, 32)
	g64, _ := strconv.ParseInt(hexColor[2:4], 16, 32)
	b64, _ := strconv.ParseInt(hexColor[4:6], 16, 32)

	return findClosestIRCColorRGB(int(r64), int(g64), int(b64))
}

func mIRCEntryFormatting(entry chroma.StyleEntry, hex bool) string {
	if entry.IsZero() {
		return ""
	}

	var b strings.Builder
	if entry.Bold == chroma.Yes {
		b.WriteByte('\x02')
	}
	if entry.Underline == chroma.Yes {
		b.WriteByte('\x1f')
	}
	if entry.Italic == chroma.Yes {
		b.WriteByte('\x1d')
	}
	if entry.Colour.IsSet() {
		if hex {
			fmt.Fprintf(&b, "\x04%02X%02X%02X", entry.Colour.Red(), entry.Colour.Green(), entry.Colour.Blue())
		} else {
			b.WriteByte('\x03')
			b.WriteString(findClosestIRCColorRGB(int(entry.Colour.Red()), int(entry.Colour.Green()), int(entry.Colour.Blue())))
			if entry.Background.IsSet() {
				b.WriteByte(',')
				b.WriteString(findClosestIRCColorRGB(int(entry.Background.Red()), int(entry.Background.Green()), int(entry.Background.Blue())))
			}
		}
	}

	return b.String()
}

func mIRCStyleToEscapeSequence(style *chroma.Style, hex bool) map[chroma.TokenType]string {
	key := mIRCThemeKey{style: style, hex: hex}

	mIRCThemeMu.RLock()
	cached := mIRCThemeCache[key]
	mIRCThemeMu.RUnlock()

	if cached != nil {
		return cached
	}

	cleared := clearBackground(style)
	types := cleared.Types()
	out := make(map[chroma.TokenType]string, len(types)+2)
	for _, ttype := range types {
		out[ttype] = mIRCEntryFormatting(cleared.Get(ttype), hex)
	}
	if _, ok := out[chroma.Text]; !ok {
		out[chroma.Text] = mIRCEntryFormatting(cleared.Get(chroma.Text), hex)
	}
	if _, ok := out[chroma.Background]; !ok {
		out[chroma.Background] = mIRCEntryFormatting(cleared.Get(chroma.Background), hex)
	}

	mIRCThemeMu.Lock()
	if len(mIRCThemeCache) < maxMIRCThemeCache {
		mIRCThemeCache[key] = out
	}
	mIRCThemeMu.Unlock()

	return out
}

func mIRCFormat(w io.Writer, style *chroma.Style, it chroma.Iterator, hex bool) error {
	theme := mIRCStyleToEscapeSequence(style, hex)
	for token := it(); token != chroma.EOF; token = it() {
		clr, ok := theme[token.Type]
		if !ok {
			clr, ok = theme[token.Type.SubCategory()]
			if !ok {
				clr, ok = theme[token.Type.Category()]
				if !ok {
					clr, ok = theme[chroma.Text]
					if !ok {
						clr = theme[chroma.Background]
					}
				}
			}
		}

		mIRCwriteToken(w, clr, token.Value)
	}
	return nil
}

func mIRCExtendedColorFormatter(w io.Writer, style *chroma.Style, it chroma.Iterator) error {
	return mIRCFormat(w, style, it, false)
}

func mIRCHexColorFormatter(w io.Writer, style *chroma.Style, it chroma.Iterator) error {
	return mIRCFormat(w, style, it, true)
}
