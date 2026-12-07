package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"
)

const (
	historyAge   = 7 * 24 * time.Hour
	historyCount = 1000
	dedupAge     = 48 * time.Hour
	dedupCount   = 8192
)

type archive struct {
	timers timerFence
	dir    string
	db     *sql.DB
	secret []byte
	active atomic.Bool
	now    func() time.Time
}

func openArchive(ctx context.Context, dir string) (*archive, error) {
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "operations.db"), RawQuery: "_busy_timeout=5000&_secure_delete=on&_synchronous=FULL&_txlock=immediate"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	a := &archive{db: db, dir: dir, now: time.Now}
	if err = a.init(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return a, nil
}
func (a *archive) init(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx, `
 CREATE TABLE IF NOT EXISTS owner_history(id TEXT PRIMARY KEY,kind TEXT NOT NULL,chat TEXT NOT NULL,peer TEXT NOT NULL,direct INTEGER NOT NULL,token TEXT NOT NULL,ts INTEGER NOT NULL,expires INTEGER NOT NULL,data BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS owner_history_by_chat ON owner_history(chat,kind);
CREATE INDEX IF NOT EXISTS owner_history_by_expiry ON owner_history(expires);
CREATE TABLE IF NOT EXISTS chat_timers(chat TEXT PRIMARY KEY, seconds INTEGER NOT NULL, changed INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS timer_recovery(id INTEGER PRIMARY KEY CHECK(id=1),cutoff INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS chat_timer_peers(chat TEXT PRIMARY KEY, peer TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS settings(id INTEGER PRIMARY KEY CHECK(id=1),secret BLOB NOT NULL,active INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS feed_actions(k TEXT PRIMARY KEY, intent TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS feed_actions_created ON feed_actions(created);
 CREATE TABLE IF NOT EXISTS messages(id TEXT PRIMARY KEY,thread TEXT NOT NULL,jid TEXT NOT NULL,label TEXT NOT NULL,sender TEXT NOT NULL,ts INTEGER NOT NULL,body TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS messages_time ON messages(ts,id);
 CREATE INDEX IF NOT EXISTS messages_thread ON messages(thread,ts,id);
 CREATE TABLE IF NOT EXISTS sends(key TEXT PRIMARY KEY, fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS sends_time ON sends(created);`)
	if err != nil {
		return err
	}
	key := make([]byte, 32)
	rand.Read(key)
	if _, err = a.db.ExecContext(ctx, "INSERT OR IGNORE INTO settings VALUES(1,?,0)", key); err != nil {
		return err
	}
	var active bool
	if err = a.db.QueryRowContext(ctx, "SELECT secret,active FROM settings WHERE id=1").Scan(&a.secret, &active); err != nil {
		return err
	}
	if len(a.secret) != 32 {
		return errors.New("invalid private operation state")
	}
	if err := a.restoreTimerClocks(ctx); err != nil {
		return err
	}
	a.active.Store(active)
	if err := a.initReceipts(ctx); err != nil {
		return err
	}
	return a.prune(ctx)
}
func (a *archive) prune(ctx context.Context) error {
	now := a.now()
	if _, err := a.db.ExecContext(ctx, "DELETE FROM owner_history WHERE expires<=?", now.UnixMilli()); err != nil {
		return err
	}
	if _, err := a.db.ExecContext(ctx, "DELETE FROM feed_actions WHERE created<?", now.Add(-dedupAge).Unix()); err != nil {
		return err
	}
	if _, err := a.db.ExecContext(ctx, "DELETE FROM receipt_windows WHERE expires<=?", now.UnixMilli()); err != nil {
		return err
	}
	if _, err := a.db.ExecContext(ctx, "DELETE FROM receipt_watches WHERE expires<=?", now.UnixMilli()); err != nil {
		return err
	}
	if _, err := a.db.ExecContext(ctx, "DELETE FROM messages WHERE ts < ?", now.Add(-historyAge).UnixMilli()); err != nil {
		return err
	}
	_, err := a.db.ExecContext(ctx, "DELETE FROM sends WHERE created < ?", now.Add(-dedupAge).Unix())
	return err
}
func (a *archive) maintain(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = a.prune(ctx)
		}
	}
}
func (a *archive) activate(ctx context.Context) error {
	if a.active.Load() {
		return nil
	}
	if _, err := a.db.ExecContext(ctx, "UPDATE settings SET active=1 WHERE id=1"); err != nil {
		return err
	}
	a.active.Store(true)
	return nil
}

