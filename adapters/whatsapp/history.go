package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
)

const historyCacheLifetime = 10 * time.Minute

type historicalText struct {
	row  message
	info types.MessageInfo
}
type historicalChat struct {
	thread
	jid       types.JID
	alternate string
}
type historySession struct {
	readers                           chan struct{}
	accountSend                       *historySendAttempt
	pairOpened                        map[string]time.Time // Offer ID to retry time; zero marks an in-flight or finished download.
	offerJobs                         int
	phoneFailed                       bool
	grant                             string
	deletedDirect                     map[string]bool
	expired                           bool
	aliases                           map[string]string
	rich                              map[string]*historyRichRequest
	details                           *historyMetadata
	id                                string
	expires, pendingUntil, retryAfter time.Time
	timer                             *time.Timer
	seq                               int
	state                             string
	chats                             map[string]historicalChat
	texts                             map[string]historicalText
	blockedChats, blockedMessages     map[string]bool
	older                             map[string]*olderRequest
	bytes                             int
}
type olderRequest struct {
	providerStatus             string
	providerStatusInconclusive bool
	withoutMessageKey          bool // An ordinary on-demand request for a grant-bound contact.
	alternateSent              bool // A timed-out direct conversation may try its other verified address once.
	send                       *historySendAttempt
	attempts                   int
	anchor, state              string
	until                      time.Time
}

type historyState struct {
	Coverage string `json:"history_coverage"`
	State    string `json:"sync_state"`
}

// Each outbound attempt gets its own state so a late send completion cannot
// overwrite the status of a newer retry or a different grant.
type historySendAttempt struct {
	status string // protected by deviceHistory.mu
}

type historyDiagnostics struct {
	RequestScope string `json:"request_scope,omitempty"`
	SendStatus   string `json:"send_status,omitempty"`
}

func (s *historySession) requestForChat(chat, alternate string) *olderRequest {
	if r := s.older[chat]; r != nil {
		return r
	}
	if r := s.older[alternate]; r != nil {
		return r
	}
	// The phone may answer a chat request under the chat's other address.
	// Only a pair the phone supplied in this session links the two.
	for _, other := range []string{s.chats[chat].alternate, s.aliases[chat]} {
		if other != "" && other != chat && !s.conflictingHistoryPeer(chat, other) && !s.conflictingHistoryPeer(other, chat) {
			if r := s.older[other]; r != nil {
				return r
			}
		}
	}
	return nil
}

func (s *historySession) diagnostics(in opInput) historyDiagnostics {
	if !in.historyStatus {
		return historyDiagnostics{}
	}
	if request := s.requestForChat(in.Conversation, in.directoryAltID); request != nil && request.send != nil {
		return historyDiagnostics{"chat", request.send.status}
	}
	if s.accountSend != nil {
		return historyDiagnostics{"account", s.accountSend.status}
	}
	return historyDiagnostics{"none", "not_sent"}
}

// The trusted service can exercise one approved chat request without
// returning a message, a chat identifier, or a participant to the operator.
type historyProbeResult struct {
	historyDiagnostics
	State string `json:"sync_state"`
	Count int    `json:"count"`
}

// Caller holds the history lock. This operation does not update any session,
// arm a timer, consume a pairing offer, or schedule an initial or retry send.
func probeChatHistory(s *historySession, in opInput, now time.Time) historyProbeResult {
	result := historyProbeResult{historyDiagnostics: historyDiagnostics{"none", "not_sent"}, State: "not_requested"}
	if s == nil || !now.Before(s.expires) || s.expired {
		return result
	}
	chat := s.resolveChat(in.Conversation, in.directoryAltID)
	if s.blockedChats[in.Conversation] || s.blockedChats[chat] || s.blockedChats[in.directoryAltID] {
		return result
	}
	for _, item := range s.texts {
		if item.row.Conversation == chat {
			result.Count++
		}
	}
	if request := s.older[chat]; request != nil && request.send != nil {
		result.historyDiagnostics = historyDiagnostics{"chat", request.send.status}
		result.State = request.state
		if result.State == "pending" && !now.Before(request.until) {
			result.State = "timed_out"
		}
	}
	return result
}

type historicalTexts struct {
	ProviderHistoryStatus string `json:"provider_history_status,omitempty"`
	PairingChatStatus     string `json:"pairing_chat_status,omitempty"`
	Source                string `json:"history_source,omitempty"`
	AnchorStatus          string `json:"anchor_status,omitempty"`
	historyState
	historyDiagnostics
	Messages []message `json:"messages"`
	Cursor   string    `json:"next_cursor,omitempty"`
}
type historicalThreads struct {
	Source string `json:"history_source,omitempty"`
	historyState
	historyDiagnostics
	Threads []thread `json:"threads"`
	Cursor  string   `json:"next_cursor,omitempty"`
}

func isHistoryOperation(op string) bool {
	switch op {
	case "whatsapp_list_history_chats", "whatsapp_read_history", "whatsapp_search_history", "whatsapp_request_older_history", "whatsapp_history_details", "whatsapp_request_history_items":
		return true
	}
	return false
}

// Called with the device history lock held whenever new data or invalidation
// could change an outstanding read. Waiters recheck their own chat and grant.
func (s *historySession) wakeReaders() {
	if s.readers != nil {
		close(s.readers)
		s.readers = nil
	}
}

