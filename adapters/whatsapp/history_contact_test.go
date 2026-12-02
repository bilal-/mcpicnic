package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestKnownHistoryContactRequiresNamedContactAndExactAccountScopedID(t *testing.T) {
	d, dir := directoryFixture(t)
	in := opInput{shareRichRefs: true, Conversation: d.archive.threadID(dir.pn.String())}
	check := func(want types.JID, wantErr error) {
		t.Helper()
		got, err := d.knownHistoryContact(t.Context(), in)
		if got != want || err != wantErr {
			t.Fatalf("wrong exact contact or error: found=%v err=%v", !got.IsEmpty(), err)
		}
	}
	check(types.EmptyJID, missing)
	if dir.contactCalls != 0 {
		t.Fatal("unauthorized directory read")
	}
	in.shareContactRef = true
	check(dir.pn, nil)
	in.Conversation = d.archive.threadID(dir.lid.String())
	check(dir.lid, nil)
	other, _ := directoryFixture(t)
	in.Conversation = other.archive.threadID(dir.pn.String())
	check(types.EmptyJID, missing)
	for _, x := range []string{dir.pn.String(), "Alice", "wdc.invalid", d.archive.threadID("888@s.whatsapp.net"), d.archive.threadID(types.StatusBroadcastJID.String())} {
		in.Conversation = x
		check(types.EmptyJID, missing)
	}
}

type nonReciprocalContactDirectory struct{ *fixtureDirectory }

func (f nonReciprocalContactDirectory) alternate(ctx context.Context, j types.JID) (types.JID, error) {
	if j == f.lid {
		return types.EmptyJID, nil
	}
	return f.fixtureDirectory.alternate(ctx, j)
}
func TestKnownHistoryContactRejectsUnverifiedAlternate(t *testing.T) {
	d, dir := directoryFixture(t)
	d.directory = nonReciprocalContactDirectory{dir}
	got, err := d.knownHistoryContact(t.Context(), opInput{Conversation: d.archive.threadID(dir.lid.String()), shareContactRef: true, shareRichRefs: true})
	if !got.IsEmpty() || err != missing {
		t.Fatal("unverified contact alternate accepted")
	}
}

func TestHistoryContactHeaderOnlyForRichHistory(t *testing.T) {
	m := &manager{}
	h := handler(m, "test-token")
	for _, tc := range []struct {
		op      string
		headers []string
		rich    bool
		status  int
	}{
		{"whatsapp_request_history_items", []string{"1"}, true, 404},
		{"whatsapp_request_history_items", []string{"1"}, false, 403},
		{"whatsapp_request_history_items", []string{"true"}, true, 403},
		{"whatsapp_request_history_items", []string{"1", "1"}, true, 403},
		{"whatsapp_read_history", []string{"1"}, true, 403},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/connections/fixture/operations/"+tc.op, strings.NewReader(`{"conversation_id":"chat"}`))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("X-MCPicnic-Owner", "owner")
		req.Header.Set("X-MCPicnic-Grant", "grant")
		req.Header.Set("Content-Type", "application/json")
		if tc.rich {
			req.Header.Set("X-MCPicnic-Rich-Read", "1")
		}
		for _, value := range tc.headers {
			req.Header.Add("X-MCPicnic-Contact-Reference", value)
		}
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		if r.Code != tc.status {
			t.Fatalf("%s: got %d want %d", tc.op, r.Code, tc.status)
		}
	}
}

func TestContactHistoryWatchRequiresItsOwnCurrentGrants(t *testing.T) {
	d, dir := directoryFixture(t)
	ctx := t.Context()
	id := d.archive.threadID(dir.pn.String())
	in := opInput{Conversation: id, Limit: 10, shareContactRef: true, shareRichRefs: true, shareHistoryRef: true}
	_, scope, err := d.openHistoricalItemWindow(ctx, "grant", &in)
	if err != nil || scope.grant != d.contactHistoryGrant("grant") {
		t.Fatalf("isolated rich-history watch not created: %v", err)
	}
	if _, err := d.actionTarget(ctx, "grant", id, ""); err != missing {
		t.Fatal("contact lookup exposed a normal target")
	}
	// Put a fixture in the isolated window. Its content is accessible via the
	// same MCP operation a client uses after requesting historical items.
	d.actions.mu.Lock()
	d.actions.windows[scope].records["sample"] = &actionRecord{summary: actionItem{ID: "sample", Kind: "poll"}, expires: d.archive.now().Add(actionTTL)}
	d.actions.mu.Unlock()
	op := "whatsapp_list_message_items"
	out, err := d.execute(ctx, "grant", op, in)
	if err != nil || len(out.(map[string]any)["items"].([]actionItem)) != 1 {
		t.Fatalf("authorized poll result missing: %v", err)
	}
	for _, tt := range []struct {
		grant             string
		contacts, history bool
	}{{"grant", false, true}, {"grant", true, false}, {"other", true, true}} {
		deniedIn := in
		deniedIn.shareContactRef, deniedIn.shareHistoryRef = tt.contacts, tt.history
		if _, e := d.execute(ctx, tt.grant, op, deniedIn); e != missing {
			t.Fatal("scope change exposed contact-only watch")
		}
	}
	if _, ok := d.activeContactHistoryGrant("grant", "whatsapp_react", in); ok {
		t.Fatal("write obtained contact-only watch")
	}
}
