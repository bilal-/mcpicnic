package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	historyResponseWindow = 90 * time.Second
	maxCompressedHistory  = 8 << 20
	maxExpandedHistory    = 32 << 20
)

// A compressed phone snapshot may expand to several times its wire size.
var historyDownloadSlots = make(chan struct{}, 2)
var historyDownloadQueue = make(chan struct{}, 16)

type historyPeer interface {
	GenerateMessageID() types.MessageID
	SendMessage(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	DownloadToFile(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error
}

type historyFlight struct {
	feeds          []snapshotFeed
	grant, purpose string
	anchor         string
	typ            waE2E.HistorySyncType
	accept         func(*waHistorySync.HistorySync)
	failed         func()
	timer          *time.Timer
	seen           map[string]bool
	ctx            context.Context
	cancel         context.CancelFunc
}

type deviceHistory struct {
	pairOffers *pairingHistoryOffers
	mu         sync.Mutex
	peer       historyPeer // Injectable transport for protocol tests.
	flights    map[string]*historyFlight
	sessions   map[string]*historySession
}

func (d *whatsappDevice) historyPeer() historyPeer {
	if d.historical.peer != nil {
		return d.historical.peer
	}
	if d.client == nil {
		return nil
	}
	return d.client
}

// Mirror the regular WhatsApp Web on-demand request for a contact without
// local messages. Omit all oldest-message fields, including direction.
func contactHistoryRequest(j types.JID, limit int) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
		PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
			PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_HISTORY_SYNC_ON_DEMAND.Enum(),
			HistorySyncOnDemandRequest: &waE2E.PeerDataOperationRequestMessage_HistorySyncOnDemandRequest{
				ChatJID: proto.String(j.String()), OnDemandMsgCount: proto.Int32(int32(min(limit, 50))), SupportInlineResponse: proto.Bool(true),
			},
		},
	}}
}

func recentHistoryRequest() *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE.Enum(),
		PeerDataOperationRequestMessage: &waE2E.PeerDataOperationRequestMessage{
			PeerDataOperationRequestType: waE2E.PeerDataOperationRequestType_RECENT_CONVERSATIONS_ON_DEMAND_REQUEST.Enum(),
			RecentConversationsOnDemandRequest: &waE2E.PeerDataOperationRequestMessage_RecentConversationsOnDemandRequest{
				ConversationCount: proto.Uint32(50), MessagesPerConversation: proto.Uint32(50),
			},
		},
	}}
}

// Manual history downloads remain disabled except for a specifically requested
// snapshot. The outbound peer stanza ID binds replies to the exact grant and
// purpose, even if the phone returns an old response after another grant starts.
func (d *whatsappDevice) requestHistorySnapshot(ctx context.Context, grant, purpose string, msg *waE2E.Message, typ waE2E.HistorySyncType, accept func(*waHistorySync.HistorySync), failed func()) error {
	return d.sendHistorySnapshot(ctx, grant, purpose, msg, typ, accept, failed, nil)
}

