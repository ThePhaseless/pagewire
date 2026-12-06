package services

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/renameio/v2"
	"golang.org/x/sys/unix"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/drain"
	"github.com/ThePhaseless/pagewire/internal/drivers"
	"github.com/ThePhaseless/pagewire/internal/s6"
	"github.com/ThePhaseless/pagewire/internal/usb"
)

// Drivers installs driver bundles; *drivers.Store implements it.
type Drivers interface {
	Ensure(ctx context.Context, families []string, progress func(family string, done, total int64)) ([]string, error)
}

// Options are a Worker's dependencies.
type Options struct {
	Settings   Settings
	Drivers    Drivers
	Catalog    *catalog.Catalog
	BlobClient *http.Client
	Open       func(path string) error     // OpenNode
	Scan       func(cmd string) error      // s6.Scan on the scandir
	Control    func(svc, cmd string) error // s6.Control; svc is the service directory
	Drain      *drain.Tracker
	AvahiUp    <-chan struct{} // closed once dnssd.WaitRunning returned (A19)
	Wake       func()          // agent.Core.Wake: a hold set change re-reconciles every queue
	Now        func() time.Time
	After      func(time.Duration) <-chan time.Time // nil: time.After; tests drive driverRetry and blobRetry

	// WatchAttrib is usb.WatchAttrib; tests inject a fake.
	WatchAttrib func(ctx context.Context, paths []string, changed func(path string)) error
}

// shortcut: a registry or vendor server that is down announces nothing when it is back; only Check again (Recheck) is an event
const driverRetry, driverRetryMax = 30 * time.Second, 30 * time.Minute

// shortcut: a registry or vendor server that is down announces nothing when it is back; only Check again (Recheck) is an event
const blobRetry, blobRetryMax = 5 * time.Minute, 6 * time.Hour // same reason as agent.stageRetry

// Status is what the agent reports of the worker.
type Status struct {
	Phase, Message string
	USBDenied      []string
	Blobs          []device.BlobStatus
	Drains         []device.Drain // sorted by scope
}

type input struct {
	spec     *device.Spec
	attached []device.USBDevice
	queues   []device.QueueResult
	services []device.DNSSDService
}

// backoff is a retry after failures in a row.
type backoff struct {
	failures int
	at       time.Time // zero: no retry pending
	due      bool      // the retry timer fired for at
}

func (b *backoff) fail(now time.Time, first, maxDelay time.Duration) {
	b.failures++
	d := first
	for i := 1; i < b.failures && d < maxDelay; i++ {
		d *= 2
	}
	b.at, b.due = now.Add(min(d, maxDelay)), false
}

func (b *backoff) reset() { *b = backoff{} }

// waiting: a retry is armed and has not fired yet.
func (b *backoff) waiting() bool { return !b.at.IsZero() && !b.due }

type family struct {
	installed, fetching bool
	err                 error
	progress            string // rounded download progress
	backoff
}

type drainRec struct {
	drain   device.Drain
	cancel  context.CancelFunc
	restart []device.USBDevice // container scope: the devices it restarts for
	ended   bool               // Wait returned
	err     error              // Wait's error: cancelled
	done    bool               // the restart was sent; dropped once the service is up again
	oldPID  uint64
}

// Worker keeps the device container's dynamic s6 services in step with the
// desired spec, installing drivers and blobs first and draining every restart.
type Worker struct {
	o    Options
	kick chan struct{}
	hook func() // tests: called after every state change

	mu            sync.Mutex
	in            input
	have          bool
	families      map[string]*family
	ensuring      bool
	ensureWant    []string
	recheckDriver bool
	blobs         []device.BlobStatus
	blobKey       string
	blobsDone     bool
	installing    bool
	recheckBlob   bool
	blobBackoff   backoff
	planned       []Service
	blocked       map[string]string // service -> the error that blocks it
	planErr       error
	watching      bool
	watchErr      error
	avahi         bool
	denied        []string
	attribPaths   []string           // the denied nodes under an IN_ATTRIB watch
	attribStop    context.CancelFunc // ends that watch
	down          []string
	drains        map[string]*drainRec
	removing      map[string]bool
	armed         time.Time
	retryC        <-chan time.Time
	subs          map[chan struct{}]bool
	svcSubs       map[chan struct{}]bool
}

