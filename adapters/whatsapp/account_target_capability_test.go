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
