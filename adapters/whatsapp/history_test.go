package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type fixtureHistoryPeer struct {
	remote func(whatsmeow.File) error
	ids    int
	last   *waE2E.Message
	err    error
}

func (p *fixtureHistoryPeer) GenerateMessageID() types.MessageID {
	p.ids++
	return fmt.Sprintf("peer-%d", p.ids)
}
func (p *fixtureHistoryPeer) SendMessage(_ context.Context, to types.JID, m *waE2E.Message, req ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	if len(req) != 1 || !req[0].Peer || req[0].ID == "" || to.User != "9999" {
		return whatsmeow.SendResponse{}, errors.New("invalid peer destination")
	}
	p.last = m
	return whatsmeow.SendResponse{ID: req[0].ID}, p.err
}
func (p *fixtureHistoryPeer) DownloadToFile(_ context.Context, _ whatsmeow.DownloadableMessage, file whatsmeow.File) error {
	if p.remote != nil {
		return p.remote(file)
	}
	return errors.New("unexpected remote download")
}
func historyFixture(t *testing.T) (*whatsappDevice, *fixtureHistoryPeer) {
	d, _ := directoryFixture(t)
	p := &fixtureHistoryPeer{}
	d.historical.peer = p
	t.Cleanup(d.clearHistory)
	return d, p
}
func historyCall(t *testing.T, d *whatsappDevice, grant, op string, in opInput) any {
	t.Helper()
	v, err := d.executeHistory(t.Context(), grant, op, in)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func historyWebMessage(jid, id, text string, at time.Time) *waHistorySync.HistorySyncMsg {
	return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: new(id), RemoteJID: new(jid), FromMe: new(false)},
		Message: &waE2E.Message{Conversation: new(text)}, MessageTimestamp: new(uint64(at.Unix()))}}
}
func historyNotification(t *testing.T, d *whatsappDevice, request, id string, data *waHistorySync.HistorySync) *events.Message {
	t.Helper()
	raw, err := proto.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err = w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	typ := waE2E.HistorySyncType(data.GetSyncType())
	n := &waE2E.HistorySyncNotification{SyncType: &typ, PeerDataRequestSessionID: new(request), InitialHistBootstrapInlinePayload: buf.Bytes()}
	self := d.self.Load().jid
	return &events.Message{Info: types.MessageInfo{ID: id, MessageSource: types.MessageSource{Chat: self, Sender: self, IsFromMe: true}}, Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_HISTORY_SYNC_NOTIFICATION.Enum(), HistorySyncNotification: n}}}
}
func TestHistoricalSearchAlreadyLinkedAndScoped(t *testing.T) {
	d, p := historyFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	q := opInput{Limit: 1, Query: "PICNIC"}
	first := historyCall(t, d, "one", "whatsapp_search_history", q).(historicalTexts)
	if first.State != "pending" || len(first.Messages) != 0 || d.archive.active.Load() {
		t.Fatal(first)
	}
	wire := p.last.GetProtocolMessage().GetPeerDataOperationRequestMessage()
	if wire.GetPeerDataOperationRequestType() != waE2E.PeerDataOperationRequestType_RECENT_CONVERSATIONS_ON_DEMAND_REQUEST || wire.GetRecentConversationsOnDemandRequest().GetConversationCount() != 50 {
		t.Fatal("wrong request")
	}
	group, direct := "333@g.us", "77777@s.whatsapp.net"
	at := now.Add(-35 * 24 * time.Hour)
	hidden := historyWebMessage(group, "hidden", "picnic private", at)
	hidden.Message.EphemeralDuration = new(uint32(86400))
	view := historyWebMessage(direct, "once", "", at)
	view.Message.Message = &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{Conversation: new("picnic private")}}}
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: &group, DisplayName: new("Picnic group"), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(group, "g", "picnic group decision", at), hidden}},
		{ID: &direct, DisplayName: new("Friend"), Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(direct, "d", "picnic direct decision", at.Add(time.Minute)), view}}}}
	e := historyNotification(t, d, "peer-1", "sync", snapshot)
	// No historical tool on the other grant, and uncorrelated or foreign-source responses cannot satisfy this one.
	uncorrelated := historyNotification(t, d, "stale", "ignore", snapshot)
	d.observeHistory(ctx, uncorrelated)
	e.Info.IsFromMe = false
	d.observeHistory(ctx, e)
	e.Info.IsFromMe = true
	if page := historyCall(t, d, "one", "whatsapp_search_history", q).(historicalTexts); page.State != "pending" || len(page.Messages) != 0 {
		t.Fatal("unrequested history ingested")
	}
	d.observeHistory(ctx, e)
	d.observeHistory(ctx, e)
	page := historyCall(t, d, "one", "whatsapp_search_history", q).(historicalTexts)
	if len(page.Messages) != 1 || page.Messages[0].Text != "picnic direct decision" || page.Coverage != "partial" || page.State != "received" || page.Cursor == "" {
		t.Fatal(page)
	}
	q.Cursor = page.Cursor
	next := historyCall(t, d, "one", "whatsapp_search_history", q).(historicalTexts)
	if len(next.Messages) != 1 || next.Messages[0].Text != "picnic group decision" {
		t.Fatal(next)
	}
	m := next.Messages[0]
	if _, ok := d.historyMessageReference("other", m.Conversation, m.ID); ok {
		t.Fatal("shared historical message info")
	}
	if _, ok := d.historyMessageText("one", "wrong", m.ID); ok {
		t.Fatal("shared historical text across chats")
	}
	if page := historyCall(t, d, "one", "whatsapp_list_history_chats", opInput{Limit: 25}).(historicalThreads); len(page.Threads) != 2 {
		t.Fatal(page)
	}
	before := historyCall(t, d, "one", "whatsapp_read_history", opInput{Limit: 25, Conversation: m.Conversation}).(historicalTexts)
	if len(before.Messages) != 1 || before.Messages[0] != m {
		t.Fatal(before)
	}
	if historyCall(t, d, "one", "whatsapp_request_older_history", opInput{Conversation: m.Conversation}).(historyState).State != "pending" {
		t.Fatal("expected older history request")
	}
	anchor := p.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if anchor.GetChatJID() != group || anchor.GetOldestMsgID() != "g" || anchor.GetOldestMsgTimestampMS() != at.Unix() {
		t.Fatal("wrong anchor")
	}
	snapshot.SyncType = waHistorySync.HistorySync_ON_DEMAND.Enum()
	snapshot.Conversations[0].Messages = []*waHistorySync.HistorySyncMsg{historyWebMessage(group, "older", "prior group text", at.Add(-time.Hour))}
	snapshot.Conversations[1].Messages = []*waHistorySync.HistorySyncMsg{historyWebMessage(direct, "other", "unrequested other chat", at.Add(-time.Hour))}
	d.observeHistory(ctx, historyNotification(t, d, "peer-2", "older-sync", snapshot))
	after := historyCall(t, d, "one", "whatsapp_read_history", opInput{Limit: 10, Conversation: m.Conversation}).(historicalTexts)
	if len(after.Messages) != 2 || after.State != "received" {
		t.Fatal(after)
	}
	if x := historyCall(t, d, "one", "whatsapp_search_history", opInput{Query: "unrequested", Limit: 5}).(historicalTexts); len(x.Messages) != 0 {
		t.Fatal(x)
	}
	if _, err := d.executeHistory(ctx, "other", "whatsapp_search_history", q); err != invalidCursor {
		t.Fatal("history cursor crossed grant", err)
	}
	var n int
	if err := d.archive.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&n); err != nil || n != 0 {
		t.Fatal("history leaked into live read grant", n, err)
	}
	d.observeHistory(ctx, &events.DeleteForMe{ChatJID: types.NewJID("333", types.GroupServer), MessageID: "g"})
	if _, ok := d.historyMessageText("one", m.Conversation, m.ID); ok {
		t.Fatal("deleted historical text retained")
	}
	now = now.Add(historyCacheLifetime + time.Second)
	if _, ok := d.historyChatJID("one", m.Conversation); ok {
		t.Fatal("expired history remained visible")
	}
}
func TestHistoricalSourceFailureAndNoncorrelation(t *testing.T) {
	d, p := historyFixture(t)
	at := time.Now()
	d.archive.now = func() time.Time { return at }
	ctx := t.Context()
	p.err = errors.New("phone unavailable")
	if v := historyCall(t, d, "g", "whatsapp_list_history_chats", opInput{Limit: 5}).(historicalThreads); v.State != "failed" {
		t.Fatal(v)
	}
	p.err = nil
	historyCall(t, d, "next", "whatsapp_list_history_chats", opInput{Limit: 5})
	historyCall(t, d, "third", "whatsapp_list_history_chats", opInput{Limit: 5})
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum()}
	e := historyNotification(t, d, "peer-2", "ambiguous", snapshot)
	e.Message.ProtocolMessage.HistorySyncNotification.OriginalMessageID = new("peer-3")
	d.observeHistory(ctx, e)
	e.Message.ProtocolMessage.HistorySyncNotification.OriginalMessageID = nil
	e.Message.ProtocolMessage.HistorySyncNotification.PeerDataRequestSessionID = nil
	d.observeHistory(ctx, e)
	if historyCall(t, d, "next", "whatsapp_list_history_chats", opInput{Limit: 5}).(historicalThreads).State != "pending" || historyCall(t, d, "third", "whatsapp_list_history_chats", opInput{Limit: 5}).(historicalThreads).State != "pending" {
		t.Fatal("ambiguous history attributed")
	}
	at = at.Add(historyResponseWindow + time.Second)
	if v := historyCall(t, d, "next", "whatsapp_list_history_chats", opInput{Limit: 5}).(historicalThreads); v.State != "timed_out" {
		t.Fatal(v)
	}
	d.observeHistory(ctx, &events.Disconnected{})
	if len(d.historical.sessions) != 0 || len(d.historical.flights) != 0 {
		t.Fatal("history retained on disconnect")
	}
}