// New returns a Worker; Run starts it.
func New(o Options) *Worker {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.After == nil {
		// shortcut: driverRetry and blobRetry (K8) are this package's only timer; see their consts for why
		o.After = time.After
	}
	if o.Open == nil {
		o.Open = OpenNode
	}
	if o.WatchAttrib == nil {
		o.WatchAttrib = usb.WatchAttrib
	}
	w := &Worker{
		o: o, kick: make(chan struct{}, 1),
		families: map[string]*family{}, drains: map[string]*drainRec{}, removing: map[string]bool{},
		blocked: map[string]string{}, subs: map[chan struct{}]bool{}, svcSubs: map[chan struct{}]bool{},
	}
	w.avahi = o.AvahiUp == nil
	return w
}

func (w *Worker) poke() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// notify wakes Events subscribers; w.mu must not be held.
func (w *Worker) notify() {
	w.mu.Lock()
	for ch := range w.subs {
		pokeCh(ch)
	}
	w.mu.Unlock()
	if w.hook != nil {
		w.hook()
	}
}

func pokeCh(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// SetDesired passes the agent's latest inputs. Equal inputs run no pass. It never blocks on a pass.
func (w *Worker) SetDesired(spec *device.Spec, attached []device.USBDevice, queues []device.QueueResult, services []device.DNSSDService) {
	in := input{spec: spec, attached: attached, queues: queues, services: services}
	w.mu.Lock()
	same := w.have && reflect.DeepEqual(in, w.in)
	w.in, w.have = in, true
	w.mu.Unlock()
	if !same {
		w.poke()
	}
}

// SetActivity passes the panel's work in flight to the drains. It never blocks.
func (w *Worker) SetActivity(a []device.Activity) {
	if w.o.Drain != nil {
		w.o.Drain.SetPanel(a)
	}
}

// Recheck retries failed drivers and blobs now, resetting their backoff, and re-runs the USB check.
func (w *Worker) Recheck() {
	w.mu.Lock()
	w.recheckDriver, w.recheckBlob = true, true
	for _, f := range w.families {
		f.reset()
	}
	w.blobBackoff.reset()
	w.mu.Unlock()
	w.poke()
}

// Run runs a pass on every input event until ctx ends. It does nothing
// before the first SetDesired, so a restarted agent adopts what runs.
func (w *Worker) Run(ctx context.Context) error {
	defer func() {
		w.mu.Lock()
		for _, r := range w.drains {
			r.cancel()
		}
		w.mu.Unlock()
	}()
	avahi := w.o.AvahiUp
	for {
		w.mu.Lock()
		have, retryC := w.have, w.retryC
		w.mu.Unlock()
		if have {
			w.pass(ctx)
			w.mu.Lock()
			retryC = w.retryC
			w.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-w.kick:
		case <-avahi:
			avahi = nil
			w.mu.Lock()
			w.avahi = true
			w.mu.Unlock()
		case <-retryC:
			w.mu.Lock()
			for _, f := range w.families {
				if !f.at.IsZero() && !f.at.After(w.armed) {
					f.due = true
				}
			}
			if !w.blobBackoff.at.IsZero() && !w.blobBackoff.at.After(w.armed) {
				w.blobBackoff.due = true
			}
			w.armed, w.retryC = time.Time{}, nil
			w.mu.Unlock()
		}
	}
}

// pass brings the services in step with the inputs (Steps E, worker.go).
func (w *Worker) pass(ctx context.Context) {
	w.mu.Lock()
	heldBefore := w.held()
	in, s, cat, now := w.in, w.o.Settings, w.o.Catalog, w.o.Now()

	if !w.watching {
		w.startWatch(ctx)
	}

	// 1. USB access.
	restart, denied := Check(in.spec, in.attached, cat, w.ledger(), w.o.Open, s.USBRestart)
	w.denied = denied
	w.watchDenied(ctx, denied)

	// 2-3. Drivers and blobs, in the background.
	w.syncDrivers(ctx, papplFamilies(cat, in.spec))
	w.syncBlobs(ctx, in.spec)

	nodes := map[device.USBKey]string{}
	for _, d := range in.attached {
		nodes[d.Key()] = filepath.Join(usbRoot, d.Node())
	}
	// A nil spec is no desired state yet (the panel has not answered, or has
	// none for this workload): what runs stays, so a restarted agent adopts it.
	var svcs []Service
	var files map[string][]byte
	var err error
	if in.spec != nil {
		svcs, files, err = Plan(in.spec, s, cat, nodes, w.blobs)
		if err != nil && svcs == nil {
			slog.Warn("plan the device services", "err", err)
		}
	}
	w.planErr, w.planned = err, svcs

	// 4. Config files.
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if old, err := os.ReadFile(p); err == nil && bytes.Equal(old, files[p]) { //nolint:gosec // the worker's own run dir
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // daemons read it
			slog.Warn("write config", "path", p, "err", err)
			continue
		}
		if err := renameio.WriteFile(p, files[p], 0o644); err != nil { //nolint:gosec // daemons read it
			slog.Warn("write config", "path", p, "err", err)
		}
	}

	// Drains that ended since the last pass.
	for name, r := range w.drains {
		if !r.ended || r.done {
			continue
		}
		if r.err != nil {
			delete(w.drains, name)
			continue
		}
		if name == device.DrainContainer {
			w.endContainer(r)
			continue
		}
		w.endService(name, r, svcs)
	}
	// A service restarted after its drain: dropped once it is up again.
	for name, r := range w.drains {
		if r.done && name != device.DrainContainer {
			if st, err := s6.ReadStatus(w.dir(name)); err == nil && st.PID != 0 && st.PID != r.oldPID {
				delete(w.drains, name)
			}
		}
	}

	// Container drain: start, join or cancel.
	if c := w.drains[device.DrainContainer]; len(restart) > 0 {
		reason := containerReason(restart)
		if c == nil {
			for n, r := range w.drains { // moot: the container restart restarts them all
				if !r.done {
					r.cancel()
					delete(w.drains, n)
				}
			}
			w.startDrain(ctx, device.DrainContainer, reason, w.scope(device.DrainContainer, svcs, in), restart)
		} else if !c.done {
			c.restart = restart
			c.drain.Reason = joinReason(c.drain.Reason, reason)
		}
	} else if c != nil && !c.ended {
		c.cancel()
		delete(w.drains, device.DrainContainer)
	}

	// 5-6. Services, only once Avahi runs (A19).
	w.blocked = map[string]string{}
	w.down = nil
	if w.avahi && in.spec != nil && (err == nil || svcs != nil) {
		w.syncServices(ctx, svcs, in)
	}

	w.armRetry(now)
	heldAfter := w.held()
	w.mu.Unlock()
	if !slices.Equal(heldBefore, heldAfter) && w.o.Wake != nil {
		w.o.Wake()
	}
	w.notify()
}

