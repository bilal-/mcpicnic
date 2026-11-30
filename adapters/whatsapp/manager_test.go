package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type fakeDevice struct {
	deviceName string
	scan       chan struct{}
	resume     atomic.Bool
	closed     atomic.Bool
	loggedOut  atomic.Bool
	remoteErr  error
}

func (f *fakeDevice) Pair(ctx context.Context, name string, emit func(string, time.Duration)) error {
	f.deviceName = name
	emit("test-only-challenge", time.Minute)
	select {
	case <-f.scan:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (f *fakeDevice) Resume(context.Context) error { f.resume.Store(true); return nil }
func (f *fakeDevice) Status() string               { return "ready" }
func (f *fakeDevice) Logout(context.Context) error { f.loggedOut.Store(true); return f.remoteErr }
func (f *fakeDevice) Close()                       { f.closed.Store(true) }

type fixture struct {
	*manager
	devices []*fakeDevice
}

func startFixture(t *testing.T, dir string) *fixture {
	t.Helper()
	f := &fixture{}
	m, err := newManager(dir, func(context.Context, string) (device, error) {
		d := &fakeDevice{scan: make(chan struct{})}
		f.devices = append(f.devices, d)
		return d, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.manager = m
	return f
}
func stateDir(t *testing.T) string { t.Helper(); return filepath.Join(t.TempDir(), "state") }
func scan(t *testing.T, f *fixture, owner, label string) pairing {
	t.Helper()
	p, err := f.begin(context.Background(), owner, label, "MCPicnic")
	if err != nil {
		t.Fatal(err)
	}
	d := f.devices[len(f.devices)-1]
	close(d.scan)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p, err = f.status(owner, p.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if p.Status == "paired" {
			if p.Challenge != nil || p.Expires != "" {
				t.Fatal("challenge retained")
			}
			return p
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("completion timed out")
	return pairing{}
}
func TestAccountIsolationAndRestart(t *testing.T) {
	dir := stateDir(t)
	f := startFixture(t, dir)
	a := scan(t, f, "alice", "Personal")
	b := scan(t, f, "alice", "Second")
	scan(t, f, "bob", "Personal")
	if a.Connection == b.Connection || len(f.list("alice")) != 2 || len(f.list("bob")) != 1 {
		t.Fatal("incorrect listing")
	}
	if _, err := f.status("bob", a.ID, false); !errors.Is(err, errMissing) {
		t.Fatal(err)
	}
	if err := f.unlink("bob", a.Connection); !errors.Is(err, errMissing) {
		t.Fatal(err)
	}
	f.close()
	f = startFixture(t, dir)
	defer f.close()
	if len(f.devices) != 3 || len(f.list("alice")) != 2 {
		t.Fatal("unexpected restored devices")
	}
	restored, err := f.status("alice", a.ID, false)
	if err != nil || restored != a {
		t.Fatalf("pairing changed: %v", err)
	}
	if err = f.unlink("alice", a.Connection); err != nil {
		t.Fatal(err)
	}
	remaining := f.list("alice")
	if len(remaining) != 1 || remaining[0].ID != b.Connection || len(f.list("bob")) != 1 {
		t.Fatal("unlink crossed accounts")
	}
	if _, err = os.Stat(filepath.Join(dir, a.Connection)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("device state remains")
	}
}
func TestCancelAndRemoteLogoutFailure(t *testing.T) {
	dir := stateDir(t)
	f := startFixture(t, dir)
	p, err := f.begin(context.Background(), "owner", "One", "MCPicnic")
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != "pending" || p.Challenge == nil || p.Expires == "" {
		t.Fatal("missing challenge")
	}
	own, err := f.current(context.Background(), "owner")
	if err != nil || own == nil || own.ID != p.ID || own.Challenge.Payload != p.Challenge.Payload {
		t.Fatal("pending attempt was not recoverable")
	}
	other, err := f.current(context.Background(), "other")
	if err != nil || other != nil {
		t.Fatal("pending attempt crossed owners")
	}
	if _, err = f.begin(context.Background(), "owner", "Two", "MCPicnic"); !errors.Is(err, errBusy) {
		t.Fatal(err)
	}
	if _, err = f.status("other", p.ID, true); !errors.Is(err, errMissing) {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		cancelled, err := f.status("owner", p.ID, true)
		if err != nil || cancelled.Status != "cancelled" || cancelled.Challenge != nil {
			t.Fatal("cancel failed")
		}
	}
	a := scan(t, f, "owner", "Another")
	f.devices[1].remoteErr = errors.New("offline")
	if err = f.unlink("owner", a.Connection); !errors.Is(err, errRemoteUnlink) {
		t.Fatal(err)
	}
	f.close()
	f = startFixture(t, dir)
	defer f.close()
	if len(f.devices) != 0 || len(f.list("owner")) != 0 {
		t.Fatal("cancelled or unlinked devices restored")
	}
}
func TestServiceAuthenticationAndCache(t *testing.T) {
	f := startFixture(t, stateDir(t))
	defer f.close()
	api := handler(f.manager, "test-key")
	for _, tc := range []struct {
		path, token, owner string
		want               int
	}{
		{"/healthz", "", "", 401}, {"/healthz", "test-key", "", 204}, {"/v1/connections", "wrong", "alice", 401},
		{"/v1/connections", "test-key", "", 400}, {"/v1/connections", "test-key", "alice", 200},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r.Header.Set("Authorization", "Bearer "+tc.token)
		r.Header.Set("X-MCPicnic-Owner", tc.owner)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != tc.want || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s: status %d", tc.path, w.Code)
		}
	}
}

// Model a phone completing the scan just as cancellation reaches the provider.
type lateDevice struct {
	fakeDevice
	cancelSeen chan struct{}
}

func (d *lateDevice) Pair(ctx context.Context, _ string, emit func(string, time.Duration)) error {
	emit("synthetic-qr", time.Minute)
	<-ctx.Done()
	close(d.cancelSeen)
	<-d.scan
	emit("late-rotation", time.Minute)
	return nil
}

func TestLateScanCannotUndoCancellation(t *testing.T) {
	dir := stateDir(t)
	dev := &lateDevice{fakeDevice: fakeDevice{scan: make(chan struct{})}, cancelSeen: make(chan struct{})}
	m, err := newManager(dir, func(context.Context, string) (device, error) { return dev, nil })
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.begin(context.Background(), "owner", "Inbox", "MCPicnic")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.status("owner", p.ID, true); err != nil {
		t.Fatal(err)
	}
	<-dev.cancelSeen
	close(dev.scan)
	m.close()
	if !dev.closed.Load() || !dev.loggedOut.Load() {
		t.Fatal("cancelled device did not finish cleanup")
	}
	f := startFixture(t, dir)
	defer f.close()
	if len(f.devices) != 0 {
		t.Fatal("late completion persisted")
	}
}

func TestRecoverInterruptedOperations(t *testing.T) {
	root := stateDir(t)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"pending", "deleting"} {
		r := record{State: state, Attempt: newID(), ID: newID(), Owner: "owner", Label: "Inbox"}
		dir := filepath.Join(root, r.ID)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := save(dir, r); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "device.db"), []byte("fake"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f := startFixture(t, root)
	defer f.close()
	files, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.devices) != 0 || len(files) != 1 || files[0].Name() != ".lock" {
		t.Fatal("interrupted pairing or unlink left local credentials")
	}
}

type restoringDevice struct {
	fakeDevice
	resumeStarted chan struct{}
	allowResume   chan struct{}
	logoutStarted chan struct{}
	allowLogout   chan struct{}
	lifetime      context.Context
}

func (d *restoringDevice) Resume(ctx context.Context) error {
	d.lifetime = ctx
	close(d.resumeStarted)
	select {
	case <-d.allowResume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (d *restoringDevice) Logout(ctx context.Context) error {
	close(d.logoutStarted)
	select {
	case <-d.allowLogout:
		return d.lifetime.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}
func TestShutdownWhileRestoredConnectionIsUnlinking(t *testing.T) {
	dir := stateDir(t)
	f := startFixture(t, dir)
	p := scan(t, f, "a", "First")
	f.close()
	dev := &restoringDevice{resumeStarted: make(chan struct{}), allowResume: make(chan struct{}), logoutStarted: make(chan struct{}), allowLogout: make(chan struct{})}
	m, err := newManager(dir, func(context.Context, string) (device, error) { return dev, nil })
	if err != nil {
		t.Fatal(err)
	}
	<-dev.resumeStarted
	unlinked := make(chan error, 1)
	go func() { unlinked <- m.unlink("a", p.Connection) }()
	// The durable deletion marker hides the device even while initial reconnect is blocked.
	deadline := time.Now().Add(time.Second)
	for len(m.list("a")) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(m.list("a")) != 0 {
		t.Fatal("unlink did not disable local access")
	}
	stopped := make(chan struct{})
	go func() { m.close(); close(stopped) }()
	close(dev.allowResume)
	<-dev.logoutStarted
	close(dev.allowLogout)
	if err = <-unlinked; err != nil {
		t.Fatal(err)
	}
	<-stopped
	f = startFixture(t, dir)
	defer f.close()
	if len(f.devices) != 0 {
		t.Fatal("unlinked account restored")
	}
}
