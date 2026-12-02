package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestOwnerDeletesFenceLateChunksWithoutCancellingOtherChats(t *testing.T) {
	ctx := t.Context()
	d, peer := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
	d.observeHistory(ctx, &events.PairSuccess{})
	p := d.historical.pairOffers
	now := d.archive.now()
	group := "111@g.us"
	other := "777@g.us"
	pn := "123456@s.whatsapp.net"
	lid := "653219@lid"
	neighbor := "234567@s.whatsapp.net"
	dm := importedChat(pn, historyWebMessage(pn, "one", "edit me", now), historyWebMessage(pn, "two", "keep me", now))
	dm.LidJID = &lid
	ownerImportFixture(t, d, p, dm, importedChat(group), importedChat(other), importedChat(neighbor))
	lateDM := importedChat(lid, historyWebMessage(lid, "one", "stale copy", now), historyWebMessage(lid, "two", "keep me", now))
	lateDM.PnJID = &pn
	lateGroup := importedChat(group, historyWebMessage(group, "p", "cleared text", now))
	newGroup := "333@g.us"
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{lateDM, lateGroup, importedChat(newGroup)}}
	offer := historyNotification(t, d, "", "delayed", blob)
	ref, raw := pairedReference(offer.Message.ProtocolMessage.HistorySyncNotification)
	offer.Message.ProtocolMessage.HistorySyncNotification = ref
	started := make(chan struct{})
	release := make(chan struct{})
	peer.remote = func(file whatsmeow.File) error { close(started); <-release; _, err := file.Write(raw); return err }
	d.observeHistory(ctx, offer)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("download never started")
	}
	jj, _ := types.ParseJID(lid)
	gg, _ := types.ParseJID(group)
	d.observeHistory(ctx, &events.DeleteForMe{ChatJID: jj, MessageID: "one"})
	d.observeHistory(ctx, &events.ClearChat{JID: gg})
	d.observeHistory(ctx, &events.GroupInfo{JID: types.NewJID("777", types.GroupServer), Leave: []types.JID{types.NewJID("11111", types.DefaultUserServer)}})
	d.observeHistory(ctx, &events.PrivacySettings{ReadReceiptsChanged: true})
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for len(historyDownloadQueue) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cs, ts := ownerRows(t, d)
	if len(cs) != 4 || len(ts) != 1 || ts[0].info.ID != "two" {
		t.Fatalf("after late response %d chats, %d texts", len(cs), len(ts))
	}
	if p.ctx.Err() != nil || !p.grantsClosed {
		t.Fatal("owner and assistant window invalidation mixed")
	}
	for _, chat := range cs {
		if chat.jid == gg {
			t.Fatal("cleared chat returned")
		}
	}
	d.observeHistory(ctx, &events.Blocklist{Changes: []events.BlocklistChange{{JID: jj, Action: events.BlocklistChangeActionBlock}}})
	ownerImportFixture(t, d, p, dm, lateDM)
	cs, ts = ownerRows(t, d)
	if len(cs) != 3 || len(ts) != 0 {
		t.Fatalf("targeted block removed unrelated rows or resurrected DM")
	}
	d.observeHistory(ctx, &events.AppState{Index: []string{"lock", other}, SyncActionValue: &waSyncAction.SyncActionValue{LockChatAction: &waSyncAction.LockChatAction{Locked: new(true)}}})
	ownerImportFixture(t, d, p, importedChat(other))
	cs, _ = ownerRows(t, d)
	if len(cs) != 2 {
		t.Fatalf("targeted lock left %d", len(cs))
	}
	d.observeHistory(ctx, &events.GroupInfo{JID: types.NewJID("333", types.GroupServer), Leave: []types.JID{d.self.Load().jid}})
	cs, _ = ownerRows(t, d)
	if len(cs) != 1 || cs[0].jid.String() != neighbor {
		t.Fatal("own departure did not clear exactly its group")
	}
}

