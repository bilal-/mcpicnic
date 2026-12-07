package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

func TestHistoryDiagnosticsSeparateAccountAndChatAttempts(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	group := types.NewJID("12345", types.GroupServer)
	addAnchorText(t, d, group, "native-key", now.Add(-time.Hour), false)
	list := opInput{Limit: 25, historyStatus: true}
	chat := opInput{Limit: 25, Conversation: d.archive.threadID(group.String()), historyStatus: true, shareReadIDs: true}
	page := historyCall(t, d, "grant", "whatsapp_list_history_chats", list).(historicalThreads)
	if page.historyDiagnostics != (historyDiagnostics{"account", "acknowledged"}) || page.State != "pending" {
		t.Fatal(page.historyDiagnostics, page.State)
	}
	peer.err = errors.New("send not confirmed")
	got := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts)
	if got.historyDiagnostics != (historyDiagnostics{"chat", "unconfirmed"}) || got.State != "failed" {
		t.Fatal(got)
	}
	search := list
	search.Query = "example"
	account := historyCall(t, d, "grant", "whatsapp_search_history", search).(historicalTexts)
	if account.historyDiagnostics != page.historyDiagnostics {
		t.Fatal("chat replaced account status", account.historyDiagnostics)
	}
	now = now.Add(16 * time.Second)
	peer.err = nil
	got = historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts)
	if got.historyDiagnostics != (historyDiagnostics{"chat", "acknowledged"}) || got.State != "pending" {
		t.Fatal(got)
	}
	chat.historyStatus = false
	old := historyCall(t, d, "grant", "whatsapp_read_history", chat)
	data, err := json.Marshal(old)
	if err != nil || strings.Contains(string(data), "request_scope") || strings.Contains(string(data), "send_status") {
		t.Fatal("legacy result shape changed", string(data), err)
	}
	chat.historyStatus = true
	d.forgetHistoryChat(group)
	masked := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts)
	if masked.historyDiagnostics != (historyDiagnostics{"none", "not_sent"}) {
		t.Fatal(masked)
	}
	// In another authorization an account-level request can be chosen when
	// the caller lacks access to the recent message that would anchor a chat.
	chat.shareReadIDs = false
	fresh := historyCall(t, d, "other", "whatsapp_read_history", chat).(historicalTexts)
	if fresh.historyDiagnostics != (historyDiagnostics{"account", "acknowledged"}) {
		t.Fatal(fresh)
	}
}

type waitingHistoryPeer struct {
	*fixtureHistoryPeer
	entered, release chan struct{}
}

func (p *waitingHistoryPeer) SendMessage(ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	close(p.entered)
	select {
	case <-p.release:
	case <-ctx.Done():
		return whatsmeow.SendResponse{}, ctx.Err()
	}
	return p.fixtureHistoryPeer.SendMessage(ctx, to, msg, extra...)
}

func TestHistoryDiagnosticsTrackSendBoundary(t *testing.T) {
	d, peer := historyFixture(t)
	block := &waitingHistoryPeer{peer, make(chan struct{}), make(chan struct{})}
	d.historical.peer = block
	in := opInput{Limit: 25, historyStatus: true}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := d.executeHistory(ctx, "grant", "whatsapp_list_history_chats", in)
		done <- err
	}()
	select {
	case <-block.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach send")
	}
	poll := historyCall(t, d, "grant", "whatsapp_list_history_chats", in).(historicalThreads)
	if poll.historyDiagnostics != (historyDiagnostics{"account", "sending"}) {
		t.Fatal(poll)
	}
	close(block.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	donePage := historyCall(t, d, "grant", "whatsapp_list_history_chats", in).(historicalThreads)
	if donePage.SendStatus != "acknowledged" {
		t.Fatal(donePage)
	}
	d.historical.peer = nil
	failed := historyCall(t, d, "other", "whatsapp_list_history_chats", in).(historicalThreads)
	if failed.historyDiagnostics != (historyDiagnostics{"account", "not_sent"}) || failed.State != "failed" {
		t.Fatal(failed)
	}
}

