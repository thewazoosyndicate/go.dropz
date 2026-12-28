package ble

import (
	"context"
	"fmt"

	"github.com/godbus/dbus/v5"
)

// hearStillCameras makes BlueZ pass on advertisements that repeat. It drops
// them otherwise, and a camera lying still on a table looks out of range.
// The driver's own scan has no such option; BlueZ merges those of all clients.
func hearStillCameras() (func(), error) {
	// Discovery belongs to its connection: closing this one ends ours only
	bus, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, fmt.Errorf("system D-Bus: %w", err)
	}
	adapter := bus.Object("org.bluez", "/org/bluez/hci0")
	// StartDiscovery can hang on an adapter that was just switched off
	ctx, cancel := context.WithTimeout(context.Background(), scanStopTimeout/2)
	defer cancel()
	err = adapter.CallWithContext(ctx, "org.bluez.Adapter1.SetDiscoveryFilter", 0,
		map[string]interface{}{"Transport": "le", "DuplicateData": true}).Err
	if err == nil {
		err = adapter.CallWithContext(ctx, "org.bluez.Adapter1.StartDiscovery", 0).Err
	}
	if err != nil {
		_ = bus.Close()
		return nil, err
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), scanStopTimeout/2)
		defer cancel()
		_ = adapter.CallWithContext(ctx, "org.bluez.Adapter1.StopDiscovery", 0).Err
		_ = bus.Close()
	}, nil
}

// endDiscovery ends what the driver left running. When another program makes
// BlueZ restart its discovery, the driver gives up without ending its own, and
// every later scan fails with "already in progress".
func endDiscovery() {
	// The driver uses this shared connection, and discovery belongs to it
	bus, err := dbus.SystemBus()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), scanStopTimeout/2)
	defer cancel()
	_ = bus.Object("org.bluez", "/org/bluez/hci0").CallWithContext(ctx, "org.bluez.Adapter1.StopDiscovery", 0).Err
}
