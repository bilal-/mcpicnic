package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type syntheticSecret struct {
	store.MsgSecretStore
	chat, author types.JID
	id           string
	secret       []byte
}

func (f *syntheticSecret) GetMessageSecret(_ context.Context, chat, author types.JID, id string) ([]byte, types.JID, error) {
	if chat == f.chat && author == f.author && id == f.id {
		return f.secret, author, nil
	}
	return nil, types.EmptyJID, nil
}
func TestActionPollAndEventRoundTrip(t *testing.T) {
	ctx := t.Context()
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	j := types.NewJID("333", types.GroupServer)
	creator := types.NewJID("123", types.DefaultUserServer)
	self := d.self.Load().jid
	scope, err := d.openActionWindow("grant", j, true)
	if err != nil {
		t.Fatal(err)
	}
	secret := &syntheticSecret{chat: j, author: creator, id: "poll", secret: bytes.Repeat([]byte{3}, 32)}
	d.client = &whatsmeow.Client{Store: &store.Device{ID: &self, MsgSecrets: secret}}
	now := time.Now().UTC()
	ev := &events.Message{Info: types.MessageInfo{ID: "poll", Timestamp: now, MessageSource: types.MessageSource{Chat: j, Sender: creator, IsGroup: true}}, Message: d.client.BuildPollCreation("What time?", []string{"Noon", "Evening"}, 1)}
	d.observeActionEvent(ctx, ev)
	in := opInput{Conversation: scope.chat, MessageID: d.archive.messageID(j.String(), "poll"), actionInput: actionInput{Options: []string{"Evening"}}}
	_, vote, _, err := d.prepareAction(ctx, "grant", "whatsapp_vote_poll", in)
	if err != nil || len(vote.GetPollUpdateMessage().GetVote().GetEncPayload()) == 0 {
		t.Fatal(err)
	}
	ev.Message = vote
	ev.Info.ID = "vote"
	ev.Info.Sender = self
	ev.Info.IsFromMe = true
	d.observeActionEvent(ctx, ev)
	res, err := d.executeMessageAction(ctx, "grant", "whatsapp_poll_results", in)
	if err != nil {
		t.Fatal(err)
	}
	counts := res.(map[string]any)["options"].([]map[string]any)
	if counts[1]["votes"] != 1 || counts[0]["votes"] != 0 {
		t.Fatal("wrong votes", counts)
	}
	in.Options = []string{"Neither"}
	if _, _, _, err = d.prepareAction(ctx, "grant", "whatsapp_vote_poll", in); err != invalid {
		t.Fatal("voted for nonexistent option")
	}
	in.EventTitle = "Picnic"
	in.EventStart = "2027-07-05T16:00:00Z"
	in.EventEnd = "2027-07-05T18:00:00Z"
	_, e, _, err := d.prepareAction(ctx, "grant", "whatsapp_create_event", in)
	if err != nil || len(e.GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Fatal("no event secret", err)
	}
	secret.id = "event"
	secret.secret = e.GetMessageContextInfo().GetMessageSecret()
	ev.Message = e
	ev.Info.ID = "event"
	ev.Info.Sender = creator
	ev.Info.IsFromMe = false
	d.observeActionEvent(ctx, ev)
	in.MessageID = d.archive.messageID(j.String(), "event")
	in.RSVP = "going"
	_, rsvp, _, err := d.prepareAction(ctx, "grant", "whatsapp_respond_to_event", in)
	if err != nil || len(rsvp.GetEncEventResponseMessage().GetEncPayload()) == 0 {
		t.Fatal(err)
	}
	ev.Message = rsvp
	ev.Info.ID = "rsvp"
	ev.Info.Sender = self
	ev.Info.IsFromMe = true
	d.observeActionEvent(ctx, ev)
	items := d.actionItems(scope, 100)["items"].([]actionItem)
	for _, i := range items {
		if i.Kind == "event" {
			if i.Responses["going"] != 1 || i.StartsAt != in.EventStart {
				t.Fatal("incorrect observed event")
			}
			return
		}
	}
	t.Fatal("event missing")
}
func TestMessageFileCapsAndProtectedHistory(t *testing.T) {
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	j := types.NewJID("333", types.GroupServer)
	active, _ := d.openActionWindow("a", j, true)
	silent, _ := d.openActionWindow("silent", j, false)
	ev := &events.Message{Info: types.MessageInfo{ID: "old", Timestamp: now.AddDate(0, -1, 0), MessageSource: types.MessageSource{Chat: j, IsGroup: true}}, Message: &waE2E.Message{Conversation: proto.String("historical text")}, SourceWebMsg: &waWeb.WebMessageInfo{}}
	d.observeGrantedActionMessage("silent", ev)
	d.observeGrantedActionMessage("a", ev)
	if len(d.actionItems(silent, 10)["items"].([]actionItem)) != 0 || len(d.actionItems(active, 10)["items"].([]actionItem)) != 1 {
		t.Fatal("history leaked across watch scopes")
	}
	now = now.Add(8 * time.Minute)
	_, _ = d.openActionWindow("a", j, true)
	now = now.Add(3 * time.Minute)
	if len(d.actionItems(active, 10)["items"].([]actionItem)) != 0 {
		t.Fatal("renewing watch retained historical content")
	}
}
func TestNativeTimerStateRetentionAndRetry(t *testing.T) {
	d, p := directoryFixture(t)
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	build := func() *waE2E.Message { return &waE2E.Message{Conversation: proto.String("temporary")} }
	m := build()
	protect, err := d.applyChatTimer(ctx, p.pn, m)
	if err != nil || !protect {
		t.Fatal("unknown DM timer retained message")
	}
	if state, _ := sendTimerState(protect, m); state != "unknown" {
		t.Fatal(state)
	}
	old := now.Add(-time.Hour)
	if err = d.rememberChatTimer(ctx, p.lid, 86400, now); err != nil {
		t.Fatal(err)
	}
	d.observeConversationTimer(ctx, &waHistorySync.Conversation{ID: proto.String(p.pn.String()), EphemeralExpiration: proto.Uint32(0), EphemeralSettingTimestamp: proto.Int64(old.Unix())}, types.EmptyJID)
	m = build()
	protect, err = d.applyChatTimer(ctx, p.pn, m)
	if err != nil || !protect || m.GetExtendedTextMessage().GetContextInfo().GetExpiration() != 86400 {
		t.Fatal("lost newer alias timer", err)
	}
	if state, seconds := sendTimerState(protect, m); state != "applied" || seconds != 86400 {
		t.Fatal(state, seconds)
	}
	ev := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: p.pn, IsFromMe: true}}, Message: build()}
	if !d.skipUncertainOutgoing(ctx, ev) {
		t.Fatal("outgoing echo retained")
	}
	now = now.Add(time.Minute)
	if err = d.rememberChatTimer(ctx, p.pn, 0, now); err != nil {
		t.Fatal(err)
	}
	ev.Info.Timestamp = now
	if d.skipUncertainOutgoing(ctx, ev) {
		t.Fatal("explicitly non-disappearing echo discarded")
	}
	var group = waBinary.Node{Tag: "iq", Content: []waBinary.Node{{Tag: "group", Content: []waBinary.Node{{Tag: "ephemeral", Attrs: waBinary.Attrs{"expiration": "86400"}}}}}}
	if sec, err := groupTimer(&group); err != nil || sec != 86400 {
		t.Fatal(sec, err)
	}
	if _, err := groupTimer(&waBinary.Node{Tag: "iq"}); err != unavailable {
		t.Fatal("malformed group treated as timer off")
	}
	if _, err = d.archive.db.ExecContext(ctx, "INSERT INTO sends(key,fingerprint,result,created) VALUES('test','f','ack',?)", now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err = d.archive.recordSendTimer(ctx, "test", "unknown", 0); err != nil {
		t.Fatal(err)
	}
	out := d.archive.decorateSendTimer(ctx, "test", sent{"accepted", "ack"}).(timerAwareSent)
	if out.ChatTimer != "unknown" || out.DisappearingSeconds != nil {
		t.Fatal(out)
	}
}