func TestHistoricalDetailsOnlyOnExplicitSnapshot(t *testing.T) {
	d, p := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	ctx := t.Context()
	group := "333@g.us"
	web := historyWebMessage(group, "entry", "visible", now.Add(-24*time.Hour))
	web.Message.Key.FromMe = new(true)
	web.Message.Starred = new(true)
	web.Message.PinInChat = &waWeb.PinInChat{Type: waWeb.PinInChat_PIN_FOR_ALL.Enum(), SenderTimestampMS: new(now.UnixMilli()), MessageAddOnContextInfo: &waWeb.MessageAddOnContextInfo{MessageAddOnDurationInSecs: new(uint32(86400))}}
	web.Message.UserReceipt = []*waWeb.UserReceipt{{UserJID: new("700@s.whatsapp.net"), ReadTimestamp: new(now.Add(-time.Hour).Unix())}, {UserJID: new("9999@s.whatsapp.net"), ReadTimestamp: new(now.Unix())}}
	web.Message.Reactions = []*waWeb.Reaction{{Key: &waCommon.MessageKey{Participant: new("700@s.whatsapp.net")}, Text: new("👍")}}
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{{ID: &group, Archived: new(false), Pinned: new(uint32(2)), Messages: []*waHistorySync.HistorySyncMsg{web}}}}
	historyCall(t, d, "grant", "whatsapp_list_history_chats", opInput{Limit: 10})
	d.observeHistory(ctx, historyNotification(t, d, "peer-1", "ordinary", snapshot))
	if d.historical.sessions["grant"].details != nil {
		t.Fatal("ordinary grant captured metadata")
	}
	if res := historyCall(t, d, "grant", "whatsapp_history_details", opInput{Limit: 10}).(historyDetailsPage); res.State != "pending" || p.ids != 2 {
		t.Fatal("missing independent snapshot")
	}
	d.observeHistory(ctx, historyNotification(t, d, "peer-2", "details", snapshot))
	chatPage := historyCall(t, d, "grant", "whatsapp_history_details", opInput{Limit: 10}).(historyDetailsPage)
	if chatPage.State != "received" || len(chatPage.Chats) != 1 || chatPage.Chats[0].Archived == nil || *chatPage.Chats[0].Archived || chatPage.Chats[0].Pinned == nil || !*chatPage.Chats[0].Pinned {
		t.Fatal(chatPage)
	}
	cid := chatPage.Chats[0].ID
	res := historyCall(t, d, "grant", "whatsapp_history_details", opInput{Conversation: cid, Limit: 10}).(historyDetailsPage)
	if len(res.Messages) != 1 {
		t.Fatal(res)
	}
	m := res.Messages[0]
	if m.Starred == nil || !*m.Starred || m.PinnedUntil == "" || len(m.Receipts) != 1 || len(m.Reactions) != 1 || m.Receipts[0].Label != "+700" || m.Receipts[0].ReadAt == "" || m.Reactions[0].Text != "👍" {
		t.Fatal(m)
	}
	d.observeHistory(ctx, &events.DeleteForMe{ChatJID: types.NewJID("333", types.GroupServer), MessageID: "entry"})
	res = historyCall(t, d, "grant", "whatsapp_history_details", opInput{Conversation: cid, Limit: 10}).(historyDetailsPage)
	if len(res.Messages) != 0 {
		t.Fatal("deleted details retained")
	}
}

