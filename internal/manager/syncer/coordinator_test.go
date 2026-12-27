package syncer

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/store"
)

func newTestCoordinator(t *testing.T) (*Coordinator, *store.Store) {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), "dropz.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := NewCoordinator(context.Background(), st, nil, log, func() {}, nil, nil)
	return c, st
}

func seedCamera(t *testing.T, st *store.Store, id string, status model.CameraStatus) {
	t.Helper()
	err := st.AddOrUpdateDiscoveredCamera(&model.DiscoveredCamera{
		CameraState: &model.CameraWithState{
			Camera: model.Camera{ID: id, Name: "GoPro " + id, BLEAddress: "AA:" + id},
			Status: status,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func entry(id string) *model.SyncQueueEntry {
	return &model.SyncQueueEntry{CameraID: id, QueuedAt: time.Now(), Priority: SyncPriorityAuto}
}

func TestTryClaimCameraSuccess(t *testing.T) {
	c, st := newTestCoordinator(t)
	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: true, IsPaired: true, IsReachable: true})
	st.AddSyncQueueEntry(entry("cam1"))

	task, ok := c.tryClaimCamera("cam1")
	if !ok || task == nil {
		t.Fatal("expected claim to succeed")
	}
	cs, _ := st.GetCameraByID("cam1")
	if !cs.Status.IsSyncing {
		t.Error("claim must mark the camera as syncing")
	}

	// Second claim of the same camera must fail while the task is active
	if _, ok := c.tryClaimCamera("cam1"); ok {
		t.Error("double claim succeeded")
	}
}

func TestTryClaimCameraDropsAutoSyncOfPausedGroup(t *testing.T) {
	c, st := newTestCoordinator(t)
	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: true, IsPaired: true, IsReachable: true})
	st.AddOrUpdateGroup(&model.Group{ID: "g1", CameraIDs: []string{"cam1"}, SyncPaused: true})

	st.AddSyncQueueEntry(entry("cam1"))
	if _, ok := c.tryClaimCamera("cam1"); ok {
		t.Fatal("auto sync claimed for a paused group")
	}
	if len(st.GetSyncQueue()) != 0 {
		t.Error("paused auto entry should leave the queue")
	}

	manual := entry("cam1")
	manual.Priority = SyncPriorityManual
	st.AddSyncQueueEntry(manual)
	if _, ok := c.tryClaimCamera("cam1"); !ok {
		t.Error("a manual sync must still run for a paused group")
	}
}

func TestTryClaimCameraRemovesUnknownFromQueue(t *testing.T) {
	c, st := newTestCoordinator(t)
	st.AddSyncQueueEntry(entry("ghost"))

	if _, ok := c.tryClaimCamera("ghost"); ok {
		t.Fatal("claimed a camera that does not exist")
	}
	if len(st.GetSyncQueue()) != 0 {
		t.Error("unknown camera should be removed from the queue")
	}
}

func TestTryClaimCameraRequiresManagedPaired(t *testing.T) {
	c, st := newTestCoordinator(t)
	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: true, IsPaired: false, IsReachable: true})
	st.AddSyncQueueEntry(entry("cam1"))

	if _, ok := c.tryClaimCamera("cam1"); ok {
		t.Fatal("claimed an unpaired camera")
	}
	if len(st.GetSyncQueue()) != 0 {
		t.Error("ineligible camera should be removed from the queue")
	}
}

func TestTryClaimCameraSkipsUnreachable(t *testing.T) {
	c, st := newTestCoordinator(t)
	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: true, IsPaired: true, IsReachable: false})
	st.AddSyncQueueEntry(entry("cam1"))

	if _, ok := c.tryClaimCamera("cam1"); ok {
		t.Fatal("claimed an unreachable camera")
	}
	// Stays queued: it syncs when it comes back
	if len(st.GetSyncQueue()) != 1 {
		t.Error("unreachable camera must stay in the queue")
	}
}

func TestForceSyncRequiresManagedPaired(t *testing.T) {
	c, st := newTestCoordinator(t)
	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: false, IsPaired: false})

	if _, err := c.ForceSync("cam1"); err == nil {
		t.Fatal("ForceSync must refuse an unmanaged camera")
	}
	if _, err := c.ForceSync("nope"); err == nil {
		t.Fatal("ForceSync must refuse an unknown camera")
	}
}

