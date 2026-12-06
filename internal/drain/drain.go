// Package drain holds a restart back until the print jobs and scans in its
// scope have ended, or until device.DrainDeadline passes.
package drain

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/scanning"
	"github.com/ThePhaseless/pagewire/internal/usb"
)

// Printer is a PAPPL queue, followed through WatchJobs on its loopback IPP URI.
type Printer struct{ ID, URI string }

// Endpoint is followed by polling only: a simulated printer (it has no IPP
// notifications) or a browsed ipp-usb or AirSane instance.
type Endpoint struct {
	Kind    string // device.ActivityJob (IPP Get-Jobs) or device.ActivityScan (eSCL ScannerStatus)
	ID      string // the config id (simulated printer), else ""
	Service string // the DNS-SD instance name, else ""
	URI     string
}

// JobSource is one printer's jobs; *printing.Client implements it.
type JobSource interface {
	WatchJobs(ctx context.Context, changed func()) error
	ActiveJobs(ctx context.Context) ([]int, error)
}

// ScanStatus is an eSCL scanner's state; scanning.Scanner implements it.
type ScanStatus interface {
	Status(ctx context.Context) (scanning.State, error)
}

// Scope is what one restart waits for.
type Scope struct {
	Name, Reason            string
	Printers                []Printer
	Polled                  []Endpoint
	Held, Refused, Scanners []string
	Nodes                   map[string]string // usbfs path -> scanner id (AirSane-served USB scanners)
	Unfollowed              []string
}

// Options are a Tracker's dependencies.
type Options struct {
	ProcRoot string                                         // "/proc"
	Self     int                                            // os.Getpid(), never counted as a node holder
	Jobs     func(uri string) JobSource                     // printing.New
	Scanner  func(url string) (ScanStatus, error)           // scanning.NewMFP
	Now      func() time.Time                               // nil: time.Now
	After    func(time.Duration) <-chan time.Time           // nil: time.After
	Tick     func(time.Duration) (<-chan time.Time, func()) // nil: a time.Ticker and its Stop
}

// shortcut: ipp-usb LAN work, printers that refuse job subscriptions, simulated printers and the simulated scanner send no events; a held subscription would occupy an IPP-USB interface; polls only while a drain is pending
const drainPoll = 10 * time.Second

// readTimeout bounds each read of a source.
const readTimeout = 5 * time.Second

// Tracker runs drains and holds the panel's current activities.
type Tracker struct {
	o      Options
	mu     sync.Mutex
	panel  []device.Activity
	wakers map[chan struct{}]struct{} // one per running Wait
}

// New returns a Tracker.
func New(o Options) *Tracker {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.After == nil {
		o.After = time.After
	}
	if o.Tick == nil {
		o.Tick = func(d time.Duration) (<-chan time.Time, func()) {
			// shortcut: drainPoll (K9), only while a pending drain has polled endpoints; see drainPoll for why
			t := time.NewTicker(d)
			return t.C, t.Stop
		}
	}
	return &Tracker{o: o, wakers: map[chan struct{}]struct{}{}}
}

// SetPanel replaces the panel's activities and wakes every running Wait. It
// never blocks.
func (t *Tracker) SetPanel(a []device.Activity) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.panel = slices.Clone(a)
	for w := range t.wakers {
		poke(w)
	}
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// source is one place work is read from: a printer's jobs, an eSCL
// scanner's state or a usbfs node's holders.
type source struct {
	kind, id, service, uri string
	jobs                   JobSource
	scan                   ScanStatus
	node                   bool // uri is a usbfs path read through usb.Holders
	polled                 bool // read at start and on each tick only
	read                   bool // a read succeeded once
	err                    error
	active                 []int // job ids, or holder pids
}

func (s *source) activities() []device.Activity {
	if s.kind == device.ActivityScan {
		if len(s.active) == 0 {
			return nil
		}
		return []device.Activity{{Kind: s.kind, ID: s.id, Service: s.service}}
	}
	out := make([]device.Activity, 0, len(s.active))
	for _, j := range s.active {
		out = append(out, device.Activity{Kind: s.kind, ID: s.id, Service: s.service, Job: j})
	}
	return out
}

// unfollowed is the text for a source never read successfully, or "".
func (s *source) unfollowed() string {
	if s.read || s.err == nil {
		return ""
	}
	what, name := "jobs", s.id
	if s.kind == device.ActivityScan {
		what = "scans"
	}
	if s.service != "" {
		name = s.service
	}
	return fmt.Sprintf("%s on %s cannot be read: %v", what, name, s.err)
}

