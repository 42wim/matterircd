package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseRedactLogLevelAndPredicates(t *testing.T) {
	cases := []struct {
		raw      string
		want     RedactLogLevel
		wantOK   bool
		wantStr  string
		enabled  bool
		users    bool
		channels bool
	}{
		{"", RedactLogOff, true, "off", false, false, false},
		{"off", RedactLogOff, true, "off", false, false, false},
		{"OFF", RedactLogOff, true, "off", false, false, false},
		{" content ", RedactLogContent, true, "content", true, false, false},
		{"Users", RedactLogUsers, true, "users", true, true, false},
		{"ALL", RedactLogAll, true, "all", true, true, true},
		{"true", RedactLogAll, false, "all", true, true, true},
		{"false", RedactLogAll, false, "all", true, true, true},
		{"invalid-tier", RedactLogAll, false, "all", true, true, true},
	}

	for _, tc := range cases {
		got, ok := ParseRedactLogLevel(tc.raw)
		assert.Equal(t, tc.want, got, "raw=%q", tc.raw)
		assert.Equal(t, tc.wantOK, ok, "raw=%q", tc.raw)
		assert.Equal(t, tc.wantStr, got.String(), "raw=%q", tc.raw)
		assert.Equal(t, tc.enabled, got.Enabled(), "raw=%q", tc.raw)
		assert.Equal(t, tc.enabled, got.RedactContent(), "raw=%q", tc.raw)
		assert.Equal(t, tc.users, got.RedactUsers(), "raw=%q", tc.raw)
		assert.Equal(t, tc.channels, got.RedactChannels(), "raw=%q", tc.raw)
		assert.Equal(t, tc.channels, got.RedactSDK(), "raw=%q", tc.raw)
	}

	// Out-of-range enum fails safe to "all".
	assert.Equal(t, "all", RedactLogLevel(99).String())

	// Payload/error boundary values.
	assert.Equal(t, "[redacted, 0B]", RedactLogPayloadBytes(-1))
	assert.Equal(t, "[redacted, 9223372036854775807B]", RedactLogPayloadBytes(math.MaxInt64))

	longErr := errors.New(strings.Repeat("x", 300))
	assert.Equal(t, "[redacted, 300B]", RedactLogError(true, longErr).Error())

	// EffectiveRedactMessageLogs handles nil and configured tiers.
	var nilRC *RuntimeConfig
	assert.Equal(t, RedactLogOff, nilRC.EffectiveRedactMessageLogs())
	assert.Equal(t, RedactLogOff, (&RuntimeConfig{}).EffectiveRedactMessageLogs())
	assert.Equal(t, RedactLogContent, (&RuntimeConfig{GlobalConfig: GlobalConfig{RedactMessageLogs: RedactLogContent}}).EffectiveRedactMessageLogs())
	assert.Equal(t, RedactLogUsers, (&RuntimeConfig{GlobalConfig: GlobalConfig{RedactMessageLogs: RedactLogUsers}}).EffectiveRedactMessageLogs())
	assert.Equal(t, RedactLogAll, (&RuntimeConfig{GlobalConfig: GlobalConfig{RedactMessageLogs: RedactLogAll}}).EffectiveRedactMessageLogs())
}

func expectedHMACToken(key []byte, prefix, domain, sigil byte, raw string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte{domain, 0})
	_, _ = mac.Write([]byte(raw))
	sum := mac.Sum(nil)

	var b strings.Builder
	if sigil != 0 {
		b.WriteByte(sigil)
	}

	b.WriteByte(prefix)
	b.WriteByte(':')
	b.WriteString(hex.EncodeToString(sum[:4]))

	return b.String()
}