func TestCancelSyncClearsQueueAndState(t *testing.T) {
	c, st := newTestCoordinator(t)
	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: true, IsPaired: true, IsReachable: true})
	st.AddSyncQueueEntry(entry("cam1"))
	if _, ok := c.tryClaimCamera("cam1"); !ok {
		t.Fatal("setup claim failed")
	}

	if err := c.CancelSync("cam1"); err != nil {
		t.Fatal(err)
	}
	if len(st.GetSyncQueue()) != 0 {
		t.Error("queue entry not removed")
	}
	cs, _ := st.GetCameraByID("cam1")
	if cs.Status.IsSyncing {
		t.Error("IsSyncing not cleared")
	}
}

func newQueueCoordinator(t *testing.T) (*Coordinator, *store.Store) {
	t.Helper()
	c, st := newTestCoordinator(t)
	seedCamera(t, st, "cam1", model.CameraStatus{IsManaged: true, IsPaired: true, IsReachable: true})
	return c, st
}

func TestForceSyncRaisesWaitingAutoSync(t *testing.T) {
	c, st := newQueueCoordinator(t)
	if !c.RequestAutoSync("cam1") {
		t.Fatal("auto sync refused")
	}
	if _, err := c.ForceSync("cam1"); err != nil {
		t.Fatal(err)
	}
	q := st.GetSyncQueue()
	if len(q) != 1 || q[0].Priority != SyncPriorityManual {
		t.Errorf("queue = %+v, want one manual entry", q)
	}
}

func TestMergeRequest(t *testing.T) {
	full := func() *model.SyncQueueEntry { return &model.SyncQueueEntry{} }
	catalog := func() *model.SyncQueueEntry { return &model.SyncQueueEntry{CatalogOnly: true} }
	pick := func(n ...string) *model.SyncQueueEntry { return &model.SyncQueueEntry{FileNames: n} }
	cases := []struct {
		name            string
		into, req       *model.SyncQueueEntry
		merged, covered bool
		files           int
		catalogOnly     bool
	}{
		{"full absorbs full", full(), full(), true, true, 0, false},
		{"full absorbs catalog", full(), catalog(), true, true, 0, false},
		{"full cannot absorb a selection", full(), pick("a"), false, false, 0, false},
		{"selection cannot absorb full", pick("a"), full(), false, false, 1, false},
		{"selections union", pick("a"), pick("a", "b"), true, false, 2, false},
		{"selection covers its subset", pick("a", "b"), pick("a"), true, true, 2, false},
		{"catalog upgrades to full", catalog(), full(), true, false, 0, false},
		{"catalog upgrades to selection", catalog(), pick("a"), true, false, 1, false},
	}
	for _, tc := range cases {
		if got := covers(tc.into, tc.req); got != tc.covered {
			t.Errorf("%s: covers = %v", tc.name, got)
		}
		if got := mergeRequest(tc.into, tc.req); got != tc.merged {
			t.Errorf("%s: merged = %v", tc.name, got)
		}
		if len(tc.into.FileNames) != tc.files || tc.into.CatalogOnly != tc.catalogOnly {
			t.Errorf("%s: entry = %+v", tc.name, tc.into)
		}
	}
}

