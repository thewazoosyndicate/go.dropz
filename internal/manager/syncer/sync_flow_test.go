package syncer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/wifi"
)

// fakeBLE answers every call successfully and counts connects/disconnects.
type fakeBLE struct {
	connects    atomic.Int32
	disconnects atomic.Int32
	// set to fail Connect with this error
	connectErr error
	// merged into QueryStatuses responses (busy/encoding stay idle)
	statuses map[byte][]byte
}

func (f *fakeBLE) AcquireSession(string, time.Duration) (func(), error) { return func() {}, nil }
func (f *fakeBLE) Connect(string) error {
	f.connects.Add(1)
	return f.connectErr
}
func (f *fakeBLE) Disconnect(string) error { f.disconnects.Add(1); return nil }
func (f *fakeBLE) KeepAlive(string) error  { return nil }
func (f *fakeBLE) QueryStatuses(string, []byte) (map[byte][]byte, error) {
	// idle: busy=0, encoding=0
	out := map[byte][]byte{ble.StatusSystemBusy: {0}, ble.StatusEncoding: {0}}
	for k, v := range f.statuses {
		out[k] = v
	}
	return out, nil
}
func (f *fakeBLE) WaitForWiFiAPReady(string, time.Duration) error { return nil }
func (f *fakeBLE) SetAPControl(string, ble.WiFiAPMode) error      { return nil }

// fakeWiFi serves one media file and records download selections.
type fakeWiFi struct {
	downloadedNames []string
	disconnects     atomic.Int32
	factoryCalls    atomic.Int32
	// non-zero FileCount: reported to the progress callback once
	progress    wifi.DownloadProgress
	failed      int
	downloadErr error
	onList      func()
	connectErr  error
	older       []wifi.MediaFile
}

func (f *fakeWiFi) Connect(context.Context, string, string) error { return f.connectErr }
func (f *fakeWiFi) Disconnect() error                             { f.disconnects.Add(1); return nil }
func (f *fakeWiFi) GetCameraStatus(context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}
func (f *fakeWiFi) ListMedia(context.Context) ([]wifi.MediaFile, error) {
	if f.onList != nil {
		f.onList()
	}
	return append([]wifi.MediaFile{{Name: "GX010001.MP4", CameraPath: "100GOPRO/GX010001.MP4", Size: 42, CreatedAt: time.Now()}}, f.older...), nil
}
func (f *fakeWiFi) SetTurboTransfer(context.Context, bool) error { return nil }
func (f *fakeWiFi) Download(_ context.Context, dir string, media []wifi.MediaFile, _ map[string]string, progress wifi.ProgressFunc) (wifi.DownloadSummary, error) {
	for _, m := range media {
		f.downloadedNames = append(f.downloadedNames, m.Name)
	}
	if progress != nil && f.progress.FileCount > 0 {
		progress(f.progress)
	}
	// The skip guard's catalog check stats this file; a fake download
	// must leave it on disk like the real one does.
	_ = os.WriteFile(filepath.Join(dir, "GX010001.MP4"), make([]byte, 42), 0644)
	summary := wifi.DownloadSummary{Downloaded: len(media), Failed: f.failed}
	return summary, f.downloadErr
}
func (f *fakeWiFi) DownloadThumbnail(context.Context, string, string) error { return nil }
func (f *fakeWiFi) DownloadLRV(_ context.Context, _, outPath string) error {
	return os.WriteFile(outPath, []byte("lrv"), 0644)
}

func newFlowCoordinator(t *testing.T) (*Coordinator, *fakeBLE, *fakeWiFi, *SyncTask) {
	t.Helper()
	c, st := newTestCoordinator(t)
	fb := &fakeBLE{}
	fw := &fakeWiFi{}
	c.ble = fb
	c.wifiFactory = func() wifiClient { fw.factoryCalls.Add(1); return fw }
	c.bleOperation = func(ctx context.Context, op func() error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return op()
	}

	cfg := st.GetConfig()
	cfg.DestinationFolder = filepath.Join(t.TempDir(), "library")
	cfg.SyncEnabled = true
	if err := st.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: true, IsPaired: true, IsReachable: true})
	_ = st.UpdateCameraByID("cam1", func(cs *model.CameraWithState) {
		cs.Camera.WiFiSSID = "GP12345678"
		cs.Camera.WiFiPassword = "secret"
	})
	if err := st.AddSyncQueueEntry(entry("cam1")); err != nil {
		t.Fatal(err)
	}
	task, ok := c.tryClaimCamera("cam1")
	if !ok {
		t.Fatal("claim failed")
	}
	return c, fb, fw, task
}

