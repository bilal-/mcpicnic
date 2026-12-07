package main

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

// nameFromContacts replaces "Participant" senders and unnamed receipt or
// reaction participants with the account's saved contact names. The hub sends
// whatsapp.contacts_read only when the grant holds it and rechecks it before
// releasing the result. It works on copies so no session keeps the names.
func (d *whatsappDevice) nameFromContacts(ctx context.Context, page any) any {
	names := map[types.JID]string{}
	lookup := func(j types.JID) string {
		if j.IsEmpty() {
			return ""
		}
		if name, ok := names[j]; ok {
			return name
		}
		name := d.savedContactName(ctx, j)
		names[j] = name
		return name
	}
	switch p := page.(type) {
	case historicalTexts:
		p.Messages = slices.Clone(p.Messages)
		for i, m := range p.Messages {
			if name := lookup(m.unnamed); name != "" {
				p.Messages[i].Sender = bounded(name, 192)
			}
		}
		return p
	case historyDetailsPage:
		p.Messages = slices.Clone(p.Messages)
		for i := range p.Messages {
			m := &p.Messages[i]
			m.Receipts = slices.Clone(m.Receipts)
			for j := range m.Receipts {
				if r := &m.Receipts[j].historyRecipient; r.unnamed || r.Label == "" {
					if name := lookup(r.jid); name != "" {
						r.Label = bounded(name, 192)
					}
				}
			}
			m.Reactions = slices.Clone(m.Reactions)
			for j := range m.Reactions {
				if r := &m.Reactions[j].historyRecipient; r.unnamed || r.Label == "" {
					if name := lookup(r.jid); name != "" {
						r.Label = bounded(name, 192)
					}
				}
			}
		}
		return p
	}
	return page
}

// savedContactName reads the linked device's contact store. A LID may be
// saved only under its phone number, which is used only through a verified
// alternate.
func (d *whatsappDevice) savedContactName(ctx context.Context, j types.JID) string {
	if d.client == nil || d.client.Store == nil || d.client.Store.Contacts == nil {
		return ""
	}
	if self := d.self.Load(); self != nil && (j == self.jid || j == self.lid) {
		return ""
	}
	contacts := []types.ContactInfo{}
	if c, err := d.client.Store.Contacts.GetContact(ctx, j); err == nil {
		contacts = append(contacts, c)
	}
	if alt, err := d.verifiedHistoryAlternate(ctx, j); err == nil && !alt.IsEmpty() {
		if c, err := d.client.Store.Contacts.GetContact(ctx, alt); err == nil {
			contacts = append(contacts, c)
		}
	}
	// A name the owner saved beats one the contact chose, on either address.
	for _, c := range contacts {
		if name := cmp.Or(strings.TrimSpace(c.FullName), strings.TrimSpace(c.FirstName)); name != "" {
			return name
		}
	}
	for _, c := range contacts {
		if name := contactLabel(c); name != "" {
			return name
		}
	}
	return ""
}
