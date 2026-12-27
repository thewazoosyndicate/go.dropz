package ble

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dropz/dropz/internal/ble/tlv"
	"github.com/dropz/dropz/internal/model"
	"tinygo.org/x/bluetooth"
)

// errAlreadyConnected signals a no-op connect; callers treat it as success.
var errAlreadyConnected = errors.New("device already connected")

// ErrBluetoothUnavailable is returned by scan and connect operations when no
// working adapter exists; the app runs degraded instead of refusing to start.
// Aliased from model so the gRPC layer can map it without importing ble.
var ErrBluetoothUnavailable = model.ErrBluetoothUnavailable

// ErrBondRejected marks repeated link aborts against a camera that is still
// advertising: the camera is not serving our stored bond right now. On
// HERO13 that is the post-boot window of a busy bond store, not a lost
// bond, so callers must never forget the bond over it: forget + re-pair
// grows the camera's bond store until that window swallows every connect.
var ErrBondRejected = errors.New("camera refused the stored BLE bond")

// ErrNoAnswer marks a camera that never came up on Bluetooth: off, away, or
// too deep asleep.
var ErrNoAnswer = errors.New("camera did not answer over Bluetooth")

// errBondNotAccepted ends a pairing the user did not confirm in time.
var errBondNotAccepted = errors.New("pairing was not accepted on this computer")

// ErrConnectStalled marks a connect the driver never returned from within
// ConnectWatchdog. The attempt is abandoned, not cancelled: the goroutine is
// left parked in the driver and reaps itself if it ever returns. Callers get
// their session and the connect gate back, which is the point.
var ErrConnectStalled = errors.New("BLE connect stalled in the driver")

// errConnectAbandoned is returned by a late connect that completed after its
// caller gave up; the attempt tears down whatever it built.
var errConnectAbandoned = errors.New("connect abandoned by watchdog")
var errDroppedMidSetup = errors.New("connection dropped during setup")
var errConnectRefused = errors.New("camera refused the connection")

const (
	bondRejectAbortThreshold = 3               // whole connect calls, not attempts
	bondRejectSeenWindow     = 2 * time.Minute // camera must still be advertising
)

const (
	responseTimeout     = 5 * time.Second  // per-command TLV response wait
	fragmentTimeout     = 10 * time.Second // stale multi-packet message cleanup
	connectAttempts     = 3
	silentAfter         = 20 * time.Second // an advertising camera links within 5s
	cameraReadyAttempts = 10               // GetHardwareInfo polls after connect
	scanRetryBackoff    = 2 * time.Second  // wait after a failed adapter scan
)

// conn holds the per-device connection state. Each device gets its own
// fragment collector and response tracker so concurrent traffic from two
// cameras can never collide on command IDs.
type conn struct {
	device *bluetooth.Device
	model  atomic.Int32 // 0 until the advertisement or the hardware info told
	// Set once per connection by detectIDWidth, read by every sender
	wideIDs atomic.Bool
	chars   map[string]bluetooth.DeviceCharacteristic
	tracker *tlv.ResponseTracker
	// Run at teardown: BlueZ keeps a subscription across reconnects, and a
	// leaked one delivers every notification twice.
	unsubscribe []func()
}

// Manager provides a clean, simple BLE interface for GoPro devices
// following the OpenGoPro BLE specification exactly
type Manager struct {
	adapter           *bluetooth.Adapter
	discoveredDevices map[string]*Device // discovered devices during scanning
	conns             map[string]*conn   // active connections by MAC address
	mutex             sync.RWMutex
	log               *slog.Logger

	ready          atomic.Bool   // adapter enabled at least once
	scanStopped    chan struct{} // closed when the running scan ends; nil while idle
	stopping       sync.Mutex    // held around the driver's StopScan
	listeningSince time.Time     // zero while the scan is paused
	adapterProblem string
	adapterChanged func()

	// Connect gate. Counted, not a single channel: status checks and syncs
	// connect concurrently, and an overwritten channel strands the scanner
	// forever on a channel nobody will close.
	connectingCount   int
	connectingDone    chan struct{}                                        // non-nil while connectingCount > 0
	metadataCallback  MetadataUpdateFunc                                   // callback for metadata updates during connection
	statusCallback    func(macAddress string, statusID byte, value []byte) // push notification callback
	sessions          map[string]bool                                      // addresses with an active logical session
	lingering         map[string]*time.Timer                               // links kept open after their session
	connectAborts     map[string]int                                       // consecutive fully-aborted connect calls per address
	skipPairingFinish bool                                                 // diagnostic: bond without RequestPairingFinish
	skipBond          bool                                                 // diagnostic: no explicit D-Bus bond (the macOS path)

	// Persistence for connectAborts. The counter is what makes the
	// bond-reject heuristic reachable, and it used to live only in memory:
	// every backend restart reset it, so a camera that aborted once or twice
	// per run never reached the threshold however long it had been failing.
	abortsLoad func(macAddress string) int
	abortsSave func(macAddress string, count int)

	// Addresses whose watchdog-abandoned connect is still parked in the
	// driver. While an address is parked, new connects to it fail fast:
	// the parked goroutine still owns the conn-map entry and the eventual
	// teardown for that camera, and letting a fresh attempt interleave with
	// it hands callers a connection the late teardown then destroys.
	parkedConnects map[string]struct{}

	// Whether a full connect may set the camera clock
	setClock func() bool
}

