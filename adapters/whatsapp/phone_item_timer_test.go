package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// A zero duration on the primary phone's actual item is useful without a
// chat-setting timestamp, but cannot attest the chat setting for a later item.
func TestExplicitPhoneItemExpirationWithoutChatTimer(t *testing.T) {
	d, p := directoryFixture(t)
	ctx := t.Context()
	self := d.self.Load().jid
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	event := func(id string, body *waE2E.Message) *events.Message {
		raw := &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{DestinationJID: new(p.lid.String()), Message: body}}
		e := (&events.Message{Info: types.MessageInfo{ID: id, Timestamp: now, MessageSource: types.MessageSource{Sender: self, Chat: self, IsFromMe: true}}, RawMessage: raw}).UnwrapRaw()
		return d.routeDeviceSentMessage(e)
	}
	newPoll := func() *events.Message {
		poll := &waE2E.PollCreationMessage{Name: new("Pick a time"), Options: []*waE2E.PollCreationMessage_Option{{OptionName: new("Morning")}, {OptionName: new("Evening")}}, ContextInfo: &waE2E.ContextInfo{Expiration: new(uint32(0))}}
		return event("undated-poll", &waE2E.Message{PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{PollCreationMessageV3: poll}}})
	}

	t.Cleanup(d.resetMessageActions)
	handle := dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Limit: 20}).Items[0].ID
	in := opInput{Conversation: handle, directoryCap: "whatsapp.contacts_read", Limit: 10}
	items := func() []actionItem {
		t.Helper()
		out, err := d.execute(ctx, "reader", "whatsapp_list_message_items", in)
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)["items"].([]actionItem)
	}
	_ = items()
	now = now.Add(time.Second)
	e := newPoll()
	d.observeActionEvent(ctx, e)
	if rows := items(); len(rows) != 1 || rows[0].Kind != "poll" || rows[0].Text != "Pick a time" {
		t.Fatalf("expected the one explicit poll, got %+v", rows)
	}
	if err := d.archive.activate(ctx); err != nil {
		t.Fatal(err)
	}
	txt := event("undated-text", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: new("ordinary text"), ContextInfo: &waE2E.ContextInfo{Expiration: new(uint32(0))}}})
	d.indexEvent(ctx, txt)
	if texts, err := d.archive.read(ctx, self.String(), "reader", "search_messages", opInput{Query: "ordinary text", Limit: 10}); err != nil || len(texts.(messagePage).Messages) != 1 {
		t.Fatalf("explicit text missing: %+v, %v", texts, err)
	}
	if _, known, err := d.directChatTimer(ctx, p.pn); err != nil || known {
		t.Fatalf("item was promoted to a chat setting, known=%v err=%v", known, err)
	}
	for name, mutate := range map[string]func(*events.Message){
		"absent":            func(e *events.Message) { pollOf(e.Message).ContextInfo = nil },
		"empty-context":     func(e *events.Message) { pollOf(e.Message).ContextInfo.Expiration = nil },
		"active":            func(e *events.Message) { pollOf(e.Message).ContextInfo.Expiration = new(uint32(86400)) },
		"after-read":        func(e *events.Message) { pollOf(e.Message).ContextInfo.AfterReadDuration = new(uint32(30)) },
		"ephemeral-key":     func(e *events.Message) { pollOf(e.Message).ContextInfo.EphemeralSharedSecret = []byte{1} },
		"forwarded":         func(e *events.Message) { pollOf(e.Message).ContextInfo.IsForwarded = new(true) },
		"mixed":             func(e *events.Message) { e.Message.PollCreationMessageV4.Message.Conversation = new("unrelated text") },
		"not-primary":       func(e *events.Message) { e.Info.Sender.Device = 3 },
		"spoiler":           func(e *events.Message) { e.IsSpoiler = true },
		"foreign-sender":    func(e *events.Message) { e.Info.Sender = p.pn },
		"history":           func(e *events.Message) { e.SourceWebMsg = &waWeb.WebMessageInfo{} },
		"wrong-destination": func(e *events.Message) { e.Info.Chat = types.NewJID("3199", types.DefaultUserServer) },
		"missing-copy":      func(e *events.Message) { e.RawMessage = nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newPoll()
			mutate(e)
			if !d.skipUncertainOutgoing(ctx, e) {
				t.Fatal("accepted unsupported item")
			}
		})
	}
	if err := d.rememberChatTimer(ctx, p.pn, 86400, now); err != nil {
		t.Fatal(err)
	}
	if !d.skipUncertainOutgoing(ctx, newPoll()) {
		t.Fatal("item overrode an active chat timer")
	}
}

func TestLiveAfterReadTimerSupersedesCachedOff(t *testing.T) {
	for _, kind := range []waE2E.ProtocolMessage_Type{waE2E.ProtocolMessage_EPHEMERAL_SETTING, waE2E.ProtocolMessage_EPHEMERAL_SYNC_RESPONSE} {
		t.Run(kind.String(), func(t *testing.T) {
			d, p := directoryFixture(t)
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			d.archive.now = func() time.Time { return now }
			if err := d.rememberChatTimer(ctx, p.pn, 0, now.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			e := &events.Message{Info: types.MessageInfo{Timestamp: now, MessageSource: types.MessageSource{Chat: p.lid, Sender: d.self.Load().jid, IsFromMe: true}}, Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
				Type: kind.Enum(), EphemeralExpiration: new(uint32(0)), EphemeralSettingTimestamp: new(now.Unix()), AfterReadDuration: new(uint32(30)),
			}}}
			d.observeLiveTimer(ctx, e)
			if _, _, err := d.directChatTimer(ctx, p.pn); err == nil {
				t.Fatal("after-read mode became a standard timer or reused cached off")
			}
			if _, err := d.applyChatTimer(ctx, p.pn, &waE2E.Message{Conversation: new("fixture")}); err == nil {
				t.Fatal("would have sent with different expiry semantics")
			}
		})
	}
}
