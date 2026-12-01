package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const pollTestPrefix = "MCPicnic test "
const pollTestTTL = 5 * time.Minute

// This contains only our generated fixture and its one-shot outcome. Ordinary
// polls, timers, message IDs and participant activity do not enter this state.
type phonePollTest struct {
	Title     string    `json:"title"`
	Options   [2]string `json:"options"`
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (d *whatsappDevice) phonePollTestFor(scope actionScope, start bool) *phonePollTest {
	now := d.archive.now()
	d.actions.mu.Lock()
	defer d.actions.mu.Unlock()
	d.actions.prune(now)
	w := d.actions.windows[scope]
	if w == nil || !w.observe || !directJID(w.jid) {
		return nil
	}
	if start && w.pollTest == nil {
		var token [12]byte
		rand.Read(token[:])
		w.pollTest = &phonePollTest{
			Title: pollTestPrefix + hex.EncodeToString(token[:]), Options: [2]string{"First", "Second"},
			State: "awaiting", ExpiresAt: now.Add(pollTestTTL).UTC(),
		}
	}
	if w.pollTest == nil {
		return nil
	}
	copy := *w.pollTest
	return &copy
}

// Exact fixture diagnostics fail closed on unfamiliar or mixed payloads.
func plainTestFields(m proto.Message, allowed ...protoreflect.Name) bool {
	v := m.ProtoReflect()
	if !v.IsValid() {
		return true
	}
	if len(v.GetUnknown()) != 0 {
		return false
	}
	ok := true
	v.Range(func(field protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		ok = slices.Contains(allowed, field.Name())
		return ok
	})
	return ok
}

func plainTestEnvelope(m *waE2E.Message, kind protoreflect.Name) bool {
	return m != nil && plainTestFields(m, kind, "messageContextInfo") &&
		plainTestFields(m.GetMessageContextInfo(), "deviceListMetadata", "deviceListMetadataVersion", "messageSecret", "paddingBytes", "reportingTokenVersion")
}

func plainPhoneTestPoll(w *actionWindow, e *events.Message) *waE2E.PollCreationMessage {
	raw := e.RawMessage
	if copy := raw.GetDeviceSentMessage(); copy != nil {
		dest, err := types.ParseJID(copy.GetDestinationJID())
		if err != nil || !directJID(dest) || !w.matchesJID(dest.ToNonAD()) || !plainTestEnvelope(raw, "deviceSentMessage") ||
			!plainTestFields(copy, "destinationJID", "message", "phash") {
			return nil
		}
		raw = copy.GetMessage()
	}
	if wrapped := raw.GetPollCreationMessageV4(); wrapped != nil {
		if !plainTestEnvelope(raw, "pollCreationMessageV4") || !plainTestFields(wrapped, "message") {
			return nil
		}
		raw = wrapped.GetMessage()
	}
	poll := directPoll(raw)
	if poll == nil || poll != pollOf(e.Message) || poll.GetEndTime() != 0 || poll.GetHideParticipantName() ||
		!plainTestFields(poll.GetContextInfo(), "expiration", "ephemeralSettingTimestamp") ||
		poll.GetContextInfo().GetExpiration() > 0 {
		return nil
	}
	for _, kind := range []protoreflect.Name{"pollCreationMessage", "pollCreationMessageV2", "pollCreationMessageV3", "pollCreationMessageV5", "pollCreationMessageV6"} {
		if plainTestEnvelope(raw, kind) {
			return poll
		}
	}
	return nil
}

func (d *whatsappDevice) matchesPhonePollTest(w *actionWindow, e *events.Message) bool {
	test := w.pollTest
	if test.State != "awaiting" || !e.Info.IsFromMe || e.Info.IsGroup || e.Info.Sender.Device != 0 ||
		e.SourceWebMsg != nil || e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension ||
		e.IsBotInvoke || e.IsGroupMentioned || e.IsSpoiler || e.IsEdit || e.Info.Edit != types.EditAttributeEmpty {
		return false
	}
	self := d.self.Load()
	from := e.Info.Sender.ToNonAD()
	if self == nil || from.IsEmpty() || (from != self.jid && from != self.lid) {
		return false
	}
	poll := plainPhoneTestPoll(w, e)
	opts := poll.GetOptions()
	return poll.GetName() == test.Title && len(opts) == 2 &&
		opts[0].GetOptionName() == test.Options[0] && opts[1].GetOptionName() == test.Options[1]
}

// Only the member's exact synthetic poll can produce a result when the timer
// is unknown. A known positive timer or a failed timer lookup reveals nothing.
func (d *whatsappDevice) checkExcludedPollTest(ctx context.Context, jid types.JID, e *events.Message) {
	if !directJID(jid) || pollOf(e.Message) == nil {
		return
	}
	s := &d.actions
	s.mu.Lock()
	s.prune(d.archive.now())
	var target *phonePollTest
	var scope actionScope
	for key, w := range s.windows {
		if w.pollTest != nil && w.matchesJID(jid) && d.matchesPhonePollTest(w, e) {
			scope, target = key, w.pollTest
			break
		}
	}
	s.mu.Unlock()
	if target == nil {
		return
	}
	_, known, err := d.directChatTimer(ctx, jid)
	if known || err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(d.archive.now())
	// Recheck membership after the timer lookup in case the watch was removed.
	if w := s.windows[scope]; w != nil && w.pollTest == target && target.State == "awaiting" && w.matchesJID(jid) {
		target.State = "excluded_unknown_timer"
	}
}