func TestPerformCameraSyncHappyPath(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if fb.connects.Load() != 1 || fb.disconnects.Load() != 1 {
		t.Errorf("BLE connects=%d disconnects=%d, want 1/1", fb.connects.Load(), fb.disconnects.Load())
	}
	if fw.disconnects.Load() != 1 {
		t.Errorf("WiFi disconnects=%d, want 1", fw.disconnects.Load())
	}
	cs, _ := c.db.GetCameraByID("cam1")
	if cs.Status.IsSyncing {
		t.Error("IsSyncing not cleared")
	}
	if !cs.Status.IsSynced {
		t.Error("full sync must mark the camera synced")
	}
	if cs.Status.LastSyncError != "" {
		t.Errorf("unexpected sync error: %q", cs.Status.LastSyncError)
	}
	if len(c.db.GetSyncQueue()) != 0 {
		t.Error("queue entry not removed")
	}
}

func TestPerformCameraSyncSelectionStaysUnsynced(t *testing.T) {
	c, _, fw, task := newFlowCoordinator(t)
	task.FileNames = []string{"GX010001.MP4"}

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if len(fw.downloadedNames) != 1 || fw.downloadedNames[0] != "GX010001.MP4" {
		t.Errorf("selection not passed through, got %v", fw.downloadedNames)
	}
	cs, _ := c.db.GetCameraByID("cam1")
	if cs.Status.IsSynced {
		t.Error("selection download must not mark the camera synced")
	}
}

func TestPerformCameraSyncCancelledStillTearsDown(t *testing.T) {
	c, fb, _, task := newFlowCoordinator(t)
	task.Cancel()

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	// Connect is skipped (ctx already cancelled) so nothing to tear down,
	// and the failure must be recorded without wedging the task table.
	if fb.connects.Load() != 0 {
		t.Errorf("connect ran on a cancelled task")
	}
	c.mutex.RLock()
	_, active := c.activeTasks["cam1"]
	c.mutex.RUnlock()
	if active {
		t.Error("cancelled task still active")
	}
}

// seedCleanState makes cam1 a fully-synced camera whose BLE statuses match
// the stored baseline, with a complete catalog on disk.
func seedCleanState(t *testing.T, c *Coordinator, fb *fakeBLE) {
	t.Helper()
	_ = c.db.MarkCameraSyncedByID("cam1")
	_ = c.db.UpdateCameraByID("cam1", func(cs *model.CameraWithState) {
		cs.Metadata.SyncedNumPhotos = 10
		cs.Metadata.SyncedNumVideos = 5
		cs.Metadata.SyncedSpaceKB = 1000 * 1024
	})
	fb.statuses = map[byte][]byte{
		ble.StatusNumTotalPhotos:    be32t(10),
		ble.StatusNumTotalVideos:    be32t(5),
		ble.StatusSDCardRemainingKB: be32t(1000 * 1024),
	}
	cfg := c.db.GetConfig()
	if err := WriteCatalog(filepath.Join(cfg.DestinationFolder, "GP12345678"), nil); err != nil {
		t.Fatal(err)
	}
}

func be32t(v uint32) []byte { return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)} }

func TestPerformCameraSyncSkipsWiFiWhenClean(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	seedCleanState(t, c, fb)

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if fw.factoryCalls.Load() != 0 {
		t.Error("clean camera must not get a WiFi cycle")
	}
	if fb.disconnects.Load() != 1 {
		t.Errorf("BLE disconnects=%d, want 1", fb.disconnects.Load())
	}
	cs, _ := c.db.GetCameraByID("cam1")
	if !cs.Status.IsSynced || cs.Status.LastSyncError != "" {
		t.Error("skip must record a clean synced state")
	}
	if len(c.db.GetSyncQueue()) != 0 {
		t.Error("queue entry not removed")
	}
}

