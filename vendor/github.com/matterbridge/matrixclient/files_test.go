package matrixclient

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func newTestDownloadClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()

	mc, err := mautrix.NewClient(srv.URL, "@me:example.org", "tok")
	if err != nil {
		t.Fatal(err)
	}

	mc.Client = srv.Client()

	return &Client{mc: mc}
}

func TestDownloadMaxBytesContentLengthAndStreamingCap(t *testing.T) {
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)

		switch {
		case strings.HasSuffix(r.URL.Path, "/big-cl"):
			payload := bytes.Repeat([]byte("A"), 4096)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case strings.HasSuffix(r.URL.Path, "/big-chunked"):
			flusher, _ := w.(http.Flusher)

			w.WriteHeader(http.StatusOK)

			chunk := bytes.Repeat([]byte("B"), 1024)
			for range 8 {
				_, err := w.Write(chunk)
				if err != nil {
					return
				}

				if flusher != nil {
					flusher.Flush()
				}
			}
		case strings.HasSuffix(r.URL.Path, "/exact"):
			payload := bytes.Repeat([]byte("C"), 128)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestDownloadClient(t, srv)

	// Content-Length > maxBytes fails immediately with ErrAttachmentTooLarge without retrying.
	_, err := c.DownloadMaxBytes(context.Background(), "mxc://example.org/big-cl", 128)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("Content-Length overflow: got %v, want ErrAttachmentTooLarge", err)
	}

	if hits.Load() != 1 {
		t.Fatalf("expected no retries on ErrAttachmentTooLarge, got %d hits", hits.Load())
	}

	// Chunked response exceeding maxBytes stops reading at maxBytes+1 and returns ErrAttachmentTooLarge without retrying.
	_, err = c.DownloadMaxBytes(context.Background(), "mxc://example.org/big-chunked", 128)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("chunked overflow: got %v, want ErrAttachmentTooLarge", err)
	}

	if hits.Load() != 2 {
		t.Fatalf("expected no retries on chunked ErrAttachmentTooLarge, got %d hits", hits.Load())
	}

	// Exact-size payload succeeds.
	got, err := c.DownloadMaxBytes(context.Background(), "mxc://example.org/exact", 128)
	if err != nil {
		t.Fatalf("exact payload failed: %v", err)
	}

	if len(got) != 128 {
		t.Fatalf("exact payload len = %d, want 128", len(got))
	}
}

func TestDownloadEncryptedMaxBytes(t *testing.T) {
	plaintext := bytes.Repeat([]byte("S"), 256)
	ef := attachment.NewEncryptedFile()

	ciphertext := append([]byte(nil), plaintext...)
	ef.EncryptInPlace(ciphertext)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(ciphertext)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(ciphertext)
	}))
	defer srv.Close()

	c := newTestDownloadClient(t, srv)

	info := &event.EncryptedFileInfo{
		EncryptedFile: attachment.EncryptedFile{
			Key:        ef.Key,
			InitVector: ef.InitVector,
			Hashes:     ef.Hashes,
			Version:    ef.Version,
		},
		URL: id.ContentURIString("mxc://example.org/enc"),
	}

	_, err := c.DownloadEncryptedMaxBytes(context.Background(), nil, 128)
	if err == nil {
		t.Fatal("expected error for nil EncryptedFileInfo")
	}

	_, err = c.DownloadEncryptedMaxBytes(context.Background(), info, 128)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("encrypted overflow: got %v, want ErrAttachmentTooLarge", err)
	}

	got, err := c.DownloadEncryptedMaxBytes(context.Background(), info, 256)
	if err != nil {
		t.Fatalf("encrypted exact limit failed: %v", err)
	}

	if !bytes.Equal(got, plaintext) {
		t.Fatal("decrypted bytes did not match plaintext")
	}
}