func TestHistoricalRichItemsStayInRequestedChatAndGrant(t *testing.T) {
	d, peer := historyFixture(t)
	defer d.resetMessageActions()
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	// A current directory handle selects the exact account, grant and group.
	group := dirPage(t, d, "whatsapp_list_groups", "grant", opInput{Limit: 1}).Items[0]
	in := opInput{Conversation: group.ID, directoryCap: "whatsapp.groups_read"}
	if v := historyCall(t, d, "grant", "whatsapp_request_history_items", in).(historyState); v.State != "pending" {
		t.Fatal(v)
	}
	testMsg := func(chat, id string) *waHistorySync.HistorySyncMsg {
		w := historyWebMessage(chat, id, "", now.Add(-time.Hour))
		w.Message.Key.Participant = new("700@s.whatsapp.net")
		w.Message.Message = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Mimetype: new("application/pdf"), FileName: new("fixture.pdf"), FileLength: new(uint64(5)), DirectPath: new("/v/t/file")}}
		return w
	}
	const jid = "333@g.us"
	doc := testMsg(jid, "file")
	expired := testMsg(jid, "expired")
	expired.Message.EphemeralDuration = new(uint32(200))
	removed := testMsg(jid, "removed")
	revoke := historyWebMessage(jid, "revocation", "", now)
	revoke.Message.Message = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: new("removed")}}}
	snapshot := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: new(jid), Messages: []*waHistorySync.HistorySyncMsg{doc, expired, removed, revoke}},
		{ID: new("111@g.us"), Messages: []*waHistorySync.HistorySyncMsg{testMsg("111@g.us", "foreign")}},
	}}
	d.observeHistory(t.Context(), historyNotification(t, d, "peer-1", "rich", snapshot))
	state := historyCall(t, d, "grant", "whatsapp_request_history_items", in).(historyState)
	if state.State != "received" {
		t.Fatal(state)
	}
	scope := actionScope{"grant", d.archive.threadID(jid)}
	items := d.actionItems(scope, 10)["items"].([]actionItem)
	if len(items) != 1 || items[0].Kind != "document" || items[0].Filename != "fixture.pdf" {
		t.Fatal(items)
	}
	if bad := d.actionItems(actionScope{"other", scope.chat}, 10)["items"].([]actionItem); len(bad) != 0 {
		t.Fatal("rich snapshot crossed grant")
	}
	in.MessageID = items[0].ID
	if state := historyCall(t, d, "grant", "whatsapp_request_history_items", in).(historyState); state.State != "pending" {
		t.Fatal(state)
	}
	request := peer.last.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
	if request == nil || request.GetOldestMsgID() != "file" || request.GetChatJID() != jid {
		t.Fatal("missing attachment anchor")
	}
	if d.archive.active.Load() {
		t.Fatal("rich history activated base live archive")
	}
}

