package services

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/drain"
	"github.com/ThePhaseless/pagewire/internal/drivers"
	"github.com/ThePhaseless/pagewire/internal/s6"
)

// wait bounds every wait in these tests; a hang fails instead of blocking.
const wait = 5 * time.Second

// fakeDrivers installs every family except those in fail.
type fakeDrivers struct {
	h     *harness
	mu    sync.Mutex
	fail  map[string]error
	calls [][]string
}

func (d *fakeDrivers) Ensure(_ context.Context, fams []string, _ func(string, int64, int64)) ([]string, error) {
	d.mu.Lock()
	d.calls = append(d.calls, slices.Clone(fams))
	var errs []error
	for _, f := range fams {
		if err := d.fail[f]; err != nil {
			errs = append(errs, &drivers.FamilyError{Family: f, Err: err})
		}
	}
	d.mu.Unlock()
	d.h.signal()
	return nil, errors.Join(errs...)
}

func (d *fakeDrivers) callList() [][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

// fakeJobs is a printer's jobs; WatchJobs subscribes and blocks.
type fakeJobs struct {
	h       *harness
	mu      sync.Mutex
	jobs    []int
	watches int
	changed func()
}

func (f *fakeJobs) WatchJobs(ctx context.Context, changed func()) error {
	f.mu.Lock()
	f.watches++
	f.changed = changed
	f.mu.Unlock()
	f.h.signal() // wakes until() waiting on the subscription
	changed()
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeJobs) ActiveJobs(ctx context.Context) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs), ctx.Err()
}

func (f *fakeJobs) set(jobs ...int) {
	f.mu.Lock()
	f.jobs = jobs
	f.mu.Unlock()
}

type harness struct {
	t        *testing.T
	s        Settings
	w        *Worker
	drivers  *fakeDrivers
	avahi    chan struct{}
	changed  chan struct{}
	ticks    chan time.Time
	deadline chan time.Time
	procRoot string

	mu       sync.Mutex
	scans    []string
	controls []string
	afters   []time.Duration
	retry    chan time.Time
	jobs     map[string]*fakeJobs
	open     func(string) error
	wakes    int
	onScan   func(cmd string)
}

func (h *harness) signal() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

type hopt func(*harness, *Options)

// newHarness runs a Worker on a temp scandir with fake drivers, a drain
// Tracker over fake job sources, and injected timers. Avahi is up unless
// the caller holds h.avahi open (noAvahi).
func newHarness(t *testing.T, opts ...hopt) *harness {
	t.Helper()
	root := t.TempDir()
	h := &harness{
		t: t, avahi: make(chan struct{}), changed: make(chan struct{}, 1),
		ticks: make(chan time.Time), deadline: make(chan time.Time), retry: make(chan time.Time),
		jobs: map[string]*fakeJobs{}, open: func(string) error { return nil },
		procRoot: filepath.Join(root, "proc"),
	}
	h.s = Settings{
		DataDir: filepath.Join(root, "data"), ScanDir: filepath.Join(root, "service"), RunDir: filepath.Join(root, "pagewire"),
		USBRestart: true, MDNS: true,
		Ports: device.Ports{IPP: 8001, IPPUSBMin: 60000, IPPUSBMax: 60009, ESCL: 8090},
	}
	for _, d := range []string{h.s.ScanDir, h.s.RunDir, h.procRoot, filepath.Join(h.s.DataDir, "state"), filepath.Join(root, "usb")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	oldRoot := usbRoot
	usbRoot = filepath.Join(root, "usb")
	h.drivers = &fakeDrivers{h: h, fail: map[string]error{}}
	tracker := drain.New(drain.Options{
		ProcRoot: h.procRoot, Self: os.Getpid(),
		Jobs: func(uri string) drain.JobSource { return h.job(uri) },
		Scanner: func(string) (drain.ScanStatus, error) {
			return nil, errors.New("no scanner in this test")
		},
		After: func(time.Duration) <-chan time.Time { return h.deadline },
		Tick:  func(time.Duration) (<-chan time.Time, func()) { return h.ticks, func() {} },
	})
	o := Options{
		Settings: h.s, Drivers: h.drivers, Catalog: catalog.Default(), Drain: tracker, AvahiUp: h.avahi,
		Open: func(p string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.open(p)
		},
		Scan: func(cmd string) error {
			h.mu.Lock()
			h.scans = append(h.scans, cmd)
			f := h.onScan
			h.mu.Unlock()
			if f != nil {
				f(cmd)
			}
			return nil
		},
		Control: func(svc, cmd string) error {
			h.mu.Lock()
			h.controls = append(h.controls, filepath.Base(svc)+" "+cmd)
			h.mu.Unlock()
			return nil
		},
		Wake: func() {
			h.mu.Lock()
			h.wakes++
			h.mu.Unlock()
			h.signal()
		},
		Now: func() time.Time { return time.Date(2026, 12, 5, 10, 0, 0, 0, time.Local) },
		After: func(d time.Duration) <-chan time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.afters = append(h.afters, d)
			return h.retry
		},
	}
	avahiUp := true
	for _, f := range opts {
		if f == nil {
			avahiUp = false
			continue
		}
		f(h, &o)
	}
	if avahiUp {
		close(h.avahi)
	}
	h.w = New(o)
	h.w.hook = h.signal
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.w.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		usbRoot = oldRoot
	})
	return h
}