// isParked reports whether a watchdog-abandoned connect still owns the address.
func (m *Manager) isParked(macAddress string) bool {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	_, ok := m.parkedConnects[macAddress]
	return ok
}

// setParked claims or releases an address for an abandoned connect attempt.
func (m *Manager) setParked(macAddress string, parked bool) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if parked {
		m.parkedConnects[macAddress] = struct{}{}
	} else {
		delete(m.parkedConnects, macAddress)
	}
}

// SetSkipBond makes ConnectForPairing skip the explicit D-Bus bond, leaving
// encryption to whatever the peer demands, which is how macOS always runs.
// Diagnostic only (ble-probe).
func (m *Manager) SetSkipBond(skip bool) {
	m.mutex.Lock()
	m.skipBond = skip
	m.mutex.Unlock()
}

// SetSkipPairingFinish makes ConnectForPairing bond without sending
// RequestPairingFinish. Diagnostic only (ble-probe): reproduces a bond
// the camera never saw finished, to observe when it drops it.
func (m *Manager) SetSkipPairingFinish(skip bool) {
	m.mutex.Lock()
	m.skipPairingFinish = skip
	m.mutex.Unlock()
}

// TryAcquireSession claims exclusive use of one camera for a logical BLE
// session (connect, operate, disconnect). Two concurrent sessions to the
// same device collide in BlueZ ("In Progress") and one side's teardown
// sleeps the camera under the other, so every session type must hold this.
// Returns the release func and true, or nil and false when busy.
func (m *Manager) TryAcquireSession(macAddress string) (func(), bool) {
	release, resumed, ok := m.claimSession(macAddress)
	if resumed {
		// Made for settings, it lacks what other sessions need
		_ = m.DisconnectQuietly(macAddress)
	}
	return release, ok
}

// claimSession also takes over a lingering link; resumed reports there was one.
func (m *Manager) claimSession(macAddress string) (release func(), resumed, ok bool) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.sessions[macAddress] {
		return nil, false, false
	}
	m.sessions[macAddress] = true
	if timer := m.lingering[macAddress]; timer != nil {
		timer.Stop()
		delete(m.lingering, macAddress)
		resumed = true
	}
	return func() {
		m.mutex.Lock()
		delete(m.sessions, macAddress)
		m.mutex.Unlock()
	}, resumed, true
}

// AcquireSession waits out a short-lived holder, up to the timeout.
func (m *Manager) AcquireSession(macAddress string, timeout time.Duration) (func(), error) {
	return waitSession(macAddress, timeout, func() (func(), bool) { return m.TryAcquireSession(macAddress) })
}

// AcquireSettingsSession is AcquireSession for a settings session, which
// continues on the link the last one left behind with Linger.
func (m *Manager) AcquireSettingsSession(macAddress string, timeout time.Duration) (func(), error) {
	return waitSession(macAddress, timeout, func() (func(), bool) {
		release, _, ok := m.claimSession(macAddress)
		return release, ok
	})
}

