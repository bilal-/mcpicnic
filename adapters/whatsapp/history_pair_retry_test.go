package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

func TestPairOfferRetryWithinAuthorizedWindow(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstError error
		nextError  error
		wantCalls  int32
		wantChats  int
	}{
		{"recover timeout", context.DeadlineExceeded, nil, 2, 1},
		{"bounded unavailable service", whatsmeow.DownloadHTTPError{Response: &http.Response{StatusCode: 503}}, context.DeadlineExceeded, 2, 0},
		{"expired media", whatsmeow.ErrMediaDownloadFailedWith410, nil, 1, 0},
		{"integrity failure", whatsmeow.ErrInvalidMediaHMAC, nil, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, peer := historyFixture(t)
			ctx := t.Context()
			start := time.Now().UTC().Truncate(time.Second)
			var elapsed atomic.Int64
			d.archive.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
			d.observeHistory(ctx, &events.PairSuccess{})
			offer := mixedPairBundle(t, d, "offer", start)
			ref, data := pairedReference(offer.Message.ProtocolMessage.HistorySyncNotification)
			offer.Message.ProtocolMessage.HistorySyncNotification = ref
			var calls atomic.Int32
			peer.remote = func(file whatsmeow.File) error {
				if calls.Add(1) == 1 {
					return tc.firstError
				}
				if tc.nextError != nil {
					return tc.nextError
				}
				_, err := file.Write(data)
				return err
			}
			d.observeHistory(ctx, offer)
			if calls.Load() != 0 {
				t.Fatal("download before authorized read")
			}
			read := func() {
				historyCall(t, d, "member", "whatsapp_list_history_chats", opInput{Limit: 10})
				until := time.Now().Add(2 * time.Second)
				for {
					d.historical.mu.Lock()
					pending := d.historical.sessions["member"].offerJobs
					d.historical.mu.Unlock()
					if pending == 0 {
						return
					}
					if time.Now().After(until) {
						t.Fatal("offer did not settle")
					}
					time.Sleep(time.Millisecond)
				}
			}
			read()
			read()
			if calls.Load() != 1 {
				t.Fatal("restarted before cooldown")
			}
			elapsed.Store(int64(20 * time.Second))
			read()
			elapsed.Store(int64(45 * time.Second))
			read()
			d.historical.mu.Lock()
			gotChats := len(d.historical.sessions["member"].chats)
			d.historical.mu.Unlock()
			if calls.Load() != tc.wantCalls || gotChats != tc.wantChats {
				t.Fatalf("downloads=%d chats=%d", calls.Load(), gotChats)
			}
		})
	}
}
