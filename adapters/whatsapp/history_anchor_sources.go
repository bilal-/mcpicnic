package main

import (
	"cmp"
	"context"
	"slices"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// recentHistoryReferences is called only with message-read and history access.
// Rich items live in their original short-lived window. Only their native
// references are copied, and only for the requesting grant and conversation.
func (d *whatsappDevice) recentHistoryReferences(ctx context.Context, grant string, in *opInput, limit int) ([]types.MessageInfo, error) {
	if in.Conversation == "" {
		return nil, nil
	}
	refs := d.observedHistoryReferences(grant, in, limit)
	if limit == 0 {
		return nil, nil
	}
	indexed, err := d.archive.indexedHistoryReferences(ctx, in.Conversation, in.directoryAltID, limit)
	if len(refs) == 0 || err != nil {
		return indexed, err
	}
	refs = append(refs, indexed...)
	slices.SortFunc(refs, func(a, b types.MessageInfo) int {
		return cmp.Or(a.Timestamp.Compare(b.Timestamp), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Chat.String(), b.Chat.String()))
	})
	return refs[:min(limit, len(refs))], nil
}

func (d *whatsappDevice) observedHistoryReferences(grant string, in *opInput, limit int) []types.MessageInfo {
	if !in.shareRichRefs {
		return nil
	}
	var refs []types.MessageInfo
	now := d.archive.now()
	d.actions.mu.Lock()
	d.actions.prune(now)
	var windows []*actionWindow
	var candidate string
	ambiguous := false
	for scope, w := range d.actions.windows {
		if scope.grant != grant || !w.observe {
			continue
		}
		var alternate string
		if !w.alternate.IsEmpty() {
			alternate = d.archive.threadID(w.alternate.String())
		}
		if scope.chat != in.Conversation && alternate != in.Conversation {
			continue
		}
		windows = append(windows, w)
		if scope.chat != in.Conversation {
			alternate = scope.chat
		}
		if alternate != "" {
			if candidate != "" && candidate != alternate {
				ambiguous = true
			}
			candidate = alternate
		}
	}
	if in.directoryAltID == "" && !ambiguous {
		in.directoryAltID = candidate
	}
	for _, w := range windows {
		if limit == 0 {
			break
		}
		for _, r := range w.records {
			j := d.chatJID(r.info.Chat)
			cid := d.archive.threadID(j.String())
			if cid != in.Conversation && cid != in.directoryAltID {
				continue
			}
			if !w.matchesJID(j) || r.info.ID == "" || r.info.Timestamp.IsZero() || r.info.Timestamp.After(now.Add(time.Minute)) {
				continue
			}
			refs = append(refs, types.MessageInfo{ID: r.info.ID, Timestamp: r.info.Timestamp, MessageSource: types.MessageSource{Chat: j, IsFromMe: r.info.IsFromMe, IsGroup: j.Server == types.GroupServer}})
		}
	}
	d.actions.mu.Unlock()
	return refs
}

// A local PN/LID association is valid only for the currently authorized read.
// Do not persist it in the grant's phone-supplied alias map.
func matchesHistoryChat(requested, verifiedAlternate, native, providerAlternate string) bool {
	return requested == "" || requested == native || requested == providerAlternate || verifiedAlternate == native
}

// If two sources both name a PN/LID pair, sharing just one endpoint is
// a conflict. A targeted read cannot use either identity to expand its scope.
func conflictingTargetPair(requested, verifiedAlternate, native, providerAlternate string) bool {
	if requested == "" || verifiedAlternate == "" || providerAlternate == "" {
		return false
	}
	nativeMatches := native == requested || native == verifiedAlternate
	providerMatches := providerAlternate == requested || providerAlternate == verifiedAlternate
	return nativeMatches != providerMatches
}

// The device's own PN/LID pair is authoritative. For another contact,
// a missing or stale reverse entry must not redirect a read into a different DM.
func (d *whatsappDevice) verifiedHistoryAlternate(ctx context.Context, chat types.JID) (types.JID, error) {
	chat = chat.ToNonAD()
	self := d.self.Load()
	if self == nil || !directJID(chat) {
		return types.EmptyJID, nil
	}
	if chat == self.jid {
		return self.lid, nil
	}
	if chat == self.lid {
		return self.jid, nil
	}
	if d.directory == nil {
		return types.EmptyJID, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	other, err := d.knownAlternate(ctx, chat)
	if err != nil || other.IsEmpty() || other == self.jid || other == self.lid {
		return types.EmptyJID, err
	}
	back, err := d.knownAlternate(ctx, other)
	if err != nil || back != chat {
		return types.EmptyJID, err
	}
	return other, nil
}

// A retry is useful only for another person's chat with a verified alternate.
func (d *whatsappDevice) historyRetryAddress(ctx context.Context, chat types.JID) types.JID {
	self := d.self.Load()
	if self == nil || d.chatJID(chat) == self.jid {
		return types.EmptyJID
	}
	other, _ := d.verifiedHistoryAlternate(ctx, chat)
	return other
}
