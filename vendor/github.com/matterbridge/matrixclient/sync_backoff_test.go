package matrixclient

import (
	"testing"
	"time"
)

func TestNextSyncBackoff(t *testing.T) {
	// Live sync failure gets a short initial delay and keeps backoff reset at 1s.
	delay, backoff := nextSyncBackoff(true, 16*time.Second)
	if delay != initialSyncReconnectDelay || backoff != time.Second {
		t.Fatalf("live drop = (%s, %s), want (%s, 1s)", delay, backoff, initialSyncReconnectDelay)
	}

	// Consecutive failures ramp from 1s and cap at maxSyncBackoff (30s).
	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}

	for i, wantDelay := range want {
		delay, backoff = nextSyncBackoff(false, backoff)
		if delay != wantDelay {
			t.Fatalf("failure %d delay = %s, want %s (nextBackoff=%s)", i+1, delay, wantDelay, backoff)
		}
	}

	if maxSyncBackoff != 30*time.Second {
		t.Fatalf("maxSyncBackoff = %s, want 30s", maxSyncBackoff)
	}
}
