package msteamsclient

import (
	"fmt"
	stdhtml "html"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	skypeReplyItemType    = "http://schema.skype.com/Reply"
	skypeEmojiItemType    = "http://schema.skype.com/Emoji"
	skypeAMSImageItemType = "http://schema.skype.com/AMSImage"
	htmlTagBlockquote     = "blockquote"
)

var (
	mdCodeBlockRE = regexp.MustCompile("(?s)```(?:([a-zA-Z0-9_+-]+)\\n)?(.*?)```")
	mdInlineCode  = regexp.MustCompile("`([^`\n]+)`")
	mdBoldRE      = regexp.MustCompile(`\*\*([^\*\n]+)\*\*`)
	mdStrikeRE    = regexp.MustCompile(`~~([^~\n]+)~~`)
	mdItalicRE    = regexp.MustCompile(`(?:^|[^\*])\*([^\*\n]+)\*(?:[^\*]|$)`)
)

// HTMLToText converts Microsoft Teams RichText/Html message content into clean
// Markdown/IRC-friendly text, omitting embedded Skype reply quote blocks
// (whose target ID can be obtained via ExtractReplyParentID).
func HTMLToText(rawHTML string) string {
	return HTMLToTextWithColor(rawHTML, nil)
}

// HTMLToTextWithColor converts Microsoft Teams RichText/Html message content
// into Markdown/IRC-friendly text, optionally mapping inline font colors via
// formatColor (receiving uppercase 6-char RGB hex and returning open/close delimiters).
func HTMLToTextWithColor(rawHTML string, formatColor func(rgbHex string) (openDelim, closeDelim string)) string {
	if rawHTML == "" {
		return ""
	}

	if !strings.ContainsRune(rawHTML, '<') {
		return strings.TrimSpace(stdhtml.UnescapeString(rawHTML))
	}

	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return strings.TrimSpace(stdhtml.UnescapeString(rawHTML))
	}

	var b strings.Builder

	r := htmlRenderer{formatColor: formatColor}
	r.renderHTMLNode(&b, doc, false)

	return normalizeRenderedText(b.String())
}

// ExtractReplyParentID returns the quoted parent message ID from a Teams
// chat reply blockquote, or "" if the HTML does not contain one.
func ExtractReplyParentID(rawHTML string) string {
	if !strings.Contains(rawHTML, "Reply") {
		return ""
	}

	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return ""
	}

	return findReplyItemID(doc)
}

func findReplyItemID(n *html.Node) string {
	if n.Type == html.ElementNode && n.Data == htmlTagBlockquote {
		if getAttr(n, "itemtype") == skypeReplyItemType {
			if id := strings.TrimSpace(getAttr(n, "itemid")); id != "" {
				return id
			}
		}
	}

	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if id := findReplyItemID(c); id != "" {
			return id
		}
	}

	return ""
}

type htmlRenderer struct {
	formatColor func(rgbHex string) (openDelim, closeDelim string)
	activeOpen  string
}

func (r *htmlRenderer) renderHTMLNode(b *strings.Builder, n *html.Node, inPre bool) {
	switch n.Type {
	case html.TextNode:
		if inPre {
			b.WriteString(n.Data)

			return
		}

		b.WriteString(collapseInlineWhitespace(n.Data))

		return
	case html.ElementNode:
		r.renderElementNode(b, n, inPre)

		return
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			r.renderHTMLNode(b, c, inPre)
		}
	}
}

