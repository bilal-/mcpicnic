package main

import (
	"context"
	"encoding/base64"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// A contact-directory handle already carries its own address and grant binding.
// This fallback handles an account-scoped conversation ID supplied on a later
// rich-history request, when its original watch may have expired or restarted.
// Only a matching local named contact can supply the destination.
func (d *whatsappDevice) knownHistoryContact(ctx context.Context, in opInput) (types.JID, error) {
	if !in.shareContactRef || !in.shareRichRefs || d.directory == nil {
		return types.EmptyJID, missing
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(in.Conversation)
	if err != nil || len(raw) != 32 {
		return types.EmptyJID, missing
	}
	self := d.self.Load()
	if self == nil {
		return types.EmptyJID, unavailable
	}
	timed, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	contacts, err := d.directory.contacts(timed)
	if err != nil || len(contacts) > 10000 {
		return types.EmptyJID, unavailable
	}
	named := make([]types.JID, 0, len(contacts))
	for j, c := range contacts {
		if timed.Err() != nil {
			return types.EmptyJID, unavailable
		}
		if !directJID(j) || j != j.ToNonAD() || j == self.jid || j == self.lid || contactLabel(c) == "" {
			continue
		}
		if d.archive.threadID(j.String()) == in.Conversation {
			return j, nil
		}
		named = append(named, j)
	}
	// Some clients use the verified alternate phone-number/LID for the stable
	// conversation ID. Use only reciprocal mappings from this device's store.
	for _, j := range named {
		if timed.Err() != nil {
			return types.EmptyJID, unavailable
		}
		alt := d.historyRetryAddress(timed, j)
		if !alt.IsEmpty() && d.archive.threadID(alt.String()) == in.Conversation {
			return alt, nil
		}
	}
	return types.EmptyJID, missing
}

// Keep derived history, poll and receipt references isolated from a grant's
// normal windows. Only the four follow-up reads can reuse this namespace, and
// the hub checks the complete permission set again before returning a result.
func (d *whatsappDevice) contactHistoryGrant(grant string) string {
	return "history-contact:" + d.archive.mac("history-contact-grant", grant)
}

func contactHistoryFollowup(op string) bool {
	switch op {
	case "whatsapp_list_message_items", "whatsapp_poll_results", "whatsapp_download_media", "get_message_receipt":
		return true
	}
	return false
}

func (d *whatsappDevice) activeContactHistoryGrant(grant, op string, in opInput) (string, bool) {
	if !contactHistoryFollowup(op) || !in.shareContactRef || !in.shareHistoryRef {
		return "", false
	}
	scoped := d.contactHistoryGrant(grant)
	_, ok := d.actionWindowJID(actionScope{scoped, in.Conversation})
	return scoped, ok
}
