package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dropz/dropz/internal/ble"
	"github.com/dropz/dropz/internal/logging"
	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/store"
	"github.com/dropz/dropz/internal/wifi"
)

// Sync priority constants
const (
	SyncPriorityManual = 10 // High priority for manually requested syncs
	SyncPriorityAuto   = 5  // Normal priority for automatic syncs
)

// Operation timeouts
const (
	// Joining a camera's network regularly takes 10 to 20s
	minWiFiTimeoutSeconds = 30
	minFreeBytes          = 100 << 20
	teardownTimeout       = 30 * time.Second // BLE/WiFi cleanup after cancel or failure
	keepAliveInterval     = 3 * time.Second
	apiReadyAttempts      = 10
	apiReadyDelay         = 2 * time.Second
	mediaListAttempts     = 3
	idleWaitTimeout       = 2 * time.Minute // max wait for busy/encoding to clear
	idleWaitPoll          = 5 * time.Second
	apReadyTimeout        = 10 * time.Second // max wait for AP Mode (status 69)
)

// bleClient is the slice of ble.Manager the sync flow uses; an interface so
// tests can drive PerformCameraSync without a radio.
type bleClient interface {
	AcquireSession(macAddress string, timeout time.Duration) (func(), error)
	Connect(macAddress string) error
	Disconnect(macAddress string) error
	KeepAlive(macAddress string) error
	QueryStatuses(macAddress string, statusIDs []byte) (map[byte][]byte, error)
	WaitForWiFiAPReady(macAddress string, timeout time.Duration) error
	SetAPControl(macAddress string, mode ble.WiFiAPMode) error
}

// wifiClient is the slice of wifi.WiFiManager the sync flow uses.
type wifiClient interface {
	Connect(ctx context.Context, ssid, password string) error
	Disconnect() error
	GetCameraStatus(ctx context.Context) (map[string]interface{}, error)
	ListMedia(ctx context.Context) ([]wifi.MediaFile, error)
	SetTurboTransfer(ctx context.Context, enable bool) error
	Download(ctx context.Context, dir string, media []wifi.MediaFile, names map[string]string, progress wifi.ProgressFunc) (wifi.DownloadSummary, error)
	DownloadThumbnail(ctx context.Context, cameraPath, outPath string) error
	DownloadLRV(ctx context.Context, cameraPath, outPath string) error
}

// Camera errors in words for the user, shared with the status check.
const (
	RefusedMessage = "The camera refuses the pairing"
	NoCardMessage  = "No SD card in the camera"
)

var errNoCard = errors.New("no SD card")

// SyncTask represents a camera sync task
type SyncTask struct {
	CameraID   string
	BLEAddress string
	CameraName string
	Cancel     context.CancelFunc
	Ctx        context.Context
	// FileNames limits the download to a media-browser selection;
	// CatalogOnly refreshes catalog and thumbnails without downloading.
	FileNames   []string
	CatalogOnly bool
	// Progress entry of a preview task; nil for a sync, whose progress
	// lives in its queue entry. Guarded by the coordinator's mutex.
	preview *model.SyncQueueEntry
}

// Coordinator handles sync orchestration
type Coordinator struct {
	db          *store.Store
	ble         bleClient
	log         *slog.Logger
	activeTasks map[string]*SyncTask
	// Requests waiting behind the camera's current queue entry
	followUps map[string][]*model.SyncQueueEntry
	retries   map[string]retryState
	wake      chan struct{}
	// Running previews by camera, oldest first; the latest is shown
	previews map[string][]*model.SyncQueueEntry
	// Open interactive preview sessions, keyed like activeTasks; a camera
	// appears in both while its preview link is up.
	previewSessions map[string]*previewSession
	previewIdle     time.Duration // tests shrink the linger window
	// Last establish attempt per camera, for the armed-session backoff
	previewAttempt map[string]time.Time
	// Preview transcoder, swappable so tests run without ffmpeg
	transcode func(ctx context.Context, src, dst string) error
	// In-flight library previews, keyed by output path
	previewGen   map[string]*previewGen
	mutex        sync.RWMutex
	notifier     func()
	bleOperation ble.Operation
	ctx          context.Context
	syncSem      chan struct{}
	wifiFactory  func() wifiClient
	// Tracks sync goroutines so shutdown can wait for teardown instead of
	// killing the process mid-download.
	wg sync.WaitGroup
}

