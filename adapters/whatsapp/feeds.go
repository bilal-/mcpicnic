package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	snapshotStatuses   = "whatsapp_fetch_status_snapshot"
	snapshotCalls      = "whatsapp_fetch_call_snapshot"
	publishMediaStatus = "whatsapp_publish_media_status"
	feedStatuses       = "whatsapp_list_statuses"
	feedMedia          = "whatsapp_download_status_media"
	publishStatus      = "whatsapp_publish_text_status"
	feedCalls          = "whatsapp_list_calls"
	rejectOffer        = "whatsapp_reject_call"
	feedTTL            = 10 * time.Minute
	feedLimit          = 100
)

type feedInput struct{ Item string }

func isFeedOperation(op string) bool {
	switch op {
	case snapshotStatuses, snapshotCalls, feedStatuses, feedMedia, publishStatus, publishMediaStatus, feedCalls, rejectOffer:
		return true
	}
	return false
}
func validateFeedInput(op string, in opInput) error {
	if (op == feedMedia || op == rejectOffer) && (in.Item == "" || len(in.Item) > 256) {
		return invalid
	}
	if (op == publishStatus || op == rejectOffer) && (strings.TrimSpace(in.Key) == "" || utf8.RuneCountInString(in.Key) > 128) {
		return invalid
	}
	if op == publishMediaStatus {
		if in.MediaType != "image" && in.MediaType != "video" && in.MediaType != "audio" {
			return invalid
		}
		in.Conversation = "status"
		return validateMessageAction("whatsapp_send_media", in)
	}
	if op == publishStatus && (strings.TrimSpace(in.Text) == "" || utf8.RuneCountInString(in.Text) > 700) {
		return invalid
	}
	return nil
}

type feedItem struct {
	ID      string     `json:"id"`
	Kind    string     `json:"kind"`
	Time    time.Time  `json:"timestamp"`
	Expires *time.Time `json:"expires_at,omitempty"`
	Author  string     `json:"author,omitempty"`
	Text    string     `json:"text,omitempty"`
	State   string     `json:"state,omitempty"`
	media   *waE2E.Message
	from    types.JID
	raw     string
}
type feedPage struct {
	Items             []feedItem `json:"items"`
	Coverage          string     `json:"coverage"`
	Snapshot          string     `json:"snapshot_state"`
	RequestStartedAt  *time.Time `json:"request_started_at,omitempty"`
	ResponseDeadline  *time.Time `json:"response_deadline,omitempty"`
	ObservationEndsAt time.Time  `json:"observation_ends_at"`
}
type feedScope struct{ grant, op string }
type feedSession struct {
	historyToken *byte // Allocated only by an explicit account snapshot request.
	opened       map[string]time.Time
	until        time.Time
	started      time.Time
	attempt      time.Time
	state        string
	items        map[string]feedItem
	removed      map[string]bool
}
type deviceFeed struct {
	bundles  map[string]*statusBundle
	mu       sync.Mutex
	sessions map[feedScope]*feedSession
	timer    *time.Timer
}

