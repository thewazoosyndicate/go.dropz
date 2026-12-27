package manager

import (
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/wifi"
)

const (
	syncQueueInterval   = 30 * time.Second
	unreachableInterval = 15 * time.Second
)

// Start starts the GoPro manager service
func (m *GoProManager) Start() error {
	m.log.Info("GoPro manager starting")

	m.ResetTransientStates()

	// A crash or SIGKILL mid-sync leaves the host on a camera's AP, offline
	if err := wifi.ReleaseCameraNetworks(m.ctx); err != nil {
		m.log.Debug("Leftover camera networks not checked", "err", err)
	}

	m.wg.Add(3)
	go func() {
		defer m.wg.Done()
		m.ble.Scan(m.ctx, func(device ble.Device) {
			m.discoveryProcessor.ProcessDiscoveredDeviceLive(device, m.notify)
		})
	}()
	go m.deviceManager()
	go m.statusCheckWorker()

	return nil
}

// Cancel aborts running work without waiting for its teardown. Called before
// the gRPC server drains, so an RPC blocked on ffmpeg or a pairing returns
// instead of holding the drain open.
func (m *GoProManager) Cancel() {
	m.cancel()
}

// Stop stops the GoPro manager service
func (m *GoProManager) Stop() {
	m.log.Debug("GoPro manager stopping")

	// Cancel first so in-flight syncs stop and run their teardown (BLE
	// sleep+disconnect, WiFi disconnect); stopping BLE before that yanked
	// the link out from under live downloads and skipped the .partial
	// cleanup. ble.Stop last closes whatever connections remain.
	m.cancel()
	m.wg.Wait() // first: the device manager is what starts syncs
	m.syncCoordinator.Wait()
	_ = m.ble.Stop()

	m.log.Info("GoPro manager stopped")
}

// deviceManager periodically processes the sync queue and schedules status checks.
// BLE-heavy work runs in statusCheckWorker so a slow camera never stalls this loop.
func (m *GoProManager) deviceManager() {
	defer m.wg.Done()
	defer m.log.Debug("Device manager stopped")

	syncTicker := time.NewTicker(syncQueueInterval)
	defer syncTicker.Stop()

	config := m.db.GetConfig()
	statusInterval := time.Duration(config.StatusCheckIntervalSeconds) * time.Second
	if statusInterval == 0 {
		statusInterval = time.Hour // placeholder; tick is gated below
	}
	statusCheckTicker := time.NewTicker(statusInterval)
	defer statusCheckTicker.Stop()

	unreachableTicker := time.NewTicker(unreachableInterval)
	defer unreachableTicker.Stop()

	m.updateAwake()
	defer func() { _, _ = m.awake.Set(false) }()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-syncTicker.C:
			m.updateAwake()
			m.syncCoordinator.ProcessSyncQueue()
			// Checked here (most frequent ticker) so config changes take effect within 30s
			newSeconds := m.db.GetConfig().StatusCheckIntervalSeconds
			newInterval := time.Duration(newSeconds) * time.Second
			if newInterval == 0 {
				newInterval = time.Hour
			}
			if newInterval != statusInterval {
				statusInterval = newInterval
				statusCheckTicker.Reset(statusInterval)
				// The setting change itself is logged where it happens (config.go)
				m.log.Debug("Status check ticker reset", "interval", statusInterval)
			}
		case <-statusCheckTicker.C:
			if m.db.GetConfig().StatusCheckIntervalSeconds > 0 {
				m.enqueueStatusChecks()
			}
		case <-m.syncCoordinator.Wakeups():
			m.updateAwake()
			m.syncCoordinator.ProcessSyncQueue()
		case <-unreachableTicker.C:
			if !m.ble.CanJudgeAbsence() {
				continue
			}
			// A connected camera stops advertising, so silence proves nothing
			for _, cs := range m.db.GetAllCameras() {
				if m.ble.IsConnected(cs.Camera.BLEAddress) {
					_ = m.db.MarkCameraSeen(cs.Camera.ID)
				}
			}
			config := m.db.GetConfig()
			timeout := time.Duration(config.InactivityTimeoutSeconds) * time.Second
			m.discoveryProcessor.MarkUnreachableDevicesBackground(timeout, m.notify)
		}
	}
}

// statusCheckWorker serializes BLE status checks off the deviceManager loop.
func (m *GoProManager) statusCheckWorker() {
	defer m.wg.Done()
	defer m.log.Debug("Status check worker stopped")

	retries := make(map[string]int)

	for {
		select {
		case <-m.ctx.Done():
			return
		case cameraID := <-m.statusCheckRequest:
			answered := m.checkSingleCameraStatusByID(cameraID)
			if retryStatusCheck(retries, cameraID, answered) {
				time.AfterFunc(statusRetryDelay, func() {
					select {
					case m.statusCheckRequest <- cameraID:
					default:
					}
				})
			}
		}
	}
}
