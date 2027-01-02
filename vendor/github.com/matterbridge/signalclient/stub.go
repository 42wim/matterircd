//go:build !signal

package signalclient

import "context"

// Enabled reports whether signalclient was compiled with -tags signal.
func Enabled() bool {
	return false
}

type attachmentRef struct{}

func (attachmentRef) valid() bool {
	return false
}

// Client is a compile-only stub when built without -tags signal.
type Client struct {
	MessageChan chan *Message

	OnConnect    func()
	OnDisconnect func(err error)
	OnLinkPrompt func(uri string)
}

// New creates a stub Signal client.
func New(_ Credentials) *Client {
	return &Client{
		MessageChan: make(chan *Message),
	}
}

func (c *Client) SetLogLevel(_ string)          {}
func (c *Client) SetLogAPICalls(_ string)       {}
func (c *Client) SetRedactMessageLogs(_ string) {}
func (c *Client) Connected() bool               { return false }
func (c *Client) Me() *User                     { return nil }
func (c *Client) APIStats() APIStats            { return APIStats{} }

func (c *Client) Login(_ context.Context) error {
	return ErrNotCompiled
}

func (c *Client) Link(_ context.Context, _ string) (*User, string, error) {
	return nil, "", ErrNotCompiled
}

func (c *Client) Logout(_ context.Context) error {
	return nil
}

func (c *Client) Ping(_ context.Context) error {
	return ErrNotCompiled
}

func (c *Client) HttpPing(_ context.Context) error {
	return ErrNotCompiled
}

func (c *Client) WsPing(_ context.Context) error {
	return ErrNotCompiled
}

func (c *Client) DownloadAttachment(_ context.Context, _ Attachment) ([]byte, error) {
	return nil, ErrNotCompiled
}

func (c *Client) DownloadAttachmentMaxBytes(_ context.Context, _ Attachment, _ int64) ([]byte, error) {
	return nil, ErrNotCompiled
}
