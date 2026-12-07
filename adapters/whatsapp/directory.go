package main

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

// Directory handles are transient. The prefix lets the hub check the extra live
// capability, while the sealed body authenticates the scope at the adapter.
type dirKind struct{ op, cap, prefix string }

var directoryKinds = []dirKind{
	{"whatsapp_list_groups", "whatsapp.groups_read", "wdg."},
	{"whatsapp_list_communities", "whatsapp.communities_read", "wdm."},
	{"whatsapp_list_contacts", "whatsapp.contacts_read", "wdc."},
}

func operationDirectory(op string) (dirKind, bool) {
	for _, k := range directoryKinds {
		if k.op == op {
			return k, true
		}
	}
	return dirKind{}, false
}

// parseTargetCapabilities reads the hub's single, space-separated list of
// directory permissions that unlock handles in account action arguments.
// Names this adapter does not know unlock nothing and are dropped, so a newer
// hub cannot break unrelated calls.
func parseTargetCapabilities(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	caps := strings.Fields(values[0])
	if len(values) != 1 || len(caps) == 0 {
		return nil, denied
	}
	return slices.DeleteFunc(caps, func(c string) bool {
		return !memberSource(c) && !slices.ContainsFunc(directoryKinds, func(k dirKind) bool { return k.cap == c })
	}), nil
}

func handleDirectory(id string) (dirKind, bool) {
	for _, k := range directoryKinds {
		if strings.HasPrefix(id, k.prefix) {
			return k, true
		}
	}
	return dirKind{}, false
}

type directoryEntry struct {
	jid       types.JID
	label     string
	community bool
}
type directorySource interface {
	groups(context.Context) ([]directoryEntry, error)
	contacts(context.Context) (map[types.JID]types.ContactInfo, error)
	alternate(context.Context, types.JID) (types.JID, error)
}
type whatsAppDirectory struct{ client *whatsmeow.Client }

func (w whatsAppDirectory) contacts(ctx context.Context) (map[types.JID]types.ContactInfo, error) {
	contacts, err := w.client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return nil, err
	}
	var pns []types.JID
	for j := range contacts {
		if j.Server == types.DefaultUserServer {
			pns = append(pns, j)
		}
	}
	// Bound each SQLite IN query independently of address-book size.
	for batch := range slices.Chunk(pns, 500) {
		mapping, err := w.client.Store.LIDs.GetManyLIDsForPNs(ctx, batch)
		if err != nil {
			return nil, err
		}
		var own []types.JID
		if id := w.client.Store.ID; id != nil {
			own = append(own, id.ToNonAD())
		}
		own = append(own, w.client.Store.LID.ToNonAD())
		if err = mergeContactAliases(ctx, contacts, mapping, w.client.Store.LIDs.GetPNForLID, own...); err != nil {
			return nil, err
		}
	}
	return contacts, nil
}

