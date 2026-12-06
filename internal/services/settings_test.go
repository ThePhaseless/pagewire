package services

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ThePhaseless/pagewire/internal/device"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadDefaults(t *testing.T) {
	s, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{
		DataDir: "/data", ScanDir: "/run/service", RunDir: "/run/pagewire", MDNS: true, USBRestart: true,
		Ports: device.Ports{IPP: 8001, IPPUSBMin: 60000, IPPUSBMax: 60009, ESCL: 8090},
	}
	if s != want {
		t.Errorf("got %+v, want %+v", s, want)
	}
}

func TestLoadValues(t *testing.T) {
	s, err := Load(env(map[string]string{
		"PAGEWIRE_DATA_DIR": "/d", "PAGEWIRE_INTERFACE": "eth0.5", "PAGEWIRE_ADVERTISE_ADDRESS": "192.0.2.4",
		"PAGEWIRE_REACH_ADDRESS": "2001:db8::1", "PAGEWIRE_USB_RESTART": "off", "PAGEWIRE_MDNS": "off",
		"PAGEWIRE_IPP_PORT": "18001", "PAGEWIRE_IPPUSB_PORTS": "18600-18609", "PAGEWIRE_ESCL_PORT": "18090",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{
		DataDir: "/d", ScanDir: "/run/service", RunDir: "/run/pagewire", Interface: "eth0.5",
		AdvertiseAddress: "192.0.2.4", ReachAddress: "2001:db8::1",
		Ports: device.Ports{IPP: 18001, IPPUSBMin: 18600, IPPUSBMax: 18609, ESCL: 18090},
	}
	if s != want {
		t.Errorf("got %+v, want %+v", s, want)
	}
}

func TestLoadRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ k, v, msg string }{
		"restart":        {"PAGEWIRE_USB_RESTART", "yes", "PAGEWIRE_USB_RESTART"},
		"mdns":           {"PAGEWIRE_MDNS", "1", "PAGEWIRE_MDNS"},
		"interface":      {"PAGEWIRE_INTERFACE", "eth0;rm", "PAGEWIRE_INTERFACE"},
		"long interface": {"PAGEWIRE_INTERFACE", "abcdefghijklmnop", "PAGEWIRE_INTERFACE"},
		"dns name":       {"PAGEWIRE_ADVERTISE_ADDRESS", "printer.lan", "DNS names"},
		"reach dns":      {"PAGEWIRE_REACH_ADDRESS", "host", "PAGEWIRE_REACH_ADDRESS"},
		"port zero":      {"PAGEWIRE_IPP_PORT", "0", "PAGEWIRE_IPP_PORT"},
		"port high":      {"PAGEWIRE_ESCL_PORT", "65536", "PAGEWIRE_ESCL_PORT"},
		"ipp end":        {"PAGEWIRE_IPP_PORT", "65533", "PAGEWIRE_IPP_PORT"},
		"range form":     {"PAGEWIRE_IPPUSB_PORTS", "60000", "PAGEWIRE_IPPUSB_PORTS"},
		"range reversed": {"PAGEWIRE_IPPUSB_PORTS", "60009-60000", "PAGEWIRE_IPPUSB_PORTS"},
		"range wide":     {"PAGEWIRE_IPPUSB_PORTS", "60000-60100", "PAGEWIRE_IPPUSB_PORTS"},
		"ipp overlap":    {"PAGEWIRE_IPP_PORT", "59998", "overlaps"},
		"escl in ipp":    {"PAGEWIRE_ESCL_PORT", "8003", "PAGEWIRE_ESCL_PORT"},
		"escl in ippusb": {"PAGEWIRE_ESCL_PORT", "60005", "PAGEWIRE_ESCL_PORT"},
	} {
		_, err := Load(env(map[string]string{tc.k: tc.v}))
		if err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: err %v, want one naming %q", name, err, tc.msg)
		}
	}
}

func TestAvahiConf(t *testing.T) {
	base := []byte("[server]\nuse-ipv4=yes\n\n[publish]\n")
	if got := (Settings{MDNS: true}).AvahiConf(base); string(got) != string(base) {
		t.Errorf("mDNS on, no interface: %q", got)
	}
	if got := (Settings{MDNS: false, Interface: "eth0"}).AvahiConf(base); string(got) != "[server]\nallow-interfaces=lo\nuse-ipv4=yes\n\n[publish]\n" {
		t.Errorf("mDNS off: %q", got)
	}
	if got := (Settings{MDNS: true, Interface: "eth0"}).AvahiConf(base); string(got) != "[server]\nallow-interfaces=eth0,lo\nuse-ipv4=yes\n\n[publish]\n" {
		t.Errorf("interface: %q", got)
	}
	if string(base) != "[server]\nuse-ipv4=yes\n\n[publish]\n" {
		t.Error("AvahiConf changed its input")
	}
}

func TestPrepare(t *testing.T) {
	root := t.TempDir()
	oldBase, oldState := avahiBase, stateDirs
	t.Cleanup(func() { avahiBase, stateDirs = oldBase, oldState })
	avahiBase = filepath.Join(root, "avahi-daemon.conf")
	stateDirs = []string{filepath.Join(root, "run", "state"), filepath.Join(root, "run", "dbus"), filepath.Join(root, "tmp", "state")}
	if err := os.WriteFile(avahiBase, []byte("[server]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := Settings{
		DataDir: filepath.Join(root, "data"), ScanDir: filepath.Join(root, "run", "service"), RunDir: filepath.Join(root, "run", "pagewire"),
	}
	// Left by an earlier run: wiped, except the state.
	for _, p := range []string{
		filepath.Join(s.ScanDir, "printer-app-ps", "env", "PORT"), filepath.Join(s.ScanDir, ".trash-airsane-1", "x"),
		filepath.Join(s.RunDir, "ipp-usb", "ipp-usb.conf"), filepath.Join(stateDirs[0], "apps", "keep"),
		filepath.Join(stateDirs[2], "keep"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range [][2]int{{0, 0}, {65532, 0}} {
		if err := Prepare(s, id[0], id[1]); err == nil || !strings.Contains(err.Error(), "SECURITY.md") {
			t.Fatalf("uid %d gid %d: %v", id[0], id[1], err)
		}
	}
	if err := Prepare(s, 65532, 65532); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(s.ScanDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "agent,avahi,dbus" {
		t.Errorf("scandir holds %v", names)
	}
	for _, n := range staticServices {
		if l, err := os.Readlink(filepath.Join(s.ScanDir, n, "run")); err != nil || l != "/etc/pagewire/s6/"+n+"/run" {
			t.Errorf("%s/run -> %q, %v", n, l, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(s.ScanDir, "dbus", "notification-fd")); err != nil || string(b) != "3\n" {
		t.Errorf("notification-fd %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(s.RunDir, "avahi-daemon.conf")); err != nil || string(b) != "[server]\nallow-interfaces=lo\n" {
		t.Errorf("avahi conf %q, %v", b, err)
	}
	for _, p := range []string{filepath.Join(s.RunDir, "ipp-usb"), filepath.Join(s.ScanDir, "printer-app-ps")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived prepare", p)
		}
	}
	for _, p := range []string{
		filepath.Join(stateDirs[0], "apps", "keep"), filepath.Join(stateDirs[2], "keep"), stateDirs[1],
		filepath.Join(s.DataDir, "drivers"), filepath.Join(s.DataDir, "blobs"), filepath.Join(s.DataDir, "state"),
	} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
