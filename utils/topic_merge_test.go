package utils

import (
	"strings"
	"testing"
)

//nolint:funlen
func TestMergeTopicEdit(t *testing.T) {
	t.Parallel()

	defaultOpts := ProcessMessageOpts{
		BlockquoteChar: "> ",
		LinkText:       "\x0310",
		CustomEmoji: map[string]string{
			"customparty": "🥳",
		},
	}

	rawExample := "Latest version: [v0.35.0](https://github.com/42wim/matterircd/releases/tag/v0.34.0) 🮇 [matterircd](https://github.com/42wim/matterircd) 🮇 ~~[Old Known Issues](https://docs.google.com/document/d/1WKs-Ytp4MM2KOsDj9Temx5VLeUK_lkGR5La9FHNsSfk/edit)~~"
	ircExample := FormatTopic(rawExample, defaultOpts)

	tests := []struct {
		name   string
		rawOld string
		newIRC string
		opts   ProcessMessageOpts
		want   string
	}{
		{
			name:   "unchanged topic returns rawOld verbatim",
			rawOld: rawExample,
			newIRC: ircExample,
			opts:   defaultOpts,
			want:   rawExample,
		},
		{
			name:   "edit URL inside custom-colored markdown link preserves all markdown",
			rawOld: rawExample,
			newIRC: strings.Replace(ircExample, "v0.34.0", "v0.35.0", 1),
			opts:   defaultOpts,
			want:   "Latest version: [v0.35.0](https://github.com/42wim/matterircd/releases/tag/v0.35.0) 🮇 [matterircd](https://github.com/42wim/matterircd) 🮇 ~~[Old Known Issues](https://docs.google.com/document/d/1WKs-Ytp4MM2KOsDj9Temx5VLeUK_lkGR5La9FHNsSfk/edit)~~",
		},
		{
			name:   "edit both label and URL inside link and append markdown",
			rawOld: rawExample,
			newIRC: strings.Replace(strings.Replace(ircExample, "v0.35.0", "v0.36.0", 1), "v0.34.0", "v0.36.0", 1) + " :tada:",
			opts:   defaultOpts,
			want:   "Latest version: [v0.36.0](https://github.com/42wim/matterircd/releases/tag/v0.36.0) 🮇 [matterircd](https://github.com/42wim/matterircd) 🮇 ~~[Old Known Issues](https://docs.google.com/document/d/1WKs-Ytp4MM2KOsDj9Temx5VLeUK_lkGR5La9FHNsSfk/edit)~~ :tada:",
		},
		{
			name:   "preserves emoji aliases and custom emojis when editing surrounding text",
			rawOld: "Status: :smile: :customparty: **online**",
			newIRC: strings.Replace(FormatTopic("Status: :smile: :customparty: **online**", defaultOpts), "online", "busy", 1),
			opts:   defaultOpts,
			want:   "Status: :smile: :customparty: **busy**",
		},
		{
			name:   "preserves newlines in multi-line header",
			rawOld: "Line 1 [docs](https://example.com)\nLine 2 :rocket:",
			newIRC: strings.Replace(FormatTopic("Line 1 [docs](https://example.com)\nLine 2 :rocket:", defaultOpts), "Line 2", "Line two", 1),
			opts:   defaultOpts,
			want:   "Line 1 [docs](https://example.com)\nLine two :rocket:",
		},
		{
			name:   "completely new markdown topic passes through as-is",
			rawOld: rawExample,
			newIRC: "New **topic** with [link](https://example.com) and :wave:",
			opts:   defaultOpts,
			want:   "New **topic** with [link](https://example.com) and :wave:",
		},
		{
			name:   "empty rawOld passes new markdown through and strips stray IRC codes",
			rawOld: "",
			newIRC: "\x0310Hello\x03 **world** :tada:",
			opts:   defaultOpts,
			want:   "Hello **world** :tada:",
		},
		{
			name:   "clearing topic returns empty string",
			rawOld: rawExample,
			newIRC: "",
			opts:   defaultOpts,
			want:   "",
		},
		{
			name:   "default underline link style round-trips cleanly",
			rawOld: "See [guide](https://example.com/v1) for details",
			newIRC: strings.Replace(FormatTopic("See [guide](https://example.com/v1) for details", ProcessMessageOpts{}), "/v1", "/v2", 1),
			opts:   ProcessMessageOpts{},
			want:   "See [guide](https://example.com/v2) for details",
		},
		{
			name:   "stray orphaned IRC control codes in edited text are stripped",
			rawOld: "Hello **world**",
			newIRC: "Hello \x02earth\x0310!",
			opts:   defaultOpts,
			want:   "Hello **earth!",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := MergeTopicEdit(tc.rawOld, tc.newIRC, tc.opts)
			if got != tc.want {
				t.Errorf("MergeTopicEdit()\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}
