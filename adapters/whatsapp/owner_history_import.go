package main

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
)

// Protected/deleted identifiers are opaque and live only for this one pairing
// window. Chunks can arrive out of order.
type ownerHistoryBlocks struct {
	chats, messages map[string]bool
	direct, all     bool
}

func (b *ownerHistoryBlocks) block(key string, chat bool) {
	if b.chats == nil {
		b.chats = map[string]bool{}
		b.messages = map[string]bool{}
	}
	if len(b.chats)+len(b.messages) >= 8192 {
		b.all = true
		return
	}
	if chat {
		b.chats[key] = true
	} else {
		b.messages[key] = true
	}
}
func (d *whatsappDevice) scheduleOwnerPairOfferLocked(p *pairingHistoryOffers, id string, n *waE2E.HistorySyncNotification) {
	if !d.ownerImportEnabled() || n.GetOriginalMessageID() != "" || len(p.ownerSeen) >= 64 || p.ownerSeen[id] {
		return
	}
	peer := d.historyPeer()
	inline := len(n.GetInitialHistBootstrapInlinePayload()) > 0
	if !inline && (peer == nil || !validDirectPath(n.GetDirectPath()) || len(n.GetMediaKey()) != 32 || len(n.GetFileSHA256()) != 32 || len(n.GetFileEncSHA256()) != 32) {
		return
	}
	// Keep at most two compressed inline offers process-wide. Larger batches of
	// download locators can safely wait on the existing bounded work queue.
	slot := historyDownloadQueue
	if inline {
		slot = historyDownloadSlots
	}
	select {
	case slot <- struct{}{}:
	default:
		return
	}
	if p.ownerSeen == nil {
		p.ownerSeen = make(map[string]bool)
	}
	p.ownerSeen[id] = true
	go func() {
		defer func() { <-slot }()
		ctx, cancel := context.WithTimeout(p.ctx, 45*time.Second)
		defer cancel()
		if !inline {
			select {
			case historyDownloadSlots <- struct{}{}:
				defer func() { <-historyDownloadSlots }()
			case <-ctx.Done():
				return
			}
		}
		blob, err := decodeHistoryChunk(ctx, peer, n)
		if err != nil && !inline && temporaryPairDownload(err) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			blob, err = decodeHistoryChunk(ctx, peer, n)
		}
		if err != nil || blob.SyncType == nil || int32(blob.GetSyncType()) != int32(n.GetSyncType()) {
			return
		}
		_ = d.importOwnerChunk(ctx, p, blob)
	}()
}

func (d *whatsappDevice) importOwnerChunk(ctx context.Context, p *pairingHistoryOffers, blob *waHistorySync.HistorySync) (err error) {
	d.ownerHistoryMu.Lock()
	defer d.ownerHistoryMu.Unlock()
	if !d.ownerImportEnabled() || !d.archive.now().Before(p.until) || p.ctx.Err() != nil || ctx.Err() != nil || p.ownerBlocks.all {
		return nil
	}
	box, err := d.archive.ownerCipher(true)
	if err != nil {
		return err
	}
	tx, err := d.archive.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	pairs := snapshotPairs(blob)
	now := d.archive.now()
	writer := ownerHistoryWriter{ctx: ctx, tx: tx, box: box, d: d, blocks: &p.ownerBlocks, now: now, days: d.ownerHistoryPolicy.Load().TextDays}
	defer func() {
		// If a known privacy/deletion signal could not commit, do not leave the
		// previous readable version behind after a disconnect or failed chunk.
		if err != nil && writer.privacyChanged {
			_ = tx.Rollback()
			if d.purgeOwnerHistoryLocked(context.Background()) != nil {
				d.ownerHistoryPolicy.Store(nil)
			}
			p.ownerBlocks.all = true
		}
	}()
	for _, c := range blob.GetConversations() {
		if err = ctx.Err(); err != nil {
			return err
		}
		j, err := types.ParseJID(c.GetID())
		if err != nil || j.Device != 0 || j.User == "" || len(j.User) > 128 || (!directJID(j) && j.Server != types.GroupServer) {
			continue
		}
		alt := d.snapshotAlternate(pairs, c, j)
		candidate, listed := pairs[j]
		ambiguous := listed && (candidate.IsEmpty() || alt.IsEmpty())
		if err = writer.conversation(c, d.chatJID(j), alt, ambiguous); err != nil {
			return err
		}
		if p.ownerBlocks.all {
			if _, err = tx.ExecContext(ctx, "DELETE FROM owner_history"); err != nil {
				return err
			}
			break
		}
	}
	// Keep newest eligible texts across chunks. The same chat/ID delivered in a
	// duplicate chunk cannot extend the original expiry.
	if _, err = tx.ExecContext(ctx, `DELETE FROM owner_history WHERE id IN (SELECT id FROM owner_history WHERE kind='text' ORDER BY ts DESC,id DESC LIMIT -1 OFFSET ?)`, ownerHistoryLimit); err != nil {
		return err
	}
	if p.ctx.Err() != nil || !d.archive.now().Before(p.until) {
		return context.Canceled
	}
	return tx.Commit()
}

