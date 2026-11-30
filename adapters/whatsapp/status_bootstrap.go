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
	n := historyNotificationPayload(e.Message.GetProtocolMessage())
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
	// Inline Status content must never be retained before a Status read. A
	// currently open Status grant can consume a dedicated inline bundle.
	if inline := n.GetInitialHistBootstrapInlinePayload(); len(inline) > 0 {
		if len(inline) <= maxCompressedHistory && proto.Size(n)-len(inline) <= 16*1024 {
			d.readInlineStatus(n)
		}
		return true
	}
	// Before consent only the short-lived encrypted download reference is eligible.
	if proto.Size(n) > 16*1024 || n.GetFileLength() == 0 || n.GetFileLength() > maxCompressedHistory ||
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

func (d *whatsappDevice) readInlineStatus(n *waE2E.HistorySyncNotification) {
	f := &d.feed
	f.mu.Lock()
	f.cleanup(d.archive.now())
	active := make(map[feedScope]*feedSession)
	for key, session := range f.sessions {
		if key.op == feedStatuses {
			active[key] = session
		}
	}
	f.mu.Unlock()
	if len(active) == 0 {
		return
	}
	select {
	case historyDownloadSlots <- struct{}{}:
		defer func() { <-historyDownloadSlots }()
	default:
		return
	}
	// This decoder only touches the local payload when inline bytes are present.
	snapshot, err := decodeHistoryChunk(context.Background(), nil, n)
	if err != nil || snapshot.SyncType == nil || snapshot.GetSyncType() != waHistorySync.HistorySync_INITIAL_STATUS_V3 {
		return
	}
	for key, session := range active {
		d.ingestFeedSnapshot(key, session, snapshot)
	}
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

// A mixed history envelope may contribute only to a separate explicit
// historical-feed request in the same grant and watch period.
type snapshotFeed struct {
	scope feedScope
	token *byte
}

func (d *whatsappDevice) explicitSnapshotFeeds(grant string) []snapshotFeed {
	d.feed.mu.Lock()
	defer d.feed.mu.Unlock()
	var out []snapshotFeed
	for _, op := range []string{feedStatuses, feedCalls} {
		k := feedScope{grant, op}
		if s := d.feed.sessions[k]; s != nil && s.historyToken != nil && d.archive.now().Before(s.until) {
			out = append(out, snapshotFeed{k, s.historyToken})
		}
	}
	return out
}

func (d *whatsappDevice) acceptSnapshotFeedSections(feeds []snapshotFeed, blob *waHistorySync.HistorySync) {
	for _, target := range feeds {
		k := target.scope
		if k.op == feedStatuses && len(blob.GetStatusV3Messages()) == 0 || k.op == feedCalls && len(blob.GetCallLogRecords()) == 0 {
			continue
		}
		d.feed.mu.Lock()
		s := d.feed.sessions[k]
		active := s != nil && s.historyToken == target.token
		d.feed.mu.Unlock()
		if active {
			d.ingestFeedSnapshot(k, s, blob)
		}
	}
}
