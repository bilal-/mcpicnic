package main

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type auditFeedPeer struct {
	syntheticUpload
	fixtureDownload
	messages     []*waE2E.Message
	destinations []types.JID
	rejected     []string
}

func (p *auditFeedPeer) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	p.destinations = append(p.destinations, to)
	p.messages = append(p.messages, msg)
	return whatsmeow.SendResponse{ID: "fixture-post"}, nil
}
func (p *auditFeedPeer) RejectCall(_ context.Context, from types.JID, id string) error {
	p.rejected = append(p.rejected, from.String()+"/"+id)
	return nil
}

func TestNativeStatusPostDownloadAndDecline(t *testing.T) {
	d, _ := historyFixture(t)
	defer d.feed.clear()
	peer := &auditFeedPeer{fixtureDownload: func(_ context.Context, _ whatsmeow.DownloadableMessage, f whatsmeow.File) error {
		_, e := f.Write([]byte("abcd"))
		return e
	}}
	now := time.Now().UTC().Truncate(time.Second)
	self := d.self.Load().jid
	call := func(g, op string, in opInput) (any, error) {
		return d.executeReadyFeed(t.Context(), g, op, in, self, peer)
	}
	text := opInput{Text: "a test status", Key: "one"}
	for i := 0; i < 2; i++ {
		if _, err := call("g", publishStatus, text); err != nil {
			t.Fatal(err)
		}
	}
	if len(peer.messages) != 1 || peer.messages[0].GetExtendedTextMessage().GetText() != text.Text || peer.destinations[0] != types.StatusBroadcastJID {
		t.Fatal("wrong text publication")
	}
	input := opInput{Key: "two"}
	input.MediaType = "image"
	input.MIME = "image/png"
	input.Data = "YWJjZA=="
	input.Caption = "test caption"
	if _, err := call("g", publishMediaStatus, input); err != nil {
		t.Fatal(err)
	}
	if len(peer.messages) != 2 || peer.destinations[1] != types.StatusBroadcastJID || peer.messages[1].GetImageMessage().GetCaption() != input.Caption {
		t.Fatal("wrong media publication")
	}
	caller := types.NewJID("100", types.DefaultUserServer)
	if _, err := call("g", feedStatuses, opInput{}); err != nil {
		t.Fatal(err)
	}
	d.observeFeed(&events.Message{Info: types.MessageInfo{ID: "status-ref", Timestamp: now, MessageSource: types.MessageSource{Chat: types.StatusBroadcastJID, Sender: caller}}, Message: peer.messages[1]})
	page, err := call("g", feedStatuses, opInput{})
	if err != nil || len(page.(feedPage).Items) != 1 {
		t.Fatal(page, err)
	}
	target := opInput{}
	target.Item = page.(feedPage).Items[0].ID
	file, err := call("g", feedMedia, target)
	if err != nil || file.(map[string]any)["data_base64"] != "YWJjZA==" {
		t.Fatal(file, err)
	}
	if _, err = call("other", feedMedia, target); err != missing {
		t.Fatal("cross-grant download", err)
	}
	call("g", feedCalls, opInput{})
	d.observeFeed(&events.CallOffer{BasicCallMeta: types.BasicCallMeta{CallID: "native-call", From: caller, Timestamp: now}})
	log, err := call("g", feedCalls, opInput{})
	if err != nil || len(log.(feedPage).Items) != 1 {
		t.Fatal(log, err)
	}
	decline := opInput{Key: "decline"}
	decline.Item = log.(feedPage).Items[0].ID
	for i := 0; i < 2; i++ {
		if _, err = call("g", rejectOffer, decline); err != nil {
			t.Fatal(err)
		}
	}
	decline.Key = "second-attempt"
	if _, err = call("g", rejectOffer, decline); err != missing || len(peer.rejected) != 1 || peer.rejected[0] != caller.String()+"/native-call" {
		t.Fatal(err, peer.rejected)
	}
}
