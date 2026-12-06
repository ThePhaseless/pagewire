package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenPrinting/goipp"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/pappl/papplfake"
	"github.com/ThePhaseless/pagewire/internal/usb"
)

const hpID = "MFG:HP;MDL:LaserJet 1020;CMD:PJL,PCL;CLS:PRINTER;"

// sysfs builds a minimal fake /sys with one keyboard and one printer at bus 1
// address 5, and returns the root and the printer's directory.
func sysfs(t *testing.T) (root, printer string) {
	t.Helper()
	root = t.TempDir()
	base := filepath.Join(root, "bus", "usb", "devices")
	write := func(dir string, attrs map[string]string) {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for k, v := range attrs {
			if err := os.WriteFile(filepath.Join(dir, k), []byte(v+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	dev := func(name, vid, pid, serial, product, addr, class string) string {
		dir := filepath.Join(base, name)
		write(dir, map[string]string{
			"idVendor": vid, "idProduct": pid, "serial": serial, "product": product,
			"manufacturer": "Test", "busnum": "1", "devnum": addr,
		})
		write(filepath.Join(dir, name+":1.0"), map[string]string{
			"bInterfaceNumber": "00", "bInterfaceClass": class, "bInterfaceSubClass": "01", "bInterfaceProtocol": "02",
		})
		return dir
	}
	dev("1-1", "046d", "c31c", "", "Keyboard", "2", "03")
	return root, dev("1-2", "03f0", "2b17", "ABC123", "HP LaserJet 1020", "5", "07")
}

func TestProbe(t *testing.T) {
	root, _ := sysfs(t)
	inv := Probe(root, t.TempDir()) // no device node: the device ID read fails, non-fatally
	if len(inv.Devices) != 2 || inv.Devices[1].VendorID != "03f0" || inv.Devices[1].DeviceID != "" {
		t.Fatalf("inventory = %+v, want keyboard and printer with an empty device ID", inv.Devices)
	}
	if got := Probe(filepath.Join(root, "nope"), t.TempDir()); got.Devices == nil || len(got.Devices) != 0 {
		t.Errorf("no USB bus: devices = %#v, want empty non-nil", got.Devices)
	}
}

func TestProbeNodes(t *testing.T) {
	dev := t.TempDir()
	for _, n := range []string{"002/001", "001/005"} {
		p := filepath.Join(dev, "bus", "usb", n)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := ProbeNodes(dev); !reflect.DeepEqual(got, []string{"001/005", "002/001"}) {
		t.Errorf("ProbeNodes = %q, want [001/005 002/001]", got)
	}
	if got := ProbeNodes(t.TempDir()); got != nil {
		t.Errorf("no bus/usb: ProbeNodes = %#v, want nil (unknown)", got)
	}
	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(empty, "bus", "usb"), 0o750); err != nil {
		t.Fatal(err)
	}
	if got := ProbeNodes(empty); got == nil || len(got) != 0 {
		t.Errorf("empty bus/usb: ProbeNodes = %#v, want empty non-nil", got)
	}
}

// --- run loop ---

// plane is a scripted in-memory control plane. Without hold it answers at
// once, like an old control plane; with hold it keeps a Wait report whose
// DesiredVersion is current until set changes the state, hold passes or the
// agent cancels it.
type plane struct {
	mu        sync.Mutex
	desired   device.DesiredState
	err       error
	hold      time.Duration
	noVersion bool          // answer without Version, like an old control plane
	changed   chan struct{} // closed and replaced by set
	held      int           // holds in progress
	cancelled int           // holds the agent cancelled
	reports   chan device.AgentReport
}

func newPlane(ds device.DesiredState) *plane {
	return &plane{desired: ds, changed: make(chan struct{}), reports: make(chan device.AgentReport, 1000)}
}

func (p *plane) set(f func(*plane)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(p)
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *plane) answer() device.DesiredState {
	ds := p.desired
	if !p.noVersion {
		ds.Version = device.DesiredStateVersion(ds)
	}
	return ds
}

func (p *plane) report(ctx context.Context, r device.AgentReport) (device.DesiredState, error) {
	select {
	case p.reports <- r:
	default:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hold > 0 && r.Wait && p.err == nil && r.DesiredVersion == p.answer().Version {
		ch := p.changed
		p.held++
		p.mu.Unlock()
		t := time.NewTimer(p.hold)
		var err error
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
			err = ctx.Err()
		}
		t.Stop()
		p.mu.Lock()
		p.held--
		if err != nil {
			p.cancelled++
			return device.DesiredState{}, err
		}
	}
	return p.answer(), p.err
}

// holding reports whether a report is held now.
func (p *plane) holding() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held > 0
}

// waitReport returns the first report that satisfies ok, failing after 10 s.
func waitReport(t *testing.T, ch <-chan device.AgentReport, what string, ok func(device.AgentReport) bool) device.AgentReport {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case r := <-ch:
			if ok(r) {
				return r
			}
		case <-deadline:
			t.Fatalf("timed out waiting for a report with %s", what)
		}
	}
}

// eventually polls ok every 5 ms, failing after 10 s.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// testWait is the agent's hold in tests: an answering-at-once plane makes it
// heartbeat this often.
const testWait = 50 * time.Millisecond

// start runs core.Loop until the test ends, with a short hold.
func start(t *testing.T, core *Core, report device.ReportFunc) {
	t.Helper()
	core.agentWait = testWait
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = core.Loop(ctx, report) }()
	t.Cleanup(func() { cancel(); <-done })
}

// cycles wakes core n times, waiting for the report of each cycle. p must hold,
// so that every report comes from a cycle.
func cycles(t *testing.T, core *Core, p *plane, n int) {
	t.Helper()
	for range n {
		eventually(t, "a held report", p.holding)
		for len(p.reports) > 0 {
			<-p.reports
		}
		core.Wake()
		waitReport(t, p.reports, "the woken cycle", func(device.AgentReport) bool { return true })
	}
}

// usbEvents is an injected Core.USBEvents; fire delivers one event.
type usbEvents chan struct{}

func (u usbEvents) run(ctx context.Context, changed func()) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-u:
			changed()
		}
	}
}

func (u usbEvents) fire(t *testing.T) {
	t.Helper()
	select {
	case u <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("USB events never started")
	}
}

func hpInventory() device.Inventory {
	return device.Inventory{Devices: []device.USBDevice{{
		VendorID: "03f0", ProductID: "2b17", Serial: "ABC123", Product: "HP LaserJet 1020",
		Interfaces: []device.USBInterface{{Class: 7, SubClass: 1, Protocol: 2}}, DeviceID: hpID,
	}}}
}

// hpDevice is the HP printer of hpInventory, the device a queue is bound to.
func hpDevice() device.USBDevice { return hpInventory().Devices[0] }

// ops counts the IPP operations a fake served.
type ops struct {
	h  http.Handler
	mu sync.Mutex
	n  map[goipp.Op]int
}

func (o *ops) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var m goipp.Message
	if m.DecodeBytes(b) == nil {
		o.mu.Lock()
		o.n[goipp.Op(m.Code)]++
		o.mu.Unlock()
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	o.h.ServeHTTP(w, r)
}

func (o *ops) count(op goipp.Op) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n[op]
}

func hpOptions() papplfake.Options {
	return papplfake.Options{
		Devices: []papplfake.Device{{URI: "cups:usb://HP/LaserJet%201020?serial=ABC123", Info: "HP LaserJet 1020", DeviceID: hpID}},
		Drivers: []papplfake.Driver{{Name: "hp_laserjet_1020", Description: "HP LaserJet 1020", MatchMFG: "HP"}},
	}
}

