package ble

import (
	"context"
	"errors"
	"strings"
	"time"

	"tinygo.org/x/bluetooth"
)

const (
	adapterRetry    = 5 * time.Second // the user may turn Bluetooth on any time
	scanStopTimeout = 2 * time.Second
	scanSettled     = time.Second
	// A camera is only missing once the scan had this long to hear it
	listenGrace = 30 * time.Second
)

// Scan reports GoPro advertisements until ctx ends. It pauses while a connect
// runs, since the two disturb each other, and outlives a missing or switched
// off adapter.
func (m *Manager) Scan(ctx context.Context, callback DeviceDiscoveryCallback) {
	defer context.AfterFunc(ctx, m.stopScan)()
	failures := 0
	for ctx.Err() == nil {
		if done := m.connectingDoneCh(); done != nil {
			select {
			case <-done:
			case <-ctx.Done():
			}
			continue
		}
		started := time.Now()
		err := m.enableAdapter()
		if err == nil {
			err = m.scanOnce(ctx, callback)
		}
		if err == nil {
			failures = 0
			continue
		}
		// Interruptions hours apart are no failing adapter
		if time.Since(started) > listenGrace {
			failures = 0
		}
		failures++
		problem := describeAdapterError(err)
		// Another program ending its own scan can end ours once
		if problem == "" && failures >= 3 {
			problem = "Bluetooth is not working"
		}
		m.setAdapterProblem(problem, err)
		select {
		case <-ctx.Done():
		case <-time.After(adapterRetry):
		}
	}
}

// scanOnce blocks until the scan is stopped or fails.
func (m *Manager) scanOnce(ctx context.Context, callback DeviceDiscoveryCallback) error {
	m.mutex.Lock()
	if m.connectingCount > 0 || ctx.Err() != nil {
		m.mutex.Unlock()
		return nil
	}
	stopped := make(chan struct{})
	m.scanStopped = stopped
	if m.listeningSince.IsZero() {
		m.listeningSince = time.Now()
	}
	m.mutex.Unlock()

	defer func() {
		m.mutex.Lock()
		m.scanStopped = nil
		m.mutex.Unlock()
		close(stopped)
	}()

	// The scan only returns when it ends; one that cannot run fails at once
	running := time.AfterFunc(scanSettled, func() { m.setAdapterProblem("", nil) })
	defer running.Stop()

	if rescanEvery > 0 {
		rescan := time.AfterFunc(rescanEvery, func() { m.stopDriver(stopped) })
		defer rescan.Stop()
	}

	// Before the driver's scan: BlueZ may restart the discovery when a client
	// joins, which the driver takes for a failure
	if quiet, err := hearStillCameras(); err != nil {
		m.log.Debug("Repeated advertisements not available", "err", err)
	} else {
		defer quiet()
	}

	service, _ := bluetooth.ParseUUID(AdvertisementService)
	err := m.adapter.Scan(func(_ *bluetooth.Adapter, result bluetooth.ScanResult) {
		// The name covers cameras that leave the service UUID out
		if result.HasServiceUUID(service) || strings.Contains(strings.ToLower(result.LocalName()), "gopro") {
			if device, ok := m.addDiscoveredDevice(result, parseAdvertisement(result, service)); ok {
				callback(device)
			}
		}
	})
	if err != nil {
		// The driver can fail and still believe it is scanning. Whoever holds
		// the lock is stopping it already, and waits for this to return.
		if m.stopping.TryLock() {
			_ = m.adapter.StopScan()
			m.stopping.Unlock()
		}
		endDiscovery()
	}
	return err
}

// stopScan returns once the driver has stopped scanning.
func (m *Manager) stopScan() {
	m.mutex.Lock()
	stopped := m.scanStopped
	m.listeningSince = time.Time{}
	m.mutex.Unlock()
	if stopped != nil && !m.stopDriver(stopped) {
		m.log.Warn("Bluetooth scan did not stop in time")
	}
}

// stopDriver ends the scan that closes stopped. One caller at a time, held
// until the scan is over: the driver panics when stopped twice.
func (m *Manager) stopDriver(stopped <-chan struct{}) bool {
	m.stopping.Lock()
	defer m.stopping.Unlock()
	deadline := time.After(scanStopTimeout)
	for {
		select {
		case <-stopped:
			return true
		default:
		}
		retry := deadline
		if m.adapter.StopScan() != nil {
			// A scan that is only starting refuses to stop
			retry = time.After(20 * time.Millisecond)
		}
		select {
		case <-stopped:
			return true
		case <-deadline:
			return false
		case <-retry:
		}
	}
}

// CanJudgeAbsence reports whether a camera not heard lately is really gone,
// rather than missed because a connect paused the scan.
func (m *Manager) CanJudgeAbsence() bool {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return m.adapterProblem != "" ||
		(!m.listeningSince.IsZero() && time.Since(m.listeningSince) >= listenGrace)
}

