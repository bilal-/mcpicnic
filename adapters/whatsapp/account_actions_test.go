package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type testAccountSource struct {
	accountReader
	accountWriter
	group, channel, person                           types.JID
	subgroupCalls, groupCalls, channelCalls, renames int
	presence                                         whatsmeow.EventHandler
	fail                                             error
}

func (f *testAccountSource) GetSubGroups(ctx context.Context, group types.JID) ([]*types.GroupLinkTarget, error) {
	f.subgroupCalls++
	return []*types.GroupLinkTarget{{JID: f.group, GroupName: types.GroupName{Name: "Announcements"}, GroupIsDefaultSub: types.GroupIsDefaultSub{IsDefaultSubGroup: true}}}, f.fail
}
func (f *testAccountSource) GetLinkedGroupsParticipants(ctx context.Context, parent types.JID) ([]types.JID, error) {
	return []types.JID{f.person, f.person, types.StatusBroadcastJID}, f.fail
}
func (f *testAccountSource) SetDisappearingTimer(ctx context.Context, j types.JID, timer time.Duration, at time.Time) error {
	if j != f.group || timer != 24*time.Hour || at.IsZero() {
		return invalid
	}
	return f.fail
}
func (f *testAccountSource) GetGroupInfo(ctx context.Context, group types.JID) (*types.GroupInfo, error) {
	f.groupCalls++
	return &types.GroupInfo{JID: group, Participants: []types.GroupParticipant{{JID: f.person, IsAdmin: true, DisplayName: "Synthetic participant"}}}, f.fail
}
func (f *testAccountSource) GetNewsletterMessages(ctx context.Context, j types.JID, param *whatsmeow.GetNewsletterMessagesParams) ([]*types.NewsletterMessage, error) {
	f.channelCalls++
	var out []*types.NewsletterMessage
	for _, id := range []int{1, 2, 3} {
		if param.Before != 0 && id >= param.Before {
			continue
		}
		out = append(out, &types.NewsletterMessage{MessageServerID: id, Timestamp: time.Unix(int64(1700000000+id), 0), Message: &waE2E.Message{Conversation: proto.String("Synthetic update")}})
	}
	return out, f.fail
}
func (f *testAccountSource) GetGroupInviteLink(ctx context.Context, group types.JID, reset bool) (string, error) {
	return "https://chat.whatsapp.com/SyntheticFixture", f.fail
}
func (f *testAccountSource) GetBlocklist(context.Context, string) (*types.Blocklist, error) {
	return &types.Blocklist{}, f.fail
}
func (f *testAccountSource) SetGroupName(_ context.Context, _ types.JID, _ string) error {
	f.renames++
	return f.fail
}
func (f *testAccountSource) AddEventHandler(h whatsmeow.EventHandler) uint32 {
	f.presence = h
	return 17
}
func (f *testAccountSource) RemoveEventHandler(id uint32) bool { f.presence = nil; return id == 17 }
func (f *testAccountSource) SubscribePresence(_ context.Context, jid types.JID) error {
	f.presence(&events.Presence{From: types.NewJID("foreign", types.DefaultUserServer), Unavailable: true})
	f.presence(&events.Presence{From: jid, Unavailable: false})
	return f.fail
}

