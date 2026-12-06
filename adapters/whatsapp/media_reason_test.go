package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func reasonFixtureMessage(size uint64) *waE2E.Message {
	return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("fixture.pdf"), Mimetype: proto.String("application/pdf"), DirectPath: proto.String("/v/t/test?sig=none"), FileLength: proto.Uint64(size), MediaKey: bytes.Repeat([]byte{1}, 32), FileSHA256: bytes.Repeat([]byte{2}, 32), FileEncSHA256: bytes.Repeat([]byte{3}, 32)}}
}

func reasonOf(err error) string {
	var typed *opError
	if errors.As(err, &typed) {
		return typed.Code + "/" + typed.Reason
	}
	return "untyped"
}

func TestMediaDownloadRetriesOnceThenSucceeds(t *testing.T) {
	calls := 0
	dl := fixtureDownload(func(_ context.Context, _ whatsmeow.DownloadableMessage, f whatsmeow.File) error {
		calls++
		if calls == 1 {
			_, _ = io.WriteString(f, "PD") // partial write before a dropped connection
			return errors.New("connection reset")
		}
		_, err := io.WriteString(f, "PDF")
		return err
	})
	got, err := downloadActionMediaTo(t.Context(), dl, reasonFixtureMessage(3))
	if err != nil || calls != 2 || got["size"] != 3 {
		t.Fatal(err, calls, got)
	}
}

