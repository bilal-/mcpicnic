package main

import (
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

func contactReply(at time.Time, chat string, other string) *waHistorySync.HistorySync {
	return &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		importedChat(chat, historyWebMessage(chat, "old", "old direct text", at)),
		importedChat(other, historyWebMessage(other, "unrelated", "do not return", at)),
	}}
}

func TestContactHistoryWithoutLocalMessagesUsesScopedProviderRequest(t *testing.T) {
	d, provider := directoryFixture(t)
	peer := &fixtureHistoryPeer{}
	d.historical.peer = peer
	t.Cleanup(d.clearHistory)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	page := dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Limit: 5})
	in := opInput{Conversation: page.Items[0].ID, directoryCap: "whatsapp.contacts_read", Limit: 3, ChatOnly: true, historyStatus: true}
	read := func() historicalTexts {
		return historyCall(t, d, "reader", "whatsapp_read_history", in).(historicalTexts)
	}
	if r := read(); r.State != "pending" || r.AnchorStatus != "not_required" || r.RequestScope != "chat" || r.SendStatus != "acknowledged" {
		t.Fatal("initial chat request", r)
	}
	req := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage()
	item := req.GetHistorySyncOnDemandRequest()
	if req.GetPeerDataOperationRequestType() != waE2E.PeerDataOperationRequestType_HISTORY_SYNC_ON_DEMAND || item.GetChatJID() != provider.pn.String() || item.GetOnDemandMsgCount() != 3 || !item.GetSupportInlineResponse() || item.OldestMsgID != nil || item.OldestMsgTimestampMS != nil || item.OldestMsgFromMe != nil || req.RecentConversationsOnDemandRequest != nil {
		t.Fatal("unexpected wire request", req)
	}
	now = now.Add(historyResponseWindow + time.Second)
	if r := read(); r.State != "timed_out" || r.AnchorStatus != "not_required" || peer.ids != 1 {
		t.Fatal("same contact read retried or lost target state", r)
	}
	// Deliver a late correlated inline response that contains an unrelated
	// conversation. Only the requested contact can enter this history session.
	blob := contactReply(now, provider.lid.String(), "40400@g.us")

	blob.Conversations[0].EndOfHistoryTransferType = waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_WITH_MORE_MSG_ON_PRIMARY_BUT_NO_ACCESS.Enum()
	blob.Conversations[1].EndOfHistoryTransferType = waHistorySync.Conversation_COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY.Enum()

	d.observeHistory(t.Context(), historyNotification(t, d, "unrelated-stanza", "mismatched", blob))
	if r := read(); len(r.Messages) != 0 {
		t.Fatal("wrong response correlation")
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "matched", blob))
	r := read()
	if r.State != "received" || r.ProviderHistoryStatus != "more_on_phone_access_denied" || len(r.Messages) != 1 || r.Messages[0].Conversation != d.archive.threadID(provider.lid.String()) || peer.ids != 1 {
		t.Fatal("contact history unavailable after scoped inline transfer", r)
	}
	s := d.historical.sessions["reader"]
	if len(s.chats) != 1 || len(s.texts) != 1 {
		t.Fatal("unrelated response content accepted")
	}
	deniedInput := in
	deniedInput.directoryCap = ""
	if _, err := d.executeHistory(t.Context(), "reader", "whatsapp_read_history", deniedInput); !errors.Is(err, denied) {
		t.Fatal("missing directory grant", err)
	}
	if _, err := d.executeHistory(t.Context(), "other", "whatsapp_read_history", in); !errors.Is(err, missing) {
		t.Fatal("handle crossed a grant", err)
	}
	now = now.Add(time.Hour)
	if _, err := d.executeHistory(t.Context(), "reader", "whatsapp_read_history", in); !errors.Is(err, missing) {
		t.Fatal("expired contact triggered request", err)
	}
	if peer.ids != 1 {
		t.Fatal("unexpected extra request", peer.ids)
	}
}

