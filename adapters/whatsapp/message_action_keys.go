package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Native WhatsApp keys allow an authorized action to address the very same
// recent text returned by search. The join and trigger enforce its existing
// visibility, retention and eviction, independent of the actions watch.
func (a *archive) initActionKeys(ctx context.Context) error {
	_, err := a.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS action_message_keys(message TEXT PRIMARY KEY,native TEXT NOT NULL,sender TEXT NOT NULL);
CREATE TRIGGER IF NOT EXISTS delete_action_message_key AFTER DELETE ON messages BEGIN DELETE FROM action_message_keys WHERE message=OLD.id; END`)
	return err
}
func (d *whatsappDevice) rememberIndexedAction(ctx context.Context, e *events.Message) {
	if e == nil || e.Info.ID == "" || len(e.Info.ID) > 512 || !d.archive.active.Load() {
		return
	}
	j := d.chatJID(e.Info.Chat)
	if !directJID(j) && j.Server != types.GroupServer {
		return
	}
	sender := ""
	if j.Server == types.GroupServer && !e.Info.IsFromMe {
		who := e.Info.Sender.ToNonAD()
		if !directJID(who) {
			return
		}
		sender = who.String()
	}
	a := d.archive
	if err := a.initActionKeys(ctx); err != nil {
		return
	}
	id := a.messageID(j.String(), e.Info.ID)
	_, _ = a.db.ExecContext(ctx, `INSERT OR IGNORE INTO action_message_keys(message,native,sender)
SELECT id,?,? FROM messages WHERE id=? AND thread=? AND ts>=?`, e.Info.ID, sender, id, a.threadID(j.String()), a.now().Add(-historyAge).UnixMilli())
}
func (d *whatsappDevice) indexedActionRecord(ctx context.Context, chat, id string) (*actionRecord, error) {
	a := d.archive
	if !a.active.Load() {
		return nil, missing
	}
	if err := a.initActionKeys(ctx); err != nil {
		return nil, err
	}
	var addr, native, sender, body string
	var at int64
	var outgoing bool
	err := a.db.QueryRowContext(ctx, `SELECT m.jid,k.native,k.sender,m.body,m.ts,m.outgoing FROM messages m JOIN action_message_keys k ON k.message=m.id WHERE m.id=? AND m.ts>=?`, id, a.now().Add(-historyAge).UnixMilli()).Scan(&addr, &native, &sender, &body, &at, &outgoing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	j, err := types.ParseJID(addr)
	if err != nil || !directJID(j) && j.Server != types.GroupServer {
		return nil, missing
	}
	if a.threadID(addr) != chat {
		if !directJID(j) || d.directory == nil {
			return nil, missing
		}
		peer, err := d.verifiedAlternate(ctx, j)
		if err != nil {
			return nil, unavailable
		}
		if peer.jid.IsEmpty() || a.threadID(d.chatJID(peer.jid).String()) != chat {
			return nil, missing
		}
	}
	author := j
	if outgoing {
		me := d.self.Load()
		if me == nil {
			return nil, unavailable
		}
		author = me.jid
	} else if j.Server == types.GroupServer {
		author, err = types.ParseJID(sender)
		if err != nil || !directJID(author) {
			return nil, missing
		}
	}
	ts := time.UnixMilli(at).UTC()
	return &actionRecord{info: types.MessageInfo{ID: native, Timestamp: ts, MessageSource: types.MessageSource{Chat: j, Sender: author, IsGroup: j.Server == types.GroupServer, IsFromMe: outgoing}}, summary: actionItem{ID: id, Kind: "text", Text: body, Outgoing: outgoing, Timestamp: ts.Format(time.RFC3339Nano), sentAt: ts}}, nil
}
