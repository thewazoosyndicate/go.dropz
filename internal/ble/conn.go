package ble

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dropz/dropz/internal/ble/tlv"
	"tinygo.org/x/bluetooth"
)

// beginConnecting raises the connect gate so the scanner waits before
// restarting; the returned release is idempotent and safe to defer.
// Counted rather than a single channel: status checks and syncs connect
// concurrently, and an overwritten channel strands the scanner forever.
func (m *Manager) beginConnecting() (release func()) {
	m.mutex.Lock()
	if m.connectingCount == 0 {
		m.connectingDone = make(chan struct{})
	}
	m.connectingCount++
	m.mutex.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mutex.Lock()
			m.connectingCount--
			if m.connectingCount == 0 {
				close(m.connectingDone)
				m.connectingDone = nil
			}
			m.mutex.Unlock()
		})
	}
}

// ConnectingDone returns a channel that is closed when all in-flight connect
// attempts have finished GATT setup, or nil when none are in flight.
// The scanner should wait on this before restarting to avoid BlueZ conflicts.
func (m *Manager) ConnectingDone() <-chan struct{} {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	if m.connectingDone == nil {
		return nil
	}
	return m.connectingDone
}

// gattProfile selects what one kind of session needs from the camera's GATT
// table: which services to walk, which characteristics to cache, and which
// to subscribe to.
type gattProfile struct {
	services map[string]bool
	cache    map[string]bool
	notify   map[string]bool
	// preDiscovery runs after the link is up and before service discovery,
	// on every attempt; pairing inserts its D-Bus bond here.
	preDiscovery func(macAddress string)
}

func uuidSet(uuids ...string) map[string]bool {
	set := make(map[string]bool, len(uuids))
	for _, u := range uuids {
		set[u] = true
	}
	return set
}

// handoff settles who owns a connect attempt's outcome: the caller or the
// watchdog. Exactly one side wins, so a link that comes up in the same
// instant the watchdog fires is either delivered or torn down, never leaked.
type handoff struct{ state atomic.Int32 }

const (
	handoffPending int32 = iota
	handoffDelivered
	handoffAbandoned
)

func (h *handoff) deliver() bool { return h.state.CompareAndSwap(handoffPending, handoffDelivered) }
func (h *handoff) abandon() bool { return h.state.CompareAndSwap(handoffPending, handoffAbandoned) }
func (h *handoff) abandoned() bool {
	return h.state.Load() == handoffAbandoned
}

// connectResult carries one connect attempt's outcome back to its caller, or
// to the reaper when the caller has already given up on it.
type connectResult struct {
	start time.Time
	err   error
}

// connectGATT brings a camera link fully up (connect, services,
// characteristics, subscriptions) under a watchdog. Returns
// errAlreadyConnected, a no-op for callers, when a connection exists.
func (m *Manager) connectGATT(macAddress string, profile gattProfile) (time.Time, error) {
	return m.watchConnect(macAddress, ConnectWatchdog, func(h *handoff) (time.Time, error) {
		return m.connectGATTBlocking(macAddress, profile, h)
	})
}

// watchConnect bounds an attempt that may park in the driver forever (see
// ConnectWatchdog). Bounding it here rather than in each caller means every
// session type gets its session and the scanner's connect gate back, so one
// wedged camera cannot stall the whole manager.
func (m *Manager) watchConnect(macAddress string, timeout time.Duration, attempt func(*handoff) (time.Time, error)) (time.Time, error) {
	// A parked attempt still owns this address inside the driver: its conn
	// writes would satisfy a new attempt's already-connected check, and its
	// late teardown would destroy whatever a new attempt builds. Fail fast
	// until the reaper sees it return.
	if m.isParked(macAddress) {
		return time.Time{}, fmt.Errorf("previous attempt still parked in the driver: %w", ErrConnectStalled)
	}

	var h handoff
	ch := make(chan connectResult, 1)
	go func() {
		start, err := attempt(&h)
		ch <- connectResult{start: start, err: err}
	}()

	watchdog := time.NewTimer(timeout)
	defer watchdog.Stop()

	select {
	case r := <-ch:
		return r.start, r.err
	case <-watchdog.C:
		if !h.abandon() {
			// The attempt claimed success first; its result is on the way
			r := <-ch
			return r.start, r.err
		}
		// Parked before the caller learns anything: from here until the
		// reaper runs, this address belongs to the abandoned goroutine. The
		// scanner may resume against a driver still busy connecting; that
		// noise is the accepted price of freeing the fleet.
		m.setParked(macAddress, true)
		m.log.Error("Connect watchdog fired, abandoning attempt",
			"ble_addr", macAddress, "timeout", timeout)
		go m.reapAbandonedConnect(macAddress, ch)
		return time.Time{}, fmt.Errorf("%w after %s", ErrConnectStalled, timeout)
	}
}

