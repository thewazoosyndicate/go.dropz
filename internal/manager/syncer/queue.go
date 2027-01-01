package syncer

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/dropz/dropz/internal/logging"
	"github.com/dropz/dropz/internal/model"
)

// The coordinator is the only writer of sync requests. A camera has at most
// one entry in the store's queue; a request that entry cannot absorb waits in
// followUps and takes its place when it finishes.

// retryDelays spaces the automatic retries of a failed full sync. The last
// one repeats: each try wakes the camera and takes the host's WiFi.
var retryDelays = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

type retryState struct {
	failures int
	next     time.Time
}

// Wake asks the owner of the ProcessSyncQueue loop to run it now.
func (c *Coordinator) Wake() {
	select {
	case c.wake <- struct{}{}:
	default: // a pass is already due and will see this change
	}
}

// Wakeups fires when the queue wants processing before the next tick.
func (c *Coordinator) Wakeups() <-chan struct{} {
	return c.wake
}

// Queue returns the sync queue followed by the running previews.
func (c *Coordinator) Queue() []*model.SyncQueueEntry {
	queue := c.db.GetSyncQueue()
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	for _, entries := range c.previews {
		latest := *entries[len(entries)-1]
		queue = append(queue, &latest)
	}
	return queue
}

func isFullSync(e *model.SyncQueueEntry) bool {
	return !e.CatalogOnly && len(e.FileNames) == 0
}

// mergeRequest widens a waiting entry to also cover req; false when one
// entry cannot express both. A full sync only covers the date window, so it
// does not cover a selection.
func mergeRequest(into, req *model.SyncQueueEntry) bool {
	switch {
	case req.CatalogOnly: // every sync refreshes the catalog
	case into.CatalogOnly:
		into.CatalogOnly = false
		into.FileNames = append([]string(nil), req.FileNames...)
	case isFullSync(into) != isFullSync(req):
		return false
	default:
		seen := make(map[string]bool, len(into.FileNames))
		for _, n := range into.FileNames {
			seen[n] = true
		}
		for _, n := range req.FileNames {
			if !seen[n] {
				into.FileNames = append(into.FileNames, n)
			}
		}
	}
	into.Priority = max(into.Priority, req.Priority)
	return true
}

// covers reports whether a running entry already does what req asks: its
// scope was fixed when it started and can no longer be widened.
func covers(running, req *model.SyncQueueEntry) bool {
	widened := *running
	widened.FileNames = append([]string(nil), running.FileNames...)
	return mergeRequest(&widened, req) &&
		widened.CatalogOnly == running.CatalogOnly &&
		len(widened.FileNames) == len(running.FileNames)
}

func (c *Coordinator) queuedEntry(cameraID string) *model.SyncQueueEntry {
	for _, e := range c.db.GetSyncQueue() {
		if e.CameraID == cameraID {
			return e
		}
	}
	return nil
}

// syncRunning reports whether a sync (not a preview session) owns the
// camera. Caller must hold the mutex.
func (c *Coordinator) syncRunning(cameraID string) bool {
	task := c.activeTasks[cameraID]
	return task != nil && task.preview == nil
}

// enqueue adds a request and returns the camera's queue entry.
func (c *Coordinator) enqueue(req *model.SyncQueueEntry) (*model.SyncQueueEntry, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	existing := c.queuedEntry(req.CameraID)
	if existing == nil {
		req.QueuedAt = time.Now()
		req.CurrentOperation = "Waiting to start"
		return req, c.db.AddSyncQueueEntry(req)
	}
	if c.syncRunning(req.CameraID) {
		if !covers(existing, req) {
			c.addFollowUp(req)
		}
		return existing, nil
	}

	merged := false
	_, err := c.db.MutateSyncQueueEntry(req.CameraID, func(entry *model.SyncQueueEntry) {
		merged = mergeRequest(entry, req)
		entry.Priority = max(entry.Priority, req.Priority)
	})
	if err != nil {
		return nil, err
	}
	if !merged {
		c.addFollowUp(req)
	}
	return c.queuedEntry(req.CameraID), nil
}

