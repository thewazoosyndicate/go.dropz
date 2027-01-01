package manager

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/model"
)

// buildSettingsSnapshot merges current values with the camera-reported
// capabilities into the stored representation.
func buildSettingsSnapshot(values map[uint16]int64, caps map[uint16][]int64) []model.CameraSetting {
	settings := make([]model.CameraSetting, 0, len(values))
	for id, value := range values {
		s := model.CameraSetting{
			ID:        int32(id),
			Name:      ble.SettingLabel(id),
			Value:     value,
			ValueName: ble.OptionLabel(id, value),
		}
		for _, opt := range caps[id] {
			s.Options = append(s.Options, model.SettingOption{Value: opt, Name: ble.OptionLabel(id, opt)})
		}
		sort.Slice(s.Options, func(i, j int) bool { return s.Options[i].Value < s.Options[j].Value })
		settings = append(settings, s)
	}
	sort.Slice(settings, func(i, j int) bool { return settings[i].ID < settings[j].ID })
	return settings
}

const (
	// How long the link stays up after a settings action
	settingsLinger = 45 * time.Second
	// Cameras of a group set at the same time. A camera takes few links, and
	// so does a computer's adapter.
	groupParallel = 3
)

// settingsSession runs op on a connected camera and leaves it awake.
// Requires a managed, paired, idle camera.
func (m *GoProManager) settingsSession(cameraID string, op func(bleAddress string) error) error {
	cs, ok := m.db.GetCameraByID(cameraID)
	if !ok {
		return fmt.Errorf("%w: %s", model.ErrCameraNotFound, cameraID)
	}
	if !cs.InManagedPool() || !cs.Status.IsPaired {
		return fmt.Errorf("%w: %s", model.ErrNotManagedPaired, cs.Camera.Name)
	}
	if cs.Status.IsSyncing {
		return fmt.Errorf("camera %s is syncing", cs.Camera.Name)
	}
	if wait := cs.Status.StartingFor(); wait > 0 {
		return fmt.Errorf("the camera may still be starting, try again in %s", wait.Round(time.Second))
	}
	bleAddress := cs.Camera.BLEAddress

	// Wait out a short holder (status check); fail if one keeps it (sync).
	release, err := m.ble.AcquireSettingsSession(bleAddress, 15*time.Second)
	if err != nil {
		return err
	}
	defer release()

	err = m.BLEOperation(m.ctx, func() error {
		resumed := m.ble.IsConnected(bleAddress)
		err := m.onSettingsLink(bleAddress, op)
		if err != nil && resumed && !errors.Is(err, errCameraInUse) {
			// The camera may have left since the last action
			err = m.onSettingsLink(bleAddress, op)
		}
		return err
	})
	if errors.Is(err, ble.ErrNoAnswer) {
		m.log.Info("No answer for a settings action", append(cs.LogAttrs(), "err", err)...)
		return errors.New("no answer over Bluetooth, is the camera on and nearby?")
	}
	return err
}

func (m *GoProManager) onSettingsLink(bleAddress string, op func(bleAddress string) error) error {
	if err := m.ble.ConnectForStatusCheck(bleAddress); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	if err := op(bleAddress); err != nil {
		_ = m.ble.DisconnectQuietly(bleAddress)
		return err
	}
	m.ble.Linger(bleAddress, settingsLinger)
	return nil
}

// readCapabilities asks for every option at once: a quarter of a second
// instead of three. Asking one by one, the way the official SDK does, is the
// fallback. Settings without a name are left without options, since the user
// could not tell what they change.
func (m *GoProManager) readCapabilities(bleAddress string, values map[uint16]int64) map[uint16][]int64 {
	caps, err := m.ble.GetSettingCapabilities(bleAddress, nil)
	if err == nil && len(caps) > 0 {
		for id := range caps {
			if _, named := ble.SettingDefs[id]; !named {
				delete(caps, id)
			}
		}
		return caps
	}
	m.log.Debug("Reading all setting options at once failed", "ble_addr", bleAddress, "err", err)

	caps = make(map[uint16][]int64)
	for id := range values {
		// The capability query has no 2-byte form
		if _, named := ble.SettingDefs[id]; !named || id > 0xFF {
			continue
		}
		one, err := m.ble.GetSettingCapabilities(bleAddress, []uint16{id})
		if err != nil {
			m.log.Debug("Setting capability query failed", "setting", id, "err", err)
			if !m.ble.IsConnected(bleAddress) {
				break
			}
			continue
		}
		caps[id] = one[id]
	}
	return caps
}

// refreshSettings reads the settings on an open connection and stores them.
func (m *GoProManager) refreshSettings(cameraID, bleAddress string) ([]model.CameraSetting, error) {
	values, err := m.ble.GetSettingValues(bleAddress, nil)
	if err != nil {
		return nil, err
	}
	snapshot := buildSettingsSnapshot(values, m.readCapabilities(bleAddress, values))
	_ = m.db.UpdateCameraByID(cameraID, func(cs *model.CameraWithState) {
		cs.Metadata.Settings = snapshot
		cs.Metadata.SettingsUpdated = time.Now()
	})
	m.notify()
	return snapshot, nil
}

