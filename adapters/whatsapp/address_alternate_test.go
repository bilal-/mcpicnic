package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
)

type mappedDirectory struct {
	*fixtureDirectory
	pairs map[types.JID]types.JID
	err   error
}

func (f mappedDirectory) alternate(_ context.Context, j types.JID) (types.JID, error) {
	return f.pairs[j], f.err
}

func TestVerifiedAlternate(t *testing.T) {
	d, dir := directoryFixture(t)
	selfLID := types.NewJID("4242", types.HiddenUserServer)
	d.setIdentity(types.NewJID("9999", types.DefaultUserServer), selfLID)
	self := d.self.Load()
	stalePN := types.NewJID("55555", types.DefaultUserServer)
	group := types.NewJID("333", types.GroupServer)
	pairs := map[types.JID]types.JID{dir.pn: dir.lid, dir.lid: dir.pn, stalePN: dir.lid, types.NewJID("66666", types.DefaultUserServer): selfLID}
	d.directory = mappedDirectory{fixtureDirectory: dir, pairs: pairs}
	for name, test := range map[string]struct {
		chat types.JID
		want alternateCheck
	}{
		"verified PN":      {dir.pn, alternateCheck{jid: dir.lid}},
		"verified LID":     {dir.lid, alternateCheck{jid: dir.pn}},
		"device PN":        {self.jid, alternateCheck{jid: selfLID}},
		"device LID":       {selfLID, alternateCheck{jid: self.jid}},
		"one-way mapping":  {stalePN, alternateCheck{ambiguous: true}},
		"maps to device":   {types.NewJID("66666", types.DefaultUserServer), alternateCheck{ambiguous: true}},
		"no mapping":       {types.NewJID("12345", types.DefaultUserServer), alternateCheck{}},
		"group":            {group, alternateCheck{}},
		"device suffix PN": {types.JID{User: dir.pn.User, Server: dir.pn.Server, Device: 3}, alternateCheck{jid: dir.lid}},
	} {
		got, err := d.verifiedAlternate(t.Context(), test.chat)
		if err != nil || got != test.want {
			t.Errorf("%s: got %+v, %v; want %+v", name, got, err, test.want)
		}
	}
	d.directory = mappedDirectory{fixtureDirectory: dir, err: errors.New("store unavailable")}
	if got, err := d.verifiedAlternate(t.Context(), dir.pn); err != unavailable || got != (alternateCheck{}) {
		t.Fatalf("lookup failure: %+v, %v", got, err)
	}
}

// A mapping the linked device holds in only one direction cannot join two
// addresses for action watches, chat settings or disappearing-message timers.
// A timer stays unknown rather than silently ignoring the other address.
func TestOneWayAddressMappingIsNotTrusted(t *testing.T) {
	d, dir := directoryFixture(t)
	ctx := t.Context()
	if err := d.rememberChatTimer(ctx, dir.lid, 86400, d.archive.now()); err != nil {
		t.Fatal(err)
	}
	if secs, known, err := d.directChatTimer(ctx, dir.pn); err != nil || !known || secs != 86400 {
		t.Fatalf("verified pair: seconds=%d known=%v err=%v", secs, known, err)
	}
	if alt, conflicting := d.actionAlternate(ctx, dir.pn); alt != dir.lid || conflicting {
		t.Fatalf("verified pair action alias: %v %v", alt, conflicting)
	}
	d.directory = nonReciprocalContactDirectory{dir}
	if _, known, err := d.directChatTimer(ctx, dir.pn); err != unavailable || known {
		t.Fatalf("one-way timer alias trusted: known=%v err=%v", known, err)
	}
	if alt, conflicting := d.actionAlternate(ctx, dir.pn); !alt.IsEmpty() || !conflicting {
		t.Fatalf("one-way action alias: %v %v", alt, conflicting)
	}
}

