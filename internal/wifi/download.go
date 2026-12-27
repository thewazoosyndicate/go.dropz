package wifi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dropz/dropz/internal/logging"
)

const (
	defaultStallTimeout = 30 * time.Second
	defaultRetryDelay   = 2 * time.Second
	downloadAttempts    = 3
	// Files in a row lost to the network before the run gives up: past that
	// the link is gone, and walking the rest of the card wastes minutes.
	linkLostAfter = 3

	defaultWindowDays = 7
	partialSuffix     = ".partial"
)

var (
	// ErrDiskFull ends a run at once: every following file would fail too.
	ErrDiskFull = errors.New("destination disk is full")
	// ErrLinkLost ends a run whose camera stopped answering.
	ErrLinkLost = errors.New("camera WiFi link lost")

	// ErrRadioOff means the user switched WiFi off on this computer.
	ErrRadioOff = errors.New("WiFi is switched off")

	errStalled = errors.New("transfer stalled")
)

// statusError is an answer from a live camera, as opposed to a dead link.
type statusError struct{ code int }

func (e statusError) Error() string { return fmt.Sprintf("camera answered HTTP %d", e.code) }

// FileState is one file's place in a transfer.
type FileState string

const (
	FileQueued      FileState = "queued"
	FileDownloading FileState = "downloading"
	FileDone        FileState = "done"
	FileFailed      FileState = "failed"
	FileSkipped     FileState = "skipped" // already on disk with the right size
)

// FileStatus is one file the transfer considered, as of a progress snapshot.
type FileStatus struct {
	Name       string
	CameraPath string
	Size       int64
	State      FileState
	BytesDone  int64
	Err        string
	LocalPath  string // set once done or skipped
	Duration   time.Duration
}

// DownloadProgress is a snapshot streamed while Download runs. Byte totals
// are 0 when the camera did not report sizes (grouped media members). Files
// lists every considered file in card order; FileName is empty for the
// snapshot sent before the first transfer starts.
type DownloadProgress struct {
	FileIndex  int // 1-based, among the files actually downloading
	FileCount  int
	FileName   string
	FileBytes  int64 // current file bytes on disk, resume offset included
	FileTotal  int64
	BytesDone  int64 // whole sync
	BytesTotal int64
	RateBps    int64 // smoothed recent throughput
	Files      []FileStatus
}

// ProgressFunc receives download progress: on every file transition and at
// most about once a second during a transfer, never after Download returns.
type ProgressFunc func(DownloadProgress)

// DownloadSummary counts how the considered files ended.
type DownloadSummary struct {
	Downloaded int
	Skipped    int
	Failed     int
}

// WindowStart is the oldest creation time a sync over the last days covers.
func WindowStart(days int) time.Time {
	if days <= 0 {
		days = defaultWindowDays
	}
	return time.Now().AddDate(0, 0, -days)
}

// SelectMedia picks what one sync should fetch: exactly the selection when
// there is one, the date window otherwise.
func SelectMedia(files []MediaFile, selection []string, days int) []MediaFile {
	var out []MediaFile
	if len(selection) == 0 {
		start := WindowStart(days)
		for _, f := range files {
			if f.CreatedAt.After(start) {
				out = append(out, f)
			}
		}
		return out
	}
	selected := make(map[string]bool, len(selection))
	for _, n := range selection {
		selected[n] = true
	}
	for _, f := range files {
		// The browser selects by camera path since names can repeat across
		// GOPRO directories; bare names still match queued entries persisted
		// before that change.
		if selected[f.CameraPath] || selected[f.Name] {
			out = append(out, f)
		}
	}
	return out
}

// LocalNames maps every camera path on the card to its file name in dir.
//
// A name alone does not identify a clip: cards repeat names across GOPRO
// directories, and numbering restarts after a format or a card swap. So a
// clip keeps whichever candidate name already holds it, and a new clip
// never gets a name another clip occupies. files must be the card's FULL list,
// or names would depend on what a sync happens to cover.
func LocalNames(dir string, files []MediaFile) map[string]string {
	dupes := DuplicateNames(files)
	names := make(map[string]string, len(files))
	taken := make(map[string]bool, len(files))
	assign := func(f MediaFile, name string) {
		names[f.CameraPath] = name
		taken[name] = true
	}

	for _, f := range files {
		for _, name := range localNameCandidates(f, dupes[f.Name]) {
			if !taken[name] && HasClip(filepath.Join(dir, name), f) {
				assign(f, name)
				break
			}
		}
	}
	for _, f := range files {
		if names[f.CameraPath] != "" {
			continue
		}
		candidates := localNameCandidates(f, dupes[f.Name])
		name := candidates[0]
		if taken[name] || sizeOnDisk(filepath.Join(dir, name)) > 0 {
			name = candidates[len(candidates)-1]
		}
		assign(f, name)
	}
	return names
}

