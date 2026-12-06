package services

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
)

var printerIfc = []device.USBInterface{{Class: 7, SubClass: 1, Protocol: 2}}

func usbDev(vid, pid string, addr int, ifc ...device.USBInterface) device.USBDevice {
	return device.USBDevice{VendorID: vid, ProductID: pid, Serial: "S" + pid, Bus: 1, Address: addr, Interfaces: ifc}
}

// opener fails the open of the listed nodes with errno.
func opener(errno unix.Errno, nodes ...string) func(string) error {
	return func(p string) error {
		if slices.Contains(nodes, strings.TrimPrefix(p, usbRoot+"/")) {
			return &fs.PathError{Op: "open", Path: p, Err: errno}
		}
		return nil
	}
}

func testLedger(t *testing.T, now *time.Time) Ledger {
	return Ledger{Path: filepath.Join(t.TempDir(), "usb-restarts.json"), Now: func() time.Time { return *now }}
}

func TestCheck(t *testing.T) {
	cat := catalog.Default()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	printer := usbDev("04f9", "0042", 5, printerIfc...)
	scanner := usbDev("04a9", "1904", 6, device.USBInterface{Class: 255}) // in the SANE index
	keyboard := usbDev("046d", "c31c", 7, device.USBInterface{Class: 3, SubClass: 1, Protocol: 1})
	camera := usbDev("1234", "5678", 8, device.USBInterface{Class: 6, SubClass: 1, Protocol: 1})
	bound := usbDev("1111", "2222", 9) // no candidate interface, but bound in the spec
	spec := &device.Spec{Mode: device.ModeUSB, Printers: []device.PrinterSpec{{ID: "p", Family: "ps", USB: bound.Key()}}}
	all := []device.USBDevice{printer, scanner, keyboard, camera, bound}

	t.Run("several devices share one restart", func(t *testing.T) {
		l := testLedger(t, &now)
		restart, denied := Check(spec, all, cat, l, opener(unix.ENOENT, "001/005", "001/006", "001/007", "001/008", "001/009"), true)
		var got []string
		for _, d := range restart {
			got = append(got, d.Node())
		}
		if strings.Join(got, ",") != "001/005,001/006,001/009" || len(denied) != 0 {
			t.Errorf("restart %v, denied %v", got, denied)
		}
	})
	t.Run("a node it may not open is reported, not restarted", func(t *testing.T) {
		restart, denied := Check(spec, all, cat, testLedger(t, &now), func(p string) error {
			if err := opener(unix.EACCES, "001/005")(p); err != nil {
				return err
			}
			return opener(unix.EPERM, "001/009")(p)
		}, true)
		if len(restart) != 0 || strings.Join(denied, ",") != "001/005,001/009" {
			t.Errorf("restart %v, denied %v", restart, denied)
		}
	})
	t.Run("openable devices need nothing", func(t *testing.T) {
		restart, denied := Check(spec, all, cat, testLedger(t, &now), opener(unix.EBUSY, "001/005"), true)
		if len(restart)+len(denied) != 0 {
			t.Errorf("restart %v, denied %v", restart, denied)
		}
	})
	t.Run("one restart per address, then denied", func(t *testing.T) {
		l := testLedger(t, &now)
		open := opener(unix.ENOENT, "001/005")
		restart, _ := Check(nil, []device.USBDevice{printer}, cat, l, open, true)
		if len(restart) != 1 {
			t.Fatalf("restart %v", restart)
		}
		if err := l.Add(restart, open); err != nil {
			t.Fatal(err)
		}
		restart, denied := Check(nil, []device.USBDevice{printer}, cat, l, open, true)
		if len(restart) != 0 || !slices.Equal(denied, []string{"001/005"}) {
			t.Errorf("after the restart: restart %v, denied %v", restart, denied)
		}
		// A replug gives a new address: one more restart.
		moved := printer
		moved.Address = 15
		restart, _ = Check(nil, []device.USBDevice{moved}, cat, l, opener(unix.ENOENT, "001/015"), true)
		if len(restart) != 1 {
			t.Errorf("new address: restart %v", restart)
		}
		// Older than 24 h: forgotten.
		later := now.Add(25 * time.Hour)
		l.Now = func() time.Time { return later }
		if restart, _ := Check(nil, []device.USBDevice{printer}, cat, l, open, true); len(restart) != 1 {
			t.Errorf("after 24 h: restart %v", restart)
		}
	})
	t.Run("an entry whose node opens again is dropped", func(t *testing.T) {
		l := testLedger(t, &now)
		if err := l.Add([]device.USBDevice{printer}, opener(unix.ENOENT, "001/005")); err != nil {
			t.Fatal(err)
		}
		if m := l.read(opener(unix.EPERM)); len(m) != 0 {
			t.Errorf("ledger %v", m)
		}
	})
	t.Run("off never restarts", func(t *testing.T) {
		restart, denied := Check(spec, all, cat, testLedger(t, &now), opener(unix.EPERM, "001/005", "001/009"), false)
		if len(restart) != 0 || !slices.Equal(denied, []string{"001/005", "001/009"}) {
			t.Errorf("restart %v, denied %v", restart, denied)
		}
	})
}
