package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const actionTTL = 30 * time.Minute
const actionItemCount = 100

type reactionCount struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
}
type actionItem struct {
	Description string         `json:"description,omitempty"`
	StartsAt    string         `json:"starts_at,omitempty"`
	EndsAt      string         `json:"ends_at,omitempty"`
	Buttons     []string       `json:"buttons,omitempty"`
	Responses   map[string]int `json:"responses,omitempty"`

	sentAt    time.Time
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
	VCard     string   `json:"vcard,omitempty"`
	Starred   *bool    `json:"starred,omitempty"`

	ID         string          `json:"message_id"`
	Kind       string          `json:"kind"`
	Outgoing   bool            `json:"outgoing"`
	Timestamp  string          `json:"timestamp"`
	Text       string          `json:"text,omitempty"`
	Filename   string          `json:"filename,omitempty"`
	MIME       string          `json:"mime_type,omitempty"`
	Size       uint64          `json:"size,omitempty"`
	Options    []string        `json:"options,omitempty"`
	Selectable int             `json:"selectable,omitempty"`
	Quoted     string          `json:"quoted_message_id,omitempty"`
	Reactions  []reactionCount `json:"reactions,omitempty"`
}
type actionChoice struct {
	at     time.Time
	values []string
}
type actionRecord struct {
	historySecret  []byte
	responses      map[string]actionChoice
	expires        time.Time
	watchPollUntil time.Time
	forwardScore   uint32
	summary        actionItem
	info           types.MessageInfo
	media          *waE2E.Message // stripped download metadata only, no quoted text or provider thumbnails
	votes          map[string]actionChoice
	reactions      map[string]actionChoice
}
type actionScope struct{ grant, chat string }
type actionWindow struct {
	savedHeader   bool
	savedPeer     string
	savedExpiry   int64
	pollTest      *phonePollTest
	watchingSince time.Time
	alternate     types.JID
	observe       bool
	jid           types.JID
	expires       time.Time
	records       map[string]*actionRecord
}
type messageActionState struct {
	mu         sync.Mutex
	windows    map[actionScope]*actionWindow
	timer      *time.Timer
	generation uint64
}

