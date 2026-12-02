package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestLostTimerWriteFencesOldOffThroughRestart(t *testing.T) {
	for _, source := range []string{"live", "snapshot", "pairing transaction"} {
		t.Run(source, func(t *testing.T) {
			ctx := t.Context()
			d, peer := directoryFixture(t)
			now := time.Now().UTC().Truncate(time.Second)
			d.archive.now = func() time.Time { return now }
			j := peer.pn
			c := &waHistorySync.Conversation{ID: new(j.String()), LidJID: new(peer.lid.String()), EphemeralExpiration: new(uint32(0)), EphemeralSettingTimestamp: new(now.Add(-time.Minute).Unix())}
			d.observeConversationTimer(ctx, c, peer.lid)
			if sec, known, err := d.directChatTimer(ctx, peer.lid); err != nil || !known || sec != 0 {
				t.Fatal("missing initial readable off")
			}
			guard := "CREATE TRIGGER refuse_timer BEFORE INSERT ON chat_timers WHEN NEW.seconds>0 BEGIN SELECT RAISE(ABORT,'fixture'); END"
			if source == "pairing transaction" {
				// Fail later in the same transaction, after writeConversationTimer succeeded.
				guard = "CREATE TRIGGER refuse_owner AFTER INSERT ON owner_history BEGIN SELECT RAISE(ABORT,'fixture'); END"
			}
			if _, err := d.archive.db.Exec("CREATE TRIGGER refuse_reset BEFORE DELETE ON chat_timers BEGIN SELECT RAISE(FAIL,'fixture');END"); err != nil {
				t.Fatal(err)
			}
			if _, err := d.archive.db.Exec(guard); err != nil {
				t.Fatal(err)
			}
			c.EphemeralExpiration = new(uint32(86400))
			c.EphemeralSettingTimestamp = new(now.Unix())
			switch source {
			case "live":
				d.observeLiveTimer(ctx, &events.Message{Info: types.MessageInfo{Timestamp: now, MessageSource: types.MessageSource{Chat: j}}, Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum(), EphemeralExpiration: c.EphemeralExpiration}}})
			case "snapshot":
				d.observeConversationTimer(ctx, c, peer.lid)
			case "pairing transaction":
				d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
				unrelated := importedChat("789@g.us")
				if err := d.importOwnerChunk(ctx, ownerPairWindow(now), &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_FULL.Enum(), Conversations: []*waHistorySync.Conversation{c, unrelated}}); err == nil {
					t.Fatal("expected import rollback")
				}
			}
			var seconds int
			if err := d.archive.db.QueryRow("SELECT seconds FROM chat_timers WHERE chat=?", d.timerKey(j)).Scan(&seconds); err != nil || seconds != 0 {
				t.Fatalf("fixture did not leave stale readable off: %d %v", seconds, err)
			}
			assertBlocked := func() {
				t.Helper()
				e := &events.Message{Info: types.MessageInfo{Timestamp: now, MessageSource: types.MessageSource{Chat: j, IsFromMe: true}}, Message: &waE2E.Message{Conversation: new("fixture")}}
				if !d.skipUncertainOutgoing(ctx, e) {
					t.Fatal("lost write allowed outgoing retention")
				}
				if _, err := d.applyChatTimer(ctx, j, e.Message); err == nil {
					t.Fatal("lost write allowed native send")
				}
			}
			assertBlocked()
			dir := d.archive.dir
			b, err := os.ReadFile(filepath.Join(dir, timerUpdating))
			if err != nil || len(b) != 0 {
				t.Fatalf("missing content-free recovery marker: %v", err)
			}
			if _, err := d.archive.db.Exec("DROP TRIGGER refuse_reset"); err != nil {
				t.Fatal(err)
			}
			if err := d.archive.db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openArchive(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			d.archive = reopened
			t.Cleanup(func() { reopened.db.Close() })
			assertBlocked()
			var rows int
			if err := reopened.db.QueryRow("SELECT (SELECT COUNT(*) FROM chat_timers)+(SELECT COUNT(*) FROM chat_timer_peers)").Scan(&rows); err != nil || rows != 0 {
				t.Fatal("recovery retained stale clocks or mappings", rows, err)
			}
			c.EphemeralExpiration = new(uint32(0))
			c.EphemeralSettingTimestamp = new(now.Add(-time.Minute).Unix())
			d.observeConversationTimer(ctx, c, peer.lid)
			assertBlocked()
			now = time.Now().Add(3 * time.Second).Truncate(time.Second)
			reopened.now = func() time.Time { return now }
			if err := d.rememberChatTimer(ctx, j, 0, now); err != nil {
				t.Fatal(err)
			}
			if _, known, err := d.directChatTimer(ctx, j); err != nil || !known {
				t.Fatal("fresh evidence could not restore this chat", err)
			}
			if _, known, err := d.directChatTimer(ctx, types.NewJID("11111", types.DefaultUserServer)); err == nil || known {
				t.Fatal("fresh evidence restored unrelated chat")
			}
		})
	}
}

func TestTimerFailureCanRecoverInProcess(t *testing.T) {
	d, peer := directoryFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	if err := d.rememberChatTimer(ctx, peer.pn, 0, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.archive.db.Exec("CREATE TRIGGER refuse_timer BEFORE INSERT ON chat_timers WHEN NEW.seconds>0 BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if err := d.rememberChatTimer(ctx, peer.pn, 86400, now); err == nil {
		t.Fatal("lost write")
	}
	if _, known, err := d.directChatTimer(ctx, peer.lid); err == nil || known {
		t.Fatal("trusted old off after reset")
	}
	if _, err := os.Stat(filepath.Join(d.archive.dir, timerUpdating)); !os.IsNotExist(err) {
		t.Fatal("clean recovery left marker")
	}
	now = now.Add(2 * time.Second)
	if err := d.rememberChatTimer(ctx, peer.pn, 0, now); err != nil {
		t.Fatal(err)
	}
	if _, known, err := d.directChatTimer(ctx, peer.pn); err != nil || !known {
		t.Fatal("fresh evidence blocked after clean recovery", err)
	}
}

func TestMappingOnlyImportFailurePreservesTimerState(t *testing.T) {
	d, peer := directoryFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	if err := d.rememberChatTimer(ctx, peer.pn, 0, now); err != nil {
		t.Fatal(err)
	}
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
	c := importedChat(peer.pn.String())
	c.LidJID = new(peer.lid.String())
	if _, err := d.archive.db.Exec("CREATE TRIGGER refuse_owner AFTER INSERT ON owner_history BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if err := d.importOwnerChunk(ctx, ownerPairWindow(now), &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_FULL.Enum(), Conversations: []*waHistorySync.Conversation{c}}); err == nil {
		t.Fatal("expected import failure")
	}
	if _, known, err := d.directChatTimer(ctx, peer.pn); err != nil || !known {
		t.Fatal("non-timer failure discarded valid clock", err)
	}
}
