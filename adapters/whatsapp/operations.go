package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"
)

type opError struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	ProviderReason string `json:"provider_reason,omitempty"`
	// Reason is a fixed, content-free explanation of a failure, such as
	// "history_session_ended". The hub forwards only reasons it knows.
	Reason string `json:"reason,omitempty"`
	status int
}

func (e *opError) Error() string { return e.Code }

// Is lets a reasoned error match its unreasoned sentinel, so that existing
// checks such as errors.Is(err, missing) keep working.
func (e *opError) Is(target error) bool {
	t, ok := target.(*opError)
	return ok && t.Reason == "" && t.ProviderReason == "" && t.Code == e.Code && t.status == e.status
}

// because returns a copy of a sentinel error carrying a fixed reason.
func because(base *opError, reason string) *opError {
	e := *base
	e.Reason = reason
	return &e
}

var (
	invalid      = &opError{Code: "invalid_input", Message: "Check the operation input.", status: 400}
	missing      = &opError{Code: "not_found", Message: "The requested item is unavailable.", status: 404}
	unavailable  = &opError{Code: "temporarily_unavailable", Message: "This inbox is temporarily unavailable.", status: 503}
	needsPairing = &opError{Code: "needs_pairing", Message: "Link this inbox again.", status: 409}
	conflicting  = &opError{Code: "conflict", Message: "This send key was used with different input.", status: 409}
	uncertain    = &opError{Code: "delivery_unknown", Message: "The send may have reached WhatsApp. Reuse the same key to check its status.", status: 409}
	// wrongKind reports a known message that is not the item kind the tool
	// needs, such as poll results requested for a text message.
	wrongKind = &opError{Code: "wrong_item_kind", Message: "This message is a different kind of item.", status: 422}

	// Reasoned failures seen by assistants. Each reason names a cause without
	// describing content, accounts or chats.
	accountOffline      = because(unavailable, "account_offline")
	historySessionEnded = because(unavailable, "history_session_ended")
	invalidCursor       = because(invalid, "invalid_cursor")
	historyBusy         = because(unavailable, "history_busy")
	phoneRequestFailed  = because(unavailable, "phone_request_failed")
	mediaDownloadFailed = because(unavailable, "media_download_failed")
	mediaSizeMismatch   = because(unavailable, "media_size_mismatch")
	mediaExpired        = because(missing, "media_expired")
	mediaUnavailable    = because(missing, "media_unavailable")
	attachmentTooLarge  = &opError{Code: "unsupported", Message: "The attachment exceeds the inline size limit.", Reason: "attachment_too_large", status: 413}
)

var denied = &opError{Code: "access_denied", Message: "A valid grant for this operation is required.", status: 403}

// historyDeadline ends the optional history wait measured from when the
// request arrived, so time spent sending the phone request counts toward it.
func (in opInput) historyDeadline() time.Time {
	if in.received.IsZero() {
		return time.Now().Add(in.historyWait)
	}
	return in.received.Add(in.historyWait)
}

type opInput struct {
	shareContactRef   bool
	shareHistoryRef   bool
	AnchorAfter       time.Time
	ChatOnly          bool
	shareRichRefs     bool
	pairingChatStatus string
	anchorStatus      string
	historyProbe      string
	historyWait       time.Duration
	received          time.Time // when the adapter received the request
	actionInput
	accountActionInput
	feedInput
	shareReadIDs                           bool
	historyStatus                          bool
	MessageID                              string
	directoryCap, directoryJID             string
	directoryAltID                         string
	directoryExpired                       bool
	Query, Conversation, Text, Key, Cursor string
	Limit                                  int

	// targetCaps lists the directory permissions the hub confirmed for
	// handles passed as an account action's target or member.
	targetCaps []string
}
type message struct {
	ID           string `json:"message_id"`
	Conversation string `json:"conversation_id"`
	Sender       string `json:"sender"`
	Timestamp    string `json:"timestamp"`
	Text         string `json:"text"`
	// unnamed is the address of a sender without a push name. It never
	// leaves the adapter; a contacts grant can turn it into a saved name.
	unnamed types.JID
}
type thread struct {
	ID    string `json:"conversation_id"`
	Label string `json:"label"`
	jid   string // native address, used only to relabel groups in memory
}
type messagePage struct {
	Messages []message `json:"messages"`
	Coverage string    `json:"history_coverage"`
	Cursor   string    `json:"next_cursor,omitempty"`
}
type threadPage struct {
	Threads  []thread `json:"threads"`
	Coverage string   `json:"history_coverage"`
	Cursor   string   `json:"next_cursor,omitempty"`
}
type sent struct {
	Status string `json:"status"`
	ID     string `json:"message_id"`
}

