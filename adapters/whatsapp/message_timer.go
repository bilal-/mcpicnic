package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Persist only a link-specific HMAC of the address, the setting, and its clock.
func (d *whatsappDevice) rememberChatTimer(ctx context.Context, j types.JID, seconds uint32, at time.Time) error {
	return d.archive.withTimerWrite(func() error { return d.writeChatTimer(ctx, d.archive.db, j, int64(seconds), at) })
}

func (d *whatsappDevice) observeLiveTimer(ctx context.Context, e *events.Message) {
	if e == nil || e.SourceWebMsg != nil || e.Message == nil || !directJID(e.Info.Chat) {
		return
	}
	p := e.Message.GetProtocolMessage()
	if p != nil && p.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SETTING && (p.EphemeralExpiration != nil || p.GetAfterReadDuration() > 0) {
		at := e.Info.Timestamp
		if p.EphemeralSettingTimestamp != nil {
			at = time.Unix(p.GetEphemeralSettingTimestamp(), 0)
		}
		d.observeProtocolTimer(ctx, e.Info.Chat, p, at)
		return
	}
	// A primary phone can send its current setting separately from a setting
	// change. Use the original setting time, not the later delivery time.
	if p.GetType() == waE2E.ProtocolMessage_EPHEMERAL_SYNC_RESPONSE {
		if d.validPrimaryTimerSync(ctx, e, p) {
			d.observeProtocolTimer(ctx, e.Info.Chat, p, time.Unix(p.GetEphemeralSettingTimestamp(), 0))
		}
		return
	}
	// A timestamped, explicit expiration can establish an updated timer. An omitted
	// expiration on an individual message cannot establish its absence.
	c := actionPayloadContext(e.Message)
	if c != nil && c.EphemeralSettingTimestamp != nil {
		at := time.Unix(c.GetEphemeralSettingTimestamp(), 0)
		if c.GetAfterReadDuration() > 0 {
			_ = d.rememberUnsupportedChatTimer(ctx, e.Info.Chat, at)
		} else if c.Expiration != nil && (c.GetExpiration() > 0 || d.ownExplicitTimerOff(e, c)) {
			_ = d.rememberChatTimer(ctx, e.Info.Chat, c.GetExpiration(), at)
		}
	}
}

func (d *whatsappDevice) observeProtocolTimer(ctx context.Context, j types.JID, p *waE2E.ProtocolMessage, at time.Time) {
	if p.GetAfterReadDuration() > 0 {
		_ = d.rememberUnsupportedChatTimer(ctx, j, at)
	} else {
		_ = d.rememberChatTimer(ctx, j, p.GetEphemeralExpiration(), at)
	}
}

