package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type featureFixture struct {
	d    *whatsappDevice
	ms   atomic.Int64
	chat types.JID
}

func newFeatureFixture(t *testing.T) *featureFixture {
	t.Helper()
	f := &featureFixture{chat: types.NewJID("1234567", types.GroupServer)}
	f.ms.Store(time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC).UnixMilli())
	f.d = &whatsappDevice{archive: &archive{secret: []byte("synthetic per-device key"), now: f.now}}
	t.Cleanup(f.d.resetObserved)
	return f
}
func (f *featureFixture) now() time.Time          { return time.UnixMilli(f.ms.Load()).UTC() }
func (f *featureFixture) advance(d time.Duration) { f.ms.Add(d.Milliseconds()) }
func (f *featureFixture) page(t *testing.T, grant, op string, chat types.JID) observedPage {
	t.Helper()
	var target string
	if op == observedPins {
		target = f.d.archive.threadID(chat.String())
	}
	res, err := f.d.observed.page(featureScope{grant: grant, operation: op, chat: target}, f.now, false)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
func (f *featureFixture) emit(t *testing.T, chat types.JID, id string, m *waE2E.Message, modify ...func(*events.Message)) {
	t.Helper()
	// Round-trip the pinned SDK's actual protobuf envelope; never contact the provider.
	wire, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var decoded waE2E.Message
	if err = proto.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	ev := &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: types.NewJID("18880000000", types.DefaultUserServer)}, ID: id, Timestamp: f.now()},
		Message: &decoded, RawMessage: &decoded,
	}
	for _, apply := range modify {
		apply(ev)
	}
	f.d.observeFeatureEvent(ev)
}
func pinPayload(f *featureFixture, id string, typ waE2E.PinInChatMessage_Type, duration uint32) *waE2E.Message {
	return &waE2E.Message{
		PinInChatMessage: &waE2E.PinInChatMessage{Key: &waCommon.MessageKey{ID: proto.String(id), RemoteJID: proto.String(f.chat.String())},
			Type: typ.Enum(), SenderTimestampMS: proto.Int64(f.now().UnixMilli())},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageAddOnDurationInSecs: proto.Uint32(duration)},
	}
}

func TestStatusObservationRequiresLiveWatchAndNeverReturnsContent(t *testing.T) {
	f := newFeatureFixture(t)
	chat := types.StatusBroadcastJID
	text := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("private text and 18880000000")}}
	f.emit(t, chat, "before", text)
	a := f.page(t, "a", statusActivity, chat)
	if a.Items == nil || len(a.Items) != 0 || a.Coverage != "partial" {
		t.Fatal("unexpected initial scope")
	}
	f.advance(time.Second)
	f.emit(t, chat, "source-id", text)
	a = f.page(t, "a", statusActivity, chat)
	if len(a.Items) != 1 || !a.Items[0].ExpiresAt.Equal(f.now().Add(24*time.Hour)) {
		t.Fatal(a)
	}
	serialized, _ := json.Marshal(a)
	for _, forbidden := range []string{"source-id", "private text", "18880000000", "@broadcast", "@s.whatsapp.net"} {
		if bytes.Contains(serialized, []byte(forbidden)) {
			t.Fatal("raw provider identity or content in result")
		}
	}
	if b := f.page(t, "b", statusActivity, chat); len(b.Items) != 0 {
		t.Fatal("previous grant activity leaked")
	}
	f.advance(time.Second)
	f.emit(t, chat, "new-source", text)
	a = f.page(t, "a", statusActivity, chat)
	b := f.page(t, "b", statusActivity, chat)
	if len(a.Items) != 2 || len(b.Items) != 1 || a.Items[0].ID == b.Items[0].ID {
		t.Fatal("overlapping grants need distinct IDs")
	}
	// A delete can arrive in a sender chat referencing the Status broadcast.
	revoke := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), ID: proto.String("new-source")}}}
	f.advance(time.Second)
	f.emit(t, types.NewJID("18880000000", types.DefaultUserServer), "rev", revoke)
	f.emit(t, chat, "new-source", text, func(e *events.Message) { e.Info.Timestamp = f.now().Add(-time.Second) })
	if b = f.page(t, "b", statusActivity, chat); len(b.Items) != 0 {
		t.Fatal("revoked status resurrected")
	}
	f.d.observeFeatureEvent(&events.DeleteForMe{ChatJID: chat, MessageID: "source-id"})
	if a = f.page(t, "a", statusActivity, chat); len(a.Items) != 0 {
		t.Fatal("retained local deletion")
	}
}

