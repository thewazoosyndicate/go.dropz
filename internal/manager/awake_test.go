package manager

import "testing"

func TestNeedsAwake(t *testing.T) {
	m := newTestManager(t)
	if m.needsAwake() {
		t.Fatal("no camera: the computer may suspend")
	}
	seedCamera(t, m, 0, 0, 0)
	if !m.needsAwake() {
		t.Fatal("automatic sync waits for a camera to come back")
	}
	config := m.db.GetConfig()
	config.SyncEnabled = false
	if err := m.db.UpdateConfig(config); err != nil {
		t.Fatal(err)
	}
	if m.needsAwake() {
		t.Fatal("automatic sync off: nothing to wait for")
	}
	if _, err := m.syncCoordinator.RequestMediaDownload("cam1", []string{"100GOPRO/GX010001.MP4"}); err != nil {
		t.Fatal(err)
	}
	if !m.needsAwake() {
		t.Fatal("a requested sync must not be cut by a suspend")
	}
}
