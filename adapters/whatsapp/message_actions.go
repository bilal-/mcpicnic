package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"go.mau.fi/whatsmeow/appstate"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func (d *whatsappDevice) actionTarget(ctx context.Context, grant, id, address string) (types.JID, error) {
	if address != "" {
		j, err := types.ParseJID(address)
		if err == nil && (directJID(j) || j.Server == types.GroupServer) {
			return d.chatJID(j), nil
		}
		return types.EmptyJID, invalid
	}
	if j, ok := d.actionWindowJID(actionScope{grant, id}); ok {
		return d.chatJID(j), nil
	}
	if j, found := d.historyChatJID(grant, id); found {
		return d.chatJID(j), nil
	}
	identity := d.self.Load()
	if identity == nil {
		return types.EmptyJID, unavailable
	}
	mapped, err := d.archive.target(ctx, id, identity.jid.String())
	if err != nil {
		return types.EmptyJID, err
	}
	j, err := types.ParseJID(mapped)
	if err != nil || (!directJID(j) && j.Server != types.GroupServer) {
		return types.EmptyJID, missing
	}
	return d.chatJID(j), nil
}
func (d *whatsappDevice) executeMessageAction(ctx context.Context, grant, op string, in opInput) (any, error) {
	if !actionReadOnly(op) {
		return d.sendAction(ctx, grant, op, in)
	}
	j, err := d.actionTarget(ctx, grant, in.Conversation, in.directoryJID)
	var savedWatch bool
	if in.shareHistoryRef && !in.StartPollTest && contactHistoryFollowup(op) && (err == nil || errors.Is(err, missing)) {
		// Prefer the ordinary source for a known message. A restricted
		// read may reuse a saved or contact-derived watch under its own grant.
		ordinaryRecord := false
		if err == nil && in.MessageID != "" {
			_, lookupErr := d.findActionRecord(grant, d.archive.threadID(j.String()), in.MessageID)
			ordinaryRecord = lookupErr == nil
		}
		if !ordinaryRecord {
			target, lookupErr := d.savedRichWindowTarget(ctx, grant, in.Conversation)
			if lookupErr == nil {
				j, grant, err, savedWatch = target, d.savedItemGrant(grant), nil, true
			} else if !errors.Is(lookupErr, missing) && err != nil {
				return nil, lookupErr
			} else if contactGrant, ok := d.activeContactHistoryGrant(grant, op, in); ok {
				j, err = d.actionTarget(ctx, contactGrant, in.Conversation, in.directoryJID)
				grant = contactGrant
			}
		}
	}
	if err != nil {
		return nil, err
	}
	cid := d.archive.threadID(j.String())
	switch op {
	case "whatsapp_list_message_items":
		if in.StartPollTest && !directJID(j) {
			return nil, invalid
		}
		scope := actionScope{grant, cid}
		if !savedWatch {
			scope, err = d.openActionWindow(grant, j, true)
			if err != nil {
				return nil, err
			}
		}
		page := d.actionItems(scope, in.Limit, in.StarredOnly)
		if test := d.phonePollTestFor(scope, in.StartPollTest); test != nil {
			page["poll_test"] = test
		}
		if directJID(j) {
			seconds, known, err := d.directChatTimer(ctx, j)
			if err == nil {
				switch {
				case !known:
					page["outgoing_retention"] = "requires_timer_evidence"
				case seconds > 0:
					page["outgoing_retention"] = "excluded_by_timer"
				default:
					page["outgoing_retention"] = "eligible_if_non_disappearing"
				}
			}
		}
		return page, nil
	case "whatsapp_poll_results":
		rec, err := d.findActionRecord(grant, cid, in.MessageID)
		if err != nil {
			return nil, err
		}
		if rec.summary.Kind != "poll" {
			return nil, wrongKind
		}
		d.watchActionPoll(grant, cid, in.MessageID)
		return actionPollResults(rec), nil
	case "whatsapp_download_media":
		rec, err := d.findActionRecord(grant, cid, in.MessageID)
		if err != nil {
			return nil, err
		}
		if rec.media == nil {
			return nil, wrongKind
		}
		timed, cancel := mediaContext(ctx, in)
		defer cancel()
		result, err := downloadActionMedia(timed, d.client, rec.media)
		if err != nil {
			return nil, err
		}
		// The message may have been deleted for everyone while downloading.
		if after, err := d.findActionRecord(grant, cid, in.MessageID); err != nil || after.media == nil {
			return nil, missing
		}
		return result, nil
	}
	return nil, missing
}
func actionPollResults(rec *actionRecord) map[string]any {
	counts := make([]map[string]any, 0, len(rec.summary.Options))
	for _, option := range rec.summary.Options {
		hash := sha256.Sum256([]byte(option))
		key := hex.EncodeToString(hash[:])
		n := 0
		for _, vote := range rec.votes {
			if slices.Contains(vote.values, key) {
				n++
			}
		}
		counts = append(counts, map[string]any{"label": option, "votes": n})
	}
	return map[string]any{"coverage": "partial", "question": rec.summary.Text, "options": counts}
}
func actionQuoted(r *actionRecord) *waE2E.Message {
	if r.summary.Kind == "text" {
		return &waE2E.Message{Conversation: proto.String(r.summary.Text)}
	}
	// WhatsApp resolves the original from its stanza and author. Avoid embedding
	// private attachment pointers, contact data or earlier quoted context.
	s := r.summary.Text
	if s == "" {
		s = r.summary.Kind
	}
	return &waE2E.Message{Conversation: proto.String(s)}
}
func actionForward(r *actionRecord) (*waE2E.Message, error) {
	score := r.forwardScore
	if score < ^uint32(0) {
		score++
	}
	c := &waE2E.ContextInfo{IsForwarded: proto.Bool(true), ForwardingScore: proto.Uint32(score)}
	if r.summary.Kind == "text" {
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(r.summary.Text), ContextInfo: c}}, nil
	}
	if r.media != nil {
		a, ok := attachmentFrom(r.media)
		if !ok || !validDirectPath(a.attachment.GetDirectPath()) || len(a.attachment.GetMediaKey()) != 32 {
			return nil, missing
		}
		contextForMessage(a.attachment, c)
		return a.message, nil
	}
	// Polls, events, locations and contacts cannot be forwarded.
	return nil, wrongKind
}
func (d *whatsappDevice) prepareAction(ctx context.Context, grant, op string, in opInput) (types.JID, *waE2E.Message, *actionRecord, error) {
	j, err := d.actionTarget(ctx, grant, in.Conversation, in.directoryJID)
	if err != nil {
		return types.EmptyJID, nil, nil, err
	}
	if op == "whatsapp_create_event" {
		if j.Server != types.GroupServer {
			return j, nil, nil, invalid
		}
		m, err := buildGroupEvent(in)
		return j, m, nil, err
	}
	if op == "whatsapp_send_contact" {
		name := strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,").Replace(in.DisplayName)
		card := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:" + name + "\r\nN:;" + name + ";;;\r\nTEL;TYPE=CELL:" + in.PhoneNumber + "\r\nEND:VCARD"
		return j, &waE2E.Message{ContactMessage: &waE2E.ContactMessage{DisplayName: proto.String(in.DisplayName), Vcard: proto.String(card)}}, nil, nil
	}
	if op == "whatsapp_send_location" {
		return j, &waE2E.Message{LocationMessage: &waE2E.LocationMessage{DegreesLatitude: proto.Float64(in.Latitude), DegreesLongitude: proto.Float64(in.Longitude), Name: proto.String(in.PlaceName), Address: proto.String(in.PlaceAddress)}}, nil, nil
	}
	if op == "whatsapp_create_poll" {
		return j, d.client.BuildPollCreation(in.Question, in.Options, in.MaxChoices), nil, nil
	}
	if op == "whatsapp_send_media" {
		m, err := uploadActionMedia(ctx, d.client, in)
		return j, m, nil, err
	}
	r, err := d.findActionRecord(grant, d.archive.threadID(j.String()), in.MessageID)
	if err != nil {
		return j, nil, nil, err
	}
	sender := r.info.Sender
	if sender.IsEmpty() && !r.info.IsFromMe {
		return j, nil, nil, missing
	}
	switch op {
	case "whatsapp_respond_to_event":
		if r.summary.Kind != "event" {
			return j, nil, nil, wrongKind
		}
		if j.Server != types.GroupServer {
			return j, nil, nil, invalid
		}
		m, err := d.buildRSVP(ctx, r, in.RSVP)
		return j, m, r, err
	case "whatsapp_star_message":
		return j, nil, r, nil
	case "whatsapp_pin_message":
		if r.info.IsFromMe {
			sender = types.EmptyJID
		}
		typ := waE2E.PinInChatMessage_PIN_FOR_ALL
		if in.DurationHours == 0 {
			typ = waE2E.PinInChatMessage_UNPIN_FOR_ALL
		}
		m := &waE2E.Message{PinInChatMessage: &waE2E.PinInChatMessage{Key: d.client.BuildMessageKey(j, sender, r.info.ID), Type: typ.Enum(), SenderTimestampMS: proto.Int64(d.archive.now().UnixMilli())}, MessageContextInfo: &waE2E.MessageContextInfo{MessageAddOnDurationInSecs: proto.Uint32(uint32(in.DurationHours * 3600))}}
		return j, m, r, nil
	case "whatsapp_send_reply":
		q := &waE2E.ContextInfo{StanzaID: proto.String(r.info.ID), Participant: proto.String(sender.ToNonAD().String()), QuotedMessage: actionQuoted(r)}
		return j, &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(in.Text), ContextInfo: q}}, r, nil
	case "whatsapp_forward_message":
		dst, err := d.actionTarget(ctx, grant, in.Target, "")
		if err != nil {
			return j, nil, nil, err
		}
		m, err := actionForward(r)
		return dst, m, r, err
	case "whatsapp_edit_message":
		if !r.info.IsFromMe {
			return j, nil, nil, denied
		}
		if r.summary.Kind != "text" {
			return j, nil, nil, wrongKind
		}
		if d.archive.now().Sub(r.info.Timestamp) > whatsmeow.EditWindow {
			return j, nil, nil, invalid
		}
		return j, d.client.BuildEdit(j, r.info.ID, &waE2E.Message{Conversation: proto.String(in.Text)}), r, nil
	case "whatsapp_revoke_message":
		if !r.info.IsFromMe {
			return j, nil, nil, denied
		}
		return j, d.client.BuildRevoke(j, types.EmptyJID, r.info.ID), r, nil
	case "whatsapp_react":
		if r.info.IsFromMe {
			sender = types.EmptyJID
		}
		return j, d.client.BuildReaction(j, sender, r.info.ID, in.Emoji), r, nil
	case "whatsapp_vote_poll":
		if r.summary.Kind != "poll" {
			return j, nil, nil, wrongKind
		}
		if r.summary.Selectable > 0 && len(in.Options) > r.summary.Selectable {
			return j, nil, nil, invalid
		}
		for _, v := range in.Options {
			if !slices.Contains(r.summary.Options, v) {
				return j, nil, nil, invalid
			}
		}
		m, err := d.actionCrypto(r).BuildPollVote(ctx, &r.info, in.Options)
		if err != nil {
			return j, nil, nil, unavailable
		}
		return j, m, r, nil
	}
	return j, nil, nil, missing
}
func actionHasPayload(op string) bool {
	switch op {
	case "whatsapp_send_reply", "whatsapp_forward_message", "whatsapp_create_poll", "whatsapp_send_media", "whatsapp_send_location", "whatsapp_send_contact", "whatsapp_create_event":
		return true
	}
	return false
}
func (d *whatsappDevice) sendAction(ctx context.Context, grant, op string, in opInput) (any, error) {
	return d.sendActionWith(ctx, grant, op, in, d.client != nil && d.Status() == "ready", func(ctx context.Context, j types.JID, m *waE2E.Message, src *actionRecord) (whatsmeow.SendResponse, error) {
		if op == "whatsapp_star_message" {
			err := d.client.SendAppState(ctx, appstate.BuildStar(j, src.info.Sender.ToNonAD(), src.info.ID, src.info.IsFromMe, in.Starred))
			return whatsmeow.SendResponse{ID: src.info.ID, Timestamp: d.archive.now()}, err
		}
		return d.client.SendMessage(ctx, j, m)
	}, d.applyChatTimer)
}
func (d *whatsappDevice) sendActionWith(ctx context.Context, grant, op string, in opInput, ready bool, dispatch func(context.Context, types.JID, *waE2E.Message, *actionRecord) (whatsmeow.SendResponse, error), timerPolicy ...func(context.Context, types.JID, *waE2E.Message) (bool, error)) (any, error) {
	a := d.archive
	// Key reuse across text and rich sends on this account is a conflict.
	key := a.mac("send", grant, in.Key)
	input, err := json.Marshal(in.actionInput)
	if err != nil {
		return nil, invalid
	}
	fp := a.mac("message-action", op, in.Conversation, in.MessageID, in.Text, string(input))
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := a.now()
	if _, err = tx.ExecContext(ctx, "DELETE FROM sends WHERE created<?", now.Add(-dedupAge).Unix()); err != nil {
		return nil, err
	}
	var stored, result string
	err = tx.QueryRowContext(ctx, "SELECT fingerprint,result FROM sends WHERE key=?", key).Scan(&stored, &result)
	if err == nil {
		if stored != fp {
			return nil, conflicting
		}
		if result == "" {
			return nil, uncertain
		}
		_ = tx.Rollback()
		return a.decorateSendTimer(ctx, key, sent{"accepted", result}), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// An expired directory handle may only recover a reserved result.
	if in.directoryExpired {
		return nil, missing
	}
	if !ready {
		return nil, accountOffline
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sends").Scan(&count); err != nil {
		return nil, err
	}
	if count >= dedupCount {
		return nil, unavailable
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO sends(key,fingerprint,result,created) VALUES(?,?,'',?)", key, fp, now.Unix()); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	dispatchCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	j, msg, src, err := d.prepareAction(dispatchCtx, grant, op, in)
	protected := false
	hasPolicy := actionHasPayload(op) && len(timerPolicy) > 0
	if err == nil && hasPolicy {
		protected, err = timerPolicy[0](dispatchCtx, j, msg)
	}
	if err != nil {
		// Validation or upload failed before the chat send. A retry can try again.
		clearCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_, _ = a.db.ExecContext(clearCtx, "DELETE FROM sends WHERE key=? AND fingerprint=? AND result=''", key, fp)
		return nil, err
	}
	resp, err := dispatch(dispatchCtx, j, msg, src)
	if err != nil || resp.ID == "" {
		return nil, uncertain
	}
	opaque := a.messageID(j.String(), resp.ID)
	saveCtx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	var receiptThread, receiptScope any
	if op != "whatsapp_star_message" {
		receiptThread = a.threadID(j.String())
		receiptScope = receiptAudience(j.String())
	}
	if _, err = a.db.ExecContext(saveCtx, "UPDATE sends SET result=?, receipt_thread=?, receipt_audience=? WHERE key=?", opaque, receiptThread, receiptScope, key); err != nil {
		return nil, uncertain
	}
	out := sent{"accepted", opaque}
	if hasPolicy {
		state, seconds := sendTimerState(protected, msg)
		if err = a.recordSendTimer(saveCtx, key, state, seconds); err != nil {
			return nil, uncertain
		}
		if protected {
			return a.decorateSendTimer(saveCtx, key, out), nil
		}
	}
	switch op {
	case "whatsapp_star_message":
		d.setObservedStar(j, src.info.ID, in.Starred)
	case "whatsapp_revoke_message":
		d.removeIndexed(saveCtx, j.String(), src.info.ID)
		d.forgetHistoryMessage(j, src.info.ID)
		d.removeActionItems(j, src.info.ID, time.Time{})
	case "whatsapp_edit_message":
		d.removeIndexed(saveCtx, j.String(), src.info.ID)
		d.forgetHistoryMessage(j, src.info.ID)
		content := &waE2E.Message{Conversation: proto.String(in.Text)}
		d.updateActionText(saveCtx, j, src.info.ID, content, &events.Message{Info: src.info, Message: content})

	default:
		if _, err = d.openActionWindow(grant, j, false); err == nil {
			sender := resp.Sender.ToNonAD()
			if sender.IsEmpty() {
				if identity := d.self.Load(); identity != nil {
					sender = identity.jid
					if j.Server == types.HiddenUserServer && !identity.lid.IsEmpty() {
						sender = identity.lid
					}
				}
			}
			ev := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: sender, IsFromMe: true, IsGroup: j.Server == types.GroupServer}, Timestamp: resp.Timestamp, ID: resp.ID}, Message: msg}
			if ev.Info.Timestamp.IsZero() {
				ev.Info.Timestamp = now
			}
			d.observeActionMessage(saveCtx, grant, ev, true)
			if op == "whatsapp_send_reply" || op == "whatsapp_forward_message" {
				d.indexEvent(saveCtx, ev)
			}
		}
	}
	return a.decorateSendTimer(saveCtx, key, out), nil
}