func (w *Worker) dir(name string) string { return filepath.Join(w.o.Settings.ScanDir, name) }

func (w *Worker) ledger() Ledger {
	return Ledger{Path: filepath.Join(w.o.Settings.DataDir, "state", "usb-restarts.json"), Now: w.o.Now}
}

// startWatch runs s6.Watch on the planned services; w.mu is held.
func (w *Worker) startWatch(ctx context.Context) {
	w.watching = true
	go func() {
		err := s6.Watch(ctx, w.o.Settings.ScanDir, func() []string {
			w.mu.Lock()
			defer w.mu.Unlock()
			names := []string{}
			for _, sv := range w.planned {
				names = append(names, sv.Name)
			}
			return names
		}, func() {
			w.mu.Lock()
			w.watchErr = nil
			for ch := range w.svcSubs {
				pokeCh(ch)
			}
			w.mu.Unlock()
			w.poke()
		})
		if ctx.Err() != nil {
			return
		}
		// Retried on the next event the worker gets, never on a timer, and
		// not on this one: that would spin while the add keeps failing.
		w.mu.Lock()
		w.watching, w.watchErr = false, err
		w.mu.Unlock()
		slog.Warn("watch the s6 services", "err", err)
		w.notify()
	}()
}

// watchDenied keeps an IN_ATTRIB watch (on their bus directories) for the
// denied nodes, and none while nothing is denied: host udevd regroups a new
// node after its uevent, and that chmod or chown sends no uevent of its own.
// A change re-runs the check; w.mu is held.
func (w *Worker) watchDenied(ctx context.Context, denied []string) {
	paths := make([]string, 0, len(denied))
	for _, n := range denied {
		paths = append(paths, filepath.Join(usbRoot, n))
	}
	if slices.Equal(paths, w.attribPaths) {
		return
	}
	if w.attribStop != nil {
		w.attribStop()
		w.attribStop = nil
	}
	// A failed watch is not retried until the denied set changes, so it cannot spin.
	w.attribPaths = paths
	if len(paths) == 0 {
		return
	}
	wctx, cancel := context.WithCancel(ctx)
	if err := w.o.WatchAttrib(wctx, paths, func(string) { w.poke() }); err != nil {
		cancel()
		// A node gone since the check comes with a uevent of its own.
		if !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, unix.ENOENT) {
			slog.Warn("watch the denied USB nodes", "err", err)
		}
		return
	}
	w.attribStop = cancel
	// A change between the check and the watch reached no one: check again.
	w.poke()
}

