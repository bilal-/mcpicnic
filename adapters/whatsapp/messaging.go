package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type deviceIdentity struct{ jid, lid types.JID }

func (d *whatsappDevice) setIdentity(jid, lid types.JID) {
	d.self.Store(&deviceIdentity{jid.ToNonAD(), lid.ToNonAD()})
}
func (d *whatsappDevice) execute(ctx context.Context, grant, op string, in opInput) (any, error) {
	if !d.paired.Load() {
		return nil, needsPairing
	}
	identity := d.self.Load()
	if identity == nil || identity.jid.IsEmpty() {
		return nil, unavailable
	}
	self := identity.jid.String()
	if op != "send_message" {
		return d.archive.read(ctx, self, grant, op, in)
	}
	return d.archive.send(ctx, self, grant, in, d.Status() == "ready", func(ctx context.Context, address, text string) (string, error) {
		jid, err := types.ParseJID(address)
		if err != nil {
			return "", err
		}
		response, err := d.client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)})
		if err != nil {
			return "", err
		}
		return response.ID, nil
	})
}

// Only live, ordinary text in direct or group chats enters the local index.
// History sync, quoted contents, media and service messages aren't traversed.
func (d *whatsappDevice) indexEvent(ctx context.Context, e *events.Message) {
	if !d.archive.active.Load() || e == nil || e.Message == nil || e.SourceWebMsg != nil {
		return
	}
	jid := d.chatJID(e.Info.Chat)
	if jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer && jid.Server != types.GroupServer {
		return
	}
	address := jid.String()
	if edit := e.Message.GetProtocolMessage(); edit != nil {
		if edit.GetType() == waE2E.ProtocolMessage_REVOKE || edit.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
			d.removeIndexed(ctx, address, edit.GetKey().GetID())
		}
		return
	}
	if e.IsEdit || e.Info.Edit != types.EditAttributeEmpty {
		d.removeIndexed(ctx, address, e.Info.ID)
		return
	}
	if e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension || e.IsSpoiler || e.IsBotInvoke || e.IsGroupMentioned {
		return
	}
	ext := e.Message.GetExtendedTextMessage()
	if ext.GetContextInfo().GetExpiration() != 0 {
		return
	}
	body := e.Message.GetConversation()
	if body == "" {
		body = ext.GetText()
	}
	if body == "" {
		return
	}
	sender := e.Info.PushName
	if sender == "" {
		sender = "Participant"
	}
	label := ""
	if e.Info.IsFromMe {
		sender = "You"
	} else if jid.Server != types.GroupServer {
		label = e.Info.PushName
	}
	if jid.Server == types.GroupServer {
		label = "Group " + d.archive.threadID(address)[:6]
	}
	_ = d.archive.put(ctx, address, e.Info.ID, label, sender, body, e.Info.Timestamp)
}
func (d *whatsappDevice) removeIndexed(ctx context.Context, jid, id string) {
	if id != "" {
		_, _ = d.archive.db.ExecContext(ctx, "DELETE FROM messages WHERE id=?", d.archive.messageID(jid, id))
	}
}

func (d *whatsappDevice) chatJID(chat types.JID) types.JID {
	jid := chat.ToNonAD()
	if identity := d.self.Load(); identity != nil && jid == identity.lid && !identity.jid.IsEmpty() {
		return identity.jid
	}
	return jid
}

func (d *whatsappDevice) clearIndexed(ctx context.Context, jid types.JID, through time.Time) {
	if d.archive.active.Load() {
		_, _ = d.archive.db.ExecContext(ctx, "DELETE FROM messages WHERE thread=? AND ts<=?", d.archive.threadID(d.chatJID(jid).String()), through.UnixMilli())
	}
}
