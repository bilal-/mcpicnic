package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

func TestKnownChatDetailsAfterAccountTimeout(t *testing.T) {
	d, p := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	j := types.NewJID("34567", types.GroupServer)
	other := types.NewJID("78901", types.GroupServer)
	addAnchorText(t, d, j, "start", now.Add(-time.Hour), false)
	_ = historyCall(t, d, "member", "whatsapp_history_details", opInput{Limit: 10})
	now = now.Add(historyResponseWindow + time.Second)
	if got := historyCall(t, d, "member", "whatsapp_history_details", opInput{Limit: 10}).(historyDetailsPage); got.State != "timed_out" {
		t.Fatal(got.State)
	}
	in := opInput{Limit: 10, Conversation: d.archive.threadID(j.String()), shareReadIDs: true}
	page := func() historyDetailsPage {
		return historyCall(t, d, "member", "whatsapp_history_details", in).(historyDetailsPage)
	}
	if got := page(); got.State != "pending" {
		t.Fatal(got.State)
	}
	req := p.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if req.GetOldestMsgID() != "start" || req.GetChatJID() != j.String() || p.ids != 2 {
		t.Fatal("wrong history request")
	}
	web := historyWebMessage(j.String(), "older", "earlier", now.Add(-time.Hour*2))
	web.Message.Starred = new(true)
	otherWeb := historyWebMessage(other.String(), "different", "private", now.Add(-time.Hour*2))
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: new(j.String()), Pinned: new(uint32(1)), Messages: []*waHistorySync.HistorySyncMsg{web}}, {ID: new(other.String()), Messages: []*waHistorySync.HistorySyncMsg{otherWeb}},
	}}
	// The wider cache already knows the other conversation. Its metadata is
	// still outside the scope of this chat-specific reply.
	s := d.historical.sessions["member"]
	s.chats[d.archive.threadID(other.String())] = historicalChat{thread: thread{ID: d.archive.threadID(other.String()), Label: "Other"}}
	now = now.Add(historyResponseWindow + time.Second)
	if got := page(); got.State != "timed_out" {
		t.Fatal(got.State)
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-2", "detail-response", snapshot))
	got := page()
	if got.State != "received" || len(got.Chats) != 1 || got.Chats[0].Pinned == nil || !*got.Chats[0].Pinned || len(got.Messages) != 1 || got.Messages[0].Starred == nil || !*got.Messages[0].Starred || p.ids != 2 {
		t.Fatal(got)
	}
	if len(s.details.chats) != 1 || len(s.details.messages) != 1 {
		t.Fatal("unrelated chat metadata imported")
	}
	in.shareReadIDs = false
	otherPage := historyCall(t, d, "no-index", "whatsapp_history_details", in).(historyDetailsPage)
	if otherPage.State != "pending" || len(otherPage.Messages) != 0 || p.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest() != nil {
		t.Fatal("unpermitted index access")
	}
}

func TestMetadataReadWaitsForMatchingChatInSameCall(t *testing.T) {
	d, peer := historyFixture(t)
	j := types.NewJID("12345", types.GroupServer)
	now := time.Now().UTC().Truncate(time.Second)
	addAnchorText(t, d, j, "present", now, false)
	in := opInput{Limit: 10, Conversation: d.archive.threadID(j.String()), shareReadIDs: true, historyWait: time.Second}
	type result struct {
		page historyDetailsPage
		err  error
	}
	done := make(chan result, 1)
	go func() {
		out, err := d.executeHistory(t.Context(), "reader", "whatsapp_history_details", in)
		page, _ := out.(historyDetailsPage)
		done <- result{page, err}
	}()
	awaitRegisteredReader(t, d)
	old := historyWebMessage(j.String(), "previous", "older text", now.Add(-time.Hour))
	old.Message.Starred = new(true)
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(j.String()), Messages: []*waHistorySync.HistorySyncMsg{old}}}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "result", blob))
	got := <-done
	if got.err != nil || got.page.State != "received" || len(got.page.Messages) != 1 || got.page.Messages[0].Starred == nil || !*got.page.Messages[0].Starred || peer.ids != 1 {
		t.Fatal("metadata wait lost reply", got)
	}
}