// papplFamilies are the spec's PAPPL families in catalog order.
func papplFamilies(cat *catalog.Catalog, spec *device.Spec) []string {
	out := []string{}
	if spec == nil || spec.Mode == device.ModeProbe {
		return out
	}
	for _, f := range cat.Printers {
		if f.App != "" && slices.ContainsFunc(spec.Printers, func(p device.PrinterSpec) bool { return p.Family == f.ID }) {
			out = append(out, f.ID)
		}
	}
	return out
}

// syncDrivers starts Ensure when the family set changed, a retry is due or
// Recheck asked; w.mu is held.
func (w *Worker) syncDrivers(ctx context.Context, want []string) {
	for f := range w.families {
		if !slices.Contains(want, f) {
			delete(w.families, f)
		}
	}
	for _, f := range want {
		if w.families[f] == nil {
			w.families[f] = &family{}
		}
	}
	if w.ensuring || w.o.Drivers == nil {
		return
	}
	due := w.recheckDriver || !slices.Equal(want, w.ensureWant)
	for _, f := range w.families {
		due = due || f.due
	}
	if !due {
		return
	}
	// A family whose retry is still armed sits this Ensure out.
	var pass []string
	for _, f := range want {
		if !w.families[f].waiting() {
			pass = append(pass, f)
		}
	}
	w.recheckDriver, w.ensureWant, w.ensuring = false, want, true
	for _, f := range pass {
		fs := w.families[f]
		fs.due, fs.at, fs.fetching, fs.progress = false, time.Time{}, !fs.installed, ""
	}
	go func() {
		_, err := w.o.Drivers.Ensure(ctx, pass, w.progress)
		failed := familyErrors(err)
		w.mu.Lock()
		now := w.o.Now()
		for _, f := range pass {
			fs := w.families[f]
			if fs == nil {
				continue
			}
			fs.fetching, fs.progress = false, ""
			ferr := failed[f]
			if ferr == nil && !fs.installed {
				ferr = failed[""] // not a family error: every family not yet installed failed
			}
			if ferr != nil {
				fs.installed, fs.err = false, ferr
				fs.fail(now, driverRetry, driverRetryMax)
				slog.Warn("driver install failed", "family", f, "err", ferr, "retry", fs.at)
				continue
			}
			fs.installed, fs.err = true, nil
			fs.reset()
		}
		w.ensuring = false
		w.mu.Unlock()
		w.poke()
	}()
}

// familyErrors maps each failed family to its error, and "" to the errors
// that name no family.
func familyErrors(err error) map[string]error {
	out := map[string]error{}
	var walk func(error)
	walk = func(e error) {
		var fe *drivers.FamilyError
		if j, ok := e.(interface{ Unwrap() []error }); ok {
			for _, x := range j.Unwrap() {
				walk(x)
			}
		} else if errors.As(e, &fe) {
			out[fe.Family] = fe.Err
		} else {
			out[""] = errors.Join(out[""], e)
		}
	}
	if err != nil {
		walk(err)
	}
	return out
}

// progress records a download's progress rounded down to 5 % steps (whole
// MB when the total is unknown), so Events fires at most about 20 times.
func (w *Worker) progress(f string, done, total int64) {
	p := strconv.FormatInt(done>>20, 10) + " MB"
	if total > 0 {
		p = strconv.FormatInt(done*100/total/5*5, 10) + " %"
	}
	w.mu.Lock()
	fs := w.families[f]
	changed := fs != nil && fs.progress != p
	if changed {
		fs.progress = p
	}
	w.mu.Unlock()
	if changed {
		w.notify()
	}
}

