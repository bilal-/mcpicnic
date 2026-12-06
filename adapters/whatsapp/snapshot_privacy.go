package main

import (
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
)

// History-sync bundles feed three stores: the per-grant history cache, rich
// message items and the owner's pairing import. Each store applies the same
// privacy rules to a snapshot, so a new WhatsApp signal is added here once.

// protectedConversation reports a chat whose snapshot contents are never kept:
// locked chats, chats with a disappearing-message timer and community parents.
func protectedConversation(c *waHistorySync.Conversation) bool {
	return c.GetLocked() || c.GetEphemeralExpiration() != 0 || c.GetAfterReadDuration() != 0 || c.GetIsParentGroup()
}

// snapshotRemoval reports how a snapshot entry removes earlier text. A revoke
// or edit protocol message names its target, which counts only when matches
// accepts the target's chat address. A revoke stub or revoke timestamp removes
// the entry itself. protocol is true for every revoke or edit protocol message,
// whether or not its target matched. removes can be true with an empty id when
// a matched target carries no ID; callers that need that case check removes.
func snapshotRemoval(w *waWeb.WebMessageInfo, matches func(string) bool) (id string, removes, protocol bool) {
	if pm := w.GetMessage().GetProtocolMessage(); pm != nil && (pm.GetType() == waE2E.ProtocolMessage_REVOKE || pm.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT) {
		if target := pm.GetKey(); matches(target.GetRemoteJID()) {
			return target.GetID(), true, true
		}
		return "", false, true
	}
	if w.GetRevokeMessageTimestamp() != 0 || w.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE {
		return w.GetKey().GetID(), true, false
	}
	return "", false, false
}
