package main

import (
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
)

func snapshotProtocol(chat, id string, kind waE2E.ProtocolMessage_Type, targetChat, target string, at time.Time) *waHistorySync.HistorySyncMsg {
	m := historyWebMessage(chat, id, "", at)
	m.Message.Message = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: kind.Enum(), Key: &waCommon.MessageKey{ID: new(target), RemoteJID: new(targetChat)}}}
	return m
}

func snapshotRevokeStub(chat, id string, at time.Time) *waHistorySync.HistorySyncMsg {
	m := historyWebMessage(chat, id, "", at)
	m.Message.Message = nil
	m.Message.MessageStubType = waWeb.WebMessageInfo_REVOKE.Enum()
	return m
}

func snapshotRevokeStamp(chat, id string, at time.Time) *waHistorySync.HistorySyncMsg {
	m := historyWebMessage(chat, id, "", at)
	m.Message.Message = nil
	m.Message.RevokeMessageTimestamp = new(uint64(at.Unix()))
	return m
}

// A deletion record in a phone snapshot removes the earlier text from the
// grant's history cache: edit and revoke protocol messages by their target in
// the same chat, and revoke stubs or revoke timestamps by their own ID.
func TestHistorySnapshotDeletionRecordsRemoveCachedText(t *testing.T) {
	d, _ := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	q := opInput{Limit: 25, Query: "picnic"}
	if first := historyCall(t, d, "one", "whatsapp_search_history", q).(historicalTexts); first.State != "pending" {
		t.Fatal(first)
	}
	direct, elsewhere := "77777@s.whatsapp.net", "88888@s.whatsapp.net"
	at := now.Add(-2 * 24 * time.Hour)
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: &direct, DisplayName: new("Friend"), Messages: []*waHistorySync.HistorySyncMsg{
			historyWebMessage(direct, "keep", "picnic keep", at),
			historyWebMessage(direct, "edited", "picnic edited original", at),
			snapshotProtocol(direct, "edit-event", waE2E.ProtocolMessage_MESSAGE_EDIT, direct, "edited", at.Add(time.Minute)),
			historyWebMessage(direct, "revoked", "picnic revoked", at),
			snapshotProtocol(direct, "revoke-event", waE2E.ProtocolMessage_REVOKE, direct, "revoked", at.Add(time.Minute)),
			historyWebMessage(direct, "foreign", "picnic foreign target", at),
			snapshotProtocol(direct, "foreign-event", waE2E.ProtocolMessage_REVOKE, elsewhere, "foreign", at.Add(time.Minute)),
			historyWebMessage(direct, "stubbed", "picnic stubbed", at),
			snapshotRevokeStub(direct, "stubbed", at.Add(time.Minute)),
			historyWebMessage(direct, "stamped", "picnic stamped", at),
			snapshotRevokeStamp(direct, "stamped", at.Add(time.Minute)),
		}},
	}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "sync", snapshot))
	page := historyCall(t, d, "one", "whatsapp_search_history", q).(historicalTexts)
	var texts []string
	for _, m := range page.Messages {
		texts = append(texts, m.Text)
	}
	slices.Sort(texts)
	if want := []string{"picnic foreign target", "picnic keep"}; !slices.Equal(texts, want) {
		t.Fatalf("got %q, want %q", texts, want)
	}
}

// The owner's pairing import treats revoke stubs and revoke timestamps as
// deletions of the entry's own ID, and later chunks cannot restore that text.
func TestOwnerImportRevokeStubsRemoveAndBlockText(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 30})
	now := d.archive.now()
	p := ownerPairWindow(now)
	group := "303@g.us"
	stubbed := historyWebMessage(group, "stubbed", "stubbed body", now)
	stamped := historyWebMessage(group, "stamped", "stamped body", now)
	kept := historyWebMessage(group, "kept", "kept body", now)
	ownerImportFixture(t, d, p, importedChat(group, stubbed, stamped, kept))
	if _, ts := ownerRows(t, d); len(ts) != 3 {
		t.Fatalf("setup: %d texts", len(ts))
	}
	ownerImportFixture(t, d, p, importedChat(group, snapshotRevokeStub(group, "stubbed", now), snapshotRevokeStamp(group, "stamped", now)))
	ownerImportFixture(t, d, p, importedChat(group, stubbed, stamped))
	if _, ts := ownerRows(t, d); len(ts) != 1 || ts[0].row.Text != "kept body" {
		t.Fatalf("after revoke stubs: %+v, want only kept body", ts)
	}
}

// A later phone snapshot's revoke stub or revoke timestamp removes a rich item
// that an earlier snapshot already added to the watch. Only the rich-item
// removal pass can do this; the history merge does not touch captured items.
func TestHistoryRichItemsDropRevokeStubs(t *testing.T) {
	d, _ := historyFixture(t)
	defer d.resetMessageActions()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	group := dirPage(t, d, "whatsapp_list_groups", "grant", opInput{Limit: 1}).Items[0]
	in := opInput{Conversation: group.ID, directoryCap: "whatsapp.groups_read"}
	if v := historyCall(t, d, "grant", "whatsapp_request_history_items", in).(historyState); v.State != "pending" {
		t.Fatal(v)
	}
	const jid = "333@g.us"
	doc := func(id string) *waHistorySync.HistorySyncMsg {
		w := historyWebMessage(jid, id, "", now.Add(-time.Hour))
		w.Message.Key.Participant = new("700@s.whatsapp.net")
		w.Message.Message = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Mimetype: new("application/pdf"), FileName: new(id + ".pdf"), FileLength: new(uint64(5)), DirectPath: new("/v/t/" + id)}}
		return w
	}
	bundle := func(msgs ...*waHistorySync.HistorySyncMsg) *waHistorySync.HistorySync {
		return &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(jid), Messages: msgs}}}
	}
	scope := actionScope{"grant", d.archive.threadID(jid)}
	names := func() []string {
		var out []string
		for _, item := range d.actionItems(scope, 10)["items"].([]actionItem) {
			out = append(out, item.Filename)
		}
		slices.Sort(out)
		return out
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "rich", bundle(doc("kept"), doc("stubbed"), doc("stamped"))))
	if state := historyCall(t, d, "grant", "whatsapp_request_history_items", in).(historyState); state.State != "received" {
		t.Fatal(state)
	}
	if got := names(); !slices.Equal(got, []string{"kept.pdf", "stamped.pdf", "stubbed.pdf"}) {
		t.Fatalf("setup items %q", got)
	}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "rich-later", bundle(snapshotRevokeStub(jid, "stubbed", now), snapshotRevokeStamp(jid, "stamped", now))))
	if got := names(); !slices.Equal(got, []string{"kept.pdf"}) {
		t.Fatalf("after revoke stubs: %q", got)
	}
}
