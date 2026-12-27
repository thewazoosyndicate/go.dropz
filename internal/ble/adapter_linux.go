//go:build linux

package ble

import "time"

// BlueZ reports every advertisement change, no rescan needed.
const rescanEvery time.Duration = 0

// enableAdapter looks the adapter up once it exists; it may be plugged in late.
func (m *Manager) enableAdapter() error {
	if m.ready.Load() {
		return nil
	}
	return m.Enable()
}
