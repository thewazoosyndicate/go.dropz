package manager

// needsAwake: a suspended computer hears no camera come back, and Fedora
// suspends after 15 minutes, even plugged in.
func (m *GoProManager) needsAwake() bool {
	if len(m.db.GetSyncQueue()) > 0 {
		return true
	}
	return m.db.GetConfig().SyncEnabled && len(m.db.GetCamerasForManagedPool()) > 0
}

func (m *GoProManager) updateAwake() {
	wanted := m.needsAwake()
	changed, err := m.awake.Set(wanted)
	if err != nil {
		if !m.awakeFailed {
			m.log.Warn("Cannot keep the computer awake", "err", err)
		}
		m.awakeFailed = true
		return
	}
	m.awakeFailed = false
	if changed {
		m.log.Info("Suspend blocked while cameras are managed", "blocked", wanted)
	}
}
