package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type historyRichRequest struct {
	state    string
	until    time.Time
	targeted bool
}

func (d *whatsappDevice) executeHistoricalItems(ctx context.Context, grant string, in opInput) (any, error) {
	j, scope, err := d.openHistoricalItemWindow(ctx, grant, &in)
	if err != nil {
		return nil, err
	}
	grant = scope.grant
	var anchor *types.MessageInfo
	var refs []types.MessageInfo
	// This operation already requires the rich-item permission on its own.
	in.shareRichRefs = true
	if in.MessageID != "" {
		// Resolve the watch’s verified PN/LID pair for the returned envelope.
		d.observedHistoryReferences(grant, &in, 0)
		item, err := d.findActionRecord(grant, scope.chat, in.MessageID)
		if err != nil {
			return nil, err
		}
		anchor = &item.info
	} else {
		// This operation requires both recent-message and phone-history access.
		// A known chat can use the same on-demand transport as an ordinary history read.
		limit := 1
		if !in.AnchorAfter.IsZero() {
			limit = historyCount + 2*actionItemCount
		}
		refs, err = d.recentHistoryReferences(ctx, grant, &in, limit)
		if len(refs) > 0 {
			anchor = &refs[0]
		}
		if err != nil {
			return nil, unavailable
		}
		if !in.AnchorAfter.IsZero() {
			saved, err := d.ownerHistoryAnchor(ctx, in)
			if err != nil {
				return nil, unavailable
			}
			if saved != nil {
				refs = append(refs, *saved)
			}
		}
	}
	requestKey := d.archive.mac("rich-history-request", scope.chat, in.MessageID, in.AnchorAfter.UTC().Format(time.RFC3339Nano))
	h := &d.historical
	now := d.archive.now()
	h.mu.Lock()
	s, _, err := d.historySessionLocked(grant, now)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	chat := s.resolveChat(scope.chat, in.directoryAltID)
	if s.blockedChats[scope.chat] || s.blockedChats[chat] || s.blockedChats[in.directoryAltID] {
		h.mu.Unlock()
		return nil, missing
	}
	if s.rich == nil {
		s.rich = make(map[string]*historyRichRequest)
	}
	state := s.rich[requestKey]
	if state != nil {
		defer h.mu.Unlock()
		return d.richHistoryResult(ctx, s, state, scope, in.historyWait)
	}
	if !in.AnchorAfter.IsZero() {
		if in.MessageID == "" {
			anchor = d.richAnchorAfter(s, chat, in.directoryAltID, refs, in.AnchorAfter)
		}
		if anchor == nil || anchor.Timestamp.Unix() <= in.AnchorAfter.Unix() {
			h.mu.Unlock()
			return map[string]string{"history_coverage": "partial", "sync_state": "failed", "request_scope": "none", "anchor_status": "unavailable"}, nil
		}
	} else if in.MessageID == "" {
		anchor = s.chatHistoryAnchor(chat, in.directoryAltID, "whatsapp_request_older_history", anchor)
	}
	request := recentHistoryRequest()
	typ := waE2E.HistorySyncType_RECENT_CONVERSATIONS_ON_DEMAND
	if anchor != nil {
		if s.blockedChats[d.archive.threadID(anchor.Chat.String())] ||
			s.blockedMessages[d.archive.messageID(anchor.Chat.String(), anchor.ID)] ||
			(directJID(anchor.Chat) && s.deletedDirect[anchor.ID]) {
			h.mu.Unlock()
			return nil, missing
		}
		request = (&whatsmeow.Client{}).BuildHistorySyncRequest(anchor, 50)
		typ = waE2E.HistorySyncType_ON_DEMAND
	}
	if len(s.rich) >= 16 {
		h.mu.Unlock()
		return nil, unavailable
	}
	state = &historyRichRequest{state: "pending", until: now.Add(historyResponseWindow), targeted: anchor != nil}
	s.rich[requestKey] = state
	h.mu.Unlock()
	onFailure := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.sessions[grant] == s && s.rich[requestKey] == state && state.state != "received" {
			state.state = "failed"
			s.wakeReaders()
		}
	}
	err = d.requestHistorySnapshot(ctx, grant, "history-rich:"+requestKey, request, typ, func(snapshot *waHistorySync.HistorySync) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.sessions[grant] != s || !d.archive.now().Before(s.expires) {
			return
		}
		d.mergeHistory(s, snapshot, scope.chat, in.directoryAltID)
		d.consumeHistoryActionItems(grant, j, s, snapshot, in.directoryAltID)
		if !s.expired {
			state.state = "received"
		}
	}, onFailure)
	if err != nil {
		onFailure()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return d.richHistoryResult(ctx, s, state, scope, in.historyWait)
}

// WhatsApp pages backward from a real message key. The closest eligible later
// message maximizes the chance that the requested item fits on the first page.
func (d *whatsappDevice) richAnchorAfter(s *historySession, chat, alternate string, refs []types.MessageInfo, after time.Time) *types.MessageInfo {
	var closest *types.MessageInfo
	consider := func(ref types.MessageInfo) {
		cid := d.archive.threadID(ref.Chat.String())
		if ref.ID == "" || ref.Timestamp.Unix() <= after.Unix() || (s.resolveChat(cid, "") != chat && cid != alternate) ||
			s.blockedChats[cid] || s.blockedMessages[d.archive.messageID(ref.Chat.String(), ref.ID)] ||
			(directJID(ref.Chat) && s.deletedDirect[ref.ID]) {
			return
		}
		if closest == nil || ref.Timestamp.Before(closest.Timestamp) || ref.Timestamp.Equal(closest.Timestamp) && ref.ID < closest.ID {
			closest = &ref
		}
	}
	for _, ref := range refs {
		consider(ref)
	}
	for _, row := range s.texts {
		consider(row.info)
	}
	return closest
}

