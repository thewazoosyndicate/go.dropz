package wifi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Shared HTTP client for downloads: transport-level timeouts only. Bodies are
// bounded by stream's stall timeout, never by a total one.
var downloadTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 15 * time.Second,
}

var downloadClient = &http.Client{Transport: downloadTransport}

// GoPro HTTP API constants
const (
	GoProBaseURL = "http://10.5.5.9:8080"
	// Status endpoints
	StatusURL = "/gopro/camera/state"
	// Media endpoints
	MediaListURL = "/gopro/media/list"
	MediaInfoURL = "/gopro/media/info"
	ThumbnailURL = "/gopro/media/thumbnail"
	TurboURL     = "/gopro/media/turbo_transfer"
)

// WiFiManager handles WiFi operations for GoPro devices
type WiFiManager struct {
	log          *slog.Logger
	client       *http.Client
	baseURL      string
	stallTimeout time.Duration
	retryDelay   time.Duration
}

// NewWiFiManager creates a new WiFi manager
func NewWiFiManager(log *slog.Logger) *WiFiManager {
	return &WiFiManager{
		log:          log.With("component", "wifi"),
		client:       downloadClient,
		baseURL:      GoProBaseURL,
		stallTimeout: defaultStallTimeout,
		retryDelay:   defaultRetryDelay,
	}
}

// DuplicateNames returns the names appearing more than once.
// Cards can reuse a file name across GOPRO directories (seen on a HERO13
// after folder rollover), so a bare name does not identify a file.
func DuplicateNames(files []MediaFile) map[string]bool {
	seen := make(map[string]int, len(files))
	for _, f := range files {
		seen[f.Name]++
	}
	dupes := make(map[string]bool)
	for name, n := range seen {
		if n > 1 {
			dupes[name] = true
		}
	}
	return dupes
}

// LocalMediaName returns the on-disk file name for a camera file: the
// camera name, prefixed by its directory only when the name is duplicated
// on the card. dupe must come from the camera's FULL media list, so the
// local name stays stable across selection downloads and full syncs.
func LocalMediaName(cameraPath, name string, dupe bool) string {
	if !dupe {
		return name
	}
	if dir := filepath.Dir(cameraPath); dir != "." && dir != "/" {
		return strings.ReplaceAll(dir, string(filepath.Separator), "_") + "_" + name
	}
	return name
}

// PreviewsDirName is the per-camera cache of preview material: raw LRV
// sidecars fetched at sync time and the transcoded WebMs played in-app.
const PreviewsDirName = ".previews"

// LRVSidecarPath is where a clip's raw LRV lands next to its download;
// consumed (transcoded, then deleted) on first play.
func LRVSidecarPath(destDir, localName string) string {
	base := strings.TrimSuffix(localName, filepath.Ext(localName))
	return filepath.Join(destDir, PreviewsDirName, base+".lrv")
}

// LRVCameraPath returns the camera path of a video's low-res proxy:
// GoPro stores GL<id>.LRV beside GX/GH<id>.MP4. false when the file has
// no proxy (photos, other formats).
func LRVCameraPath(cameraPath string) (string, bool) {
	dir, name := filepath.Split(cameraPath)
	if !strings.HasSuffix(name, ".MP4") ||
		(!strings.HasPrefix(name, "GX") && !strings.HasPrefix(name, "GH")) {
		return "", false
	}
	return dir + "GL" + strings.TrimSuffix(name[2:], ".MP4") + ".LRV", true
}

// DownloadLRV fetches a video's LRV proxy to outPath (tmp + rename so
// readers never see partials). LRVs are ~5% of the clip; no resume.
func (m *WiFiManager) DownloadLRV(ctx context.Context, cameraPath, outPath string) error {
	lrvPath, ok := LRVCameraPath(cameraPath)
	if !ok {
		return fmt.Errorf("no LRV proxy for %s", cameraPath)
	}
	tmp := outPath + partialSuffix
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = m.stream(ctx, m.baseURL+"/videos/DCIM/"+lrvPath, 0, f, nil)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, outPath)
}

// DownloadThumbnail fetches the camera-generated preview JPEG for one file
// and writes it to outPath (tmp + rename so readers never see partials).
func (m *WiFiManager) DownloadThumbnail(ctx context.Context, cameraPath, outPath string) error {
	data, err := m.get(ctx, 10*time.Second, ThumbnailURL+"?path="+cameraPath)
	if err != nil {
		return fmt.Errorf("thumbnail request: %w", err)
	}
	tmp := outPath + partialSuffix
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, outPath)
}

// SetTurboTransfer toggles Turbo Transfer, the faster WiFi offload mode.
// Spec: enable only during media offload, disable afterwards. Unsupported
// cameras answer 501; callers should treat failure as non-fatal.
func (m *WiFiManager) SetTurboTransfer(ctx context.Context, enable bool) error {
	p := "0"
	if enable {
		p = "1"
	}
	if _, err := m.get(ctx, 5*time.Second, TurboURL+"?p="+p); err != nil {
		return fmt.Errorf("turbo transfer request: %w", err)
	}
	return nil
}

// GoProMediaList represents the JSON response from the GoPro media list API
type GoProMediaList struct {
	ID    string `json:"id"`
	Media []struct {
		Directory string      `json:"d"`
		FS        []goProFile `json:"fs"`
	} `json:"media"`
}

