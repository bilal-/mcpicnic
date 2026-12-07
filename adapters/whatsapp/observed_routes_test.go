package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestObservedOperationInputs(t *testing.T) {
	for _, tt := range []struct {
		op, body string
		valid    bool
	}{
		{"whatsapp_list_status_activity", "{}", true},
		{"whatsapp_list_status_activity", `{"conversation_id":"chat4567890123456789012345678901234567890ab"}`, false},
		{"whatsapp_list_status_activity", `{"cursor":"any"}`, false},
		{"whatsapp_list_observed_pins", `{"conversation_id":"chat4567890123456789012345678901234567890ab"}`, true},
		{"whatsapp_list_observed_pins", "{}", false},
		{"whatsapp_list_observed_pins", `{"conversation_id":"chat4567890123456789012345678901234567890ab","limit":1}`, false},
		{"whatsapp_get_chat_settings", `{"conversation_id":"chat4567890123456789012345678901234567890ab"}`, true},
		{"whatsapp_get_chat_settings", `{"conversation_id":"chat4567890123456789012345678901234567890ab","archived":true}`, false},
		{"whatsapp_request_history_items", `{"conversation_id":"chat4567890123456789012345678901234567890ab","anchor_after":"2026-01-02T00:01:30Z"}`, true},
		{"whatsapp_request_history_items", `{"conversation_id":"chat4567890123456789012345678901234567890ab","anchor_after":"yesterday"}`, false},
		{"whatsapp_request_history_items", `{"conversation_id":"chat4567890123456789012345678901234567890ab","anchor_after":null}`, false},
		{"whatsapp_list_message_items", `{"conversation_id":"chat4567890123456789012345678901234567890ab","anchor_after":"2026-01-02T00:01:30Z"}`, false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
		r.Header.Set("Content-Type", "application/json")
		_, err := parseOperation(tt.op, r, httptest.NewRecorder())
		if (err == nil) != tt.valid {
			t.Fatalf("unexpected validation for %s %s: %v", tt.op, tt.body, err)
		}
	}
}

func TestGatewayDirectoryHeaderAndReceiptShape(t *testing.T) {
	d, _ := directoryFixture(t)
	m := &manager{entries: map[string]*entry{"attempt": {record: record{ID: "synthetic-inbox", Owner: "fixture-owner", State: "paired"}, device: d}}}
	h := handler(m, "only-synthetic")
	call := func(owner, op, capability, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/connections/synthetic-inbox/operations/"+op, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer only-synthetic")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MCPicnic-Owner", owner)
		req.Header.Set("X-MCPicnic-Grant", "fixture-grant")
		if capability != "" {
			req.Header.Set("X-MCPicnic-Directory-Capability", capability)
		}
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		return resp
	}
	var page directoryPage
	resp := call("fixture-owner", "whatsapp_list_groups", "", "{}")
	if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &page) != nil || len(page.Items) == 0 {
		t.Fatal("directory not available over HTTP")
	}
	body, _ := json.Marshal(map[string]string{"conversation_id": page.Items[0].ID, "message_id": "synthetic-unknown-message-0123456789abcdefg"})
	for _, tc := range []struct {
		owner, cap string
		code       int
	}{{"fixture-owner", "", 403}, {"other-owner", "whatsapp.groups_read", 404}, {"fixture-owner", "whatsapp.groups_read", 200}} {
		resp = call(tc.owner, "get_message_receipt", tc.cap, string(body))
		if resp.Code != tc.code {
			t.Fatal(tc, resp.Code)
		}
	}
	var evidence receiptEvidence
	if json.Unmarshal(resp.Body.Bytes(), &evidence) != nil || evidence.State != "unknown" || d.archive.active.Load() {
		t.Fatal("receipt shape, unknown result, or indexing boundary violated")
	}
}

func TestPinMessageIDHeaderIsTrustedAndUnambiguous(t *testing.T) {
	m := &manager{}
	h := handler(m, "internal")
	for _, tc := range []struct {
		op, body string
		header   []string
		status   int
	}{
		{observedPins, `{"conversation_id":"fixture","shareReadIDs":true}`, nil, 400},
		{observedPins, `{"conversation_id":"fixture"}`, []string{"1", "1"}, 403},
		{observedPins, `{"conversation_id":"fixture"}`, []string{"false"}, 403},
		{statusActivity, `{}`, []string{"1"}, 403},
		{observedPins, `{"conversation_id":"fixture"}`, []string{"1"}, 404},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/connections/nowhere/operations/"+tc.op, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer internal")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MCPicnic-Owner", "fixture")
		req.Header.Set("X-MCPicnic-Grant", "fixture")
		for _, v := range tc.header {
			req.Header.Add("X-MCPicnic-Message-Read", v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Fatalf("%s expected %d, received %d", tc.op, tc.status, w.Code)
		}
	}
}

func TestMalformedItemIDsAreNotFound(t *testing.T) {
	good := "chat4567890123456789012345678901234567890ab"
	for _, tt := range []struct{ op, body string }{
		{"read_thread", `{"conversation_id":"bogus-chat"}`},
		{"whatsapp_read_history", `{"conversation_id":"bogus-chat","chat_only":true}`},
		{"whatsapp_history_details", `{"conversation_id":"bogus-chat"}`},
		{"whatsapp_history_details", `{"conversation_id":"` + good + `","message_id":"bogus"}`},
		{"get_message_receipt", `{"conversation_id":"` + good + `","message_id":"bogus"}`},
		{"whatsapp_get_chat_settings", `{"conversation_id":"` + good + `!"}`},
		{"whatsapp_history_details", `{"conversation_id":"` + good + `","message_id":"wdc.sealed"}`},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
		r.Header.Set("Content-Type", "application/json")
		if _, err := parseOperation(tt.op, r, httptest.NewRecorder()); err != missing {
			t.Fatalf("%s %s: %v", tt.op, tt.body, err)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"conversation_id":"wdc.sealed"}`))
	r.Header.Set("Content-Type", "application/json")
	if _, err := parseOperation("read_thread", r, httptest.NewRecorder()); err != nil {
		t.Fatal("directory handle rejected", err)
	}
}