func (f *deviceFeed) clear() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.timer != nil {
		f.timer.Stop()
	}
	clear(f.sessions)
	clear(f.bundles)
}
func (f *deviceFeed) cleanup(now time.Time) {
	for id, b := range f.bundles {
		if !now.Before(b.expires) {
			delete(f.bundles, id)
		}
	}
	for k, s := range f.sessions {
		if !now.Before(s.until) {
			delete(f.sessions, k)
			continue
		}
		for id, item := range s.items {
			if item.Expires != nil && !now.Before(*item.Expires) {
				delete(s.items, id)
			}
		}
	}
}
func (f *deviceFeed) schedule(clock func() time.Time) {
	if f.timer != nil {
		f.timer.Stop()
	}
	var first time.Time
	for _, b := range f.bundles {
		if first.IsZero() || b.expires.Before(first) {
			first = b.expires
		}
	}
	for _, s := range f.sessions {
		if first.IsZero() || s.until.Before(first) {
			first = s.until
		}
		for _, item := range s.items {
			if item.Expires != nil && item.Expires.Before(first) {
				first = *item.Expires
			}
		}
	}
	if first.IsZero() {
		return
	}
	f.timer = time.AfterFunc(first.Sub(clock()), func() { f.mu.Lock(); defer f.mu.Unlock(); f.cleanup(clock()); f.schedule(clock) })
}
func (s *feedSession) put(item feedItem) {
	if s.removed[item.ID] {
		return
	}
	if current, ok := s.items[item.ID]; ok && (current.Time.After(item.Time) || current.State != "" && current.State != "ringing" && item.State == "ringing") {
		return
	}
	if _, ok := s.items[item.ID]; !ok && len(s.items) >= feedLimit {
		var oldest feedItem
		for _, row := range s.items {
			if oldest.ID == "" || row.Time.Before(oldest.Time) {
				oldest = row
			}
		}
		if item.Time.Before(oldest.Time) {
			return
		}
		delete(s.items, oldest.ID)
	}
	s.items[item.ID] = item
}
func (d *whatsappDevice) feedID(grant, op, actor, raw string) string {
	return d.archive.mac("feed", grant, op, actor, raw)
}
func (d *whatsappDevice) statusRow(grant string, e *events.Message) (feedItem, bool) {
	if e == nil || e.Message == nil || e.Info.Chat.ToNonAD() != types.StatusBroadcastJID || !directJID(e.Info.Sender.ToNonAD()) || e.Info.ID == "" || e.IsEphemeral || e.IsViewOnce || e.IsViewOnceV2 || e.IsViewOnceV2Extension || e.IsEdit || e.IsSpoiler || e.IsBotInvoke || e.Info.Edit != types.EditAttributeEmpty || e.Message.GetProtocolMessage() != nil {
		return feedItem{}, false
	}
	ts := e.Info.Timestamp.UTC()
	now := d.archive.now()
	expiry := ts.Add(24 * time.Hour)
	if !expiry.After(now) || ts.After(now.Add(time.Minute)) {
		return feedItem{}, false
	}
	src := e.Message
	actor := e.Info.Sender.ToNonAD()
	if e.Info.IsFromMe {
		if identity := d.self.Load(); identity != nil {
			actor = identity.jid
		}
	}
	item := feedItem{ID: d.feedID(grant, feedStatuses, actor.String(), e.Info.ID), Time: ts, Expires: &expiry, Author: bounded(cmp.Or(e.Info.PushName, e.Info.Sender.ToNonAD().String()), 192)}
	if e.Info.IsFromMe {
		item.Author = "You"
	}
	switch {
	case src.GetConversation() != "":
		item.Kind = "text"
		item.Text = src.GetConversation()
	case src.GetExtendedTextMessage() != nil:
		item.Kind = "text"
		item.Text = src.GetExtendedTextMessage().GetText()
	case src.GetImageMessage() != nil:
		item.Kind = "image"
		item.Text = src.GetImageMessage().GetCaption()
	case src.GetVideoMessage() != nil:
		item.Kind = "video"
		item.Text = src.GetVideoMessage().GetCaption()
	case src.GetAudioMessage() != nil:
		item.Kind = "audio"
	default:
		return feedItem{}, false
	}
	item.Text = bounded(item.Text, 8192)
	if item.Kind != "text" && proto.Size(src) <= 256*1024 {
		if media, ok := attachmentFrom(src); ok {
			item.media = media.message
		}
	}
	return item, true
}
func (d *whatsappDevice) observeFeed(event any) {
	switch event.(type) {
	case *events.Disconnected, *events.LoggedOut, *events.Blocklist, *events.PrivacySettings:
		d.feed.clear()
		return
	}
	if e, ok := event.(*events.Message); ok && d.offerStatusBundle(e) {
		return
	}
	f := &d.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := event.(*events.Message); ok && e.Message != nil && e.Info.Chat.ToNonAD() == types.StatusBroadcastJID {
		if p := e.Message.GetProtocolMessage(); p != nil && p.GetType() == waE2E.ProtocolMessage_REVOKE {
			clear(f.bundles)
		}
	}
	if len(f.sessions) == 0 {
		return
	}
	now := d.archive.now()
	f.cleanup(now)
	defer f.schedule(d.archive.now)
	for k, s := range f.sessions {
		if k.op == feedStatuses {
			e, ok := event.(*events.Message)
			if !ok || e.Message == nil || e.Info.Chat.ToNonAD() != types.StatusBroadcastJID {
				continue
			}
			if revoke := e.Message.GetProtocolMessage(); revoke != nil && revoke.GetType() == waE2E.ProtocolMessage_REVOKE {
				key := revoke.GetKey()
				if key.GetID() == "" {
					continue
				}
				actor := e.Info.Sender.ToNonAD()
				if e.Info.IsFromMe {
					if identity := d.self.Load(); identity != nil {
						actor = identity.jid
					}
				}
				id := d.feedID(k.grant, k.op, actor.String(), key.GetID())
				delete(s.items, id)
				// Discard this session on too many revoked references instead of reintroducing deleted items.
				if len(s.removed) >= feedLimit {
					delete(f.sessions, k)
				} else {
					s.removed[id] = true
				}
			} else if row, ok := d.statusRow(k.grant, e); ok {
				s.put(row)
			}
		} else {
			if e, ok := event.(*events.AppState); ok {
				if e.SyncActionValue == nil {
					continue
				}
				if e.GetDeleteIndividualCallLog() != nil {
					// A deletion may lack a unique call ID. Invalidate this temporary
					// view so an in-flight old snapshot cannot restore the entry.
					delete(f.sessions, k)
				} else if row, ok := d.callLogRow(k, e.GetCallLogAction().GetCallLogRecord(), now); ok && (!row.Time.Before(s.started) || s.historyToken != nil) {
					s.put(row)
				}
				continue
			}
			var meta types.BasicCallMeta
			state := ""
			switch e := event.(type) {
			case *events.CallOffer:
				meta = e.BasicCallMeta
				state = "ringing"
			case *events.CallOfferNotice:
				meta = e.BasicCallMeta
				state = "ringing"
			case *events.CallAccept:
				meta = e.BasicCallMeta
				state = "accepted"
			case *events.CallReject:
				meta = e.BasicCallMeta
				state = "rejected"
			case *events.CallTerminate:
				meta = e.BasicCallMeta
				state = "ended"
			default:
				continue
			}
			if meta.CallID == "" || meta.From.IsEmpty() || meta.Timestamp.IsZero() {
				continue
			}
			caller := meta.CallCreator.ToNonAD()
			if caller.IsEmpty() {
				caller = meta.From.ToNonAD()
			}
			id := d.feedID(k.grant, k.op, "", meta.CallID)
			s.put(feedItem{ID: id, Kind: "call", State: state, Time: meta.Timestamp.UTC(), Author: bounded(caller.String(), 192), from: caller, raw: meta.CallID})
		}
	}
}
func (d *whatsappDevice) ingestFeedSnapshot(k feedScope, s *feedSession, snapshot *waHistorySync.HistorySync, offered ...*statusBundle) {
	if snapshot == nil {
		return
	}
	f := &d.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanup(d.archive.now())
	if f.sessions[k] != s || (len(offered) > 0 && f.bundles[offered[0].id] != offered[0]) {
		return
	}
	s.state = "received"
	if k.op == feedStatuses {
		for _, msg := range snapshot.GetStatusV3Messages() {
			if msg == nil || msg.GetKey().GetRemoteJID() != types.StatusBroadcastJID.String() {
				continue
			}
			e, err := d.client.ParseWebMessage(types.StatusBroadcastJID, msg)
			if err != nil {
				continue
			}
			if row, ok := d.statusRow(k.grant, e); ok {
				s.put(row)
			}
		}
	} else {
		now := d.archive.now()
		for _, call := range snapshot.GetCallLogRecords() {
			if row, ok := d.callLogRow(k, call, now); ok {
				s.put(row)
			}
		}
	}
	f.schedule(d.archive.now)
}
func (d *whatsappDevice) callLogRow(k feedScope, call *waSyncAction.CallLogRecord, now time.Time) (feedItem, bool) {
	if call.GetCallID() == "" || len(call.GetCallID()) > 512 || call.GetStartTime() <= 0 {
		return feedItem{}, false
	}
	ts := time.Unix(call.GetStartTime(), 0).UTC()
	if call.GetStartTime() > 100000000000 {
		ts = time.UnixMilli(call.GetStartTime()).UTC()
	}
	if ts.After(now.Add(time.Minute)) {
		return feedItem{}, false
	}
	state := "unknown"
	if call.CallResult != nil {
		state = strings.ToLower(call.GetCallResult().String())
	}
	kind := "audio"
	if call.GetIsVideo() {
		kind = "video"
	}
	actor := call.GetCallCreatorJID()
	if j, err := types.ParseJID(actor); err == nil && !j.IsEmpty() {
		actor = j.ToNonAD().String()
	}
	return feedItem{ID: d.feedID(k.grant, k.op, actor, call.GetCallID()), Kind: kind, Time: ts, Author: bounded(actor, 192), State: state}, true
}