// addFollowUp keeps a request for when the camera's entry finishes. Caller
// must hold the mutex.
func (c *Coordinator) addFollowUp(req *model.SyncQueueEntry) {
	for _, waiting := range c.followUps[req.CameraID] {
		if mergeRequest(waiting, req) {
			return
		}
	}
	c.followUps[req.CameraID] = append(c.followUps[req.CameraID], req)
}

func (c *Coordinator) syncableCamera(cameraID string) (*model.CameraWithState, error) {
	camera, found := c.db.GetCameraByID(cameraID)
	if !found {
		return nil, fmt.Errorf("%w: %s", model.ErrCameraNotFound, cameraID)
	}
	if !camera.InManagedPool() {
		return nil, fmt.Errorf("%w: %s", model.ErrNotManagedPaired, camera.Camera.Name)
	}
	return camera, nil
}

// ForceSync queues a full sync at the user's request.
func (c *Coordinator) ForceSync(cameraID string) (*model.SyncQueueEntry, error) {
	camera, err := c.syncableCamera(cameraID)
	if err != nil {
		return nil, err
	}
	entry, err := c.enqueue(&model.SyncQueueEntry{CameraID: cameraID, Priority: SyncPriorityManual})
	if err != nil {
		return nil, fmt.Errorf("failed to add camera to sync queue: %w", err)
	}
	_ = c.db.ResetSyncStatusByID(cameraID)
	c.log.Info("Sync requested", camera.LogAttrs()...)
	c.notifier()
	c.Wake()
	return entry, nil
}

// RequestMediaDownload queues a media-browser request: a selection of
// files to fetch, or (empty selection) a catalog-only refresh.
func (c *Coordinator) RequestMediaDownload(cameraID string, fileNames []string) (*model.SyncQueueEntry, error) {
	camera, err := c.syncableCamera(cameraID)
	if err != nil {
		return nil, err
	}
	entry, err := c.enqueue(&model.SyncQueueEntry{
		CameraID:    cameraID,
		Priority:    SyncPriorityManual,
		FileNames:   fileNames,
		CatalogOnly: len(fileNames) == 0,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to queue media download: %w", err)
	}
	c.log.Info("Media download requested", "camera", camera.Camera.Name, "files", len(fileNames))
	c.notifier()
	c.Wake()
	return entry, nil
}

// RequestAutoSync queues a sync for new media; false when automatic sync is
// off for the camera, or an earlier failure is still backing off, in which case
// the pending retry covers it. The caller wakes the queue once it has let go of the camera.
func (c *Coordinator) RequestAutoSync(cameraID string) bool {
	c.mutex.RLock()
	_, backingOff := c.retries[cameraID]
	c.mutex.RUnlock()
	if backingOff || !c.autoSyncAllowed(cameraID) {
		return false
	}
	_, err := c.enqueue(&model.SyncQueueEntry{CameraID: cameraID, Priority: SyncPriorityAuto})
	return err == nil
}

// DropPausedAutoSyncs removes waiting auto-syncs of paused groups; one that
// already started keeps going.
func (c *Coordinator) DropPausedAutoSyncs() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	for _, entry := range c.db.GetSyncQueue() {
		if entry.Priority < SyncPriorityManual && !c.syncRunning(entry.CameraID) && c.db.IsCameraSyncPaused(entry.CameraID) {
			_ = c.db.RemoveSyncQueueEntry(entry.CameraID)
		}
	}
}

// CancelSync stops whatever runs for the camera and drops its requests.
func (c *Coordinator) CancelSync(cameraID string) error {
	camera, found := c.db.GetCameraByID(cameraID)
	if !found {
		return fmt.Errorf("%w: %s", model.ErrCameraNotFound, cameraID)
	}

	c.mutex.Lock()
	if task := c.activeTasks[cameraID]; task != nil {
		task.Cancel()
		delete(c.activeTasks, cameraID)
		delete(c.previewSessions, cameraID)
	}
	delete(c.followUps, cameraID)
	delete(c.retries, cameraID)
	_ = c.db.RemoveSyncQueueEntry(cameraID)
	c.mutex.Unlock()

	_ = c.db.UpdateCameraSyncingStatusByID(cameraID, false)
	c.log.Info("Sync cancelled", camera.LogAttrs()...)
	c.notifier()
	return nil
}