func (d *whatsappDevice) clearHistory() {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	d.clearHistoryLocked()
}
func (d *whatsappDevice) clearHistoryLocked() {
	d.stopPairOffersLocked()
	d.clearHistorySessionsLocked()
}
func (d *whatsappDevice) clearHistorySessionsLocked() {
	h := &d.historical
	for _, s := range h.sessions {
		s.wakeReaders()
		s.timer.Stop()
	}
	for _, f := range h.flights {
		f.timer.Stop()
		f.cancel()
	}
	h.sessions = nil
	h.flights = nil
}
func (d *whatsappDevice) expireHistoryLocked(grant string, s *historySession, cause string) {
	h := &d.historical
	if h.sessions[grant] != s {
		return
	}
	// A fixed cause and age only: no grant, chat or message identifiers.
	fmt.Fprintf(os.Stderr, "history session ended: %s after %ds\n", cause, int(d.archive.now().Sub(s.expires.Add(-historyCacheLifetime)).Seconds()))
	delete(h.sessions, grant)
	s.wakeReaders()
	s.expired = true
	s.timer.Stop()
	for id, f := range h.flights {
		if f.grant == grant && (f.purpose == "history-recent" || strings.HasPrefix(f.purpose, "history-older:") || f.purpose == "history-details" || strings.HasPrefix(f.purpose, "history-details:") || strings.HasPrefix(f.purpose, "history-rich:")) {
			f.timer.Stop()
			f.cancel()
			delete(h.flights, id)
		}
	}
}
func (d *whatsappDevice) historySessionLocked(grant string, now time.Time) (*historySession, bool, error) {
	h := &d.historical
	if h.sessions == nil {
		h.sessions = make(map[string]*historySession)
	}
	if s := h.sessions[grant]; s != nil {
		if now.Before(s.expires) {
			return s, false, nil
		}
		d.expireHistoryLocked(grant, s, "lifetime")
	}
	if len(h.sessions) >= 4 {
		return nil, false, historyBusy
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, false, unavailable
	}
	s := &historySession{grant: grant, deletedDirect: make(map[string]bool), aliases: make(map[string]string), id: base64.RawURLEncoding.EncodeToString(nonce[:]), expires: now.Add(historyCacheLifetime), state: "pending", pendingUntil: now.Add(historyResponseWindow),
		chats: make(map[string]historicalChat), texts: make(map[string]historicalText), blockedChats: make(map[string]bool), blockedMessages: make(map[string]bool), older: make(map[string]*olderRequest)}
	h.sessions[grant] = s
	s.timer = time.AfterFunc(historyCacheLifetime, func() { h.mu.Lock(); defer h.mu.Unlock(); d.expireHistoryLocked(grant, s, "lifetime") })
	return s, true, nil
}

// Prioritize a chat-specific phone request when an indexed native key is already
// known. Polling a thread waits for its active request; only the explicit older
// operation opens another page once the current one has arrived.
func (s *historySession) chatHistoryAnchor(chat, alternate, op string, indexed *types.MessageInfo) *types.MessageInfo {
	if s.blockedChats[chat] {
		return nil
	}
	var oldest *types.MessageInfo
	for _, t := range s.texts {
		if t.row.Conversation != chat && t.row.Conversation != alternate {
			continue
		}
		if op == "whatsapp_read_history" {
			return nil
		}
		if oldest == nil || t.info.Timestamp.Before(oldest.Timestamp) || t.info.Timestamp.Equal(oldest.Timestamp) && t.info.ID < oldest.ID {
			info := t.info
			oldest = &info
		}
	}
	if oldest != nil {
		return oldest
	}
	return indexed
}

