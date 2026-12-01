package main

import (
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestPhonePollDiagnosticIsExplicitExactScopedAndTemporary(t *testing.T) {
	d, peers := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	get := func(grant string, start bool) (*phonePollTest, []actionItem) {
		t.Helper()
		handle := dirPage(t, d, "whatsapp_list_contacts", grant, opInput{Limit: 20}).Items[0].ID
		in := opInput{Conversation: handle, directoryCap: "whatsapp.contacts_read", Limit: 10}
		in.StartPollTest = start
		got, err := d.execute(ctx, grant, "whatsapp_list_message_items", in)
		if err != nil {
			t.Fatal(err)
		}
		page := got.(map[string]any)
		test, _ := page["poll_test"].(*phonePollTest)
		return test, page["items"].([]actionItem)
	}
	if test, _ := get("reader", false); test != nil {
		t.Fatal("ordinary list started a test")
	}
	target, _ := get("reader", true)
	other, _ := get("other", true)
	if target == nil || other == nil || target.Title == other.Title || target.State != "awaiting" || !target.ExpiresAt.Equal(now.Add(pollTestTTL)) {
		t.Fatal("missing independent test fixture")
	}
	event := func(test *phonePollTest) *events.Message {
		poll := &waE2E.PollCreationMessage{Name: new(test.Title), Options: []*waE2E.PollCreationMessage_Option{
			{OptionName: new(test.Options[0])}, {OptionName: new(test.Options[1])}}}
		body := &waE2E.Message{PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{PollCreationMessageV3: poll}}}
		raw := &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{DestinationJID: new(peers.lid.String()), Message: body}}
		return (&events.Message{RawMessage: raw, Info: types.MessageInfo{MessageSource: types.MessageSource{
			Chat: peers.lid, Sender: d.self.Load().jid, IsFromMe: true}, ID: "sample", Timestamp: now}}).UnwrapRaw()
	}
	for _, mutate := range []func(*events.Message){
		func(e *events.Message) { e.Info.IsFromMe = false },
		func(e *events.Message) { e.Info.Sender.Device = 3 },
		func(e *events.Message) { e.SourceWebMsg = &waWeb.WebMessageInfo{} },
		func(e *events.Message) { e.Info.Chat = types.NewJID("333", types.DefaultUserServer) },
		func(e *events.Message) { e.Info.Sender = types.NewJID("333", types.DefaultUserServer) },
		func(e *events.Message) {
			e.RawMessage.GetDeviceSentMessage().DestinationJID = new("333@s.whatsapp.net")
		},
		func(e *events.Message) { e.IsViewOnce = true },
		func(e *events.Message) { e.IsEphemeral = true },
		func(e *events.Message) { e.IsSpoiler = true },
		func(e *events.Message) { pollOf(e.Message).Name = new("Other question") },
		func(e *events.Message) { slices.Reverse(pollOf(e.Message).Options) },
		func(e *events.Message) { e.Message.GetPollCreationMessageV4().GetMessage().Conversation = new("mixed") },
		func(e *events.Message) {
			e.RawMessage.MessageContextInfo = &waE2E.MessageContextInfo{LimitSharing: &waCommon.LimitSharing{}}
		},
		func(e *events.Message) {
			e.Message.MessageContextInfo = &waE2E.MessageContextInfo{MessageAddOnDurationInSecs: new(uint32(5))}
		},
		func(e *events.Message) {
			pollOf(e.Message).ContextInfo = &waE2E.ContextInfo{Expiration: new(uint32(60))}
		},
		func(e *events.Message) {
			pollOf(e.Message).ContextInfo = &waE2E.ContextInfo{QuotedMessage: &waE2E.Message{}}
		},
	} {
		e := event(target)
		mutate(e)
		d.checkExcludedPollTest(ctx, d.chatJID(e.Info.Chat), e)
		if got, _ := get("reader", false); got.State != "awaiting" {
			t.Fatalf("unrelated or protected input reported %s", got.State)
		}
	}
	d.observeActionEvent(ctx, event(target))
	if got, items := get("reader", false); got.State != "excluded_unknown_timer" || len(items) != 0 {
		t.Fatalf("test result %q with %d retained items", got.State, len(items))
	}
	if got, _ := get("other", false); got.State != "awaiting" {
		t.Fatal("outcome crossed grants")
	}
	now = now.Add(time.Second)
	if got, _ := get("reader", true); got.Title != target.Title || !got.ExpiresAt.Equal(target.ExpiresAt) || got.State != "excluded_unknown_timer" {
		t.Fatal("read restarted or extended live test")
	}
	if err := d.rememberChatTimer(ctx, peers.pn, 0, now); err != nil {
		t.Fatal(err)
	}
	d.observeActionEvent(ctx, event(target))
	if got, _ := get("reader", false); got.State != "excluded_unknown_timer" {
		t.Fatal("a replay changed the one-shot outcome")
	}
	now = target.ExpiresAt
	if got, _ := get("reader", false); got != nil {
		t.Fatal("test survived hard expiry")
	}
	next, _ := get("reader", true)
	if next.Title == target.Title {
		t.Fatal("old test title reused")
	}
	if err := d.rememberChatTimer(ctx, peers.pn, 86400, now); err != nil {
		t.Fatal(err)
	}
	d.observeActionEvent(ctx, event(next))
	if got, _ := get("reader", false); got.State != "awaiting" {
		t.Fatal("positive timer exposed test")
	}
	now = now.Add(time.Second)
	if err := d.rememberChatTimer(ctx, peers.pn, 0, now); err != nil {
		t.Fatal(err)
	}
	fresh := event(next)
	fresh.Info.ID = "next-sample"
	d.observeActionEvent(ctx, fresh)
	if got, items := get("reader", false); got.State != "captured" || !slices.ContainsFunc(items, func(item actionItem) bool { return item.Text == next.Title }) {
		t.Fatalf("eligible test state=%s items=%d", got.State, len(items))
	}
	d.resetMessageActions()
	if got, _ := get("reader", false); got != nil {
		t.Fatal("diagnostic survived watch reset")
	}
}