func (d *whatsappDevice) sendHistorySnapshot(ctx context.Context, grant, purpose string, msg *waE2E.Message, typ waE2E.HistorySyncType, accept func(*waHistorySync.HistorySync), failed, sending func()) error {
	peer := d.historyPeer()
	identity := d.self.Load()
	if grant == "" || purpose == "" || accept == nil || failed == nil {
		return unavailable
	}
	if peer == nil || identity == nil || identity.jid.IsEmpty() {
		return accountOffline
	}
	id := peer.GenerateMessageID()
	h := &d.historical
	h.mu.Lock()
	if h.flights == nil {
		h.flights = make(map[string]*historyFlight)
	}
	if h.flights[id] != nil || id == "" {
		h.mu.Unlock()
		return unavailable
	}
	// The caller can report a timeout before the phone has finished preparing a
	// snapshot. Keep the exact IDs of bounded text-history retries eligible until
	// this grant's cache expires. A new chat anchor supersedes the previous page.
	keepReplies := purpose == "history-recent" || strings.HasPrefix(purpose, "history-older:") ||
		purpose == "history-details" || strings.HasPrefix(purpose, "history-details:") || strings.HasPrefix(purpose, "history-rich:")
	wait := historyResponseWindow
	anchor := msg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest().GetOldestMsgID()
	if keepReplies {
		session := h.sessions[grant]
		if session == nil || !d.archive.now().Before(session.expires) {
			h.mu.Unlock()
			return historySessionEnded
		}
		wait = session.expires.Sub(d.archive.now())
	} else if purpose == feedStatuses || purpose == feedCalls {
		// The feed may report a timeout while the phone is preparing a late
		// reply. The callback additionally checks the exact feed session.
		wait = feedTTL
	}
	for previousID, f := range h.flights {
		if f.grant == grant && f.purpose == purpose && (!keepReplies || f.anchor != anchor) {
			f.timer.Stop()
			f.cancel()
			delete(h.flights, previousID)
		}
	}
	if len(h.flights) >= 16 {
		h.mu.Unlock()
		return historyBusy
	}
	lifetime, cancel := context.WithCancel(context.Background())
	f := &historyFlight{grant: grant, purpose: purpose, anchor: anchor, typ: typ, accept: accept, failed: failed, ctx: lifetime, cancel: cancel, seen: make(map[string]bool)}
	if purpose == "history-recent" || purpose == "history-details" {
		f.feeds = d.explicitSnapshotFeeds(grant)
	}
	h.flights[id] = f
	if p := h.pairOffers; p != nil {
		p.rememberRequest(id)
	}
	f.timer = time.AfterFunc(wait, func() { d.finishHistoryFlight(id, f) })
	h.mu.Unlock()
	// SendPeerMessage uses the same destination and Peer flag. Supplying our
	// stanza ID explicitly lets us register the callback before the phone replies.
	if sending != nil {
		sending()
	}
	_, err := peer.SendMessage(ctx, identity.jid.ToNonAD(), msg, whatsmeow.SendRequestExtra{ID: id, Peer: true, Timeout: 10 * time.Second})
	if err != nil {
		d.finishHistoryFlight(id, f)
		return phoneRequestFailed
	}
	return nil
}

func (d *whatsappDevice) finishHistoryFlight(id string, f *historyFlight) {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.flights[id] == f {
		f.timer.Stop()
		f.cancel()
		delete(h.flights, id)
	}
}

