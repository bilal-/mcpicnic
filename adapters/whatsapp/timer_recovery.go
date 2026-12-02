package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
)

// The empty marker covers mutations whose rollback could leave an old "off"
// visible. It is outside SQLite so that a refused database write cannot hide
// the need for recovery. No sender, chat, message or timer is in this file.
const timerUpdating = "chat-timer.updating"

type timerFence struct {
	mu      sync.Mutex
	version atomic.Uint64 // odd while updating, or permanently odd after failure
	cutoff  atomic.Int64  // after recovery, only newer chat-clock evidence is usable
}

func (a *archive) withTimerWrite(fn func() error) error {
	return a.withTimerBatch(nil, fn)
}

func (a *archive) withTimerBatch(protective *bool, fn func() error) error {
	a.timers.mu.Lock()
	defer a.timers.mu.Unlock()
	if a.timers.version.Load()%2 != 0 {
		return unavailable
	}
	a.timers.version.Add(1)
	marker := filepath.Join(a.dir, timerUpdating)
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = f.Close()
		if err == nil {
			err = a.syncOwnerDirectory()
		}
	}
	if err != nil {
		// The filesystem may refuse the marker while the DB is still writable.
		// Attempt an independent durable reset. The in-memory fence stays shut.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = a.resetTimerClocks(ctx)
		return err
	}
	operationErr := fn()
	if operationErr != nil && (protective == nil || *protective) {
		// The callback has released its transaction. If storage accepts a reset,
		// recovery completes now rather than requiring a process restart.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err = a.resetTimerClocks(ctx); err != nil {
			return errors.Join(operationErr, err)
		}
	}
	if err = os.Remove(marker); err != nil {
		return err
	}
	if err = a.syncOwnerDirectory(); err != nil {
		return err
	}
	a.timers.version.Add(1)
	return operationErr
}

func (a *archive) resetTimerClocks(ctx context.Context) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM chat_timers; DELETE FROM chat_timer_peers"); err != nil {
		return err
	}
	var cutoff int64
	if err = tx.QueryRowContext(ctx, `INSERT INTO timer_recovery(id,cutoff) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET cutoff=MAX(cutoff,excluded.cutoff) RETURNING cutoff`, a.now().UnixMilli()).Scan(&cutoff); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	a.timers.cutoff.Store(cutoff)
	return nil
}

func (a *archive) restoreTimerClocks(ctx context.Context) error {
	marker := filepath.Join(a.dir, timerUpdating)
	if _, err := os.Stat(marker); err == nil {
		if err = a.resetTimerClocks(ctx); err != nil {
			return err
		}
		if err = os.Remove(marker); err != nil {
			return err
		}
		if err = a.syncOwnerDirectory(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var cutoff int64
	if err := a.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(cutoff),0) FROM timer_recovery").Scan(&cutoff); err != nil {
		return err
	}
	a.timers.cutoff.Store(cutoff)
	return nil
}

func pairingClockEvidence(blob *waHistorySync.HistorySync) (bearing, protective bool) {
	bearing = len(blob.GetPhoneNumberToLidMappings()) > 0
	for _, c := range blob.GetConversations() {
		if c == nil {
			continue
		}
		if !c.GetLocked() && !c.GetIsParentGroup() && (c.GetEphemeralExpiration() > 0 || c.GetAfterReadDuration() > 0) {
			return true, true
		}
		if c.EphemeralExpiration != nil || c.GetPnJID() != "" || c.GetLidJID() != "" {
			bearing = true
		}
	}
	return bearing, false
}
