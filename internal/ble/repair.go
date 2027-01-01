package ble

import (
	"errors"
	"time"
)

// heardAgainTimeout bounds the wait for a forgotten camera's advertisement.
const heardAgainTimeout = 20 * time.Second

// ForgetForPairing drops the stored bond, which BlueZ would otherwise keep
// using instead of pairing. BlueZ forgets the camera with it and cannot connect
// before it has heard it again.
func (m *Manager) ForgetForPairing(macAddress string) error {
	m.log.Info("Replacing a pairing the camera refuses", "ble_addr", macAddress)
	if err := m.ForgetDevice(macAddress); err != nil {
		return err
	}
	forgotten := time.Now()
	for time.Since(forgotten) < heardAgainTimeout {
		m.mutex.RLock()
		dev := m.discoveredDevices[macAddress]
		heard := dev != nil && dev.LastSeen.After(forgotten)
		m.mutex.RUnlock()
		if heard {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("the camera was not heard again, keep its pairing screen open and try again")
}
