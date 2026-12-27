package ble

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"tinygo.org/x/bluetooth"
)

// Without an adapter the manager must fail soft: sentinel errors, no panics.
func TestDegradedManagerWithoutAdapter(t *testing.T) {
	m := NewManager(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if m.Available() {
		t.Error("Available() = true with nil adapter")
	}

	_, err := m.connectGATT("AA:BB:CC:DD:EE:FF", gattProfile{})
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

// Without an adapter the scan says why, and still ends with its context.
func TestScanWithoutAdapterReportsProblem(t *testing.T) {
	m := newDegradedManager()
	ctx, cancel := context.WithCancel(context.Background())
	reported := make(chan struct{}, 1)
	m.SetAdapterCallback(func() { reported <- struct{}{} })
	done := make(chan struct{})
	go func() { defer close(done); m.Scan(ctx, func(Device) {}) }()

	select {
	case <-reported:
	case <-time.After(2 * time.Second):
		t.Fatal("no problem reported")
	}
	if m.AdapterProblem() == "" {
		t.Error("AdapterProblem is empty")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Scan did not end with its context")
	}
}

func lingeringManager(addr string, d time.Duration) (*Manager, *conn) {
	m := newDegradedManager()
	c := m.newConn(addr, &bluetooth.Device{})
	m.conns[addr] = c
	release, _ := m.TryAcquireSession(addr)
	m.Linger(addr, d)
	release()
	return m, c
}

func TestSettingsSessionResumesLingeringLink(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	m, c := lingeringManager(addr, time.Hour)
	release, err := m.AcquireSettingsSession(addr, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if m.getConn(addr) != c {
		t.Error("the link was not kept")
	}
	if len(m.lingering) != 0 {
		t.Error("the link would still be closed under the session")
	}
}

func TestDroppedLinkFailsPendingCommands(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	m := newDegradedManager()
	c := m.newConn(addr, &bluetooth.Device{})
	m.conns[addr] = c
	answer := c.tracker.RegisterCommand(0x12)
	m.linkLost(addr, c)
	select {
	case msg := <-answer:
		if msg != nil {
			t.Error("got an answer from a dead link")
		}
	case <-time.After(time.Second):
		t.Fatal("command still waiting")
	}
	if m.IsConnected(addr) {
		t.Error("still counted as connected")
	}
}
