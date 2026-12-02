package main

import (
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"testing"
)

func TestPairImportEquivalentPhoneSpellingsPreserveOtherChats(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	now := d.archive.now()
	window := ownerPairWindow(now)
	first := "1110250@s.whatsapp.net"
	lid := "50432@lid"
	pn := "2223020@s.whatsapp.net"
	legacy := "2223020@c.us"
	ownerImportFixture(t, d, window, importedChat(first, historyWebMessage(first, "first", "first text", now)))
	mixed := importedChat(lid, historyWebMessage(legacy, "second", "second text", now))
	mixed.PnJID = &legacy
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_FULL.Enum(),
		PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: &pn, LidJID: &lid}},
		Conversations:            []*waHistorySync.Conversation{mixed}}
	if err := d.importOwnerChunk(t.Context(), window, blob); err != nil {
		t.Fatal(err)
	}
	cs, ts := ownerRows(t, d)
	if len(cs) != 2 || len(ts) != 2 || window.ownerBlocks.direct {
		t.Fatalf("equivalent addresses removed history: %d chats, %d texts, direct blocked=%v", len(cs), len(ts), window.ownerBlocks.direct)
	}
	read := historyCall(t, d, "reader", "whatsapp_read_history", opInput{Conversation: d.archive.threadID(pn), Limit: 5}).(historicalTexts)
	if len(read.Messages) != 1 || read.Messages[0].Text != "second text" || read.Source != "pairing_import" {
		t.Fatal("canonical phone number cannot read its saved linked-ID chat")
	}
}

func TestLegacyHistoryConversationKeysAndRedactions(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	now := d.archive.now()
	window := ownerPairWindow(now)
	pn := "33110@s.whatsapp.net"
	legacy := "33110@c.us"
	c := importedChat(legacy, historyWebMessage(pn, "first", "fixture one", now), historyWebMessage("99999@c.us", "foreign", "unrelated", now))
	c.PnJID = &pn
	ownerImportFixture(t, d, window, c)
	ownerImportFixture(t, d, window, importedChat(pn, historyWebMessage(legacy, "second", "fixture two", now)))
	cs, ts := ownerRows(t, d)
	if len(cs) != 1 || cs[0].ID != d.archive.threadID(pn) || len(ts) != 2 {
		t.Fatalf("saved history mismatch: %d chats / %d texts", len(cs), len(ts))
	}
	s := func() *historySession {
		d.historical.mu.Lock()
		defer d.historical.mu.Unlock()
		s, _, err := d.historySessionLocked("reader", now)
		if err != nil {
			t.Fatal(err)
		}
		d.mergeHistory(s, &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{c}}, d.archive.threadID(pn), "")
		return s
	}()
	if len(s.chats) != 1 || len(s.texts) != 1 {
		t.Fatalf("temporary history mismatch: %d chats / %d texts", len(s.chats), len(s.texts))
	}
	jid, _ := types.ParseJID(legacy)
	d.forgetHistoryMessage(jid, "first")
	_, ts = ownerRows(t, d)
	if len(ts) != 1 || len(s.texts) != 0 {
		t.Fatal("legacy message removal did not reach its canonical history")
	}
	d.forgetHistoryChat(jid)
	cs, ts = ownerRows(t, d)
	if len(cs) != 0 || len(ts) != 0 || len(s.chats) != 0 {
		t.Fatal("legacy chat clear did not remove canonical history")
	}
}

func TestLegacyHistoryAddressIsOnlyAnExactPhoneNumber(t *testing.T) {
	for _, raw := range []string{"0001:2@c.us", "1:0@c.us", "other@c.us", "123@lid", "123@unknown", "123@c.us@c.us"} {
		if canonicalHistoryAddress(raw) != raw {
			t.Fatal("unexpected normalization", raw)
		}
	}
	if canonicalHistoryAddress("123@c.us") != "123@s.whatsapp.net" {
		t.Fatal("missing phone-number normalization")
	}
}