func TestMediaDownloadReasons(t *testing.T) {
	fail := func(err error) fixtureDownload {
		return func(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error { return err }
	}
	write := func(s string) fixtureDownload {
		return func(_ context.Context, _ whatsmeow.DownloadableMessage, f whatsmeow.File) error {
			_, err := io.WriteString(f, s)
			return err
		}
	}
	cases := []struct {
		name string
		dl   fixtureDownload
		size uint64
		want string
	}{
		{"expired", fail(whatsmeow.ErrMediaDownloadFailedWith410), 3, "not_found/media_expired"},
		{"integrity", fail(whatsmeow.ErrInvalidMediaHMAC), 3, "not_found/media_unavailable"},
		{"refused", fail(whatsmeow.ErrMediaDownloadFailedWith403), 3, "not_found/media_unavailable"},
		{"transient twice", fail(errors.New("reset")), 3, "temporarily_unavailable/media_download_failed"},
		{"size mismatch", write("PDFX"), 3, "temporarily_unavailable/media_size_mismatch"},
		{"declared too large", write("x"), attachmentLimit + 1, "unsupported/attachment_too_large"},
		{"overflow", func(_ context.Context, _ whatsmeow.DownloadableMessage, f whatsmeow.File) error {
			_, err := f.WriteAt([]byte("oversized"), cipherLimit)
			return err
		}, 3, "unsupported/attachment_too_large"},
	}
	for _, c := range cases {
		_, err := downloadActionMediaTo(t.Context(), c.dl, reasonFixtureMessage(c.size))
		if got := reasonOf(err); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	if _, err := downloadActionMediaTo(t.Context(), nil, reasonFixtureMessage(3)); reasonOf(err) != "temporarily_unavailable/account_offline" {
		t.Error("nil client:", reasonOf(err))
	}
}

func TestReasonedErrorsMatchSentinels(t *testing.T) {
	if !errors.Is(mediaExpired, missing) || !errors.Is(historySessionEnded, unavailable) {
		t.Fatal("reasoned error must match its sentinel")
	}
	if errors.Is(missing, mediaExpired) || errors.Is(attachmentTooLarge, unavailable) {
		t.Fatal("sentinel must not match a different reason or code")
	}
}

func TestHandlesRepeatWithinWindowAndGrant(t *testing.T) {
	d, _ := directoryFixture(t)
	now := time.Date(2026, 12, 6, 10, 1, 0, 0, time.UTC)
	d.archive.now = func() time.Time { return now }
	group := types.NewJID("120363000000000001", types.GroupServer)
	k, _ := handleDirectory("wdg.")
	first, err := d.archive.directoryHandle("grant", k, group)
	if err != nil {
		t.Fatal(err)
	}
	// The community-subgroup listing mints the same kind of handle.
	sub, err := d.archive.accountHandle("grant", accountRef{kind: "wdg.", jid: group})
	if err != nil || sub != first {
		t.Fatal("same group, same grant and window must share a handle", err)
	}
	now = now.Add(28 * time.Minute)
	if again, _ := d.archive.directoryHandle("grant", k, group); again != first {
		t.Fatal("handle changed inside its window")
	}
	if other, _ := d.archive.directoryHandle("other", k, group); other == first {
		t.Fatal("handles must differ between grants")
	}
	if peer, _ := d.archive.directoryHandle("grant", k, types.NewJID("120363000000000002", types.GroupServer)); peer == first {
		t.Fatal("handles must differ between targets")
	}
	// The handle still resolves and expires no later than an hour after it was first issued.
	in := opInput{Conversation: first, directoryCap: k.cap}
	if err := d.archive.resolveDirectory("grant", &in); err != nil || in.directoryExpired || in.directoryJID != group.String() {
		t.Fatal("handle did not resolve", err)
	}
	now = time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	in = opInput{Conversation: first, directoryCap: k.cap}
	if err := d.archive.resolveDirectory("grant", &in); err != nil || !in.directoryExpired {
		t.Fatal("handle outlived its hour", err)
	}
	if next, _ := d.archive.directoryHandle("grant", k, group); next == first {
		t.Fatal("a new window must issue a new handle")
	}
}

func TestWrongItemKindForTextMessage(t *testing.T) {
	ctx := t.Context()
	d, _ := directoryFixture(t)
	t.Cleanup(d.resetMessageActions)
	j := types.NewJID("333", types.GroupServer)
	scope, err := d.openActionWindow("grant", j, true)
	if err != nil {
		t.Fatal(err)
	}
	sender := types.NewJID("123", types.DefaultUserServer)
	d.observeActionEvent(ctx, &events.Message{Info: types.MessageInfo{ID: "text", Timestamp: time.Now().UTC(), MessageSource: types.MessageSource{Chat: j, Sender: sender, IsGroup: true}}, Message: &waE2E.Message{Conversation: proto.String("hello")}})
	in := opInput{Conversation: scope.chat, MessageID: d.archive.messageID(j.String(), "text"), actionInput: actionInput{Options: []string{"x"}}}
	for _, op := range []string{"whatsapp_poll_results", "whatsapp_download_media"} {
		if _, err := d.executeMessageAction(ctx, "grant", op, in); err != wrongKind {
			t.Errorf("%s: got %v", op, err)
		}
	}
	if _, _, _, err := d.prepareAction(ctx, "grant", "whatsapp_vote_poll", in); err != wrongKind {
		t.Errorf("vote: got %v", err)
	}
}

func TestMediaDownloadDoesNotRetryPermanentFailures(t *testing.T) {
	for _, e := range []error{whatsmeow.ErrInvalidMediaHMAC, whatsmeow.ErrMediaDownloadFailedWith403, whatsmeow.ErrFileLengthMismatch} {
		calls := 0
		dl := fixtureDownload(func(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error {
			calls++
			return e
		})
		if _, err := downloadActionMediaTo(t.Context(), dl, reasonFixtureMessage(3)); err == nil || calls != 1 {
			t.Errorf("%v: retried %d times", e, calls)
		}
	}
}

func TestMediaDownloadUsesOneRequestDeadline(t *testing.T) {
	// A slow but healthy transfer gets the whole budget from when the request
	// arrived, not a short per-attempt limit.
	in := opInput{received: time.Now().Add(-2 * time.Second)}
	ctx, cancel := mediaContext(t.Context(), in)
	defer cancel()
	var left time.Duration
	dl := fixtureDownload(func(ctx context.Context, _ whatsmeow.DownloadableMessage, f whatsmeow.File) error {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		_, err := io.WriteString(f, "PDF")
		return err
	})
	if _, err := downloadActionMediaTo(ctx, dl, reasonFixtureMessage(3)); err != nil {
		t.Fatal(err)
	}
	if left < mediaBudget-3*time.Second || left > mediaBudget-time.Second {
		t.Fatal("download should run until the request's media deadline:", left)
	}
}

func TestMediaDownloadSkipsRetryWithoutTimeLeft(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), mediaRetryMin-time.Second)
	defer cancel()
	calls := 0
	dl := fixtureDownload(func(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error {
		calls++
		return errors.New("connection reset")
	})
	if _, err := downloadActionMediaTo(ctx, dl, reasonFixtureMessage(3)); reasonOf(err) != "temporarily_unavailable/media_download_failed" || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestMemberHandlesKeepAFullHour(t *testing.T) {
	d, _ := directoryFixture(t)
	now := time.Date(2026, 12, 6, 10, 29, 0, 0, time.UTC)
	d.archive.now = func() time.Time { return now }
	ref := accountRef{kind: "wam.", jid: types.NewJID("123", types.DefaultUserServer), source: "whatsapp.members_read"}
	id, err := d.archive.accountHandle("grant", ref)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(55 * time.Minute)
	if got, err := d.archive.decodeAccountRef("grant", id); err != nil || got.expired {
		t.Fatal("member ID expired before its hour", err)
	}
	now = now.Add(6 * time.Minute)
	if got, _ := d.archive.decodeAccountRef("grant", id); !got.expired {
		t.Fatal("member ID outlived its hour")
	}
}

func TestMediaPermanentErrorsKeepReasonNearDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), mediaRetryMin-time.Second)
	defer cancel()
	dl := fixtureDownload(func(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error {
		return whatsmeow.ErrMediaDownloadFailedWith410
	})
	if _, err := downloadActionMediaTo(ctx, dl, reasonFixtureMessage(3)); reasonOf(err) != "not_found/media_expired" {
		t.Fatal(err)
	}
}