func TestHistoryStatusHeaderRestrictedToTextHistory(t *testing.T) {
	handler := handler(&manager{}, "internal")
	for _, tc := range []struct {
		op, body string
		values   []string
		status   int
	}{
		{"whatsapp_list_history_chats", "{}", []string{"1"}, 404},
		{"whatsapp_read_history", `{"conversation_id":"sample"}`, []string{"1"}, 404},
		{"whatsapp_search_history", `{"query":"sample"}`, []string{"1"}, 404},
		{"whatsapp_list_history_chats", "{}", []string{"1", "1"}, 403},
		{"whatsapp_list_history_chats", "{}", []string{"0"}, 403},
		{"whatsapp_request_older_history", `{"conversation_id":"sample"}`, []string{"1"}, 403},
		{"whatsapp_list_history_chats", `{"historyStatus":true}`, nil, 400},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/connections/unknown/operations/"+tc.op, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer internal")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MCPicnic-Owner", "fixture")
		req.Header.Set("X-MCPicnic-Grant", "fixture")
		for _, v := range tc.values {
			req.Header.Add("X-MCPicnic-History-Status", v)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Fatalf("%s: got %d, want %d", tc.op, w.Code, tc.status)
		}
	}
}

func TestHistoryDiagnosticsRespectCapacityAndSessionExpiration(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	group := types.NewJID("12345", types.GroupServer)
	addAnchorText(t, d, group, "native", now.Add(-time.Hour), false)
	in := opInput{Limit: 25, Conversation: d.archive.threadID(group.String()), historyStatus: true, shareReadIDs: true}
	s, _, err := d.historySessionLocked("grant", now)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		s.older[string(rune('a'+i))] = &olderRequest{state: "pending"}
	}
	res := historyCall(t, d, "grant", "whatsapp_read_history", in).(historicalTexts)
	if res.historyDiagnostics != (historyDiagnostics{"none", "not_sent"}) || peer.ids != 0 {
		t.Fatal(res)
	}
	list := opInput{Limit: 25, historyStatus: true}
	historyCall(t, d, "grant", "whatsapp_list_history_chats", list)
	res = historyCall(t, d, "grant", "whatsapp_read_history", in).(historicalTexts)
	if res.historyDiagnostics != (historyDiagnostics{"account", "acknowledged"}) || peer.ids != 1 {
		t.Fatal(res)
	}
	now = now.Add(historyCacheLifetime + time.Second)
	peer.err = errors.New("new session did not confirm send")
	res = historyCall(t, d, "grant", "whatsapp_read_history", in).(historicalTexts)
	if res.historyDiagnostics != (historyDiagnostics{"chat", "unconfirmed"}) || peer.ids != 2 {
		t.Fatal(res)
	}
}

func TestOperatorProbeIsOneChatRequestWithObservationOnlyPolls(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	group := types.NewJID("123", types.GroupServer)
	other := types.NewJID("456", types.GroupServer)
	probe := func(grant string, chat types.JID, mode string) historyProbeResult {
		in := opInput{Conversation: d.archive.threadID(chat.String()), Limit: 1, shareReadIDs: true, historyStatus: true, historyProbe: mode}
		return historyCall(t, d, grant, "whatsapp_read_history", in).(historyProbeResult)
	}
	empty := historyProbeResult{historyDiagnostics: historyDiagnostics{"none", "not_sent"}, State: "not_requested"}
	if got := probe("unused", group, "poll"); got != empty || len(d.historical.sessions) != 0 {
		t.Fatal("poll created session", got)
	}
	if got := probe("missing", group, "start"); got != empty || peer.ids != 0 {
		t.Fatal("unanchored probe dispatched", got)
	}
	d.historical.mu.Lock()
	d.beginPairOffersLocked(now.Add(historyCacheLifetime), false)
	d.historical.pairOffers.byID["dummy"] = &waE2E.HistorySyncNotification{}
	d.historical.mu.Unlock()
	addAnchorText(t, d, group, "secret-anchor", now.Add(-time.Hour), false)
	got := probe("operator", group, "start")
	if got.RequestScope != "chat" || got.SendStatus != "acknowledged" || got.State != "pending" || peer.ids != 1 {
		t.Fatal(got, peer.ids)
	}
	if peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest().GetChatJID() != group.String() {
		t.Fatal("sent aggregate query")
	}
	if len(d.historical.sessions["operator"].pairOpened) != 0 {
		t.Fatal("pairing reference consumed")
	}
	for _, step := range []time.Duration{historyResponseWindow + time.Second, 30 * time.Second} {
		now = now.Add(step)
		for _, mode := range []string{"poll", "start"} {
			if p := probe("operator", group, mode); p.State != "timed_out" || p.SendStatus != "acknowledged" || peer.ids != 1 {
				t.Fatal("unexpected retry", p, peer.ids)
			}
		}
	}
	when := now.Add(-24 * time.Hour)
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: new(group.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(group.String(), "msg1", "private content", when), historyWebMessage(group.String(), "msg2", "more private content", when)}},
		{ID: new(other.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(other.String(), "other", "wrong group", when)}},
	}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "response", snapshot))
	got = probe("operator", group, "poll")
	data, err := json.Marshal(got)
	if err != nil || string(data) != `{"request_scope":"chat","send_status":"acknowledged","sync_state":"received","count":2}` {
		t.Fatal("unexpected operator response", string(data), err)
	}
	if p := probe("operator", other, "poll"); p != empty {
		t.Fatal("other chat", p)
	}
	if p := probe("other-grant", group, "poll"); p != empty {
		t.Fatal("other grant", p)
	}
	now = now.Add(historyCacheLifetime)
	if p := probe("operator", group, "poll"); p != empty || peer.ids != 1 {
		t.Fatal("expired poll", p, peer.ids)
	}
}