func waitSession(macAddress string, timeout time.Duration, try func() (func(), bool)) (func(), error) {
	deadline := time.Now().Add(timeout)
	for {
		if release, ok := try(); ok {
			return release, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("camera %s is busy with another BLE session", macAddress)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Linger keeps a settings link open after its session: connecting is most of
// what the user waits for. Call it before releasing the session. Any other
// session ends the link when it starts.
func (m *Manager) Linger(macAddress string, d time.Duration) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.conns[macAddress] == nil {
		return
	}
	m.lingering[macAddress] = time.AfterFunc(d, func() {
		if release, ok := m.TryAcquireSession(macAddress); ok {
			release()
		}
	})
}

// NewManager creates a manager for an adapter that Enable, or Scan on its own,
// brings up later. Until then, and always with a nil adapter, connecting
// returns ErrBluetoothUnavailable so the rest of the app runs without Bluetooth.
func NewManager(adapter *bluetooth.Adapter, log *slog.Logger) *Manager {
	m := &Manager{
		adapter:           adapter,
		discoveredDevices: make(map[string]*Device),
		conns:             make(map[string]*conn),
		sessions:          make(map[string]bool),
		lingering:         make(map[string]*time.Timer),
		connectAborts:     make(map[string]int),
		parkedConnects:    make(map[string]struct{}),
		setClock:          func() bool { return true },
		log:               log.With("component", "ble"),
	}
	if adapter != nil {
		// macOS only, watchLink does it on Linux. Our own teardown drops conn
		// state before device.Disconnect, so a disconnect that still has conn
		// state is the camera dropping the link.
		adapter.SetConnectionStateHandler(func(device bluetooth.Device, state bluetooth.ConnectionState) {
			if state.Connected {
				return
			}
			addr := device.Address.String()
			if c := m.getConn(addr); c != nil {
				// Not on the driver's own goroutine: the teardown calls it back
				go m.linkLost(addr, c)
			}
		})
	}
	return m
}

// Enable brings the adapter up.
func (m *Manager) Enable() error {
	if m.adapter == nil {
		return ErrBluetoothUnavailable
	}
	if err := m.adapter.Enable(); err != nil {
		return err
	}
	m.ready.Store(true)
	return nil
}

// Available reports whether a Bluetooth adapter came up.
func (m *Manager) Available() bool {
	return m.ready.Load()
}

// newConn creates the per-device connection state and wires push
// notifications (0x93) through to the manager-level status callback.
func (m *Manager) newConn(macAddress string, device *bluetooth.Device) *conn {
	c := &conn{
		device:  device,
		chars:   make(map[string]bluetooth.DeviceCharacteristic),
		tracker: tlv.NewResponseTracker(),
	}
	m.mutex.RLock()
	if dev, ok := m.discoveredDevices[macAddress]; ok {
		c.model.Store(int32(dev.ModelID))
	}
	m.mutex.RUnlock()
	c.tracker.SetLogger(m.log.With("ble_addr", macAddress))
	c.tracker.SetPushHandler(func(addr string, msg *tlv.TLVMessage) {
		m.mutex.RLock()
		cb := m.statusCallback
		m.mutex.RUnlock()
		if cb == nil {
			return
		}
		// Async: the handler runs under the tracker's lock on the
		// notification goroutine, and the callback persists to the store;
		// doing that inline blocks command routing for the whole write.
		// Pushes are low-rate (battery), so a goroutine per message is fine.
		go func() {
			for id, value := range statusMap(parseTLV(msg.Payload, msg.CommandID == tlv.AsyncStatusWide)) {
				cb(macAddress, id, value)
			}
		}()
	})
	return c
}

// getConn returns the connection for a device, if any.
func (m *Manager) getConn(macAddress string) *conn {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return m.conns[macAddress]
}

// IsConnected checks if a device has an active BLE connection
func (m *Manager) IsConnected(macAddress string) bool {
	return m.getConn(macAddress) != nil
}

// SetAbortsStore wires the consecutive-abort counter to durable storage so it
// survives a backend restart. Both funcs are called without the manager lock
// held; either may be nil, leaving the counter in memory only.
func (m *Manager) SetAbortsStore(load func(macAddress string) int, save func(macAddress string, count int)) {
	m.mutex.Lock()
	m.abortsLoad = load
	m.abortsSave = save
	m.mutex.Unlock()
}

// SetMetadataCallback sets the callback for metadata updates
func (m *Manager) SetMetadataCallback(callback MetadataUpdateFunc) {
	m.mutex.Lock()
	m.metadataCallback = callback
	m.mutex.Unlock()
}

// SetStatusCallback sets the callback for push notification status updates
func (m *Manager) SetStatusCallback(cb func(macAddress string, statusID byte, value []byte)) {
	m.mutex.Lock()
	m.statusCallback = cb
	m.mutex.Unlock()
}

// Stop stops the BLE manager
func (m *Manager) Stop() error {
	m.log.Debug("Stopping BLE manager")

	m.stopScan()

	m.mutex.RLock()
	addresses := make([]string, 0, len(m.conns))
	lingering := make(map[string]bool)
	for macAddress := range m.conns {
		addresses = append(addresses, macAddress)
		lingering[macAddress] = m.lingering[macAddress] != nil
	}
	m.mutex.RUnlock()

	for _, macAddress := range addresses {
		disconnect := m.Disconnect
		if lingering[macAddress] {
			// The user may be filming with the settings just made
			disconnect = m.DisconnectQuietly
		}
		if err := disconnect(macAddress); err != nil {
			m.log.Warn("Failed to disconnect", "ble_addr", macAddress, "err", err)
		}
	}

	m.log.Debug("BLE manager stopped")
	return nil
}

// SetClockPolicy decides, at each full connect, whether to set the camera's
// clock. Call before the first connect.
func (m *Manager) SetClockPolicy(allowed func() bool) {
	m.setClock = allowed
}