// syncBlobs installs the spec's blobs when they or the accepted EULAs
// changed, a retry is due or Recheck asked; w.mu is held.
func (w *Worker) syncBlobs(ctx context.Context, spec *device.Spec) {
	var refs []device.BlobRef
	var acc []device.EULARef
	if spec != nil {
		refs, acc = spec.Blobs, spec.AcceptedEULAs
	}
	key := fmt.Sprint(refs, acc)
	if w.installing || key == w.blobKey && !w.recheckBlob && !w.blobBackoff.due {
		return
	}
	w.recheckBlob, w.blobKey = false, key
	if len(refs) == 0 {
		w.blobs, w.blobsDone = nil, true
		w.blobBackoff.reset()
		return
	}
	w.installing, w.blobsDone, w.blobBackoff.due, w.blobBackoff.at = true, false, false, time.Time{}
	refs, acc = slices.Clone(refs), slices.Clone(acc)
	go func() {
		st := InstallBlobs(ctx, filepath.Join(w.o.Settings.DataDir, "blobs"), refs, acc, w.o.BlobClient)
		w.mu.Lock()
		w.installing = false
		if w.blobKey == key {
			w.blobs, w.blobsDone = st, true
			if slices.ContainsFunc(st, func(b device.BlobStatus) bool { return b.State == device.BlobFailed }) {
				w.blobBackoff.fail(w.o.Now(), blobRetry, blobRetryMax)
			} else {
				w.blobBackoff.reset()
			}
		}
		w.mu.Unlock()
		w.poke()
	}()
}

// armRetry arms the one retry timer for the earliest pending retry; w.mu is held.
func (w *Worker) armRetry(now time.Time) {
	var next time.Time
	consider := func(b backoff) {
		if b.waiting() && (next.IsZero() || b.at.Before(next)) {
			next = b.at
		}
	}
	for _, f := range w.families {
		consider(f.backoff)
	}
	consider(w.blobBackoff)
	if next.Equal(w.armed) {
		return
	}
	w.armed, w.retryC = next, nil
	if !next.IsZero() {
		w.retryC = w.o.After(max(0, next.Sub(now)))
	}
}

// ready says whether sv's inputs are there, and else the error blocking it ("" while it waits).
func (w *Worker) ready(sv Service, spec *device.Spec) (bool, string) {
	if sv.Kind == KindPrinterApp {
		fs := w.families[sv.family]
		switch {
		case fs == nil || fs.err != nil && !fs.installed:
			if fs != nil {
				return false, w.driverFailure(sv.family, fs)
			}
			return false, ""
		case !fs.installed:
			return false, ""
		}
	}
	if len(sv.blobs) == 0 {
		return true, ""
	}
	if !w.blobsDone {
		return false, ""
	}
	for _, b := range w.blobs {
		required := slices.ContainsFunc(spec.Blobs, func(r device.BlobRef) bool { return r.ID == b.ID && !r.Optional })
		if required && b.State == device.BlobFailed && slices.Contains(sv.blobs, b.ID) {
			return false, "blob " + b.ID + ": " + b.Message
		}
	}
	return true, ""
}

func (w *Worker) driverFailure(f string, fs *family) string {
	msg := "driver " + f + ": " + fs.err.Error()
	if !fs.at.IsZero() {
		msg += "; retrying at " + fs.at.Format("15:04") + ", or use Check again"
	}
	return msg
}