func TestOperatorProbeRequiresInternalHeadersAndSingleChat(t *testing.T) {
	h := handler(&manager{}, "internal")
	for _, tc := range []struct {
		op, body, read, status string
		probe                  []string
		expected               int
	}{
		{"whatsapp_read_history", `{"conversation_id":"sample"}`, "1", "1", []string{"start"}, 404},
		{"whatsapp_read_history", `{"conversation_id":"sample"}`, "1", "1", []string{"poll"}, 404},
		{"whatsapp_read_history", `{"conversation_id":"sample","cursor":"next"}`, "1", "1", []string{"poll"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"sample"}`, "", "1", []string{"start"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"sample"}`, "1", "", []string{"start"}, 403},
		{"whatsapp_list_history_chats", `{}`, "1", "1", []string{"start"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"sample"}`, "1", "1", []string{"again"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"sample"}`, "1", "1", []string{"start", "poll"}, 403},
		{"whatsapp_read_history", `{}`, "1", "1", []string{"start"}, 403},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/connections/unknown/operations/"+tc.op, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer internal")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MCPicnic-Owner", "test")
		req.Header.Set("X-MCPicnic-Grant", "test")
		if tc.read != "" {
			req.Header.Set("X-MCPicnic-Message-Read", tc.read)
		}
		if tc.status != "" {
			req.Header.Set("X-MCPicnic-History-Status", tc.status)
		}
		for _, v := range tc.probe {
			req.Header.Add("X-MCPicnic-History-Probe", v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.expected {
			t.Fatalf("%s got %d, want %d", tc.op, w.Code, tc.expected)
		}
	}
}

// When the phone answers under the chat's other address, the chat request
// still describes this read instead of an earlier account request.
func TestChatOnlyReadReportsChatRequestUnderOtherAddress(t *testing.T) {
	d, _ := historyFixture(t)
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	pn, lid := types.NewJID("777", types.DefaultUserServer), types.NewJID("888", types.HiddenUserServer)
	addAnchorText(t, d, pn, "native-key", now.Add(-time.Hour), false)
	historyCall(t, d, "grant", "whatsapp_list_history_chats", opInput{Limit: 25, historyStatus: true})
	chat := opInput{Limit: 25, Conversation: d.archive.threadID(pn.String()), ChatOnly: true, historyStatus: true, shareReadIDs: true}
	first := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts)
	if first.historyDiagnostics.RequestScope != "chat" {
		t.Fatal(first.historyDiagnostics)
	}
	// The account snapshot keys the chat by its LID and names its PN.
	web := historyWebMessage(lid.String(), "other", "fixture", now.Add(-2*time.Hour))
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: new(lid.String()), PnJID: new(pn.String()), Messages: []*waHistorySync.HistorySyncMsg{web}}}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "account", blob))
	got := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts)
	if got.historyDiagnostics.RequestScope != "chat" {
		t.Fatal(got.historyDiagnostics, got.State, got.AnchorStatus)
	}
}
