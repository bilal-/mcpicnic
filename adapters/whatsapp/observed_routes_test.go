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
		{"whatsapp_list_status_activity", `{"conversation_id":"chat"}`, false},
		{"whatsapp_list_status_activity", `{"cursor":"any"}`, false},
		{"whatsapp_list_observed_pins", `{"conversation_id":"chat"}`, true},
		{"whatsapp_list_observed_pins", "{}", false},
		{"whatsapp_list_observed_pins", `{"conversation_id":"chat","limit":1}`, false},
		{"whatsapp_get_chat_settings", `{"conversation_id":"chat"}`, true},
		{"whatsapp_get_chat_settings", `{"conversation_id":"chat","archived":true}`, false},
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
	body, _ := json.Marshal(map[string]string{"conversation_id": page.Items[0].ID, "message_id": "synthetic-unknown-message"})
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