func TestContactHistoryRespectsChatClear(t *testing.T) {
	d, provider := directoryFixture(t)
	peer := &fixtureHistoryPeer{}
	d.historical.peer = peer
	t.Cleanup(d.clearHistory)
	q := dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Limit: 1})
	in := opInput{Conversation: q.Items[0].ID, directoryCap: "whatsapp.contacts_read", ChatOnly: true, Limit: 1, historyStatus: true}
	historyCall(t, d, "reader", "whatsapp_read_history", in)
	d.forgetHistoryChat(provider.pn)
	now := time.Now().UTC().Add(-time.Minute)
	ev := contactReply(now, provider.pn.String(), types.NewJID("887766", types.GroupServer).String())

	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "late", ev))
	s := d.historical.sessions["reader"]
	if s != nil && len(s.texts) != 0 {
		t.Fatal("late reply restored cleared history")
	}
	if peer.ids != 1 {
		t.Fatal("automatic request after clear")
	}
}

func TestExplicitPhoneHistoryBoundaries(t *testing.T) {
	more := waHistorySync.Conversation_COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY.Enum()
	moreOnDemand := waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_BUT_MORE_MSG_REMAIN_ON_PRIMARY.Enum()
	none := waHistorySync.Conversation_COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY.Enum()
	denied := waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_WITH_MORE_MSG_ON_PRIMARY_BUT_NO_ACCESS.Enum()
	unknown := waHistorySync.Conversation_EndOfHistoryTransferType(123).Enum()
	for _, test := range []struct {
		name   string
		states []*waHistorySync.Conversation_EndOfHistoryTransferType
		want   string
	}{
		{"explicit zero and on-demand more", []*waHistorySync.Conversation_EndOfHistoryTransferType{more, moreOnDemand}, "more_on_phone"},
		{"no more", []*waHistorySync.Conversation_EndOfHistoryTransferType{none}, "no_more_on_phone"},
		{"withheld", []*waHistorySync.Conversation_EndOfHistoryTransferType{denied}, "more_on_phone_access_denied"},
		{"omitted", []*waHistorySync.Conversation_EndOfHistoryTransferType{nil}, ""},
		{"unrecognized", []*waHistorySync.Conversation_EndOfHistoryTransferType{unknown}, ""},
		{"conflicting chunks", []*waHistorySync.Conversation_EndOfHistoryTransferType{more, none, more}, ""},
		{"partial evidence", []*waHistorySync.Conversation_EndOfHistoryTransferType{nil, more}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			d, _ := historyFixture(t)
			now := d.archive.now()
			chat := "20201@g.us"
			other := "20202@g.us"
			id := d.archive.threadID(chat)
			d.historical.mu.Lock()
			defer d.historical.mu.Unlock()
			session, _, err := d.historySessionLocked("reader", now)
			if err != nil {
				t.Fatal(err)
			}
			req := &olderRequest{state: "received"}
			session.older[id] = req
			// A generic account snapshot cannot supply the status for this targeted request.
			d.mergeHistory(session, &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{ID: &chat, EndOfHistoryTransferType: more}}}, "", "")
			read := func() string {
				v, err := d.historyResult(session, "reader", "whatsapp_read_history", opInput{Conversation: id, Limit: 1})
				if err != nil {
					t.Fatal(err)
				}
				return v.(historicalTexts).ProviderHistoryStatus
			}
			if read() != "" {
				t.Fatal("account metadata leaked into request")
			}
			for _, state := range test.states {
				d.mergeHistoryResponse(session, &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
					{ID: &other, EndOfHistoryTransferType: denied},
					{ID: &chat, EndOfHistoryTransferType: state},
				}}, id, "", req)
			}
			if got := read(); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
			d.removeHistoricalChat(session, id)
			if read() != "" {
				t.Fatal("redacted chat returned prior boundary")
			}
		})
	}
}
