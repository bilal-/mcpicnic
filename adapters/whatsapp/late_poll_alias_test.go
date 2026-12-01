package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestFirstHandsetPollAfterDirectoryLearnsAlternate(t *testing.T) {
	d, directory := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	peerPN, peerLID := directory.pn, directory.lid
	directory.lid = types.EmptyJID
	watch, err := d.openActionWindow("reader", peerPN, true)
	if err != nil {
		t.Fatal(err)
	}
	selfWatch, err := d.openActionWindow("reader", d.self.Load().jid, true)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := d.openActionWindow("reader", types.NewJID("789", types.DefaultUserServer), true)
	if err != nil {
		t.Fatal(err)
	}
	// Timer evidence exists on the same phone address as the open watch.
	if err := d.rememberChatTimer(ctx, peerPN, 0, now); err != nil {
		t.Fatal(err)
	}
	poll := &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{
		Name: new("Example?"), Options: []*waE2E.PollCreationMessage_Option{{OptionName: new("One")}, {OptionName: new("Two")}},
	}}
	self := d.self.Load().jid
	event := func(id string) *events.Message {
		e := (&events.Message{
			Info:       types.MessageInfo{ID: id, Timestamp: now, MessageSource: types.MessageSource{Sender: self, Chat: self, IsFromMe: true}},
			RawMessage: &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{DestinationJID: new(peerLID.String()), Message: poll}},
		}).UnwrapRaw()
		return d.routeDeviceSentMessage(e)
	}
	items := func(scope actionScope) []actionItem { return d.actionItems(scope, 10)["items"].([]actionItem) }

	// A payload containing an LID on its own cannot associate it with the watch.
	d.observeActionEvent(ctx, event("unmapped"))
	if len(items(watch)) != 0 {
		t.Fatal("unenrolled LID reached phone watch")
	}
	// The pinned SDK learns PN/LID from stanza addressing before dispatch. The
	// assistant does not reopen its PN watch between the mapping and this event.
	directory.lid = peerLID
	d.observeActionEvent(ctx, event("mapped"))
	if got := items(watch); len(got) != 1 || got[0].Kind != "poll" || !got[0].Outgoing {
		t.Fatalf("first mapped handset poll missing: %+v", got)
	}
	if len(items(sibling)) != 0 {
		t.Fatal("poll reached unrelated watch")
	}

	// If the same LID is later offered as a self alias, retire the stale
	// binding without assigning the contact poll to Message yourself.
	directory.pn = self
	if err := d.rememberChatTimer(ctx, peerLID, 0, now); err != nil {
		t.Fatal(err)
	}
	d.observeActionEvent(ctx, event("conflicting-self-alias"))
	if len(items(selfWatch)) != 0 || len(items(watch)) != 0 {
		t.Fatal("conflicting self binding left contact or self watch accessible to poll")
	}
}
