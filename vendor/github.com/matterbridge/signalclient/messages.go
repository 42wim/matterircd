//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"
	"google.golang.org/protobuf/proto"
)

func sentCacheKey(convID string, ts uint64) string {
	return convID + ":" + strconv.FormatUint(ts, 10)
}

// IsOwnMessageEcho reports whether (convID, timestamp) was sent by this client session.
func (c *Client) IsOwnMessageEcho(convID string, ts uint64) bool {
	if c.sentCache == nil || ts == 0 {
		return false
	}

	return c.sentCache.Contains(sentCacheKey(convID, ts))
}

// SendDirectMessage sends a plain-text Signal DM to peerACI and returns its timestamp.
func (c *Client) SendDirectMessage(ctx context.Context, peerACI, text string) (uint64, error) {
	c.RLock()
	sm := c.sm
	c.RUnlock()

	if sm == nil {
		return 0, ErrNotLinked
	}

	parsed, err := uuid.Parse(peerACI)
	if err != nil {
		return 0, fmt.Errorf("signalclient: invalid peer ACI %q: %w", peerACI, err)
	}

	ts := uint64(time.Now().UnixMilli())
	c.sentCache.Add(sentCacheKey(peerACI, ts), struct{}{})

	content := &signalpb.Content{
		Content: &signalpb.Content_DataMessage{
			DataMessage: &signalpb.DataMessage{
				Body:      proto.String(text),
				Timestamp: proto.Uint64(ts),
			},
		},
	}

	res := sm.SendMessage(ctx, libsignalgo.NewACIServiceID(parsed), content)
	if !res.WasSuccessful {
		if res.Error != nil {
			return 0, res.Error
		}

		return 0, errors.New("signalclient: failed to send direct message")
	}

	return ts, nil
}

// SendGroupMessage sends a plain-text Signal message to groupID and returns its timestamp.
func (c *Client) SendGroupMessage(ctx context.Context, groupID, text string) (uint64, error) {
	c.RLock()
	sm := c.sm
	c.RUnlock()

	if sm == nil {
		return 0, ErrNotLinked
	}

	ts := uint64(time.Now().UnixMilli())
	c.sentCache.Add(sentCacheKey(groupID, ts), struct{}{})

	content := &signalpb.Content{
		Content: &signalpb.Content_DataMessage{
			DataMessage: &signalpb.DataMessage{
				Body:      proto.String(text),
				Timestamp: proto.Uint64(ts),
			},
		},
	}

	res, err := sm.SendGroupMessage(ctx, types.GroupIdentifier(groupID), content)
	if err != nil {
		return 0, err
	}

	if res != nil {
		if failErr := res.FailureError(); failErr != nil {
			return 0, failErr
		}
	}

	return ts, nil
}