// scheduleRetry arranges another full sync after a failed one.
func (c *Coordinator) scheduleRetry(cameraID string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	r := c.retries[cameraID]
	delay := retryDelays[min(r.failures, len(retryDelays)-1)]
	r.failures++
	r.next = time.Now().Add(delay)
	c.retries[cameraID] = r
	c.log.Info("Sync will retry", "camera_id", cameraID, "failures", r.failures, "in", delay)
}

// RetryNow ends the backoff of a camera that is back: what made the last sync
// fail has probably changed.
func (c *Coordinator) RetryNow(cameraID string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if _, backingOff := c.retries[cameraID]; backingOff {
		c.retries[cameraID] = retryState{next: time.Now()}
	}
}

func (c *Coordinator) clearRetry(cameraID string) {
	c.mutex.Lock()
	delete(c.retries, cameraID)
	c.mutex.Unlock()
}

// enqueueDueRetries turns elapsed backoffs into requests. The backoff state
// stays until a sync succeeds, so the next failure waits longer.
func (c *Coordinator) enqueueDueRetries() {
	c.mutex.RLock()
	var due []string
	for id, r := range c.retries {
		if time.Now().After(r.next) {
			due = append(due, id)
		}
	}
	c.mutex.RUnlock()

	for _, id := range due {
		camera, found := c.db.GetCameraByID(id)
		if !found || !camera.InManagedPool() {
			c.clearRetry(id)
			continue
		}
		if camera.Status.IsReachable && c.autoSyncAllowed(id) {
			_, _ = c.enqueue(&model.SyncQueueEntry{CameraID: id, Priority: SyncPriorityAuto})
		}
	}
}

// autoSyncAllowed covers only syncs nobody asked for; a manual request runs
// with sync switched off and in a paused group too.
func (c *Coordinator) autoSyncAllowed(cameraID string) bool {
	return c.db.GetConfig().SyncEnabled && !c.db.IsCameraSyncPaused(cameraID)
}

// syncWaiting reports whether a queued sync could start if the radio were
// free. An entry for a camera that is away must not lock previews out.
func (c *Coordinator) syncWaiting() bool {
	return slices.ContainsFunc(c.db.GetSyncQueue(), c.canStart)
}

// Waiting is syncWaiting for one camera.
func (c *Coordinator) Waiting(cameraID string) bool {
	entry := c.queuedEntry(cameraID)
	return entry != nil && c.canStart(entry)
}

func (c *Coordinator) canStart(entry *model.SyncQueueEntry) bool {
	camera, found := c.db.GetCameraByID(entry.CameraID)
	return found && camera.InManagedPool() && camera.Status.IsReachable && camera.Status.StartingFor() == 0 &&
		(entry.Priority >= SyncPriorityManual || c.autoSyncAllowed(entry.CameraID))
}

// ProcessSyncQueue starts the next eligible sync if the radio is free.
func (c *Coordinator) ProcessSyncQueue() {
	if c.ctx.Err() != nil {
		return
	}
	// Piggybacks on the sync cadence: an armed camera's preview session
	// (re)establishes here once it is in range and the radio is idle.
	defer c.ensureArmedSessions()

	c.enqueueDueRetries()

	// One radio: BLE and WiFi cannot serve two cameras at once
	select {
	case c.syncSem <- struct{}{}:
	default:
		logging.Trace(c.log, "Radio in use, queue waits")
		return
	}
	for _, entry := range c.db.GetSyncQueue() {
		if task, ok := c.tryClaimCamera(entry.CameraID); ok {
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				c.PerformCameraSync(task)
			}()
			return
		}
	}
	<-c.syncSem
}

