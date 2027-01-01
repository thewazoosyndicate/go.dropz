//go:build darwin

package ble

import "tinygo.org/x/bluetooth"

// notify calls receive with each value the characteristic sends. Nothing to
// stop: the link going down ends it, and asking can wait 10s on a dead link.
func (m *Manager) notify(_ string, char bluetooth.DeviceCharacteristic, receive func([]byte)) (stop func(), err error) {
	return func() {}, char.EnableNotifications(receive)
}

// watchLink has nothing to add: the driver reports dropped links itself.
func (m *Manager) watchLink(string, *conn) (stop func()) { return func() {} }

// CoreBluetooth does not tell why a link ended.
func forgetDropReason(string)     {}
func dropReason(string) string    { return "" }
func droppedOverBond(string) bool { return false }