// localNameCandidates lists a clip's possible names, preferred first and the
// always-unique one last.
func localNameCandidates(f MediaFile, dupe bool) []string {
	bare, prefixed := f.Name, LocalMediaName(f.CameraPath, f.Name, true)
	preferred, other := bare, prefixed
	if dupe {
		preferred, other = prefixed, bare
	}
	ext := filepath.Ext(preferred)
	stamped := strings.TrimSuffix(preferred, ext) + "_" + f.CreatedAt.Local().Format("20060102-150405") + ext
	return []string{preferred, other, stamped}
}

// sizeOnDisk returns a file's size, -1 when it is not there.
func sizeOnDisk(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return -1
	}
	return fi.Size()
}

// HasClip reports whether path holds this clip. Group members (burst, time
// lapse) come without a size, so they match on the capture time that every
// download is stamped with; FAT rounds it to 2s.
func HasClip(path string, f MediaFile) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return false
	}
	if f.Size > 0 {
		return fi.Size() == f.Size
	}
	return sameStamp(fi.ModTime(), f.CreatedAt) || sameStamp(fi.ModTime(), misreadTime(f.CreatedAt))
}

func sameStamp(a, b time.Time) bool { return a.Sub(b).Abs() <= 2*time.Second }

// fixStamp corrects the time of a file downloaded while camera times were
// still misread.
func fixStamp(path string, f MediaFile) {
	wrong := misreadTime(f.CreatedAt)
	if fi, err := os.Stat(path); err == nil && sameStamp(fi.ModTime(), wrong) && !sameStamp(wrong, f.CreatedAt) {
		_ = os.Chtimes(path, f.CreatedAt, f.CreatedAt)
	}
}

// rateMeter smooths throughput over successive byte counts; raw per-second
// deltas swing too much on camera WiFi to be a readable ETA source.
type rateMeter struct {
	lastTime  time.Time
	lastBytes int64
	rate      float64
}

func (r *rateMeter) update(bytes int64) int64 {
	now := time.Now()
	// bytes < lastBytes: a retry rewound the count, restart the window
	if r.lastTime.IsZero() || bytes < r.lastBytes {
		r.lastTime, r.lastBytes = now, bytes
		return int64(r.rate)
	}
	dt := now.Sub(r.lastTime).Seconds()
	if dt <= 0 {
		return int64(r.rate)
	}
	inst := float64(bytes-r.lastBytes) / dt
	if r.rate == 0 {
		r.rate = inst
	} else {
		r.rate = 0.7*r.rate + 0.3*inst
	}
	r.lastTime, r.lastBytes = now, bytes
	return int64(r.rate)
}

// transferItem is one file still to fetch.
type transferItem struct {
	media MediaFile
	out   string
	slot  int // index into transfer.files
	index int // 1-based position among the pending files
}

// transfer is the state of one Download run.
type transfer struct {
	m          *WiFiManager
	progress   ProgressFunc
	files      []FileStatus // every considered file, card order
	pending    []transferItem
	bytesDone  int64 // completed files only; the current file adds its own
	bytesTotal int64
	meter      rateMeter
	// measured over this run's transfers, for the slow-link warning
	wireBytes   int64
	wireSeconds float64
}

// Download fetches media into dir under the given local names (LocalNames).
// Files already there are skipped; per-file failures are counted, not
// returned. An error means the run stopped early: cancelled, ErrDiskFull or
// ErrLinkLost. There is no overall time limit, only a stall timeout, so a
// large card is bounded by progress and not by the clock.
func (m *WiFiManager) Download(ctx context.Context, dir string, media []MediaFile, names map[string]string, progress ProgressFunc) (DownloadSummary, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return DownloadSummary{}, fmt.Errorf("failed to create destination directory: %w", err)
	}
	t := m.planTransfer(dir, media, names, progress)
	m.dropStalePartials(dir, t.pending)
	err := t.run(ctx)
	return t.report(err), err
}

