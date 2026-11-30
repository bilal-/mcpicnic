package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const receiptWindow = 5 * time.Minute

type receiptEvidence struct {
	WatchingSince  string `json:"watching_since,omitempty"`
	RecipientScope string `json:"recipient_scope,omitempty"`
	State          string `json:"state"`
	ObservedAt     string `json:"observed_at,omitempty"`
	Audience       string `json:"audience"`
	Coverage       string `json:"coverage"`
}

// Mark the direction of newly indexed messages using provider metadata. A contact's
// display name can be "You", so it must never count as proof of an outgoing message.
func (a *archive) initReceipts(ctx context.Context) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == 0 {
		_, err = tx.ExecContext(ctx, `
			ALTER TABLE messages ADD COLUMN outgoing INTEGER NOT NULL DEFAULT 0;
			ALTER TABLE sends ADD COLUMN receipt_thread TEXT;
			ALTER TABLE sends ADD COLUMN receipt_audience TEXT;
			CREATE INDEX sends_receipt ON sends(result,receipt_thread);
			CREATE TABLE receipt_watches(
				message TEXT PRIMARY KEY, thread TEXT NOT NULL, audience TEXT NOT NULL,
				level INTEGER NOT NULL DEFAULT 0, observed INTEGER, expires INTEGER NOT NULL
			);
			CREATE INDEX receipt_expiry ON receipt_watches(expires);
			PRAGMA user_version=1;`)
		if err != nil {
			return err
		}
	}
	// v1 watches predate grant ownership. Leave them to expire without replaying
	// their evidence into a new authorization.
	_, err = tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS receipt_windows(
			grant_key TEXT NOT NULL, message TEXT NOT NULL, thread TEXT NOT NULL,
			level INTEGER NOT NULL, observed INTEGER, started INTEGER NOT NULL, expires INTEGER NOT NULL,
			PRIMARY KEY(grant_key,message,thread)
		);
		CREATE INDEX IF NOT EXISTS receipt_window_event ON receipt_windows(message,thread,expires);
		CREATE INDEX IF NOT EXISTS receipt_window_expiry ON receipt_windows(expires);
		CREATE TRIGGER IF NOT EXISTS clear_text_receipt AFTER DELETE ON messages
			BEGIN DELETE FROM receipt_windows WHERE message=OLD.id AND thread=OLD.thread; END;
		CREATE TRIGGER IF NOT EXISTS clear_send_receipt AFTER DELETE ON sends
			BEGIN DELETE FROM receipt_windows WHERE message=OLD.result AND thread=OLD.receipt_thread; END;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func receiptAudience(jid string) string {
	address, err := types.ParseJID(jid)
	if err != nil {
		return "unknown"
	}
	switch address.Server {
	case types.GroupServer:
		return "group"
	case types.DefaultUserServer, types.HiddenUserServer:
		return "direct"
	default:
		return "unknown"
	}
}

// Only identifiers and the remaining lifetime leave an active rich-item window.
type receiptSource struct {
	chat  types.JID
	until time.Time
}

func (d *whatsappDevice) richReceiptSource(grant, thread, alt, id string) receiptSource {
	state := &d.actions
	state.mu.Lock()
	defer state.mu.Unlock()
	now := d.archive.now()
	state.prune(now)
	for scope, w := range state.windows {
		if scope.grant != grant || (scope.chat != thread && scope.chat != alt &&
			(w.alternate.IsEmpty() || d.archive.threadID(w.alternate.String()) != thread)) {
			continue
		}
		r := w.records[id]
		if r == nil || !r.info.IsFromMe {
			continue
		}
		j := d.chatJID(r.info.Chat)
		if !w.matchesJID(j) || d.archive.messageID(j.String(), r.info.ID) != id {
			continue
		}
		until := r.expires
		if w.expires.Before(until) {
			until = w.expires
		}
		return receiptSource{j, until}
	}
	return receiptSource{}
}

// A lookup subscribes only the specified, known outgoing message. No participant
// identity, raw provider ID or message text is retained in the watch.
func (a *archive) messageReceipt(ctx context.Context, grant, thread, id string) (receiptEvidence, error) {
	return a.messageReceiptWithSource(ctx, grant, thread, id, receiptSource{})
}