func TestPerformCameraSyncRunsFullWhenSpaceChanged(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	seedCleanState(t, c, fb)
	// One new photo on the card: free space differs by a few KB
	fb.statuses[ble.StatusSDCardRemainingKB] = be32t(1000*1024 - 4)

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if fw.factoryCalls.Load() != 1 {
		t.Error("changed free space must force the WiFi cycle")
	}
}

func TestPerformCameraSyncSelectionNeverSkips(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	seedCleanState(t, c, fb)
	task.FileNames = []string{"GX010001.MP4"}

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if fw.factoryCalls.Load() != 1 {
		t.Error("explicit selection must always get the WiFi cycle")
	}
}

func TestPerformCameraSyncBondRejectedKeepsPairing(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	fb.connectErr = fmt.Errorf("3 consecutive aborted connects while advertising: %w", ble.ErrBondRejected)

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	cs, _ := c.db.GetCameraByID("cam1")
	if !cs.Status.IsPaired {
		t.Error("bond rejection must keep the paired flag")
	}
	if cs.Status.LastSyncError != RefusedMessage {
		t.Errorf("lastSyncError = %q", cs.Status.LastSyncError)
	}
	if fw.factoryCalls.Load() != 0 {
		t.Error("no WiFi cycle on a failed connect")
	}
}

// The bench-found bug: a status check detects new media and refreshes the
// live counts; the queued sync must still run the full cycle because the
// camera differs from the last-sync baseline, not from the live values.
func TestSyncDoesNotSkipAfterStatusCheckMovedLiveCounts(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	seedCleanState(t, c, fb)
	// Camera recorded one clip: camera reports 6 videos, and a status
	// check already stored 6 in the live metadata.
	fb.statuses[ble.StatusNumTotalVideos] = be32t(6)
	_ = c.db.UpdateCameraByID("cam1", func(cs *model.CameraWithState) {
		cs.Metadata.NumVideos = 6
	})

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if fw.factoryCalls.Load() != 1 {
		t.Error("new media behind a refreshed live count must force the WiFi cycle")
	}
}

func TestDownloadProgressStreamsToQueueEntry(t *testing.T) {
	c, _, fw, task := newFlowCoordinator(t)
	fw.progress = wifi.DownloadProgress{
		FileIndex: 3, FileCount: 17, FileName: "GX010003.MP4",
		FileBytes: 5, FileTotal: 10,
		BytesDone: 100, BytesTotal: 400, RateBps: 42,
	}
	// The entry is gone once the sync finishes; snapshot it from the
	// notifier that fires on every progress write.
	var got *model.SyncQueueEntry
	c.notifier = func() {
		for _, e := range c.db.GetSyncQueue() {
			if e.FileName != "" {
				snapshot := *e
				got = &snapshot
			}
		}
	}

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if got == nil {
		t.Fatal("no queue entry carried download detail")
	}
	if got.FileIndex != 3 || got.FileCount != 17 || got.FileName != "GX010003.MP4" {
		t.Errorf("file detail = %d/%d %q", got.FileIndex, got.FileCount, got.FileName)
	}
	if got.BytesDone != 100 || got.BytesTotal != 400 || got.RateBps != 42 {
		t.Errorf("byte detail = %d/%d at %d", got.BytesDone, got.BytesTotal, got.RateBps)
	}
	// 60 + 39 * 100/400
	if got.ProgressPercent != 69 {
		t.Errorf("percent = %d, want 69", got.ProgressPercent)
	}
	if got.CurrentOperation != "Downloading GX010003.MP4" {
		t.Errorf("operation = %q", got.CurrentOperation)
	}
}

func TestSyncRecordsCompletedSession(t *testing.T) {
	c, _, _, task := newFlowCoordinator(t)

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	history := c.db.GetSyncHistory(0, "")
	if len(history) != 1 {
		t.Fatalf("history len = %d, want 1", len(history))
	}
	s := history[0]
	if s.Outcome != model.SyncOutcomeComplete || s.Error != "" || s.Selection {
		t.Errorf("session = %+v, want complete full sync", s)
	}
	if s.FinishedAt.Before(s.StartedAt) {
		t.Error("finished before started")
	}
	want := []model.SyncPhase{model.SyncPhaseConnect, model.SyncPhaseLink, model.SyncPhaseCatalog, model.SyncPhaseTransfer}
	if len(s.Phases) != len(want) {
		t.Fatalf("phases = %v, want %v", s.Phases, want)
	}
	for i, p := range s.Phases {
		if p.Phase != want[i] {
			t.Errorf("phase %d = %s, want %s", i, p.Phase, want[i])
		}
		if p.FinishedAt.IsZero() {
			t.Errorf("phase %s left open", p.Phase)
		}
	}
}

