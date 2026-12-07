package main

import (
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
)

func TestContactNamesReplaceUnnamedSendersAndParticipants(t *testing.T) {
	container, err := sqlstore.New(t.Context(), "sqlite3", "file:"+filepath.Join(t.TempDir(), "contacts.sqlite")+"?_foreign_keys=on", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	device := container.NewDevice()
	device.ID = new(types.NewJID("100001", types.DefaultUserServer))
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err = device.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	saved, lid := types.NewJID("100002", types.DefaultUserServer), types.NewJID("999001", types.HiddenUserServer)
	if err = device.Contacts.PutContactName(t.Context(), saved, "Ada", "Ada Lovelace"); err != nil {
		t.Fatal(err)
	}
	// The LID's own record holds only the name the contact chose.
	if _, _, err = device.Contacts.PutPushName(t.Context(), lid, "ada_pushes"); err != nil {
		t.Fatal(err)
	}
	d, _ := directoryFixture(t)
	d.client = whatsmeow.NewClient(device, nil)
	// The LID reaches the saved name only through a verified pair, and that
	// saved name wins over the LID's push name.
	d.directory = mappedDirectory{pairs: map[types.JID]types.JID{lid: saved, saved: lid}}
	stranger := types.NewJID("100003", types.DefaultUserServer)

	texts := historicalTexts{Messages: []message{
		{Sender: "Participant", unnamed: saved},
		{Sender: "Participant", unnamed: lid},
		{Sender: "Participant", unnamed: stranger},
		{Sender: "Grace"},
	}}
	got := d.nameFromContacts(t.Context(), texts).(historicalTexts)
	for i, want := range []string{"Ada Lovelace", "Ada Lovelace", "Participant", "Grace"} {
		if got.Messages[i].Sender != want {
			t.Fatalf("message %d sender %q, want %q", i, got.Messages[i].Sender, want)
		}
	}
	if texts.Messages[0].Sender != "Participant" {
		t.Fatal("input page changed")
	}

	details := historyDetailsPage{Messages: []historyMessageDetail{{
		Receipts:  []historyReceipt{{historyRecipient: historyRecipient{ID: "p", Label: "+100002", unnamed: true, jid: saved}}},
		Reactions: []historyReaction{{historyRecipient: historyRecipient{ID: "q", unnamed: true, jid: lid}}, {historyRecipient: historyRecipient{ID: "r", Label: "Push", jid: saved}}},
	}}}
	page := d.nameFromContacts(t.Context(), details).(historyDetailsPage)
	m := page.Messages[0]
	if m.Receipts[0].Label != "Ada Lovelace" || m.Reactions[0].Label != "Ada Lovelace" || m.Reactions[1].Label != "Push" {
		t.Fatal(m)
	}
	if details.Messages[0].Receipts[0].Label != "+100002" {
		t.Fatal("session receipt changed")
	}
}

func TestHistoryUsesContactNamesOnlyWithContactsGrant(t *testing.T) {
	container, err := sqlstore.New(t.Context(), "sqlite3", "file:"+filepath.Join(t.TempDir(), "grant.sqlite")+"?_foreign_keys=on", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	device := container.NewDevice()
	device.ID = new(types.NewJID("9999", types.DefaultUserServer))
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err = device.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	member := types.NewJID("100002", types.DefaultUserServer)
	if err = device.Contacts.PutContactName(t.Context(), member, "Ada", "Ada Lovelace"); err != nil {
		t.Fatal(err)
	}
	d, _ := historyFixture(t)
	d.client = whatsmeow.NewClient(device, nil)
	now := time.Now()
	group := types.NewJID("12345", types.GroupServer)
	in := opInput{Limit: 5, Conversation: d.archive.threadID(group.String())}
	historyCall(t, d, "g", "whatsapp_read_history", in)
	web := historyWebMessage(group.String(), "m1", "hello", now.Add(-time.Hour))
	web.Message.Key.Participant = new(member.String())
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(group.String()), Messages: []*waHistorySync.HistorySyncMsg{web}}}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "answer", blob))
	for _, tc := range []struct {
		caps []string
		want string
	}{{nil, "Participant"}, {[]string{"whatsapp.groups_read"}, "Participant"}, {[]string{"whatsapp.contacts_read"}, "Ada Lovelace"}} {
		in.targetCaps = tc.caps
		page, err := d.execute(t.Context(), "g", "whatsapp_read_history", in)
		if err != nil {
			t.Fatal(err)
		}
		got := page.(historicalTexts)
		if len(got.Messages) != 1 || got.Messages[0].Sender != tc.want {
			t.Fatalf("caps %v: %+v", tc.caps, got.Messages)
		}
	}
}
