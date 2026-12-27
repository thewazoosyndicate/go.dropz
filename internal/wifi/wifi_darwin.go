//go:build darwin

package wifi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	joinAttempts   = 5
	addressTimeout = 15 * time.Second
	leaveTimeout   = 25 * time.Second
)

// joined is the camera network this process joined last, or tried to.
var joined struct {
	sync.Mutex
	ssid string
}

var helperMissingOnce sync.Once

func run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("%s: %w (%s)", filepath.Base(name), err, text)
	}
	return text, nil
}

func wifiDevice(ctx context.Context) (string, error) {
	out, err := run(ctx, "", "networksetup", "-listallhardwareports")
	if err != nil {
		return "", err
	}
	if device := parseWiFiDevice(out); device != "" {
		return device, nil
	}
	return "", errors.New("this computer has no WiFi")
}

// joinHelper is scripts/wifi_join.swift, built next to the backend.
func joinHelper() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	path := filepath.Join(filepath.Dir(exe), "wifi_join")
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// Connect joins a camera's network and returns once the camera handed out an
// address: neither CoreWLAN nor networksetup can be trusted to say so.
func (m *WiFiManager) Connect(ctx context.Context, ssid, password string) error {
	m.log.Debug("Connecting to WiFi network", "ssid", ssid)
	device, err := wifiDevice(ctx)
	if err != nil {
		return err
	}
	// Failing to ask says nothing about the radio
	if out, err := run(ctx, "", "networksetup", "-getairportpower", device); err == nil && parsePowerOff(out) {
		return ErrRadioOff
	}
	// The address could not tell another camera's network from this one's
	if hasCameraAddress(device) {
		m.leave(ctx, device)
	}

	// Before joining: Disconnect has to undo a join cut short, too
	joined.Lock()
	joined.ssid = ssid
	joined.Unlock()
	for attempt := 1; attempt <= joinAttempts; attempt++ {
		if attempt > 1 {
			if err := pause(ctx, 2*time.Second); err != nil {
				return err
			}
		}
		if err = m.join(ctx, device, ssid, password); err == nil {
			if err = waitAddress(ctx, device, true, addressTimeout); err == nil {
				return nil
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.log.Debug("WiFi join attempt failed", "ssid", ssid, "attempt", attempt, "max", joinAttempts, "err", err)
	}
	return fmt.Errorf("failed to join %s after %d attempts: %w", ssid, joinAttempts, err)
}

func (m *WiFiManager) join(ctx context.Context, device, ssid, password string) error {
	if helper := joinHelper(); helper != "" {
		_, err := run(ctx, ssid+"\n"+password+"\n", helper, "join", device)
		if err == nil || ctx.Err() != nil {
			return err
		}
		m.log.Debug("CoreWLAN join failed, trying networksetup", "err", err)
	} else {
		helperMissingOnce.Do(func() { m.log.Warn("CoreWLAN helper not found, joins are less reliable") })
	}
	out, err := run(ctx, "", "networksetup", "-setairportnetwork", device, ssid, password)
	if err != nil {
		// Without the arguments: they hold the password
		return errors.New("networksetup could not run")
	}
	if failure := joinFailure(out); failure != "" {
		return errors.New(failure)
	}
	return nil
}

func hasCameraAddress(device string) bool {
	iface, err := net.InterfaceByName(device)
	if err != nil {
		return false
	}
	addrs, err := iface.Addrs()
	return err == nil && onCameraNetwork(addrs)
}

func waitAddress(ctx context.Context, device string, onCamera bool, timeout time.Duration) error {
	for deadline := time.Now().Add(timeout); hasCameraAddress(device) != onCamera; {
		if time.Now().After(deadline) {
			if onCamera {
				return errors.New("joined, but the camera gave no address")
			}
			return errors.New("still on the camera's network")
		}
		if err := pause(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Disconnect leaves the camera's network, and only that: the user may have
// moved to another one meanwhile.
func (m *WiFiManager) Disconnect() error {
	ctx, cancel := context.WithTimeout(context.Background(), leaveTimeout)
	defer cancel()
	device, err := wifiDevice(ctx)
	if err != nil {
		return err
	}

	joined.Lock()
	ssid := joined.ssid
	joined.ssid = ""
	joined.Unlock()
	if ssid != "" {
		// Or macOS comes back to it by itself. May need an administrator.
		if _, err := run(ctx, "", "networksetup", "-removepreferredwirelessnetwork", device, ssid); err != nil {
			m.log.Debug("Camera network stays in the known networks", "ssid", ssid, "err", err)
		}
	}
	if ssid != "" && !hasCameraAddress(device) {
		// A join cut short may still be going through
		_ = waitAddress(ctx, device, true, 3*time.Second)
	}
	if !hasCameraAddress(device) {
		return nil
	}
	m.leave(ctx, device)
	return waitAddress(ctx, device, false, 5*time.Second)
}

// leave turns WiFi off and on, which makes macOS look for the user's network;
// disassociating alone leaves the computer without any.
func (m *WiFiManager) leave(ctx context.Context, device string) {
	_, offErr := run(ctx, "", "networksetup", "-setairportpower", device, "off")
	_ = pause(ctx, time.Second)
	// Whatever happened: the user must not be left with WiFi off
	onCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := run(onCtx, "", "networksetup", "-setairportpower", device, "on"); err != nil {
		m.log.Warn("WiFi could not be turned back on", "err", err)
	}
	if offErr == nil {
		_ = pause(ctx, 3*time.Second)
	}
	if hasCameraAddress(device) {
		if helper := joinHelper(); helper != "" {
			if _, err := run(ctx, "", helper, "leave", device); err != nil {
				m.log.Debug("CoreWLAN could not leave the network", "err", err)
			}
		}
	}
}

// ReleaseCameraNetworks is a no-op on macOS: a join leaves no mark telling a
// camera network from the user's own, so dropping one here would be a guess.
func ReleaseCameraNetworks(context.Context) error { return nil }
