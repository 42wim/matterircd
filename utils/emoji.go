package utils

import (
	"slices"
	"strings"
	"sync"

	"github.com/kenshaw/emoji"
)

type SkinTone rune

const (
	SkinToneNeutral     SkinTone = 0
	SkinToneLight       SkinTone = 0x1f3fb
	SkinToneMediumLight SkinTone = 0x1f3fc
	SkinToneMedium      SkinTone = 0x1f3fd
	SkinToneMediumDark  SkinTone = 0x1f3fe
	SkinToneDark        SkinTone = 0x1f3ff
)

var skinToneSuffixes = []struct {
	suffix string
	tone   SkinTone
}{
	{"_light_skin_tone", SkinToneLight},
	{"_medium_light_skin_tone", SkinToneMediumLight},
	{"_medium_skin_tone", SkinToneMedium},
	{"_medium_dark_skin_tone", SkinToneMediumDark},
	{"_dark_skin_tone", SkinToneDark},
	{"_light", SkinToneLight},
	{"_medium_light", SkinToneMediumLight},
	{"_medium", SkinToneMedium},
	{"_medium_dark", SkinToneMediumDark},
	{"_dark", SkinToneDark},
}

// defaultAliases maps custom/legacy shortcodes to target emoji keys or Unicode characters.
var defaultAliases = map[string]string{
	"alert":                         "rotating_light",
	"checkmark":                     "white_check_mark",
	"done2":                         "white_check_mark",
	"jenkins_fire":                  "fire",
	"rolling_on_the_floor_laughing": "rofl",
	"shipit":                        "chipmunk",
}

type emojiIndex struct {
	aliasMap   map[string]string
	validBytes [256]bool
	maxLen     int
}

