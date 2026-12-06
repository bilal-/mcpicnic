package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type accountActionInput struct{ TargetID, MemberID, Action, Value string }

type accountActionSpec struct {
	read    bool
	actions string
	fields  string
}

var accountTools = map[string]accountActionSpec{
	"whatsapp_list_community_members": {read: true, fields: "target_id"},
	"whatsapp_set_chat_timer":         {actions: "off 24h 7d 90d", fields: "target_id"},
	"whatsapp_list_community_groups":  {read: true, fields: "target_id"},
	"whatsapp_list_join_requests":     {read: true, fields: "target_id"},
	"whatsapp_get_group_invite":       {read: true, fields: "target_id"},
	"whatsapp_list_group_members":     {read: true, fields: "target_id"},
	"whatsapp_list_channels":          {read: true},
	"whatsapp_read_channel":           {read: true, fields: "target_id"},
	"whatsapp_get_privacy":            {read: true},
	"whatsapp_list_blocked":           {read: true},
	"whatsapp_get_presence":           {read: true, fields: "target_id"},
	"whatsapp_manage_group":           {actions: "create create_community join leave rename describe announce members_can_post lock unlock require_approval disable_approval add remove promote demote approve reject link unlink reset_invite", fields: "target_id member_id value"},
	"whatsapp_manage_channel":         {actions: "create follow unfollow mute unmute react remove_reaction", fields: "target_id value"},
	"whatsapp_organize_chat":          {actions: "pin unpin archive unarchive mute unmute mark_read mark_unread", fields: "target_id"},
	"whatsapp_set_privacy":            {actions: "groupadd last status profile readreceipts online calladd messages defense stickers default_timer block unblock", fields: "target_id value"},
	"whatsapp_set_presence":           {actions: "online offline typing recording paused", fields: "target_id"},
}

func isAccountAction(op string) bool { _, ok := accountTools[op]; return ok }

func parseAccountAction(op string, r *http.Request, w http.ResponseWriter) (opInput, error) {
	var in opInput
	spec, ok := accountTools[op]
	if !ok {
		return in, missing
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		return in, invalid
	}
	fields := map[string]any{}
	for _, field := range strings.Fields(spec.fields) {
		switch field {
		case "target_id":
			fields[field] = &in.TargetID
		case "member_id":
			fields[field] = &in.MemberID
		case "value":
			fields[field] = &in.Value
		}
	}
	if spec.read {
		in.Limit = 25
		fields["limit"] = &in.Limit
		fields["cursor"] = &in.Cursor
	} else {
		fields["action"] = &in.Action
		fields["idempotency_key"] = &in.Key
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return in, invalid
	}
	for dec.More() {
		k, err := dec.Token()
		key, ok := k.(string)
		dst, allowed := fields[key]
		if err != nil || !ok || !allowed {
			return in, invalid
		}
		delete(fields, key)
		var raw json.RawMessage
		if err = dec.Decode(&raw); err != nil || string(raw) == "null" || json.Unmarshal(raw, dst) != nil {
			return in, invalid
		}
		if val, ok := dst.(*string); ok && (strings.TrimSpace(*val) == "" || strings.ContainsRune(*val, 0)) {
			return in, invalid
		}
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') || dec.Decode(&struct{}{}) != io.EOF {
		return in, invalid
	}
	if len(in.Cursor) > 512 || len(in.TargetID) > 512 || len(in.MemberID) > 512 || utf8.RuneCountInString(in.Value) > 2048 {
		return in, invalid
	}
	if spec.read {
		if in.Limit < 1 || in.Limit > 100 || spec.fields == "target_id" && in.TargetID == "" {
			return in, invalid
		}
	} else if err := validateAccountChange(op, in); err != nil {
		return in, err
	}
	return in, nil
}

var inviteCodeRE = regexp.MustCompile("^[A-Za-z0-9_-]{8,128}$")

