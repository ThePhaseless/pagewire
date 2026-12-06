package drain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/ippnotify"
	"github.com/ThePhaseless/pagewire/internal/scanning"
)

const wait = 5 * time.Second

// fakeJobs is a JobSource with test-driven events and job lists.
type fakeJobs struct {
	mu       sync.Mutex
	jobs     []int
	err      error // ActiveJobs error
	watchErr error // WatchJobs returns it at once
	changed  func()
	watches  int
	reads    int
	sub      chan struct{} // closed once subscribed
}

func newJobs(jobs ...int) *fakeJobs { return &fakeJobs{jobs: jobs, sub: make(chan struct{})} }

func (f *fakeJobs) WatchJobs(ctx context.Context, changed func()) error {
	f.mu.Lock()
	f.watches++
	if f.watchErr != nil {
		f.mu.Unlock()
		return f.watchErr
	}
	f.changed = changed
	f.mu.Unlock()
	changed()
	close(f.sub)
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeJobs) ActiveJobs(ctx context.Context) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(f.jobs), f.err
}

func (f *fakeJobs) set(err error, jobs ...int) {
	f.mu.Lock()
	f.jobs, f.err = jobs, err
	f.mu.Unlock()
}

// event sends a job event, as a subscription's batch would.
func (f *fakeJobs) event(t *testing.T) {
	t.Helper()
	select {
	case <-f.sub:
	case <-time.After(wait):
		t.Fatal("never subscribed")
	}
	f.mu.Lock()
	c := f.changed
	f.mu.Unlock()
	c()
}

func (f *fakeJobs) counts() (watches, reads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.watches, f.reads
}

type fakeScan struct {
	mu    sync.Mutex
	state scanning.State
	err   error
}

func (f *fakeScan) Status(context.Context) (scanning.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, f.err
}

func (f *fakeScan) set(st scanning.State, err error) {
	f.mu.Lock()
	f.state, f.err = st, err
	f.mu.Unlock()
}

// harness runs one Wait with fakes and an injected deadline and ticker.
type harness struct {
	t        *testing.T
	tr       *Tracker
	jobs     map[string]*fakeJobs
	scans    map[string]*fakeScan
	deadline chan time.Time
	tick     chan time.Time
	mu       sync.Mutex
	ticks    int // Tick calls
	stopped  int // stop calls
	updates  chan device.Drain
	done     chan result
	cancel   context.CancelFunc
}

type result struct {
	forced bool
	err    error
}

func newHarness(t *testing.T, procRoot string) *harness {
	h := &harness{
		t: t, jobs: map[string]*fakeJobs{}, scans: map[string]*fakeScan{},
		deadline: make(chan time.Time), tick: make(chan time.Time),
		updates: make(chan device.Drain, 64), done: make(chan result, 1),
	}
	h.tr = New(Options{
		ProcRoot: procRoot, Self: 42,
		Jobs: func(uri string) JobSource { return h.jobs[uri] },
		Scanner: func(url string) (ScanStatus, error) {
			if s, ok := h.scans[url]; ok {
				return s, nil
			}
			return nil, errors.New("bad eSCL URL")
		},
		Now: func() time.Time { return time.Unix(1000, 0) },
		After: func(d time.Duration) <-chan time.Time {
			if d != device.DrainDeadline {
				t.Errorf("After(%v), want DrainDeadline", d)
			}
			return h.deadline
		},
		Tick: func(d time.Duration) (<-chan time.Time, func()) {
			if d != drainPoll {
				t.Errorf("Tick(%v), want drainPoll", d)
			}
			h.mu.Lock()
			h.ticks++
			h.mu.Unlock()
			return h.tick, func() {
				h.mu.Lock()
				h.stopped++
				h.mu.Unlock()
			}
		},
	})
	return h
}

func (h *harness) start(s Scope) {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.t.Cleanup(cancel)
	go func() {
		forced, err := h.tr.Wait(ctx, s, func(d device.Drain) { h.updates <- d })
		h.done <- result{forced, err}
	}()
}

func (h *harness) update() device.Drain {
	h.t.Helper()
	select {
	case d := <-h.updates:
		return d
	case r := <-h.done:
		h.t.Fatalf("Wait returned %+v, want an update", r)
	case <-time.After(wait):
		h.t.Fatal("no update")
	}
	return device.Drain{}
}

func (h *harness) result() result {
	h.t.Helper()
	select {
	case r := <-h.done:
		return r
	case d := <-h.updates:
		h.t.Fatalf("update %+v, want Wait to return", d)
	case <-time.After(wait):
		h.t.Fatal("Wait did not return")
	}
	return result{}
}

