package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type fixtureDirectory struct {
	groupCalls, contactCalls int
	pn, lid                  types.JID
}

func (f *fixtureDirectory) groups(context.Context) ([]directoryEntry, error) {
	f.groupCalls++
	group := func(id, name string, community bool) waBinary.Node {
		n := waBinary.Node{Tag: "group", Attrs: waBinary.Attrs{"id": id, "subject": name}}
		if community {
			n.Content = []waBinary.Node{{Tag: "parent"}}
		}
		return n
	}
	return joinedDirectory(&waBinary.Node{Tag: "iq", Content: []waBinary.Node{{Tag: "groups", Content: []waBinary.Node{group("111", "Second group", false), group("222", "Community", true), group("333", "First group", false)}}}})
}
func (f *fixtureDirectory) contacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	f.contactCalls++
	return map[types.JID]types.ContactInfo{f.pn: {FullName: "Ada Fixture"}, types.StatusBroadcastJID: {FullName: "Exclude status"}, types.NewJID("888", types.DefaultUserServer): {RedactedPhone: "+8…8"}}, nil
}
func (f *fixtureDirectory) alternate(_ context.Context, j types.JID) (types.JID, error) {
	if j == f.pn {
		return f.lid, nil
	}
	if j == f.lid {
		return f.pn, nil
	}
	return types.EmptyJID, nil
}
func directoryFixture(t *testing.T) (*whatsappDevice, *fixtureDirectory) {
	p := &fixtureDirectory{pn: types.NewJID("77777", types.DefaultUserServer), lid: types.NewJID("8910", types.HiddenUserServer)}
	d := &whatsappDevice{archive: testArchive(t), directory: p}
	d.setIdentity(types.NewJID("9999", types.DefaultUserServer), types.EmptyJID)
	d.paired.Store(true)
	return d, p
}
func dirPage(t *testing.T, d *whatsappDevice, op, grant string, in opInput) directoryPage {
	t.Helper()
	r, err := d.execute(t.Context(), grant, op, in)
	if err != nil {
		t.Fatal(err)
	}
	return r.(directoryPage)
}

func TestDirectorySeparationAndScopedPaging(t *testing.T) {
	d, provider := directoryFixture(t)
	in := opInput{Limit: 1}
	first := dirPage(t, d, "whatsapp_list_groups", "g", in)
	if len(first.Items) != 1 || first.Items[0].Label != "First group" || !strings.HasPrefix(first.Items[0].ID, "wdg.") || first.Cursor == "" {
		t.Fatal(first)
	}
	in.Cursor = first.Cursor
	second := dirPage(t, d, "whatsapp_list_groups", "g", in)
	if len(second.Items) != 1 || second.Items[0].Label != "Second group" || second.Cursor != "" {
		t.Fatal(second)
	}
	for _, trial := range []struct{ op, grant string }{{"whatsapp_list_groups", "another"}, {"whatsapp_list_communities", "g"}} {
		if _, err := d.execute(t.Context(), trial.grant, trial.op, in); err != invalidCursor {
			t.Fatal("cursor crossed grant or operation")
		}
	}
	community := dirPage(t, d, "whatsapp_list_communities", "g", opInput{Limit: 25})
	if len(community.Items) != 1 || community.Items[0].Label != "Community" || !strings.HasPrefix(community.Items[0].ID, "wdm.") {
		t.Fatal(community)
	}
	if _, err := d.execute(t.Context(), "g", "read_thread", opInput{Limit: 25, Conversation: community.Items[0].ID, directoryCap: "whatsapp.communities_read"}); err != denied {
		t.Fatal("used a community as a message destination")
	}
	contacts := dirPage(t, d, "whatsapp_list_contacts", "g", opInput{Limit: 25})
	if len(contacts.Items) != 1 || contacts.Items[0].Label != "Ada Fixture" || strings.Contains(contacts.Items[0].ID, provider.pn.User) || !strings.HasPrefix(contacts.Items[0].ID, "wdc.") {
		t.Fatal(contacts)
	}
	if d.archive.active.Load() || provider.contactCalls != 1 || provider.groupCalls != 3 {
		t.Fatal("unrelated provider lookup or history activation")
	}
}

