package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// The phone can offer a dedicated Status-only sync at pairing. Keep a short-lived
// download reference so the member has time to finish assistant consent. Only an
// authorized Status read may fetch it. Never queue a pre-consent inline payload.
type statusBundle struct {
	id           string
	expires      time.Time
	notification *waE2E.HistorySyncNotification
}

func (d *whatsappDevice) offerStatusBundle(e *events.Message) bool {
	if e == nil || e.Message == nil {
		return false
	}
	n := e.Message.GetProtocolMessage().GetHistorySyncNotification()
	if n == nil || n.SyncType == nil || n.GetSyncType() != waE2E.HistorySyncType_INITIAL_STATUS_V3 {
		return false
	}
	ident := d.self.Load()
	if ident == nil || e.Info.ID == "" || !e.Info.IsFromMe || e.Info.IsGroup || e.SourceWebMsg != nil || e.Info.Sender.Device != 0 {
		return true
	}
	own := func(j types.JID) bool { j = j.ToNonAD(); return !j.IsEmpty() && (j == ident.jid || j == ident.lid) }
	if !own(e.Info.Chat) || !own(e.Info.Sender) {
		return true
	}
	// Only hold protocol transport metadata. Inline Status bytes are consumed only
	// by on-demand requests scoped to an existing grant.
	if len(n.GetInitialHistBootstrapInlinePayload()) != 0 || proto.Size(n) > 16*1024 || n.GetFileLength() == 0 || n.GetFileLength() > maxCompressedHistory ||
		!validDirectPath(n.GetDirectPath()) || len(n.GetMediaKey()) != 32 || len(n.GetFileSHA256()) != 32 || len(n.GetFileEncSHA256()) != 32 {
		return true
	}
	f := &d.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	now := d.archive.now()
	f.cleanup(now)
	if f.bundles == nil {
		f.bundles = make(map[string]*statusBundle)
	}
	if len(f.bundles) >= 8 || f.bundles[e.Info.ID] != nil {
		return true
	}
	f.bundles[e.Info.ID] = &statusBundle{e.Info.ID, now.Add(feedTTL), proto.Clone(n).(*waE2E.HistorySyncNotification)}
	f.schedule(d.archive.now)
	return true
}

func (d *whatsappDevice) readOfferedStatus(ctx context.Context, k feedScope, s *feedSession) {
	f := &d.feed
	f.mu.Lock()
	f.cleanup(d.archive.now())
	var bundle *statusBundle
	if f.sessions[k] == s {
		if s.opened == nil {
			s.opened = make(map[string]time.Time)
		}
		for id, b := range f.bundles {
			if !s.opened[id].After(d.archive.now()) {
				bundle = b
				s.opened[id] = b.expires
				break
			}
		}
	}
	f.mu.Unlock()
	if bundle == nil {
		return
	}
	peer := d.historyPeer()
	if peer == nil {
		return
	}
	read, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	data, err := decodeHistoryChunk(read, peer, bundle.notification)
	if err != nil || data.SyncType == nil || data.GetSyncType() != waHistorySync.HistorySync_INITIAL_STATUS_V3 {
		f.mu.Lock()
		if f.sessions[k] == s {
			s.opened[bundle.id] = d.archive.now().Add(30 * time.Second)
			s.state = "failed"
		}
		f.mu.Unlock()
		return
	}
	d.ingestFeedSnapshot(k, s, data, bundle)
}

func (d *whatsappDevice) acceptActiveFeedSections(grant string, blob *waHistorySync.HistorySync) {
	for _, op := range []string{feedStatuses, feedCalls} {
		k := feedScope{grant, op}
		d.feed.mu.Lock()
		s := d.feed.sessions[k]
		d.feed.mu.Unlock()
		if s != nil {
			d.ingestFeedSnapshot(k, s, blob)
		}
	}
}