func (d *whatsappDevice) executeHistory(ctx context.Context, grant, op string, in opInput) (any, error) {
	if grant == "" {
		return nil, denied
	}
	// Only a verified direct-contact handle can initiate history without a message key.
	var contactTarget types.JID
	if k, ok := handleDirectory(in.Conversation); ok {
		if err := d.archive.resolveDirectory(grant, &in); err != nil {
			return nil, err
		}
		if in.directoryExpired {
			return nil, missing
		}
		if j, err := types.ParseJID(in.directoryJID); err == nil && directJID(j) {
			if k.cap == "whatsapp.contacts_read" && in.ChatOnly && op == "whatsapp_read_history" && in.historyProbe == "" {
				contactTarget = j
			}
			if alt, err := d.verifiedHistoryAlternate(ctx, j); err == nil && !alt.IsEmpty() {
				in.directoryAltID = d.archive.threadID(alt.String())
			}
		}
	}
	if in.historyProbe == "" {
		page, err := d.readOwnerHistory(ctx, grant, op, &in)
		if err != nil || page != nil {
			return page, err
		}
	}
	if op == "whatsapp_request_history_items" {
		return d.executeHistoricalItems(ctx, grant, in)
	}
	if op == "whatsapp_history_details" {
		return d.executeHistoryDetails(ctx, grant, in)
	}
	h := &d.historical
	if in.historyProbe == "poll" {
		h.mu.Lock()
		defer h.mu.Unlock()
		return probeChatHistory(h.sessions[grant], in, d.archive.now()), nil
	}
	var indexed *types.MessageInfo
	targeted := op == "whatsapp_request_older_history" || op == "whatsapp_read_history"
	if targeted && in.shareReadIDs {
		refs, err := d.recentHistoryReferences(ctx, grant, &in, 1)
		if len(refs) > 0 {
			indexed = &refs[0]
		}
		if err != nil {
			return nil, unavailable
		}
	}
	if targeted && d.ownerImportEnabled() {
		saved, err := d.ownerHistoryAnchor(ctx, in)
		if err != nil {
			return nil, unavailable
		}
		if saved != nil && (indexed == nil || saved.Timestamp.Before(indexed.Timestamp)) {
			indexed = saved
		}
	}
	// Resolve addresses outside the history lock, using only sources this
	// grant can currently read. Do not retain the device-store mapping.
	var routeChat, routeAlternate types.JID
	if targeted && in.historyProbe == "" {
		h.mu.Lock()
		if session := h.sessions[grant]; session != nil && d.archive.now().Before(session.expires) {
			routeChat = session.chats[session.resolveChat(in.Conversation, in.directoryAltID)].jid
		}
		h.mu.Unlock()
		if routeChat.IsEmpty() && indexed != nil {
			routeChat = indexed.Chat
		}
		routeAlternate = d.historyRetryAddress(ctx, routeChat)
		if !routeAlternate.IsEmpty() && in.directoryAltID == "" && d.archive.threadID(routeChat.String()) == in.Conversation {
			in.directoryAltID = d.archive.threadID(routeAlternate.String())
		}
	}
	now := d.archive.now()
	h.mu.Lock()
	if in.historyProbe == "start" && indexed == nil && h.sessions[grant] == nil {
		h.mu.Unlock()
		return probeChatHistory(nil, in, now), nil
	}
	s, newSession, err := d.historySessionLocked(grant, now)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	originalChat := in.Conversation
	verifiedPair := in.directoryAltID
	in.Conversation = s.resolveChat(originalChat, in.directoryAltID)
	if in.Conversation != originalChat && in.Conversation == in.directoryAltID {
		in.directoryAltID = originalChat
	}
	// A clear or lock may have arrived under any verified form of the same
	// conversation, including while its index reference was being looked up.
	if targeted && (s.blockedChats[originalChat] || s.blockedChats[in.directoryAltID] || s.blockedChats[in.Conversation] ||
		(indexed != nil && s.blockedChats[d.archive.threadID(indexed.Chat.String())])) {
		defer h.mu.Unlock()
		if in.historyProbe != "" {
			return probeChatHistory(nil, in, now), nil
		}
		if op == "whatsapp_request_older_history" {
			return nil, missing
		}
		page, err := d.historyResult(s, grant, op, in)
		if err != nil {
			return nil, err
		}
		masked := historicalTexts{historyState: page.(historicalTexts).historyState, Messages: []message{}}
		if in.historyStatus {
			masked.historyDiagnostics = historyDiagnostics{"none", "not_sent"}
		}
		return masked, nil
	}
	if targeted && verifiedPair != "" && (s.conflictingHistoryPeer(originalChat, verifiedPair) || s.conflictingHistoryPeer(verifiedPair, originalChat)) {
		d.expireHistoryLocked(grant, s, "conflicting_pair_request")
		h.mu.Unlock()
		return nil, historySessionEnded
	}
	if in.historyProbe == "" && !in.ChatOnly {
		d.consumeOfferedHistoryLocked(grant, s)
	}
	if in.historyProbe == "" && s.state == "pending" && !now.Before(s.pendingUntil) {
		s.state = "timed_out"
		s.retryAfter = now.Add(15 * time.Second)
	}
	var request *waE2E.Message
	var typ waE2E.HistorySyncType
	purpose, chatID := "history-recent", ""
	var earlier *olderRequest
	retry := s.seq < 3 && (s.state == "failed" || s.state == "timed_out") && !s.retryAfter.IsZero() && !now.Before(s.retryAfter)
	if indexed != nil {
		id := d.archive.messageID(indexed.Chat.String(), indexed.ID)
		if s.blockedMessages[id] || (directJID(indexed.Chat) && s.deletedDirect[indexed.ID]) {
			indexed = nil
		}
	}
	var anchor *types.MessageInfo
	if targeted && in.Cursor == "" {
		anchorOp := op
		if in.historyProbe == "start" {
			anchorOp = "whatsapp_request_older_history"
		}
		anchor = s.chatHistoryAnchor(in.Conversation, in.directoryAltID, anchorOp, indexed)
		if op == "whatsapp_read_history" && in.historyStatus {
			if anchor != nil {
				in.anchorStatus = "used"
			} else {
				in.anchorStatus = "unavailable"
			}
		}
	}
	// A previously returned contact handle identifies a real peer even when the
	// linked device has no local message keys. WhatsApp Web's ordinary
	// on-demand request omits the unavailable oldest-message fields.
	if in.ChatOnly && anchor == nil {
		previous := s.requestForChat(in.Conversation, in.directoryAltID)
		if previous != nil && previous.withoutMessageKey && in.historyStatus {
			in.anchorStatus = "not_required"
		}
		if previous == nil {
			page, err := d.historyResult(s, grant, op, in)
			if err != nil {
				h.mu.Unlock()
				return nil, err
			}
			result := page.(historicalTexts)
			if contactTarget.IsEmpty() || in.Cursor != "" || len(result.Messages) > 0 || len(s.older) >= 16 {
				h.mu.Unlock()
				result.historyDiagnostics = historyDiagnostics{"none", "not_sent"}
				result.State = "not_requested"
				if len(result.Messages) > 0 {
					result.State = "received"
				}
				return result, nil
			}
			chatID = in.Conversation
			earlier = &olderRequest{withoutMessageKey: true, state: "pending", until: now.Add(historyResponseWindow), attempts: 1}
			s.older[chatID] = earlier
			if in.historyStatus {
				in.anchorStatus = "not_required"
			}
			request = contactHistoryRequest(contactTarget, in.Limit)
			typ = waE2E.HistorySyncType_ON_DEMAND
			purpose = "history-older:" + chatID
		}
	}
	if anchor != nil {
		chatID = in.Conversation
		if indexed != nil && anchor == indexed {
			chatID = d.archive.threadID(anchor.Chat.String())
			in.Conversation = chatID
			if originalChat != chatID && in.directoryAltID == chatID {
				in.directoryAltID = originalChat
			}
		}
		previous := s.older[chatID]
		if in.historyProbe == "start" && (previous != nil || len(s.older) >= 16) {
			defer h.mu.Unlock()
			return probeChatHistory(s, in, now), nil
		}
		if previous != nil && previous.state == "pending" && !now.Before(previous.until) {
			previous.state = "timed_out"
			previous.until = now.Add(15 * time.Second)
		}
		attempts := 0
		if previous != nil && previous.anchor == anchor.ID {
			attempts = previous.attempts
		}
		canStart := previous == nil || previous.state != "pending" && (previous.anchor != anchor.ID || (previous.state == "failed" || previous.state == "timed_out") && !now.Before(previous.until) && attempts < 3 && !previous.alternateSent)
		if canStart {
			if previous == nil && len(s.older) >= 16 {
				defer h.mu.Unlock()
				if op == "whatsapp_request_older_history" {
					return nil, historyBusy
				}
				// Prefetch is optional. Keep the ordinary read available and
				// describe its existing account snapshot, if one was requested.
				page, err := d.historyResult(s, grant, op, in)
				if err == nil && s.seq == 0 && s.offerJobs == 0 && s.state == "pending" {
					available := page.(historicalTexts)
					available.State = "failed"
					return available, nil
				}
				return page, err
			}
			earlier = previous
			if earlier == nil || earlier.anchor != anchor.ID {
				earlier = &olderRequest{anchor: anchor.ID}
				s.older[chatID] = earlier
			}
			// The phone may know a 1:1 chat under only one of its PN/LID
			// addresses. Preserve the native message key, direction and timestamp.
			wireAnchor := *anchor
			if earlier.state == "timed_out" && earlier.send != nil && earlier.send.status == "acknowledged" && earlier.anchor == anchor.ID {
				if alternate := routeAlternate; routeChat == anchor.Chat && !alternate.IsEmpty() {
					alternateID := d.archive.threadID(alternate.String())
					if !s.blockedChats[alternateID] && (in.directoryAltID == "" || in.directoryAltID == alternateID) {
						wireAnchor.Chat = alternate
						in.directoryAltID = alternateID
						earlier.alternateSent = true
					}
				}
			}
			earlier.state = "pending"
			earlier.until = now.Add(historyResponseWindow)
			earlier.attempts++
			request = (&whatsmeow.Client{}).BuildHistorySyncRequest(&wireAnchor, 50)
			typ = waE2E.HistorySyncType_ON_DEMAND
			purpose = "history-older:" + chatID
		}
	} else if in.historyProbe == "start" {
		defer h.mu.Unlock()
		return probeChatHistory(s, in, now), nil
	} else if !in.ChatOnly && in.Cursor == "" && !(targeted && s.requestForChat(in.Conversation, in.directoryAltID) != nil) && (newSession || (s.seq == 0 && s.state != "received") || retry) {
		request = recentHistoryRequest()
		typ = waE2E.HistorySyncType_RECENT_CONVERSATIONS_ON_DEMAND
	} else if op == "whatsapp_request_older_history" && s.state != "pending" && s.older[in.Conversation] == nil {
		h.mu.Unlock()
		return nil, missing
	}
	if request != nil && earlier == nil {
		s.seq++
		s.phoneFailed = false
		s.state = "pending"
		s.pendingUntil = now.Add(historyResponseWindow)
	}
	seq := s.seq
	if earlier != nil {
		seq = earlier.attempts
	}
	var attempt *historySendAttempt
	if request != nil {
		attempt = &historySendAttempt{status: "not_sent"}
		if earlier != nil {
			earlier.send = attempt
		} else {
			s.accountSend = attempt
		}
	}
	h.mu.Unlock()
	if request != nil {
		onFailure := func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.sessions[grant] != s || !d.archive.now().Before(s.expires) {
				return
			}
			if earlier != nil {
				if s.older[chatID] == earlier && earlier.attempts == seq && earlier.state == "pending" {
					earlier.state = "failed"
					s.wakeReaders()
					earlier.until = d.archive.now().Add(15 * time.Second)
				}
			} else if s.seq == seq && s.state == "pending" {
				s.phoneFailed = true
				if s.offerJobs == 0 {
					s.state = "failed"
				}
				s.retryAfter = d.archive.now().Add(15 * time.Second)
			}
		}
		err = d.sendHistorySnapshot(ctx, grant, purpose, request, typ, func(blob *waHistorySync.HistorySync) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.sessions[grant] != s || !d.archive.now().Before(s.expires) || earlier != nil && s.older[chatID] != earlier {
				return
			}
			d.mergeHistoryResponse(s, blob, chatID, in.directoryAltID, earlier)
			if earlier != nil {
				earlier.state = "received"
			} else {
				s.state = "received"
			}
		}, onFailure, func() {
			h.mu.Lock()
			attempt.status = "sending"
			h.mu.Unlock()
		})
		h.mu.Lock()
		if err == nil {
			attempt.status = "acknowledged"
		} else if attempt.status == "sending" {
			attempt.status = "unconfirmed"
		}
		h.mu.Unlock()
		if err != nil {
			onFailure()
		}
	}
	return d.historyResponse(ctx, s, grant, op, in, originalChat)
}