// AdapterProblem is what keeps Bluetooth from working, in words for the user;
// empty when it works.
func (m *Manager) AdapterProblem() string {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return m.adapterProblem
}

// SetAdapterCallback sets the hook run when AdapterProblem changes. Call before
// the first scan.
func (m *Manager) SetAdapterCallback(changed func()) {
	m.adapterChanged = changed
}

// setAdapterProblem logs only changes: a dead adapter is retried every few
// seconds and must not flood the log.
func (m *Manager) setAdapterProblem(problem string, err error) {
	m.mutex.Lock()
	changed := m.adapterProblem != problem
	m.adapterProblem = problem
	if err != nil {
		m.listeningSince = time.Time{}
	}
	m.mutex.Unlock()
	if !changed {
		return
	}
	if problem != "" {
		m.log.Warn("Bluetooth not usable, retrying", "problem", problem, "err", err)
	} else {
		m.log.Info("Bluetooth is back")
	}
	if m.adapterChanged != nil {
		m.adapterChanged()
	}
}

// describeAdapterError is empty for errors that may well be passing.
func describeAdapterError(err error) string {
	text := err.Error()
	switch {
	case strings.Contains(text, "not authorized"):
		return "Dropz may not use Bluetooth. Allow it in System Settings, Privacy & Security"
	case errors.Is(err, ErrBluetoothUnavailable), strings.Contains(text, "not supported"), strings.Contains(text, "does not exist"), strings.Contains(text, "UnknownObject"):
		return "No Bluetooth adapter found"
	case strings.Contains(text, "not powered"), strings.Contains(text, "powered off"), strings.Contains(text, "NotReady"):
		return "Bluetooth is off"
	case strings.Contains(text, "timeout enabling"):
		return "Bluetooth is off, or Dropz may not use it"
	}
	return ""
}

// addDiscoveredDevice folds one advertisement into what is known of the
// camera, and reports it unless a shutdown or connect stopped the scan.
func (m *Manager) addDiscoveredDevice(result bluetooth.ScanResult, adv AdvInfo) (Device, bool) {
	macAddress := result.Address.String()
	localName := result.LocalName()
	rssi := int32(result.RSSI)
	now := time.Now()

	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.connectingCount > 0 {
		return Device{}, false
	}
	device, exists := m.discoveredDevices[macAddress]
	if exists {
		// EMA smoothing to reduce RSSI jitter between advertisements
		const emaAlpha = 0.15
		device.RSSI = int32(emaAlpha*float64(rssi) + (1-emaAlpha)*float64(device.RSSI))
		device.LastSeen = now
		if device.Name == "" || device.Name != localName {
			device.Name = localName
		}
	} else {
		device = &Device{
			Name:       localName,
			BLEAddress: macAddress,
			RSSI:       rssi,
			LastSeen:   now,
		}
		m.discoveredDevices[macAddress] = device
		// The user-visible discovery line belongs to the discovery processor.
		// The advertisement flags are logged too: without them a flat camera
		// and a camera refusing its bond are the same line, and telling them
		// apart meant reading hours of log by hand.
		m.log.Debug("New GoPro advertisement seen",
			"camera", device.Name, "ble_addr", device.BLEAddress, "rssi", device.RSSI,
			"processor_on", adv.ProcessorOn, "pairing_mode", adv.PairingMode,
			"wifi_ap_on", adv.WiFiAPOn, "new_media", adv.NewMedia, "adv_valid", adv.Valid)
	}
	device.Booted = false
	if adv.Valid {
		device.Booted = device.AdvParsed && !device.ProcessorOn && adv.ProcessorOn && !device.linked
		device.linked = false
		// Processor state flips are the interesting transition: a camera that
		// stops answering connects while still advertising has almost always
		// just powered its processor down. Debug, not Info: it flips twice
		// per routine sleep/wake cycle, and the diagnostic value lives in
		// connectFailure's processor-down path.
		if device.AdvParsed && device.ProcessorOn != adv.ProcessorOn {
			m.log.Debug("Camera processor state changed",
				"camera", device.Name, "ble_addr", device.BLEAddress,
				"processor_on", adv.ProcessorOn)
		}
		device.ProcessorOn = adv.ProcessorOn
		device.AdvParsed = true
		device.PairingMode = adv.PairingMode
		device.NewMedia = adv.NewMedia
		if device.ModelID == 0 && adv.ModelID > 0 {
			device.ModelID = adv.ModelID
		}
	}
	if device.SerialNumber == "" && adv.SerialNumber != "" {
		device.SerialNumber = adv.SerialNumber
	}
	return *device, true
}
