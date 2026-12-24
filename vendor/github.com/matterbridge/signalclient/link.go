//go:build signal

package signalclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/store"

	"github.com/google/uuid"
)

type lockingDeviceStore struct {
	store.DeviceStore

	statePath string
	mu        sync.Mutex
	closed    bool
	lock      *sessionLock
}

func (s *lockingDeviceStore) PutDevice(ctx context.Context, dd *store.DeviceData) error {
	if dd != nil && dd.ACI != uuid.Nil {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()

			return context.Canceled
		}

		if s.lock == nil {
			lock, err := acquireSessionLock(s.statePath, dd.ACI.String())
			if err != nil {
				s.mu.Unlock()

				return err
			}

			s.lock = lock
		}
		s.mu.Unlock()
	}

	return s.DeviceStore.PutDevice(ctx, dd)
}

func (s *lockingDeviceStore) release() {
	s.mu.Lock()
	s.closed = true
	lock := s.lock
	s.lock = nil
	s.mu.Unlock()

	if lock != nil {
		lock.Release()
	}
}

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

	lockedStore := &lockingDeviceStore{statePath: c.cred.StatePath}
	defer lockedStore.release()

	rawDB, container, err := c.openStore(ctx, c.cred.StatePath)
	if err != nil {
		return nil, "", err
	}
	defer rawDB.Close()

	lockedStore.DeviceStore = container

	respChan := signalmeow.PerformProvisioning(c.withLogCtx(ctx), lockedStore, deviceName, false)

	for {
		select {
		case <-ctx.Done():
			drainProvisioningChan(respChan)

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

const provisioningDrainTimeout = 5 * time.Second

func drainProvisioningChan(respChan <-chan signalmeow.ProvisioningResponse) {
	timer := time.NewTimer(provisioningDrainTimeout)
	defer timer.Stop()

	for {
		select {
		case _, ok := <-respChan:
			if !ok {
				return
			}
		case <-timer.C:
			return
		}
	}
}
