// Package agent is the device container's agent: the USB probe, the EULA
// stager and the report loop that talks to the panel.
package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/usb"
)

const classPrinter = 7

// Probe lists the USB devices under sysRoot and reads the IEEE-1284 device ID
// of every printer-class device through its node under devRoot. A failed read
// leaves DeviceID empty and is logged, never fatal.
func Probe(sysRoot, devRoot string) device.Inventory {
	inv := device.Inventory{Devices: []device.USBDevice{}, ProbedAt: time.Now()}
	devs, err := usb.Enumerate(sysRoot)
	if err != nil {
		slog.Warn("probe: cannot list USB devices", "sysRoot", sysRoot, "err", err)
		return inv
	}
	for i := range devs {
		devs[i].DeviceID = deviceID(devRoot, devs[i])
	}
	inv.Devices = devs
	return inv
}

// deviceID reads d's IEEE-1284 device ID through its first printer-class
// interface; "" when it has none or the read fails (logged).
func deviceID(devRoot string, d device.USBDevice) string {
	node := filepath.Join(devRoot, "bus", "usb", d.Node())
	for n, it := range d.Interfaces { // an interface's index is its number (usb.Enumerate)
		if it.Class != classPrinter {
			continue
		}
		id, err := usb.ReadDeviceID(node, n)
		if err != nil {
			slog.Warn("probe: cannot read the device ID", "device", d.VendorID+":"+d.ProductID, "node", node, "interface", n, "err", err)
			continue
		}
		return id
	}
	return ""
}

// NewReprober returns Core.Reprobe: with all set it probes every device
// again; otherwise it keeps prev and adds the attached devices whose key prev
// lacks, with their device IDs read. A device unplugged since stays in the
// inventory until the next full probe, as it did in the probe file.
func NewReprober(sysRoot, devRoot string) func(prev device.Inventory, attached []device.USBDevice, all bool) device.Inventory {
	return func(prev device.Inventory, attached []device.USBDevice, all bool) device.Inventory {
		if all {
			return Probe(sysRoot, devRoot)
		}
		inv := device.Inventory{Devices: slices.Clone(prev.Devices), Simulated: prev.Simulated, ProbedAt: time.Now()}
		if inv.Devices == nil {
			inv.Devices = []device.USBDevice{}
		}
		for _, d := range attached {
			if slices.ContainsFunc(inv.Devices, func(p device.USBDevice) bool { return p.Key() == d.Key() }) {
				continue
			}
			d.DeviceID = deviceID(devRoot, d)
			inv.Devices = append(inv.Devices, d)
		}
		return inv
	}
}

// ProbeNodes lists the usbfs nodes under <devRoot>/bus/usb as "BBB/DDD"
// (USBDevice.Node), sorted. A missing directory or a read error gives nil
// (unknown); an existing empty one gives [].
func ProbeNodes(devRoot string) []string {
	base := filepath.Join(devRoot, "bus", "usb")
	buses, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	out := []string{}
	for _, b := range buses {
		if !b.IsDir() {
			continue
		}
		devs, err := os.ReadDir(filepath.Join(base, b.Name()))
		if err != nil {
			return nil
		}
		for _, d := range devs { // ReadDir sorts by name, and the names are fixed-width
			out = append(out, b.Name()+"/"+d.Name())
		}
	}
	return out
}

// claims returns Core.Claimed and Core.WatchNodes for the usbfs nodes under
// devRoot (A27). A node counts as claimed when a process other than the agent
// and other than a printer application or its descendant holds it open: the
// apps' own CUPS backends open the nodes during Find-Devices, and those must
// not trigger the next reconcile.
func claims(procRoot, devRoot string, apps []string) (func(node string) bool, func(context.Context, []string, func(string)) error) {
	base := filepath.Join(devRoot, "bus", "usb")
	self := os.Getpid()
	skip := func(pid int) bool { return pid == self || fromApp(procRoot, pid, apps) }
	claimed := func(node string) bool {
		pids, err := usb.Holders(procRoot, filepath.Join(base, node), skip)
		return err == nil && len(pids) > 0
	}
	watch := func(ctx context.Context, nodes []string, changed func(string)) error {
		paths := make([]string, len(nodes))
		for i, n := range nodes {
			paths[i] = filepath.Join(base, n)
		}
		return usb.WatchNodes(ctx, paths, func(p string) {
			if p != "" {
				p = strings.TrimPrefix(p, base+string(filepath.Separator))
			}
			changed(p)
		})
	}
	return claimed, watch
}

// fromApp reports whether pid or one of its ancestors is a printer
// application, walking the ppid chain up to pid 1.
func fromApp(procRoot string, pid int, apps []string) bool {
	for range 64 { // a chain is short; the bound only guards a malformed /proc
		if pid <= 1 {
			return false
		}
		if appProcess(procRoot, pid, apps) {
			return true
		}
		p, err := ppid(procRoot, pid)
		if err != nil {
			return false
		}
		pid = p
	}
	return false
}

// appProcess reports whether pid runs one of apps. The exe link of a farm
// app resolves to /data/drivers/gen-<n>/usr/local/bin/<app>, with
// " (deleted)" once that generation is gone (E27), so only its base name
// counts; the app names are unique in the image.
func appProcess(procRoot string, pid int, apps []string) bool {
	exe, err := os.Readlink(filepath.Join(procRoot, strconv.Itoa(pid), "exe"))
	if err != nil {
		return false
	}
	return slices.Contains(apps, filepath.Base(strings.TrimSuffix(exe, " (deleted)")))
}

// ppid reads pid's parent from /proc/<pid>/stat, field 4, after the command
// name, which may hold spaces and parentheses.
func ppid(procRoot string, pid int) (int, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat")) //nolint:gosec // a /proc path
	if err != nil {
		return 0, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, fmt.Errorf("stat of %d: no command name", pid)
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 2 {
		return 0, fmt.Errorf("stat of %d: too short", pid)
	}
	return strconv.Atoi(f[1])
}
