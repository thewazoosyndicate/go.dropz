package ble

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

// Without an adapter the manager must fail soft: sentinel errors, no panics.
func TestDegradedManagerWithoutAdapter(t *testing.T) {
	m := NewManager(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if m.Available() {
		t.Error("Available() = true with nil adapter")
	}

	err := m.StartScanningWithCallback(context.Background(), nil)
	if !errors.Is(err, ErrBluetoothUnavailable) {
		t.Errorf("StartScanningWithCallback err = %v, want ErrBluetoothUnavailable", err)
	}

	if err := m.StopScanning(); err != nil {
		t.Errorf("StopScanning err = %v, want nil", err)
	}

	_, err = m.connectGATT("AA:BB:CC:DD:EE:FF", gattProfile{})
	if !errors.Is(err, ErrBluetoothUnavailable) {
		t.Errorf("connectGATT err = %v, want ErrBluetoothUnavailable", err)
	}
}

// While a watchdog-abandoned attempt is parked in the driver, new connects
// to that address must fail fast instead of interleaving with it.
func TestParkedConnectFailsFast(t *testing.T) {
	m := NewManager(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	const addr = "AA:BB:CC:DD:EE:FF"

	m.setParked(addr, true)
	_, err := m.connectGATT(addr, gattProfile{})
	if !errors.Is(err, ErrConnectStalled) {
		t.Errorf("parked connectGATT err = %v, want ErrConnectStalled", err)
	}

	// The reaper releases the address; connects reach the adapter again.
	m.setParked(addr, false)
	_, err = m.connectGATT(addr, gattProfile{})
	if !errors.Is(err, ErrBluetoothUnavailable) {
		t.Errorf("released connectGATT err = %v, want ErrBluetoothUnavailable", err)
	}
}

func newDegradedManager() *Manager {
	return NewManager(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// An attempt that never returns frees its caller and keeps the address
// parked until it does return.
func TestWatchConnectParksStalledAttempt(t *testing.T) {
	m := newDegradedManager()
	const addr = "AA:BB:CC:DD:EE:FF"
	release := make(chan struct{})

	_, err := m.watchConnect(addr, 10*time.Millisecond, func(h *handoff) (time.Time, error) {
		<-release
		if h.deliver() {
			t.Error("abandoned attempt still claimed delivery")
		}
		return time.Time{}, errConnectAbandoned
	})
	if !errors.Is(err, ErrConnectStalled) {
		t.Fatalf("err = %v, want ErrConnectStalled", err)
	}
	if !m.isParked(addr) {
		t.Error("address not parked while the attempt is stuck")
	}

	close(release)
	for deadline := time.Now().Add(2 * time.Second); m.isParked(addr); {
		if time.Now().After(deadline) {
			t.Fatal("address never released")
		}
		time.Sleep(time.Millisecond)
	}
}

// A link that comes up just before the watchdog fires belongs to the caller:
// reporting it as stalled leaked a connection nobody would ever close.
func TestWatchConnectDeliversLateSuccess(t *testing.T) {
	m := newDegradedManager()
	const addr = "AA:BB:CC:DD:EE:FF"
	want := time.Now()

	got, err := m.watchConnect(addr, 10*time.Millisecond, func(h *handoff) (time.Time, error) {
		if !h.deliver() {
			t.Error("deliver lost with no watchdog fired")
		}
		time.Sleep(50 * time.Millisecond)
		return want, nil
	})
	if err != nil || !got.Equal(want) {
		t.Errorf("got %v, %v; want the attempt's own result", got, err)
	}
	if m.isParked(addr) {
		t.Error("delivered connect left the address parked")
	}
}
