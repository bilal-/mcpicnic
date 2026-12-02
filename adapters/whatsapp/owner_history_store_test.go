package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func ownerPairWindow(now time.Time) *pairingHistoryOffers {
	return &pairingHistoryOffers{ctx: context.Background(), until: now.Add(historyCacheLifetime)}
}
func importedChat(j string, msgs ...*waHistorySync.HistorySyncMsg) *waHistorySync.Conversation {
	return &waHistorySync.Conversation{ID: &j, DisplayName: new("Synthetic private label"), Messages: msgs}
}
func ownerImportFixture(t *testing.T, d *whatsappDevice, p *pairingHistoryOffers, cs ...*waHistorySync.Conversation) {
	t.Helper()
	if err := d.importOwnerChunk(t.Context(), p, &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(), Conversations: cs}); err != nil {
		t.Fatal(err)
	}
}
func ownerRows(t *testing.T, d *whatsappDevice) ([]historicalChat, []historicalText) {
	t.Helper()
	cs, ts, err := d.ownerHistoryPage(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	return cs, ts
}

func TestOwnerImportRestartAndRetention(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Now().Truncate(time.Second)
	open := func() *whatsappDevice {
		a, err := openArchive(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		a.now = func() time.Time { return now }
		d := &whatsappDevice{archive: a}
		d.setIdentity(types.NewJID("9999", types.DefaultUserServer), types.EmptyJID)
		d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
		return d
	}
	d := open()
	p := ownerPairWindow(now)
	j := "1010@g.us"
	old := historyWebMessage(j, "old-anchor", "ancient private text", now.Add(-10*24*time.Hour))
	recent := historyWebMessage(j, "eligible-key", "pineapple private text", now.Add(-time.Hour))
	wrapped := historyWebMessage(j, "disappearing", "ephemeral private text", now)
	wrapped.Message.EphemeralDuration = new(uint32(7))
	empty := importedChat("2020@g.us")
	ownerImportFixture(t, d, p, importedChat(j, old, recent, wrapped), empty)
	ownerImportFixture(t, d, p, importedChat(j, old, recent))
	if d.archive.active.Load() {
		t.Fatal("pairing import activated recent index")
	}
	if err := d.archive.db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"Synthetic private label", j, "eligible-key", "private text"} {
		if bytes.Contains(raw, []byte(private)) {
			t.Fatalf("plaintext persisted in SQLite: %s", private)
		}
	}
	st, err := os.Stat(filepath.Join(dir, "owner-history.key"))
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	d = open()
	defer d.archive.db.Close()
	cs, ts := ownerRows(t, d)
	if len(cs) != 2 || len(ts) != 1 || ts[0].row.Text != "pineapple private text" {
		t.Fatalf("restart returned %d chats and %d texts", len(cs), len(ts))
	}
	if _, text, err := d.ownerHistoryPage(ctx, false); err != nil || len(text) != 0 {
		t.Fatal(text, err)
	}
	in := opInput{Conversation: d.archive.threadID(j)}
	a, err := d.ownerHistoryAnchor(ctx, in)
	if err != nil || a == nil || a.ID != "old-anchor" {
		t.Fatal(a, err)
	}
	in.AnchorAfter = now.Add(-2 * time.Hour)
	if later, err := d.ownerHistoryAnchor(ctx, in); err != nil || later == nil || later.ID != "eligible-key" {
		t.Fatal("expected the later retained reference", later, err)
	}
	in.AnchorAfter = now.Add(-time.Hour)
	if later, err := d.ownerHistoryAnchor(ctx, in); err != nil || later != nil {
		t.Fatal("an equally old or disappearing message cannot anchor recovery", later, err)
	}

	now = now.Add(7 * 24 * time.Hour)
	cs, ts = ownerRows(t, d)
	if len(cs) != 2 || len(ts) != 0 {
		t.Fatal("text expiry")
	}
	now = now.Add(23 * 24 * time.Hour)
	cs, ts = ownerRows(t, d)
	if len(cs) != 0 || len(ts) != 0 {
		t.Fatal("catalogue expiry")
	}
	if err = d.archive.prune(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = d.archive.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM owner_history").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
func TestOwnerCatalogueDefaultAndDeletion(t *testing.T) {
	ctx := t.Context()
	d, _ := historyFixture(t)
	now := d.archive.now()
	p := ownerPairWindow(now)
	j := "33333@g.us"
	msg := historyWebMessage(j, "anchor", "private source", now)
	c := importedChat(j, msg)
	ownerImportFixture(t, d, p, c)
	if _, err := os.Stat(filepath.Join(d.archive.dir, "owner-history.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created without consent", err)
	}
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
	ownerImportFixture(t, d, p, c)
	cs, ts := ownerRows(t, d)
	if len(cs) != 1 || len(ts) != 0 {
		t.Fatal("catalogue stored a body")
	}
	a, err := d.ownerHistoryAnchor(ctx, opInput{Conversation: cs[0].ID})
	if err != nil || a == nil {
		t.Fatal(a, err)
	}
	if err = d.disableOwnerHistory(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(d.archive.dir, "owner-history.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("key still exists", err)
	}
	ownerImportFixture(t, d, p, c)
	cs, ts = ownerRows(t, d)
	if len(cs) != 0 || len(ts) != 0 {
		t.Fatal("queued import survived opt-out")
	}
}
func TestOwnerImportRevokesAcrossChunksAndAddresses(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	now := d.archive.now()
	p := ownerPairWindow(now)
	group := "303@g.us"
	other := "404@g.us"
	pn := "123456@s.whatsapp.net"
	lid := "7654@lid"
	msg := historyWebMessage(group, "retracted", "retracted body", now)
	dm := importedChat(pn, historyWebMessage(pn, "direct-key", "deleted in other address", now))
	dm.LidJID = &lid
	ownerImportFixture(t, d, p, importedChat(group, msg), dm, importedChat(other))
	revoked := historyWebMessage(group, "revoke-event", "", now)
	revoked.Message.Message = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: new("retracted")}}}
	ownerImportFixture(t, d, p, importedChat(group, revoked))
	ownerImportFixture(t, d, p, importedChat(group, msg))
	j, _ := types.ParseJID(lid)
	d.observeHistory(t.Context(), &events.ClearChat{JID: j})
	cs, ts := ownerRows(t, d)
	if len(cs) != 2 || len(ts) != 0 {
		t.Fatalf("after revoke and alternate clear: %d chats, %d texts", len(cs), len(ts))
	}
	blocked := importedChat(group)
	blocked.Locked = new(true)
	ownerImportFixture(t, d, p, blocked)
	ownerImportFixture(t, d, p, importedChat(group, msg))
	cs, ts = ownerRows(t, d)
	if len(cs) != 1 || len(ts) != 0 || cs[0].jid.String() != other {
		t.Fatal("locked chat resurrected")
	}
}
func TestOwnerImportCap(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
	now := d.archive.now()
	p := ownerPairWindow(now)
	j := "555@g.us"
	var msgs []*waHistorySync.HistorySyncMsg
	var cs []*waHistorySync.Conversation
	for i := 0; i < ownerHistoryLimit+2; i++ {
		msgs = append(msgs, historyWebMessage(j, fmt.Sprintf("item-%d", i), "cap text", now.Add(-time.Duration(i)*time.Second)))
		cs = append(cs, importedChat(fmt.Sprintf("1000-%d@g.us", i)))
	}
	ownerImportFixture(t, d, p, append([]*waHistorySync.Conversation{importedChat(j, msgs...)}, cs...)...)
	chats, texts := ownerRows(t, d)
	if len(chats) != ownerHistoryLimit || len(texts) != ownerHistoryLimit {
		t.Fatalf("caps: %d, %d", len(chats), len(texts))
	}
	for _, v := range texts {
		if v.info.Timestamp.Before(now.Add(-ownerHistoryLimit * time.Second)) {
			t.Fatal("retained oldest excess text")
		}
	}
}

func TestOwnerPairDownloadAcrossReconnectAndErase(t *testing.T) {
	for _, mode := range []string{"first-reconnect", "second-disconnect", "owner-erase", "lock"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d, peer := historyFixture(t)
			d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
			d.observeHistory(ctx, &events.PairSuccess{})
			offer := mixedPairBundle(t, d, "pair-id", d.archive.now())
			ref, raw := pairedReference(offer.Message.ProtocolMessage.HistorySyncNotification)
			offer.Message.ProtocolMessage.HistorySyncNotification = ref
			started := make(chan struct{})
			release := make(chan struct{})
			peer.remote = func(file whatsmeow.File) error { close(started); <-release; _, err := file.Write(raw); return err }
			d.observeHistory(ctx, offer)
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("download not started")
			}
			switch mode {
			case "first-reconnect", "second-disconnect":
				d.observeHistory(ctx, &events.Disconnected{})
				if mode == "second-disconnect" {
					d.observeHistory(ctx, &events.Disconnected{})
				}
			case "owner-erase":
				if err := d.disableOwnerHistory(ctx); err != nil {
					t.Fatal(err)
				}
			case "lock":
				d.observeHistory(ctx, &events.PrivacySettings{})
			}
			close(release)
			deadline := time.Now().Add(2 * time.Second)
			for len(historyDownloadQueue) > 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if len(historyDownloadQueue) != 0 {
				t.Fatal("download worker did not finish")
			}
			cs, ts := ownerRows(t, d)
			if mode == "first-reconnect" {
				if len(cs) != 1 || len(ts) != 1 || ts[0].row.Text != "paired text" {
					t.Fatalf("%d chats,%d texts", len(cs), len(ts))
				}
			} else if len(cs) != 0 || len(ts) != 0 {
				t.Fatal("data returned after cancellation")
			}
			if mode == "owner-erase" {
				var count int
				if err := d.archive.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM owner_history").Scan(&count); err != nil || count != 0 {
					t.Fatal(count, err)
				}
			}
		})
	}
}

