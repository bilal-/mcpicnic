package main

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waWa6"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

type device interface {
	Pair(context.Context, string, func(string, time.Duration)) error
	Resume(context.Context) error
	Status() string
	Logout(context.Context) error
	Close()
}

type whatsappDevice struct {
	store  *sqlstore.Container
	client *whatsmeow.Client
	paired atomic.Bool
}

func openDevice(ctx context.Context, dir string) (device, error) {
	uri := url.URL{Scheme: "file", Path: filepath.Join(dir, "device.db"), RawQuery: "_foreign_keys=on&_busy_timeout=5000"}
	container, err := sqlstore.New(ctx, "sqlite3", uri.String(), waLog.Noop)
	if err != nil {
		return nil, err
	}
	session, err := container.GetFirstDevice(ctx)
	if err != nil {
		container.Close()
		return nil, err
	}
	client := whatsmeow.NewClient(session, waLog.Noop)
	client.PrePairCallback = func(types.JID, string, string) bool { return ctx.Err() == nil }
	client.BackgroundEventCtx = ctx
	client.ManualHistorySyncDownload = true
	client.DisableManualHistorySyncReceipt = true
	d := &whatsappDevice{store: container, client: client}
	d.paired.Store(session.ID != nil)
	client.AddEventHandler(func(event any) {
		switch event.(type) {
		case *events.LoggedOut:
			d.paired.Store(false)
		case *events.PairSuccess:
			d.paired.Store(true)
		}
	})
	return d, nil
}

// Configure this device before connecting. Login handshakes use the original
// payload even when the same client reconnects after a successful scan.
func (d *whatsappDevice) setPairingName(name string) error {
	props := proto.CloneOf(store.DeviceProps)
	props.Os = proto.String(name)
	encoded, err := proto.Marshal(props)
	if err != nil {
		return err
	}
	d.client.GetClientPayload = func() *waWa6.ClientPayload {
		payload := d.client.Store.GetClientPayload()
		if registration := payload.GetDevicePairingData(); registration != nil {
			registration.DeviceProps = encoded
		}
		return payload
	}
	return nil
}

func (d *whatsappDevice) Pair(ctx context.Context, deviceName string, notify func(string, time.Duration)) error {
	if err := d.setPairingName(deviceName); err != nil {
		return err
	}
	ch, err := d.client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err = d.client.ConnectContext(ctx); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case item, ok := <-ch:
			if !ok {
				return errors.New("pairing ended")
			}
			switch item.Event {
			case "code":
				notify(item.Code, item.Timeout)
			case "success":
				d.paired.Store(true)
				return nil
			case "timeout":
				return context.DeadlineExceeded
			default:
				return errors.New("pairing failed")
			}
		}
	}
}
func (d *whatsappDevice) Resume(ctx context.Context) error {
	if !d.paired.Load() {
		return nil
	}
	d.client.InitialAutoReconnect = true
	return d.client.ConnectContext(ctx)
}
func (d *whatsappDevice) Status() string {
	if !d.paired.Load() {
		return "needs_pairing"
	}
	if d.client.IsLoggedIn() && d.client.IsConnected() {
		return "ready"
	}
	return "offline"
}
func (d *whatsappDevice) Logout(ctx context.Context) error {
	if !d.paired.Load() {
		return nil
	}
	return d.client.Logout(ctx)
}
func (d *whatsappDevice) Close() { d.client.Disconnect(); d.store.Close() }