type fixtureDownload func(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error

func (fn fixtureDownload) DownloadToFile(ctx context.Context, msg whatsmeow.DownloadableMessage, f whatsmeow.File) error {
	return fn(ctx, msg, f)
}
func TestActionStreamingDownload(t *testing.T) {
	m := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("fixture.pdf"), Mimetype: proto.String("application/pdf"), DirectPath: proto.String("/v/t/test?sig=none"), FileLength: proto.Uint64(3), MediaKey: bytes.Repeat([]byte{1}, 32), FileSHA256: bytes.Repeat([]byte{2}, 32), FileEncSHA256: bytes.Repeat([]byte{3}, 32)}}
	dl := fixtureDownload(func(_ context.Context, src whatsmeow.DownloadableMessage, f whatsmeow.File) error {
		if src.GetDirectPath() != m.DocumentMessage.GetDirectPath() {
			t.Fatal("bad source")
		}
		_, err := io.WriteString(f, "PDF")
		return err
	})
	got, err := downloadActionMediaTo(t.Context(), dl, m)
	if err != nil || got["data_base64"] != base64.StdEncoding.EncodeToString([]byte("PDF")) || got["filename"] != "fixture.pdf" {
		t.Fatal(err, got)
	}
	over := fixtureDownload(func(_ context.Context, _ whatsmeow.DownloadableMessage, f whatsmeow.File) error {
		_, err := f.WriteAt([]byte("oversized"), cipherLimit)
		return err
	})
	if _, err := downloadActionMediaTo(t.Context(), over, m); err == nil {
		t.Fatal("untrusted response exceeded limits")
	}
}