// planTransfer splits the files into present and pending up front, so
// progress reports this sync's real count and byte total.
func (m *WiFiManager) planTransfer(dir string, media []MediaFile, names map[string]string, progress ProgressFunc) *transfer {
	t := &transfer{m: m, progress: progress}
	for _, f := range media {
		out := filepath.Join(dir, names[f.CameraPath])
		st := FileStatus{Name: f.Name, CameraPath: f.CameraPath, Size: f.Size, State: FileQueued}
		if HasClip(out, f) {
			st.State, st.LocalPath = FileSkipped, out
			fixStamp(out, f)
		} else {
			t.pending = append(t.pending, transferItem{media: f, out: out, slot: len(t.files), index: len(t.pending) + 1})
			t.bytesTotal += max(f.Size, 0)
		}
		t.files = append(t.files, st)
	}
	return t
}

func (t *transfer) run(ctx context.Context) error {
	t.emit(DownloadProgress{})
	failed, err := t.pass(ctx, t.pending)
	if err != nil || len(failed) == 0 {
		return err
	}
	// One more pass over the failures: a transient reset mid-run should not
	// cost the user a clip until next time.
	for _, it := range failed {
		t.bytesTotal += max(it.media.Size, 0)
	}
	t.m.log.Info("Retrying failed downloads", "files", len(failed))
	_, err = t.pass(ctx, failed)
	return err
}

// pass fetches the items in order and returns those that failed.
func (t *transfer) pass(ctx context.Context, items []transferItem) ([]transferItem, error) {
	var failed []transferItem
	linkErrors := 0
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return failed, err
		}
		err := t.fetch(ctx, it)
		var answered statusError
		switch {
		case err == nil:
			linkErrors = 0
			continue
		case ctx.Err() != nil:
			return failed, ctx.Err()
		case errors.Is(err, ErrDiskFull):
			return failed, err
		case errors.As(err, &answered):
			linkErrors = 0
		default:
			linkErrors++
		}
		failed = append(failed, it)
		if linkErrors >= linkLostAfter {
			return failed, fmt.Errorf("%w: %w", ErrLinkLost, err)
		}
	}
	return failed, nil
}

// fetch downloads one file and records its outcome in its slot.
func (t *transfer) fetch(ctx context.Context, it transferItem) error {
	slot := &t.files[it.slot]
	slot.State, slot.Err = FileDownloading, ""
	onBytes := func(n int64) {
		slot.BytesDone = n
		t.emit(DownloadProgress{FileIndex: it.index, FileName: it.media.Name,
			FileBytes: n, FileTotal: it.media.Size, BytesDone: t.bytesDone + n})
	}
	onBytes(0)

	start := time.Now()
	wire, err := t.m.downloadFile(ctx, it.media, it.out, onBytes)
	elapsed := time.Since(start)
	if err != nil {
		if ctx.Err() != nil {
			slot.State = FileQueued
			t.emit(DownloadProgress{}) // the history record keeps this one
			return err
		}
		t.m.log.Warn("Failed to download media file", "file", it.media.Name, "err", err)
		slot.State, slot.Err = FileFailed, shortError(err)
		// Keep the remaining percent honest: this file will not arrive
		t.bytesTotal -= max(it.media.Size, 0)
		t.emit(DownloadProgress{FileIndex: it.index, FileName: it.media.Name, BytesDone: t.bytesDone})
		return err
	}

	size := sizeOnDisk(it.out)
	if it.media.Size <= 0 {
		t.bytesTotal += size
	}
	t.bytesDone += size
	t.wireBytes += wire
	t.wireSeconds += elapsed.Seconds()
	if elapsed > 500*time.Millisecond {
		t.m.log.Info("File downloaded", "file", it.media.Name,
			"mb", fmt.Sprintf("%.1f", float64(size)/1e6),
			"mb_per_s", fmt.Sprintf("%.1f", float64(wire)/1e6/elapsed.Seconds()))
	}
	t.fetchSidecar(ctx, it)

	slot.State, slot.Size, slot.BytesDone, slot.LocalPath, slot.Duration = FileDone, size, size, it.out, elapsed
	t.emit(DownloadProgress{FileIndex: it.index, FileName: it.media.Name,
		FileBytes: size, FileTotal: size, BytesDone: t.bytesDone})
	return nil
}

