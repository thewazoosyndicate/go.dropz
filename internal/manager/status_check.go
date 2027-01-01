package manager

import (
	"errors"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/manager/syncer"
	"github.com/dropz/dropz/internal/model"
)

// statusReadyTimeout bounds the wait for real media counts after wake.
const statusReadyTimeout = 8 * time.Second

// A camera carried back in is first heard from the edge of its range, where
// connecting often fails. The regular check is minutes away, or turned off.
const (
	statusRetryDelay = 15 * time.Second
	statusRetryMax   = 3
)

// The camera errors a status check sets, so the next good one may clear them
// without hiding a failed sync.
const (
	refusedMessage = syncer.RefusedMessage
	noCardMessage  = syncer.NoCardMessage
)

// spaceChangeKB is the free-space change that counts as media when the
// file counts do not move.
const spaceChangeKB = 10 * 1024

// enqueueStatusChecks queues BLE status checks for all eligible managed cameras.
// The statusCheckWorker drains the queue; a full channel drops the request,
// which is fine because the next tick re-enqueues.
func (m *GoProManager) enqueueStatusChecks() {
	config := m.db.GetConfig()
	if !config.SyncEnabled {
		return
	}

	managedCameras := m.db.GetCamerasForManagedPool()
	for _, cam := range managedCameras {
		cs := cam.CameraState
		if !cs.Status.IsReachable || cs.Status.IsSyncing || cs.Status.IsPairing {
			continue
		}
		// A paused group is left asleep: no wake-ups, no battery spent
		if m.db.IsCameraSyncPaused(cs.Camera.ID) {
			continue
		}
		select {
		case m.statusCheckRequest <- cs.Camera.ID:
		default:
			m.log.Debug("Status check request dropped, queue full", cs.LogAttrs()...)
		}
	}
}

// retryStatusCheck reports whether another attempt is due, and counts it.
func retryStatusCheck(retries map[string]int, cameraID string, answered bool) bool {
	if answered || retries[cameraID] >= statusRetryMax {
		delete(retries, cameraID)
		return false
	}
	retries[cameraID]++
	return true
}

// checkSingleCameraStatusByID returns false when the camera was asked and did
// not answer; a skipped check returns true, it needs no retry.
func (m *GoProManager) checkSingleCameraStatusByID(cameraID string) bool {
	cs, ok := m.db.GetCameraByID(cameraID)
	if !ok {
		m.log.Warn("Camera not found for status check", "camera_id", cameraID)
		return true
	}
	if !cs.Status.IsReachable || cs.Status.IsSyncing || cs.Status.IsPairing {
		return true
	}
	if cs.Status.StartingFor() > 0 {
		return true
	}
	if m.db.IsCameraSyncPaused(cameraID) {
		m.log.Debug("Status check skipped, group paused", cs.LogAttrs()...)
		return true
	}

	bleAddress := cs.Camera.BLEAddress

	// Another session (settings, pairing, sync) owns the camera: skip;
	// the next tick re-checks.
	release, ok := m.ble.TryAcquireSession(bleAddress)
	if !ok {
		return true
	}
	defer release()

	if err := m.ble.ConnectForStatusCheck(bleAddress); err != nil {
		if errors.Is(err, ble.ErrBondRejected) {
			// The next tick is soon enough: asking a HERO13 again at once
			// cannot help, see ble.BondSettleTime.
			m.log.Warn("Camera refused stored bond, will retry", append(cs.LogAttrs(), "err", err)...)
			_ = m.db.SetLastSyncErrorByID(cs.Camera.ID, refusedMessage)
			m.notify()
			return true
		}
		m.log.Debug("Status check connect failed", append(cs.LogAttrs(), "err", err)...)
		return false
	}

	statusIDs := []byte{
		ble.StatusBatteryPercentage,
		ble.StatusNumTotalPhotos,
		ble.StatusNumTotalVideos,
		ble.StatusSDCardStatus,
		ble.StatusSDCardRemainingKB,
		ble.StatusSystemBusy,
		ble.StatusEncoding,
	}
	// Real counts, not post-wake sentinels, or new-media detection is
	// blind on HERO13+; the camera signals readiness through the values.
	statuses, err := m.ble.QueryStatusesWhenReady(bleAddress, statusIDs, statusReadyTimeout)
	if err != nil {
		m.log.Debug("Status check query failed", append(cs.LogAttrs(), "err", err)...)
		_ = m.ble.Disconnect(bleAddress)
		return false
	}

	if cs.Status.LastSyncError == refusedMessage {
		_ = m.db.SetLastSyncErrorByID(cameraID, "")
	}

	// A sync would only wait for the recording to end, and hold the radio
	// from the other cameras meanwhile. The next check asks again.
	inUse := ble.InUse(statuses)
	syncQueued := m.processStatusResults(cs, statuses, !inUse)

	// A sync already waiting in the queue must find the camera awake:
	// Sleep here and the sync's connect races the camera's shutdown
	// (observed on HERO13: GATT discovery fails against a camera going
	// to sleep, and the camera BLE stack stays wedged afterwards).
	for _, entry := range m.db.GetSyncQueue() {
		if entry.CameraID == cs.Camera.ID {
			syncQueued = true
			break
		}
	}

	// A busy or recording camera must not be put to sleep.
	if inUse {
		// Fires on every poll while recording, hence Debug
		m.log.Debug("Camera busy or recording, leaving it awake", cs.LogAttrs()...)
		_ = m.ble.DisconnectQuietly(bleAddress)
		return true
	}

	if !syncQueued && ble.SleepNeedsReconnect(cs.Metadata.ModelID) {
		_ = m.ble.DisconnectQuietly(bleAddress)
		if err := m.ble.ConnectForStatusCheck(bleAddress); err != nil {
			// Camera stays awake; next status check will retry the sleep
			m.log.Debug("Sleep reconnect failed, camera left awake", append(cs.LogAttrs(), "err", err)...)
			return true
		}
	}

	if syncQueued {
		_ = m.ble.DisconnectQuietly(bleAddress)
	} else {
		_ = m.ble.Disconnect(bleAddress)
	}

	// Trigger sync AFTER BLE disconnect so the sync goroutine
	// sees the device as disconnected and does a full Connect.
	if syncQueued {
		m.syncCoordinator.Wake()
	}
	return true
}

