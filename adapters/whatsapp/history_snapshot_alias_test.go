package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
)

func TestBundlePhoneAliasesAreScopedAndHonorTombstones(t *testing.T) {
	d, _ := historyFixture(t)
	now := time.Now().UTC().Add(-time.Minute)
	pair := func(pn, lid string) *waHistorySync.PhoneNumberToLIDMapping {
		return &waHistorySync.PhoneNumberToLIDMapping{PnJID: &pn, LidJID: &lid}
	}
	pn, lid := "123@s.whatsapp.net", "456@lid"
	otherPN, otherLID := "789@s.whatsapp.net", "987@lid"
	id := d.archive.threadID
	data := func() *waHistorySync.HistorySync {
		return &waHistorySync.HistorySync{
			PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{pair("123@c.us", lid), pair(otherPN, otherLID)},
			Conversations: []*waHistorySync.Conversation{
				{ID: &lid, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(pn, "first", "matching", now), historyWebMessage(otherPN, "foreign", "unrelated", now)}},
				{ID: &otherLID, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(otherPN, "other", "unrelated", now)}},
			},
		}
	}

	d.historical.mu.Lock()
	defer d.historical.mu.Unlock()
	create := func(grant string) *historySession {
		t.Helper()
		s, _, err := d.historySessionLocked(grant, d.archive.now())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s, foreign := create("one"), create("two")
	d.mergeHistory(s, data(), id(pn), "")
	if s.resolveChat(id(pn), "") != id(lid) || len(s.chats) != 1 || len(s.texts) != 1 ||
		len(s.aliases) != 1 || len(foreign.aliases) != 0 || len(s.older) != 0 {
		t.Fatal("targeted conversation failed to use its bundle mapping or crossed scope")
	}
	locked := data()
	locked.Conversations = []*waHistorySync.Conversation{{ID: &pn, Locked: new(true)}}
	d.mergeHistory(s, locked, id(lid), "")
	d.mergeHistory(s, data(), "", "")
	if !s.blockedChats[id(lid)] || !s.blockedChats[id(pn)] || len(s.texts) != 1 || len(s.chats) != 1 || s.chats[id(otherLID)].ID == "" {
		t.Fatal("locked opposite-address conversation was restored")
	}

	ambiguous := data()
	ambiguous.PhoneNumberToLidMappings = append(ambiguous.PhoneNumberToLidMappings, pair(otherPN, lid))
	d.mergeHistory(foreign, ambiguous, id(pn), "")
	if len(foreign.chats) != 0 || len(foreign.aliases) != 0 || len(foreign.texts) != 0 {
		t.Fatal("conflicting bundle mapping satisfied a targeted read")
	}
	d.mergeHistory(foreign, data(), id(pn), "")
	d.mergeHistory(foreign, ambiguous, "", "")
	if !foreign.expired {
		t.Fatal("ambiguous later association left grant-addressable history available")
	}
}

func TestBundlePhoneMappingValidatesSenderDomainsAndTableBounds(t *testing.T) {
	d, _ := historyFixture(t)
	pn, lid := "123@s.whatsapp.net", "456@lid"
	j := snapshotPhoneAddress(pn, "s.whatsapp.net")
	for _, raw := range []string{"123:7@s.whatsapp.net", "123@g.us", "123@lid", "name@s.whatsapp.net", "123"} {
		if !snapshotPhoneAddress(raw, "s.whatsapp.net").IsEmpty() {
			t.Fatal("accepted malformed address")
		}
	}
	conv := &waHistorySync.Conversation{ID: &pn}
	row := &waHistorySync.PhoneNumberToLIDMapping{PnJID: &pn, LidJID: &lid}
	if alt := d.snapshotAlternate(snapshotPairs(&waHistorySync.HistorySync{PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{row, row}}), conv, j); alt.String() != lid {
		t.Fatal("duplicate identical mapping lost")
	}
	big := make([]*waHistorySync.PhoneNumberToLIDMapping, 4097)
	big[0] = row
	if len(snapshotPairs(&waHistorySync.HistorySync{PhoneNumberToLidMappings: big})) != 0 {
		t.Fatal("partial oversized table accepted")
	}
	conv.PnJID = new("789@s.whatsapp.net")
	if !d.snapshotAlternate(snapshotPairs(&waHistorySync.HistorySync{PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{row}}), conv, j).IsEmpty() {
		t.Fatal("conflicting native conversation address accepted")
	}
	selfPN := d.self.Load().jid.String()
	row.PnJID = &selfPN
	self := d.self.Load().jid
	if !d.snapshotAlternate(snapshotPairs(&waHistorySync.HistorySync{PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{row}}), &waHistorySync.Conversation{ID: &selfPN}, self).IsEmpty() {
		t.Fatal("foreign private chat mapped onto self")
	}
}
