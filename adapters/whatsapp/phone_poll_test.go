package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Exercise whatsmeow's DSM unwrapping, the native adapter observation flow,
// and subsequent MCP operations using the contact's PN and device's LID.
func TestPhonePollReceiptThroughScopedWatch(t *testing.T) {
	d, phone := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	self := d.self.Load().jid
	if err := d.archive.activate(ctx); err != nil {
		t.Fatal(err)
	}
	contacts := dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Limit: 20})
	handle := contacts.Items[0].ID
	input := opInput{Conversation: handle, directoryCap: "whatsapp.contacts_read", Limit: 10}
	call := func(grant, op string, in opInput) any {
		t.Helper()
		v, err := d.execute(ctx, grant, op, in)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return v
	}
	initial := call("reader", "whatsapp_list_message_items", input).(map[string]any)
	since := initial["watching_since"]
	if since != now.Format(time.RFC3339Nano) || initial["outgoing_retention"] != "requires_timer_evidence" {
		t.Fatal("missing initial watch coverage", initial)
	}
	now = now.Add(time.Second)
	poll := &waE2E.PollCreationMessage{Name: new("Meeting?"), Options: []*waE2E.PollCreationMessage_Option{{OptionName: new("Morning")}, {OptionName: new("Evening")}}}
	body := &waE2E.Message{PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{PollCreationMessageV3: poll}}}
	mirror := func(id string) *events.Message {
		env := &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{DestinationJID: new(phone.lid.String()), Message: body}}
		e := (&events.Message{RawMessage: env, Info: types.MessageInfo{MessageSource: types.MessageSource{IsFromMe: true, Chat: self, Sender: self}, ID: id, Timestamp: now}}).UnwrapRaw()
		return d.routeDeviceSentMessage(e)
	}
	submit := func(id string) {
		e := mirror(id)
		if e.Info.Chat != phone.lid {
			t.Fatal("authenticated device recipient lost")
		}
		d.observeActionEvent(ctx, e)
		d.indexEvent(ctx, e)
	}
	// Neither an absent setting nor an incoming sender's claimed zero turns off retention protection.
	submit("unknown")
	poll.ContextInfo = &waE2E.ContextInfo{Expiration: new(uint32(0)), EphemeralSettingTimestamp: new(now.Unix())}
	untrusted := mirror("incoming")
	untrusted.Info.IsFromMe = false
	d.observeLiveTimer(ctx, untrusted)
	if _, known, _ := d.directChatTimer(ctx, phone.pn); known {
		t.Fatal("incoming zero overrode unknown direct timer")
	}
	submit("known-off")
	observed := call("reader", "whatsapp_list_message_items", input).(map[string]any)
	if observed["watching_since"] != since || observed["outgoing_retention"] != "eligible_if_non_disappearing" {
		t.Fatal("watch start reset or timer evidence lost", observed)
	}
	list := observed["items"].([]actionItem)
	if len(list) != 1 || list[0].Text != "Meeting?" || list[0].Kind != "poll" || !list[0].Outgoing {
		t.Fatalf("unexpected rich observation: %+v", list)
	}
	input.MessageID = list[0].ID
	results := call("reader", "whatsapp_poll_results", input).(map[string]any)
	if results["question"] != "Meeting?" || len(results["options"].([]map[string]any)) != 2 {
		t.Fatal("poll result lookup failed", results)
	}
	input.shareRichRefs = true
	r := call("reader", "get_message_receipt", input).(receiptEvidence)
	if r.WatchingSince == "" || r.State != "unknown" || r.Audience != "direct" {
		t.Fatal("missing fresh poll receipt watch", r)
	}
	d.observeReceipt(ctx, &events.Receipt{MessageSource: types.MessageSource{Chat: phone.pn, Sender: phone.pn, SenderAlt: phone.lid}, MessageIDs: []string{"known-off"}, Type: types.ReceiptTypeRead, Timestamp: now})
	if got := call("reader", "get_message_receipt", input).(receiptEvidence); got.State != "read" {
		t.Fatalf("provider receipt lost: %+v", got)
	}
	input.shareRichRefs = false
	if got := call("reader", "get_message_receipt", input).(receiptEvidence); got.Audience != "unknown" || got.State != "unknown" || got.WatchingSince != "" {
		t.Fatal("receipt exposed the retained rich source after permission removal")
	}
	input.shareRichRefs = true
	input.directoryCap = ""
	input.Conversation = d.archive.threadID(phone.pn.String())
	if got := call("other", "get_message_receipt", input).(receiptEvidence); got.Audience != "unknown" || got.WatchingSince != "" {
		t.Fatal("poll source crossed a grant")
	}
	input.Conversation = d.archive.threadID(self.String())
	if got := call("reader", "get_message_receipt", input).(receiptEvidence); got.Audience != "unknown" {
		t.Fatal("poll source crossed chat")
	}
	now = now.Add(actionTTL + time.Second)
	input.Conversation = d.archive.threadID(phone.pn.String())
	if got := call("reader", "get_message_receipt", input).(receiptEvidence); got.Audience != "unknown" {
		t.Fatal("expired rich source renewed a receipt watch")
	}
	if err := d.rememberChatTimer(ctx, phone.pn, 86400, now); err != nil {
		t.Fatal(err)
	}
	renewed := call("reader", "whatsapp_list_message_items", opInput{Conversation: handle, directoryCap: "whatsapp.contacts_read", Limit: 10}).(map[string]any)
	if renewed["watching_since"] != now.Format(time.RFC3339Nano) || renewed["outgoing_retention"] != "excluded_by_timer" {
		t.Fatal("expired window kept old start or bypassed active timer", renewed)
	}
}

func TestDeviceSentRoutingKeepsIncomingAndExplicitReceiver(t *testing.T) {
	d, p := directoryFixture(t)
	self := d.self.Load().jid
	meta := &types.DeviceSentMeta{DestinationJID: p.pn.String()}
	e := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: self, Sender: p.pn}, DeviceSentMeta: meta}}
	if got := d.routeDeviceSentMessage(e); got != e {
		t.Fatal("redirected incoming envelope")
	}
	e.Info.IsFromMe = true
	if got := d.routeDeviceSentMessage(e); got != e {
		t.Fatal("redirected other sender")
	}
	e.Info.Sender = self
	e.Info.Chat = p.lid
	if got := d.routeDeviceSentMessage(e); got != e {
		t.Fatal("overwrote explicit recipient")
	}
}
