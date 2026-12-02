package main

import (
	"context"
	"errors"

	"go.mau.fi/whatsmeow/types"
)

// Only the historical rich-item operation can open a watch from an owner's
// catalogue. Match a single unexpired header by its opaque ID or saved peer;
// no message text, anchors, contacts, or other chat headers are decrypted.
func (d *whatsappDevice) savedItemHeader(ctx context.Context, id string) (types.JID, string, int64, error) {
	if !d.ownerImportEnabled() || id == "" {
		return types.EmptyJID, "", 0, missing
	}
	rows, err := d.archive.db.QueryContext(ctx, `SELECT id,peer,expires,data FROM owner_history
		WHERE kind='chat' AND expires>? AND (id=? OR (peer!='' AND peer=?)) LIMIT 2`, d.archive.now().UnixMilli(), id, id)
	if err != nil {
		return types.EmptyJID, "", 0, unavailable
	}
	defer rows.Close()
	var canonical, peer string
	var expires int64
	var sealed []byte
	if !rows.Next() {
		if rows.Err() != nil {
			return types.EmptyJID, "", 0, unavailable
		}
		return types.EmptyJID, "", 0, missing
	}
	if err = rows.Scan(&canonical, &peer, &expires, &sealed); err != nil {
		return types.EmptyJID, "", 0, unavailable
	}
	if rows.Next() {
		return types.EmptyJID, "", 0, missing
	}
	if rows.Err() != nil {
		return types.EmptyJID, "", 0, unavailable
	}
	box, err := d.archive.ownerCipher(false)
	if err != nil {
		return types.EmptyJID, "", 0, unavailable
	}
	header, err := openHistoryRow(box, canonical, sealed)
	if err != nil {
		return types.EmptyJID, "", 0, unavailable
	}
	j, err := types.ParseJID(header.Address)
	if err != nil || j != j.ToNonAD() || (!directJID(j) && j.Server != types.GroupServer) || d.archive.threadID(j.String()) != canonical {
		return types.EmptyJID, "", 0, unavailable
	}
	return j, peer, expires, nil
}

func (d *whatsappDevice) savedItemGrant(grant string) string {
	return "saved-history:" + d.archive.mac("saved-history-grant", grant)
}

func (d *whatsappDevice) openHistoricalItemWindow(ctx context.Context, grant string, in *opInput) (types.JID, actionScope, error) {
	j, err := d.actionTarget(ctx, grant, in.Conversation, in.directoryJID)
	if errors.Is(err, missing) {
		d.ownerHistoryMu.Lock()
		var peer string
		var expires int64
		j, peer, expires, err = d.savedItemHeader(ctx, in.Conversation)
		if err == nil {
			// Keep the open and its erase under the same owner lock. Check
			// the header again on subsequent use of a saved-only watch.
			scope, openErr := d.openActionWindow(d.savedItemGrant(grant), j, true)
			if openErr == nil {
				d.actions.mu.Lock()
				if w := d.actions.windows[scope]; w == nil {
					openErr = missing
				} else if peer != "" && !w.alternate.IsEmpty() && d.archive.threadID(w.alternate.String()) != peer {
					delete(d.actions.windows, scope)
					openErr = missing
				} else {
					w.savedHeader = true
					w.savedPeer = peer
					w.savedExpiry = expires
				}
				d.actions.mu.Unlock()
				in.Conversation = scope.chat
				in.directoryAltID = peer
			}
			d.ownerHistoryMu.Unlock()
			return j, scope, openErr
		}
		d.ownerHistoryMu.Unlock()
	}
	if errors.Is(err, missing) && in.shareContactRef {
		j, err = d.knownHistoryContact(ctx, *in)
		if err == nil {
			grant = d.contactHistoryGrant(grant)
		}
	}
	if err != nil {
		return types.EmptyJID, actionScope{}, err
	}
	scope, err := d.openActionWindow(grant, j, true)
	return j, scope, err
}

// An active rich watch proves that this exact grant has already resolved the
// saved chat. Only rich reads can reuse it, for as long as its header exists.
func (d *whatsappDevice) savedRichWindowTarget(ctx context.Context, grant, id string) (types.JID, error) {
	var found types.JID
	grant = d.savedItemGrant(grant)
	d.actions.mu.Lock()
	d.actions.prune(d.archive.now())
	for scope, w := range d.actions.windows {
		if scope.grant == grant && w.savedHeader && (id == scope.chat || (w.savedPeer != "" && id == w.savedPeer)) {
			if !found.IsEmpty() && found != w.jid {
				d.actions.mu.Unlock()
				return types.EmptyJID, missing
			}
			found = w.jid
		}
	}
	d.actions.mu.Unlock()
	if found.IsEmpty() {
		return found, missing
	}
	d.ownerHistoryMu.Lock()
	defer d.ownerHistoryMu.Unlock()
	j, _, _, err := d.savedItemHeader(ctx, id)
	if err != nil {
		return types.EmptyJID, err
	}
	if j != found {
		return types.EmptyJID, missing
	}
	return j, nil
}
