package wifi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var shot = time.Unix(1700000000, 0)

func testManager(t *testing.T, h http.HandlerFunc) *WiFiManager {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	m := NewWiFiManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.client, m.baseURL = srv.Client(), srv.URL
	m.stallTimeout, m.retryDelay = 200*time.Millisecond, time.Millisecond
	return m
}

func serve(content string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".LRV") {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
	}
}

func clip(m *WiFiManager, name string, size int) MediaFile {
	path := "100GOPRO/" + name
	return MediaFile{Name: name, CameraPath: path, URL: m.baseURL + "/videos/DCIM/" + path, Size: int64(size), CreatedAt: shot}
}

func download(t *testing.T, m *WiFiManager, dir string, media ...MediaFile) (DownloadSummary, error) {
	t.Helper()
	return m.Download(context.Background(), dir, media, LocalNames(dir, media), nil)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func wantFile(t *testing.T, path, content string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Errorf("%s = %q (%v), want %q", filepath.Base(path), got, err, content)
	}
}

func TestDownloadKeepsClipWhoseNameIsReused(t *testing.T) {
	m := testManager(t, serve("new clip!"))
	dir := t.TempDir()
	write(t, filepath.Join(dir, "GX010001.MP4"), "old clip, precious")
	c := clip(m, "GX010001.MP4", 9)

	for run, want := range []DownloadSummary{{Downloaded: 1}, {Skipped: 1}} {
		s, err := download(t, m, dir, c)
		if err != nil || s != want {
			t.Fatalf("run %d: %+v %v, want %+v", run, s, err, want)
		}
	}
	wantFile(t, filepath.Join(dir, "GX010001.MP4"), "old clip, precious")
	wantFile(t, filepath.Join(dir, "GX010001_20231114-221320.MP4"), "new clip!")
}

// Burst members carry no size: only the capture time tells them apart.
func TestDownloadUnsizedReusedName(t *testing.T) {
	m := testManager(t, serve("photo"))
	dir := t.TempDir()
	c := clip(m, "G0010001.JPG", 0)
	if s, err := download(t, m, dir, c); err != nil || s.Downloaded != 1 {
		t.Fatalf("first: %+v %v", s, err)
	}
	if s, _ := download(t, m, dir, c); s.Skipped != 1 {
		t.Errorf("same photo fetched again: %+v", s)
	}
	c.CreatedAt = shot.Add(time.Hour)
	if s, _ := download(t, m, dir, c); s.Downloaded != 1 {
		t.Errorf("new photo skipped: %+v", s)
	}
}

func TestDownloadResumesOwnPartialOnly(t *testing.T) {
	var ranges atomic.Value
	body := serve("0123456789")
	m := testManager(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".MP4") {
			ranges.Store(r.Header.Get("Range"))
		}
		body(w, r)
	})
	dir := t.TempDir()
	c := clip(m, "GX010001.MP4", 10)
	out := filepath.Join(dir, c.Name)
	other := c
	other.CreatedAt = shot.Add(-time.Hour)
	write(t, partialPath(out, c), "0123")
	write(t, partialPath(out, other), "XXXXXX")
	write(t, out+partialSuffix, "legacy")

	if s, err := download(t, m, dir, c); err != nil || s.Downloaded != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	wantFile(t, out, "0123456789")
	if got := ranges.Load(); got != "bytes=4-" {
		t.Errorf("Range = %q, want a resume at 4", got)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*"+partialSuffix))
	if len(left) != 0 {
		t.Errorf("partials left: %v", left)
	}
}

func TestDownloadRestartsWhenRangeIsIgnored(t *testing.T) {
	m := testManager(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "0123456789") })
	dir := t.TempDir()
	c := clip(m, "GX010001.MP4", 10)
	out := filepath.Join(dir, c.Name)
	write(t, partialPath(out, c), "0123")
	if s, err := download(t, m, dir, c); err != nil || s.Downloaded != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	wantFile(t, out, "0123456789")
}