//nolint:funlen,gocyclo
func (r *htmlRenderer) renderElementNode(b *strings.Builder, n *html.Node, inPre bool) {
	switch n.Data {
	case "script", "style", "head":
		return
	case "br":
		b.WriteByte('\n')

		return
	case "p", "div":
		ensureNewline(b)
		r.renderChildren(b, n, inPre)
		ensureNewline(b)

		return
	case "li":
		ensureNewline(b)
		b.WriteString("- ")
		r.renderChildren(b, n, inPre)
		ensureNewline(b)

		return
	case "b", "strong":
		r.renderWrapped(b, n, "**", "**", inPre)

		return
	case "i", "em":
		r.renderWrapped(b, n, "*", "*", inPre)

		return
	case "s", "del", "strike":
		r.renderWrapped(b, n, "~~", "~~", inPre)

		return
	case "u":
		r.renderWrapped(b, n, "\x1f", "\x1f", inPre)

		return
	case "span", "font":
		r.renderColorSpan(b, n, inPre)

		return
	case "code":
		if inPre {
			r.renderChildren(b, n, true)

			return
		}

		r.renderWrapped(b, n, "`", "`", true)

		return
	case "pre":
		ensureNewline(b)
		b.WriteString("```")
		b.WriteString(extractCodeLanguage(n))
		b.WriteByte('\n')
		r.renderChildren(b, n, true)
		ensureNewline(b)
		b.WriteString("```\n")

		return
	case htmlTagBlockquote:
		if getAttr(n, "itemtype") == skypeReplyItemType {
			return
		}

		var inner strings.Builder

		r.renderChildren(&inner, n, false)

		quoted := strings.TrimSpace(inner.String())
		if quoted == "" {
			return
		}

		ensureNewline(b)

		for line := range strings.SplitSeq(quoted, "\n") {
			b.WriteString("> ")
			b.WriteString(line)
			b.WriteByte('\n')
		}

		return
	case "a":
		r.renderAnchor(b, n, inPre)

		return
	case "at":
		var inner strings.Builder

		r.renderChildren(&inner, n, false)

		label := strings.TrimSpace(inner.String())
		if label != "" {
			if !strings.HasPrefix(label, "@") {
				b.WriteByte('@')
			}

			b.WriteString(label)
		}

		return
	case "emoji", "img":
		if alt := getAttr(n, "alt"); alt != "" {
			b.WriteString(alt)

			return
		}

		if getAttr(n, "itemtype") == skypeEmojiItemType {
			if title := getAttr(n, "title"); title != "" {
				b.WriteString(title)
			}
		}

		return
	default:
		r.renderChildren(b, n, inPre)
	}
}

func (r *htmlRenderer) renderChildren(b *strings.Builder, n *html.Node, inPre bool) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		r.renderHTMLNode(b, c, inPre)
	}
}

func (r *htmlRenderer) renderWrapped(b *strings.Builder, n *html.Node, openTag, closeTag string, inPre bool) {
	var inner strings.Builder

	r.renderChildren(&inner, n, inPre)

	content := inner.String()

	leftTrimmed := strings.TrimLeft(content, " \t\u00a0\r\n")
	if leftTrimmed == "" {
		b.WriteString(content)

		return
	}

	trimmed := strings.TrimRight(leftTrimmed, " \t\u00a0\r\n")
	lead := content[:len(content)-len(leftTrimmed)]
	trail := content[len(lead)+len(trimmed):]

	b.WriteString(lead)
	b.WriteString(openTag)
	b.WriteString(trimmed)
	b.WriteString(closeTag)
	b.WriteString(trail)
}

func (r *htmlRenderer) renderColorSpan(b *strings.Builder, n *html.Node, inPre bool) {
	if r.formatColor == nil || inPre {
		r.renderChildren(b, n, inPre)

		return
	}

	hex := extractHTMLFontColor(n)
	if hex == "" {
		r.renderChildren(b, n, false)

		return
	}

	openDelim, closeDelim := r.formatColor(hex)
	if openDelim == "" {
		r.renderChildren(b, n, false)

		return
	}

	r.renderColorWrapped(b, n, openDelim, closeDelim)
}

func (r *htmlRenderer) renderColorWrapped(b *strings.Builder, n *html.Node, openTag, closeTag string) {
	prevOpen := r.activeOpen
	r.activeOpen = openTag

	var inner strings.Builder

	r.renderChildren(&inner, n, false)

	r.activeOpen = prevOpen

	content := inner.String()
	if strings.TrimSpace(content) == "" {
		b.WriteString(content)

		return
	}

	restoreTag := closeTag
	if prevOpen != "" {
		restoreTag = prevOpen
	}

	first := true

	for line := range strings.SplitSeq(content, "\n") {
		if !first {
			b.WriteByte('\n')
		}

		first = false

		leftTrimmed := strings.TrimLeft(line, " \t\u00a0")
		if leftTrimmed == "" {
			b.WriteString(line)

			continue
		}

		trimmed := strings.TrimRight(leftTrimmed, " \t\u00a0")
		lead := line[:len(line)-len(leftTrimmed)]
		trail := line[len(lead)+len(trimmed):]

		b.WriteString(lead)
		b.WriteString(openTag)

		if trimmed[0] == ',' {
			b.WriteString("\x02\x02")
		}

		b.WriteString(trimmed)
		b.WriteString(restoreTag)
		b.WriteString(trail)
	}
}

