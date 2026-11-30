package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type receiptEvidence struct {
	State      string `json:"state"`
	ObservedAt string `json:"observed_at,omitempty"`
	Audience   string `json:"audience"`
	Coverage   string `json:"coverage"`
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

// A lookup subscribes only the specified, known outgoing message. No participant
// identity, raw provider ID or message text is retained in the watch.
func (a *archive) messageReceipt(ctx context.Context, thread, id string) (receiptEvidence, error) {
	out := receiptEvidence{State: "unknown", Audience: "unknown", Coverage: "partial"}
	now := a.now()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	// Use the same account, conversation and opaque message ID for every lookup.
	var level int
	var observed sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT audience,level,observed FROM receipt_watches WHERE message=? AND thread=? AND expires>?", id, thread, now.UnixMilli()).Scan(&out.Audience, &level, &observed)
	if err == nil {
		switch level {
		case 1:
			out.State = "accepted"
		case 2:
			out.State = "delivered"
		case 3:
			out.State = "read"
		}
		if observed.Valid {
			out.ObservedAt = time.UnixMilli(observed.Int64).UTC().Format(time.RFC3339Nano)
		}
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	// Successful sends remain verifiable for the normal retry retention window.
	err = tx.QueryRowContext(ctx, "SELECT receipt_audience FROM sends WHERE result=? AND receipt_thread=? AND created>=? LIMIT 1", id, thread, now.Add(-dedupAge).Unix()).Scan(&out.Audience)
	if err == nil {
		level = 1
		out.State = "accepted"
	} else if errors.Is(err, sql.ErrNoRows) {
		var jid string
		err = tx.QueryRowContext(ctx, "SELECT jid FROM messages WHERE id=? AND thread=? AND outgoing=1 AND ts>=?", id, thread, now.Add(-historyAge).UnixMilli()).Scan(&jid)
		if errors.Is(err, sql.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out.Audience = receiptAudience(jid)
	} else {
		return out, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM receipt_watches WHERE expires<=?", now.UnixMilli()); err != nil {
		return out, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO receipt_watches(message,thread,audience,level,expires)
		VALUES(?,?,?,?,?)`, id, thread, out.Audience, level, now.Add(historyAge).UnixMilli())
	if err != nil {
		return out, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM receipt_watches WHERE message IN (SELECT message FROM receipt_watches ORDER BY expires DESC,rowid DESC LIMIT -1 OFFSET ?)", historyCount)
	if err != nil {
		return out, err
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
			_, err := d.archive.db.ExecContext(ctx, `UPDATE receipt_watches SET level=?,observed=?
				WHERE message=? AND thread=? AND expires>? AND level<?`,
				level, receipt.Timestamp.UnixMilli(), d.archive.messageID(jid, rawID), d.archive.threadID(jid), now.UnixMilli(), level)
			if err != nil {
				return
			}
		}
	}
}