// NewCoordinator creates a new sync coordinator.
// wifiFactory may be nil; the real WiFi manager is used then.
func NewCoordinator(ctx context.Context, db *store.Store, bleManager bleClient, log *slog.Logger, notifier func(), bleOperation ble.Operation, wifiFactory func() wifiClient) *Coordinator {
	if wifiFactory == nil {
		// wifi.NewWiFiManager tags its own component, hence the root logger
		wifiFactory = func() wifiClient { return wifi.NewWiFiManager(log) }
	}
	c := &Coordinator{
		db:              db,
		ble:             bleManager,
		log:             log.With("component", "sync"),
		activeTasks:     make(map[string]*SyncTask),
		followUps:       make(map[string][]*model.SyncQueueEntry),
		retries:         make(map[string]retryState),
		wake:            make(chan struct{}, 1),
		previews:        make(map[string][]*model.SyncQueueEntry),
		previewSessions: make(map[string]*previewSession),
		previewIdle:     previewLinger,
		previewAttempt:  make(map[string]time.Time),
		transcode:       transcodePreview,
		notifier:        notifier,
		bleOperation:    bleOperation,
		ctx:             ctx,
		syncSem:         make(chan struct{}, 1),
		wifiFactory:     wifiFactory,
	}
	// A failure outlives a restart, so its retry must too
	for _, camera := range db.GetAllCameras() {
		if camera.InManagedPool() && camera.Status.LastSyncError != "" {
			c.retries[camera.Camera.ID] = retryState{next: time.Now()}
		}
	}
	return c
}

// Wait blocks until every in-flight sync goroutine has finished.
func (c *Coordinator) Wait() {
	c.wg.Wait()
}

// syncRun carries state across the steps of one camera sync.
type syncRun struct {
	task       *SyncTask
	camera     *model.CameraWithState
	bleAddress string
	config     model.Config
	wifi       wifiClient
	folder     string
	media      []wifi.MediaFile  // the card's full list
	names      map[string]string // local file name by camera path
	baseline   *cardState        // the card just before media was listed
	downloaded int
	cleanups   []func()
	// session is the history record being built; files and phases are
	// mirrored into the queue entry as they change and copied here at
	// the end, so a cancel that drops the entry loses nothing.
	session *model.SyncSession
	files   []model.SyncFile
	phases  []model.SyncPhaseTiming
	// in a row; written by the keep-alive goroutine
	missedKeepAlives atomic.Int32
}

// cleanup registers teardown to run when the sync ends, in reverse order.
func (r *syncRun) cleanup(f func()) {
	r.cleanups = append(r.cleanups, f)
}

// finish records how the sync ended; the first call wins so a cancel
// racing a step failure keeps the truthful outcome.
func (r *syncRun) finish(outcome model.SyncOutcome, errMsg string) {
	if r.session.Outcome != "" {
		return
	}
	r.session.Outcome = outcome
	r.session.Error = errMsg
}

// stepError carries a message for the user more precise than the step's own.
type stepError struct {
	msg string
	err error
}

func (e stepError) Error() string { return e.err.Error() }
func (e stepError) Unwrap() error { return e.err }

// errCatalogOnly ends a catalog-only run successfully after the catalog step.
var errCatalogOnly = errors.New("catalog refreshed, no download requested")

// errUpToDate ends a full sync before the WiFi cycle: BLE proved nothing
// changed on the camera and the local library is complete.
var errUpToDate = errors.New("camera verified up to date over BLE")

type syncStep struct {
	label   string // progress label while the step runs
	percent int32
	failMsg string // user-visible last-sync error when the step fails
	phase   model.SyncPhase
	run     func(*syncRun) error
}

