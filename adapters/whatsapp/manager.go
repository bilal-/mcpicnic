package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

var (
	errMissing      = errors.New("not found")
	errBusy         = errors.New("pairing already active")
	errProvider     = errors.New("provider unavailable")
	errRemoteUnlink = errors.New("remove device from Linked devices on your phone")
)

type challenge struct {
	Method  string `json:"method"`
	Payload string `json:"payload"`
}
type pairing struct {
	History    ownerHistoryPolicy `json:"history"`
	ID         string             `json:"attempt_id"`
	Status     string             `json:"status"`
	Expires    string             `json:"expires_at,omitempty"`
	Challenge  *challenge         `json:"challenge,omitempty"`
	Connection string             `json:"connection_id,omitempty"`
}
type connection struct {
	History ownerHistoryPolicy `json:"history"`
	ID      string             `json:"connection_id"`
	Label   string             `json:"label"`
	Status  string             `json:"status"`
}

// Only linked connections are restored. A durable deletion marker makes unlink win over a crash.
type record struct {
	History ownerHistoryPolicy `json:"history"`
	Owner   string             `json:"owner"`
	Label   string             `json:"label"`
	Attempt string             `json:"attempt_id"`
	ID      string             `json:"connection_id"`
	State   string             `json:"state"`
}
type entry struct {
	ops         sync.WaitGroup
	record      record
	pair        pairing
	device      device
	cancel      context.CancelFunc
	done        chan struct{}
	first       chan struct{}
	notified    sync.Once
	timer       *time.Timer
	cleaning    bool
	cleanupDone chan struct{}
}
type manager struct {
	mu      sync.Mutex
	root    string
	entries map[string]*entry
	lock    *os.File
	open    func(context.Context, string) (device, error)
	closed  bool
}