func parseOperation(op string, r *http.Request, w http.ResponseWriter) (opInput, error) {
	var in opInput
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "application/json" {
		return in, invalid
	}
	if isAccountAction(op) {
		return parseAccountAction(op, r, w)
	}
	if isMessageAction(op) {
		return parseMessageAction(op, r, w)
	}
	fields := map[string]any{}
	switch op {
	case "whatsapp_list_history_chats":
	case "whatsapp_history_details":
		fields["conversation_id"] = &in.Conversation
		fields["message_id"] = &in.MessageID
	case "whatsapp_search_history":
		fields["query"] = &in.Query
	case "whatsapp_request_history_items":
		fields["anchor_after"] = &in.AnchorAfter
		fields["message_id"] = &in.MessageID
		fields["conversation_id"] = &in.Conversation
	case "whatsapp_read_history", "read_thread":
		fields["chat_only"] = &in.ChatOnly
		fields["conversation_id"] = &in.Conversation
	case "whatsapp_request_older_history":
		fields["conversation_id"] = &in.Conversation
	case feedStatuses, feedCalls, snapshotStatuses, snapshotCalls:
	case feedMedia, rejectOffer:
		fields["item_id"] = &in.Item
	case publishMediaStatus:
		fields["media_type"] = &in.MediaType
		fields["mime_type"] = &in.MIME
		fields["data_base64"] = &in.Data
		fields["caption"] = &in.Caption
	case publishStatus:
		fields["text"] = &in.Text
	case "whatsapp_list_contacts":
		fields["exact_name"] = &in.Query
	case "list_threads", "whatsapp_list_groups", "whatsapp_list_communities":
	case "whatsapp_list_status_activity":
	case "whatsapp_list_observed_pins", "whatsapp_get_chat_settings":
		fields["conversation_id"] = &in.Conversation
	case "get_message_receipt":
		fields["conversation_id"] = &in.Conversation
		fields["message_id"] = &in.MessageID
	case "search_messages":
		fields["query"] = &in.Query
	case "send_message":
		fields["conversation_id"] = &in.Conversation
		fields["text"] = &in.Text
		fields["idempotency_key"] = &in.Key
	default:
		return in, missing
	}
	paged := op != "send_message" && op != "get_message_receipt" && !isObservedOperation(op)
	if op == publishStatus || op == publishMediaStatus || op == rejectOffer {
		fields["idempotency_key"] = &in.Key
	}
	paged = paged && op != "whatsapp_request_older_history" && op != "whatsapp_request_history_items" && !isFeedOperation(op)
	if paged {
		in.Limit = 25
		fields["limit"] = &in.Limit
		fields["cursor"] = &in.Cursor
	}
	maxBytes := int64(32768)
	if op == publishMediaStatus {
		maxBytes = 2 * 1024 * 1024
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return in, invalid
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return in, invalid
		}
		name, ok := key.(string)
		dest, allowed := fields[name]
		if !ok || !allowed {
			return in, invalid
		}
		delete(fields, name)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil || string(raw) == "null" || json.Unmarshal(raw, dest) != nil {
			return in, invalid
		}
		if name == "exact_name" {
			in.Query = strings.TrimSpace(in.Query)
			if in.Query == "" || utf8.RuneCountInString(in.Query) > 192 {
				return in, invalid
			}
		}
		if name == "anchor_after" && in.AnchorAfter.Unix() <= 0 {
			return in, invalid
		}
		if name == "cursor" && in.Cursor == "" {
			return in, invalid
		}
	}
	last, err := dec.Token()
	if err != nil || last != json.Delim('}') || dec.Decode(&struct{}{}) != io.EOF {
		return in, invalid
	}
	if paged && (in.Limit < 1 || in.Limit > 100 || len(in.Cursor) > 512) {
		return in, invalid
	}
	if (op == "search_messages" || op == "whatsapp_search_history") && (strings.TrimSpace(in.Query) == "" || utf8.RuneCountInString(in.Query) > 1000) {
		return in, invalid
	}
	if (op == "send_message" || op == "read_thread" || op == "whatsapp_read_history" || op == "whatsapp_request_older_history" || op == "whatsapp_request_history_items" || op == "get_message_receipt" || op == "whatsapp_list_observed_pins" || op == "whatsapp_get_chat_settings") && (in.Conversation == "" || len(in.Conversation) > 512) {
		return in, invalid
	}
	if op == "send_message" && (strings.TrimSpace(in.Text) == "" || utf8.RuneCountInString(in.Text) > 4096 || strings.TrimSpace(in.Key) == "" || utf8.RuneCountInString(in.Key) > 128) {
		return in, invalid
	}
	if op == "get_message_receipt" && (in.MessageID == "" || len(in.MessageID) > 512) {
		return in, invalid
	}
	if op == "whatsapp_request_history_items" && len(in.MessageID) > 512 {
		return in, invalid
	}
	if op == "whatsapp_history_details" && (len(in.Conversation) > 512 || len(in.MessageID) > 512 || (in.MessageID != "" && in.Conversation == "")) {
		return in, invalid
	}
	// Every chat and message ID MCPicnic returns is an opaque 43-character
	// token or a directory handle. Anything else cannot name a WhatsApp item,
	// so reads report it as not found instead of an empty success.
	if op != "send_message" && (in.Conversation != "" && !wellFormedChatID(in.Conversation) || in.MessageID != "" && !wellFormedItemID(in.MessageID)) {
		return in, missing
	}
	if isFeedOperation(op) {
		if err := validateFeedInput(op, in); err != nil {
			return in, err
		}
	}
	return in, nil
}