// The running task's selection is fixed; a request arriving late used to be
// merged into its entry and silently dropped.
func TestRequestDuringRunBecomesFollowUp(t *testing.T) {
	c, st := newQueueCoordinator(t)
	if _, err := c.RequestMediaDownload("cam1", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	task, ok := c.tryClaimCamera("cam1")
	if !ok {
		t.Fatal("claim failed")
	}
	for _, names := range [][]string{{"b"}, {"c"}} {
		if _, err := c.RequestMediaDownload("cam1", names); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.ForceSync("cam1"); err != nil {
		t.Fatal(err)
	}

	c.releaseTask(task)
	q := st.GetSyncQueue()
	if len(q) != 1 || len(q[0].FileNames) != 2 {
		t.Fatalf("queue = %+v, want the late selection", q)
	}
	task, _ = c.tryClaimCamera("cam1")
	c.releaseTask(task)
	if q = st.GetSyncQueue(); len(q) != 1 || !isFullSync(q[0]) {
		t.Fatalf("queue = %+v, want the full sync last", q)
	}
	task, _ = c.tryClaimCamera("cam1")
	c.releaseTask(task)
	if q = st.GetSyncQueue(); len(q) != 0 {
		t.Errorf("queue = %+v, want empty", q)
	}
}

// Cancel then resync: the old goroutine still has its teardown to run and
// must not take the new request down with it.
func TestReleaseOfCancelledTaskSparesNewerOne(t *testing.T) {
	c, st := newQueueCoordinator(t)
	_, _ = c.ForceSync("cam1")
	old, _ := c.tryClaimCamera("cam1")
	if err := c.CancelSync("cam1"); err != nil {
		t.Fatal(err)
	}
	_, _ = c.ForceSync("cam1")
	newer, ok := c.tryClaimCamera("cam1")
	if !ok {
		t.Fatal("new request not claimable")
	}

	c.updateProgress(old, "stale", 1)
	c.releaseTask(old)
	if c.activeTasks["cam1"] != newer || len(st.GetSyncQueue()) != 1 {
		t.Error("the cancelled task released its successor")
	}
	if cs, _ := st.GetCameraByID("cam1"); !cs.Status.IsSyncing {
		t.Error("the cancelled task cleared its successor's syncing flag")
	}
}

func TestRetryBacksOffAndRequeues(t *testing.T) {
	c, st := newQueueCoordinator(t)
	c.scheduleRetry("cam1")
	if c.RequestAutoSync("cam1") {
		t.Error("status check bypassed the backoff")
	}
	c.enqueueDueRetries()
	if len(st.GetSyncQueue()) != 0 {
		t.Fatal("retried before the delay")
	}
	first := time.Until(c.retries["cam1"].next)

	c.retries["cam1"] = retryState{failures: 1, next: time.Now().Add(-time.Second)}
	c.enqueueDueRetries()
	if len(st.GetSyncQueue()) != 1 {
		t.Fatal("due retry not queued")
	}
	c.scheduleRetry("cam1")
	if second := time.Until(c.retries["cam1"].next); second <= first {
		t.Errorf("delays = %v then %v, want growth", first, second)
	}
	for range 20 {
		c.scheduleRetry("cam1")
	}
	if d := time.Until(c.retries["cam1"].next); d > time.Hour {
		t.Errorf("delay = %v, want at most an hour", d)
	}
}

func TestDropPausedAutoSyncsSparesRunning(t *testing.T) {
	c, st := newQueueCoordinator(t)
	seedCamera(t, st, "cam2", model.CameraStatus{IsManaged: true, IsPaired: true, IsReachable: true})
	c.RequestAutoSync("cam1")
	c.RequestAutoSync("cam2")
	if _, ok := c.tryClaimCamera("cam1"); !ok {
		t.Fatal("claim failed")
	}
	st.AddOrUpdateGroup(&model.Group{ID: "g1", CameraIDs: []string{"cam1", "cam2"}, SyncPaused: true})

	c.DropPausedAutoSyncs()
	if q := st.GetSyncQueue(); len(q) != 1 || q[0].CameraID != "cam1" {
		t.Errorf("queue = %+v, want only the running cam1", q)
	}
}

func TestRetrySurvivesRestart(t *testing.T) {
	_, st := newQueueCoordinator(t)
	_ = st.SetLastSyncErrorByID("cam1", "WiFi connection failed")

	c := NewCoordinator(context.Background(), st, nil, slog.New(slog.DiscardHandler), func() {}, nil, nil)
	time.Sleep(time.Millisecond)
	c.enqueueDueRetries()
	if len(st.GetSyncQueue()) != 1 {
		t.Error("the failed sync was forgotten")
	}
}

func TestSwitchedOffSyncStillRunsWhatTheUserAsked(t *testing.T) {
	c, st := newQueueCoordinator(t)
	cfg := st.GetConfig()
	cfg.SyncEnabled = false
	if err := st.UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	c.RequestAutoSync("cam1")
	if _, ok := c.tryClaimCamera("cam1"); ok {
		t.Fatal("automatic sync ran while switched off")
	}
	if _, err := c.ForceSync("cam1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tryClaimCamera("cam1"); !ok {
		t.Error("manual sync did not run")
	}
}
