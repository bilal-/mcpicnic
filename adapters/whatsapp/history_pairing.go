package main

import (
	"context"
	"errors"
	"net"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"google.golang.org/protobuf/proto"
)

func temporaryPairDownload(err error) bool {
	var network net.Error
	var response whatsmeow.DownloadHTTPError
	return (errors.As(err, &network) && network.Timeout()) ||
		(errors.As(err, &response) && response.Response != nil && response.StatusCode >= 500 && response.StatusCode < 600)
}

// A new device can receive a download offer before its owner has granted
// historical access. Store only three short-lived encrypted media locators.
type pairingHistoryOffers struct {
	requestedIDs     map[string]bool // Outbound requests made during this window, even after expiry.
	requestedIDsFull bool
	ownerTail        ownerImportTurn // historical.mu
	grantCtx         context.Context
	cancelGrant      context.CancelFunc
	grantsClosed     bool
	ownerSeen        map[string]bool    // historical.mu
	ownerBlocks      ownerHistoryBlocks // ownerHistoryMu
	ownerPairs       snapshotPhonePairs // ownerHistoryMu, discarded with this pairing
	until            time.Time
	firstReconnect   bool
	ctx              context.Context
	cancel           context.CancelFunc
	timer            *time.Timer
	inlineIDs        map[string]bool
	byID             map[string]*waE2E.HistorySyncNotification
}

// Preserve assistant request boundaries across flight cancellation and expiry.
// Overflow conservatively excludes offers with any original message ID.
func (p *pairingHistoryOffers) rememberRequest(id string) {
	if p.requestedIDsFull {
		return
	}
	if len(p.requestedIDs) >= 256 {
		p.requestedIDsFull = true
		return
	}
	if p.requestedIDs == nil {
		p.requestedIDs = make(map[string]bool)
	}
	p.requestedIDs[id] = true
}

func (d *whatsappDevice) stopPairOffersLocked() {
	if p := d.historical.pairOffers; p != nil {
		p.cancelGrant()
		p.cancel()
		p.timer.Stop()
		d.historical.pairOffers = nil
	}
}
func (d *whatsappDevice) beginPairOffersLocked(until time.Time, reconnect bool) {
	if d.ownerClosing {
		return
	}
	d.stopPairOffersLocked()
	ctx, cancel := context.WithCancel(context.Background())
	grantCtx, cancelGrant := context.WithCancel(ctx)
	p := &pairingHistoryOffers{grantCtx: grantCtx, cancelGrant: cancelGrant, until: until, firstReconnect: reconnect, ctx: ctx, cancel: cancel, inlineIDs: make(map[string]bool), byID: make(map[string]*waE2E.HistorySyncNotification)}
	for id := range d.historical.flights {
		p.rememberRequest(id)
	}
	d.historical.pairOffers = p
	p.timer = time.AfterFunc(until.Sub(d.archive.now()), func() {
		d.historical.mu.Lock()
		defer d.historical.mu.Unlock()
		if d.historical.pairOffers == p {
			d.stopPairOffersLocked()
		}
	})
}
func (d *whatsappDevice) invalidatePairOffers() { d.invalidateGrantHistory(false) }
func (d *whatsappDevice) invalidateGrantHistory(clearSessions bool) {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.pairOffers; p != nil && d.ownerImportEnabled() {
		p.grantsClosed = true
		p.cancelGrant()
		clear(p.byID)
		clear(p.inlineIDs)
	} else {
		d.stopPairOffersLocked()
	}
	if clearSessions {
		d.clearHistorySessionsLocked()
	}
}
func (d *whatsappDevice) rememberPairOffer(id string, n *waE2E.HistorySyncNotification) bool {
	switch n.GetSyncType() {
	case waE2E.HistorySyncType_INITIAL_BOOTSTRAP, waE2E.HistorySyncType_RECENT, waE2E.HistorySyncType_FULL:
	default:
		return false
	}
	// On-demand replies must correlate with an outbound request, not pairing.
	if n.GetFullHistorySyncOnDemandRequestMetadata() != nil || n.GetPeerDataRequestSessionID() != "" {
		return false
	}
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.pairOffers
	original := n.GetOriginalMessageID()
	if h.flights[original] != nil {
		return false
	}
	if p == nil || (original != "" && (p.requestedIDsFull || p.requestedIDs[original])) || !d.archive.now().Before(p.until) || len(n.GetInitialHistBootstrapInlinePayload()) > maxCompressedHistory || n.GetFileLength() > maxCompressedHistory {
		return true
	}
	firstReconnect := p.firstReconnect
	var targets []inlinePairRecipient
	if !p.grantsClosed && len(n.GetInitialHistBootstrapInlinePayload()) > 0 {
		for grant, s := range h.sessions {
			if s.pairOpened != nil && d.archive.now().Before(s.expires) {
				targets = append(targets, inlinePairRecipient{s, d.explicitSnapshotFeeds(grant)})
			}
		}
	}
	d.scheduleOwnerPairOfferLocked(p, id, n)
	if h.pairOffers != p || p.firstReconnect != firstReconnect || p.ctx.Err() != nil || !d.archive.now().Before(p.until) {
		return true
	}
	if p.grantsClosed {
		return true
	}
	if n.InitialHistBootstrapInlinePayload != nil {
		d.consumeInlinePairOfferLocked(p, id, n, targets)
		return true
	}
	if !validDirectPath(n.GetDirectPath()) || len(n.GetMediaKey()) != 32 || len(n.GetFileSHA256()) != 32 || len(n.GetFileEncSHA256()) != 32 || len(p.byID) >= 3 || p.byID[id] != nil {
		return true
	}
	// Retain only fields required to decrypt and authenticate the referenced media.
	p.byID[id] = &waE2E.HistorySyncNotification{SyncType: n.GetSyncType().Enum(), DirectPath: proto.String(n.GetDirectPath()), FileLength: proto.Uint64(n.GetFileLength()),
		MediaKey: append([]byte(nil), n.GetMediaKey()...), FileSHA256: append([]byte(nil), n.GetFileSHA256()...), FileEncSHA256: append([]byte(nil), n.GetFileEncSHA256()...)}
	for grant, s := range h.sessions {
		if s.pairOpened != nil && d.archive.now().Before(s.expires) {
			d.consumeOfferedHistoryLocked(grant, s)
		}
	}
	return true
}

