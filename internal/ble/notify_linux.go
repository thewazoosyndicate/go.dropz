//go:build linux

package ble

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
	"tinygo.org/x/bluetooth"
)

const gattCharacteristic = "org.bluez.GattCharacteristic1"

// notifications receives characteristic values on a D-Bus connection of its
// own. The one tinygo shares starts a goroutine for every signal it cannot
// hand over at once, so the packets of a long answer arrive shuffled.
var notifications notifyBus

type notifyBus struct {
	mu     sync.Mutex
	bus    *dbus.Conn
	routes map[dbus.ObjectPath]func([]byte)
}

// notify calls receive with each value the characteristic sends, in order,
// until stop.
func (m *Manager) notify(macAddress string, char bluetooth.DeviceCharacteristic, receive func([]byte)) (stop func(), err error) {
	bus, err := notifications.open()
	if err != nil {
		return nil, err
	}
	path, err := characteristicPath(bus, macAddress, char.UUID().String())
	if err != nil {
		return nil, err
	}
	notifications.route(path, receive)
	object := bus.Object("org.bluez", path)
	if err := object.Call(gattCharacteristic+".StartNotify", 0).Err; err != nil {
		notifications.route(path, nil)
		return nil, err
	}
	return func() {
		notifications.route(path, nil)
		if err := object.Call(gattCharacteristic+".StopNotify", 0).Err; err != nil {
			m.log.Debug("Unsubscribe failed", "ble_addr", macAddress, "err", err)
		}
	}, nil
}

func (n *notifyBus) open() (*dbus.Conn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.bus != nil && n.bus.Connected() {
		return n.bus, nil
	}
	bus, err := dbus.ConnectSystemBus(dbus.WithSignalHandler(dbus.NewSequentialSignalHandler()))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to system D-Bus: %w", err)
	}
	if err := bus.AddMatchSignal(
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
		dbus.WithMatchArg(0, gattCharacteristic),
	); err != nil {
		_ = bus.Close()
		return nil, err
	}
	signals := make(chan *dbus.Signal, 64)
	bus.Signal(signals)
	n.bus, n.routes = bus, make(map[dbus.ObjectPath]func([]byte))
	go n.deliver(signals)
	return bus, nil
}

func (n *notifyBus) route(path dbus.ObjectPath, receive func([]byte)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if receive == nil {
		delete(n.routes, path)
	} else {
		n.routes[path] = receive
	}
}

func (n *notifyBus) deliver(signals <-chan *dbus.Signal) {
	for signal := range signals {
		value, ok := changedValue(signal)
		if !ok {
			continue
		}
		n.mu.Lock()
		receive := n.routes[signal.Path]
		n.mu.Unlock()
		if receive != nil {
			receive(value)
		}
	}
}

func changedValue(signal *dbus.Signal) ([]byte, bool) {
	if len(signal.Body) < 2 || signal.Body[0] != gattCharacteristic {
		return nil, false
	}
	changes, ok := signal.Body[1].(map[string]dbus.Variant)
	if !ok {
		return nil, false
	}
	value, ok := changes["Value"].Value().([]byte)
	return value, ok
}

// characteristicPath looks up what tinygo knows but does not tell.
func characteristicPath(bus *dbus.Conn, macAddress, uuid string) (dbus.ObjectPath, error) {
	var objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := bus.Object("org.bluez", "/").Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objects); err != nil {
		return "", err
	}
	device := string(bluezDevicePath(macAddress)) + "/"
	for path, interfaces := range objects {
		if props, ok := interfaces[gattCharacteristic]; ok && strings.HasPrefix(string(path), device) {
			if found, _ := props["UUID"].Value().(string); strings.EqualFold(found, uuid) {
				return path, nil
			}
		}
	}
	return "", errors.New("characteristic not known to BlueZ")
}