// syncServices writes new services, drains changed ones and removes
// unplanned ones (steps 5 and 6); w.mu is held.
func (w *Worker) syncServices(ctx context.Context, svcs []Service, in input) {
	container := w.drains[device.DrainContainer] != nil
	for _, sv := range svcs {
		ok, why := w.ready(sv, in.spec)
		if !ok {
			if why != "" {
				w.blocked[sv.Name] = why
			}
			continue
		}
		dir := w.dir(sv.Name)
		cur, err := os.ReadFile(filepath.Join(dir, "pagewire.hash")) //nolint:gosec // the worker's own scandir
		if _, statErr := os.Lstat(dir); statErr != nil {
			if _, err := s6.WriteService(w.o.Settings.ScanDir, sv.Name, sv.Kind, sv.Env, sv.Hash); err != nil {
				w.blocked[sv.Name] = err.Error()
				continue
			}
			if err := w.o.Scan("a"); err != nil {
				slog.Warn("s6-svscan rescan", "service", sv.Name, "err", err)
			}
			w.down = append(w.down, sv.Name)
			continue
		}
		if st, err := s6.ReadStatus(dir); err != nil || st.PID == 0 {
			w.down = append(w.down, sv.Name)
		}
		r := w.drains[sv.Name]
		if err == nil && string(cur) == sv.Hash {
			if r != nil && !r.done { // the trigger went away
				r.cancel()
				delete(w.drains, sv.Name)
			}
			continue
		}
		reason := sv.Name + " configuration changed"
		switch {
		case container: // the container restart covers it
		case r != nil && !r.done:
			r.drain.Reason = joinReason(r.drain.Reason, reason)
		default:
			w.startDrain(ctx, sv.Name, reason, w.scope(sv.Name, svcs, in), nil)
		}
	}
	// 6. Unplanned dynamic services.
	entries, err := os.ReadDir(w.o.Settings.ScanDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") || slices.Contains(staticServices, name) || w.removing[name] ||
			slices.ContainsFunc(svcs, func(sv Service) bool { return sv.Name == name }) {
			continue
		}
		if r := w.drains[name]; r != nil {
			r.cancel()
			delete(w.drains, name)
		}
		w.removing[name] = true
		go func() {
			if err := s6.RemoveService(ctx, w.o.Settings.ScanDir, name); err != nil && ctx.Err() == nil {
				slog.Warn("remove service", "service", name, "err", err)
			}
			w.mu.Lock()
			delete(w.removing, name)
			w.mu.Unlock()
			w.poke()
		}()
	}
}

func joinReason(old, add string) string {
	if slices.Contains(strings.Split(old, "; "), add) {
		return old
	}
	return old + "; " + add
}

func containerReason(devs []device.USBDevice) string {
	parts := []string{}
	for _, d := range devs {
		parts = append(parts, "USB device "+d.VendorID+":"+d.ProductID+" needs a container restart")
	}
	slices.Sort(parts)
	return strings.Join(slices.Compact(parts), "; ")
}

// startDrain runs a drain for scope name; w.mu is held.
func (w *Worker) startDrain(ctx context.Context, name, reason string, sc drain.Scope, restart []device.USBDevice) {
	dctx, cancel := context.WithCancel(ctx)
	now := w.o.Now()
	r := &drainRec{cancel: cancel, restart: restart, drain: device.Drain{
		Scope: name, Reason: reason, Since: now, Deadline: now.Add(device.DrainDeadline),
		Held: nonNil(sc.Held), Refused: nonNil(sc.Refused), Scanners: nonNil(sc.Scanners),
		Waiting: []device.Activity{}, Unfollowed: nonNil(sc.Unfollowed),
	}}
	sc.Name, sc.Reason = name, reason
	w.drains[name] = r
	slog.Info("restart pending", "scope", name, "reason", reason)
	go func() {
		forced, err := w.o.Drain.Wait(dctx, sc, func(d device.Drain) {
			w.mu.Lock()
			d.Reason = r.drain.Reason
			r.drain = d
			w.mu.Unlock()
			w.notify()
		})
		w.mu.Lock()
		r.ended, r.err = true, err
		w.mu.Unlock()
		if forced {
			slog.Warn("restart forced at the drain deadline", "scope", name)
		}
		w.poke()
	}()
}

// endContainer writes the ledger, then ends the container; w.mu is held.
func (w *Worker) endContainer(r *drainRec) {
	r.done = true
	if err := w.ledger().Add(r.restart, w.o.Open); err != nil {
		slog.Warn("write the USB restart ledger", "err", err)
	}
	slog.Info("restarting the device container", "reason", r.drain.Reason)
	if err := w.o.Scan("q"); err != nil {
		slog.Error("end the device container", "err", err)
	}
}

// endService writes the service's new env and hash, then restarts it; w.mu is held.
func (w *Worker) endService(name string, r *drainRec, svcs []Service) {
	i := slices.IndexFunc(svcs, func(sv Service) bool { return sv.Name == name })
	if i < 0 {
		delete(w.drains, name)
		return
	}
	sv, dir := svcs[i], w.dir(name)
	st, _ := s6.ReadStatus(dir)
	changed, err := s6.WriteService(w.o.Settings.ScanDir, name, sv.Kind, sv.Env, sv.Hash)
	if err != nil || !changed {
		if err != nil {
			slog.Warn("rewrite service", "service", name, "err", err)
		}
		delete(w.drains, name)
		return
	}
	r.done, r.oldPID = true, st.PID
	if err := w.o.Control(dir, "r"); err != nil {
		slog.Warn("restart service", "service", name, "err", err)
		delete(w.drains, name)
	}
}

