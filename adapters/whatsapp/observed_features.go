package main

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	statusActivity     = "whatsapp_list_status_activity"
	observedPins       = "whatsapp_list_observed_pins"
	chatSettings       = "whatsapp_get_chat_settings"
	observerLease      = 5 * time.Minute
	maxActiveObservers = 64
	maxObservedItems   = 16
)

type observedItem struct {
	ID         string    `json:"id"`
	ObservedAt time.Time `json:"observed_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type observedPage struct {
	Coverage string         `json:"coverage"`
	Started  time.Time      `json:"watch_started_at"`
	Expires  time.Time      `json:"watch_expires_at"`
	Items    []observedItem `json:"items"`
}

type settingResult struct {
	Coverage string `json:"coverage"`
	Pinned   *bool  `json:"pinned"`
	Archived *bool  `json:"archived"`
}

func cachedSettings(s types.LocalChatSettings) settingResult {
	if !s.Found {
		return settingResult{Coverage: "unknown"}
	}
	return settingResult{"partial", &s.Pinned, &s.Archived}
}

type featureScope struct{ grant, operation, chat, alternate string }
type observation struct {
	item observedItem
	// Both handles are internal keyed fingerprints. A revoke can name either the
	// target message or the message carrying the pin instruction.
	target, action string
	indexedID      string
}

type featureWatch struct {
	started, after, expires time.Time
	items                   []observation
}

type observedFeatures struct {
	mu      sync.Mutex
	watches map[featureScope]*featureWatch
	timer   *time.Timer
	closed  bool
}

// Remove expired metadata even if no client polls again. Only the timer running
// under this mutex may inspect the map. Every read independently enforces expiry.
func (o *observedFeatures) pruneLocked(now time.Time) {
	for key, w := range o.watches {
		if !now.Before(w.expires) {
			delete(o.watches, key)
			continue
		}
		w.items = slices.DeleteFunc(w.items, func(v observation) bool { return !now.Before(v.item.ExpiresAt) })
	}
}
func (o *observedFeatures) scheduleLocked(clock func() time.Time) {
	if o.timer != nil {
		o.timer.Stop()
		o.timer = nil
	}
	if o.closed {
		return
	}
	var next time.Time
	for _, w := range o.watches {
		if next.IsZero() || w.expires.Before(next) {
			next = w.expires
		}
		for _, v := range w.items {
			if v.item.ExpiresAt.Before(next) {
				next = v.item.ExpiresAt
			}
		}
	}
	if next.IsZero() {
		return
	}
	o.timer = time.AfterFunc(next.Sub(clock()), func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.pruneLocked(clock())
		o.scheduleLocked(clock)
	})
}

func (o *observedFeatures) reset(closeDevice bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	clear(o.watches)
	if o.timer != nil {
		o.timer.Stop()
		o.timer = nil
	}
	if closeDevice {
		o.closed = true
	}
}
func (o *observedFeatures) page(s featureScope, clock func() time.Time, shareReadIDs bool) (observedPage, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := clock().UTC()
	o.pruneLocked(now)
	if o.closed {
		return observedPage{}, unavailable
	}
	if o.watches == nil {
		o.watches = make(map[featureScope]*featureWatch)
	}
	w := o.watches[s]
	if w == nil {
		if len(o.watches) >= maxActiveObservers {
			return observedPage{}, unavailable
		}
		w = &featureWatch{started: now, after: now}
		o.watches[s] = w
	}
	w.expires = now.Add(observerLease)
	result := observedPage{"partial", w.started, w.expires, make([]observedItem, 0, len(w.items))}
	for _, item := range w.items {
		visible := item.item
		if s.operation == observedPins && shareReadIDs {
			visible.ID = item.indexedID
		}
		result.Items = append(result.Items, visible)
	}
	slices.SortFunc(result.Items, func(a, b observedItem) int {
		return cmp.Or(b.ObservedAt.Compare(a.ObservedAt), cmp.Compare(a.ID, b.ID))
	})
	o.scheduleLocked(clock)
	return result, nil
}

// Only accept an unwrapped live event with a single supported payload. Metadata
// from embedded quoted/replied/forwarded messages never becomes a new item.
func plainFeatureMessage(e *events.Message) bool {
	return e != nil && e.Message != nil && e.Info.ID != "" && e.SourceWebMsg == nil && e.UnavailableRequestID == "" &&
		e.RetryCount == 0 && (e.RawMessage == nil || e.RawMessage == e.Message) && !e.IsEphemeral &&
		!e.IsViewOnce && !e.IsViewOnceV2 && !e.IsViewOnceV2Extension && !e.IsEdit && !e.IsSpoiler &&
		!e.IsBotInvoke && !e.IsGroupMentioned && !e.IsDocumentWithCaption &&
		e.Info.Edit == types.EditAttributeEmpty
}
func onlyPayload(m *waE2E.Message, name protoreflect.Name) bool {
	valid := len(m.ProtoReflect().GetUnknown()) == 0
	m.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		valid = valid && (field.Name() == name || field.Name() == "messageContextInfo")
		return valid
	})
	return valid
}
func plainStatus(m *waE2E.Message) bool {
	if m.GetConversation() != "" {
		return onlyPayload(m, "conversation")
	}
	x := m.GetExtendedTextMessage()
	return x.GetText() != "" && x.GetContextInfo() == nil && onlyPayload(m, "extendedTextMessage")
}

func (d *whatsappDevice) isWatched() bool {
	d.observed.mu.Lock()
	defer d.observed.mu.Unlock()
	return len(d.observed.watches) > 0
}

func isObservedOperation(op string) bool {
	return op == statusActivity || op == observedPins || op == chatSettings
}

func (d *whatsappDevice) executeObserved(ctx context.Context, grant, op string, in opInput) (any, error) {
	if !isObservedOperation(op) || grant == "" {
		return nil, missing
	}
	if d.Status() != "ready" {
		return nil, unavailable
	}
	var jid types.JID
	if op != statusActivity {
		addr := in.directoryJID
		if addr == "" {
			self := d.self.Load()
			if self == nil {
				return nil, unavailable
			}
			var err error
			addr, err = d.archive.target(ctx, in.Conversation, self.jid.String())
			if err != nil {
				return nil, err
			}
		}
		var err error
		jid, err = types.ParseJID(addr)
		if err != nil || (!directJID(jid) && jid.Server != types.GroupServer) {
			return nil, missing
		}
		jid = d.chatJID(jid)
	}
	if op == chatSettings {
		return d.currentChatSettings(ctx, jid)
	}
	scope := featureScope{grant: grant, operation: op}
	if op == observedPins {
		scope.chat = d.archive.threadID(jid.String())
		if directJID(jid) {
			alternate, err := d.knownAlternate(ctx, jid)
			if err != nil {
				return nil, err
			}
			if !alternate.IsEmpty() {
				scope.alternate = d.archive.threadID(alternate.String())
				if scope.alternate < scope.chat {
					scope.chat, scope.alternate = scope.alternate, scope.chat
				}
			}
		}
	}
	return d.observed.page(scope, d.archive.now, in.shareReadIDs)
}

func (d *whatsappDevice) currentChatSettings(ctx context.Context, jid types.JID) (settingResult, error) {
	settings, err := d.client.Store.ChatSettings.GetChatSettings(ctx, jid)
	if err != nil {
		return settingResult{}, unavailable
	}
	if !settings.Found && directJID(jid) {
		alternate, err := d.knownAlternate(ctx, jid)
		if err != nil {
			return settingResult{}, err
		}
		if !alternate.IsEmpty() {
			settings, err = d.client.Store.ChatSettings.GetChatSettings(ctx, alternate)
			if err != nil {
				return settingResult{}, unavailable
			}
		}
	}
	return cachedSettings(settings), nil
}

// Use only the linked device's verified PN/LID mapping. Sender-supplied labels,
// participant IDs, and numbers embedded in content cannot identify an alias.
func (d *whatsappDevice) knownAlternate(ctx context.Context, jid types.JID) (types.JID, error) {
	alternate, err := d.directory.alternate(ctx, jid)
	if err != nil {
		return types.EmptyJID, unavailable
	}
	if !directJID(alternate) || alternate.Server == jid.Server {
		return types.EmptyJID, nil
	}
	return alternate.ToNonAD(), nil
}

type featureChange struct {
	operation, chat, target, action string
	indexedID                       string
	eventTime, expires              time.Time
	remove                          bool
}

// Empty chat matches the Status stream. All time checks use the provider envelope
// date; an event arriving late can never backfill a newly created grant/watch.
func (d *whatsappDevice) applyFeature(c featureChange) {
	o := &d.observed
	o.mu.Lock()
	defer o.mu.Unlock()
	now := d.archive.now().UTC()
	o.pruneLocked(now)
	for key, w := range o.watches {
		if key.operation != c.operation || (key.chat != c.chat && (key.alternate == "" || key.alternate != c.chat)) {
			continue
		}
		if c.remove {
			w.items = slices.DeleteFunc(w.items, func(v observation) bool {
				return c.target == "" || v.target == c.target || v.action == c.target
			})
			// A delayed duplicate must not resurrect a deleted/unpinned item.
			// Dropping other late events is safe for an explicitly partial view.
			w.after = now
			continue
		}
		if !c.eventTime.After(w.after) || c.eventTime.After(now) || !now.Before(c.expires) {
			continue
		}
		found := slices.IndexFunc(w.items, func(v observation) bool { return v.target == c.target })
		if found >= 0 {
			if w.items[found].action == c.action {
				continue
			} // duplicate delivery
			// Ambiguous order for repins: discard both until a fresh provider event.
			w.items = slices.Delete(w.items, found, found+1)
			w.after = now
			continue
		}
		item := observedItem{d.archive.mac("feature output", key.grant, key.operation, key.chat, c.target), now, c.expires.UTC()}
		if len(w.items) >= maxObservedItems {
			w.items = slices.Delete(w.items, 0, 1)
		}
		w.items = append(w.items, observation{item: item, target: c.target, action: c.action, indexedID: c.indexedID})
	}
	o.scheduleLocked(d.archive.now)
}

func (d *whatsappDevice) featureID(id string) string { return d.archive.mac("feature provider id", id) }
func (d *whatsappDevice) forgetFeature(jid types.JID, id string) {
	op, chat := observedPins, d.archive.threadID(d.chatJID(jid).String())
	if jid.ToNonAD() == types.StatusBroadcastJID {
		op, chat = statusActivity, ""
	}
	var target string
	if id != "" {
		target = d.featureID(id)
	}
	d.applyFeature(featureChange{operation: op, chat: chat, target: target, remove: true})
}
func (d *whatsappDevice) observeFeatureMessage(e *events.Message) {
	if e == nil || e.Message == nil {
		return
	}
	chat := d.chatJID(e.Info.Chat)
	if p := e.Message.GetProtocolMessage(); p != nil {
		if p.GetType() == waE2E.ProtocolMessage_REVOKE || p.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
			if id := p.GetKey().GetID(); id != "" {
				d.forgetFeature(chat, id)
				if p.GetKey().GetRemoteJID() == types.StatusBroadcastJID.String() && chat != types.StatusBroadcastJID {
					d.forgetFeature(types.StatusBroadcastJID, id)
				}
			}
		}
		return
	}
	if e.IsEdit || e.Info.Edit != types.EditAttributeEmpty {
		if e.Info.ID != "" {
			d.forgetFeature(chat, e.Info.ID)
		}
		return
	}
	// A live withdrawal can be relayed from the paired phone in a device wrapper.
	// Honor the removal even when that wrapper would be ineligible as a new pin.
	if pin := e.Message.GetPinInChatMessage(); pin != nil && pin.GetType() == waE2E.PinInChatMessage_UNPIN_FOR_ALL && pin.GetKey().GetID() != "" &&
		(directJID(chat) || chat.Server == types.GroupServer) {
		peer := pin.GetKey().GetRemoteJID()
		if peer == "" || peer == chat.String() || peer == e.Info.Chat.ToNonAD().String() {
			d.forgetFeature(chat, pin.GetKey().GetID())
		}
		return
	}

	if !plainFeatureMessage(e) {
		return
	}
	ts := e.Info.Timestamp.UTC()
	if chat == types.StatusBroadcastJID {
		if !directJID(e.Info.Sender.ToNonAD()) || !plainStatus(e.Message) {
			return
		}
		id := d.featureID(e.Info.ID)
		d.applyFeature(featureChange{operation: statusActivity, target: id, action: id, eventTime: ts, expires: ts.Add(24 * time.Hour)})
		return
	}
	if !directJID(chat) && chat.Server != types.GroupServer {
		return
	}
	pin := e.Message.GetPinInChatMessage()
	if pin == nil || pin.GetKey().GetID() == "" || !onlyPayload(e.Message, "pinInChatMessage") {
		return
	}
	if peer := pin.GetKey().GetRemoteJID(); peer != "" && peer != chat.String() && peer != e.Info.Chat.ToNonAD().String() {
		return
	}
	meta := e.Message.GetMessageContextInfo()
	lifespan := meta.GetMessageAddOnDurationInSecs()
	if pin.GetType() != waE2E.PinInChatMessage_PIN_FOR_ALL || pin.GetSenderTimestampMS() <= 0 || lifespan == 0 ||
		(meta.MessageAddOnExpiryType != nil && meta.GetMessageAddOnExpiryType() != waE2E.MessageContextInfo_STATIC) {
		return
	}
	origin := time.UnixMilli(pin.GetSenderTimestampMS())
	if ts.Before(origin) {
		origin = ts
	}
	// An upper bound for the observation, never extending the provider duration.
	lifetime := min(time.Duration(lifespan)*time.Second, 24*time.Hour)
	d.applyFeature(featureChange{operation: observedPins, chat: d.archive.threadID(chat.String()), target: d.featureID(pin.GetKey().GetID()), indexedID: d.archive.messageID(chat.String(), pin.GetKey().GetID()), action: d.featureID(e.Info.ID), eventTime: origin, expires: origin.Add(lifetime)})
}

func (d *whatsappDevice) observeFeatureEvent(event any) {
	switch event.(type) {
	case *events.Disconnected, *events.Connected, *events.KeepAliveTimeout, *events.UndecryptableMessage,
		*events.OfflineSyncPreview, *events.AppStateSyncError, *events.Blocklist, *events.PrivacySettings, events.PermanentDisconnect:
		d.observed.reset(false)
		return
	}
	if !d.isWatched() {
		return
	}
	switch e := event.(type) {
	case *events.Message:
		d.observeFeatureMessage(e)
	case *events.DeleteForMe:
		if e.MessageID != "" {
			d.forgetFeature(e.ChatJID, e.MessageID)
		}
	case *events.DeleteChat:
		d.forgetFeature(e.JID, "")
	case *events.ClearChat:
		d.forgetFeature(e.JID, "")
	}
}

func (d *whatsappDevice) resetObserved() { d.observed.reset(true) }
