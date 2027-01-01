package ble

import (
	"testing"

	"tinygo.org/x/bluetooth"
)

type namedPayload struct{ bluetooth.AdvertisementPayload }

func (namedPayload) LocalName() string { return "GoPro 0711" }

func TestBootedIsNotOurOwnWakeUp(t *testing.T) {
	m := newDegradedManager()
	result := bluetooth.ScanResult{AdvertisementPayload: namedPayload{}}
	hear := func(on bool) Device {
		dev, _ := m.addDiscoveredDevice(result, AdvInfo{Valid: true, ProcessorOn: on})
		return dev
	}
	if hear(true).Booted {
		t.Error("first heard running: nobody knows since when")
	}
	hear(false)
	if !hear(true).Booted {
		t.Error("switched on, not noticed")
	}
	if hear(true).Booted {
		t.Error("told twice")
	}
	hear(false)
	for _, dev := range m.discoveredDevices {
		dev.linked = true
	}
	if hear(true).Booted {
		t.Error("our own connect woke it")
	}
}
