package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// recordingAccountSDK exercises dispatch without linking a device or contacting WhatsApp.
type recordingAccountSDK struct {
	calls                  []string
	group, person, channel types.JID
}

func (f *recordingAccountSDK) record(method string) { f.calls = append(f.calls, method) }

func (f *recordingAccountSDK) CreateGroup(context.Context, whatsmeow.ReqCreateGroup) (*types.GroupInfo, error) {
	f.record("CreateGroup")
	return &types.GroupInfo{JID: f.group}, nil
}
func (f *recordingAccountSDK) JoinGroupWithLink(context.Context, string) (types.JID, error) {
	f.record("JoinGroupWithLink")
	return f.group, nil
}
func (f *recordingAccountSDK) LeaveGroup(context.Context, types.JID) error {
	f.record("LeaveGroup")
	return nil
}
func (f *recordingAccountSDK) SetGroupName(context.Context, types.JID, string) error {
	f.record("SetGroupName")
	return nil
}
func (f *recordingAccountSDK) SetGroupDescription(context.Context, types.JID, string) error {
	f.record("SetGroupDescription")
	return nil
}
func (f *recordingAccountSDK) SetGroupAnnounce(context.Context, types.JID, bool) error {
	f.record("SetGroupAnnounce")
	return nil
}
func (f *recordingAccountSDK) SetGroupLocked(context.Context, types.JID, bool) error {
	f.record("SetGroupLocked")
	return nil
}
func (f *recordingAccountSDK) SetGroupJoinApprovalMode(context.Context, types.JID, bool) error {
	f.record("SetGroupJoinApprovalMode")
	return nil
}
func (f *recordingAccountSDK) GetGroupInviteLink(context.Context, types.JID, bool) (string, error) {
	f.record("GetGroupInviteLink")
	return "https://chat.whatsapp.com/FixtureInvite", nil
}
func (f *recordingAccountSDK) LinkGroup(context.Context, types.JID, types.JID) error {
	f.record("LinkGroup")
	return nil
}
func (f *recordingAccountSDK) UnlinkGroup(context.Context, types.JID, types.JID) error {
	f.record("UnlinkGroup")
	return nil
}
func (f *recordingAccountSDK) UpdateGroupRequestParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantRequestChange) ([]types.GroupParticipant, error) {
	f.record("UpdateGroupRequestParticipants")
	return []types.GroupParticipant{{JID: f.person}}, nil
}
func (f *recordingAccountSDK) UpdateGroupParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantChange) ([]types.GroupParticipant, error) {
	f.record("UpdateGroupParticipants")
	return []types.GroupParticipant{{JID: f.person}}, nil
}
func (f *recordingAccountSDK) CreateNewsletter(context.Context, whatsmeow.CreateNewsletterParams) (*types.NewsletterMetadata, error) {
	f.record("CreateNewsletter")
	return &types.NewsletterMetadata{ID: f.channel}, nil
}
func (f *recordingAccountSDK) GetNewsletterInfoWithInvite(context.Context, string) (*types.NewsletterMetadata, error) {
	f.record("GetNewsletterInfoWithInvite")
	return &types.NewsletterMetadata{ID: f.channel}, nil
}
func (f *recordingAccountSDK) FollowNewsletter(context.Context, types.JID) error {
	f.record("FollowNewsletter")
	return nil
}
func (f *recordingAccountSDK) UnfollowNewsletter(context.Context, types.JID) error {
	f.record("UnfollowNewsletter")
	return nil
}
func (f *recordingAccountSDK) NewsletterToggleMute(context.Context, types.JID, bool) error {
	f.record("NewsletterToggleMute")
	return nil
}
func (f *recordingAccountSDK) NewsletterSendReaction(context.Context, types.JID, types.MessageServerID, string, types.MessageID) error {
	f.record("NewsletterSendReaction")
	return nil
}
func (f *recordingAccountSDK) SendAppState(context.Context, appstate.PatchInfo) error {
	f.record("SendAppState")
	return nil
}
func (f *recordingAccountSDK) SetPrivacySetting(context.Context, types.PrivacySettingType, types.PrivacySetting) (types.PrivacySettings, error) {
	f.record("SetPrivacySetting")
	return types.PrivacySettings{}, nil
}
func (f *recordingAccountSDK) SetDefaultDisappearingTimer(context.Context, time.Duration) error {
	f.record("SetDefaultDisappearingTimer")
	return nil
}
func (f *recordingAccountSDK) SetDisappearingTimer(context.Context, types.JID, time.Duration, time.Time) error {
	f.record("SetDisappearingTimer")
	return nil
}
func (f *recordingAccountSDK) GetBlocklist(context.Context, string) (*types.Blocklist, error) {
	f.record("GetBlocklist")
	return &types.Blocklist{}, nil
}
func (f *recordingAccountSDK) UpdateBlocklist(context.Context, types.JID, events.BlocklistChangeAction, string) (*types.Blocklist, error) {
	f.record("UpdateBlocklist")
	return &types.Blocklist{}, nil
}
func (f *recordingAccountSDK) SendPresence(context.Context, types.Presence) error {
	f.record("SendPresence")
	return nil
}
func (f *recordingAccountSDK) SendChatPresence(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error {
	f.record("SendChatPresence")
	return nil
}

func TestSyntheticVariantSDK(t *testing.T) {
	d, _ := historyFixture(t)
	f := &recordingAccountSDK{group: types.NewJID("100", types.GroupServer), person: types.NewJID("201", types.HiddenUserServer), channel: types.NewJID("300", types.NewsletterServer)}
	// Each row maps advertised actions to their expected SDK calls, in order.
	variants := []struct{ tool, actions, methods string }{
		{"whatsapp_manage_group", "create create_community", "CreateGroup"},
		{"whatsapp_manage_group", "join", "JoinGroupWithLink"},
		{"whatsapp_manage_group", "leave", "LeaveGroup"},
		{"whatsapp_manage_group", "rename", "SetGroupName"},
		{"whatsapp_manage_group", "describe", "SetGroupDescription"},
		{"whatsapp_manage_group", "announce members_can_post", "SetGroupAnnounce"},
		{"whatsapp_manage_group", "lock unlock", "SetGroupLocked"},
		{"whatsapp_manage_group", "require_approval disable_approval", "SetGroupJoinApprovalMode"},
		{"whatsapp_manage_group", "add remove promote demote", "UpdateGroupParticipants"},
		{"whatsapp_manage_group", "approve reject", "UpdateGroupRequestParticipants"},
		{"whatsapp_manage_group", "link", "LinkGroup"},
		{"whatsapp_manage_group", "unlink", "UnlinkGroup"},
		{"whatsapp_manage_group", "reset_invite", "GetGroupInviteLink"},
		{"whatsapp_manage_channel", "create", "CreateNewsletter"},
		{"whatsapp_manage_channel", "follow", "GetNewsletterInfoWithInvite FollowNewsletter"},
		{"whatsapp_manage_channel", "unfollow", "UnfollowNewsletter"},
		{"whatsapp_manage_channel", "mute unmute", "NewsletterToggleMute"},
		{"whatsapp_manage_channel", "react remove_reaction", "NewsletterSendReaction"},
		{"whatsapp_set_chat_timer", "off 24h 7d 90d", "SetDisappearingTimer"},
		{"whatsapp_organize_chat", "pin unpin archive unarchive mute unmute mark_read mark_unread", "SendAppState"},
		{"whatsapp_set_presence", "online offline", "SendPresence"},
		{"whatsapp_set_presence", "typing recording paused", "SendChatPresence"},
		{"whatsapp_set_privacy", "groupadd last status profile readreceipts online calladd messages defense stickers", "SetPrivacySetting"},
		{"whatsapp_set_privacy", "default_timer", "SetDefaultDisappearingTimer"},
		{"whatsapp_set_privacy", "block unblock", "GetBlocklist UpdateBlocklist"},
	}
	verified := map[string]map[string]bool{}
	for _, v := range variants {
		tool := v.tool
		if verified[tool] == nil {
			verified[tool] = map[string]bool{}
		}
		for _, action := range strings.Fields(v.actions) {
			t.Run(tool+"/"+action, func(t *testing.T) {
				if verified[tool][action] || !slices.Contains(strings.Fields(accountTools[tool].actions), action) {
					t.Fatal("duplicate or unknown action", action)
				}
				verified[tool][action] = true
				f.calls = nil
				in := opInput{accountActionInput: accountActionInput{Action: action}, Key: "change"}
				target := accountRef{jid: f.group, kind: "wdg."}
				member := accountRef{jid: f.person, kind: "wam."}
				if tool == "whatsapp_manage_channel" {
					target = accountRef{jid: f.channel, kind: "wac."}
				}
				if tool == "whatsapp_set_privacy" || tool == "whatsapp_set_presence" {
					target = accountRef{jid: f.person, kind: "wdc."}
				}
				in.TargetID = "target"
				switch action {
				case "create", "create_community", "join", "follow":
					in.TargetID = ""
					in.Value = "SyntheticFixture"
					target = accountRef{}
				case "rename", "describe":
					in.Value = "SyntheticFixture"
				case "react":
					in.Value = "X"
					target.kind = "wap."
					target.post = 2
				case "remove_reaction":
					target.kind = "wap."
					target.post = 2
				case "add", "remove", "promote", "demote", "approve", "reject":
					in.MemberID = "member"
				case "link", "unlink":
					in.MemberID = "member"
					target = accountRef{kind: "wdm.", jid: types.NewJID("404", types.GroupServer)}
					member = accountRef{kind: "wdg.", jid: f.group}
				case "default_timer":
					in.TargetID = ""
					in.Value = "24h"
				}
				if tool == "whatsapp_set_privacy" && action != "block" && action != "unblock" && action != "default_timer" {
					in.Value = strings.Fields(privacyChoices[action])[0]
					in.TargetID = ""
				}
				if tool == "whatsapp_set_presence" && (action == "online" || action == "offline") {
					in.TargetID = ""
				}
				if err := validateAccountChange(tool, in); err != nil {
					t.Fatal(err)
				}
				got, err := d.changeAccountVia(t.Context(), f, "g", tool, in, target, member)
				wantStatus := "accepted"
				if tool == "whatsapp_set_presence" || tool == "whatsapp_manage_channel" && (action == "react" || action == "remove_reaction") || tool == "whatsapp_manage_group" && action == "join" {
					wantStatus = "submitted"
				}
				if err != nil || got.Status != wantStatus || !slices.Equal(f.calls, strings.Fields(v.methods)) {
					t.Fatalf("provider calls %v vs %s result %+v err %v", f.calls, v.methods, got, err)
				}
			})
		}
	}
	for tool, spec := range accountTools {
		if spec.read {
			continue
		}
		for _, action := range strings.Fields(spec.actions) {
			if !verified[tool][action] {
				t.Errorf("untested provider action %s/%s", tool, action)
			}
		}
	}

}

type allAccountReader struct{ groupAccessFixture }

func (f *allAccountReader) TryFetchPrivacySettings(_ context.Context, fresh bool) (*types.PrivacySettings, error) {
	if !fresh {
		return nil, invalid
	}
	return &types.PrivacySettings{GroupAdd: types.PrivacySettingAll}, nil
}
func (f *allAccountReader) GetSubscribedNewsletters(context.Context) ([]*types.NewsletterMetadata, error) {
	return []*types.NewsletterMetadata{{ID: f.channel, ThreadMeta: types.NewsletterThreadMetadata{Name: types.NewsletterText{Text: "Synthetic channel"}}}}, nil
}
func (f *allAccountReader) GetBlocklist(context.Context, string) (*types.Blocklist, error) {
	return &types.Blocklist{Items: []types.BlocklistItem{{LID: f.person, Active: true}, {LID: types.NewJID("999", types.HiddenUserServer), Active: false}}}, nil
}
func TestSyntheticAllAccountReadTools(t *testing.T) {
	d, _ := historyFixture(t)
	f := &allAccountReader{groupAccessFixture: groupAccessFixture{testAccountSource: testAccountSource{person: types.NewJID("101", types.HiddenUserServer), group: types.NewJID("202", types.GroupServer), channel: types.NewJID("303", types.NewsletterServer)}}}
	for tool, spec := range accountTools {
		if !spec.read {
			continue
		}
		t.Run(tool, func(t *testing.T) {
			target := accountRef{kind: "wdg.", jid: f.group}
			switch tool {
			case "whatsapp_list_community_members", "whatsapp_list_community_groups":
				target.kind = "wdm."
			case "whatsapp_read_channel":
				target = accountRef{kind: "wac.", jid: f.channel}
			case "whatsapp_get_presence":
				target = accountRef{kind: "wdc.", jid: f.person}
			}
			in := opInput{Limit: 1}
			if spec.fields == "target_id" {
				var err error
				in.TargetID, err = d.archive.accountHandle("read", target)
				if err != nil {
					t.Fatal(err)
				}
				target, err = d.accountTarget(t.Context(), "read", in.TargetID, targetKinds(tool, ""))
				if err != nil {
					t.Fatal(err)
				}
			}
			page, err := d.readAccountVia(t.Context(), f, "read", tool, in, target)
			if err != nil || len(page.Items) != 1 || page.Items[0].Label == "" {
				t.Fatalf("%+v %v", page, err)
			}
			if tool == "whatsapp_list_blocked" && page.Cursor != "" {
				t.Fatal("inactive contact included")
			}
			if tool == "whatsapp_get_group_invite" && f.reset {
				t.Fatal("invite unexpectedly reset")
			}
		})
	}
}
