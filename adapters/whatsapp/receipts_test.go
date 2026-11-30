package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestScopedRecipientEvidence(t *testing.T) {
	ctx := t.Context()
	a := testArchive(t)
	at := time.Now().UTC().Truncate(time.Second)
	now := at
	a.now = func() time.Time { return now }
	if err := a.activate(ctx); err != nil {
		t.Fatal(err)
	}
	self := types.NewJID("111", types.DefaultUserServer)
	contact := types.NewJID("222", types.DefaultUserServer)
	group := types.NewJID("333", types.GroupServer)
	d := whatsappDevice{archive: a}
	d.setIdentity(self, types.EmptyJID)
	event := func(chat, sender types.JID, ids []string, kind types.ReceiptType, delta time.Duration) {
		d.observeReceipt(ctx, &events.Receipt{MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: chat.Server == types.GroupServer}, Type: kind, MessageIDs: ids, Timestamp: at.Add(delta)})
	}
	lookup := func(chat types.JID, rawID string) receiptEvidence {
		t.Helper()
		r, err := a.messageReceipt(ctx, "grant", a.threadID(chat.String()), a.messageID(chat.String(), rawID))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, chat := range []types.JID{contact, group} {
		for _, outgoing := range []bool{true, false} {
			rawID := "incoming"
			if outgoing {
				rawID = "outgoing"
			}
			// Sender labels alone cannot authenticate the author.
			if err := a.put(ctx, chat.String(), rawID, "Chat", "You", "fixture", at, outgoing); err != nil {
				t.Fatal(err)
			}
		}
	}
	event(contact, contact, []string{"outgoing"}, types.ReceiptTypeRead, 0)
	if got := lookup(contact, "outgoing"); got.State != "unknown" || got.Audience != "direct" {
		t.Fatal(got)
	}
	if got := lookup(contact, "incoming"); got.State != "unknown" || got.Audience != "unknown" {
		t.Fatal(got)
	}
	event(contact, self, []string{"outgoing"}, types.ReceiptTypeRead, 0)
	event(contact, contact, []string{"outgoing"}, types.ReceiptTypeReadSelf, 0)
	if got := lookup(contact, "outgoing"); got.State != "unknown" {
		t.Fatal(got)
	}
	event(contact, contact, []string{"outgoing", "incoming"}, types.ReceiptTypeDelivered, 0)
	if got := lookup(contact, "outgoing"); got.State != "delivered" || got.ObservedAt == "" {
		t.Fatal(got)
	}
	if got := lookup(group, "outgoing"); got.State != "unknown" || got.Audience != "group" {
		t.Fatal(got)
	}
	event(group, contact, []string{"outgoing"}, types.ReceiptTypeRead, time.Second)
	event(group, contact, []string{"outgoing"}, types.ReceiptTypeDelivered, 2*time.Second)
	if got := lookup(group, "outgoing"); got.State != "read" || got.ObservedAt != at.Add(time.Second).Format(time.RFC3339Nano) {
		t.Fatal(got)
	}
	second, err := a.messageReceipt(ctx, "different grant", a.threadID(group.String()), a.messageID(group.String(), "outgoing"))
	if err != nil || second.State != "unknown" || second.RecipientScope != "at_least_one" {
		t.Fatal(second, err)
	}
	now = at.Add(receiptWindow + time.Second)
	if fresh := lookup(group, "outgoing"); fresh.State != "unknown" || fresh.WatchingSince != now.Format(time.RFC3339Nano) {
		t.Fatal(fresh)
	}
	now = at.Add(historyAge + time.Hour)
	if err := a.prune(ctx); err != nil {
		t.Fatal(err)
	}
	if got := lookup(group, "outgoing"); got.State != "unknown" || got.Audience != "unknown" {
		t.Fatal(got)
	}
}

func TestSendAcceptanceIsBoundToChat(t *testing.T) {
	a := testArchive(t)
	ctx := t.Context()
	self := "111@s.whatsapp.net"
	result, err := a.send(ctx, self, "grant", opInput{Conversation: a.threadID(self), Text: "Synthetic", Key: "key"}, true, func(context.Context, string, string) (string, error) { return "id", nil })
	if err != nil {
		t.Fatal(err)
	}
	id := result.(sent).ID
	receipt, err := a.messageReceipt(ctx, "grant", a.threadID(self), id)
	if err != nil || receipt.State != "accepted" || receipt.ObservedAt != "" {
		t.Fatal(receipt, err)
	}
	other, err := a.messageReceipt(ctx, "grant", a.threadID("222@s.whatsapp.net"), id)
	if err != nil || other.State != "unknown" || other.Audience != "unknown" {
		t.Fatal(other, err)
	}
}

func TestReceiptMigrationKeepsPreviousArchive(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE messages(id TEXT PRIMARY KEY,thread TEXT NOT NULL,jid TEXT NOT NULL,label TEXT NOT NULL,sender TEXT NOT NULL,ts INTEGER NOT NULL,body TEXT NOT NULL);
	CREATE TABLE sends(key TEXT PRIMARY KEY,fingerprint TEXT NOT NULL,result TEXT NOT NULL,created INTEGER NOT NULL);
	INSERT INTO messages VALUES('id','chat','111@s.whatsapp.net','name','You',?,'text')`, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := openArchive(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	var body string
	if err := a.db.QueryRow("SELECT body FROM messages WHERE id='id'").Scan(&body); err != nil || body != "text" {
		t.Fatal(err)
	}
	out, err := a.messageReceipt(ctx, "grant", "chat", "id")
	if err != nil || out.Audience != "unknown" {
		t.Fatal(out, err)
	}
}
