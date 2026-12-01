package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const attachmentLimit = 1 << 20

var actionPhone = regexp.MustCompile(`^\+[1-9][0-9]{5,14}$`)

type actionInput struct {
	StartPollTest                                            bool
	EventTitle, EventStart, EventEnd, EventDescription, RSVP string
	DisplayName, PhoneNumber, PlaceName, PlaceAddress        string
	Latitude, Longitude                                      float64
	Starred, StarredOnly                                     bool
	DurationHours                                            int

	Target, Emoji, Question, MediaType, MIME, Data, Filename, Caption string
	Options                                                           []string
	MaxChoices                                                        int
	VoiceNote                                                         bool
}

// The common capability registry rejects other operation names before decoding.
func isMessageAction(op string) bool {
	switch op {
	case "whatsapp_list_message_items", "whatsapp_send_reply", "whatsapp_forward_message", "whatsapp_edit_message", "whatsapp_revoke_message", "whatsapp_react", "whatsapp_create_poll", "whatsapp_vote_poll", "whatsapp_poll_results", "whatsapp_send_media", "whatsapp_download_media", "whatsapp_send_contact", "whatsapp_send_location", "whatsapp_pin_message", "whatsapp_star_message", "whatsapp_create_event", "whatsapp_respond_to_event":
		return true
	}
	return false
}
func actionReadOnly(op string) bool {
	return op == "whatsapp_list_message_items" || op == "whatsapp_poll_results" || op == "whatsapp_download_media"
}
func messageActionFields(op string, in *opInput) (map[string]any, []string) {
	fields := map[string]any{"conversation_id": &in.Conversation}
	required := []string{"conversation_id"}
	add := func(name string, value any, req bool) {
		fields[name] = value
		if req {
			required = append(required, name)
		}
	}
	if !actionReadOnly(op) {
		add("idempotency_key", &in.Key, true)
	}
	switch op {
	case "whatsapp_list_message_items":
		in.Limit = 25
		add("limit", &in.Limit, false)
		add("starred_only", &in.StarredOnly, false)
		add("start_poll_test", &in.StartPollTest, false)
	case "whatsapp_create_event":
		add("title", &in.EventTitle, true)
		add("starts_at", &in.EventStart, true)
		add("ends_at", &in.EventEnd, false)
		add("description", &in.EventDescription, false)
	case "whatsapp_send_contact":
		add("display_name", &in.DisplayName, true)
		add("phone_number", &in.PhoneNumber, true)
	case "whatsapp_send_location":
		add("latitude", &in.Latitude, true)
		add("longitude", &in.Longitude, true)
		add("place_name", &in.PlaceName, false)
		add("address", &in.PlaceAddress, false)
	case "whatsapp_create_poll":
		add("question", &in.Question, true)
		add("options", &in.Options, true)
		add("max_choices", &in.MaxChoices, true)
	case "whatsapp_send_media":
		add("media_type", &in.MediaType, true)
		add("mime_type", &in.MIME, true)
		add("data_base64", &in.Data, true)
		add("caption", &in.Caption, false)
		add("filename", &in.Filename, false)
		add("voice_note", &in.VoiceNote, false)
	default:
		add("message_id", &in.MessageID, true)
		switch op {
		case "whatsapp_send_reply", "whatsapp_edit_message":
			add("text", &in.Text, true)
		case "whatsapp_respond_to_event":
			add("response", &in.RSVP, true)
		case "whatsapp_star_message":
			add("starred", &in.Starred, true)
		case "whatsapp_pin_message":
			add("duration_hours", &in.DurationHours, true)
		case "whatsapp_forward_message":
			add("target_conversation_id", &in.Target, true)
		case "whatsapp_react":
			add("emoji", &in.Emoji, true)
		case "whatsapp_vote_poll":
			add("options", &in.Options, true)
		}
	}
	return fields, required
}
func parseMessageAction(op string, r *http.Request, w http.ResponseWriter) (opInput, error) {
	var in opInput
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "application/json" || !isMessageAction(op) {
		return in, invalid
	}
	size := int64(32768)
	if op == "whatsapp_send_media" {
		size = int64(base64.StdEncoding.EncodedLen(attachmentLimit)) + 32768
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, size))
	fields, required := messageActionFields(op, &in)
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return in, invalid
	}
	for dec.More() {
		k, err := dec.Token()
		name, ok := k.(string)
		dest, allowed := fields[name]
		var raw json.RawMessage
		if err != nil || !ok || !allowed || dec.Decode(&raw) != nil || string(raw) == "null" || json.Unmarshal(raw, dest) != nil {
			return in, invalid
		}
		delete(fields, name)
	}
	last, err := dec.Token()
	if err != nil || last != json.Delim('}') || dec.Decode(&struct{}{}) != io.EOF {
		return in, invalid
	}
	for _, name := range required {
		if _, absent := fields[name]; absent {
			return in, invalid
		}
	}
	return in, validateMessageAction(op, in)
}
func actionTextOK(s string, min, max int) bool {
	n := utf8.RuneCountInString(s)
	return utf8.ValidString(s) && n >= min && n <= max && (min == 0 || strings.TrimSpace(s) != "")
}
func validateMessageAction(op string, in opInput) error {
	if !actionTextOK(in.Conversation, 1, 512) || (!actionReadOnly(op) && !actionTextOK(in.Key, 1, 128)) {
		return invalid
	}
	if op != "whatsapp_list_message_items" && op != "whatsapp_create_poll" && op != "whatsapp_send_media" && op != "whatsapp_send_location" && op != "whatsapp_send_contact" && op != "whatsapp_create_event" && !actionTextOK(in.MessageID, 1, 512) {
		return invalid
	}
	switch op {
	case "whatsapp_create_event":
		start, err := time.Parse(time.RFC3339Nano, in.EventStart)
		if err != nil || !actionTextOK(in.EventTitle, 1, 128) || !actionTextOK(in.EventDescription, 0, 1024) {
			return invalid
		}
		if in.EventEnd != "" {
			end, err := time.Parse(time.RFC3339Nano, in.EventEnd)
			if err != nil || !end.After(start) {
				return invalid
			}
		}
	case "whatsapp_respond_to_event":
		if in.RSVP != "going" && in.RSVP != "not_going" && in.RSVP != "maybe" {
			return invalid
		}
	case "whatsapp_send_contact":
		if !actionTextOK(in.DisplayName, 1, 128) || strings.IndexFunc(in.DisplayName, unicode.IsControl) >= 0 || !actionPhone.MatchString(in.PhoneNumber) {
			return invalid
		}
	case "whatsapp_send_location":
		if math.IsNaN(in.Latitude) || math.IsNaN(in.Longitude) || math.Abs(in.Latitude) > 90 || math.Abs(in.Longitude) > 180 || !actionTextOK(in.PlaceName, 0, 128) || !actionTextOK(in.PlaceAddress, 0, 256) {
			return invalid
		}
	case "whatsapp_pin_message":
		if in.DurationHours != 0 && in.DurationHours != 24 && in.DurationHours != 168 && in.DurationHours != 720 {
			return invalid
		}
	case "whatsapp_send_reply", "whatsapp_edit_message":
		if !actionTextOK(in.Text, 1, 4096) {
			return invalid
		}
	case "whatsapp_list_message_items":
		if in.Limit < 1 || in.Limit > 100 {
			return invalid
		}
	case "whatsapp_forward_message":
		if !actionTextOK(in.Target, 1, 512) || strings.Contains(in.Target, ".") {
			return invalid
		}
	case "whatsapp_react":
		if !actionTextOK(in.Emoji, 0, 32) || strings.IndexFunc(in.Emoji, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
			return invalid
		}
	case "whatsapp_create_poll", "whatsapp_vote_poll":
		if len(in.Options) > 12 {
			return invalid
		}
		if op == "whatsapp_create_poll" && (!actionTextOK(in.Question, 1, 255) || len(in.Options) < 2 || in.MaxChoices < 1 || in.MaxChoices > len(in.Options)) {
			return invalid
		}
		seen := map[string]bool{}
		for _, option := range in.Options {
			if !actionTextOK(option, 1, 100) || seen[option] {
				return invalid
			}
			seen[option] = true
		}
	case "whatsapp_send_media":
		if !actionTextOK(in.Caption, 0, 1024) || !actionTextOK(in.Filename, 0, 192) || strings.ContainsAny(in.Filename, "/\\") || strings.IndexFunc(in.Filename, unicode.IsControl) >= 0 {
			return invalid
		}
		base, _, err := mime.ParseMediaType(in.MIME)
		if err != nil || len(in.MIME) > 128 || strings.ContainsAny(in.MIME, "\r\n") || !validMediaKind(in.MediaType, base) || in.VoiceNote && (in.MediaType != "audio" || base != "audio/ogg") {
			return invalid
		}
		if in.Caption != "" && (in.MediaType == "audio" || in.MediaType == "sticker") || in.Filename != "" && in.MediaType != "document" {
			return invalid
		}
		if len(in.Data) > base64.StdEncoding.EncodedLen(attachmentLimit) {
			return invalid
		}
		data, err := base64.StdEncoding.Strict().DecodeString(in.Data)
		if err != nil || len(data) == 0 || len(data) > attachmentLimit {
			return invalid
		}
	}
	return nil
}
func validMediaKind(kind, typ string) bool {
	switch kind {
	case "document":
		return typ != ""
	case "image", "video", "audio":
		return strings.HasPrefix(typ, kind+"/")
	case "sticker":
		return typ == "image/webp"
	}
	return false
}
