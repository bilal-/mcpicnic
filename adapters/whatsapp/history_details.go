package main

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
)

type historyChatDetail struct {
	source       historyDetailScope
	alternate    string  // verified other address, set only on response copies
	ID           string  `json:"conversation_id"`
	Label        string  `json:"label"`
	Archived     *bool   `json:"archived,omitempty"`
	Pinned       *bool   `json:"pinned,omitempty"`
	MarkedUnread *bool   `json:"marked_unread,omitempty"`
	UnreadCount  *uint32 `json:"unread_count,omitempty"`
	Muted        *bool   `json:"muted,omitempty"`
	MutedUntil   *uint64 `json:"mute_end_unix,omitempty"`
}
type historyRecipient struct {
	ID    string    `json:"participant_id"`
	Label string    `json:"label,omitempty"`
	jid   types.JID // used only to look up a saved contact name
	// peer marks the other person in a direct chat; unnamed marks a recipient
	// WhatsApp sent no name for, whose label is empty or the phone number.
	peer, unnamed bool
}
type historyReceipt struct {
	historyRecipient
	DeliveredAt string `json:"delivered_at,omitempty"`
	ReadAt      string `json:"read_at,omitempty"`
	PlayedAt    string `json:"played_at,omitempty"`
}
type historyReaction struct {
	historyRecipient
	Text string `json:"emoji"`
}
type historyMessageDetail struct {
	source      historyDetailScope
	ID          string            `json:"message_id"`
	Chat        string            `json:"conversation_id"`
	Starred     *bool             `json:"starred,omitempty"`
	PinnedUntil string            `json:"pinned_until,omitempty"`
	Receipts    []historyReceipt  `json:"observed_receipts,omitempty"`
	Reactions   []historyReaction `json:"observed_reactions,omitempty"`
}
type historyDetailRequest struct {
	state    string
	until    time.Time
	observed string
}

type historyDetailScope struct {
	chat, message string
}

type historyMetadata struct {
	requests     map[historyDetailScope]*historyDetailRequest
	chats        map[string]historyChatDetail
	messages     map[string]historyMessageDetail
	participants int
}
type historyDetailsPage struct {
	historyState
	ObservedAt     string                 `json:"observed_at,omitempty"`
	TargetObserved *bool                  `json:"target_observed,omitempty"`
	Chats          []historyChatDetail    `json:"chats"`
	Messages       []historyMessageDetail `json:"messages"`
	Cursor         string                 `json:"next_cursor,omitempty"`
}

func (d *whatsappDevice) executeHistoryDetails(ctx context.Context, grant string, in opInput) (any, error) {
	page, err := d.historyDetailsLocked(ctx, grant, in)
	if err != nil || in.Conversation != "" || !in.shareReadIDs {
		return page, err
	}
	// An account-wide list can name placeholder chats from the caller's own
	// recent index, looked up after the history lock is released.
	result := page.(historyDetailsPage)
	result.Chats = slices.Clone(result.Chats)
	for i, c := range result.Chats {
		if placeholderLabel(c.Label, c.ID) {
			label := d.archive.threadLabel(ctx, c.ID)
			if label == "" && c.alternate != "" {
				label = d.archive.threadLabel(ctx, c.alternate)
			}
			if label != "" {
				result.Chats[i].Label = label
			}
		}
	}
	return result, nil
}