type ownerHistoryWriter struct {
	privacyChanged bool
	ctx            context.Context
	tx             *sql.Tx
	box            cipher.AEAD
	d              *whatsappDevice
	blocks         *ownerHistoryBlocks
	now            time.Time
	days           int
}

func (w *ownerHistoryWriter) conversation(c *waHistorySync.Conversation, j, alternate types.JID, ambiguous bool) error {
	a := w.d.archive
	id := a.threadID(j.String())
	alt := ""
	if !alternate.IsEmpty() {
		alt = a.threadID(w.d.chatJID(alternate).String())
		if alt == id {
			alt = ""
		}
	}
	direct := directJID(j)
	if direct && alt != "" {
		var conflicts bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM owner_history WHERE kind='chat' AND peer!='' AND ((id=? AND peer!=?) OR (id=? AND peer!=?) OR (peer=? AND id!=?) OR (peer=? AND id!=?)))`, id, alt, alt, id, id, alt, alt, id).Scan(&conflicts); err != nil {
			return err
		}
		ambiguous = ambiguous || conflicts
	}
	if c.GetLocked() || c.GetEphemeralExpiration() != 0 || c.GetIsParentGroup() || ambiguous || w.blocks.chats[id] || alt != "" && w.blocks.chats[alt] {
		w.privacyChanged = true
		w.blocks.block(id, true)
		if alt != "" {
			w.blocks.block(alt, true)
		}
		if direct && (alt == "" || ambiguous) {
			w.blocks.direct = true
			_, err := w.tx.ExecContext(w.ctx, "DELETE FROM owner_history WHERE direct=1")
			return err
		}
		return deleteOwnerChat(w.ctx, w.tx, id, alt, direct)
	}
	if direct && w.blocks.direct {
		return nil
	}

	// WhatsApp can report the same DM under its PN in one chunk and LID
	// in the next. Keep the existing public conversation ID and native text
	// identity stable when the authenticated mapping identifies that row.
	var canonical, priorPeer string
	var priorData []byte
	var expiry int64
	err := w.tx.QueryRowContext(w.ctx, `SELECT id,expires,peer,data FROM owner_history
 WHERE kind='chat' AND (id IN (?,?) OR (peer!='' AND peer=?))
 ORDER BY (id=?) DESC LIMIT 1`, id, alt, id, id).Scan(&canonical, &expiry, &priorPeer, &priorData)
	address := j.String()
	label := c.GetDisplayName()
	if label == "" {
		label = c.GetName()
	}
	if err == nil {
		prev, e := openHistoryRow(w.box, canonical, priorData)
		if e != nil {
			return e
		}
		address = prev.Address
		if label == "" {
			label = prev.Label
		}
		if canonical != id {
			alt, id = id, canonical
		}
	}
	if label == "" {
		label = "Chat " + id[:6]
	}
	label = bounded(label, 192)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !exists {
		var count int
		if err = w.tx.QueryRowContext(w.ctx, "SELECT COUNT(*) FROM owner_history WHERE kind='chat' AND expires>?", w.now.UnixMilli()).Scan(&count); err != nil {
			return err
		}
		if count >= ownerHistoryLimit {
			return nil
		}
		expiry = w.now.Add(ownerChatAge).UnixMilli()
	} else if expiry <= w.now.UnixMilli() {
		return nil
	}
	if alt == "" {
		alt = priorPeer
	}
	data, err := sealHistory(w.box, id, savedHistoryRow{Address: address, Label: label})
	if err != nil {
		return err
	}
	if _, err = w.tx.ExecContext(w.ctx, `INSERT INTO owner_history VALUES(?,'chat',?,?,?,'',0,?,?) ON CONFLICT(id) DO UPDATE SET peer=excluded.peer,data=excluded.data`, id, id, alt, direct, expiry, data); err != nil {
		return err
	}
	for _, entry := range c.GetMessages() {
		msg := entry.GetMessage()
		key := msg.GetKey()
		if key == nil || key.GetID() == "" || len(key.GetID()) > 256 {
			continue
		}
		matches := func(raw string) bool {
			return raw == "" || raw == c.GetID() || (!alternate.IsEmpty() && raw == alternate.String())
		}
		if !matches(key.GetRemoteJID()) {
			continue
		}
		pm := msg.GetMessage().GetProtocolMessage()
		deleted := ""
		if pm != nil && (pm.GetType() == waE2E.ProtocolMessage_REVOKE || pm.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT) {
			if matches(pm.GetKey().GetRemoteJID()) {
				deleted = pm.GetKey().GetID()
			}
		} else if msg.GetRevokeMessageTimestamp() != 0 || msg.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE {
			deleted = key.GetID()
		}
		if deleted != "" && len(deleted) <= 256 {
			w.privacyChanged = true
			token := a.ownerNativeToken(j, deleted)
			w.blocks.block(token, false)
			if _, err = w.tx.ExecContext(w.ctx, "DELETE FROM owner_history WHERE token=? AND kind IN ('anchor','text')", token); err != nil {
				return err
			}
			continue
		}
		token := a.ownerNativeToken(j, key.GetID())
		if w.blocks.messages[token] || msg.GetMessageTimestamp() == 0 || msg.GetMessageTimestamp() > uint64(w.now.Add(time.Minute).Unix()) {
			continue
		}
		body := historicalBody(msg)
		if body == "" {
			continue
		}
		at := time.Unix(int64(msg.GetMessageTimestamp()), 0)
		row := savedHistoryRow{Address: j.String(), Native: key.GetID(), FromMe: key.GetFromMe()}
		anchorID := a.mac("owner-chat-anchor", id)
		// Only a key goes into the catalogue, even when its source text is old.
		data, err := sealHistory(w.box, anchorID, row)
		if err != nil {
			return err
		}
		if _, err = w.tx.ExecContext(w.ctx, `INSERT INTO owner_history VALUES(?,'anchor',?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET peer=excluded.peer,token=excluded.token,ts=excluded.ts,data=excluded.data WHERE excluded.ts<owner_history.ts`, anchorID, id, alt, direct, token, at.UnixMilli(), expiry, data); err != nil {
			return err
		}
		if w.days == 0 || !at.Add(time.Duration(w.days)*24*time.Hour).After(w.now) {
			continue
		}
		row.Sender = bounded(msg.GetPushName(), 192)
		row.SenderAddress = j.String()
		if j.Server == types.GroupServer {
			participant := key.GetParticipant()
			if participant == "" {
				participant = msg.GetParticipant()
			}
			if sender, err := types.ParseJID(participant); err == nil && directJID(sender) {
				row.SenderAddress = sender.ToNonAD().String()
			} else {
				row.SenderAddress = ""
			}
		}
		if row.Sender == "" {
			row.Sender = "Participant"
		}
		if key.GetFromMe() {
			row.Sender = "You"
			if self := w.d.self.Load(); self != nil {
				row.SenderAddress = self.jid.String()
			}
		}
		row.Body = bounded(body, 16384)
		mid := a.messageID(address, key.GetID())
		data, err = sealHistory(w.box, mid, row)
		if err != nil {
			return err
		}
		if _, err = w.tx.ExecContext(w.ctx, `INSERT OR IGNORE INTO owner_history VALUES(?,'text',?,?,?,?,?,?,?)`, mid, id, alt, direct, token, at.UnixMilli(), min(expiry, at.Add(time.Duration(w.days)*24*time.Hour).UnixMilli()), data); err != nil {
			return err
		}
	}
	return nil
}