func TestActionNativeContactLocationPinAndStar(t *testing.T) {
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	j := types.NewJID("333", types.GroupServer)
	scope, _ := d.openActionWindow("g", j, true)
	self := d.self.Load().jid
	d.client = &whatsmeow.Client{Store: &store.Device{ID: &self}}
	in := opInput{Conversation: scope.chat, Key: "k", actionInput: actionInput{DisplayName: "Ada, A.", PhoneNumber: "+15550000000", Latitude: 38.8, Longitude: -77.1, PlaceName: "Park"}}
	_, contact, _, err := d.prepareAction(ctx, "g", "whatsapp_send_contact", in)
	if err != nil || contact.GetContactMessage().GetDisplayName() != in.DisplayName || !bytes.Contains([]byte(contact.GetContactMessage().GetVcard()), []byte("TEL;TYPE=CELL:+15550000000")) {
		t.Fatal("invalid contact", err)
	}
	_, loc, _, err := d.prepareAction(ctx, "g", "whatsapp_send_location", in)
	if err != nil || loc.GetLocationMessage().GetDegreesLatitude() != in.Latitude {
		t.Fatal("invalid location", err)
	}
	creator := types.NewJID("123", types.DefaultUserServer)
	ev := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: j, Sender: creator, IsGroup: true}, ID: "p", Timestamp: d.archive.now()}, Message: loc}
	d.observeActionEvent(ctx, ev)
	in.MessageID = d.archive.messageID(j.String(), "p")
	in.DurationHours = 24
	_, pin, _, err := d.prepareAction(ctx, "g", "whatsapp_pin_message", in)
	if err != nil || pin.GetPinInChatMessage().GetKey().GetID() != "p" || pin.GetMessageContextInfo().GetMessageAddOnDurationInSecs() != 86400 {
		t.Fatal("invalid pin", err)
	}
	in.DurationHours = 0
	_, unpin, _, err := d.prepareAction(ctx, "g", "whatsapp_pin_message", in)
	if err != nil || unpin.GetPinInChatMessage().GetType() != waE2E.PinInChatMessage_UNPIN_FOR_ALL {
		t.Fatal("invalid unpin", err)
	}
	in.Starred = true
	do := func(_ context.Context, _ types.JID, m *waE2E.Message, src *actionRecord) (whatsmeow.SendResponse, error) {
		if m != nil || src.info.ID != "p" {
			t.Fatal("unexpected star command")
		}
		return whatsmeow.SendResponse{ID: "p"}, nil
	}
	if _, err = d.sendActionWith(ctx, "g", "whatsapp_star_message", in, true, do); err != nil {
		t.Fatal(err)
	}
	items := d.actionItems(scope, 10, true)["items"].([]actionItem)
	if len(items) != 1 || *items[0].Latitude != in.Latitude || items[0].Starred == nil || !*items[0].Starred {
		t.Fatal("expected one starred location")
	}
}
func TestEditedKnownTargetAndHistoricalSecretIsolation(t *testing.T) {
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	ctx := t.Context()
	j := types.NewJID("333", types.GroupServer)
	scope, _ := d.openActionWindow("a", j, true)
	ev := &events.Message{Info: types.MessageInfo{ID: "old", Timestamp: time.Now(), MessageSource: types.MessageSource{Chat: j, Sender: types.NewJID("123", types.DefaultUserServer), IsGroup: true}}, Message: &waE2E.Message{Conversation: proto.String("prior")}}
	d.observeActionEvent(ctx, ev)
	id := d.archive.messageID(j.String(), "old")
	d.updateActionText(ctx, j, "old", &waE2E.Message{Conversation: proto.String("updated")}, ev)
	r, err := d.findActionRecord("a", scope.chat, id)
	if err != nil || r.summary.Text != "updated" {
		t.Fatal(err, r)
	}
	poll := (&whatsmeow.Client{}).BuildPollCreation("Test", []string{"A", "B"}, 1)
	ev.Message = poll
	ev.Info.ID = "history"
	ev.SourceWebMsg = &waWeb.WebMessageInfo{MessageSecret: bytes.Repeat([]byte{4}, 32)}
	d.observeGrantedActionMessage("a", ev)
	in := opInput{Conversation: scope.chat, MessageID: d.archive.messageID(j.String(), "history"), actionInput: actionInput{Options: []string{"A"}}}
	_, vote, _, err := d.prepareAction(ctx, "a", "whatsapp_vote_poll", in)
	if err != nil || vote.GetPollUpdateMessage().GetVote() == nil {
		t.Fatal("historical secret failed", err)
	}
	if _, _, _, err = d.prepareAction(ctx, "other", "whatsapp_vote_poll", in); err != missing {
		t.Fatal("secret crossed grants", err)
	}
}

