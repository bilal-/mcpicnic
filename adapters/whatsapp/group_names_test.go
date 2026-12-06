package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestRecentChatListShowsGroupSubjects(t *testing.T) {
	d, provider := directoryFixture(t)
	ctx := t.Context()
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	named := types.NewJID("111", types.GroupServer).String()
	unknown := types.NewJID("444", types.GroupServer).String()
	direct := types.NewJID("555", types.DefaultUserServer).String()
	// The first chat list activates the recent-text index.
	if _, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}}); err != nil {
		t.Fatal(err)
	}
	for i, jid := range []string{named, unknown, direct} {
		label := "Group " + d.archive.threadID(jid)[:6]
		if jid == direct {
			label = "Ada"
		}
		if err := d.archive.put(ctx, jid, "m"+string(rune('a'+i)), label, "Someone", "hello", now, false); err != nil {
			t.Fatal(err)
		}
	}
	labels := func() map[string]string {
		r, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, th := range r.(threadPage).Threads {
			out[th.ID] = th.Label
		}
		return out
	}
	got := labels()
	if got[d.archive.threadID(named)] != "Second group" {
		t.Fatal("group subject missing", got)
	}
	if !strings.HasPrefix(got[d.archive.threadID(unknown)], "Group ") || got[d.archive.threadID(direct)] != "Ada" {
		t.Fatal("unknown groups keep the placeholder and direct chats keep their label", got)
	}
	// The cache answers repeat lists without another provider query.
	calls := provider.groupCalls
	labels()
	if provider.groupCalls != calls {
		t.Fatal("fresh cache should not query again")
	}
	// A live rename applies immediately.
	d.groupNames.observe(&events.GroupInfo{JID: types.NewJID("111", types.GroupServer), Name: &types.GroupName{Name: "Renamed"}}, false)
	if labels()[d.archive.threadID(named)] != "Renamed" {
		t.Fatal("rename not applied")
	}
	// A stale cache is refreshed once.
	now = now.Add(groupNamesTTL + time.Second)
	labels()
	if provider.groupCalls != calls+1 {
		t.Fatal("stale cache was not refreshed", provider.groupCalls)
	}
	// Nothing about group names reaches disk.
	var stored string
	if err := d.archive.db.QueryRowContext(ctx, "SELECT label FROM messages WHERE jid=?", named).Scan(&stored); err != nil || !strings.HasPrefix(stored, "Group ") {
		t.Fatal("stored label changed", stored, err)
	}
}

func TestGroupNamesConcurrentRenameAndList(t *testing.T) {
	d, _ := directoryFixture(t)
	ctx := t.Context()
	if _, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}}); err != nil {
		t.Fatal(err)
	}
	jid := types.NewJID("111", types.GroupServer)
	if err := d.archive.put(ctx, jid.String(), "m", "Group x", "S", "hi", time.Now(), false); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			d.groupNames.observe(&events.GroupInfo{JID: jid, Name: &types.GroupName{Name: "N" + string(rune('a'+i%26))}}, false)
		}
	}()
	for range 50 {
		if _, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}}); err != nil {
			t.Fatal(err)
		}
	}
	<-done
}

type renamingDirectory struct {
	*fixtureDirectory
	during func()
}

func (r renamingDirectory) groups(ctx context.Context) ([]directoryEntry, error) {
	entries, err := r.fixtureDirectory.groups(ctx)
	r.during()
	return entries, err
}

