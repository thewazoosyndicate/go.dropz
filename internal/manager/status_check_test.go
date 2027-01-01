package manager

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/manager/syncer"
	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/store"
)

func newTestManager(t *testing.T) *GoProManager {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), "dropz.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := &GoProManager{db: st, log: log}
	m.syncCoordinator = syncer.NewCoordinator(context.Background(), st, nil, log, m.notify, nil, nil)
	return m
}

func seedCamera(t *testing.T, m *GoProManager, photos, videos int32, remainingKB int64) *model.CameraWithState {
	t.Helper()
	err := m.db.AddOrUpdateDiscoveredCamera(&model.DiscoveredCamera{
		CameraState: &model.CameraWithState{
			Camera: model.Camera{ID: "cam1", Name: "GoPro Test", BLEAddress: "AA:BB"},
			Status: model.CameraStatus{LastSeen: time.Now(), IsReachable: true, IsPaired: true, IsManaged: true, LastSynced: time.Now()},
			Metadata: model.CameraMetadata{
				NumPhotos: photos, NumVideos: videos, RemainingSpaceKB: remainingKB,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, _ := m.db.GetCameraByID("cam1")
	return cs
}

func be32(v uint32) []byte { return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)} }

func TestParseIntStatus(t *testing.T) {
	cases := []struct {
		in   []byte
		want int32
	}{
		{[]byte{7}, 7},
		{[]byte{0x01, 0x02}, 258},
		{be32(70000), 70000},
		{be32(0xFFFFFFFF), -1}, // HERO13+ sentinel
		// Invalid lengths must parse as invalid (-1), not a fake zero
		// that would overwrite stored counts and disable detection.
		{nil, -1},
		{[]byte{1, 2, 3}, -1},
	}
	for _, c := range cases {
		if got := ble.ParseIntStatus(c.in); got != c.want {
			t.Errorf("ble.ParseIntStatus(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestProcessStatusResultsQueuesSyncOnNewMedia(t *testing.T) {
	m := newTestManager(t)
	cs := seedCamera(t, m, 10, 5, 1000*1024)

	queued := m.processStatusResults(cs, map[byte][]byte{
		ble.StatusNumTotalPhotos: be32(10), // unchanged
		ble.StatusNumTotalVideos: be32(6),  // one new video
	}, true)
	if !queued {
		t.Fatal("expected sync to be queued on video count increase")
	}
	if len(m.db.GetSyncQueue()) != 1 {
		t.Fatal("sync queue entry missing")
	}
}

func TestProcessStatusResultsIgnoresSentinelCounts(t *testing.T) {
	m := newTestManager(t)
	cs := seedCamera(t, m, 10, 5, 1000*1024)

	// HERO13+ post-wake sentinels: counts -1, SD status 255
	queued := m.processStatusResults(cs, map[byte][]byte{
		ble.StatusNumTotalPhotos: be32(0xFFFFFFFF),
		ble.StatusNumTotalVideos: be32(0xFFFFFFFF),
		ble.StatusSDCardStatus:   {255},
	}, true)
	if queued {
		t.Fatal("sentinel values must not queue a sync")
	}

	got, _ := m.db.GetCameraByID("cam1")
	if got.Metadata.NumPhotos != 10 || got.Metadata.NumVideos != 5 {
		t.Errorf("sentinel overwrote stored counts: %+v", got.Metadata)
	}
	if got.Metadata.SDCardStatusCode == 255 {
		t.Error("sentinel SD status stored")
	}
}

func TestProcessStatusResultsDetectsSpaceDecrease(t *testing.T) {
	m := newTestManager(t)
	cs := seedCamera(t, m, 0, 0, 1000*1024)

	// Counts stay zero but 20MB of space vanished (quick capture footage)
	queued := m.processStatusResults(cs, map[byte][]byte{
		ble.StatusSDCardRemainingKB: be32(1000*1024 - 20*1024),
	}, true)
	if !queued {
		t.Fatal("expected sync on >10MB space decrease")
	}
}

func TestProcessStatusResultsNoChange(t *testing.T) {
	m := newTestManager(t)
	cs := seedCamera(t, m, 10, 5, 1000*1024)

	queued := m.processStatusResults(cs, map[byte][]byte{
		ble.StatusNumTotalPhotos:    be32(10),
		ble.StatusNumTotalVideos:    be32(5),
		ble.StatusSDCardRemainingKB: be32(1000 * 1024),
	}, true)
	if queued {
		t.Fatal("no new media, nothing should be queued")
	}
	if len(m.db.GetSyncQueue()) != 0 {
		t.Fatal("sync queue should be empty")
	}
}

func TestHasNewMediaAgainstBaseline(t *testing.T) {
	synced := model.CameraMetadata{
		NumPhotos: 10, NumVideos: 6, RemainingSpaceKB: 900 * 1024,
		SyncedNumPhotos: 10, SyncedNumVideos: 5, SyncedSpaceKB: 1000 * 1024,
	}
	cases := []struct {
		name           string
		photos, videos int32
		space          int64
		want           bool
	}{
		{"card as synced", 10, 5, 1000 * 1024, false},
		{"seen before, sync failed", 10, 6, 900 * 1024, true},
		{"formatted, fewer clips", 0, 2, 5000 * 1024, true},
		{"formatted, same count", 10, 5, 5000 * 1024, true},
		{"small space drift", 10, 5, 1000*1024 - 100, false},
		{"sentinels", -1, -1, -1, false},
	}
	for _, tc := range cases {
		if got := hasNewMedia(synced, true, tc.photos, tc.videos, tc.space); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestFirstSyncTakesWhatIsOnTheCard(t *testing.T) {
	if !hasNewMedia(model.CameraMetadata{NumVideos: 200}, false, 0, 200, 1000) {
		t.Error("a full card on a never synced camera must read as new")
	}
	if hasNewMedia(model.CameraMetadata{}, false, -1, 0, 1000) {
		t.Error("an empty card holds nothing new")
	}
}

func TestNoSyncQueuedWhileRecording(t *testing.T) {
	m := newTestManager(t)
	cs := seedCamera(t, m, 10, 5, 1000*1024)
	statuses := map[byte][]byte{ble.StatusNumTotalVideos: be32(6)}
	if m.processStatusResults(cs, statuses, false) || len(m.db.GetSyncQueue()) != 0 {
		t.Error("sync queued for a camera in use")
	}
}

func TestStatusCheckRetriesAreBounded(t *testing.T) {
	retries := map[string]int{}
	for i := range statusRetryMax {
		if !retryStatusCheck(retries, "cam1", false) {
			t.Fatalf("attempt %d must be retried", i+1)
		}
	}
	if retryStatusCheck(retries, "cam1", false) {
		t.Fatal("a camera that never answers must wait for its regular check")
	}
	if !retryStatusCheck(retries, "cam1", false) {
		t.Fatal("the next regular check must get its own retries")
	}
	if retryStatusCheck(retries, "cam1", true) || len(retries) != 0 {
		t.Fatal("an answer ends the retries")
	}
}

func TestMissingCardIsReportedNotSynced(t *testing.T) {
	m := newTestManager(t)
	seedCamera(t, m, 0, 5, 1000*1024)
	_ = m.db.UpdateCameraByID("cam1", func(cs *model.CameraWithState) { cs.Metadata.SyncedSpaceKB, cs.Metadata.SyncedNumVideos = 1000*1024, 5 })
	cs, _ := m.db.GetCameraByID("cam1")
	status := func(card byte, videos uint32) bool {
		return m.processStatusResults(cs, map[byte][]byte{
			ble.StatusNumTotalPhotos: be32(0), ble.StatusNumTotalVideos: be32(videos), ble.StatusSDCardStatus: {card},
		}, true)
	}
	if status(model.SDCardRemoved, 0) {
		t.Error("synced without a card")
	}
	cs, _ = m.db.GetCameraByID("cam1")
	if cs.Status.LastSyncError != noCardMessage {
		t.Errorf("error = %q", cs.Status.LastSyncError)
	}
	if !status(0, 6) {
		t.Error("new clip on the returned card not synced")
	}
	if cs, _ = m.db.GetCameraByID("cam1"); cs.Status.LastSyncError != "" {
		t.Errorf("error stays: %q", cs.Status.LastSyncError)
	}
}
