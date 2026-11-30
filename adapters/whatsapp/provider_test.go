package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestNewPairingName(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"fallback", `{"label":"Inbox"}`, "MCPicnic"},
		{"verified email", `{"label":"Inbox","account_email":"user@example.org"}`, "MCPicnic (user@example.org)"},
		{"display name", `{"label":"Inbox","account_email":"User <user@example.org>"}`, ""},
		{"line break", `{"label":"Inbox","account_email":"user@example.org\n"}`, ""},
		{"invalid email", `{"label":"Inbox","account_email":"just-a-name"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startFixture(t, filepath.Join(t.TempDir(), "state"))
			defer f.close()
			r := httptest.NewRequest(http.MethodPost, "/v1/pairings", strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer secret")
			r.Header.Set("X-MCPicnic-Owner", "owner")
			w := httptest.NewRecorder()
			handler(f.manager, "secret").ServeHTTP(w, r)
			if tc.want == "" {
				if w.Code != 400 || len(f.devices) != 0 {
					t.Fatalf("invalid email started pairing or returned %d", w.Code)
				}
				return
			}
			if w.Code != 201 || len(f.devices) != 1 || f.devices[0].deviceName != tc.want {
				t.Fatalf("unexpected pairing name or HTTP status %d", w.Code)
			}
		})
	}
}

func TestPairingPayloadIsolatedPerDevice(t *testing.T) {
	baseline := proto.CloneOf(store.DeviceProps)
	t.Cleanup(func() {
		if !proto.Equal(baseline, store.DeviceProps) {
			t.Fatal("registration modified shared device properties")
		}
	})
	for _, name := range []string{"MCPicnic (one@example.org)", "MCPicnic (two@example.org)", "MCPicnic"} {
		t.Run(name, func(t *testing.T) {
			dev, err := openDevice(context.Background(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer dev.Close()
			t.Parallel()
			d := dev.(*whatsappDevice)
			if err := d.setPairingName(name); err != nil {
				t.Fatal(err)
			}
			p := d.client.GetClientPayload()
			var props waCompanionReg.DeviceProps
			if err := proto.Unmarshal(p.GetDevicePairingData().GetDeviceProps(), &props); err != nil {
				t.Fatal(err)
			}
			want := proto.CloneOf(baseline)
			want.Os = proto.String(name)
			if !proto.Equal(&props, want) {
				t.Fatal("registration lost device-specific name or altered other properties")
			}

			jid := types.NewJID("12345", types.DefaultUserServer)
			d.client.Store.ID = &jid
			if login := d.client.GetClientPayload(); login.DevicePairingData != nil || !proto.Equal(login, d.client.Store.GetClientPayload()) {
				t.Fatal("reconnect changed login payload")
			}
		})
	}
}