// held is the sorted queue ids the running drains hold; w.mu is held.
func (w *Worker) held() []string {
	var ids []string
	for _, r := range w.drains {
		ids = append(ids, r.drain.Held...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// Holding says whether PAPPL should hold new jobs on queueID: a drain whose Held includes it runs.
func (w *Worker) Holding(queueID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Contains(w.held(), queueID)
}

// scope builds the drain scope of service name (or the container) from the plan; w.mu is held.
func (w *Worker) scope(name string, svcs []Service, in input) drain.Scope {
	ports := w.o.Settings.ports()
	sc := drain.Scope{Nodes: map[string]string{}}
	simScanner := in.spec != nil && slices.ContainsFunc(in.spec.Scanners, func(s device.ScannerSpec) bool { return s.Family == "sim" })
	for _, sv := range svcs {
		if name != device.DrainContainer && sv.Name != name {
			continue
		}
		switch sv.Kind {
		case KindPrinterApp:
			sc.Held = append(sc.Held, sv.Printers...)
			for _, q := range in.queues {
				if q.PrinterURI != "" && slices.Contains(sv.Printers, q.ID) {
					sc.Printers = append(sc.Printers, drain.Printer{ID: q.ID, URI: q.PrinterURI})
				}
			}
		case KindSimPrinter:
			sc.Refused = append(sc.Refused, sv.Printers...)
			sc.Polled = append(sc.Polled, drain.Endpoint{
				Kind: device.ActivityJob, ID: sv.Printers[0], URI: "ipp://127.0.0.1:" + sv.Env["PORT"] + "/ipp/print",
			})
		case KindIPPUSB:
			sc.Refused = append(sc.Refused, sv.Printers...)
			sc.Scanners = append(sc.Scanners, sv.Scanners...)
			sc.Polled = append(sc.Polled, browsed(in.services, ports.IPPUSBMin, ports.IPPUSBMax, true)...)
		case KindAirSane:
			sc.Scanners = append(sc.Scanners, sv.Scanners...)
			for _, k := range sv.usb {
				for _, d := range in.attached {
					if d.Key() == k {
						id := ""
						for _, s := range in.spec.Scanners {
							if s.USB == k && s.Family == "airsane" {
								id = s.ID
								break
							}
						}
						sc.Nodes[filepath.Join(usbRoot, d.Node())] = id
					}
				}
			}
			if simScanner {
				sc.Polled = append(sc.Polled, browsed(in.services, ports.ESCL, ports.ESCL, false)...)
			}
		}
	}
	slices.SortFunc(sc.Polled, func(a, b drain.Endpoint) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.URI, b.URI), cmp.Compare(a.Service, b.Service))
	})
	sc.Polled = slices.CompactFunc(sc.Polled, func(a, b drain.Endpoint) bool { return a.Kind == b.Kind && a.URI == b.URI })
	return sc
}

// browsed are the polled endpoints of the browsed instances on ports lo..hi:
// _uscan._tcp always, _ipp._tcp when jobs is set.
func browsed(services []device.DNSSDService, lo, hi int, jobs bool) []drain.Endpoint {
	var out []drain.Endpoint
	for _, sv := range services {
		if sv.Port < lo || sv.Port > hi {
			continue
		}
		base := "127.0.0.1:" + strconv.Itoa(sv.Port) + "/"
		switch {
		case sv.Type == device.ServiceIPP && jobs:
			out = append(out, drain.Endpoint{Kind: device.ActivityJob, Service: sv.Name, URI: "ipp://" + base + strings.TrimPrefix(sv.TXT["rp"], "/")})
		case sv.Type == device.ServiceUScan:
			out = append(out, drain.Endpoint{Kind: device.ActivityScan, Service: sv.Name, URI: "http://" + base + strings.TrimPrefix(sv.TXT["rs"], "/")})
		}
	}
	return out
}