func extractHTMLFontColor(n *html.Node) string {
	if style := getAttr(n, "style"); style != "" {
		for decl := range strings.SplitSeq(style, ";") {
			prop, val, ok := strings.Cut(decl, ":")
			if !ok {
				continue
			}

			if strings.EqualFold(strings.TrimSpace(prop), "color") {
				if hex := normalizeCSSColorToHex(val); hex != "" {
					return hex
				}
			}
		}
	}

	if n.Data == "font" {
		if color := getAttr(n, "color"); color != "" {
			return normalizeCSSColorToHex(color)
		}
	}

	return ""
}

func normalizeCSSColorToHex(raw string) string {
	s := trimCSSImportant(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}

	if len(s) > 5 && s[len(s)-1] == ')' {
		if strings.EqualFold(s[:4], "rgb(") {
			return parseRGBFuncToHex(s[4:len(s)-1], false)
		}

		if len(s) > 6 && strings.EqualFold(s[:5], "rgba(") {
			return parseRGBFuncToHex(s[5:len(s)-1], true)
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

func parseRGBFuncToHex(inner string, hasAlpha bool) string {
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

func (r *htmlRenderer) renderAnchor(b *strings.Builder, n *html.Node, inPre bool) {
	href := strings.TrimSpace(getAttr(n, "href"))

	var inner strings.Builder

	r.renderChildren(&inner, n, inPre)

	label := strings.TrimSpace(inner.String())

	switch {
	case href == "":
		b.WriteString(label)
	case label == "" || label == href:
		b.WriteString(href)
	default:
		b.WriteString(label)
		b.WriteString(" (")
		b.WriteString(href)
		b.WriteByte(')')
	}
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}

	return ""
}

func extractCodeLanguage(preNode *html.Node) string {
	candidates := []*html.Node{preNode}
	for c := preNode.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == "code" {
			candidates = append(candidates, c)
		}
	}

	if preNode.Parent != nil && preNode.Parent.Type == html.ElementNode {
		candidates = append(candidates, preNode.Parent)
	}

	for _, node := range candidates {
		if lang := codeLanguageFromNode(node); lang != "" {
			return lang
		}
	}

	return ""
}

func codeLanguageFromNode(n *html.Node) string {
	for _, attr := range []string{"data-language", "data-lang", "language", "lang"} {
		if lang := normalizeCodeLanguage(getAttr(n, attr)); lang != "" {
			return lang
		}
	}

	for cls := range strings.FieldsSeq(getAttr(n, "class")) {
		lower := strings.ToLower(cls)
		if after, ok := strings.CutPrefix(lower, "language-"); ok {
			if lang := normalizeCodeLanguage(after); lang != "" {
				return lang
			}
		}

		if after, ok := strings.CutPrefix(lower, "lang-"); ok {
			if lang := normalizeCodeLanguage(after); lang != "" {
				return lang
			}
		}
	}

	return ""
}

func normalizeCodeLanguage(raw string) string {
	lang := strings.ToLower(strings.TrimSpace(raw))
	switch lang {
	case "", "plaintext", "plain", "text", "txt", "none", "auto":
		return ""
	}

	for i := range len(lang) {
		ch := lang[i]

		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '_' && ch != '+' && ch != '-' && ch != '#' {
			return ""
		}
	}

	return lang
}

func ensureNewline(b *strings.Builder) {
	if b.Len() == 0 {
		return
	}

	s := b.String()
	if s[len(s)-1] != '\n' {
		b.WriteByte('\n')
	}
}

func collapseInlineWhitespace(s string) string {
	if s == "" {
		return ""
	}

	s = strings.ReplaceAll(s, "\u00a0", " ")

	var b strings.Builder

	b.Grow(len(s))

	lastSpace := false

	for i := range len(s) {
		ch := s[i]
		if ch == '\r' || ch == '\n' || ch == '\t' || ch == ' ' {
			if !lastSpace {
				b.WriteByte(' ')

				lastSpace = true
			}

			continue
		}

		b.WriteByte(ch)

		lastSpace = false
	}

	return b.String()
}

func normalizeRenderedText(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blankRun := 0

	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "" {
			blankRun++
			if blankRun <= 1 && len(out) > 0 {
				out = append(out, "")
			}

			continue
		}

		blankRun = 0

		out = append(out, trimmed)
	}

	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}

	return strings.Join(out, "\n")
}

func renderCodeBlockHTML(match string) string {
	sub := mdCodeBlockRE.FindStringSubmatch(match)

	lang := ""
	code := ""

	if len(sub) > 2 {
		lang = normalizeCodeLanguage(sub[1])
		code = sub[2]
	}

	openCode := "<code>"
	if lang != "" {
		openCode = `<code class="language-` + stdhtml.EscapeString(lang) + `">`
	}

	return "<pre>" + openCode + stdhtml.EscapeString(strings.TrimSuffix(code, "\n")) + "</code></pre>"
}

