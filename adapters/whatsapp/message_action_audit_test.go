package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type syntheticUpload struct{ kind whatsmeow.MediaType }

func (f *syntheticUpload) Upload(_ context.Context, data []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	f.kind = kind
	digest := sha256.Sum256(data)
	return whatsmeow.UploadResponse{URL: "https://example.invalid/file", DirectPath: "/v/t/file", FileSHA256: digest[:], FileEncSHA256: bytes.Repeat([]byte{2}, 32), MediaKey: bytes.Repeat([]byte{3}, 32)}, nil
}

func TestUploadedAttachmentEnvelope(t *testing.T) {
	for _, tc := range []struct {
		kind, mime string
		provider   whatsmeow.MediaType
	}{
		{"document", "application/pdf", whatsmeow.MediaDocument}, {"image", "image/png", whatsmeow.MediaImage},
		{"audio", "audio/ogg", whatsmeow.MediaAudio}, {"video", "video/mp4", whatsmeow.MediaVideo}, {"sticker", "image/webp", whatsmeow.MediaImage},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := new(syntheticUpload)
			in := opInput{actionInput: actionInput{MediaType: tc.kind, MIME: tc.mime, Data: base64.StdEncoding.EncodeToString([]byte("test"))}}
			if tc.kind == "document" {
				in.Filename = "example.pdf"
			}
			if tc.kind == "audio" {
				in.VoiceNote = true
			}
			msg, err := uploadActionMedia(t.Context(), f, in)
			if err != nil {
				t.Fatal(err)
			}
			a, ok := attachmentFrom(msg)
			if !ok || f.kind != tc.provider || a.kind != tc.kind || a.mime != tc.mime || a.size != 4 || a.attachment.GetDirectPath() != "/v/t/file" || len(a.attachment.GetMediaKey()) != 32 || a.file != in.Filename {
				t.Fatalf("invalid %s upload envelope", tc.kind)
			}
			if tc.kind == "audio" && !msg.GetAudioMessage().GetPTT() {
				t.Fatal("missing voice note flag")
			}
		})
	}
}

func TestPrepareAndDispatchKnownMessageMutations(t *testing.T) {
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	self := d.self.Load().jid
	d.client = &whatsmeow.Client{Store: &store.Device{ID: &self}}
	group := types.NewJID("333", types.GroupServer)
	dst := types.NewJID("444", types.GroupServer)
	source, _ := d.openActionWindow("a", group, true)
	target, _ := d.openActionWindow("a", dst, true)
	for _, op := range []string{"whatsapp_react", "whatsapp_forward_message", "whatsapp_edit_message", "whatsapp_revoke_message", "whatsapp_create_poll"} {
		t.Run(op, func(t *testing.T) {
			event := &events.Message{Info: types.MessageInfo{ID: op, Timestamp: time.Now(), MessageSource: types.MessageSource{Chat: group, Sender: self, IsFromMe: true, IsGroup: true}}, Message: &waE2E.Message{Conversation: new("synthetic text")}}
			d.observeActionEvent(ctx, event)
			in := opInput{Conversation: source.chat, MessageID: d.archive.messageID(group.String(), op), Text: "updated", Key: op, actionInput: actionInput{Emoji: "👍", Target: target.chat, Question: "When?", Options: []string{"Today", "Tomorrow"}, MaxChoices: 1}}
			calls := 0
			dispatch := func(_ context.Context, to types.JID, m *waE2E.Message, _ *actionRecord) (whatsmeow.SendResponse, error) {
				calls++
				switch op {
				case "whatsapp_react":
					r := m.GetReactionMessage()
					if r.GetText() != in.Emoji || r.GetKey().GetID() != op {
						t.Fatal("invalid reaction")
					}
				case "whatsapp_forward_message":
					f := m.GetExtendedTextMessage()
					if to != dst || !f.GetContextInfo().GetIsForwarded() || f.GetText() != "synthetic text" {
						t.Fatal("bad destination or forwarded text")
					}
				case "whatsapp_edit_message":
					p := m.GetEditedMessage().GetMessage().GetProtocolMessage()
					if p.GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT || p.GetKey().GetID() != op || p.GetEditedMessage().GetConversation() != in.Text {
						t.Fatal("invalid edit")
					}
				case "whatsapp_revoke_message":
					p := m.GetProtocolMessage()
					if p.GetType() != waE2E.ProtocolMessage_REVOKE || p.GetKey().GetID() != op {
						t.Fatal("invalid revoke")
					}
				case "whatsapp_create_poll":
					if p := pollOf(m); p.GetName() != in.Question || len(p.GetOptions()) != 2 || len(m.GetMessageContextInfo().GetMessageSecret()) != 32 {
						t.Fatal("invalid poll")
					}
				}
				return whatsmeow.SendResponse{ID: "sent-" + op, Timestamp: time.Now()}, nil
			}
			for range 2 {
				if _, err := d.sendActionWith(ctx, "a", op, in, true, dispatch); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 1 {
				t.Fatalf("retry dispatched %d times", calls)
			}
		})
	}
}