func (s *messageActionState) prune(now time.Time) {
	for k, w := range s.windows {
		if w.pollTest != nil && !now.Before(w.pollTest.ExpiresAt) {
			w.pollTest = nil
		}
		if !w.expires.After(now) || (w.savedHeader && w.savedExpiry <= now.UnixMilli()) {
			delete(s.windows, k)
			continue
		}
		for id, r := range w.records {
			if !r.expires.After(now) {
				delete(w.records, id)
			}
		}
	}
}
func (d *whatsappDevice) resetMessageActions() {
	s := &d.actions
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.windows = nil
	s.generation++
}
func (d *whatsappDevice) openActionWindow(grant string, jid types.JID, observe bool) (actionScope, error) {
	jid = d.chatJID(jid)
	scope := actionScope{grant, d.archive.threadID(jid.String())}
	var alternate types.JID
	var conflictingSelf bool
	if d.directory != nil && directJID(jid) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		alternate, conflictingSelf = d.actionAlternate(ctx, jid)
	}
	now := d.archive.now()
	s := &d.actions
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	if s.windows == nil {
		s.windows = map[actionScope]*actionWindow{}
	}
	w := s.windows[scope]
	// The alias must still verify now. A pair that no longer verifies, or a
	// lookup that failed, ends the watch rather than keep mixing addresses.
	if w != nil && !w.alternate.IsEmpty() && (conflictingSelf || w.alternate != alternate) {
		delete(s.windows, scope)
		w = nil
	}
	if w == nil {
		if len(s.windows) >= 64 {
			return scope, unavailable
		}
		w = &actionWindow{jid: jid, records: map[string]*actionRecord{}}
		s.windows[scope] = w
	}
	if !alternate.IsEmpty() {
		w.alternate = alternate
	}
	w.expires = now.Add(actionTTL)
	if observe && !w.observe {
		w.observe = true
		w.watchingSince = now
	}
	if s.timer == nil {
		generation := s.generation
		var expire func()
		expire = func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if generation != s.generation {
				return
			}
			s.prune(d.archive.now())
			if len(s.windows) > 0 {
				s.timer = time.AfterFunc(time.Minute, expire)
			} else {
				s.timer = nil
			}
		}
		s.timer = time.AfterFunc(time.Minute, expire)
	}
	return scope, nil
}
func (d *whatsappDevice) actionWindowJID(scope actionScope) (types.JID, bool) {
	s := &d.actions
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(d.archive.now())
	if w := s.windows[scope]; w != nil && !w.savedHeader {
		return w.jid, true
	}
	return types.EmptyJID, false
}
func (d *whatsappDevice) actionItems(scope actionScope, limit int, starredOnly ...bool) map[string]any {
	items := []actionItem{}
	var watchingSince time.Time
	s := &d.actions
	s.mu.Lock()
	s.prune(d.archive.now())
	if w := s.windows[scope]; w != nil {
		watchingSince = w.watchingSince
		for _, r := range w.records {
			item := r.summary
			if item.Kind == "event" {
				item.Responses = map[string]int{"going": 0, "not_going": 0, "maybe": 0}
				for _, response := range r.responses {
					for _, v := range response.values {
						item.Responses[v]++
					}
				}
			}
			if len(starredOnly) > 0 && starredOnly[0] && (item.Starred == nil || !*item.Starred) {
				continue
			}
			counts := map[string]int{}
			for _, v := range r.reactions {
				for _, val := range v.values {
					counts[val]++
				}
			}
			for _, emoji := range slices.Sorted(maps.Keys(counts)) {
				if len(item.Reactions) == 100 {
					break
				}
				item.Reactions = append(item.Reactions, reactionCount{emoji, counts[emoji]})
			}
			items = append(items, item)
		}
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool {
		if !items[i].sentAt.Equal(items[j].sentAt) {
			return items[i].sentAt.After(items[j].sentAt)
		}
		return items[i].ID > items[j].ID
	})
	if len(items) > limit {
		items = items[:limit]
	}
	page := map[string]any{"conversation_id": scope.chat, "coverage": "partial", "items": items}
	if !watchingSince.IsZero() {
		page["watching_since"] = watchingSince.UTC().Format(time.RFC3339Nano)
	}
	return page
}
func (d *whatsappDevice) findActionRecord(grant, chat, id string) (*actionRecord, error) {
	s := &d.actions
	s.mu.Lock()
	s.prune(d.archive.now())
	if w := s.windows[actionScope{grant, chat}]; w != nil {
		if r := w.records[id]; r != nil {
			copy := *r
			copy.votes = maps.Clone(r.votes)
			copy.reactions = nil
			copy.responses = nil
			s.mu.Unlock()
			return &copy, nil
		}
	}
	s.mu.Unlock()
	if info, found := d.historyMessageReference(grant, chat, id); found {
		if text, exists := d.historyMessageText(grant, chat, id); exists {
			return &actionRecord{info: info, summary: actionItem{ID: id, Kind: "text", Text: text, Outgoing: info.IsFromMe}}, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return d.indexedActionRecord(ctx, chat, id)
}
func pollOf(m *waE2E.Message) *waE2E.PollCreationMessage {
	if poll := directPoll(m); poll != nil {
		return poll
	}
	// v4 is a FutureProofMessage. Only accept a direct poll inside it,
	// without traversing view-once, ephemeral or other content wrappers.
	return directPoll(m.GetPollCreationMessageV4().GetMessage())
}

func directPoll(m *waE2E.Message) *waE2E.PollCreationMessage {
	for _, p := range []*waE2E.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3(), m.GetPollCreationMessageV5(), m.GetPollCreationMessageV6()} {
		if p != nil {
			return p
		}
	}
	return nil
}
func contentContext(m proto.Message) *waE2E.ContextInfo {
	if m == nil {
		return nil
	}
	v := m.ProtoReflect()
	if !v.IsValid() {
		return nil
	}
	f := v.Descriptor().Fields().ByName("contextInfo")
	if f == nil || !v.Has(f) {
		return nil
	}
	c, _ := v.Get(f).Message().Interface().(*waE2E.ContextInfo)
	return c
}
func (d *whatsappDevice) actionRecordFor(e *events.Message) (*actionRecord, bool) {
	m := e.Message
	r := &actionRecord{expires: d.archive.now().Add(actionTTL), info: e.Info, summary: actionItem{sentAt: e.Info.Timestamp, ID: d.archive.messageID(d.chatJID(e.Info.Chat).String(), e.Info.ID), Outgoing: e.Info.IsFromMe, Timestamp: e.Info.Timestamp.UTC().Format(time.RFC3339Nano)}}
	if r.info.Sender.IsEmpty() && !r.info.IsGroup {
		r.info.Sender = r.info.Chat
		if r.info.IsFromMe {
			if self := d.self.Load(); self != nil {
				r.info.Sender = self.jid
			}
		}
	}
	var ctx *waE2E.ContextInfo
	switch {
	case m.GetConversation() != "" || m.GetExtendedTextMessage() != nil:
		r.summary.Kind = "text"
		r.summary.Text = m.GetConversation()
		if r.summary.Text == "" {
			r.summary.Text = m.GetExtendedTextMessage().GetText()
		}
		ctx = m.GetExtendedTextMessage().GetContextInfo()
	case pollOf(m) != nil:
		p := pollOf(m)
		ctx = p.GetContextInfo()
		r.summary.Kind = "poll"
		r.summary.Text = bounded(p.GetName(), 255)
		r.summary.Selectable = int(p.GetSelectableOptionsCount())
		if r.summary.Selectable > 12 || len(p.GetOptions()) > 12 {
			return nil, false
		}
		for _, o := range p.GetOptions() {
			if !actionTextOK(o.GetOptionName(), 1, 100) {
				return nil, false
			}
			r.summary.Options = append(r.summary.Options, o.GetOptionName())
		}
	case m.GetLocationMessage() != nil:
		p := m.GetLocationMessage()
		ctx = p.GetContextInfo()
		if p.GetIsLive() || math.IsNaN(p.GetDegreesLatitude()) || math.IsNaN(p.GetDegreesLongitude()) || math.Abs(p.GetDegreesLatitude()) > 90 || math.Abs(p.GetDegreesLongitude()) > 180 {
			return nil, false
		}
		r.summary.Latitude = proto.Float64(p.GetDegreesLatitude())
		r.summary.Longitude = proto.Float64(p.GetDegreesLongitude())
		r.summary.Kind = "location"
		r.summary.Text = p.GetName() + " " + p.GetAddress()
	case m.GetContactMessage() != nil:
		p := m.GetContactMessage()
		ctx = p.GetContextInfo()
		r.summary.Kind = "contact"
		r.summary.Text = p.GetDisplayName()
		r.summary.VCard = bounded(p.GetVcard(), 4096)
	case m.GetEventMessage() != nil:
		p := m.GetEventMessage()
		ctx = p.GetContextInfo()
		r.summary.Kind = "event"
		r.summary.Text = p.GetName()
		r.summary.Description = bounded(p.GetDescription(), 1024)
		r.summary.StartsAt = eventTime(p.GetStartTime())
		r.summary.EndsAt = eventTime(p.GetEndTime())
	case m.GetButtonsMessage() != nil || m.GetListMessage() != nil:
		r.summary.Kind = "interactive"
		if p := m.GetButtonsMessage(); p != nil {
			ctx = p.GetContextInfo()
			r.summary.Text = p.GetContentText()
			for _, button := range p.GetButtons() {
				r.summary.Buttons = appendButton(r.summary.Buttons, button.GetButtonText().GetDisplayText())
			}
		} else {
			p := m.GetListMessage()
			ctx = p.GetContextInfo()
			r.summary.Text = p.GetDescription()
			for _, section := range p.GetSections() {
				for _, row := range section.GetRows() {
					r.summary.Buttons = appendButton(r.summary.Buttons, row.GetTitle())
					if len(r.summary.Buttons) == 32 {
						break
					}
				}
				if len(r.summary.Buttons) == 32 {
					break
				}
			}
		}
	case m.GetInteractiveMessage() != nil:
		p := m.GetInteractiveMessage()
		ctx = p.GetContextInfo()
		r.summary.Kind = "interactive"
		r.summary.Text = p.GetBody().GetText()
		r.summary.Buttons = readInteractiveButtons(p)
	default:
		meta, ok := attachmentFrom(m)
		if !ok {
			return nil, false
		}
		r.media = meta.message
		r.summary.Kind = meta.kind
		r.summary.Filename = meta.file
		r.summary.MIME = meta.mime
		r.summary.Size = meta.size
		r.summary.Text = meta.caption
		ctx = meta.context
	}
	if e.SourceWebMsg != nil {
		r.expires = d.archive.now().Add(10 * time.Minute)
	}
	r.forwardScore = ctx.GetForwardingScore()
	if ctx.GetExpiration() != 0 || ctx.GetAfterReadDuration() != 0 || (ctx.GetEphemeralSettingTimestamp() != 0 && !d.ownExplicitTimerOff(e, ctx)) {
		return nil, false
	}
	r.summary.Text = bounded(r.summary.Text, 4096)
	if ctx.GetStanzaID() != "" && (ctx.GetRemoteJID() == "" || ctx.GetRemoteJID() == e.Info.Chat.String()) {
		r.summary.Quoted = d.archive.messageID(d.chatJID(e.Info.Chat).String(), ctx.GetStanzaID())
	}
	return r, true
}
func (d *whatsappDevice) removeActionItems(chat types.JID, target string, through time.Time) {
	s := &d.actions
	s.mu.Lock()
	defer s.mu.Unlock()
	jid := d.chatJID(chat)
	for _, w := range s.windows {
		if !w.matchesJID(jid) {
			continue
		}
		if target != "" {
			if r := w.nativeRecord(d.archive, target); r != nil {
				delete(w.records, r.summary.ID)
			}
			continue
		}
		for key, r := range w.records {
			if through.IsZero() || !r.info.Timestamp.After(through) {
				delete(w.records, key)
			}
		}
	}
}
func (d *whatsappDevice) observeActionEvent(ctx context.Context, event any) {
	switch e := event.(type) {
	case *events.Message:
		d.observeLiveTimer(ctx, e)
		d.observeActionMessage(ctx, "", e, false)
	case *events.GroupInfo:
		if e.Ephemeral != nil {
			_ = d.rememberChatTimer(ctx, e.JID, e.Ephemeral.DisappearingTimer, e.Timestamp)
		}
	case *events.Star:
		if e.Action != nil && !e.FromFullSync {
			d.setObservedStar(e.ChatJID, e.MessageID, e.Action.GetStarred())
		}
	case *events.DeleteForMe:
		d.removeActionItems(e.ChatJID, e.MessageID, time.Time{})
	case *events.DeleteChat:
		d.removeActionItems(e.JID, "", e.Timestamp)
	case *events.ClearChat:
		d.removeActionItems(e.JID, "", e.Timestamp)
	case *events.LoggedOut:
		d.resetMessageActions()
	}
}
func (d *whatsappDevice) observeGrantedActionMessage(grant string, event *events.Message) {
	if grant != "" {
		d.observeActionMessage(context.Background(), grant, event, false)
	}
}

// Both of the account's own addresses are already canonicalized by chatJID,
// so the self chat needs no alternate. A mapping that fails verification is
// reported as conflicting so existing watches under either address are dropped.
func (d *whatsappDevice) actionAlternate(ctx context.Context, jid types.JID) (alternate types.JID, conflicting bool) {
	if self := d.self.Load(); self != nil && d.chatJID(jid) == self.jid {
		return types.EmptyJID, false
	}
	r, err := d.verifiedAlternate(ctx, jid)
	if err != nil {
		return types.EmptyJID, false
	}
	// A watch under another address must never bind to the self chat.
	if self := d.self.Load(); self != nil && !r.jid.IsEmpty() && d.chatJID(r.jid) == self.jid {
		return types.EmptyJID, true
	}
	return r.jid, r.ambiguous
}

// The SDK may first learn a contact's PN/LID mapping while processing a live
// message, after the assistant opened a watch under the other address.
func (d *whatsappDevice) refreshActionAliases(ctx context.Context, jid types.JID) {
	if d.directory == nil || !directJID(jid) {
		return
	}
	now := d.archive.now()
	s := &d.actions
	s.mu.Lock()
	needed := false
	for _, w := range s.windows {
		if directJID(w.jid) && (w.jid.Server != jid.Server || (w.jid == jid && !w.alternate.IsEmpty())) && now.Before(w.expires) {
			needed = true
			break
		}
	}
	s.mu.Unlock()
	if !needed {
		return
	}

	// Resolve from the device's local identity store. Message content and
	// names cannot bind a watch to an additional address.
	// With no verified alternate, any window that still joins jid to another
	// address is stale and is dropped below.
	other, conflictingSelf := d.actionAlternate(ctx, jid)
	bound := !other.IsEmpty()
	s.mu.Lock()
	defer s.mu.Unlock()
	for scope, w := range s.windows {
		if bound && w.savedHeader && w.savedPeer != "" && w.jid == other && d.archive.threadID(jid.String()) != w.savedPeer {
			delete(s.windows, scope)
			continue
		}
		if w.jid == jid && !w.alternate.IsEmpty() && (conflictingSelf || w.alternate != other) {
			delete(s.windows, scope)
		} else if bound && w.jid == other && w.alternate.IsEmpty() {
			w.alternate = jid
		} else if (w.alternate == jid && w.jid != other) || (bound && w.jid == other && w.alternate != jid) {
			// Data from two conflicting verified bindings must never be mixed.
			delete(s.windows, scope)
		}
	}
}

func (d *whatsappDevice) observeActionMessage(ctx context.Context, grant string, e *events.Message, ownSend bool) {
	if e == nil || e.Message == nil || e.Info.ID == "" || e.Info.Chat.IsEmpty() || e.Info.Chat.Server != types.GroupServer && !directJID(e.Info.Chat) {
		return
	}
	jid := d.chatJID(e.Info.Chat)
	if e.SourceWebMsg == nil {
		d.refreshActionAliases(ctx, jid)
	}
	m := e.Message
	if p := m.GetProtocolMessage(); p != nil {
		if p.GetType() == waE2E.ProtocolMessage_REVOKE {
			if p.GetKey().GetID() != "" {
				d.removeActionItems(jid, p.GetKey().GetID(), time.Time{})
			}
		}
		if p.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
			d.updateActionText(ctx, jid, p.GetKey().GetID(), p.GetEditedMessage(), e)
		}
		return
	}
	if e.IsEdit || e.Info.Edit != types.EditAttributeEmpty && m.GetReactionMessage() == nil && m.GetEncReactionMessage() == nil && m.GetPollUpdateMessage() == nil {
		d.removeActionItems(jid, e.Info.ID, time.Time{})
		return
	}
	if (grant == "" || ownSend) && d.skipUncertainOutgoing(ctx, e) {
		if grant == "" && !ownSend {
			d.checkExcludedPollTest(ctx, jid, e)
		}
		return
	}
	if e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension || e.IsSpoiler || e.IsBotInvoke || e.IsGroupMentioned || e.SourceWebMsg != nil && grant == "" {
		return
	}
	s := &d.actions
	s.mu.Lock()
	s.prune(d.archive.now())
	eligible := make(map[actionScope]*actionWindow)
	var targetRecord *actionRecord
	for scope := range s.windows {
		if !s.windows[scope].matchesJID(jid) || (grant != "" && scope.grant != grant) {
			continue
		}
		w := s.windows[scope]
		watchPoll := false
		if vote := m.GetPollUpdateMessage(); vote != nil {
			target := w.nativeRecord(d.archive, vote.GetPollCreationMessageKey().GetID())
			watchPoll = target != nil && target.watchPollUntil.After(d.archive.now())
		}
		if w.observe || ownSend || watchPoll {
			eligible[scope] = w
			if targetRecord == nil {
				id := m.GetPollUpdateMessage().GetPollCreationMessageKey().GetID()
				if id == "" {
					id = m.GetEncEventResponseMessage().GetEventCreationMessageKey().GetID()
				}
				if id != "" {
					if r := w.nativeRecord(d.archive, id); r != nil && len(r.historySecret) == 32 {
						v := *r
						targetRecord = &v
					}
				}
			}
		}
	}
	s.mu.Unlock()
	if len(eligible) == 0 {
		return
	}
	var target string
	var choices []string
	votes := false
	eventReply := false
	at := e.Info.Timestamp
	reaction := m.GetReactionMessage()
	if m.GetEncReactionMessage() != nil {
		if d.client == nil {
			return
		}
		var err error
		reaction, err = d.client.DecryptReaction(ctx, e)
		if err != nil {
			return
		}
	}
	if reaction != nil {
		if !actionTextOK(reaction.GetText(), 0, 32) {
			return
		}
		if remote := reaction.GetKey().GetRemoteJID(); remote != "" && remote != e.Info.Chat.String() {
			return
		}
		target = reaction.GetKey().GetID()
		if target == "" {
			return
		}
		if reaction.GetText() != "" {
			choices = []string{reaction.GetText()}
		}
	} else if response := m.GetEncEventResponseMessage(); response != nil {
		k := response.GetEventCreationMessageKey()
		target = k.GetID()
		if target == "" || d.client == nil || (k.GetRemoteJID() != "" && k.GetRemoteJID() != e.Info.Chat.String()) {
			return
		}
		val, err := decodeActionRSVP(ctx, d.actionCrypto(targetRecord), e, response)
		if err != nil {
			return
		}
		choices = []string{val}
		eventReply = true
	} else if vote := m.GetPollUpdateMessage(); vote != nil {
		if remote := vote.GetPollCreationMessageKey().GetRemoteJID(); remote != "" && remote != e.Info.Chat.String() {
			return
		}
		target = vote.GetPollCreationMessageKey().GetID()
		if target == "" || d.client == nil {
			return
		}
		decrypted, err := d.actionCrypto(targetRecord).DecryptPollVote(ctx, e)
		if err != nil || len(decrypted.GetSelectedOptions()) > 12 {
			return
		}
		votes = true
		for _, hash := range decrypted.GetSelectedOptions() {
			if len(hash) != sha256.Size {
				return
			}
			choices = append(choices, hex.EncodeToString(hash))
		}
	}
	var person string
	if target != "" {
		person = d.actionParticipant(ctx, e.Info.Sender, e.Info.SenderAlt)
		if person == "" {
			return
		}
	}
	var record *actionRecord
	if target == "" {
		var ok bool
		record, ok = d.actionRecordFor(e)
		if !ok {
			return
		}
		if e.SourceWebMsg != nil {
			d.snapshotCounts(ctx, e, record)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(d.archive.now())
	for scope, w := range eligible {
		if s.windows[scope] != w || !w.matchesJID(jid) {
			continue
		}
		if target != "" {
			r := w.nativeRecord(d.archive, target)
			if r == nil {
				continue
			}
			if (votes && r.summary.Kind != "poll") || (eventReply && r.summary.Kind != "event") {
				continue
			}
			values := &r.reactions
			if eventReply {
				values = &r.responses
			}
			if votes {
				values = &r.votes
			}
			if *values == nil {
				*values = map[string]actionChoice{}
			}
			prior, exists := (*values)[person]
			if exists && at.Before(prior.at) || !exists && len(*values) >= 1000 {
				continue
			}
			(*values)[person] = actionChoice{at: at, values: choices}
			continue
		}
		if w.records[record.summary.ID] != nil {
			continue
		}
		if len(w.records) >= actionItemCount {
			var oldest string
			var when time.Time
			for id, v := range w.records {
				if oldest == "" || v.info.Timestamp.Before(when) {
					when = v.info.Timestamp
					oldest = id
				}
			}
			if record.info.Timestamp.Before(when) {
				continue
			}
			delete(w.records, oldest)
		}
		cp := *record
		w.records[cp.summary.ID] = &cp
		if grant == "" && !ownSend && w.pollTest != nil && d.matchesPhonePollTest(w, e) {
			w.pollTest.State = "captured"
		}
	}
}
func contextForMessage(m proto.Message, c *waE2E.ContextInfo) {
	v := m.ProtoReflect()
	f := v.Descriptor().Fields().ByName("contextInfo")
	if f != nil {
		v.Set(f, protoreflect.ValueOfMessage(c.ProtoReflect()))
	}
}

func (d *whatsappDevice) setObservedStar(j types.JID, native string, value bool) {
	s := &d.actions
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(d.archive.now())
	jid := d.chatJID(j)
	for _, w := range s.windows {
		if w.matchesJID(jid) {
			if r := w.nativeRecord(d.archive, native); r != nil {
				r.summary.Starred = proto.Bool(value)
			}
		}
	}
}

func (d *whatsappDevice) watchActionPoll(grant, chat, id string) {
	s := &d.actions
	s.mu.Lock()
	defer s.mu.Unlock()
	now := d.archive.now()
	s.prune(now)
	if w := s.windows[actionScope{grant, chat}]; w != nil {
		if r := w.records[id]; r != nil {
			r.watchPollUntil = r.expires
		}
	}
}

// An edit preserves the message’s original timestamp, native ID and author.
// Protect against an edit wrapping ephemeral content or a reset during lookup.
func (d *whatsappDevice) updateActionText(ctx context.Context, j types.JID, id string, m *waE2E.Message, e *events.Message) {
	if id == "" {
		return
	}
	c := m.GetExtendedTextMessage().GetContextInfo()
	text := m.GetConversation()
	if text == "" {
		text = m.GetExtendedTextMessage().GetText()
	}
	retain := text != "" && c.GetExpiration() == 0 && c.GetEphemeralSettingTimestamp() == 0 && !e.IsEphemeral && !e.IsViewOnce && !e.IsSpoiler && !d.skipUncertainOutgoing(ctx, e)
	jid := d.chatJID(j)
	s := &d.actions
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(d.archive.now())
	for _, w := range s.windows {
		if !w.matchesJID(jid) {
			continue
		}
		r := w.nativeRecord(d.archive, id)
		if r == nil {
			continue
		}
		if r.info.IsFromMe != e.Info.IsFromMe {
			continue
		}
		if !retain || r.summary.Kind != "text" {
			delete(w.records, r.summary.ID)
			continue
		}
		r.summary.Text = bounded(text, 4096)
	}
}

func (w *actionWindow) matchesJID(j types.JID) bool {
	return j == w.jid || (!j.IsEmpty() && j == w.alternate)
}
func (w *actionWindow) nativeRecord(a *archive, native string) *actionRecord {
	if r := w.records[a.messageID(w.jid.String(), native)]; r != nil {
		return r
	}
	if !w.alternate.IsEmpty() {
		return w.records[a.messageID(w.alternate.String(), native)]
	}
	return nil
}