func TestHistoryDownloadStreamingLimit(t *testing.T) {
	p := &fixtureHistoryPeer{remote: func(f whatsmeow.File) error {
		_, err := f.WriteAt([]byte("overflow"), int64(maxCompressedHistory+30))
		return err
	}}
	n := &waE2E.HistorySyncNotification{FileLength: new(uint64(1)), DirectPath: new("/v/t/history"), MediaKey: make([]byte, 32), FileSHA256: make([]byte, 32), FileEncSHA256: make([]byte, 32)}
	if _, err := decodeHistoryChunk(t.Context(), p, n); !errors.Is(err, invalid) {
		t.Fatal("unsigned declared size controlled the allocation", err)
	}
	n.DirectPath = new("//another.example/payload")
	if _, err := decodeHistoryChunk(t.Context(), p, n); err == nil || errors.Is(err, invalid) {
		t.Fatal("accepted external request path", err)
	}
}

func TestHistoricalAlternateIdentifiersAndConcurrentAnchors(t *testing.T) {
	d, peer := historyFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	ctx := t.Context()
	alt, pn := "8910@lid", "77777@s.whatsapp.net"
	g := "333@g.us"
	historyCall(t, d, "grant", "whatsapp_list_history_chats", opInput{Limit: 50})
	w := historyWebMessage(pn, "a", "direct", now.Add(-2*time.Hour))
	snap := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT_CONVERSATIONS_ON_DEMAND.Enum(), Conversations: []*waHistorySync.Conversation{
		{ID: &alt, PnJID: &pn, Messages: []*waHistorySync.HistorySyncMsg{w}}, {ID: &g, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(g, "b", "group", now.Add(-time.Hour))}}}}
	d.observeHistory(ctx, historyNotification(t, d, "peer-1", "first", snap))
	dir := dirPage(t, d, "whatsapp_list_contacts", "grant", opInput{Limit: 10})
	chat := opInput{Limit: 10, Conversation: dir.Items[0].ID, directoryCap: "whatsapp.contacts_read"}
	first := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts)
	if len(first.Messages) != 1 || first.Messages[0].Text != "direct" {
		t.Fatal(first)
	}
	historyCall(t, d, "grant", "whatsapp_request_older_history", chat)
	historyCall(t, d, "grant", "whatsapp_request_older_history", opInput{Conversation: d.archive.threadID(g)})
	if peer.ids != 3 {
		t.Fatalf("sent %d requests, expected one independent anchor per chat", peer.ids)
	}
	snap.SyncType = waHistorySync.HistorySync_ON_DEMAND.Enum()
	snap.Conversations[0].Messages = []*waHistorySync.HistorySyncMsg{historyWebMessage(alt, "aa", "earlier direct", now.Add(-4*time.Hour))}
	d.observeHistory(ctx, historyNotification(t, d, "peer-2", "direct2", snap))
	if x := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts); len(x.Messages) != 2 || x.State != "received" {
		t.Fatal(x)
	}
	if x := historyCall(t, d, "grant", "whatsapp_read_history", opInput{Limit: 10, Conversation: d.archive.threadID(g)}).(historicalTexts); x.State != "pending" {
		t.Fatal("cross-chat state", x)
	}
	d.observeHistory(ctx, &events.DeleteForMe{ChatJID: types.NewJID("77777", types.DefaultUserServer), MessageID: "a"})
	d.observeHistory(ctx, &events.ClearChat{JID: types.NewJID("77777", types.DefaultUserServer)})
	if x := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts); len(x.Messages) != 0 {
		t.Fatal("alternate identifier retained cleared matter")
	}
	d.observeHistory(ctx, historyNotification(t, d, "peer-2", "stale", snap))
	if x := historyCall(t, d, "grant", "whatsapp_read_history", chat).(historicalTexts); len(x.Messages) != 0 {
		t.Fatal("late chunk resurrected cleared conversation")
	}
}

