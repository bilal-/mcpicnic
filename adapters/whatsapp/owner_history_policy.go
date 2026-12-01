package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"

	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waWa6"
	"google.golang.org/protobuf/proto"
)

// The owner chooses this policy before the QR is issued. A legacy record's
// zero value does not authorize importing or storing pairing history.
type ownerHistoryPolicy struct {
	Catalogue bool `json:"catalogue"`
	TextDays  int  `json:"text_days"`
}

func (p *ownerHistoryPolicy) UnmarshalJSON(data []byte) error {
	// Omitting history preserves the legacy off setting. An explicit choice
	// must supply both fields, with the same types accepted by the owner UI.
	var choices struct {
		Catalogue *bool `json:"catalogue"`
		TextDays  *int  `json:"text_days"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&choices); err != nil {
		return err
	}
	if choices.Catalogue == nil || choices.TextDays == nil {
		return invalid
	}
	value := ownerHistoryPolicy{Catalogue: *choices.Catalogue, TextDays: *choices.TextDays}
	if !value.valid() {
		return invalid
	}
	*p = value
	return nil
}

func (p ownerHistoryPolicy) valid() bool {
	return p.TextDays == 0 || p.Catalogue && (p.TextDays == 7 || p.TextDays == 30)
}

type ownerHistoryDevice interface {
	configureOwnerHistory(context.Context, ownerHistoryPolicy) error
	disableOwnerHistory(context.Context) error
}

func (m *manager) openConnection(ctx context.Context, dir string, policy ownerHistoryPolicy) (device, error) {
	dev, err := m.open(ctx, dir)
	if err != nil {
		return nil, err
	}
	if hd, ok := dev.(ownerHistoryDevice); ok {
		err = hd.configureOwnerHistory(ctx, policy)
	} else if policy.Catalogue {
		err = errProvider
	}
	if err != nil {
		dev.Close()
		return nil, err
	}
	return dev, nil
}

func (d *whatsappDevice) configureOwnerHistory(ctx context.Context, policy ownerHistoryPolicy) error {
	if !policy.valid() {
		return invalid
	}
	if !policy.Catalogue {
		return d.disableOwnerHistory(ctx)
	}
	d.ownerHistoryPolicy.Store(&policy)
	return nil
}

func (m *manager) disableHistory(ctx context.Context, owner, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if m.closed || e.record.Owner != owner || e.record.ID != id || e.record.State != "paired" {
			continue
		}
		hd, ok := e.device.(ownerHistoryDevice)
		if !ok {
			if e.record.History.Catalogue {
				return errProvider
			}
			return nil
		}
		// Persist the opt-out first. If the process stops mid-purge, restore
		// finishes the purge before reconnecting or serving assistant requests.
		r := e.record
		r.History = ownerHistoryPolicy{}
		if err := save(filepath.Join(m.root, r.ID), r); err != nil {
			return err
		}
		e.record = r
		e.pair.History = r.History
		return hd.disableOwnerHistory(ctx)
	}
	return errMissing
}

// whatsmeow's global registration template is shared by every account. Edit
// only this fresh registration's serialized props. Reconnects use login data.
func (d *whatsappDevice) clientPayload() *waWa6.ClientPayload {
	payload := d.client.Store.GetClientPayload()
	policy := d.ownerHistoryPolicy.Load()
	reg := payload.GetDevicePairingData()
	if reg == nil || policy == nil || !policy.Catalogue {
		return payload
	}
	var props waCompanionReg.DeviceProps
	if proto.Unmarshal(reg.GetDeviceProps(), &props) != nil || props.HistorySyncConfig == nil {
		return payload
	}
	props.RequireFullSync = proto.Bool(true)
	config := props.HistorySyncConfig
	config.FullSyncDaysLimit = proto.Uint32(30)
	config.RecentSyncDaysLimit = proto.Uint32(30)
	config.FullSyncSizeMbLimit = proto.Uint32(32)
	// The size field is the requested aggregate full sync. The separate
	// compressed and expanded limits continue to apply to each bundle.
	if raw, err := proto.Marshal(&props); err == nil {
		reg.DeviceProps = raw
	}
	return payload
}
