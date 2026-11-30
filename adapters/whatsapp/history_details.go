package main

import (
	"context"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
)

type historyChatDetail struct {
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
	ID    string `json:"participant_id"`
	Label string `json:"label,omitempty"`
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
	ID          string            `json:"message_id"`
	Chat        string            `json:"conversation_id"`
	Starred     *bool             `json:"starred,omitempty"`
	PinnedUntil string            `json:"pinned_until,omitempty"`
	Receipts    []historyReceipt  `json:"observed_receipts,omitempty"`
	Reactions   []historyReaction `json:"observed_reactions,omitempty"`
}
type historyMetadata struct {
	state        string
	until        time.Time
	observed     string
	chats        map[string]historyChatDetail
	messages     map[string]historyMessageDetail
	participants int
}
type historyDetailsPage struct {
	historyState
	ObservedAt string                 `json:"observed_at,omitempty"`
	Chats      []historyChatDetail    `json:"chats"`
	Messages   []historyMessageDetail `json:"messages"`
	Cursor     string                 `json:"next_cursor,omitempty"`
}

func (d *whatsappDevice) executeHistoryDetails(ctx context.Context, grant string, in opInput) (any, error) {
	if in.MessageID != "" && in.Conversation == "" || in.Limit < 1 || in.Limit > 100 {
		return nil, invalid
	}
	h := &d.historical
	now := d.archive.now()
	h.mu.Lock()
	s, _, err := d.historySessionLocked(grant, now)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	first := s.details == nil
	if first {
		s.details = &historyMetadata{state: "pending", until: now.Add(historyResponseWindow), chats: make(map[string]historyChatDetail), messages: make(map[string]historyMessageDetail)}
	}
	meta := s.details
	if meta.state == "pending" && !now.Before(meta.until) {
		meta.state = "timed_out"
	}
	h.mu.Unlock()
	if first {
		onFailure := func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.sessions[grant] == s && s.details == meta && meta.state == "pending" {
				meta.state = "failed"
				if s.seq == 0 && s.state == "pending" {
					s.state = "failed"
				}
			}
		}
		err = d.requestHistorySnapshot(ctx, grant, "history-details", recentHistoryRequest(), waE2E.HistorySyncType_RECENT_CONVERSATIONS_ON_DEMAND, func(snapshot *waHistorySync.HistorySync) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.sessions[grant] != s || !d.archive.now().Before(s.expires) {
				return
			}
			d.mergeHistory(s, snapshot, "")
			d.mergeHistoryDetails(s, grant, snapshot)
			meta.state = "received"
			meta.observed = d.archive.now().UTC().Format(time.RFC3339Nano)
			if s.seq == 0 {
				s.state = "received"
			}
		}, onFailure)
		if err != nil {
			onFailure()
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[grant] != s {
		return nil, unavailable
	}
	in.Conversation = s.resolveChat(in.Conversation, in.directoryAltID)
	scope := d.archive.mac("phone-history-details", grant, s.id, in.Conversation, in.MessageID)
	pos, err := d.archive.position(scope, in.Cursor)
	if err != nil {
		return nil, err
	}
	result := historyDetailsPage{historyState: historyState{"partial", meta.state}, ObservedAt: meta.observed, Chats: []historyChatDetail{}, Messages: []historyMessageDetail{}}
	ids := []string{}
	if in.Conversation == "" {
		for id := range meta.chats {
			if id > pos.ID {
				ids = append(ids, id)
			}
		}
	} else {

		for id, m := range meta.messages {
			if id > pos.ID && m.Chat == in.Conversation && (in.MessageID == "" || in.MessageID == id) {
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
			result.Chats = append(result.Chats, meta.chats[id])
			continue
		}
		m := meta.messages[id]
		if until, err := time.Parse(time.RFC3339Nano, m.PinnedUntil); err == nil && !until.After(nowString) {
			m.PinnedUntil = ""
		}
		result.Messages = append(result.Messages, m)
	}
	return result, nil
}

func (d *whatsappDevice) mergeHistoryDetails(s *historySession, grant string, blob *waHistorySync.HistorySync) {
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
		j, err := types.ParseJID(c.GetID())
		if err != nil {
			continue
		}
		j = d.chatJID(j)
		cid := d.archive.threadID(j.String())
		chat, ok := s.chats[cid]
		if !ok {
			continue
		}
		settings := historyChatDetail{ID: cid, Label: chat.Label, Archived: c.Archived, MarkedUnread: c.MarkedAsUnread, UnreadCount: c.UnreadCount}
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
			detail := historyMessageDetail{ID: id, Chat: cid, Starred: w.Starred}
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
				if ts > 0 && ts <= now.Add(time.Minute).UnixMilli() && sec > 0 && (keyChat == "" || keyChat == c.GetID()) && (store.MessageAddOnExpiryType == nil || store.GetMessageAddOnExpiryType() == waE2E.MessageContextInfo_STATIC) {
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
					jid, _ := types.ParseJID(r.GetUserJID())
					self := d.self.Load()
					if self != nil && (jid.ToNonAD() == self.jid || jid.ToNonAD() == self.lid) {
						continue
					}
					if j.Server != types.GroupServer && jid.ToNonAD() != j {
						// Accept the alternate identity only when the phone
						// explicitly pairs these addresses in this conversation.
						if historyConversationAlternate(c, j) != jid.ToNonAD() {
							continue
						}
					}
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
				if key == nil || (key.GetRemoteJID() != "" && key.GetRemoteJID() != c.GetID()) || strings.TrimSpace(reaction.GetText()) == "" {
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
				detail.Reactions = append(detail.Reactions, historyReaction{person, bounded(reaction.GetText(), 128)})
				meta.participants++
			}
			meta.messages[id] = detail
		}
	}
}
func (d *whatsappDevice) historyPerson(grant, raw string, names map[string]string) (historyRecipient, bool) {
	j, err := types.ParseJID(raw)
	if err != nil || !directJID(j) || j.Device != 0 {
		return historyRecipient{}, false
	}
	label := names[raw]
	if label == "" && j.Server == types.DefaultUserServer {
		label = "+" + bounded(j.User, 32)
	}
	return historyRecipient{d.archive.mac("history-participant", grant, j.String()), label}, true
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