func (d *whatsappDevice) observeHistory(ctx context.Context, event any) {
	switch e := event.(type) {
	case *events.PairSuccess:
		d.historical.mu.Lock()
		d.beginPairOffersLocked(d.archive.now().Add(historyCacheLifetime), true)
		d.historical.mu.Unlock()
	case *events.Disconnected:
		d.historical.mu.Lock()
		// The library normally reconnects once immediately after pairing.
		// Owner consent predates the QR. Keep the same bounded window, queued
		// owner downloads and deletion masks across that first reconnect only.
		// Grant-scoped locators, reads and responses still end at disconnect.
		if p := d.historical.pairOffers; p != nil && p.firstReconnect && d.ownerImportEnabled() && d.archive.now().Before(p.until) {
			p.firstReconnect = false
			clear(p.byID)
			clear(p.inlineIDs)
			d.clearHistorySessionsLocked()
			d.historical.mu.Unlock()
			return
		}
		var until time.Time
		if p := d.historical.pairOffers; p != nil && p.firstReconnect && len(p.byID) == 0 && len(p.inlineIDs) == 0 {
			until = p.until
		}
		d.clearHistoryLocked()
		if d.archive.now().Before(until) {
			d.beginPairOffersLocked(until, false)
		}
		d.historical.mu.Unlock()
	case *events.LoggedOut:
		d.clearHistory()
		d.forgetOwnerScope(false)
	case *events.PrivacySettings:
		d.invalidatePairOffers()
		// Audience, invitations and receipt choices are independent of the
		// owner's existing local chat history. A signal with no known category
		// identifies no applicable boundary and cannot be scoped safely.
		if !(e.GroupAddChanged || e.LastSeenChanged || e.StatusChanged || e.ProfileChanged || e.ReadReceiptsChanged || e.OnlineChanged || e.CallAddChanged || e.MessagesChanged || e.DefenseChanged || e.StickersChanged) {
			d.forgetOwnerScope(false)
		}
	case *events.Blocklist:
		d.invalidatePairOffers()
		d.observeOwnerBlocks(e)
	case *events.AppState:
		if e.SyncActionValue != nil && (e.GetChatLockSettings() != nil || e.GetLockChatAction() != nil) {
			d.invalidateGrantHistory(true)
			action := e.GetLockChatAction()
			if e.GetChatLockSettings() != nil || action == nil {
				d.forgetOwnerScope(false)
				return
			}
			if action.Locked != nil && !action.GetLocked() {
				return
			}
			if len(e.Index) == 2 && e.Index[0] == "lock" {
				if j, err := types.ParseJID(canonicalHistoryAddress(e.Index[1])); err == nil && j.User != "" && j == j.ToNonAD() && (directJID(j) || j.Server == types.GroupServer) {
					d.forgetOwnerItem(j, "", true)
					return
				}
			}
			d.forgetOwnerScope(false)
		}
	case *events.GroupInfo:
		if e.Ephemeral != nil || e.Delete != nil || len(e.Leave) > 0 {
			d.invalidatePairOffers()
			if e.Delete != nil || e.Ephemeral != nil && (e.Ephemeral.IsEphemeral || e.Ephemeral.DisappearingTimer > 0) || d.mightHaveLeftGroup(e.Leave) {
				d.forgetOwnerItem(e.JID, "", true)
			}
		}
	case *events.ClearChat:
		d.invalidatePairOffers()
		d.forgetHistoryChat(e.JID)
	case *events.DeleteChat:
		d.invalidatePairOffers()
		d.forgetHistoryChat(e.JID)
	case *events.DeleteForMe:
		d.invalidatePairOffers()
		d.forgetHistoryMessage(e.ChatJID, e.MessageID)
	case *events.Message:
		if e == nil || e.Message == nil {
			return
		}
		pm := e.Message.GetProtocolMessage()
		if pm.GetHistorySyncNotification() != nil {
			if n := historyNotificationPayload(pm); n != nil {
				d.receiveHistoryNotification(ctx, e, n)
			}
			return
		}
		if pm != nil && pm.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SETTING {
			d.invalidatePairOffers()
			if pm.EphemeralExpiration == nil || pm.GetEphemeralExpiration() > 0 || pm.GetAfterReadDuration() != 0 {
				d.forgetOwnerItem(e.Info.Chat, "", true)
			}
		} else if pm != nil && pm.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SYNC_RESPONSE && (pm.GetEphemeralExpiration() != 0 || pm.GetAfterReadDuration() != 0) && d.validPrimaryTimerSync(ctx, e, pm) {
			d.invalidatePairOffers()
			d.forgetOwnerItem(e.Info.Chat, "", true)
		}
		if pm != nil && (pm.GetType() == waE2E.ProtocolMessage_REVOKE || pm.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT) {
			d.invalidatePairOffers()
			d.forgetHistoryMessage(e.Info.Chat, pm.GetKey().GetID())
		} else if e.IsEdit || e.Info.Edit != types.EditAttributeEmpty {
			d.invalidatePairOffers()
			d.forgetHistoryMessage(e.Info.Chat, e.Info.ID)
		}
	}
}

// The protocol type is optional. The typed payload identifies a notification
// when the sender omits the enum, matching whatsmeow's delivery handling.
func historyNotificationPayload(pm *waE2E.ProtocolMessage) *waE2E.HistorySyncNotification {
	if pm != nil && pm.Type != nil && pm.GetType() != waE2E.ProtocolMessage_HISTORY_SYNC_NOTIFICATION {
		return nil
	}
	return pm.GetHistorySyncNotification()
}