// TextToHTML converts plain or Markdown-formatted text into safe Teams
// RichText/Html.
func TextToHTML(text string) string {
	if text == "" {
		return ""
	}

	// Preserve fenced code blocks before escaping and inline formatting.
	var placeholders []string

	replaced := mdCodeBlockRE.ReplaceAllStringFunc(text, func(match string) string {
		idx := len(placeholders)
		placeholders = append(placeholders, renderCodeBlockHTML(match))

		return fmt.Sprintf("\x00CODEBLOCK%d\x00", idx)
	})

	escaped, inlinePlaceholders := replaceInlineCode(stdhtml.EscapeString(replaced))
	escaped = mdBoldRE.ReplaceAllString(escaped, "<b>$1</b>")
	escaped = mdStrikeRE.ReplaceAllString(escaped, "<s>$1</s>")
	escaped = replaceMarkdownItalics(escaped)
	escaped = strings.ReplaceAll(escaped, "\r\n", "\n")
	escaped = strings.ReplaceAll(escaped, "\n", "<br/>")

	for i, inline := range inlinePlaceholders {
		escaped = strings.ReplaceAll(escaped, fmt.Sprintf("\x00INLINECODE%d\x00", i), inline)
	}

	for i, block := range placeholders {
		escaped = strings.ReplaceAll(escaped, fmt.Sprintf("\x00CODEBLOCK%d\x00", i), block)
	}

	return "<p>" + escaped + "</p>"
}

func replaceInlineCode(escaped string) (string, []string) {
	var placeholders []string

	out := mdInlineCode.ReplaceAllStringFunc(escaped, func(match string) string {
		sub := mdInlineCode.FindStringSubmatch(match)

		code := ""
		if len(sub) > 1 {
			code = sub[1]
		}

		idx := len(placeholders)
		placeholders = append(placeholders, "<code>"+code+"</code>")

		return fmt.Sprintf("\x00INLINECODE%d\x00", idx)
	})

	return out, placeholders
}

func replaceMarkdownItalics(escaped string) string {
	return mdItalicRE.ReplaceAllStringFunc(escaped, func(match string) string {
		prefix := ""
		suffix := ""
		inner := match

		if !strings.HasPrefix(inner, "*") {
			_, sz := utf8.DecodeRuneInString(inner)
			prefix = inner[:sz]
			inner = inner[sz:]
		}

		if !strings.HasSuffix(inner, "*") {
			_, sz := utf8.DecodeLastRuneInString(inner)
			suffix = inner[len(inner)-sz:]
			inner = inner[:len(inner)-sz]
		}

		inner = strings.TrimPrefix(inner, "*")
		inner = strings.TrimSuffix(inner, "*")

		return prefix + "<i>" + inner + "</i>" + suffix
	})
}

// WrapReplyQuoteHTML prepends a Teams chat reply blockquote referencing parentID.
func WrapReplyQuoteHTML(parentMRI, parentAuthor, parentID, parentSnippet, bodyHTML string) string {
	var b strings.Builder

	b.WriteString(`<blockquote itemscope="" itemtype="`)
	b.WriteString(skypeReplyItemType)
	b.WriteString(`" itemid="`)
	b.WriteString(stdhtml.EscapeString(parentID))
	b.WriteString(`">`)

	if parentAuthor != "" || parentMRI != "" {
		b.WriteString(`<strong itemprop="mri" itemid="`)
		b.WriteString(stdhtml.EscapeString(parentMRI))
		b.WriteString(`">`)
		b.WriteString(stdhtml.EscapeString(parentAuthor))
		b.WriteString(`</strong>`)
	}

	if parentSnippet != "" {
		b.WriteString(`<p itemprop="preview">`)
		b.WriteString(stdhtml.EscapeString(parentSnippet))
		b.WriteString(`</p>`)
	}

	b.WriteString(`</blockquote>`)
	b.WriteString(bodyHTML)

	return b.String()
}

func containsImgTag(s string) bool {
	for i := 0; i+3 < len(s); i++ {
		if s[i] == '<' &&
			(s[i+1] == 'i' || s[i+1] == 'I') &&
			(s[i+2] == 'm' || s[i+2] == 'M') &&
			(s[i+3] == 'g' || s[i+3] == 'G') {
			return true
		}
	}

	return false
}