func (d *whatsappDevice) readFeed(ctx context.Context, k feedScope, fetchSnapshot bool) (feedPage, error) {
	f := &d.feed
	now := d.archive.now()
	f.mu.Lock()
	f.cleanup(now)
	if f.sessions == nil {
		f.sessions = make(map[feedScope]*feedSession)
	}
	s := f.sessions[k]
	if s == nil {
		if len(f.sessions) >= 32 {
			f.mu.Unlock()
			return feedPage{}, unavailable
		}
		s = &feedSession{started: now, until: now.Add(feedTTL), state: "not_requested", items: make(map[string]feedItem), removed: make(map[string]bool)}
		f.sessions[k] = s
	}
	if fetchSnapshot && s.historyToken == nil {
		s.historyToken = new(byte)
	}
	request := fetchSnapshot && s.attempt.IsZero() && s.state != "received"
	if request {
		s.attempt = now
		s.state = "requested"
	}
	f.schedule(d.archive.now)
	f.mu.Unlock()
	if k.op == feedStatuses {
		d.readOfferedStatus(ctx, k, s)
		f.mu.Lock()
		request = request && f.sessions[k] == s && s.state != "received"
		f.mu.Unlock()
	}
	if request {
		packet := recentHistoryRequest()
		options := packet.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetRecentConversationsOnDemandRequest()
		options.ConversationCount = proto.Uint32(1)
		options.MessagesPerConversation = proto.Uint32(1)
		onFailure := func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.sessions[k] == s && s.attempt.Equal(now) && s.state == "requested" {
				s.state = "failed"
			}
		}
		err := d.requestHistorySnapshot(ctx, k.grant, k.op, packet, waE2E.HistorySyncType_RECENT_CONVERSATIONS_ON_DEMAND, func(h *waHistorySync.HistorySync) { d.ingestFeedSnapshot(k, s, h) }, onFailure)
		if err != nil {
			onFailure()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanup(d.archive.now())
	if f.sessions[k] != s {
		return feedPage{}, unavailable
	}
	out := feedPage{Coverage: "partial", Snapshot: s.state, Items: []feedItem{}, ObservationEndsAt: s.until.UTC()}
	if !s.attempt.IsZero() {
		started := s.attempt.UTC()
		deadline := started.Add(historyResponseWindow)
		if deadline.After(s.until) {
			deadline = s.until.UTC()
		}
		out.RequestStartedAt, out.ResponseDeadline = &started, &deadline
		if s.state == "requested" && !d.archive.now().Before(deadline) {
			s.state = "timed_out"
			out.Snapshot = s.state
		}
	}
	for _, item := range s.items {
		out.Items = append(out.Items, item)
	}
	slices.SortFunc(out.Items, func(a, b feedItem) int { return cmp.Or(b.Time.Compare(a.Time), strings.Compare(a.ID, b.ID)) })
	return out, nil
}
func (d *whatsappDevice) lookupFeed(k feedScope, id string) (feedItem, bool) {
	d.feed.mu.Lock()
	defer d.feed.mu.Unlock()
	d.feed.cleanup(d.archive.now())
	s := d.feed.sessions[k]
	if s == nil {
		return feedItem{}, false
	}
	item, ok := s.items[id]
	return item, ok
}

// Keep only keyed intent fingerprints and acknowledgments across retries and restarts.
func (d *whatsappDevice) feedMutation(ctx context.Context, grant, op string, in opInput, dispatch func() (string, error)) (sent, error) {
	a := d.archive
	if strings.TrimSpace(in.Key) == "" || utf8.RuneCountInString(in.Key) > 128 {
		return sent{}, invalid
	}
	key := a.mac("feed-intent-key", grant, in.Key)
	intent := a.mac("feed-intent", op, in.Item, in.Text, in.MediaType, in.MIME, in.Caption, in.Data)
	now := a.now()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return sent{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM feed_actions WHERE created<?", now.Add(-dedupAge).Unix()); err != nil {
		return sent{}, err
	}
	var fingerprint, result string
	err = tx.QueryRowContext(ctx, "SELECT intent,result FROM feed_actions WHERE k=?", key).Scan(&fingerprint, &result)
	if err == nil {
		if fingerprint != intent {
			return sent{}, conflicting
		}
		if result == "" {
			return sent{}, uncertain
		}
		return sent{"accepted", result}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return sent{}, err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM feed_actions").Scan(&count); err != nil {
		return sent{}, err
	}
	if count >= dedupCount {
		return sent{}, unavailable
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO feed_actions VALUES(?,?, '',?)", key, intent, now.Unix()); err != nil {
		return sent{}, err
	}
	if err = tx.Commit(); err != nil {
		return sent{}, err
	}
	result, err = dispatch()
	var preflight *feedPreflight
	if errors.As(err, &preflight) {
		save, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, e := a.db.ExecContext(save, "DELETE FROM feed_actions WHERE k=? AND intent=? AND result=''", key, intent); e != nil {
			return sent{}, uncertain
		}
		return sent{}, preflight.err
	}
	if err != nil || result == "" {
		return sent{}, uncertain
	}
	save, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err = a.db.ExecContext(save, "UPDATE feed_actions SET result=? WHERE k=?", result, key); err != nil {
		return sent{}, uncertain
	}
	return sent{"accepted", result}, nil
}

type feedPreflight struct{ err error }

func (e *feedPreflight) Error() string { return e.err.Error() }

type feedProvider interface {
	actionUploader
	actionMediaDownloader
	SendMessage(context.Context, types.JID, *waE2E.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	RejectCall(context.Context, types.JID, string) error
}

func (d *whatsappDevice) executeFeed(ctx context.Context, grant, op string, in opInput) (any, error) {
	if grant == "" {
		return nil, denied
	}
	identity := d.self.Load()
	if d.client == nil || identity == nil || identity.jid.IsEmpty() || d.Status() != "ready" {
		return nil, accountOffline
	}
	return d.executeReadyFeed(ctx, grant, op, in, identity.jid, d.client)
}

func (d *whatsappDevice) executeReadyFeed(ctx context.Context, grant, op string, in opInput, self types.JID, peer feedProvider) (any, error) {
	switch op {
	case feedStatuses, feedCalls:
		return d.readFeed(ctx, feedScope{grant, op}, false)
	case snapshotCalls:
		return d.readFeed(ctx, feedScope{grant, feedCalls}, true)
	case snapshotStatuses:
		return d.readFeed(ctx, feedScope{grant, feedStatuses}, true)
	case feedMedia:
		k := feedScope{grant, feedStatuses}
		item, ok := d.lookupFeed(k, in.Item)
		if ok && item.Kind == "text" {
			return nil, wrongKind
		}
		if !ok || item.media == nil {
			return nil, missing
		}
		timed, cancel := mediaContext(ctx, in)
		result, err := downloadActionMediaTo(timed, peer, item.media)
		cancel()
		if err != nil {
			return nil, err
		}
		if _, ok = d.lookupFeed(k, in.Item); !ok {
			return nil, missing
		}
		return result, nil
	case publishMediaStatus:
		return d.feedMutation(ctx, grant, op, in, func() (string, error) {
			payload, err := uploadActionMedia(ctx, peer, in)
			if err != nil {
				return "", &feedPreflight{unavailable}
			}
			reply, err := peer.SendMessage(ctx, types.StatusBroadcastJID, payload)
			return d.feedID(grant, feedStatuses, self.String(), reply.ID), err
		})
	case publishStatus:
		return d.feedMutation(ctx, grant, op, in, func() (string, error) {
			response, err := peer.SendMessage(ctx, types.StatusBroadcastJID, &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(in.Text)}})
			return d.feedID(grant, feedStatuses, self.String(), response.ID), err
		})
	case rejectOffer:
		return d.feedMutation(ctx, grant, op, in, func() (string, error) {
			item, ok := d.lookupFeed(feedScope{grant, feedCalls}, in.Item)
			if !ok || item.State != "ringing" || item.raw == "" || d.archive.now().Sub(item.Time) > time.Minute {
				return "", &feedPreflight{missing}
			}
			if err := peer.RejectCall(ctx, item.from, item.raw); err != nil {
				return "", err
			}
			d.feed.mu.Lock()
			if session := d.feed.sessions[feedScope{grant, feedCalls}]; session != nil {
				if current, ok := session.items[in.Item]; ok && current.State == "ringing" {
					current.State = "rejected"
					session.items[in.Item] = current
				}
			}
			d.feed.mu.Unlock()
			return in.Item, nil
		})
	default:
		return nil, missing
	}
}