// reapAbandonedConnect waits out an attempt the watchdog gave up on and logs
// how it ended. The attempt tears down its own connection when it loses the
// handoff; this only records the outcome. If the driver never returns, this
// goroutine parks with it: one leaked goroutine per stall, the price of not
// being able to cancel a driver call.
func (m *Manager) reapAbandonedConnect(macAddress string, ch <-chan connectResult) {
	r := <-ch
	m.setParked(macAddress, false)
	if errors.Is(r.err, errConnectAbandoned) {
		m.log.Warn("Abandoned connect succeeded late and was torn down", "ble_addr", macAddress)
		return
	}
	m.log.Warn("Abandoned connect finished late", "ble_addr", macAddress, "err", r.err)
}

// connectGATTBlocking is the attempt itself: connect and service discovery
// with retries, then characteristic setup.
// On success the connection is stored in conns; on failure it is cleaned up.
// The caller owns the connect gate (beginConnecting) around this call.
func (m *Manager) connectGATTBlocking(macAddress string, profile gattProfile, h *handoff) (time.Time, error) {
	if m.adapter == nil {
		return time.Time{}, ErrBluetoothUnavailable
	}

	if err := validateAddress(macAddress); err != nil {
		return time.Time{}, fmt.Errorf("invalid device address: %w", err)
	}

	if m.getConn(macAddress) != nil {
		m.log.Debug("Device already connected", "ble_addr", macAddress)
		return time.Time{}, errAlreadyConnected
	}

	connectStart := time.Now()

	_ = m.StopScanning()
	time.Sleep(ScanToConnectDelay)

	addr, parseErr := parseAddress(macAddress)
	if parseErr != nil {
		return time.Time{}, parseErr
	}

	m.log.Debug("Connecting to GoPro device", "ble_addr", macAddress)

	// Retry loop: full disconnect+reconnect between attempts (BlueZ won't
	// recover a stale GATT handle, so re-calling DiscoverServices is useless).
	var device bluetooth.Device
	var services []bluetooth.DeviceService
	var connected, everConnected bool
	var lastConnErr error

	for retry := 0; retry < ServiceDiscoveryRetries; retry++ {
		// Checked every iteration, not only after success: an abandoned
		// attempt must stop fighting over the address (StopScanning, conn
		// map writes, disconnects) at the first opportunity.
		if h.abandoned() {
			if connected {
				_ = device.Disconnect()
			}
			m.dropConn(macAddress)
			return time.Time{}, errConnectAbandoned
		}
		if retry > 0 {
			m.log.Debug("Reconnecting for service discovery retry", "ble_addr", macAddress, "attempt", retry+1, "max", ServiceDiscoveryRetries)
			if connected {
				_ = device.Disconnect()
				connected = false
			}
			m.dropConn(macAddress)
			time.Sleep(time.Duration(retry+1) * time.Second)
		}

		var connErr error
		device, connErr = m.adapter.Connect(addr, bluetooth.ConnectionParams{})
		connErr = checkConnected(device, connErr)
		if connErr != nil {
			// Retries at Debug; the terminal failure is returned and the
			// caller owns the failure log
			m.log.Debug("Connection attempt failed", "ble_addr", macAddress, "attempt", retry+1, "err", connErr)
			lastConnErr = connErr
			continue
		}
		connected = true
		everConnected = true
		m.log.Debug("BLE connected", "ble_addr", macAddress, "attempt", retry+1, "elapsed", time.Since(connectStart))

		c := m.newConn(macAddress, &device)
		m.mutex.Lock()
		m.conns[macAddress] = c
		m.mutex.Unlock()

		if profile.preDiscovery != nil {
			profile.preDiscovery(macAddress)
		}

		time.Sleep(PostConnectDelay)

		var discoverErr error
		services, discoverErr = device.DiscoverServices(nil)
		m.log.Debug("Service discovery result", "ble_addr", macAddress, "services", len(services), "err", discoverErr, "elapsed", time.Since(connectStart))

		if discoverErr == nil && len(services) > 0 {
			break
		}
		m.log.Debug("Service discovery attempt failed", "ble_addr", macAddress, "attempt", retry+1, "err", discoverErr)
	}

	if len(services) == 0 {
		m.dropConn(macAddress)
		if connected {
			_ = device.Disconnect()
		}
		if !everConnected {
			return time.Time{}, m.connectFailure(macAddress, lastConnErr)
		}
		return time.Time{}, fmt.Errorf("service discovery failed after %d retries", ServiceDiscoveryRetries)
	}

	// Inside the watchdog too: BlueZ's StartNotify has no timeout and hangs
	// against a HERO13 whose bond is wedged.
	m.discoverCharacteristics(macAddress, services, profile, connectStart)

	// The caller is long gone and released its session; handing back a live
	// connection now would leak it, and a later session for this camera would
	// find a conn it never opened.
	if !h.deliver() {
		m.dropConn(macAddress)
		_ = device.Disconnect()
		return time.Time{}, errConnectAbandoned
	}

	m.resetConnectAborts(macAddress)
	return connectStart, nil
}

