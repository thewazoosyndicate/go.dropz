package ble

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dropz/dropz/internal/ble/tlv"
	"github.com/dropz/dropz/internal/model"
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

// connectingDoneCh is closed when no connect is running anymore; nil when none
// is.
func (m *Manager) connectingDoneCh() <-chan struct{} {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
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
	// preSubscribe runs once characteristics can be read; an unbonded camera
	// refuses the subscriptions that follow.
	preSubscribe func(macAddress string) error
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
		return time.Time{}, fmt.Errorf("%w: previous attempt still parked in the driver: %w", ErrNoAnswer, ErrConnectStalled)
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
		return time.Time{}, fmt.Errorf("%w: %w after %s", ErrNoAnswer, ErrConnectStalled, timeout)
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
		m.log.Warn("Abandoned connect returned and was torn down", "ble_addr", macAddress)
		return
	}
	m.log.Warn("Abandoned connect finished late", "ble_addr", macAddress, "err", r.err)
}

// connectGATTBlocking is the attempt itself. Each try starts from a fresh link:
// BlueZ won't recover a stale GATT handle.
// On success the connection is stored in conns; on failure it is cleaned up.
// The caller owns the connect gate (beginConnecting) around this call.
func (m *Manager) connectGATTBlocking(macAddress string, profile gattProfile, h *handoff) (time.Time, error) {
	if !m.Available() {
		return time.Time{}, ErrBluetoothUnavailable
	}
	addr, err := parseAddress(macAddress)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid device address: %w", err)
	}
	if m.getConn(macAddress) != nil {
		m.log.Debug("Device already connected", "ble_addr", macAddress)
		return time.Time{}, errAlreadyConnected
	}

	start := time.Now()
	m.stopScan()
	time.Sleep(ScanToConnectDelay)
	m.log.Debug("Connecting to GoPro device", "ble_addr", macAddress)

	var everLinked bool
	for attempt := 1; attempt <= connectAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		// Checked on every try: an abandoned attempt must stop fighting
		// over the address at the first opportunity.
		if h.abandoned() {
			return time.Time{}, errConnectAbandoned
		}

		var linked bool
		linked, err = m.connectOnce(macAddress, addr, profile, start)
		everLinked = everLinked || linked
		if err != nil && m.bondRefused(macAddress, err) {
			err = fmt.Errorf("%w: %w", ErrBondRejected, err)
		}
		if err == nil {
			// The caller is gone and released its session: handing back a
			// live connection now would leak it.
			if !h.deliver() {
				m.cleanupOnError(macAddress)
				return time.Time{}, errConnectAbandoned
			}
			m.resetConnectAborts(macAddress)
			return start, nil
		}
		m.log.Debug("Connect attempt failed", "ble_addr", macAddress, "attempt", attempt, "max", connectAttempts, "linked", linked, "err", err)
		if final(err) {
			break
		}
	}

	if everLinked || final(err) {
		return time.Time{}, fmt.Errorf("connect failed: %w", err)
	}
	return time.Time{}, m.connectFailure(macAddress, err)
}

// final reports a failure that asking again would only make slower.
func final(err error) bool {
	return errors.Is(err, ErrNoAnswer) || errors.Is(err, ErrBluetoothUnavailable) ||
		errors.Is(err, errBondNotAccepted) || errors.Is(err, ErrBondRejected)
}

// connectOnce goes from no link to a subscribed one, or leaves nothing behind.
// linked reports whether the camera answered at all.
func (m *Manager) connectOnce(macAddress string, addr bluetooth.Address, profile gattProfile, start time.Time) (linked bool, err error) {
	forgetDropReason(macAddress)
	device, err := m.dial(macAddress, addr)
	if err != nil {
		return false, err
	}
	m.log.Debug("BLE connected", "ble_addr", macAddress, "elapsed", time.Since(start))

	c := m.newConn(macAddress, &device)
	m.mutex.Lock()
	m.conns[macAddress] = c
	if dev := m.discoveredDevices[macAddress]; dev != nil {
		dev.linked = true
	}
	m.mutex.Unlock()
	defer func() {
		if err != nil {
			m.cleanupOnError(macAddress)
		}
	}()

	if unwatch := m.watchLink(macAddress, c); !m.updateConn(macAddress, c, func() { c.unsubscribe = append(c.unsubscribe, unwatch) }) {
		unwatch()
		return true, errDroppedMidSetup
	}

	if profile.preDiscovery != nil {
		profile.preDiscovery(macAddress)
	}
	time.Sleep(PostConnectDelay)

	services, err := discoverServices(device, c.gone)
	m.log.Debug("Service discovery result", "ble_addr", macAddress, "services", len(services), "err", err, "elapsed", time.Since(start))
	if err != nil {
		return true, fmt.Errorf("service discovery failed: %w", err)
	}
	if len(services) == 0 {
		return true, errors.New("camera listed no services")
	}
	return true, m.discoverCharacteristics(macAddress, c, services, profile, start)
}