// sendTick delivers one tick; the send completes once the loop is waiting.
func (h *harness) sendTick() {
	h.t.Helper()
	select {
	case h.tick <- time.Now():
	case <-time.After(wait):
		h.t.Fatal("tick not taken")
	}
}

func (h *harness) tickCounts() (ticks, stopped int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ticks, h.stopped
}

func job(id string, n int) device.Activity {
	return device.Activity{Kind: device.ActivityJob, ID: id, Job: n}
}

func wantWaiting(t *testing.T, d device.Drain, want ...device.Activity) {
	t.Helper()
	if !slices.Equal(d.Waiting, want) {
		t.Errorf("Waiting = %+v, want %+v", d.Waiting, want)
	}
}

func TestIdleAtOnce(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.jobs["ipp://p"] = newJobs()
	h.start(Scope{Name: "printer-app-ps", Printers: []Printer{{"p", "ipp://p"}}, Held: []string{"p"}})
	if r := h.result(); r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
	if ticks, _ := h.tickCounts(); ticks != 0 {
		t.Errorf("Tick called %d times with no polled endpoint", ticks)
	}
}

// A job that ends: the event after it re-reads, and the drain ends. No tick
// is requested while nothing is polled.
func TestJobEnds(t *testing.T) {
	h := newHarness(t, t.TempDir())
	f := newJobs(7)
	h.jobs["ipp://p"] = f
	h.start(Scope{Name: "printer-app-ps", Reason: "plug-in installed", Printers: []Printer{{"p", "ipp://p"}}, Held: []string{"p"}})
	d := h.update()
	wantWaiting(t, d, job("p", 7))
	if d.Scope != "printer-app-ps" || d.Reason != "plug-in installed" || !d.Since.Equal(time.Unix(1000, 0)) ||
		!d.Deadline.Equal(time.Unix(1000, 0).Add(device.DrainDeadline)) || !slices.Equal(d.Held, []string{"p"}) ||
		d.Refused == nil || d.Scanners == nil || d.Unfollowed == nil {
		t.Errorf("Drain = %+v", d)
	}
	f.event(t) // a re-subscribe or an event batch re-reads; nothing changed
	f.set(nil)
	f.event(t)
	if r := h.result(); r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
	if _, reads := f.counts(); reads < 2 {
		t.Errorf("ActiveJobs reads = %d, want one at start and one after the last event", reads)
	}
	if ticks, _ := h.tickCounts(); ticks != 0 {
		t.Errorf("Tick called %d times with no polled endpoint", ticks)
	}
}

// fakeProc builds procRoot/<pid>/fd/0 symlinks to the given targets.
func fakeProc(t *testing.T, root string, holders map[int]string) {
	t.Helper()
	for pid, target := range holders {
		dir := filepath.Join(root, strconv.Itoa(pid), "fd")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "0")); err != nil {
			t.Fatal(err)
		}
	}
}

