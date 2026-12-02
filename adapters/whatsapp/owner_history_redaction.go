package main

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// This content-free crash fence lives separately from SQLite. Restore purges
// the encrypted import if an invalidation could not finish before shutdown.
const ownerRedacting = "owner-history.redacting"

func (a *archive) syncOwnerDirectory() error {
	dir, err := os.Open(a.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func (a *archive) startOwnerRedaction() error {
	f, err := os.OpenFile(filepath.Join(a.dir, ownerRedacting), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return a.syncOwnerDirectory()
}
func (a *archive) finishOwnerRedaction() error {
	err := os.Remove(filepath.Join(a.dir, ownerRedacting))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return a.syncOwnerDirectory()
}
func (d *whatsappDevice) restoreOwnerHistory(ctx context.Context, policy ownerHistoryPolicy) error {
	d.ownerHistoryMu.Lock()
	defer d.ownerHistoryMu.Unlock()
	_, err := os.Stat(filepath.Join(d.archive.dir, ownerRedacting))
	if err == nil {
		if err = d.purgeOwnerHistoryLocked(ctx); err != nil {
			return err
		}
		if err = d.archive.finishOwnerRedaction(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.ownerHistoryPolicy.Store(&policy)
	return nil
}
func (w *ownerHistoryWriter) markPrivacyChange() error {
	if w.privacyChanged {
		return nil
	}
	w.privacyChanged = true
	return w.d.archive.startOwnerRedaction()
}

func (b *ownerHistoryBlocks) unresolvedOpposite(j types.JID) bool {
	if j.Server == types.HiddenUserServer {
		return b.unresolvedPN
	}
	return b.unresolvedLID
}
func (d *whatsappDevice) removeOwnerChat(ctx context.Context, tx *sql.Tx, b *ownerHistoryBlocks, j types.JID, alt string) error {
	id := d.archive.threadID(j.String())
	// A previously imported authenticated alias is sufficient even when the
	// latest event or the device's own directory has only one address.
	if directJID(j) && alt == "" {
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN id=? THEN peer ELSE id END FROM owner_history
   WHERE kind='chat' AND peer!='' AND (id=? OR peer=?) LIMIT 1`, id, id, id).Scan(&alt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	b.block(id, true)
	if alt != "" {
		b.block(alt, true)
	}
	if directJID(j) && alt == "" {
		if j.Server == types.HiddenUserServer {
			b.unresolvedLID = true
		} else {
			b.unresolvedPN = true
		}
		rows, err := tx.QueryContext(ctx, "SELECT id,data FROM owner_history WHERE kind='chat' AND direct=1 AND peer=''")
		if err != nil {
			return err
		}
		var uncertain []string
		var boxErr error
		var box cipher.AEAD
		// Decrypt only the small catalogue rows with unverified aliases, never
		// text bodies. Same-address-domain peers can be ruled out by their IDs.
		for rows.Next() {
			var other string
			var data []byte
			if err = rows.Scan(&other, &data); err != nil {
				break
			}
			if box == nil {
				box, boxErr = d.archive.ownerCipher(false)
				if boxErr != nil {
					break
				}
			}
			row, e := openHistoryRow(box, other, data)
			if e != nil {
				boxErr = e
				break
			}
			peer, e := types.ParseJID(row.Address)
			if e != nil {
				boxErr = e
				break
			}
			if (peer.Server == types.HiddenUserServer) != (j.Server == types.HiddenUserServer) {
				uncertain = append(uncertain, other)
			}
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if err = errors.Join(err, boxErr, rowErr); err != nil {
			return err
		}
		for _, other := range uncertain {
			if _, err = tx.ExecContext(ctx, "DELETE FROM owner_history WHERE chat=?", other); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `WITH targets AS MATERIALIZED (SELECT chat FROM owner_history WHERE kind='chat' AND (chat IN (?,?) OR (peer!='' AND peer IN (?,?)))) DELETE FROM owner_history WHERE chat IN (SELECT chat FROM targets)`, id, alt, id, alt)
	return err
}

// Scope and delete under the same mutex used to commit imported chunks.
// Jobs already downloading retain their original pairing window and see its
// tombstones before they can reinsert an edited message or cleared chat.
func (d *whatsappDevice) redactOwnerRows(apply func(context.Context, *sql.Tx, *ownerHistoryBlocks) error) {
	if !d.ownerImportEnabled() {
		return
	}
	d.historical.mu.Lock()
	p := d.historical.pairOffers
	d.ownerHistoryMu.Lock()
	d.historical.mu.Unlock()
	defer d.ownerHistoryMu.Unlock()
	if !d.ownerImportEnabled() {
		return
	}
	b := &ownerHistoryBlocks{}
	if p != nil {
		b = &p.ownerBlocks
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := d.archive.startOwnerRedaction()
	if err == nil {
		tx, e := d.archive.db.BeginTx(ctx, nil)
		if e == nil {
			e = apply(ctx, tx, b)
			if e == nil && b.all {
				_, e = tx.ExecContext(ctx, "DELETE FROM owner_history")
			}
			if e == nil {
				e = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
		err = e
	}
	if err == nil {
		err = d.archive.finishOwnerRedaction()
	}
	if err != nil {
		b.all = true
		_ = d.purgeOwnerHistoryLocked(context.Background())
		// Leave the fence for next startup even if fallback key removal succeeded.
		d.ownerHistoryPolicy.Store(nil)
	}
}
func (d *whatsappDevice) forgetOwnerItem(j types.JID, native string, wholeChat bool) {
	if !d.ownerImportEnabled() || j.IsEmpty() {
		return
	}
	j = d.chatJID(j)
	alt := ""
	if wholeChat && directJID(j) {
		if other := d.historyRetryAddress(context.Background(), j); !other.IsEmpty() {
			alt = d.archive.threadID(other.String())
		}
	}
	d.redactOwnerRows(func(ctx context.Context, tx *sql.Tx, b *ownerHistoryBlocks) error {
		if wholeChat {
			return d.removeOwnerChat(ctx, tx, b, j, alt)
		}
		token := d.archive.ownerNativeToken(j, native)
		b.block(token, false)
		_, err := tx.ExecContext(ctx, "DELETE FROM owner_history WHERE token=? AND kind IN ('anchor','text')", token)
		return err
	})
}

// Keep one expiring availability reason alongside the pairing import. This is
// owner-local state, with no chat IDs, contents, event counts or activity log.
func clearImportedDirectChats(ctx context.Context, tx *sql.Tx, now time.Time, reason string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM owner_history WHERE direct=1"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO owner_history(id,kind,chat,peer,direct,token,ts,expires,data)
        VALUES('direct-reset','direct-reset','','',0,'',0,?,?)`, now.Add(ownerChatAge).UnixMilli(), []byte(reason))
	return err
}

func (d *whatsappDevice) forgetOwnerScope(directOnly bool) {
	d.redactOwnerRows(func(ctx context.Context, tx *sql.Tx, b *ownerHistoryBlocks) error {
		if directOnly {
			b.direct = true
			return clearImportedDirectChats(ctx, tx, d.archive.now(), "blocklist_refresh")
		}
		b.all = true
		return nil
	})
}
func (d *whatsappDevice) observeOwnerBlocks(e *events.Blocklist) {
	if !d.ownerImportEnabled() {
		return
	}
	if e.Action != events.BlocklistActionDefault || len(e.Changes) == 0 {
		d.forgetOwnerScope(true)
		return
	}
	for _, change := range e.Changes {
		if change.Action == events.BlocklistChangeActionUnblock {
			continue
		}
		j := d.chatJID(change.JID)
		if change.Action != events.BlocklistChangeActionBlock || !directJID(j) || j.User == "" {
			d.forgetOwnerScope(true)
			return
		}
		d.forgetOwnerItem(j, "", true)
	}
}
func (d *whatsappDevice) mightHaveLeftGroup(members []types.JID) bool {
	self := d.self.Load()
	for _, member := range members {
		j := member.ToNonAD()
		if self == nil || j.User == "" || !directJID(j) || j == self.jid || j == self.lid {
			return true
		}
		if j.Server == types.HiddenUserServer && self.lid.IsEmpty() || j.Server != types.HiddenUserServer && self.jid.IsEmpty() {
			return true
		}
	}
	return false
}
