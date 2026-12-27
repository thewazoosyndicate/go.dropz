//go:build darwin

package ble

import (
	"fmt"
	"time"
)

// bondWindow is how long the user has to accept the system pairing dialog. It
// must fit in ConnectWatchdog together with the connect before it.
const bondWindow = 45 * time.Second

// pairViaDbus is a no-op on macOS: CoreBluetooth offers no pairing call.
func (m *Manager) pairViaDbus(string) error { return nil }

// waitForBond triggers pairing and waits for the user. CoreBluetooth pairs when
// an encrypted characteristic is read, and that read fails (after 10s, or with
// an authentication error) until the dialog is accepted.
func (m *Manager) waitForBond(macAddress string) error {
	deadline := time.Now().Add(bondWindow)
	for {
		_, _, err := m.GetWifiCredentials(macAddress)
		if err == nil {
			return nil
		}
		if m.getConn(macAddress) == nil || time.Now().After(deadline) {
			return fmt.Errorf("%w: %w", errBondNotAccepted, err)
		}
		m.log.Debug("Waiting for the pairing dialog", "ble_addr", macAddress, "err", err)
		time.Sleep(time.Second)
	}
}

// cancelConnect is not needed on macOS: the driver gives up on its own.
func cancelConnect(string) {}
