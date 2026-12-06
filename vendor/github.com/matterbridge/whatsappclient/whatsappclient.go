package whatsappclient

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/sirupsen/logrus"
)

const (
	defaultDeviceName = "matterircd"
	messageChanCap    = 100
	sentCacheSize     = 256
	msgCacheSize      = 2000
)

// UsersCache holds cached WhatsApp contacts, groups, and canonical LID/phone aliases.
// Its lock is separate from Client.RWMutex so I/O never blocks cache reads.
type UsersCache struct {
	mu         sync.RWMutex
	users      map[string]*User
	lidToJID   map[string]string
	phoneToJID map[string]string
	groups     map[string]*Group
}

func newUsersCache() *UsersCache {
	return &UsersCache{
		users:      make(map[string]*User),
		lidToJID:   make(map[string]string),
		phoneToJID: make(map[string]string),
		groups:     make(map[string]*Group),
	}
}

// Client is a WhatsApp client mirroring matterclient's and signalclient's API and lifecycle.
type Client struct {
	sync.RWMutex

	cred Credentials

	User        *User
	Users       *UsersCache
	MessageChan chan *Message

	OnConnect    func()
	OnDisconnect func(err error)
	OnLinkPrompt func(qrCode string)
	OnPairCode   func(pairCode string)

	//nolint:containedctx // Tied to the lifecycle of the persistent client session, matching matterclient.
	Ctx         context.Context
	loginCancel context.CancelFunc

	connected atomic.Bool

	wa        *whatsmeow.Client
	handlerID uint32
	container *sqlstore.Container
	rawDB     *sql.DB
	lock      *sessionLock

	sentCache *lru.Cache[string, struct{}]
	msgCache  *lru.Cache[string, *ChatMessage]

	logger        *logrus.Entry
	rootLogger    *logrus.Logger
	apiLogger     *logrus.Entry
	rootAPILogger *logrus.Logger
}

// New creates a new WhatsApp client configured with cred.
func New(cred Credentials) *Client {
	rootLogger, rootAPILogger := newLoggers()
	logger := rootLogger.WithFields(logrus.Fields{"prefix": "whatsappclient"})
	apiLogger := rootAPILogger.WithFields(logrus.Fields{"prefix": "whatsappclient: API"})

	sentCache, _ := lru.New[string, struct{}](sentCacheSize)
	msgCache, _ := lru.New[string, *ChatMessage](msgCacheSize)

	return &Client{
		cred:          cred,
		Users:         newUsersCache(),
		MessageChan:   make(chan *Message, messageChanCap),
		sentCache:     sentCache,
		msgCache:      msgCache,
		rootLogger:    rootLogger,
		logger:        logger,
		rootAPILogger: rootAPILogger,
		apiLogger:     apiLogger,
	}
}

// SetLogLevel sets the log level for whatsappclient internal logging.
func (c *Client) SetLogLevel(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootLogger.SetLevel(l)
	}
}

// SetLogAPICalls sets the log level for whatsmeow / WhatsApp API call logging.
func (c *Client) SetLogAPICalls(level string) {
	l, err := logrus.ParseLevel(level)
	if err != nil {
		c.logger.Warnf("Failed to parse specified log-level '%s': %#v", level, err)
	} else {
		c.rootAPILogger.SetLevel(l)
	}
}

// Connected reports whether the client currently has an active WhatsApp WebSocket session.
func (c *Client) Connected() bool {
	return c.connected.Load()
}

// Me returns a copy of the authenticated WhatsApp account, or nil before login.
func (c *Client) Me() *User {
	c.RLock()
	defer c.RUnlock()

	if c.User == nil {
		return nil
	}

	cp := *c.User

	return &cp
}

// Login opens the persisted WhatsApp device store, connects to WhatsApp,
// hydrates contacts and groups, and starts delivering events on MessageChan.
//
//nolint:funlen
func (c *Client) Login(ctx context.Context) error {
	if strings.TrimSpace(c.cred.StatePath) == "" {
		return errors.New("whatsappclient: StatePath must be configured")
	}

	rawDB, container, err := c.openStore(ctx, c.cred.StatePath)
	if err != nil {
		return err
	}

	device, err := c.loadDevice(ctx, container, c.cred.Account)
	if err != nil {
		_ = rawDB.Close()

		return err
	}

	if device == nil || device.ID == nil {
		_ = rawDB.Close()

		return ErrNotLinked
	}

	canonicalJID := device.ID.ToNonAD().String()

	err = verifyDevicePassword(ctx, rawDB, canonicalJID, c.cred.Password)
	if err != nil {
		_ = rawDB.Close()

		return err
	}

	lock, err := acquireSessionLock(c.cred.StatePath, canonicalJID)
	if err != nil {
		_ = rawDB.Close()

		return err
	}

	loginCtx, cancel := context.WithCancel(ctx)
	wa := whatsmeow.NewClient(device, newWALogger(c.apiLogger, "whatsmeow"))

	me := deviceToUser(device)

	c.Lock()
	c.Ctx = loginCtx
	c.loginCancel = cancel
	c.lock = lock
	c.rawDB = rawDB
	c.container = container
	c.wa = wa
	c.User = me
	c.Unlock()

	c.CacheUser(me)

	handlerID := wa.AddEventHandler(c.handleWhatsAppEvent)

	c.Lock()
	c.handlerID = handlerID
	c.Unlock()

	err = wa.ConnectContext(loginCtx)
	if err != nil {
		wa.RemoveEventHandler(handlerID)
		cancel()

		_ = rawDB.Close()

		lock.Release()

		return fmt.Errorf("whatsappclient: connect: %w", err)
	}

	c.connected.Store(true)

	// Hydrate contacts from local SQLite store and joined groups from WhatsApp.
	c.SyncContacts(loginCtx)
	c.SyncGroups(loginCtx)

	return nil
}