// noAvahi keeps Avahi down until the test closes h.avahi.
var noAvahi hopt

func (h *harness) job(uri string) *fakeJobs {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.jobs[uri] == nil {
		h.jobs[uri] = &fakeJobs{h: h}
	}
	return h.jobs[uri]
}

// until waits for cond, re-checking after each worker state change.
func (h *harness) until(what string, cond func() bool) {
	h.t.Helper()
	timeout := time.After(wait)
	for !cond() {
		select {
		case <-h.changed:
		case <-timeout:
			h.t.Fatalf("timed out waiting for %s; status %+v, scans %v, controls %v", what, h.w.Status(), h.scanList(), h.controlList())
		}
	}
}

func (h *harness) scanList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.scans)
}

func (h *harness) controlList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.controls)
}

func (h *harness) afterList() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.afters)
}

func (h *harness) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(h.s.ScanDir, rel))
	return err == nil
}

func (h *harness) read(rel string) string {
	b, _ := os.ReadFile(filepath.Join(h.s.ScanDir, rel)) //nolint:gosec // test temp dir
	return string(b)
}

func (h *harness) tick() {
	h.t.Helper()
	select {
	case h.ticks <- time.Time{}:
	case <-time.After(wait):
		h.t.Fatal("no drain asked for a tick")
	}
}

// up marks service name as running with pid, the way s6-supervise renames
// supervise/status into place.
func (h *harness) up(name string, pid uint64) {
	h.t.Helper()
	dir := filepath.Join(h.s.ScanDir, name, "supervise")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		h.t.Fatal(err)
	}
	b := make([]byte, 43)
	binary.BigEndian.PutUint64(b[24:32], pid)
	b[42] = 4
	tmp := filepath.Join(dir, "status.new")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "status")); err != nil {
		h.t.Fatal(err)
	}
}

func simSpec(location string) *device.Spec {
	return &device.Spec{
		Mode:     device.ModeSimulated,
		Printers: []device.PrinterSpec{{ID: "printer", Family: "sim", Name: "Sim", Location: location, Port: 8631}},
	}
}

const simURI = "ipp://127.0.0.1:8631/ipp/print"