// mergeContactAliases keeps one entry when the device knows both addresses
// for the same person. Like verifiedAlternate, a PN-to-LID pair counts only
// when the LID maps back to the same PN, and never for the account's own
// addresses. A push name on its own is not evidence of a prior chat.
func mergeContactAliases(ctx context.Context, contacts map[types.JID]types.ContactInfo, lidsForPNs map[types.JID]types.JID, pnForLID func(context.Context, types.JID) (types.JID, error), own ...types.JID) error {
	for pn, lid := range lidsForPNs {
		c, exists := contacts[lid]
		if !exists || slices.Contains(own, pn) || slices.Contains(own, lid) {
			continue
		}
		back, err := pnForLID(ctx, lid)
		if err != nil {
			return err
		}
		if back != pn {
			continue
		}
		if contactLabel(contacts[pn]) == "" {
			contacts[pn] = c
		}
		delete(contacts, lid)
	}
	return nil
}
func contactLabel(c types.ContactInfo) string {
	return cmp.Or(strings.TrimSpace(c.FullName), strings.TrimSpace(c.FirstName), strings.TrimSpace(c.BusinessName), strings.TrimSpace(c.PushName))
}
func (w whatsAppDirectory) alternate(ctx context.Context, j types.JID) (types.JID, error) {
	if j.Server == types.DefaultUserServer {
		return w.client.Store.LIDs.GetLIDForPN(ctx, j)
	}
	if j.Server == types.HiddenUserServer {
		return w.client.Store.LIDs.GetPNForLID(ctx, j)
	}
	return types.EmptyJID, nil
}
func (w whatsAppDirectory) groups(ctx context.Context) ([]directoryEntry, error) {
	// GetJoinedGroups persists phone mappings for group participants. Use the same
	// participating query through the pinned SDK's transport; omit the optional
	// participant/description requests and read only names and community flags.
	response, err := w.client.DangerousInternals().SendGroupIQ(ctx, "get", types.GroupServerJID, waBinary.Node{Tag: "participating"})
	if err != nil {
		return nil, err
	}
	return joinedDirectory(response)
}
func joinedDirectory(response *waBinary.Node) ([]directoryEntry, error) {
	if response == nil {
		return nil, errors.New("missing joined groups")
	}
	groups, ok := response.GetOptionalChildByTag("groups")
	if !ok {
		return nil, errors.New("missing joined groups")
	}
	result := []directoryEntry{}
	for _, g := range groups.GetChildren() {
		if g.Tag != "group" {
			continue
		}
		attrs := g.AttrGetter()
		id := attrs.OptionalString("id")
		name := strings.TrimSpace(attrs.OptionalString("subject"))
		if id == "" || strings.Contains(id, "@") || len(id) > 128 {
			continue
		}
		_, parent := g.GetOptionalChildByTag("parent")
		if name == "" {
			name = "Unnamed group"
			if parent {
				name = "Unnamed community"
			}
		}
		result = append(result, directoryEntry{types.NewJID(id, types.GroupServer), name, parent})
	}
	return result, nil
}

type directoryItem struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}
type directoryPage struct {
	Items  []directoryItem `json:"items"`
	Cursor string          `json:"next_cursor,omitempty"`
}

