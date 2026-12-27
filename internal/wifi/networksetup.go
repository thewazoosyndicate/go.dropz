package wifi

import (
	"net"
	"strings"
)

// What macOS tools print, kept apart from running them so it can be tested
// anywhere.

// parseWiFiDevice finds the WiFi interface in "-listallhardwareports" output.
func parseWiFiDevice(out string) string {
	isWiFi := false
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), ": ")
		switch key {
		case "Hardware Port":
			isWiFi = value == "Wi-Fi" || value == "AirPort"
		case "Device":
			if isWiFi {
				return value
			}
		}
	}
	return ""
}

// parsePowerOff reads "-getairportpower"; anything unclear is not off.
func parsePowerOff(out string) bool {
	return strings.HasSuffix(strings.TrimSpace(out), ": Off")
}

// joinFailure finds the failure in "-setairportnetwork" output: the command
// exits with 0 either way.
func joinFailure(out string) string {
	for line := range strings.Lines(out) {
		for _, sign := range []string{"Error", "Failed to join", "Could not", "not a Wi-Fi"} {
			if strings.Contains(line, sign) {
				return strings.TrimSpace(line)
			}
		}
	}
	return ""
}

// onCameraNetwork reports an address only a GoPro hands out. macOS no longer
// tells which network it is on without the location permission.
func onCameraNetwork(addrs []net.Addr) bool {
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok {
			if v4 := ip.IP.To4(); v4 != nil && v4[0] == 10 && v4[1] == 5 && v4[2] == 5 {
				return true
			}
		}
	}
	return false
}
