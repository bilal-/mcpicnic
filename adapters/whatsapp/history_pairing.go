package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// A new device can receive a download offer before its owner has granted
// historical access. Store only three short-lived encrypted media locators.
type pairingHistoryOffers struct {
	until          time.Time
	firstReconnect bool
	ctx            context.Context
	cancel         context.CancelFunc
	timer          *time.Timer
	byID           map[string]*waE2E.HistorySyncNotification
}

func (d *whatsappDevice) stopPairOffersLocked() {
	if p := d.historical.pairOffers; p != nil {
		p.cancel()
		p.timer.Stop()
		d.historical.pairOffers = nil
	}
}
func (d *whatsappDevice) beginPairOffersLocked(until time.Time, reconnect bool) {
	d.stopPairOffersLocked()
	ctx, cancel := context.WithCancel(context.Background())
	p := &pairingHistoryOffers{until: until, firstReconnect: reconnect, ctx: ctx, cancel: cancel, byID: make(map[string]*waE2E.HistorySyncNotification)}
	d.historical.pairOffers = p
	p.timer = time.AfterFunc(until.Sub(d.archive.now()), func() {
		d.historical.mu.Lock()
		defer d.historical.mu.Unlock()
		if d.historical.pairOffers == p {
			d.stopPairOffersLocked()
		}
	})
}
func (d *whatsappDevice) invalidatePairOffers() {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	d.stopPairOffersLocked()
}
func (d *whatsappDevice) rememberPairOffer(id string, n *waE2E.HistorySyncNotification) bool {
	switch n.GetSyncType() {
	case waE2E.HistorySyncType_INITIAL_BOOTSTRAP, waE2E.HistorySyncType_RECENT, waE2E.HistorySyncType_FULL:
	default:
		return false
	}
	// Inline payloads already contain history and are never staged. On-demand
	// bundles are handled exclusively by the correlated peer-request path.
	if n.InitialHistBootstrapInlinePayload != nil || n.GetFileLength() > maxCompressedHistory || !validDirectPath(n.GetDirectPath()) ||
		len(n.GetMediaKey()) != 32 || len(n.GetFileSHA256()) != 32 || len(n.GetFileEncSHA256()) != 32 || n.GetFullHistorySyncOnDemandRequestMetadata() != nil || n.GetPeerDataRequestSessionID() != "" {
		return true
	}
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.pairOffers
	if p == nil || !d.archive.now().Before(p.until) || len(p.byID) >= 3 || p.byID[id] != nil {
		return true
	}
	// Retain only fields required to decrypt and authenticate the referenced media.
	p.byID[id] = &waE2E.HistorySyncNotification{SyncType: n.GetSyncType().Enum(), DirectPath: proto.String(n.GetDirectPath()), FileLength: proto.Uint64(n.GetFileLength()),
		MediaKey: append([]byte(nil), n.GetMediaKey()...), FileSHA256: append([]byte(nil), n.GetFileSHA256()...), FileEncSHA256: append([]byte(nil), n.GetFileEncSHA256()...)}
	return true
}

// Must be called under the history lock, from a newly authorized historical
// text operation. Ordinary message reads, directory calls and pairing do not
// call this method.
func (d *whatsappDevice) consumeOfferedHistoryLocked(grant string, s *historySession) {
	h := &d.historical
	p := h.pairOffers
	if p == nil || !d.archive.now().Before(p.until) {
		return
	}
	peer := d.historyPeer()
	if peer == nil {
		return
	}
	if s.pairOpened == nil {
		s.pairOpened = make(map[string]bool)
	}
	for id, n := range p.byID {
		if s.pairOpened[id] {
			continue
		}
		select {
		case historyDownloadQueue <- struct{}{}:
		default:
			return
		}
		s.pairOpened[id] = true
		s.offerJobs++
		go func() {
			defer func() { <-historyDownloadQueue }()
			ctx, cancel := context.WithTimeout(p.ctx, 20*time.Second)
			defer cancel()
			select {
			case historyDownloadSlots <- struct{}{}:
				defer func() { <-historyDownloadSlots }()
			case <-ctx.Done():
			}
			var ok bool
			if ctx.Err() == nil {
				blob, err := decodeHistoryChunk(ctx, peer, n)
				if err == nil && blob.SyncType != nil && int32(blob.GetSyncType()) == int32(n.GetSyncType()) {
					h.mu.Lock()
					now := d.archive.now()
					if ctx.Err() == nil && h.pairOffers == p && h.sessions[grant] == s && now.Before(s.expires) && now.Before(p.until) {
						d.mergeHistory(s, blob, "")
						if !s.expired {
							s.state = "received"
							ok = true
						}
					}
					h.mu.Unlock()
				}
			}
			h.mu.Lock()
			s.offerJobs--
			if s.offerJobs == 0 && s.phoneFailed && s.state == "pending" {
				s.state = "failed"
				s.retryAfter = d.archive.now().Add(15 * time.Second)
			}
			h.mu.Unlock()
			if ok && ctx.Err() == nil {
				_ = peer.SendProtocolMessageReceipt(ctx, id, types.ReceiptTypeHistorySync)
			}
		}()
	}
}