// fetchSidecar gets the clip's LRV proxy (~5% of its size): transcoding that
// for an in-app preview beats decoding the 4K original by ~20x. Best effort;
// the preview flow falls back to the original.
func (t *transfer) fetchSidecar(ctx context.Context, it transferItem) {
	if _, ok := LRVCameraPath(it.media.CameraPath); !ok {
		return
	}
	out := LRVSidecarPath(filepath.Dir(it.out), filepath.Base(it.out))
	if sizeOnDisk(out) > 0 {
		return
	}
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return
	}
	if err := t.m.DownloadLRV(ctx, it.media.CameraPath, out); err != nil {
		logging.Trace(t.m.log, "LRV sidecar fetch failed", "file", it.media.Name, "err", err)
	}
}

// emit completes a snapshot with the run-wide fields. It carries a copy of
// the file list: the receiver stores it, so it must not see later mutations.
func (t *transfer) emit(p DownloadProgress) {
	if t.progress == nil {
		return
	}
	p.FileCount = len(t.pending)
	p.BytesTotal = t.bytesTotal
	if p.FileName != "" {
		p.RateBps = t.meter.update(p.BytesDone)
	}
	p.Files = append([]FileStatus(nil), t.files...)
	t.progress(p)
}

func (t *transfer) report(err error) DownloadSummary {
	var s DownloadSummary
	for _, f := range t.files {
		switch f.State {
		case FileDone:
			s.Downloaded++
		case FileSkipped:
			s.Skipped++
		case FileFailed:
			s.Failed++
		}
	}
	// A healthy 5GHz link does 20+ MB/s; sustained sub-2 usually means the
	// host WiFi is degraded, not the camera. Known case: mt7925 on kernel
	// 7.1.x pins the rate after an AP switch (docs/conformance.md).
	if t.wireBytes > 32<<20 && float64(t.wireBytes)/1e6/t.wireSeconds < 2 {
		t.m.log.Warn("WiFi throughput unusually low for the whole sync",
			"mb_per_s", fmt.Sprintf("%.1f", float64(t.wireBytes)/1e6/t.wireSeconds),
			"hint", "host wifi driver or signal problem; see docs/conformance.md")
	}
	level := slog.LevelInfo
	if s.Failed > 0 || err != nil {
		level = slog.LevelWarn
	}
	t.m.log.Log(context.Background(), level, "Download finished",
		"downloaded", s.Downloaded, "skipped", s.Skipped, "failed", s.Failed, "stopped_by", err)
	return s
}

// shortError trims the retry wrapper so the per-file reason fits a UI row.
func shortError(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, "attempts: "); i >= 0 {
		msg = msg[i+len("attempts: "):]
	}
	if len(msg) > 80 {
		msg = msg[:77] + "..."
	}
	return msg
}

// partialPath names an unfinished download after the clip it belongs to:
// resuming by file name alone stitched two clips together when the camera
// reused the name.
func partialPath(out string, media MediaFile) string {
	return fmt.Sprintf("%s.%d-%d%s", out, media.Size, media.CreatedAt.Unix(), partialSuffix)
}

// dropStalePartials removes leftovers of other clips that had these names.
func (m *WiFiManager) dropStalePartials(dir string, pending []transferItem) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keep := make(map[string]string, len(pending)) // local name to its live partial
	for _, it := range pending {
		keep[filepath.Base(it.out)] = filepath.Base(partialPath(it.out, it.media))
	}
	for _, e := range entries {
		stem, isPartial := strings.CutSuffix(e.Name(), partialSuffix)
		if !isPartial {
			continue
		}
		// "<name>.partial" is the format from before partials carried identity
		live, ours := keep[stem]
		if !ours {
			live, ours = keep[strings.TrimSuffix(stem, filepath.Ext(stem))]
		}
		if ours && live != e.Name() {
			m.log.Info("Discarding partial of another clip", "file", e.Name())
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// downloadFile fetches one clip with retries, resuming where it can.
// Returns the bytes that crossed the network.
func (m *WiFiManager) downloadFile(ctx context.Context, media MediaFile, out string, onBytes func(int64)) (int64, error) {
	var wire int64
	var lastErr error
	for attempt := 1; attempt <= downloadAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return wire, ctx.Err()
			case <-time.After(time.Duration(attempt-1) * m.retryDelay):
			}
		}
		n, err := m.downloadOnce(ctx, media, out, onBytes)
		wire += n
		if err == nil {
			return wire, nil
		}
		if errors.Is(err, syscall.ENOSPC) {
			return wire, fmt.Errorf("%w: %w", ErrDiskFull, err)
		}
		if ctx.Err() != nil {
			return wire, ctx.Err()
		}
		lastErr = err
		logging.Trace(m.log, "Download attempt failed", "file", out, "attempt", attempt, "max", downloadAttempts, "err", err)
	}
	return wire, fmt.Errorf("failed after %d attempts: %w", downloadAttempts, lastErr)
}

