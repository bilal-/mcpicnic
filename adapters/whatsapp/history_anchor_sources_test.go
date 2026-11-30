package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func watchHistoryPoll(t *testing.T, d *whatsappDevice, grant string) (string, types.JID) {
	t.Helper()
	contacts := d.directory.(*fixtureDirectory)
	if _, err := d.openActionWindow(grant, contacts.pn, true); err != nil {
		t.Fatal(err)
	}
	d.observeActionEvent(t.Context(), &events.Message{
		Info: types.MessageInfo{ID: "poll-native", Timestamp: d.archive.now().Add(-time.Minute),
			MessageSource: types.MessageSource{Chat: contacts.lid, Sender: contacts.lid}},
		Message: &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{Name: new("Fixture question")}},
	})
	return d.archive.threadID(contacts.pn.String()), contacts.lid
}

func TestRichWatchAnchorsOnlyAuthorizedChatHistory(t *testing.T) {
	d, peer := historyFixture(t)
	t.Cleanup(d.resetMessageActions)
	id, lid := watchHistoryPoll(t, d, "reader")
	in := opInput{Conversation: id, Limit: 10, historyStatus: true, shareReadIDs: true, shareRichRefs: true}
	member := func(grant string, args opInput) historicalTexts {
		return historyCall(t, d, grant, "whatsapp_read_history", args).(historicalTexts)
	}
	if got := member("other", in); got.RequestScope != "account" || got.AnchorStatus != "unavailable" {
		t.Fatal("foreign window supplied an anchor", got)
	}
	noRecent := in
	noRecent.shareReadIDs = false
	if got := member("reader", noRecent); got.RequestScope != "account" || got.AnchorStatus != "unavailable" {
		t.Fatal("history permission alone used a rich item", got)
	}
	noRich := in
	noRich.shareRichRefs = false
	if got := member("reader", noRich); got.RequestScope != "account" || got.AnchorStatus != "unavailable" {
		t.Fatal("removed rich-item permission reused an observed poll", got)
	}
	if got := member("reader", in); got.RequestScope != "chat" || got.AnchorStatus != "used" {
		t.Fatal(got)
	}
	anchor := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if anchor.GetOldestMsgID() != "poll-native" || anchor.GetChatJID() != lid.String() {
		t.Fatalf("unexpected native request: %v", anchor)
	}
	other := types.NewJID("123456", types.HiddenUserServer)
	older := func(j types.JID) *waHistorySync.Conversation {
		return &waHistorySync.Conversation{ID: new(j.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(j.String(), "older", "earlier text", d.archive.now().Add(-time.Hour))}}
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-3", "chunk", &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{older(lid), older(other)},
	}))
	if got := member("reader", in); len(got.Messages) != 1 || got.Messages[0].Conversation != d.archive.threadID(lid.String()) || len(d.historical.sessions["reader"].chats) != 1 || got.AnchorStatus != "" {
		t.Fatal("missing canonical chat or misleading cached result", got)
	}
}

func TestRichHistoryOperationsUseObservedReferences(t *testing.T) {
	for _, op := range []string{"whatsapp_request_history_items", "whatsapp_history_details"} {
		t.Run(op, func(t *testing.T) {
			d, peer := historyFixture(t)
			t.Cleanup(d.resetMessageActions)
			id, lid := watchHistoryPoll(t, d, "reader")
			in := opInput{Conversation: id, Limit: 5, shareReadIDs: true, shareRichRefs: true}
			historyCall(t, d, "reader", op, in)
			key := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
			if key.GetOldestMsgID() != "poll-native" || key.GetChatJID() != lid.String() {
				t.Fatal("account fallback", key)
			}
			c := &waHistorySync.Conversation{ID: new(lid.String()), MarkedAsUnread: new(true), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(lid.String(), "earlier", "older item", d.archive.now().Add(-time.Hour))}}
			d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "chunk", &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{c}}))
			result := historyCall(t, d, "reader", op, in)
			if op == "whatsapp_history_details" {
				page := result.(historyDetailsPage)
				if len(page.Chats) != 1 || page.Chats[0].ID != d.archive.threadID(lid.String()) {
					t.Fatal("failed to resolve verified alias in reply", page)
				}
			} else if _, err := d.findActionRecord("reader", id, d.archive.messageID(d.directory.(*fixtureDirectory).pn.String(), "earlier")); err != nil {
				t.Fatal("historical item disappeared under directory alias", err)
			}
		})
	}
}

