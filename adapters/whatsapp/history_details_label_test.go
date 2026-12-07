package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
)

func TestHistoryDetailsUseIndexNameForVerifiedDirectChat(t *testing.T) {
	for _, read := range []bool{true, false} {
		d, _ := historyFixture(t)
		now := time.Now().UTC().Truncate(time.Second)
		pn, lid := types.NewJID("777", types.DefaultUserServer), types.NewJID("888", types.HiddenUserServer)
		addAnchorText(t, d, pn, "target", now.Add(-2*time.Hour), true)
		addAnchorText(t, d, pn, "later", now.Add(-time.Hour), false)
		if err := d.archive.put(t.Context(), pn.String(), "named", "Ada", "Ada", "hi", now.Add(-30*time.Minute), false); err != nil {
			t.Fatal(err)
		}
		in := opInput{Conversation: d.archive.threadID(pn.String()), directoryAltID: d.archive.threadID(lid.String()), shareReadIDs: read, Limit: 2}
		historyCall(t, d, "g", "whatsapp_history_details", in)
		web := historyWebMessage(lid.String(), "target", "fixture", now.Add(-2*time.Hour))
		web.Message.Key.FromMe = new(true)
		web.Message.UserReceipt = []*waWeb.UserReceipt{{UserJID: new(pn.String()), ReadTimestamp: new(now.Add(-90 * time.Minute).Unix())}}
		blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(lid.String()), PnJID: new(pn.String()), EphemeralExpiration: new(uint32(0)), Messages: []*waHistorySync.HistorySyncMsg{web}}}}
		d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "mapped", blob))
		got := historyCall(t, d, "g", "whatsapp_history_details", in).(historyDetailsPage)
		if !read {
			// Without message-read access the request cannot use the index, so
			// nothing in the reply may carry the indexed name.
			for _, c := range got.Chats {
				if c.Label == "Ada" {
					t.Fatal("index name shown without message-read access")
				}
			}
			continue
		}
		if len(got.Chats) != 1 || len(got.Messages) != 1 || len(got.Messages[0].Receipts) != 1 {
			t.Fatal(got)
		}
		if chat, receipt := got.Chats[0].Label, got.Messages[0].Receipts[0].Label; chat != "Ada" || receipt != "Ada" {
			t.Fatal("index name not applied", chat, receipt)
		}
		// The session keeps its own labels; the name lives only in the response.
		for _, m := range d.historical.sessions["g"].details.messages {
			for _, r := range m.Receipts {
				if r.Label == "Ada" {
					t.Fatal("response label leaked into the session")
				}
			}
		}
	}
}

func TestThreadLabelPrefersNewestName(t *testing.T) {
	d, _ := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	pn := types.NewJID("777", types.DefaultUserServer)
	addAnchorText(t, d, pn, "first", now.Add(-3*time.Hour), false)
	for _, m := range []struct {
		id, label string
		at        time.Duration
	}{{"old", "Zoe", 2 * time.Hour}, {"new", "Ada", time.Hour}, {"blank", "", 30 * time.Minute}} {
		if err := d.archive.put(t.Context(), pn.String(), m.id, m.label, "S", "hi", now.Add(-m.at), false); err != nil {
			t.Fatal(err)
		}
	}
	if got := d.archive.threadLabel(t.Context(), d.archive.threadID(pn.String())); got != "Ada" {
		t.Fatal("want the newest real name, got", got)
	}
}