// Logout disconnects whatsmeow, closes the SQLite store, and releases the session lock.
func (c *Client) Logout(_ context.Context) error {
	c.connected.Store(false)

	c.Lock()
	cancel := c.loginCancel
	c.loginCancel = nil
	wa := c.wa
	c.wa = nil
	handlerID := c.handlerID
	c.handlerID = 0
	rawDB := c.rawDB
	c.rawDB = nil
	lock := c.lock
	c.lock = nil
	c.Unlock()

	if cancel != nil {
		cancel()
	}

	if wa != nil {
		if handlerID != 0 {
			wa.RemoveEventHandler(handlerID)
		}

		wa.Disconnect()
	}

	if rawDB != nil {
		_ = rawDB.Close()
	}

	if lock != nil {
		lock.Release()
	}

	return nil
}

// Ping verifies that the WhatsApp WebSocket session is connected.
func (c *Client) Ping(_ context.Context) error {
	c.RLock()
	wa := c.wa
	c.RUnlock()

	if wa == nil || !wa.IsConnected() {
		return errors.New("whatsappclient: not connected")
	}

	return nil
}

func (c *Client) openStore(ctx context.Context, statePath string) (*sql.DB, *sqlstore.Container, error) {
	err := restrictStateFilePerms(statePath)
	if err != nil {
		return nil, nil, err
	}

	rawDB, err := sql.Open("sqlite3", sqliteDSN(statePath))
	if err != nil {
		return nil, nil, fmt.Errorf("whatsappclient: open sqlite store: %w", err)
	}

	rawDB.SetMaxOpenConns(1)

	container := sqlstore.NewWithDB(rawDB, "sqlite3", newWALogger(c.apiLogger, "sqlstore"))

	err = container.Upgrade(ctx)
	if err != nil {
		_ = rawDB.Close()

		return nil, nil, fmt.Errorf("whatsappclient: upgrade sqlite schema: %w", err)
	}

	_ = restrictSQLiteSidecarPerms(statePath)

	return rawDB, container, nil
}

func restrictStateFilePerms(statePath string) error {
	dir := filepath.Dir(statePath)
	if dir != "" && dir != "." {
		err := os.MkdirAll(dir, 0o700)
		if err != nil {
			return fmt.Errorf("whatsappclient: create state directory: %w", err)
		}
	}

	f, err := os.OpenFile(statePath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("whatsappclient: create state file: %w", err)
	}

	_ = f.Close()

	err = os.Chmod(statePath, 0o600)
	if err != nil {
		return fmt.Errorf("whatsappclient: chmod state file: %w", err)
	}

	return restrictSQLiteSidecarPerms(statePath)
}

func restrictSQLiteSidecarPerms(statePath string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecar := statePath + suffix

		f, err := os.OpenFile(sidecar, os.O_CREATE|os.O_RDWR, 0o600)
		if err == nil {
			_ = f.Close()
			_ = os.Chmod(sidecar, 0o600)
		}
	}

	return nil
}

func (c *Client) loadDevice(ctx context.Context, container *sqlstore.Container, account string) (*store.Device, error) {
	account = strings.TrimSpace(account)

	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		return nil, fmt.Errorf("whatsappclient: list linked devices: %w", err)
	}

	if len(devices) == 0 {
		return nil, ErrNotLinked
	}

	if account == "" {
		if len(devices) > 1 {
			return nil, errors.New("whatsappclient: multiple linked devices exist; specify account (phone number or JID) on LOGIN")
		}

		return devices[0], nil
	}

	normDigits := normalizeDigits(account)

	for _, dev := range devices {
		if dev.ID == nil {
			continue
		}

		nonAD := dev.ID.ToNonAD()
		if strings.EqualFold(dev.ID.String(), account) ||
			strings.EqualFold(nonAD.String(), account) ||
			strings.EqualFold(nonAD.User, account) ||
			(normDigits != "" && nonAD.User == normDigits) {
			return dev, nil
		}

		if !dev.LID.IsEmpty() && strings.EqualFold(dev.LID.ToNonAD().String(), account) {
			return dev, nil
		}
	}

	return nil, ErrNotLinked
}

func deviceToUser(dev *store.Device) *User {
	if dev == nil || dev.ID == nil {
		return nil
	}

	nonAD := dev.ID.ToNonAD()
	u := &User{
		JID:          nonAD.String(),
		PushName:     dev.PushName,
		BusinessName: dev.BusinessName,
		Me:           true,
	}

	if nonAD.Server == types.DefaultUserServer && nonAD.User != "" {
		u.PhoneNumber = "+" + nonAD.User
	}

	if !dev.LID.IsEmpty() {
		u.LID = dev.LID.ToNonAD().String()
	}

	return u
}

func normalizeDigits(s string) string {
	var b strings.Builder

	for i := range len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}

	return b.String()
}

func (c *Client) emit(msg *Message) {
	if msg == nil {
		return
	}

	c.RLock()
	ctx := c.Ctx
	c.RUnlock()

	if ctx == nil {
		ctx = context.Background()
	}

	select {
	case c.MessageChan <- msg:
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		c.logger.Warnf("dropping WhatsApp event %s: MessageChan full", msg.Type)
	}
}
