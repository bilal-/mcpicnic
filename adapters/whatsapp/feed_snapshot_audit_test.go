package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestFeedSnapshotPollPreservesLateReplyAndSessionLimit(t *testing.T) {
	d, p := historyFixture(t)
	d.client = &whatsmeow.Client{}
	defer d.feed.clear()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	k := feedScope{"member", feedCalls}
	get := func(fetch bool) feedPage {
		v, err := d.readFeed(t.Context(), k, fetch)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	started := now
	if got := get(true); got.Snapshot != "requested" || got.RequestStartedAt == nil || !got.RequestStartedAt.Equal(started) ||
		got.ResponseDeadline == nil || !got.ResponseDeadline.Equal(started.Add(historyResponseWindow)) || !got.ObservationEndsAt.Equal(started.Add(feedTTL)) {
		t.Fatal(got.Snapshot)
	}
	now = now.Add(91 * time.Second)
	if got := get(true); got.Snapshot != "timed_out" || p.ids != 1 {
		t.Fatal(got.Snapshot, p.ids)
	}
	if got := get(false); got.Snapshot != "timed_out" || p.ids != 1 || got.RequestStartedAt == nil || !got.RequestStartedAt.Equal(started) {
		t.Fatal(got.Snapshot, p.ids)
	}
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), CallLogRecords: []*waSyncAction.CallLogRecord{{CallID: new("private-call"), StartTime: new(now.Unix()), IsVideo: new(true), CallResult: waSyncAction.CallLogRecord_MISSED.Enum()}}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "late", snapshot))
	if got := get(true); got.Snapshot != "received" || len(got.Items) != 1 || got.Items[0].State != "missed" || got.Items[0].Kind != "video" || p.ids != 1 {
		t.Fatal(got)
	}
	now = now.Add(feedTTL - 90*time.Second)
	if got := get(false); got.Snapshot != "not_requested" || len(got.Items) != 0 || p.ids != 1 {
		t.Fatal("polling extended private retention", got)
	}
}

func TestDedicatedInlineStatusRequiresAnAlreadyActiveStatusGrant(t *testing.T) {
	d, p := historyFixture(t)
	d.client = &whatsmeow.Client{}
	defer d.feed.clear()
	msg := historyWebMessage(types.StatusBroadcastJID.String(), "fixture", "text status", time.Now()).Message
	msg.Participant = new("12345@s.whatsapp.net")
	blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_STATUS_V3.Enum(), StatusV3Messages: []*waWeb.WebMessageInfo{msg}}
	event := historyNotification(t, d, "", "status", blob)
	d.observeFeed(event)
	k := feedScope{"active", feedStatuses}
	v, _ := d.readFeed(t.Context(), k, false)
	if len(v.Items) != 0 || len(d.feed.bundles) != 0 {
		t.Fatal("retained content before grant")
	}
	d.observeFeed(event)
	v, _ = d.readFeed(t.Context(), k, true)
	if v.Snapshot != "received" || len(v.Items) != 1 || v.Items[0].Text != "text status" || p.ids != 0 {
		t.Fatal(v)
	}
	other, _ := d.readFeed(t.Context(), feedScope{"later", feedStatuses}, false)
	if len(other.Items) != 0 || len(d.feed.bundles) != 0 {
		t.Fatal("inline status leaked to later grant")
	}
}

func TestSyncedCallRecordsRequireActiveWatchAndHonorDeletion(t *testing.T) {
	d, _ := historyFixture(t)
	defer d.feed.clear()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	record := &waSyncAction.CallLogRecord{CallID: new("native"), CallCreatorJID: new("100@s.whatsapp.net"), StartTime: new(now.Unix()), CallResult: waSyncAction.CallLogRecord_MISSED.Enum()}
	event := &events.AppState{SyncActionValue: &waSyncAction.SyncActionValue{CallLogAction: &waSyncAction.CallLogAction{CallLogRecord: record}}}
	d.observeFeed(event)
	k := feedScope{"one", feedCalls}
	get := func() feedPage {
		page, err := d.readFeed(t.Context(), k, false)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	if page := get(); len(page.Items) != 0 {
		t.Fatal("captured pre-consent event")
	}
	record.StartTime = new(now.Add(-time.Hour).Unix())
	d.observeFeed(event)
	if page := get(); len(page.Items) != 0 {
		t.Fatal("captured historical row in live feed")
	}
	record.StartTime = new(now.Unix())
	d.observeFeed(event)
	page := get()
	if len(page.Items) != 1 || page.Items[0].State != "missed" || page.Snapshot != "not_requested" {
		t.Fatal(page)
	}
	old := d.feed.sessions[k]
	d.observeFeed(&events.AppState{SyncActionValue: &waSyncAction.SyncActionValue{DeleteIndividualCallLog: &waSyncAction.DeleteIndividualCallLogAction{}}})
	d.ingestFeedSnapshot(k, old, &waHistorySync.HistorySync{CallLogRecords: []*waSyncAction.CallLogRecord{record}})
	if page := get(); len(page.Items) != 0 {
		t.Fatal("stale call after deletion")
	}
}

func TestEarlierCallLogUpdateOnlyEntersExplicitHistoryWatch(t *testing.T) {
	d, _ := historyFixture(t)
	defer d.feed.clear()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	explicit := feedScope{"history-grant", feedCalls}
	passive := feedScope{"live-grant", feedCalls}
	if _, err := d.readFeed(t.Context(), explicit, true); err != nil {
		t.Fatal(err)
	}
	if _, err := d.readFeed(t.Context(), passive, false); err != nil {
		t.Fatal(err)
	}
	record := &waSyncAction.CallLogRecord{CallID: new("earlier-call"), StartTime: new(now.Add(-2 * time.Hour).Unix())}
	d.observeFeed(&events.AppState{SyncActionValue: &waSyncAction.SyncActionValue{CallLogAction: &waSyncAction.CallLogAction{CallLogRecord: record}}})
	page, err := d.readFeed(t.Context(), explicit, false)
	if err != nil || len(page.Items) != 1 || page.Snapshot != "requested" {
		t.Fatalf("earlier call update, items=%d, snapshot=%q, err=%v", len(page.Items), page.Snapshot, err)
	}
	page, err = d.readFeed(t.Context(), passive, false)
	if err != nil || len(page.Items) != 0 || page.RequestStartedAt != nil {
		t.Fatal("passive watch received earlier call or request timestamp")
	}
}
