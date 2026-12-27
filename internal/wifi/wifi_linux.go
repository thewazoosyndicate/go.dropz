//go:build linux

package wifi

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// profilePrefix marks the NetworkManager profiles dropz owns.
const profilePrefix = "dropz-"

const (
	joinAttempts   = 10
	visibleTimeout = 15 * time.Second
)

// Connect connects to a GoPro WiFi network using NetworkManager (nmcli)
func (m *WiFiManager) Connect(ctx context.Context, ssid, password string) error {
	m.log.Debug("Connecting to WiFi network", "ssid", ssid)

	// Only a clear "disabled" counts: nmcli failing says nothing about the radio
	if out, err := exec.CommandContext(ctx, "nmcli", "-t", "radio", "wifi").Output(); err == nil &&
		strings.TrimSpace(string(out)) == "disabled" {
		return ErrRadioOff
	}

	connName := profilePrefix + ssid

	// Clean up any stale connection profiles for this SSID
	for _, name := range []string{ssid, connName} {
		_ = exec.CommandContext(ctx, "nmcli", "connection", "delete", "id", name).Run()
	}

	// Create a proper connection profile
	// wifi.powersave 2 = disabled. NetworkManager's default powersave
	// collapses GoPro AP throughput to under 1 MB/s on many NICs.
	// autoconnect no: a camera left awake must never win over the user's WiFi.
	addCmd := exec.CommandContext(ctx, "nmcli", "connection", "add",
		"type", "wifi",
		"con-name", connName,
		"autoconnect", "no",
		"ifname", "*",
		"ssid", ssid,
		"wifi-sec.key-mgmt", "wpa-psk",
		"wifi-sec.psk", password,
		"wifi.powersave", "2")

	if addOutput, addErr := addCmd.CombinedOutput(); addErr != nil {
		return fmt.Errorf("failed to create WiFi connection for %s: %w (nmcli: %s)",
			ssid, addErr, strings.TrimSpace(string(addOutput)))
	}

	var err error
	for attempt := 1; attempt <= joinAttempts; attempt++ {
		waitVisible(ctx, ssid)
		// Returns once the camera handed out an address
		var output []byte
		output, err = exec.CommandContext(ctx, "nmcli", "connection", "up", "id", connName).CombinedOutput()
		if err == nil {
			m.log.Debug("WiFi connection activated", "connection", connName)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = fmt.Errorf("%w (nmcli: %s)", err, strings.TrimSpace(string(output)))
		m.log.Debug("WiFi activation attempt failed", "ssid", ssid, "attempt", attempt, "max", joinAttempts, "err", err)
	}
	return fmt.Errorf("failed to join %s after %d attempts: %w", ssid, joinAttempts, err)
}

// waitVisible holds the join back until a scan found the network. Joining
// blind works too, but then takes 20s and more instead of 3.
func waitVisible(ctx context.Context, ssid string) {
	ctx, cancel := context.WithTimeout(ctx, visibleTimeout)
	defer cancel()
	for ctx.Err() == nil {
		// Refused while a scan runs, which is just as good
		_ = exec.CommandContext(ctx, "nmcli", "device", "wifi", "rescan").Run()
		for range 4 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			out, err := exec.CommandContext(ctx, "nmcli", "-t", "-e", "no", "-f", "SSID", "device", "wifi", "list", "--rescan", "no").Output()
			if err == nil && slices.Contains(strings.Split(string(out), "\n"), ssid) {
				return
			}
		}
	}
}

// Disconnect leaves the camera's network and forgets its profile.
func (m *WiFiManager) Disconnect() error {
	return ReleaseCameraNetworks(context.Background())
}

// ReleaseCameraNetworks deletes every dropz-created profile, active or not;
// the user's own WiFi connections must survive a sync. Deleting an active
// profile also takes it down, and NetworkManager then rejoins the user's
// network. Bounded by its own timeout so a hung nmcli cannot stall teardown.
func ReleaseCameraNetworks(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// -e no: terse mode escapes colons, and an SSID may contain some
	output, err := exec.CommandContext(ctx, "nmcli", "-t", "-e", "no", "-f", "NAME,TYPE", "connection", "show").Output()
	if err != nil {
		return fmt.Errorf("failed to list connections: %w", err)
	}

	var errs []error
	for _, line := range strings.Split(string(output), "\n") {
		// CutSuffix, not Split, for the same colons
		name, isWiFi := strings.CutSuffix(line, ":802-11-wireless")
		if !isWiFi || !strings.HasPrefix(name, profilePrefix) {
			continue
		}
		if out, delErr := exec.CommandContext(ctx, "nmcli", "connection", "delete", "id", name).CombinedOutput(); delErr != nil {
			errs = append(errs, fmt.Errorf("failed to remove %s: %w (nmcli: %s)",
				name, delErr, strings.TrimSpace(string(out))))
		}
	}
	return errors.Join(errs...)
}