// Status is the worker's state for the report.
func (w *Worker) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := Status{Phase: device.PhaseRunning, USBDenied: nonNil(slices.Clone(w.denied)), Blobs: slices.Clone(w.blobs), Drains: []device.Drain{}}
	if st.Blobs == nil {
		st.Blobs = []device.BlobStatus{}
	}
	for _, n := range slices.Sorted(maps.Keys(w.drains)) {
		d := w.drains[n].drain
		d.Held, d.Refused, d.Scanners = slices.Clone(d.Held), slices.Clone(d.Refused), slices.Clone(d.Scanners)
		d.Waiting, d.Unfollowed = slices.Clone(d.Waiting), slices.Clone(d.Unfollowed)
		st.Drains = append(st.Drains, d)
	}
	var pending, failures []string
	for _, f := range w.ensureWant {
		fs := w.families[f]
		switch {
		case fs == nil:
		case fs.fetching && fs.progress != "":
			pending = append(pending, "downloading driver "+f+" ("+fs.progress+")")
		case fs.fetching:
			pending = append(pending, "downloading driver "+f)
		case fs.err != nil:
			failures = append(failures, w.driverFailure(f, fs))
		}
	}
	if w.installing {
		pending = append(pending, "downloading vendor blobs")
	}
	if !w.avahi && len(w.planned) > 0 {
		pending = append(pending, "waiting for Avahi")
	}
	for _, n := range w.down {
		pending = append(pending, "starting "+n)
	}
	for _, n := range slices.Sorted(maps.Keys(w.blocked)) {
		if why := w.blocked[n]; !strings.HasPrefix(why, "driver ") { // driver failures are listed above
			failures = append(failures, why)
		}
	}
	if w.planErr != nil {
		failures = append(failures, w.planErr.Error())
	}
	switch {
	case w.watchErr != nil:
		st.Phase, st.Message = device.PhaseFailed, w.watchErr.Error()
	case w.planErr != nil && len(w.planned) == 0,
		len(w.planned) > 0 && len(w.blocked) == len(w.planned):
		st.Phase, st.Message = device.PhaseFailed, strings.Join(failures, "; ")
	case len(pending) > 0:
		st.Phase, st.Message = device.PhasePending, strings.Join(slices.Concat(pending, failures), "; ")
	default:
		st.Message = strings.Join(failures, "; ")
	}
	return st
}

// Events calls changed whenever Status() differs from the value it last
// signalled, until ctx ends.
func (w *Worker) Events(ctx context.Context, changed func()) error {
	var last Status
	return w.listen(ctx, w.subs, func() { last = w.Status() }, func() bool {
		st := w.Status()
		if reflect.DeepEqual(st, last) {
			return false
		}
		last = st
		return true
	}, changed)
}

// ServiceEvents calls changed when an s6 service starts or stops, or is
// added or removed, until ctx ends.
func (w *Worker) ServiceEvents(ctx context.Context, changed func()) error {
	return w.listen(ctx, w.svcSubs, func() {}, func() bool { return true }, changed)
}

// listen registers before start takes its first snapshot, so no change in between is lost.
func (w *Worker) listen(ctx context.Context, set map[chan struct{}]bool, start func(), differs func() bool, changed func()) error {
	ch := make(chan struct{}, 1)
	w.mu.Lock()
	set[ch] = true
	w.mu.Unlock()
	start()
	defer func() {
		w.mu.Lock()
		delete(set, ch)
		w.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ch:
			if differs() {
				changed()
			}
		}
	}
}

// Gate is "" when queue q may be reconciled, else why not: its family's
// driver is downloading or failed.
func (w *Worker) Gate(q device.QueueSpec) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.in.spec == nil {
		return ""
	}
	i := slices.IndexFunc(w.in.spec.Printers, func(p device.PrinterSpec) bool { return p.ID == q.ID })
	if i < 0 {
		return ""
	}
	f := w.in.spec.Printers[i].Family
	fs := w.families[f]
	switch {
	case fs == nil || fs.installed:
		return ""
	case fs.err != nil:
		return w.driverFailure(f, fs)
	default:
		return "driver " + f + " is downloading"
	}
}

// SystemURL maps a queue's ipp://127.0.0.1:<catalog port>/ipp/system to the
// printer application's port in this container.
func (w *Worker) SystemURL(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return uri
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		return uri
	}
	i := 0
	for _, f := range w.o.Catalog.Printers {
		if f.App == "" {
			continue
		}
		if f.Port == port {
			u.Host = u.Hostname() + ":" + strconv.Itoa(w.o.Settings.ports().IPP+i)
			return u.String()
		}
		i++
	}
	return uri
}