// PerformCameraSync handles the actual syncing of a camera
func (c *Coordinator) PerformCameraSync(task *SyncTask) {
	defer func() {
		<-c.syncSem
		c.releaseTask(task)
		c.notifier()
		c.Wake()
	}()

	c.log.Info("Sync started", "camera_id", task.CameraID, "camera", task.CameraName, "ble_addr", task.BLEAddress)

	camera, found := c.db.GetCameraByID(task.CameraID)
	if !found {
		c.log.Warn("Camera not found for sync", "camera_id", task.CameraID)
		return
	}

	// Re-read the BLE address at sync time: the enqueue-time address can be
	// stale on macOS, which rotates BLE identifiers.
	bleAddress := camera.Camera.BLEAddress
	if bleAddress != task.BLEAddress {
		c.log.Debug("BLE address changed since enqueue", "camera", task.CameraName,
			"old", task.BLEAddress, "new", bleAddress)
	}

	started := time.Now()
	run := &syncRun{
		task:       task,
		camera:     camera,
		bleAddress: bleAddress,
		config:     c.db.GetConfig(),
		session: &model.SyncSession{
			ID:        fmt.Sprintf("%s-%d", task.CameraID, started.UnixMilli()),
			CameraID:  task.CameraID,
			StartedAt: started,
			Selection: task.CatalogOnly || len(task.FileNames) > 0,
		},
	}
	c.updateEntry(task, func(entry *model.SyncQueueEntry) { entry.StartedAt = started })
	defer func() {
		for i := len(run.cleanups) - 1; i >= 0; i-- {
			run.cleanups[i]()
		}
		c.countOnlyOnCamera(run)
		c.recordSession(run)
	}()

	// Serialize with status checks and settings sessions on this camera.
	release, sessionErr := c.ble.AcquireSession(bleAddress, 30*time.Second)
	if sessionErr != nil {
		c.updateProgress(task, "Camera busy", 0)
		c.log.Warn("Sync could not acquire BLE session", "camera", task.CameraName, "err", sessionErr)
		c.setSyncError(task, "Camera busy with another operation")
		run.finish(model.SyncOutcomeFailed, "Camera busy with another operation")
		if task.isFull() {
			c.scheduleRetry(task.CameraID)
		}
		return
	}
	defer release()

	steps := []syncStep{
		// First, before waking the camera for a library that is not there
		{"Checking the library folder", 5, "Library folder not available", model.SyncPhaseConnect, c.stepPrepareFolders},
		{"Connecting via BLE", 10, "BLE connection failed", model.SyncPhaseConnect, c.stepConnectBLE},
		{"Checking for changes", 15, "", model.SyncPhaseConnect, c.stepSkipIfClean},
		{"Waiting for camera to be idle", 20, "Camera busy or recording", model.SyncPhaseConnect, c.stepWaitIdle},
		{"Waiting for camera WiFi AP", 25, "", model.SyncPhaseLink, c.stepWaitAP},
		{"Connecting to WiFi", 30, "WiFi connection failed", model.SyncPhaseLink, c.stepConnectWiFi},
		{"Waiting for GoPro API", 40, "GoPro API unreachable", model.SyncPhaseLink, c.stepAwaitAPI},
		{"Updating media catalog", 55, "Could not read the camera's media list", model.SyncPhaseCatalog, c.stepCatalog},
		{"Downloading media", 60, "Media download failed", model.SyncPhaseTransfer, c.stepDownload},
		{"Updating thumbnails", 99, "", model.SyncPhaseTransfer, c.stepThumbnails},
	}
	run.session.StepCount = int32(len(steps))

	for i, step := range steps {
		run.session.StepIndex = int32(i + 1)
		c.updateEntry(task, func(entry *model.SyncQueueEntry) {
			entry.StepIndex = int32(i + 1)
			entry.StepCount = int32(len(steps))
		})
		c.startPhase(run, step.phase)
		c.updateProgress(task, step.label, step.percent)
		err := step.run(run)
		if err == nil {
			continue
		}
		if errors.Is(err, errCatalogOnly) {
			c.setSyncError(task, "")
			c.log.Info("Media catalog refreshed, no download requested", "camera", task.CameraName)
			run.finish(model.SyncOutcomeCatalogRefreshed, "")
			return
		}
		if errors.Is(err, errUpToDate) {
			// Verified over BLE, so the synced timestamp is honest.
			// The progress label is streamed before the defer removes the
			// entry; the frontend turns it into a toast.
			_ = c.db.MarkCameraSyncedByID(task.CameraID)
			c.setSyncError(task, "")
			c.clearRetry(task.CameraID)
			c.updateProgress(task, "Already up to date", 100)
			c.log.Info("Camera already up to date, WiFi skipped", camera.LogAttrs()...)
			run.finish(model.SyncOutcomeUpToDate, "")
			return
		}
		if task.Ctx.Err() != nil {
			// User cancel: the error is a consequence, not a fault
			run.finish(model.SyncOutcomeCancelled, "")
			return
		}
		failMsg := step.failMsg
		if failMsg == "" {
			failMsg = "Sync failed"
		}
		var detailed stepError
		if errors.As(err, &detailed) {
			failMsg = detailed.msg
		}
		if errors.Is(err, ble.ErrBondRejected) {
			failMsg = RefusedMessage
		}
		c.updateProgress(task, failMsg, step.percent)
		c.log.Error("Sync failed", append(camera.LogAttrs(), "step", step.label, "err", err)...)
		c.setSyncError(task, failMsg)
		run.session.FailedStep = step.label
		run.finish(model.SyncOutcomeFailed, failMsg)
		switch {
		case errors.Is(err, errNoCard):
			// The status checks notice the card, sooner than a retry would
			c.clearRetry(task.CameraID)
		case task.isFull():
			c.scheduleRetry(task.CameraID)
		}
		return
	}

	// A selection download is partial by definition: the camera is not
	// "synced", so the auto-sync eligibility must stay untouched.
	if task.isFull() {
		_ = c.db.MarkCameraSyncedByID(task.CameraID)
		c.storeSyncedBaseline(run)
		c.clearRetry(task.CameraID)
	}
	c.setSyncError(task, "")
	// Streamed before the defer removes the entry; the frontend turns the
	// label into a success toast, like the up-to-date skip above.
	c.updateProgress(task, "Sync complete", 100)
	c.log.Info("Camera synced", append(camera.LogAttrs(), "files", run.downloaded)...)
	run.finish(model.SyncOutcomeComplete, "")
}

