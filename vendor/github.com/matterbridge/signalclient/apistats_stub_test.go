//go:build !signal

package signalclient

import "testing"

func TestStubClientAPIStats(t *testing.T) {
	var nilClient *Client
	if got := nilClient.APIStats(); got != (APIStats{}) {
		t.Fatalf("nil stub Client.APIStats() = %+v, want zero", got)
	}

	c := New(Credentials{})
	if got := c.APIStats(); got != (APIStats{}) {
		t.Fatalf("stub Client.APIStats() = %+v, want zero", got)
	}
}
