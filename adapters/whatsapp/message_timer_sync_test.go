package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestPrimaryTimerSyncRequiresExplicitChatEvidence(t *testing.T) {
	d, p := directoryFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	source := types.MessageSource{Chat: p.lid, Sender: d.self.Load().jid, IsFromMe: true}
	sync := func() *events.Message {
		return &events.Message{Info: types.MessageInfo{Timestamp: now, MessageSource: source}, Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_EPHEMERAL_SYNC_RESPONSE.Enum(), EphemeralExpiration: new(uint32(0)), EphemeralSettingTimestamp: new(now.Unix()),
		}}}
	}
	for _, edit := range []func(*events.Message){
		func(e *events.Message) { e.Message.ProtocolMessage.EphemeralExpiration = nil },
		func(e *events.Message) { e.Message.ProtocolMessage.EphemeralSettingTimestamp = nil },
		func(e *events.Message) {
			e.Message.ProtocolMessage.EphemeralSettingTimestamp = new(now.Add(time.Hour).Unix())
		},
		func(e *events.Message) {
			e.Message.ProtocolMessage.DisappearingMode = &waE2E.DisappearingMode{Trigger: waE2E.DisappearingMode_ACCOUNT_SETTING.Enum()}
		},
		func(e *events.Message) { e.Info.Timestamp = now.Add(-time.Hour) },
		func(e *events.Message) { e.Info.IsFromMe = false },
		func(e *events.Message) { e.Info.Sender = p.lid },
		func(e *events.Message) { e.Info.Sender.Device = 1 },
		func(e *events.Message) { e.Info.Chat = e.Info.Sender },
		func(e *events.Message) { e.IsViewOnce = true },
		func(e *events.Message) { e.SourceWebMsg = &waWeb.WebMessageInfo{} },
		func(e *events.Message) {
			e.Message.ProtocolMessage.Key = &waCommon.MessageKey{RemoteJID: new("other@s.whatsapp.net")}
		},
		func(e *events.Message) {
			e.Info.DeviceSentMeta = &types.DeviceSentMeta{DestinationJID: "other@s.whatsapp.net"}
		},
	} {
		e := sync()
		edit(e)
		d.observeLiveTimer(ctx, e)
	}
	if _, known, err := d.directChatTimer(ctx, p.pn); err != nil || known {
		t.Fatalf("accepted ambiguous timer, known=%v err=%v", known, err)
	}
	if err := d.rememberChatTimer(ctx, p.pn, 86400, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	e := sync()
	e.Message.ProtocolMessage.EphemeralSettingTimestamp = new(now.Add(-2 * time.Hour).Unix())
	d.observeLiveTimer(ctx, e)
	if secs, _, err := d.directChatTimer(ctx, p.lid); err != nil || secs != 86400 {
		t.Fatalf("old sync replaced newer active setting, seconds=%d err=%v", secs, err)
	}
	e = sync()
	e.Message.ProtocolMessage.Key = &waCommon.MessageKey{RemoteJID: new(p.pn.String())}
	d.observeLiveTimer(ctx, e)
	if secs, known, err := d.directChatTimer(ctx, p.pn); err != nil || !known || secs != 0 {
		t.Fatalf("new explicit off under the LID, seconds=%d known=%v err=%v", secs, known, err)
	}
	if err := d.rememberChatTimer(ctx, p.pn, 86400, now); err != nil {
		t.Fatal(err)
	}
	if secs, _, err := d.directChatTimer(ctx, p.lid); err != nil || secs != 86400 {
		t.Fatalf("active timer lost on tie across aliases, seconds=%d err=%v", secs, err)
	}
}

type failedTimerAliasDirectory struct{ *fixtureDirectory }

func (f failedTimerAliasDirectory) alternate(context.Context, types.JID) (types.JID, error) {
	return types.EmptyJID, errors.New("local mapping unavailable")
}

func TestChatTimerAliasFailureKeepsRetentionUnknown(t *testing.T) {
	d, p := directoryFixture(t)
	ctx := t.Context()
	if err := d.rememberChatTimer(ctx, p.pn, 0, d.archive.now()); err != nil {
		t.Fatal(err)
	}
	d.directory = failedTimerAliasDirectory{p}
	if _, known, err := d.directChatTimer(ctx, p.pn); err == nil || known {
		t.Fatalf("stale single address was trusted, known=%v err=%v", known, err)
	}
}

func TestContactCannotInheritSelfChatTimer(t *testing.T) {
	d, directory := directoryFixture(t)
	ctx := t.Context()
	self := d.self.Load()
	directory.pn = self.jid
	if err := d.rememberChatTimer(ctx, self.jid, 0, d.archive.now()); err != nil {
		t.Fatal(err)
	}
	if _, known, err := d.directChatTimer(ctx, directory.lid); known || err == nil {
		t.Fatal("conflicting contact alias inherited the self-chat timer")
	}
}
