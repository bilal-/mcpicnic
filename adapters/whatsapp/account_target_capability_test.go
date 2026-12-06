package main

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
)

// Directory handles passed as an account action's target or member need the
// matching directory permission, checked here as well as at the hub.
func TestAccountTargetsRequireDirectoryCapability(t *testing.T) {
	d, dir := directoryFixture(t)
	group := types.NewJID("120363000000000001", types.GroupServer)
	community, err := d.archive.accountHandle("g", accountRef{jid: group, kind: "wdm."})
	if err != nil {
		t.Fatal(err)
	}
	groupHandle, err := d.archive.accountHandle("g", accountRef{jid: group, kind: "wdg."})
	if err != nil {
		t.Fatal(err)
	}
	contact, err := d.archive.accountHandle("g", accountRef{jid: dir.pn, kind: "wdc."})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		op   string
		in   opInput
		need string
	}{
		{"community target", "whatsapp_list_community_members", opInput{TargetID: community, Limit: 10}, "whatsapp.communities_read"},
		{"group target", "whatsapp_get_group_invite", opInput{TargetID: groupHandle}, "whatsapp.groups_read"},
		{"contact member", "whatsapp_manage_group", opInput{TargetID: groupHandle, MemberID: contact, Action: "add", Key: "k"}, "whatsapp.contacts_read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, caps := range [][]string{nil, {"whatsapp.history_read"}} {
				in := tc.in
				in.targetCaps = caps
				if tc.op == "whatsapp_manage_group" {
					in.targetCaps = append(in.targetCaps, "whatsapp.groups_read")
				}
				if _, err := d.execute(t.Context(), "g", tc.op, in); err != denied {
					t.Fatalf("caps %v: want denied, got %v", caps, err)
				}
			}
			in := tc.in
			in.targetCaps = []string{tc.need, "whatsapp.groups_read"}
			if _, err := d.execute(t.Context(), "g", tc.op, in); err == denied {
				t.Fatal("refused with the matching capability")
			}
		})
	}
}

func TestTargetCapabilitiesHeader(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   []string
		err    error
	}{
		{nil, nil, nil},
		{[]string{"whatsapp.groups_read whatsapp.contacts_read"}, []string{"whatsapp.groups_read", "whatsapp.contacts_read"}, nil},
		{[]string{"whatsapp.groups_read", "whatsapp.contacts_read"}, nil, denied},
		{[]string{"whatsapp.groups_read whatsapp.future_read"}, []string{"whatsapp.groups_read"}, nil},
		{[]string{""}, nil, denied},
	} {
		got, err := parseTargetCapabilities(tc.values)
		if err != tc.err || len(got) != len(tc.want) {
			t.Fatalf("%q: %v %v", tc.values, got, err)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%q: %v", tc.values, got)
			}
		}
	}
}

// A member ID from a member, community, join-request or blocked list carries
// the permission of the list that issued it, and works only while the grant
// still holds that permission.
func TestMemberHandlesRequireTheirIssuingPermission(t *testing.T) {
	d, dir := directoryFixture(t)
	group := types.NewJID("120363000000000001", types.GroupServer)
	groupHandle, err := d.archive.accountHandle("g", accountRef{jid: group, kind: "wdg."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.archive.accountHandle("g", accountRef{jid: dir.pn, kind: "wam."}); err == nil {
		t.Fatal("member handle issued without a source permission")
	}
	member, err := d.archive.accountHandle("g", accountRef{jid: dir.pn, kind: "wam.", source: "whatsapp.members_read"})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := d.archive.decodeAccountRef("g", member)
	if err != nil || ref.source != "whatsapp.members_read" || ref.jid != dir.pn {
		t.Fatalf("decode: %+v %v", ref, err)
	}
	in := opInput{accountActionInput: accountActionInput{TargetID: groupHandle, MemberID: member, Action: "remove"}, Key: "k"}
	for _, caps := range [][]string{{"whatsapp.groups_read"}, {"whatsapp.groups_read", "whatsapp.contacts_read", "whatsapp.blocks_read"}} {
		in.targetCaps = caps
		if _, err := d.execute(t.Context(), "g", "whatsapp_manage_group", in); err != denied {
			t.Fatalf("caps %v: want denied, got %v", caps, err)
		}
	}
	in.targetCaps = []string{"whatsapp.groups_read", "whatsapp.members_read"}
	if _, err := d.execute(t.Context(), "g", "whatsapp_manage_group", in); err == denied {
		t.Fatal("refused with the issuing permission")
	}
	if caps, err := parseTargetCapabilities([]string{"whatsapp.blocks_read whatsapp.join_requests_read"}); err != nil || len(caps) != 2 {
		t.Fatalf("member source permissions dropped from header: %v %v", caps, err)
	}
}
