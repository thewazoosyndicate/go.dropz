//go:build linux

package wifi

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// profilePrefix marks the NetworkManager profiles dropz owns.
const profilePrefix = "dropz-"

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

	// Try to activate, retrying while the AP becomes visible
	var lastErr error
	for attempt := 1; attempt <= 10; attempt++ {
		// Trigger a WiFi rescan so nmcli can discover the new AP
		_ = exec.CommandContext(ctx, "nmcli", "device", "wifi", "rescan").Run()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}

		upCmd := exec.CommandContext(ctx, "nmcli", "connection", "up", "id", connName)
		if output, err := upCmd.CombinedOutput(); err != nil {
			lastErr = fmt.Errorf("%w (nmcli: %s)", err, strings.TrimSpace(string(output)))
			m.log.Debug("WiFi activation attempt failed", "ssid", ssid, "attempt", attempt, "max", 10, "err", lastErr)
		} else {
			m.log.Debug("WiFi connection activated", "connection", connName)
			lastErr = nil
			break
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}

	if lastErr != nil {
		return fmt.Errorf("failed to activate WiFi connection %s after 10 attempts: %w", connName, lastErr)
	}

	for i := 0; i < 10; i++ {
		if m.isConnectedTo(ssid) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return fmt.Errorf("timed out waiting for connection to %s", ssid)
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

// isConnectedTo checks if currently connected to the specified SSID
func (m *WiFiManager) isConnectedTo(ssid string) bool {
	cmd := exec.Command("nmcli", "-t", "-f", "NAME,DEVICE,STATE", "connection", "show", "--active")
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Transient during association; the caller polls this in a loop
		m.log.Debug("Failed to check active WiFi connections", "err", err, "output", strings.TrimSpace(string(output)))
		return false
	}

	altName := profilePrefix + ssid
	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		parts := strings.Split(line, ":")
		if len(parts) >= 3 && (parts[0] == ssid || parts[0] == altName) && parts[2] == "activated" {
			return true
		}
	}
	return false
}