// goProFile represents a file in the GoPro media list
type goProFile struct {
	// Basic fields
	Name       string      `json:"n"`
	CreatedAt  json.Number `json:"cre"`
	ModifiedAt json.Number `json:"mod"`
	Size       json.Number `json:"s"`

	// Optional fields
	RawFlag    json.Number `json:"raw,omitempty"`
	LastStatus json.Number `json:"ls,omitempty"`
	GLRVersion json.Number `json:"glrv,omitempty"`

	// Group file fields (for time lapse/burst photos)
	FirstID    string   `json:"b,omitempty"`
	LastID     string   `json:"l,omitempty"`
	GroupID    string   `json:"g,omitempty"`
	MissingIDs []string `json:"m,omitempty"`
	FileType   string   `json:"t,omitempty"`
}

// MediaFile represents a media file on the GoPro
type MediaFile struct {
	Name       string
	URL        string
	CameraPath string // <dir>/<name>, the camera API's path parameter
	CreatedAt  time.Time
	Size       int64
}

// GetCameraStatus retrieves the camera status via HTTP API
func (m *WiFiManager) GetCameraStatus(ctx context.Context) (map[string]interface{}, error) {
	data, err := m.get(ctx, 5*time.Second, StatusURL)
	if err != nil {
		return nil, fmt.Errorf("camera status request: %w", err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("failed to decode camera status: %w", err)
	}
	return result, nil
}

// get fetches one small API response whole.
func (m *WiFiManager) get(ctx context.Context, timeout time.Duration, pathAndQuery string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+pathAndQuery, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError{resp.StatusCode}
	}
	return io.ReadAll(resp.Body)
}

// ListMedia returns every media file on the card.
func (m *WiFiManager) ListMedia(ctx context.Context) ([]MediaFile, error) {
	data, err := m.get(ctx, 10*time.Second, MediaListURL)
	if err != nil {
		return nil, fmt.Errorf("media list request: %w", err)
	}
	var mediaList GoProMediaList
	if err := json.Unmarshal(data, &mediaList); err != nil {
		return nil, fmt.Errorf("failed to decode media list: %w", err)
	}

	// Convert to our internal format
	result := make([]MediaFile, 0)
	for _, media := range mediaList.Media {
		for _, file := range media.FS {
			// Skip directories or special files
			if !strings.HasSuffix(strings.ToLower(file.Name), ".mp4") &&
				!strings.HasSuffix(strings.ToLower(file.Name), ".jpg") {
				continue
			}

			// Parse the creation time
			createdInt, err := file.CreatedAt.Int64()
			if err != nil {
				// Per-item, skipped and continued
				m.log.Warn("Failed to parse createdAt value", "file", file.Name, "value", file.CreatedAt, "err", err)
				continue
			}
			createdAtTime := time.Unix(createdInt, 0)

			// For grouped items (burst, time lapse) "s" is the member count,
			// not bytes (spec media list schema); per-member sizes are unknown.
			isGroup := file.GroupID != ""
			var sizeInt int64
			if !isGroup {
				sizeInt, err = file.Size.Int64()
				if err != nil {
					m.log.Warn("Failed to parse size value", "file", file.Name, "value", file.Size, "err", err)
					continue
				}
			}

			// Build the download URL - using directory from media and filename
			mediaURL := fmt.Sprintf("%s/videos/DCIM/%s/%s", m.baseURL, media.Directory, file.Name)

			result = append(result, MediaFile{
				Name:       file.Name,
				URL:        mediaURL,
				CameraPath: fmt.Sprintf("%s/%s", media.Directory, file.Name),
				CreatedAt:  createdAtTime,
				Size:       sizeInt,
			})

			// A grouped entry only lists its first member; the siblings must
			// be extrapolated from b..l skipping m (spec media list schema).
			if isGroup {
				for _, member := range expandGroupMembers(file.Name, file.FirstID, file.LastID, file.MissingIDs) {
					result = append(result, MediaFile{
						Name:       member,
						URL:        fmt.Sprintf("%s/videos/DCIM/%s/%s", m.baseURL, media.Directory, member),
						CameraPath: fmt.Sprintf("%s/%s", media.Directory, member),
						CreatedAt:  createdAtTime,
						Size:       0,
					})
				}
			}
		}
	}

	return result, nil
}

// expandGroupMembers returns the sibling filenames of a grouped media item.
// Names follow GXXXYYYY.EXT: chars 1-3 are the group id, chars 4-7 the member
// id. The listed item is skipped; missing ids (deleted members) are skipped.
func expandGroupMembers(name, firstID, lastID string, missingIDs []string) []string {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if len(base) != 8 || (base[0] != 'G' && base[0] != 'g') {
		return nil
	}
	first, err1 := strconv.Atoi(firstID)
	last, err2 := strconv.Atoi(lastID)
	if err1 != nil || err2 != nil || last < first || last-first > 9999 {
		return nil
	}
	missing := make(map[int]bool, len(missingIDs))
	for _, id := range missingIDs {
		if v, err := strconv.Atoi(id); err == nil {
			missing[v] = true
		}
	}
	var members []string
	for id := first; id <= last; id++ {
		if missing[id] {
			continue
		}
		member := fmt.Sprintf("%s%04d%s", base[:4], id, ext)
		if member == name {
			continue
		}
		members = append(members, member)
	}
	return members
}