func newID() string      { var id [16]byte; rand.Read(id[:]); return hex.EncodeToString(id[:]) }
func (e *entry) signal() { e.notified.Do(func() { close(e.first) }) }
func save(dir string, r record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "record.tmp")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(path, filepath.Join(dir, "record.json")); err != nil {
		return err
	}
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}
func newManager(root string, open func(context.Context, string) (device, error)) (*manager, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("state directory must be private")
	}
	lock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	m := &manager{root: root, entries: map[string]*entry{}, lock: lock, open: open}
	if err = m.restore(); err != nil {
		m.close()
		return nil, err
	}
	return m, nil
}
func (m *manager) restore() error {
	dirs, err := os.ReadDir(m.root)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		id, err := hex.DecodeString(d.Name())
		if err != nil || len(id) != 16 || !d.IsDir() {
			continue
		}
		dir := filepath.Join(m.root, d.Name())
		data, err := os.ReadFile(filepath.Join(dir, "record.json"))
		if errors.Is(err, os.ErrNotExist) {
			if err = os.RemoveAll(dir); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		var r record
		if err = json.Unmarshal(data, &r); err != nil {
			return err
		}
		if r.ID != d.Name() || r.Owner == "" || r.Attempt == "" {
			return errors.New("invalid connection record")
		}
		if r.State == "pending" || r.State == "deleting" {
			if err = os.RemoveAll(dir); err != nil {
				return err
			}
			continue
		}
		if r.State != "paired" {
			return errors.New("unknown connection state")
		}
		if !r.History.valid() {
			return errors.New("invalid saved history policy")
		}
		ctx, cancel := context.WithCancel(context.Background())
		dev, err := m.openConnection(ctx, dir, r.History)
		if err != nil {
			cancel()
			return err
		}
		e := &entry{record: r, device: dev, pair: pairing{History: r.History, ID: r.Attempt, Status: "paired", Connection: r.ID}, cancel: cancel, done: make(chan struct{})}
		m.entries[r.Attempt] = e
		go func() { defer close(e.done); _ = dev.Resume(ctx) }()
	}
	return nil
}
func (m *manager) begin(ctx context.Context, owner, label string) (pairing, error) {
	return m.beginWithHistory(ctx, owner, label, ownerHistoryPolicy{})
}
func (m *manager) beginWithHistory(ctx context.Context, owner, label string, policy ownerHistoryPolicy) (pairing, error) {
	if !policy.valid() {
		return pairing{}, invalid
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return pairing{}, errProvider
	}
	for _, e := range m.entries {
		if e.record.Owner == owner && e.pair.Status == "pending" {
			m.mu.Unlock()
			return pairing{}, errBusy
		}
	}
	r := record{History: policy, Owner: owner, Label: label, Attempt: newID(), ID: newID(), State: "pending"}
	dir := filepath.Join(m.root, r.ID)
	if err := os.Mkdir(dir, 0700); err != nil {
		m.mu.Unlock()
		return pairing{}, err
	}
	if err := save(dir, r); err != nil {
		os.RemoveAll(dir)
		m.mu.Unlock()
		return pairing{}, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	dev, err := m.openConnection(lifetime, dir, policy)
	if err != nil {
		cancel()
		os.RemoveAll(dir)
		m.mu.Unlock()
		return pairing{}, errProvider
	}
	e := &entry{record: r, pair: pairing{History: r.History, ID: r.Attempt, Status: "pending"}, device: dev, cancel: cancel, done: make(chan struct{}), first: make(chan struct{})}
	m.entries[r.Attempt] = e
	deadline := time.Now().Add(3 * time.Minute)
	e.timer = time.AfterFunc(time.Until(deadline), func() { m.finish(e, "expired") })
	m.mu.Unlock()
	go m.pair(lifetime, e, deadline)
	waitCtx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	select {
	case <-e.first:
		m.mu.Lock()
		defer m.mu.Unlock()
		if e.pair.Status == "failed" {
			return pairing{}, errProvider
		}
		return e.pair, nil
	case <-waitCtx.Done():
		m.finish(e, "cancelled")
		return pairing{}, errProvider
	}
}
func (m *manager) pair(ctx context.Context, e *entry, deadline time.Time) {
	defer close(e.done)
	err := e.device.Pair(ctx, func(code string, ttl time.Duration) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if e.pair.Status != "pending" || code == "" || ttl <= 0 {
			return
		}
		end := time.Now().Add(ttl)
		if end.After(deadline) {
			end = deadline
		}
		e.pair.Challenge = &challenge{Method: "qr", Payload: code}
		e.pair.Expires = end.UTC().Format(time.RFC3339Nano)
		e.signal()
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.pair.Status != "pending" {
		return
	}
	if err == nil && time.Now().Before(deadline) {
		r := e.record
		r.State = "paired"
		if save(filepath.Join(m.root, r.ID), r) == nil {
			e.record = r
			e.pair = pairing{History: r.History, ID: r.Attempt, Status: "paired", Connection: r.ID}
			e.signal()
			e.timer.Stop()
			return
		}
	}
	state := "failed"
	if errors.Is(err, context.DeadlineExceeded) || !time.Now().Before(deadline) {
		state = "expired"
	}
	m.finishLocked(e, state)
}
func (m *manager) finish(e *entry, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finishLocked(e, state)
}
func (m *manager) finishLocked(e *entry, state string) {
	if e.pair.Status != "pending" {
		return
	}
	e.timer.Stop()
	e.pair = pairing{ID: e.record.Attempt, Status: state}
	e.signal()
	e.cancel()
	e.cleaning = true
	e.cleanupDone = make(chan struct{})
	go func() {
		defer close(e.cleanupDone)
		<-e.done
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		_ = e.device.Logout(ctx)
		e.device.Close()
		os.RemoveAll(filepath.Join(m.root, e.record.ID))
		time.AfterFunc(10*time.Minute, func() { m.mu.Lock(); defer m.mu.Unlock(); delete(m.entries, e.record.Attempt) })
	}()
}

// current lets an owner resume polling after closing the browser or losing a begin response.
func (m *manager) current(ctx context.Context, owner string) (*pairing, error) {
	m.mu.Lock()
	for _, e := range m.entries {
		if e.record.Owner != owner || e.pair.Status != "pending" {
			continue
		}
		m.mu.Unlock()
		select {
		case <-e.first:
			m.mu.Lock()
			defer m.mu.Unlock()
			if e.pair.Status != "pending" {
				return nil, nil
			}
			result := e.pair
			return &result, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.mu.Unlock()
	return nil, nil
}

func (m *manager) status(owner, id string, cancel bool) (pairing, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if m.closed || e == nil || e.record.Owner != owner || e.record.State == "deleting" {
		return pairing{}, errMissing
	}
	if cancel {
		m.finishLocked(e, "cancelled")
	}
	return e.pair, nil
}
func (m *manager) list(owner string) []connection {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []connection{}
	if m.closed {
		return out
	}
	for _, e := range m.entries {
		if e.record.Owner == owner && e.record.State == "paired" {
			out = append(out, connection{History: e.record.History, ID: e.record.ID, Label: e.record.Label, Status: e.device.Status()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label == out[j].Label {
			return out[i].ID < out[j].ID
		}
		return out[i].Label < out[j].Label
	})
	return out
}
func (m *manager) unlink(owner, id string) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errProvider
	}
	for _, e := range m.entries {
		if e.record.Owner != owner || e.record.ID != id || e.record.State != "paired" {
			continue
		}
		r := e.record
		r.State = "deleting"
		dir := filepath.Join(m.root, id)
		if err := save(dir, r); err != nil {
			m.mu.Unlock()
			return err
		}
		e.record = r
		e.cleaning = true
		e.cleanupDone = make(chan struct{})
		m.mu.Unlock()
		defer close(e.cleanupDone)
		e.ops.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		// Serialize logout with initial reconnect. On timeout, stop the in-flight
		// connection and continue local removal even if WhatsApp is unreachable.
		var remoteErr error
		select {
		case <-e.done:
			remoteErr = e.device.Logout(ctx)
		case <-ctx.Done():
			remoteErr = ctx.Err()
		}
		e.cancel()
		<-e.done
		e.device.Close()
		err := os.RemoveAll(dir)
		m.mu.Lock()
		delete(m.entries, r.Attempt)
		m.mu.Unlock()
		if err != nil {
			return err
		}
		if remoteErr != nil {
			return errRemoteUnlink
		}
		return nil
	}
	m.mu.Unlock()
	return errMissing
}
func (m *manager) close() {
	m.mu.Lock()
	m.closed = true
	var draining sync.WaitGroup
	for _, e := range m.entries {
		if e.pair.Status == "pending" {
			m.finishLocked(e, "cancelled")
		}
		draining.Add(1)
		if e.cleaning {
			// Unlink already owns this device. Let its bounded provider logout finish.
			go func() { defer draining.Done(); <-e.cleanupDone }()
		} else {
			e.cancel()
			go func() { defer draining.Done(); e.ops.Wait(); <-e.done; e.device.Close() }()
		}
	}
	m.mu.Unlock()
	draining.Wait()
	m.lock.Close()
}
