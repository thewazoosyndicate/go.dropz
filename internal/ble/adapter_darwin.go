//go:build darwin

package ble

import "time"

// CoreBluetooth reports a camera once per scan. Without new scans it would
// look out of range after the inactivity timeout, while sitting right here.
const rescanEvery = 15 * time.Second

// enableAdapter runs before every scan: it is the only way the driver tells
// that Bluetooth was switched off, and it returns at once when it is on.
func (m *Manager) enableAdapter() error {
	return m.Enable()
}