// checkConnected catches a tinygo quirk on macOS: a connection the camera
// refuses comes back as an empty Device with a nil error, and using it panics.
func checkConnected(device bluetooth.Device, err error) error {
	if err == nil && device.Address == (bluetooth.Address{}) {
		return errConnectRefused
	}
	return err
}

// connectFailure classifies a connect that never reached service discovery.
// Repeated link aborts against a camera that is still advertising mean the
// camera refused the stored bond (HERO13 post-boot window); anything else
// stays generic.
func (m *Manager) connectFailure(macAddress string, lastErr error) error {
	if lastErr == nil {
		return fmt.Errorf("connect failed after %d retries", ServiceDiscoveryRetries)
	}
	if !isConnectAbort(lastErr) {
		return fmt.Errorf("connect failed after %d retries: %w", ServiceDiscoveryRetries, lastErr)
	}

	m.mutex.RLock()
	var lastSeen time.Time
	var processorOn, advParsed bool
	if dev, ok := m.discoveredDevices[macAddress]; ok {
		lastSeen = dev.LastSeen
		processorOn = dev.ProcessorOn
		advParsed = dev.AdvParsed
	}
	m.mutex.RUnlock()

	// A camera advertising with its processor down cannot answer a connect at
	// all: it is flat or asleep, not refusing our bond. Counting that here is
	// how a dead battery gets diagnosed as bond loss — and the remedy for bond
	// loss (forget + re-pair) is exactly what bloats a HERO13's bond store,
	// which is the real cause of the rejections this heuristic exists to catch.
	// Only skip when we actually parsed a payload; unknown stays countable.
	if advParsed && !processorOn {
		m.log.Debug("Connect failed against a camera with its processor down",
			"ble_addr", macAddress, "err", lastErr)
		return fmt.Errorf("connect failed after %d retries (camera processor down): %w",
			ServiceDiscoveryRetries, lastErr)
	}

	aborts := m.bumpConnectAborts(macAddress)
	if aborts >= bondRejectAbortThreshold && time.Since(lastSeen) < bondRejectSeenWindow {
		return fmt.Errorf("%d consecutive aborted connects while advertising: %w", aborts, ErrBondRejected)
	}
	return fmt.Errorf("connect failed after %d retries: %w", ServiceDiscoveryRetries, lastErr)
}