func TestOwnerImportStableConversationAcrossPhoneAddresses(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
	now := d.archive.now()
	p := ownerPairWindow(now)
	pn := "11223@s.whatsapp.net"
	lid := "33221@lid"
	first := importedChat(pn, historyWebMessage(pn, "duplicate", "fixture text", now))
	first.LidJID = &lid
	next := importedChat(lid, historyWebMessage(lid, "duplicate", "fixture text", now), historyWebMessage(lid, "older", "second text", now.Add(-time.Minute)))
	next.PnJID = &pn
	ownerImportFixture(t, d, p, first)
	ownerImportFixture(t, d, p, next)
	cs, ts := ownerRows(t, d)
	if len(cs) != 1 || len(ts) != 2 {
		t.Fatalf("%d chats and %d texts", len(cs), len(ts))
	}
	if cs[0].ID != d.archive.threadID(pn) {
		t.Fatal("changed already published conversation ID")
	}
	for _, v := range ts {
		if v.row.Conversation != cs[0].ID {
			t.Fatal("split conversation")
		}
	}
	a, err := d.ownerHistoryAnchor(t.Context(), opInput{Conversation: d.archive.threadID(lid)})
	if err != nil || a == nil || a.Chat.String() != lid || a.ID != "older" {
		t.Fatal(a, err)
	}
}
