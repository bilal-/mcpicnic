package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestPairingRejectsAccountEmail(t *testing.T) {
	f := startFixture(t, filepath.Join(t.TempDir(), "state"))
	defer f.close()
	r := httptest.NewRequest(http.MethodPost, "/v1/pairings", strings.NewReader(`{"label":"Inbox","account_email":"user@example.org"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer secret")
	r.Header.Set("X-MCPicnic-Owner", "owner")
	w := httptest.NewRecorder()
	handler(f.manager, "secret").ServeHTTP(w, r)
	if w.Code != 400 || len(f.devices) != 0 {
		t.Fatalf("unexpected status %d or pairing started with personal data", w.Code)
	}
}

func TestDeviceRegistersWithFixedName(t *testing.T) {
	dev, err := openDevice(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	c := dev.(*whatsappDevice).client
	if !c.ManualHistorySyncDownload || c.DisableManualHistorySyncReceipt {
		t.Fatal("manual, consent-scoped history download requires SDK transport acknowledgements")
	}
	p := c.Store.GetClientPayload()
	var props waCompanionReg.DeviceProps
	if err := proto.Unmarshal(p.GetDevicePairingData().GetDeviceProps(), &props); err != nil {
		t.Fatal(err)
	}
	if props.GetOs() != "MCPicnic" {
		t.Fatalf("unexpected device name %q", props.GetOs())
	}
	if props.GetHistorySyncConfig().InlineInitialPayloadInE2EeMsg == nil || props.GetHistorySyncConfig().GetInlineInitialPayloadInE2EeMsg() {
		t.Fatal("pairing should request a download reference for initial history")
	}
	jid := types.NewJID("12345", types.DefaultUserServer)
	c.Store.ID = &jid
	if c.Store.GetClientPayload().GetDevicePairingData() != nil {
		t.Fatal("reconnect unexpectedly sent registration data")
	}
}
