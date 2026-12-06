package main

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// whatsmeow uses this process-wide property when registering a new device.
// Set it once before any clients start. Reconnects use a separate login payload.
func init() {
	store.DeviceProps.Os = new("MCPicnic")
	// Before consent we can hold a short-lived encrypted download reference,
	// while an inline message body must be discarded.
	store.DeviceProps.HistorySyncConfig.InlineInitialPayloadInE2EeMsg = new(false)
}

type device interface {
	Pair(context.Context, func(string, time.Duration)) error
	Resume(context.Context) error
	Status() string
	Logout(context.Context) error
	Close()
}

type whatsappDevice struct {
	ownerWork          sync.WaitGroup
	ownerClosing       bool // historical.mu
	ownerHistoryPolicy atomic.Pointer[ownerHistoryPolicy]
	ownerHistoryMu     sync.Mutex
	historical         deviceHistory
	actions            messageActionState
	feed               deviceFeed
	observed           observedFeatures
	directory          directorySource
	groupNames         groupNames
	store              *sqlstore.Container
	client             *whatsmeow.Client
	paired             atomic.Bool
	archive            *archive
	self               atomic.Pointer[deviceIdentity]
	stopMaintenance    context.CancelFunc
	maintenanceDone    chan struct{}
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
	// whatsmeow acknowledges delivery of authenticated history notifications.
	// MCPicnic downloads their contents only after a scoped history request.
	client.ManualHistorySyncDownload = true
	history, err := openArchive(ctx, dir)
	if err != nil {
		container.Close()
		return nil, err
	}
	maintenanceCtx, stop := context.WithCancel(ctx)
	d := &whatsappDevice{directory: whatsAppDirectory{client}, store: container, client: client, archive: history, stopMaintenance: stop, maintenanceDone: make(chan struct{})}
	client.GetClientPayload = d.clientPayload
	d.setIdentity(session.GetJID(), session.GetLID())
	go func() { defer close(d.maintenanceDone); history.maintain(maintenanceCtx) }()
	d.paired.Store(session.ID != nil)
	client.AddEventHandler(func(event any) {
		if msg, ok := event.(*events.Message); ok {
			event = d.routeDeviceSentMessage(msg)
		}
		d.observeHistory(ctx, event)
		d.observeActionEvent(ctx, event)
		d.observeFeed(event)
		d.observeFeatureEvent(event)
		switch e := event.(type) {
		case *events.LoggedOut:
			d.paired.Store(false)
			d.groupNames.clear()
		case *events.PairSuccess:
			d.setIdentity(e.ID, e.LID)
			d.paired.Store(true)
		case *events.GroupInfo:
			d.groupNames.observe(e, len(e.Leave) > 0 && d.mightHaveLeftGroup(e.Leave))
		case *events.Receipt:
			d.observeReceipt(ctx, e)
		case *events.Message:
			d.indexEvent(ctx, e)
		case *events.DeleteForMe:
			d.removeIndexed(ctx, d.chatJID(e.ChatJID).String(), e.MessageID)
		case *events.ClearChat:
			d.clearIndexed(ctx, e.JID, e.Timestamp)
		case *events.DeleteChat:
			d.clearIndexed(ctx, e.JID, e.Timestamp)
		}
	})
	return d, nil
}

func (d *whatsappDevice) Pair(ctx context.Context, notify func(string, time.Duration)) error {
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
func (d *whatsappDevice) Close() {
	d.historical.mu.Lock()
	d.ownerClosing = true
	d.clearHistoryLocked()
	d.historical.mu.Unlock()
	d.ownerWork.Wait()
	d.resetMessageActions()
	d.feed.clear()
	d.resetObserved()
	d.groupNames.clear()
	d.groupNames.work.Wait() // a cancelled subject fetch returns before the socket closes
	d.client.Disconnect()
	d.stopMaintenance()
	<-d.maintenanceDone
	d.archive.db.Close()
	d.store.Close()
}