var getEmojiIndex = sync.OnceValue(func() *emojiIndex {
	data := emoji.Gemoji()
	aliasMap := make(map[string]string, (len(data)*6)+len(defaultAliases))

	register := func(name string, unicodeVal string, supportsSkinTone bool) {
		if name == "" {
			return
		}

		// But only if it doesn't already exist, e.g. "angry"
		if _, exists := aliasMap[name]; !exists {
			aliasMap[name] = unicodeVal
		}

		if !supportsSkinTone {
			return
		}

		// Support skin tones
		for _, st := range skinToneSuffixes {
			variantKey := name + st.suffix
			if _, exists := aliasMap[variantKey]; !exists {
				aliasMap[variantKey] = applySkinTone(unicodeVal, st.tone)
			}
		}
	}

	// Support for EmojiMart / Emojione (JoyPixels) naming convention
	// (man-verb / woman-verb / man_profession) vs. (verb_man / verb_woman / male_profession)
	registerWithVariants := func(name string, unicodeVal string, supportsSkinTone bool) {
		register(name, unicodeVal, supportsSkinTone)

		// Hyphen normalization (e.g. man-bowing -> man_bowing)
		if strings.ContainsRune(name, '-') {
			register(strings.ReplaceAll(name, "-", "_"), unicodeVal, supportsSkinTone)
		}

		// Regional flags (e.g. "mx" -> "flag_mx" and "flag-mx")
		if len(name) == 2 && len(unicodeVal) == 8 &&
			unicodeVal[:3] == "\xf0\x9f\x87" && unicodeVal[4:7] == "\xf0\x9f\x87" &&
			unicodeVal[3] >= 0xA6 && unicodeVal[3] <= 0xBF &&
			unicodeVal[7] >= 0xA6 && unicodeVal[7] <= 0xBF {
			register("flag_"+name, unicodeVal, supportsSkinTone)
			register("flag-"+name, unicodeVal, supportsSkinTone)
		} else if rest, ok := strings.CutPrefix(name, "flag_"); ok {
			register("flag-"+rest, unicodeVal, supportsSkinTone)
		}

		// Airplane / Flight naming synonyms
		if rest, ok := strings.CutPrefix(name, "flight_"); ok {
			register("airplane_"+rest, unicodeVal, supportsSkinTone)
			register("airplane-"+strings.ReplaceAll(rest, "_", "-"), unicodeVal, supportsSkinTone)

			if rest == "arrival" {
				register("airplane_arriving", unicodeVal, supportsSkinTone)
				register("airplane-arriving", unicodeVal, supportsSkinTone)
			}
		} else if rest, ok := strings.CutPrefix(name, "airplane_"); ok {
			register("flight_"+rest, unicodeVal, supportsSkinTone)
			register("flight-"+strings.ReplaceAll(rest, "_", "-"), unicodeVal, supportsSkinTone)

			if rest == "arriving" {
				register("flight_arrival", unicodeVal, supportsSkinTone)
				register("flight-arrival", unicodeVal, supportsSkinTone)
			}
		}

		// Gender inversions (e.g. bowing_man -> man_bowing, male_artist -> man_artist)
		if rest, ok := strings.CutSuffix(name, "_man"); ok {
			register("man_"+rest, unicodeVal, supportsSkinTone)
			register("man-"+strings.ReplaceAll(rest, "_", "-"), unicodeVal, supportsSkinTone)
		} else if rest, ok := strings.CutSuffix(name, "_woman"); ok {
			register("woman_"+rest, unicodeVal, supportsSkinTone)
			register("woman-"+strings.ReplaceAll(rest, "_", "-"), unicodeVal, supportsSkinTone)
		} else if rest, ok := strings.CutPrefix(name, "male_"); ok {
			register("man_"+rest, unicodeVal, supportsSkinTone)
			register("man-"+strings.ReplaceAll(rest, "_", "-"), unicodeVal, supportsSkinTone)
		} else if rest, ok := strings.CutPrefix(name, "female_"); ok {
			register("woman_"+rest, unicodeVal, supportsSkinTone)
			register("woman-"+strings.ReplaceAll(rest, "_", "-"), unicodeVal, supportsSkinTone)
		}
	}

	for _, e := range data {
		if e.Emoji == "" {
			continue
		}

		// Check if e.Emoji consists of two 4-byte UTF-8 sequences (8 bytes total)
		// Regional Indicator Symbols (U+1F1E6..U+1F1FF) in UTF-8: [0xF0, 0x9F, 0x87, 0xA6..0xBF]
		if len(e.Emoji) == 8 &&
			e.Emoji[0] == 0xF0 && e.Emoji[1] == 0x9F && e.Emoji[2] == 0x87 &&
			e.Emoji[4] == 0xF0 && e.Emoji[5] == 0x9F && e.Emoji[6] == 0x87 {
			c1 := 'a' + (e.Emoji[3] - 0xA6)
			c2 := 'a' + (e.Emoji[7] - 0xA6)

			if c1 >= 'a' && c1 <= 'z' && c2 >= 'a' && c2 <= 'z' {
				code := string([]byte{c1, c2})

				// registerWithVariants automatically creates flag_<code> and flag-<code>
				registerWithVariants(code, e.Emoji, false)
			}
		}

		for _, alias := range e.Aliases {
			registerWithVariants(alias, e.Emoji, e.SkinTones)

			// Also support "flag-mexico" or "flag_mexico" for flag aliases
			if e.Category == "Flags" && !strings.HasPrefix(alias, "flag") {
				registerWithVariants("flag_"+alias, e.Emoji, false)
				registerWithVariants("flag-"+alias, e.Emoji, false)
			}
		}
	}

	// Register emoji tags in a second pass so primary aliases always take precedence over tags
	for _, e := range data {
		if e.Emoji == "" {
			continue
		}

		for _, tag := range e.Tags {
			registerWithVariants(tag, e.Emoji, e.SkinTones)
		}
	}

	// Register built-in aliases
	for alias, target := range defaultAliases {
		targetClean := trimColons(target)
		// If target resolves to an existing emoji, alias it
		if unicodeVal, exists := aliasMap[targetClean]; exists {
			registerWithVariants(alias, unicodeVal, true)
		}
	}

	idx := &emojiIndex{aliasMap: aliasMap}

	for key := range aliasMap {
		if len(key) > idx.maxLen {
			idx.maxLen = len(key)
		}

		for i := range len(key) {
			idx.validBytes[key[i]] = true
		}
	}

	return idx
})

// GetEmojiMap initializes and returns the immutable alias-to-Unicode map once using Go 1.21+ sync.OnceValue.
var GetEmojiMap = func() map[string]string {
	return getEmojiIndex().aliasMap
}