func TestDownloadOversizedPartialStartsOver(t *testing.T) {
	m := testManager(t, serve("0123456789"))
	dir := t.TempDir()
	c := clip(m, "GX010001.MP4", 10)
	out := filepath.Join(dir, c.Name)
	write(t, partialPath(out, c), "0123456789ABC")
	if s, err := download(t, m, dir, c); err != nil || s.Downloaded != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	wantFile(t, out, "0123456789")
}

func TestDownloadWrongSizeNeverLands(t *testing.T) {
	m := testManager(t, serve("short"))
	dir := t.TempDir()
	c := clip(m, "GX010001.MP4", 10)
	s, err := download(t, m, dir, c)
	if err != nil || s.Failed != 1 {
		t.Fatalf("%+v %v, want one failure", s, err)
	}
	if sizeOnDisk(filepath.Join(dir, c.Name)) >= 0 {
		t.Error("a truncated clip took the final name")
	}
}

func TestDownloadStallIsCutAndResumed(t *testing.T) {
	var calls atomic.Int32
	body := serve("0123456789")
	m := testManager(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".MP4") && calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "10")
			fmt.Fprint(w, "0123")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		body(w, r)
	})
	dir := t.TempDir()
	c := clip(m, "GX010001.MP4", 10)
	if s, err := download(t, m, dir, c); err != nil || s.Downloaded != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	wantFile(t, filepath.Join(dir, c.Name), "0123456789")
}

// Slow but moving is fine however long it takes.
func TestDownloadOutlivesStallTimeoutWhileMoving(t *testing.T) {
	m := testManager(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".LRV") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", "10")
		for i := range 10 {
			fmt.Fprint(w, i)
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	})
	dir := t.TempDir()
	c := clip(m, "GX010001.MP4", 10)
	if s, err := download(t, m, dir, c); err != nil || s.Downloaded != 1 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestDownloadGivesUpOnDeadLink(t *testing.T) {
	m := testManager(t, serve(""))
	m.baseURL = "http://127.0.0.1:1"
	var media []MediaFile
	for i := range 10 {
		media = append(media, clip(m, fmt.Sprintf("GX01000%d.MP4", i), 10))
	}
	s, err := download(t, m, t.TempDir(), media...)
	if !errors.Is(err, ErrLinkLost) || s.Failed != linkLostAfter {
		t.Errorf("%+v %v, want to stop after %d files", s, err, linkLostAfter)
	}
}

func TestDownloadRetriesFailuresAtTheEnd(t *testing.T) {
	var calls atomic.Int32
	body := serve("0123456789")
	m := testManager(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "1.MP4") && calls.Add(1) <= downloadAttempts {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		body(w, r)
	})
	var last DownloadProgress
	dir := t.TempDir()
	media := []MediaFile{clip(m, "GX010001.MP4", 10), clip(m, "GX010002.MP4", 10)}
	s, err := m.Download(context.Background(), dir, media, LocalNames(dir, media), func(p DownloadProgress) { last = p })
	if err != nil || s != (DownloadSummary{Downloaded: 2}) {
		t.Fatalf("%+v %v", s, err)
	}
	if last.BytesDone != 20 || last.BytesTotal != 20 || last.Files[0].Err != "" {
		t.Errorf("last snapshot = %+v", last)
	}
}

func TestSelectMedia(t *testing.T) {
	files := []MediaFile{
		{Name: "old", CameraPath: "100GOPRO/old", CreatedAt: time.Now().AddDate(0, 0, -30)},
		{Name: "new", CameraPath: "100GOPRO/new", CreatedAt: time.Now()},
	}
	if got := SelectMedia(files, nil, 0); len(got) != 1 || got[0].Name != "new" {
		t.Errorf("window = %v", got)
	}
	if got := SelectMedia(files, []string{"100GOPRO/old"}, 7); len(got) != 1 || got[0].Name != "old" {
		t.Errorf("selection = %v", got)
	}
}