func extractHTMLImageAttachments(rawHTML string) []Attachment {
	if !containsImgTag(rawHTML) {
		return nil
	}

	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return nil
	}

	var out []Attachment

	walkHTMLImageAttachments(doc, &out)

	return out
}

func walkHTMLImageAttachments(n *html.Node, out *[]Attachment) {
	if n.Type == html.ElementNode {
		switch n.Data {
		case "script", "style", "head", "emoji":
			return
		case htmlTagBlockquote:
			if getAttr(n, "itemtype") == skypeReplyItemType {
				return
			}
		case "img":
			if att, ok := htmlImageNodeToAttachment(n); ok {
				*out = mergeAttachments(*out, []Attachment{att})
			}

			return
		default:
			if getAttr(n, "itemtype") == skypeEmojiItemType {
				return
			}
		}
	}

	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkHTMLImageAttachments(c, out)
	}
}

func htmlImageNodeToAttachment(n *html.Node) (Attachment, bool) {
	itemType := strings.TrimSpace(getAttr(n, "itemtype"))
	if itemType == skypeEmojiItemType {
		return Attachment{}, false
	}

	src := sanitizeAttachmentURL(getAttr(n, "src"))
	if !isHTTPImageURL(src) {
		return Attachment{}, false
	}

	if itemType != skypeAMSImageItemType && !isTeamsMediaImageURL(src) {
		return Attachment{}, false
	}

	id := strings.TrimSpace(getAttr(n, "itemid"))
	if id == "" {
		id = strings.TrimPrefix(strings.TrimSpace(getAttr(n, "id")), "x_")
	}

	style := getAttr(n, "style")
	width, height := firstPositiveDimPair(
		[2]int{parseHTMLDimension(getAttr(n, "original-width")), parseHTMLDimension(getAttr(n, "original-height"))},
		[2]int{parseHTMLDimension(getAttr(n, "data-original-width")), parseHTMLDimension(getAttr(n, "data-original-height"))},
		[2]int{parseHTMLDimension(getAttr(n, "width")), parseHTMLDimension(getAttr(n, "height"))},
		[2]int{parseHTMLDimension(extractCSSStyleProp(style, "width")), parseHTMLDimension(extractCSSStyleProp(style, "height"))},
	)

	return Attachment{
		ID:          id,
		Name:        htmlImageAttachmentName(n),
		ContentType: normalizeImageScopeMIME(getAttr(n, "itemscope")),
		URL:         src,
		Width:       width,
		Height:      height,
	}, true
}

func isHTTPImageURL(raw string) bool {
	lower := strings.ToLower(raw)

	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

func isTeamsMediaImageURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}

	if !strings.Contains(u.Path, "/v1/objects/") && !strings.Contains(u.Path, "/hostedContents/") {
		return false
	}

	host := strings.ToLower(u.Hostname())

	return host == "graph.microsoft.com" ||
		strings.HasSuffix(host, ".asm.skype.com") ||
		strings.HasSuffix(host, ".teams.microsoft.com") ||
		strings.HasSuffix(host, ".teams.live.com") ||
		strings.HasSuffix(host, ".spaces.skype.com")
}

func htmlImageAttachmentName(n *html.Node) string {
	if title := strings.TrimSpace(getAttr(n, "title")); title != "" {
		return title
	}

	alt := strings.TrimSpace(getAttr(n, "alt"))
	if alt == "" || strings.EqualFold(alt, "image") || strings.EqualFold(alt, "picture") {
		return ""
	}

	return alt
}

func normalizeImageScopeMIME(scope string) string {
	s := strings.ToLower(strings.TrimSpace(scope))
	if s == "" {
		return ""
	}

	if strings.HasPrefix(s, "image/") {
		return s
	}

	switch s {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "bmp":
		return "image/bmp"
	case "svg":
		return "image/svg+xml"
	default:
		return ""
	}
}

func parseHTMLDimension(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}

	if len(s) > 2 && strings.EqualFold(s[len(s)-2:], "px") {
		s = strings.TrimSpace(s[:len(s)-2])
	}

	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > math.MaxInt32 {
		return 0
	}

	n := int(math.Round(v))
	if n > 0 {
		return n
	}

	return 0
}

func extractCSSStyleProp(style, prop string) string {
	if style == "" {
		return ""
	}

	for decl := range strings.SplitSeq(style, ";") {
		k, v, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}

		if strings.EqualFold(strings.TrimSpace(k), prop) {
			return strings.TrimSpace(v)
		}
	}

	return ""
}
