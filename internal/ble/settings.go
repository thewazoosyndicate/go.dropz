package ble

import (
	"errors"
	"fmt"
)

// ErrSettingRejected is an answer from the camera, as opposed to a dead link.
var ErrSettingRejected = errors.New("not accepted by the camera")

// settingBytesToInt64 decodes a big-endian setting value of any length 1..8.
func settingBytesToInt64(v []byte) (int64, bool) {
	if len(v) == 0 || len(v) > 8 {
		return 0, false
	}
	var out int64
	for _, b := range v {
		out = out<<8 | int64(b)
	}
	return out, true
}

// settingInt64ToBytes encodes a value in the wire format of the setting.
// Unknown settings default to 1 byte, the format of 56 of the 59 settings.
func settingInt64ToBytes(id uint16, v int64) []byte {
	size := 1
	if def, ok := SettingDefs[id]; ok && def.Format == "int64ub" {
		size = 8
	}
	out := make([]byte, size)
	for i := size - 1; i >= 0; i-- {
		out[i] = byte(v)
		v >>= 8
	}
	return out
}

// GetSettingValues queries current values.
// Empty ids means all settings.
func (m *Manager) GetSettingValues(macAddress string, ids []uint16) (map[uint16]int64, error) {
	entries, err := m.queryIDs(macAddress, queryGetSettings, ids)
	if err != nil {
		return nil, fmt.Errorf("get setting values: %w", err)
	}
	values := make(map[uint16]int64, len(entries))
	for _, e := range entries {
		if v, ok := settingBytesToInt64(e.value); ok {
			values[e.id] = v
		}
	}
	return values, nil
}

// GetSettingCapabilities queries the options the camera supports right now.
// This is the authority on per-model and per-state support: never gate on a
// static table. Empty ids means all settings.
func (m *Manager) GetSettingCapabilities(macAddress string, ids []uint16) (map[uint16][]int64, error) {
	entries, err := m.queryIDs(macAddress, queryGetCapabilities, ids)
	if err != nil {
		return nil, fmt.Errorf("get setting capabilities: %w", err)
	}
	caps := make(map[uint16][]int64)
	for _, e := range entries {
		if v, ok := settingBytesToInt64(e.value); ok {
			caps[e.id] = append(caps[e.id], v)
		}
	}
	return caps, nil
}

// SetSetting writes one setting value (TLV on GP-0074).
// Status 2 means the camera rejected the option in its current state.
func (m *Manager) SetSetting(macAddress string, id uint16, value int64) error {
	status, err := m.writeSetting(macAddress, id, settingInt64ToBytes(id, value))
	if err != nil {
		return fmt.Errorf("set setting %d: %w", id, err)
	}
	switch status {
	case 0:
		return nil
	case 2:
		return fmt.Errorf("%w: not available with its current settings", ErrSettingRejected)
	default:
		return fmt.Errorf("%w: status %d", ErrSettingRejected, status)
	}
}
