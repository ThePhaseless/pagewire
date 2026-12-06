//go:build linux

package s6

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// deadline bounds every wait in these tests; a hang fails instead of blocking.
const deadline = 5 * time.Second

// fifo creates a FIFO at path and opens it O_RDWR, the way s6 holds its
// control FIFOs: writers can open it, and reads block until data arrives.
func fifo(t *testing.T, path string) *os.File {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), path)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func readFIFO(t *testing.T, f *os.File) string {
	t.Helper()
	if err := f.SetReadDeadline(time.Now().Add(deadline)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := f.Read(buf)
	if err != nil {
		t.Fatalf("read %s: %v", f.Name(), err)
	}
	return string(buf[:n])
}

// supervisor fakes a running s6-supervise in svc: the control FIFO with its
// reader, and supervise/lock held open for writing.
func supervisor(t *testing.T, svc string) (control, lock *os.File) {
	t.Helper()
	control = fifo(t, filepath.Join(svc, "supervise", "control"))
	lock, err := os.OpenFile(filepath.Join(svc, "supervise", "lock"), os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	return control, lock
}

func TestControl(t *testing.T) {
	svc := t.TempDir()
	if err := Control(svc, "r"); err == nil {
		t.Fatal("Control without supervise/control: want an error")
	}
	control, _ := supervisor(t, svc)
	if err := Control(svc, "r"); err != nil {
		t.Fatal(err)
	}
	if got := readFIFO(t, control); got != "r" {
		t.Fatalf("control got %q, want %q", got, "r")
	}
	_ = control.Close()
	if err := Control(svc, "r"); !errors.Is(err, ErrNoSupervisor) {
		t.Fatalf("Control with no reader: got %v, want ErrNoSupervisor", err)
	}
}

func TestScan(t *testing.T) {
	scan := t.TempDir()
	control := fifo(t, filepath.Join(scan, ".s6-svscan", "control"))
	if err := Scan(scan, "q"); err != nil {
		t.Fatal(err)
	}
	if got := readFIFO(t, control); got != "q" {
		t.Fatalf("svscan control got %q, want %q", got, "q")
	}
}

func TestReadStatus(t *testing.T) {
	svc := t.TempDir()
	status := filepath.Join(svc, "supervise", "status")
	if err := os.MkdirAll(filepath.Dir(status), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pid   uint64
		flags byte
		want  Status
	}{
		{0, 0, Status{}},
		{4242, 1<<2 | 1<<3, Status{PID: 4242, WantUp: true, Ready: true}},
		{77, 1 << 2, Status{PID: 77, WantUp: true}},
		{0, 1<<3 | 1<<0 | 1<<1, Status{Ready: true}}, // paused and finishing bits ignored
	} {
		b := make([]byte, 43)
		binary.BigEndian.PutUint64(b[24:32], tc.pid)
		b[42] = tc.flags
		if err := os.WriteFile(status, b, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadStatus(svc)
		if err != nil || got != tc.want {
			t.Errorf("pid %d flags %#x: got %+v, %v; want %+v", tc.pid, tc.flags, got, err, tc.want)
		}
	}
	if err := os.WriteFile(status, make([]byte, 42), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadStatus(svc); err == nil {
		t.Error("42-byte status: want an error")
	}
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			got[rel] = "-> " + target
			return err
		case d.IsDir():
			got[rel+"/"] = ""
		case d.Type()&os.ModeNamedPipe != 0:
			got[rel] = "fifo" // reading it would block
		default:
			b, err := os.ReadFile(p) //nolint:gosec // test temp dir
			got[rel] = string(b)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func equalTree(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("tree: got %q, want %q", got, want)
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Fatalf("tree: got %q, want %q", got, want)
		}
	}
}

func TestWriteServiceEnvFormat(t *testing.T) {
	scan := t.TempDir()
	changed, err := WriteService(scan, "sim-printer-0", "sim-printer",
		map[string]string{"PORT": "8631", "NAME": "  Front desk\t", "LOCATION": ""}, "h1")
	if err != nil || !changed {
		t.Fatalf("WriteService: changed %v, err %v", changed, err)
	}
	equalTree(t, readTree(t, scan), map[string]string{
		"sim-printer-0/":              "",
		"sim-printer-0/run":           "-> /etc/pagewire/s6/tpl/sim-printer",
		"sim-printer-0/env/":          "",
		"sim-printer-0/env/PORT":      "8631\n",
		"sim-printer-0/env/NAME":      "  Front desk\t\n",
		"sim-printer-0/env/LOCATION":  "\n",
		"sim-printer-0/pagewire.hash": "h1",
	})
}

func TestWriteServiceUnchangedHash(t *testing.T) {
	scan := t.TempDir()
	if _, err := WriteService(scan, "airsane", "airsane", map[string]string{"PORT": "8090"}, "h1"); err != nil {
		t.Fatal(err)
	}
	// Same hash: nothing is written, even when env differs (the hash covers env).
	changed, err := WriteService(scan, "airsane", "airsane", map[string]string{"PORT": "1"}, "h1")
	if err != nil || changed {
		t.Fatalf("same hash: changed %v, err %v", changed, err)
	}
	if b, _ := os.ReadFile(filepath.Join(scan, "airsane", "env", "PORT")); string(b) != "8090\n" { //nolint:gosec // test temp dir
		t.Fatalf("PORT = %q after an unchanged hash", b)
	}
}

func TestWriteServiceRewrite(t *testing.T) {
	scan := t.TempDir()
	if _, err := WriteService(scan, "printer-app-ps", "printer-app",
		map[string]string{"FAMILY": "ps", "APP": "ps-printer-app", "PORT": "8000"}, "h1"); err != nil {
		t.Fatal(err)
	}
	svc := filepath.Join(scan, "printer-app-ps")
	supervisor(t, svc) // a running service has supervise/, which a rewrite keeps
	changed, err := WriteService(scan, "printer-app-ps", "printer-app",
		map[string]string{"FAMILY": "ps", "PORT": "8001"}, "h2")
	if err != nil || !changed {
		t.Fatalf("rewrite: changed %v, err %v", changed, err)
	}
	equalTree(t, readTree(t, svc), map[string]string{
		"run":               "-> /etc/pagewire/s6/tpl/printer-app",
		"env/":              "",
		"env/FAMILY":        "ps\n",
		"env/PORT":          "8001\n",
		"pagewire.hash":     "h2",
		"supervise/":        "",
		"supervise/control": "fifo",
		"supervise/lock":    "",
	})
}

func TestWriteServiceRefusesNewlineAndNUL(t *testing.T) {
	for _, bad := range []string{"a\nb", "\n", "a\x00b"} {
		scan := t.TempDir()
		_, err := WriteService(scan, "sim-printer-0", "sim-printer",
			map[string]string{"PORT": "8631", "NAME": bad}, "h1")
		if err == nil || !strings.Contains(err.Error(), "NAME") {
			t.Fatalf("value %q: got %v, want an error naming NAME", bad, err)
		}
		equalTree(t, readTree(t, scan), map[string]string{})

		// An existing service keeps its env and hash.
		if _, err := WriteService(scan, "sim-printer-0", "sim-printer", map[string]string{"NAME": "ok"}, "h1"); err != nil {
			t.Fatal(err)
		}
		before := readTree(t, scan)
		if _, err := WriteService(scan, "sim-printer-0", "sim-printer", map[string]string{"NAME": bad}, "h2"); err == nil {
			t.Fatalf("value %q on rewrite: want an error", bad)
		}
		equalTree(t, readTree(t, scan), before)
	}
}

func TestWriteServiceRefusesBadVarName(t *testing.T) {
	scan := t.TempDir()
	for _, k := range []string{"", "../x", "port"} {
		if _, err := WriteService(scan, "airsane", "airsane", map[string]string{k: "1"}, "h1"); err == nil {
			t.Errorf("var %q: want an error", k)
		}
	}
	equalTree(t, readTree(t, scan), map[string]string{})
}

// removal runs RemoveService in the background with a fake svscan.
func removal(t *testing.T, scan string) (svscan *os.File, done chan error) {
	t.Helper()
	svscan = fifo(t, filepath.Join(scan, ".s6-svscan", "control"))
	done = make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	t.Cleanup(cancel)
	go func() { done <- RemoveService(ctx, scan, "airsane") }()
	return svscan, done
}

func wait(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(deadline):
		t.Fatal("RemoveService did not return")
	}
}

func onlySvscan(t *testing.T, scan string) {
	t.Helper()
	entries, err := os.ReadDir(scan)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != ".s6-svscan" {
			t.Errorf("left in scandir: %s", e.Name())
		}
	}
}

func TestRemoveServiceWaitsForLockClose(t *testing.T) {
	scan := t.TempDir()
	if _, err := WriteService(scan, "airsane", "airsane", map[string]string{"PORT": "8090"}, "h1"); err != nil {
		t.Fatal(err)
	}
	_, lock := supervisor(t, filepath.Join(scan, "airsane"))
	svscan, done := removal(t, scan)
	if got := readFIFO(t, svscan); got != "an" {
		t.Fatalf("svscan control got %q, want %q", got, "an")
	}
	if _, err := os.Stat(filepath.Join(scan, "airsane")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("service still under its name after removal started: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("RemoveService returned %v while the supervisor holds its lock", err)
	default:
	}
	// The supervisor exits: its lock closes first, the control reader is still open.
	_ = lock.Close()
	wait(t, done)
	onlySvscan(t, scan)
}

func TestRemoveServiceSupervisorGone(t *testing.T) {
	scan := t.TempDir()
	if _, err := WriteService(scan, "airsane", "airsane", nil, "h1"); err != nil {
		t.Fatal(err)
	}
	control, lock := supervisor(t, filepath.Join(scan, "airsane"))
	_ = lock.Close() // a supervisor that died earlier leaves its lock file behind
	_ = control.Close()
	_, done := removal(t, scan)
	wait(t, done)
	onlySvscan(t, scan)
}

func TestRemoveServiceNeverSupervised(t *testing.T) {
	scan := t.TempDir()
	if _, err := WriteService(scan, "airsane", "airsane", nil, "h1"); err != nil {
		t.Fatal(err)
	}
	_, done := removal(t, scan)
	wait(t, done)
	onlySvscan(t, scan)
}

func TestRemoveServiceTrashLeftover(t *testing.T) {
	scan := t.TempDir()
	// A crashed earlier agent left a non-empty trash directory.
	if err := os.MkdirAll(filepath.Join(scan, ".trash-airsane-0", "env"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteService(scan, "airsane", "airsane", nil, "h1"); err != nil {
		t.Fatal(err)
	}
	_, done := removal(t, scan)
	wait(t, done)
	if _, err := os.Stat(filepath.Join(scan, "airsane")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("service not removed: %v", err)
	}
}

func TestRemoveServiceMissing(t *testing.T) {
	if err := RemoveService(context.Background(), t.TempDir(), "airsane"); err != nil {
		t.Fatal(err)
	}
}

func TestWatch(t *testing.T) {
	scan := t.TempDir()
	if _, err := WriteService(scan, "ipp-usb", "ipp-usb", nil, "h1"); err != nil {
		t.Fatal(err)
	}
	names := []string{"ipp-usb", "airsane"}
	events := make(chan struct{}, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Watch(ctx, scan, func() []string { return names }, func() { events <- struct{}{} })
	}()
	event := func(what string) {
		t.Helper()
		select {
		case <-events:
		case <-time.After(deadline):
			t.Fatalf("no event after %s", what)
		}
	}
	noEvent := func(what string) {
		t.Helper()
		// A marker event after the action proves the action itself raised none.
		if err := os.Mkdir(filepath.Join(scan, "marker-"+what), 0o750); err != nil {
			t.Fatal(err)
		}
		event("marker for " + what)
		select {
		case <-events:
			t.Fatalf("event after %s", what)
		default:
		}
	}
	event("watches in place") // the first call, once the watches exist
	status := func(svc string) {
		t.Helper()
		sup := filepath.Join(scan, svc, "supervise")
		if err := os.WriteFile(filepath.Join(sup, "status.new"), make([]byte, 43), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(sup, "status.new"), filepath.Join(sup, "status")); err != nil {
			t.Fatal(err)
		}
	}

	// s6-supervise starts: it creates supervise/, then renames status into it.
	if err := os.Mkdir(filepath.Join(scan, "ipp-usb", "supervise"), 0o750); err != nil {
		t.Fatal(err)
	}
	event("supervise created")
	status("ipp-usb")
	event("status renamed")

	// A new service is renamed in; its own .new- build raises nothing.
	if _, err := WriteService(scan, "airsane", "airsane", nil, "h1"); err != nil {
		t.Fatal(err)
	}
	event("service added")
	if err := os.Mkdir(filepath.Join(scan, "airsane", "supervise"), 0o750); err != nil {
		t.Fatal(err)
	}
	event("airsane supervise created")
	status("airsane")
	event("airsane status renamed")

	// An env rewrite inside a service raises nothing.
	if _, err := WriteService(scan, "airsane", "airsane", map[string]string{"PORT": "1"}, "h2"); err != nil {
		t.Fatal(err)
	}
	noEvent("rewrite")

	// Removal: the rename away is an event.
	if err := os.Rename(filepath.Join(scan, "airsane"), filepath.Join(scan, ".trash-airsane-1")); err != nil {
		t.Fatal(err)
	}
	event("service removed")

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(deadline):
		t.Fatal("Watch did not return after cancel")
	}
}

func TestWatchAddFails(t *testing.T) {
	scan := t.TempDir()
	// supervise is a file, not a directory: the add fails with ENOTDIR.
	if err := os.MkdirAll(filepath.Join(scan, "airsane"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scan, "airsane", "supervise"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	err := Watch(ctx, scan, func() []string { return []string{"airsane"} }, func() {})
	if err == nil || ctx.Err() != nil {
		t.Fatalf("got %v (ctx %v), want an add error at once", err, ctx.Err())
	}
}
