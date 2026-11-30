package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
)

func TestLateHistoryAfterTimeoutAndRetryStaysWithGrant(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	chat := "12345@g.us"
	at := now.Add(-time.Hour)
	lookup := func(grant string) historicalThreads {
		return historyCall(t, d, grant, "whatsapp_list_history_chats", opInput{Limit: 10}).(historicalThreads)
	}
	lookup("first")
	lookup("other")
	now = now.Add(historyResponseWindow + time.Second)
	if got := lookup("first"); got.State != "timed_out" {
		t.Fatal(got.State)
	}
	now = now.Add(16 * time.Second)
	if got := lookup("first"); got.State != "pending" || peer.ids != 3 {
		t.Fatalf("retry state %s, sent %d requests", got.State, peer.ids)
	}
	late := &waHistorySync.HistorySync{
		SyncType:      waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(),
		Conversations: []*waHistorySync.Conversation{{ID: &chat, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(chat, "anchor", "before pairing", at)}}},
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "late-first", late))
	if got := lookup("first"); got.State != "received" || len(got.Threads) != 1 {
		t.Fatalf("late response missing from requesting grant: %v", got)
	}
	if got := lookup("other"); got.State == "received" || len(got.Threads) != 0 {
		t.Fatal("late response crossed grants")
	}

	in := opInput{shareReadIDs: true, Conversation: d.archive.threadID(chat), Limit: 10}
	older := func() historyState {
		return historyCall(t, d, "first", "whatsapp_request_older_history", in).(historyState)
	}
	if got := older(); got.State != "pending" || peer.ids != 4 {
		t.Fatal(got, peer.ids)
	}
	now = now.Add(historyResponseWindow + time.Second)
	if got := older(); got.State != "timed_out" {
		t.Fatal(got)
	}
	now = now.Add(16 * time.Second)
	if got := older(); got.State != "pending" || peer.ids != 5 {
		t.Fatal(got, peer.ids)
	}
	late.SyncType = waHistorySync.HistorySync_ON_DEMAND.Enum()
	late.Conversations[0].Messages = []*waHistorySync.HistorySyncMsg{historyWebMessage(chat, "older", "earlier page", at.Add(-time.Hour))}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-4", "late-page", late))
	got := historyCall(t, d, "first", "whatsapp_read_history", in).(historicalTexts)
	if got.State != "received" || len(got.Messages) != 2 {
		t.Fatal(got)
	}
	// Request a new anchor. A response to the superseded page cannot complete it.
	if state := older(); state.State != "pending" || peer.ids != 6 {
		t.Fatal(state, peer.ids)
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-5", "old-page", late))
	if got := historyCall(t, d, "first", "whatsapp_read_history", in).(historicalTexts); got.State != "pending" {
		t.Fatal(got)
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-6", "current-page", late))
	if got := historyCall(t, d, "first", "whatsapp_read_history", in).(historicalTexts); got.State != "received" {
		t.Fatal(got)
	}

	now = now.Add(historyCacheLifetime)
	lookup("first")
	late.SyncType = waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum()
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-3", "expired", late))
	if got := lookup("first"); got.State != "pending" || len(got.Threads) != 0 {
		t.Fatal(got)
	}
}
