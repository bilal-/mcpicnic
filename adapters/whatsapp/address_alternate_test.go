package main

import (
	"context"
	"errors"
	"testing"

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
