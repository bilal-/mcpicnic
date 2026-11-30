package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

func TestRichHistoryUsesKnownChatAnchorAndAcceptsLatePhoneItems(t *testing.T) {
	d, peer := historyFixture(t)
	defer d.resetMessageActions()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	group := types.NewJID("333", types.GroupServer)
	addAnchorText(t, d, group, "anchor", now.Add(-time.Hour), false)
	in := opInput{Conversation: d.archive.threadID(group.String())}
	request := func() historyState {
		return historyCall(t, d, "reader", "whatsapp_request_history_items", in).(historyState)
	}
	if state := request(); state.State != "pending" {
		t.Fatal(state)
	}
	native := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if native.GetChatJID() != group.String() || native.GetOldestMsgID() != "anchor" || native.GetOnDemandMsgCount() != 50 {
		t.Fatalf("wrong on-demand request: %v", native)
	}
	now = now.Add(historyResponseWindow + time.Second)
	if state := request(); state.State != "timed_out" || peer.ids != 1 {
		t.Fatal(state, peer.ids)
	}
	item := func(jid, id string, msg *waE2E.Message) *waHistorySync.HistorySyncMsg {
		w := historyWebMessage(jid, id, "", now.Add(-2*time.Hour))
		w.Message.Key.Participant = new("700@s.whatsapp.net")
		w.Message.Message = msg
		return w
	}
	doc := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Mimetype: new("application/pdf"), FileName: new("example.pdf"), FileLength: new(uint64(3)), DirectPath: new("/v/t/file")}}
	poll := (&whatsmeow.Client{}).BuildPollCreation("When?", []string{"Today", "Tomorrow"}, 1)
	jid := group.String()
	data := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: new(jid), Messages: []*waHistorySync.HistorySyncMsg{item(jid, "file", doc), item(jid, "poll", poll)}},
		{ID: new("555@g.us"), Messages: []*waHistorySync.HistorySyncMsg{item("555@g.us", "foreign", doc)}},
	}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "late-rich-items", data))
	if state := request(); state.State != "received" || peer.ids != 1 {
		t.Fatal(state, peer.ids)
	}
	items := d.actionItems(actionScope{"reader", in.Conversation}, 10)["items"].([]actionItem)
	if len(items) != 2 {
		t.Fatal(items)
	}
	kinds := map[string]bool{}
	for _, rec := range items {
		kinds[rec.Kind] = true
	}
	if !kinds["document"] || !kinds["poll"] {
		t.Fatal(items)
	}
	if got := d.actionItems(actionScope{"other-grant", in.Conversation}, 10)["items"].([]actionItem); len(got) != 0 {
		t.Fatal("cross-grant result")
	}
}

func TestRichHistoryWaitsForAnchoredReplyInSameCall(t *testing.T) {
	d, peer := historyFixture(t)
	defer d.resetMessageActions()
	group := types.NewJID("333", types.GroupServer)
	now := time.Now().UTC().Truncate(time.Second)
	addAnchorText(t, d, group, "anchor", now.Add(-time.Hour), false)
	in := opInput{Conversation: d.archive.threadID(group.String()), historyWait: 2 * time.Second}
	done := make(chan error, 1)
	go func() {
		value, err := d.executeHistory(t.Context(), "reader", "whatsapp_request_history_items", in)
		if err == nil && value.(historyState).State != "received" {
			err = unavailable
		}
		done <- err
	}()
	awaitRegisteredReader(t, d)
	jid := group.String()
	w := historyWebMessage(jid, "doc", "", now.Add(-2*time.Hour))
	w.Message.Key.Participant = new("700@s.whatsapp.net")
	w.Message.Message = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Mimetype: new("application/pdf"), FileName: new("example.pdf")}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "async-rich", &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: &jid, Messages: []*waHistorySync.HistorySyncMsg{w}}}}))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	items := d.actionItems(actionScope{"reader", in.Conversation}, 10)["items"].([]actionItem)
	if peer.ids != 1 || len(items) != 1 || items[0].Filename != "example.pdf" {
		t.Fatal("history read did not populate the selected chat", peer.ids, items)
	}
}
