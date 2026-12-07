package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func testArchive(t *testing.T) *archive {
	t.Helper()
	a, err := openArchive(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.Close() })
	return a
}
func putTest(t *testing.T, a *archive, jid, id, body string, at time.Time) {
	t.Helper()
	if err := a.put(t.Context(), jid, id, "A name", "Sender", body, at, false); err != nil {
		t.Fatal(err)
	}
}
func pageTest(t *testing.T, a *archive, grant, op string, in opInput) messagePage {
	t.Helper()
	r, err := a.read(t.Context(), "self", grant, op, in)
	if err != nil {
		t.Fatal(err)
	}
	return r.(messagePage)
}

func TestArchivePagingAndIsolation(t *testing.T) {
	a, b := testArchive(t), testArchive(t)
	now := time.Now()
	putTest(t, a, "chat", "0", "before activation", now)
	in := opInput{Limit: 1}
	r, err := a.read(t.Context(), "self", "g", "list_threads", in)
	if err != nil {
		t.Fatal(err)
	}
	first := r.(threadPage)
	if len(first.Threads) != 1 || first.Threads[0] != (thread{ID: a.threadID("self"), Label: "Message yourself"}) || first.Cursor != "" || first.Coverage != "partial" {
		t.Fatalf("unexpected self page: %+v", first)
	}
	for _, id := range []string{"1", "2", "3"} {
		putTest(t, a, "chat", id, "needle", now)
	} // tie timestamps
	putTest(t, a, "chat2", "4", "later", now.Add(time.Second))
	r, err = a.read(t.Context(), "self", "g", "list_threads", in)
	if err != nil {
		t.Fatal(err)
	}
	first = r.(threadPage)
	if first.Cursor == "" || len(first.Threads) != 1 {
		t.Fatal("self page did not paginate")
	}
	in.Cursor = first.Cursor
	r, err = a.read(t.Context(), "self", "g", "list_threads", in)
	if err != nil {
		t.Fatal(err)
	}
	second := r.(threadPage)
	if len(second.Threads) != 1 || second.Threads[0].ID == first.Threads[0].ID || second.Cursor == "" {
		t.Fatal("thread pagination skipped or repeated a page")
	}
	if _, err = a.read(t.Context(), "self", "another-grant", "list_threads", in); err != invalidCursor {
		t.Fatal("list cursor replayed under another grant")
	}
	s := opInput{Query: "NEEDLE", Limit: 1}
	p := pageTest(t, a, "g", "search_messages", s)
	if len(p.Messages) != 1 || p.Cursor == "" {
		t.Fatal("search did not paginate")
	}
	seen := map[string]bool{}
	for {
		if len(p.Messages) != 1 || seen[p.Messages[0].ID] {
			t.Fatal("duplicate or missing search result")
		}
		seen[p.Messages[0].ID] = true
		if p.Cursor == "" {
			break
		}
		s.Cursor = p.Cursor
		p = pageTest(t, a, "g", "search_messages", s)
	}
	if len(seen) != 3 {
		t.Fatal("incomplete search results")
	}
	s.Query = "another"
	if _, err = a.read(t.Context(), "self", "g", "search_messages", s); err != invalidCursor {
		t.Fatal("cursor accepted different query")
	}
	s.Query = "NEEDLE"
	if _, err = b.read(t.Context(), "self", "g", "search_messages", s); err != invalidCursor {
		t.Fatal("cursor crossed connections")
	}
	in = opInput{Limit: 100, Conversation: a.threadID("chat")}
	p = pageTest(t, a, "g", "read_thread", in)
	if len(p.Messages) != 3 || p.Messages[0].ID >= p.Messages[1].ID || p.Messages[1].ID >= p.Messages[2].ID {
		t.Fatal("thread order, dedup or activation boundary incorrect")
	}
	if _, err = b.read(t.Context(), "self", "g", "read_thread", in); err != missing {
		t.Fatal("foreign conversation was accepted")
	}
	if a.threadID("chat") == b.threadID("chat") {
		t.Fatal("two accounts expose same thread ID")
	}
}