// discoverServices stops when the camera hangs up; the driver alone would wait
// out its 10 seconds.
func discoverServices(device bluetooth.Device, gone <-chan struct{}) ([]bluetooth.DeviceService, error) {
	type result struct {
		services []bluetooth.DeviceService
		err      error
	}
	done := make(chan result, 1)
	go func() {
		services, err := device.DiscoverServices(nil)
		done <- result{services, err}
	}()
	select {
	case r := <-done:
		return r.services, r.err
	case <-gone:
		return nil, errDroppedMidSetup
	}
}

// bondRefused reports that encrypting with the stored bond is what ended the
// link, and remembers it: until a new pairing or a working connect.
func (m *Manager) bondRefused(macAddress string, err error) bool {
	if !errors.Is(err, errDroppedMidSetup) && !isConnectAbort(err) {
		return false
	}
	if !droppedOverBond(macAddress) {
		return false
	}
	count, _ := m.currentAborts(macAddress)
	m.saveConnectAborts(macAddress, max(count+1, model.BondRefusedAborts))
	return true
}

// dial opens the link, giving up on a silent camera after silentAfter: BlueZ
// alone waits about 40s, longer than a user does.
func (m *Manager) dial(macAddress string, addr bluetooth.Address) (bluetooth.Device, error) {
	start := time.Now()
	giveUp := time.AfterFunc(silentAfter, func() { cancelConnect(macAddress) })
	defer giveUp.Stop()

	device, err := m.adapter.Connect(addr, bluetooth.ConnectionParams{})
	err = checkConnected(device, err)
	switch {
	case err == nil:
		return device, nil
	case strings.Contains(err.Error(), "not powered"):
		return device, fmt.Errorf("%w: %w", ErrBluetoothUnavailable, err)
	case time.Since(start) >= silentAfter:
		return device, fmt.Errorf("%w: %w", ErrNoAnswer, err)
	}
	return device, err
}

// checkConnected catches a tinygo quirk on macOS: a connection the camera
// refuses comes back as an empty Device with a nil error, and using it panics.
func checkConnected(device bluetooth.Device, err error) error {
	if err == nil && device.Address == (bluetooth.Address{}) {
		return errConnectRefused
	}
	return err
}

// connectFailure classifies a connect the camera cut short every time.
// Repeated aborts against a camera that is advertising mean it refused the
// stored bond (HERO13 post-boot window); anything else is just no answer.
func (m *Manager) connectFailure(macAddress string, lastErr error) error {
	failure := fmt.Errorf("%w after %d attempts: %w", ErrNoAnswer, connectAttempts, lastErr)
	if !isConnectAbort(lastErr) {
		return failure
	}

	m.mutex.RLock()
	dev, known := m.discoveredDevices[macAddress]
	// Only an awake camera heard a moment ago can refuse a bond. Counting an
	// absent or sleeping one diagnoses a flat battery as bond loss, and the
	// remedy for that (forget and pair again) is what bloats a HERO13's bond
	// store. An unparsed advertisement says nothing, so it stays countable.
	countable := known && time.Since(dev.LastSeen) < bondRejectSeenWindow &&
		(dev.ProcessorOn || !dev.AdvParsed)
	m.mutex.RUnlock()
	if !countable {
		return failure
	}

	if aborts := m.bumpConnectAborts(macAddress); aborts >= model.BondRefusedAborts {
		return fmt.Errorf("%d consecutive aborted connects while advertising: %w", aborts, ErrBondRejected)
	}
	return failure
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
	count, _ := m.currentAborts(macAddress)
	count++
	m.saveConnectAborts(macAddress, count)
	return count
}