func TestLogPseudonymizerRFC2104DomainsAndLevels(t *testing.T) {
	keys := [][]byte{
		nil, // 0B
		[]byte("0123456789abcdef0123456789abcdef"), // 32B
		[]byte(strings.Repeat("b", 64)),            // exact sha256.BlockSize
		[]byte(strings.Repeat("c", 65)),            // sha256.BlockSize + 1
		[]byte(strings.Repeat("k", 96)),            // > sha256.BlockSize
	}

	for _, key := range keys {
		p := NewLogPseudonymizerWithKey(key)

		// Short input, exact stack boundary (190B), streaming boundary (191B),
		// and long input (300B) all match stdlib crypto/hmac.
		exactStackName := strings.Repeat("s", 190)
		minStreamName := strings.Repeat("m", 191)
		longName := strings.Repeat("secret-channel-", 20) // 300B

		assert.Equal(t, expectedHMACToken(key, 'u', 'u', 0, "alice"), p.User(RedactLogUsers, "alice"))
		assert.Equal(t, expectedHMACToken(key, 'u', 'u', 0, exactStackName), p.User(RedactLogUsers, exactStackName))
		assert.Equal(t, expectedHMACToken(key, 'u', 'u', 0, minStreamName), p.User(RedactLogUsers, minStreamName))
		assert.Equal(t, expectedHMACToken(key, 'u', 'u', 0, longName), p.User(RedactLogUsers, longName))
		assert.Equal(t, expectedHMACToken(key, 'c', 'c', '#', "general"), p.Channel(RedactLogAll, "#general"))
		assert.Equal(t, expectedHMACToken(key, 'c', 'c', '&', "messages"), p.Channel(RedactLogAll, "&messages"))
		assert.Equal(t, expectedHMACToken(key, 'c', 'c', 0, "general"), p.Channel(RedactLogAll, "general"))
		assert.Equal(t, expectedHMACToken(key, 't', 't', 0, "acme"), p.Team(RedactLogAll, "acme"))
		assert.Equal(t, expectedHMACToken(key, 'h', 'h', 0, "chat.example.com"), p.Host(RedactLogAll, "chat.example.com"))

		// "#general" and "general" share the exact same 8-hex correlation tag.
		hashChan := p.Channel(RedactLogAll, "#general")
		bareChan := p.Channel(RedactLogAll, "general")
		assert.Equal(t, "#"+bareChan, hashChan)

		// Domain separation: same input produces distinct tags across user/channel/team/host.
		uTok := strings.TrimPrefix(p.User(RedactLogAll, "shared"), "u:")
		cTok := strings.TrimPrefix(p.Channel(RedactLogAll, "shared"), "c:")
		tTok := strings.TrimPrefix(p.Team(RedactLogAll, "shared"), "t:")
		hTok := strings.TrimPrefix(p.Host(RedactLogAll, "shared"), "h:")

		assert.NotEqual(t, uTok, cTok)
		assert.NotEqual(t, uTok, tTok)
		assert.NotEqual(t, cTok, tTok)
		assert.NotEqual(t, uTok, hTok)

		// Level gating and empty/bare-sigil edge cases.
		assert.Equal(t, "alice", p.User(RedactLogOff, "alice"))
		assert.Equal(t, "alice", p.User(RedactLogContent, "alice"))
		assert.Empty(t, p.User(RedactLogAll, ""))

		assert.Equal(t, "#general", p.Channel(RedactLogOff, "#general"))
		assert.Equal(t, "#general", p.Channel(RedactLogContent, "#general"))
		assert.Equal(t, "#general", p.Channel(RedactLogUsers, "#general"))
		assert.Equal(t, "#", p.Channel(RedactLogAll, "#"))
		assert.Equal(t, "&", p.Channel(RedactLogAll, "&"))
		assert.Empty(t, p.Channel(RedactLogAll, ""))

		assert.Equal(t, "acme", p.Team(RedactLogUsers, "acme"))
		assert.Empty(t, p.Team(RedactLogAll, ""))
		assert.Equal(t, "chat.example.com", p.Host(RedactLogUsers, "chat.example.com"))
		assert.Empty(t, p.Host(RedactLogAll, ""))
	}

	// Independent sessions generate distinct random keys.
	s1 := NewLogPseudonymizer()
	s2 := NewLogPseudonymizer()
	assert.NotEqual(t, s1.User(RedactLogUsers, "alice"), s2.User(RedactLogUsers, "alice"))

	// Nil receiver falls back safely to process-default pseudonymizer.
	var nilP *LogPseudonymizer
	assert.Equal(t, RedactLogUser(RedactLogUsers, "alice"), nilP.User(RedactLogUsers, "alice"))
	assert.Equal(t, RedactLogChannel(RedactLogAll, "#secret"), nilP.Channel(RedactLogAll, "#secret"))
	assert.Equal(t, RedactLogTeam(RedactLogAll, "acme"), nilP.Team(RedactLogAll, "acme"))
	assert.Equal(t, RedactLogHost(RedactLogAll, "chat.example.com"), nilP.Host(RedactLogAll, "chat.example.com"))
}