func (d *whatsappDevice) validPrimaryTimerSync(ctx context.Context, e *events.Message, p *waE2E.ProtocolMessage) bool {
	if (p.EphemeralExpiration == nil && p.GetAfterReadDuration() == 0) || p.EphemeralSettingTimestamp == nil ||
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
	if c == nil || c.Expiration == nil || c.GetExpiration() != 0 || c.GetEphemeralSettingTimestamp() <= 0 || c.GetAfterReadDuration() != 0 ||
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
func (d *whatsappDevice) directChatTimer(ctx context.Context, j types.JID) (uint32, bool, error) {
	return d.directChatTimerAt(ctx, j, d.archive.now())
}

// A later transition to off cannot authorize retaining a delayed outgoing
// message. A currently active or unsupported setting still protects it.
func (d *whatsappDevice) directChatTimerAt(ctx context.Context, j types.JID, at time.Time) (seconds uint32, known bool, err error) {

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
	version := d.archive.timers.version.Load()
	if version%2 != 0 {
		return 0, false, unavailable
	}
	var recorded sql.NullInt64
	err = d.readChatTimer(ctx, j, other, at, &recorded)
	if err != nil || version != d.archive.timers.version.Load() || (!recorded.Valid && d.archive.timers.cutoff.Load() != 0) || recorded.Int64 < 0 || recorded.Int64 >= unsupportedChatTimer {
		return 0, false, unavailable
	}
	return uint32(recorded.Int64), recorded.Valid, nil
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

// A primary-device copy can carry an explicit expiration for this message even
// when it has no timestamp for a chat setting change. Never write that evidence
// to chat_timers or reuse it for a different send.
func (d *whatsappDevice) phoneMessageExplicitlyNonDisappearing(ctx context.Context, e *events.Message) bool {
	c := actionPayloadContext(e.Message)
	if c == nil || c.Expiration == nil || c.GetExpiration() != 0 || c.EphemeralSettingTimestamp != nil ||
		len(c.GetEphemeralSharedSecret()) != 0 || c.GetDisappearingMode() != nil || c.GetAfterReadDuration() != 0 ||
		len(c.ProtoReflect().GetUnknown()) != 0 || c.GetIsForwarded() || c.GetForwardingScore() != 0 || c.GetQuotedMessage() != nil {
		return false
	}
	if e.SourceWebMsg != nil || !e.Info.IsFromMe || e.Info.IsGroup || e.Info.Sender.Device != 0 ||
		e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension || e.IsEdit ||
		e.IsSpoiler || e.IsGroupMentioned || e.IsBotInvoke || e.Info.Edit != types.EditAttributeEmpty {
		return false
	}
	self := d.self.Load()
	from := e.Info.Sender.ToNonAD()
	if self == nil || from.IsEmpty() || (from != self.jid && from != self.lid) {
		return false
	}
	copy := e.RawMessage.GetDeviceSentMessage()
	meta := e.Info.DeviceSentMeta
	if copy == nil || meta == nil || copy.GetMessage() != e.Message || !onlyPayload(e.RawMessage, "deviceSentMessage") ||
		len(copy.ProtoReflect().GetUnknown()) != 0 || e.RawMessage.GetMessageContextInfo().GetMessageAddOnDurationInSecs() > 0 ||
		copy.GetDestinationJID() != meta.DestinationJID {
		return false
	}
	dest, err := types.ParseJID(meta.DestinationJID)
	if err != nil || dest.IsEmpty() || !directJID(dest) || dest != dest.ToNonAD() {
		return false
	}
	chat := e.Info.Chat.ToNonAD()
	if dest != chat && d.historyRetryAddress(ctx, chat) != dest {
		return false
	}
	if !singleTimerPayload(e.Message) {
		return false
	}
	if v4 := e.Message.GetPollCreationMessageV4(); v4 != nil {
		return len(v4.ProtoReflect().GetUnknown()) == 0 && singleTimerPayload(v4.GetMessage()) && directPoll(v4.GetMessage()) != nil
	}
	return true
}

// Only the context on a single unwrapped payload describes that item. Extra
// content fields cannot supply a timer for a neighboring poll or text.
func singleTimerPayload(m *waE2E.Message) bool {
	if m == nil || len(m.ProtoReflect().GetUnknown()) != 0 || m.GetMessageContextInfo().GetMessageAddOnDurationInSecs() > 0 {
		return false
	}
	n := 0
	m.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if field.Name() != "messageContextInfo" {
			n++
		}
		return n <= 1
	})
	return n == 1
}

func (d *whatsappDevice) skipUncertainOutgoing(ctx context.Context, e *events.Message) bool {
	if e == nil || !e.Info.IsFromMe {
		return false
	}
	c := actionPayloadContext(e.Message)
	if e.IsEphemeral || c.GetExpiration() > 0 || c.GetAfterReadDuration() > 0 {
		return true
	}
	j := d.chatJID(e.Info.Chat)
	if directJID(j) {
		if e.Info.Timestamp.IsZero() || e.Info.Timestamp.After(d.archive.now().Add(time.Minute)) {
			return true
		}
		seconds, known, err := d.directChatTimerAt(ctx, j, e.Info.Timestamp)
		if err != nil || seconds > 0 {
			return true
		}
		return !known && !d.phoneMessageExplicitlyNonDisappearing(ctx, e)
	}
	if j.Server == types.GroupServer {
		version := d.archive.timers.version.Load()
		if version%2 != 0 {
			return true
		}
		var seconds uint32
		err := d.archive.db.QueryRowContext(ctx, "SELECT seconds FROM chat_timers WHERE chat=?", d.archive.mac("timer", j.String())).Scan(&seconds)
		return version != d.archive.timers.version.Load() || (err != nil && (d.archive.timers.cutoff.Load() != 0 || !errors.Is(err, sql.ErrNoRows))) || seconds > 0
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