func TestStatusFilterIgnoresQuotedWrappedAndOfflineEvents(t *testing.T) {
	f := newFeatureFixture(t)
	chat := types.StatusBroadcastJID
	f.page(t, "g", statusActivity, chat)
	f.advance(time.Second)
	visible := "synthetic"
	plain := &waE2E.Message{Conversation: &visible}
	f.emit(t, chat, "quote", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: &visible, ContextInfo: &waE2E.ContextInfo{QuotedMessage: plain}}})
	f.emit(t, chat, "media", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: &visible}, Conversation: &visible})
	f.emit(t, chat, "wrapper", plain, func(e *events.Message) {
		e.RawMessage = &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: plain}}
	})
	f.emit(t, chat, "late", plain, func(e *events.Message) { e.Info.Timestamp = f.now().Add(-2 * time.Second) })
	f.emit(t, chat, "retry", plain, func(e *events.Message) { e.UnavailableRequestID = "a" })
	f.emit(t, chat, "spoiler", plain, func(e *events.Message) { e.IsSpoiler = true })
	f.emit(t, f.chat, "group", plain)
	if p := f.page(t, "g", statusActivity, chat); len(p.Items) != 0 {
		t.Fatal("nested or replayed payload admitted")
	}
	f.emit(t, chat, "eligible", plain)
	f.d.observeFeatureEvent(&events.UndecryptableMessage{})
	if p := f.page(t, "g", statusActivity, chat); len(p.Items) != 0 {
		t.Fatal("retained past an uncertainty gap")
	}
}

func TestObservedPinsRequireTargetMatchExpiryAndIsolation(t *testing.T) {
	f := newFeatureFixture(t)
	other := types.NewJID("222", types.GroupServer)
	f.page(t, "g", observedPins, f.chat)
	f.page(t, "g", observedPins, other)
	f.advance(time.Second)
	f.emit(t, f.chat, "bad", pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 0))
	f.emit(t, other, "mismatch", pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 60))
	dependent := pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 60)
	dependent.MessageContextInfo.MessageAddOnExpiryType = waE2E.MessageContextInfo_DEPENDENT_ON_PARENT.Enum()
	f.emit(t, f.chat, "dependent", dependent)
	if p := f.page(t, "g", observedPins, f.chat); len(p.Items) != 0 {
		t.Fatal("unbounded pin")
	}
	if p := f.page(t, "g", observedPins, other); len(p.Items) != 0 {
		t.Fatal("cross-chat key admitted")
	}
	f.emit(t, f.chat, "action", pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 10))
	if p := f.page(t, "g", observedPins, f.chat); len(p.Items) != 1 || !p.Items[0].ExpiresAt.Equal(f.now().Add(10*time.Second)) {
		t.Fatal(p)
	}
	f.advance(10 * time.Second)
	if p := f.page(t, "g", observedPins, f.chat); len(p.Items) != 0 {
		t.Fatal("provider expiry ignored")
	}
	f.emit(t, f.chat, "new-action", pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 60))
	f.emit(t, f.chat, "unpin", pinPayload(f, "target", waE2E.PinInChatMessage_UNPIN_FOR_ALL, 0), func(e *events.Message) {
		e.RawMessage = &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{Message: e.Message}}
	})
	if p := f.page(t, "g", observedPins, f.chat); len(p.Items) != 0 {
		t.Fatal("unpin ignored")
	}
	f.advance(time.Second)
	f.emit(t, f.chat, "final-action", pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 60))
	f.d.observeFeatureEvent(&events.DeleteForMe{ChatJID: f.chat, MessageID: "final-action"})
	if p := f.page(t, "g", observedPins, f.chat); len(p.Items) != 0 {
		t.Fatal("retracted pin instruction retained")
	}
}

func TestObserverBoundsLeaseAndDisconnect(t *testing.T) {
	f := newFeatureFixture(t)
	chat := types.StatusBroadcastJID
	f.page(t, "g", statusActivity, chat)
	for i := range maxObservedItems + 4 {
		f.advance(time.Second)
		f.emit(t, chat, fmt.Sprint(i), &waE2E.Message{Conversation: proto.String("body")})
	}
	p := f.page(t, "g", statusActivity, chat)
	if len(p.Items) != maxObservedItems {
		t.Fatal("unbounded observation list")
	}
	f.advance(observerLease)
	q := f.page(t, "g", statusActivity, chat)
	if len(q.Items) != 0 || !q.Started.After(p.Started) {
		t.Fatal("idle watch survived")
	}
	f.advance(time.Second)
	f.emit(t, chat, "new", &waE2E.Message{Conversation: proto.String("body")})
	f.d.observeFeatureEvent(&events.Disconnected{})
	f.advance(time.Second)
	f.emit(t, chat, "offline", &waE2E.Message{Conversation: proto.String("body")})
	if q = f.page(t, "g", statusActivity, chat); len(q.Items) != 0 {
		t.Fatal("stale session metadata")
	}
	for i := range maxActiveObservers - 1 {
		f.page(t, fmt.Sprint(i), statusActivity, chat)
	}
	if _, err := f.d.observed.page(featureScope{grant: "over-limit", operation: statusActivity}, f.now, false); err != unavailable {
		t.Fatal("observer limit not enforced")
	}
	f.d.resetObserved()
	if _, err := f.d.observed.page(featureScope{grant: "closed", operation: statusActivity}, f.now, false); err != unavailable {
		t.Fatal("closed device reopened")
	}
}

