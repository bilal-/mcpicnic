package main

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// A rich send retried with the same key after its directory handle expired
// must return the original result, like a text send, so the assistant never
// sends twice. A new key on the expired handle still cannot dispatch.
func TestExpiredHandleRichRetryReturnsOriginalResult(t *testing.T) {
	ctx := t.Context()
	d, p := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	page := dirPage(t, d, "whatsapp_list_contacts", "grant", opInput{Limit: 10})
	in := opInput{Conversation: page.Items[0].ID, directoryCap: "whatsapp.contacts_read", Key: "loc-once"}
	in.Latitude, in.Longitude, in.PlaceName = 51.5, -0.12, "Synthetic"
	calls := 0
	dispatch := func(_ context.Context, dst types.JID, _ *waE2E.Message, _ *actionRecord) (whatsmeow.SendResponse, error) {
		calls++
		if dst.User != p.pn.User && dst.User != p.lid.User {
			t.Fatalf("wrong recipient %v", dst)
		}
		return whatsmeow.SendResponse{ID: "native-loc", Timestamp: now}, nil
	}
	first := in
	if err := d.archive.resolveDirectory("grant", &first); err != nil {
		t.Fatal(err)
	}
	ack, err := d.sendActionWith(ctx, "grant", "whatsapp_send_location", first, true, dispatch)
	if err != nil || calls != 1 {
		t.Fatal("first send", err)
	}
	now = now.Add(2 * time.Hour)
	again, err := d.execute(ctx, "grant", "whatsapp_send_location", in)
	if err != nil || again.(sent).ID != ack.(sent).ID || calls != 1 {
		t.Fatalf("retry after expiry lost the original result: %v %v calls=%d", again, err, calls)
	}
	fresh := in
	fresh.Key = "loc-new"
	if _, err := d.execute(ctx, "grant", "whatsapp_send_location", fresh); err != missing || calls != 1 {
		t.Fatalf("expired handle dispatched a new send: %v calls=%d", err, calls)
	}
	// Read-only rich operations still refuse an expired handle.
	if _, err := d.execute(ctx, "grant", "whatsapp_list_message_items", opInput{Conversation: in.Conversation, directoryCap: in.directoryCap}); err != missing {
		t.Fatalf("expired handle read: %v", err)
	}
}