func TestRefreshDoesNotOverwriteNewerRename(t *testing.T) {
	d, provider := directoryFixture(t)
	ctx := t.Context()
	if _, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}}); err != nil {
		t.Fatal(err)
	}
	jid := types.NewJID("111", types.GroupServer)
	if err := d.archive.put(ctx, jid.String(), "m", "Group x", "S", "hi", time.Now(), false); err != nil {
		t.Fatal(err)
	}
	d.groupNames.remember(nil, time.Time{}, d.groupNames.generation()) // known but stale
	d.groupNames.observe(&events.GroupInfo{JID: jid, Name: &types.GroupName{Name: "Old"}}, false)
	d.directory = renamingDirectory{provider, func() {
		d.groupNames.observe(&events.GroupInfo{JID: jid, Name: &types.GroupName{Name: "Newest"}}, false)
	}}
	r, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, th := range r.(threadPage).Threads {
		if th.ID == d.archive.threadID(jid.String()) && th.Label != "Newest" {
			t.Fatal("refresh overwrote a newer rename:", th.Label)
		}
	}
}

func TestUnrelatedGroupEventsDoNotStarveRefresh(t *testing.T) {
	d, provider := directoryFixture(t)
	other := types.NewJID("999", types.GroupServer)
	d.directory = renamingDirectory{provider, func() {
		d.groupNames.observe(&events.GroupInfo{JID: other, Join: []types.JID{types.NewJID("5", types.DefaultUserServer)}}, false)
	}}
	if _, err := d.directoryEntries(t.Context(), dirKind{prefix: "wdg."}, d.self.Load()); err != nil {
		t.Fatal(err)
	}
	if d.groupNames.names[types.NewJID("111", types.GroupServer).String()] != "Second group" {
		t.Fatal("an event in another group discarded the listing", d.groupNames.names)
	}
}

func TestListingInFlightCannotRestoreLeftGroupOrLogout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event func(d *whatsappDevice, jid types.JID)
	}{
		{"leave", func(d *whatsappDevice, jid types.JID) { d.groupNames.observe(&events.GroupInfo{JID: jid}, true) }},
		{"logout", func(d *whatsappDevice, _ types.JID) { d.groupNames.clear() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, provider := directoryFixture(t)
			jid := types.NewJID("111", types.GroupServer)
			d.directory = renamingDirectory{provider, func() { tc.event(d, jid) }}
			if _, err := d.directoryEntries(t.Context(), dirKind{prefix: "wdg."}, d.self.Load()); err != nil {
				t.Fatal(err)
			}
			if _, ok := d.groupNames.names[jid.String()]; ok {
				t.Fatal("listing fetched before the event restored the subject")
			}
		})
	}
}

func TestExpiredSubjectsHiddenWhenRefreshFails(t *testing.T) {
	d, provider := directoryFixture(t)
	ctx := t.Context()
	now := time.Now()
	d.archive.now = func() time.Time { return now }
	caps := opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}}
	if _, err := d.execute(ctx, "g", "list_threads", caps); err != nil {
		t.Fatal(err)
	}
	jid := types.NewJID("111", types.GroupServer).String()
	if err := d.archive.put(ctx, jid, "m", "Group x", "S", "hi", now, false); err != nil {
		t.Fatal(err)
	}
	label := func() string {
		r, err := d.execute(ctx, "g", "list_threads", caps)
		if err != nil {
			t.Fatal(err)
		}
		for _, th := range r.(threadPage).Threads {
			if th.ID == d.archive.threadID(jid) {
				return th.Label
			}
		}
		return ""
	}
	if label() != "Second group" {
		t.Fatal("subject missing while fresh")
	}
	now = now.Add(groupNamesTTL + time.Second)
	d.directory = failingDirectory{provider}
	if got := label(); got == "Second group" || !strings.HasPrefix(got, "Group ") {
		t.Fatal("expired subject shown after a failed refresh:", got)
	}
}

type failingDirectory struct{ *fixtureDirectory }

func (failingDirectory) groups(context.Context) ([]directoryEntry, error) {
	return nil, errors.New("offline")
}

func TestGroupNamesNeedGroupPermission(t *testing.T) {
	d, provider := directoryFixture(t)
	ctx := t.Context()
	if _, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	jid := types.NewJID("111", types.GroupServer)
	if err := d.archive.put(ctx, jid.String(), "m", "", "You", "hi", time.Now(), true); err != nil {
		t.Fatal(err)
	}
	r, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, th := range r.(threadPage).Threads {
		if th.ID == d.archive.threadID(jid.String()) && !strings.HasPrefix(th.Label, "Group ") {
			t.Fatal("subject shown without group permission, or wrong placeholder:", th.Label)
		}
	}
	if provider.groupCalls != 0 {
		t.Fatal("group directory queried without group permission")
	}
}