func (d *whatsappDevice) historyDetailsLocked(ctx context.Context, grant string, in opInput) (any, error) {
	if in.MessageID != "" && in.Conversation == "" || in.Limit < 1 || in.Limit > 100 {
		return nil, invalid
	}
	var indexed []types.MessageInfo
	if in.Conversation != "" && in.shareReadIDs {
		var err error
		limit := 1
		if in.MessageID != "" {
			limit = historyCount
		}
		if in.Cursor != "" {
			limit = 0
		}
		indexed, err = d.recentHistoryReferences(ctx, grant, &in, limit)
		if err != nil {
			return nil, unavailable
		}
	}
	// The caller's own chat name from the recent index, which this request may
	// read. It replaces a placeholder only in this response.
	// The verified alternate address can hold the name when the index saw
	// the chat under its other address.
	var indexLabel string
	if in.Conversation != "" && in.shareReadIDs {
		indexLabel = d.archive.threadLabel(ctx, in.Conversation)
		if indexLabel == "" && in.directoryAltID != "" {
			indexLabel = d.archive.threadLabel(ctx, in.directoryAltID)
		}
	}
	h := &d.historical
	now := d.archive.now()
	h.mu.Lock()
	s, _, err := d.historySessionLocked(grant, now)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	original := in.Conversation
	in.Conversation = s.resolveChat(original, in.directoryAltID)
	if in.Conversation != "" && (s.blockedChats[original] || s.blockedChats[in.Conversation] || s.blockedChats[in.directoryAltID]) {
		h.mu.Unlock()
		return nil, missing
	}
	if s.details == nil {
		s.details = &historyMetadata{requests: make(map[historyDetailScope]*historyDetailRequest), chats: make(map[string]historyChatDetail), messages: make(map[string]historyMessageDetail)}
	}
	meta := s.details
	account := historyDetailScope{}
	key := historyDetailScope{in.Conversation, in.MessageID}
	// A phone can identify a PN/LID counterpart after the initial request.
	// Reuse the same bounded request even if its chat ID was canonicalized.
	for prior := range meta.requests {
		if prior.message == key.message && s.resolveChat(prior.chat, "") == key.chat {
			key = prior
			break
		}
	}
	anchor, nativeTarget := d.detailAnchor(s, in, indexed)
	messageID := d.detailMessageID(s, in.Conversation, in.MessageID, nativeTarget)
	if in.MessageID != "" && s.detailMessageBlocked(in.MessageID, messageID, nativeTarget) {
		h.mu.Unlock()
		return nil, missing
	}
	if meta.requests[key] == nil {
		if anchor == nil {
			// Without a later reference a request before the target cannot
			// fetch the target. Reuse one account snapshot in that case.
			key = account
		}
		if source, ok := meta.observationSource(in.Conversation, messageID); ok {
			// Reuse the snapshot that supplied this precise target.
			key = source
		}
	}
	req := meta.requests[key]
	first := req == nil
	if first {
		if key != account && len(meta.requests) >= 16 {
			h.mu.Unlock()
			return nil, historyBusy
		}
		req = &historyDetailRequest{state: "pending", until: now.Add(historyResponseWindow)}
		meta.requests[key] = req
	}
	if req.state == "pending" && !now.Before(req.until) {
		req.state = "timed_out"
	}
	h.mu.Unlock()
	if first {
		packet := recentHistoryRequest()
		typ := waE2E.HistorySyncType_RECENT_CONVERSATIONS_ON_DEMAND
		purpose := "history-details"
		if key != account {
			packet = (&whatsmeow.Client{}).BuildHistorySyncRequest(anchor, 50)
			typ = waE2E.HistorySyncType_ON_DEMAND
			purpose += ":" + d.archive.mac("history-detail-request", key.chat, key.message)
		}
		onFailure := func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.sessions[grant] == s && !s.expired && req.state != "received" {
				req.state = "failed"
				s.wakeReaders()
			}
		}
		err = d.requestHistorySnapshot(ctx, grant, purpose, packet, typ, func(snapshot *waHistorySync.HistorySync) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.sessions[grant] != s || !d.archive.now().Before(s.expires) {
				return
			}
			d.mergeHistory(s, snapshot, key.chat, in.directoryAltID)
			if s.expired {
				return
			}
			d.mergeHistoryDetails(s, grant, snapshot, key, in.directoryAltID)
			req.state = "received"
			req.observed = d.archive.now().UTC().Format(time.RFC3339Nano)
			if key == account && s.seq == 0 {
				s.state = "received"
			}
		}, onFailure)
		if err != nil {
			onFailure()
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	deadline := in.historyDeadline()
	for in.historyWait > 0 && key != account && in.Cursor == "" && req.state == "pending" && h.sessions[grant] == s && !s.expired && !s.blockedChats[key.chat] && !s.detailMessageBlocked(in.MessageID, messageID, nativeTarget) && ctx.Err() == nil {
		remaining := min(time.Until(deadline), req.until.Sub(d.archive.now()), s.expires.Sub(d.archive.now()))
		if remaining <= 0 {
			break
		}
		d.waitHistoryChangeLocked(ctx, s, remaining)
	}
	if ctx.Err() != nil {
		return nil, unavailable
	}
	if req.state == "pending" && !d.archive.now().Before(req.until) {
		req.state = "timed_out"
	}
	if h.sessions[grant] != s || !d.archive.now().Before(s.expires) {
		return nil, historySessionEnded
	}
	in.Conversation = s.resolveChat(in.Conversation, in.directoryAltID)
	messageID = d.detailMessageID(s, in.Conversation, in.MessageID, nativeTarget)
	if s.blockedChats[original] || s.blockedChats[in.Conversation] || s.blockedChats[in.directoryAltID] || s.detailMessageBlocked(in.MessageID, messageID, nativeTarget) {
		return nil, missing
	}
	scope := d.archive.mac("phone-history-details", grant, s.id, in.Conversation, in.MessageID)
	pos, err := d.archive.position(scope, in.Cursor)
	if err != nil {
		return nil, err
	}
	result := historyDetailsPage{historyState: historyState{"partial", req.state}, ObservedAt: req.observed, Chats: []historyChatDetail{}, Messages: []historyMessageDetail{}}
	if req.state == "received" && in.Conversation != "" {
		source, observed := meta.observationSource(in.Conversation, messageID)
		if observed {
			result.ObservedAt = meta.requests[source].observed
		}
		result.TargetObserved = &observed
	}
	ids := []string{}
	if in.Conversation == "" {
		for id := range meta.chats {
			if id > pos.ID {
				ids = append(ids, id)
			}
		}
	} else {
		if chat, ok := meta.chats[in.Conversation]; ok && in.Cursor == "" {
			result.Chats = append(result.Chats, chat)
		}
		for id, m := range meta.messages {
			if id > pos.ID && m.Chat == in.Conversation && (messageID == "" || messageID == id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	if len(ids) > in.Limit {
		ids = ids[:in.Limit]
		result.Cursor = d.archive.cursor(scope, position{ID: ids[len(ids)-1]})
	}
	nowString := d.archive.now().UTC()
	for _, id := range ids {
		if in.Conversation == "" {
			chat := meta.chats[id]
			if alt := s.chats[id].alternate; alt != "" && !s.conflictingHistoryPeer(id, alt) && !s.conflictingHistoryPeer(alt, id) {
				chat.alternate = alt
			}
			result.Chats = append(result.Chats, chat)
			continue
		}
		m := meta.messages[id]
		if until, err := time.Parse(time.RFC3339Nano, m.PinnedUntil); err == nil && !until.After(nowString) {
			m.PinnedUntil = ""
		}
		result.Messages = append(result.Messages, m)
	}
	// The phone can report a direct chat under its other verified address, so
	// the reply uses the phone's IDs, like the other history tools. The
	// caller's own index name still applies when the pair is verified.
	if in.Conversation != "" && (original == in.Conversation ||
		!s.conflictingHistoryPeer(original, in.Conversation) && !s.conflictingHistoryPeer(in.Conversation, original)) {
		// Later pages omit the chat row, so pass the phone's chat name too.
		phoneLabel := meta.chats[in.Conversation].Label
		if placeholderLabel(phoneLabel, in.Conversation) {
			phoneLabel = ""
		}
		labelHistoryDetails(&result, phoneLabel, indexLabel)
	}
	return result, nil
}

// labelHistoryDetails replaces placeholder names in a one-chat response, using
// the phone's chat name first and then the recent index's. It works on copies,
// so the session keeps its own labels for later calls.
func labelHistoryDetails(result *historyDetailsPage, phoneLabel, indexLabel string) {
	label := cmp.Or(phoneLabel, indexLabel)
	for i, c := range result.Chats {
		if placeholderLabel(c.Label, c.ID) && label != "" {
			c.Label = label
		}
		result.Chats[i] = c
	}
	for i, m := range result.Messages {
		if label != "" {
			m.Receipts = slices.Clone(m.Receipts)
			for j := range m.Receipts {
				if r := &m.Receipts[j]; r.peer && r.unnamed {
					r.Label = label
				}
			}
			m.Reactions = slices.Clone(m.Reactions)
			for j := range m.Reactions {
				if r := &m.Reactions[j]; r.peer && r.unnamed {
					r.Label = label
				}
			}
		}
		result.Messages[i] = m
	}
}

func (s *historySession) detailMessageBlocked(id, canonical string, native *types.MessageInfo) bool {
	return s.blockedMessages[id] || s.blockedMessages[canonical] || native != nil && directJID(native.Chat) && s.deletedDirect[native.ID]
}

func (meta *historyMetadata) observationSource(chat, message string) (historyDetailScope, bool) {
	if message == "" {
		c, ok := meta.chats[chat]
		return c.source, ok
	}
	m, ok := meta.messages[message]
	return m.source, ok && m.Chat == chat
}

// Find the closest strictly later key for a known message. Native history
// uses whole seconds and excludes the anchor. For an unknown target the latest
// eligible key offers a partial page; only a returned matching row is evidence.
func (d *whatsappDevice) detailAnchor(s *historySession, in opInput, indexed []types.MessageInfo) (*types.MessageInfo, *types.MessageInfo) {
	if in.Conversation == "" {
		return nil, nil
	}
	refs := make([]types.MessageInfo, 0, len(indexed))
	var target *types.MessageInfo
	add := func(info types.MessageInfo, id string) {
		cid := d.archive.threadID(info.Chat.String())
		if (s.resolveChat(cid, "") != in.Conversation && cid != in.directoryAltID) || s.blockedChats[cid] {
			return
		}
		if id == in.MessageID {
			target = &info
		}
		if s.blockedMessages[id] || directJID(info.Chat) && s.deletedDirect[info.ID] {
			return
		}
		refs = append(refs, info)
	}
	for _, ref := range indexed {
		add(ref, d.archive.messageID(ref.Chat.String(), ref.ID))
	}
	for id, row := range s.texts {
		if row.row.Conversation == in.Conversation {
			add(row.info, id)
		}
	}
	var anchor *types.MessageInfo
	for i := range refs {
		ref := &refs[i]
		if target != nil {
			if ref.Timestamp.Unix() <= target.Timestamp.Unix() || ref.ID == target.ID {
				continue
			}
			if anchor == nil || ref.Timestamp.Before(anchor.Timestamp) || ref.Timestamp.Equal(anchor.Timestamp) && ref.ID < anchor.ID {
				anchor = ref
			}
		} else if anchor == nil || ref.Timestamp.After(anchor.Timestamp) || ref.Timestamp.Equal(anchor.Timestamp) && ref.ID < anchor.ID {
			anchor = ref
		}
	}
	return anchor, target
}

func (d *whatsappDevice) detailMessageID(s *historySession, chat, id string, native *types.MessageInfo) string {
	if native != nil {
		if c, ok := s.chats[chat]; ok {
			return d.archive.messageID(c.jid.String(), native.ID)
		}
	}
	return id
}

func (d *whatsappDevice) mergeHistoryDetails(s *historySession, grant string, blob *waHistorySync.HistorySync, scope historyDetailScope, verifiedAlternate string) {
	onlyChat := scope.chat
	if onlyChat != "" && (s.blockedChats[onlyChat] || s.blockedChats[verifiedAlternate]) {
		return
	}
	meta := s.details
	now := d.archive.now()
	// Provider push names are display labels, not authentication or identity.
	names := make(map[string]string)
	for _, p := range blob.GetPushnames() {
		if len(names) >= 5000 {
			break
		}
		names[p.GetID()] = bounded(p.GetPushname(), 192)
	}
	for _, c := range blob.GetConversations() {
		j, err := types.ParseJID(canonicalHistoryAddress(c.GetID()))
		if err != nil {
			continue
		}
		j = d.chatJID(j)
		cid := d.archive.threadID(j.String())
		alt := historyConversationAlternate(c, j)
		if !matchesHistoryChat(onlyChat, verifiedAlternate, cid, d.archive.threadID(alt.String())) {
			continue
		}
		chat, ok := s.chats[cid]
		if !ok {
			continue
		}
		settings := historyChatDetail{source: scope, ID: cid, Label: chat.Label, Archived: c.Archived, MarkedUnread: c.MarkedAsUnread, UnreadCount: c.UnreadCount}
		if c.MuteEndTime != nil {
			ends := c.GetMuteEndTime()
			muted := ends > uint64(now.Unix())
			settings.Muted = &muted
			if ends <= 1<<53-1 {
				settings.MutedUntil = c.MuteEndTime
			}
		}
		if c.Pinned != nil {
			pinned := c.GetPinned() != 0
			settings.Pinned = &pinned
		}
		meta.chats[cid] = settings
		// The other person in a direct chat; never the self-chat.
		self := d.self.Load()
		direct := j.Server != types.GroupServer && (self == nil || j != self.jid && j != self.lid)
		for _, event := range c.GetMessages() {
			w := event.GetMessage()
			k := w.GetKey()
			if k.GetID() == "" || !matchesHistoryJID(c, k.GetRemoteJID()) {
				continue
			}
			id := d.archive.messageID(j.String(), k.GetID())
			if _, ok := s.texts[id]; !ok || historicalBody(w) == "" {
				continue
			}
			detail := historyMessageDetail{source: scope, ID: id, Chat: cid, Starred: w.Starred}
			if old, ok := meta.messages[id]; ok {
				meta.participants -= len(old.Receipts) + len(old.Reactions)
			}
			if pin := w.GetPinInChat(); pin != nil && pin.GetType() == waWeb.PinInChat_PIN_FOR_ALL {
				store := pin.GetMessageAddOnContextInfo()
				ts := pin.GetServerTimestampMS()
				if ts == 0 {
					ts = pin.GetSenderTimestampMS()
				}
				sec := store.GetMessageAddOnDurationInSecs()
				keyChat := pin.GetKey().GetRemoteJID()
				if ts > 0 && ts <= now.Add(time.Minute).UnixMilli() && sec > 0 && (keyChat == "" || canonicalHistoryAddress(keyChat) == canonicalHistoryAddress(c.GetID())) && (store.MessageAddOnExpiryType == nil || store.GetMessageAddOnExpiryType() == waE2E.MessageContextInfo_STATIC) {
					until := time.UnixMilli(ts).Add(time.Duration(sec) * time.Second)
					if until.After(now) {
						detail.PinnedUntil = until.UTC().Format(time.RFC3339Nano)
					}
				}
			}
			if k.GetFromMe() {
				for _, r := range w.GetUserReceipt() {
					if len(detail.Receipts) >= 100 || meta.participants >= 8192 {
						break
					}
					person, ok := d.historyPerson(grant, r.GetUserJID(), names)
					if !ok {
						continue
					}
					jid, _ := types.ParseJID(canonicalHistoryAddress(r.GetUserJID()))
					self := d.self.Load()
					if self != nil && (jid.ToNonAD() == self.jid || jid.ToNonAD() == self.lid) {
						continue
					}
					if j.Server != types.GroupServer && jid.ToNonAD() != j {
						// Accept the alternate identity only when the phone
						// explicitly pairs these addresses in this conversation.
						// The session admitted the pair only if the snapshot's
						// mapping table agreed; a conversation field alone is
						// not enough, since receipts can carry saved names.
						other := d.archive.threadID(jid.ToNonAD().String())
						if historyConversationAlternate(c, j) != jid.ToNonAD() || chat.alternate != other ||
							s.conflictingHistoryPeer(cid, other) || s.conflictingHistoryPeer(other, cid) {
							continue
						}
					}
					// In a direct chat every accepted receipt is from the other person.
					person.peer = direct
					receipt := historyReceipt{person, historyReceiptTime(r.GetReceiptTimestamp(), now), historyReceiptTime(r.GetReadTimestamp(), now), historyReceiptTime(r.GetPlayedTimestamp(), now)}
					if receipt.DeliveredAt == "" && receipt.ReadAt == "" && receipt.PlayedAt == "" {
						continue
					}
					detail.Receipts = append(detail.Receipts, receipt)
					meta.participants++
				}
			}
			for _, reaction := range w.GetReactions() {
				if len(detail.Reactions) >= 100 || meta.participants >= 8192 {
					break
				}
				key := reaction.GetKey()
				if key == nil || (key.GetRemoteJID() != "" && canonicalHistoryAddress(key.GetRemoteJID()) != canonicalHistoryAddress(c.GetID())) || strings.TrimSpace(reaction.GetText()) == "" {
					continue
				}
				source := key.GetParticipant()
				if key.GetFromMe() {
					source = d.self.Load().jid.String()
				} else if j.Server != types.GroupServer {
					source = j.String()
				}
				person, ok := d.historyPerson(grant, source, names)
				if !ok {
					continue
				}
				person.peer = direct && !key.GetFromMe()
				detail.Reactions = append(detail.Reactions, historyReaction{person, bounded(reaction.GetText(), 128)})
				meta.participants++
			}
			meta.messages[id] = detail
		}
	}
}
func (d *whatsappDevice) historyPerson(grant, raw string, names map[string]string) (historyRecipient, bool) {
	j, err := types.ParseJID(canonicalHistoryAddress(raw))
	if err != nil || !directJID(j) || j.Device != 0 {
		return historyRecipient{}, false
	}
	label := names[raw]
	unnamed := label == ""
	if unnamed && j.Server == types.DefaultUserServer {
		label = "+" + bounded(j.User, 32)
	}
	return historyRecipient{ID: d.archive.mac("history-participant", grant, j.String()), Label: label, unnamed: unnamed, jid: j.ToNonAD()}, true
}
func historyReceiptTime(seconds int64, now time.Time) string {
	if seconds <= 0 || seconds > now.Add(time.Minute).Unix() {
		return ""
	}
	return time.Unix(seconds, 0).UTC().Format(time.RFC3339Nano)
}

func (m *historyMetadata) removeMessage(id string) {
	if old, ok := m.messages[id]; ok {
		m.participants -= len(old.Receipts) + len(old.Reactions)
		delete(m.messages, id)
	}
}
