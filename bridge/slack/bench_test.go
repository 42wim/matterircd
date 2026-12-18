package slack

import (
	"testing"

	"github.com/slack-go/slack"
)

func BenchmarkEncodeSlackID(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if id := encodeSlackID("C0123456789", "1700000000.123456"); id == "" {
			b.Fatal("empty id")
		}
	}
}

func BenchmarkDecodeSlackID(b *testing.B) {
	id := encodeSlackID("C0123456789", "1700000000.123456")

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, _, ok := decodeSlackID(id); !ok {
			b.Fatal("decode failed")
		}
	}
}

func BenchmarkFormatSlackMsgPlain(b *testing.B) {
	m := &slack.Msg{Text: "Hey everyone, looks good to merge once CI is green."}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, ok := formatSlackMsgOpts(m, 0, false); !ok {
			b.Fatal("expected handled")
		}
	}
}

func BenchmarkSanitizeSlackNickPlain(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if got := sanitizeSlackNick("alice.smith"); got == "" {
			b.Fatal("empty nick")
		}
	}
}

func BenchmarkParseSlackArchiveURLNonSlack(b *testing.B) {
	u := "https://github.com/42wim/matterircd/pull/1268"

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, _, ok := parseSlackArchiveURL(u); ok {
			b.Fatal("unexpected match")
		}
	}
}