func (m *Manager) saveConnectAborts(macAddress string, count int) {
	m.mutex.Lock()
	m.connectAborts[macAddress] = count
	save := m.abortsSave
	m.mutex.Unlock()

	if save != nil {
		save(macAddress, count)
	}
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

// discoverCharacteristics caches and subscribes to what the profile asks for.
// Any failure fails the attempt: a connection without its response channels
// looks alive and times out on every command.
func (m *Manager) discoverCharacteristics(macAddress string, c *conn, services []bluetooth.DeviceService, profile gattProfile, start time.Time) error {
	chars := make(map[string]bluetooth.DeviceCharacteristic)
	var notifying []bluetooth.DeviceCharacteristic
	for _, service := range services {
		serviceUUID := service.UUID().String()
		if !profile.services[serviceUUID] {
			continue
		}
		found, err := service.DiscoverCharacteristics(nil)
		if err != nil {
			return fmt.Errorf("characteristic discovery on %s: %w", serviceUUID, err)
		}
		for _, char := range found {
			uuid := char.UUID().String()
			if profile.cache[uuid] {
				chars[uuid] = char
			}
			if profile.notify[uuid] {
				notifying = append(notifying, char)
			}
		}
	}
	if len(notifying) < len(profile.notify) {
		return fmt.Errorf("camera offers %d of %d response channels", len(notifying), len(profile.notify))
	}
	if !m.updateConn(macAddress, c, func() { c.chars = chars }) {
		return errDroppedMidSetup
	}

	if profile.preSubscribe != nil {
		if err := profile.preSubscribe(macAddress); err != nil {
			return err
		}
	}

	for _, char := range notifying {
		if err := m.subscribe(macAddress, c, char); err != nil {
			return err
		}
	}
	m.log.Debug("Characteristic discovery complete", "ble_addr", macAddress, "elapsed", time.Since(start))
	return nil
}

// subscribe runs its BLE round-trip outside the manager lock, which would
// stall notification routing for every other camera.
func (m *Manager) subscribe(macAddress string, c *conn, char bluetooth.DeviceCharacteristic) error {
	name := GetCharacteristicName(char.UUID().String())
	collector := tlv.NewFragmentCollector(fragmentTimeout)
	collector.SetLogger(m.log.With("ble_addr", macAddress, "char", name))
	stop, err := m.notify(macAddress, char, func(data []byte) {
		m.handleNotification(macAddress, collector, data)
	})
	if err != nil {
		return fmt.Errorf("subscribe to %s: %w", name, err)
	}
	if !m.updateConn(macAddress, c, func() { c.unsubscribe = append(c.unsubscribe, stop) }) {
		stop()
		return errDroppedMidSetup
	}
	return nil
}

// updateConn changes c only while it is still the camera's connection: a
// shutdown may have dropped it, and nobody would clean up what is added later.
func (m *Manager) updateConn(macAddress string, c *conn, change func()) bool {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.conns[macAddress] != c {
		return false
	}
	change()
	return true
}

// dropConn removes connection state for a device and ends its subscriptions.
func (m *Manager) dropConn(macAddress string) *conn {
	m.mutex.Lock()
	c := m.conns[macAddress]
	delete(m.conns, macAddress)
	m.mutex.Unlock()

	if c != nil {
		close(c.gone)
		c.tracker.FailPending()
		// Nothing appends anymore: updateConn refuses a dropped conn
		for _, stop := range c.unsubscribe {
			stop()
		}
	}
	return c
}

// linkLost forgets a link the camera dropped, so the next session connects
// again instead of talking to nobody.
func (m *Manager) linkLost(macAddress string, c *conn) {
	if m.getConn(macAddress) == c {
		m.log.Info("Camera dropped BLE link", "ble_addr", macAddress, "reason", dropReason(macAddress))
		m.dropConn(macAddress)
	}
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

	if c := m.getConn(macAddress); c != nil && hwInfo.ModelNumber != 0 {
		c.model.Store(int32(hwInfo.ModelNumber))
	}
	m.detectIDWidth(macAddress)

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
	if err == nil {
		m.detectIDWidth(macAddress)
	}
	return err
}

// ConnectForPairing establishes a minimal BLE connection for pairing.
// Only discovers WiFi AP and Camera Management services - skips the control
// service (which hangs on BlueZ) since pairing doesn't need commands/queries.
func (m *Manager) ConnectForPairing(macAddress string) (err error) {
	release := m.beginConnecting()
	defer release()

	// Linux bonds before service discovery, macOS by reading a characteristic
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
		preSubscribe: m.waitForBond,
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
		m.log.Info("Pairing finish not accepted, normal up to HERO12", "ble_addr", macAddress, "err", err)
	} else {
		m.log.Info("Pairing finish acknowledged", "ble_addr", macAddress)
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

	// Left awake, the camera drains its battery until its own power-off timer
	if err := m.powerDown(macAddress); err != nil {
		m.log.Warn("Sleep failed, camera left awake", "ble_addr", macAddress, "err", err)
	}

	if c := m.dropConn(macAddress); c != nil {
		_ = c.device.Disconnect()
	}
	m.log.Debug("Disconnected", "ble_addr", macAddress)
	return nil
}

// powerDown puts the camera to sleep, or at least takes its WiFi down when it
// has no Sleep command.
func (m *Manager) powerDown(macAddress string) error {
	if c := m.getConn(macAddress); c != nil && !hasSleepCommand(int(c.model.Load())) {
		return m.SetAPControl(macAddress, WiFiAPModeDisable)
	}
	return m.Sleep(macAddress)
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