func TestLeavingGroupForgetsName(t *testing.T) {
	var g groupNames
	jid := types.NewJID("111", types.GroupServer)
	g.remember([]directoryEntry{{jid: jid, label: "Team"}}, time.Now(), g.generation())
	g.observe(&events.GroupInfo{JID: jid}, true)
	if _, ok := g.names[jid.String()]; ok {
		t.Fatal("left group still named")
	}
}

func TestMemberHandlesStayRandom(t *testing.T) {
	d, _ := directoryFixture(t)
	ref := accountRef{kind: "wam.", jid: types.NewJID("123", types.DefaultUserServer), source: "whatsapp.members_read"}
	a, _ := d.archive.accountHandle("grant", ref)
	b, _ := d.archive.accountHandle("grant", ref)
	if a == b {
		t.Fatal("member handles must not repeat")
	}
}

type slowDirectory struct {
	*fixtureDirectory
	started chan struct{}
	release chan struct{}
}

func (s slowDirectory) groups(ctx context.Context) ([]directoryEntry, error) {
	close(s.started)
	<-s.release
	return s.fixtureDirectory.groups(ctx)
}

func TestConcurrentFirstListsBothShowSubjects(t *testing.T) {
	d, provider := directoryFixture(t)
	ctx := t.Context()
	caps := opInput{Limit: 10, targetCaps: []string{"whatsapp.groups_read"}}
	if _, err := d.execute(ctx, "g", "list_threads", opInput{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	jid := types.NewJID("111", types.GroupServer).String()
	if err := d.archive.put(ctx, jid, "m", "Group x", "S", "hi", time.Now(), false); err != nil {
		t.Fatal(err)
	}
	slow := slowDirectory{provider, make(chan struct{}), make(chan struct{})}
	d.directory = slow
	labels := make(chan string, 2)
	list := func() {
		r, err := d.execute(ctx, "g", "list_threads", caps)
		if err != nil {
			labels <- "error"
			return
		}
		for _, th := range r.(threadPage).Threads {
			if th.ID == d.archive.threadID(jid) {
				labels <- th.Label
				return
			}
		}
		labels <- "missing"
	}
	go list()
	<-slow.started // the first list is fetching subjects
	go list()
	time.Sleep(50 * time.Millisecond) // let the second list reach the wait
	close(slow.release)
	for range 2 {
		if got := <-labels; got != "Second group" {
			t.Fatal("a concurrent first list showed", got)
		}
	}
	if provider.groupCalls != 1 {
		t.Fatal("concurrent lists should share one fetch", provider.groupCalls)
	}
}

type blockingDirectory struct {
	*fixtureDirectory
	started chan struct{}
}

func (b blockingDirectory) groups(ctx context.Context) ([]directoryEntry, error) {
	close(b.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestLogoutCancelsPendingSubjectFetch(t *testing.T) {
	d, provider := directoryFixture(t)
	block := blockingDirectory{provider, make(chan struct{})}
	d.directory = block
	ctx, cancel := context.WithCancel(t.Context())
	go d.refreshGroupSubjects(ctx)
	<-block.started
	cancel() // the list that started the fetch gives up
	d.groupNames.clear()
	finished := make(chan struct{})
	go func() { d.groupNames.work.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("logout did not stop the pending fetch")
	}
	// A list after logout starts its own fetch instead of waiting on the old one.
	d.directory = provider
	d.refreshGroupSubjects(t.Context())
	if d.groupNames.names[types.NewJID("111", types.GroupServer).String()] != "Second group" {
		t.Fatal("a list after logout waited on the cancelled fetch")
	}
}