func TestSyncRecordsFailedSessionWithStep(t *testing.T) {
	c, fb, _, task := newFlowCoordinator(t)
	fb.connectErr = fmt.Errorf("radio off")

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	history := c.db.GetSyncHistory(0, "cam1")
	if len(history) != 1 {
		t.Fatalf("history len = %d, want 1", len(history))
	}
	s := history[0]
	if s.Outcome != model.SyncOutcomeFailed || s.Error != "BLE connection failed" {
		t.Errorf("outcome = %s %q, want failed with the step's user message", s.Outcome, s.Error)
	}
	if s.FailedStep != "Connecting via BLE" || s.StepIndex != 2 || s.StepCount != 10 {
		t.Errorf("failed step = %q at %d/%d", s.FailedStep, s.StepIndex, s.StepCount)
	}
}

func TestSyncRecordsUpToDateSession(t *testing.T) {
	c, fb, _, task := newFlowCoordinator(t)
	seedCleanState(t, c, fb)

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	history := c.db.GetSyncHistory(1, "")
	if len(history) != 1 || history[0].Outcome != model.SyncOutcomeUpToDate {
		t.Fatalf("history = %+v, want one up-to-date session", history)
	}
	// The BLE verify never reaches the link phase
	for _, p := range history[0].Phases {
		if p.Phase != model.SyncPhaseConnect {
			t.Errorf("unexpected phase %s on a skipped sync", p.Phase)
		}
	}
}

func TestCancelledSyncRecordsCancelled(t *testing.T) {
	c, _, _, task := newFlowCoordinator(t)
	task.Cancel()

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	history := c.db.GetSyncHistory(0, "")
	if len(history) != 1 || history[0].Outcome != model.SyncOutcomeCancelled {
		t.Fatalf("history = %+v, want one cancelled session", history)
	}
	if history[0].Error != "" {
		t.Errorf("a cancel is not a fault, got error %q", history[0].Error)
	}
}

func TestSyncFileStatesReachQueueEntryAndHistory(t *testing.T) {
	c, _, fw, task := newFlowCoordinator(t)
	fw.progress = wifi.DownloadProgress{
		FileIndex: 2, FileCount: 2, FileName: "GX010002.MP4",
		Files: []wifi.FileStatus{
			{Name: "GX010001.MP4", Size: 10, State: wifi.FileDone, LocalPath: "/lib/GX010001.MP4", Duration: 1500 * time.Millisecond},
			{Name: "GX010002.MP4", Size: 20, State: wifi.FileFailed, Err: "connection reset"},
			{Name: "GX010000.MP4", Size: 5, State: wifi.FileSkipped, LocalPath: "/lib/GX010000.MP4"},
		},
	}
	var streamed []model.SyncFile
	c.notifier = func() {
		for _, e := range c.db.GetSyncQueue() {
			if len(e.Files) > 0 {
				streamed = e.Files
			}
		}
	}

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if len(streamed) != 3 || streamed[0].State != model.SyncFileDone || streamed[1].Error != "connection reset" {
		t.Errorf("queue entry files = %+v", streamed)
	}
	s := c.db.GetSyncHistory(1, "")[0]
	if s.FilesDownloaded != 1 || s.FilesFailed != 1 || s.FilesSkipped != 1 || s.BytesDownloaded != 10 {
		t.Errorf("counts = %d/%d/%d %dB", s.FilesDownloaded, s.FilesFailed, s.FilesSkipped, s.BytesDownloaded)
	}
	if s.Files[0].DurationMs != 1500 || s.Files[0].LocalPath != "/lib/GX010001.MP4" {
		t.Errorf("file detail = %+v", s.Files[0])
	}
}

