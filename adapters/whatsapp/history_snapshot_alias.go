package main

import (
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"strings"
)

// Authenticated history may put PN/LID associations in the bundle's mapping
// table instead of repeating them on individual conversations. The index is
// discarded after this merge. Only an admitted chat may save its own alias.
type snapshotPhonePairs map[types.JID]types.JID

func snapshotPhoneAddress(raw, server string) types.JID {
	if raw == "" || len(raw) > 128 {
		return types.EmptyJID
	}
	j, err := types.ParseJID(raw)
	if err != nil || j.User == "" || j.String() != raw || j != j.ToNonAD() {
		return types.EmptyJID
	}
	if j.Server == types.LegacyUserServer && server == types.DefaultUserServer {
		j.Server = types.DefaultUserServer
	}
	if j.Server != server {
		return types.EmptyJID
	}
	for _, ch := range j.User {
		if ch < '0' || ch > '9' {
			return types.EmptyJID
		}
	}
	return j
}

// WhatsApp uses both @c.us and @s.whatsapp.net for the same phone-number
// address. Normalize only validated, non-device numeric legacy JIDs. A LID
// still needs a provider-supplied mapping, even if the user parts match.
func canonicalHistoryAddress(raw string) string {
	if strings.HasSuffix(raw, "@"+types.LegacyUserServer) {
		if j := snapshotPhoneAddress(raw, types.DefaultUserServer); !j.IsEmpty() {
			return j.String()
		}
	}
	return raw
}

func matchesSnapshotAddress(raw, primary string, alternate types.JID) bool {
	address := canonicalHistoryAddress(raw)
	return raw == "" || address == canonicalHistoryAddress(primary) || (!alternate.IsEmpty() && address == alternate.String())
}

func snapshotPairs(blob *waHistorySync.HistorySync) snapshotPhonePairs {
	rows := blob.GetPhoneNumberToLidMappings()
	// Never trust a truncated table: a later entry could contradict a pair.
	if len(rows) == 0 || len(rows) > 4096 || len(blob.GetConversations()) > 4096 {
		return nil
	}
	pairs := make(snapshotPhonePairs)
	bind := func(a, b types.JID) {
		if existing, ok := pairs[a]; ok && existing != b {
			pairs[a] = types.EmptyJID
		} else {
			pairs[a] = b
		}
	}
	for _, row := range rows {
		pn := snapshotPhoneAddress(row.GetPnJID(), types.DefaultUserServer)
		lid := snapshotPhoneAddress(row.GetLidJID(), types.HiddenUserServer)
		if !pn.IsEmpty() && !lid.IsEmpty() {
			bind(pn, lid)
			bind(lid, pn)
		}
	}
	// A local conversation field can contradict a claimed table entry.
	// Other conversation fields retain their existing per-chat semantics.
	for _, conv := range blob.GetConversations() {
		j, err := types.ParseJID(canonicalHistoryAddress(conv.GetID()))
		if err != nil || !directJID(j) || j != j.ToNonAD() {
			continue
		}
		alt := historyConversationAlternate(conv, j)
		_, nativeListed := pairs[j]
		_, alternateListed := pairs[alt]
		if !alt.IsEmpty() && (nativeListed || alternateListed) {
			bind(j, alt)
			bind(alt, j)
		}
	}
	return pairs
}

func (d *whatsappDevice) snapshotAlternate(pairs snapshotPhonePairs, c *waHistorySync.Conversation, j types.JID) types.JID {
	alt := historyConversationAlternate(c, j)
	if candidate, listed := pairs[j]; listed {
		if candidate.IsEmpty() || pairs[candidate] != j {
			return types.EmptyJID
		}
		if alt.IsEmpty() {
			// A mismatched per-conversation address cannot be repaired by a
			// mapping elsewhere in the bundle.
			if c.GetPnJID() != "" && canonicalHistoryAddress(c.GetPnJID()) != j.String() || c.GetLidJID() != "" && c.GetLidJID() != j.String() {
				return types.EmptyJID
			}
			alt = candidate
		}
	}
	if self := d.self.Load(); self != nil && !alt.IsEmpty() {
		isSelf := func(address types.JID) bool { return address == self.jid || address == self.lid }
		if isSelf(j) != isSelf(alt) {
			return types.EmptyJID
		}
	}
	return alt
}

// Both historicalChat.alternate and aliases contain opaque identifiers.
// A valid pair can arrive under either of its addresses in a later chunk.
func (s *historySession) conflictingHistoryPeer(id, peer string) bool {
	return s.aliases[id] != "" && s.aliases[id] != peer ||
		s.chats[id].alternate != "" && s.chats[id].alternate != peer
}
