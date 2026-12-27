package syncer

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestSnapToKeyframe(t *testing.T) {
	keys := []int64{0, 1001, 2002, 3003}
	cases := map[int64]int64{0: 0, 500: 0, 1001: 1001, 1500: 1001, 9999: 3003}
	for in, want := range cases {
		if got := snapToKeyframe(keys, in); got != want {
			t.Errorf("snap(%d) = %d, want %d", in, got, want)
		}
	}
	if got := snapToKeyframe(nil, 1234); got != 1234 {
		t.Errorf("no sync table: got %d, want the input", got)
	}
}

func TestTrimNameAvoidsCollisions(t *testing.T) {
	dir := t.TempDir()
	if got := trimName(dir, "GX010064.MP4", 11011, 45000); got != "GX010064_trim-0011-0045.MP4" {
		t.Errorf("name = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "GX010064_trim-0011-0045.MP4"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := trimName(dir, "GX010064.MP4", 11011, 45000); got != "GX010064_trim-0011-0045-2.MP4" {
		t.Errorf("second name = %q", got)
	}
	if got := msArg(11011); got != "11.011" {
		t.Errorf("msArg = %q", got)
	}
}

func TestTrimKeepsTheTimeOfItsSource(t *testing.T) {
	ff := ffmpegPath()
	if ff == "" {
		t.Skip("no ffmpeg")
	}
	src := filepath.Join(t.TempDir(), "GX010001.MP4")
	if out, err := exec.Command(ff, "-v", "error", "-f", "lavfi", "-i", "testsrc=d=4:s=160x120:r=10",
		"-c:v", "mpeg4", "-g", "10", src).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot make a clip: %v %s", err, out)
	}
	filmed := time.Date(2026, 3, 1, 12, 19, 14, 0, time.Local)
	if err := os.Chtimes(src, filmed, filmed); err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{ctx: context.Background(), log: slog.New(slog.DiscardHandler)}
	res, err := c.TrimVideo(src, 1000, 3000)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(res.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(filmed) {
		t.Errorf("trimmed clip dated %v, filmed %v", fi.ModTime(), filmed)
	}
}