// isFull reports a date-window sync, the only kind that makes a camera
// "synced" and the only kind worth repeating on its own.
func (t *SyncTask) isFull() bool {
	return !t.CatalogOnly && len(t.FileNames) == 0
}

// setSyncError records the camera's sync health. Only full syncs speak for
// it: a failed selection is in the history, and a good one must not hide that
// the last full sync failed.
func (c *Coordinator) setSyncError(task *SyncTask, msg string) {
	if task.isFull() {
		_ = c.db.SetLastSyncErrorByID(task.CameraID, msg)
	}
}

// startPhase closes the running phase timing and opens the next one when
// the step crosses a phase boundary; mirrored into the queue entry so the
// UI shows the stepper live.
func (c *Coordinator) startPhase(r *syncRun, phase model.SyncPhase) {
	now := time.Now()
	if n := len(r.phases); n > 0 {
		if r.phases[n-1].Phase == phase {
			return
		}
		r.phases[n-1].FinishedAt = now
	}
	r.phases = append(r.phases, model.SyncPhaseTiming{Phase: phase, StartedAt: now})
	phases := append([]model.SyncPhaseTiming(nil), r.phases...)
	c.updateEntry(r.task, func(entry *model.SyncQueueEntry) {
		entry.Phase = phase
		entry.Phases = phases
	})
}

// countOnlyOnCamera remembers what formatting the card now would lose. It runs
// after failed syncs too: some files may have arrived.
func (c *Coordinator) countOnlyOnCamera(r *syncRun) {
	if r.folder == "" {
		return // without the library every file would look missing
	}
	items, listedAt, err := ReadCatalog(r.folder)
	if err != nil || listedAt.IsZero() {
		return
	}
	var files int32
	var bytes int64
	for _, item := range items {
		if !item.Downloaded {
			files++
			bytes += item.SizeBytes
		}
	}
	_ = c.db.UpdateCameraByID(r.task.CameraID, func(cs *model.CameraWithState) {
		cs.Metadata.OnlyOnCameraFiles, cs.Metadata.OnlyOnCameraBytes = files, bytes
	})
}

// recordSession closes the timings and persists the history record. A
// run that never reached finish (task cancelled between steps, or the
// camera vanished) counts as cancelled.
func (c *Coordinator) recordSession(r *syncRun) {
	s := r.session
	now := time.Now()
	if n := len(r.phases); n > 0 && r.phases[n-1].FinishedAt.IsZero() {
		r.phases[n-1].FinishedAt = now
	}
	if s.Outcome == "" {
		s.Outcome = model.SyncOutcomeCancelled
	}
	s.FinishedAt = now
	s.Files = r.files
	s.Phases = r.phases
	s.CountFiles()
	if err := c.db.AddSyncSession(s); err != nil {
		c.log.Warn("Sync history not saved", "camera", r.task.CameraName, "err", err)
	}
	c.log.Info("Sync recorded", "camera", r.task.CameraName, "outcome", s.Outcome,
		"downloaded", s.FilesDownloaded, "failed", s.FilesFailed, "skipped", s.FilesSkipped,
		"elapsed", now.Sub(s.StartedAt).Round(time.Second))
}