func TestNoServiceBeforeAvahi(t *testing.T) {
	h := newHarness(t, noAvahi)
	done := make(chan struct{})
	go func() {
		for range 100 { // SetDesired never waits for a pass
			h.w.SetDesired(simSpec(""), nil, nil, nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("SetDesired blocked")
	}
	h.until("waiting for Avahi", func() bool { return strings.Contains(h.w.Status().Message, "waiting for Avahi") })
	if h.exists("sim-printer-0") || len(h.scanList()) != 0 {
		t.Fatal("a service was written before Avahi runs")
	}
	close(h.avahi)
	h.until("sim-printer-0", func() bool { return h.exists("sim-printer-0") && slices.Equal(h.scanList(), []string{"a"}) })
}

// An empty location is written as the single byte "\n", which `IFS= read -r` accepts.
func TestEmptyLocationEnv(t *testing.T) {
	h := newHarness(t)
	h.w.SetDesired(simSpec(""), nil, nil, nil)
	h.until("sim-printer-0", func() bool { return h.exists("sim-printer-0") })
	if got := h.read("sim-printer-0/env/LOCATION"); got != "\n" {
		t.Errorf("LOCATION %q", got)
	}
	if got := h.read("sim-printer-0/env/NAME"); got != "Sim\n" {
		t.Errorf("NAME %q", got)
	}
}

// A restarted agent adopts what runs: an unchanged hash writes nothing.
func TestAdoption(t *testing.T) {
	h := newHarness(t)
	svcs, _, err := Plan(simSpec("Hall"), h.s, catalog.Default(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeService(h.s, svcs[0]); err != nil {
		t.Fatal(err)
	}
	h.up("sim-printer-0", 10)
	h.w.SetDesired(simSpec("Hall"), nil, nil, nil)
	h.until("running", func() bool { return h.w.Status().Phase == device.PhaseRunning })
	if s, c := h.scanList(), h.controlList(); len(s)+len(c) != 0 {
		t.Errorf("adoption wrote: scans %v, controls %v", s, c)
	}
}

func writeService(s Settings, sv Service) (bool, error) {
	return s6.WriteService(s.ScanDir, sv.Name, sv.Kind, sv.Env, sv.Hash)
}

func TestRemovalWaitsForLockClose(t *testing.T) {
	h := newHarness(t)
	old := filepath.Join(h.s.ScanDir, "sim-printer-5")
	fifo(t, filepath.Join(h.s.ScanDir, ".s6-svscan", "control"))
	fifo(t, filepath.Join(old, "supervise", "control"))
	lock, err := os.OpenFile(filepath.Join(old, "supervise", "lock"), os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	h.w.SetDesired(simSpec(""), nil, nil, nil)
	trash := func() []string {
		m, _ := filepath.Glob(filepath.Join(h.s.ScanDir, ".trash-sim-printer-5-*"))
		return m
	}
	h.until("renamed to trash", func() bool { return !h.exists("sim-printer-5") && len(trash()) == 1 })
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	h.until("trash deleted", func() bool { return len(trash()) == 0 })
}

func fifo(t *testing.T, path string) {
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
	t.Cleanup(func() { _ = unix.Close(fd) })
}

func drainOf(st Status, scope string) *device.Drain {
	for i := range st.Drains {
		if st.Drains[i].Scope == scope {
			return &st.Drains[i]
		}
	}
	return nil
}

// A sim printer's config change waits for its active job, read by polling
// on the drain tick (it is never subscribed), then rewrites and restarts it.
func TestSimPrinterChangeWaitsForPolledJob(t *testing.T) {
	h := newHarness(t)
	h.w.SetDesired(simSpec("Hall"), nil, nil, nil)
	h.until("sim-printer-0", func() bool { return h.exists("sim-printer-0") })
	h.up("sim-printer-0", 10)
	h.until("running", func() bool { return h.w.Status().Phase == device.PhaseRunning })

	h.job(simURI).set(3)
	h.w.SetDesired(simSpec("Attic"), nil, nil, nil)
	want := []device.Activity{{Kind: device.ActivityJob, ID: "printer", Job: 3}}
	h.until("drain waiting for job 3", func() bool {
		d := drainOf(h.w.Status(), "sim-printer-0")
		return d != nil && slices.Equal(d.Waiting, want)
	})
	if d := drainOf(h.w.Status(), "sim-printer-0"); !slices.Equal(d.Refused, []string{"printer"}) || len(d.Held) != 0 {
		t.Errorf("drain %+v", d)
	}
	if c := h.controlList(); len(c) != 0 || h.read("sim-printer-0/env/LOCATION") != "Hall\n" {
		t.Fatalf("restarted while the job runs: %v", c)
	}
	h.job(simURI).set()
	h.tick()
	h.until("restart", func() bool { return slices.Equal(h.controlList(), []string{"sim-printer-0 r"}) })
	if got := h.read("sim-printer-0/env/LOCATION"); got != "Attic\n" {
		t.Errorf("LOCATION %q", got)
	}
	if h.job(simURI).watches != 0 {
		t.Error("a simulated printer was subscribed")
	}
	// The record stays until the service is up again.
	if drainOf(h.w.Status(), "sim-printer-0") == nil {
		t.Error("drain dropped before the service came up")
	}
	h.up("sim-printer-0", 11)
	h.until("drain dropped", func() bool { return len(h.w.Status().Drains) == 0 })
}

// A config change on the AirSane service waits for a SANE session holding
// its scanner's usbfs node open, then restarts it.
func TestAirSaneRestartWaitsForOpenNode(t *testing.T) {
	h := newHarness(t)
	lide := device.USBDevice{VendorID: keyLiDE.VendorID, ProductID: keyLiDE.ProductID, Serial: keyLiDE.Serial, Bus: 2, Address: 11}
	node := filepath.Join(usbRoot, "002", "011")
	if err := os.MkdirAll(filepath.Dir(node), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(node, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	spec := func(backends ...string) *device.Spec {
		return &device.Spec{Mode: device.ModeUSB, Scanners: []device.ScannerSpec{{ID: "lide", Family: "airsane", SaneBackends: backends, USB: keyLiDE}}}
	}
	attached := []device.USBDevice{lide}
	h.w.SetDesired(spec("genesys"), attached, nil, nil)
	h.until("airsane", func() bool { return h.exists("airsane") })

	// pid 42 (AirSane's SANE backend) holds the node open.
	fd := filepath.Join(h.procRoot, "42", "fd")
	if err := os.MkdirAll(fd, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(node, filepath.Join(fd, "5")); err != nil {
		t.Fatal(err)
	}
	h.w.SetDesired(spec("genesys", "plustek"), attached, nil, nil)
	want := []device.Activity{{Kind: device.ActivityScan, ID: "lide"}}
	h.until("drain waiting for the scan", func() bool {
		d := drainOf(h.w.Status(), "airsane")
		return d != nil && slices.Equal(d.Waiting, want)
	})
	if c := h.controlList(); len(c) != 0 {
		t.Fatalf("restarted during the scan: %v", c)
	}
	// The session ends: the holder goes, and its close is the event.
	if err := os.Remove(filepath.Join(fd, "5")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(node) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	h.until("restart", func() bool { return slices.Equal(h.controlList(), []string{"airsane r"}) })
	if got := h.read("../pagewire/sane.d/dll.conf"); got != "genesys\nplustek\n" {
		t.Errorf("dll.conf %q", got)
	}
}

// containerSetup: a ps printer bound to a device the container cannot open,
// with a job running on its queue.
func containerSetup(t *testing.T) (*harness, *device.Spec, []device.USBDevice, []device.QueueResult) {
	h := newHarness(t)
	dev := usbDev("04f9", "0042", 5, printerIfc...)
	h.mu.Lock()
	h.open = opener(unix.ENOENT, "001/005")
	h.mu.Unlock()
	spec := &device.Spec{Mode: device.ModeUSB, Printers: []device.PrinterSpec{{ID: "p", Family: "ps", USB: dev.Key()}}}
	queues := []device.QueueResult{{ID: "p", State: device.QueueOK, PrinterURI: "ipp://127.0.0.1:8001/ipp/print/p"}}
	h.job(queues[0].PrinterURI).set(7)
	h.w.SetDesired(spec, []device.USBDevice{dev}, queues, nil)
	h.until("container drain waiting", func() bool {
		d := drainOf(h.w.Status(), device.DrainContainer)
		return d != nil && len(d.Waiting) == 1 && d.Waiting[0].Job == 7
	})
	if !h.w.Holding("p") {
		t.Fatal("queue p not held during the drain")
	}
	if d := drainOf(h.w.Status(), device.DrainContainer); d.Reason != "USB device 04f9:0042 needs a container restart" {
		t.Errorf("reason %q", d.Reason)
	}
	return h, spec, []device.USBDevice{dev}, queues
}

func TestContainerDrainEndsWithLedgerThenQ(t *testing.T) {
	h, _, _, queues := containerSetup(t)
	ledger := filepath.Join(h.s.DataDir, "state", "usb-restarts.json")
	h.mu.Lock()
	h.onScan = func(cmd string) {
		if _, err := os.Stat(ledger); cmd == "q" && err != nil {
			t.Errorf("q before the ledger: %v", err)
		}
	}
	h.mu.Unlock()
	if slices.Contains(h.scanList(), "q") {
		t.Fatal("q while a job runs")
	}
	h.job(queues[0].PrinterURI).set()
	// The drain subscribes in its own goroutine; wait for it before sending the event.
	h.until("queue subscribed", func() bool {
		f := h.job(queues[0].PrinterURI)
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.changed != nil
	})
	h.job(queues[0].PrinterURI).event(t)
	h.until("q", func() bool { return slices.Contains(h.scanList(), "q") })
	b, err := os.ReadFile(ledger) //nolint:gosec // test temp dir
	if err != nil || !strings.Contains(string(b), "04f9:0042:S0042@001/005") {
		t.Errorf("ledger %q, %v", b, err)
	}
}

// event sends a job event, as a subscription's batch would.
func (f *fakeJobs) event(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	c := f.changed
	f.mu.Unlock()
	if c == nil {
		t.Fatal("the queue was never subscribed")
	}
	c()
}

func TestCancelledDrainWritesNothing(t *testing.T) {
	h, _, _, _ := containerSetup(t)
	wakes := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.wakes
	}
	h.until("Wake when the hold started", func() bool { return wakes() > 0 })
	before := wakes()
	h.mu.Lock()
	h.open = func(string) error { return nil } // the device became openable
	h.mu.Unlock()
	h.w.Recheck()
	h.until("drain cancelled, hold released with a Wake", func() bool {
		return len(h.w.Status().Drains) == 0 && !h.w.Holding("p") && wakes() > before
	})
	if slices.Contains(h.scanList(), "q") {
		t.Error("a cancelled drain restarted the container")
	}
}

func TestDrainDeadlineForces(t *testing.T) {
	h, _, _, _ := containerSetup(t)
	select {
	case h.deadline <- time.Time{}:
	case <-time.After(wait):
		t.Fatal("no drain armed its deadline")
	}
	h.until("q", func() bool { return slices.Contains(h.scanList(), "q") })
}

// Download progress inside one 5 % step changes nothing, so it signals nothing.
func TestProgressSteps(t *testing.T) {
	w := New(Options{Catalog: catalog.Default()})
	var notifies int
	w.hook = func() { notifies++ }
	w.families["ps"] = &family{fetching: true}
	w.ensureWant = []string{"ps"}
	w.progress("ps", 10, 100)
	if notifies != 1 || !strings.Contains(w.Status().Message, "downloading driver ps (10 %)") {
		t.Fatalf("notifies %d, status %+v", notifies, w.Status())
	}
	for _, done := range []int64{11, 12, 14} {
		w.progress("ps", done, 100)
	}
	if notifies != 1 {
		t.Errorf("progress inside a step signalled %d times", notifies-1)
	}
	w.progress("ps", 15, 100)
	w.progress("ps", 3<<20, 0)
	if notifies != 3 || !strings.Contains(w.Status().Message, "(3 MB)") {
		t.Errorf("notifies %d, status %+v", notifies, w.Status())
	}
}

// One failing family leaves the others running; it is retried when the
// backoff fires, doubling, and at once on Recheck.
func TestFailingFamilyRetries(t *testing.T) {
	h := newHarness(t)
	h.drivers.mu.Lock()
	h.drivers.fail["gutenprint"] = errors.New("registry down")
	h.drivers.mu.Unlock()
	spec := &device.Spec{Mode: device.ModeUSB, Printers: []device.PrinterSpec{
		{ID: "p1", Family: "ps", USB: keyHP}, {ID: "p2", Family: "gutenprint", USB: keySamsung},
	}}
	h.w.SetDesired(spec, nil, nil, nil)
	h.until("ps written, gutenprint retry armed", func() bool {
		return h.exists("printer-app-ps") && slices.Equal(h.afterList(), []time.Duration{driverRetry})
	})
	if h.exists("printer-app-gutenprint") {
		t.Fatal("failed family written")
	}
	if g := h.w.Gate(device.QueueSpec{ID: "p2"}); g != "driver gutenprint: registry down; retrying at 10:00, or use Check again" {
		t.Errorf("gate %q", g)
	}
	if g := h.w.Gate(device.QueueSpec{ID: "p1"}); g != "" {
		t.Errorf("ps gate %q", g)
	}
	h.up("printer-app-ps", 10)
	h.until("running with the failure", func() bool {
		st := h.w.Status()
		return st.Phase == device.PhaseRunning && strings.Contains(st.Message, "driver gutenprint: registry down; retrying at 10:00")
	})

	h.retry <- time.Time{}
	h.until("second try, doubled", func() bool {
		c := h.drivers.callList()
		return len(c) == 2 && slices.Contains(c[1], "gutenprint") &&
			slices.Equal(h.afterList(), []time.Duration{driverRetry, 2 * driverRetry})
	})
	h.w.Recheck()
	h.until("Recheck retries at once", func() bool { return len(h.drivers.callList()) == 3 })
	// Call 3 fails no matter what; wait until the worker has armed its retry, or the next Recheck could land first.
	h.until("third failure handled", func() bool { return len(h.afterList()) == 3 })

	h.drivers.mu.Lock()
	delete(h.drivers.fail, "gutenprint")
	h.drivers.mu.Unlock()
	h.w.Recheck()
	h.until("gutenprint written", func() bool { return h.exists("printer-app-gutenprint") })
	if g := h.w.Gate(device.QueueSpec{ID: "p2"}); g != "" {
		t.Errorf("gate after install %q", g)
	}
}

// When every planned service is blocked by an error, the phase is failed.
func TestPhaseFailed(t *testing.T) {
	h := newHarness(t)
	h.drivers.mu.Lock()
	h.drivers.fail["ps"] = drivers.ErrUnpinned
	h.drivers.mu.Unlock()
	h.w.SetDesired(&device.Spec{Mode: device.ModeUSB, Printers: []device.PrinterSpec{{ID: "p", Family: "ps", USB: keyHP}}}, nil, nil, nil)
	h.until("failed", func() bool {
		st := h.w.Status()
		return st.Phase == device.PhaseFailed && strings.Contains(st.Message, "driver ps: ")
	})
}

// An optional HP plug-in that fails twice with different messages starts
// no drain; its later install starts one drain on printer-app-hplip.
func TestOptionalBlobFailureStartsNoDrain(t *testing.T) {
	v := newVendor(t)
	h := newHarness(t, func(h *harness, o *Options) { o.BlobClient = v.client() })
	spec := &device.Spec{
		Mode: device.ModeUSB, Printers: []device.PrinterSpec{{ID: "p", Family: "hplip", USB: keyHP}},
		Blobs: []device.BlobRef{{ID: "hplip-plugin", Version: "3.24.4", Optional: true}}, AcceptedEULAs: pluginAccepted,
	}
	run := v.drop(vendorRun)
	h.w.SetDesired(spec, nil, nil, nil)
	h.until("written after the first failure", func() bool {
		st := h.w.Status()
		return h.exists("printer-app-hplip") && len(st.Blobs) == 1 && st.Blobs[0].State == device.BlobFailed
	})
	first := h.w.Status().Blobs[0].Message
	hash := h.read("printer-app-hplip/pagewire.hash")
	if !slices.Contains(h.afterList(), blobRetry) {
		t.Errorf("no blob retry armed: %v", h.afterList())
	}

	v.put(vendorRun, run)
	sig := v.drop(vendorSig)
	h.w.Recheck()
	h.until("second failure", func() bool {
		st := h.w.Status()
		return len(st.Blobs) == 1 && st.Blobs[0].State == device.BlobFailed && st.Blobs[0].Message != first
	})
	if d, c := h.w.Status().Drains, h.controlList(); len(d)+len(c) != 0 || h.read("printer-app-hplip/pagewire.hash") != hash {
		t.Fatalf("a failed blob restarted: drains %v, controls %v", d, c)
	}

	v.put(vendorSig, sig)
	h.w.Recheck()
	h.until("restart after install", func() bool { return slices.Equal(h.controlList(), []string{"printer-app-hplip r"}) })
	if h.read("printer-app-hplip/pagewire.hash") == hash {
		t.Error("hash unchanged after the install")
	}
}

func TestScopes(t *testing.T) {
	w := New(Options{Settings: Settings{Ports: device.Ports{IPP: 8001, IPPUSBMin: 60000, IPPUSBMax: 60009, ESCL: 8090}}, Catalog: catalog.Default()})
	spec := &device.Spec{
		Mode: device.ModeUSB,
		Printers: []device.PrinterSpec{
			{ID: "hp", Family: "ipp-usb", USB: keyHP}, {ID: "ps", Family: "ps", USB: keySamsung},
		},
		Scanners: []device.ScannerSpec{{ID: "hp-scanner", Family: "ipp-usb", USB: keyHP}, {ID: "sim", Family: "sim"}},
	}
	services := []device.DNSSDService{
		{Type: device.ServiceIPP, Name: "HP LaserJet", Port: 60000, TXT: map[string]string{"rp": "ipp/print"}},
		{Type: device.ServiceUScan, Name: "HP LaserJet", Port: 60000, TXT: map[string]string{"rs": "eSCL"}},
		{Type: device.ServiceIPP, Name: "ps printer", Port: 8001, TXT: map[string]string{"rp": "ipp/print/ps"}},
		{Type: device.ServiceUScan, Name: "Sim scanner", Port: 8090, TXT: map[string]string{"rs": "/eSCL"}},
	}
	queues := []device.QueueResult{{ID: "ps", PrinterURI: "ipp://127.0.0.1:8001/ipp/print/ps"}}
	svcs, _, err := Plan(spec, w.o.Settings, w.o.Catalog, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := input{spec: spec, queues: queues, services: services}
	ipp := w.scope("ipp-usb", svcs, in)
	want := []drain.Endpoint{
		{Kind: device.ActivityJob, Service: "HP LaserJet", URI: "ipp://127.0.0.1:60000/ipp/print"},
		{Kind: device.ActivityScan, Service: "HP LaserJet", URI: "http://127.0.0.1:60000/eSCL"},
	}
	if !slices.Equal(ipp.Polled, want) || !slices.Equal(ipp.Refused, []string{"hp"}) || !slices.Equal(ipp.Scanners, []string{"hp-scanner"}) || len(ipp.Held) != 0 {
		t.Errorf("ipp-usb scope %+v", ipp)
	}
	air := w.scope("airsane", svcs, in)
	if !slices.Equal(air.Polled, []drain.Endpoint{{Kind: device.ActivityScan, Service: "Sim scanner", URI: "http://127.0.0.1:8090/eSCL"}}) {
		t.Errorf("airsane scope %+v", air)
	}
	all := w.scope(device.DrainContainer, svcs, in)
	if !slices.Equal(all.Held, []string{"ps"}) || !slices.Equal(all.Printers, []drain.Printer{{ID: "ps", URI: queues[0].PrinterURI}}) || len(all.Polled) != 3 {
		t.Errorf("container scope %+v", all)
	}
}

func TestSystemURL(t *testing.T) {
	w := New(Options{Settings: Settings{Ports: device.Ports{IPP: 18001}}, Catalog: catalog.Default()})
	for in, want := range map[string]string{
		device.PAPPLSystemURI(8001): device.PAPPLSystemURI(18001),
		device.PAPPLSystemURI(8005): device.PAPPLSystemURI(18005),
		device.PAPPLSystemURI(8631): device.PAPPLSystemURI(8631),
		"not a url %":               "not a url %",
	} {
		if got := w.SystemURL(in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

// A nil spec (no desired state yet) removes nothing and fails nothing.
func TestNilSpecKeepsServices(t *testing.T) {
	h := newHarness(t)
	h.w.SetDesired(simSpec(""), nil, nil, nil)
	h.until("sim-printer-0", func() bool { return h.exists("sim-printer-0") })
	h.up("sim-printer-0", 10)
	h.w.SetDesired(nil, nil, nil, nil)
	h.until("a pass on the nil spec", func() bool { return h.w.Status().Phase == device.PhaseRunning && h.w.Status().Message == "" })
	h.w.Recheck() // one more full pass
	h.until("still there", func() bool { return h.w.Status().Phase == device.PhaseRunning })
	if !h.exists("sim-printer-0") {
		t.Error("a nil spec removed a service")
	}
}

// Events fires only when Status changes; ServiceEvents on an s6 state change.
func TestEventsOnlyOnChange(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var mu sync.Mutex
	events, svcEvents := 0, 0
	count := func(n *int) func() {
		return func() {
			mu.Lock()
			*n++
			mu.Unlock()
			h.signal()
		}
	}
	got := func(n *int) int {
		mu.Lock()
		defer mu.Unlock()
		return *n
	}
	go func() { _ = h.w.Events(ctx, count(&events)) }()
	go func() { _ = h.w.ServiceEvents(ctx, count(&svcEvents)) }()
	for deadline := time.Now().Add(wait); ; runtime.Gosched() { // both subscribed before any input
		h.w.mu.Lock()
		n := len(h.w.subs) + len(h.w.svcSubs)
		h.w.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never subscribed")
		}
	}
	h.w.SetDesired(simSpec(""), nil, nil, nil)
	h.until("pending signalled", func() bool {
		return strings.Contains(h.w.Status().Message, "starting sim-printer-0") && got(&events) == 1
	})
	before := got(&svcEvents)
	h.up("sim-printer-0", 10)
	h.until("running signalled", func() bool { return got(&svcEvents) > before && got(&events) == 2 })
	// Equal inputs run no pass, and a pass that changes nothing signals nothing.
	h.w.SetDesired(simSpec(""), nil, nil, nil)
	h.w.Recheck()
	h.w.SetDesired(simSpec("Hall"), nil, nil, nil) // a real change: a drain starts
	h.until("drain signalled", func() bool { return drainOf(h.w.Status(), "sim-printer-0") != nil && got(&events) >= 3 })
}

// An install error beside a family's fetch error fails every family, not
// just the one named.
func TestFamilyErrorsKeepsTheInstallError(t *testing.T) {
	fetch, install := errors.New("fetch failed"), errors.New("no space left on device")
	got := familyErrors(errors.Join(&drivers.FamilyError{Family: "hplip", Err: fetch}, install))
	if !errors.Is(got["hplip"], fetch) || !errors.Is(got[""], install) || len(got) != 2 {
		t.Errorf("familyErrors = %v, want hplip's fetch error and the install error under \"\"", got)
	}
	if got := familyErrors(nil); len(got) != 0 {
		t.Errorf("familyErrors(nil) = %v", got)
	}
}

// attribWatch is an injected Options.WatchAttrib: one watch at a time.
type attribWatch struct {
	mu      sync.Mutex
	paths   []string
	changed func(string)
	ctx     context.Context
	calls   int
}

func (a *attribWatch) watch(ctx context.Context, paths []string, changed func(string)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.paths, a.changed, a.ctx = slices.Clone(paths), changed, ctx
	a.calls++
	return nil
}

func (a *attribWatch) get() ([]string, func(string), context.Context, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.paths, a.changed, a.ctx, a.calls
}

// A node host udevd regroups after the uevent (Docker or Podman, uid 65532)
// changes only its attributes: the IN_ATTRIB watch on denied nodes re-runs
// the check, and the watch ends once nothing is denied.
func TestDeniedNodeRecheckedOnAttrib(t *testing.T) {
	aw := &attribWatch{}
	h := newHarness(t, func(_ *harness, o *Options) { o.WatchAttrib = aw.watch })
	dev := usbDev("04f9", "0042", 5, printerIfc...)
	h.mu.Lock()
	h.open = opener(unix.EACCES, "001/005")
	h.mu.Unlock()
	spec := &device.Spec{Mode: device.ModeUSB, Printers: []device.PrinterSpec{{ID: "p", Family: "ps", USB: dev.Key()}}}
	h.w.SetDesired(spec, []device.USBDevice{dev}, nil, nil)
	node := filepath.Join(usbRoot, "001", "005")
	h.until("watch on the denied node", func() bool {
		paths, _, _, _ := aw.get()
		return slices.Equal(h.w.Status().USBDenied, []string{"001/005"}) && slices.Equal(paths, []string{node})
	})
	_, changed, ctx, calls := aw.get()
	// udevd regroups the node: the open now works, and the chmod is the event.
	h.mu.Lock()
	h.open = func(string) error { return nil }
	h.mu.Unlock()
	changed(node)
	h.until("denied cleared", func() bool { return len(h.w.Status().USBDenied) == 0 })
	select {
	case <-ctx.Done():
	case <-time.After(wait):
		t.Fatal("watch still running with nothing denied")
	}
	if _, _, _, n := aw.get(); n != calls {
		t.Errorf("watch set up %d times, want %d", n, calls)
	}
}