func newPAPPL(t *testing.T) (*papplfake.System, string) {
	t.Helper()
	fake, url, _ := newPAPPLWith(t, hpOptions())
	return fake, url
}

// newPAPPLWith serves a fake with o, counting its operations.
func newPAPPLWith(t *testing.T, o papplfake.Options) (*papplfake.System, string, *ops) {
	t.Helper()
	fake := papplfake.New(o)
	counted := &ops{h: fake, n: map[goipp.Op]int{}}
	srv := httptest.NewServer(counted)
	t.Cleanup(srv.Close)
	return fake, "ipp://" + srv.Listener.Addr().String() + "/ipp/system", counted
}

func queue(systemURI, media string) device.QueueSpec {
	return device.QueueSpec{
		ID: "printer", Name: "Printer", Location: "Hall", Driver: "auto", Schemes: []string{"usb"},
		SystemURI: systemURI, Device: hpDevice(),
		Defaults: device.PrintSettings{Media: media, Sides: "one-sided", ColorMode: "auto", Quality: "normal"},
	}
}

// queuesOK reports whether r has one OK result per id, in order.
func queuesOK(r device.AgentReport, ids ...string) bool {
	got := make([]string, 0, len(r.Queues))
	for _, q := range r.Queues {
		if q.State != device.QueueOK {
			return false
		}
		got = append(got, q.ID)
	}
	return slices.Equal(got, ids)
}

// settled waits until the agent's PAPPL watch on fake is up and fake's
// Get-Printers count stays put for 500 ms: the subscription's first changed
// and the agent's own Create-Printer events each cause one more reconcile.
func settled(t *testing.T, fake *papplfake.System, o *ops) {
	t.Helper()
	eventually(t, "the PAPPL watch", func() bool { return fake.Subscriptions() == 1 && fake.GetNotificationsCalls() > 0 })
	n, since := o.count(goipp.OpGetPrinters), time.Now()
	eventually(t, "Get-Printers to stop", func() bool {
		if m := o.count(goipp.OpGetPrinters); m != n {
			n, since = m, time.Now()
		}
		return time.Since(since) > 500*time.Millisecond
	})
}

func TestRunHTTPToken(t *testing.T) {
	got := make(chan device.AgentReport, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != device.AgentReportPath || r.Header.Get("Authorization") != "Bearer s3cret" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		var rep device.AgentReport
		if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case got <- rep:
		default:
		}
		_ = json.NewEncoder(w).Encode(device.DesiredState{Hash: "h1", Browse: device.BrowseTypes})
	}))
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	core, report, err := newRun(testConfig(t, Config{PanelURL: srv.URL, TokenFile: tokenFile, Name: "N1"}))
	if err != nil {
		t.Fatal(err)
	}
	core.USBEvents = nil // the host's uevents would interrupt the first report
	start(t, core, report)
	first := waitReport(t, got, "pod uid", func(r device.AgentReport) bool { return true })
	if host, _ := os.Hostname(); first.PodUID != host || first.Workload != "n1" || first.AppliedHash != "" {
		t.Errorf("first report = %+v, want the host name on workload n1, no applied hash", first)
	}
	if !first.Wait || first.Seq != 1 || len(first.Instance) != 16 || first.DesiredVersion != "" {
		t.Errorf("first report wait %v, seq %d, instance %q, desired version %q; want a held report, seq 1, 16 hex, no version",
			first.Wait, first.Seq, first.Instance, first.DesiredVersion)
	}
	waitReport(t, got, "applied hash h1", func(r device.AgentReport) bool { return r.AppliedHash == "h1" })

	wrong := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(wrong, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, report, _ = newRun(testConfig(t, Config{PanelURL: srv.URL, TokenFile: wrong}))
	if _, err := report(context.Background(), device.AgentReport{}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("wrong token file: err = %v, want 401", err)
	}
	_, report, _ = newRun(testConfig(t, Config{PanelURL: srv.URL, Token: "s3cret"}))
	if _, err := report(context.Background(), device.AgentReport{}); err != nil {
		t.Errorf("token from the environment: err = %v", err)
	}
	for _, cfg := range []Config{
		{TokenFile: wrong},
		{PanelURL: srv.URL},
		{PanelURL: srv.URL, Token: "a", TokenFile: wrong},
		{PanelURL: srv.URL, Token: "a", Name: "-bad"},
		{PanelURL: srv.URL, Token: "a", Name: "under_score"},
	} {
		if _, _, err := newRun(testConfig(t, cfg)); err == nil {
			t.Errorf("newRun(%+v) succeeded", cfg)
		}
	}
}

// testConfig fills cfg's roots with empty temp dirs and its name, so newRun
// never reads the host's sysfs.
func testConfig(t *testing.T, cfg Config) Config {
	t.Helper()
	if cfg.SysRoot == "" {
		cfg.SysRoot = t.TempDir()
	}
	if cfg.DevRoot == "" {
		cfg.DevRoot = t.TempDir()
	}
	if cfg.Name == "" {
		cfg.Name = "dev"
	}
	return cfg
}

func TestReportJSONShape(t *testing.T) {
	p := newPlane(device.DesiredState{})
	start(t, NewCore("pod", device.Inventory{}), p.report)
	r := waitReport(t, p.reports, "any", func(device.AgentReport) bool { return true })
	raw, _ := json.Marshal(r)
	for _, want := range []string{
		`"devices":[]`, `"services":[]`, `"blobs":[]`, `"eulas":[]`, `"queues":[]`,
		`"workload":""`, `"attached":null`, `"probeNodes":null`, `"seq":1`, `"wait":true`, `"desiredVersion":""`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("report JSON lacks %s: %s", want, raw)
		}
	}
	// The key is built so the repo-wide leftover grep for the removed field stays empty.
	if gone := "device" + "Present"; strings.Contains(string(raw), gone) {
		t.Errorf("report JSON still has %s: %s", gone, raw)
	}
}

// Seq counts each Core's reports, heartbeats included; Instance tells two
// Cores apart.
func TestSeqAndInstance(t *testing.T) {
	a, b := NewCore("pod", device.Inventory{}), NewCore("pod", device.Inventory{})
	if a.Instance == b.Instance || len(a.Instance) != 16 {
		t.Errorf("instances %q and %q, want two different 16-hex values", a.Instance, b.Instance)
	}
	p := newPlane(device.DesiredState{})
	start(t, a, p.report)
	var last uint64
	for range 4 {
		r := waitReport(t, p.reports, "any", func(device.AgentReport) bool { return true })
		if r.Seq != last+1 || r.Instance != a.Instance {
			t.Fatalf("report seq %d instance %q after seq %d, want %d and %q", r.Seq, r.Instance, last, last+1, a.Instance)
		}
		last = r.Seq
	}
}

