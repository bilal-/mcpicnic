package main

import (
	"bytes"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func mixedPairBundle(t *testing.T, d *whatsappDevice, id string, at time.Time) *events.Message {
	chat := "333@g.us"
	status := historyWebMessage(types.StatusBroadcastJID.String(), "status", "paired status", at).Message
	status.Participant = new("12345@s.whatsapp.net")
	blob := &waHistorySync.HistorySync{
		SyncType:         waHistorySync.HistorySync_RECENT.Enum(),
		Conversations:    []*waHistorySync.Conversation{{ID: &chat, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(chat, "text", "paired text", at)}}},
		StatusV3Messages: []*waWeb.WebMessageInfo{status},
		CallLogRecords:   []*waSyncAction.CallLogRecord{{CallID: new("call"), StartTime: new(at.Unix()), CallResult: waSyncAction.CallLogRecord_MISSED.Enum()}},
	}
	return historyNotification(t, d, "", id, blob)
}

func pairedReference(n *waE2E.HistorySyncNotification) (*waE2E.HistorySyncNotification, []byte) {
	payload := n.GetInitialHistBootstrapInlinePayload()
	ref := proto.Clone(n).(*waE2E.HistorySyncNotification)
	ref.InitialHistBootstrapInlinePayload = nil
	ref.DirectPath = new("/v/t/pair")
	ref.FileLength = new(uint64(len(payload)))
	ref.MediaKey, ref.FileSHA256, ref.FileEncSHA256 = bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32), bytes.Repeat([]byte{3}, 32)
	return ref, payload
}

func TestPairBundleRequiresSeparateExplicitFeedSnapshot(t *testing.T) {
	for _, kind := range []string{"inline", "reference"} {
		t.Run(kind, func(t *testing.T) {
			d, peer := historyFixture(t)
			d.client = &whatsmeow.Client{}
			defer d.feed.clear()
			ctx := t.Context()
			feed := func(grant, op string, fetch bool) feedPage {
				page, err := d.readFeed(ctx, feedScope{grant, op}, fetch)
				if err != nil {
					t.Fatal(err)
				}
				return page
			}
			view := func(grant string) historicalThreads {
				return historyCall(t, d, grant, "whatsapp_list_history_chats", opInput{Limit: 10}).(historicalThreads)
			}
			at := time.Now().Truncate(time.Second)
			event := mixedPairBundle(t, d, "pair", at)
			d.observeHistory(ctx, &events.PairSuccess{})
			d.observeHistory(ctx, event)
			if page := view("reader"); len(page.Threads) != 0 || len(d.historical.pairOffers.inlineIDs) != 0 || len(d.historical.pairOffers.byID) != 0 {
				t.Fatal("retained inline before consent", page)
			}
			view("watch")
			feed("reader", feedCalls, true)
			feed("reader", feedStatuses, true)
			feed("watch", feedStatuses, false)
			feed("watch", feedCalls, false)
			feed("other", feedCalls, true)
			if kind == "reference" {
				n, content := pairedReference(event.Message.ProtocolMessage.HistorySyncNotification)
				peer.remote = func(file whatsmeow.File) error { _, err := file.Write(content); return err }
				event.Message.ProtocolMessage.HistorySyncNotification = n
			}
			d.observeHistory(ctx, event)
			deadline := time.Now().Add(2 * time.Second)
			for {
				d.historical.mu.Lock()
				done := len(d.historical.sessions["reader"].texts) == 1 && len(d.historical.sessions["watch"].texts) == 1
				d.historical.mu.Unlock()
				if done {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("active history grants did not receive pairing source")
				}
				time.Sleep(time.Millisecond)
			}
			for _, op := range []string{feedCalls, feedStatuses} {
				if got := feed("reader", op, false); len(got.Items) != 1 || got.Snapshot != "received" {
					t.Fatal("explicit feed missed authorized section", got)
				}
				if got := feed("watch", op, false); len(got.Items) != 0 || got.Snapshot != "not_requested" {
					t.Fatal("passive watch received historical items", got)
				}
			}
			if got := feed("other", feedCalls, false); len(got.Items) != 0 || got.Snapshot == "received" {
				t.Fatal("unrelated grant received call", got)
			}
			if kind == "inline" {
				if got := view("late"); len(got.Threads) != 0 || len(d.historical.pairOffers.byID) != 0 {
					t.Fatal("inline made available to later history grant", got)
				}
			}
		})
	}
}

func TestMixedPairReferenceRejectsReplacedFeedSession(t *testing.T) {
	d, peer := historyFixture(t)
	defer d.feed.clear()
	ctx := t.Context()
	d.observeHistory(ctx, &events.PairSuccess{})
	historyCall(t, d, "reader", "whatsapp_list_history_chats", opInput{Limit: 2})
	k := feedScope{"reader", feedCalls}
	if _, err := d.readFeed(ctx, k, true); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Truncate(time.Second)
	event := mixedPairBundle(t, d, "late", at)
	ref, buf := pairedReference(event.Message.ProtocolMessage.HistorySyncNotification)
	event.Message.ProtocolMessage.HistorySyncNotification = ref
	start, release := make(chan struct{}), make(chan struct{})
	peer.remote = func(file whatsmeow.File) error { close(start); <-release; _, err := file.Write(buf); return err }
	d.observeHistory(ctx, event)
	select {
	case <-start:
	case <-time.After(time.Second):
		t.Fatal("reference not opened")
	}
	d.feed.clear()
	if _, err := d.readFeed(ctx, k, true); err != nil {
		t.Fatal(err)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		d.historical.mu.Lock()
		received := len(d.historical.sessions["reader"].texts) == 1
		d.historical.mu.Unlock()
		if received {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("text source not consumed")
		}
		time.Sleep(time.Millisecond)
	}
	if got, err := d.readFeed(ctx, k, false); err != nil || len(got.Items) != 0 || got.Snapshot == "received" {
		t.Fatal("old reference filled replacement session", got, err)
	}
}

func TestMixedInlinePairRequiresCurrentWindow(t *testing.T) {
	d, _ := historyFixture(t)
	now := time.Now().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	ctx := t.Context()
	d.observeHistory(ctx, &events.PairSuccess{})
	now = now.Add(time.Minute)
	historyCall(t, d, "consented", "whatsapp_list_history_chats", opInput{Limit: 1})
	now = now.Add(historyCacheLifetime - time.Minute)
	d.observeHistory(ctx, mixedPairBundle(t, d, "late", now))
	if len(d.historical.sessions["consented"].texts) != 0 {
		t.Fatal("out-of-window inline content ingested")
	}
}
