package power

import (
	"fmt"

	"github.com/godbus/dbus/v5"
)

// From gnome-session; 8 would also keep the screen on
const gnomeInhibitSuspend = uint32(4)

func inhibit(reason string) (func(), error) {
	// A connection of our own: closing it, or dying, lifts the block
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("session bus: %w", err)
	}
	gnome := bus.Object("org.gnome.SessionManager", "/org/gnome/SessionManager").
		Call("org.gnome.SessionManager.Inhibit", 0, "dropz", uint32(0), reason, gnomeInhibitSuspend)
	if gnome.Err == nil {
		return func() { _ = bus.Close() }, nil
	}
	// KDE, Xfce and others
	other := bus.Object("org.freedesktop.PowerManagement", "/org/freedesktop/PowerManagement/Inhibit").
		Call("org.freedesktop.PowerManagement.Inhibit.Inhibit", 0, "dropz", reason)
	if other.Err == nil {
		return func() { _ = bus.Close() }, nil
	}
	_ = bus.Close()
	return nil, fmt.Errorf("no desktop service took the request: %w; %w", gnome.Err, other.Err)
}
