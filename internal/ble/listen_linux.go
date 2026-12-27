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