// tryClaimCamera turns the camera's queue entry into a running task, and
// drops an entry that can never run.
func (c *Coordinator) tryClaimCamera(cameraID string) (*SyncTask, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	// Read under the lock: enqueue may have widened the entry, and from
	// here on its scope is fixed.
	entry := c.queuedEntry(cameraID)
	if entry == nil {
		return nil, false
	}
	if _, exists := c.activeTasks[cameraID]; exists {
		logging.Trace(c.log, "Camera already in use, skipping", "camera_id", cameraID)
		return nil, false
	}

	camera, found := c.db.GetCameraByID(cameraID)
	if !found {
		c.log.Warn("Camera not found, removing from sync queue", "camera_id", cameraID)
		_ = c.db.RemoveSyncQueueEntry(cameraID)
		return nil, false
	}
	if !camera.InManagedPool() {
		c.log.Warn("Camera not managed and paired, removing from sync queue", camera.LogAttrs()...)
		_ = c.db.RemoveSyncQueueEntry(cameraID)
		return nil, false
	}
	if entry.Priority < SyncPriorityManual && !c.autoSyncAllowed(cameraID) {
		c.log.Debug("Auto sync dropped, switched off or group paused", camera.LogAttrs()...)
		_ = c.db.RemoveSyncQueueEntry(cameraID)
		return nil, false
	}
	if !camera.Status.IsReachable {
		logging.Trace(c.log, "Camera not reachable, sync waits", "camera_id", cameraID)
		return nil, false
	}
	if camera.Status.StartingFor() > 0 {
		logging.Trace(c.log, "Camera may still be starting, sync waits", "camera_id", cameraID)
		return nil, false
	}

	_ = c.db.UpdateCameraSyncingStatusByID(cameraID, true)
	taskCtx, taskCancel := context.WithCancel(c.ctx)
	task := &SyncTask{
		CameraID:    cameraID,
		BLEAddress:  camera.Camera.BLEAddress,
		CameraName:  camera.Camera.Name,
		Cancel:      taskCancel,
		Ctx:         taskCtx,
		FileNames:   entry.FileNames,
		CatalogOnly: entry.CatalogOnly,
	}
	c.activeTasks[cameraID] = task
	return task, true
}

// releaseTask ends a task's hold on its camera and moves the next follow-up
// into the queue. After a CancelSync the camera may already belong to a newer
// task, which must be left alone.
func (c *Coordinator) releaseTask(task *SyncTask) {
	defer task.Cancel()
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.activeTasks[task.CameraID] != task {
		return
	}
	delete(c.activeTasks, task.CameraID)
	_ = c.db.UpdateCameraSyncingStatusByID(task.CameraID, false)
	if task.preview != nil {
		return // previews own no queue entry
	}
	if c.ctx.Err() != nil {
		return // cut short by quitting: the entry starts over at the next launch
	}
	_ = c.db.RemoveSyncQueueEntry(task.CameraID)
	if waiting := c.followUps[task.CameraID]; len(waiting) > 0 {
		next := waiting[0]
		next.QueuedAt = time.Now()
		next.CurrentOperation = "Waiting to start"
		_ = c.db.AddSyncQueueEntry(next)
		if len(waiting) == 1 {
			delete(c.followUps, task.CameraID)
		} else {
			c.followUps[task.CameraID] = waiting[1:]
		}
	}
}

// showPreview gives a preview task a progress entry the UI can follow. It
// never touches the sync queue. Caller must hold the mutex.
func (c *Coordinator) showPreview(task *SyncTask, operation string) {
	task.preview = &model.SyncQueueEntry{
		CameraID:         task.CameraID,
		QueuedAt:         time.Now(),
		Priority:         SyncPriorityManual,
		CurrentOperation: operation,
		Preview:          true,
	}
	c.previews[task.CameraID] = append(c.previews[task.CameraID], task.preview)
}

func (c *Coordinator) hidePreview(task *SyncTask) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	var rest []*model.SyncQueueEntry
	for _, e := range c.previews[task.CameraID] {
		if e != task.preview {
			rest = append(rest, e)
		}
	}
	if len(rest) == 0 {
		delete(c.previews, task.CameraID)
		return
	}
	c.previews[task.CameraID] = rest
}