func TestAccountToolsMatchContracts(t *testing.T) {
	source, err := os.ReadFile("../../contracts/account-actions.json")
	if err != nil {
		t.Fatal(err)
	}
	type prop struct {
		Enum []string `json:"enum"`
	}
	var catalog map[string]struct {
		Mutating bool
		Input    struct{ Properties map[string]prop }
	}
	if err = json.Unmarshal(source, &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog) != len(accountTools) {
		t.Fatal("catalog and handler count differ")
	}
	for op, spec := range accountTools {
		entry, ok := catalog[op]
		if !ok || entry.Mutating == spec.read {
			t.Fatal("missing or wrong mutability", op)
		}
		if !slices.Equal(entry.Input.Properties["action"].Enum, strings.Fields(spec.actions)) {
			t.Fatal("action enum differs", op)
		}
	}
}
func TestAccountParserChecksActionArguments(t *testing.T) {
	for _, c := range []struct {
		op, body string
		ok       bool
	}{
		{"whatsapp_list_community_groups", `{"target_id":"wdm.fixture","limit":1}`, true},
		{"whatsapp_list_community_groups", `{}`, false},
		{"whatsapp_manage_group", `{"action":"rename","target_id":"wdg.fixture","value":"Group","idempotency_key":"abcd"}`, true},
		{"whatsapp_manage_group", `{"action":"rename","value":"Group","idempotency_key":"abcd"}`, false},
		{"whatsapp_manage_group", `{"action":"remove","target_id":"wdg.fixture","member_id":"wam.fixture","value":"bad","idempotency_key":"key"}`, false},
		{"whatsapp_set_privacy", `{"action":"online","value":"contacts","idempotency_key":"key"}`, false},
		{"whatsapp_set_presence", `{"action":"online","action":"typing","idempotency_key":"key","target_id":"other"}`, false},
		{"whatsapp_manage_channel", `{"action":"follow","value":"https://external.invalid","idempotency_key":"key"}`, false},
		{"whatsapp_set_privacy", `{"action":"block","target_id":"handle","idempotency_key":"key"}`, true},
		{"whatsapp_organize_chat", `{"action":"mute","target_id":"handle","idempotency_key":null}`, false},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		_, err := parseAccountAction(c.op, r, httptest.NewRecorder())
		if (err == nil) != c.ok {
			t.Errorf("%s %s: %v", c.op, c.body, err)
		}
	}
}