func TestNewPairingOffersNeedHistoricalConsentAndRespectClear(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("clear=%v", revoke), func(t *testing.T) {
			d, p := historyFixture(t)
			now := time.Now().UTC().Truncate(time.Second)
			d.archive.now = func() time.Time { return now }
			ctx := t.Context()
			j := "333@g.us"
			blob := &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(), Conversations: []*waHistorySync.Conversation{{ID: &j, Messages: []*waHistorySync.HistorySyncMsg{historyWebMessage(j, "before", "older phone text", now.Add(-2*time.Hour))}}}}
			offer := historyNotification(t, d, "", "offer", blob)
			inline := offer.Message.GetProtocolMessage().GetHistorySyncNotification()
			compressed := inline.GetInitialHistBootstrapInlinePayload()
			remote := proto.Clone(inline).(*waE2E.HistorySyncNotification)
			remote.InitialHistBootstrapInlinePayload = nil
			remote.PeerDataRequestSessionID = nil
			remote.DirectPath = new("/v/t/bootstrap")
			remote.FileLength = new(uint64(len(compressed)))
			remote.MediaKey = bytes.Repeat([]byte{4}, 32)
			remote.FileSHA256 = bytes.Repeat([]byte{5}, 32)
			remote.FileEncSHA256 = bytes.Repeat([]byte{6}, 32)
			offer.Message.ProtocolMessage.HistorySyncNotification = remote
			d.observeHistory(ctx, offer)
			if d.historical.pairOffers != nil {
				t.Fatal("offer admitted outside pairing")
			}
			d.observeHistory(ctx, &events.PairSuccess{})
			d.observeHistory(ctx, &events.Disconnected{}) // Expected immediate post-QR transport restart.
			offer.Message.ProtocolMessage.HistorySyncNotification = inline
			d.observeHistory(ctx, offer)
			if d.historical.pairOffers == nil || len(d.historical.pairOffers.byID) != 0 {
				t.Fatal("pairing retained inline data")
			}
			offer.Message.ProtocolMessage.HistorySyncNotification = remote
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			p.remote = func(file whatsmeow.File) error {
				calls.Add(1)
				close(started)
				<-release
				_, err := file.Write(compressed)
				close(done)
				return err
			}
			d.observeHistory(ctx, offer)
			if calls.Load() != 0 || len(d.historical.pairOffers.byID) != 1 {
				t.Fatal("automatic download")
			}
			if _, err := d.execute(ctx, "legacy", "list_threads", opInput{Limit: 10}); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 0 {
				t.Fatal("old read access triggered history download")
			}
			p.err = errors.New("uncorrelated or unsupported peer request")
			historyCall(t, d, "approved", "whatsapp_search_history", opInput{Limit: 10, Query: "older"})
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("consented offer never downloaded")
			}
			if revoke {
				d.observeHistory(ctx, &events.ClearChat{JID: types.NewJID("333", types.GroupServer)})
				if d.historical.pairOffers != nil {
					t.Fatal("clear retained offers")
				}
			}
			close(release)
			<-done
			deadline := time.Now().Add(2 * time.Second)
			for {
				d.historical.mu.Lock()
				s := d.historical.sessions["approved"]
				jobs := s.offerJobs
				count := len(s.texts)
				d.historical.mu.Unlock()
				if jobs == 0 {
					if (!revoke && count != 1) || (revoke && count != 0) {
						t.Fatalf("revoked=%v texts=%d", revoke, count)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("offer did not finish")
				}
				time.Sleep(time.Millisecond)
			}
			if revoke {
				return
			}
			q := historyCall(t, d, "approved", "whatsapp_search_history", opInput{Limit: 5, Query: "older"}).(historicalTexts)
			if len(q.Messages) != 1 || q.State != "received" || calls.Load() != 1 {
				t.Fatal(q)
			}
			live, err := d.execute(ctx, "legacy", "search_messages", opInput{Query: "older", Limit: 5})
			if err != nil || len(live.(messagePage).Messages) != 0 {
				t.Fatal("pair history leaked into old grant")
			}
		})
	}
}
