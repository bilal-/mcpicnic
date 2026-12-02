package main

import (
	"context"
	"database/sql"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

// Above the provider's maximum ordinary expiration; wins a same-clock tie.
// An after-read timer cannot be safely converted into a send-time duration.
const unsupportedChatTimer int64 = 1 << 32

func (d *whatsappDevice) rememberUnsupportedChatTimer(ctx context.Context, j types.JID, at time.Time) error {
	return d.archive.withTimerWrite(func() error { return d.writeChatTimer(ctx, d.archive.db, j, unsupportedChatTimer, at) })
}

type timerWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (d *whatsappDevice) timerKey(j types.JID) string {
	return d.archive.mac("timer", d.chatJID(j).String())
}

func (d *whatsappDevice) writeChatTimer(ctx context.Context, db timerWriter, j types.JID, seconds int64, at time.Time) error {
	if (!directJID(j) && j.Server != types.GroupServer) || j.User == "" || at.Before(time.Unix(1, 0)) || at.After(d.archive.now().Add(time.Minute)) {
		return nil
	}
	if cutoff := d.archive.timers.cutoff.Load(); cutoff != 0 && at.UnixMilli() <= cutoff {
		// Do not repopulate cleared clocks from an old pairing or late packet.
		return nil
	}
	_, err := db.ExecContext(ctx, `INSERT INTO chat_timers(chat,seconds,changed) VALUES(?,?,?)
		ON CONFLICT(chat) DO UPDATE SET seconds=excluded.seconds,changed=excluded.changed
		WHERE excluded.changed>chat_timers.changed OR (excluded.changed=chat_timers.changed AND excluded.seconds>chat_timers.seconds)`,
		d.timerKey(j), seconds, at.UnixMilli())
	return err
}

// Consult both clocks when WhatsApp reported one chat under two addresses.
// The SDK directory can supply the pair, or the authenticated conversation
// can supply it. Inconsistent or re-bound pairs yield no usable clock.
func (d *whatsappDevice) readChatTimer(ctx context.Context, native, sdkAlternate types.JID, at time.Time, seconds *sql.NullInt64) error {
	return d.archive.db.QueryRowContext(ctx, `
		WITH candidate AS (
			SELECT ?1 AS native, COALESCE(NULLIF(?2,?1), link.peer, ?1) AS other, link.peer AS peer
			FROM (SELECT 1) LEFT JOIN chat_timer_peers link ON link.chat=?1
		)
		SELECT CASE WHEN (candidate.peer IS NULL AND reverse.peer IS NULL)
			OR (candidate.peer=other AND other!='' AND reverse.peer=native)
			THEN (SELECT CASE WHEN seconds=0 AND changed>?4 THEN ?3 ELSE seconds END
				FROM chat_timers WHERE chat IN (native,other)
				ORDER BY changed DESC,seconds DESC LIMIT 1)
			ELSE ?3 END
		FROM candidate LEFT JOIN chat_timer_peers reverse ON reverse.chat=other`,
		d.timerKey(native), d.timerKey(sdkAlternate), unsupportedChatTimer, at.UnixMilli()).Scan(seconds)
}

// A contradictory bundle must never leave an older “off” clock usable
// through the former address. Only mark timer identities already known to
// this linked account. An opposite address still pointing here then fails
// the reciprocal check in readChatTimer as well.
func (d *whatsappDevice) invalidateTimerPair(ctx context.Context, db timerWriter, j, alternate types.JID) error {
	a, b := d.timerKey(j), d.timerKey(j)
	if !alternate.IsEmpty() {
		b = d.timerKey(alternate)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO chat_timer_peers(chat,peer)
		SELECT chat,'' FROM chat_timers WHERE chat IN (?1,?2)
		UNION SELECT chat,'' FROM chat_timer_peers WHERE chat IN (?1,?2) OR peer IN (?1,?2)
		ON CONFLICT(chat) DO UPDATE SET peer=''`, a, b)
	return err
}

func (d *whatsappDevice) writeConversationTimer(ctx context.Context, tx *sql.Tx, c *waHistorySync.Conversation, alt types.JID) error {
	if c == nil || c.GetLocked() || c.GetIsParentGroup() || (c.EphemeralExpiration == nil && c.GetAfterReadDuration() == 0) {
		return nil
	}
	j, err := types.ParseJID(canonicalHistoryAddress(c.GetID()))
	if err != nil || j.User == "" || j != j.ToNonAD() || j.String() != canonicalHistoryAddress(c.GetID()) || (!directJID(j) && j.Server != types.GroupServer) {
		return nil
	}
	at := time.Unix(c.GetEphemeralSettingTimestamp(), 0)
	seconds := int64(c.GetEphemeralExpiration())
	if c.GetAfterReadDuration() != 0 {
		seconds = unsupportedChatTimer
	}
	if at.Before(time.Unix(1, 0)) || at.After(d.archive.now().Add(time.Minute)) {
		if seconds == 0 {
			return nil
		}
		// An undated protective signal can invalidate cached “off”, but
		// cannot safely set a native outgoing expiry or clear protection.
		seconds, at = unsupportedChatTimer, d.archive.now()
	}
	if cutoff := d.archive.timers.cutoff.Load(); cutoff != 0 && at.UnixMilli() <= cutoff {
		return nil
	}
	if directJID(j) && !alt.IsEmpty() && !snapshotPhoneAddress(j.String(), j.Server).IsEmpty() &&
		!snapshotPhoneAddress(alt.String(), alt.Server).IsEmpty() && alt.Server != j.Server && directJID(alt) && d.chatJID(alt) != d.chatJID(j) {
		// The caller supplies only a pair verified for this exact conversation.
		// Store keyed timer lookup tokens, never the provider identifiers.
		_, err = tx.ExecContext(ctx, `INSERT INTO chat_timer_peers(chat,peer) VALUES(?1,?2),(?2,?1)
			ON CONFLICT(chat) DO UPDATE SET peer='' WHERE chat_timer_peers.peer!=excluded.peer`,
			d.timerKey(j), d.timerKey(alt))
		if err != nil {
			return err
		}
	}
	return d.writeChatTimer(ctx, tx, j, seconds, at)
}

func (d *whatsappDevice) observeConversationTimer(ctx context.Context, c *waHistorySync.Conversation, alt types.JID) {
	if c == nil || c.EphemeralExpiration == nil && c.GetAfterReadDuration() == 0 {
		return
	}
	_ = d.archive.withTimerWrite(func() error {
		tx, err := d.archive.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = d.writeConversationTimer(ctx, tx, c, alt); err != nil {
			return err
		}
		return tx.Commit()
	})
}
