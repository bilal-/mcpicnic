package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

func TestDirectHistoryTimeoutRetriesVerifiedAlternateOnce(t *testing.T) {
	for _, firstLID := range []bool{true, false} {
		name := "PN"
		if firstLID {
			name = "LID"
		}
		t.Run(name, func(t *testing.T) {
			d, peer := historyFixture(t)
			dir := d.directory.(*fixtureDirectory)
			from, to := dir.pn, dir.lid
			if firstLID {
				from, to = to, from
			}
			now := time.Now().UTC().Truncate(time.Second)
			d.archive.now = func() time.Time { return now }
			at := now.Add(-time.Hour)
			if err := d.rememberChatTimer(t.Context(), from, 0, at); err != nil {
				t.Fatal(err)
			}
			addAnchorText(t, d, from, "known", at, true)
			read := opInput{Conversation: d.archive.threadID(from.String()), shareReadIDs: true, historyStatus: true, Limit: 1}
			check := func(count int, chat types.JID) {
				t.Helper()
				r := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
				if peer.ids != count || r.GetChatJID() != chat.String() || r.GetOldestMsgID() != "known" || !r.GetOldestMsgFromMe() || r.GetOldestMsgTimestampMS() != at.Unix() {
					t.Fatal("unexpected wire addressing or modified anchor", peer.ids, r)
				}
			}
			open := func() historicalTexts {
				return historyCall(t, d, "tester", "whatsapp_read_history", read).(historicalTexts)
			}
			open()
			check(1, from)
			open()
			check(1, from)
			now = now.Add(historyResponseWindow + time.Second)
			if out := open(); out.State != "timed_out" {
				t.Fatal(out)
			}
			check(1, from)
			now = now.Add(16 * time.Second)
			open()
			check(2, to)
			open()
			check(2, to)
			now = now.Add(historyResponseWindow + time.Second)
			open()
			now = now.Add(16 * time.Second)
			open()
			check(2, to)
			other := types.NewJID("11111", types.GroupServer)
			blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
				{ID: new(to.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(to.String(), "old", "Earlier", at.Add(-time.Hour)), historyWebMessage(to.String(), "older", "Oldest", at.Add(-2*time.Hour))}},
				{ID: new(other.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(other.String(), "secret", "Unrelated", at.Add(-time.Hour))}},
			}}
			d.observeHistory(t.Context(), historyNotification(t, d, "peer-2", "reply", blob))
			out := open()
			if out.State != "received" || out.RequestScope != "chat" || len(out.Messages) != 1 || out.Messages[0].Text != "Earlier" || len(d.historical.sessions["tester"].chats) != 1 {
				t.Fatalf("alternate-only response did not open in requested chat: %+v", out)
			}
			if out.Cursor == "" {
				t.Fatal("missing continuation")
			}
			read.Cursor = out.Cursor
			if next := open(); len(next.Messages) != 1 || next.Messages[0].Text != "Oldest" || peer.ids != 2 {
				t.Fatalf("pagination changed the chat or sent another request: %+v", next)
			}
		})
	}
}

func TestDirectHistoryAlternateReplyHonorsEitherAddressTombstone(t *testing.T) {
	for _, maskAlternate := range []bool{true, false} {
		d, peer := historyFixture(t)
		dir := d.directory.(*fixtureDirectory)
		now := time.Now().UTC().Truncate(time.Second)
		d.archive.now = func() time.Time { return now }
		addAnchorText(t, d, dir.pn, "native-key", now.Add(-time.Hour), false)
		in := opInput{Conversation: d.archive.threadID(dir.pn.String()), Limit: 3, shareReadIDs: true}
		call := func() { historyCall(t, d, "scoped", "whatsapp_read_history", in) }
		call()
		now = now.Add(historyResponseWindow + time.Second)
		call()
		now = now.Add(16 * time.Second)
		call()
		if peer.ids != 2 {
			t.Fatal("expected two sends")
		}
		target := dir.pn
		if maskAlternate {
			target = dir.lid
		}
		d.forgetHistoryChat(target)
		blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(dir.lid.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(dir.lid.String(), "older", "hidden", now.Add(-2*time.Hour))}}}}
		d.observeHistory(t.Context(), historyNotification(t, d, "peer-2", "late", blob))
		if session := d.historical.sessions["scoped"]; session != nil && len(session.texts) != 0 {
			t.Fatal("tombstoned chat content admitted")
		}
	}
}