func directJID(j types.JID) bool {
	return j.User != "" && (j.Server == types.DefaultUserServer || j.Server == types.HiddenUserServer)
}
func (d *whatsappDevice) directoryEntries(ctx context.Context, k dirKind, identity *deviceIdentity) ([]directoryEntry, error) {
	entries := []directoryEntry{}
	if k.prefix == "wdc." {
		contacts, err := d.directory.contacts(ctx)
		if err != nil {
			return nil, err
		}
		for j, c := range contacts {
			if !directJID(j) || j.Device != 0 || j == identity.jid || j == identity.lid {
				continue
			}
			name := contactLabel(c)
			if name != "" {
				entries = append(entries, directoryEntry{jid: j, label: name})
			}
		}
	} else {
		gen := d.groupNames.generation()
		all, err := d.directory.groups(ctx)
		if err != nil {
			return nil, err
		}
		d.groupNames.remember(all, d.archive.now(), gen)
		for _, e := range all {
			if e.community == (k.prefix == "wdm.") {
				entries = append(entries, e)
			}
		}
	}
	return entries, nil
}
func (d *whatsappDevice) listDirectory(ctx context.Context, k dirKind, grant string, in opInput) (any, error) {
	// The contact store is local. A live group query needs a connected socket;
	// SendGroupIQ returns an error if the session is unavailable.
	timed, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	scope := d.archive.scope(grant, k.op, in)
	p, err := d.archive.position(scope, in.Cursor)
	if err != nil {
		return nil, err
	}
	entries, err := d.directoryEntries(timed, k, d.self.Load())
	if err != nil {
		return nil, unavailable
	}
	if k.op == "whatsapp_list_contacts" && in.Query != "" {
		entries = slices.DeleteFunc(entries, func(e directoryEntry) bool {
			return !strings.EqualFold(bounded(e.label, 192), in.Query)
		})
	}
	slices.SortFunc(entries, func(a, b directoryEntry) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.label), strings.ToLower(b.label)), strings.Compare(a.jid.String(), b.jid.String()))
	})
	page := directoryPage{Items: []directoryItem{}}
	i := 0
	if p.ID != "" {
		// Resume after the same entry; if it vanished request a fresh first page.
		for i < len(entries) && d.archive.mac("directory-position", entries[i].jid.String()) != p.ID {
			i++
		}
		if i == len(entries) {
			return nil, invalidCursor
		}
		i++
	}
	for ; i < len(entries) && len(page.Items) < in.Limit; i++ {
		e := entries[i]
		id, err := d.archive.directoryHandle(grant, k, e.jid)
		if err != nil {
			return nil, err
		}
		page.Items = append(page.Items, directoryItem{id, bounded(e.label, 192)})
	}
	if i < len(entries) {
		page.Cursor = d.archive.cursor(scope, position{ID: d.archive.mac("directory-position", entries[i-1].jid.String())})
	}
	return page, nil
}
func (a *archive) directoryCipher() (cipher.AEAD, error) {
	// Derive a distinct key for authenticated encryption from the existing
	// per-connection secret. sealHandle writes handles; this opens them.
	key, err := base64.RawURLEncoding.DecodeString(a.mac("directory encryption v1"))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// handleWindow is how long repeated listings return the same handle. A
// deterministic handle expires at the end of its window plus one window, so it
// lives 30-60 minutes.
const handleWindow = 30 * time.Minute

// randomHandle reports whether handles of this kind are sealed with a random
// nonce. Member and post IDs stay random: a repeatable member ID would let an
// assistant link one hidden participant across groups.
func randomHandle(kind string) bool { return kind == "wam." || kind == "wap." }

// handleExpiry returns when a new handle of this kind expires. Random handles
// never repeat, so they keep a full hour from issue.
func (a *archive) handleExpiry(kind string) time.Time {
	if randomHandle(kind) {
		return a.now().Add(time.Hour)
	}
	return a.now().Truncate(handleWindow).Add(2 * handleWindow)
}

// sealHandle encrypts a directory or account handle. Group, community,
// contact and channel handles are deterministic: the
// same target, kind and grant in the same window give the same handle, so an
// assistant can tell that two tools returned the same group. The grant is
// bound into both the nonce and the additional data, so handles from
// different grants stay unrelated. The output keeps the nonce||ciphertext
// layout that directoryCipher opens.
func (a *archive) sealHandle(kind, grant string, raw []byte) (string, error) {
	if randomHandle(kind) {
		g, err := a.directoryCipher()
		if err != nil {
			return "", err
		}
		return kind + base64.RawURLEncoding.EncodeToString(g.Seal(nil, nil, raw, []byte(a.mac("directory-aad", kind, grant)))), nil
	}
	key, err := base64.RawURLEncoding.DecodeString(a.mac("directory encryption v1"))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	aad := []byte(a.mac("directory-aad", kind, grant))
	// A synthetic IV: distinct (aad, raw) pairs get distinct nonces, and an
	// identical pair repeats the identical ciphertext, which reveals only
	// that equality within one grant.
	derived, err := base64.RawURLEncoding.DecodeString(a.mac("directory-nonce v1", string(aad), string(raw)))
	if err != nil {
		return "", err
	}
	nonce := derived[:g.NonceSize()]
	return kind + base64.RawURLEncoding.EncodeToString(g.Seal(nonce[:len(nonce):len(nonce)], nonce, raw, aad)), nil
}
func (a *archive) directoryHandle(grant string, k dirKind, j types.JID) (string, error) {
	b := binary.BigEndian.AppendUint64(nil, uint64(a.handleExpiry(k.prefix).Unix()))
	b = append(b, j.String()...)
	return a.sealHandle(k.prefix, grant, b)
}
func (a *archive) resolveDirectory(grant string, in *opInput) error {
	k, ok := handleDirectory(in.Conversation)
	if !ok {
		return nil
	}
	if k.prefix == "wdm." || in.directoryCap != k.cap {
		return denied
	}
	g, err := a.directoryCipher()
	if err != nil {
		return err
	}
	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(in.Conversation, k.prefix))
	if err != nil {
		return missing
	}
	raw, err := g.Open(nil, nil, sealed, []byte(a.mac("directory-aad", k.prefix, grant)))
	if err != nil || len(raw) < 9 {
		return missing
	}
	j, err := types.ParseJID(string(raw[8:]))
	if err != nil || j.User == "" || j.Device != 0 || k.prefix == "wdg." && j.Server != types.GroupServer || k.prefix == "wdc." && !directJID(j) {
		return missing
	}
	in.directoryExpired = int64(binary.BigEndian.Uint64(raw[:8])) <= a.now().Unix()
	in.directoryJID = j.String()
	in.Conversation = a.threadID(in.directoryJID)
	return nil
}