func TestDirectoryReadIgnoresUnconfirmedAlternate(t *testing.T) {
	d, f := directoryFixture(t)
	d.directory = nonReciprocalContactDirectory{f}
	handle := dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Limit: 10}).Items[0].ID
	now := d.archive.now()
	if err := d.archive.put(t.Context(), f.lid.String(), "wrong", "Example", "Example", "unrelated text", now, false); err != nil {
		t.Fatal(err)
	}
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	ownerImportFixture(t, d, ownerPairWindow(now), importedChat(f.lid.String(), historyWebMessage(f.lid.String(), "private", "unrelated history", now)))
	in := opInput{Conversation: handle, Limit: 3, directoryCap: "whatsapp.contacts_read", ChatOnly: true}
	indexed, err := d.execute(t.Context(), "reader", "read_thread", in)
	if err != nil || len(indexed.(messagePage).Messages) != 0 {
		t.Fatal("one-way mapping returned indexed messages", err)
	}
	d.historical.peer = &fixtureHistoryPeer{}
	history, err := d.execute(t.Context(), "reader", "whatsapp_read_history", in)
	if err != nil || len(history.(historicalTexts).Messages) != 0 {
		t.Fatal("one-way mapping returned pairing material", err)
	}
	selfPN := types.NewJID("90210", types.DefaultUserServer)
	selfLID := types.NewJID("44110", types.HiddenUserServer)
	d.setIdentity(selfPN, selfLID)
	alt, err := d.verifiedHistoryAlternate(t.Context(), selfPN)
	if err != nil || alt != selfLID || !d.historyRetryAddress(t.Context(), selfPN).IsEmpty() {
		t.Fatal("authoritative self mapping or retry behavior changed")
	}
}

func TestTargetedReadRejectsConflictingSavedAndReturnedPair(t *testing.T) {
	d, dir := directoryFixture(t)
	d.historical.peer = &fixtureHistoryPeer{}
	t.Cleanup(d.clearHistory)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	now := d.archive.now()
	foreign := "911111@lid"
	c := importedChat(foreign, historyWebMessage(foreign, "foreign", "unrelated", now))
	c.PnJID = new(dir.pn.String())
	ownerImportFixture(t, d, ownerPairWindow(now), c)
	cid := d.archive.threadID(dir.pn.String())
	alt := d.archive.threadID(dir.lid.String())
	in := opInput{Conversation: cid, directoryAltID: alt, ChatOnly: true, Limit: 1}
	if _, err := d.readOwnerHistory(t.Context(), "reader", "whatsapp_read_history", &in); err != unavailable {
		t.Fatal("conflicting saved peer allowed its messages", err)
	}
	if _, err := d.ownerHistoryAnchor(t.Context(), in); err != unavailable {
		t.Fatal("conflicting saved peer allowed a dispatch anchor", err)
	}
	d.historical.mu.Lock()
	defer d.historical.mu.Unlock()
	s, _, err := d.historySessionLocked("reader", now)
	if err != nil {
		t.Fatal(err)
	}
	d.mergeHistory(s, &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{c}}, cid, alt)
	if !s.expired || d.historical.sessions["reader"] != nil || len(s.texts) != 0 {
		t.Fatal("contradictory target accepted into targeted history session")
	}
	// A contradictory table has no usable provider alternate at all.
	// A local binding alone cannot vouch for that reply to a targeted read.
	s, _, err = d.historySessionLocked("reader", now)
	if err != nil {
		t.Fatal(err)
	}
	c = importedChat(dir.lid.String(), historyWebMessage(dir.lid.String(), "claimed", "fixture", now))
	rows := []*waHistorySync.PhoneNumberToLIDMapping{
		{PnJID: new(dir.pn.String()), LidJID: new(dir.lid.String())},
		{PnJID: new("2222@s.whatsapp.net"), LidJID: new(dir.lid.String())},
	}
	d.mergeHistory(s, &waHistorySync.HistorySync{PhoneNumberToLidMappings: rows, Conversations: []*waHistorySync.Conversation{c}}, cid, alt)
	if !s.expired || len(s.texts) != 0 {
		t.Fatal("ambiguous reply supplied text for a targeted read")
	}

}
