//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.mau.fi/mautrix-signal/pkg/signalmeow"
)

// Link performs secondary-device provisioning against Signal, invoking OnLinkPrompt
// with the sgnl://linkdevice?... URI and persisting the linked device to StatePath.
func (c *Client) Link(ctx context.Context, deviceName string) (*User, error) {
	if strings.TrimSpace(c.cred.StatePath) == "" {
		return nil, errors.New("signalclient: StatePath must be configured")
	}

	if strings.TrimSpace(c.cred.Password) == "" {
		return nil, ErrInvalidPassword
	}

	deviceName = strings.TrimSpace(deviceName)
	if deviceName == "" {
		deviceName = strings.TrimSpace(c.cred.DeviceName)
	}

	if deviceName == "" {
		deviceName = defaultDeviceName
	}

	lock, err := acquireSessionLock(c.cred.StatePath)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	rawDB, container, err := c.openStore(ctx, c.cred.StatePath)
	if err != nil {
		return nil, err
	}
	defer rawDB.Close()

	respChan := signalmeow.PerformProvisioning(ctx, container, deviceName, false)

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case resp, ok := <-respChan:
			if !ok {
				return nil, errors.New("signalclient: provisioning channel closed unexpectedly")
			}

			switch resp.State {
			case signalmeow.StateProvisioningError:
				if resp.Err != nil {
					return nil, fmt.Errorf("signalclient: provisioning failed: %w", resp.Err)
				}

				return nil, errors.New("signalclient: provisioning failed")
			case signalmeow.StateProvisioningURLReceived:
				if c.OnLinkPrompt != nil && resp.ProvisioningURL != "" {
					c.OnLinkPrompt(resp.ProvisioningURL)
				}
			case signalmeow.StateProvisioningDataReceived:
				if resp.ProvisioningData == nil {
					return nil, errors.New("signalclient: provisioning returned empty device data")
				}

				dd := resp.ProvisioningData

				saveErr := saveDevicePassword(ctx, rawDB, dd.ACI.String(), c.cred.Password)
				if saveErr != nil {
					return nil, saveErr
				}

				u := &User{
					ACI:         dd.ACI.String(),
					PhoneNumber: dd.Number,
					Me:          true,
				}
				if dd.PNI != uuid.Nil {
					u.PNI = dd.PNI.String()
				}

				return u, nil
			}
		}
	}
}
