package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestPairingAndHistoricalTimerEvidence(t *testing.T) {
	for _, source := range []string{"owner", "targeted history"} {
		t.Run(source, func(t *testing.T) {
			d, _ := historyFixture(t)
			ctx := t.Context()
			now := d.archive.now().Truncate(time.Second)
			pn := types.NewJID("410001", types.DefaultUserServer)
			lid := types.NewJID("420002", types.HiddenUserServer)
			other := types.NewJID("430003", types.DefaultUserServer)
			d.directory = nil // Only the primary phone's bundle knows this mapping.
			conv := &waHistorySync.Conversation{ID: new(lid.String())}
			unrelated := &waHistorySync.Conversation{ID: new(other.String()), EphemeralExpiration: new(uint32(0)), EphemeralSettingTimestamp: new(now.Unix())}
			blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{conv},
				PhoneNumberToLidMappings: []*waHistorySync.PhoneNumberToLIDMapping{{PnJID: new(pn.String()), LidJID: new(lid.String())}}}
			p := ownerPairWindow(now)
			s, _, err := d.historySessionLocked("reader", now)
			if err != nil {
				t.Fatal(err)
			}
			if source == "targeted history" {
				blob.Conversations = append(blob.Conversations, unrelated)
			}
			apply := func() {
				t.Helper()
				if source == "targeted history" {
					d.mergeHistory(s, blob, d.archive.threadID(pn.String()), "")
					return
				}
				if err := d.importOwnerChunk(ctx, p, blob); err != nil {
					t.Fatal(err)
				}
			}
			assertTimer := func(j types.JID, seconds uint32, known bool) {
				t.Helper()
				n, k, err := d.directChatTimer(ctx, j)
				if err != nil || n != seconds || k != known {
					t.Fatalf("timer %s: %d, %v, %v", j.Server, n, k, err)
				}
			}
			conv.EphemeralExpiration = new(uint32(0))
			if source == "owner" {
				conv.EphemeralSettingTimestamp = new(now.Add(-time.Hour).Unix())
				apply()
				assertTimer(lid, 0, false)
				d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
			}
			conv.EphemeralSettingTimestamp = nil
			apply()
			assertTimer(pn, 0, false)
			conv.EphemeralExpiration = nil
			conv.EphemeralSettingTimestamp = new(now.Add(-time.Hour).Unix())
			apply()
			assertTimer(lid, 0, false)
			conv.EphemeralExpiration = new(uint32(0))
			apply()
			assertTimer(lid, 0, true)
			assertTimer(pn, 0, true)
			assertTimer(other, 0, false)
			// A later live change under either address must supersede the
			// pairing 'off' for both, even if an older chunk is replayed.
			if err := d.rememberChatTimer(ctx, pn, 86400, now); err != nil {
				t.Fatal(err)
			}
			apply()
			assertTimer(lid, 86400, true)
			assertTimer(pn, 86400, true)
			// Same-clock active is safer than off.
			conv.EphemeralSettingTimestamp = new(now.Unix())
			apply()
			assertTimer(lid, 86400, true)
		})
	}
}

func TestHistoricalAfterReadTimerExcludesContentAndSupersedesOff(t *testing.T) {
	d, _ := historyFixture(t)
	now := d.archive.now().Truncate(time.Second)
	ctx := t.Context()
	j := types.NewJID("833333", types.DefaultUserServer)
	d.directory = nil
	if err := d.rememberChatTimer(ctx, j, 0, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
	p := ownerPairWindow(now)
	item := historyWebMessage(j.String(), "older", "private", now)
	conv := &waHistorySync.Conversation{ID: new(j.String()), EphemeralExpiration: new(uint32(0)), AfterReadDuration: new(uint32(40)), Messages: []*waHistorySync.HistorySyncMsg{item}}
	ownerImportFixture(t, d, p, conv)
	if n, k, err := d.directChatTimer(ctx, j); err == nil || k || n != 0 {
		t.Fatal("after-read failed to invalidate off", n, k, err)
	}
	chats, texts := ownerRows(t, d)
	if len(chats) != 0 || len(texts) != 0 {
		t.Fatal("after-read chat entered archive")
	}
	item.Message.Message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: new("private"), ContextInfo: &waE2E.ContextInfo{AfterReadDuration: new(uint32(40))}}}
	if historicalBody(item.Message) != "" {
		t.Fatal("after-read message body read")
	}
}

func TestAmbiguousSnapshotInvalidatesExistingTimerLink(t *testing.T) {
	d, _ := historyFixture(t)
	d.directory = nil
	ctx := t.Context()
	pn := types.NewJID("92341", types.DefaultUserServer)
	lid := types.NewJID("51392", types.HiddenUserServer)
	other := types.NewJID("53811", types.HiddenUserServer)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
	p := ownerPairWindow(d.archive.now())
	c := &waHistorySync.Conversation{ID: new(pn.String()), LidJID: new(lid.String()), EphemeralExpiration: new(uint32(0)), EphemeralSettingTimestamp: new(d.archive.now().Unix())}
	ownerImportFixture(t, d, p, c)
	if secs, known, err := d.directChatTimer(ctx, lid); err != nil || !known || secs != 0 {
		t.Fatal("paired clock missing", secs, known, err)
	}
	c.LidJID = new(other.String())
	ownerImportFixture(t, d, p, c)
	for _, j := range []types.JID{pn, lid} {
		if _, known, err := d.directChatTimer(ctx, j); known || err == nil {
			t.Fatal("old timer available after a conflicting owner transfer")
		}
	}
}

func TestSnapshotTimerPeerConflictStaysUnknown(t *testing.T) {
	d, _ := historyFixture(t)
	j := types.NewJID("8751", types.DefaultUserServer)
	lid := types.NewJID("9672", types.HiddenUserServer)
	other := types.NewJID("9656", types.HiddenUserServer)
	d.directory = nil
	c := &waHistorySync.Conversation{ID: new(j.String()), EphemeralExpiration: new(uint32(0)), EphemeralSettingTimestamp: new(d.archive.now().Unix())}
	d.observeConversationTimer(t.Context(), c, lid)
	d.observeConversationTimer(t.Context(), c, other)
	for _, peer := range []types.JID{j, lid, other} {
		if _, known, err := d.directChatTimer(t.Context(), peer); known || err == nil {
			t.Fatalf("conflicting timer alias %s considered usable", peer)
		}
	}
}

func TestDelayedPhonePollCannotUseALaterOffClock(t *testing.T) {
	d, dir := directoryFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	e := &events.Message{
		Info:    types.MessageInfo{Timestamp: now.Add(-time.Hour), MessageSource: types.MessageSource{Chat: dir.pn, Sender: d.self.Load().jid, IsFromMe: true}},
		Message: &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{Name: new("Synthetic poll")}},
	}
	if err := d.rememberChatTimer(ctx, dir.lid, 0, now); err != nil {
		t.Fatal(err)
	}
	if !d.skipUncertainOutgoing(ctx, e) {
		t.Fatal("delayed poll admitted with later off clock")
	}
	e.Info.Timestamp = now
	if d.skipUncertainOutgoing(ctx, e) {
		t.Fatal("contemporaneous poll excluded despite eligible off clock")
	}
	if err := d.rememberChatTimer(ctx, dir.lid, 86400, now); err != nil {
		t.Fatal(err)
	}
	if !d.skipUncertainOutgoing(ctx, e) {
		t.Fatal("active timer lost same-clock tie")
	}
}
