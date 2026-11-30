package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func eventTime(unix int64) string {
	if unix <= 0 || unix > 253402300799 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}
func appendButton(labels []string, s string) []string {
	if s != "" && len(labels) < 32 {
		return append(labels, bounded(s, 128))
	}
	return labels
}
func readInteractiveButtons(m *waE2E.InteractiveMessage) []string {
	var labels []string
	for _, b := range m.GetNativeFlowMessage().GetButtons() {
		if len(labels) == 32 {
			break
		}
		params := b.GetButtonParamsJSON()
		if len(params) > 8192 {
			continue
		}
		// Native-flow button payloads may contain checkout or authentication data.
		// Extract only visible button/row labels.
		var v struct {
			Text     string `json:"display_text"`
			Title    string `json:"title"`
			Sections []struct {
				Rows []struct {
					Title string `json:"title"`
				} `json:"rows"`
			} `json:"sections"`
		}
		if json.Unmarshal([]byte(params), &v) != nil {
			continue
		}
		labels = appendButton(labels, v.Text)
		if v.Text == "" {
			labels = appendButton(labels, v.Title)
		}
		for _, section := range v.Sections {
			for _, row := range section.Rows {
				labels = appendButton(labels, row.Title)
				if len(labels) == 32 {
					break
				}
			}
			if len(labels) == 32 {
				break
			}
		}
	}
	return labels
}
func buildGroupEvent(in opInput) (*waE2E.Message, error) {
	start, err := time.Parse(time.RFC3339Nano, in.EventStart)
	if err != nil {
		return nil, invalid
	}
	if eventTime(start.Unix()) == "" {
		return nil, invalid
	}
	event := &waE2E.EventMessage{Name: proto.String(in.EventTitle), StartTime: proto.Int64(start.Unix()), Description: proto.String(in.EventDescription)}
	if in.EventEnd != "" {
		end, err := time.Parse(time.RFC3339Nano, in.EventEnd)
		if err != nil || !end.After(start) {
			return nil, invalid
		}
		event.EndTime = proto.Int64(end.Unix())
	}
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		return nil, unavailable
	}
	return &waE2E.Message{EventMessage: event, MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: secret}}, nil
}
func (d *whatsappDevice) buildRSVP(ctx context.Context, r *actionRecord, s string) (*waE2E.Message, error) {
	t := waE2E.EventResponseMessage_UNKNOWN
	switch s {
	case "going":
		t = waE2E.EventResponseMessage_GOING
	case "not_going":
		t = waE2E.EventResponseMessage_NOT_GOING
	case "maybe":
		t = waE2E.EventResponseMessage_MAYBE
	default:
		return nil, invalid
	}
	identity := d.self.Load()
	if identity == nil {
		return nil, unavailable
	}
	own := identity.lid
	if r.info.Sender.Server == types.DefaultUserServer {
		own = identity.jid
	}
	if own.IsEmpty() {
		return nil, unavailable
	}
	data, err := proto.Marshal(&waE2E.EventResponseMessage{Response: t.Enum(), TimestampMS: proto.Int64(d.archive.now().UnixMilli())})
	if err != nil {
		return nil, invalid
	}
	cipher, iv, err := d.actionCrypto(r).DangerousInternals().EncryptMsgSecret(ctx, own, r.info.Chat, r.info.Sender, r.info.ID, whatsmeow.EncSecretEventResponse, data)
	if err != nil {
		return nil, unavailable
	}
	sender := r.info.Sender
	if r.info.IsFromMe {
		sender = types.EmptyJID
	}
	key := d.client.BuildMessageKey(r.info.Chat, sender, r.info.ID)
	return &waE2E.Message{EncEventResponseMessage: &waE2E.EncEventResponseMessage{EventCreationMessageKey: key, EncPayload: cipher, EncIV: iv}}, nil
}
func decodeActionRSVP(ctx context.Context, client *whatsmeow.Client, e *events.Message, m *waE2E.EncEventResponseMessage) (string, error) {
	b, err := client.DangerousInternals().DecryptMsgSecret(ctx, e, whatsmeow.EncSecretEventResponse, m, m.GetEventCreationMessageKey())
	if err != nil {
		return "", err
	}
	var p waE2E.EventResponseMessage
	if err = proto.Unmarshal(b, &p); err != nil {
		return "", err
	}
	switch p.GetResponse() {
	case waE2E.EventResponseMessage_GOING:
		return "going", nil
	case waE2E.EventResponseMessage_NOT_GOING:
		return "not_going", nil
	case waE2E.EventResponseMessage_MAYBE:
		return "maybe", nil
	}
	return "", invalid
}