type operationDevice interface {
	execute(context.Context, string, string, opInput) (any, error)
}

func (m *manager) execute(ctx context.Context, owner, id, grant, op string, in opInput) (any, error) {
	m.mu.Lock()
	for _, e := range m.entries {
		if !m.closed && e.record.Owner == owner && e.record.ID == id && e.record.State == "paired" {
			d, ok := e.device.(operationDevice)
			if !ok {
				m.mu.Unlock()
				return nil, unavailable
			}
			e.ops.Add(1)
			m.mu.Unlock()
			defer e.ops.Done()
			return d.execute(ctx, grant, op, in)
		}
	}
	m.mu.Unlock()
	return nil, missing
}
func (m *manager) handleOperation(w http.ResponseWriter, r *http.Request) {
	// Time limits count from arrival, including reading the request body.
	received := time.Now()
	grant := r.Header.Get("X-MCPicnic-Grant")
	if strings.TrimSpace(grant) == "" || len(grant) > 256 || len(r.Header.Values("X-MCPicnic-Grant")) != 1 {
		e := &opError{Code: "access_denied", Message: "A valid grant is required.", status: 403}
		writeJSON(w, e.status, e)
		return
	}
	op := r.PathValue("op")
	in, err := parseOperation(op, r, w)
	if caps := r.Header.Values("X-MCPicnic-Directory-Capability"); len(caps) > 1 {
		err = denied
	} else if len(caps) == 1 {
		in.directoryCap = caps[0]
	}
	if caps, capErr := parseTargetCapabilities(r.Header.Values("X-MCPicnic-Target-Capabilities")); capErr != nil {
		err = capErr
	} else {
		in.targetCaps = caps
	}
	if values := r.Header.Values("X-MCPicnic-Message-Read"); len(values) > 0 {
		if (op != observedPins && op != "whatsapp_read_history" && op != "whatsapp_request_older_history" && op != "whatsapp_history_details") || len(values) != 1 || values[0] != "1" {
			err = denied
		} else {
			in.shareReadIDs = true
		}
	}
	if values := r.Header.Values("X-MCPicnic-Rich-Read"); len(values) > 0 {
		switch op {
		case "whatsapp_read_history", "whatsapp_request_older_history", "whatsapp_history_details", "whatsapp_request_history_items", "get_message_receipt":
			if len(values) == 1 && values[0] == "1" {
				in.shareRichRefs = true
			} else {
				err = denied
			}
		default:
			err = denied
		}
	}
	if values := r.Header.Values("X-MCPicnic-History-Read"); len(values) > 0 {
		if !contactHistoryFollowup(op) || len(values) != 1 || values[0] != "1" {
			err = denied
		} else {
			in.shareHistoryRef = true
		}
	}
	if values := r.Header.Values("X-MCPicnic-Contact-Reference"); len(values) > 0 {
		isRequest := op == "whatsapp_request_history_items" && in.shareRichRefs
		isFollowup := contactHistoryFollowup(op) && in.shareHistoryRef
		if (!isRequest && !isFollowup) || len(values) != 1 || values[0] != "1" {
			err = denied
		} else {
			in.shareContactRef = true
		}
	}
	if values := r.Header.Values("X-MCPicnic-History-Status"); len(values) > 0 {
		if (op != "whatsapp_read_history" && op != "whatsapp_list_history_chats" && op != "whatsapp_search_history") || len(values) != 1 || values[0] != "1" {
			err = denied
		} else {
			in.historyStatus = true
		}
	}
	if values := r.Header.Values("X-MCPicnic-History-Wait"); len(values) > 0 {
		if (op != "whatsapp_read_history" && op != "whatsapp_history_details" && op != "whatsapp_request_history_items") || len(values) != 1 || values[0] != "1" {
			err = denied
		} else {
			in.historyWait = 9 * time.Second
		}
	}
	if values := r.Header.Values("X-MCPicnic-History-Probe"); len(values) > 0 {
		if op != "whatsapp_read_history" || !in.shareReadIDs || !in.historyStatus || in.Conversation == "" || in.Cursor != "" || len(values) != 1 || (values[0] != "start" && values[0] != "poll") {
			err = denied
		} else {
			in.historyProbe = values[0]
		}
	}
	in.received = received
	var result any
	if err == nil {
		result, err = m.execute(r.Context(), r.Header.Get("X-MCPicnic-Owner"), r.PathValue("id"), grant, op, in)
	}
	if err != nil {
		var typed *opError
		if !errors.As(err, &typed) {
			typed = unavailable
		}
		writeJSON(w, typed.status, typed)
		return
	}
	writeJSON(w, 200, result)
}

func wellFormedChatID(id string) bool {
	if _, ok := handleDirectory(id); ok {
		return true
	}
	return wellFormedItemID(id)
}

// An opaque ID is the unpadded base64url form of a 32-byte HMAC.
func wellFormedItemID(id string) bool {
	if len(id) != 43 {
		return false
	}
	for _, c := range id {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
