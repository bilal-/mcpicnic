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
	if isHistoryOperation(op) {
		return d.executeHistory(ctx, grant, op, in)
	}
	if isAccountAction(op) {
		return d.executeAccountAction(ctx, grant, op, in)
	}
	if isFeedOperation(op) {
		return d.executeFeed(ctx, grant, op, in)
	}
	if k, ok := operationDirectory(op); ok {
		return d.listDirectory(ctx, k, grant, in)
	}
	if err := d.archive.resolveDirectory(grant, &in); err != nil {
		return nil, err
	}
	// Previously reserved sends may still be checked after their short-lived
	// directory handle expires; the send path rejects any fresh dispatch.
	if in.directoryExpired && op != "send_message" {
		return nil, missing
	}
	if isMessageAction(op) {
		return d.executeMessageAction(ctx, grant, op, in)
	}
	if isObservedOperation(op) {
		return d.executeObserved(ctx, grant, op, in)
	}
	if in.directoryJID != "" && (op == "read_thread" || op == "get_message_receipt") {
		jid, err := types.ParseJID(in.directoryJID)
		if err != nil {
			return nil, missing
		}
		if directJID(jid) {
			alt, err := d.directory.alternate(ctx, jid)
			if err != nil {
				return nil, unavailable
			}
			if directJID(alt) && alt.Server != jid.Server {
				in.directoryAltID = d.archive.threadID(alt.ToNonAD().String())
			}
		}
	}
	if op == "get_message_receipt" {
		result, err := d.archive.messageReceipt(ctx, grant, in.Conversation, in.MessageID)
		if err != nil || in.directoryAltID == "" || result.Audience != "unknown" {
			return result, err
		}
		return d.archive.messageReceipt(ctx, grant, in.directoryAltID, in.MessageID)
	}
	if op != "send_message" {
		return d.archive.read(ctx, self, grant, op, in)
	}
	if in.directoryJID == "" {
		if chat, ok := d.historyChatJID(grant, in.Conversation); ok {
			in.directoryJID = chat.String()
		}
	}
	preserveContent := false
	var sentEvent *events.Message
	key := d.archive.mac("send", grant, in.Key)
	result, err := d.archive.send(ctx, self, grant, in, d.Status() == "ready", func(ctx context.Context, address, text string) (string, error) {
		jid, err := types.ParseJID(address)
		if err != nil {
			return "", err
		}
		msg := &waE2E.Message{Conversation: proto.String(text)}
		protected, err := d.applyChatTimer(ctx, jid, msg)
		if err != nil {
			return "", &feedPreflight{unavailable}
		}
		state, seconds := sendTimerState(protected, msg)
		if err = d.archive.recordSendTimer(ctx, key, state, seconds); err != nil {
			return "", &feedPreflight{unavailable}
		}
		preserveContent = !protected
		response, err := d.client.SendMessage(ctx, jid, msg)
		if err == nil && !protected {
			sentEvent = &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: jid, Sender: identity.jid, IsFromMe: true, IsGroup: jid.Server == types.GroupServer}, ID: response.ID, Timestamp: response.Timestamp}, Message: msg}
		}
		return response.ID, err
	}, func() bool { return preserveContent })
	if err != nil {
		return nil, err
	}
	if sentEvent != nil {
		d.rememberIndexedAction(ctx, sentEvent)
	}
	return d.archive.decorateSendTimer(ctx, key, result.(sent)), nil
}

// Only live, ordinary text in direct or group chats enters the local index.
// History sync, quoted contents, media and service messages aren't traversed.
func (d *whatsappDevice) indexEvent(ctx context.Context, e *events.Message) {
	if !d.archive.active.Load() || e == nil || e.Message == nil || e.SourceWebMsg != nil || d.skipUncertainOutgoing(ctx, e) {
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
	if err := d.archive.put(ctx, address, e.Info.ID, label, sender, body, e.Info.Timestamp, e.Info.IsFromMe); err == nil {
		d.rememberIndexedAction(ctx, e)
	}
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