// Wait on cache changes only. Re-entering executeHistory here could send a
// second request, consume an offer or create a new session after revocation.
func (d *whatsappDevice) historyResponse(ctx context.Context, s *historySession, grant, op string, in opInput, originalChat string) (any, error) {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	deadline := in.historyDeadline()
	for {
		if ctx.Err() != nil {
			return nil, unavailable
		}
		if h.sessions[grant] != s || !d.archive.now().Before(s.expires) {
			return nil, historySessionEnded
		}
		if in.historyProbe != "" {
			return probeChatHistory(s, in, d.archive.now()), nil
		}
		page, err := d.historyResult(s, grant, op, in)
		if err != nil || in.historyWait == 0 || op != "whatsapp_read_history" || in.Cursor != "" {
			return page, err
		}
		chat := s.resolveChat(in.Conversation, in.directoryAltID)
		if s.blockedChats[originalChat] || s.blockedChats[in.directoryAltID] || s.blockedChats[chat] || s.blockedChats[in.Conversation] {
			return nil, missing
		}
		texts := page.(historicalTexts)
		remaining := time.Until(deadline)
		if len(texts.Messages) != 0 || texts.State != "pending" || s.requestForChat(chat, in.directoryAltID) == nil || remaining <= 0 {
			return page, nil
		}
		d.waitHistoryChangeLocked(ctx, s, remaining)
	}
}