func TestHistoryDetailsPerMessageEvidenceAndAnchor(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	group, other := types.NewJID("111", types.GroupServer), types.NewJID("222", types.GroupServer)
	for i, key := range []string{"a", "b", "c", "d"} {
		addAnchorText(t, d, group, key, now.Add(time.Duration(i-5)*time.Hour), false)
	}
	addAnchorText(t, d, other, "different-chat", now.Add(-4*time.Hour+time.Second), false)
	probe := func(key string) historyDetailsPage {
		return historyCall(t, d, "g", "whatsapp_history_details", opInput{Conversation: d.archive.threadID(group.String()), MessageID: d.archive.messageID(group.String(), key), shareReadIDs: true, Limit: 5}).(historyDetailsPage)
	}
	checkAnchor := func(got historyDetailsPage, key string, sends int) {
		t.Helper()
		req := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
		if got.State != "pending" || got.TargetObserved != nil || peer.ids != sends || req.GetChatJID() != group.String() || req.GetOldestMsgID() != key {
			t.Fatalf("unexpected anchor for probe: page=%+v anchor=%v sends=%v", got, req, peer.ids)
		}
	}
	checkAnchor(probe("b"), "c", 1)
	reply := func(req string, syncType waHistorySync.HistorySync_HistorySyncType, conv, native string) {
		web := historyWebMessage(conv, native, "fixture", now.Add(-4*time.Hour))
		blob := &waHistorySync.HistorySync{SyncType: syncType.Enum(), Conversations: []*waHistorySync.Conversation{{ID: &conv, Messages: []*waHistorySync.HistorySyncMsg{web}}}}
		d.observeHistory(t.Context(), historyNotification(t, d, req, req+"-answer", blob))
	}
	reply("peer-1", waHistorySync.HistorySync_ON_DEMAND, group.String(), "b")
	if got := probe("b"); got.State != "received" || got.TargetObserved == nil || !*got.TargetObserved || len(got.Messages) != 1 {
		t.Fatal(got)
	}

	checkAnchor(probe("a"), "b", 2)
	reply("peer-2", waHistorySync.HistorySync_ON_DEMAND, other.String(), "a")
	for range 2 {
		if got := probe("a"); got.State != "received" || got.TargetObserved == nil || *got.TargetObserved || len(got.Messages) != 0 || peer.ids != 2 {
			t.Fatal(got)
		}
	}
	// There is no native key after d. A page before d would exclude it.
	if got := probe("d"); got.State != "pending" || got.TargetObserved != nil || peer.ids != 3 || peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest() != nil {
		t.Fatal(got)
	}
	reply("peer-3", waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND, group.String(), "a")
	for range 2 {
		if got := probe("d"); got.State != "received" || got.TargetObserved == nil || *got.TargetObserved || peer.ids != 3 {
			t.Fatal(got)
		}
	}
	targetChat := func(id string) historyDetailsPage {
		return historyCall(t, d, "g", "whatsapp_history_details", opInput{Conversation: id, Limit: 5}).(historyDetailsPage)
	}
	if got := targetChat(d.archive.threadID(group.String())); got.TargetObserved == nil || !*got.TargetObserved {
		t.Fatal(got)
	}
	if got := targetChat(d.archive.threadID(other.String())); got.TargetObserved == nil || *got.TargetObserved {
		t.Fatal(got)
	}
	if got := targetChat(""); got.TargetObserved != nil {
		t.Fatal(got)
	}
	d.forgetHistoryChat(group)
	if _, err := d.executeHistory(t.Context(), "g", "whatsapp_history_details", opInput{Conversation: d.archive.threadID(group.String()), MessageID: d.archive.messageID(group.String(), "b"), Limit: 5}); err != missing {
		t.Fatal("cleared target accessible", err)
	}
}

func TestHistoryDetailsDirectAliasMessage(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	pn, lid := types.NewJID("777", types.DefaultUserServer), types.NewJID("888", types.HiddenUserServer)
	addAnchorText(t, d, pn, "target", now.Add(-2*time.Hour), false)
	addAnchorText(t, d, pn, "later", now.Add(-time.Hour), false)
	in := opInput{Conversation: d.archive.threadID(pn.String()), directoryAltID: d.archive.threadID(lid.String()), MessageID: d.archive.messageID(pn.String(), "target"), shareReadIDs: true, Limit: 2}
	get := func() historyDetailsPage {
		return historyCall(t, d, "g", "whatsapp_history_details", in).(historyDetailsPage)
	}
	if got := get(); got.State != "pending" || got.TargetObserved != nil {
		t.Fatal(got)
	}
	web := historyWebMessage(lid.String(), "target", "fixture", now.Add(-2*time.Hour))
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(lid.String()), PnJID: new(pn.String()), Messages: []*waHistorySync.HistorySyncMsg{web}}}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "mapped", blob))
	got := get()
	if got.State != "received" || got.TargetObserved == nil || !*got.TargetObserved || len(got.Messages) != 1 || got.Messages[0].ID != d.archive.messageID(lid.String(), "target") || peer.ids != 1 {
		t.Fatal(got)
	}
	d.forgetHistoryMessage(lid, "target")
	if _, err := d.executeHistory(t.Context(), "g", "whatsapp_history_details", in); err != missing {
		t.Fatal("deleted alias still available", err)
	}
}

func TestHistoryDetailsFailureWakesReader(t *testing.T) {
	d, peer := historyFixture(t)
	chat := types.NewJID("1234", types.GroupServer)
	addAnchorText(t, d, chat, "anchor", time.Now().Add(-time.Hour), false)
	in := opInput{Conversation: d.archive.threadID(chat.String()), shareReadIDs: true, Limit: 1, historyWait: 10 * time.Second}
	done := make(chan historyDetailsPage, 1)
	go func() {
		out, _ := d.executeHistory(t.Context(), "reader", "whatsapp_history_details", in)
		page, _ := out.(historyDetailsPage)
		done <- page
	}()
	awaitRegisteredReader(t, d)
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum()}
	ev := historyNotification(t, d, "peer-1", "damaged", blob)
	ev.Message.GetProtocolMessage().GetHistorySyncNotification().InitialHistBootstrapInlinePayload = []byte("corrupt")
	d.observeHistory(t.Context(), ev)
	select {
	case got := <-done:
		if got.State != "failed" || got.TargetObserved != nil || peer.ids != 1 {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting metadata reader did not wake on correlated failure")
	}
}