// hasNewMedia compares the card with the last completed sync. Any change
// counts: a format followed by a shorter shoot leaves fewer files, all new.
// Comparing with the last status check instead lost the new media whenever
// the sync it triggered failed. A sync that could not read the card leaves
// only the last check to compare with; -1 means the camera did not report the
// value.
func hasNewMedia(md model.CameraMetadata, everSynced bool, photos, videos int32, spaceKB int64) bool {
	if !everSynced {
		return photos > 0 || videos > 0
	}
	if md.SyncedSpaceKB > 0 {
		spaceDelta := spaceKB - md.SyncedSpaceKB
		return (photos >= 0 && photos != md.SyncedNumPhotos) ||
			(videos >= 0 && videos != md.SyncedNumVideos) ||
			(spaceKB > 0 && max(spaceDelta, -spaceDelta) > spaceChangeKB)
	}
	return (md.NumPhotos > 0 && photos > md.NumPhotos) ||
		(md.NumVideos > 0 && videos > md.NumVideos) ||
		(md.RemainingSpaceKB > 0 && spaceKB > 0 && md.RemainingSpaceKB-spaceKB > spaceChangeKB)
}

// processStatusResults stores the camera's reported state and queues a sync
// when the card holds new media and maySync allows it.
func (m *GoProManager) processStatusResults(cs *model.CameraWithState, statuses map[byte][]byte, maySync bool) bool {
	// A response can omit any status ID; a missing one must not overwrite
	// the stored value with zero, or new-media detection (which requires a
	// nonzero old count) is silently disabled from then on.
	var newBattery int32
	newPhotos, newVideos := int32(-1), int32(-1)
	var newSDStatus int32 = 255
	var newRemainingKB int64 = -1

	if v, ok := statuses[ble.StatusBatteryPercentage]; ok && len(v) >= 1 {
		newBattery = int32(v[0])
	}
	if v, ok := statuses[ble.StatusNumTotalPhotos]; ok {
		newPhotos = ble.ParseIntStatus(v)
	}
	if v, ok := statuses[ble.StatusNumTotalVideos]; ok {
		newVideos = ble.ParseIntStatus(v)
	}
	if v, ok := statuses[ble.StatusSDCardStatus]; ok && len(v) >= 1 {
		newSDStatus = int32(v[0])
	}
	if v, ok := statuses[ble.StatusSDCardRemainingKB]; ok {
		newRemainingKB = ble.ParseInt64Status(v)
	}

	_ = m.db.UpdateCameraByID(cs.Camera.ID, func(cs *model.CameraWithState) {
		if newBattery > 0 {
			cs.Metadata.BatteryLevel = newBattery
		}
		// HERO13+ returns 0xFFFFFFFF (-1 as int32) and 0xFF (255) as sentinel
		// values after sleep/wake when the camera can't read the SD card yet.
		// Only overwrite stored values when the camera returns valid data.
		if newPhotos >= 0 {
			cs.Metadata.NumPhotos = newPhotos
		}
		if newVideos >= 0 {
			cs.Metadata.NumVideos = newVideos
		}
		if newSDStatus != 255 {
			cs.Metadata.SDCardStatusCode = newSDStatus
		}
		if newRemainingKB > 0 || (newRemainingKB == 0 && newSDStatus == 0) {
			cs.Metadata.RemainingSpaceKB = newRemainingKB
		}
	})

	m.log.Debug("Status check result", append(cs.LogAttrs(),
		"battery", newBattery, "photos", newPhotos, "videos", newVideos, "sd", newSDStatus, "remaining_kb", newRemainingKB)...)

	if newSDStatus == model.SDCardRemoved {
		// Its empty counts would look like a change worth a sync
		maySync = false
		_ = m.db.SetLastSyncErrorByID(cs.Camera.ID, noCardMessage)
	} else if newSDStatus != 255 && cs.Status.LastSyncError == noCardMessage {
		_ = m.db.SetLastSyncErrorByID(cs.Camera.ID, "")
	}

	everSynced := !cs.Status.LastSynced.IsZero()
	if !maySync || !hasNewMedia(cs.Metadata, everSynced, newPhotos, newVideos, newRemainingKB) || !m.syncCoordinator.RequestAutoSync(cs.Camera.ID) {
		m.notify()
		return false
	}

	m.log.Info("New media detected, sync queued", append(cs.LogAttrs(), "photos", newPhotos, "videos", newVideos)...)
	m.notify()
	return true
}