func TestNativeActionKeysFollowRecentTextLifetime(t *testing.T) {
	d, _ := directoryFixture(t)
	ctx := t.Context()
	a := d.archive
	j := types.NewJID("333", types.GroupServer)
	sender := types.NewJID("123", types.DefaultUserServer)
	ev := &events.Message{Info: types.MessageInfo{ID: "native", Timestamp: a.now(), MessageSource: types.MessageSource{Chat: j, Sender: sender, IsGroup: true}}, Message: &waE2E.Message{Conversation: proto.String("indexed discussion")}}
	id, chat := a.messageID(j.String(), ev.Info.ID), a.threadID(j.String())
	d.rememberIndexedAction(ctx, ev)
	if _, err := d.findActionRecord("g", chat, id); err != missing {
		t.Fatal("indexed while read was inactive")
	}
	if err := a.activate(ctx); err != nil {
		t.Fatal(err)
	}
	d.rememberIndexedAction(ctx, ev)
	if _, err := d.findActionRecord("g", chat, id); err != missing {
		t.Fatal("retained key without visible text")
	}
	if err := a.put(ctx, j.String(), ev.Info.ID, "Group", "Ada", ev.Message.GetConversation(), ev.Info.Timestamp, false); err != nil {
		t.Fatal(err)
	}
	d.rememberIndexedAction(ctx, ev)
	r, err := d.findActionRecord("g", chat, id)
	if err != nil || r.info.ID != "native" || r.info.Sender != sender || r.summary.Text != "indexed discussion" {
		t.Fatal("search result could not be addressed", err)
	}
	if _, err = d.findActionRecord("g", a.threadID("someone_else"), id); err != missing {
		t.Fatal("target leaked across chats")
	}
	d.removeIndexed(ctx, j.String(), ev.Info.ID)
	if _, err = d.findActionRecord("g", chat, id); err != missing {
		t.Fatal("deleted message still actionable")
	}
	var n int
	if err = a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM action_message_keys").Scan(&n); err != nil || n != 0 {
		t.Fatal("deleted key survived", n, err)
	}
}
