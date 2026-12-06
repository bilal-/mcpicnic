package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// groupNames keeps joined-group subjects in memory so the recent chat list can
// show a group's real name. The index on disk keeps its placeholder label;
// subjects are never written to disk.
type groupNames struct {
	mu      sync.Mutex
	names   map[string]string
	fetched time.Time
	// inflight is closed when the current refresh finishes; nil when none runs.
	// stop cancels it, and work lets shutdown wait until it has returned.
	inflight chan struct{}
	stop     context.CancelFunc
	work     sync.WaitGroup
	// gen numbers live changes. touched records the change number of each
	// group changed since the installed listing, so a listing fetched before a
	// rename or leave keeps the newer state for that group only. installed is
	// the gen of the installed listing; logout raises it so older listings
	// are dropped.
	gen, installed uint64
	touched        map[string]uint64
	expiry         *time.Timer
}

const (
	groupNamesTTL     = 5 * time.Minute
	groupNamesTimeout = 4 * time.Second
)

// generation returns the value to pass to remember for a listing fetched now.
func (g *groupNames) generation() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gen
}

// remember replaces the cached subjects with a joined-groups listing fetched
// at generation gen. Groups changed after gen keep their current state. It
// reports whether the listing was kept.
func (g *groupNames) remember(entries []directoryEntry, at time.Time, gen uint64) bool {
	names := make(map[string]string, len(entries))
	for _, e := range entries {
		if !e.community && e.label != "" && e.label != "Unnamed group" {
			names[e.jid.String()] = bounded(e.label, 192)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if gen < g.installed {
		return false
	}
	for jid, seq := range g.touched {
		if seq <= gen {
			delete(g.touched, jid)
			continue
		}
		if name, ok := g.names[jid]; ok {
			names[jid] = name
		} else {
			delete(names, jid)
		}
	}
	g.names, g.fetched, g.installed = names, at, gen
	// Subjects leave memory when they expire, even if no list asks again.
	if g.expiry != nil {
		g.expiry.Stop()
	}
	g.expiry = time.AfterFunc(groupNamesTTL, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.fetched.Equal(at) {
			g.names, g.fetched = nil, time.Time{}
		}
	})
	return true
}

// observe applies a live subject change or a departure from a group. left
// reports whether the linked account itself left.
func (g *groupNames) observe(e *events.GroupInfo, left bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gen++
	key := e.JID.String()
	if g.touched == nil {
		g.touched = map[string]uint64{}
	}
	g.touched[key] = g.gen
	if g.names == nil {
		return
	}
	if e.Delete != nil || left {
		delete(g.names, key)
		return
	}
	if e.Name != nil {
		if name := strings.TrimSpace(e.Name.Name); name != "" {
			g.names[key] = bounded(name, 192)
		}
	}
}

// clear forgets every subject, and any listing still being fetched.
func (g *groupNames) clear() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gen++
	g.installed = g.gen
	g.names, g.fetched, g.touched = nil, time.Time{}, nil
	// A pending fetch belongs to the old session; later lists start their own.
	if g.stop != nil {
		g.stop()
		g.stop = nil
	}
	g.inflight = nil
	if g.expiry != nil {
		g.expiry.Stop()
		g.expiry = nil
	}
}

// refreshGroupSubjects fetches subjects when the cache is stale. Only one
// refresh runs at a time; a concurrent list waits for it rather than showing
// placeholders. A failed refresh keeps the placeholders and is retried on a
// later call.
func (d *whatsappDevice) refreshGroupSubjects(ctx context.Context) {
	g := &d.groupNames
	now := d.archive.now()
	g.mu.Lock()
	fresh := !g.fetched.IsZero() && now.Sub(g.fetched) < groupNamesTTL
	if fresh || d.directory == nil {
		g.mu.Unlock()
		return
	}
	wait := g.inflight
	if wait == nil {
		done := make(chan struct{})
		// The fetch serves every waiting list, so it runs on its own bounded
		// context and each caller can stop waiting on its own. Logout and
		// shutdown cancel it through stop.
		timed, cancel := context.WithTimeout(context.WithoutCancel(ctx), groupNamesTimeout)
		g.inflight, g.stop, wait = done, cancel, done
		gen, dir := g.gen, d.directory
		g.work.Add(1)
		go func() {
			defer g.work.Done()
			entries, err := dir.groups(timed)
			cancel()
			// remember keeps any live change made during the fetch.
			if err == nil {
				g.remember(entries, d.archive.now(), gen)
			}
			g.mu.Lock()
			if g.inflight == done {
				g.inflight, g.stop = nil, nil
			}
			g.mu.Unlock()
			close(done)
		}()
	}
	g.mu.Unlock()
	timer := time.NewTimer(groupNamesTimeout)
	defer timer.Stop()
	select {
	case <-wait:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// labelGroupThreads swaps the stored "Group xxxxxx" placeholder for the
// group's current subject when it is known.
func (d *whatsappDevice) labelGroupThreads(ctx context.Context, page threadPage) threadPage {
	hasGroup := false
	for _, t := range page.Threads {
		if strings.HasSuffix(t.jid, "@"+types.GroupServer) {
			hasGroup = true
			break
		}
	}
	if !hasGroup {
		return page
	}
	d.refreshGroupSubjects(ctx)
	g := &d.groupNames
	g.mu.Lock()
	defer g.mu.Unlock()
	// After a failed refresh the old subjects are past their lifetime; keep
	// the stored placeholders rather than show a name that may be out of date.
	if g.fetched.IsZero() || d.archive.now().Sub(g.fetched) >= groupNamesTTL {
		return page
	}
	for i, t := range page.Threads {
		if name, ok := g.names[t.jid]; ok {
			page.Threads[i].Label = name
		}
	}
	return page
}
