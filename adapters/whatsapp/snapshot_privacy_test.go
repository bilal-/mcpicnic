package main

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
)

func TestProtectedConversation(t *testing.T) {
	for name, c := range map[string]*waHistorySync.Conversation{
		"locked":          {Locked: new(true)},
		"timer":           {EphemeralExpiration: new(uint32(86400))},
		"after read":      {AfterReadDuration: new(uint32(30))},
		"community":       {IsParentGroup: new(true)},
		"unlocked parent": {Locked: new(false), IsParentGroup: new(true)},
	} {
		if !protectedConversation(c) {
			t.Errorf("%s: expected protected", name)
		}
	}
	for name, c := range map[string]*waHistorySync.Conversation{
		"nil":           nil,
		"plain":         {ID: new("1@s.whatsapp.net")},
		"timer off":     {EphemeralExpiration: new(uint32(0))},
		"explicit open": {Locked: new(false), IsParentGroup: new(false), AfterReadDuration: new(uint32(0))},
	} {
		if protectedConversation(c) {
			t.Errorf("%s: expected unprotected", name)
		}
	}
}

func TestSnapshotRemoval(t *testing.T) {
	chat := "1@s.whatsapp.net"
	matches := func(raw string) bool { return raw == chat }
	protocol := func(kind waE2E.ProtocolMessage_Type, target string) *waWeb.WebMessageInfo {
		return &waWeb.WebMessageInfo{
			Key:     &waCommon.MessageKey{ID: new("self"), RemoteJID: new(chat)},
			Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: kind.Enum(), Key: &waCommon.MessageKey{ID: new("target"), RemoteJID: new(target)}}},
		}
	}
	type result struct {
		id                string
		removes, protocol bool
	}
	for name, test := range map[string]struct {
		w    *waWeb.WebMessageInfo
		want result
	}{
		"revoke in chat":   {protocol(waE2E.ProtocolMessage_REVOKE, chat), result{"target", true, true}},
		"edit in chat":     {protocol(waE2E.ProtocolMessage_MESSAGE_EDIT, chat), result{"target", true, true}},
		"revoke elsewhere": {protocol(waE2E.ProtocolMessage_REVOKE, "2@s.whatsapp.net"), result{"", false, true}},
		"other protocol":   {protocol(waE2E.ProtocolMessage_EPHEMERAL_SETTING, chat), result{}},
		"revoke stub":      {&waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: new("self")}, MessageStubType: waWeb.WebMessageInfo_REVOKE.Enum()}, result{"self", true, false}},
		"revoke timestamp": {&waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: new("self")}, RevokeMessageTimestamp: new(uint64(1))}, result{"self", true, false}},
		"ordinary text":    {&waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: new("self")}, Message: &waE2E.Message{Conversation: new("hello")}}, result{}},
		"nil entry":        {nil, result{}},
	} {
		id, removes, isProtocol := snapshotRemoval(test.w, matches)
		if got := (result{id, removes, isProtocol}); got != test.want {
			t.Errorf("%s: got %+v, want %+v", name, got, test.want)
		}
	}
}
