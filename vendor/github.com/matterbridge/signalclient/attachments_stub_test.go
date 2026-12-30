//go:build !signal

package signalclient

import (
	"context"
	"errors"
	"testing"
)

func TestDownloadAttachmentStub(t *testing.T) {
	c := New(Credentials{})
	att := Attachment{
		ID:          "123",
		Filename:    "photo.jpg",
		ContentType: "image/jpeg",
		Size:        1024,
	}

	if att.Downloadable() {
		t.Fatal("expected stub Attachment.Downloadable() to be false")
	}

	data, err := c.DownloadAttachment(context.Background(), att)
	if !errors.Is(err, ErrNotCompiled) {
		t.Fatalf("DownloadAttachment() error = %v, want %v", err, ErrNotCompiled)
	}

	if data != nil {
		t.Fatalf("DownloadAttachment() data = %v, want nil", data)
	}

	data, err = c.DownloadAttachmentMaxBytes(context.Background(), att, 1024)
	if !errors.Is(err, ErrNotCompiled) || data != nil {
		t.Fatalf("DownloadAttachmentMaxBytes() = (%v, %v), want (nil, %v)", data, err, ErrNotCompiled)
	}
}
