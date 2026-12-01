package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func holdHistoryCapacity(t *testing.T, slots chan struct{}) func() {
	t.Helper()
	for i := 0; i < cap(slots); i++ {
		select {
		case slots <- struct{}{}:
		case <-time.After(time.Second):
			t.Fatal("fixture could not occupy global capacity")
		}
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			for i := 0; i < cap(slots); i++ {
				<-slots
			}
		})
	}
	t.Cleanup(release)
	return release
}

func awaitOwnerAdmission(t *testing.T, d *whatsappDevice, id string) {
	t.Helper()
	// The lock must remain available to unrelated privacy notifications
	// while the provider's current event is under backpressure.
	observed := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	go func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			d.historical.mu.Lock()
			p := d.historical.pairOffers
			seen := p != nil && p.ownerSeen[id]
			d.historical.mu.Unlock()
			if seen {
				close(observed)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("could not observe blocked callback", id)
	}
}

func TestOwnerPairBurstBackpressure(t *testing.T) {
	d, peer := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
	d.observeHistory(t.Context(), &events.PairSuccess{})
	releaseDecoders := holdHistoryCapacity(t, historyDownloadSlots)
	releaseLocators := holdHistoryCapacity(t, historyDownloadQueue)
	const total = 9
	eventsToDeliver := make([]*events.Message, total)
	var remoteChunks [][]byte
	j := "333@g.us"
	now := d.archive.now().Add(-24 * time.Hour)
	for i := range eventsToDeliver {
		id := fmt.Sprintf("chunk-%d", i)
		blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{
			{ID: &j, DisplayName: &id, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(j, id, "ordinary fixture", now.Add(time.Duration(i)*time.Minute))}},
		}}
		event := historyNotification(t, d, "", id, blob)
		if i == 4 || i == 6 || i == 7 {
			ref, raw := pairedReference(event.Message.ProtocolMessage.HistorySyncNotification)
			event.Message.ProtocolMessage.HistorySyncNotification = ref
			remoteChunks = append(remoteChunks, raw)
		}
		eventsToDeliver[i] = event
	}
	downloads := 0
	peer.remote = func(file whatsmeow.File) error {
		if downloads >= len(remoteChunks) {
			return fmt.Errorf("unexpected repeated download")
		}
		_, err := file.Write(remoteChunks[downloads])
		downloads++
		return err
	}
	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		for _, event := range eventsToDeliver {
			d.observeHistory(t.Context(), event)
		}
	}()
	awaitOwnerAdmission(t, d, "chunk-2")
	select {
	case <-delivered:
		t.Fatal("saturated inline decoder dropped the burst")
	default:
	}
	releaseDecoders()
	awaitOwnerAdmission(t, d, "chunk-4")
	select {
	case <-delivered:
		t.Fatal("saturated locator queue dropped the burst")
	default:
	}
	releaseLocators()
	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("provider callback did not make progress")
	}
	d.ownerWork.Wait()
	chats, texts, err := d.ownerHistoryPage(t.Context(), true)
	if err != nil || len(chats) != 1 || len(texts) != total || downloads != 3 || chats[0].Label != "chunk-8" {
		t.Fatal("mixed burst lost or reordered a chunk", len(chats), len(texts), downloads, err)
	}
}

func TestOwnerCloseCancelsBackpressuredCallback(t *testing.T) {
	dev, err := openDevice(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := dev.(*whatsappDevice)
	d.setIdentity(types.NewJID("9999", types.DefaultUserServer), types.EmptyJID)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
	d.observeHistory(t.Context(), &events.PairSuccess{})
	release := holdHistoryCapacity(t, historyDownloadSlots)
	offers := make([]*events.Message, 5)
	for i := range offers {
		offers[i] = mixedPairBundle(t, d, fmt.Sprintf("offer-%d", i), d.archive.now())
	}
	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		for _, offer := range offers {
			d.observeHistory(t.Context(), offer)
		}
	}()
	awaitOwnerAdmission(t, d, "offer-2")
	closed := make(chan struct{})
	go func() { d.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("close stalled behind occupied global slots")
	}
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("close stranded provider callback")
	}
	if len(ownerInlineSlots) != 0 {
		t.Fatal("inline budget leaked on cancellation")
	}
	release()
}

func TestOwnerBootstrapOriginalIDPreservesRequestBoundaries(t *testing.T) {
	d, peer := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true, TextDays: 7})
	ctx := t.Context()
	d.observeHistory(ctx, &events.PairSuccess{})
	_ = historyCall(t, d, "separate-grant", "whatsapp_list_history_chats", opInput{Limit: 5})
	if peer.ids != 1 {
		t.Fatal("expected a real synthetic outbound flight")
	}
	d.historical.mu.Lock()
	f := d.historical.flights["peer-1"]
	d.historical.mu.Unlock()
	if f == nil {
		t.Fatal("outbound flight missing")
	}
	d.finishHistoryFlight("peer-1", f)
	offer := func(id, original, request string) {
		j := "919@g.us"
		blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(), Conversations: []*waHistorySync.Conversation{
			{ID: &j, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(j, id, id, d.archive.now())}},
		}}
		event := historyNotification(t, d, request, id, blob)
		event.Message.ProtocolMessage.HistorySyncNotification.OriginalMessageID = &original
		d.observeHistory(ctx, event)
	}
	offer("expired-assistant", "peer-1", "")
	offer("explicit-unknown-request", "independent-id", "unknown-peer-session")
	offer("eligible-bootstrap", "independent-id", "")
	d.ownerWork.Wait()
	_, texts := ownerRows(t, d)
	if len(texts) != 1 || texts[0].row.Text != "eligible-bootstrap" {
		t.Fatal("bootstrap association changed eligible history", len(texts))
	}
}

func TestOwnerBackpressureDoesNotExtendInlineGrantConsent(t *testing.T) {
	d, _ := historyFixture(t)
	d.ownerHistoryPolicy.Store(&ownerHistoryPolicy{Catalogue: true})
	release := holdHistoryCapacity(t, ownerInlineSlots)
	ctx := t.Context()
	d.observeHistory(ctx, &events.PairSuccess{})
	event := mixedPairBundle(t, d, "before-grant", d.archive.now())
	delivered := make(chan struct{})
	go func() { defer close(delivered); d.observeHistory(ctx, event) }()
	awaitOwnerAdmission(t, d, "before-grant")
	_ = historyCall(t, d, "late-grant", "whatsapp_list_history_chats", opInput{Limit: 5})
	release()
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("event did not finish")
	}
	d.ownerWork.Wait()
	d.historical.mu.Lock()
	defer d.historical.mu.Unlock()
	session := d.historical.sessions["late-grant"]
	if session == nil || len(session.texts) != 0 || len(session.chats) != 0 {
		t.Fatal("grant acquired while waiting received the earlier inline bundle")
	}
}
