package main

import (
	"fmt"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func addAnchorText(t *testing.T, d *whatsappDevice, j types.JID, id string, at time.Time, fromMe bool) {
	t.Helper()
	ctx := t.Context()
	if err := d.archive.activate(ctx); err != nil {
		t.Fatal(err)
	}
	sender := types.NewJID("5678", types.DefaultUserServer)
	if fromMe {
		sender = d.self.Load().jid
	}
	d.indexEvent(ctx, &events.Message{
		Info: types.MessageInfo{ID: id, Timestamp: at, MessageSource: types.MessageSource{
			Chat: j, IsGroup: j.Server == types.GroupServer, IsFromMe: fromMe, Sender: sender,
		}}, Message: &waE2E.Message{Conversation: new("indexed text")},
	})
}

func TestKnownChatReadsPhoneHistoryWhileAccountSnapshotTimesOut(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	j := types.NewJID("34567", types.GroupServer)
	other := types.NewJID("78901", types.GroupServer)
	addAnchorText(t, d, j, "newest", now.Add(-time.Hour), true)
	at := now.Add(-2 * time.Hour)
	addAnchorText(t, d, j, "oldest", at, false)
	addAnchorText(t, d, other, "unrelated", at.Add(-time.Hour), false)
	list := opInput{Limit: 25}
	read := opInput{shareReadIDs: true, Conversation: d.archive.threadID(j.String()), Limit: 25}
	historyCall(t, d, "alice", "whatsapp_list_history_chats", list)
	now = now.Add(historyResponseWindow + time.Second)
	if got := historyCall(t, d, "alice", "whatsapp_list_history_chats", list).(historicalThreads); got.State != "timed_out" {
		t.Fatal(got.State)
	}
	if got := historyCall(t, d, "alice", "whatsapp_read_history", read).(historicalTexts); got.State != "pending" {
		t.Fatal(got.State)
	}
	req := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if req.GetChatJID() != j.String() || req.GetOldestMsgID() != "oldest" || req.GetOldestMsgTimestampMS() != at.Unix() || req.GetOldestMsgFromMe() || req.GetOnDemandMsgCount() != 50 {
		t.Fatal("incorrect chat history anchor", req)
	}
	historyCall(t, d, "alice", "whatsapp_read_history", read)
	if peer.ids != 2 {
		t.Fatal("concurrent polls resubmitted request", peer.ids)
	}
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: new(j.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(j.String(), "ancient", "older group text", at.Add(-time.Hour))}},
		{ID: new(other.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(other.String(), "forbidden", "other group", at.Add(-time.Hour))}},
	}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-2", "chat-response", snapshot))
	got := historyCall(t, d, "alice", "whatsapp_read_history", read).(historicalTexts)
	if got.State != "received" || len(got.Messages) != 1 || got.Messages[0].Text != "older group text" || peer.ids != 2 {
		t.Fatal(got, peer.ids)
	}
	s := d.historical.sessions["alice"]
	if len(s.chats) != 1 || len(s.texts) != 1 || s.state != "timed_out" {
		t.Fatal("returned unrelated chat or treated single-chat response as account snapshot")
	}
	if got := historyCall(t, d, "other-grant", "whatsapp_read_history", read).(historicalTexts); len(got.Messages) != 0 || got.State != "pending" {
		t.Fatal("cross-grant results", got)
	}
}

func TestChatHistoryPollsAreBoundedAndRequireAnEligibleAnchor(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	j := types.NewJID("34567", types.GroupServer)
	addAnchorText(t, d, j, "indexed", now, false)
	in := opInput{shareReadIDs: true, Conversation: d.archive.threadID(j.String()), Limit: 25}
	poll := func() string { return historyCall(t, d, "grant", "whatsapp_read_history", in).(historicalTexts).State }
	for attempt := 1; attempt <= 3; attempt++ {
		if state := poll(); state != "pending" || peer.ids != attempt {
			t.Fatal(state, peer.ids, attempt)
		}
		now = now.Add(historyResponseWindow + time.Second)
		if state := poll(); state != "timed_out" {
			t.Fatal("lost timeout while polling", state)
		}
		now = now.Add(16 * time.Second)
	}
	if state := poll(); state != "timed_out" || peer.ids != 3 {
		t.Fatal("retry budget exceeded", state, peer.ids)
	}
	d.removeIndexed(t.Context(), j.String(), "indexed")
	fresh := historyCall(t, d, "fresh", "whatsapp_read_history", in).(historicalTexts)
	if fresh.State != "pending" || peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest() != nil {
		t.Fatal("deleted anchor used")
	}
}

