package main

import (
	"context"
	"encoding/hex"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Only this grant's selected, short-lived poll or group event receives a
// message secret from an on-demand snapshot. Its secret never goes into SQLite.
type snapshotSecret struct{ record *actionRecord }

func (s snapshotSecret) GetMessageSecret(_ context.Context, j, sender types.JID, id string) ([]byte, types.JID, error) {
	r := s.record
	if r.info.Chat.ToNonAD() != j.ToNonAD() || r.info.Sender.ToNonAD() != sender.ToNonAD() || id != r.info.ID {
		return nil, types.EmptyJID, nil
	}
	return r.historySecret, r.info.Sender, nil
}
func (snapshotSecret) PutMessageSecret(context.Context, types.JID, types.JID, types.MessageID, []byte) error {
	return denied
}
func (snapshotSecret) PutMessageSecrets(context.Context, []store.MessageSecretInsert) error {
	return denied
}
func (d *whatsappDevice) actionCrypto(r *actionRecord) *whatsmeow.Client {
	if r == nil || len(r.historySecret) != 32 {
		return d.client
	}
	own := d.self.Load()
	if own == nil {
		return d.client
	}
	return &whatsmeow.Client{Store: &store.Device{ID: &own.jid, LID: own.lid, MsgSecrets: snapshotSecret{r}}}
}
func (d *whatsappDevice) snapshotParticipant(ctx context.Context, j types.JID, k *waCommon.MessageKey) string {
	if k == nil {
		return ""
	}
	if chat := k.GetRemoteJID(); chat != "" && chat != j.String() {
		return ""
	}
	person := j
	if k.GetFromMe() {
		own := d.self.Load()
		if own == nil {
			return ""
		}
		person = own.jid
		if !own.lid.IsEmpty() {
			person = own.lid
		}
	} else if j.Server == types.GroupServer {
		person, _ = types.ParseJID(k.GetParticipant())
	}
	return d.actionParticipant(ctx, person, types.EmptyJID)
}
func (d *whatsappDevice) actionParticipant(ctx context.Context, j, alternate types.JID) string {
	j = j.ToNonAD()
	if !directJID(j) {
		return ""
	}
	if alt := alternate.ToNonAD(); alt.Server == types.HiddenUserServer {
		j = alt
	} else if j.Server == types.DefaultUserServer && d.directory != nil {
		if lid, e := d.verifiedAlternate(ctx, j); e == nil && lid.jid.Server == types.HiddenUserServer {
			j = lid.jid
		}
	}
	return d.archive.mac("action-participant", j.String())
}
func (d *whatsappDevice) snapshotCounts(ctx context.Context, e *events.Message, r *actionRecord) {
	w := e.SourceWebMsg
	if w == nil {
		return
	}
	if r.summary.Kind == "poll" || r.summary.Kind == "event" {
		if secret := w.GetMessageSecret(); len(secret) == 32 {
			r.historySecret = append([]byte(nil), secret...)
		}
	}
	if w.Starred != nil {
		star := w.GetStarred()
		r.summary.Starred = &star
	}
	add := func(m *map[string]actionChoice, k *waCommon.MessageKey, at int64, values []string) {
		if at <= 0 || at > d.archive.now().Add(time.Minute).UnixMilli() {
			return
		}
		key := d.snapshotParticipant(ctx, e.Info.Chat, k)
		if key == "" {
			return
		}
		if *m == nil {
			*m = map[string]actionChoice{}
		}
		when := time.UnixMilli(at)
		if old, ok := (*m)[key]; ok && when.Before(old.at) {
			return
		}
		(*m)[key] = actionChoice{when, values}
	}
	for idx, v := range w.GetPollUpdates() {
		if idx >= 1000 || r.summary.Kind != "poll" {
			break
		}
		if v.GetVote() == nil || len(v.GetVote().GetSelectedOptions()) > 12 {
			continue
		}
		values := []string{}
		for _, hash := range v.GetVote().GetSelectedOptions() {
			if len(hash) == 32 {
				values = append(values, hex.EncodeToString(hash))
			}
		}
		at := v.GetSenderTimestampMS()
		if at == 0 {
			at = v.GetServerTimestampMS()
		}
		add(&r.votes, v.GetPollUpdateMessageKey(), at, values)
	}
	for idx, v := range w.GetReactions() {
		if idx >= 1000 {
			break
		}
		if !actionTextOK(v.GetText(), 0, 32) {
			continue
		}
		var values []string
		if v.GetText() != "" {
			values = []string{v.GetText()}
		}
		add(&r.reactions, v.GetKey(), v.GetSenderTimestampMS(), values)
	}
	for idx, v := range w.GetEventResponses() {
		if idx >= 1000 || r.summary.Kind != "event" {
			break
		}
		val := ""
		switch v.GetEventResponseMessage().GetResponse() {
		case waE2E.EventResponseMessage_GOING:
			val = "going"
		case waE2E.EventResponseMessage_NOT_GOING:
			val = "not_going"
		case waE2E.EventResponseMessage_MAYBE:
			val = "maybe"
		default:
			continue
		}
		add(&r.responses, v.GetEventResponseMessageKey(), v.GetTimestampMS(), []string{val})
	}
}