// Length-framed HMACs keep provider identifiers out of results and prevent
// ambiguous concatenation when users choose grant IDs, queries or send keys.
func (a *archive) mac(parts ...string) string {
	h := hmac.New(sha256.New, a.secret)
	for _, p := range parts {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
func bounded(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	end := limit
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
func (a *archive) threadID(jid string) string      { return a.mac("thread", jid) }
func (a *archive) messageID(jid, id string) string { return a.mac("message", jid, id) }
func (a *archive) put(ctx context.Context, jid, id, label, sender, text string, at time.Time, outgoing bool) error {
	if !a.active.Load() || text == "" || id == "" || jid == "" {
		return nil
	}
	now := a.now()
	if at.Before(now.Add(-historyAge)) || at.After(now.Add(time.Minute)) {
		return nil
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO messages(id,thread,jid,label,sender,ts,body,outgoing) VALUES(?,?,?,?,?,?,?,?)", a.messageID(jid, id), a.threadID(jid), jid, bounded(label, 192), bounded(sender, 192), at.UnixMilli(), bounded(text, 16384), outgoing)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM messages WHERE id IN (SELECT id FROM messages ORDER BY ts DESC,id DESC LIMIT -1 OFFSET ?)", historyCount)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type position struct {
	TS int64
	ID string
}

func (a *archive) cursor(scope string, p position) string {
	raw, _ := json.Marshal(p)
	v := base64.RawURLEncoding.EncodeToString(raw)
	return v + "." + a.mac("cursor", scope, v)
}
func (a *archive) position(scope, cursor string) (position, error) {
	var p position
	if cursor == "" {
		return p, nil
	}
	v, tag, ok := strings.Cut(cursor, ".")
	if !ok || !hmac.Equal([]byte(tag), []byte(a.mac("cursor", scope, v))) {
		return p, invalidCursor
	}
	raw, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || json.Unmarshal(raw, &p) != nil {
		return p, invalidCursor
	}
	return p, nil
}
func (a *archive) scope(grant, op string, in opInput) string {
	return a.mac("scope", grant, op, in.Query, in.Conversation)
}

// Read native keys only. Targeted metadata can use the nearest later key in
// this bounded, authorized index because WhatsApp pages before its anchor.
func (a *archive) indexedHistoryReferences(ctx context.Context, chat, alternate string, limit int) ([]types.MessageInfo, error) {
	if !a.active.Load() || chat == "" {
		return nil, nil
	}
	var hasKeys bool
	if err := a.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='action_message_keys')").Scan(&hasKeys); err != nil || !hasKeys {
		return nil, err
	}
	rows, err := a.db.QueryContext(ctx, `SELECT m.jid,k.native,m.ts,m.outgoing FROM messages AS m
		JOIN action_message_keys AS k ON k.message=m.id WHERE m.thread IN (?,?) AND m.ts>=?
		ORDER BY m.ts,m.id LIMIT ?`, chat, alternate, a.now().Add(-historyAge).UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []types.MessageInfo
	for rows.Next() {
		var address, native string
		var ms int64
		var fromMe bool
		if err := rows.Scan(&address, &native, &ms, &fromMe); err != nil {
			return nil, err
		}
		j, err := types.ParseJID(address)
		if err != nil || j.IsEmpty() || (!directJID(j) && j.Server != types.GroupServer) || native == "" {
			continue
		}
		refs = append(refs, types.MessageInfo{ID: native, Timestamp: time.UnixMilli(ms), MessageSource: types.MessageSource{Chat: j, IsFromMe: fromMe, IsGroup: j.Server == types.GroupServer}})
	}
	return refs, rows.Err()
}

func (a *archive) target(ctx context.Context, id, self string) (string, error) {
	if self != "" && id == a.threadID(self) {
		return self, nil
	}
	var jid string
	err := a.db.QueryRowContext(ctx, "SELECT jid FROM messages WHERE thread=? AND ts>=? LIMIT 1", id, a.now().Add(-historyAge).UnixMilli()).Scan(&jid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", missing
	}
	return jid, err
}
func (a *archive) read(ctx context.Context, self, grant, op string, in opInput) (any, error) {
	scope := a.scope(grant, op, in)
	p, err := a.position(scope, in.Cursor)
	if err != nil {
		return nil, err
	}
	if op == "read_thread" && in.directoryJID == "" {
		if _, err := a.target(ctx, in.Conversation, self); err != nil {
			return nil, err
		}
	}
	if err := a.activate(ctx); err != nil {
		return nil, err
	}
	if op == "list_threads" {
		return a.threads(ctx, self, scope, p, in.Limit)
	}
	q := "SELECT id,thread,sender,ts,body FROM messages WHERE ts>=?"
	args := []any{a.now().Add(-historyAge).UnixMilli()}
	if op == "read_thread" {
		q += " AND thread IN (?,?)"
		args = append(args, in.Conversation, in.directoryAltID)
		if p.ID != "" {
			q += " AND (ts,id)>(?,?)"
			args = append(args, p.TS, p.ID)
		}
		q += " ORDER BY ts ASC,id ASC"
	} else {
		q += " AND instr(lower(body),lower(?))>0"
		args = append(args, in.Query)
		if p.ID != "" {
			q += " AND (ts,id)<(?,?)"
			args = append(args, p.TS, p.ID)
		}
		q += " ORDER BY ts DESC,id DESC"
	}
	rows, err := a.db.QueryContext(ctx, q+" LIMIT ?", append(args, in.Limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := messagePage{Messages: []message{}, Coverage: "partial"}
	for rows.Next() {
		if len(page.Messages) == in.Limit {
			page.Cursor = a.cursor(scope, p)
			break
		}
		var m message
		if err := rows.Scan(&m.ID, &m.Conversation, &m.Sender, &p.TS, &m.Text); err != nil {
			return nil, err
		}
		m.Timestamp = time.UnixMilli(p.TS).UTC().Format(time.RFC3339Nano)
		p.ID = m.ID
		page.Messages = append(page.Messages, m)
	}
	return page, rows.Err()
}

func (a *archive) threads(ctx context.Context, self, scope string, p position, limit int) (threadPage, error) {
	page := threadPage{Threads: []thread{}, Coverage: "partial"}
	selfID := a.threadID(self)
	if p.ID == "" && self != "" {
		page.Threads = append(page.Threads, thread{ID: selfID, Label: "Message yourself"})
	}
	// The sentinel "!" sorts before base64url IDs, so a page containing only
	// the self thread continues at the first conversation.
	if len(page.Threads) > 0 {
		p.ID = "!"
	}
	rows, err := a.db.QueryContext(ctx, `SELECT thread,MAX(label),MAX(jid) FROM messages
 WHERE ts>=? AND thread<>? AND thread>? GROUP BY thread ORDER BY thread LIMIT ?`, a.now().Add(-historyAge).UnixMilli(), selfID, p.ID, limit+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Threads) == limit {
			page.Cursor = a.cursor(scope, p)
			break
		}
		var t thread
		if err := rows.Scan(&t.ID, &t.Label, &t.jid); err != nil {
			return page, err
		}
		if t.Label == "" {
			t.Label = "Chat " + t.ID[:6]
			if strings.HasSuffix(t.jid, "@"+types.GroupServer) {
				t.Label = "Group " + t.ID[:6]
			}
		}
		page.Threads = append(page.Threads, t)
		p.ID = t.ID
	}
	return page, rows.Err()
}

type dispatchText func(context.Context, string, string) (string, error)

func (a *archive) send(ctx context.Context, self, grant string, in opInput, ready bool, dispatch dispatchText, mayIndex ...func() bool) (any, error) {
	key := a.mac("send", grant, in.Key)
	fp := a.mac("send-input", in.Conversation, in.Text)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := a.now()
	if _, err = tx.ExecContext(ctx, "DELETE FROM sends WHERE created<?", now.Add(-dedupAge).Unix()); err != nil {
		return nil, err
	}
	var stored, result string
	err = tx.QueryRowContext(ctx, "SELECT fingerprint,result FROM sends WHERE key=?", key).Scan(&stored, &result)
	if err == nil {
		if !hmac.Equal([]byte(fp), []byte(stored)) {
			return nil, conflicting
		}
		if result == "" {
			return nil, uncertain
		}
		return sent{"accepted", result}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if in.directoryExpired {
		return nil, missing
	}
	if !ready {
		return nil, accountOffline
	}
	// Resolve only this connection's opaque handle. Verify before reserving
	// the send key so rejected or offline requests never imply a dispatch.
	jid := self
	if in.directoryJID != "" {
		jid = in.directoryJID
	} else if self == "" || in.Conversation != a.threadID(self) {
		err = tx.QueryRowContext(ctx, "SELECT jid FROM messages WHERE thread=? AND ts>=? LIMIT 1", in.Conversation, now.Add(-historyAge).UnixMilli()).Scan(&jid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, missing
		}
		if err != nil {
			return nil, err
		}
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM sends").Scan(&count); err != nil {
		return nil, err
	}
	if count >= dedupCount {
		return nil, unavailable
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO sends(key,fingerprint,result,created) VALUES(?,?,'',?)", key, fp, now.Unix()); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	// A crash, disconnect or timeout past this point leaves the marker in place.
	// Persist acknowledgments even if the caller cancelled its HTTP request.
	dispatchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	id, err := dispatch(dispatchCtx, jid, in.Text)
	var pre *feedPreflight
	if errors.As(err, &pre) {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, e := a.db.ExecContext(cleanup, "DELETE FROM sends WHERE key=? AND result=''", key); e != nil {
			return nil, uncertain
		}
		return nil, pre.err
	}
	if err != nil || id == "" {
		return nil, uncertain
	}
	opaque := a.messageID(jid, id)
	saveCtx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	if _, err = a.db.ExecContext(saveCtx, "UPDATE sends SET result=?,receipt_thread=?,receipt_audience=? WHERE key=?", opaque, a.threadID(jid), receiptAudience(jid), key); err != nil {
		return nil, uncertain
	}
	// Messages sent from this linked device need not arrive as incoming events.
	// Make acknowledged outbound text visible only in an already active index.
	if len(mayIndex) == 0 || mayIndex[0]() {
		_ = a.put(saveCtx, jid, id, "", "You", in.Text, now, true)
	}
	return sent{"accepted", opaque}, nil
}

// threadLabel returns the newest real name the recent index holds for a chat,
// or "" when the index is inactive or has none.
func (a *archive) threadLabel(ctx context.Context, thread string) string {
	if !a.active.Load() || thread == "" {
		return ""
	}
	short := thread[:min(6, len(thread))]
	var label string
	if err := a.db.QueryRowContext(ctx, `SELECT label FROM messages WHERE thread=? AND ts>=? AND label NOT IN ('',?,?)
 ORDER BY ts DESC,id DESC LIMIT 1`, thread, a.now().Add(-historyAge).UnixMilli(), "Chat "+short, "Group "+short).Scan(&label); err != nil {
		return ""
	}
	return label
}

// placeholderLabel reports whether label is the stored stand-in for a chat
// with no known name.
func placeholderLabel(label, thread string) bool {
	short := thread[:min(6, len(thread))]
	return label == "" || label == "Chat "+short || label == "Group "+short
}