func TestMissingChatSettingsRemainUnknown(t *testing.T) {
	missing := cachedSettings(types.LocalChatSettings{})
	if missing.Coverage != "unknown" || missing.Pinned != nil || missing.Archived != nil {
		t.Fatal(missing)
	}
	known := cachedSettings(types.LocalChatSettings{Found: true, Archived: true})
	if known.Coverage != "partial" || known.Pinned == nil || *known.Pinned || known.Archived == nil || !*known.Archived {
		t.Fatal(known)
	}
}

func TestProviderSQLSettingsMissingAndKnown(t *testing.T) {
	container, err := sqlstore.New(t.Context(), "sqlite3", "file:"+filepath.Join(t.TempDir(), "settings.sqlite")+"?_foreign_keys=on", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	device := container.NewDevice()
	device.ID = new(types.NewJID("100001", types.DefaultUserServer))
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err = device.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	peer := types.NewJID("100002", types.DefaultUserServer)
	got, err := device.ChatSettings.GetChatSettings(t.Context(), peer)
	if err != nil || cachedSettings(got).Coverage != "unknown" {
		t.Fatal("absent device row must be unknown", err)
	}
	if err = device.ChatSettings.PutPinned(t.Context(), peer, true); err != nil {
		t.Fatal(err)
	}
	got, err = device.ChatSettings.GetChatSettings(t.Context(), peer)
	res := cachedSettings(got)
	if err != nil || res.Pinned == nil || !*res.Pinned || res.Archived == nil || *res.Archived {
		t.Fatal("expected stored chat flags", err)
	}
	lid := types.NewJID("999001", types.HiddenUserServer)
	adapter := &whatsappDevice{client: whatsmeow.NewClient(device, nil), directory: &fixtureDirectory{pn: peer, lid: lid}}
	// Address verification needs the linked account's identity, as on a connected device.
	adapter.setIdentity(*device.ID, types.EmptyJID)
	res, err = adapter.currentChatSettings(t.Context(), lid)
	if err != nil || res.Pinned == nil || !*res.Pinned {
		t.Fatal("known phone-address settings not found from verified LID", err)
	}

}

func TestObservedPinsMatchOnlyVerifiedWatchAlias(t *testing.T) {
	f := newFeatureFixture(t)
	f.chat = types.NewJID("2999", types.HiddenUserServer)
	pn := types.NewJID("18880001", types.DefaultUserServer)
	key := featureScope{grant: "g", operation: observedPins, chat: f.d.archive.threadID(pn.String()), alternate: f.d.archive.threadID(f.chat.String())}
	if _, err := f.d.observed.page(key, f.now, false); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Second)
	f.emit(t, f.chat, "pin-other-address", pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 60))
	page, err := f.d.observed.page(key, f.now, false)
	if err != nil || len(page.Items) != 1 {
		t.Fatal("known alternate failed", err)
	}
	f.d.observeFeatureEvent(&events.DeleteForMe{ChatJID: pn, MessageID: "target"})
	page, err = f.d.observed.page(key, f.now, false)
	if err != nil || len(page.Items) != 0 {
		t.Fatal("alternate survived removal", err)
	}
}

func TestPinAndReadTogetherCanMatchAlreadyIndexedText(t *testing.T) {
	f := newFeatureFixture(t)
	a := testArchive(t)
	a.now = f.now
	f.d.archive = a
	scope := featureScope{grant: "g", operation: observedPins, chat: a.threadID(f.chat.String())}
	if _, err := f.d.observed.page(scope, f.now, false); err != nil {
		t.Fatal(err)
	}
	if a.active.Load() {
		t.Fatal("opening a pin watch activated the message index")
	}
	if _, err := a.read(t.Context(), "self", "g", "list_threads", opInput{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Second)
	putTest(t, a, f.chat.String(), "target", "Synthetic eligible text", f.now())
	f.advance(time.Second)
	f.emit(t, f.chat, "pin", pinPayload(f, "target", waE2E.PinInChatMessage_PIN_FOR_ALL, 60))
	msgs := pageTest(t, a, "g", "read_thread", opInput{Conversation: scope.chat, Limit: 5})
	if len(msgs.Messages) != 1 {
		t.Fatal("test message missing")
	}
	id := msgs.Messages[0].ID
	onlyPin, err := f.d.observed.page(scope, f.now, false)
	if err != nil || len(onlyPin.Items) != 1 || onlyPin.Items[0].ID == id {
		t.Fatal("pin-only access exposed normalized message identity", err)
	}
	withRead, err := f.d.observed.page(scope, f.now, true)
	if err != nil || len(withRead.Items) != 1 || withRead.Items[0].ID != id {
		t.Fatal("authorized reader could not match the known pin", err)
	}
	if other := testArchive(t).messageID(f.chat.String(), "target"); other == id {
		t.Fatal("cross-connection correlation")
	}
}
