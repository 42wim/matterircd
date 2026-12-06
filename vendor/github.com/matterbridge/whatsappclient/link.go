package whatsappclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

var devicePropsMu sync.Mutex

// Link performs secondary-device QR provisioning against WhatsApp, invoking
// OnLinkPrompt for each rotating QR payload, persisting the linked device to
// StatePath, and returning the linked user plus its generated (or configured)
// login password.
func (c *Client) Link(ctx context.Context, deviceName string) (*User, string, error) {
	return c.linkInternal(ctx, "", deviceName)
}

// LinkWithPhone performs secondary-device pairing using an 8-digit phone-number
// linking code (without scanning a QR code), invoking OnPairCode (or OnLinkPrompt
// if unset) with the code, persisting the linked device, and returning the linked
// user plus its generated (or configured) login password.
func (c *Client) LinkWithPhone(ctx context.Context, phoneNumber, deviceName string) (*User, string, error) {
	phoneNumber = strings.TrimSpace(phoneNumber)
	if phoneNumber == "" {
		return nil, "", errors.New("whatsappclient: phone number is required for phone pairing")
	}

	return c.linkInternal(ctx, phoneNumber, deviceName)
}

//nolint:funlen,gocognit,gocyclo
func (c *Client) linkInternal(ctx context.Context, phoneNumber, deviceName string) (*User, string, error) {
	if strings.TrimSpace(c.cred.StatePath) == "" {
		return nil, "", errors.New("whatsappclient: StatePath must be configured")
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

	devicePropsMu.Lock()
	store.DeviceProps.Os = new(deviceName)
	devicePropsMu.Unlock()

	device := container.NewDevice()
	wa := whatsmeow.NewClient(device, newWALogger(c.apiLogger, "whatsmeow"))

	qrChan, err := wa.GetQRChannel(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("whatsappclient: get QR channel: %w", err)
	}

	err = wa.ConnectContext(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("whatsappclient: connect for pairing: %w", err)
	}
	defer wa.Disconnect()

	pairCodeSent := false

	for {
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case evt, ok := <-qrChan:
			if !ok {
				return nil, "", errors.New("whatsappclient: pairing channel closed unexpectedly")
			}

			switch evt.Event {
			case whatsmeow.QRChannelEventCode:
				qrErr := c.handleQRCodeEvent(ctx, wa, phoneNumber, evt.Code, &pairCodeSent)
				if qrErr != nil {
					return nil, "", qrErr
				}
			case whatsmeow.QRChannelSuccess.Event:
				if device.ID == nil {
					return nil, "", errors.New("whatsappclient: pairing succeeded without device JID")
				}

				u := deviceToUser(device)

				saveErr := saveDevicePassword(ctx, rawDB, u.JID, password)
				if saveErr != nil {
					return nil, "", saveErr
				}

				return u, password, nil
			case whatsmeow.QRChannelTimeout.Event:
				return nil, "", errors.New("whatsappclient: pairing timed out")
			case whatsmeow.QRChannelClientOutdated.Event:
				return nil, "", ErrClientOutdated
			case whatsmeow.QRChannelEventError:
				if evt.Error != nil {
					return nil, "", fmt.Errorf("whatsappclient: pairing failed: %w", evt.Error)
				}

				return nil, "", errors.New("whatsappclient: pairing failed")
			default:
				if evt.Error != nil {
					return nil, "", fmt.Errorf("whatsappclient: pairing error (%s): %w", evt.Event, evt.Error)
				}
			}
		}
	}
}

func (c *Client) handleQRCodeEvent(ctx context.Context, wa *whatsmeow.Client, phoneNumber, qrCode string, pairCodeSent *bool) error {
	if phoneNumber == "" {
		if c.OnLinkPrompt != nil && qrCode != "" {
			c.OnLinkPrompt(qrCode)
		}

		return nil
	}

	if *pairCodeSent {
		return nil
	}

	*pairCodeSent = true

	code, err := wa.PairPhone(ctx, phoneNumber, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		return fmt.Errorf("whatsappclient: phone pairing failed: %w", err)
	}

	if c.OnPairCode != nil {
		c.OnPairCode(code)
	} else if c.OnLinkPrompt != nil {
		c.OnLinkPrompt(code)
	}

	return nil
}
