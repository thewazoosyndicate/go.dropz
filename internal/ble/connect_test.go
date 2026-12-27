package ble

import (
	"errors"
	"testing"

	"tinygo.org/x/bluetooth"
)

func TestCheckConnected(t *testing.T) {
	if err := checkConnected(bluetooth.Device{}, nil); !errors.Is(err, errConnectRefused) {
		t.Errorf("empty device: err = %v, want errConnectRefused", err)
	}
	failed := errors.New("failed")
	if err := checkConnected(bluetooth.Device{}, failed); !errors.Is(err, failed) {
		t.Errorf("err = %v, want the original", err)
	}
	addr, err := parseAddress(testAddress)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkConnected(bluetooth.Device{Address: addr}, nil); err != nil {
		t.Errorf("connected device: err = %v", err)
	}
}
