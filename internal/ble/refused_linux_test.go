//go:build linux

package ble

import (
	"testing"
	"time"

	"github.com/dropz/dropz/internal/model"
	"github.com/godbus/dbus/v5"
	"tinygo.org/x/bluetooth"
)

// hangUp plays what BlueZ sends when a camera ends a link.
func hangUp(t *testing.T, macAddress, reason string, lost func()) {
	t.Helper()
	path := bluezDevicePath(macAddress)
	previous := [3]any{notifications.routes, notifications.links, notifications.reasons}
	notifications.routes = map[dbus.ObjectPath]func([]byte){}
	notifications.links = map[dbus.ObjectPath]func(){path: lost}
	notifications.reasons = map[dbus.ObjectPath]string{}
	t.Cleanup(func() {
		notifications.routes, _ = previous[0].(map[dbus.ObjectPath]func([]byte))
		notifications.links, _ = previous[1].(map[dbus.ObjectPath]func())
		notifications.reasons, _ = previous[2].(map[dbus.ObjectPath]string)
	})
	signals := make(chan *dbus.Signal, 2)
	signals <- &dbus.Signal{Path: path, Name: bluezDevice + ".Disconnected", Body: []any{"org.bluez.Reason." + reason, ""}}
	signals <- &dbus.Signal{Path: path, Name: "org.freedesktop.DBus.Properties.PropertiesChanged",
		Body: []any{bluezDevice, map[string]dbus.Variant{"Connected": dbus.MakeVariant(false)}, []string{}}}
	close(signals)
	notifications.deliver(signals)
}

func TestHangUpOverTheBondIsTold(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	for reason, refused := range map[string]bool{"Authentication": true, "Timeout": false, "Remote": false} {
		t.Run(reason, func(t *testing.T) {
			m := newDegradedManager()
			c := m.newConn(addr, &bluetooth.Device{})
			m.conns[addr] = c
			hangUp(t, addr, reason, func() { m.linkLost(addr, c) })

			select {
			case <-c.gone:
			case <-time.After(time.Second):
				t.Fatal("whoever waits for the camera's services would wait on")
			}
			if got := m.bondRefused(addr, errDroppedMidSetup); got != refused {
				t.Errorf("refused = %v", got)
			}
			count, _ := m.currentAborts(addr)
			if (model.CameraMetadata{ConnectAborts: count}).BondRefused() != refused {
				t.Errorf("remembered as %d aborts", count)
			}
		})
	}
}
