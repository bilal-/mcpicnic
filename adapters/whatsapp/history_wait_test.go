package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

type waitReadResult struct {
	page historicalTexts
	err  error
}

func waitingChatRead(ctx context.Context, d *whatsappDevice, in opInput) <-chan waitReadResult {
	done := make(chan waitReadResult, 1)
	go func() {
		result, err := d.executeHistory(ctx, "reader", "whatsapp_read_history", in)
		page, _ := result.(historicalTexts)
		done <- waitReadResult{page, err}
	}()
	return done
}

func awaitRegisteredReader(t *testing.T, d *whatsappDevice) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d.historical.mu.Lock()
		s := d.historical.sessions["reader"]
		registered := s != nil && s.readers != nil
		d.historical.mu.Unlock()
		if registered {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("read did not start waiting")
}

func TestHistoryReadWaitReturnsMessagesFromMatchingDelayedReply(t *testing.T) {
	d, peer := historyFixture(t)
	group := types.NewJID("11112", types.GroupServer)
	other := types.NewJID("22223", types.GroupServer)
	at := time.Now().UTC().Truncate(time.Second)
	addAnchorText(t, d, group, "new", at, false)
	read := opInput{Conversation: d.archive.threadID(group.String()), shareReadIDs: true, historyWait: 2 * time.Second, Limit: 3}
	waiter := waitingChatRead(t.Context(), d, read)
	awaitRegisteredReader(t, d)

	// A different grant receives a reply for the same group. The waiting
	// request must stay pending without consuming that grant's messages.
	mirror := read
	mirror.historyWait = 0
	historyCall(t, d, "other", "whatsapp_read_history", mirror)
	reply := func(request, event string, rows ...string) {
		t.Helper()
		c := &waHistorySync.Conversation{ID: new(group.String())}
		for i, row := range rows {
			c.Messages = append(c.Messages, historyWebMessage(group.String(), row, row, at.Add(-time.Duration(i+1)*time.Minute)))
		}
		snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
			c, {ID: new(other.String()), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(other.String(), "foreign", "foreign", at)}},
		}}
		d.observeHistory(t.Context(), historyNotification(t, d, request, event, snapshot))
	}
	reply("peer-2", "other-reply", "other-only")
	select {
	case <-waiter:
		t.Fatal("different grant satisfied pending read")
	default:
	}
	reply("peer-1", "matched", "previous one", "previous two", "previous three", "previous four")
	got := <-waiter
	if got.err != nil || got.page.State != "received" || len(got.page.Messages) != 3 || got.page.Cursor == "" {
		t.Fatalf("unexpected page %+v, err %v", got.page, got.err)
	}
	for i, text := range []string{"previous one", "previous two", "previous three"} {
		if got.page.Messages[i].Text != text || got.page.Messages[i].Conversation != read.Conversation {
			t.Fatalf("wrong ordered row %d: %+v", i, got.page.Messages[i])
		}
	}
	if peer.ids != 2 {
		t.Fatal("duplicate requests", peer.ids)
	}
}

func TestHistoryReadWaitEndsWithoutNewRequest(t *testing.T) {
	for _, kind := range []string{"timeout", "cancel", "expire", "disconnect", "clear"} {
		t.Run(kind, func(t *testing.T) {
			d, peer := historyFixture(t)
			j := types.NewJID("12346", types.GroupServer)
			addAnchorText(t, d, j, "new", time.Now(), false)
			in := opInput{Conversation: d.archive.threadID(j.String()), shareReadIDs: true, historyWait: 2 * time.Second, Limit: 3}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if kind == "timeout" {
				in.historyWait = 150 * time.Millisecond
			}
			done := waitingChatRead(ctx, d, in)
			awaitRegisteredReader(t, d)
			switch kind {
			case "cancel":
				cancel()
			case "expire":
				d.historical.mu.Lock()
				d.expireHistoryLocked("reader", d.historical.sessions["reader"], "test")
				d.historical.mu.Unlock()
			case "disconnect":
				d.clearHistory()
			case "clear":
				d.forgetHistoryChat(j)
			}
			select {
			case result := <-done:
				if kind == "timeout" {
					if result.err != nil || result.page.State != "pending" || len(result.page.Messages) != 0 {
						t.Fatalf("timeout: %+v", result)
					}
				} else if result.err == nil {
					t.Fatal("invalidated read returned a page", result)
				}
			case <-time.After(time.Second):
				t.Fatal("waiter did not stop promptly")
			}
			if peer.ids != 1 {
				t.Fatal("unexpected send count", peer.ids)
			}
		})
	}
}

func TestHistoryReadWaitDoesNotDelayAccountFallbackOrProbe(t *testing.T) {
	d, peer := historyFixture(t)
	j := types.NewJID("11119", types.GroupServer)
	in := opInput{Conversation: d.archive.threadID(j.String()), historyStatus: true, historyWait: 3 * time.Second, Limit: 3}
	started := time.Now()
	page := historyCall(t, d, "reader", "whatsapp_read_history", in).(historicalTexts)
	if page.RequestScope != "account" || page.State != "pending" || time.Since(started) > time.Second {
		t.Fatal("account fallback waited or returned wrong state", page)
	}
	addAnchorText(t, d, j, "new", time.Now(), false)
	in.historyProbe = "start"
	in.shareReadIDs = true
	started = time.Now()
	probe := historyCall(t, d, "probe", "whatsapp_read_history", in).(historyProbeResult)
	if probe.State != "pending" || probe.RequestScope != "chat" || time.Since(started) > time.Second || peer.ids != 2 {
		t.Fatal("count-only probe waited or returned unexpected state", probe, peer.ids)
	}
}

func TestHistoryWaitHeaderOnlyAcceptedOnThreadRead(t *testing.T) {
	h := handler(&manager{}, "internal")
	for _, tc := range []struct {
		op, body string
		values   []string
		status   int
	}{
		{"whatsapp_read_history", `{"conversation_id":"chat"}`, []string{"1"}, 404},
		{"whatsapp_read_history", `{"conversation_id":"chat"}`, []string{"1", "1"}, 403},
		{"whatsapp_read_history", `{"conversation_id":"chat"}`, []string{"2"}, 403},
		{"whatsapp_list_history_chats", "{}", []string{"1"}, 403},
	} {
		req := httptest.NewRequest("POST", "/v1/connections/missing/operations/"+tc.op, strings.NewReader(tc.body))
		req.Header.Set("X-MCPicnic-Owner", "owner")
		req.Header.Set("X-MCPicnic-Grant", "grant")
		req.Header.Set("Authorization", "Bearer internal")
		req.Header.Set("Content-Type", "application/json")
		for _, v := range tc.values {
			req.Header.Add("X-MCPicnic-History-Wait", v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s: got %d want %d", tc.op, rec.Code, tc.status)
		}
	}
}