// A node held by another pid is a scan until it is released; the agent's own
// pid (Self) is ignored.
func TestNodeHeldThenReleased(t *testing.T) {
	if !nodesSupported() {
		t.Skip("usbfs node helpers need Linux")
	}
	proc := t.TempDir()
	node := filepath.Join(t.TempDir(), "004")
	if err := os.WriteFile(node, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeProc(t, proc, map[int]string{42: node, 77: node})
	h := newHarness(t, proc)
	h.start(Scope{Name: "airsane", Scanners: []string{"sc"}, Nodes: map[string]string{node: "sc"}})
	wantWaiting(t, h.update(), device.Activity{Kind: device.ActivityScan, ID: "sc"})

	if err := os.RemoveAll(filepath.Join(proc, "77")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(node) //nolint:gosec // a temp file; its close by the last holder is the event
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if r := h.result(); r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
}

func TestOwnPidOnlyIsIdle(t *testing.T) {
	if !nodesSupported() {
		t.Skip("usbfs node helpers need Linux")
	}
	proc := t.TempDir()
	node := filepath.Join(t.TempDir(), "004")
	if err := os.WriteFile(node, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeProc(t, proc, map[int]string{42: node})
	h := newHarness(t, proc)
	h.start(Scope{Name: "airsane", Scanners: []string{"sc"}, Nodes: map[string]string{node: "sc"}})
	if r := h.result(); r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
}

func TestNodeWatchFails(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.tr.SetPanel([]device.Activity{{Kind: device.ActivityScan, ID: "sc"}})
	h.start(Scope{Name: "airsane", Scanners: []string{"sc"}, Nodes: map[string]string{filepath.Join(t.TempDir(), "gone"): "sc"}})
	d := h.update()
	if len(d.Unfollowed) != 1 || !strings.HasPrefix(d.Unfollowed[0], "scans on sc cannot be followed: ") {
		t.Errorf("Unfollowed = %q", d.Unfollowed)
	}
	h.tr.SetPanel(nil)
	if r := h.result(); r.err != nil {
		t.Errorf("Wait = %+v", r)
	}
}

// A panel scan counts only when its id is in scope.
func TestPanelScope(t *testing.T) {
	h := newHarness(t, t.TempDir())
	scan := device.Activity{Kind: device.ActivityScan, ID: "sc"}
	upload := device.Activity{Kind: device.ActivityUpload, ID: "office"}
	h.tr.SetPanel([]device.Activity{scan, {Kind: device.ActivityScan, ID: "other"}, upload})
	h.start(Scope{Name: "airsane", Scanners: []string{"sc"}, Refused: []string{"office"}})
	wantWaiting(t, h.update(), scan, upload)
	h.tr.SetPanel([]device.Activity{{Kind: device.ActivityScan, ID: "other"}, upload})
	wantWaiting(t, h.update(), upload)
	h.tr.SetPanel(nil)
	if r := h.result(); r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
}

func TestDeadlineForces(t *testing.T) {
	h := newHarness(t, t.TempDir())
	f := newJobs(3)
	h.jobs["ipp://p"] = f
	h.start(Scope{Name: "printer-app-ps", Printers: []Printer{{"p", "ipp://p"}}})
	h.update()
	h.deadline <- time.Now()
	if r := h.result(); !r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (true, nil)", r)
	}
}

func TestCancel(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.jobs["ipp://p"] = newJobs(3)
	h.jobs["ipp://sim"] = newJobs(1)
	h.start(Scope{Name: "container", Printers: []Printer{{"p", "ipp://p"}}, Polled: []Endpoint{{Kind: device.ActivityJob, ID: "sim", URI: "ipp://sim"}}})
	h.update()
	h.cancel()
	if r := h.result(); !errors.Is(r.err, context.Canceled) {
		t.Errorf("Wait = %+v, want context.Canceled", r)
	}
	if ticks, stopped := h.tickCounts(); ticks != 1 || stopped != 1 {
		t.Errorf("Tick calls %d, stops %d; want 1 and 1", ticks, stopped)
	}
}

// A ctx that ends before the first read gives ctx.Err(), never an idle
// return that would restart.
func TestCancelledBeforeStart(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.jobs["ipp://p"] = newJobs(3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.tr.Wait(ctx, Scope{Name: "printer-app-ps", Printers: []Printer{{"p", "ipp://p"}}}, func(device.Drain) {}); !errors.Is(err, context.Canceled) {
		t.Errorf("Wait = %v, want context.Canceled", err)
	}
}

func TestSetPanelNeverBlocks(t *testing.T) {
	h := newHarness(t, t.TempDir())
	done := make(chan struct{})
	go func() {
		for range 100 { // no Wait running
			h.tr.SetPanel([]device.Activity{{Kind: device.ActivityScan, ID: "sc"}})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("SetPanel blocked without a Wait")
	}
	h.start(Scope{Name: "airsane", Scanners: []string{"sc"}})
	h.update()
	// The loop is idle in its select, or busy: SetPanel returns either way.
	for range 100 {
		h.tr.SetPanel([]device.Activity{{Kind: device.ActivityScan, ID: "sc"}})
	}
	h.tr.SetPanel(nil)
	if r := h.result(); r.err != nil {
		t.Errorf("Wait = %+v", r)
	}
}

// A refused subscription is polled on each tick until its job ends, and is
// never subscribed again.
func TestRefusedSubscriptionPolled(t *testing.T) {
	h := newHarness(t, t.TempDir())
	f := newJobs(3)
	f.watchErr = ippnotify.ErrRefused
	h.jobs["ipp://p"] = f
	h.start(Scope{Name: "printer-app-ps", Printers: []Printer{{"p", "ipp://p"}}})
	wantWaiting(t, h.update(), job("p", 3))
	_, before := f.counts()
	h.sendTick()
	h.sendTick() // taken once the first tick's read is done
	if _, reads := f.counts(); reads < before+1 {
		t.Errorf("reads after a tick = %d, want more than %d", reads, before)
	}
	f.set(nil) // the second tick's read may already see it
	var r result
	select {
	case h.tick <- time.Now():
		r = h.result()
	case r = <-h.done:
	case <-time.After(wait):
		t.Fatal("Wait neither took a tick nor returned")
	}
	if r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
	if watches, _ := f.counts(); watches != 1 {
		t.Errorf("WatchJobs called %d times, want 1 (no re-subscribe)", watches)
	}
}

// A simulated printer is never subscribed; its job waits until a tick reads
// it idle.
func TestSimulatedPrinterPolled(t *testing.T) {
	h := newHarness(t, t.TempDir())
	f := newJobs(5)
	h.jobs["ipp://127.0.0.1:9000/ipp/print"] = f
	h.start(Scope{
		Name: "sim-printer-0", Refused: []string{"sim0"},
		Polled: []Endpoint{{Kind: device.ActivityJob, ID: "sim0", URI: "ipp://127.0.0.1:9000/ipp/print"}},
	})
	wantWaiting(t, h.update(), job("sim0", 5))
	f.set(nil)
	h.sendTick()
	if r := h.result(); r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
	if watches, _ := f.counts(); watches != 0 {
		t.Errorf("WatchJobs called %d times on a simulated printer", watches)
	}
}

// Browsed ipp-usb printer and eSCL endpoints report by Service.
func TestBrowsedEndpoints(t *testing.T) {
	h := newHarness(t, t.TempDir())
	f := newJobs(12)
	s := &fakeScan{state: scanning.StateProcessing}
	h.jobs["ipp://127.0.0.1:60000/ipp/print"] = f
	h.scans["http://127.0.0.1:60000/eSCL"] = s
	h.start(Scope{Name: "ipp-usb", Polled: []Endpoint{
		{Kind: device.ActivityJob, Service: "HP LaserJet", URI: "ipp://127.0.0.1:60000/ipp/print"},
		{Kind: device.ActivityScan, Service: "HP LaserJet scan", URI: "http://127.0.0.1:60000/eSCL"},
	}})
	wantWaiting(t, h.update(),
		device.Activity{Kind: device.ActivityJob, Service: "HP LaserJet", Job: 12},
		device.Activity{Kind: device.ActivityScan, Service: "HP LaserJet scan"})
	f.set(nil)
	h.sendTick()
	wantWaiting(t, h.update(), device.Activity{Kind: device.ActivityScan, Service: "HP LaserJet scan"})
	s.set(scanning.StateIdle, nil)
	h.sendTick()
	if r := h.result(); r.forced || r.err != nil {
		t.Errorf("Wait = %+v, want (false, nil)", r)
	}
}

// A polled endpoint never read is Unfollowed until a read succeeds; a later
// failed read keeps the last answer.
func TestUnfollowedUntilRead(t *testing.T) {
	h := newHarness(t, t.TempDir())
	f := newJobs()
	f.set(errors.New("connection refused"))
	busy := newJobs(1)
	h.jobs["ipp://a"] = f
	h.jobs["ipp://b"] = busy
	h.start(Scope{Name: "ipp-usb", Polled: []Endpoint{
		{Kind: device.ActivityJob, Service: "A", URI: "ipp://a"},
		{Kind: device.ActivityJob, Service: "B", URI: "ipp://b"},
		{Kind: device.ActivityScan, Service: "S", URI: "http://bad"},
	}})
	d := h.update()
	want := []string{"jobs on A cannot be read: connection refused", "scans on S cannot be read: bad eSCL URL"}
	if !slices.Equal(d.Unfollowed, want) {
		t.Errorf("Unfollowed = %q, want %q", d.Unfollowed, want)
	}
	f.set(nil, 4)
	h.sendTick()
	d = h.update()
	if !slices.Equal(d.Unfollowed, want[1:]) {
		t.Errorf("Unfollowed after a read = %q, want %q", d.Unfollowed, want[1:])
	}
	wantWaiting(t, d, device.Activity{Kind: device.ActivityJob, Service: "A", Job: 4}, device.Activity{Kind: device.ActivityJob, Service: "B", Job: 1})
	f.set(errors.New("timeout")) // keeps job 4
	busy.set(nil)
	h.sendTick()
	wantWaiting(t, h.update(), device.Activity{Kind: device.ActivityJob, Service: "A", Job: 4})
	h.cancel()
	h.result()
}

func nodesSupported() bool { return runtime.GOOS == "linux" }
