package syncer

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/wifi"
)

// The media catalog lives next to the downloads, so the Electron renderer
// loads thumbnails straight from disk. Dotted names keep the library
// folder scan from picking them up as media.
const (
	catalogFileName  = ".catalog.json"
	thumbnailDirName = ".thumbnails"
	previewDirName   = wifi.PreviewsDirName
)

type catalogEntry struct {
	Name       string    `json:"name"`
	CameraPath string    `json:"camera_path"`
	SizeBytes  int64     `json:"size_bytes"`
	CreatedAt  time.Time `json:"created_at"`
}

// catalogVersion grows when ListMedia learns to list more: a catalog from
// before cannot prove that everything on the card was downloaded.
const catalogVersion = 2

type catalogFile struct {
	Version   int            `json:"version"`
	UpdatedAt time.Time      `json:"updated_at"`
	Files     []catalogEntry `json:"files"`
}

// ThumbnailPath returns where a file's preview is stored locally.
func ThumbnailPath(cameraFolder, name string) string {
	return filepath.Join(cameraFolder, thumbnailDirName, name+".jpg")
}

// PreviewPath returns where a video's transcoded preview lives: a 480p
// VP9 WebM the in-app player can always decode.
func PreviewPath(cameraFolder, localName string) string {
	base := strings.TrimSuffix(localName, filepath.Ext(localName))
	return filepath.Join(cameraFolder, previewDirName, base+".webm")
}

// rawLRVPath is the raw LRV next to the preview: written by the preview
// session or the sync's sidecar fetch, consumed by the transcode.
func rawLRVPath(cameraFolder, localName string) string {
	return wifi.LRVSidecarPath(cameraFolder, localName)
}

// WriteCatalog persists the camera's media list (tmp + rename).
func WriteCatalog(cameraFolder string, files []wifi.MediaFile) error {
	if err := os.MkdirAll(cameraFolder, 0755); err != nil {
		return err
	}
	cat := catalogFile{Version: catalogVersion, UpdatedAt: time.Now(), Files: make([]catalogEntry, 0, len(files))}
	for _, f := range files {
		cat.Files = append(cat.Files, catalogEntry{
			Name:       f.Name,
			CameraPath: f.CameraPath,
			SizeBytes:  f.Size,
			CreatedAt:  f.CreatedAt,
		})
	}
	data, err := json.MarshalIndent(cat, "", " ")
	if err != nil {
		return err
	}
	path := filepath.Join(cameraFolder, catalogFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// catalogComplete reports a catalog written by a version that lists as much as
// this one.
func catalogComplete(cameraFolder string) bool {
	data, err := os.ReadFile(filepath.Join(cameraFolder, catalogFileName))
	var cat catalogFile
	return err == nil && json.Unmarshal(data, &cat) == nil && cat.Version >= catalogVersion
}

// readMediaList loads the cached card listing; empty when never synced.
func readMediaList(cameraFolder string) ([]wifi.MediaFile, time.Time, error) {
	data, err := os.ReadFile(filepath.Join(cameraFolder, catalogFileName))
	if os.IsNotExist(err) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	var cat catalogFile
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, time.Time{}, err
	}
	files := make([]wifi.MediaFile, 0, len(cat.Files))
	for _, f := range cat.Files {
		files = append(files, wifi.MediaFile{Name: f.Name, CameraPath: f.CameraPath, Size: f.SizeBytes, CreatedAt: f.CreatedAt})
	}
	return files, cat.UpdatedAt, nil
}

// ReadCatalog loads the cached catalog and resolves each entry's local
// state: thumbnail present, file already downloaded.
func ReadCatalog(cameraFolder string) ([]model.CameraMediaItem, time.Time, error) {
	files, updatedAt, err := readMediaList(cameraFolder)
	if err != nil {
		return nil, time.Time{}, err
	}
	names := wifi.LocalNames(cameraFolder, files)
	items := make([]model.CameraMediaItem, 0, len(files))
	for _, f := range files {
		item := model.CameraMediaItem{
			Name:       f.Name,
			CameraPath: f.CameraPath,
			SizeBytes:  f.Size,
			CreatedAt:  f.CreatedAt,
		}
		local := names[f.CameraPath]
		if thumb := ThumbnailPath(cameraFolder, local); fileExists(thumb) {
			item.ThumbnailPath = thumb
		}
		if preview := PreviewPath(cameraFolder, local); fileExists(preview) {
			item.PreviewPath = preview
		}
		if localPath := filepath.Join(cameraFolder, local); wifi.HasClip(localPath, f) {
			item.Downloaded = true
			item.LocalPath = localPath
		}
		items = append(items, item)
	}
	return items, updatedAt, nil
}

// dropStaleDerived removes cached thumbnails and previews older than the clip
// now using their name: the user deleted the local clip, then the camera
// reused the name.
func dropStaleDerived(cameraFolder string, files []wifi.MediaFile, names map[string]string) {
	// Camera and host clocks can disagree by any time zone offset
	const clockSkew = 14 * time.Hour
	for _, f := range files {
		local := names[f.CameraPath]
		for _, path := range []string{
			ThumbnailPath(cameraFolder, local), PreviewPath(cameraFolder, local), rawLRVPath(cameraFolder, local),
		} {
			if fi, err := os.Stat(path); err == nil && fi.ModTime().Before(f.CreatedAt.Add(-clockSkew)) {
				_ = os.Remove(path)
			}
		}
	}
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Size() > 0
}

// refreshThumbnails fetches previews the local cache is missing.
// Best effort per file, a camera mid-capture can refuse some; but a run of
// failures means a dead link, and a full card of timeouts would take hours.
func refreshThumbnails(ctx context.Context, wm wifiClient, cameraFolder string, files []wifi.MediaFile, names map[string]string, log *slog.Logger) {
	thumbDir := filepath.Join(cameraFolder, thumbnailDirName)
	if err := os.MkdirAll(thumbDir, 0755); err != nil {
		log.Warn("Cannot create thumbnail dir", "dir", thumbDir, "err", err)
		return
	}
	fetched, failed, inARow := 0, 0, 0
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		if inARow == 5 {
			break
		}
		out := ThumbnailPath(cameraFolder, names[f.CameraPath])
		if fileExists(out) {
			continue
		}
		// The camera makes none for a RAW file, but its JPG shows the same
		source := f.CameraPath
		if stem, isRaw := strings.CutSuffix(source, ".GPR"); isRaw {
			source = stem + ".JPG"
		}
		if err := wm.DownloadThumbnail(ctx, source, out); err != nil {
			failed++
			inARow++
			continue
		}
		fetched++
		inARow = 0
	}
	if fetched > 0 || failed > 0 {
		log.Info("Thumbnails refreshed", "fetched", fetched, "failed", failed)
	}
}
