package matrix

import (
	"strings"

	"golang.org/x/net/html"

	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
)

// applyMatrixFontColors renders Matrix HTML formatted_body into IRC-friendly text
// with IRC color codes when EnableFontColors is enabled and the HTML carries
// Matrix font color attributes (data-mx-color or <font color=...>).
// Otherwise it returns plainText untouched.
func applyMatrixFontColors(plainText, formattedHTML string, fc config.FormatterConfig) string {
	if !fc.EnableFontColors || formattedHTML == "" {
		return plainText
	}

	if !strings.Contains(formattedHTML, "data-mx-color") && !strings.Contains(formattedHTML, "<font") {
		return plainText
	}

	doc, err := html.Parse(strings.NewReader(formattedHTML))
	if err != nil {
		return plainText
	}

	var b strings.Builder

	r := matrixHTMLRenderer{enableHex: fc.EnableIRCHexColors}
	r.renderNode(&b, doc, false)

	if !r.hasColor {
		return plainText
	}

	rendered := normalizeMatrixHTMLText(b.String())
	if rendered == "" {
		return plainText
	}

	return rendered
}

type matrixHTMLRenderer struct {
	enableHex bool
	hasColor  bool
}

func (r *matrixHTMLRenderer) renderNode(b *strings.Builder, n *html.Node, inPre bool) {
	switch n.Type {
	case html.TextNode:
		if inPre {
			b.WriteString(n.Data)

			return
		}

		b.WriteString(collapseMatrixWhitespace(n.Data))
	case html.ElementNode:
		r.renderElement(b, n, inPre)
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			r.renderNode(b, c, inPre)
		}
	}
}

//nolint:funlen
func (r *matrixHTMLRenderer) renderElement(b *strings.Builder, n *html.Node, inPre bool) {
	switch n.Data {
	case "script", "style", "head", "mx-reply":
		return
	case "br":
		b.WriteByte('\n')
	case "p", "div":
		ensureMatrixNewline(b)
		r.renderChildren(b, n, inPre)
		ensureMatrixNewline(b)
	case "li":
		ensureMatrixNewline(b)
		b.WriteString("- ")
		r.renderChildren(b, n, inPre)
		ensureMatrixNewline(b)
	case "b", "strong":
		r.renderWrapped(b, n, "**", "**", inPre)
	case "i", "em":
		r.renderWrapped(b, n, "*", "*", inPre)
	case "s", "del", "strike":
		r.renderWrapped(b, n, "~~", "~~", inPre)
	case "u":
		r.renderWrapped(b, n, "\x1f", "\x1f", inPre)
	case "font", "span":
		r.renderColoredSpan(b, n, inPre)
	case "code":
		if inPre {
			r.renderChildren(b, n, true)

			return
		}

		r.renderWrapped(b, n, "`", "`", true)
	case "pre":
		ensureMatrixNewline(b)
		b.WriteString("```\n")
		r.renderChildren(b, n, true)
		ensureMatrixNewline(b)
		b.WriteString("```\n")
	case "blockquote":
		r.renderBlockquote(b, n)
	case "a":
		r.renderAnchor(b, n, inPre)
	default:
		r.renderChildren(b, n, inPre)
	}
}

func (r *matrixHTMLRenderer) renderChildren(b *strings.Builder, n *html.Node, inPre bool) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		r.renderNode(b, c, inPre)
	}
}

func (r *matrixHTMLRenderer) renderWrapped(b *strings.Builder, n *html.Node, openTag, closeTag string, inPre bool) {
	var inner strings.Builder

	r.renderChildren(&inner, n, inPre)

	content := inner.String()

	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		b.WriteString(content)

		return
	}

	lead := content[:len(content)-len(strings.TrimLeft(content, " \t\u00a0"))]
	trail := content[len(strings.TrimRight(content, " \t\u00a0")):]

	b.WriteString(lead)
	b.WriteString(openTag)
	b.WriteString(trimmed)
	b.WriteString(closeTag)
	b.WriteString(trail)
}

func (r *matrixHTMLRenderer) renderColoredSpan(b *strings.Builder, n *html.Node, inPre bool) {
	if inPre {
		r.renderChildren(b, n, true)

		return
	}

	rawColor := matrixAttr(n, "data-mx-color")
	if rawColor == "" && n.Data == "font" {
		rawColor = matrixAttr(n, "color")
	}

	openDelim, closeDelim := utils.FormatIRCFontColor(rawColor, r.enableHex)
	if openDelim == "" {
		r.renderChildren(b, n, false)

		return
	}

	r.hasColor = true

	var inner strings.Builder

	r.renderChildren(&inner, n, false)

	content := inner.String()
	if strings.TrimSpace(content) == "" {
		b.WriteString(content)

		return
	}

	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}

		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			b.WriteString(line)

			continue
		}

		lead := line[:len(line)-len(strings.TrimLeft(line, " \t\u00a0"))]
		trail := line[len(strings.TrimRight(line, " \t\u00a0")):]

		b.WriteString(lead)
		b.WriteString(openDelim)
		b.WriteString(trimmed)
		b.WriteString(closeDelim)
		b.WriteString(trail)
	}
}

func (r *matrixHTMLRenderer) renderBlockquote(b *strings.Builder, n *html.Node) {
	var inner strings.Builder

	r.renderChildren(&inner, n, false)

	quoted := strings.TrimSpace(inner.String())
	if quoted == "" {
		return
	}

	ensureMatrixNewline(b)

	for line := range strings.SplitSeq(quoted, "\n") {
		b.WriteString("> ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func (r *matrixHTMLRenderer) renderAnchor(b *strings.Builder, n *html.Node, inPre bool) {
	href := strings.TrimSpace(matrixAttr(n, "href"))

	var inner strings.Builder

	r.renderChildren(&inner, n, inPre)

	label := strings.TrimSpace(inner.String())

	switch {
	case href == "":
		b.WriteString(label)
	case label == "" || label == href:
		b.WriteString(href)
	default:
		b.WriteByte('[')
		b.WriteString(label)
		b.WriteString("](")
		b.WriteString(href)
		b.WriteByte(')')
	}
}

func matrixAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}

	return ""
}

func ensureMatrixNewline(b *strings.Builder) {
	if b.Len() == 0 {
		return
	}

	if s := b.String(); s[len(s)-1] != '\n' {
		b.WriteByte('\n')
	}
}

func collapseMatrixWhitespace(s string) string {
	if s == "" {
		return ""
	}

	var b strings.Builder

	b.Grow(len(s))

	inSpace := false

	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			if !inSpace {
				b.WriteByte(' ')

				inSpace = true
			}

			continue
		}

		inSpace = false

		b.WriteRune(r)
	}

	return b.String()
}

func normalizeMatrixHTMLText(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")

	var out []string

	for _, line := range lines {
		out = append(out, strings.TrimRight(line, " \t"))
	}

	return strings.Trim(strings.Join(out, "\n"), "\n")
}
