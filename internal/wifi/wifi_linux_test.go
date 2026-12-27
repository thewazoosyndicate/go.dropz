//go:build linux

package wifi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeNmcli puts a stub nmcli first in PATH and returns its call log.
func fakeNmcli(t *testing.T, script string) (calls func() string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	body := "#!/bin/sh\necho \"$*\" >> " + logPath + "\n" + script
	if err := os.WriteFile(filepath.Join(dir, "nmcli"), []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() string {
		b, _ := os.ReadFile(logPath)
		return string(b)
	}
}

func TestReleaseCameraNetworksOnlyTouchesOwnProfiles(t *testing.T) {
	calls := fakeNmcli(t, `case "$*" in *"connection show"*)
printf '%s\n' "Home WiFi:802-11-wireless" "dropz-GP:1234:802-11-wireless" "dropz-bridge:bridge"
esac
`)
	if err := ReleaseCameraNetworks(context.Background()); err != nil {
		t.Fatal(err)
	}
	var deletes []string
	for _, line := range strings.Split(calls(), "\n") {
		if strings.Contains(line, "delete") {
			deletes = append(deletes, line)
		}
	}
	if len(deletes) != 1 || deletes[0] != "connection delete id dropz-GP:1234" {
		t.Errorf("deletes = %q, want only the camera profile", deletes)
	}
}
