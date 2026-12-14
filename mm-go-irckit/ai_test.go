//go:build !noai

package irckit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/42wim/matterircd/bridge"
)

type summarizeTestBridge struct {
	*replayTestBridge

	lastThreadID string
}

func (b *summarizeTestBridge) GetPostThread(_ context.Context, postID string) []*bridge.Event {
	b.lastThreadID = postID
	return nil
}

func (b *summarizeTestBridge) GetChannelID(_ context.Context, _, _ string) string {
	return ""
}

func (b *summarizeTestBridge) GetChannel(_ context.Context, _ string) (*bridge.ChannelInfo, error) {
	return nil, errors.New("not found")
}

func TestMatrixSummarizeBareShortID(t *testing.T) {
	parentBody := "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789abcdef0"
	parentID := "$" + parentBody

	mxBr := &summarizeTestBridge{replayTestBridge: &replayTestBridge{protocol: serviceMatrix}}
	u, _ := newTestUserBridge(t, "", mxBr.replayTestBridge)
	u.br = mxBr
	u.recordSeenID("ch1", parentID, true)

	// SUMMARIZE resolves bare 2-char shortened IDs and reports ambiguity instead of falling through to DM lookup.
	_, _, err := u.getSummarizeEvents("Ab", summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "thread '@@"+parentBody+"' not found") || mxBr.lastThreadID != parentID {
		t.Fatalf("expected bare short ID 'Ab' to resolve to %q, got threadID=%q err=%v", parentID, mxBr.lastThreadID, err)
	}

	u.recordSeenID("ch1", "$AbZzEfGhIjKlMnOpQrStUvWxYz0123456789abcdef", true)

	_, _, err = u.getSummarizeEvents("Ab", summarizeQuery{})
	if !isAmbiguousPostIDErr(err) {
		t.Fatalf("expected AmbiguousPostIDError for ambiguous bare short ID, got %v", err)
	}

	_, _, err = u.getSummarizeEvents("@Ab", summarizeQuery{})
	if err == nil || !strings.Contains(err.Error(), "user '@Ab' not found") {
		t.Fatalf("expected explicit '@Ab' to stay a DM lookup, got %v", err)
	}
}