// Grant-scoped inline bytes are never queued or staged. Use the sessions captured before
// decoding, then recheck their identity, expiry and the pairing window.
type inlinePairRecipient struct {
	session *historySession
	feeds   []snapshotFeed
}

func (d *whatsappDevice) consumeInlinePairOfferLocked(p *pairingHistoryOffers, id string, n *waE2E.HistorySyncNotification, targets []inlinePairRecipient) {
	if len(n.GetInitialHistBootstrapInlinePayload()) == 0 || len(p.inlineIDs) >= 3 || p.inlineIDs[id] {
		return
	}
	if len(targets) == 0 {
		return
	}
	select {
	case historyDownloadSlots <- struct{}{}:
		defer func() { <-historyDownloadSlots }()
	default:
		return
	}
	p.inlineIDs[id] = true
	d.historical.mu.Unlock()
	blob, err := decodeHistoryChunk(p.grantCtx, d.historyPeer(), n)
	d.historical.mu.Lock()
	if err != nil || blob.SyncType == nil || int32(blob.GetSyncType()) != int32(n.GetSyncType()) {
		return
	}
	for _, target := range targets {
		d.acceptPairHistoryLocked(p, target.session, target.feeds, blob)
	}
}

func (d *whatsappDevice) acceptPairHistoryLocked(p *pairingHistoryOffers, s *historySession, feeds []snapshotFeed, blob *waHistorySync.HistorySync) {
	now := d.archive.now()
	if p.grantsClosed || d.historical.pairOffers != p || d.historical.sessions[s.grant] != s || s.expired || !now.Before(s.expires) || !now.Before(p.until) {
		return
	}
	d.mergeHistory(s, blob, "", "")
	if !s.expired {
		s.state = "received"
		d.acceptSnapshotFeedSections(feeds, blob)
	}
}

// Must be called under the history lock, from a newly authorized historical
// text operation. Ordinary message reads, directory calls and pairing do not
// call this method.
func (d *whatsappDevice) consumeOfferedHistoryLocked(grant string, s *historySession) {
	h := &d.historical
	p := h.pairOffers
	if p == nil || p.grantsClosed || !d.archive.now().Before(p.until) {
		return
	}
	peer := d.historyPeer()
	if peer == nil {
		return
	}
	if s.pairOpened == nil {
		s.pairOpened = make(map[string]time.Time)
	}
	for id, n := range p.byID {
		retryAfter, opened := s.pairOpened[id]
		if opened && (retryAfter.IsZero() || d.archive.now().Before(retryAfter)) {
			continue
		}
		select {
		case historyDownloadQueue <- struct{}{}:
		default:
			return
		}
		s.pairOpened[id] = time.Time{}
		s.offerJobs++
		feeds := d.explicitSnapshotFeeds(grant)
		go func() {
			defer func() { <-historyDownloadQueue }()
			ctx, cancel := context.WithTimeout(p.grantCtx, 20*time.Second)
			defer cancel()
			select {
			case historyDownloadSlots <- struct{}{}:
				defer func() { <-historyDownloadSlots }()
			case <-ctx.Done():
			}
			downloadErr := ctx.Err()
			if downloadErr == nil {
				blob, err := decodeHistoryChunk(ctx, peer, n)
				downloadErr = err
				if err == nil && blob.SyncType != nil && int32(blob.GetSyncType()) == int32(n.GetSyncType()) {
					h.mu.Lock()
					if ctx.Err() == nil {
						d.acceptPairHistoryLocked(p, s, feeds, blob)
					}
					h.mu.Unlock()
				}
			}
			h.mu.Lock()
			at := d.archive.now()
			if !opened && h.pairOffers == p && h.sessions[grant] == s &&
				!s.expired && at.Before(p.until) && at.Before(s.expires) && temporaryPairDownload(downloadErr) {
				s.pairOpened[id] = at.Add(15 * time.Second)
			}
			s.offerJobs--
			if s.offerJobs == 0 && s.phoneFailed && s.state == "pending" {
				s.state = "failed"
				s.retryAfter = d.archive.now().Add(15 * time.Second)
				s.wakeReaders()
			}
			h.mu.Unlock()

		}()
	}
}
