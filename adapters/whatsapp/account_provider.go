package main

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Provider boundaries let ordinary adapter tests exercise concrete tool behavior
// with synthetic group membership, channels and acknowledgements.
type accountReader interface {
	GetLinkedGroupsParticipants(context.Context, types.JID) ([]types.JID, error)
	GetSubGroups(context.Context, types.JID) ([]*types.GroupLinkTarget, error)
	GetGroupInviteLink(context.Context, types.JID, bool) (string, error)
	GetGroupRequestParticipants(context.Context, types.JID) ([]types.GroupParticipantRequest, error)
	GetGroupInfo(context.Context, types.JID) (*types.GroupInfo, error)
	GetSubscribedNewsletters(context.Context) ([]*types.NewsletterMetadata, error)
	GetNewsletterMessages(context.Context, types.JID, *whatsmeow.GetNewsletterMessagesParams) ([]*types.NewsletterMessage, error)
	TryFetchPrivacySettings(context.Context, bool) (*types.PrivacySettings, error)
	GetBlocklist(context.Context, string) (*types.Blocklist, error)
	AddEventHandler(whatsmeow.EventHandler) uint32
	RemoveEventHandler(uint32) bool
	SubscribePresence(context.Context, types.JID) error
}

func (d *whatsappDevice) readAccount(ctx context.Context, grant, op string, in opInput, target accountRef) (any, error) {
	if d.client == nil || !d.client.IsConnected() {
		return nil, accountOffline
	}
	return d.readAccountVia(ctx, d.client, grant, op, in, target)
}