// currentAborts returns the bond-loss counter for an address, seeding it from
// the store the first time this process asks, along with the save hook.
func (m *Manager) currentAborts(macAddress string) (int, func(string, int)) {
	m.mutex.Lock()
	count, tracked := m.connectAborts[macAddress]
	load, save := m.abortsLoad, m.abortsSave
	m.mutex.Unlock()

	if tracked || load == nil {
		return count, save
	}

	// Seeded outside the lock: load reads the store, which takes its own.
	count = load(macAddress)
	m.mutex.Lock()
	m.connectAborts[macAddress] = count
	m.mutex.Unlock()
	return count, save
}

// bumpConnectAborts records one more fully-aborted connect and returns the
// running total, persisting it so restarts no longer reset the evidence.
func (m *Manager) bumpConnectAborts(macAddress string) int {
	count, save := m.currentAborts(macAddress)
	count++

	m.mutex.Lock()
	m.connectAborts[macAddress] = count
	m.mutex.Unlock()

	if save != nil {
		save(macAddress, count)
	}
	return count
}

// resetConnectAborts clears the bond-loss counter after a working connect.
func (m *Manager) resetConnectAborts(macAddress string) {
	count, save := m.currentAborts(macAddress)

	m.mutex.Lock()
	delete(m.connectAborts, macAddress)
	m.mutex.Unlock()

	// Only write when there was something to clear: this runs on every
	// successful connect and the store persists to disk.
	if count != 0 && save != nil {
		save(macAddress, 0)
	}
}

// discoverCharacteristics enumerates characteristics on the given services,
// caching and subscribing to those the profile asks for.
// All BLE I/O runs outside the manager lock: EnableNotifications is a BlueZ
// round-trip, and holding the write lock across it stalls notification
// routing for every other camera.
func (m *Manager) discoverCharacteristics(macAddress string, services []bluetooth.DeviceService, profile gattProfile, connectStart time.Time) {
	c := m.getConn(macAddress)
	if c == nil {
		m.log.Warn("Characteristic discovery skipped, not connected", "ble_addr", macAddress)
		return
	}

	newChars := make(map[string]bluetooth.DeviceCharacteristic)
	newCollectors := make(map[string]*tlv.FragmentCollector)
	var subscribed []bluetooth.DeviceCharacteristic

	for _, service := range services {
		serviceUUID := service.UUID().String()
		if !profile.services[serviceUUID] {
			continue
		}

		chars, charErr := service.DiscoverCharacteristics(nil)
		if charErr != nil {
			m.log.Warn("Failed to discover characteristics", "ble_addr", macAddress, "service", serviceUUID, "err", charErr)
			continue
		}

		for _, char := range chars {
			charUUID := char.UUID().String()
			if profile.cache[charUUID] {
				newChars[charUUID] = char
			}
			if profile.notify[charUUID] {
				collector := newCollectors[charUUID]
				if collector == nil {
					collector = tlv.NewFragmentCollector(fragmentTimeout)
					collector.SetLogger(m.log.With("ble_addr", macAddress, "char", GetCharacteristicName(charUUID)))
					newCollectors[charUUID] = collector
				}
				notifErr := char.EnableNotifications(func(data []byte) {
					m.handleNotification(macAddress, collector, data)
				})
				if notifErr != nil {
					m.log.Warn("Failed to enable notifications", "ble_addr", macAddress, "char", GetCharacteristicName(charUUID), "err", notifErr)
				} else {
					subscribed = append(subscribed, char)
				}
			}
		}
	}

	m.mutex.Lock()
	// dropConn may have removed this conn mid-setup (shutdown, camera drop);
	// committing then would leak subscriptions past its cleanup snapshot.
	current := m.conns[macAddress] == c
	if current {
		for k, v := range newChars {
			c.chars[k] = v
		}
		for k, v := range newCollectors {
			c.collectors[k] = v
		}
		c.subscribed = append(c.subscribed, subscribed...)
	}
	m.mutex.Unlock()

	if !current {
		m.unsubscribe(subscribed)
		for _, collector := range newCollectors {
			collector.Stop()
		}
		m.log.Debug("Connection dropped during characteristic setup", "ble_addr", macAddress)
		return
	}

	m.log.Debug("Characteristic discovery complete", "ble_addr", macAddress, "elapsed", time.Since(connectStart))
}

