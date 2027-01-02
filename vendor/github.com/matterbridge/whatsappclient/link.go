package whatsappclient

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const postPairConnectTimeout = 15 * time.Second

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

	password := c.cred.Password
	if strings.TrimSpace(password) == "" {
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

	var (
		linkLockMu sync.Mutex
		linkLock   *sessionLock
		linkClosed bool
	)

	defer func() {
		linkLockMu.Lock()
		linkClosed = true
		l := linkLock
		linkLock = nil
		linkLockMu.Unlock()

		_ = rawDB.Close()

		if l != nil {
			l.Release()
		}
	}()

	linkCtx, linkCancel := context.WithCancel(ctx)

	devicePropsMu.Lock()
	store.DeviceProps.Os = new(deviceName)

	device := container.NewDevice()
	wa := whatsmeow.NewClient(device, newWALogger(c.apiLogger, "whatsmeow", &c.redactLogs))
	wa.BackgroundEventCtx = linkCtx
	wa.EnableAutoReconnect = false
	wa.PrePairCallback = func(jid types.JID, _, _ string) bool {
		linkLockMu.Lock()
		if linkClosed || ctx.Err() != nil {
			linkLockMu.Unlock()

			return false
		}
		linkLockMu.Unlock()

		lock, lockErr := acquireSessionLock(c.cred.StatePath, jid.ToNonAD().String())
		if lockErr != nil {
			return false
		}

		linkLockMu.Lock()
		if linkClosed || ctx.Err() != nil {
			linkLockMu.Unlock()
			lock.Release()

			return false
		}

		if linkLock != nil {
			linkLock.Release()
		}

		linkLock = lock
		linkLockMu.Unlock()

		return true
	}

	connectedCh := make(chan struct{}, 1)
	handlerID := wa.AddEventHandler(func(rawEvt any) {
		if _, ok := rawEvt.(*events.Connected); ok {
			select {
			case connectedCh <- struct{}{}:
			default:
			}
		}
	})

	qrChan, err := wa.GetQRChannel(linkCtx)
	if err != nil {
		wa.RemoveEventHandler(handlerID)
		devicePropsMu.Unlock()
		linkCancel()

		return nil, "", fmt.Errorf("whatsappclient: get QR channel: %w", err)
	}

	err = wa.ConnectContext(linkCtx)
	devicePropsMu.Unlock()

	if err != nil {
		wa.RemoveEventHandler(handlerID)
		linkCancel()

		return nil, "", fmt.Errorf("whatsappclient: connect for pairing: %w", err)
	}

	finalized := false
	deviceDeleted := false

	defer func() {
		if !finalized && !deviceDeleted && device.ID != nil {
			_ = container.DeleteDevice(context.WithoutCancel(ctx), device)
		}
	}()
	defer wa.Disconnect()
	defer wa.RemoveEventHandler(handlerID)
	defer linkCancel()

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

				// Allow whatsmeow's post-pairing 515 reconnect and initial prekey upload to
				// complete cleanly before disconnecting and finalizing the SQLite account row.
				waitErr := waitForPostPairConnect(ctx, connectedCh)
				if waitErr != nil {
					linkCancel()
					wa.RemoveEventHandler(handlerID)
					wa.Disconnect()

					delErr := container.DeleteDevice(context.WithoutCancel(ctx), device)
					deviceDeleted = true

					return nil, "", errors.Join(waitErr, delErr)
				}

				linkCancel()
				wa.RemoveEventHandler(handlerID)
				wa.Disconnect()

				u := deviceToUser(device)

				finalizeErr := finalizeLinkedAccount(ctx, rawDB, container, u.JID, device.ID.String(), password)
				if finalizeErr != nil {
					delErr := container.DeleteDevice(context.WithoutCancel(ctx), device)
					deviceDeleted = true

					return nil, "", errors.Join(finalizeErr, delErr)
				}

				finalized = true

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

func waitForPostPairConnect(ctx context.Context, connectedCh <-chan struct{}) error {
	timer := time.NewTimer(postPairConnectTimeout)
	defer timer.Stop()

	select {
	case <-connectedCh:
		return nil
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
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

// finalizeLinkedAccount atomically updates the account password and deletes any
// prior AD-JID device rows for the same canonical account in a single SQLite
// transaction so a failure leaves the previous device and password intact.
func finalizeLinkedAccount(ctx context.Context, rawDB *sql.DB, container *sqlstore.Container, canonicalJID, keepFullJID, password string) error {
	if strings.TrimSpace(password) == "" {
		return ErrInvalidPassword
	}

	err := ensureAuthTable(ctx, rawDB)
	if err != nil {
		return err
	}

	hash, err := hashPassword(password)
	if err != nil {
		return err
	}

	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		return fmt.Errorf("whatsappclient: list devices for replacement: %w", err)
	}

	var replacedJIDs []string

	for _, dev := range devices {
		if dev != nil && dev.ID != nil && dev.ID.ToNonAD().String() == canonicalJID && dev.ID.String() != keepFullJID {
			replacedJIDs = append(replacedJIDs, dev.ID.String())
		}
	}

	tx, err := rawDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("whatsappclient: begin link finalization tx: %w", err)
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO whatsappclient_auth (jid, password_hash) VALUES (?, ?)
		 ON CONFLICT(jid) DO UPDATE SET password_hash = excluded.password_hash`,
		canonicalJID, hash,
	)
	if err != nil {
		_ = tx.Rollback()

		return fmt.Errorf("whatsappclient: save device password: %w", err)
	}

	for _, oldJID := range replacedJIDs {
		_, delErr := tx.ExecContext(ctx, `DELETE FROM whatsmeow_device WHERE jid = ?`, oldJID)
		if delErr != nil {
			_ = tx.Rollback()

			return fmt.Errorf("whatsappclient: remove replaced device %s: %w", oldJID, delErr)
		}
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("whatsappclient: commit link finalization: %w", err)
	}

	return nil
}