func (d *whatsappDevice) readAccountVia(ctx context.Context, c accountReader, grant, op string, in opInput, target accountRef) (accountPage, error) {
	if in.Limit < 1 || in.Limit > 100 {
		return accountPage{}, invalid
	}
	scope := d.archive.mac("account-list-scope", grant, op, target.jid.String())
	p, err := d.archive.position(scope, in.Cursor)
	if err != nil {
		return accountPage{}, err
	}
	timed, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var entries []accountEntry
	var linkedRole string
	switch op {
	case "whatsapp_list_community_members":
		people, err := c.GetLinkedGroupsParticipants(timed, target.jid)
		if err != nil {
			return accountPage{}, groupReadError(err)
		}
		seen := make(map[types.JID]bool)
		for _, item := range people {
			j := item.ToNonAD()
			if !directJID(j) || seen[j] {
				continue
			}
			seen[j] = true
			entries = append(entries, accountEntry{key: j.String(), ref: accountRef{kind: "wam.", jid: j, source: memberSources[op]}, label: d.contactName(timed, j, "Member", grant)})
		}
	case "whatsapp_list_community_groups":
		groups, err := c.GetSubGroups(timed, target.jid)
		if err != nil {
			return accountPage{}, accountProviderError(err)
		}
		for _, g := range groups {
			if g == nil || g.JID.Server != types.GroupServer || g.JID.User == "" {
				continue
			}
			detail := "Group"
			if g.IsDefaultSubGroup {
				detail = "Announcement group"
			}
			entries = append(entries, accountEntry{ref: accountRef{jid: g.JID, kind: "wdg."}, key: g.JID.String(), label: g.Name, detail: detail})
		}
	case "whatsapp_get_group_invite":
		link, err := c.GetGroupInviteLink(timed, target.jid, false)
		if err != nil {
			return accountPage{}, groupReadError(err)
		}
		if !strings.HasPrefix(link, "https://chat.whatsapp.com/") {
			return accountPage{}, unavailable
		}
		entries = append(entries, accountEntry{key: "invite", label: "Group invite link", detail: link})
	case "whatsapp_list_join_requests":
		requests, err := c.GetGroupRequestParticipants(timed, target.jid)
		if err != nil {
			return accountPage{}, groupReadError(err)
		}
		for _, r := range requests {
			j := r.JID.ToNonAD()
			if !directJID(j) {
				continue
			}
			entries = append(entries, accountEntry{key: j.String(), label: d.contactName(timed, j, "Applicant", grant), at: r.RequestedAt, ref: accountRef{kind: "wam.", jid: j, source: memberSources[op]}})
		}
	case "whatsapp_list_group_members":
		group, err := c.GetGroupInfo(timed, target.jid)
		if err != nil {
			return accountPage{}, accountProviderError(err)
		}
		if group == nil || group.JID != target.jid {
			return accountPage{}, unavailable
		}
		self := d.self.Load()
		for _, m := range group.Participants {
			j := m.JID.ToNonAD()
			if !directJID(j) {
				continue
			}
			role := "Member"
			if m.IsSuperAdmin {
				role = "Super admin"
			} else if m.IsAdmin {
				role = "Admin"
			}
			if self != nil && m.Error == 0 {
				for _, id := range [...]types.JID{j, m.PhoneNumber.ToNonAD(), m.LID.ToNonAD()} {
					if !id.IsEmpty() && (id == self.jid || id == self.lid) {
						linkedRole = role
						role += " (linked account)"
						break
					}
				}
			}
			label := m.DisplayName
			if label == "" {
				label = d.contactName(timed, j, "Member", grant)
			}
			entries = append(entries, accountEntry{ref: accountRef{jid: j, kind: "wam.", source: memberSources[op]}, key: j.String(), label: label, detail: role})
		}
	case "whatsapp_list_channels":
		channels, err := c.GetSubscribedNewsletters(timed)
		if err != nil {
			return accountPage{}, accountProviderError(err)
		}
		for _, ch := range channels {
			if ch == nil || ch.ID.Server != types.NewsletterServer || ch.ID.User == "" {
				continue
			}
			role := ""
			if ch.ViewerMeta != nil {
				role = string(ch.ViewerMeta.Role)
			}
			entries = append(entries, accountEntry{ref: accountRef{jid: ch.ID, kind: "wac."}, key: ch.ID.String(), label: ch.ThreadMeta.Name.Text, detail: role})
		}
	case "whatsapp_read_channel":
		return d.readChannel(timed, c, grant, scope, p, in.Limit, target.jid)
	case "whatsapp_get_privacy":
		settings, err := c.TryFetchPrivacySettings(timed, true)
		if err != nil {
			return accountPage{}, accountProviderError(err)
		}
		if settings == nil {
			return accountPage{}, unavailable
		}
		values := map[string]types.PrivacySetting{"groupadd": settings.GroupAdd, "last": settings.LastSeen, "status": settings.Status, "profile": settings.Profile, "readreceipts": settings.ReadReceipts, "online": settings.Online, "calladd": settings.CallAdd, "messages": settings.Messages, "defense": settings.Defense, "stickers": settings.Stickers}
		for k, v := range values {
			if v != "" {
				entries = append(entries, accountEntry{key: k, label: k, detail: string(v)})
			}
		}
	case "whatsapp_list_blocked":
		blocks, err := c.GetBlocklist(timed, "")
		if err != nil {
			return accountPage{}, accountProviderError(err)
		}
		if blocks == nil {
			return accountPage{}, unavailable
		}
		for _, item := range blocks.Items {
			if !item.Active {
				continue
			}
			j := item.LID
			if !directJID(j) {
				j = item.PN
			}
			if !directJID(j) {
				continue
			}
			entries = append(entries, accountEntry{key: j.String(), ref: accountRef{jid: j, kind: "wam.", source: memberSources[op]}, label: d.contactName(timed, j, "Blocked contact", grant)})
		}
	case "whatsapp_get_presence":
		if in.Cursor != "" {
			return accountPage{}, invalid
		}
		var alternate types.JID
		if d.directory != nil {
			// An unavailable local mapping still permits an exact-address observation.
			verified, _ := d.verifiedAlternate(timed, target.jid)
			alternate = verified.jid
		}
		return observeAccountPresence(timed, c, target.jid, alternate)
	default:
		return accountPage{}, missing
	}
	page, err := d.archive.accountPage(grant, scope, p, entries, in.Limit)
	page.LinkedAccountRole = linkedRole
	return page, err
}

func (d *whatsappDevice) contactName(ctx context.Context, j types.JID, fallback, grant string) string {
	if d.client != nil && d.client.Store != nil && d.client.Store.Contacts != nil {
		contact, err := d.client.Store.Contacts.GetContact(ctx, j)
		if err == nil && contactLabel(contact) != "" {
			return contactLabel(contact)
		}
	}
	return fallback + " " + d.archive.mac("account-contact-label", grant, j.String())[:6]
}

