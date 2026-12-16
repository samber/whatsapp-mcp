package securestore

import (
	"context"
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

// Container is whatsmeow's SQL container that hands out devices whose stores
// go through the wrapper. whatsmeow resets a device's stores and container to
// its own on every load and on the first save (initializeDevice), so each
// method that returns or saves a device wraps it again.
type Container struct {
	*sqlstore.Container

	kr *crypto.Keyring
}

var _ wastore.DeviceContainer = (*Container)(nil)

// WrapContainer returns inner handing out wrapped devices that seal with kr.
func WrapContainer(inner *sqlstore.Container, kr *crypto.Keyring) *Container {
	return &Container{Container: inner, kr: kr}
}

// Apply makes dev's stores and container go through the wrapper, sealing
// with kr. It is idempotent. A device not yet paired (no ID) gets only the
// container: its stores appear on the first save, which wraps them.
func Apply(dev *wastore.Device, kr *crypto.Keyring) error {
	switch c := dev.Container.(type) {
	case *Container:
		return WrapContainer(c.Container, kr).wrap(dev)
	case *sqlstore.Container:
		return WrapContainer(c, kr).wrap(dev)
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
	stores, err := c.storesFor(dev)
	if err != nil {
		return err
	}

	if cur, ok := dev.Container.(*Container); !ok || cur.Container != c.Container || cur.kr != c.kr {
		dev.Container = c
	}

	if stores != nil {
		dev.SetAllStores(stores)
	}

	if dev.ID != nil && !dev.Deleted && dev.LIDs == nil {
		dev.LIDs = c.LIDMap
	}

	return nil
}

// storesFor returns the wrapped store dev must switch to, or nil when it
// needs none: not paired yet, deleted, or already wrapped with c's keyring.
// It never writes to dev.
func (c *Container) storesFor(dev *wastore.Device) (*Store, error) {
	if dev.ID == nil || dev.Deleted {
		return nil, nil
	}

	switch s := dev.Sessions.(type) {
	case *Store:
		if s.kr != c.kr {
			return Wrap(s.SQLStore, c.kr), nil
		}

		return nil, nil
	case *sqlstore.SQLStore:
		return Wrap(s, c.kr), nil
	case nil:
		return Wrap(sqlstore.NewSQLStore(c.Container, *dev.ID), c.kr), nil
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