func TestOwnerUnmappedBlockLimitsPossibleAlternate(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
	d.observeHistory(t.Context(), &events.PairSuccess{})
	p := d.historical.pairOffers
	target := "912345@s.whatsapp.net"
	otherPN := "923456@s.whatsapp.net"
	unknownLID := "987654@lid"
	knownLID := "976543@lid"
	knownPN := "934567@s.whatsapp.net"
	known := importedChat(knownLID)
	known.PnJID = &knownPN
	cs := []*waHistorySync.Conversation{importedChat(target), importedChat(otherPN), importedChat(unknownLID), known, importedChat("444@g.us")}
	ownerImportFixture(t, d, p, cs...)
	j, _ := types.ParseJID(target)
	d.observeHistory(t.Context(), &events.Blocklist{Changes: []events.BlocklistChange{{JID: j, Action: events.BlocklistChangeActionBlock}}})
	ownerImportFixture(t, d, p, cs...)
	chats, _ := ownerRows(t, d)
	if len(chats) != 3 {
		t.Fatalf("%d chats after ambiguous block", len(chats))
	}
	for _, c := range chats {
		if c.jid.String() == target || c.jid.String() == unknownLID {
			t.Fatal("possible blocked address retained")
		}
	}
	d.observeHistory(t.Context(), &events.Blocklist{Action: events.BlocklistActionModify})
	ownerImportFixture(t, d, p, cs...)
	chats, _ = ownerRows(t, d)
	if len(chats) != 1 || chats[0].jid.Server != types.GroupServer {
		t.Fatal("unknown blocklist change should affect only DMs")
	}
}

func TestOwnerRedactionFailureFencedOnRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	policy := ownerHistoryPolicy{Catalogue: true, TextDays: 7}
	bootstrap := func() *whatsappDevice {
		a, err := openArchive(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		d := &whatsappDevice{archive: a}
		return d
	}
	d := bootstrap()
	if err := d.configureOwnerHistory(ctx, policy); err != nil {
		t.Fatal(err)
	}
	p := ownerPairWindow(d.archive.now())
	j := "888@g.us"
	ownerImportFixture(t, d, p, importedChat(j, historyWebMessage(j, "one", "secret fixture", d.archive.now())))
	if _, err := d.archive.db.Exec("CREATE TRIGGER fail_redaction BEFORE DELETE ON owner_history BEGIN SELECT RAISE(FAIL,'fixture');END"); err != nil {
		t.Fatal(err)
	}
	chat, _ := types.ParseJID(j)
	d.forgetOwnerItem(chat, "one", false)
	if d.ownerImportEnabled() {
		t.Fatal("failed to exclude archive after redaction failure")
	}
	if _, err := os.Stat(filepath.Join(dir, ownerRedacting)); err != nil {
		t.Fatal("missing durable redaction fence")
	}
	_ = d.archive.db.Close()
	d = bootstrap()
	defer d.archive.db.Close()
	if err := d.configureOwnerHistory(ctx, policy); err == nil || d.ownerImportEnabled() {
		t.Fatal("readable on restart with incomplete purge")
	}
	if _, err := d.archive.db.Exec("DROP TRIGGER fail_redaction"); err != nil {
		t.Fatal(err)
	}
	if err := d.configureOwnerHistory(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ownerRedacting)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("fence remained after successful recovery", err)
	}
	cs, ts := ownerRows(t, d)
	if len(cs) != 0 || len(ts) != 0 {
		t.Fatal("failed redaction resurrected after restore")
	}
}

func TestDirectCatalogueResetReasonIsScopedAndErased(t *testing.T) {
	ctx := t.Context()
	d, directory := directoryFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	ownerImportFixture(t, d, ownerPairWindow(time.Now()), importedChat(directory.pn.String()), importedChat("555@g.us"))
	lookup := func() string {
		in := opInput{Limit: 1, Conversation: d.archive.threadID(directory.pn.String()), directoryCap: "whatsapp.contacts_read", directoryJID: directory.pn.String(), historyStatus: true}
		_, err := d.readOwnerHistory(ctx, "test", "whatsapp_read_history", &in)
		if err != nil {
			t.Fatal(err)
		}
		return in.pairingChatStatus
	}
	if got := lookup(); got != "chat_saved" {
		t.Fatal(got)
	}
	d.observeOwnerBlocks(&events.Blocklist{Action: events.BlocklistActionModify})
	if got := lookup(); got != "no_saved_chat_after_direct_reset" {
		t.Fatal(got)
	}
	chats, _ := ownerRows(t, d)
	if len(chats) != 1 {
		t.Fatal("reset marker appeared in user catalogue, or group was lost")
	}
	var reason string
	if err := d.archive.db.QueryRow("SELECT data FROM owner_history WHERE id='direct-reset'").Scan(&reason); err != nil || reason != "blocklist_refresh" {
		t.Fatal(reason, err)
	}
	if err := d.disableOwnerHistory(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.archive.db.QueryRow("SELECT COUNT(*) FROM owner_history").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