func validateAccountChange(op string, in opInput) error {
	spec := accountTools[op]
	if !slices.Contains(strings.Fields(spec.actions), in.Action) || strings.TrimSpace(in.Key) == "" || utf8.RuneCountInString(in.Key) > 128 {
		return invalid
	}
	needsTarget, needsMember, needsValue := true, false, false
	switch op {
	case "whatsapp_manage_group":
		switch in.Action {
		case "create", "create_community", "join":
			needsTarget = false
			needsValue = true
		case "rename", "describe":
			needsValue = true
		case "add", "remove", "promote", "demote", "approve", "reject", "link", "unlink":
			needsMember = true
		}
		if (in.Action == "create" || in.Action == "create_community" || in.Action == "rename") && utf8.RuneCountInString(in.Value) > 25 {
			return invalid
		}
		if in.Action == "join" && !inviteCodeRE.MatchString(in.Value) {
			return invalid
		}
	case "whatsapp_manage_channel":
		switch in.Action {
		case "create", "follow":
			needsTarget = false
			needsValue = true
		case "react":
			needsValue = true
		}
		if utf8.RuneCountInString(in.Value) > 256 || in.Action == "react" && utf8.RuneCountInString(in.Value) > 16 || in.Action == "follow" && !inviteCodeRE.MatchString(in.Value) {
			return invalid
		}
	case "whatsapp_set_privacy":
		switch in.Action {
		case "block", "unblock":
		case "default_timer":
			needsTarget = false
			needsValue = true
			if !slices.Contains([]string{"off", "24h", "7d", "90d"}, in.Value) {
				return invalid
			}
		default:
			needsTarget = false
			needsValue = true
			if !slices.Contains(strings.Fields(privacyChoices[in.Action]), in.Value) {
				return invalid
			}
		}
	case "whatsapp_set_presence":
		needsTarget = in.Action != "online" && in.Action != "offline"
	}
	if needsTarget != (in.TargetID != "") || needsMember != (in.MemberID != "") || needsValue != (in.Value != "") {
		return invalid
	}
	return nil
}

var privacyChoices = map[string]string{"groupadd": "all contacts contact_blacklist none", "last": "all contacts contact_blacklist none", "status": "all contacts contact_blacklist none", "profile": "all contacts contact_blacklist none", "readreceipts": "all none", "online": "all match_last_seen", "calladd": "all known", "messages": "all contacts", "defense": "on_standard off", "stickers": "contacts contact_allowlist none"}

type accountRef struct {
	jid     types.JID
	post    int
	kind    string
	expired bool
	// source is the permission of the list that issued a member (wam.) ID.
	source string
}

// memberSources maps each list that issues member IDs to its permission. A
// member ID is usable only while the grant still holds that permission.
var memberSources = map[string]string{
	"whatsapp_list_community_members": "whatsapp.community_members_read",
	"whatsapp_list_group_members":     "whatsapp.members_read",
	"whatsapp_list_join_requests":     "whatsapp.join_requests_read",
	"whatsapp_list_blocked":           "whatsapp.blocks_read",
}

func memberSource(permission string) bool {
	for _, p := range memberSources {
		if p == permission {
			return true
		}
	}
	return false
}