func TestPhoneHistoryAloneDoesNotUseRecentIndexAsAnchor(t *testing.T) {
	d, peer := historyFixture(t)
	j := types.NewJID("34567", types.GroupServer)
	addAnchorText(t, d, j, "known", time.Now().Add(-time.Hour), false)
	historyCall(t, d, "only-history", "whatsapp_read_history", opInput{Conversation: d.archive.threadID(j.String()), Limit: 25})
	if peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest() != nil {
		t.Fatal("history-only grant used local index")
	}
}

func TestHistoryAnchorHonorsEveryChatTombstone(t *testing.T) {
	for _, kind := range []string{"original", "alternate", "resolved"} {
		t.Run(kind, func(t *testing.T) {
			d, peer := historyFixture(t)
			dir := d.directory.(*fixtureDirectory)
			addAnchorText(t, d, dir.lid, "key", time.Now().Add(-time.Hour), false)
			p, l := d.archive.threadID(dir.pn.String()), d.archive.threadID(dir.lid.String())
			grant := "grant"
			contacts, _ := operationDirectory("whatsapp_list_contacts")
			handle, err := d.archive.directoryHandle(grant, contacts, dir.pn)
			if err != nil {
				t.Fatal(err)
			}
			s, _, err := d.historySessionLocked(grant, d.archive.now())
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "original":
				s.blockedChats[p] = true
			case "alternate":
				s.blockedChats[l] = true
			case "resolved":
				s.aliases[p] = "resolved"
				s.blockedChats["resolved"] = true
			}
			page, err := d.executeHistory(t.Context(), grant, "whatsapp_read_history", opInput{Conversation: handle, Limit: 25, directoryCap: "whatsapp.contacts_read", shareReadIDs: true})
			if err != nil || len(page.(historicalTexts).Messages) != 0 || peer.ids != 0 {
				t.Fatal("cleared conversation dispatched history", err, peer.ids)
			}
		})
	}
}

func TestGroupDeletionRemovesPersistedAnchor(t *testing.T) {
	d, _ := historyFixture(t)
	group := types.NewJID("5555", types.GroupServer)
	addAnchorText(t, d, group, "test-key", time.Now().Add(-time.Hour), false)
	count := func() int {
		var n int
		if err := d.archive.db.QueryRow("SELECT count(*) FROM action_message_keys WHERE native='test-key'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 1 {
		t.Fatal("missing eligible native key")
	}
	d.removeIndexed(t.Context(), group.String(), "test-key")
	if count() != 0 {
		t.Fatal("native key outlived deleted group text")
	}
	refs, err := d.archive.indexedHistoryReferences(t.Context(), d.archive.threadID(group.String()), "", 1)
	if err != nil || len(refs) != 0 {
		t.Fatal("deleted anchor reusable", err)
	}
}

func TestFullChatRequestBudgetAllowsCachedRead(t *testing.T) {
	d, peer := historyFixture(t)
	group := types.NewJID("5555", types.GroupServer)
	addAnchorText(t, d, group, "anchor", time.Now().Add(-time.Hour), false)
	cid := d.archive.threadID(group.String())
	s, _, err := d.historySessionLocked("grant", d.archive.now())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		s.older[fmt.Sprint(i)] = &olderRequest{state: "pending"}
	}
	s.state = "received"
	result := historyCall(t, d, "grant", "whatsapp_read_history", opInput{Conversation: cid, Limit: 25, shareReadIDs: true}).(historicalTexts)
	if result.State != "received" || peer.ids != 0 {
		t.Fatal("prefetch overrode cached result", result, peer.ids)
	}
}

func TestChatOnlyReadDoesNotStartAccountSync(t *testing.T) {
	d, peer := historyFixture(t)
	j := types.NewJID("23450", types.DefaultUserServer)
	in := opInput{ChatOnly: true, Limit: 3, Conversation: d.archive.threadID(j.String()), shareReadIDs: true, historyStatus: true}
	read := func() historicalTexts {
		return historyCall(t, d, "reader", "whatsapp_read_history", in).(historicalTexts)
	}
	if r := read(); r.State != "not_requested" || r.AnchorStatus != "unavailable" || len(r.Messages) != 0 || peer.ids != 0 {
		t.Fatalf("empty strict read: %+v, requests %d", r, peer.ids)
	}
	historyCall(t, d, "reader", "whatsapp_list_history_chats", opInput{Limit: 3})
	if r := read(); r.State != "not_requested" || r.RequestScope != "none" || peer.ids != 1 {
		t.Fatal("unrelated account request attributed to chat", r)
	}
	addAnchorText(t, d, j, "fixture-anchor", time.Now().Add(-time.Minute), false)
	if r := read(); r.RequestScope != "chat" || r.AnchorStatus != "used" || peer.ids != 2 {
		t.Fatal("eligible anchor did not start a targeted request", r)
	}
}