func TestExpiredRichWatchCannotAnchorHistory(t *testing.T) {
	d, _ := historyFixture(t)
	t.Cleanup(d.resetMessageActions)
	now := time.Now().UTC()
	d.archive.now = func() time.Time { return now }
	id, _ := watchHistoryPoll(t, d, "reader")
	now = now.Add(actionTTL + time.Second)
	got := historyCall(t, d, "reader", "whatsapp_read_history", opInput{Conversation: id, historyStatus: true, shareReadIDs: true, shareRichRefs: true, Limit: 2}).(historicalTexts)
	if got.RequestScope != "account" || got.AnchorStatus != "unavailable" {
		t.Fatal(got)
	}
}

func TestRichAnchorTombstoneWhileWaiting(t *testing.T) {
	for _, op := range []string{"whatsapp_read_history", "whatsapp_request_history_items", "whatsapp_history_details"} {
		t.Run(op, func(t *testing.T) {
			d, _ := historyFixture(t)
			t.Cleanup(d.resetMessageActions)
			id, lid := watchHistoryPoll(t, d, "reader")
			in := opInput{Conversation: id, Limit: 2, shareReadIDs: true, shareRichRefs: true, historyStatus: true}
			historyCall(t, d, "reader", op, in)
			s := d.historical.sessions["reader"]
			// A chat lock/removal for the PN can race the reply keyed by its LID.
			d.historical.mu.Lock()
			d.removeHistoricalChat(s, id)
			d.historical.mu.Unlock()
			c := &waHistorySync.Conversation{ID: new(lid.String()), MarkedAsUnread: new(true), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(lid.String(), "old", "private", d.archive.now().Add(-time.Hour))}}
			d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "late", &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{c}}))
			if len(s.texts) > 0 || len(s.chats) > 0 || s.details != nil && len(s.details.chats) > 0 {
				t.Fatal("blocked alias admitted a history row")
			}
		})
	}
}

func TestConflictingWatchAliasesCannotSelectEitherPeer(t *testing.T) {
	d, peer := historyFixture(t)
	t.Cleanup(d.resetMessageActions)
	id, _ := watchHistoryPoll(t, d, "reader")
	dir := d.directory.(*fixtureDirectory)
	other := types.NewJID("564234", types.HiddenUserServer)
	d.actions.mu.Lock()
	d.actions.windows[actionScope{"reader", d.archive.threadID(other.String())}] = &actionWindow{jid: other, alternate: dir.pn, observe: true, expires: d.archive.now().Add(actionTTL)}
	d.actions.mu.Unlock()
	got := historyCall(t, d, "reader", "whatsapp_read_history", opInput{Conversation: id, Limit: 2, shareReadIDs: true, shareRichRefs: true, historyStatus: true}).(historicalTexts)
	if got.AnchorStatus != "unavailable" || peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest() != nil {
		t.Fatal("conflicting watch addresses admitted a key", got)
	}
}

func TestRichReadHeaderLimitedToNativeReferenceConsumers(t *testing.T) {
	h := handler(&manager{}, "internal")
	for _, tc := range []struct {
		op, body string
		values   []string
		status   int
	}{
		{"whatsapp_read_history", `{"conversation_id":"fixture"}`, []string{"1"}, 404},
		{"whatsapp_request_older_history", `{"conversation_id":"fixture"}`, []string{"1"}, 404},
		{"whatsapp_history_details", `{"conversation_id":"fixture"}`, []string{"1"}, 404},
		{"whatsapp_request_history_items", `{"conversation_id":"fixture"}`, []string{"1"}, 404},
		{"get_message_receipt", `{"conversation_id":"fixture","message_id":"item"}`, []string{"1"}, 404},
		{"whatsapp_search_history", `{"query":"fixture"}`, []string{"1"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"fixture"}`, []string{"1", "1"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"fixture"}`, []string{"false"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"fixture","shareRichRefs":true}`, nil, 400},
	} {
		req := httptest.NewRequest("POST", "/v1/connections/absent/operations/"+tc.op, strings.NewReader(tc.body))
		for k, v := range map[string]string{"Authorization": "Bearer internal", "X-MCPicnic-Owner": "fixture", "X-MCPicnic-Grant": "fixture", "Content-Type": "application/json"} {
			req.Header.Set(k, v)
		}
		for _, v := range tc.values {
			req.Header.Add("X-MCPicnic-Rich-Read", v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s %v: got %d, want %d", tc.op, tc.values, rec.Code, tc.status)
		}
	}
}
