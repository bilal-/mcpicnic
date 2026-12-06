package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// A direct chat can be addressed by phone number (PN) or by WhatsApp's
// internal ID (LID). Every feature that treats two addresses as one chat
// uses verifiedAlternate, so a stale or one-way local mapping can never
// merge two people, or a contact with the account itself.

// alternateCheck is the outcome of looking up a direct chat's other address.
type alternateCheck struct {
	// jid is the verified other address, or empty when there is none.
	jid types.JID
	// ambiguous reports a local mapping that failed verification: it is
	// one-way, or it points at the account's own addresses. Callers that
	// protect content treat this as unknown rather than as no mapping.
	ambiguous bool
}

// verifiedAlternate returns the other address of a direct chat. The device's
// own PN/LID pair is authoritative. For another contact, the linked device's
// mapping must agree in both directions and must not involve the account.
func (d *whatsappDevice) verifiedAlternate(ctx context.Context, chat types.JID) (alternateCheck, error) {
	chat = chat.ToNonAD()
	self := d.self.Load()
	if self == nil || !directJID(chat) {
		return alternateCheck{}, nil
	}
	// Until the session reports its own LID, the self chat has no alternate.
	// A stored mapping to the device's number cannot be told apart from a
	// corrupt one, so it is never trusted (see the ambiguous case below).
	if chat == self.jid {
		return alternateCheck{jid: self.lid}, nil
	}
	if !self.lid.IsEmpty() && chat == self.lid {
		return alternateCheck{jid: self.jid}, nil
	}
	if d.directory == nil {
		return alternateCheck{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	other, err := d.knownAlternate(ctx, chat)
	if err != nil || other.IsEmpty() {
		return alternateCheck{}, err
	}
	if other == self.jid || other == self.lid {
		return alternateCheck{ambiguous: true}, nil
	}
	back, err := d.knownAlternate(ctx, other)
	if err != nil {
		return alternateCheck{}, err
	}
	if back != chat {
		return alternateCheck{ambiguous: true}, nil
	}
	return alternateCheck{jid: other}, nil
}

// knownAlternate is the raw one-way lookup behind verifiedAlternate. Use only
// the linked device's PN/LID mapping. Sender-supplied labels, participant IDs
// and numbers embedded in content cannot identify an alias.
func (d *whatsappDevice) knownAlternate(ctx context.Context, jid types.JID) (types.JID, error) {
	alternate, err := d.directory.alternate(ctx, jid)
	if err != nil {
		return types.EmptyJID, unavailable
	}
	if !directJID(alternate) || alternate.Server == jid.Server {
		return types.EmptyJID, nil
	}
	return alternate.ToNonAD(), nil
}