// Old control plane: an answer without Version still applies, by comparing
// the whole desired state.
func TestQueueReconcile(t *testing.T) {
	fake, url := newPAPPL(t)
	p := newPlane(device.DesiredState{Hash: "h", Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}, Browse: device.BrowseTypes})
	p.noVersion = true
	start(t, NewCore("pod", hpInventory()), p.report)

	r := waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	if q := r.Queues[0]; !strings.HasPrefix(q.PrinterURI, "ipp://127.0.0.1:") || q.DeviceURI != "cups:usb://HP/LaserJet%201020?serial=ABC123" {
		t.Errorf("queue result = %+v", q)
	}
	if ps := fake.Printers(); len(ps) != 1 || ps[0].Defaults.Media != "iso_a4_210x297mm" || ps[0].Location != "Hall" || ps[0].DeviceID != hpID {
		t.Fatalf("printers = %+v", ps)
	}

	p.set(func(p *plane) { p.desired.Queues = []device.QueueSpec{queue(url, "na_letter_8.5x11in")} })
	eventually(t, "the media change in PAPPL", func() bool {
		ps := fake.Printers()
		return len(ps) == 1 && ps[0].Defaults.Media == "na_letter_8.5x11in"
	})
}

// A desired change released from the hold reaches PAPPL at once.
func TestHoldReleasedByDesiredChange(t *testing.T) {
	fake, url := newPAPPL(t)
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, NewCore("pod", hpInventory()), p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	eventually(t, "a held report", p.holding)

	p.set(func(p *plane) { p.desired.Queues = []device.QueueSpec{queue(url, "na_letter_8.5x11in")} })
	ok := false
	deadline := time.Now().Add(2 * time.Second)
	for !ok && time.Now().Before(deadline) {
		ps := fake.Printers()
		ok = len(ps) == 1 && ps[0].Defaults.Media == "na_letter_8.5x11in"
		time.Sleep(5 * time.Millisecond)
	}
	if !ok {
		t.Fatalf("media change not in PAPPL 2 s after the hold released: %+v", fake.Printers())
	}
}

// The agent keeps one PAPPL client per system URL, so a queue settled on the
// only listed, lesser scheme asks Find-Devices once, not every cycle.
func TestQueueLesserSchemeAsksFindDevicesOnce(t *testing.T) {
	fake, url := newPAPPL(t)
	q := queue(url, "iso_a4_210x297mm")
	q.Schemes = []string{"hp", "usb"}
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{q}})
	p.hold = time.Minute
	core := NewCore("pod", hpInventory())
	start(t, core, p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	cycles(t, core, p, 3)
	if n := fake.FindDevicesCalls(); n != 1 {
		t.Errorf("Find-Devices calls = %d, want 1", n)
	}
}

// Two printer applications get a client each; each is asked Find-Devices once.
func TestTwoAppsAskFindDevicesOnceEach(t *testing.T) {
	fakeA, urlA := newPAPPL(t)
	fakeB, urlB := newPAPPL(t)
	a, b := queue(urlA, "iso_a4_210x297mm"), queue(urlB, "iso_a4_210x297mm")
	b.ID, b.Name = "other", "Other"
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{a, b}})
	p.hold = time.Minute
	core := NewCore("pod", hpInventory())
	start(t, core, p.report)
	waitReport(t, p.reports, "both queues ok", func(r device.AgentReport) bool { return queuesOK(r, "printer", "other") })
	cycles(t, core, p, 3)
	for name, fake := range map[string]*papplfake.System{"A": fakeA, "B": fakeB} {
		if n := fake.FindDevicesCalls(); n != 1 {
			t.Errorf("app %s: Find-Devices calls = %d, want 1", name, n)
		}
		if ps := fake.Printers(); len(ps) != 1 {
			t.Errorf("app %s: printers = %+v, want one", name, ps)
		}
	}
}

// The sim maps the controller's fixed system URI to its fake's random port,
// and a re-Apply moves the fake and wakes the agent: it follows with a new
// client and moves its PAPPL watch.
func TestSystemURLHook(t *testing.T) {
	fake1, url1 := newPAPPL(t)
	fake2, url2 := newPAPPL(t)
	var mu sync.Mutex
	target := url1
	sys := device.PAPPLSystemURI(8005)
	core := NewCore("pod", hpInventory())
	core.SystemURL = func(u string) string {
		mu.Lock()
		defer mu.Unlock()
		if u != sys {
			return ""
		}
		return target
	}
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(sys, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, core, p.report)
	waitReport(t, p.reports, "queue ok on the first fake", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	if len(fake1.Printers()) != 1 {
		t.Fatalf("first fake printers = %+v, want one", fake1.Printers())
	}
	eventually(t, "the watch on the first fake", func() bool { return fake1.Subscriptions() == 1 })

	mu.Lock()
	target = url2
	mu.Unlock()
	core.Wake()
	waitReport(t, p.reports, "queue ok on the second fake", func(r device.AgentReport) bool {
		return queuesOK(r, "printer") && len(fake2.Printers()) == 1
	})
	eventually(t, "the watch moved to the second fake", func() bool { return fake1.Subscriptions() == 0 && fake2.Subscriptions() == 1 })
	cycles(t, core, p, 3)
	if n1, n2 := fake1.FindDevicesCalls(), fake2.FindDevicesCalls(); n1 != 1 || n2 != 1 {
		t.Errorf("Find-Devices calls = %d, %d, want 1 on each fake", n1, n2)
	}
}

func TestQueueReconcileError(t *testing.T) {
	_, url := newPAPPL(t)
	q := queue(url, "iso_a4_210x297mm")
	q.DeviceURI, q.Driver = "ipp://127.0.0.1:1/ipp/print", "hp_laserjet_1020" // the fake only takes cups: URIs
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{q}})
	start(t, NewCore("pod", hpInventory()), p.report)
	r := waitReport(t, p.reports, "queue error", func(r device.AgentReport) bool { return len(r.Queues) == 1 })
	if q := r.Queues[0]; q.ID != "printer" || q.State != device.QueueError || q.Message == "" {
		t.Errorf("queue result = %+v, want an error with a message", q)
	}
}

// A queue without a system URI, or one the hook cannot translate, is an error
// beside the others, and the loop keeps going.
func TestQueueWithoutSystemURI(t *testing.T) {
	_, url := newPAPPL(t)
	none, unknown, ok := queue("", "iso_a4_210x297mm"), queue("ipp://127.0.0.1:1/ipp/system", "iso_a4_210x297mm"), queue(url, "iso_a4_210x297mm")
	none.ID, unknown.ID, unknown.Name = "none", "unknown", "Unknown"
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{none, unknown, ok}})
	core := NewCore("pod", hpInventory())
	core.SystemURL = func(u string) string {
		if u == url {
			return u
		}
		return ""
	}
	start(t, core, p.report)
	for i := range 3 {
		r := waitReport(t, p.reports, "queues", func(r device.AgentReport) bool { return len(r.Queues) == 3 && r.Queues[2].State == device.QueueOK })
		for j, id := range []string{"none", "unknown"} {
			if q := r.Queues[j]; q.ID != id || q.State != device.QueueError || q.Message != MsgNoSystemURI {
				t.Fatalf("report %d queue %d = %+v, want %s", i, j, q, MsgNoSystemURI)
			}
		}
	}
}

