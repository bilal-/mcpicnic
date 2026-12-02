package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// An excluded live delivery leaves no replayable poll. A subsequent, authorized
// phone history response can independently supply it with its protection metadata.
func TestExcludedPhonePollRecoveredByAuthorizedLaterAnchor(t *testing.T) {
	d, phone := directoryFixture(t)
	d.historical.peer = &fixtureHistoryPeer{}
	t.Cleanup(d.clearHistory)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	chat := phone.pn
	target := opInput{Conversation: d.archive.threadID(chat.String()), Limit: 20}
	addAnchorText(t, d, chat, "before", now.Add(-time.Hour), false)
	call := func(grant, op string, in opInput) any {
		t.Helper()
		value, err := d.execute(ctx, grant, op, in)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return value
	}
	watch := target
	watch.StartPollTest = true
	challenge := call("reader", "whatsapp_list_message_items", watch).(map[string]any)["poll_test"].(*phonePollTest)
	call("other", "whatsapp_list_message_items", target)
	poll := (&whatsmeow.Client{}).BuildPollCreation(challenge.Title, challenge.Options[:], 1)
	at := now.Add(-time.Second)
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: d.self.Load().jid, IsFromMe: true}, ID: "original-poll", Timestamp: at}
	// Use the ordinary poll payload from the primary device.
	live := &events.Message{Info: info, RawMessage: &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{DestinationJID: new(chat.String()), Message: poll}}}
	d.observeActionEvent(ctx, live.UnwrapRaw())
	page := call("reader", "whatsapp_list_message_items", target).(map[string]any)
	if page["poll_test"].(*phonePollTest).State != "excluded_unknown_timer" || len(page["items"].([]actionItem)) != 0 {
		t.Fatal("withheld live payload was stored")
	}

	request := target
	request.AnchorAfter = at
	noAnchor := call("reader", "whatsapp_request_history_items", request).(map[string]string)
	if noAnchor["request_scope"] != "none" || noAnchor["anchor_status"] != "unavailable" || d.historical.peer.(*fixtureHistoryPeer).ids != 0 {
		t.Fatal("missing later anchor must not dispatch a phone request")
	}
	addAnchorText(t, d, chat, "later", now, false)
	call("reader", "whatsapp_request_history_items", request)
	peer := d.historical.peer.(*fixtureHistoryPeer)
	if anchor := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest(); anchor.GetOldestMsgID() != "later" || anchor.GetChatJID() != chat.String() {
		t.Fatal("expected the specified later message in this chat")
	}

	item := func(id string) *waHistorySync.HistorySyncMsg {
		w := historyWebMessage(chat.String(), id, "", at)
		w.Message.Key.FromMe = new(true)
		w.Message.Message = poll
		return w
	}
	protected := item("protected")
	protected.Message.EphemeralDuration = new(uint32(86400))
	d.observeHistory(ctx, historyNotification(t, d, "peer-1", "rich-response", &waHistorySync.HistorySync{
		SyncType:      waHistorySync.HistorySync_ON_DEMAND.Enum(),
		Conversations: []*waHistorySync.Conversation{{ID: new(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{protected, item(info.ID)}}},
	}))
	page = call("reader", "whatsapp_list_message_items", target).(map[string]any)
	items := page["items"].([]actionItem)
	if len(items) != 1 || !items[0].Outgoing || items[0].Text != challenge.Title || items[0].ID != d.archive.messageID(chat.String(), info.ID) {
		t.Fatalf("wrong recovered items: %v", items)
	}
	if foreign := call("other", "whatsapp_list_message_items", target).(map[string]any)["items"].([]actionItem); len(foreign) != 0 {
		t.Fatal("other grant received historical poll")
	}
	target.MessageID = items[0].ID
	if call("reader", "whatsapp_poll_results", target).(map[string]any)["question"] != challenge.Title {
		t.Fatal("poll results unavailable")
	}
	target.shareRichRefs = true
	if r := call("reader", "get_message_receipt", target).(receiptEvidence); r.State != "unknown" || r.WatchingSince == "" {
		t.Fatal("expected new receipt watch without prior evidence", r)
	}
}
