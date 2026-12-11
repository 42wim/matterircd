//go:build !noai

package irckit

import (
	"testing"

	"github.com/42wim/matterircd/ai"
	"github.com/stretchr/testify/assert"
)

func TestParseSummarizeAIProviderAIMLAPI(t *testing.T) {
	p, ok := parseSummarizeAIProvider("AIMLAPI")
	assert.True(t, ok)
	assert.Equal(t, ai.AIAIMLAPIProvider, p)

	query, err := parseSummarizeLimit([]string{"aimlapi", "50"}, 30, 100)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, ai.AIAIMLAPIProvider, query.Provider)
	assert.Equal(t, 50, query.Count)
}