// newRunUSB is newRun with the real USB source swapped for an injected fake,
// so tests never depend on the host's uevents.
func newRunUSB(t *testing.T, cfg Config) (*Core, usbEvents) {
	t.Helper()
	core, _, err := newRun(testConfig(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	if core.USBEvents == nil {
		t.Fatal("newRun set no USB events")
	}
	ev := make(usbEvents)
	core.USBEvents = ev.run
	return core, ev
}

func TestDeviceVanishes(t *testing.T) {
	root, printerDir := sysfs(t)
	core, ev := newRunUSB(t, Config{PanelURL: "http://unused", Token: "unused", SysRoot: root})
	p := newPlane(device.DesiredState{})
	p.hold = time.Minute
	start(t, core, p.report)
	hasPrinter := func(r device.AgentReport) bool {
		return slices.ContainsFunc(r.Attached, func(d device.USBDevice) bool { return d.VendorID == "03f0" })
	}
	r := waitReport(t, p.reports, "printer attached", hasPrinter)
	if len(r.Inventory.Devices) != 2 {
		t.Errorf("inventory = %+v, want the probed devices", r.Inventory.Devices)
	}
	if err := os.RemoveAll(printerDir); err != nil {
		t.Fatal(err)
	}
	ev.fire(t) // no heartbeat or timer re-reads sysfs: only the event does
	r = waitReport(t, p.reports, "printer gone from attached", func(r device.AgentReport) bool { return r.Attached != nil && !hasPrinter(r) })
	if len(r.Inventory.Devices) != 2 || len(r.Attached) != 1 {
		t.Errorf("inventory = %+v, attached = %+v, want the inventory unchanged and only the keyboard attached", r.Inventory.Devices, r.Attached)
	}
}

// A replugged printer shows at its new address in Attached; the usbfs nodes
// found at start are reported.
func TestAttachedReported(t *testing.T) {
	root, printerDir := sysfs(t)
	dev := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dev, "bus", "usb", "001"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dev, "bus", "usb", "001", "005"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	core, ev := newRunUSB(t, Config{PanelURL: "x", Token: "x", SysRoot: root, DevRoot: dev})
	p := newPlane(device.DesiredState{})
	p.hold = time.Minute
	start(t, core, p.report)
	printerAt := func(r device.AgentReport, addr int) bool {
		return slices.ContainsFunc(r.Attached, func(d device.USBDevice) bool { return d.VendorID == "03f0" && d.Address == addr })
	}
	r := waitReport(t, p.reports, "printer at address 5", func(r device.AgentReport) bool { return printerAt(r, 5) })
	if len(r.Attached) != 2 || !reflect.DeepEqual(r.ProbeNodes, []string{"001/005"}) {
		t.Errorf("attached = %+v, probe nodes = %q, want both devices and [001/005]", r.Attached, r.ProbeNodes)
	}
	if err := os.WriteFile(filepath.Join(printerDir, "devnum"), []byte("6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ev.fire(t)
	waitReport(t, p.reports, "printer at address 6", func(r device.AgentReport) bool { return printerAt(r, 6) })
}

// An event reaches the control plane at once: a USB event cancels the held
// report and the next one carries the new Attached list.
func TestUSBEventCancelsHold(t *testing.T) {
	var mu sync.Mutex
	attached := []device.USBDevice{}
	core := NewCore("pod", device.Inventory{})
	core.Attached = func() []device.USBDevice {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(attached)
	}
	ev := make(usbEvents)
	core.USBEvents = ev.run
	p := newPlane(device.DesiredState{})
	p.hold = time.Minute
	start(t, core, p.report)
	eventually(t, "a held report", p.holding)

	mu.Lock()
	attached = []device.USBDevice{hpDevice()}
	mu.Unlock()
	ev.fire(t)
	select {
	case r := <-waitFor(t, p.reports, func(r device.AgentReport) bool { return len(r.Attached) == 1 }):
		_ = r
	case <-time.After(2 * time.Second):
		t.Fatal("no report with the new device within 2 s")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancelled != 1 {
		t.Errorf("cancelled holds = %d, want 1", p.cancelled)
	}
}

// waitFor forwards the first report that satisfies ok.
func waitFor(t *testing.T, ch <-chan device.AgentReport, ok func(device.AgentReport) bool) <-chan device.AgentReport {
	t.Helper()
	out := make(chan device.AgentReport, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case r := <-ch:
				if ok(r) {
					out <- r
					return
				}
			}
		}
	}()
	return out
}

// Idle: once settled, heartbeats re-send the last report and touch nothing:
// no Get-Printers, no Set, no sysfs read, no Browse restart.
func TestIdleHeartbeats(t *testing.T) {
	fake, url, o := newPAPPLWith(t, hpOptions())
	var attachedCalls, browseCalls atomic.Int32
	core := NewCore("pod", hpInventory())
	core.Attached = func() []device.USBDevice { attachedCalls.Add(1); return []device.USBDevice{hpDevice()} }
	core.Browse = func(ctx context.Context, _ []string, update func([]device.DNSSDService)) error {
		browseCalls.Add(1)
		update([]device.DNSSDService{})
		<-ctx.Done()
		return ctx.Err()
	}
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}, Browse: device.BrowseTypes})
	p.hold = testWait
	start(t, core, p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	settled(t, fake, o)

	printers, sets, attached, browses := o.count(goipp.OpGetPrinters), fake.SetCalls(), attachedCalls.Load(), browseCalls.Load()
	for len(p.reports) > 0 {
		<-p.reports
	}
	first := waitReport(t, p.reports, "a heartbeat", func(device.AgentReport) bool { return true })
	for range 5 {
		waitReport(t, p.reports, "a heartbeat", func(device.AgentReport) bool { return true })
	}
	if got := o.count(goipp.OpGetPrinters); got != printers {
		t.Errorf("Get-Printers grew from %d to %d over heartbeats", printers, got)
	}
	if got := fake.SetCalls(); got != sets || sets != 1 {
		t.Errorf("Set-Printer-Attributes calls %d then %d, want 1", sets, got)
	}
	if got := attachedCalls.Load(); got != attached {
		t.Errorf("Attached calls grew from %d to %d over heartbeats", attached, got)
	}
	if got := browseCalls.Load(); got != browses || browses != 1 {
		t.Errorf("Browse calls %d then %d, want 1", browses, got)
	}
	if first.Seq == 0 || !first.Wait {
		t.Errorf("heartbeat seq %d wait %v, want a held report with a seq", first.Seq, first.Wait)
	}
}

// A USB event that leaves the attached list as it was (another device, the
// bind's own event) reports, but reconciles no queue.
func TestUSBEventSameDevices(t *testing.T) {
	fake, url, o := newPAPPLWith(t, hpOptions())
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	core := NewCore("pod", hpInventory())
	core.Attached = func() []device.USBDevice { return []device.USBDevice{hpDevice()} }
	ev := make(usbEvents)
	core.USBEvents = ev.run
	start(t, core, p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	settled(t, fake, o)
	before := o.count(goipp.OpGetPrinters)
	eventually(t, "a held report", p.holding)
	for len(p.reports) > 0 {
		<-p.reports
	}
	ev.fire(t)
	waitReport(t, p.reports, "the cycle after the event", func(device.AgentReport) bool { return true })
	if got := o.count(goipp.OpGetPrinters); got != before {
		t.Errorf("Get-Printers %d after a USB event with the same devices, want %d", got, before)
	}
}

// Exported Wake reconciles even when nothing changed.
func TestWakeReconciles(t *testing.T) {
	fake, url, o := newPAPPLWith(t, hpOptions())
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	core := NewCore("pod", hpInventory())
	start(t, core, p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	settled(t, fake, o)
	before := o.count(goipp.OpGetPrinters)
	cycles(t, core, p, 1)
	if got := o.count(goipp.OpGetPrinters); got != before+1 {
		t.Errorf("Get-Printers %d after Wake, want %d", got, before+1)
	}
	core.Wake()
	core.Wake() // never blocks
}

// A queue deleted in PAPPL's web UI comes back through the PAPPL watch, long
// before any heartbeat or retry.
func TestQueueDeletedExternallyComesBack(t *testing.T) {
	fake, url, o := newPAPPLWith(t, hpOptions())
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, NewCore("pod", hpInventory()), p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	settled(t, fake, o)
	fake.DeleteExternally("Printer")
	if n := len(fake.Printers()); n != 0 {
		t.Fatalf("printers after DeleteExternally = %d", n)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(fake.Printers()) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("queue not re-created within 3 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The agent's own Set on a value PAPPL normalizes triggers config-changed
// events, but the Set is not repeated.
func TestSelfTriggerBounded(t *testing.T) {
	o := hpOptions()
	o.ReadBack = map[string]string{"media-default": "na_letter_8.5x11in"}
	fake, url, ops := newPAPPLWith(t, o)
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, NewCore("pod", hpInventory()), p.report)
	waitReport(t, p.reports, "a queue result", func(r device.AgentReport) bool { return len(r.Queues) == 1 && r.Queues[0].PrinterURI != "" })
	settled(t, fake, ops)
	if n := fake.SetCalls(); n != 1 {
		t.Errorf("Set-Printer-Attributes calls = %d, want 1", n)
	}
}

// recordAfter replaces core.after: it records every wait and never fires.
func recordAfter(core *Core) func() []time.Duration {
	var mu sync.Mutex
	var waits []time.Duration
	core.after = func(d time.Duration) <-chan time.Time {
		mu.Lock()
		defer mu.Unlock()
		waits = append(waits, d)
		return nil
	}
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(waits)
	}
}

// A pending queue retries only while its device counts as present.
func TestPendingRetryByPresence(t *testing.T) {
	keyboard := device.USBDevice{VendorID: "046d", ProductID: "c31c"}
	t.Run("absent key: no timer, a USB add asks Find-Devices again", func(t *testing.T) {
		fake, url, _ := newPAPPLWith(t, papplfake.Options{}) // lists no device: pending
		var mu sync.Mutex
		attached := []device.USBDevice{keyboard}
		core := NewCore("pod", hpInventory())
		core.Attached = func() []device.USBDevice {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(attached)
		}
		ev := make(usbEvents)
		core.USBEvents = ev.run
		waits := recordAfter(core)
		p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
		p.hold = time.Minute
		start(t, core, p.report)
		waitReport(t, p.reports, "queue pending", func(r device.AgentReport) bool {
			return len(r.Queues) == 1 && r.Queues[0].State == device.QueuePending
		})
		eventually(t, "the PAPPL watch", func() bool { return fake.Subscriptions() == 1 })
		eventually(t, "a held report", p.holding)
		if w := waits(); len(w) != 0 {
			t.Errorf("waits = %v, want no retry timer", w)
		}
		if n := fake.FindDevicesCalls(); n != 1 {
			t.Fatalf("Find-Devices calls = %d, want 1", n)
		}

		mu.Lock()
		attached = []device.USBDevice{keyboard, hpDevice()}
		mu.Unlock()
		ev.fire(t)
		eventually(t, "Find-Devices after the USB add", func() bool { return fake.FindDevicesCalls() == 2 })
		eventually(t, "the 30 s retry", func() bool { return slices.Contains(waits(), pendingRetry) })
		time.Sleep(300 * time.Millisecond)
		if n := fake.FindDevicesCalls(); n != 2 {
			t.Errorf("Find-Devices calls = %d, want 2", n)
		}
	})
	t.Run("zero key: a 30 s timer", func(t *testing.T) {
		_, url, _ := newPAPPLWith(t, papplfake.Options{})
		core := NewCore("pod", hpInventory())
		core.Attached = func() []device.USBDevice { return []device.USBDevice{keyboard} }
		waits := recordAfter(core)
		q := queue(url, "iso_a4_210x297mm")
		q.Device = device.USBDevice{DeviceID: hpID}
		p := newPlane(device.DesiredState{Queues: []device.QueueSpec{q}})
		p.hold = time.Minute
		start(t, core, p.report)
		waitReport(t, p.reports, "queue pending", func(r device.AgentReport) bool {
			return len(r.Queues) == 1 && r.Queues[0].State == device.QueuePending
		})
		if w := waits(); len(w) == 0 || w[0] != pendingRetry {
			t.Errorf("waits = %v, want a %v retry", w, pendingRetry)
		}
	})
}

// PAPPL refusing connections at start: the watch keeps subscribing, and its
// first subscription reconciles without waiting for the queue retry.
func TestSubscribeAfterRefusedReconciles(t *testing.T) {
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	core := NewCore("pod", hpInventory())
	waits := recordAfter(core) // the queue retry never fires
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue("ipp://"+addr+"/ipp/system", "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, core, p.report)
	waitReport(t, p.reports, "queue error", func(r device.AgentReport) bool {
		return len(r.Queues) == 1 && r.Queues[0].State == device.QueueError
	})
	if w := waits(); len(w) == 0 || w[0] != time.Second {
		t.Errorf("waits = %v, want the 1 s queue retry", w)
	}

	l, err = lc.Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Skipf("port %s taken meanwhile: %v", addr, err)
	}
	srv := httptest.NewUnstartedServer(papplfake.New(hpOptions()))
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
}

func TestBackoff(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // unreachable
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	core, report, err := newRun(testConfig(t, Config{PanelURL: srv.URL, TokenFile: tokenFile}))
	if err != nil {
		t.Fatal(err)
	}
	core.USBEvents = nil

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	core.after = func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		if len(waits) == 8 {
			cancel()
		}
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	_ = core.Loop(ctx, func(ctx context.Context, r device.AgentReport) (device.DesiredState, error) {
		ds, err := report(ctx, r)
		if err == nil {
			t.Error("report to a closed server succeeded")
		}
		return ds, err
	})
	s := time.Second
	want := []time.Duration{s, 2 * s, 4 * s, 8 * s, 16 * s, 30 * s, 30 * s, 30 * s}
	if !reflect.DeepEqual(waits, want) {
		t.Errorf("waits = %v, want %v", waits, want)
	}

	// After a success, an answer at once (an old control plane) waits out
	// AgentWait before the heartbeat; a changed desired state runs at once.
	p := newPlane(device.DesiredState{})
	core = NewCore("pod", device.Inventory{})
	waits = nil
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	n := 0
	core.after = func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	_ = core.Loop(ctx2, func(ctx context.Context, r device.AgentReport) (device.DesiredState, error) {
		n++
		switch n {
		case 1:
			return device.DesiredState{}, errors.New("down")
		case 4:
			cancel2()
		}
		return p.report(ctx, r)
	})
	if len(waits) != 2 || waits[0] != s || waits[1] <= device.AgentWait-s || waits[1] > device.AgentWait {
		t.Errorf("waits = %v, want 1 s backoff, then about %v before the heartbeat", waits, device.AgentWait)
	}
}

func TestBrowse(t *testing.T) {
	var mu sync.Mutex
	var seen [][]string
	svc := device.DNSSDService{Type: device.ServiceIPP, Name: "Printer", Host: "node.local", Port: 631, TXT: map[string]string{"rp": "ipp/print"}}
	custom := []string{"_custom._tcp"}
	core := NewCore("pod", device.Inventory{})
	core.Browse = func(ctx context.Context, types []string, update func([]device.DNSSDService)) error {
		mu.Lock()
		seen = append(seen, types)
		mu.Unlock()
		if slices.Equal(types, custom) {
			update([]device.DNSSDService{svc})
		}
		<-ctx.Done()
		return ctx.Err()
	}
	p := newPlane(device.DesiredState{Browse: custom})
	p.hold = time.Minute
	start(t, core, p.report)

	r := waitReport(t, p.reports, "first", func(device.AgentReport) bool { return true })
	if r.Services == nil || len(r.Services) != 0 {
		t.Errorf("before any update: services = %#v, want [] and the report still sent", r.Services)
	}
	waitReport(t, p.reports, "services", func(r device.AgentReport) bool { return len(r.Services) == 1 && r.Services[0].Name == "Printer" })
	mu.Lock()
	defer mu.Unlock()
	// Each Browse runs in its own goroutine, so the two calls may record in either order.
	count := func(want []string) int {
		n := 0
		for _, ty := range seen {
			if slices.Equal(ty, want) {
				n++
			}
		}
		return n
	}
	if len(seen) != 2 || count(device.BrowseTypes) != 1 || count(custom) != 1 {
		t.Errorf("browsed types = %v, want BrowseTypes once before the first desired state and the desired Browse once", seen)
	}
}

// Browse returns only on a lost bus: that ends Loop with its error.
func TestBrowseErrorEndsLoop(t *testing.T) {
	lost := errors.New("bus connection lost")
	core := NewCore("pod", device.Inventory{})
	core.agentWait = testWait
	core.Browse = func(context.Context, []string, func([]device.DNSSDService)) error { return lost }
	// The desired state keeps the same types: an empty Browse would cancel the
	// first Browse before its error lands, and nothing would end Loop.
	p := newPlane(device.DesiredState{Browse: device.BrowseTypes})
	p.hold = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := core.Loop(ctx, p.report); !errors.Is(err, lost) {
		t.Fatalf("Loop = %v, want %v", err, lost)
	}
	if ctx.Err() != nil {
		t.Fatal("Loop ended by the test deadline")
	}
	// A cancelled ctx is no error.
	core = NewCore("pod", device.Inventory{})
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if err := core.Loop(ctx2, p.report); err != nil {
		t.Errorf("Loop after cancel = %v, want nil", err)
	}
}

// stageCounter counts cycles: Core calls Stage once per cycle.
func stageCounter(core *Core) *atomic.Int32 {
	var n atomic.Int32
	core.Stage = func(context.Context, []device.EULARef) []device.EULAText { n.Add(1); return nil }
	return &n
}

// heartbeats waits for n more reports.
func heartbeats(t *testing.T, p *plane, n int) {
	t.Helper()
	for len(p.reports) > 0 {
		<-p.reports
	}
	for range n {
		waitReport(t, p.reports, "a heartbeat", func(device.AgentReport) bool { return true })
	}
}

// Without PAPPL subscriptions a heartbeat re-checks nothing; a Wake reconciles.
func TestNoSubscriptionsNoHeartbeatRecheck(t *testing.T) {
	o := hpOptions()
	o.NoSubscriptions = true
	fake, url, ops := newPAPPLWith(t, o)
	core := NewCore("pod", hpInventory())
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = testWait
	start(t, core, p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	heartbeats(t, p, 2)
	n := ops.count(goipp.OpGetPrinters)
	fake.DeleteExternally("Printer")
	heartbeats(t, p, 5)
	if got := ops.count(goipp.OpGetPrinters); got != n || len(fake.Printers()) != 0 {
		t.Fatalf("Get-Printers %d -> %d, printers %d over heartbeats; want no re-check", n, got, len(fake.Printers()))
	}
	core.Wake()
	eventually(t, "the queue re-created after Wake", func() bool { return len(fake.Printers()) == 1 })
}

// With the USB event source down the report says so; a heartbeat re-reads
// the attached list and runs a cycle only when it changed, which reconciles
// every queue; a Recheck re-reads at once.
func TestUSBSourceFailed(t *testing.T) {
	setup := func(t *testing.T, hold time.Duration) (*Core, *plane, *ops, *atomic.Int32, func([]device.USBDevice)) {
		t.Helper()
		_, url, o := newPAPPLWith(t, hpOptions())
		var mu sync.Mutex
		attached := []device.USBDevice{}
		core := NewCore("pod", hpInventory())
		core.Attached = func() []device.USBDevice {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(attached)
		}
		core.USBEvents = func(context.Context, func()) error { return errors.New("no netlink here") }
		cycles := stageCounter(core)
		p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
		p.hold = hold
		start(t, core, p.report)
		waitReport(t, p.reports, "queue ok and the fallback message", func(r device.AgentReport) bool {
			return queuesOK(r, "printer") && r.Message == msgUSBFallback
		})
		return core, p, o, cycles, func(d []device.USBDevice) { mu.Lock(); attached = d; mu.Unlock() }
	}
	t.Run("heartbeat", func(t *testing.T) {
		_, p, o, cycles, set := setup(t, testWait)
		heartbeats(t, p, 2)
		n, c := o.count(goipp.OpGetPrinters), cycles.Load()
		heartbeats(t, p, 5)
		if got := cycles.Load(); got != c {
			t.Errorf("cycles %d -> %d over heartbeats with the same attached list, want none", c, got)
		}
		set([]device.USBDevice{hpDevice()})
		waitReport(t, p.reports, "the new device", func(r device.AgentReport) bool { return len(r.Attached) == 1 })
		if got := o.count(goipp.OpGetPrinters); got <= n {
			t.Errorf("Get-Printers %d after a changed list, want more than %d", got, n)
		}
	})
	t.Run("recheck", func(t *testing.T) {
		_, p, _, _, set := setup(t, time.Minute)
		eventually(t, "a held report", p.holding)
		set([]device.USBDevice{hpDevice()})
		p.set(func(p *plane) { p.desired.Recheck++ })
		select {
		case <-waitFor(t, p.reports, func(r device.AgentReport) bool { return len(r.Attached) == 1 }):
		case <-time.After(2 * time.Second):
			t.Fatal("a Recheck did not re-read the attached list")
		}
	})
}

// A Recheck change calls Recheck and reprobes every device; report recovery
// calls Recheck once.
func TestRecheck(t *testing.T) {
	var rechecks atomic.Int32
	var mu sync.Mutex
	var alls []bool
	core := NewCore("pod", device.Inventory{})
	core.Recheck = func() { rechecks.Add(1) }
	core.Reprobe = func(prev device.Inventory, _ []device.USBDevice, all bool) device.Inventory {
		mu.Lock()
		alls = append(alls, all)
		mu.Unlock()
		return prev
	}
	core.minBackoff, core.maxBackoff = time.Millisecond, time.Millisecond
	p := newPlane(device.DesiredState{})
	p.err = errors.New("panel away")
	p.hold = time.Minute
	start(t, core, p.report)
	waitReport(t, p.reports, "a failed report", func(device.AgentReport) bool { return true })
	waitReport(t, p.reports, "another failed report", func(device.AgentReport) bool { return true })
	if n := rechecks.Load(); n != 0 {
		t.Fatalf("Recheck calls while failing = %d", n)
	}
	p.set(func(p *plane) { p.err = nil })
	eventually(t, "a held report", p.holding)
	if n := rechecks.Load(); n != 1 {
		t.Errorf("Recheck calls after recovery = %d, want 1", n)
	}
	p.set(func(p *plane) { p.desired.Recheck = 7 })
	eventually(t, "Recheck on the change", func() bool { return rechecks.Load() == 2 })
	eventually(t, "a full reprobe", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Equal(alls, []bool{true})
	})
}

// A change of Activity alone is passed on and reported at once, without a
// cycle.
func TestActivityOnlyNoCycle(t *testing.T) {
	fake, url, o := newPAPPLWith(t, hpOptions())
	core := NewCore("pod", hpInventory())
	cycles := stageCounter(core)
	got := make(chan []device.Activity, 10)
	core.Activity = func(a []device.Activity) { got <- a }
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, core, p.report)
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	settled(t, fake, o)
	eventually(t, "a held report", p.holding)
	<-got // the first desired state
	c, n := cycles.Load(), o.count(goipp.OpGetPrinters)
	act := []device.Activity{{Kind: device.ActivityUpload, ID: "printer"}}
	p.set(func(p *plane) { p.desired.Activity = act })
	select {
	case a := <-got:
		if !reflect.DeepEqual(a, act) {
			t.Errorf("Activity got %+v, want %+v", a, act)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Activity not called")
	}
	version := p.answer().Version
	waitReport(t, p.reports, "the new desired version", func(r device.AgentReport) bool { return r.DesiredVersion == version })
	eventually(t, "held again", p.holding)
	if cycles.Load() != c || o.count(goipp.OpGetPrinters) != n {
		t.Errorf("cycles %d -> %d, Get-Printers %d -> %d after an activity-only change; want none", c, cycles.Load(), n, o.count(goipp.OpGetPrinters))
	}
}

// LocalEvents re-send the report with the new local status and reconcile
// nothing; ServiceEvents reconcile every queue.
func TestLocalAndServiceEvents(t *testing.T) {
	fake, url, o := newPAPPLWith(t, hpOptions())
	core := NewCore("pod", hpInventory())
	local, svc := make(usbEvents), make(usbEvents)
	core.LocalEvents, core.ServiceEvents = local.run, svc.run
	var msg atomic.Value
	msg.Store("starting")
	core.Local = func() LocalStatus {
		return LocalStatus{Phase: device.PhasePending, Message: msg.Load().(string), Ports: device.Ports{IPP: 9001}, ReachAddress: "192.0.2.1"}
	}
	var desired atomic.Int32
	core.Desired = func(ds *device.DesiredState, _ []device.USBDevice, q []device.QueueResult, _ []device.DNSSDService) {
		if ds != nil && len(q) == 1 {
			desired.Add(1)
		}
	}
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, core, p.report)
	r := waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	if r.Phase != device.PhasePending || r.Ports.IPP != 9001 || r.ReachAddress != "192.0.2.1" || r.Drains == nil || r.USBDenied == nil {
		t.Errorf("report local status = %+v", r)
	}
	settled(t, fake, o)
	eventually(t, "Desired called with the queues", func() bool { return desired.Load() > 0 })
	n := o.count(goipp.OpGetPrinters)
	msg.Store("downloading driver ps (35 %)")
	local.fire(t)
	waitReport(t, p.reports, "the new message", func(r device.AgentReport) bool { return r.Message == "downloading driver ps (35 %)" })
	if got := o.count(goipp.OpGetPrinters); got != n {
		t.Errorf("Get-Printers %d -> %d after a local event, want none", n, got)
	}
	svc.fire(t)
	eventually(t, "a reconcile after a service event", func() bool { return o.count(goipp.OpGetPrinters) > n })
}

// A gated queue is an error with the gate's message, and PAPPL is never
// asked; Hold reaches Reconcile.
func TestGateAndHold(t *testing.T) {
	fake, url, o := newPAPPLWith(t, hpOptions())
	core := NewCore("pod", hpInventory())
	var gated atomic.Bool
	gated.Store(true)
	core.Gate = func(device.QueueSpec) string {
		if gated.Load() {
			return "driver ps is downloading"
		}
		return ""
	}
	var held atomic.Int32
	core.Hold = func(id string) bool {
		if id == "printer" {
			held.Add(1)
		}
		return false
	}
	p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
	p.hold = time.Minute
	start(t, core, p.report)
	r := waitReport(t, p.reports, "a queue result", func(r device.AgentReport) bool { return len(r.Queues) == 1 })
	if q := r.Queues[0]; q.State != device.QueueError || q.Message != "driver ps is downloading" {
		t.Errorf("gated queue = %+v", q)
	}
	if n := o.count(goipp.OpGetPrinters); n != 0 || fake.Subscriptions() != 0 {
		t.Errorf("Get-Printers %d, subscriptions %d for a gated queue, want none", n, fake.Subscriptions())
	}
	gated.Store(false)
	core.Wake()
	waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
	if held.Load() == 0 {
		t.Error("Hold never asked")
	}
}

// fakeClaims is an injected Core.Claimed and Core.WatchNodes.
type fakeClaims struct {
	mu      sync.Mutex
	held    map[string]bool
	watched [][]string
	changed func(string)
}

func (f *fakeClaims) claimed(node string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held[node]
}

func (f *fakeClaims) watch(_ context.Context, nodes []string, changed func(string)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watched = append(f.watched, nodes)
	f.changed = changed
	return nil
}

// event sets node's claim and delivers one node event.
func (f *fakeClaims) event(node string, held bool) {
	f.mu.Lock()
	f.held[node] = held
	ch := f.changed
	f.mu.Unlock()
	ch(node)
}

func (f *fakeClaims) watches() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.watched)
}

// manualAfter replaces core.after with timers the test fires.
func manualAfter(core *Core) (waits func() []time.Duration, fire func()) {
	var mu sync.Mutex
	var ds []time.Duration
	var chs []chan time.Time
	core.after = func(d time.Duration) <-chan time.Time {
		mu.Lock()
		defer mu.Unlock()
		ch := make(chan time.Time, 1)
		ds, chs = append(ds, d), append(chs, ch)
		return ch
	}
	return func() []time.Duration {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(ds)
		}, func() {
			mu.Lock()
			defer mu.Unlock()
			chs[len(chs)-1] <- time.Time{}
		}
}

// A27: claims on the usbfs node of a pending queue whose device is present.
func TestClaimReleased(t *testing.T) {
	const node = "001/005"
	plugged := hpDevice()
	plugged.Bus, plugged.Address = 1, 5
	setup := func(t *testing.T, o papplfake.Options, held bool) (*papplfake.System, *ops, *fakeClaims, *plane, func() []time.Duration, func()) {
		t.Helper()
		fake, url, ops := newPAPPLWith(t, o)
		core := NewCore("pod", hpInventory())
		core.Attached = func() []device.USBDevice { return []device.USBDevice{plugged} }
		f := &fakeClaims{held: map[string]bool{node: held}}
		core.Claimed, core.WatchNodes = f.claimed, f.watch
		waits, fire := manualAfter(core)
		p := newPlane(device.DesiredState{Queues: []device.QueueSpec{queue(url, "iso_a4_210x297mm")}})
		p.hold = time.Minute
		start(t, core, p.report)
		return fake, ops, f, p, waits, fire
	}
	pending := func(r device.AgentReport) bool { return len(r.Queues) == 1 && r.Queues[0].State == device.QueuePending }

	t.Run("a released claim reconciles at once, once per pending episode", func(t *testing.T) {
		fake, _, f, p, waits, fire := setup(t, papplfake.Options{}, true)
		waitReport(t, p.reports, "queue pending", pending)
		eventually(t, "the node watched", func() bool { w := f.watches(); return len(w) == 1 && slices.Equal(w[0], []string{node}) })
		eventually(t, "a held report", p.holding)
		if n := fake.FindDevicesCalls(); n != 1 {
			t.Fatalf("Find-Devices calls = %d, want 1", n)
		}
		f.event(node, false)
		eventually(t, "Find-Devices after the release, inside findBackoff", func() bool { return fake.FindDevicesCalls() == 2 })
		eventually(t, "the release's K7 timer", func() bool { return len(waits()) >= 2 })
		if w := waits(); len(w) < 2 || slices.ContainsFunc(w, func(d time.Duration) bool { return d != pendingRetry }) {
			t.Errorf("waits = %v, want only K7 retries, the release's among them", w)
		}
		// Released: no new watch, and another claim and close do nothing.
		eventually(t, "a held report", p.holding)
		f.event(node, true)
		f.event(node, false)
		time.Sleep(400 * time.Millisecond)
		if n, w := fake.FindDevicesCalls(), len(f.watches()); n != 2 || w != 1 {
			t.Fatalf("after a second release: Find-Devices %d, watches %d; want 2 and 1", n, w)
		}
		// K7 fires: the node is a candidate again.
		f.mu.Lock()
		f.held[node] = true
		f.mu.Unlock()
		fire()
		eventually(t, "the node watched again", func() bool { return len(f.watches()) == 2 })
		eventually(t, "a held report", p.holding)
		f.event(node, false)
		eventually(t, "Find-Devices after the next release", func() bool { return fake.FindDevicesCalls() == 3 })
	})
	t.Run("a close while the claim remains does nothing", func(t *testing.T) {
		fake, _, f, p, _, _ := setup(t, papplfake.Options{}, true)
		waitReport(t, p.reports, "queue pending", pending)
		eventually(t, "the node watched", func() bool { return len(f.watches()) == 1 })
		eventually(t, "a held report", p.holding)
		for len(p.reports) > 0 {
			<-p.reports
		}
		f.event(node, true)
		waitReport(t, p.reports, "the cycle after the event", func(device.AgentReport) bool { return true })
		if n := fake.FindDevicesCalls(); n != 1 {
			t.Errorf("Find-Devices calls = %d, want 1", n)
		}
	})
	t.Run("a close on a node with no claim at the last scan does nothing; K7 still fires", func(t *testing.T) {
		fake, ops, f, p, waits, fire := setup(t, papplfake.Options{}, false)
		waitReport(t, p.reports, "queue pending", pending)
		eventually(t, "the node watched", func() bool { return len(f.watches()) == 1 })
		eventually(t, "a held report", p.holding)
		f.event(node, false)
		time.Sleep(400 * time.Millisecond)
		// Get-Printers is not counted here: the agent's own startup cycles can
		// still run one. A release would show as a second Find-Devices.
		if n, w := fake.FindDevicesCalls(), len(f.watches()); n != 1 || w != 1 {
			t.Fatalf("after an unclaimed close: Find-Devices %d, watches %d; want 1 and 1", n, w)
		}
		n := ops.count(goipp.OpGetPrinters)
		if w := waits(); len(w) == 0 || slices.ContainsFunc(w, func(d time.Duration) bool { return d != pendingRetry }) {
			t.Fatalf("waits = %v, want the K7 retry", w)
		}
		fire()
		eventually(t, "the K7 reconcile", func() bool { return ops.count(goipp.OpGetPrinters) > n })
	})
	t.Run("an ok queue is never watched", func(t *testing.T) {
		_, _, f, p, _, _ := setup(t, hpOptions(), true)
		waitReport(t, p.reports, "queue ok", func(r device.AgentReport) bool { return queuesOK(r, "printer") })
		eventually(t, "a held report", p.holding)
		if w := f.watches(); len(w) != 0 {
			t.Errorf("watches = %v, want none", w)
		}
	})
}

// fakeProc writes /proc entries: pid's exe link and a stat naming its parent.
func fakeProc(t *testing.T, root string, pid, parent int, comm, exe string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "fd"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (%s) S %d 1 1 0 -1", pid, comm, parent)
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAppProcess(t *testing.T) {
	apps := appNames(catalog.Default())
	if !slices.Contains(apps, "ps-printer-app") || slices.Contains(apps, "") {
		t.Fatalf("app names = %q", apps)
	}
	proc := t.TempDir()
	farm := "/data/drivers/gen-3/usr/local/bin/ps-printer-app"
	fakeProc(t, proc, 10, 1, "ps-printer-app", farm)
	fakeProc(t, proc, 11, 1, "ps-printer-app", farm+" (deleted)")
	fakeProc(t, proc, 13, 10, "ps-printer-app", farm) // the forked copy that execs a backend
	fakeProc(t, proc, 12, 13, "usb", "/usr/lib/cups/backend/usb")
	fakeProc(t, proc, 14, 12, "sh", "/usr/bin/dash")
	fakeProc(t, proc, 20, 1, "airsaned", "/usr/local/bin/airsaned")
	fakeProc(t, proc, 21, 1, "ipp-usb", "/usr/local/sbin/ipp-usb")
	fakeProc(t, proc, 22, 21, "a) b (c", "/usr/bin/dash")
	for pid, want := range map[int]bool{10: true, 11: true, 12: false, 20: false, 21: false} {
		if got := appProcess(proc, pid, apps); got != want {
			t.Errorf("appProcess(%d) = %v, want %v", pid, got, want)
		}
	}
	for pid, want := range map[int]bool{10: true, 11: true, 12: true, 14: true, 20: false, 21: false, 22: false, 99: false} {
		if got := fromApp(proc, pid, apps); got != want {
			t.Errorf("fromApp(%d) = %v, want %v", pid, got, want)
		}
	}
	if p, err := ppid(proc, 22); err != nil || p != 21 {
		t.Errorf("ppid of a command with spaces and parentheses = %d, %v; want 21", p, err)
	}

	// Claimed: a backend of the app holding the node is no claim; AirSane is.
	dev := t.TempDir()
	path := filepath.Join(dev, "bus", "usb", "001", "005")
	hold := func(pid int) {
		t.Helper()
		if err := os.Symlink(path, filepath.Join(proc, strconv.Itoa(pid), "fd", "3")); err != nil {
			t.Fatal(err)
		}
	}
	claimed, _ := claims(proc, dev, apps)
	hold(12)
	if claimed("001/005") {
		t.Error("the app's backend counts as a claim")
	}
	hold(20)
	if !claimed("001/005") {
		t.Error("AirSane holding the node is no claim")
	}
	if claimed("001/006") {
		t.Error("a node nobody holds is claimed")
	}
}

func TestReprober(t *testing.T) {
	root, printerDir := sysfs(t)
	reprobe := NewReprober(root, t.TempDir())
	all, err := usb.Enumerate(root)
	if err != nil {
		t.Fatal(err)
	}
	gone := device.USBDevice{VendorID: "dead", ProductID: "beef", DeviceID: "MFG:Gone;"}
	keyboard := all[0]
	keyboard.DeviceID = "kept"
	inv := reprobe(device.Inventory{Devices: []device.USBDevice{gone, keyboard}}, all, false)
	if len(inv.Devices) != 3 || inv.Devices[0].VendorID != "dead" || inv.Devices[1].DeviceID != "kept" || inv.Devices[2].VendorID != "03f0" {
		t.Errorf("new keys only: %+v, want the old devices as they were and the printer added", inv.Devices)
	}
	if err := os.RemoveAll(printerDir); err != nil {
		t.Fatal(err)
	}
	inv = reprobe(inv, all, true)
	if len(inv.Devices) != 1 || inv.Devices[0].VendorID != "046d" || inv.Devices[0].DeviceID != "" {
		t.Errorf("all: %+v, want a fresh probe (the keyboard alone)", inv.Devices)
	}
}
