//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"

	"github.com/google/uuid"
)

// Link performs secondary-device provisioning against Signal, invoking OnLinkPrompt
// with the sgnl://linkdevice?... URI, persisting the linked device to StatePath,
// and returning the linked user plus its generated (or configured) login password.
//
//nolint:funlen,gocognit,gocyclo
func (c *Client) Link(ctx context.Context, deviceName string) (*User, string, error) {
	if strings.TrimSpace(c.cred.StatePath) == "" {
		return nil, "", errors.New("signalclient: StatePath must be configured")
	}

	password := strings.TrimSpace(c.cred.Password)
	if password == "" {
		var genErr error

		password, genErr = generatePassword()
		if genErr != nil {
			return nil, "", genErr
		}
	}

	deviceName = strings.TrimSpace(deviceName)
	if deviceName == "" {
		deviceName = strings.TrimSpace(c.cred.DeviceName)
	}

	if deviceName == "" {
		deviceName = defaultDeviceName
	}

	rawDB, container, err := c.openStore(ctx, c.cred.StatePath)
	if err != nil {
		return nil, "", err
	}
	defer rawDB.Close()

	respChan := signalmeow.PerformProvisioning(ctx, container, deviceName, false)

	for {
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case resp, ok := <-respChan:
			if !ok {
				return nil, "", errors.New("signalclient: provisioning channel closed unexpectedly")
			}

			switch resp.State {
			case signalmeow.StateProvisioningError:
				if resp.Err != nil {
					return nil, "", fmt.Errorf("signalclient: provisioning failed: %w", resp.Err)
				}

				return nil, "", errors.New("signalclient: provisioning failed")
			case signalmeow.StateProvisioningURLReceived:
				if c.OnLinkPrompt != nil && resp.ProvisioningURL != "" {
					c.OnLinkPrompt(resp.ProvisioningURL)
				}
			case signalmeow.StateProvisioningDataReceived:
				if resp.ProvisioningData == nil {
					return nil, "", errors.New("signalclient: provisioning returned empty device data")
				}

				dd := resp.ProvisioningData

				saveErr := saveDevicePassword(ctx, rawDB, dd.ACI.String(), password)
				if saveErr != nil {
					return nil, "", saveErr
				}

				u := &User{
					ACI:         dd.ACI.String(),
					PhoneNumber: dd.Number,
					Me:          true,
				}
				if dd.PNI != uuid.Nil {
					u.PNI = dd.PNI.String()
				}

				return u, password, nil
			}
		}
	}
}