// A completed full sync snapshots the baseline; the next sync skips.
func TestSecondSyncSkipsAfterFullSync(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	fb.statuses = map[byte][]byte{
		ble.StatusNumTotalPhotos:    be32t(10),
		ble.StatusNumTotalVideos:    be32t(5),
		ble.StatusSDCardRemainingKB: be32t(1000 * 1024),
	}

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task) // full: no baseline yet

	if fw.factoryCalls.Load() != 1 {
		t.Fatal("first sync must run the full cycle")
	}

	_ = c.db.AddSyncQueueEntry(entry("cam1"))
	task2, ok := c.tryClaimCamera("cam1")
	if !ok {
		t.Fatal("second claim failed")
	}
	c.syncSem <- struct{}{}
	c.PerformCameraSync(task2)

	if fw.factoryCalls.Load() != 1 {
		t.Error("second sync must skip using the baseline stored by the first")
	}
}

func TestFailedFilesFailTheSync(t *testing.T) {
	cases := []struct {
		name   string
		failed int
		err    error
		want   string
	}{
		{"some files", 2, nil, "2 of 3 files failed to download"},
		{"disk full", 1, fmt.Errorf("x: %w", wifi.ErrDiskFull), "Destination disk is full"},
		{"link lost", 1, fmt.Errorf("x: %w", wifi.ErrLinkLost), "Lost the camera's WiFi during the download"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _, fw, task := newFlowCoordinator(t)
			fw.failed, fw.downloadErr = tc.failed, tc.err

			c.syncSem <- struct{}{}
			c.PerformCameraSync(task)

			cs, _ := c.db.GetCameraByID("cam1")
			if cs.Status.IsSynced || cs.Status.LastSyncError != tc.want {
				t.Errorf("synced=%v error=%q, want a failure saying %q", cs.Status.IsSynced, cs.Status.LastSyncError, tc.want)
			}
			if s := c.db.GetSyncHistory(1, "")[0]; s.Outcome != model.SyncOutcomeFailed {
				t.Errorf("outcome = %s", s.Outcome)
			}
			if cs.Metadata.SyncedSpaceKB != 0 {
				t.Error("a failed sync must not move the baseline")
			}
			if _, retrying := c.retries["cam1"]; !retrying {
				t.Error("no retry scheduled")
			}
		})
	}
}

// A clip shot while the sync downloads is not in the media list: it must
// still differ from the stored baseline.
func TestBaselinePredatesMediaList(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	fb.statuses = map[byte][]byte{
		ble.StatusNumTotalPhotos:    be32t(10),
		ble.StatusNumTotalVideos:    be32t(5),
		ble.StatusSDCardRemainingKB: be32t(1000 * 1024),
	}
	fw.onList = func() { fb.statuses[ble.StatusNumTotalVideos] = be32t(6) }

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	cs, _ := c.db.GetCameraByID("cam1")
	if cs.Metadata.SyncedNumVideos != 5 {
		t.Errorf("baseline videos = %d, want the 5 the list was made from", cs.Metadata.SyncedNumVideos)
	}
}

func TestSelectionLeavesSyncHealthAlone(t *testing.T) {
	c, _, fw, task := newFlowCoordinator(t)
	task.FileNames = []string{"GX010001.MP4"}
	_ = c.db.SetLastSyncErrorByID("cam1", "earlier failure")
	fw.failed = 1

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if cs, _ := c.db.GetCameraByID("cam1"); cs.Status.LastSyncError != "earlier failure" {
		t.Errorf("error = %q, want the full sync's", cs.Status.LastSyncError)
	}
	if s := c.db.GetSyncHistory(1, "")[0]; s.Outcome != model.SyncOutcomeFailed || s.Error == "" {
		t.Errorf("history = %+v, want the failed selection", s)
	}
	if len(c.retries) != 0 {
		t.Error("a selection must not schedule a full retry")
	}
}

// A join cut short can still go through once nobody waits for it.
func TestFailedJoinStillLeavesTheCameraNetwork(t *testing.T) {
	c, _, fw, task := newFlowCoordinator(t)
	fw.connectErr = context.Canceled

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if fw.disconnects.Load() != 1 {
		t.Errorf("WiFi disconnects = %d, want 1", fw.disconnects.Load())
	}
}

func TestNoAnswerIsExplained(t *testing.T) {
	c, fb, _, task := newFlowCoordinator(t)
	fb.connectErr = fmt.Errorf("connect: %w", ble.ErrNoAnswer)

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	cs, _ := c.db.GetCameraByID("cam1")
	if !strings.Contains(cs.Status.LastSyncError, "No answer over Bluetooth") {
		t.Errorf("error shown = %q", cs.Status.LastSyncError)
	}
}