// stepConnectBLE connects, arranges disconnect, and starts the keep-alive.
func (c *Coordinator) stepConnectBLE(r *syncRun) error {
	if err := c.bleOperation(r.task.Ctx, func() error {
		return c.ble.Connect(r.bleAddress)
	}); err != nil {
		if errors.Is(err, ble.ErrBluetoothUnavailable) {
			return stepError{"Bluetooth is off on this computer", err}
		}
		if errors.Is(err, ble.ErrNoAnswer) {
			return stepError{"No answer over Bluetooth. Is the camera on and nearby?", err}
		}
		return err
	}

	r.cleanup(func() {
		_ = c.db.MarkCameraSeen(r.task.CameraID)
		// Fresh ctx: teardown must run even after cancel or timeout,
		// otherwise the camera stays awake with the AP up.
		ctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
		defer cancel()
		if err := c.bleOperation(ctx, func() error {
			return c.ble.Disconnect(r.bleAddress)
		}); err != nil {
			c.log.Warn("Failed to disconnect from BLE after sync", "err", err)
		}
	})

	// Keep camera awake during the entire sync
	kaCtx, kaCancel := context.WithCancel(r.task.Ctx)
	r.cleanup(kaCancel)
	go func() {
		ticker := time.NewTicker(keepAliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-kaCtx.Done():
				return
			case <-ticker.C:
				if err := c.ble.KeepAlive(r.bleAddress); err != nil {
					r.missedKeepAlives.Add(1)
					c.log.Debug("Keep-alive failed", "camera", r.task.CameraName, "err", err)
				} else {
					r.missedKeepAlives.Store(0)
				}
			}
		}
	}()
	return nil
}

// stepSkipIfClean ends a full sync before the WiFi cycle when BLE proves
// nothing changed on the camera and the local library is complete.
// Any doubt (missing status, sentinel value, failed last sync, absent
// catalog, undownloaded file in the window) falls through to the full
// cycle: the WiFi dance is also the repair path, so only a provable
// no-op may skip it.
func (c *Coordinator) stepSkipIfClean(r *syncRun) error {
	// Explicit requests always get the WiFi cycle
	if !r.task.isFull() {
		return nil
	}
	if r.camera.Status.LastSyncError != "" || r.camera.Status.LastSynced.IsZero() {
		return nil
	}
	md := r.camera.Metadata
	if md.SyncedSpaceKB <= 0 {
		return nil // no baseline captured at a completed sync yet
	}
	if r.config.DestinationFolder == "" || r.camera.Camera.WiFiSSID == "" {
		return nil
	}

	folder := filepath.Join(r.config.DestinationFolder, r.camera.Camera.WiFiSSID)
	if !catalogComplete(folder) {
		return nil
	}
	items, updatedAt, err := ReadCatalog(folder)
	if err != nil || updatedAt.IsZero() {
		return nil
	}
	cutoff := wifi.WindowStart(int(r.config.DaysThreshold))
	for _, item := range items {
		if item.CreatedAt.After(cutoff) && !item.Downloaded {
			return nil
		}
	}

	// Exact match against the last-sync snapshot, free space included: any
	// new file on the card changes free KB, so equality means the card is
	// untouched since the last completed sync.
	card := c.readCardState(r.bleAddress)
	if card == nil || *card != (cardState{md.SyncedNumPhotos, md.SyncedNumVideos, md.SyncedSpaceKB}) {
		return nil
	}
	return errUpToDate
}

// cardState is what BLE can tell about the card's content.
type cardState struct {
	photos  int32
	videos  int32
	spaceKB int64
}

// readCardState returns nil on any missing or sentinel value (HERO13 shortly
// after wake).
func (c *Coordinator) readCardState(bleAddress string) *cardState {
	statuses, err := c.ble.QueryStatuses(bleAddress, []byte{
		ble.StatusNumTotalPhotos, ble.StatusNumTotalVideos, ble.StatusSDCardRemainingKB,
	})
	if err != nil {
		return nil
	}
	photos, photosOK := statusValue(statuses, ble.StatusNumTotalPhotos)
	videos, videosOK := statusValue(statuses, ble.StatusNumTotalVideos)
	space, spaceOK := statusValue64(statuses, ble.StatusSDCardRemainingKB)
	if !photosOK || !videosOK || !spaceOK {
		return nil
	}
	return &cardState{photos, videos, space}
}