func isValidEmojiCandidate(inner string, idx *emojiIndex, hasCustom bool) bool {
	checkBuiltIn := !hasCustom && len(inner) <= idx.maxLen
	if !hasCustom && !checkBuiltIn {
		return false
	}

	for i := range len(inner) {
		ch := inner[i]
		if ch <= ' ' || (checkBuiltIn && !idx.validBytes[ch]) {
			return false
		}
	}

	return true
}

// EmojiReplaceAliases scans the input and replaces :alias: tokens with Unicode emojis.
//
//nolint:funlen
func EmojiReplaceAliases(s string, customAliases map[string]string) string {
	firstColon := strings.IndexByte(s, ':')
	if firstColon < 0 || strings.IndexByte(s[firstColon+1:], ':') < 0 {
		return s
	}

	idx := getEmojiIndex()
	emojiMap := idx.aliasMap
	hasCustom := len(customAliases) > 0

	var (
		b           strings.Builder
		initialized bool
		lastWrite   int
	)

	start := firstColon

	for start >= 0 && start+1 < len(s) {
		nextOff := strings.IndexByte(s[start+1:], ':')
		if nextOff < 0 {
			break
		}

		next := start + 1 + nextOff

		// Empty pair "::" or invalid inner token — treat current colon as new start
		if nextOff == 0 || !isValidEmojiCandidate(s[start+1:next], idx, hasCustom) {
			start = next

			continue
		}

		inner := s[start+1 : next]

		emojiStr, ok := lookupEmoji(inner, emojiMap, customAliases)
		if !ok {
			// Not a valid emoji (e.g., a timestamp "12:30:00").
			// Treat this current colon as the new start in case it opens an emoji.
			start = next

			continue
		}

		if !initialized {
			b.Grow(len(s))

			initialized = true
		}

		// Write the text between the last write and the start of this emoji
		b.WriteString(s[lastWrite:start])
		// Write the actual emoji
		b.WriteString(emojiStr)

		lastWrite = next + 1

		nextStart := strings.IndexByte(s[lastWrite:], ':')
		if nextStart < 0 {
			break
		}

		start = lastWrite + nextStart
	}

	// If we never found a valid emoji, return the original string with zero allocations.
	if !initialized {
		return s
	}

	// Write any remaining text after the last replaced emoji
	b.WriteString(s[lastWrite:])

	return b.String()
}

// EmojiFromAlias looks up an emoji by shortcode, supporting with or without surrounding colons.
func EmojiFromAlias(alias string, customAliases map[string]string) (string, bool) {
	if alias == "" {
		return "", false
	}

	cleaned := trimColons(alias)
	if cleaned == "" {
		return "", false
	}

	return lookupEmoji(cleaned, GetEmojiMap(), customAliases)
}

// applySkinTone places the Fitzpatrick modifier in the correct Unicode sequence position.
func applySkinTone(baseEmoji string, tone SkinTone) string {
	if tone == SkinToneNeutral || baseEmoji == "" {
		return baseEmoji
	}

	runes := []rune(baseEmoji)
	if len(runes) == 0 {
		return baseEmoji
	}

	// If the emoji already contains any Fitzpatrick modifier, do not double-tone it
	if slices.ContainsFunc(runes, func(r rune) bool { return r >= 0x1F3FB && r <= 0x1F3FF }) {
		return baseEmoji
	}

	insertAt := len(runes)

	// Complex ZWJ sequence (e.g. 🙇‍♂): insert skin tone before the first ZWJ (0x200D)
	if zwjIdx := slices.Index(runes, 0x200D); zwjIdx != -1 {
		insertAt = zwjIdx
	}

	// Standard emoji: insert before trailing presentation selector \uFE0F if present
	if insertAt > 0 && runes[insertAt-1] == 0xFE0F {
		runes = slices.Delete(runes, insertAt-1, insertAt)
		insertAt--
	}

	return string(slices.Insert(runes, insertAt, rune(tone)))
}

func lookupEmoji(alias string, emojiMap map[string]string, customAliases map[string]string) (string, bool) {
	if len(customAliases) > 0 {
		if mapped, ok := customAliases[alias]; ok {
			alias = trimColons(mapped)
		}
	}

	val, ok := emojiMap[alias]

	return val, ok
}

func trimColons(s string) string {
	start := 0
	end := len(s)

	for start < end && s[start] == ':' {
		start++
	}

	for end > start && s[end-1] == ':' {
		end--
	}

	return s[start:end]
}
