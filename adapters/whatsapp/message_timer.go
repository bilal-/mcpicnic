package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func (a *archive) initChatTimers(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS chat_timers(chat TEXT PRIMARY KEY,seconds INTEGER NOT NULL,changed INTEGER NOT NULL)`)
	return err
}

// Only a per-device HMAC of the chat address, the setting and its source
// timestamp are persisted. The store is removed with the linked account.
func (d *whatsappDevice) rememberChatTimer(ctx context.Context, j types.JID, seconds uint32, at time.Time) error {
	if !directJID(j) && j.Server != types.GroupServer || j.User == "" || at.Before(time.Unix(1, 0)) || at.After(d.archive.now().Add(time.Minute)) {
		return nil
	}
	if err := d.archive.initChatTimers(ctx); err != nil {
		return err
	}
	key := d.archive.mac("timer", d.chatJID(j).String())
	_, err := d.archive.db.ExecContext(ctx, `INSERT INTO chat_timers(chat,seconds,changed) VALUES(?,?,?) ON CONFLICT(chat) DO UPDATE SET seconds=excluded.seconds,changed=excluded.changed WHERE excluded.changed>chat_timers.changed OR (excluded.changed=chat_timers.changed AND excluded.seconds>chat_timers.seconds)`, key, seconds, at.UnixMilli())
	return err
}
func (d *whatsappDevice) observeConversationTimer(ctx context.Context, c *waHistorySync.Conversation) {
	if c == nil || c.EphemeralExpiration == nil || c.EphemeralSettingTimestamp == nil || c.GetLocked() {
		return
	}
	j, err := types.ParseJID(c.GetID())
	if err != nil {
		return
	}
	_ = d.rememberChatTimer(ctx, j, c.GetEphemeralExpiration(), time.Unix(c.GetEphemeralSettingTimestamp(), 0))
}
func (d *whatsappDevice) observeLiveTimer(ctx context.Context, e *events.Message) {
	if e == nil || e.SourceWebMsg != nil || e.Message == nil || !directJID(e.Info.Chat) {
		return
	}
	p := e.Message.GetProtocolMessage()
	if p != nil && p.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SETTING && p.EphemeralExpiration != nil {
		at := e.Info.Timestamp
		if p.EphemeralSettingTimestamp != nil {
			at = time.Unix(p.GetEphemeralSettingTimestamp(), 0)
		}
		_ = d.rememberChatTimer(ctx, e.Info.Chat, p.GetEphemeralExpiration(), at)
		return
	}
	// A primary phone can send its current setting separately from a setting
	// change. Use the original setting time, not the later delivery time.
	if p.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SYNC_RESPONSE {
		if d.validPrimaryTimerSync(ctx, e, p) {
			_ = d.rememberChatTimer(ctx, e.Info.Chat, p.GetEphemeralExpiration(), time.Unix(p.GetEphemeralSettingTimestamp(), 0))
		}
		return
	}
	// A timestamped, explicit expiration can establish an updated timer. An omitted
	// expiration on an individual message cannot establish its absence.
	c := actionPayloadContext(e.Message)
	if c != nil && c.Expiration != nil && c.EphemeralSettingTimestamp != nil && (c.GetExpiration() > 0 || d.ownExplicitTimerOff(e, c)) {
		_ = d.rememberChatTimer(ctx, e.Info.Chat, c.GetExpiration(), time.Unix(c.GetEphemeralSettingTimestamp(), 0))
	}
}

func (d *whatsappDevice) validPrimaryTimerSync(ctx context.Context, e *events.Message, p *waE2E.ProtocolMessage) bool {
	if p.EphemeralExpiration == nil || p.EphemeralSettingTimestamp == nil ||
		(p.GetDisappearingMode() != nil && (p.GetDisappearingMode().Trigger == nil || p.GetDisappearingMode().GetTrigger() != waE2E.DisappearingMode_CHAT_SETTING)) ||
		e.Info.IsGroup || !e.Info.IsFromMe || e.Info.Sender.Device != 0 ||
		e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension ||
		e.IsBotInvoke || e.IsGroupMentioned || e.IsSpoiler || e.IsEdit || e.Info.Edit != types.EditAttributeEmpty {
		return false
	}
	// A sync can arrive later than the corresponding setting change.
	// Evidence dated after the event cannot establish when the timer changed.
	if e.Info.Timestamp.IsZero() || time.Unix(p.GetEphemeralSettingTimestamp(), 0).After(e.Info.Timestamp.Add(time.Minute)) {
		return false
	}
	self := d.self.Load()
	sender, chat := e.Info.Sender.ToNonAD(), e.Info.Chat.ToNonAD()
	if self == nil || !directJID(sender) || (sender != self.jid && sender != self.lid) || chat == self.jid || chat == self.lid {
		return false
	}
	// An optional target must agree with the outer chat. Never apply a
	// chat-scoped timer from a self-chat envelope with an ambiguous target.
	targets := []string{p.GetKey().GetRemoteJID()}
	if meta := e.Info.DeviceSentMeta; meta != nil {
		targets = append(targets, meta.DestinationJID)
	}
	for _, target := range targets {
		if target == "" {
			continue
		}
		j, err := types.ParseJID(target)
		if err != nil || !directJID(j) || j.ToNonAD() == self.jid || j.ToNonAD() == self.lid {
			return false
		}
		if j.ToNonAD() == chat {
			continue
		}
		if d.directory == nil {
			return false
		}
		alt, err := d.knownAlternate(ctx, chat)
		if err != nil || alt != j.ToNonAD() {
			return false
		}
	}
	return true
}

// Only our own live device can supply an explicit zero in an ordinary
// message context. Incoming senders cannot clear the account's timer policy.
func (d *whatsappDevice) ownExplicitTimerOff(e *events.Message, c *waE2E.ContextInfo) bool {
	if c == nil || c.Expiration == nil || c.GetExpiration() != 0 || c.GetEphemeralSettingTimestamp() <= 0 ||
		len(c.GetEphemeralSharedSecret()) != 0 || c.GetDisappearingMode() != nil ||
		e.SourceWebMsg != nil || !e.Info.IsFromMe || e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 ||
		e.IsViewOnceV2Extension || e.IsBotInvoke || e.IsGroupMentioned || e.IsSpoiler || e.IsEdit {
		return false
	}
	self := d.self.Load()
	sender := e.Info.Sender.ToNonAD()
	return self != nil && !sender.IsEmpty() && (sender == self.jid || sender == self.lid)
}

func actionPayloadContext(m *waE2E.Message) *waE2E.ContextInfo {
	for _, v := range []proto.Message{m.GetExtendedTextMessage(), m.GetImageMessage(), m.GetVideoMessage(), m.GetDocumentMessage(), m.GetAudioMessage(), m.GetStickerMessage(), m.GetContactMessage(), m.GetLocationMessage(), m.GetEventMessage(), pollOf(m)} {
		if c := contentContext(v); c != nil {
			return c
		}
	}
	return nil
}
func (d *whatsappDevice) directChatTimer(ctx context.Context, j types.JID) (seconds uint32, known bool, err error) {

	if err = d.archive.initChatTimers(ctx); err != nil {
		return
	}
	other := j
	if d.directory != nil {
		alt, err := d.knownAlternate(ctx, j.ToNonAD())
		if err != nil {
			// A newer active timer may be stored under the alternate address.
			return 0, false, err
		}
		if !alt.IsEmpty() {
			if self := d.self.Load(); self != nil && (d.chatJID(j) == self.jid) != (d.chatJID(alt) == self.jid) {
				return 0, false, unavailable
			}
			other = alt
		}
	}
	err = d.archive.db.QueryRowContext(ctx, "SELECT seconds FROM chat_timers WHERE chat IN (?,?) ORDER BY changed DESC,seconds DESC LIMIT 1", d.archive.mac("timer", d.chatJID(j).String()), d.archive.mac("timer", d.chatJID(other).String())).Scan(&seconds)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return seconds, err == nil, err
}
func groupTimer(n *waBinary.Node) (uint32, error) {
	if n == nil {
		return 0, unavailable
	}
	g, ok := n.GetOptionalChildByTag("group")
	if !ok {
		return 0, unavailable
	}
	e, ok := g.GetOptionalChildByTag("ephemeral")
	if !ok {
		return 0, nil
	}
	a := e.AttrGetter()
	v := a.Uint64("expiration")
	if !a.OK() || v == 0 || v > 1<<32-1 {
		return 0, unavailable
	}
	return uint32(v), nil
}
func applyNativeTimer(m *waE2E.Message, seconds uint32) bool {
	if seconds == 0 {
		return false
	}
	if m.GetConversation() != "" {
		m.ExtendedTextMessage = &waE2E.ExtendedTextMessage{Text: m.Conversation}
		m.Conversation = nil
	}
	for _, v := range []proto.Message{m.GetExtendedTextMessage(), m.GetImageMessage(), m.GetVideoMessage(), m.GetDocumentMessage(), m.GetAudioMessage(), m.GetStickerMessage(), m.GetContactMessage(), m.GetLocationMessage(), m.GetEventMessage(), pollOf(m)} {
		if !v.ProtoReflect().IsValid() {
			continue
		}
		c := contentContext(v)
		if c == nil {
			c = &waE2E.ContextInfo{}
		}
		c.Expiration = proto.Uint32(seconds)
		contextForMessage(v, c)
		return true
	}
	return true
}
func (d *whatsappDevice) applyChatTimer(ctx context.Context, j types.JID, m *waE2E.Message) (protected bool, err error) {
	var seconds uint32
	if j.Server == types.GroupServer {
		if d.client == nil {
			return false, unavailable
		}
		// Read the same group settings as the SDK without caching participant
		// contact identifiers just to obtain the timer.
		n, e := d.client.DangerousInternals().SendGroupIQ(ctx, "get", j, waBinary.Node{Tag: "query", Attrs: waBinary.Attrs{"request": "interactive"}})
		if e != nil {
			return false, unavailable
		}
		seconds, err = groupTimer(n)
		if err != nil {
			return false, err
		}
		if err = d.rememberChatTimer(ctx, j, seconds, d.archive.now()); err != nil {
			return false, err
		}
	} else if directJID(j) {
		var known bool
		seconds, known, err = d.directChatTimer(ctx, j)
		if err != nil {
			return false, err
		}
		if !known {
			return true, nil
		}
	} else {
		return false, invalid
	}
	return applyNativeTimer(m, seconds), nil
}

func (d *whatsappDevice) skipUncertainOutgoing(ctx context.Context, e *events.Message) bool {
	if e == nil || !e.Info.IsFromMe {
		return false
	}
	if e.IsEphemeral || actionPayloadContext(e.Message).GetExpiration() > 0 {
		return true
	}
	j := d.chatJID(e.Info.Chat)
	if directJID(j) {
		seconds, known, err := d.directChatTimer(ctx, j)
		return err != nil || !known || seconds > 0
	}
	if j.Server == types.GroupServer {
		if err := d.archive.initChatTimers(ctx); err != nil {
			return true
		}
		var seconds uint32
		err := d.archive.db.QueryRowContext(ctx, "SELECT seconds FROM chat_timers WHERE chat=?", d.archive.mac("timer", j.String())).Scan(&seconds)
		return (err != nil && !errors.Is(err, sql.ErrNoRows)) || seconds > 0
	}
	return false
}

type timerAwareSent struct {
	sent
	ChatTimer           string  `json:"chat_timer"`
	DisappearingSeconds *uint32 `json:"disappearing_seconds,omitempty"`
}

func sendTimerState(protected bool, msg *waE2E.Message) (string, uint32) {
	if !protected {
		return "off", 0
	}
	if seconds := actionPayloadContext(msg).GetExpiration(); seconds > 0 {
		return "applied", seconds
	}
	return "unknown", 0
}
func (a *archive) initSendTimers(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS outgoing_timers(k TEXT PRIMARY KEY,state TEXT NOT NULL,seconds INTEGER NOT NULL); CREATE TRIGGER IF NOT EXISTS remove_outgoing_timer AFTER DELETE ON sends BEGIN DELETE FROM outgoing_timers WHERE k=OLD.key; END`)
	return err
}
func (a *archive) recordSendTimer(ctx context.Context, key, state string, seconds uint32) error {
	if err := a.initSendTimers(ctx); err != nil {
		return err
	}
	_, err := a.db.ExecContext(ctx, `INSERT OR REPLACE INTO outgoing_timers(k,state,seconds) SELECT ?,?,? WHERE EXISTS (SELECT 1 FROM sends WHERE key=?)`, key, state, seconds, key)
	return err
}
func (a *archive) decorateSendTimer(ctx context.Context, key string, s sent) any {
	if err := a.initSendTimers(ctx); err != nil {
		return s
	}
	var state string
	var seconds uint32
	if err := a.db.QueryRowContext(ctx, "SELECT state,seconds FROM outgoing_timers WHERE k=?", key).Scan(&state, &seconds); err != nil {
		return s
	}
	out := timerAwareSent{sent: s, ChatTimer: state}
	if state == "off" || state == "applied" {
		out.DisappearingSeconds = proto.Uint32(seconds)
	}
	return out
}
