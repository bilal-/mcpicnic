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
	chats, messages             map[string]bool
	direct, all                 bool
	unresolvedPN, unresolvedLID bool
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

// Compressed inline data stays in the provider's event until admitted. At
// most two such payloads are retained by workers process-wide, including
// any currently decoding. Locators use the existing bounded metadata queue.
var ownerInlineSlots = make(chan struct{}, 2)

type ownerImportTurn struct {
	admitted chan struct{}
	done     chan struct{}
}

func waitOwnerTurn(ctx context.Context, prior chan struct{}) bool {
	if prior == nil {
		return ctx.Err() == nil
	}
	select {
	case <-prior:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// Register each ID and its predecessor under the history lock. Under
// pressure the provider callback itself waits for capacity, without keeping
// the lock, cloning payloads or creating a goroutine for each waiting event.
// Jobs within a pairing download and commit in notification order.
func (d *whatsappDevice) scheduleOwnerPairOfferLocked(p *pairingHistoryOffers, id string, n *waE2E.HistorySyncNotification) {
	if d.ownerClosing || !d.ownerImportEnabled() || len(p.ownerSeen) >= 64 || p.ownerSeen[id] {
		return
	}
	peer := d.historyPeer()
	inline := len(n.GetInitialHistBootstrapInlinePayload()) > 0
	if !inline && (peer == nil || !validDirectPath(n.GetDirectPath()) || len(n.GetMediaKey()) != 32 || len(n.GetFileSHA256()) != 32 || len(n.GetFileEncSHA256()) != 32) {
		return
	}
	if p.ownerSeen == nil {
		p.ownerSeen = make(map[string]bool)
	}
	p.ownerSeen[id] = true
	prior := p.ownerTail
	turn := ownerImportTurn{admitted: make(chan struct{}), done: make(chan struct{})}
	p.ownerTail = turn
	// Close sets ownerClosing under the same lock before waiting for all
	// registered callbacks and workers to release their account resources.
	d.ownerWork.Add(1)
	d.historical.mu.Unlock()
	defer d.historical.mu.Lock()
	defer close(turn.admitted)
	budget := historyDownloadQueue
	if inline {
		budget = ownerInlineSlots
	}
	if waitOwnerTurn(p.ctx, prior.admitted) {
		select {
		case budget <- struct{}{}:
			go func() {
				defer d.ownerWork.Done()
				defer close(turn.done)
				defer func() { <-budget }()
				if waitOwnerTurn(p.ctx, prior.done) {
					d.processOwnerPairOffer(p, peer, n, inline)
				}
			}()
			return
		case <-p.ctx.Done():
		}
	}
	close(turn.done)
	d.ownerWork.Done()
}

func (d *whatsappDevice) processOwnerPairOffer(p *pairingHistoryOffers, peer historyPeer, n *waE2E.HistorySyncNotification, inline bool) {
	select {
	case historyDownloadSlots <- struct{}{}:
		defer func() { <-historyDownloadSlots }()
	case <-p.ctx.Done():
		return
	}
	// The network timeout starts once this job owns a decoder. Time spent
	// queued is bounded by the pairing window, without expiring burst items.
	ctx, cancel := context.WithTimeout(p.ctx, 45*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return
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
}

func (d *whatsappDevice) importOwnerChunk(ctx context.Context, p *pairingHistoryOffers, blob *waHistorySync.HistorySync) (err error) {
	d.ownerHistoryMu.Lock()
	defer d.ownerHistoryMu.Unlock()
	if !d.ownerImportEnabled() || !d.archive.now().Before(p.until) || p.ctx.Err() != nil || ctx.Err() != nil || p.ownerBlocks.all {
		return nil
	}
	bearing, protective := pairingClockEvidence(blob)
	if bearing || len(p.ownerPairs) != 0 {
		return d.archive.withTimerBatch(&protective, func() error { return d.importOwnerRows(ctx, p, blob, &protective) })
	}
	return d.importOwnerRows(ctx, p, blob, &protective)
}

func (d *whatsappDevice) importOwnerRows(ctx context.Context, p *pairingHistoryOffers, blob *waHistorySync.HistorySync, protective *bool) (err error) {
	box, err := d.archive.ownerCipher(true)
	if err != nil {
		return err
	}
	tx, err := d.archive.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current := snapshotPairs(blob)
	pairs := p.mergeOwnerPairs(current)
	now := d.archive.now()
	writer := ownerHistoryWriter{pairs: pairs, protective: protective, ctx: ctx, tx: tx, box: box, d: d, blocks: &p.ownerBlocks, now: now, days: d.ownerHistoryPolicy.Load().TextDays}
	defer func() {
		// If a known privacy/deletion signal could not commit, do not leave the
		// previous readable version behind after a disconnect or failed chunk.
		if writer.privacyChanged && err == nil {
			err = d.archive.finishOwnerRedaction()
		}
		if err != nil && writer.privacyChanged {
			_ = tx.Rollback()
			if d.purgeOwnerHistoryLocked(context.Background()) != nil {
				d.ownerHistoryPolicy.Store(nil)
			}
			p.ownerBlocks.all = true
		}
	}()
	if err = writer.applyPairUpdates(current); err != nil {
		return err
	}

	for _, c := range blob.GetConversations() {
		if err = ctx.Err(); err != nil {
			return err
		}
		j, err := types.ParseJID(canonicalHistoryAddress(c.GetID()))
		if err != nil || j.Device != 0 || j.User == "" || len(j.User) > 128 || (!directJID(j) && j.Server != types.GroupServer) {
			continue
		}
		alt := d.snapshotAlternate(pairs, c, j)
		candidate, listed := pairs[j]
		ambiguous := listed && (candidate.IsEmpty() || alt.IsEmpty() || alt != candidate)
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
	pairs          snapshotPhonePairs
	protective     *bool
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
	blocked := w.blocks.chats[id] || (alt != "" && w.blocks.chats[alt]) || (direct && w.blocks.direct)
	if (c.GetEphemeralExpiration() != 0 || c.GetAfterReadDuration() != 0) && !blocked && !ambiguous {
		if err := w.d.writeConversationTimer(w.ctx, w.tx, c, alternate); err != nil {
			return err
		}
	}
	if c.GetLocked() || c.GetEphemeralExpiration() != 0 || c.GetAfterReadDuration() != 0 || c.GetIsParentGroup() || ambiguous || w.blocks.chats[id] || alt != "" && w.blocks.chats[alt] {
		if err := w.markPrivacyChange(); err != nil {
			return err
		}
		if ambiguous {
			*w.protective = true
			if err := w.d.invalidateTimerPair(w.ctx, w.tx, j, alternate); err != nil {
				return err
			}
			w.blocks.direct = true
			return clearImportedDirectChats(w.ctx, w.tx, w.now, "conflicting_addresses")
		}
		return w.d.removeOwnerChat(w.ctx, w.tx, w.blocks, j, alt)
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
	if direct && alt == "" && priorPeer == "" && w.blocks.unresolvedOpposite(j) {
		return nil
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
	if c.EphemeralExpiration != nil && !alternate.IsEmpty() {
		*w.protective = true
	}
	if err = w.d.writeConversationTimer(w.ctx, w.tx, c, alternate); err != nil {
		return err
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
			return matchesSnapshotAddress(raw, c.GetID(), alternate)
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
			if err := w.markPrivacyChange(); err != nil {
				return err
			}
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
			if sender, err := types.ParseJID(canonicalHistoryAddress(participant)); err == nil && directJID(sender) {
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