func TestDiscoveredTargetIsolationAndReceiptAlias(t *testing.T) {
	ctx := t.Context()
	d, p := directoryFixture(t)
	foreign, _ := directoryFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	d.archive.now = func() time.Time { return now }
	page := dirPage(t, d, "whatsapp_list_contacts", "grant", opInput{Limit: 10})
	handle := page.Items[0].ID
	input := opInput{Limit: 10, Conversation: handle, directoryCap: "whatsapp.contacts_read"}
	noCap := input
	noCap.directoryCap = ""
	if _, err := d.execute(ctx, "grant", "read_thread", noCap); err != denied {
		t.Fatal("missing additional directory authority")
	}
	if _, err := d.execute(ctx, "other", "read_thread", input); err != missing {
		t.Fatal("handle crossed grants")
	}
	if _, err := foreign.execute(ctx, "grant", "read_thread", input); err != missing {
		t.Fatal("handle crossed connections")
	}
	bad := input
	bad.Conversation = "wdc.AA"
	if _, err := d.execute(ctx, "grant", "read_thread", bad); err != missing {
		t.Fatal("accepted invalid handle")
	}
	r, err := d.execute(ctx, "grant", "read_thread", input)
	if err != nil || len(r.(messagePage).Messages) != 0 {
		t.Fatal("newly discovered empty thread missing", err)
	}
	if err = d.archive.put(ctx, p.lid.String(), "older", "Contact", "Contact", "synthetic incoming", now, false); err != nil {
		t.Fatal(err)
	}
	r, err = d.execute(ctx, "grant", "read_thread", input)
	if err != nil || len(r.(messagePage).Messages) != 1 {
		t.Fatal("did not resolve provider-mapped LID representation", err)
	}
	msg := input
	msg.Key = "once"
	msg.Text = "Synthetic"
	if err = d.archive.resolveDirectory("grant", &msg); err != nil {
		t.Fatal(err)
	}
	calls := 0
	dispatch := func(ctx context.Context, jid, text string) (string, error) {
		calls++
		if jid != p.pn.String() {
			return "", errors.New("incorrect target")
		}
		return "sent-native-id", nil
	}
	ack, err := d.archive.send(ctx, "self", "grant", msg, true, dispatch)
	if err != nil {
		t.Fatal(err)
	}
	q := input
	q.MessageID = ack.(sent).ID
	variant, err := d.execute(ctx, "grant", "get_message_receipt", q)
	if err != nil || variant.(receiptEvidence).State != "accepted" {
		t.Fatal("expected accepted", err)
	}
	d.observeReceipt(ctx, &events.Receipt{MessageSource: types.MessageSource{Chat: p.lid, Sender: p.lid, SenderAlt: p.pn}, Type: types.ReceiptTypeDelivered, Timestamp: now, MessageIDs: []string{"sent-native-id"}})
	variant, err = d.execute(ctx, "grant", "get_message_receipt", q)
	if err != nil || variant.(receiptEvidence).State != "delivered" {
		t.Fatal("trusted phone/LID alternate did not match", err)
	}
	now = now.Add(time.Hour)
	if _, err = d.execute(ctx, "grant", "read_thread", input); err != missing {
		t.Fatal("expired handle read")
	}
	retry := input
	retry.Key = "once"
	retry.Text = "Synthetic"
	if err = d.archive.resolveDirectory("grant", &retry); err != nil {
		t.Fatal(err)
	}
	if _, err = d.archive.send(ctx, "self", "grant", retry, true, dispatch); err != nil {
		t.Fatal("lost acknowledged result after expiry", err)
	}
	retry.Key = "new"
	if _, err = d.archive.send(ctx, "self", "grant", retry, true, dispatch); err != missing || calls != 1 {
		t.Fatal("fresh dispatch using expired handle")
	}
	// A newly issued handle for the same recipient also recognizes the exact send intent.
	again := dirPage(t, d, "whatsapp_list_contacts", "grant", opInput{Limit: 10})
	retry.Conversation = again.Items[0].ID
	retry.Key = "once"
	if err = d.archive.resolveDirectory("grant", &retry); err != nil {
		t.Fatal(err)
	}
	if _, err = d.archive.send(ctx, "self", "grant", retry, true, dispatch); err != nil || calls != 1 {
		t.Fatal("redispatched when handle rotated")
	}
}

func TestJoinedGroupReadAndSearchAfterFirstRead(t *testing.T) {
	d, _ := directoryFixture(t)
	ctx := t.Context()
	const grant = "group-reader"
	groups := dirPage(t, d, "whatsapp_list_groups", grant, opInput{Limit: 1})
	if len(groups.Items) != 1 || groups.Items[0].Label != "First group" {
		t.Fatal("missing fixture group")
	}
	chat := opInput{Conversation: groups.Items[0].ID, directoryCap: "whatsapp.groups_read", Limit: 10}
	read := func(op string, in opInput) messagePage {
		t.Helper()
		result, err := d.execute(ctx, grant, op, in)
		if err != nil {
			t.Fatal(err)
		}
		return result.(messagePage)
	}
	event := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: types.NewJID("333", types.GroupServer), IsGroup: true},
			ID:            "before", Timestamp: time.Now(),
		},
		Message: &waE2E.Message{Conversation: proto.String("Before activation: picnic")},
	}
	d.indexEvent(ctx, event)
	if first := read("read_thread", chat); len(first.Messages) != 0 || first.Coverage != "partial" {
		t.Fatal("group directory lookup should not import earlier messages")
	}
	event.Info.ID = "after"
	event.Message.Conversation = proto.String("Bring a picnic blanket")
	d.indexEvent(ctx, event)
	thread := read("read_thread", chat)
	search := read("search_messages", opInput{Query: "PICNIC", Limit: 10})
	if len(thread.Messages) != 1 || len(search.Messages) != 1 || search.Coverage != "partial" {
		t.Fatal("expected one newly indexed text in group and search")
	}
	if search.Messages[0] != thread.Messages[0] || search.Messages[0].Text != "Bring a picnic blanket" {
		t.Fatal("search did not return the same group message")
	}
}

func TestContactExactNameFiltersBeforePaging(t *testing.T) {
	d, _ := directoryFixture(t)
	list := func(name string) directoryPage {
		return dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Query: name, Limit: 1})
	}
	label := dirPage(t, d, "whatsapp_list_contacts", "reader", opInput{Limit: 1}).Items[0].Label
	if r := list(strings.ToUpper(label)); len(r.Items) != 1 || r.Items[0].Label != label || r.Cursor != "" {
		t.Fatal("exact name did not return contact")
	}
	if r := list(label[:1]); len(r.Items) != 0 || r.Cursor != "" {
		t.Fatal("partial name returned an unrelated contact")
	}
}
