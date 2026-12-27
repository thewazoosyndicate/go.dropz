package wifi

import (
	"net"
	"testing"
)

func TestParseWiFiDevice(t *testing.T) {
	out := "\nHardware Port: Ethernet\nDevice: en0\nEthernet Address: 00:00\n\nHardware Port: Wi-Fi\nDevice: en1\nEthernet Address: 00:01\n"
	if got := parseWiFiDevice(out); got != "en1" {
		t.Errorf("got %q, want en1", got)
	}
	if got := parseWiFiDevice("Hardware Port: Ethernet\nDevice: en0\n"); got != "" {
		t.Errorf("got %q without WiFi", got)
	}
}

func TestParsePowerOff(t *testing.T) {
	for out, want := range map[string]bool{
		"Wi-Fi Power (en0): Off\n": true,
		"Wi-Fi Power (en0): On\n":  false,
		"":                         false,
	} {
		if got := parsePowerOff(out); got != want {
			t.Errorf("%q: got %v", out, got)
		}
	}
}

func TestJoinFailure(t *testing.T) {
	for _, out := range []string{
		"Could not find network GP24500456.",
		"Failed to join network GP24500456.\nError: -3900  The operation couldn't be completed.",
	} {
		if joinFailure(out) == "" {
			t.Errorf("%q taken for success", out)
		}
	}
	if got := joinFailure(""); got != "" {
		t.Errorf("silence means joined, got %q", got)
	}
}

func TestOnCameraNetwork(t *testing.T) {
	addr := func(s string) []net.Addr {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
		return []net.Addr{n}
	}
	if !onCameraNetwork(addr("10.5.5.110/24")) {
		t.Error("camera address not recognised")
	}
	if onCameraNetwork(addr("192.168.1.10/24")) || onCameraNetwork(addr("fe80::1/64")) {
		t.Error("home address taken for a camera's")
	}
}