func TestLabelsUnnamedPeerButNotSelf(t *testing.T) {
	page := historyDetailsPage{
		Chats: []historyChatDetail{{ID: "chat", Label: "Chat " + "chat"[:4]}},
		Messages: []historyMessageDetail{{Chat: "chat",
			Receipts:  []historyReceipt{{historyRecipient: historyRecipient{ID: "p", peer: true, unnamed: true}}},
			Reactions: []historyReaction{{historyRecipient: historyRecipient{ID: "me", Label: "Me"}}}}},
	}
	labelHistoryDetails(&page, "", "Ada")
	if page.Messages[0].Receipts[0].Label != "Ada" {
		t.Fatal("unnamed peer on its linked ID was not labelled", page.Messages[0].Receipts[0])
	}
	if page.Messages[0].Reactions[0].Label != "Me" {
		t.Fatal("a non-peer reaction was relabelled")
	}
	// A later page has no chat row but still labels the peer from the phone's name.
	later := historyDetailsPage{Messages: []historyMessageDetail{{Chat: "chat", Receipts: []historyReceipt{{historyRecipient: historyRecipient{ID: "p", Label: "+777", peer: true, unnamed: true}}}}}}
	labelHistoryDetails(&later, "Ada B", "Ada")
	if later.Messages[0].Receipts[0].Label != "Ada B" {
		t.Fatal("later page lost the phone's chat name", later.Messages[0].Receipts[0])
	}
}

func TestAccountDetailsNamePlaceholderChatsFromIndex(t *testing.T) {
	for _, read := range []bool{true, false} {
		d, _ := historyFixture(t)
		now := time.Now().UTC().Truncate(time.Second)
		pn, lid := types.NewJID("777", types.DefaultUserServer), types.NewJID("888", types.HiddenUserServer)
		if err := d.archive.activate(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := d.archive.put(t.Context(), pn.String(), "named", "Ada", "Ada", "hi", now.Add(-30*time.Minute), false); err != nil {
			t.Fatal(err)
		}
		in := opInput{shareReadIDs: read, Limit: 5}
		historyCall(t, d, "g", "whatsapp_history_details", in)
		web := historyWebMessage(lid.String(), "m", "fixture", now.Add(-time.Hour))
		blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(lid.String()), PnJID: new(pn.String()), Messages: []*waHistorySync.HistorySyncMsg{web}}}}
		d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "answer", blob))
		got := historyCall(t, d, "g", "whatsapp_history_details", in).(historyDetailsPage)
		if len(got.Chats) != 1 || got.Chats[0].ID != d.archive.threadID(lid.String()) {
			t.Fatal(got)
		}
		want := "Chat " + got.Chats[0].ID[:6]
		if read {
			want = "Ada"
		}
		if got.Chats[0].Label != want {
			t.Fatalf("read=%v: label %q, want %q", read, got.Chats[0].Label, want)
		}
		if d.historical.sessions["g"].details.chats[got.Chats[0].ID].Label == "Ada" {
			t.Fatal("response label leaked into the session")
		}
	}
}

// A conversation field that the snapshot's own mapping table contradicts must
// not admit a receipt from the other address.
func TestReceiptNeedsAdmittedPair(t *testing.T) {
	d, _ := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	lid := types.NewJID("888", types.HiddenUserServer)
	claimed, mapped := types.NewJID("777", types.DefaultUserServer), types.NewJID("666", types.DefaultUserServer)
	in := opInput{Limit: 5}
	historyCall(t, d, "g", "whatsapp_history_details", in)
	web := historyWebMessage(lid.String(), "m", "fixture", now.Add(-time.Hour))
	web.Message.Key.FromMe = new(true)
	web.Message.UserReceipt = []*waWeb.UserReceipt{{UserJID: new(claimed.String()), ReadTimestamp: new(now.Add(-30 * time.Minute).Unix())}}
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(),
		PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: new(mapped.String()), LidJID: new(lid.String())}},
		Conversations:            []*waHistorySync.Conversation{{ID: new(lid.String()), PnJID: new(claimed.String()), Messages: []*waHistorySync.HistorySyncMsg{web}}}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "answer", blob))
	s := d.historical.sessions["g"]
	if s == nil {
		t.Skip("session ended on the contradiction, which also withholds the receipt")
	}
	for _, m := range s.details.messages {
		if len(m.Receipts) != 0 {
			t.Fatal("receipt admitted through a contradicted pair", m.Receipts)
		}
	}
}
