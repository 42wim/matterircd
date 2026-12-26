package googlechatclient

import (
	"testing"
	"time"

	"github.com/jpillora/backoff"
)

func TestNextWebChannelReconnectWait(t *testing.T) {
	b := &backoff.Backoff{
		Min:    minEventBackoff,
		Max:    maxEventBackoff,
		Factor: 2,
		Jitter: false,
	}

	// Dropping after a healthy session uses the short initial delay and resets backoff.
	wait := nextWebChannelReconnectWait(45*time.Second, b)
	if wait != initialEventReconnectDelay {
		t.Fatalf("stable drop wait = %s, want %s", wait, initialEventReconnectDelay)
	}

	// Consecutive failures ramp from 1s and cap at 30s.
	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}

	for i, wantWait := range want {
		got := nextWebChannelReconnectWait(2*time.Second, b)
		if got != wantWait {
			t.Fatalf("failure %d wait = %s, want %s", i+1, got, wantWait)
		}
	}

	// Another healthy session resets back to the fast initial delay.
	wait = nextWebChannelReconnectWait(time.Minute, b)
	if wait != initialEventReconnectDelay {
		t.Fatalf("post-recovery drop wait = %s, want %s", wait, initialEventReconnectDelay)
	}

	// With Jitter enabled, the initial post-drop delay stays within [base, base*1.5].
	jb := &backoff.Backoff{
		Min:    minEventBackoff,
		Max:    maxEventBackoff,
		Factor: 2,
		Jitter: true,
	}
	maxInitial := initialEventReconnectDelay + initialEventReconnectDelay/2

	for range 32 {
		got := nextWebChannelReconnectWait(time.Minute, jb)
		if got < initialEventReconnectDelay || got > maxInitial {
			t.Fatalf("jittered initial delay = %s, want in [%s, %s]", got, initialEventReconnectDelay, maxInitial)
		}
	}
}
