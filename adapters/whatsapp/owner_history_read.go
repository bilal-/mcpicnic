package main

import (
	"context"
	"slices"
	"strings"
)

const ownerPagePrefix = "saved~"

// Owner pairing material is visible only to historical read operations after
// the hub checks the grant. Never copy it to the live index or grant session.
func (d *whatsappDevice) readOwnerHistory(ctx context.Context, grant, op string, in *opInput) (any, error) {
	if op != "whatsapp_list_history_chats" && op != "whatsapp_read_history" && op != "whatsapp_search_history" {
		return nil, nil
	}
	savedCursor := strings.HasPrefix(in.Cursor, ownerPagePrefix)
	if in.Cursor != "" && !savedCursor {
		return nil, nil
	} // live phone page
	if !d.ownerImportEnabled() {
		if savedCursor {
			return nil, invalidCursor
		}
		return nil, nil
	}
	if in.Limit < 1 || in.Limit > 100 {
		return nil, invalid
	}
	scope := d.archive.mac("owner-pairing-history", grant, op, in.Conversation, in.Query)
	var pos position
	if savedCursor {
		if in.Cursor == ownerPagePrefix {
			return nil, invalidCursor
		}
		var err error
		pos, err = d.archive.position(scope, strings.TrimPrefix(in.Cursor, ownerPagePrefix))
		if err != nil {
			return nil, err
		}
		if pos.ID == "phone" {
			in.Cursor = ""
			return nil, nil
		}
	} else {
		// A prior explicit request for this conversation may already have
		// brought back an older page. Give that page priority on the next read.
		if op == "whatsapp_read_history" && d.hasPhoneHistoryFor(grant, *in) {
			return nil, nil
		}
	}
	chats, texts, err := d.ownerHistoryPage(ctx, op != "whatsapp_list_history_chats")
	if err != nil {
		return nil, unavailable
	}
	next := func(p position) string { return ownerPagePrefix + d.archive.cursor(scope, p) }
	// The signed transition lets a reader continue past the saved material
	// into the normal grant-scoped phone-history request.
	phone := next(position{ID: "phone"})
	state := historyState{Coverage: "partial", State: "received"}
	var diagnostics historyDiagnostics
	if in.historyStatus {
		diagnostics = historyDiagnostics{"none", "not_sent"}
	}
	if op == "whatsapp_list_history_chats" {
		rows := make([]thread, 0, len(chats))
		for _, chat := range chats {
			if chat.ID > pos.ID {
				rows = append(rows, chat.thread)
			}
		}
		if len(rows) == 0 {
			in.Cursor = ""
			return nil, nil
		}
		slices.SortFunc(rows, func(a, b thread) int { return strings.Compare(a.ID, b.ID) })
		cursor := phone
		if len(rows) > in.Limit {
			rows = rows[:in.Limit]
			cursor = next(position{ID: rows[len(rows)-1].ID})
		}
		return historicalThreads{Source: "pairing_import", historyState: state, historyDiagnostics: diagnostics, Threads: rows, Cursor: cursor}, nil
	}
	matchChats := map[string]bool{in.Conversation: true}
	if in.directoryAltID != "" {
		matchChats[in.directoryAltID] = true
	}
	if op == "whatsapp_read_history" {
		for _, chat := range chats {
			if conflictingTargetPair(in.Conversation, in.directoryAltID, chat.ID, chat.alternate) {
				return nil, unavailable
			}
			if chat.alternate != "" && (chat.alternate == in.Conversation || chat.alternate == in.directoryAltID) {
				matchChats[chat.ID] = true
			}
		}
	}
	if op == "whatsapp_read_history" && in.directoryCap == "whatsapp.contacts_read" && in.directoryJID != "" && in.historyStatus {
		in.pairingChatStatus = "no_saved_chat"
		for _, c := range chats {
			if matchChats[c.ID] {
				in.pairingChatStatus = "chat_saved"
				break
			}
		}
		if in.pairingChatStatus == "no_saved_chat" {
			var reset bool
			err := d.archive.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM owner_history WHERE id='direct-reset' AND expires>?)", d.archive.now().UnixMilli()).Scan(&reset)
			if err != nil {
				return nil, unavailable
			}
			if reset {
				in.pairingChatStatus = "no_saved_chat_after_direct_reset"
			}
		}
	}
	query := strings.ToLower(in.Query)
	rows := make([]historicalText, 0, len(texts))
	for _, t := range texts {
		if op == "whatsapp_read_history" && !matchChats[t.row.Conversation] {
			continue
		}
		if op == "whatsapp_search_history" && !strings.Contains(strings.ToLower(t.row.Text), query) {
			continue
		}
		ts := t.info.Timestamp.UnixMilli()
		if pos.ID != "" && (ts > pos.TS || ts == pos.TS && t.row.ID >= pos.ID) {
			continue
		}
		rows = append(rows, t)
	}
	if len(rows) == 0 {
		in.Cursor = ""
		return nil, nil
	}
	slices.SortFunc(rows, func(a, b historicalText) int {
		if delta := b.info.Timestamp.Compare(a.info.Timestamp); delta != 0 {
			return delta
		}
		return strings.Compare(b.row.ID, a.row.ID)
	})
	cursor := phone
	if len(rows) > in.Limit {
		rows = rows[:in.Limit]
		last := rows[len(rows)-1]
		cursor = next(position{TS: last.info.Timestamp.UnixMilli(), ID: last.row.ID})
	}
	out := historicalTexts{PairingChatStatus: in.pairingChatStatus, Source: "pairing_import", historyState: state, historyDiagnostics: diagnostics, Messages: make([]message, 0, len(rows)), Cursor: cursor}
	for _, row := range rows {
		out.Messages = append(out.Messages, row.row)
	}
	return out, nil
}

func (d *whatsappDevice) hasPhoneHistoryFor(grant string, in opInput) bool {
	h := &d.historical
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[grant]
	if s == nil || !d.archive.now().Before(s.expires) {
		return false
	}
	chat := s.resolveChat(in.Conversation, in.directoryAltID)
	req := s.requestForChat(chat, in.directoryAltID)
	if req == nil || req.state != "received" {
		return false
	}
	for _, t := range s.texts {
		if t.row.Conversation == chat || t.row.Conversation == in.directoryAltID {
			return true
		}
	}
	return false
}
