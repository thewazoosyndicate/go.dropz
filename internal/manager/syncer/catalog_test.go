package syncer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dropz/dropz/internal/wifi"
)

// Duplicated camera names resolve local state under their prefixed local
// name; a bare-name lookup would mark both copies downloaded at once.
func TestReadCatalogDuplicateNames(t *testing.T) {
	folder := t.TempDir()
	now := time.Now()
	files := []wifi.MediaFile{
		{Name: "GX010002.MP4", CameraPath: "101GOPRO/GX010002.MP4", Size: 1, CreatedAt: now},
		{Name: "GX010002.MP4", CameraPath: "102GOPRO/GX010002.MP4", Size: 2, CreatedAt: now},
		{Name: "GX010003.MP4", CameraPath: "101GOPRO/GX010003.MP4", Size: 3, CreatedAt: now},
	}
	if err := WriteCatalog(folder, files); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "102GOPRO_GX010002.MP4"), []byte("xx"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "GX010003.MP4"), []byte("xxx"), 0644); err != nil {
		t.Fatal(err)
	}

	items, _, err := ReadCatalog(folder)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3", len(items))
	}
	downloaded := map[string]bool{}
	for _, item := range items {
		downloaded[item.CameraPath] = item.Downloaded
	}
	if downloaded["101GOPRO/GX010002.MP4"] {
		t.Error("101GOPRO copy must not count as downloaded")
	}
	if !downloaded["102GOPRO/GX010002.MP4"] {
		t.Error("102GOPRO copy is on disk under its local name")
	}
	if !downloaded["101GOPRO/GX010003.MP4"] {
		t.Error("unique name keeps its bare local name")
	}
}

// After a card format the camera restarts its numbering; the clip already in
// the library is another one.
func TestReadCatalogReusedNameIsNotDownloaded(t *testing.T) {
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "GX010001.MP4"), []byte("old clip"), 0644); err != nil {
		t.Fatal(err)
	}
	file := wifi.MediaFile{Name: "GX010001.MP4", CameraPath: "100GOPRO/GX010001.MP4", Size: 3, CreatedAt: time.Now()}
	if err := WriteCatalog(folder, []wifi.MediaFile{file}); err != nil {
		t.Fatal(err)
	}
	items, _, err := ReadCatalog(folder)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %v, %v", items, err)
	}
	if items[0].Downloaded {
		t.Error("the old clip passes for the new one")
	}
}

func TestDropStaleDerived(t *testing.T) {
	folder := t.TempDir()
	now := time.Now()
	files := []wifi.MediaFile{
		{Name: "GX010001.MP4", CameraPath: "100GOPRO/GX010001.MP4", CreatedAt: now},
		{Name: "GX010002.MP4", CameraPath: "100GOPRO/GX010002.MP4", CreatedAt: now},
	}
	names := map[string]string{files[0].CameraPath: files[0].Name, files[1].CameraPath: files[1].Name}
	if err := os.MkdirAll(filepath.Join(folder, thumbnailDirName), 0755); err != nil {
		t.Fatal(err)
	}
	stale, fresh := ThumbnailPath(folder, files[0].Name), ThumbnailPath(folder, files[1].Name)
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("jpg"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	old := now.AddDate(0, -1, 0)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	dropStaleDerived(folder, files, names)
	if fileExists(stale) || !fileExists(fresh) {
		t.Errorf("stale kept=%v fresh kept=%v", fileExists(stale), fileExists(fresh))
	}
}
