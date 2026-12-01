package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Exercise the real per-account database, native consent/operation HTTP routes,
// WhatsApp notification handler and registration payload. Only QR scan and
// WhatsApp network calls use a synthetic peer.
type pairedOwnerFixture struct {
	*whatsappDevice
	scanned chan struct{}
}

func (f *pairedOwnerFixture) Pair(ctx context.Context, notify func(string, time.Duration)) error {
	notify("synthetic-test", time.Minute)
	select {
	case <-f.scanned:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (f *pairedOwnerFixture) Resume(context.Context) error { return nil }
func (f *pairedOwnerFixture) Status() string               { return "ready" }
func (f *pairedOwnerFixture) Logout(context.Context) error { return nil }

func TestOwnerPairImportAfterRestartAndErase(t *testing.T) {
	root := filepath.Join(t.TempDir(), "accounts")
	open := func() (*manager, **pairedOwnerFixture) {
		var fixture *pairedOwnerFixture
		m, err := newManager(root, func(ctx context.Context, dir string) (device, error) {
			dev, err := openDevice(ctx, dir)
			if err != nil {
				return nil, err
			}
			d := dev.(*whatsappDevice)
			d.setIdentity(types.NewJID("9999", types.DefaultUserServer), types.EmptyJID)
			d.historical.peer = &fixtureHistoryPeer{}
			d.paired.Store(true)
			fixture = &pairedOwnerFixture{d, make(chan struct{})}
			return fixture, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return m, &fixture
	}
	m, fp := open()
	t.Cleanup(func() { m.close() })
	httpCall := func(owner, method, path, body, grant string, code int, v any) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer synthetic-origin")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-MCPicnic-Owner", owner)
		if grant != "" {
			r.Header.Set("X-MCPicnic-Grant", grant)
		}
		w := httptest.NewRecorder()
		handler(m, "synthetic-origin").ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s expected %d, got %d", path, code, w.Code)
		}
		if v != nil {
			if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, bad := range []string{`{"label":"x","history":null}`, `{"label":"x","history":{}}`, `{"label":"x","history":{"catalogue":true}}`, `{"label":"x","history":{"text_days":7}}`, `{"label":"x","history":{"catalogue":true,"text_days":2}}`, `{"label":"x","history":{"catalogue":true,"extra":true}}`} {
		httpCall("owner", http.MethodPost, "/v1/pairings", bad, "", 400, nil)
	}
	var attempt pairing
	httpCall("owner", http.MethodPost, "/v1/pairings", `{"label":"mine","history":{"catalogue":true,"text_days":7}}`, "", 201, &attempt)
	if !attempt.History.Catalogue || attempt.History.TextDays != 7 || attempt.Challenge == nil {
		t.Fatal("consent not set before QR")
	}
	payload := (*fp).client.GetClientPayload().GetDevicePairingData()
	var props waCompanionReg.DeviceProps
	if err := proto.Unmarshal(payload.DeviceProps, &props); err != nil || !props.GetRequireFullSync() {
		t.Fatal("per-device registration mismatch")
	}
	var baseline waCompanionReg.DeviceProps
	if err := proto.Unmarshal((*fp).client.Store.GetClientPayload().GetDevicePairingData().DeviceProps, &baseline); err != nil || baseline.GetRequireFullSync() || props.GetHistorySyncConfig().GetSupportCallLogHistory() != baseline.GetHistorySyncConfig().GetSupportCallLogHistory() {
		t.Fatal("global pairing template changed")
	}
	close((*fp).scanned)
	deadline := time.Now().Add(4 * time.Second)
	for attempt.Status != "paired" {
		time.Sleep(time.Millisecond)
		var err error
		attempt, err = m.status("owner", attempt.ID, false)
		if err != nil || time.Now().After(deadline) {
			t.Fatal("pair did not complete")
		}
	}
	d := (*fp).whatsappDevice
	now := time.Now().UTC().Truncate(time.Second)
	empty, chat := "200@g.us", "333@g.us"
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_FULL.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: &empty, DisplayName: new("Empty chat")},
		{ID: &chat, DisplayName: new("Fixture group"), Messages: []*waHistorySync.HistorySyncMsg{
			historyWebMessage(chat, "first", "old fixture one", now.Add(-48*time.Hour)), historyWebMessage(chat, "second", "old fixture two", now.Add(-24*time.Hour))}}}}
	d.observeHistory(t.Context(), &events.PairSuccess{})
	d.observeHistory(t.Context(), historyNotification(t, d, "", "owner-import", blob))
	for {
		var n int
		err := d.archive.db.QueryRow("SELECT COUNT(*) FROM owner_history WHERE kind='text'").Scan(&n)
		if err == nil && n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("eligible synthetic pairing chunk did not import", n, err)
		}
		time.Sleep(time.Millisecond)
	}
	m.close()
	m, fp = open()
	d = (*fp).whatsappDevice
	if list := m.list("owner"); len(list) != 1 || list[0].History.TextDays != 7 {
		t.Fatal("owner choice failed to restore")
	}
	base := "/v1/connections/" + attempt.Connection
	search := func(grant string, in opInput) historicalTexts {
		t.Helper()
		v, err := d.execute(t.Context(), grant, "whatsapp_search_history", in)
		if err != nil {
			t.Fatal(err)
		}
		return v.(historicalTexts)
	}
	var listed historicalThreads
	httpCall("owner", "POST", base+"/operations/whatsapp_list_history_chats", `{"limit":2}`, "synthetic-grant", 200, &listed)
	if len(listed.Threads) != 2 || listed.Source != "pairing_import" {
		t.Fatal("older chats unavailable after restart", listed)
	}
	httpCall("other", "POST", base+"/operations/whatsapp_list_history_chats", `{}`, "synthetic-grant", 404, nil)
	var recent messagePage
	httpCall("owner", "POST", base+"/operations/search_messages", `{"query":"fixture"}`, "ordinary-read", 200, &recent)
	if len(recent.Messages) != 0 {
		t.Fatal("ordinary read returned persisted phone history")
	}
	in := opInput{Limit: 1, Query: "old fixture", historyStatus: true}
	one := search("synthetic-grant", in)
	if len(one.Messages) != 1 || one.Messages[0].Text != "old fixture two" || one.Source != "pairing_import" || one.RequestScope != "none" || one.Cursor == "" {
		t.Fatal(one)
	}
	in.Cursor = one.Cursor
	if _, err := d.execute(t.Context(), "other-grant", "whatsapp_search_history", in); !errors.Is(err, invalid) {
		t.Fatal("cursor crossed grants", err)
	}
	two := search("synthetic-grant", in)
	if len(two.Messages) != 1 || two.Messages[0].Text != "old fixture one" {
		t.Fatal(two)
	}
	id := two.Messages[0].Conversation
	page := historyCall(t, d, "synthetic-grant", "whatsapp_read_history", opInput{Limit: 10, Conversation: id}).(historicalTexts)
	if len(page.Messages) != 2 || page.Source != "pairing_import" {
		t.Fatal(page)
	}
	peer := d.historical.peer.(*fixtureHistoryPeer)
	if peer.ids != 0 {
		t.Fatal("stored pages made remote request")
	}
	next := historyCall(t, d, "synthetic-grant", "whatsapp_read_history", opInput{Limit: 10, Conversation: id, Cursor: page.Cursor}).(historicalTexts)
	if len(next.Messages) != 0 || next.State != "pending" || peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest().GetOldestMsgID() != "first" {
		t.Fatal("no signed handoff to saved anchor", next)
	}
	httpCall("other", "DELETE", base+"/history", "", "", 404, nil)
	httpCall("owner", "DELETE", base+"/history", "", "", 204, nil)
	if len(m.list("owner")) != 1 || d.ownerImportEnabled() {
		t.Fatal("erase changed pairing or left opt-in enabled")
	}
	if _, err := d.execute(t.Context(), "synthetic-grant", "whatsapp_search_history", in); !errors.Is(err, invalid) {
		t.Fatal("erased cursor returned", err)
	}
	in.Cursor = ""
	if got := search("synthetic-grant", in); len(got.Messages) != 0 || got.Source != "" {
		t.Fatal("erased data returned to existing grant", got)
	}
}