func (d *whatsappDevice) readChannel(ctx context.Context, c accountReader, grant, scope string, p position, limit int, j types.JID) (accountPage, error) {
	page := accountPage{Items: []accountItem{}}
	before := 0
	if p.ID != "" {
		var err error
		before, err = strconv.Atoi(p.ID)
		if err != nil || before < 1 {
			return page, invalid
		}
	}
	msgs, err := c.GetNewsletterMessages(ctx, j, &whatsmeow.GetNewsletterMessagesParams{Count: limit + 1, Before: before})
	if err != nil {
		return page, accountProviderError(err)
	}
	var valid []*types.NewsletterMessage
	for _, m := range msgs {
		if m != nil && m.MessageServerID > 0 && (before == 0 || m.MessageServerID < before) {
			valid = append(valid, m)
		}
	}
	slices.SortFunc(valid, func(a, b *types.NewsletterMessage) int { return cmp.Compare(b.MessageServerID, a.MessageServerID) })
	for _, m := range valid[:min(limit, len(valid))] {
		id, err := d.archive.accountHandle(grant, accountRef{kind: "wap.", jid: j, post: m.MessageServerID})
		if err != nil {
			return page, err
		}
		body := cmp.Or(m.Message.GetConversation(), m.Message.GetExtendedTextMessage().GetText(), m.Message.GetImageMessage().GetCaption(), m.Message.GetVideoMessage().GetCaption(), m.Message.GetDocumentMessage().GetCaption())
		item := accountItem{ID: id, Label: bounded(cmp.Or(body, m.Type, "Channel update"), 4096)}
		if !m.Timestamp.IsZero() {
			item.Timestamp = m.Timestamp.UTC().Format(time.RFC3339)
		}
		page.Items = append(page.Items, item)
	}
	if len(valid) > limit {
		page.Cursor = d.archive.cursor(scope, position{ID: strconv.Itoa(valid[limit-1].MessageServerID)})
	}
	return page, nil
}

// No presence history is kept. Only the requested contact can satisfy the
// short, synchronous subscription. The client's own online state is untouched.
func observeAccountPresence(ctx context.Context, c accountReader, j, alternate types.JID) (accountPage, error) {
	matchesContact := func(address types.JID) bool {
		id := address.ToNonAD()
		return !id.IsEmpty() && (id == j || id == alternate)
	}
	result := make(chan accountItem, 1)
	handler := c.AddEventHandler(func(event any) {
		var item accountItem
		switch e := event.(type) {
		case *events.Presence:
			if e == nil || !matchesContact(e.From) {
				return
			}
			item = accountItem{ID: "presence", Label: "Online"}
			if e.Unavailable {
				item.Label = "Offline"
				if !e.LastSeen.IsZero() {
					item.Timestamp = e.LastSeen.UTC().Format(time.RFC3339)
				}
			}
		case *events.ChatPresence:
			if e == nil || e.IsGroup || e.IsFromMe || !matchesContact(e.Chat) || !matchesContact(e.Sender) {
				return
			}
			item = accountItem{ID: "typing", Label: string(e.State), Detail: string(e.Media)}
		default:
			return
		}
		select {
		case result <- item:
		default:
		}
	})
	defer c.RemoveEventHandler(handler)
	if err := c.SubscribePresence(ctx, j); err != nil {
		return accountPage{}, accountProviderError(err)
	}
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case e := <-result:
		return accountPage{Items: []accountItem{e}}, nil
	case <-ctx.Done():
		return accountPage{}, unavailable
	case <-timer.C:
		return accountPage{Items: []accountItem{{ID: "unknown", Label: "No presence update was observed", Detail: "WhatsApp may require this linked device to publish its own online presence before relaying another contact’s updates. Contact privacy also applies."}}}, nil
	}
}

type accountWriter interface {
	CreateGroup(context.Context, whatsmeow.ReqCreateGroup) (*types.GroupInfo, error)
	JoinGroupWithLink(context.Context, string) (types.JID, error)
	LeaveGroup(context.Context, types.JID) error
	SetGroupName(context.Context, types.JID, string) error
	SetGroupDescription(context.Context, types.JID, string) error
	SetGroupAnnounce(context.Context, types.JID, bool) error
	SetGroupLocked(context.Context, types.JID, bool) error
	SetGroupJoinApprovalMode(context.Context, types.JID, bool) error
	GetGroupInviteLink(context.Context, types.JID, bool) (string, error)
	LinkGroup(context.Context, types.JID, types.JID) error
	UnlinkGroup(context.Context, types.JID, types.JID) error
	UpdateGroupRequestParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantRequestChange) ([]types.GroupParticipant, error)
	UpdateGroupParticipants(context.Context, types.JID, []types.JID, whatsmeow.ParticipantChange) ([]types.GroupParticipant, error)
	CreateNewsletter(context.Context, whatsmeow.CreateNewsletterParams) (*types.NewsletterMetadata, error)
	GetNewsletterInfoWithInvite(context.Context, string) (*types.NewsletterMetadata, error)
	FollowNewsletter(context.Context, types.JID) error
	UnfollowNewsletter(context.Context, types.JID) error
	NewsletterToggleMute(context.Context, types.JID, bool) error
	NewsletterSendReaction(context.Context, types.JID, types.MessageServerID, string, types.MessageID) error
	SendAppState(context.Context, appstate.PatchInfo) error
	SetPrivacySetting(context.Context, types.PrivacySettingType, types.PrivacySetting) (types.PrivacySettings, error)
	SetDefaultDisappearingTimer(context.Context, time.Duration) error
	SetDisappearingTimer(context.Context, types.JID, time.Duration, time.Time) error
	GetBlocklist(context.Context, string) (*types.Blocklist, error)
	UpdateBlocklist(context.Context, types.JID, events.BlocklistChangeAction, string) (*types.Blocklist, error)
	SendPresence(context.Context, types.Presence) error
	SendChatPresence(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error
}