// The caller holds the history lock. Reading status never issues another phone request.
func (d *whatsappDevice) richHistoryResult(ctx context.Context, s *historySession, state *historyRichRequest, scope actionScope, wait time.Duration) (any, error) {
	deadline := time.Now().Add(wait)
	for {
		now := d.archive.now()
		if ctx.Err() != nil || d.historical.sessions[scope.grant] != s || !now.Before(s.expires) {
			return nil, unavailable
		}
		if s.blockedChats[scope.chat] {
			return nil, missing
		}
		if state.state == "pending" && !now.Before(state.until) {
			state.state = "timed_out"
		}
		remaining := time.Until(deadline)
		if !state.targeted || state.state != "pending" || remaining <= 0 {
			return historyState{"partial", state.state}, nil
		}
		d.waitHistoryChangeLocked(ctx, s, remaining)
	}
}

// Only this history request passes earlier provider messages to rich tools.
// Both the grant and chat must match an open, explicitly authorized window.
func (d *whatsappDevice) consumeHistoryActionItems(grant string, j types.JID, s *historySession, blob *waHistorySync.HistorySync, verifiedAlternate string) {
	chat := j.String()
	cid := d.archive.threadID(chat)
	if s.expired || s.blockedChats[cid] || s.blockedChats[verifiedAlternate] {
		return
	}
	for _, c := range blob.GetConversations() {
		native, err := types.ParseJID(canonicalHistoryAddress(c.GetID()))
		if err != nil || (!matchesHistoryChat(cid, verifiedAlternate, d.archive.threadID(native.String()), "") && historyConversationAlternate(c, native) != j) || s.blockedChats[d.archive.threadID(native.String())] || c.GetLocked() || c.GetEphemeralExpiration() != 0 || c.GetAfterReadDuration() != 0 || c.GetIsParentGroup() {
			continue
		}
		// Process removals first, including chunks where a deletion record
		// precedes its original or the original was imported by an earlier chunk.
		for _, entry := range c.GetMessages() {
			w := entry.GetMessage()
			k := w.GetKey()
			if k == nil || len(k.GetID()) > 256 || !matchesHistoryJID(c, k.GetRemoteJID()) {
				continue
			}
			removed := ""
			if pm := w.GetMessage().GetProtocolMessage(); pm != nil && (pm.GetType() == waE2E.ProtocolMessage_REVOKE || pm.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT) {
				if target := pm.GetKey(); matchesHistoryJID(c, target.GetRemoteJID()) {
					removed = target.GetID()
				}
			} else if w.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE || w.GetRevokeMessageTimestamp() != 0 {
				removed = k.GetID()
			}
			if removed != "" {
				d.removeHistoricalText(s, d.archive.messageID(chat, removed))
				d.removeActionItems(j, removed, time.Time{})
			}
		}
		for i, entry := range c.GetMessages() {
			if i >= 1000 || s.expired {
				break
			}
			w := entry.GetMessage()
			k := w.GetKey()
			m := w.GetMessage()
			if m == nil || k.GetID() == "" || len(k.GetID()) > 256 || !matchesHistoryJID(c, k.GetRemoteJID()) || m.GetProtocolMessage() != nil ||
				w.GetMessageStubType() != waWeb.WebMessageInfo_UNKNOWN || w.GetEphemeralStartTimestamp() != 0 || w.GetEphemeralDuration() != 0 || w.GetEphemeralExpirationTimestamp() != 0 ||
				w.GetKeepInChat() != nil || w.GetEphemeralOutOfSync() || w.GetRevokeMessageTimestamp() != 0 || s.blockedMessages[d.archive.messageID(chat, k.GetID())] || directJID(j) && s.deletedDirect[k.GetID()] {
				continue
			}
			if w.GetMessageTimestamp() == 0 || w.GetMessageTimestamp() > uint64(d.archive.now().Add(time.Minute).Unix()) {
				continue
			}
			sender := j
			if k.GetFromMe() {
				sender = d.self.Load().jid
			} else if j.Server == types.GroupServer {
				sender, _ = types.ParseJID(canonicalHistoryAddress(k.GetParticipant()))
				if !directJID(sender) {
					sender, _ = types.ParseJID(canonicalHistoryAddress(w.GetParticipant()))
				}
				if !directJID(sender) {
					continue
				}
			}
			info := types.MessageInfo{ID: k.GetID(), Timestamp: time.Unix(int64(w.GetMessageTimestamp()), 0).UTC(),
				MessageSource: types.MessageSource{Chat: j, Sender: sender, IsGroup: j.Server == types.GroupServer, IsFromMe: k.GetFromMe()}}
			event := (&events.Message{RawMessage: m, SourceWebMsg: w, Info: info}).UnwrapRaw()
			if event.IsEdit {
				continue
			}
			d.observeGrantedActionMessage(grant, event)
		}
	}
}
