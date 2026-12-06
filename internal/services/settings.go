// Package services is the device container's runtime: it reads the device
// settings, prepares the s6 scandir, plans the s6 services a spec needs and
// keeps them in step with it, draining each restart first.
package services

import (
	"bytes"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ThePhaseless/pagewire/internal/device"
)

// Settings are the device container's environment (C2), shared by
// `agent prepare` and `agent run`.
type Settings struct {
	DataDir, ScanDir, RunDir                  string
	Interface, AdvertiseAddress, ReachAddress string
	MDNS, USBRestart                          bool
	Ports                                     device.Ports
}

// Fixed paths of the device image.
const (
	DefaultScanDir = "/run/service"
	DefaultRunDir  = "/run/pagewire"
	DefaultDataDir = "/data"
	staticS6Dir    = "/etc/pagewire/s6" // <name>/run of the static services
)

// Default ports (C2). The PAPPL families take DefaultIPPPort onwards in
// catalog order (catalog_test.go pins 8001..8005).
const (
	DefaultIPPPort  = 8001
	DefaultESCLPort = 8090
	papplPorts      = 5
)

// staticServices are the services prepare writes; the worker never touches them.
var staticServices = []string{"dbus", "avahi", "agent"}

var ifaceRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,15}$`)

// Load reads the settings from getenv (C2) and validates them; an error names
// the variable.
func Load(getenv func(string) string) (Settings, error) {
	s := Settings{
		DataDir: getenv("PAGEWIRE_DATA_DIR"), ScanDir: DefaultScanDir, RunDir: DefaultRunDir,
		Interface: getenv("PAGEWIRE_INTERFACE"),
		Ports:     device.Ports{IPP: DefaultIPPPort, IPPUSBMin: device.IPPUSBMinPort, IPPUSBMax: device.IPPUSBMaxPort, ESCL: DefaultESCLPort},
	}
	if s.DataDir == "" {
		s.DataDir = DefaultDataDir
	}
	var err error
	if s.USBRestart, err = onOff(getenv, "PAGEWIRE_USB_RESTART"); err != nil {
		return Settings{}, err
	}
	if s.MDNS, err = onOff(getenv, "PAGEWIRE_MDNS"); err != nil {
		return Settings{}, err
	}
	if s.Interface != "" && !ifaceRe.MatchString(s.Interface) {
		return Settings{}, fmt.Errorf("PAGEWIRE_INTERFACE %q: want 1-15 of A-Z a-z 0-9 _ . : -", s.Interface)
	}
	if s.AdvertiseAddress, err = ipLiteral(getenv, "PAGEWIRE_ADVERTISE_ADDRESS"); err != nil {
		return Settings{}, err
	}
	if s.ReachAddress, err = ipLiteral(getenv, "PAGEWIRE_REACH_ADDRESS"); err != nil {
		return Settings{}, err
	}
	if v := getenv("PAGEWIRE_IPP_PORT"); v != "" {
		if s.Ports.IPP, err = port("PAGEWIRE_IPP_PORT", v); err != nil {
			return Settings{}, err
		}
		if s.Ports.IPP+papplPorts-1 > 65535 {
			return Settings{}, fmt.Errorf("PAGEWIRE_IPP_PORT %d: the %d printer-application ports end above 65535", s.Ports.IPP, papplPorts)
		}
	}
	if v := getenv("PAGEWIRE_IPPUSB_PORTS"); v != "" {
		lo, hi, ok := strings.Cut(v, "-")
		if !ok {
			return Settings{}, fmt.Errorf("PAGEWIRE_IPPUSB_PORTS %q: want <min>-<max>", v)
		}
		if s.Ports.IPPUSBMin, err = port("PAGEWIRE_IPPUSB_PORTS", lo); err != nil {
			return Settings{}, err
		}
		if s.Ports.IPPUSBMax, err = port("PAGEWIRE_IPPUSB_PORTS", hi); err != nil {
			return Settings{}, err
		}
		if n := s.Ports.IPPUSBMax - s.Ports.IPPUSBMin + 1; n < 1 || n > 100 {
			return Settings{}, fmt.Errorf("PAGEWIRE_IPPUSB_PORTS %q: want a range of 1 to 100 ports", v)
		}
	}
	if v := getenv("PAGEWIRE_ESCL_PORT"); v != "" {
		if s.Ports.ESCL, err = port("PAGEWIRE_ESCL_PORT", v); err != nil {
			return Settings{}, err
		}
	}
	p := s.Ports
	switch {
	case overlap(p.IPP, p.IPP+papplPorts-1, p.IPPUSBMin, p.IPPUSBMax):
		return Settings{}, fmt.Errorf("PAGEWIRE_IPP_PORT %d-%d overlaps PAGEWIRE_IPPUSB_PORTS %d-%d", p.IPP, p.IPP+papplPorts-1, p.IPPUSBMin, p.IPPUSBMax)
	case overlap(p.IPP, p.IPP+papplPorts-1, p.ESCL, p.ESCL):
		return Settings{}, fmt.Errorf("PAGEWIRE_ESCL_PORT %d is inside PAGEWIRE_IPP_PORT %d-%d", p.ESCL, p.IPP, p.IPP+papplPorts-1)
	case overlap(p.IPPUSBMin, p.IPPUSBMax, p.ESCL, p.ESCL):
		return Settings{}, fmt.Errorf("PAGEWIRE_ESCL_PORT %d is inside PAGEWIRE_IPPUSB_PORTS %d-%d", p.ESCL, p.IPPUSBMin, p.IPPUSBMax)
	}
	return s, nil
}

func onOff(getenv func(string) string, name string) (bool, error) {
	switch v := getenv(name); v {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s %q: want on or off", name, v)
	}
}

func ipLiteral(getenv func(string) string, name string) (string, error) {
	v := getenv(name)
	if v == "" {
		return "", nil
	}
	a, err := netip.ParseAddr(v)
	if err != nil {
		// E11: PAPPL refuses requests whose Host: is not an IP literal (400).
		return "", fmt.Errorf("%s %q: want an IP literal; DNS names are refused because the printer applications answer 400 to a Host: that is not an IP address", name, v)
	}
	return a.String(), nil
}

func port(name, v string) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("%s %q: want a port in 1-65535", name, v)
	}
	return n, nil
}

func overlap(a1, a2, b1, b2 int) bool { return a1 <= b2 && b1 <= a2 }

// ports is s.Ports with zero fields set to the defaults.
func (s Settings) ports() device.Ports {
	p := s.Ports
	if p.IPP == 0 {
		p.IPP = DefaultIPPPort
	}
	if p.IPPUSBMin == 0 {
		p.IPPUSBMin = device.IPPUSBMinPort
	}
	if p.IPPUSBMax == 0 {
		p.IPPUSBMax = device.IPPUSBMaxPort
	}
	if p.ESCL == 0 {
		p.ESCL = DefaultESCLPort
	}
	return p
}

// AvahiConf is base (the image's avahi-daemon.conf) with allow-interfaces set
// in [server]: lo alone with mDNS off, the interface plus lo when one is set.
func (s Settings) AvahiConf(base []byte) []byte {
	allow := ""
	switch {
	case !s.MDNS:
		allow = "lo"
	case s.Interface != "":
		allow = s.Interface + ",lo"
	default:
		return base
	}
	line := []byte("allow-interfaces=" + allow + "\n")
	head := []byte("[server]\n")
	i := bytes.Index(base, head)
	if i < 0 {
		return slices.Concat(base, head, line)
	}
	at := i + len(head)
	return slices.Concat(base[:at], line, base[at:])
}

// Paths outside Settings that prepare touches; tests point them into a temp dir.
var (
	avahiBase = "/etc/pagewire/avahi-daemon.conf"
	stateDirs = []string{"/run/state", "/run/dbus", "/tmp/state"}
)

// DeviceID is the uid and gid of every process in the device container (SECURITY.md).
const DeviceID = 65532

// Prepare runs before s6-svscan starts (C3): it refuses any uid or gid but
// 65532 (avahi checks its runtime dir against the avahi user, mapped to
// 65532), wipes the scandir and the run dir (dynamic services, generated
// configs and trash left by a crashed agent), keeps /run/state and
// /tmp/state, and writes the Avahi config and the static services.
func Prepare(s Settings, uid, gid int) error {
	if uid != DeviceID || gid != DeviceID {
		return fmt.Errorf("the device container runs as uid %d and gid %d with no capabilities (SECURITY.md); it runs as uid %d, gid %d", DeviceID, DeviceID, uid, gid)
	}
	for _, d := range []string{s.ScanDir, s.RunDir} {
		if err := os.RemoveAll(d); err != nil {
			return err
		}
	}
	dirs := append([]string{s.ScanDir, s.RunDir}, stateDirs...)
	for _, d := range []string{"drivers", "blobs", "state"} {
		dirs = append(dirs, filepath.Join(s.DataDir, d))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // daemons in the container read these
			return err
		}
	}
	base, err := os.ReadFile(avahiBase)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.RunDir, "avahi-daemon.conf"), s.AvahiConf(base), 0o644); err != nil { //nolint:gosec // avahi reads it
		return err
	}
	for _, name := range staticServices {
		dir := filepath.Join(s.ScanDir, name)
		if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // s6-supervise reads it
			return err
		}
		if err := os.Symlink(filepath.Join(staticS6Dir, name, "run"), filepath.Join(dir, "run")); err != nil {
			return err
		}
	}
	// dbus-daemon writes its address to fd 3 once it listens: s6's readiness.
	if err := os.WriteFile(filepath.Join(s.ScanDir, "dbus", "notification-fd"), []byte("3\n"), 0o644); err != nil { //nolint:gosec // s6-supervise reads it
		return err
	}
	return nil
}