// unsubscribe is best effort before a disconnect. Not on macOS: the link going
// down ends notifications there, and each call can wait 10s on a dead one.
func (m *Manager) unsubscribe(chars []bluetooth.DeviceCharacteristic) {
	if runtime.GOOS == "darwin" {
		return
	}
	for _, char := range chars {
		if err := char.EnableNotifications(nil); err != nil {
			m.log.Debug("Unsubscribe failed", "err", err)
		}
	}
}

// dropConn removes connection state for a device and stops its collector.
func (m *Manager) dropConn(macAddress string) *conn {
	m.mutex.Lock()
	c := m.conns[macAddress]
	delete(m.conns, macAddress)
	// Snapshot under the lock: discoverCharacteristics appends to these
	// under the same lock, so iterating after release would race a
	// connect in flight.
	var subscribed []bluetooth.DeviceCharacteristic
	var collectors []*tlv.FragmentCollector
	if c != nil {
		subscribed = append(subscribed, c.subscribed...)
		for _, collector := range c.collectors {
			collectors = append(collectors, collector)
		}
	}
	m.mutex.Unlock()

	m.unsubscribe(subscribed)
	for _, collector := range collectors {
		collector.Stop()
	}
	return c
}

// cleanupOnError removes connection state for a device. Used as a deferred cleanup.
func (m *Manager) cleanupOnError(macAddress string) {
	if c := m.dropConn(macAddress); c != nil {
		_ = c.device.Disconnect()
		m.log.Debug("Connection state dropped after error", "ble_addr", macAddress)
	}
}

// connectBase establishes a BLE connection, discovers services/characteristics,
// and polls until the camera is ready.
func (m *Manager) connectBase(macAddress string) (hwInfo *HardwareInfo, err error) {
	// Gate held until full GATT setup is done; releasing earlier restarts
	// the scan mid-session and breaks notifications on macOS.
	release := m.beginConnecting()
	defer release()

	connectStart, connErr := m.connectGATT(macAddress, gattProfile{
		services: uuidSet(ServiceWifiAP, ServiceControl, ServiceCameraMgmt),
		cache: uuidSet(CharWifiSSID, CharWifiPassword,
			CharCommand, CharCommandResponse,
			CharSettings, CharSettingsResponse,
			CharQuery, CharQueryResponse,
			CharNetworkMgmtCommand, CharNetworkMgmtResponse),
		notify: uuidSet(CharCommandResponse, CharQueryResponse,
			CharSettingsResponse, CharNetworkMgmtResponse),
	})
	if errors.Is(connErr, errAlreadyConnected) {
		return nil, nil
	}
	if connErr != nil {
		return nil, connErr
	}

	defer func() {
		if err != nil {
			m.cleanupOnError(macAddress)
		}
	}()

	// Poll GetHardwareInfo until camera is ready
	for attempt := 1; attempt <= cameraReadyAttempts; attempt++ {
		hwInfo, err = m.GetHardwareInfo(macAddress)
		if err == nil && hwInfo != nil {
			break
		}
		if attempt == cameraReadyAttempts {
			err = fmt.Errorf("camera not ready after %d attempts: %w", attempt, err)
			return nil, err
		}
		time.Sleep(time.Second)
	}

	m.log.Debug("Camera ready", "ble_addr", macAddress, "elapsed", time.Since(connectStart))

	if tpErr := m.SetThirdPartyClient(macAddress); tpErr != nil {
		m.log.Warn("Failed to set third party client flag", "ble_addr", macAddress, "err", tpErr)
	}

	if m.setClock() {
		if dtErr := m.SetLocalDateTime(macAddress, time.Now()); dtErr != nil {
			m.log.Warn("Failed to set camera date/time", "ble_addr", macAddress, "err", dtErr)
		}
	}

	return hwInfo, nil
}

