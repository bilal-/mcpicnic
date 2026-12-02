package main

import (
	"maps"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
)

// A pairing's metadata and conversations can arrive in separate authenticated
// chunks. Once the private window's index fills up, use new pairs only within
// their own chunk. Still remember contradictions to already tracked addresses.
func (p *pairingHistoryOffers) mergeOwnerPairs(current snapshotPhonePairs) snapshotPhonePairs {
	if len(current) == 0 {
		return p.ownerPairs
	}
	combined := maps.Clone(current)
	for j, prior := range p.ownerPairs {
		if fresh, ok := current[j]; ok && fresh != prior {
			combined[j] = types.EmptyJID
		} else {
			combined[j] = prior
		}
	}
	if len(combined) <= 8192 {
		p.ownerPairs = combined
	} else {
		for j := range p.ownerPairs {
			p.ownerPairs[j] = combined[j]
		}
	}
	return combined
}

// Attach a newly delivered mapping only to existing, unexpired owner catalogue
// entries. Reuse the ordinary writer's redaction and collision checks. A mapping
// alone must never create a catalogue entry or store another contact's identity.
func (w *ownerHistoryWriter) applyPairUpdates(current snapshotPhonePairs) error {
	if len(current) == 0 || w.blocks.all || w.blocks.direct {
		return nil
	}
	addresses := make(map[string]types.JID, len(current))
	for j := range current {
		addresses[w.d.archive.threadID(j.String())] = j
	}
	rows, err := w.tx.QueryContext(w.ctx, `SELECT id,peer FROM owner_history WHERE kind='chat' AND direct=1 AND expires>?`, w.now.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	var updates []types.JID
	for rows.Next() {
		var id, peer string
		if err = rows.Scan(&id, &peer); err != nil {
			return err
		}
		j, ok := addresses[id]
		if ok && peer != "" {
			alt := w.pairs[j]
			if !alt.IsEmpty() && w.pairs[alt] == j && w.d.archive.threadID(alt.String()) == peer && !w.blocks.chats[id] && !w.blocks.chats[peer] {
				continue
			}
		}
		if !ok {
			j, ok = addresses[peer]
		}
		if ok {
			updates = append(updates, j)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, j := range updates {
		// An earlier update can delete other queued entries for privacy.
		// Recheck before calling the writer, which also handles new chats.
		id := w.d.archive.threadID(j.String())
		var exists bool
		if err = w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM owner_history WHERE kind='chat' AND direct=1 AND (id=? OR peer=?) AND expires>?)`, id, id, w.now.UnixMilli()).Scan(&exists); err != nil {
			return err
		}
		if !exists || w.blocks.all || w.blocks.direct {
			continue
		}
		raw := j.String()
		c := &waHistorySync.Conversation{ID: &raw}
		alt := w.d.snapshotAlternate(w.pairs, c, j)
		ambiguous := alt.IsEmpty()
		if err = w.conversation(c, w.d.chatJID(j), alt, ambiguous); err != nil {
			return err
		}
	}
	return nil
}