// storeSyncedBaseline records the card state the library now mirrors. The
// snapshot predates the media list: a clip shot during the download must
// still read as new. Without a snapshot the card is read now, and without
// that the next sync does the full verify instead of a wrong skip.
func (c *Coordinator) storeSyncedBaseline(r *syncRun) {
	card := r.baseline
	if card == nil {
		card = c.readCardState(r.bleAddress)
	}
	if card == nil || card.spaceKB <= 0 {
		c.log.Debug("Baseline unavailable, next sync will verify fully", "camera", r.task.CameraName)
		return
	}
	_ = c.db.UpdateCameraByID(r.task.CameraID, func(cs *model.CameraWithState) {
		cs.Metadata.SyncedNumPhotos = card.photos
		cs.Metadata.SyncedNumVideos = card.videos
		cs.Metadata.SyncedSpaceKB = card.spaceKB
	})
}

// statusValue returns a status as int32, false when absent or invalid
// (HERO13+ post-wake sentinels parse as -1).
func statusValue(statuses map[byte][]byte, id byte) (int32, bool) {
	v, ok := statuses[id]
	if !ok {
		return 0, false
	}
	n := ble.ParseIntStatus(v)
	return n, n >= 0
}

func statusValue64(statuses map[byte][]byte, id byte) (int64, bool) {
	v, ok := statuses[id]
	if !ok {
		return 0, false
	}
	n := ble.ParseInt64Status(v)
	return n, n >= 0
}

// stepWaitIdle waits until the camera is neither busy nor encoding. Without a
// card it stops here: the camera would answer the media list with a 404.
func (c *Coordinator) stepWaitIdle(r *syncRun) error {
	deadline := time.Now().Add(idleWaitTimeout)
	for {
		statuses, err := c.ble.QueryStatuses(r.bleAddress, []byte{ble.StatusSystemBusy, ble.StatusEncoding, ble.StatusSDCardStatus})
		if err != nil {
			return fmt.Errorf("busy query failed: %w", err)
		}
		if card := statuses[ble.StatusSDCardStatus]; len(card) > 0 && card[0] == model.SDCardRemoved {
			return stepError{NoCardMessage, errNoCard}
		}
		if !ble.InUse(statuses) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("camera still busy after %v", idleWaitTimeout)
		}
		logging.Trace(c.log, "Camera busy or encoding, waiting", "ble_addr", r.bleAddress)
		select {
		case <-r.task.Ctx.Done():
			return r.task.Ctx.Err()
		case <-time.After(idleWaitPoll):
		}
	}
}

// stepWaitAP waits for the camera's AP to actually be up (status 69); the
// Set AP Control response only acknowledges the request. On timeout, bounce
// the AP once (spec FAQ recovery for intermittent AP failures), then proceed
// either way and let the join retries have their chance. Never fails the sync.
func (c *Coordinator) stepWaitAP(r *syncRun) error {
	if err := c.ble.WaitForWiFiAPReady(r.bleAddress, apReadyTimeout); err != nil {
		// Expected recovery step; only a failing bounce is Warn-worthy
		c.log.Debug("Camera AP not ready, bouncing AP", "camera", r.task.CameraName, "err", err)
		if bounceErr := c.ble.SetAPControl(r.bleAddress, ble.WiFiAPModeBounce); bounceErr != nil {
			c.log.Warn("AP bounce failed", "camera", r.task.CameraName, "err", bounceErr)
		} else if err := c.ble.WaitForWiFiAPReady(r.bleAddress, apReadyTimeout); err != nil {
			c.log.Warn("Camera AP still not ready after bounce", "camera", r.task.CameraName, "err", err)
		}
	}
	return nil
}

// stepConnectWiFi joins the camera's AP and arranges the WiFi disconnect.
func (c *Coordinator) stepConnectWiFi(r *syncRun) error {
	r.wifi = c.wifiFactory()

	// Before joining: a join cut short can still go through afterwards, and
	// would leave the computer on the camera's network
	r.cleanup(func() {
		if err := r.wifi.Disconnect(); err != nil {
			c.log.Warn("Failed to disconnect from WiFi", "camera", r.task.CameraName, "err", err)
		}
	})

	wifiCtx, cancel := context.WithTimeout(r.task.Ctx, time.Duration(max(r.config.ConnectTimeoutSeconds, minWiFiTimeoutSeconds))*time.Second)
	defer cancel()

	if err := r.wifi.Connect(wifiCtx, r.camera.Camera.WiFiSSID, r.camera.Camera.WiFiPassword); err != nil {
		if errors.Is(err, wifi.ErrRadioOff) {
			return stepError{"WiFi is off on this computer, turn it on to sync", err}
		}
		return err
	}
	c.log.Info("WiFi connected to camera", "camera", r.camera.Camera.Name, "ssid", r.camera.Camera.WiFiSSID)

	return nil
}