// RefreshCameraSettings reads the camera's settings and capabilities over
// BLE and returns the stored snapshot.
func (m *GoProManager) RefreshCameraSettings(cameraID string) ([]model.CameraSetting, time.Time, error) {
	var snapshot []model.CameraSetting
	err := m.settingsSession(cameraID, func(bleAddress string) error {
		var opErr error
		snapshot, opErr = m.refreshSettings(cameraID, bleAddress)
		return opErr
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	return snapshot, time.Now(), nil
}

// GetCameraSettings returns the last-known snapshot without touching the
// camera; empty if never refreshed.
func (m *GoProManager) GetCameraSettings(cameraID string) ([]model.CameraSetting, time.Time, error) {
	cs, ok := m.db.GetCameraByID(cameraID)
	if !ok {
		return nil, time.Time{}, fmt.Errorf("%w: %s", model.ErrCameraNotFound, cameraID)
	}
	return cs.Metadata.Settings, cs.Metadata.SettingsUpdated, nil
}

var errCameraInUse = errors.New("camera is busy or recording")

// ApplyCameraSettings writes the requested values over BLE.
// A busy or recording camera is refused entirely.
func (m *GoProManager) ApplyCameraSettings(cameraID string, changes map[int32]int64) ([]model.SettingApplyResult, error) {
	if len(changes) == 0 {
		return nil, fmt.Errorf("no settings to apply")
	}
	for id := range changes {
		if id < 0 || id > 0xFFFF {
			return nil, fmt.Errorf("setting id %d out of range", id)
		}
	}

	var results []model.SettingApplyResult
	err := m.settingsSession(cameraID, func(bleAddress string) error {
		statuses, err := m.ble.QueryStatuses(bleAddress, []byte{ble.StatusSystemBusy, ble.StatusEncoding})
		if err != nil {
			return fmt.Errorf("status query: %w", err)
		}
		if ble.InUse(statuses) {
			return errCameraInUse
		}
		results, err = writeSettings(changes, func(id uint16, value int64) error {
			err := m.ble.SetSetting(bleAddress, id, value)
			if err != nil && !errors.Is(err, ble.ErrSettingRejected) && m.ble.IsConnected(bleAddress) {
				// The camera is still there: the other settings may go through
				return fmt.Errorf("%w: %w", ble.ErrSettingRejected, err)
			}
			return err
		})
		if err != nil {
			return err
		}
		rejected := 0
		for _, r := range results {
			if r.Error != "" {
				rejected++
				m.log.Warn("Setting rejected by camera", "camera_id", cameraID,
					"setting", r.ID, "name", ble.SettingLabel(uint16(r.ID)), "err", r.Error)
			}
		}
		m.log.Info("Camera settings applied", "camera_id", cameraID, "applied", len(results)-rejected, "rejected", rejected)

		// One change can alter other settings and what they offer
		if _, err := m.refreshSettings(cameraID, bleAddress); err != nil {
			m.log.Warn("Settings refresh after apply failed", "camera_id", cameraID, "err", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// writeSettings sets each value, then retries the refused ones once: settings
// depend on each other (resolution limits frame rate), and a value refused at
// first may be valid now. Ascending IDs put resolution before frame rate.
// Anything but a refusal ends it, since the link is gone.
func writeSettings(changes map[int32]int64, set func(id uint16, value int64) error) ([]model.SettingApplyResult, error) {
	results := make([]model.SettingApplyResult, 0, len(changes))
	for id := range changes {
		results = append(results, model.SettingApplyResult{ID: id})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].ID < results[j].ID })

	for pass := range 2 {
		for i := range results {
			r := &results[i]
			if pass > 0 && r.Error == "" {
				continue
			}
			err := set(uint16(r.ID), changes[r.ID])
			if err != nil && !errors.Is(err, ble.ErrSettingRejected) {
				return nil, err
			}
			r.Error = ""
			if err != nil {
				r.Error = err.Error()
			}
		}
	}
	return results, nil
}

// ApplyGroupSettings applies the same changes to every camera in a group.
// Each camera accepts what its model and state allow; per-camera results
// report the rest.
func (m *GoProManager) ApplyGroupSettings(groupID string, changes map[int32]int64) ([]model.GroupSettingsResult, error) {
	group, ok := m.db.GetGroup(groupID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", model.ErrGroupNotFound, groupID)
	}
	// An unmanaged camera keeps its place in the group, but the user cannot
	// see it there
	members := slices.DeleteFunc(slices.Clone(group.CameraIDs), func(id string) bool {
		cs, ok := m.db.GetCameraByID(id)
		return !ok || !cs.InManagedPool()
	})
	if len(members) == 0 {
		return nil, fmt.Errorf("group %s has no cameras", group.Name)
	}

	results := make([]model.GroupSettingsResult, len(members))
	slots := make(chan struct{}, groupParallel)
	var wg sync.WaitGroup
	for i, cameraID := range members {
		r := &results[i]
		r.CameraID = cameraID
		// Waiting for a camera known to be away would hold up the others
		if cs, ok := m.db.GetCameraByID(cameraID); ok && !cs.Status.IsReachable {
			r.Error = "camera is off or out of range"
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			applied, err := m.ApplyCameraSettings(cameraID, changes)
			if err != nil {
				r.Error = err.Error()
				return
			}
			r.Results = applied
		})
	}
	wg.Wait()

	failed := 0
	for _, r := range results {
		if r.Error != "" {
			failed++
			m.log.Warn("Group settings skipped camera", "group_id", groupID, "camera_id", r.CameraID, "err", r.Error)
		}
	}
	m.log.Info("Group settings applied", "group_id", groupID, "group", group.Name,
		"cameras", len(results), "failed", failed)
	return results, nil
}
