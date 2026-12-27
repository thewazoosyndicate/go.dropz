package wifi

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLRVCameraPath(t *testing.T) {
	cases := map[string]struct {
		want string
		ok   bool
	}{
		"100GOPRO/GX019795.MP4": {"100GOPRO/GL019795.LRV", true},
		"101GOPRO/GH010002.MP4": {"101GOPRO/GL010002.LRV", true},
		"100GOPRO/G0010001.JPG": {"", false},
		"100GOPRO/GL019795.LRV": {"", false},
	}
	for in, c := range cases {
		got, ok := LRVCameraPath(in)
		if got != c.want || ok != c.ok {
			t.Errorf("LRVCameraPath(%q) = %q,%v want %q,%v", in, got, ok, c.want, c.ok)
		}
	}
}

// HERO13 cards reuse names across GOPRO directories after folder rollover;
// duplicated names get the directory prefix, unique ones stay bare.
func TestLocalMediaNameDisambiguatesDuplicates(t *testing.T) {
	files := []MediaFile{
		{Name: "GX010002.MP4", CameraPath: "101GOPRO/GX010002.MP4"},
		{Name: "GX010002.MP4", CameraPath: "102GOPRO/GX010002.MP4"},
		{Name: "GX010003.MP4", CameraPath: "101GOPRO/GX010003.MP4"},
	}
	dupes := DuplicateNames(files)
	var got []string
	for _, f := range files {
		got = append(got, LocalMediaName(f.CameraPath, f.Name, dupes[f.Name]))
	}
	want := []string{"101GOPRO_GX010002.MP4", "102GOPRO_GX010002.MP4", "GX010003.MP4"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("local names = %v, want %v", got, want)
	}
}

func TestExpandGroupMembers(t *testing.T) {
	got := expandGroupMembers("G0010001.JPG", "1", "5", []string{"3"})
	want := []string{"G0010002.JPG", "G0010004.JPG", "G0010005.JPG"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}

	if got := expandGroupMembers("GOPR0001.JPG", "x", "5", nil); got != nil {
		t.Errorf("non-numeric first id must yield nil, got %v", got)
	}
	if got := expandGroupMembers("SHORT.JPG", "1", "5", nil); got != nil {
		t.Errorf("non-group name must yield nil, got %v", got)
	}
	if got := expandGroupMembers("G0010001.JPG", "5", "1", nil); got != nil {
		t.Errorf("inverted range must yield nil, got %v", got)
	}
}

func TestLRVCameraPathFor360(t *testing.T) {
	if got, ok := LRVCameraPath("100GOPRO/GS010013.360"); !ok || got != "100GOPRO/GS010013.LRV" {
		t.Errorf("got %q, %v", got, ok)
	}
}

func TestListMediaKeepsEveryType(t *testing.T) {
	m := testManager(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case MediaListURL:
			fmt.Fprint(w, `{"id":"1","media":[{"d":"100GOPRO","fs":[
				{"n":"GS010001.360","cre":"1798414409","mod":"1798414409","s":"900"},
				{"n":"GOPR0002.JPG","cre":"1798414409","mod":"1798414409","s":"50","raw":"1"},
				{"n":"GOPR0003.JPG","cre":"1798414409","mod":"1798414409","s":"50","raw":"1"},
				{"n":"GP010004.36P","cre":"1798414409","mod":"1798414409","s":"70"},
				{"n":"G0010005.JPG","cre":"1798414409","mod":"1798414409","g":"1","b":"5","l":"7","m":["6"],"t":"b","s":"2"}]}]}`)
		case "/videos/DCIM/100GOPRO/GOPR0002.GPR":
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(strings.Repeat("x", 123)))
		default:
			http.NotFound(w, r)
		}
	})
	files, err := m.ListMedia(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, fmt.Sprintf("%s:%d", f.CameraPath, f.Size))
	}
	want := []string{
		"100GOPRO/GS010001.360:900",
		"100GOPRO/GOPR0002.JPG:50", "100GOPRO/GOPR0002.GPR:123",
		"100GOPRO/GOPR0003.JPG:50",
		"100GOPRO/GP010004.36P:70",
		"100GOPRO/G0010005.JPG:0", "100GOPRO/G0010007.JPG:0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// A HERO11 lists a clip shot at 22:33:29 in Paris as 22:33:29 UTC.
func TestCameraTimeIsWallClock(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Skip(err)
	}
	local := time.Local
	time.Local = paris
	defer func() { time.Local = local }()

	got := cameraTime(1798410809)
	if want := time.Date(2026, 12, 27, 22, 33, 29, 0, paris); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if back := misreadTime(got); back.Unix() != 1798410809 {
		t.Errorf("misreadTime = %v", back)
	}

	// A burst file from before the fix is still the same file, and gets its time fixed
	path := filepath.Join(t.TempDir(), "G0010001.JPG")
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	f := MediaFile{Name: "G0010001.JPG", CreatedAt: got}
	if err := os.Chtimes(path, misreadTime(got), misreadTime(got)); err != nil {
		t.Fatal(err)
	}
	if !HasClip(path, f) {
		t.Error("old file not recognised, it would be downloaded twice")
	}
	fixStamp(path, f)
	if fi, _ := os.Stat(path); !fi.ModTime().Equal(got) {
		t.Errorf("time = %v, want %v", fi.ModTime(), got)
	}
}
