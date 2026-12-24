//go:build !signal

package signalclient

import (
	"errors"
	"testing"
)

func TestStubPingReturnsErrNotCompiled(t *testing.T) {
	c := New(Credentials{})

	err := c.Ping(t.Context())
	if !errors.Is(err, ErrNotCompiled) {
		t.Fatalf("Ping: got %v, want %v", err, ErrNotCompiled)
	}

	err = c.HttpPing(t.Context())
	if !errors.Is(err, ErrNotCompiled) {
		t.Fatalf("HttpPing: got %v, want %v", err, ErrNotCompiled)
	}

	err = c.WsPing(t.Context())
	if !errors.Is(err, ErrNotCompiled) {
		t.Fatalf("WsPing: got %v, want %v", err, ErrNotCompiled)
	}
}