func TestAccountDirectoriesAndChannelPagination(t *testing.T) {
	ctx := t.Context()
	d, _ := directoryFixture(t)
	foreign, _ := directoryFixture(t)
	fixture := &testAccountSource{group: types.NewJID("777", types.GroupServer), person: types.NewJID("888", types.HiddenUserServer), channel: types.NewJID("222", types.NewsletterServer)}
	parent := accountRef{kind: "wdm.", jid: types.NewJID("555", types.GroupServer)}
	handle, err := d.archive.accountHandle("g", parent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.accountTarget(ctx, "g", handle, targetKinds("whatsapp_list_community_groups", "")); err != nil {
		t.Fatal(err)
	}
	if _, err = d.accountTarget(ctx, "g", handle, targetKinds("whatsapp_read_channel", "")); err != denied {
		t.Fatal("wrong kind", err)
	}
	if _, err = d.accountTarget(ctx, "other", handle, "wdm."); err == nil {
		t.Fatal("cross grant")
	}
	if _, err = foreign.accountTarget(ctx, "g", handle, "wdm."); err == nil {
		t.Fatal("cross account")
	}
	input := opInput{Limit: 1}
	communityMembers, err := d.readAccountVia(ctx, fixture, "g", "whatsapp_list_community_members", input, parent)
	if err != nil || len(communityMembers.Items) != 1 || communityMembers.Items[0].Detail != "" || communityMembers.Cursor != "" {
		t.Fatal("deduplicated aggregate roster", communityMembers, err)
	}
	groups, err := d.readAccountVia(ctx, fixture, "g", "whatsapp_list_community_groups", input, parent)
	if err != nil || len(groups.Items) != 1 || groups.Items[0].Detail != "Announcement group" {
		t.Fatal(groups, err)
	}
	grp, err := d.accountTarget(ctx, "g", groups.Items[0].ID, "wdg.")
	if err != nil || grp.jid != fixture.group {
		t.Fatal(err)
	}
	members, err := d.readAccountVia(ctx, fixture, "g", "whatsapp_list_group_members", input, grp)
	if err != nil || len(members.Items) != 1 || members.Items[0].Detail != "Admin" || members.Items[0].Label != "Synthetic participant" {
		t.Fatal(members, err)
	}
	member, err := d.accountTarget(ctx, "g", members.Items[0].ID, "wam.")
	if err != nil || member.jid != fixture.person {
		t.Fatal(err)
	}
	ch := accountRef{kind: "wac.", jid: fixture.channel}
	page, err := d.readAccountVia(ctx, fixture, "g", "whatsapp_read_channel", input, ch)
	if err != nil || page.Cursor == "" || len(page.Items) != 1 || page.Items[0].Label != "Synthetic update" {
		t.Fatal(page, err)
	}
	post, err := d.accountTarget(ctx, "g", page.Items[0].ID, "wap.")
	if err != nil || post.post != 3 || post.jid != fixture.channel {
		t.Fatal(err)
	}
	input.Cursor = page.Cursor
	next, err := d.readAccountVia(ctx, fixture, "g", "whatsapp_read_channel", input, ch)
	if err != nil || len(next.Items) != 1 {
		t.Fatal(next, err)
	}
	post, err = d.accountTarget(ctx, "g", next.Items[0].ID, "wap.")
	if err != nil || post.post != 2 {
		t.Fatal(post, err)
	}
	if _, err = d.readAccountVia(ctx, fixture, "wrong", "whatsapp_read_channel", input, ch); err != invalidCursor || fixture.channelCalls != 2 {
		t.Fatal("replayed cursor reached provider")
	}
	input.Cursor = ""
	fixture.fail = whatsmeow.ErrNotInGroup
	if _, err = d.readAccountVia(ctx, fixture, "g", "whatsapp_list_group_members", input, grp); err != providerForbidden {
		t.Fatal(err)
	}
}

func TestAccountPresenceIgnoresUnrelatedEvents(t *testing.T) {
	fixture := &testAccountSource{person: types.NewJID("888", types.HiddenUserServer)}
	page, err := observeAccountPresence(t.Context(), fixture, fixture.person, types.EmptyJID)
	if err != nil || len(page.Items) != 1 || page.Items[0].Label != "Online" || fixture.presence != nil {
		t.Fatal(page, err)
	}
}

func TestAccountStateChangeReplayAndUncertainOutcomes(t *testing.T) {
	d, _ := directoryFixture(t)
	ctx := t.Context()
	fixture := &testAccountSource{group: types.NewJID("555", types.GroupServer)}
	in := opInput{accountActionInput: accountActionInput{Action: "rename", Value: "Synthetic group"}}
	apply := func(ctx context.Context) (accountChangeResult, error) {
		return d.changeAccountVia(ctx, fixture, "grant", "whatsapp_manage_group", in, accountRef{kind: "wdg.", jid: fixture.group}, accountRef{})
	}
	for range 2 {
		r, err := d.archive.onceAccountAction(ctx, "grant", "key", "same", false, apply)
		if err != nil || r.Status != "accepted" {
			t.Fatal(r, err)
		}
	}
	if fixture.renames != 1 {
		t.Fatal("duplicate provider write")
	}
	if _, err := d.archive.onceAccountAction(ctx, "grant", "key", "different", false, apply); err != conflicting {
		t.Fatal(err)
	}
	if _, err := d.archive.onceAccountAction(ctx, "grant", "new", "same", true, apply); err != missing {
		t.Fatal(err)
	}
	fixture.fail = errors.New("transport closed after dispatch")
	for range 2 {
		if _, err := d.archive.onceAccountAction(ctx, "grant", "uncertain", "same", false, apply); err != uncertain {
			t.Fatal(err)
		}
	}
	if fixture.renames != 2 {
		t.Fatal("uncertain provider write replayed")
	}
	fixture.fail = whatsmeow.ErrIQForbidden
	if _, err := d.archive.onceAccountAction(ctx, "grant", "denied", "same", false, apply); err != providerForbidden {
		t.Fatal(err)
	}
	fixture.fail = nil
	if _, err := d.archive.onceAccountAction(ctx, "grant", "denied", "same", false, apply); err != providerForbidden {
		t.Fatal("retry lost the original WhatsApp refusal", err)
	}
	if fixture.renames != 3 {
		t.Fatal("rejected provider write replayed")
	}
	if _, err := d.archive.onceAccountAction(ctx, "grant", "new-intent", "same", false, apply); err != nil || fixture.renames != 4 {
		t.Fatal("fresh intent failed after WhatsApp permission changed", err)
	}
}

func TestAccountProviderSeparatesAuthorizationFromLinkState(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want *opError
	}{
		{whatsmeow.ErrIQNotAuthorized, providerForbidden},
		{whatsmeow.ErrGroupInviteLinkUnauthorized, providerForbidden},
		{whatsmeow.ErrNotLoggedIn, needsPairing},
		{whatsmeow.ErrNotConnected, unavailable},
	} {
		if got := accountProviderError(tc.err); got != tc.want {
			t.Errorf("%v mapped to %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestAccountMutationReservationDuringProviderTimeout(t *testing.T) {
	d, _ := directoryFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := d.archive.onceAccountAction(t.Context(), "grant", "one", "fp", false, func(context.Context) (accountChangeResult, error) {
			close(entered)
			<-release
			return accountChangeResult{Status: "submitted"}, nil
		})
		done <- err
	}()
	<-entered
	_, err := d.archive.onceAccountAction(t.Context(), "grant", "one", "fp", false, func(context.Context) (accountChangeResult, error) {
		t.Error("concurrent duplicate reached WhatsApp")
		return accountChangeResult{}, uncertain
	})
	close(release)
	if err != uncertain || <-done != nil {
		t.Fatal("expected pending then locally submitted", err)
	}
	r, err := d.archive.onceAccountAction(t.Context(), "grant", "one", "fp", true, nil)
	if err != nil || r.Status != "submitted" {
		t.Fatal("expired handle replay should recover dispatch outcome", r, err)
	}
}

func TestAccountDirectoryHandleExpires(t *testing.T) {
	d, _ := directoryFixture(t)
	now := time.Now().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	id, err := d.archive.accountHandle("grant", accountRef{kind: "wac.", jid: types.NewJID("567", types.NewsletterServer)})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	_, err = d.executeAccountAction(t.Context(), "grant", "whatsapp_read_channel", opInput{accountActionInput: accountActionInput{TargetID: id}, Limit: 1})
	if err != missing {
		t.Fatal("expired handle reached provider", err)
	}
}

func TestAccountPredispatchFailureReleasesKey(t *testing.T) {
	d, _ := directoryFixture(t)
	ctx := t.Context()
	result, err := d.archive.onceAccountAction(ctx, "grant", "retry", "original", false, func(context.Context) (accountChangeResult, error) {
		return accountChangeResult{}, &accountNotDispatched{errors.New("read failed before WhatsApp mutation")}
	})
	if result.Status != "" || err != unavailable {
		t.Fatal("provider read failure misreported", result, err)
	}
	result, err = d.archive.onceAccountAction(ctx, "grant", "retry", "original", false, func(context.Context) (accountChangeResult, error) {
		return accountChangeResult{Status: "accepted"}, nil
	})
	if result.Status != "accepted" || err != nil {
		t.Fatal("retry after pre-dispatch failure was blocked", result, err)
	}
}

func TestPerChatExpiryIsAppliedAfterProviderAcceptance(t *testing.T) {
	d, _ := directoryFixture(t)
	f := &testAccountSource{group: types.NewJID("123", types.GroupServer)}
	op := opInput{accountActionInput: accountActionInput{Action: "24h"}}
	res, err := d.changeAccountVia(t.Context(), f, "g", "whatsapp_set_chat_timer", op, accountRef{jid: f.group, kind: "wdg."}, accountRef{})
	if err != nil || res.Status != "accepted" {
		t.Fatal(res, err)
	}
}

type groupAccessFixture struct {
	testAccountSource
	lastGroup types.JID
	reset     bool
}

func (f *groupAccessFixture) GetLinkedGroupsParticipants(ctx context.Context, group types.JID) ([]types.JID, error) {
	f.lastGroup = group
	return f.testAccountSource.GetLinkedGroupsParticipants(ctx, group)
}

func (f *groupAccessFixture) GetGroupRequestParticipants(_ context.Context, group types.JID) ([]types.GroupParticipantRequest, error) {
	f.lastGroup = group
	return []types.GroupParticipantRequest{{JID: f.person, RequestedAt: time.Unix(1700000000, 0)}}, f.fail
}

func (f *groupAccessFixture) GetGroupInviteLink(ctx context.Context, group types.JID, reset bool) (string, error) {
	f.lastGroup, f.reset = group, reset
	return f.testAccountSource.GetGroupInviteLink(ctx, group, reset)
}

func TestMembershipAndInviteReadsDistinguishProviderRefusal(t *testing.T) {
	d, _ := historyFixture(t)
	f := &groupAccessFixture{testAccountSource: testAccountSource{person: types.NewJID("101", types.HiddenUserServer)}}
	group := types.NewJID("303", types.GroupServer)
	for _, tc := range []struct {
		op, kind     string
		refusal      error
		code, reason string
	}{
		{"whatsapp_list_community_members", "wdm.", &whatsmeow.IQError{Code: 403, Text: "different-server-reason"}, "provider_forbidden", "forbidden"},
		{"whatsapp_list_join_requests", "wdg.", whatsmeow.ErrIQNotAllowed, "provider_request_rejected", "not_allowed"},
		{"whatsapp_get_group_invite", "wdg.", whatsmeow.ErrGroupInviteLinkUnauthorized, "provider_forbidden", "invite_permission"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			handle, err := d.archive.accountHandle("g", accountRef{jid: group, kind: tc.kind})
			if err != nil {
				t.Fatal(err)
			}
			target, err := d.accountTarget(t.Context(), "g", handle, targetKinds(tc.op, ""))
			if err != nil {
				t.Fatal(err)
			}
			f.fail = nil
			page, err := d.readAccountVia(t.Context(), f, "g", tc.op, opInput{Limit: 25}, target)
			if err != nil || len(page.Items) != 1 || f.lastGroup != group || f.reset {
				t.Fatalf("read returned %v, %v; wrong target or reset: %v %t", page, err, f.lastGroup, f.reset)
			}
			f.fail = tc.refusal
			_, err = d.readAccountVia(t.Context(), f, "g", tc.op, opInput{Limit: 25}, target)
			var detail *opError
			if !errors.As(err, &detail) || detail.Code != tc.code || detail.ProviderReason != tc.reason {
				t.Fatalf("provider refusal: %v", err)
			}
			if _, err = d.accountTarget(t.Context(), "another-grant", handle, targetKinds(tc.op, "")); err != missing {
				t.Fatalf("other grant resolved handle: %v", err)
			}
		})
	}
}

type presenceWriter struct {
	accountWriter
	target types.JID
	global types.Presence
	chat   types.ChatPresence
	media  types.ChatPresenceMedia
}

func (f *presenceWriter) SendPresence(_ context.Context, state types.Presence) error {
	f.global = state
	return nil
}

func (f *presenceWriter) SendChatPresence(_ context.Context, target types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error {
	f.target, f.chat, f.media = target, state, media
	return nil
}

func TestPresenceWriteReportsSubmission(t *testing.T) {
	d, _ := historyFixture(t)
	j := types.NewJID("303", types.GroupServer)
	for _, tc := range []struct {
		action string
		global types.Presence
		chat   types.ChatPresence
		media  types.ChatPresenceMedia
	}{
		{"online", types.PresenceAvailable, "", ""},
		{"offline", types.PresenceUnavailable, "", ""},
		{"typing", "", types.ChatPresenceComposing, types.ChatPresenceMediaText},
		{"recording", "", types.ChatPresenceComposing, types.ChatPresenceMediaAudio},
		{"paused", "", types.ChatPresencePaused, types.ChatPresenceMediaText},
	} {
		f := &presenceWriter{}
		out, err := d.changeAccountVia(t.Context(), f, "g", "whatsapp_set_presence", opInput{accountActionInput: accountActionInput{Action: tc.action}}, accountRef{jid: j}, accountRef{})
		if err != nil || out.Status != "submitted" || f.global != tc.global || f.chat != tc.chat || f.media != tc.media || (tc.chat != "" && f.target != j) {
			t.Fatalf("%s: %+v %+v %v", tc.action, out, f, err)
		}
	}
}

func TestGroupReadErrorOnlyExposesBoundedProviderEvidence(t *testing.T) {
	for _, tc := range []struct {
		err          error
		code, reason string
	}{
		{whatsmeow.ErrNotLoggedIn, "needs_pairing", ""},
		{whatsmeow.ErrGroupNotFound, "not_found", ""},
		{whatsmeow.ErrNotInGroup, "provider_forbidden", "not_participating"},
		{whatsmeow.ErrIQNotAuthorized, "provider_forbidden", "not_authorized"},
		{whatsmeow.ErrIQForbidden, "provider_forbidden", "forbidden"},
		{whatsmeow.ErrIQBadRequest, "provider_request_rejected", "bad_request"},
		{whatsmeow.ErrIQNotAllowed, "provider_request_rejected", "not_allowed"},
		{whatsmeow.ErrIQNotAcceptable, "provider_request_rejected", "not_acceptable"},
		{&whatsmeow.IQError{Code: 403, Text: "private JID"}, "provider_forbidden", "forbidden"},
		{errors.New("private JID"), "temporarily_unavailable", ""},
	} {
		got := groupReadError(tc.err)
		body, err := json.Marshal(got)
		if err != nil || got.Code != tc.code || got.ProviderReason != tc.reason || strings.Contains(string(body), "private JID") {
			t.Fatalf("response = %s, marshal error = %v", body, err)
		}
	}
}

type selfRoleRoster struct {
	testAccountSource
	participants []types.GroupParticipant
}

func (f *selfRoleRoster) GetGroupInfo(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
	return &types.GroupInfo{JID: jid, Participants: f.participants}, nil
}

func TestRosterReturnsKnownLinkedRoleAcrossPages(t *testing.T) {
	d, _ := directoryFixture(t)
	d.setIdentity(types.NewJID("411", types.DefaultUserServer), types.NewJID("412", types.HiddenUserServer))
	self := d.self.Load()
	group := accountRef{jid: types.NewJID("1234", types.GroupServer), kind: "wdg."}
	foreign := types.NewJID("333", types.DefaultUserServer)
	for _, tc := range []struct {
		name, want string
		person     types.GroupParticipant
	}{
		{"direct JID", "Admin", types.GroupParticipant{JID: self.jid, IsAdmin: true}},
		{"alternate PN", "Super admin", types.GroupParticipant{JID: types.NewJID("234", types.HiddenUserServer), PhoneNumber: self.jid, IsSuperAdmin: true}},
		{"alternate LID", "Member", types.GroupParticipant{JID: types.NewJID("235", types.DefaultUserServer), LID: self.lid}},
		{"unmatched", "", types.GroupParticipant{JID: types.NewJID("236", types.DefaultUserServer), IsAdmin: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.person.DisplayName = "Z Fixture"
			f := &selfRoleRoster{participants: []types.GroupParticipant{{JID: foreign, DisplayName: "A Fixture", IsAdmin: true}, tc.person}}
			page, err := d.readAccountVia(t.Context(), f, "grant", "whatsapp_list_group_members", opInput{Limit: 1}, group)
			if err != nil || page.LinkedAccountRole != tc.want || len(page.Items) != 1 || page.Items[0].Detail != "Admin" || page.Cursor == "" {
				t.Fatal(page, err)
			}
			next, err := d.readAccountVia(t.Context(), f, "grant", "whatsapp_list_group_members", opInput{Limit: 1, Cursor: page.Cursor}, group)
			if err != nil || next.LinkedAccountRole != tc.want || len(next.Items) != 1 || strings.HasSuffix(next.Items[0].Detail, "(linked account)") != (tc.want != "") {
				t.Fatal(next, err)
			}
		})
	}
}

type aliasPresenceSource struct {
	testAccountSource
	send func(types.JID)
}

func (f *aliasPresenceSource) SubscribePresence(_ context.Context, j types.JID) error {
	f.send(j)
	return nil
}

func TestPresenceMatchesOnlyVerifiedContactAliases(t *testing.T) {
	d, dir := directoryFixture(t)
	unrelated := types.NewJID("453", types.HiddenUserServer)
	for _, typing := range []bool{false, true} {
		f := &aliasPresenceSource{}
		f.send = func(subscribed types.JID) {
			if subscribed != dir.pn {
				t.Fatalf("wrong subscription address: %v", subscribed)
			}
			f.presence(&events.Presence{From: unrelated, Unavailable: true})
			f.presence(&events.ChatPresence{MessageSource: types.MessageSource{Chat: dir.pn, Sender: unrelated}, State: types.ChatPresencePaused})
			if typing {
				f.presence(&events.ChatPresence{MessageSource: types.MessageSource{Chat: dir.pn, Sender: dir.lid}, State: types.ChatPresenceComposing})
			} else {
				f.presence(&events.Presence{From: dir.lid})
			}
		}
		page, err := d.readAccountVia(t.Context(), f, "g", "whatsapp_get_presence", opInput{Limit: 10}, accountRef{jid: dir.pn, kind: "wdc."})
		want := "Online"
		if typing {
			want = string(types.ChatPresenceComposing)
		}
		if err != nil || len(page.Items) != 1 || page.Items[0].Label != want || f.presence != nil {
			t.Fatal(page, err)
		}
	}
}