func TestRedactHelpersAllocations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping allocation assertions in short mode")
	}

	p := NewLogPseudonymizerWithKey([]byte("0123456789abcdef0123456789abcdef"))
	sampleErr := errors.New("confidential-error-payload")
	longErr := errors.New(strings.Repeat("e", 300))

	allocs := testing.AllocsPerRun(100, func() {
		_ = RedactLogPayloadBytes(123456)
	})
	assert.LessOrEqual(t, allocs, 1.0, "RedactLogPayloadBytes")

	allocs = testing.AllocsPerRun(100, func() {
		_ = RedactLogError(false, sampleErr)
	})
	assert.Zero(t, allocs, "RedactLogError(false)")

	allocs = testing.AllocsPerRun(100, func() {
		_ = RedactLogError(true, sampleErr)
	})
	assert.Zero(t, allocs, "RedactLogError(true, short)")

	allocs = testing.AllocsPerRun(100, func() {
		_ = RedactLogError(true, sampleErr).Error()
	})
	assert.LessOrEqual(t, allocs, 1.0, "RedactLogError(true, short).Error()")

	allocs = testing.AllocsPerRun(100, func() {
		_ = RedactLogError(true, longErr)
	})
	assert.LessOrEqual(t, allocs, 1.0, "RedactLogError(true, long)")

	allocs = testing.AllocsPerRun(100, func() {
		_ = RedactLogError(true, longErr).Error()
	})
	assert.LessOrEqual(t, allocs, 2.0, "RedactLogError(true, long).Error()")

	// Disabled tiers allocate 0 times.
	allocs = testing.AllocsPerRun(100, func() {
		_ = p.User(RedactLogContent, "alice")
		_ = p.Channel(RedactLogUsers, "#general")
		_ = p.Team(RedactLogUsers, "acme")
		_ = p.Host(RedactLogUsers, "chat.example.com")
	})
	assert.Zero(t, allocs, "disabled pseudonymizers")

	// Enabled tiers allocate at most 1 string per pseudonym.
	allocs = testing.AllocsPerRun(100, func() {
		_ = p.User(RedactLogUsers, "alice")
	})
	assert.LessOrEqual(t, allocs, 1.0, "p.User(users)")

	allocs = testing.AllocsPerRun(100, func() {
		_ = p.Channel(RedactLogAll, "#general")
	})
	assert.LessOrEqual(t, allocs, 1.0, "p.Channel(all)")

	allocs = testing.AllocsPerRun(100, func() {
		_ = p.Team(RedactLogAll, "acme")
	})
	assert.LessOrEqual(t, allocs, 1.0, "p.Team(all)")

	allocs = testing.AllocsPerRun(100, func() {
		_ = p.Host(RedactLogAll, "chat.example.com")
	})
	assert.LessOrEqual(t, allocs, 1.0, "p.Host(all)")

	// URL host and AI model helpers allocate 0 times when disabled or unchanged.
	allocs = testing.AllocsPerRun(100, func() {
		_ = RedactLogURLHost(RedactLogUsers, "https://llm.internal.corp:8443/v1/chat")
		_ = RedactLogURLHost(RedactLogAll, "<invalid-url>")
		_ = RedactLogAIModel(RedactLogAll, "gemini-2.5-pro")
		_ = RedactLogAIModel(RedactLogUsers, "projects/my-secret-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro")
	})
	assert.Zero(t, allocs, "unchanged URL host and AI model helpers")
}

