package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestActionObservationIsolationAndQuotedSend(t *testing.T) {
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	j := types.NewJID("333", types.GroupServer)
	alias := d.archive.threadID(j.String())
	now := time.Now()
	if _, err := d.openActionWindow("a", j, true); err != nil {
		t.Fatal(err)
	}
	participant := types.NewJID("123", types.DefaultUserServer)
	ev := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: participant, IsGroup: true}, ID: "ref", Timestamp: now}, Message: &waE2E.Message{Conversation: proto.String("reader fixture")}}
	d.observeActionEvent(ctx, ev)
	id := d.archive.messageID(j.String(), "ref")
	if _, err := d.findActionRecord("b", alias, id); err != missing {
		t.Fatal("rich items crossed grant")
	}
	if _, err := d.findActionRecord("a", "other", id); err != missing {
		t.Fatal("rich items crossed chat")
	}
	in := opInput{Conversation: alias, MessageID: id, Text: "reply", Key: "k"}
	calls := 0
	dispatch := func(_ context.Context, dst types.JID, m *waE2E.Message, src *actionRecord) (whatsmeow.SendResponse, error) {
		calls++
		q := m.GetExtendedTextMessage()
		if dst != j || q.GetText() != "reply" || q.GetContextInfo().GetStanzaID() != "ref" || q.GetContextInfo().GetParticipant() != participant.String() || q.GetContextInfo().GetQuotedMessage().GetConversation() != "reader fixture" {
			t.Fatal("invalid WhatsApp quoted envelope")
		}
		return whatsmeow.SendResponse{ID: "out", Timestamp: now}, nil
	}
	ack, err := d.sendActionWith(ctx, "a", "whatsapp_send_reply", in, true, dispatch)
	if err != nil || ack.(sent).Status != "accepted" {
		t.Fatal(err)
	}
	d.removeActionItems(j, "ref", time.Time{})
	if _, err = d.sendActionWith(ctx, "a", "whatsapp_send_reply", in, false, dispatch); err != nil || calls != 1 {
		t.Fatal("retry resent or failed", err)
	}
	in.Text = "different"
	if _, err = d.sendActionWith(ctx, "a", "whatsapp_send_reply", in, true, dispatch); err != conflicting {
		t.Fatal("conflict missing")
	}
	in.Key = "new"
	if _, err = d.sendActionWith(ctx, "a", "whatsapp_send_reply", in, true, dispatch); err != missing || calls != 1 {
		t.Fatal("revoked source still usable")
	}
	d.observeActionEvent(ctx, ev)
	reject := func(context.Context, types.JID, *waE2E.Message, *actionRecord) (whatsmeow.SendResponse, error) {
		calls++
		return whatsmeow.SendResponse{}, errors.New("disconnected")
	}
	if _, err = d.sendActionWith(ctx, "a", "whatsapp_send_reply", in, true, reject); err != uncertain {
		t.Fatal(err)
	}
	if _, err = d.sendActionWith(ctx, "a", "whatsapp_send_reply", in, true, reject); err != uncertain || calls != 2 {
		t.Fatal("uncertain action replayed")
	}
}
func TestActionsPrivacyAndObservations(t *testing.T) {
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	j := types.NewJID("333", types.GroupServer)
	scope, _ := d.openActionWindow("a", j, true)
	silent, _ := d.openActionWindow("send", j, false)
	sender := types.NewJID("123", types.DefaultUserServer)
	ev := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: sender, IsGroup: true}, ID: "p", Timestamp: now}, Message: (&whatsmeow.Client{}).BuildPollCreation("Food?", []string{"A", "B"}, 1)}
	d.observeActionEvent(t.Context(), ev)
	if len(d.actionItems(silent, 100)["items"].([]actionItem)) != 0 {
		t.Fatal("sending enabled incoming reads")
	}
	ev.Info.ID = "secret"
	ev.IsViewOnce = true
	d.observeActionEvent(t.Context(), ev)
	ev.IsViewOnce = false
	ev.Message = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("secret"), ContextInfo: &waE2E.ContextInfo{Expiration: proto.Uint32(30)}}}
	d.observeActionEvent(t.Context(), ev)
	ev.Info.ID = "reaction"
	ev.Message = &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("p")}, Text: proto.String("👍")}}
	d.observeActionEvent(t.Context(), ev)
	p := d.actionItems(scope, 100)["items"].([]actionItem)
	if len(p) != 1 || p[0].Kind != "poll" || len(p[0].Options) != 2 || len(p[0].Reactions) != 1 || p[0].Reactions[0].Count != 1 {
		t.Fatal("incorrect observed items", p)
	}
	ev.Message.ReactionMessage.Text = proto.String("")
	d.observeActionEvent(t.Context(), ev)
	if len(d.actionItems(scope, 100)["items"].([]actionItem)[0].Reactions) != 0 {
		t.Fatal("reaction removal lost")
	}
	in := opInput{Conversation: scope.chat, MessageID: p[0].ID}
	if _, _, _, err := d.prepareAction(t.Context(), "a", "whatsapp_revoke_message", in); err != denied {
		t.Fatal("revoking another author's message")
	}
	now = now.Add(actionTTL + time.Second)
	if len(d.actionItems(scope, 100)["items"].([]actionItem)) != 0 {
		t.Fatal("read expired rich contents")
	}
}
func TestActionMediaBoundsAndNoQuotedContextForward(t *testing.T) {
	m := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{URL: proto.String("https://example.invalid/private"), DirectPath: proto.String("/v/t/file?a=b"), Mimetype: proto.String("image/jpeg"), MediaKey: bytes.Repeat([]byte{1}, 32), FileLength: proto.Uint64(2), ContextInfo: &waE2E.ContextInfo{QuotedMessage: &waE2E.Message{Conversation: proto.String("secret")}}}}
	fwd, err := actionForward(&actionRecord{summary: actionItem{Kind: "image"}, media: m})
	if err != nil || !fwd.GetImageMessage().GetContextInfo().GetIsForwarded() || fwd.GetImageMessage().GetContextInfo().GetQuotedMessage() != nil || fwd.GetImageMessage().GetURL() != "" {
		t.Fatal("unexpected forwarding metadata", err)
	}
	f := &boundedMediaFile{}
	if _, err := f.WriteAt([]byte("too long"), cipherLimit-2); err != invalid || len(f.data) > 0 {
		t.Fatal("network bytes exceeded bound")
	}
	if err := f.Truncate(cipherLimit + 1); err == nil {
		t.Fatal("unbounded truncate")
	}
	if _, err := f.Write([]byte("raw")); err != nil {
		t.Fatal(err)
	}
	if validDirectPath("//example.org/path") || validDirectPath("https://invalid") {
		t.Fatal("remote URI accepted")
	}
	data := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, attachmentLimit))
	for _, tc := range []struct {
		body string
		good bool
	}{
		{`{"conversation_id":"c","idempotency_key":"k","media_type":"audio","mime_type":"audio/ogg","voice_note":true,"data_base64":"` + data + `"}`, true},
		{`{"conversation_id":"c","idempotency_key":"k","media_type":"image","mime_type":"image/png","voice_note":true,"data_base64":"YQ=="}`, false},
		{`{"conversation_id":"c","conversation_id":"d","idempotency_key":"k","media_type":"document","mime_type":"text/plain","data_base64":"YQ=="}`, false},
		{`{"conversation_id":"c","idempotency_key":"k","media_type":"document","mime_type":"text/plain","url":"https://example.org"}`, false},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		_, err := parseMessageAction("whatsapp_send_media", r, httptest.NewRecorder())
		if (err == nil) != tc.good {
			t.Fatal("unexpected media parse", err)
		}
	}
}