// finishConnection performs post-connect setup: metadata collection and callback.
func (m *Manager) finishConnection(macAddress string, hwInfo *HardwareInfo, ssid, password string) {
	metadata := CameraMetadata{
		BLEAddress:   macAddress,
		WiFiSSID:     ssid,
		WiFiPassword: password,
	}

	if hwInfo != nil {
		metadata.ModelID = hwInfo.ModelNumber
		metadata.ModelName = hwInfo.ModelName
		metadata.FirmwareVersion = hwInfo.FirmwareVersion
		metadata.SerialNumber = hwInfo.SerialNumber

		m.mutex.Lock()
		if dev, exists := m.discoveredDevices[macAddress]; exists {
			dev.ModelID = hwInfo.ModelNumber
			dev.ModelName = hwInfo.ModelName
			dev.FirmwareVersion = hwInfo.FirmwareVersion
			dev.SerialNumber = hwInfo.SerialNumber
			dev.WiFiSSID = ssid
			dev.WiFiPassword = password
		}
		m.mutex.Unlock()
	}

	battery, err := m.GetBatteryLevel(macAddress)
	if err != nil {
		m.log.Warn("Failed to read battery level", "ble_addr", macAddress, "err", err)
	} else {
		metadata.BatteryLevel = battery
	}

	m.mutex.RLock()
	callback := m.metadataCallback
	m.mutex.RUnlock()

	if callback != nil {
		callback(metadata)
	}
}

// Connect establishes a full connection: BLE + services + WiFi AP + credentials + metadata
func (m *Manager) Connect(macAddress string) (err error) {
	hwInfo, err := m.connectBase(macAddress)
	if err != nil {
		return err
	}
	if hwInfo == nil {
		return nil // already connected
	}

	defer func() {
		if err != nil {
			m.cleanupOnError(macAddress)
		}
	}()

	if err = m.SetAPControl(macAddress, WiFiAPModeEnable); err != nil {
		return fmt.Errorf("failed to enable WiFi AP: %w", err)
	}

	if regErr := m.RegisterStatusUpdates(macAddress, []byte{StatusBatteryPercentage}); regErr != nil {
		m.log.Warn("Failed to register status push notifications", "ble_addr", macAddress, "err", regErr)
	}

	ssid, password, credErr := m.GetWifiCredentials(macAddress)
	if credErr != nil {
		err = fmt.Errorf("failed to get WiFi credentials: %w", credErr)
		return err
	}
	m.finishConnection(macAddress, hwInfo, ssid, password)
	return nil
}

// ConnectForStatusCheck establishes a lightweight BLE connection for querying statuses.
// Only discovers the Control service (Command/Query chars) - skips GetHardwareInfo,
// SetThirdPartyClient, and SetLocalDateTime.
func (m *Manager) ConnectForStatusCheck(macAddress string) error {
	release := m.beginConnecting()
	defer release()

	// Settings chars included: keep-alive and setting reads/writes go to
	// GP-0074/0075 and must work on this lightweight connection too.
	_, err := m.connectGATT(macAddress, gattProfile{
		services: uuidSet(ServiceControl),
		cache: uuidSet(CharCommand, CharCommandResponse,
			CharQuery, CharQueryResponse,
			CharSettings, CharSettingsResponse),
		notify: uuidSet(CharCommandResponse, CharQueryResponse, CharSettingsResponse),
	})
	if errors.Is(err, errAlreadyConnected) {
		return nil
	}
	return err
}