func TestRedactLogURLHostAndAIModel(t *testing.T) {
	hostTok := RedactLogHost(RedactLogAll, "llm.internal.corp:8443")
	assert.Equal(t, "https://"+hostTok+"/v1/chat", RedactLogURLHost(RedactLogAll, "https://llm.internal.corp:8443/v1/chat"))
	assert.Equal(t, "https://llm.internal.corp:8443/v1/chat", RedactLogURLHost(RedactLogUsers, "https://llm.internal.corp:8443/v1/chat"))
	assert.Equal(t, "<invalid-url>", RedactLogURLHost(RedactLogAll, "<invalid-url>"))
	assert.Empty(t, RedactLogURLHost(RedactLogAll, ""))
	assert.Equal(t, "https://", RedactLogURLHost(RedactLogAll, "https://"))
	assert.Equal(t, "https:///path", RedactLogURLHost(RedactLogAll, "https:///path"))
	assert.Equal(t, RedactLogHost(RedactLogAll, "bare-host.corp"), RedactLogURLHost(RedactLogAll, "bare-host.corp"))

	// IPv6 host literal, defensive stripping of accidental userinfo/query/fragment, and Vertex OpenAI URL paths.
	ipv6Tok := RedactLogHost(RedactLogAll, "[2001:db8::1]:8443")
	assert.Equal(t, "https://"+ipv6Tok+"/v1", RedactLogURLHost(RedactLogAll, "https://[2001:db8::1]:8443/v1"))

	unsanitized := "https://user:secret@llm.internal.corp:8443/v1?api_key=sk-123#frag" //nolint:gosec // test fixture
	assert.Equal(t, "https://llm.internal.corp:8443/v1", RedactLogURLHost(RedactLogContent, unsanitized))
	assert.Equal(t, "https://"+hostTok+"/v1", RedactLogURLHost(RedactLogAll, unsanitized))

	// Authority userinfo containing '@' (email username or '@' in password) strips up to the final '@'.
	mmHostTok := RedactLogHost(RedactLogAll, "mm.corp.example")
	emailUserURL := "https://alice@personal.example:secret@mm.corp.example/api?k=1" //nolint:gosec // test fixture
	assert.Equal(t, "https://mm.corp.example/api", RedactLogURLHost(RedactLogContent, emailUserURL))
	assert.Equal(t, "https://"+mmHostTok+"/api", RedactLogURLHost(RedactLogAll, emailUserURL))

	atPassURL := "https://user:p@ssword@llm.internal.corp:8443/v1" //nolint:gosec // test fixture
	assert.Equal(t, "https://llm.internal.corp:8443/v1", RedactLogURLHost(RedactLogContent, atPassURL))
	assert.Equal(t, "https://"+hostTok+"/v1", RedactLogURLHost(RedactLogAll, atPassURL))

	projTok := RedactLogTeam(RedactLogAll, "my-secret-gcp-project")
	vertexOpenAIURL := "https://us-central1-aiplatform.googleapis.com/v1beta1/projects/my-secret-gcp-project/locations/us-central1/endpoints/openapi"
	redactedVertexURL := RedactLogURLHost(RedactLogAll, vertexOpenAIURL)
	assert.Contains(t, redactedVertexURL, "/v1beta1/projects/"+projTok+"/locations/us-central1/endpoints/openapi")
	assert.NotContains(t, redactedVertexURL, "my-secret-gcp-project")

	vertexModel := "projects/my-secret-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro"

	assert.Equal(t, vertexModel, RedactLogAIModel(RedactLogUsers, vertexModel))
	assert.Equal(t, "projects/"+projTok+"/locations/us-central1/publishers/google/models/gemini-2.5-pro", RedactLogAIModel(RedactLogAll, vertexModel))
	assert.NotContains(t, RedactLogAIModel(RedactLogAll, vertexModel), "my-secret-gcp-project")
	assert.Equal(t, "gemini-2.5-pro", RedactLogAIModel(RedactLogAll, "gemini-2.5-pro"))

	// Whitespace, uppercase, prefixed, double-slash, empty-authority URL, and truncated projects/ model variants all redact at "all".
	emptyAuthVertex := "https:///v1/projects/my-secret-gcp-project/locations/us-central1/models/gemini"
	assert.Contains(t, RedactLogURLHost(RedactLogAll, emptyAuthVertex), "/v1/projects/"+projTok+"/locations/us-central1/models/gemini")
	assert.NotContains(t, RedactLogURLHost(RedactLogAll, emptyAuthVertex), "my-secret-gcp-project")

	for _, variant := range []string{
		" projects/my-secret-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro ",
		"PROJECTS/my-secret-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro",
		"/projects/my-secret-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro",
		"vertex_ai/projects/my-secret-gcp-project/locations/us-central1/publishers/google/models/gemini-2.5-pro",
		"projects//v1/projects/my-secret-gcp-project/locations/us-central1/models/gemini-2.5-pro",
		"projects/my-secret-gcp-project",
	} {
		got := RedactLogAIModel(RedactLogAll, variant)
		assert.Contains(t, got, projTok, "variant=%q", variant)
		assert.NotContains(t, got, "my-secret-gcp-project", "variant=%q", variant)
	}

	// Non-segment "myprojects/..." is untouched.
	assert.Equal(t, "myprojects/demo/model", RedactLogAIModel(RedactLogAll, "myprojects/demo/model"))
}

func TestLogPseudonymizerConcurrentColdStart(t *testing.T) {
	var p LogPseudonymizer

	results := make([]string, 8)

	var wg sync.WaitGroup
	for g := range results {
		wg.Add(1)

		go func(idx int) {
			defer wg.Done()

			var first string

			for range 100 {
				tok := p.User(RedactLogUsers, "alice")
				if first == "" {
					first = tok
				}

				_ = p.Channel(RedactLogAll, "#general")
				_ = p.Team(RedactLogAll, "acme")
			}

			results[idx] = first
		}(g)
	}

	wg.Wait()

	for i := 1; i < len(results); i++ {
		assert.Equal(t, results[0], results[i])
	}
}