// stepAwaitAPI polls until the GoPro HTTP API answers.
func (c *Coordinator) stepAwaitAPI(r *syncRun) error {
	for attempt := 1; ; attempt++ {
		_, err := r.wifi.GetCameraStatus(r.task.Ctx)
		if err == nil {
			c.log.Debug("GoPro HTTP API reachable", "camera", r.task.CameraName, "attempt", attempt)
			return nil
		}
		if attempt == apiReadyAttempts {
			// What macOS answers for a network the user did not allow
			if runtime.GOOS == "darwin" && errors.Is(err, syscall.EHOSTUNREACH) {
				return stepError{"macOS keeps Dropz off the camera's network. Allow it in System Settings, Privacy & Security, Local Network", err}
			}
			return fmt.Errorf("GoPro API not reachable after %d attempts: %w", attempt, err)
		}
		c.log.Debug("GoPro API not ready", "camera", r.task.CameraName, "attempt", attempt, "max", apiReadyAttempts, "err", err)
		select {
		case <-r.task.Ctx.Done():
			return r.task.Ctx.Err()
		case <-time.After(apiReadyDelay):
		}
	}
}

// stepPrepareFolders creates the destination folders and checks for room.
func (c *Coordinator) stepPrepareFolders(r *syncRun) error {
	if err := os.MkdirAll(r.config.DestinationFolder, 0755); err != nil {
		return stepError{"Library folder not available: " + r.config.DestinationFolder, err}
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(r.config.DestinationFolder, &fs); err == nil && fs.Bavail*uint64(fs.Bsize) < minFreeBytes {
		return stepError{"Destination disk is full", wifi.ErrDiskFull}
	}
	r.folder = filepath.Join(r.config.DestinationFolder, r.camera.Camera.WiFiSSID)
	if err := os.MkdirAll(r.folder, 0755); err != nil {
		return fmt.Errorf("cannot create camera folder %s: %w", r.folder, err)
	}
	return nil
}

// stepCatalog lists the card, and saves the list plus thumbnails for the
// media browser to read offline.
func (c *Coordinator) stepCatalog(r *syncRun) error {
	r.baseline = c.readCardState(r.bleAddress)
	for attempt := 1; ; attempt++ {
		media, err := r.wifi.ListMedia(r.task.Ctx)
		if err == nil {
			r.media = media
			break
		}
		if attempt == mediaListAttempts {
			return err
		}
		select {
		case <-r.task.Ctx.Done():
			return r.task.Ctx.Err()
		case <-time.After(apiReadyDelay):
		}
	}
	r.names = wifi.LocalNames(r.folder, r.media)
	if err := WriteCatalog(r.folder, r.media); err != nil {
		c.log.Warn("Media catalog write failed", "camera", r.task.CameraName, "err", err)
	}
	dropStaleDerived(r.folder, r.media, r.names)

	if r.task.CatalogOnly {
		_ = c.stepThumbnails(r)
		return errCatalogOnly
	}
	return nil
}

// stepThumbnails comes after the clips: a full card has thousands, and they
// are the lesser loss when the camera leaves early.
func (c *Coordinator) stepThumbnails(r *syncRun) error {
	refreshThumbnails(r.task.Ctx, r.wifi, r.folder, r.media, r.names, c.log)
	return r.task.Ctx.Err()
}

// stepDownload toggles turbo when configured and downloads the media.
func (c *Coordinator) stepDownload(r *syncRun) error {
	// Opt-in: measured slower on a HERO11, with one stream and with four.
	// `ble-probe validate -wifi -speed` measures another camera.
	if r.config.TurboEnabled {
		if err := r.wifi.SetTurboTransfer(r.task.Ctx, true); err != nil {
			c.log.Debug("Turbo transfer not enabled", "camera", r.task.CameraName, "err", err)
		} else {
			r.cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
				defer cancel()
				if err := r.wifi.SetTurboTransfer(ctx, false); err != nil {
					c.log.Debug("Turbo transfer not disabled", "camera", r.task.CameraName, "err", err)
				}
			})
		}
	}

	wanted := wifi.SelectMedia(r.media, r.task.FileNames, int(r.config.DaysThreshold))
	summary, err := r.wifi.Download(r.task.Ctx, r.folder, wanted, r.names,
		func(p wifi.DownloadProgress) { c.updateDownloadProgress(r, p) })
	r.downloaded = summary.Downloaded
	switch {
	case errors.Is(err, wifi.ErrDiskFull):
		return stepError{"Destination disk is full", err}
	case errors.Is(err, wifi.ErrLinkLost):
		return stepError{"Lost the camera's WiFi during the download", err}
	case err != nil:
		return err
	case summary.Failed > 0:
		msg := fmt.Sprintf("%d of %d files failed to download", summary.Failed, summary.Failed+summary.Downloaded)
		return stepError{msg, errors.New(msg)}
	}
	return nil
}