// ConnectForPairing establishes a minimal BLE connection for pairing.
// Only discovers WiFi AP and Camera Management services - skips the control
// service (which hangs on BlueZ) since pairing doesn't need commands/queries.
func (m *Manager) ConnectForPairing(macAddress string) (err error) {
	release := m.beginConnecting()
	defer release()

	// D-Bus bonding runs between connect and service discovery on each attempt
	connectStart, connErr := m.connectGATT(macAddress, gattProfile{
		services: uuidSet(ServiceWifiAP, ServiceCameraMgmt),
		cache: uuidSet(CharWifiSSID, CharWifiPassword,
			CharNetworkMgmtCommand, CharNetworkMgmtResponse),
		notify: uuidSet(CharNetworkMgmtResponse),
		preDiscovery: func(addr string) {
			m.mutex.RLock()
			skipBond := m.skipBond
			m.mutex.RUnlock()
			if skipBond {
				m.log.Warn("D-Bus bond skipped by diagnostic switch", "ble_addr", addr)
				return
			}
			if pairErr := m.pairViaDbus(addr); pairErr != nil {
				m.log.Warn("D-Bus pairing failed", "ble_addr", addr, "err", pairErr)
			}
		},
	})
	if errors.Is(connErr, errAlreadyConnected) {
		return nil
	}
	if connErr != nil {
		return connErr
	}

	defer func() {
		if err != nil {
			m.cleanupOnError(macAddress)
		}
	}()

	// Synchronous: HERO11 never answers (times out, harmless), but HERO13
	// completes the exchange; firing it in a goroutine raced the
	// post-pairing disconnect, the camera never saw pairing finish, and
	// it dropped the bond at power-off (connects then abort forever).
	m.mutex.RLock()
	skipFinish := m.skipPairingFinish
	m.mutex.RUnlock()
	if skipFinish {
		m.log.Warn("Pairing finish skipped by diagnostic switch", "ble_addr", macAddress)
	} else if err := m.SendPairingFinish(macAddress); err != nil {
		m.log.Debug("Pairing finish not accepted", "ble_addr", macAddress, "err", err)
	} else {
		m.log.Debug("Pairing finish acknowledged", "ble_addr", macAddress)
	}

	// Read WiFi credentials (now accessible after D-Bus bonding)
	ssid, password, credErr := m.GetWifiCredentials(macAddress)
	if credErr != nil {
		m.log.Warn("Failed to read WiFi credentials during pairing", "ble_addr", macAddress, "err", credErr)
	}

	if ssid != "" && password != "" {
		m.mutex.Lock()
		if dev, exists := m.discoveredDevices[macAddress]; exists {
			dev.WiFiSSID = ssid
			dev.WiFiPassword = password
		}
		m.mutex.Unlock()

		m.mutex.RLock()
		callback := m.metadataCallback
		m.mutex.RUnlock()
		if callback != nil {
			callback(CameraMetadata{
				BLEAddress:   macAddress,
				WiFiSSID:     ssid,
				WiFiPassword: password,
			})
		}
	}

	m.log.Debug("Pairing connection ready", "ble_addr", macAddress, "elapsed", time.Since(connectStart))
	return nil
}

// Disconnect closes the connection to a device, sending Sleep first.
func (m *Manager) Disconnect(macAddress string) error {
	if m.getConn(macAddress) == nil {
		return fmt.Errorf("device not connected: %s", macAddress)
	}

	// A failed Sleep leaves the camera awake and draining battery
	if err := m.Sleep(macAddress); err != nil {
		m.log.Warn("Sleep failed, camera left awake", "ble_addr", macAddress, "err", err)
	}

	if c := m.dropConn(macAddress); c != nil {
		_ = c.device.Disconnect()
	}
	m.log.Debug("Disconnected", "ble_addr", macAddress)
	return nil
}

// DisconnectQuietly closes the BLE connection without sending Sleep - camera stays awake.
func (m *Manager) DisconnectQuietly(macAddress string) error {
	c := m.dropConn(macAddress)
	if c == nil {
		return fmt.Errorf("device not connected: %s", macAddress)
	}
	_ = c.device.Disconnect()
	m.log.Debug("Disconnected, camera left awake", "ble_addr", macAddress)
	return nil
}
