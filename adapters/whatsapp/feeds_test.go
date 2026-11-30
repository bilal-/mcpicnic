package main

import (
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestStatusFeedStartsOnGrantAndHonorsRevokeAndExpiry(t *testing.T) {
	d, _ := directoryFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	defer d.feed.clear()
	k := feedScope{"first", feedStatuses}
	caller := types.NewJID("12345", types.DefaultUserServer)
	e := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: types.StatusBroadcastJID, Sender: caller}, ID: "one", Timestamp: now, PushName: "Fixture"}, Message: &waE2E.Message{Conversation: proto.String("A picnic")}}
	d.observeFeed(e)
	page, err := d.readFeed(t.Context(), k, false)
	if err != nil || len(page.Items) != 0 || page.Snapshot != "not_requested" {
		t.Fatal(page, err)
	}
	d.observeFeed(e)
	page, err = d.readFeed(t.Context(), k, false)
	if err != nil || len(page.Items) != 1 || page.Items[0].Text != "A picnic" || page.Items[0].Author != "Fixture" {
		t.Fatal(page, err)
	}
	other := feedScope{"second", feedStatuses}
	if _, ok := d.lookupFeed(other, page.Items[0].ID); ok {
		t.Fatal("grant crossed")
	}
	before := e.Message
	e.Message = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("one")}}}
	d.observeFeed(e)
	e.Message = before
	d.observeFeed(e)
	page, _ = d.readFeed(t.Context(), k, false)
	if len(page.Items) != 0 {
		t.Fatal("replayed a deleted status")
	}
	e.Info.ID = "protected"
	e.IsViewOnce = true
	d.observeFeed(e)
	e.IsViewOnce = false
	e.Info.ID = "expired"
	e.Info.Timestamp = now.Add(-24 * time.Hour)
	d.observeFeed(e)
	page, _ = d.readFeed(t.Context(), k, false)
	if len(page.Items) != 0 {
		t.Fatal("stored expired or protected status")
	}
	e.Info.ID = "new"
	e.Info.Timestamp = now
	d.observeFeed(e)
	d.observeFeed(&events.Disconnected{})
	page, _ = d.readFeed(t.Context(), k, false)
	if len(page.Items) != 0 {
		t.Fatal("retained stale status after disconnect")
	}
}
func TestCallFeedRejectAndDedup(t *testing.T) {
	d, _ := directoryFixture(t)
	defer d.feed.clear()
	k := feedScope{"g", feedCalls}
	now := time.Now().UTC().Truncate(time.Second)
	_, err := d.readFeed(t.Context(), k, false)
	if err != nil {
		t.Fatal(err)
	}
	m := types.BasicCallMeta{CallID: "private-provider-id", From: types.NewJID("123", types.DefaultUserServer), Timestamp: now}
	d.observeFeed(&events.CallOffer{BasicCallMeta: m})
	page, _ := d.readFeed(t.Context(), k, false)
	if len(page.Items) != 1 || page.Items[0].State != "ringing" || page.Items[0].ID == m.CallID {
		t.Fatal(page)
	}
	d.observeFeed(&events.CallTerminate{BasicCallMeta: m})
	page, _ = d.readFeed(t.Context(), k, false)
	if len(page.Items) != 1 || page.Items[0].State != "ended" {
		t.Fatal(page)
	}
	calls := 0
	send := func() (string, error) { calls++; return "ack", nil }
	in := opInput{Key: "once", Text: "one"}
	if _, err = d.feedMutation(t.Context(), "a", publishStatus, in, func() (string, error) { return "", &feedPreflight{missing} }); err != missing {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r, err := d.feedMutation(t.Context(), "a", publishStatus, in, send)
		if err != nil || r.ID != "ack" {
			t.Fatal(r, err)
		}
	}
	in.Text = "two"
	if _, err = d.feedMutation(t.Context(), "a", publishStatus, in, send); err != conflicting {
		t.Fatal(err)
	}
	in.Key = "unknown"
	if _, err = d.feedMutation(t.Context(), "a", publishStatus, in, func() (string, error) { return "", errors.New("transport failed") }); err != uncertain {
		t.Fatal(err)
	}
	if _, err = d.feedMutation(t.Context(), "a", publishStatus, in, send); err != uncertain || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestDedicatedStatusBundleFetchedOnlyAfterGrant(t *testing.T) {
	d, peer := historyFixture(t)
	d.client = &whatsmeow.Client{}
	defer d.feed.clear()
	msg := historyWebMessage(types.StatusBroadcastJID.String(), "native-status", "already posted before consent", time.Now()).Message
	msg.Participant = proto.String("12345@s.whatsapp.net")
	data := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_STATUS_V3.Enum(), StatusV3Messages: []*waWeb.WebMessageInfo{msg}}
	event := historyNotification(t, d, "", "offer", data)
	note := event.Message.GetProtocolMessage().GetHistorySyncNotification()
	compressed := note.GetInitialHistBootstrapInlinePayload()
	d.observeFeed(event)
	if len(d.feed.bundles) != 0 {
		t.Fatal("pre-consent inline payload retained")
	}
	note.InitialHistBootstrapInlinePayload = nil
	note.DirectPath = proto.String("/fixture")
	note.MediaKey = make([]byte, 32)
	note.FileEncSHA256 = make([]byte, 32)
	note.FileSHA256 = make([]byte, 32)
	note.FileLength = proto.Uint64(uint64(len(compressed)))
	downloads := 0
	peer.remote = func(f whatsmeow.File) error { downloads++; _, err := f.Write(compressed); return err }
	d.observeFeed(event)
	if len(d.feed.bundles) != 1 || downloads != 0 {
		t.Fatal("a bundle offer should retain metadata only")
	}
	calls, err := d.readFeed(t.Context(), feedScope{"other", feedCalls}, false)
	if err != nil || len(calls.Items) != 0 || downloads != 0 {
		t.Fatal("call grant fetched Status")
	}
	s, err := d.readFeed(t.Context(), feedScope{"reader", feedStatuses}, false)
	if err != nil || len(s.Items) != 1 || s.Items[0].Text != "already posted before consent" || downloads != 1 {
		t.Fatal(s, err, downloads)
	}
	_, _ = d.readFeed(t.Context(), feedScope{"reader", feedStatuses}, false)
	if downloads != 1 {
		t.Fatal("download repeated")
	}
	d.observeFeed(&events.Disconnected{})
	if len(d.feed.bundles) != 0 || len(d.feed.sessions) != 0 {
		t.Fatal("disconnected device retained cached Status")
	}
}