type accountSDKWriter struct{ *whatsmeow.Client }

// At the pinned SDK revision SetDisappearingTimer sends a second, contradictory
// group IQ for zero duration. Use the single provider operation for that case.
func (c accountSDKWriter) SetDisappearingTimer(ctx context.Context, j types.JID, timer time.Duration, at time.Time) error {
	if j.Server == types.GroupServer && timer == 0 {
		_, err := c.DangerousInternals().SendGroupIQ(ctx, "set", j, waBinary.Node{Tag: "not_ephemeral"})
		return err
	}
	return c.Client.SetDisappearingTimer(ctx, j, timer, at)
}

var accountTimers = map[string]time.Duration{"off": 0, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "90d": 90 * 24 * time.Hour}

func (d *whatsappDevice) changeAccount(ctx context.Context, grant, op string, in opInput, target, member accountRef) (accountChangeResult, error) {
	if d.client == nil || !d.client.IsConnected() {
		return accountChangeResult{}, &accountNotDispatched{accountOffline}
	}
	return d.changeAccountVia(ctx, accountSDKWriter{d.client}, grant, op, in, target, member)
}
func (d *whatsappDevice) changeAccountVia(ctx context.Context, c accountWriter, grant, op string, in opInput, target, member accountRef) (accountChangeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var err error
	var created accountRef
	out := accountChangeResult{Status: "accepted"}
	j := target.jid
	switch op {
	case "whatsapp_manage_group":
		switch in.Action {
		case "create", "create_community":
			var group *types.GroupInfo
			group, err = c.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: in.Value, GroupParent: types.GroupParent{IsParent: in.Action == "create_community"}})
			if err == nil {
				if group == nil || group.JID.User == "" || group.JID.Server != types.GroupServer {
					return out, uncertain
				}
				kind := "wdg."
				if in.Action == "create_community" {
					kind = "wdm."
				}
				created = accountRef{kind: kind, jid: group.JID}
			}
		case "join":
			// WhatsApp can accept a pending membership request without admitting the account.
			out.Status = "submitted"
			created.jid, err = c.JoinGroupWithLink(ctx, in.Value)
			created.kind = "wdg."
			if err == nil && (created.jid.User == "" || created.jid.Server != types.GroupServer) {
				return out, uncertain
			}
		case "leave":
			err = c.LeaveGroup(ctx, j)
		case "rename":
			err = c.SetGroupName(ctx, j, in.Value)
		case "describe":
			err = c.SetGroupDescription(ctx, j, in.Value)
		case "announce", "members_can_post":
			err = c.SetGroupAnnounce(ctx, j, in.Action == "announce")
		case "lock", "unlock":
			err = c.SetGroupLocked(ctx, j, in.Action == "lock")
		case "require_approval", "disable_approval":
			err = c.SetGroupJoinApprovalMode(ctx, j, in.Action == "require_approval")
		case "link":
			err = c.LinkGroup(ctx, j, member.jid)
		case "unlink":
			err = c.UnlinkGroup(ctx, j, member.jid)
		case "reset_invite":
			_, err = c.GetGroupInviteLink(ctx, j, true)
		case "add", "remove", "promote", "demote", "approve", "reject":
			var members []types.GroupParticipant
			if in.Action == "approve" || in.Action == "reject" {
				members, err = c.UpdateGroupRequestParticipants(ctx, j, []types.JID{member.jid}, whatsmeow.ParticipantRequestChange(in.Action))
			} else {
				members, err = c.UpdateGroupParticipants(ctx, j, []types.JID{member.jid}, whatsmeow.ParticipantChange(in.Action))
			}
			if err == nil {
				if len(members) != 1 {
					return out, uncertain
				}
				p := members[0]
				if p.JID != member.jid && p.PhoneNumber != member.jid && p.LID != member.jid {
					return out, uncertain
				}
				if p.Error != 0 {
					switch p.Error {
					case 401, 403, 405:
						return out, providerForbidden
					case 404, 410:
						return out, missing
					case 400, 406:
						return out, invalid
					default:
						return out, uncertain
					}
				}
			}
		default:
			return out, invalid
		}
	case "whatsapp_manage_channel":
		switch in.Action {
		case "create", "follow":
			var ch *types.NewsletterMetadata
			if in.Action == "create" {
				ch, err = c.CreateNewsletter(ctx, whatsmeow.CreateNewsletterParams{Name: in.Value})
			} else {
				ch, err = c.GetNewsletterInfoWithInvite(ctx, in.Value)
				if err != nil {
					return out, &accountNotDispatched{err}
				}
				if ch == nil || ch.ID.User == "" || ch.ID.Server != types.NewsletterServer {
					return out, &accountNotDispatched{unavailable}
				}
			}
			if err == nil {
				if ch == nil || ch.ID.User == "" || ch.ID.Server != types.NewsletterServer {
					return out, uncertain
				}
				created = accountRef{kind: "wac.", jid: ch.ID}
				if in.Action == "follow" {
					err = c.FollowNewsletter(ctx, ch.ID)
				}
			}
		case "unfollow":
			err = c.UnfollowNewsletter(ctx, j)
		case "mute", "unmute":
			err = c.NewsletterToggleMute(ctx, j, in.Action == "mute")
		case "react", "remove_reaction":
			out.Status = "submitted" // This SDK operation writes a stanza without awaiting a provider acknowledgement.
			err = c.NewsletterSendReaction(ctx, j, target.post, in.Value, "")
		default:
			return out, invalid
		}
	case "whatsapp_set_chat_timer":
		duration, ok := accountTimers[in.Action]
		if !ok {
			return out, invalid
		}
		at := d.archive.now()
		err = c.SetDisappearingTimer(ctx, j, duration, at)
		if err == nil {
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if e := d.rememberChatTimer(save, j, uint32(duration.Seconds()), at); e != nil {
				return out, uncertain
			}
		}
	case "whatsapp_organize_chat":
		var patch appstate.PatchInfo
		switch in.Action {
		case "pin", "unpin":
			patch = appstate.BuildPin(j, in.Action == "pin")
		case "mute", "unmute":
			patch = appstate.BuildMute(j, in.Action == "mute", 0)
		case "archive", "unarchive":
			patch = appstate.BuildArchive(j, in.Action == "archive", time.Time{}, nil)
		case "mark_read", "mark_unread":
			patch = appstate.BuildMarkChatAsRead(j, in.Action == "mark_read", time.Time{}, nil)
		default:
			return out, invalid
		}
		err = c.SendAppState(ctx, patch)
	case "whatsapp_set_privacy":
		switch in.Action {
		case "block", "unblock":
			var bl *types.Blocklist
			bl, err = c.GetBlocklist(ctx, "")
			if err != nil {
				return out, &accountNotDispatched{err}
			}
			if bl == nil {
				return out, &accountNotDispatched{unavailable}
			}
			_, err = c.UpdateBlocklist(ctx, j, events.BlocklistChangeAction(in.Action), bl.DHash)
		case "default_timer":
			duration, ok := accountTimers[in.Value]
			if !ok {
				return out, invalid
			}
			err = c.SetDefaultDisappearingTimer(ctx, duration)
		default:
			_, err = c.SetPrivacySetting(ctx, types.PrivacySettingType(in.Action), types.PrivacySetting(in.Value))
		}
	case "whatsapp_set_presence":
		out.Status = "submitted" // A successful socket write does not prove visibility to another device.
		switch in.Action {
		case "online":
			err = c.SendPresence(ctx, types.PresenceAvailable)
		case "offline":
			err = c.SendPresence(ctx, types.PresenceUnavailable)
		case "typing":
			err = c.SendChatPresence(ctx, j, types.ChatPresenceComposing, types.ChatPresenceMediaText)
		case "recording":
			err = c.SendChatPresence(ctx, j, types.ChatPresenceComposing, types.ChatPresenceMediaAudio)
		case "paused":
			err = c.SendChatPresence(ctx, j, types.ChatPresencePaused, types.ChatPresenceMediaText)
		default:
			return out, invalid
		}
	default:
		return out, invalid
	}
	if err != nil {
		return out, err
	}
	if created.kind != "" {
		out.TargetID, err = d.archive.accountHandle(grant, created)
	}
	return out, err
}

var _ accountReader = (*whatsmeow.Client)(nil)
var _ accountWriter = (*whatsmeow.Client)(nil)
