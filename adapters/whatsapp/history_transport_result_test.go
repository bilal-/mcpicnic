package main

import (
	"errors"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
)

func TestHistoryReplyFailureIsScopedAndRedeliveryCanRecover(t *testing.T) {
	for _, kind := range []string{"compressed payload", "oversize", "download", "wrong inner type"} {
		t.Run(kind, func(t *testing.T) {
			d, peer := historyFixture(t)
			read := func(grant string) historicalThreads {
				return historyCall(t, d, grant, "whatsapp_list_history_chats", opInput{Limit: 10}).(historicalThreads)
			}
			if read("first").State != "pending" || read("other").State != "pending" {
				t.Fatal("expected active independent requests")
			}
			snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum()}
			event := historyNotification(t, d, "peer-1", "chunk", snapshot)
			n := event.Message.GetProtocolMessage().GetHistorySyncNotification()
			switch kind {
			case "compressed payload":
				n.InitialHistBootstrapInlinePayload = []byte("invalid zlib")
			case "oversize":
				n.FileLength = new(uint64(maxCompressedHistory + 1))
			case "download":
				n.InitialHistBootstrapInlinePayload = nil
				n.DirectPath = new("/history?fixture=true")
				n.MediaKey, n.FileEncSHA256, n.FileSHA256 = make([]byte, 32), make([]byte, 32), make([]byte, 32)
				peer.remote = func(whatsmeow.File) error { return errors.New("fixture download failure") }
			case "wrong inner type":
				event = historyNotification(t, d, "peer-1", "chunk", &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_FULL.Enum()})
				event.Message.GetProtocolMessage().GetHistorySyncNotification().SyncType = waE2E.HistorySyncType_RECENT_CONVERSATIONS_ON_DEMAND.Enum()
			}
			d.observeHistory(t.Context(), event)
			deadline := time.Now().Add(2 * time.Second)
			for {
				page := read("first")
				if page.State == "failed" && len(page.Threads) == 0 {
					break
				}
				if !time.Now().Before(deadline) {
					t.Fatalf("unusable reply reported as %s", page.State)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if read("other").State != "pending" || peer.receipts != 0 {
				t.Fatal("failure affected another grant or acknowledged unreadable history")
			}
			d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "chunk", snapshot))
			if read("first").State != "received" || peer.receipts != 1 {
				t.Fatal("valid redelivery did not recover")
			}
			later := historyNotification(t, d, "peer-1", "later", snapshot)
			later.Message.GetProtocolMessage().GetHistorySyncNotification().InitialHistBootstrapInlinePayload = []byte("invalid")
			d.observeHistory(t.Context(), later)
			if read("first").State != "received" {
				t.Fatal("a later failure erased a successful reply")
			}
		})
	}
}
