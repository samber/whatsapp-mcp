package securestore

import (
	"context"
	"database/sql"
	"errors"

	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"

	"github.com/samber/whatsapp-mcp/internal/crypto"
)

// errNoSQLContainer reports a device Apply cannot wrap: its container is not
// whatsmeow's SQL container, so no SQL store exists to wrap.
var errNoSQLContainer = errors.New("securestore: device has no whatsmeow SQL container")

// errForeignStore reports a device whose stores are neither whatsmeow's SQL
// store nor this wrapper; replacing them would change what the device does.
var errForeignStore = errors.New("securestore: device stores are not whatsmeow's SQL store")

// errBareContainer reports a device on whatsmeow's own container: it has no
// LID store factory, and whatsmeow's own LID store is one map for every
// account, which no device may be given.
var errBareContainer = errors.New("securestore: device is on whatsmeow's own container, which has no per-account LID store")

// LIDStoreFactory returns the LID store of the account with the given device
// JID: its own pairs of hidden ids and phone numbers, shared with no other
// account (store.Store.AccountLIDs).
type LIDStoreFactory func(device types.JID) wastore.LIDStore

// accountLIDs is the LID store a device holds: the factory's store of one
// device, tagged with its JID so wrap tells it from whatsmeow's shared map and
// from another account's store without writing the device.
type accountLIDs struct {
	wastore.LIDStore

	jid types.JID
}

// Container is whatsmeow's SQL container that hands out devices whose stores
// go through the wrapper. whatsmeow resets a device's stores, LID store and
// container to its own on every load and on the first save (initializeDevice),
// so each method that returns or saves a device wraps it again. Its LID map,
// Container.LIDMap, is one table and one cache for every account: no device is
// ever given it.
type Container struct {
	*sqlstore.Container

	kr   *crypto.Keyring
	lids LIDStoreFactory
	// db is the pool whatsmeow's container runs on, for the wrapper's
	// one-statement pre-key insert.
	db *sql.DB
}

var _ wastore.DeviceContainer = (*Container)(nil)

// WrapContainer returns inner handing out wrapped devices that seal with kr
// and read and write their LID pairs through lids. db must be the pool inner
// was built on: devices insert a batch of pre-keys on it in one statement.
func WrapContainer(inner *sqlstore.Container, kr *crypto.Keyring, lids LIDStoreFactory, db *sql.DB) *Container {
	return &Container{Container: inner, kr: kr, lids: lids, db: db}
}

// Apply makes dev's stores, LID store and container go through the wrapper,
// sealing with kr. It is idempotent. The device must be on a Container from
// WrapContainer, which supplies the LID stores: a device on whatsmeow's own
// container is refused. A device not yet paired (no ID) gets only the
// container: its stores appear on the first save, which wraps them.
func Apply(dev *wastore.Device, kr *crypto.Keyring) error {
	switch c := dev.Container.(type) {
	case *Container:
		return WrapContainer(c.Container, kr, c.lids, c.db).wrap(dev)
	case *sqlstore.Container:
		return errBareContainer
	default:
		return errNoSQLContainer
	}
}

// wrap points dev at c and its stores at the wrapper. A deleted device keeps
// whatsmeow's no-op stores. It decides everything before writing, so a
// refused device is left as it was, and it writes a field only when the value
// changes: a live, already wrapped device is saved from several goroutines
// at once (Device.Save from concurrent event handlers), and those saves must
// only read it.
func (c *Container) wrap(dev *wastore.Device) error {
	lids := c.lidsFor(dev)

	stores, err := c.storesFor(dev, lids)
	if err != nil {
		return err
	}

	if cur, ok := dev.Container.(*Container); !ok || cur.Container != c.Container || cur.kr != c.kr {
		dev.Container = c
	}

	if stores != nil {
		dev.SetAllStores(stores)
	}

	if lids != nil && dev.LIDs != wastore.LIDStore(lids) {
		dev.LIDs = lids
	}

	return nil
}

// lidsFor returns the LID store dev must hold, nil when it needs none: not
// paired yet (whatsmeow's own NewDevice leaves LIDs nil too, and nothing reads
// it before the pairing save, which wraps it) or deleted. It returns the
// device's current store when that already is its account's, so a live device
// is never written; otherwise a new one from the factory, never c.LIDMap.
func (c *Container) lidsFor(dev *wastore.Device) *accountLIDs {
	if dev.ID == nil || dev.Deleted {
		return nil
	}

	if cur, ok := dev.LIDs.(*accountLIDs); ok && cur.jid == *dev.ID {
		return cur
	}

	return &accountLIDs{LIDStore: c.lids(*dev.ID), jid: *dev.ID}
}

// storesFor returns the wrapped store dev must switch to, or nil when it
// needs none: not paired yet, deleted, or already wrapped with c's keyring and
// the LID store lids.
// It never writes to dev.
func (c *Container) storesFor(dev *wastore.Device, lids *accountLIDs) (*Store, error) {
	if dev.ID == nil || dev.Deleted {
		return nil, nil
	}

	switch s := dev.Sessions.(type) {
	case *Store:
		if s.kr != c.kr || s.lids != wastore.LIDStore(lids) {
			return Wrap(s.SQLStore, c.kr, lids, c.db), nil
		}

		return nil, nil
	case *sqlstore.SQLStore:
		return Wrap(s, c.kr, lids, c.db), nil
	case nil:
		return Wrap(sqlstore.NewSQLStore(c.Container, *dev.ID), c.kr, lids, c.db), nil
	default:
		return nil, errForeignStore
	}
}

// wrapAll wraps each device, stopping at the first error.
func (c *Container) wrapAll(devices []*wastore.Device) error {
	for _, dev := range devices {
		if err := c.wrap(dev); err != nil {
			return err
		}
	}

	return nil
}

// NewDevice returns a device to pair; saving it goes through c.
func (c *Container) NewDevice() *wastore.Device {
	dev := c.Container.NewDevice()
	dev.Container = c

	return dev
}

// GetDevice returns the wrapped device with jid, nil when none.
func (c *Container) GetDevice(ctx context.Context, jid types.JID) (*wastore.Device, error) {
	dev, err := c.Container.GetDevice(ctx, jid)
	if err != nil || dev == nil {
		return dev, err
	}

	if err := c.wrap(dev); err != nil {
		return nil, err
	}

	return dev, nil
}

// GetAllDevices returns every device, wrapped.
func (c *Container) GetAllDevices(ctx context.Context) ([]*wastore.Device, error) {
	devices, err := c.Container.GetAllDevices(ctx)
	if err != nil {
		return nil, err
	}

	if err := c.wrapAll(devices); err != nil {
		return nil, err
	}

	return devices, nil
}

// GetFirstDevice returns the first device, or a new one to pair, wrapped.
func (c *Container) GetFirstDevice(ctx context.Context) (*wastore.Device, error) {
	dev, err := c.Container.GetFirstDevice(ctx)
	if err != nil {
		return nil, err
	}

	if err := c.wrap(dev); err != nil {
		return nil, err
	}

	return dev, nil
}

// PutDevice saves dev, then wraps it again: whatsmeow's first save points its
// stores and container back at its own, even when the write fails.
func (c *Container) PutDevice(ctx context.Context, dev *wastore.Device) error {
	return errors.Join(c.Container.PutDevice(ctx, dev), c.wrap(dev))
}