type accountItem struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Detail    string `json:"detail,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
}
type accountPage struct {
	LinkedAccountRole string        `json:"linked_account_role,omitempty"`
	Items             []accountItem `json:"items"`
	Cursor            string        `json:"next_cursor,omitempty"`
}
type accountChangeResult struct {
	Status   string `json:"status"`
	TargetID string `json:"target_id,omitempty"`
}
type accountEntry struct {
	ref                accountRef
	key, label, detail string
	at                 time.Time
}

// Directory IDs issued by the other tools and local account-action handles use
// the same authenticated expiry envelope, scoped by account key, grant and type.
func (a *archive) accountHandle(grant string, ref accountRef) (string, error) {
	raw := binary.BigEndian.AppendUint64(nil, uint64(a.handleExpiry(ref.kind).Unix()))
	raw = append(raw, ref.jid.String()...)
	if ref.kind == "wap." {
		raw = append(raw, ':')
		raw = strconv.AppendInt(raw, int64(ref.post), 10)
	}
	if ref.kind == "wam." {
		if !memberSource(ref.source) {
			return "", invalid
		}
		raw = append(raw, ':')
		raw = append(raw, ref.source...)
	}
	return a.sealHandle(ref.kind, grant, raw)
}

func (a *archive) decodeAccountRef(grant, id string) (accountRef, error) {
	p, encoded, ok := strings.Cut(id, ".")
	if !ok {
		return accountRef{}, missing
	}
	kind := p + "."
	g, err := a.directoryCipher()
	if err != nil {
		return accountRef{}, err
	}
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return accountRef{}, missing
	}
	raw, err := g.Open(nil, nil, sealed, []byte(a.mac("directory-aad", kind, grant)))
	if err != nil || len(raw) < 9 {
		return accountRef{}, missing
	}
	ref := accountRef{kind: kind, expired: int64(binary.BigEndian.Uint64(raw[:8])) <= a.now().Unix()}
	address := string(raw[8:])
	if kind == "wap." {
		var value string
		address, value, ok = strings.Cut(address, ":")
		if !ok {
			return ref, missing
		}
		ref.post, err = strconv.Atoi(value)
		if err != nil || ref.post <= 0 {
			return ref, missing
		}
	}
	if kind == "wam." {
		address, ref.source, ok = strings.Cut(address, ":")
		if !ok || !memberSource(ref.source) {
			return ref, missing
		}
	}
	j, err := types.ParseJID(address)
	if err != nil || j.User == "" || j.Device != 0 {
		return ref, missing
	}
	switch kind {
	case "wdg.", "wdm.":
		if j.Server != types.GroupServer {
			return ref, missing
		}
	case "wdc.", "wam.":
		if !directJID(j) {
			return ref, missing
		}
	case "wac.", "wap.":
		if j.Server != types.NewsletterServer {
			return ref, missing
		}
	default:
		return ref, missing
	}
	ref.jid = j
	return ref, nil
}

func (d *whatsappDevice) accountTarget(ctx context.Context, grant, id, allowed string) (accountRef, error) {
	if id == "" {
		return accountRef{}, nil
	}
	var ref accountRef
	if strings.Contains(id, ".") {
		var err error
		ref, err = d.archive.decodeAccountRef(grant, id)
		if err != nil {
			return ref, err
		}
	} else {
		// Only chat operations accept opaque thread IDs from this account's index.
		if !slices.Contains(strings.Fields(allowed), "thread") {
			return ref, denied
		}
		self := d.self.Load()
		if self == nil {
			return ref, unavailable
		}
		addr, err := d.archive.target(ctx, id, self.jid.String())
		if err != nil {
			return ref, err
		}
		j, err := types.ParseJID(addr)
		if err != nil || (!directJID(j) && j.Server != types.GroupServer) {
			return ref, missing
		}
		ref = accountRef{jid: j, kind: "thread"}
	}
	if !slices.Contains(strings.Fields(allowed), ref.kind) {
		return accountRef{}, denied
	}
	return ref, nil
}

func targetKinds(op, action string) string {
	switch op {
	case "whatsapp_list_community_groups", "whatsapp_list_community_members":
		return "wdm."
	case "whatsapp_list_group_members", "whatsapp_list_join_requests", "whatsapp_get_group_invite", "whatsapp_manage_group":
		if action == "link" || action == "unlink" {
			return "wdm."
		}
		return "wdg. wdm."
	case "whatsapp_read_channel":
		return "wac."
	case "whatsapp_manage_channel":
		if action == "react" || action == "remove_reaction" {
			return "wap."
		}
		return "wac."
	case "whatsapp_set_privacy", "whatsapp_get_presence":
		return "wdc. wam."
	default:
		return "thread wdc. wdg."
	}
}

func (d *whatsappDevice) executeAccountAction(ctx context.Context, grant, op string, in opInput) (any, error) {
	if strings.TrimSpace(grant) == "" {
		return nil, denied
	}
	spec, ok := accountTools[op]
	if !ok {
		return nil, missing
	}
	if !spec.read {
		if err := validateAccountChange(op, in); err != nil {
			return nil, err
		}
	}
	target, err := d.accountTarget(ctx, grant, in.TargetID, targetKinds(op, in.Action))
	if err != nil {
		return nil, err
	}
	memberKinds := "wdc. wam."
	if op == "whatsapp_manage_group" && (in.Action == "link" || in.Action == "unlink") {
		memberKinds = "wdg."
	}
	member, err := d.accountTarget(ctx, grant, in.MemberID, memberKinds)
	if err != nil {
		return nil, err
	}
	// Directory handles also need their directory permission, so revoking it
	// takes effect here even if a caller skips the hub's own check.
	for _, ref := range []accountRef{target, member} {
		if k, ok := handleDirectory(ref.kind); ok && !slices.Contains(in.targetCaps, k.cap) {
			return nil, denied
		}
		if ref.kind == "wam." && !slices.Contains(in.targetCaps, ref.source) {
			return nil, denied
		}
	}
	if spec.read {
		if target.expired {
			return nil, missing
		}
		return d.readAccount(ctx, grant, op, in, target)
	}
	fp := d.archive.mac("account-action-input", op, in.Action, target.jid.String(), strconv.Itoa(target.post), member.jid.String(), in.Value)
	return d.archive.onceAccountAction(ctx, grant, in.Key, fp, target.expired || member.expired, func(ctx context.Context) (accountChangeResult, error) {
		return d.changeAccount(ctx, grant, op, in, target, member)
	})
}

// A provider lookup or offline check failed before any mutating SDK method was called.
type accountNotDispatched struct{ cause error }

func (e *accountNotDispatched) Error() string { return e.cause.Error() }
func (e *accountNotDispatched) Unwrap() error { return e.cause }

// Use the same bounded, regularly pruned ledger as text sends. Store only a
// keyed fingerprint and an opaque result. Reserve durably before provider I/O.
func (a *archive) onceAccountAction(ctx context.Context, grant, key, fp string, expired bool, apply func(context.Context) (accountChangeResult, error)) (accountChangeResult, error) {
	k := a.mac("account-action-key", grant, key)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return accountChangeResult{}, err
	}
	defer tx.Rollback()
	now := a.now()
	if _, err = tx.ExecContext(ctx, "DELETE FROM sends WHERE created<?", now.Add(-dedupAge).Unix()); err != nil {
		return accountChangeResult{}, err
	}
	var stored, result string
	err = tx.QueryRowContext(ctx, "SELECT fingerprint,result FROM sends WHERE key=?", k).Scan(&stored, &result)
	if err == nil {
		if stored != fp {
			return accountChangeResult{}, conflicting
		}
		return savedAccountResult(result)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return accountChangeResult{}, err
	}
	if expired {
		return accountChangeResult{}, missing
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM sends").Scan(&count); err != nil {
		return accountChangeResult{}, err
	}
	if count >= dedupCount {
		return accountChangeResult{}, unavailable
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO sends(key,fingerprint,result,created) VALUES(?,?,'',?)", k, fp, now.Unix()); err != nil {
		return accountChangeResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return accountChangeResult{}, err
	}
	out, providerErr := apply(ctx)
	saveCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var preflight *accountNotDispatched
	if errors.As(providerErr, &preflight) {
		if _, err = a.db.ExecContext(saveCtx, "DELETE FROM sends WHERE key=? AND fingerprint=? AND result=''", k, fp); err != nil {
			return accountChangeResult{}, unavailable
		}
		return accountChangeResult{}, accountProviderError(preflight.cause)
	}
	if providerErr != nil {
		mapped := accountProviderError(providerErr)
		// Compare by sentinel so a copy carrying a reason is still recognised.
		settled := false
		for _, e := range []*opError{providerForbidden, denied, invalid, missing} {
			if errors.Is(mapped, e) {
				result, settled = e.Code, true
				break
			}
		}
		if !settled {
			return accountChangeResult{}, uncertain
		}
	} else {
		raw, err := json.Marshal(out)
		if err != nil {
			return accountChangeResult{}, uncertain
		}
		result = string(raw)
	}
	if _, err = a.db.ExecContext(saveCtx, "UPDATE sends SET result=? WHERE key=?", result, k); err != nil {
		return accountChangeResult{}, uncertain
	}
	return savedAccountResult(result)
}
func savedAccountResult(raw string) (accountChangeResult, error) {
	for _, e := range []*opError{missing, providerForbidden, denied, invalid} {
		if raw == e.Code {
			return accountChangeResult{}, e
		}
	}
	var out accountChangeResult
	if json.Unmarshal([]byte(raw), &out) != nil || (out.Status != "accepted" && out.Status != "submitted") {
		return out, uncertain
	}
	return out, nil
}

// WhatsApp rejected the request. Its IQ status alone does not identify a role or a pairing failure.
var providerForbidden = &opError{Code: "provider_forbidden", Message: "WhatsApp refused this action for the linked account or target.", status: http.StatusForbidden}

// The pinned SDK assigns specific meanings to the canonical invite-link errors.
// The community and join-request methods return bare IQ errors with no role data.
// Only normalized, bounded reasons leave the adapter.
func groupReadError(err error) *opError {
	var iq *whatsmeow.IQError
	result := *providerForbidden
	switch {
	case errors.Is(err, whatsmeow.ErrGroupInviteLinkUnauthorized):
		result.ProviderReason = "invite_permission"
	case errors.Is(err, whatsmeow.ErrNotInGroup):
		result.ProviderReason = "not_participating"
	case errors.As(err, &iq):
		switch iq.Code {
		case 401:
			result.ProviderReason = "not_authorized"
		case 403:
			result.ProviderReason = "forbidden"
		case 400:
			result.ProviderReason = "bad_request"
		case 405:
			result.ProviderReason = "not_allowed"
		case 406:
			result.ProviderReason = "not_acceptable"
		default:
			return accountProviderError(err)
		}
		if iq.Code != 401 && iq.Code != 403 {
			result.Code = "provider_request_rejected"
			result.Message = "WhatsApp rejected this group query."
			result.status = http.StatusBadGateway
		}
	default:
		return accountProviderError(err)
	}
	return &result
}

func accountProviderError(err error) *opError {
	var typed *opError
	if errors.As(err, &typed) {
		return typed
	}
	if errors.Is(err, whatsmeow.ErrNotLoggedIn) {
		return needsPairing
	}
	if errors.Is(err, whatsmeow.ErrNotInGroup) || errors.Is(err, whatsmeow.ErrGroupInviteLinkUnauthorized) {
		return providerForbidden
	}
	if errors.Is(err, whatsmeow.ErrGroupNotFound) {
		return missing
	}
	// Some server variants use different reason strings for the same IQ status.
	// Do not return the native error text, which can contain private identifiers.
	var iq *whatsmeow.IQError
	if errors.As(err, &iq) {
		switch iq.Code {
		case 401, 403, 405:
			return providerForbidden
		case 404, 410:
			return missing
		case 400, 406:
			return invalid
		}
	}
	return unavailable
}

func (a *archive) accountPage(grant, scope string, cursor position, entries []accountEntry, limit int) (accountPage, error) {
	slices.SortFunc(entries, func(x, y accountEntry) int {
		return cmp.Or(strings.Compare(strings.ToLower(x.label), strings.ToLower(y.label)), strings.Compare(x.key, y.key))
	})
	page := accountPage{Items: []accountItem{}}
	start := 0
	if cursor.ID != "" {
		idx := slices.IndexFunc(entries, func(e accountEntry) bool { return a.mac("account-list", e.key) == cursor.ID })
		if idx < 0 {
			return page, invalid
		}
		start = idx + 1
	}
	end := min(start+limit, len(entries))
	for _, e := range entries[start:end] {
		id := e.key
		if e.ref.kind != "" {
			var err error
			id, err = a.accountHandle(grant, e.ref)
			if err != nil {
				return page, err
			}
		}
		item := accountItem{ID: id, Label: bounded(cmp.Or(e.label, "Unknown"), 4096), Detail: bounded(e.detail, 4096)}
		if !e.at.IsZero() {
			item.Timestamp = e.at.UTC().Format(time.RFC3339)
		}
		page.Items = append(page.Items, item)
	}
	if end < len(entries) && end > 0 {
		page.Cursor = a.cursor(scope, position{ID: a.mac("account-list", entries[end-1].key)})
	}
	return page, nil
}