// toSyncFiles converts a transfer snapshot for the queue entry and history.
func toSyncFiles(files []wifi.FileStatus) []model.SyncFile {
	if files == nil {
		return nil
	}
	out := make([]model.SyncFile, len(files))
	for i, f := range files {
		out[i] = model.SyncFile{
			Name:       f.Name,
			CameraPath: f.CameraPath,
			SizeBytes:  f.Size,
			State:      model.SyncFileState(f.State),
			BytesDone:  f.BytesDone,
			Error:      f.Err,
			LocalPath:  f.LocalPath,
			DurationMs: f.Duration.Milliseconds(),
		}
	}
	return out
}

// updateDownloadProgress streams byte-level download state into the queue
// entry. Bytes map onto the 60..99 tail of the step scale; file counts
// carry it when the camera reported no sizes. The file list is kept on
// the run too, for the history record.
func (c *Coordinator) updateDownloadProgress(r *syncRun, p wifi.DownloadProgress) {
	task := r.task
	if p.Files != nil {
		r.files = toSyncFiles(p.Files)
	}
	if task.Ctx.Err() != nil {
		return
	}
	percent := int32(60)
	switch {
	case p.BytesTotal > 0:
		percent += int32(float64(p.BytesDone) / float64(p.BytesTotal) * 39)
	case p.FileCount > 0 && p.FileIndex > 0:
		percent += int32((p.FileIndex - 1) * 39 / p.FileCount)
	}
	if percent > 99 {
		percent = 99
	}
	operation := "Downloading media"
	if p.FileName != "" {
		operation = "Downloading " + p.FileName
	}
	files := r.files
	c.updateEntry(task, func(entry *model.SyncQueueEntry) {
		entry.CurrentOperation = operation
		entry.ProgressPercent = percent
		entry.FileIndex = int32(p.FileIndex)
		entry.FileCount = int32(p.FileCount)
		entry.FileName = p.FileName
		entry.FileBytes = p.FileBytes
		entry.FileTotal = p.FileTotal
		entry.BytesDone = p.BytesDone
		entry.BytesTotal = p.BytesTotal
		entry.RateBps = p.RateBps
		if files != nil {
			entry.Files = files
		}
	})
	c.notifier()
}

// updateEntry changes the progress fields of a task's own entry. A cancelled
// task has none: the camera's entry may already belong to a new request.
func (c *Coordinator) updateEntry(task *SyncTask, mutate func(*model.SyncQueueEntry)) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if task.preview != nil {
		mutate(task.preview)
		return
	}
	if c.activeTasks[task.CameraID] == task {
		c.db.UpdateSyncProgress(task.CameraID, mutate)
	}
}

// updateProgress mutates only the progress fields of the queue entry.
// Overwriting the whole entry destroyed FileNames/Priority/QueuedAt and made
// a later selection request merge into an empty entry and get dropped.
func (c *Coordinator) updateProgress(task *SyncTask, operation string, percent int32) {
	if task.Ctx.Err() != nil {
		return
	}
	c.updateEntry(task, func(entry *model.SyncQueueEntry) {
		entry.CurrentOperation = operation
		entry.ProgressPercent = percent
		// Byte detail belongs to the download step only; a step-level
		// update means that step is over, so stale bytes must not linger.
		// The file list stays: the final label ("Sync complete") is
		// streamed with it so the UI can show what arrived.
		entry.FileIndex = 0
		entry.FileCount = 0
		entry.FileName = ""
		entry.FileBytes = 0
		entry.FileTotal = 0
		entry.BytesDone = 0
		entry.BytesTotal = 0
		entry.RateBps = 0
	})
	c.notifier()
	c.log.Debug("Sync progress", "camera", task.CameraName, "operation", operation, "percent", percent)
}
