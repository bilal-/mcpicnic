package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const ownerChatAge = 30 * 24 * time.Hour
const ownerHistoryLimit = 1000

// The key lives in the private account directory, separate from SQLite and its
// journal. Self-hosters must also protect that directory and its backups.
func (a *archive) ownerCipher(create bool) (cipher.AEAD, error) {
	path := filepath.Join(a.dir, "owner-history.key")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && create {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		// Never publish partial keys, including across a process crash.
		f, err := os.CreateTemp(a.dir, ".owner-history-key-")
		if err != nil {
			return nil, err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(key)
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if err = os.Rename(f.Name(), path); err != nil {
			return nil, err
		}
		// Commit the key name before SQLite can publish its first encrypted rows.
		dir, err := os.Open(a.dir)
		if err != nil {
			return nil, err
		}
		err = dir.Sync()
		_ = dir.Close()
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid owner history key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

type savedHistoryRow struct {
	Address       string `json:"address,omitempty"`
	Label         string `json:"label,omitempty"`
	Native        string `json:"native,omitempty"`
	SenderAddress string `json:"sender_address,omitempty"`
	Sender        string `json:"sender,omitempty"`
	FromMe        bool   `json:"from_me,omitempty"`
	Body          string `json:"text,omitempty"`
}

func sealHistory(box cipher.AEAD, id string, row savedHistoryRow) ([]byte, error) {
	clear, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, box.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return nil, err
	}
	return box.Seal(nonce, nonce, clear, []byte(id)), nil
}
func openHistoryRow(box cipher.AEAD, id string, b []byte) (savedHistoryRow, error) {
	var row savedHistoryRow
	if len(b) < box.NonceSize() {
		return row, errors.New("invalid encrypted history")
	}
	plain, err := box.Open(nil, b[:box.NonceSize()], b[box.NonceSize():], []byte(id))
	if err != nil {
		return row, err
	}
	err = json.Unmarshal(plain, &row)
	return row, err
}
func (d *whatsappDevice) ownerImportEnabled() bool {
	p := d.ownerHistoryPolicy.Load()
	return p != nil && p.Catalogue
}
func (d *whatsappDevice) purgeOwnerHistoryLocked(ctx context.Context) error {
	d.actions.mu.Lock()
	for scope, w := range d.actions.windows {
		if w.savedHeader {
			delete(d.actions.windows, scope)
		}
	}
	d.actions.mu.Unlock()
	_, err := d.archive.db.ExecContext(ctx, "DELETE FROM owner_history")
	// Destroy the private key even if deleting the ciphertext failed.
	rmErr := os.Remove(filepath.Join(d.archive.dir, "owner-history.key"))
	if errors.Is(rmErr, os.ErrNotExist) {
		rmErr = nil
	}
	return errors.Join(err, rmErr)
}
func (d *whatsappDevice) disableOwnerHistory(ctx context.Context) error {
	d.ownerHistoryMu.Lock()
	d.ownerHistoryPolicy.Store(nil)
	err := d.purgeOwnerHistoryLocked(ctx)
	d.ownerHistoryMu.Unlock()
	d.clearHistory()
	return err
}

// Caller reached this method through a current message+phone-history grant.
// Expiry is applied on every query independently of the maintenance interval.
func (d *whatsappDevice) ownerHistoryPage(ctx context.Context, includeText bool) ([]historicalChat, []historicalText, error) {
	d.ownerHistoryMu.Lock()
	defer d.ownerHistoryMu.Unlock()
	if !d.ownerImportEnabled() {
		return nil, nil, nil
	}
	box, err := d.archive.ownerCipher(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	now := d.archive.now()
	rows, err := d.archive.db.QueryContext(ctx, `SELECT h.id,h.kind,h.chat,h.peer,h.ts,h.data FROM owner_history h
 JOIN owner_history c ON c.id=h.chat AND c.kind='chat' AND c.expires>?
 WHERE h.expires>? AND (h.kind='chat' OR (? AND h.kind='text' AND h.ts>?))`, now.UnixMilli(), now.UnixMilli(), includeText && d.ownerHistoryPolicy.Load().TextDays > 0, now.Add(-time.Duration(d.ownerHistoryPolicy.Load().TextDays)*24*time.Hour).UnixMilli())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var chats []historicalChat
	var texts []historicalText
	for rows.Next() {
		var id, kind, chat, peer string
		var ts int64
		var data []byte
		if err = rows.Scan(&id, &kind, &chat, &peer, &ts, &data); err != nil {
			return nil, nil, err
		}
		row, err := openHistoryRow(box, id, data)
		if err != nil {
			return nil, nil, err
		}
		j, err := types.ParseJID(row.Address)
		if err != nil {
			return nil, nil, err
		}
		if kind == "chat" {
			chats = append(chats, historicalChat{thread: thread{ID: id, Label: row.Label}, jid: j, alternate: peer})
			continue
		}
		at := time.UnixMilli(ts).UTC()
		sender, _ := types.ParseJID(row.SenderAddress)
		m := message{ID: id, Conversation: chat, Sender: row.Sender, Timestamp: at.Format(time.RFC3339Nano), Text: row.Body}
		if row.Sender == "Participant" && !row.FromMe && directJID(sender) {
			m.unnamed = sender.ToNonAD()
		}
		texts = append(texts, historicalText{row: m, info: types.MessageInfo{ID: row.Native, Timestamp: at, MessageSource: types.MessageSource{Chat: j, Sender: sender, IsFromMe: row.FromMe, IsGroup: j.Server == types.GroupServer}}})
	}
	return chats, texts, rows.Err()
}

func (d *whatsappDevice) ownerHistoryAnchor(ctx context.Context, in opInput) (*types.MessageInfo, error) {
	d.ownerHistoryMu.Lock()
	defer d.ownerHistoryMu.Unlock()
	policy := d.ownerHistoryPolicy.Load()
	if policy == nil || !policy.Catalogue || in.Conversation == "" {
		return nil, nil
	}
	var id, native, peer string
	var data []byte
	var ts int64
	now := d.archive.now().UnixMilli()
	// The normal history page starts at the oldest stored reference. A
	// timestamp-constrained request can also use a still-retained text key.
	after := int64(0)
	allowText := false
	if !in.AnchorAfter.IsZero() {
		after = in.AnchorAfter.Truncate(time.Second).UnixMilli()
		allowText = policy.TextDays > 0
	}
	err := d.archive.db.QueryRowContext(ctx, `SELECT a.id,a.ts,a.data,c.id,c.peer FROM owner_history a JOIN owner_history c ON c.id=a.chat AND c.kind='chat' AND c.expires>?
        WHERE (a.kind='anchor' OR (? AND a.kind='text')) AND a.ts>? AND a.expires>? AND (c.chat IN (?,?) OR (c.peer!='' AND c.peer IN (?,?))) ORDER BY a.ts,a.id LIMIT 1`, now, allowText, after, now, in.Conversation, in.directoryAltID, in.Conversation, in.directoryAltID).Scan(&id, &ts, &data, &native, &peer)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if conflictingTargetPair(in.Conversation, in.directoryAltID, native, peer) {
		return nil, unavailable
	}
	box, err := d.archive.ownerCipher(false)
	if err != nil {
		return nil, err
	}
	row, err := openHistoryRow(box, id, data)
	if err != nil {
		return nil, err
	}
	j, err := types.ParseJID(row.Address)
	if err != nil {
		return nil, err
	}
	return &types.MessageInfo{ID: row.Native, Timestamp: time.UnixMilli(ts), MessageSource: types.MessageSource{Chat: j, IsGroup: j.Server == types.GroupServer, IsFromMe: row.FromMe}}, nil
}

func (a *archive) ownerNativeToken(j types.JID, native string) string {
	if directJID(j) {
		return a.mac("owner-direct-key", native)
	}
	return a.mac("owner-group-key", j.String(), native)
}
