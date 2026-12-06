package services

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/renameio/v2"
	"golang.org/x/sys/unix"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
)

// usbRoot holds the usbfs nodes; tests point it elsewhere.
var usbRoot = "/dev/bus/usb"

// ledgerTTL is how long a container restart for a device is remembered: a
// deadline at a known instant, read when the ledger is read.
const ledgerTTL = 24 * time.Hour

// Ledger records the container restarts done for USB devices missing from
// the container (A8), so each device at each address causes at most one.
type Ledger struct {
	Path string           // <data>/state/usb-restarts.json
	Now  func() time.Time // nil: time.Now
}

func (l Ledger) now() time.Time {
	if l.Now == nil {
		return time.Now()
	}
	return l.Now()
}

// ledgerKey is one device at one address.
func ledgerKey(d device.USBDevice) string { return d.Key().String() + "@" + d.Node() }

// read returns the ledger without entries older than ledgerTTL or whose
// node opens again. A missing or unreadable ledger is empty.
func (l Ledger) read(open func(string) error) map[string]time.Time {
	m := map[string]time.Time{}
	b, err := os.ReadFile(l.Path)
	if err != nil || json.Unmarshal(b, &m) != nil {
		return map[string]time.Time{}
	}
	now := l.now()
	for k, at := range m {
		if now.Sub(at) > ledgerTTL {
			delete(m, k)
			continue
		}
		if i := len(k) - len("BBB/DDD"); i > 0 && unopenable(open(filepath.Join(usbRoot, k[i:]))) == nil {
			delete(m, k)
		}
	}
	return m
}

// unopenable returns err when it means the container cannot open the node.
func unopenable(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		return err
	}
	return nil
}

// Add records devs as restarted now, on top of what read keeps.
func (l Ledger) Add(devs []device.USBDevice, open func(string) error) error {
	m := l.read(open)
	for _, d := range devs {
		m[ledgerKey(d)] = l.now()
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return renameio.WriteFile(l.Path, b, 0o600)
}

// OpenNode opens a usbfs node the way a daemon would (O_RDWR|O_NONBLOCK) and
// closes it at once.
func OpenNode(path string) error {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return unix.Close(fd)
}

// Check finds the needed USB devices the container cannot open: the spec's
// bound devices plus attached restart candidates. Those missing from the
// container and not in the ledger are returned in restart when restartOn;
// every other one goes to denied (node form, sorted). It has no side effect
// beyond reading the ledger.
func Check(spec *device.Spec, attached []device.USBDevice, cat *catalog.Catalog, ledger Ledger, open func(string) error, restartOn bool) (restart []device.USBDevice, denied []string) {
	bound := map[device.USBKey]bool{}
	if spec != nil {
		for _, p := range spec.Printers {
			bound[p.USB] = true
		}
		for _, s := range spec.Scanners {
			bound[s.USB] = true
		}
	}
	delete(bound, device.USBKey{})
	var seen map[string]time.Time
	deniedSet := map[string]bool{}
	for _, d := range attached {
		if !bound[d.Key()] && !cat.RestartCandidate(d) {
			continue
		}
		err := unopenable(open(filepath.Join(usbRoot, d.Node())))
		if err == nil {
			continue
		}
		// Only a node missing from the container comes back with a restart (Kubernetes hotplug); ownership and the cgroup stay the same.
		if !errors.Is(err, fs.ErrNotExist) {
			deniedSet[d.Node()] = true
			continue
		}
		if seen == nil {
			seen = ledger.read(open)
		}
		if _, done := seen[ledgerKey(d)]; done || !restartOn {
			deniedSet[d.Node()] = true
			continue
		}
		restart = append(restart, d)
	}
	return restart, slices.Sorted(maps.Keys(deniedSet))
}