func TestChatSettingsIgnoreOneWayAlternate(t *testing.T) {
	container, err := sqlstore.New(t.Context(), "sqlite3", "file:"+filepath.Join(t.TempDir(), "settings.sqlite")+"?_foreign_keys=on", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	device := container.NewDevice()
	device.ID = new(types.NewJID("100001", types.DefaultUserServer))
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err = device.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	peer := types.NewJID("100002", types.DefaultUserServer)
	lid := types.NewJID("999001", types.HiddenUserServer)
	if err = device.ChatSettings.PutPinned(t.Context(), peer, true); err != nil {
		t.Fatal(err)
	}
	adapter := &whatsappDevice{client: whatsmeow.NewClient(device, nil), directory: mappedDirectory{pairs: map[types.JID]types.JID{lid: peer}}}
	adapter.setIdentity(*device.ID, types.EmptyJID)
	res, err := adapter.currentChatSettings(t.Context(), lid)
	if err != nil || res.Coverage != "unknown" || res.Pinned != nil {
		t.Fatalf("one-way alternate settings returned: %+v %v", res, err)
	}
}

type reverseFailureDirectory struct{ mappedDirectory }

func (f reverseFailureDirectory) alternate(ctx context.Context, j types.JID) (types.JID, error) {
	if j.Server == types.HiddenUserServer {
		return types.EmptyJID, errors.New("reverse lookup unavailable")
	}
	return f.mappedDirectory.alternate(ctx, j)
}

func TestVerifiedAlternateEdgeCases(t *testing.T) {
	d, dir := directoryFixture(t)
	ownPN := d.self.Load().jid
	ownLID := types.NewJID("4242", types.HiddenUserServer)
	d.directory = mappedDirectory{fixtureDirectory: dir, pairs: map[types.JID]types.JID{ownPN: ownLID, ownLID: ownPN, dir.pn: dir.lid, dir.lid: dir.pn}}
	// Before the session reports its own LID, the store's two-way pair is used.
	if got, err := d.verifiedAlternate(t.Context(), ownPN); err != nil || got != (alternateCheck{jid: ownLID}) {
		t.Fatalf("own PN with unknown session LID: %+v %v", got, err)
	}
	d.directory = reverseFailureDirectory{d.directory.(mappedDirectory)}
	if got, err := d.verifiedAlternate(t.Context(), dir.pn); err != unavailable || got != (alternateCheck{}) {
		t.Fatalf("reverse lookup failure: %+v %v", got, err)
	}
	d.directory = nil
	if got, err := d.verifiedAlternate(t.Context(), dir.pn); err != nil || got != (alternateCheck{}) {
		t.Fatalf("no directory: %+v %v", got, err)
	}
}

func TestContactAliasesMergeOnlyVerifiedPairs(t *testing.T) {
	pn, lid := types.NewJID("100", types.DefaultUserServer), types.NewJID("900", types.HiddenUserServer)
	stalePN, otherPN, otherLID := types.NewJID("200", types.DefaultUserServer), types.NewJID("300", types.DefaultUserServer), types.NewJID("800", types.HiddenUserServer)
	contacts := map[types.JID]types.ContactInfo{
		pn: {}, lid: {FullName: "Ada"},
		stalePN: {}, otherLID: {FullName: "Grace"}, otherPN: {FullName: "Grace PN"},
	}
	// stalePN still points at otherLID, which now belongs to otherPN.
	forward := map[types.JID]types.JID{pn: lid, stalePN: otherLID, otherPN: otherLID}
	reverse := map[types.JID]types.JID{lid: pn, otherLID: otherPN}
	err := mergeContactAliases(t.Context(), contacts, forward, func(_ context.Context, j types.JID) (types.JID, error) { return reverse[j], nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := contacts[lid]; ok || contacts[pn].FullName != "Ada" {
		t.Fatalf("verified pair not merged: %+v", contacts)
	}
	if contacts[stalePN].FullName != "" {
		t.Fatalf("stale PN took another person's name: %+v", contacts[stalePN])
	}
	if _, ok := contacts[otherLID]; ok || contacts[otherPN].FullName != "Grace PN" {
		t.Fatalf("second verified pair: %+v", contacts)
	}
	if err := mergeContactAliases(t.Context(), map[types.JID]types.ContactInfo{pn: {}, lid: {}}, map[types.JID]types.JID{pn: lid}, func(context.Context, types.JID) (types.JID, error) {
		return types.EmptyJID, errors.New("store unavailable")
	}); err == nil {
		t.Fatal("lookup error swallowed")
	}
}