func (d *whatsappDevice) receiveHistoryNotification(ctx context.Context, e *events.Message, n *waE2E.HistorySyncNotification) {
	identity := d.self.Load()
	if identity == nil || !e.Info.IsFromMe || e.Info.ID == "" || len(e.Info.ID) > 256 || e.SourceWebMsg != nil || n.SyncType == nil {
		return
	}
	// Peer messages are from the account's primary device to itself.
	from := e.Info.Sender.ToNonAD()
	chat := e.Info.Chat.ToNonAD()
	if e.Info.IsGroup || chat.IsEmpty() || (chat != identity.jid && chat != identity.lid) {
		return
	}
	if e.Info.Sender.Device != 0 || from.IsEmpty() || (from != identity.jid && from != identity.lid) {
		return
	}
	oversize := n.GetFileLength() > maxCompressedHistory || len(n.GetInitialHistBootstrapInlinePayload()) > maxCompressedHistory ||
		proto.Size(n)-len(n.GetInitialHistBootstrapInlinePayload()) > 32768
	if !oversize && d.rememberPairOffer(e.Info.ID, n) {
		return
	}
	h := &d.historical
	h.mu.Lock()
	var flight *historyFlight
	for _, id := range []string{n.GetOriginalMessageID(), n.GetPeerDataRequestSessionID(), n.GetFullHistorySyncOnDemandRequestMetadata().GetRequestID()} {
		if candidate := h.flights[id]; candidate != nil && candidate.typ == n.GetSyncType() {
			if flight != nil && candidate != flight {
				h.mu.Unlock()
				return
			}
			flight = candidate
		}
	}
	if flight == nil || flight.seen[e.Info.ID] || len(flight.seen) >= 100 {
		h.mu.Unlock()
		return
	}
	flight.seen[e.Info.ID] = true
	h.mu.Unlock()
	msgID := e.Info.ID
	if oversize {
		d.failHistoryChunk(flight, msgID)
		return
	}
	if len(n.GetInitialHistBootstrapInlinePayload()) > 0 {
		d.readHistoryNotification(ctx, flight, msgID, n)
		return
	}
	// The provider dispatches events synchronously. A stalled CDN transfer
	// must not delay live receipts, revocations or subsequent socket events.
	select {
	case historyDownloadQueue <- struct{}{}:
		notification := proto.Clone(n).(*waE2E.HistorySyncNotification)
		go func() {
			defer func() { <-historyDownloadQueue }()
			d.readHistoryNotification(ctx, flight, msgID, notification)
		}()
	default:
		d.failHistoryChunk(flight, msgID)
	}
}

// A correlated reply that could not be processed is different from silence.
// Release the event ID for redelivery; a later valid chunk can still succeed.
func (d *whatsappDevice) failHistoryChunk(flight *historyFlight, msgID string) {
	d.historical.mu.Lock()
	delete(flight.seen, msgID)
	d.historical.mu.Unlock()
	if flight.ctx.Err() == nil {
		flight.failed()
	}
}

func (d *whatsappDevice) readHistoryNotification(ctx context.Context, flight *historyFlight, msgID string, n *waE2E.HistorySyncNotification) {
	peer := d.historyPeer()
	if peer == nil {
		d.failHistoryChunk(flight, msgID)
		return
	}
	downloadCtx, cancel := context.WithTimeout(flight.ctx, 20*time.Second)
	stop := context.AfterFunc(ctx, cancel)
	defer func() { stop(); cancel() }()
	select {
	case historyDownloadSlots <- struct{}{}:
		defer func() { <-historyDownloadSlots }()
	case <-downloadCtx.Done():
		d.failHistoryChunk(flight, msgID)
		return
	}
	blob, err := decodeHistoryChunk(downloadCtx, peer, n)
	if err != nil || downloadCtx.Err() != nil || blob.SyncType == nil || int32(blob.GetSyncType()) != int32(n.GetSyncType()) {
		d.failHistoryChunk(flight, msgID)
		return
	}
	flight.accept(blob)
	if len(flight.feeds) > 0 && downloadCtx.Err() == nil {
		d.acceptSnapshotFeedSections(flight.feeds, blob)
	}
}

func decodeHistoryChunk(ctx context.Context, peer historyPeer, n *waE2E.HistorySyncNotification) (*waHistorySync.HistorySync, error) {
	compressed := n.GetInitialHistBootstrapInlinePayload()
	if len(compressed) == 0 {
		if n.GetFileLength() > maxCompressedHistory || !validDirectPath(n.GetDirectPath()) || len(n.GetMediaKey()) != 32 || len(n.GetFileEncSHA256()) != 32 || len(n.GetFileSHA256()) != 32 {
			return nil, errors.New("invalid history download metadata")
		}
		// Limit the network sink independently of the declared file size. The SDK
		// verifies the ciphertext and plaintext hashes while decrypting in place.
		file := &boundedMediaFile{limit: maxCompressedHistory + 32}
		if err := peer.DownloadToFile(ctx, n, file); err != nil {
			return nil, err
		}
		compressed = file.data
	}
	if len(compressed) > maxCompressedHistory {
		return nil, errors.New("history chunk too large")
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, maxExpandedHistory+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxExpandedHistory {
		return nil, errors.New("expanded history too large")
	}
	var snapshot waHistorySync.HistorySync
	if err = (proto.UnmarshalOptions{RecursionLimit: 64}).Unmarshal(raw, &snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}