// Waiters release the device lock so a concurrent phone reply can update this
// session. The caller holds the lock on entry and rechecks its grant on return.
func (d *whatsappDevice) waitHistoryChangeLocked(ctx context.Context, s *historySession, remaining time.Duration) {
	h := &d.historical
	if s.readers == nil {
		s.readers = make(chan struct{})
	}
	changed := s.readers
	h.mu.Unlock()
	timer := time.NewTimer(remaining)
	select {
	case <-changed:
	case <-timer.C:
	case <-ctx.Done():
	}
	timer.Stop()
	h.mu.Lock()
}

func (d *whatsappDevice) historyResult(s *historySession, grant, op string, in opInput) (any, error) {
	if resolved := s.resolveChat(in.Conversation, in.directoryAltID); resolved != in.Conversation {
		if resolved == in.directoryAltID {
			in.directoryAltID = in.Conversation
		}
		in.Conversation = resolved
	}
	state := historyState{"partial", s.state}
	if recent := s.requestForChat(in.Conversation, in.directoryAltID); recent != nil {
		if recent.state == "pending" && !d.archive.now().Before(recent.until) {
			recent.state = "timed_out"
			recent.until = d.archive.now().Add(15 * time.Second)
		}
		state.State = recent.state
	}
	if op == "whatsapp_request_older_history" {
		return state, nil
	}
	scope := d.archive.mac("phone-history", grant, s.id, op, in.Conversation, in.Query)
	p, err := d.archive.position(scope, in.Cursor)
	if err != nil {
		return nil, err
	}
	if in.Limit < 1 || in.Limit > 100 {
		return nil, invalid
	}
	if op == "whatsapp_list_history_chats" {
		out := historicalThreads{historyState: state, historyDiagnostics: s.diagnostics(in), Threads: []thread{}}
		list := make([]thread, 0, len(s.chats))
		for _, c := range s.chats {
			if c.ID > p.ID {
				list = append(list, c.thread)
			}
		}
		slices.SortFunc(list, func(a, b thread) int { return strings.Compare(a.ID, b.ID) })
		if len(list) > in.Limit {
			list = list[:in.Limit]
			out.Cursor = d.archive.cursor(scope, position{ID: list[len(list)-1].ID})
		}
		out.Threads = list
		return out, nil
	}

	out := historicalTexts{PairingChatStatus: in.pairingChatStatus, AnchorStatus: in.anchorStatus, historyState: state, historyDiagnostics: s.diagnostics(in), Messages: []message{}}
	if op == "whatsapp_read_history" && !s.blockedChats[in.Conversation] && !s.blockedChats[in.directoryAltID] {
		if req := s.requestForChat(in.Conversation, in.directoryAltID); req != nil && req.state == "received" && !req.providerStatusInconclusive {
			out.ProviderHistoryStatus = req.providerStatus
		}
	}
	list := []historicalText{}
	query := strings.ToLower(in.Query)
	for _, t := range s.texts {
		ms := t.info.Timestamp.UnixMilli()
		if op == "whatsapp_read_history" && (s.blockedChats[in.Conversation] || s.blockedChats[in.directoryAltID] || (t.row.Conversation != in.Conversation && t.row.Conversation != in.directoryAltID)) {
			continue
		}
		if op == "whatsapp_search_history" && !strings.Contains(strings.ToLower(t.row.Text), query) {
			continue
		}
		if p.ID != "" && (ms > p.TS || ms == p.TS && t.row.ID >= p.ID) {
			continue
		}
		list = append(list, t)
	}
	slices.SortFunc(list, func(a, b historicalText) int {
		if delta := b.info.Timestamp.Compare(a.info.Timestamp); delta != 0 {
			return delta
		}
		return strings.Compare(b.row.ID, a.row.ID)
	})
	if len(list) > in.Limit {
		list = list[:in.Limit]
		last := list[len(list)-1]
		out.Cursor = d.archive.cursor(scope, position{TS: last.info.Timestamp.UnixMilli(), ID: last.row.ID})
	}
	if len(list) > 0 && out.AnchorStatus == "unavailable" {
		out.AnchorStatus = ""
	}
	for _, t := range list {
		out.Messages = append(out.Messages, t.row)
	}
	return out, nil
}
func (d *whatsappDevice) mergeHistory(s *historySession, blob *waHistorySync.HistorySync, onlyChat, verifiedAlternate string) {
	d.mergeHistoryResponse(s, blob, onlyChat, verifiedAlternate, nil)
}

