package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

func TestOwnerSplitMappingResolvesNamedContactAfterRestart(t *testing.T) {
	for _, order := range []string{"mapping first", "conversation first"} {
		t.Run(order, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			dir := t.TempDir()
			pn := types.NewJID("17776", types.DefaultUserServer)
			lid := "88008@lid"
			open := func() *whatsappDevice {
				a, err := openArchive(t.Context(), dir)
				if err != nil {
					t.Fatal(err)
				}
				a.now = func() time.Time { return now }
				d := &whatsappDevice{archive: a, directory: &fixtureDirectory{pn: pn}}
				d.paired.Store(true)
				d.setIdentity(types.NewJID("99999", types.DefaultUserServer), types.EmptyJID)
				d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
				return d
			}
			d := open()
			p := ownerPairWindow(now)
			m := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_FULL.Enum(), PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{
				{PnJID: new(pn.String()), LidJID: &lid},
				{PnJID: new("17771@s.whatsapp.net"), LidJID: new("88001@lid")}, // no accepted conversation
			}}
			mapping := func() {
				if err := d.importOwnerChunk(t.Context(), p, m); err != nil {
					t.Fatal(err)
				}
			}
			conversation := func() {
				ownerImportFixture(t, d, p, importedChat(lid, historyWebMessage(lid, "old", "pre-pairing text", now.Add(-time.Hour))))
			}
			if order == "mapping first" {
				mapping()
				conversation()
			} else {
				conversation()
				mapping()
			}
			if err := d.archive.db.Close(); err != nil {
				t.Fatal(err)
			}
			d = open()
			defer d.archive.db.Close()
			dirPage := dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Limit: 5})
			if len(dirPage.Items) != 1 {
				t.Fatal("expected named phone-number contact")
			}
			in := opInput{Limit: 3, ChatOnly: true, Conversation: dirPage.Items[0].ID, directoryCap: "whatsapp.contacts_read"}
			got := historyCall(t, d, "reader", "whatsapp_read_history", in).(historicalTexts)
			if got.Source != "pairing_import" || len(got.Messages) != 1 || got.Messages[0].Text != "pre-pairing text" {
				t.Fatal("pre-pairing DM missing after restart")
			}
			cs, _ := ownerRows(t, d)
			if len(cs) != 1 {
				t.Fatal("mapping-only contact became a saved chat")
			}
			ref, err := d.ownerHistoryAnchor(t.Context(), opInput{Conversation: d.archive.threadID(pn.String())})
			if err != nil || ref == nil || ref.ID != "old" {
				t.Fatal("exact contact lacked saved history reference", err)
			}
		})
	}
}

func TestOwnerSplitMappingDoesNotRestoreLockedOrConflictingHistory(t *testing.T) {
	d, _ := historyFixture(t)
	now := time.Now().UTC()
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	p := ownerPairWindow(now)
	pn, lid := "11777@s.whatsapp.net", "88777@lid"
	c := importedChat(lid, historyWebMessage(lid, "historical", "fixture", now))
	mapping := func(other string) {
		t.Helper()
		if err := d.importOwnerChunk(t.Context(), p, &waHistorySync.HistorySync{PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: &other, LidJID: &lid}}}); err != nil {
			t.Fatal(err)
		}
	}
	ownerImportFixture(t, d, p, c)
	mapping(pn)
	locked := importedChat(pn)
	locked.Locked = new(true)
	ownerImportFixture(t, d, p, locked)
	mapping(pn)
	ownerImportFixture(t, d, p, c)
	if cs, ts := ownerRows(t, d); len(cs) != 0 || len(ts) != 0 {
		t.Fatal("later table or conversation restored redacted history")
	}
	p = ownerPairWindow(now)
	ownerImportFixture(t, d, p, c)
	mapping(pn)
	mapping("11778@s.whatsapp.net")
	if cs, ts := ownerRows(t, d); len(cs) != 0 || len(ts) != 0 {
		t.Fatal("cross-chunk contradiction exposed a previously accepted conversation")
	}
}
