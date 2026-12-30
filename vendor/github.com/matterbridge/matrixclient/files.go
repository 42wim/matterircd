package matrixclient

import (
	"context"
	"errors"
	"io"
	"math"
	"strings"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// ErrAttachmentTooLarge is returned when a Matrix media download exceeds the
// configured maximum allowed byte size.
var ErrAttachmentTooLarge = errors.New("matrixclient: attachment exceeds maximum allowed size")

// Upload uploads data to the media repository and returns its mxc:// URI.
func (c *Client) Upload(ctx context.Context, data []byte, filename, contentType string) (id.ContentURI, error) {
	for attempt := 0; ; attempt++ {
		resp, err := c.mc.UploadBytesWithName(ctx, data, contentType, filename)
		if err == nil {
			return resp.ContentURI, nil
		}

		retry, herr := c.HandleRetry(ctx, "Upload", err, attempt, maxAPIRetries)
		if herr != nil {
			return id.ContentURI{}, herr
		}

		if !retry {
			return id.ContentURI{}, err
		}
	}
}

// SendFile uploads data and sends it as a file message, with caption as the
// accompanying text when set. It is a thread reply when parentID is set.
func (c *Client) SendFile(ctx context.Context, roomID id.RoomID, parentID id.EventID, filename, contentType, caption string, data []byte) (id.EventID, error) {
	uri, err := c.Upload(ctx, data, filename, contentType)
	if err != nil {
		return "", err
	}

	content := event.MessageEventContent{
		MsgType: msgTypeFor(contentType),
		Body:    filename,
		URL:     uri.CUString(),
		Info:    &event.FileInfo{MimeType: contentType, Size: len(data)},
	}

	if caption != "" {
		content.FileName = filename
		content.Body = caption
	}

	if parentID != "" {
		content.RelatesTo = &event.RelatesTo{Type: event.RelThread, EventID: parentID}
	}

	txnID := c.mc.TxnID()
	for attempt := 0; ; attempt++ {
		resp, err := c.mc.SendMessageEvent(ctx, roomID, event.EventMessage, &content, mautrix.ReqSendEvent{TransactionID: txnID})
		if err == nil {
			c.cacheSentMessageEvent(roomID, resp.EventID, &content)

			return resp.EventID, nil
		}

		retry, herr := c.HandleRetry(ctx, "SendFile", err, attempt, maxAPIRetries)
		if herr != nil {
			return "", herr
		}

		if !retry {
			return "", err
		}
	}
}

// Download fetches the media behind an mxc:// URI.
func (c *Client) Download(ctx context.Context, mxc id.ContentURIString) ([]byte, error) {
	return c.DownloadMaxBytes(ctx, mxc, 0)
}

// DownloadMaxBytes fetches the media behind an mxc:// URI, aborting before
// buffering more than maxBytes into memory when maxBytes > 0.
func (c *Client) DownloadMaxBytes(ctx context.Context, mxc id.ContentURIString, maxBytes int64) ([]byte, error) {
	uri, err := mxc.Parse()
	if err != nil {
		return nil, err
	}

	for attempt := 0; ; attempt++ {
		data, err := c.downloadOnce(ctx, uri, maxBytes)
		if err == nil {
			return data, nil
		}

		if errors.Is(err, ErrAttachmentTooLarge) {
			return nil, err
		}

		retry, herr := c.HandleRetry(ctx, "Download", err, attempt, maxAPIRetries)
		if herr != nil {
			return nil, herr
		}

		if !retry {
			return nil, err
		}
	}
}

func (c *Client) downloadOnce(ctx context.Context, uri id.ContentURI, maxBytes int64) ([]byte, error) {
	resp, err := c.mc.Download(ctx, uri)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return nil, ErrAttachmentTooLarge
	}

	if maxBytes > 0 {
		limit := maxBytes + 1
		if maxBytes == math.MaxInt64 {
			limit = math.MaxInt64
		}

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
		if readErr != nil {
			return nil, readErr
		}

		if int64(len(data)) > maxBytes {
			return nil, ErrAttachmentTooLarge
		}

		return data, nil
	}

	return io.ReadAll(resp.Body)
}

// DownloadEncrypted fetches and decrypts the media of an encrypted file message.
func (c *Client) DownloadEncrypted(ctx context.Context, file *event.EncryptedFileInfo) ([]byte, error) {
	return c.DownloadEncryptedMaxBytes(ctx, file, 0)
}

// DownloadEncryptedMaxBytes fetches and decrypts the media of an encrypted file
// message, aborting before buffering more than maxBytes when maxBytes > 0.
func (c *Client) DownloadEncryptedMaxBytes(ctx context.Context, file *event.EncryptedFileInfo, maxBytes int64) ([]byte, error) {
	if file == nil {
		return nil, errors.New("matrixclient: encrypted file info is nil")
	}

	data, err := c.DownloadMaxBytes(ctx, file.URL, maxBytes)
	if err != nil {
		return nil, err
	}

	err = file.DecryptInPlace(data)
	if err != nil {
		return nil, err
	}

	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, ErrAttachmentTooLarge
	}

	return data, nil
}

// DownloadURL returns the HTTP URL of the media behind an mxc:// URI, or "".
func (c *Client) DownloadURL(mxc id.ContentURIString) string {
	uri, err := mxc.Parse()
	if err != nil {
		return ""
	}

	return c.mc.BuildURL(mautrix.ClientURLPath{"v1", "media", "download", uri.Homeserver, uri.FileID})
}

// PublicLink returns an unauthenticated download URL for an mxc:// URI, usable
// by anyone with the link. Homeservers that only allow authenticated media
// refuse it, use DownloadURL with an access token there. Returns "" if mxc is invalid.
func (c *Client) PublicLink(mxc id.ContentURIString) string {
	uri, err := mxc.Parse()
	if err != nil {
		return ""
	}

	return c.mc.BuildURL(mautrix.MediaURLPath{"v3", "download", uri.Homeserver, uri.FileID})
}

// PublicLinks is PublicLink for multiple URIs, skipping invalid ones.
func (c *Client) PublicLinks(mxcs []id.ContentURIString) []string {
	links := make([]string, 0, len(mxcs))

	for _, mxc := range mxcs {
		link := c.PublicLink(mxc)
		if link != "" {
			links = append(links, link)
		}
	}

	return links
}

func msgTypeFor(contentType string) event.MessageType {
	switch {
	case strings.HasPrefix(contentType, "image/"):
		return event.MsgImage
	case strings.HasPrefix(contentType, "audio/"):
		return event.MsgAudio
	case strings.HasPrefix(contentType, "video/"):
		return event.MsgVideo
	}

	return event.MsgFile
}