func (m *WiFiManager) downloadOnce(ctx context.Context, media MediaFile, out string, onBytes func(int64)) (int64, error) {
	partial := partialPath(out, media)
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	offset := max(sizeOnDisk(partial), 0)
	// Without a size there is no telling a complete partial from a cut one
	if media.Size <= 0 || offset > media.Size {
		flags |= os.O_TRUNC
		offset = 0
	}
	file, err := os.OpenFile(partial, flags, 0644)
	if err != nil {
		return 0, fmt.Errorf("failed to open partial file: %w", err)
	}
	defer file.Close()

	var wire int64
	if media.Size <= 0 || offset < media.Size {
		report := time.Time{}
		wire, err = m.stream(ctx, media.URL, offset, file, func(done int64) {
			if time.Since(report) > time.Second {
				onBytes(done)
				report = time.Now()
			}
		})
		if err != nil {
			return wire, err
		}
	}

	// On disk before the name says so: the user formats the card on the
	// strength of a finished sync.
	if err := file.Sync(); err != nil {
		return wire, fmt.Errorf("failed to flush: %w", err)
	}
	if err := file.Close(); err != nil {
		return wire, fmt.Errorf("failed to close file: %w", err)
	}
	if got := sizeOnDisk(partial); media.Size > 0 && got != media.Size {
		return wire, fmt.Errorf("expected %d bytes, got %d", media.Size, got)
	}
	if err := os.Chtimes(partial, media.CreatedAt, media.CreatedAt); err != nil {
		m.log.Warn("Failed to set file timestamps", "file", out, "err", err)
	}
	// LocalNames never hands out an occupied name; a rename would replace
	// the other clip without a word, so check again at the last moment.
	if sizeOnDisk(out) > 0 {
		return wire, fmt.Errorf("refusing to overwrite %s", filepath.Base(out))
	}
	if err := os.Rename(partial, out); err != nil {
		return wire, fmt.Errorf("failed to rename partial file: %w", err)
	}
	return wire, nil
}

// stream appends a camera file to dst from offset on, and returns the bytes
// received. onBytes gets the running file size, offset included.
func (m *WiFiManager) stream(ctx context.Context, url string, offset int64, dst *os.File, onBytes func(int64)) (int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(m.stallTimeout, func() { cancel(errStalled) })
	defer idle.Stop()
	explain := func(err error) error {
		if errors.Is(context.Cause(ctx), errStalled) {
			return fmt.Errorf("%w: no data for %v", errStalled, m.stallTimeout)
		}
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, explain(fmt.Errorf("request failed: %w", err))
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		// The whole file, whatever was asked: appending it would corrupt
		if offset > 0 {
			if err := dst.Truncate(0); err != nil {
				return 0, err
			}
			offset = 0
		}
	case resp.StatusCode == http.StatusPartialContent && offset > 0:
	default:
		return 0, statusError{resp.StatusCode}
	}

	body := &watchedReader{r: resp.Body, idle: idle, timeout: m.stallTimeout, done: offset, onBytes: onBytes}
	n, err := io.CopyBuffer(struct{ io.Writer }{dst}, body, make([]byte, 1<<20))
	if err != nil {
		return n, explain(fmt.Errorf("transfer interrupted: %w", err))
	}
	return n, nil
}

// watchedReader arms the stall timer only while waiting on the network, so a
// slow disk between two reads never counts as a stalled camera.
type watchedReader struct {
	r       io.Reader
	idle    *time.Timer
	timeout time.Duration
	done    int64
	onBytes func(int64)
}

func (w *watchedReader) Read(p []byte) (int, error) {
	w.idle.Reset(w.timeout)
	n, err := w.r.Read(p)
	w.idle.Stop()
	w.done += int64(n)
	if w.onBytes != nil && n > 0 {
		w.onBytes(w.done)
	}
	return n, err
}