// Only an explicit boundary in a targeted and correlated phone response
// describes this chat. The protobuf default is zero, which also means "more".
func (r *olderRequest) observeHistoryBoundary(c *waHistorySync.Conversation) {
	if r.providerStatusInconclusive {
		return
	}
	var status string
	if c.EndOfHistoryTransferType != nil {
		switch c.GetEndOfHistoryTransferType() {
		case waHistorySync.Conversation_COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY, waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_BUT_MORE_MSG_REMAIN_ON_PRIMARY:
			status = "more_on_phone"
		case waHistorySync.Conversation_COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY:
			status = "no_more_on_phone"
		case waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_WITH_MORE_MSG_ON_PRIMARY_BUT_NO_ACCESS:
			status = "more_on_phone_access_denied"
		}
	}
	if status == "" || (r.providerStatus != "" && r.providerStatus != status) {
		r.providerStatusInconclusive = true
		return
	}
	r.providerStatus = status
}

func (d *whatsappDevice) mergeHistoryResponse(s *historySession, blob *waHistorySync.HistorySync, onlyChat, verifiedAlternate string, request *olderRequest) {
	defer s.wakeReaders()
	if onlyChat != "" && (s.blockedChats[onlyChat] || s.blockedChats[verifiedAlternate]) {
		return
	}
	pairs := snapshotPairs(blob)
	for _, c := range blob.GetConversations() {
		if s.expired {
			return
		}
		jid, err := types.ParseJID(canonicalHistoryAddress(c.GetID()))
		if err != nil || jid.Device != 0 || len(jid.User) > 128 || jid.User == "" || (!directJID(jid) && jid.Server != types.GroupServer) {
			continue
		}
		alt := d.snapshotAlternate(pairs, c, jid)
		_, hasMapping := pairs[jid]
		jid = d.chatJID(jid)
		id := d.archive.threadID(jid.String())
		altID := ""
		if !alt.IsEmpty() {
			altID = d.archive.threadID(alt.String())
		}
		if conflictingTargetPair(onlyChat, verifiedAlternate, id, altID) {
			d.expireHistoryLocked(s.grant, s, "conflicting_pair_snapshot")
			return
		}
		prior := s.chats[id]
		protected := protectedConversation(c)
		if !matchesHistoryChat(onlyChat, verifiedAlternate, id, altID) &&
			!(protected && s.resolveChat(id, "") == s.resolveChat(onlyChat, verifiedAlternate)) {
			continue
		}
		conflict := altID != "" && (s.conflictingHistoryPeer(id, altID) || s.conflictingHistoryPeer(altID, id))
		ambiguous := hasMapping && altID == ""
		if ambiguous || conflict {
			_ = d.archive.withTimerWrite(func() error { return d.invalidateTimerPair(context.Background(), d.archive.db, jid, alt) })
		}
		if (ambiguous && (onlyChat != "" || prior.alternate != "" || s.aliases[id] != "")) || conflict {
			// Existing content cannot safely be returned through a re-bound
			// or ambiguous address in this short-lived session.
			d.expireHistoryLocked(s.grant, s, "ambiguous_or_conflicting_snapshot")
			return
		}
		if s.blockedChats[id] || (altID != "" && s.blockedChats[altID]) {
			// A new, verified association may tie a retained chat to a
			// tombstone previously known only under its other address.
			if altID != "" && s.blockedChats[altID] != s.blockedChats[id] {
				if s.blockedChats[id] {
					d.removeHistoricalChat(s, altID)
				} else {
					d.removeHistoricalChat(s, id)
				}
			}
			continue
		}
		if !ambiguous && !c.GetLocked() && (c.EphemeralExpiration != nil || c.GetAfterReadDuration() != 0) {
			d.observeConversationTimer(context.Background(), c, alt)
		}
		if protected {
			d.removeHistoricalChat(s, id)
			if altID != "" && altID != id {
				d.removeHistoricalChat(s, altID)
			}
			if prev := s.aliases[id]; prev != "" && prev != id && prev != altID {
				d.removeHistoricalChat(s, prev)
			}
			if prior.alternate != "" && prior.alternate != id && prior.alternate != altID {
				d.removeHistoricalChat(s, prior.alternate)
			}
			continue
		}
		chat, ok := s.chats[id]
		if !ok && len(s.chats) >= 1000 {
			continue
		}
		label := c.GetDisplayName()
		if label == "" {
			label = c.GetName()
		}
		if label == "" {
			label = chat.Label
		}
		if label == "" {
			label = "Chat " + id[:6]
		}
		if altID != "" {
			s.aliases[altID] = id
			chat.alternate = altID
		}
		chat.thread, chat.jid = thread{ID: id, Label: bounded(label, 192)}, jid
		s.chats[id] = chat
		matchesMessage := func(raw string) bool {
			return matchesSnapshotAddress(raw, c.GetID(), alt)
		}
		if request != nil && !ambiguous {
			request.observeHistoryBoundary(c)
		}
		for _, entry := range c.GetMessages() {
			w := entry.GetMessage()
			key := w.GetKey()
			if w == nil || key == nil || len(key.GetID()) > 256 || key.GetID() == "" {
				continue
			}
			if !matchesMessage(key.GetRemoteJID()) {
				continue
			}
			removed, removes, protocol := snapshotRemoval(w, matchesMessage)
			if protocol {
				if removes {
					d.removeHistoricalText(s, d.archive.messageID(jid.String(), removed))
				}
				continue
			}
			mid := d.archive.messageID(jid.String(), key.GetID())
			if removes {
				d.removeHistoricalText(s, mid)
				continue
			}
			if s.blockedMessages[mid] || directJID(jid) && s.deletedDirect[key.GetID()] || !alt.IsEmpty() && s.blockedMessages[d.archive.messageID(alt.String(), key.GetID())] || w.GetMessageTimestamp() == 0 || w.GetMessageTimestamp() > uint64(d.archive.now().Add(time.Minute).Unix()) {
				continue
			}
			text := historicalBody(w)
			if text == "" {
				continue
			}
			if _, exists := s.texts[mid]; exists {
				continue
			}
			text = bounded(text, 16384)
			if len(s.texts) >= 5000 || s.bytes+len(text) > 8<<20 {
				continue
			}
			fromMe := key.GetFromMe()
			sender := w.GetPushName()
			if sender == "" {
				sender = "Participant"
			}
			if fromMe {
				sender = "You"
			}
			senderJID := jid
			if jid.Server == types.GroupServer {
				senderJID, _ = types.ParseJID(canonicalHistoryAddress(key.GetParticipant()))
				if senderJID.IsEmpty() {
					senderJID, _ = types.ParseJID(canonicalHistoryAddress(w.GetParticipant()))
				}
			}
			if fromMe {
				senderJID = d.self.Load().jid
			}
			at := time.Unix(int64(w.GetMessageTimestamp()), 0).UTC()
			info := types.MessageInfo{ID: key.GetID(), Timestamp: at, MessageSource: types.MessageSource{Chat: jid, Sender: senderJID, IsFromMe: fromMe, IsGroup: jid.Server == types.GroupServer}}
			row := message{ID: mid, Conversation: id, Sender: bounded(sender, 192), Timestamp: at.Format(time.RFC3339Nano), Text: text}
			if sender == "Participant" && directJID(senderJID.ToNonAD()) {
				row.unnamed = senderJID.ToNonAD()
			}
			s.texts[mid] = historicalText{row, info}
			s.bytes += len(text)
		}
	}
}
func historicalBody(w *waWeb.WebMessageInfo) string {
	if w == nil || w.GetMessageStubType() != waWeb.WebMessageInfo_UNKNOWN || w.GetEphemeralStartTimestamp() != 0 || w.GetEphemeralDuration() != 0 || w.GetEphemeralExpirationTimestamp() != 0 || w.GetKeepInChat() != nil || w.GetEphemeralOutOfSync() {
		return ""
	}
	m := w.GetMessage()
	if m == nil {
		return ""
	}
	if c := m.GetExtendedTextMessage().GetContextInfo(); c.GetExpiration() != 0 || c.GetEphemeralSettingTimestamp() != 0 || c.GetAfterReadDuration() != 0 {
		return ""
	}
	// Only unwrapped ordinary plain text. Never traverse view-once, ephemeral,
	// edited, media, or quoted messages embedded in the payload.
	if m.GetConversation() != "" && onlyPayload(m, "conversation") {
		return m.GetConversation()
	}
	if onlyPayload(m, "extendedTextMessage") {
		return m.GetExtendedTextMessage().GetText()
	}
	return ""
}
func (d *whatsappDevice) removeHistoricalText(s *historySession, id string) {
	if s.expired {
		return
	}
	if len(s.blockedMessages) >= 5000 {
		d.expireHistoryLocked(s.grant, s, "deleted_message_limit")
		return
	}
	if s.details != nil {
		s.details.removeMessage(id)
	}
	s.blockedMessages[id] = true
	s.wakeReaders()
	if t, ok := s.texts[id]; ok {
		delete(s.texts, id)
		s.bytes -= len(t.row.Text)
	}
}
func (d *whatsappDevice) removeHistoricalChat(s *historySession, id string) {
	if s.expired {
		return
	}
	if len(s.blockedChats) >= 1024 {
		d.expireHistoryLocked(s.grant, s, "cleared_chat_limit")
		return
	}
	if s.details != nil {
		delete(s.details.chats, id)
	}
	s.blockedChats[id] = true
	s.wakeReaders()
	delete(s.chats, id)
	for mid, t := range s.texts {
		if t.row.Conversation == id {
			delete(s.texts, mid)
			if s.details != nil {
				s.details.removeMessage(mid)
			}
			s.bytes -= len(t.row.Text)
		}
	}
}
func (d *whatsappDevice) forgetHistoryChat(j types.JID) {
	j = d.chatJID(j)
	d.forgetOwnerItem(j, "", true)
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sessions) == 0 || j.IsEmpty() {
		return
	}
	id := d.archive.threadID(j.String())
	for grant, s := range h.sessions {
		if len(s.blockedChats) >= 1024 {
			d.expireHistoryLocked(grant, s, "cleared_chat_limit")
			continue
		}
		if directJID(j) {
			resolved := s.resolveChat(id, "")
			if _, known := s.chats[resolved]; !known {
				// A clear in an unmapped PN/LID representation could otherwise
				// leave another representation of the same chat readable.
				d.expireHistoryLocked(grant, s, "cleared_unmapped_direct_chat")
				continue
			}
			if resolved != id {
				d.removeHistoricalChat(s, resolved)
			}
		}
		d.removeHistoricalChat(s, id)
	}
}
func (d *whatsappDevice) forgetHistoryMessage(j types.JID, native string) {
	j = d.chatJID(j)
	if native != "" && len(native) <= 256 {
		d.forgetOwnerItem(j, native, false)
	}
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sessions) == 0 || native == "" || len(native) > 256 || j.IsEmpty() {
		return
	}
	id := d.archive.messageID(j.String(), native)
	for grant, s := range h.sessions {
		if len(s.blockedMessages) >= 5000 {
			d.expireHistoryLocked(grant, s, "deleted_message_limit")
			continue
		}
		if directJID(j) {
			s.deletedDirect[native] = true
			// The same native stanza ID may arrive as a PN or LID before a
			// phone mapping becomes available. Remove matching direct copies.
			for otherID, text := range s.texts {
				if text.info.ID == native && directJID(text.info.Chat) {
					d.removeHistoricalText(s, otherID)
				}
			}
		}
		d.removeHistoricalText(s, id)
	}
}
func (d *whatsappDevice) getHistoricalText(grant, chat, id string) (historicalText, bool) {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[grant]
	if s == nil || !d.archive.now().Before(s.expires) {
		return historicalText{}, false
	}
	t, ok := s.texts[id]
	return t, ok && t.row.Conversation == s.resolveChat(chat, "")
}
func (d *whatsappDevice) historyMessageReference(grant, chat, id string) (types.MessageInfo, bool) {
	t, ok := d.getHistoricalText(grant, chat, id)
	if !ok || t.info.IsGroup && !t.info.IsFromMe && !directJID(t.info.Sender) {
		return types.MessageInfo{}, false
	}
	return t.info, true
}
func (d *whatsappDevice) historyMessageText(grant, chat, id string) (string, bool) {
	t, ok := d.getHistoricalText(grant, chat, id)
	if !ok {
		return "", false
	}
	return t.row.Text, true
}
func (d *whatsappDevice) historyChatJID(grant, id string) (types.JID, bool) {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[grant]
	if s == nil || !d.archive.now().Before(s.expires) {
		return types.EmptyJID, false
	}
	c, ok := s.chats[s.resolveChat(id, "")]
	return c.jid, ok
}