func TestMissingLibraryFolderFailsBeforeTheRadio(t *testing.T) {
	c, fb, _, task := newFlowCoordinator(t)
	inTheWay := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(inTheWay, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := c.db.GetConfig()
	cfg.DestinationFolder = filepath.Join(inTheWay, "library")
	if err := c.db.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	cs, _ := c.db.GetCameraByID("cam1")
	if fb.connects.Load() != 0 || !strings.Contains(cs.Status.LastSyncError, "Library folder not available") {
		t.Errorf("connects = %d, error = %q", fb.connects.Load(), cs.Status.LastSyncError)
	}
}

func TestQuittingKeepsTheRequest(t *testing.T) {
	c, _, _, task := newFlowCoordinator(t)
	ctx, quit := context.WithCancel(context.Background())
	c.ctx = ctx
	quit()
	task.Cancel()

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	if len(c.db.GetSyncQueue()) != 1 {
		t.Error("the request must survive to the next launch")
	}
}

func TestMissingLibraryIsAnErrorOnceSynced(t *testing.T) {
	c, _, _, _ := newFlowCoordinator(t)
	if _, _, err := c.GetVideosByCamera("", time.Time{}, time.Time{}, 0, 0); err != nil {
		t.Errorf("before a first sync: %v", err)
	}
	_ = c.db.MarkCameraSyncedByID("cam1")
	if _, _, err := c.GetVideosByCamera("", time.Time{}, time.Time{}, 0, 0); err == nil {
		t.Error("a library that vanished must not look empty")
	}
}

func TestSyncCountsWhatOnlyTheCameraHas(t *testing.T) {
	c, _, fw, task := newFlowCoordinator(t)
	fw.older = []wifi.MediaFile{{Name: "GX010000.MP4", CameraPath: "100GOPRO/GX010000.MP4", Size: 7, CreatedAt: time.Now().AddDate(0, -1, 0)}}

	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)

	cs, _ := c.db.GetCameraByID("cam1")
	if cs.Metadata.OnlyOnCameraFiles != 1 || cs.Metadata.OnlyOnCameraBytes != 7 {
		t.Errorf("left on camera = %d files, %d bytes, want 1 and 7",
			cs.Metadata.OnlyOnCameraFiles, cs.Metadata.OnlyOnCameraBytes)
	}
}

func TestNoCardIsSaidBeforeTheWiFi(t *testing.T) {
	c, fb, fw, task := newFlowCoordinator(t)
	fb.statuses = map[byte][]byte{ble.StatusSDCardStatus: {model.SDCardRemoved}}
	c.syncSem <- struct{}{}
	c.PerformCameraSync(task)
	cs, _ := c.db.GetCameraByID("cam1")
	if cs.Status.LastSyncError != NoCardMessage || fw.factoryCalls.Load() != 0 {
		t.Errorf("error = %q, WiFi used %d times", cs.Status.LastSyncError, fw.factoryCalls.Load())
	}
	if !c.RequestAutoSync("cam1") {
		t.Error("a backoff would hold back the sync once the card is in")
	}
}

func TestStartingCameraWaitsInTheQueue(t *testing.T) {
	c, _, _, task := newFlowCoordinator(t)
	c.releaseTask(task)
	_ = c.db.AddSyncQueueEntry(entry("cam1"))
	ready := func(at time.Time) {
		_ = c.db.UpdateCameraByID("cam1", func(cs *model.CameraWithState) { cs.Status.ReadyAt = at })
	}
	ready(time.Now().Add(time.Minute))
	if _, ok := c.tryClaimCamera("cam1"); ok || c.Waiting("cam1") {
		t.Error("contacted while it may still be starting")
	}
	ready(time.Now())
	if _, ok := c.tryClaimCamera("cam1"); !ok {
		t.Error("its request was lost")
	}
}

func TestReturnEndsTheBackoff(t *testing.T) {
	c, _, _, _ := newFlowCoordinator(t)
	for range 4 {
		c.scheduleRetry("cam1")
	}
	c.RetryNow("cam1")
	if r := c.retries["cam1"]; r.failures != 0 || time.Until(r.next) > 0 {
		t.Errorf("still waits %v after %d failures", time.Until(r.next), r.failures)
	}
}
