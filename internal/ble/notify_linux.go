//go:build linux

package ble

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"tinygo.org/x/bluetooth"
)

const (
	gattCharacteristic = "org.bluez.GattCharacteristic1"
	bluezDevice        = "org.bluez.Device1"
)

// notifications receives characteristic values on a D-Bus connection of its
// own. The one tinygo shares starts a goroutine for every signal it cannot
// hand over at once, so the packets of a long answer arrive shuffled.
var notifications notifyBus

type notifyBus struct {
	mu     sync.Mutex
	bus    *dbus.Conn
	routes map[dbus.ObjectPath]func([]byte)
	links  map[dbus.ObjectPath]func() // run once the device is disconnected
	// Why each link ended last, from BlueZ 5.83 on
	reasons map[dbus.ObjectPath]string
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

// watchLink reports the camera dropping the link, which tinygo does not on
// Linux: commands sent after that would each run into their timeout.
func (m *Manager) watchLink(macAddress string, c *conn) (stop func()) {
	if _, err := notifications.open(); err != nil {
		return func() {} // subscribing fails next, and says why
	}
	path := bluezDevicePath(macAddress)
	notifications.watch(path, func() { m.linkLost(macAddress, c) })
	return func() { notifications.watch(path, nil) }
}

// forgetDropReason also opens the bus, so that a link lost while it is still
// being made has its reason heard.
func forgetDropReason(macAddress string) {
	if _, err := notifications.open(); err != nil {
		return
	}
	notifications.mu.Lock()
	defer notifications.mu.Unlock()
	delete(notifications.reasons, bluezDevicePath(macAddress))
}

func dropReason(macAddress string) string {
	notifications.mu.Lock()
	defer notifications.mu.Unlock()
	return notifications.reasons[bluezDevicePath(macAddress)]
}

func droppedOverBond(macAddress string) bool {
	// The failed connect comes over the driver's bus, and may be first
	for range 10 {
		if reason := dropReason(macAddress); reason != "" {
			return reason == "Authentication"
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func (n *notifyBus) watch(path dbus.ObjectPath, lost func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if lost == nil {
		delete(n.links, path)
	} else {
		n.links[path] = lost
	}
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
	for _, changed := range []string{gattCharacteristic, bluezDevice} {
		if err := bus.AddMatchSignal(
			dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
			dbus.WithMatchMember("PropertiesChanged"),
			dbus.WithMatchArg(0, changed),
		); err != nil {
			_ = bus.Close()
			return nil, err
		}
	}
	if err := bus.AddMatchSignal(dbus.WithMatchInterface(bluezDevice), dbus.WithMatchMember("Disconnected")); err != nil {
		_ = bus.Close()
		return nil, err
	}
	signals := make(chan *dbus.Signal, 64)
	bus.Signal(signals)
	n.bus = bus
	n.routes = make(map[dbus.ObjectPath]func([]byte))
	n.links = make(map[dbus.ObjectPath]func())
	n.reasons = make(map[dbus.ObjectPath]string)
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
		// BlueZ sends it before Connected changes, so linkLost can read it
		if signal.Name == bluezDevice+".Disconnected" && len(signal.Body) > 0 {
			reason, _ := signal.Body[0].(string)
			n.mu.Lock()
			n.reasons[signal.Path] = strings.TrimPrefix(reason, "org.bluez.Reason.")
			n.mu.Unlock()
			continue
		}
		if connected, ok := changedProperty(signal, bluezDevice, "Connected").(bool); ok && !connected {
			n.mu.Lock()
			lost := n.links[signal.Path]
			n.mu.Unlock()
			if lost != nil {
				// Its teardown calls BlueZ, which must not hold up other cameras
				go lost()
			}
			continue
		}
		value, ok := changedProperty(signal, gattCharacteristic, "Value").([]byte)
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

// changedProperty is nil when the signal is not about that property.
func changedProperty(signal *dbus.Signal, iface, name string) any {
	if len(signal.Body) < 2 || signal.Body[0] != iface {
		return nil
	}
	changes, _ := signal.Body[1].(map[string]dbus.Variant)
	return changes[name].Value()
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