func (s *historySession) resolveChat(id, alternate string) string {
	if _, ok := s.chats[id]; ok {
		return id
	}
	if mapped := s.aliases[id]; mapped != "" {
		return mapped
	}
	if _, ok := s.chats[alternate]; ok {
		return alternate
	}
	return id
}

// Only a phone-supplied counterpart explicitly attached to this conversation
// can connect a PN and LID. Never compare just the user portion of two JIDs.
func historyConversationAlternate(c *waHistorySync.Conversation, j types.JID) types.JID {
	if !directJID(j) {
		return types.EmptyJID
	}
	var raw string
	if j.Server == types.DefaultUserServer {
		if c.GetPnJID() != "" && canonicalHistoryAddress(c.GetPnJID()) != j.String() {
			return types.EmptyJID
		}
		raw = c.GetLidJID()
	} else {
		if c.GetLidJID() != "" && c.GetLidJID() != j.String() {
			return types.EmptyJID
		}
		raw = canonicalHistoryAddress(c.GetPnJID())
	}
	alt, err := types.ParseJID(raw)
	if err != nil || alt.Device != 0 || !directJID(alt) || alt.Server == j.Server || len(alt.User) > 128 {
		return types.EmptyJID
	}
	return alt
}

func matchesHistoryJID(c *waHistorySync.Conversation, raw string) bool {
	j, err := types.ParseJID(canonicalHistoryAddress(c.GetID()))
	if err != nil {
		return false
	}
	return matchesSnapshotAddress(raw, c.GetID(), historyConversationAlternate(c, j))
}