func (a *archive) messageReceiptWithSource(ctx context.Context, grant, thread, id string, rich receiptSource) (receiptEvidence, error) {
	out := receiptEvidence{State: "unknown", Audience: "unknown", RecipientScope: "unknown", Coverage: "partial"}
	now := a.now()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	level := 0
	var sourceTime int64
	// Recheck provenance even for a previously observed receipt. A message from
	// another chat, an incoming message, and an unknown message reveal no evidence.
	err = tx.QueryRowContext(ctx, "SELECT receipt_audience,created FROM sends WHERE result=? AND receipt_thread=? AND created>=? LIMIT 1", id, thread, now.Add(-dedupAge).Unix()).Scan(&out.Audience, &sourceTime)
	var sourceExpiry time.Time
	if err == nil {
		level = 1
		sourceExpiry = time.Unix(sourceTime, 0).Add(dedupAge)
	} else if errors.Is(err, sql.ErrNoRows) {
		var jid string
		err = tx.QueryRowContext(ctx, "SELECT jid,ts FROM messages WHERE id=? AND thread=? AND outgoing=1 AND ts>=?", id, thread, now.Add(-historyAge).UnixMilli()).Scan(&jid, &sourceTime)
		switch {
		case err == nil:
			out.Audience = receiptAudience(jid)
			sourceExpiry = time.UnixMilli(sourceTime).Add(historyAge)
		case !errors.Is(err, sql.ErrNoRows):
			return out, err
		case !rich.chat.IsEmpty() && rich.until.After(now) && a.threadID(rich.chat.String()) == thread:
			out.Audience = receiptAudience(rich.chat.String())
			sourceExpiry = rich.until
		default:
			return out, nil
		}
	} else {
		return out, err
	}
	switch out.Audience {
	case "group":
		out.RecipientScope = "at_least_one"
	case "direct":
		out.RecipientScope = "individual"
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM receipt_windows WHERE expires<=?", now.UnixMilli()); err != nil {
		return out, err
	}
	expires := now.Add(receiptWindow)
	if sourceExpiry.Before(expires) {
		expires = sourceExpiry
	}
	key := a.mac("receipt-grant", grant)
	var started int64
	var observed sql.NullInt64
	err = tx.QueryRowContext(ctx, `INSERT INTO receipt_windows(grant_key,message,thread,level,started,expires)
		VALUES(?,?,?,?,?,?) ON CONFLICT(grant_key,message,thread) DO UPDATE SET expires=excluded.expires
		RETURNING level,observed,started`, key, id, thread, level, now.UnixMilli(), expires.UnixMilli()).Scan(&level, &observed, &started)
	if err != nil {
		return out, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM receipt_windows WHERE rowid IN (
		SELECT rowid FROM receipt_windows ORDER BY expires DESC,rowid DESC LIMIT -1 OFFSET ?)`, historyCount)
	if err != nil {
		return out, err
	}
	out.WatchingSince = time.UnixMilli(started).UTC().Format(time.RFC3339Nano)
	if observed.Valid {
		out.ObservedAt = time.UnixMilli(observed.Int64).UTC().Format(time.RFC3339Nano)
	}
	switch level {
	case 1:
		out.State = "accepted"
	case 2:
		out.State = "delivered"
	case 3:
		out.State = "read"
	}
	return out, tx.Commit()
}

func (d *whatsappDevice) observeReceipt(ctx context.Context, receipt *events.Receipt) {
	identity := d.self.Load()
	if receipt == nil || identity == nil || receipt.IsFromMe || receipt.Sender.IsEmpty() {
		return
	}
	sender := receipt.Sender.ToNonAD()
	if sender == identity.jid || sender == identity.lid {
		return
	}
	level := 0
	switch receipt.Type {
	case types.ReceiptTypeDelivered:
		level = 2
	case types.ReceiptTypeRead:
		level = 3
	default:
		return
	}
	chat := d.chatJID(receipt.Chat)
	if receiptAudience(chat.String()) == "unknown" {
		return
	}
	now := d.archive.now()
	if receipt.Timestamp.IsZero() || receipt.Timestamp.After(now.Add(time.Minute)) || receipt.Timestamp.Before(now.Add(-historyAge)) {
		return
	}
	// A direct chat can be addressed by either the LID or phone JID. Only use an
	// alternate the provider attached to this same direct receipt.
	chats := []types.JID{chat}
	if chat.Server != types.GroupServer && sender == chat && !receipt.SenderAlt.IsEmpty() {
		alt := receipt.SenderAlt.ToNonAD()
		if alt != chat && receiptAudience(alt.String()) == "direct" {
			chats = append(chats, alt)
		}
	}
	for _, address := range chats {
		jid := address.String()
		for _, rawID := range receipt.MessageIDs {
			if rawID == "" {
				continue
			}
			// UPDATE only. A receipt for an untracked message never creates a row.
			_, err := d.archive.db.ExecContext(ctx, `UPDATE receipt_windows SET level=?,observed=?
				WHERE message=? AND thread=? AND expires>? AND level<?`,
				level, receipt.Timestamp.UnixMilli(), d.archive.messageID(jid, rawID), d.archive.threadID(jid), now.UnixMilli(), level)
			if err != nil {
				return
			}
		}
	}
}