// Wait blocks until the scope is idle (false, nil), the deadline passes
// (true, nil) or ctx ends (ctx.Err()). It calls update, from its own
// goroutine, with the first non-idle state and on each change of Waiting or
// Unfollowed. Every goroutine, watch and ticker it started stops before it
// returns.
func (t *Tracker) Wait(ctx context.Context, s Scope, update func(device.Drain)) (forced bool, err error) {
	since := t.o.Now()
	deadline := t.o.After(device.DrainDeadline)
	d := device.Drain{
		Scope: s.Name, Reason: s.Reason, Since: since, Deadline: since.Add(device.DrainDeadline),
		Held: nonNil(s.Held), Refused: nonNil(s.Refused), Scanners: nonNil(s.Scanners),
	}

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	wake := make(chan struct{}, 1)
	t.mu.Lock()
	t.wakers[wake] = struct{}{}
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.wakers, wake)
		t.mu.Unlock()
	}()

	// Set by event callbacks, taken by the loop below.
	var mu sync.Mutex
	dirty := map[int]bool{} // source index -> re-read
	failed := map[int]bool{}
	nodesDirty := false

	var srcs []*source
	for _, p := range s.Printers {
		srcs = append(srcs, &source{kind: device.ActivityJob, id: p.ID, uri: p.URI, jobs: t.o.Jobs(p.URI)})
	}
	for _, e := range s.Polled {
		src := &source{kind: e.Kind, id: e.ID, service: e.Service, uri: e.URI, polled: true}
		if e.Kind == device.ActivityJob {
			src.jobs = t.o.Jobs(e.URI)
		}
		srcs = append(srcs, src)
	}
	unfollowed := slices.Clone(s.Unfollowed)
	if paths := slices.Sorted(maps.Keys(s.Nodes)); len(paths) > 0 {
		// The watches go in before the first read of the holders.
		err := usb.WatchNodes(ctx, paths, func(string) {
			mu.Lock()
			nodesDirty = true
			mu.Unlock()
			poke(wake)
		})
		if err != nil {
			ids := []string{}
			for _, p := range paths {
				ids = append(ids, s.Nodes[p])
			}
			slices.Sort(ids)
			for _, id := range slices.Compact(ids) {
				unfollowed = append(unfollowed, fmt.Sprintf("scans on %s cannot be followed: %v", id, err))
			}
		} else {
			for _, p := range paths {
				srcs = append(srcs, &source{kind: device.ActivityScan, id: s.Nodes[p], uri: p, node: true})
			}
		}
	}

	for i, src := range srcs[:len(s.Printers)] {
		wg.Go(func() {
			_ = src.jobs.WatchJobs(ctx, func() {
				mu.Lock()
				dirty[i] = true
				mu.Unlock()
				poke(wake)
			})
			if ctx.Err() == nil { // refused or unsupported: polled for the rest of this drain
				mu.Lock()
				failed[i] = true
				mu.Unlock()
				poke(wake)
			}
		})
	}

	var tick <-chan time.Time
	stopTick := func() {}
	defer func() { stopTick() }()

	var last device.Drain
	first, ticked := true, false
	for {
		mu.Lock()
		reread, moved, nodes := dirty, failed, nodesDirty
		dirty, failed, nodesDirty = map[int]bool{}, map[int]bool{}, false
		mu.Unlock()

		for i := range moved {
			srcs[i].polled = true // read once below as it joins the polled set
		}
		for i, src := range srcs {
			switch {
			case first, reread[i] && !src.polled, moved[i], ticked && src.polled, nodes && src.node:
				t.read(ctx, src)
			}
		}
		if tick == nil && slices.ContainsFunc(srcs, func(s *source) bool { return s.polled }) {
			tick, stopTick = t.o.Tick(drainPoll)
		}
		first, ticked = false, false

		d.Waiting, d.Unfollowed = t.state(s, srcs), slices.Clone(unfollowed)
		for _, src := range srcs {
			if u := src.unfollowed(); u != "" {
				d.Unfollowed = append(d.Unfollowed, u)
			}
		}
		if d.Unfollowed == nil {
			d.Unfollowed = []string{}
		}
		// Reads on an ended ctx fail and would look idle.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if len(d.Waiting) == 0 {
			return false, nil
		}
		if last.Waiting == nil || !slices.Equal(last.Waiting, d.Waiting) || !slices.Equal(last.Unfollowed, d.Unfollowed) {
			last = d
			update(d)
		}

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline:
			slog.Warn("drain deadline passed; restarting anyway", "scope", s.Name, "waiting", d.Waiting)
			return true, nil
		case <-wake:
		case <-tick:
			ticked = true
		}
	}
}

// read refreshes src; a failed read keeps its last answer.
func (t *Tracker) read(ctx context.Context, src *source) {
	var active []int
	var err error
	switch {
	case src.node:
		active, err = usb.Holders(t.o.ProcRoot, src.uri, func(pid int) bool { return pid == t.o.Self })
	case src.jobs != nil:
		rctx, cancel := context.WithTimeout(ctx, readTimeout)
		active, err = src.jobs.ActiveJobs(rctx)
		cancel()
	default:
		if src.scan == nil {
			if src.scan, err = t.o.Scanner(src.uri); err != nil {
				src.scan = nil
				break
			}
		}
		rctx, cancel := context.WithTimeout(ctx, readTimeout)
		var st scanning.State
		st, err = src.scan.Status(rctx)
		cancel()
		if st == scanning.StateProcessing {
			active = []int{0}
		}
	}
	src.err = err
	if err == nil {
		src.read, src.active = true, active
	}
}

// state is the sorted Waiting list: what the sources last read, plus the
// panel's activities on an id in scope.
func (t *Tracker) state(s Scope, srcs []*source) []device.Activity {
	waiting := []device.Activity{}
	for _, src := range srcs {
		waiting = append(waiting, src.activities()...)
	}
	t.mu.Lock()
	for _, a := range t.panel {
		if a.ID != "" && (slices.Contains(s.Held, a.ID) || slices.Contains(s.Refused, a.ID) || slices.Contains(s.Scanners, a.ID)) {
			waiting = append(waiting, a)
		}
	}
	t.mu.Unlock()
	slices.SortFunc(waiting, func(a, b device.Activity) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Service, b.Service), cmp.Compare(a.Job, b.Job))
	})
	return slices.Compact(waiting)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return slices.Clone(s)
}