func TestSendDedupAcrossRetriesAndRestart(t *testing.T) {
	dir := t.TempDir()
	a, err := openArchive(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	dispatch := func(ctx context.Context, jid, body string) (string, error) {
		calls.Add(1)
		close(start)
		<-release
		return "provider-id", nil
	}
	in := opInput{Conversation: a.threadID("self"), Text: "synthetic", Key: "key"}
	done := make(chan error, 1)
	go func() { _, err := a.send(t.Context(), "self", "g", in, true, dispatch); done <- err }()
	<-start
	if _, err = a.send(t.Context(), "self", "g", in, true, dispatch); err != uncertain {
		t.Fatal("in-flight retry did not report uncertainty")
	}
	changed := in
	changed.Text = "different"
	if _, err = a.send(t.Context(), "self", "g", changed, true, dispatch); err != conflicting {
		t.Fatal("changed send content reused pending key")
	}
	close(release)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	a.db.Close()
	a, err = openArchive(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	r, err := a.send(t.Context(), "self", "g", in, false, dispatch)
	if err != nil || r.(sent).ID != a.messageID("self", "provider-id") || calls.Load() != 1 {
		t.Fatal("acknowledgment missing after restart")
	}
	changed = in
	changed.Key = "unknown"
	never := func(context.Context, string, string) (string, error) {
		calls.Add(1)
		return "", context.DeadlineExceeded
	}
	if _, err = a.send(t.Context(), "self", "g", changed, true, never); err != uncertain {
		t.Fatal("timeout was not ambiguous")
	}
	if _, err = a.send(t.Context(), "self", "g", changed, true, never); err != uncertain || calls.Load() != 2 {
		t.Fatal("retried an ambiguous send")
	}
	other := in
	other.Conversation = testArchive(t).threadID("self")
	if _, err = a.send(t.Context(), "self", "another", other, true, never); err != missing || calls.Load() != 2 {
		t.Fatal("cross-account send dispatched")
	}
	if _, err = a.send(t.Context(), "self", "another", in, true, never); err != uncertain || calls.Load() != 3 {
		t.Fatal("different grants shared an idempotency scope")
	}
}

func TestRetentionAndProtectedEvents(t *testing.T) {
	a := testArchive(t)
	now := time.Now()
	a.now = func() time.Time { return now }
	ctx := t.Context()
	if err := a.activate(ctx); err != nil {
		t.Fatal(err)
	}
	jid := types.NewJID("1234", types.DefaultUserServer)
	d := &whatsappDevice{archive: a}
	ev := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: jid}, ID: "1", Timestamp: now}, Message: &waE2E.Message{Conversation: proto.String("visible")}}
	d.indexEvent(ctx, ev)
	ev.Info.ID = "2"
	ev.IsViewOnce = true
	d.indexEvent(ctx, ev)
	ev.IsViewOnce = false
	ev.IsEphemeral = true
	d.indexEvent(ctx, ev)
	ev.IsEphemeral = false
	ev.Message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("hidden"), ContextInfo: &waE2E.ContextInfo{Expiration: proto.Uint32(30)}}}
	d.indexEvent(ctx, ev)
	found := pageTest(t, a, "g", "search_messages", opInput{Query: "visible", Limit: 10})
	if len(found.Messages) != 1 {
		t.Fatal("unexpected view-once or ephemeral message in index")
	}
	if len(pageTest(t, a, "g", "search_messages", opInput{Query: "hidden", Limit: 10}).Messages) != 0 {
		t.Fatal("indexed disappearing extended text")
	}
	ev.Info.ID = "1"
	ev.IsEdit = true
	d.indexEvent(ctx, ev)
	if len(pageTest(t, a, "g", "search_messages", opInput{Query: "visible", Limit: 10}).Messages) != 0 {
		t.Fatal("kept superseded message")
	}
	for i := 0; i < historyCount+2; i++ {
		putTest(t, a, "a", fmt.Sprint(i), "bounded", now)
	}
	var count int
	if err := a.db.QueryRow("SELECT count(*) FROM messages").Scan(&count); err != nil || count != historyCount {
		t.Fatal("index exceeded its cap", count, err)
	}
	now = now.Add(historyAge + time.Second)
	if len(pageTest(t, a, "g", "search_messages", opInput{Query: "bounded", Limit: 1}).Messages) != 0 {
		t.Fatal("expired content remained readable")
	}
	if err := a.prune(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow("SELECT count(*) FROM messages").Scan(&count); err != nil || count != 0 {
		t.Fatal("expired content remained stored")
	}
}
func TestOperationRequiresGrantAndOwnedAccount(t *testing.T) {
	f := startFixture(t, filepath.Join(t.TempDir(), "state"))
	defer f.close()
	p := scan(t, f, "one", "Inbox")
	h := handler(f.manager, "secret")
	for _, tt := range []struct {
		owner, grant, body string
		status             int
	}{
		{"one", "", "{}", 403}, {"other", "grant", "{}", 404}, {"one", "grant", `{"limit":0}`, 400}, {"one", "grant", `{"limit":3,"limit":2}`, 400}, {"one", "grant", `{"limit":null}`, 400}, {"one", "grant", `{"connection_id":"another"}`, 400},
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/connections/"+p.Connection+"/operations/list_threads", strings.NewReader(tt.body))
		r.Header.Set("Authorization", "Bearer secret")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-MCPicnic-Owner", tt.owner)
		r.Header.Set("X-MCPicnic-Grant", tt.grant)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.status {
			t.Errorf("expected %d, got %d", tt.status, w.Code)
		}
	}
}

func TestSendOnlyDoesNotActivateIndex(t *testing.T) {
	a := testArchive(t)
	in := opInput{Conversation: a.threadID("self"), Text: "private synthetic text", Key: "send-only"}
	ok := func(context.Context, string, string) (string, error) { return "first", nil }
	if _, err := a.send(t.Context(), "self", "write", in, true, ok); err != nil {
		t.Fatal(err)
	}
	p := pageTest(t, a, "read", "search_messages", opInput{Query: "synthetic", Limit: 10})
	if len(p.Messages) != 0 {
		t.Fatal("send-only operation activated history")
	}
	in.Key = "after-read"
	var calls int
	ok = func(context.Context, string, string) (string, error) { calls++; return "second", nil }
	for range 2 {
		if _, err := a.send(t.Context(), "self", "write", in, true, ok); err != nil {
			t.Fatal(err)
		}
	}
	p = pageTest(t, a, "read", "read_thread", opInput{Conversation: in.Conversation, Limit: 10})
	if calls != 1 || len(p.Messages) != 1 || p.Messages[0].ID != a.messageID("self", "second") || p.Messages[0].Text != in.Text {
		t.Fatal("acknowledged send not reflected exactly once in active inbox")
	}
	now := a.now().Add(dedupAge + time.Second)
	a.now = func() time.Time { return now }
	if err := a.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := a.db.QueryRow("SELECT COUNT(*) FROM sends").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("expired send records retained")
	}
}
