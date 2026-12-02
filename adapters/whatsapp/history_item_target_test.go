package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

func TestSavedChatResolvesOnlyHistoricalItemWindowAfterRestart(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	dir := t.TempDir()
	j := types.NewJID("77801", types.DefaultUserServer)
	peer := types.NewJID("93451", types.HiddenUserServer)
	open := func() *whatsappDevice {
		a, err := openArchive(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		a.now = func() time.Time { return now }
		d := &whatsappDevice{archive: a}
		d.paired.Store(true)
		d.setIdentity(types.NewJID("5001", types.DefaultUserServer), types.EmptyJID)
		d.historical.peer = &fixtureHistoryPeer{}
		d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
		return d
	}
	d := open()
	c := importedChat(j.String(), historyWebMessage(j.String(), "before-pairing", "old fixture", now.Add(-time.Hour)))
	c.LidJID = new(peer.String())
	ownerImportFixture(t, d, ownerPairWindow(now), c)
	id, alias := d.archive.threadID(j.String()), d.archive.threadID(peer.String())
	if err := d.archive.db.Close(); err != nil {
		t.Fatal(err)
	}
	d = open()
	t.Cleanup(func() { d.clearHistory(); d.resetMessageActions(); d.archive.db.Close() })
	read := func(grant, conversation string, allowed bool) error {
		_, err := d.executeMessageAction(ctx, grant, "whatsapp_list_message_items", opInput{Conversation: conversation, Limit: 10, shareHistoryRef: allowed})
		return err
	}
	if err := read("reader", alias, true); !errors.Is(err, missing) {
		t.Fatal("historical discovery leaked through ordinary item lookup", err)
	}
	in := opInput{Conversation: alias, AnchorAfter: now}
	if _, err := d.executeHistory(ctx, "reader", "whatsapp_request_history_items", in); err != nil {
		t.Fatal("exact historical header lookup failed", err)
	}
	if d.historical.peer.(*fixtureHistoryPeer).ids != 0 {
		t.Fatal("newer-item recovery dispatched using older message")
	}
	if err := read("reader", alias, true); err != nil {
		t.Fatal("grant could not reuse exact saved alias", err)
	}
	if err := read("reader", id, true); err != nil {
		t.Fatal("grant could not reuse canonical chat ID", err)
	}
	if err := read("other", id, true); !errors.Is(err, missing) {
		t.Fatal("grant crossed", err)
	}
	if err := read("reader", id, false); !errors.Is(err, missing) {
		t.Fatal("downgraded grant retained historical item access", err)
	}
	scope := actionScope{d.savedItemGrant("reader"), id}
	mid := d.archive.messageID(j.String(), "outgoing-poll")
	d.actions.mu.Lock()
	d.actions.windows[scope].records[mid] = &actionRecord{
		info: types.MessageInfo{ID: "outgoing-poll", Timestamp: now,
			MessageSource: types.MessageSource{Chat: j, IsFromMe: true}},
		summary: actionItem{ID: mid, Kind: "poll", Options: []string{"one", "two"}},
		expires: now.Add(time.Minute),
	}
	d.actions.mu.Unlock()
	receipt := func(grant string, allowed bool) receiptEvidence {
		raw, err := d.execute(ctx, grant, "get_message_receipt", opInput{
			Conversation: alias, MessageID: mid, shareRichRefs: true, shareHistoryRef: allowed})
		if err != nil {
			t.Fatal(err)
		}
		return raw.(receiptEvidence)
	}
	if r := receipt("reader", true); r.WatchingSince == "" || r.Audience == "unknown" {
		t.Fatal("authorized exact receipt source unavailable", r)
	}
	if r := receipt("reader", false); r.WatchingSince != "" || r.Audience != "unknown" {
		t.Fatal("downgraded grant retained receipt provenance", r)
	}
	if r := receipt("other", true); r.WatchingSince != "" || r.Audience != "unknown" {
		t.Fatal("other grant retained receipt provenance", r)
	}
	if _, err := d.actionTarget(ctx, "reader", id, ""); !errors.Is(err, missing) {
		t.Fatal("opened saved history target extended basic actions", err)
	}
	in.Conversation = d.archive.threadID("00000@s.whatsapp.net")
	if _, err := d.executeHistory(ctx, "reader", "whatsapp_request_history_items", in); !errors.Is(err, missing) {
		t.Fatal("matched unrelated header", err)
	}
	if err := d.disableOwnerHistory(ctx); err != nil {
		t.Fatal(err)
	}
	if err := read("reader", alias, true); !errors.Is(err, missing) {
		t.Fatal("alias survived erase", err)
	}
	in.Conversation = id
	if _, err := d.executeHistory(ctx, "reader", "whatsapp_request_history_items", in); !errors.Is(err, missing) {
		t.Fatal("historical target survived erase", err)
	}
}

func TestSavedHeaderExpiryAndDeletion(t *testing.T) {
	d, _ := historyFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
	j := types.NewJID("65541", types.DefaultUserServer)
	g := types.NewJID("9874", types.GroupServer)
	ownerImportFixture(t, d, ownerPairWindow(now), &waHistorySync.Conversation{ID: new(j.String())}, &waHistorySync.Conversation{ID: new(g.String())})
	d.forgetOwnerItem(j, "", true)
	lookup := func(j types.JID) error {
		d.ownerHistoryMu.Lock()
		defer d.ownerHistoryMu.Unlock()
		_, _, _, err := d.savedItemHeader(ctx, d.archive.threadID(j.String()))
		return err
	}
	if err := lookup(j); !errors.Is(err, missing) {
		t.Fatal("deleted header survived", err)
	}
	if err := lookup(g); err != nil {
		t.Fatal("unrelated header removed", err)
	}
	now = now.Add(ownerChatAge)
	if err := lookup(g); !errors.Is(err, missing) {
		t.Fatal("expired header survived", err)
	}
}

func TestSavedHistoryCompanionHeaderScope(t *testing.T) {
	h := handler(&manager{}, "test-token")
	for _, tc := range []struct {
		op     string
		values []string
		status int
	}{
		{"whatsapp_list_message_items", []string{"1"}, 404},
		{"whatsapp_list_message_items", []string{"1", "1"}, 403},
		{"whatsapp_list_message_items", []string{"true"}, 403},
		{"read_thread", []string{"1"}, 403},
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/connections/fixture/operations/"+tc.op, strings.NewReader(`{"conversation_id":"chat"}`))
		r.Header.Set("Authorization", "Bearer test-token")
		r.Header.Set("X-MCPicnic-Owner", "owner")
		r.Header.Set("X-MCPicnic-Grant", "grant")
		r.Header.Set("Content-Type", "application/json")
		for _, value := range tc.values {
			r.Header.Add("X-MCPicnic-History-Read", value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: got %d want %d", tc.op, w.Code, tc.status)
		}
	}
}
