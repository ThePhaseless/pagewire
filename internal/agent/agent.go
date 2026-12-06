package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/dnssd"
	"github.com/ThePhaseless/pagewire/internal/drain"
	"github.com/ThePhaseless/pagewire/internal/drivers"
	"github.com/ThePhaseless/pagewire/internal/ippnotify"
	"github.com/ThePhaseless/pagewire/internal/pappl"
	"github.com/ThePhaseless/pagewire/internal/printing"
	"github.com/ThePhaseless/pagewire/internal/s6"
	"github.com/ThePhaseless/pagewire/internal/scanning"
	"github.com/ThePhaseless/pagewire/internal/services"
	"github.com/ThePhaseless/pagewire/internal/usb"
)

const (
	// shortcut: an unreachable panel announces nothing when it is back; a panel-to-agent push would make it reactive
	minBackoff       = time.Second
	maxBackoff       = 30 * time.Second
	reconcileTimeout = 30 * time.Second
	// debounce gathers a burst of events (a replug, Avahi start-up, a queue
	// re-created) into one cycle.
	debounce = 200 * time.Millisecond
	// pendingRetry is the first re-check of a pending queue whose device is
	// present; it doubles up to pendingRetryMax while the queue stays pending.
	pendingRetry    = 30 * time.Second
	pendingRetryMax = 5 * time.Minute

	// MsgNoSystemURI is the QueueResult message for a desired queue whose
	// SystemURI is empty, or that Core.SystemURL translates to "".
	MsgNoSystemURI = "queue has no system URI"
	// msgUSBFallback is appended to the report's Message while the USB event
	// source is down (A23).
	msgUSBFallback = "USB events unavailable; re-reading USB devices at each report"
)

// Browser watches DNS-SD for the given service types. It calls update with
// this host's full service list on start and after each change, and blocks
// until ctx ends or the bus connection is lost; any other return makes Loop
// return that error.
type Browser func(ctx context.Context, types []string, update func([]device.DNSSDService)) error

// LocalStatus is what the device container reports of itself, copied into
// every report (heartbeats included).
type LocalStatus struct {
	Phase, Message   string
	USBDenied        []string
	Ports            device.Ports
	AdvertiseAddress string
	ReachAddress     string
	Drains           []device.Drain
}

// Core is the transport-independent agent: one cycle's logic plus Loop. Make
// it with NewCore (a zero Core panics in Loop) and set the exported fields
// before calling Loop; they must not change afterwards.
//
// Loop runs a cycle only when something changed: an event source fired, the
// desired state changed, Wake was called, or a queue retry is due. Between
// cycles it re-sends the last report as its heartbeat.
type Core struct {
	PodUID    string
	Workload  string // reported as AgentReport.Workload (Spec.Node)
	Inventory device.Inventory
	// Instance is random hex per Core, sent in every report with a Seq
	// counting from 1, so the controller can tell a late report from a new one.
	Instance string
	// Attached lists the USB devices attached now (sysfs); nil: not reported.
	// Called from the Loop goroutine, once per cycle.
	Attached   func() []device.USBDevice
	ProbeNodes []string                   // the usbfs nodes found at start, copied into every report; nil: unknown
	Blobs      func() []device.BlobStatus // nil: no blob reporting; called from the Loop goroutine, once per cycle
	// Reprobe returns the inventory after Attached changed (all false: read
	// the device IDs of new keys only) or after a Recheck (all true). nil:
	// the inventory never changes. Called from the Loop goroutine.
	Reprobe func(prev device.Inventory, attached []device.USBDevice, all bool) device.Inventory
	// SystemURL translates a queue's SystemURI to the URL the agent connects
	// to; "" reports the queue as MsgNoSystemURI. nil is identity. The device
	// container maps catalog ports to its settings ports; the sim reaches its
	// fakes on random ports. Called from the Loop goroutine, once per cycle.
	SystemURL func(systemURI string) string
	Browse    Browser // nil: no DNS-SD browsing
	// USBEvents blocks until ctx ends and calls changed when the attached USB
	// devices may have changed (usb.Watch), once as soon as it listens; nil:
	// Attached changes only show on other events. When it returns early, the
	// heartbeat re-reads Attached (usbFallback).
	USBEvents func(ctx context.Context, changed func()) error
	// LocalEvents is a source like USBEvents for Local and Blobs: each event
	// rebuilds and re-sends the report, reconciling nothing.
	LocalEvents func(ctx context.Context, changed func()) error
	// ServiceEvents is a source like USBEvents for the device's services: each
	// event reconciles every queue (an app started or stopped).
	ServiceEvents func(ctx context.Context, changed func()) error
	// Stage is called every cycle with the desired StageEULAs (nil before the
	// first DesiredState) and returns their current texts; nil: none reported.
	// It must not block on downloads (Stager.Stage does not).
	Stage func(ctx context.Context, refs []device.EULARef) []device.EULAText
	// Desired gets the desired state and the cycle's inputs after every cycle;
	// it must not block. nil: none.
	Desired func(ds *device.DesiredState, attached []device.USBDevice, queues []device.QueueResult, services []device.DNSSDService)
	// Activity gets the panel's work in flight whenever it changes; nil: none.
	Activity func([]device.Activity)
	// Recheck is called when the desired Recheck changes and once when the
	// report path recovers after a failure; nil: none.
	Recheck func()
	Local   func() LocalStatus // called for every report; nil: none
	// Gate returns why a queue must not be reconciled now ("" when it may);
	// such a queue is a QueueError with that message. nil: never.
	Gate func(q device.QueueSpec) string
	Hold func(id string) bool // passed to pappl.Reconcile; nil: never hold
	// Claimed says whether a process other than a printer application holds
	// the usbfs node (USBDevice.Node form) open; WatchNodes adds a watch on
	// the nodes before it returns and calls changed with the node after each
	// open or close of one, "" when events were lost (usb.WatchNodes). Both
	// nil: no claim watching.
	Claimed    func(node string) bool
	WatchNodes func(ctx context.Context, nodes []string, changed func(node string)) error

	minBackoff time.Duration
	maxBackoff time.Duration
	agentWait  time.Duration // the hold a report asks for; device.AgentWait
	// papplClients are keyed by resolved system URL, made on first use and
	// kept for the agent's life: each remembers its Find-Devices choices.
	// shortcut: clients of URLs no longer desired (sim re-Applies) stay; bounded by the re-Applies of one session.
	papplClients map[string]*pappl.Client
	after        func(time.Duration) <-chan time.Time
	wake         chan struct{}
	abort        context.CancelCauseFunc // ends Loop with an error
	usbFailed    atomic.Bool             // the USB event source stopped

	// Touched only by the Loop goroutine.
	desired     *device.DesiredState
	recheck     bool // the next cycle reprobes every device
	seq         uint64
	attached    []device.USBDevice            // the last cycle's Attached
	results     map[string]urlResult          // the last reconcile per system URL
	watchers    map[string]context.CancelFunc // PAPPL watches per system URL
	errFails    int                           // reconciles in a row with a queue error
	pendFails   int                           // reconciles in a row with a pending queue whose device is present
	retry       <-chan time.Time              // the queue retry; nil: none
	retryURLs   []string                      // the system URLs retry reconciles
	browsing    bool                          // a Browse runs or ran for browseTypes
	browseTypes []string
	browseStop  context.CancelFunc
	claimNodes  map[string]string // watched node -> system URL of its pending queue
	claimStop   context.CancelFunc
	released    map[string]string // node -> URL: released once this pending episode

	mu        sync.Mutex // guards the fields below
	dirty     dirty
	services  []device.DNSSDService
	browseGen int               // the running Browse; older ones' updates are dropped
	claimed   map[string]bool   // watched nodes claimed at the last scan
	closes    map[string]bool   // claimed nodes with an event since the last cycle; "": all
	failing   map[string]string // problem key -> the message logged when it started
}

// dirty is what the next cycle must reconcile.
type dirty struct {
	all  bool            // every queue: Wake, a desired change, a USB change, a service change
	urls map[string]bool // the queues of these system URLs: a PAPPL event, a retry, a released claim
	// reset restarts the retry backoffs: set by events, never by the retry
	// timer, so a failure that persists still backs off.
	reset bool
}

func (d *dirty) url(u string) {
	if d.urls == nil {
		d.urls = map[string]bool{}
	}
	d.urls[u] = true
}

// urlResult is one system URL's last reconcile: the queue ids, in order, and
// their results.
type urlResult struct {
	ids []string
	res []device.QueueResult
}

// NewCore returns a Core reporting inv as pod podUID.
func NewCore(podUID string, inv device.Inventory) *Core {
	id := make([]byte, 8)
	_, _ = rand.Read(id) // never fails (crypto/rand panics instead)
	return &Core{
		PodUID: podUID, Inventory: inv, Instance: hex.EncodeToString(id),
		minBackoff: minBackoff, maxBackoff: maxBackoff, agentWait: device.AgentWait,
		after: time.After, wake: make(chan struct{}, 1),
		papplClients: map[string]*pappl.Client{}, results: map[string]urlResult{}, watchers: map[string]context.CancelFunc{},
		claimNodes: map[string]string{}, released: map[string]string{}, failing: map[string]string{},
	}
}

// Wake makes Loop run a full cycle soon, every queue reconciled even when
// nothing it watches changed (the sim's re-Apply moves its PAPPL fakes; a
// staged EULA finished). It never blocks and is safe to call from any
// goroutine.
func (c *Core) Wake() { c.poke(func(d *dirty) { d.all, d.reset = true, true }) }

// poke applies mark (nil: none) to the dirty set and wakes Loop. Event
// sources call it from their own goroutines.
func (c *Core) poke(mark func(*dirty)) {
	if mark != nil {
		c.mu.Lock()
		mark(&c.dirty)
		c.mu.Unlock()
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Loop runs cycles until ctx is done. Each report goes out with Wait, so the
// control plane holds it until the desired state changes or AgentWait passes;
// its return is the heartbeat, which re-sends the last report without a
// cycle. A changed DesiredState (compared whole, never by Version) runs a
// cycle at once, except a change of Activity alone, which is passed on and
// reported at once without one; an event, Wake or a due queue retry cancels
// the held report and runs one after a 200 ms debounce. While report fails
// Loop backs off from 1 s to 30 s. Loop is the only caller of report; a
// result that arrives after ctx is done is dropped. It returns once its event
// sources have stopped: nil when ctx ended, else the error that ended it (a
// Browse that lost the bus).
func (c *Core) Loop(ctx context.Context, report device.ReportFunc) error {
	parent := ctx
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c.abort = cancel
	end := func() error {
		if parent.Err() != nil {
			return nil
		}
		return context.Cause(ctx)
	}
	// No mark: cycle reconciles every queue only when Attached differs (a replug changes the address).
	c.source(ctx, &wg, "usb", msgUSBFallback, c.USBEvents, nil, func() { c.usbFailed.Store(true) })
	c.source(ctx, &wg, "local", "device status events unavailable", c.LocalEvents, nil, nil)
	c.source(ctx, &wg, "services", "service events unavailable", c.ServiceEvents, func(d *dirty) { d.all, d.reset = true, true }, nil)

	c.poke(func(d *dirty) { d.all = true })
	var (
		last    device.AgentReport
		backoff time.Duration
		failed  bool
		cycle   = true
	)
	for ctx.Err() == nil {
		if cycle {
			last = c.cycle(ctx, &wg)
		}
		c.seq++
		r := c.stamp(last)
		sent := time.Now()
		res, interrupted := c.send(ctx, report, r)
		if ctx.Err() != nil {
			return end()
		}
		if interrupted {
			cycle = true
			continue
		}
		c.problem("report", "control plane unreachable", res.err)
		var wait time.Duration
		if res.err != nil {
			failed = true
			backoff = min(max(2*backoff, c.minBackoff), c.maxBackoff)
			wait = backoff
		} else {
			backoff = 0
			if failed && c.Recheck != nil {
				c.Recheck() // retries what failed while the panel was away
			}
			failed = false
			if c.desired == nil || !reflect.DeepEqual(*c.desired, res.ds) {
				cycle = c.setDesired(res.ds)
				continue
			}
			// An answer well before the hold ends comes from a control plane
			// that does not hold (an old one): keep the heartbeat at AgentWait.
			// shortcut: a host that dies sends nothing; a closed connection is already noticed, a silent one only by this deadline
			if took := time.Since(sent); took < c.agentWait/2 {
				wait = c.agentWait - took
			}
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return end()
			case <-c.wake:
				c.settle(ctx)
				cycle = true
				continue
			case <-c.retry:
				c.retryDue()
				cycle = true
				continue
			case <-c.after(wait):
			}
		}
		cycle = c.usbFallback()
	}
	return end()
}

// setDesired stores a changed desired state and reports whether it needs a
// cycle: a change of Activity alone is passed to Activity and needs none.
func (c *Core) setDesired(ds device.DesiredState) bool {
	prev := c.desired
	c.desired = &ds
	if c.Activity != nil && (prev == nil || !reflect.DeepEqual(prev.Activity, ds.Activity)) {
		c.Activity(ds.Activity)
	}
	if prev != nil && reflect.DeepEqual(sansActivity(*prev), sansActivity(ds)) {
		return false
	}
	if prev != nil && prev.Recheck != ds.Recheck {
		c.recheck = true
		if c.Recheck != nil {
			c.Recheck()
		}
	}
	c.poke(func(d *dirty) { d.all, d.reset = true, true })
	return true
}

// sansActivity is ds without Activity and the Version that covers it.
func sansActivity(ds device.DesiredState) device.DesiredState {
	ds = ds.SansActivity()
	ds.Version = ""
	return ds
}

// stamp makes the report to send from the last cycle's: its sequence, the
// desired version it holds and the device's own status, read now.
func (c *Core) stamp(last device.AgentReport) device.AgentReport {
	r := last
	r.Instance, r.Seq, r.Wait = c.Instance, c.seq, true
	if c.desired != nil {
		r.DesiredVersion = c.desired.Version
	}
	if c.Local != nil {
		l := c.Local()
		r.Phase, r.Message, r.Ports = l.Phase, l.Message, l.Ports
		r.AdvertiseAddress, r.ReachAddress = l.AdvertiseAddress, l.ReachAddress
		if l.USBDenied != nil {
			r.USBDenied = l.USBDenied
		}
		if l.Drains != nil {
			r.Drains = l.Drains
		}
	}
	if c.usbFailed.Load() {
		if r.Message != "" {
			r.Message += "; "
		}
		r.Message += msgUSBFallback
	}
	return r
}

// usbFallback reports whether the heartbeat must run a cycle: only while the
// USB event source is down, and only when the attached list changed.
// shortcut: with no uevent socket nothing announces a plug-in; the uevent source working again would make it reactive
func (c *Core) usbFallback() bool {
	if !c.usbFailed.Load() || c.Attached == nil {
		return false
	}
	return !reflect.DeepEqual(c.Attached(), c.attached)
}

// send runs report in its own goroutine and returns its answer, or cancels it
// and returns interrupted when an event, Wake or the queue retry comes first.
func (c *Core) send(ctx context.Context, report device.ReportFunc, r device.AgentReport) (answer, bool) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan answer, 1)
	go func() {
		ds, err := report(rctx, r)
		ch <- answer{ds, err}
	}()
	woke := false
	select {
	case res := <-ch:
		return res, false
	case <-ctx.Done():
		return answer{}, false
	case <-c.wake:
		woke = true
	case <-c.retry:
		c.retryDue()
	}
	cancel()
	select { // Loop stays the only caller of report
	case <-ch:
	case <-ctx.Done():
		return answer{}, false
	}
	if woke {
		c.settle(ctx)
	}
	return answer{}, true
}

// answer is one report's result.
type answer struct {
	ds  device.DesiredState
	err error
}

// settle waits out the debounce, so a burst of events runs one cycle.
func (c *Core) settle(ctx context.Context) {
	t := time.NewTimer(debounce)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// retryDue marks the queues the retry timer was armed for, and lets their
// released claims trigger again.
func (c *Core) retryDue() {
	c.retry = nil
	maps.DeleteFunc(c.released, func(_, u string) bool { return slices.Contains(c.retryURLs, u) })
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, u := range c.retryURLs {
		c.dirty.url(u)
	}
}

// source runs one event source until ctx ends; mark is what its events dirty.
// A source that stops early is logged, and failed (nil: none) is called.
func (c *Core) source(ctx context.Context, wg *sync.WaitGroup, key, msg string, run func(context.Context, func()) error, mark func(*dirty), failed func()) {
	if run == nil {
		return
	}
	wg.Go(func() {
		err := run(ctx, func() { c.poke(mark) })
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("stopped")
		}
		if failed != nil {
			failed()
		}
		c.problem(key, msg, err)
		c.poke(mark) // events may have been missed
	})
}

// cycle lists the attached devices, reprobes, re-reads blob statuses,
// collects staged EULA texts and the browsed services, and reconciles the
// desired PAPPL queues that are dirty, in that order. The other queues keep
// their last results. It hands the result to Desired.
func (c *Core) cycle(ctx context.Context, wg *sync.WaitGroup) device.AgentReport {
	select { // this cycle takes every pending event
	case <-c.wake:
	default:
	}
	c.mu.Lock()
	d := c.dirty
	c.dirty = dirty{}
	closes := c.closes
	c.closes = nil
	c.mu.Unlock()

	r := device.AgentReport{
		PodUID: c.PodUID, Workload: c.Workload, ProbeNodes: c.ProbeNodes,
		Services: []device.DNSSDService{}, Queues: []device.QueueResult{}, Blobs: []device.BlobStatus{}, EULAs: []device.EULAText{},
		USBDenied: []string{}, Drains: []device.Drain{},
	}
	if c.Attached != nil {
		r.Attached = c.Attached()
	}
	if !reflect.DeepEqual(r.Attached, c.attached) {
		if added(c.attached, r.Attached) {
			// A device came: PAPPL may list it now, so skip the listed-nothing backoff.
			for _, cl := range c.papplClients {
				cl.DeviceChanged()
			}
			if c.Reprobe != nil && !c.recheck {
				c.Inventory = c.Reprobe(c.Inventory, r.Attached, false)
			}
		}
		d.all, d.reset = true, true
	}
	c.attached = r.Attached
	if c.recheck {
		c.recheck = false
		if c.Reprobe != nil {
			c.Inventory = c.Reprobe(c.Inventory, r.Attached, true)
		}
	}
	r.Inventory = c.Inventory
	if r.Inventory.Devices == nil {
		r.Inventory.Devices = []device.USBDevice{}
	}
	c.claimsReleased(closes, &d)
	if c.Blobs != nil {
		if b := c.Blobs(); b != nil {
			r.Blobs = b
		}
	}
	types := device.BrowseTypes
	var stage []device.EULARef
	if c.desired != nil {
		r.AppliedHash, types, stage = c.desired.Hash, c.desired.Browse, c.desired.StageEULAs
	}
	if c.Stage != nil {
		if e := c.Stage(ctx, stage); e != nil {
			r.EULAs = e
		}
	}
	c.syncBrowse(ctx, wg, types)
	c.mu.Lock()
	if c.services != nil {
		r.Services = slices.Clone(c.services)
	}
	c.mu.Unlock()
	var qs []device.QueueSpec
	if c.desired != nil {
		qs = c.desired.Queues
	}
	r.Queues = c.reconcile(ctx, wg, qs, d, r.Attached)
	if c.Desired != nil {
		c.Desired(c.desired, r.Attached, r.Queues, r.Services)
	}
	return r
}

// added reports whether now holds a device key that before lacks.
func added(before, now []device.USBDevice) bool {
	for _, d := range now {
		if !slices.ContainsFunc(before, func(b device.USBDevice) bool { return b.Key() == d.Key() }) {
			return true
		}
	}
	return false
}

// present reports whether the queue's device counts as attached for the
// pending retry: Attached unknown (nil), a device without a USB key (a queue
// found by DeviceID only), or its key in Attached.
func present(attached []device.USBDevice, dev device.USBDevice) bool {
	k := dev.Key()
	return attached == nil || k == (device.USBKey{}) ||
		slices.ContainsFunc(attached, func(a device.USBDevice) bool { return a.Key() == k })
}

// reconcile groups the queues by printer application (resolved system URL),
// keeps one PAPPL watch per URL, and reconciles each dirty group with its own
// timeout; clean groups keep their last results. The results come back in the
// order of qs. When it reconciled anything it re-arms the queue retry. Then
// it follows the claims on the nodes of pending queues.
func (c *Core) reconcile(ctx context.Context, wg *sync.WaitGroup, qs []device.QueueSpec, d dirty, attached []device.USBDevice) []device.QueueResult {
	out := make([]device.QueueResult, len(qs))
	urlOf := make([]string, len(qs))
	groups := map[string][]int{}
	var urls []string
	for i, q := range qs {
		url := q.SystemURI
		if url != "" && c.SystemURL != nil {
			url = c.SystemURL(url)
		}
		if url == "" {
			out[i] = device.QueueResult{ID: q.ID, State: device.QueueError, Message: MsgNoSystemURI}
			continue
		}
		// Gate holds a whole family back (its driver), so a URL's queues are
		// gated together and Reconcile never deletes a gated sibling.
		if c.Gate != nil {
			if msg := c.Gate(q); msg != "" {
				out[i] = device.QueueResult{ID: q.ID, State: device.QueueError, Message: msg}
				continue
			}
		}
		if _, ok := groups[url]; !ok {
			urls = append(urls, url)
		}
		groups[url] = append(groups[url], i)
		urlOf[i] = url
	}
	c.syncWatchers(ctx, wg, urls)
	maps.DeleteFunc(c.results, func(u string, _ urlResult) bool { _, ok := groups[u]; return !ok })

	ran := false
	for _, url := range urls {
		ids := make([]string, 0, len(groups[url]))
		for _, i := range groups[url] {
			ids = append(ids, qs[i].ID)
		}
		prev, ok := c.results[url]
		if ok && !d.all && !d.urls[url] && slices.Equal(prev.ids, ids) {
			for j, i := range groups[url] {
				out[i] = prev.res[j]
			}
			continue
		}
		wants := make([]device.QueueSpec, 0, len(groups[url]))
		for _, i := range groups[url] {
			wants = append(wants, qs[i])
		}
		rctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
		res := pappl.Reconcile(rctx, c.client(url), wants, c.Hold)
		cancel()
		for j, i := range groups[url] {
			out[i] = res[j]
		}
		c.results[url] = urlResult{ids: ids, res: res}
		ran = true
	}
	if ran {
		c.armRetry(qs, out, urls, groups, attached, d.reset)
	}
	c.syncClaims(ctx, qs, out, urlOf, attached)
	return out
}

func (c *Core) client(url string) *pappl.Client {
	cl := c.papplClients[url]
	if cl == nil {
		cl = pappl.New(url)
		c.papplClients[url] = cl
	}
	return cl
}

// armRetry sets the queue retry after a reconcile: a queue error retries its
// URL after 1 s, doubling to 30 s per reconcile in a row with an error; a
// pending queue whose device is present after 30 s, doubling to 5 min. A
// pending queue whose USB device is known absent gets no timer: its device
// coming back is a USB event. The events of a queue reconcile (a released
// claim among them) cut the timer short.
// shortcut: a queue error from a running app, a printer that warms up while plugged in and a claim held outside the container send no event; a readiness signal from PAPPL or the printer would make it reactive
func (c *Core) armRetry(qs []device.QueueSpec, out []device.QueueResult, urls []string, groups map[string][]int, attached []device.USBDevice, reset bool) {
	if reset {
		c.errFails, c.pendFails = 0, 0
	}
	var errs, pend bool
	c.retryURLs = nil
	for _, url := range urls {
		hit := false
		for _, i := range groups[url] {
			switch {
			case out[i].State == device.QueueError:
				errs, hit = true, true
			case out[i].State == device.QueuePending && present(attached, qs[i].Device):
				pend, hit = true, true
			}
		}
		if hit {
			c.retryURLs = append(c.retryURLs, url)
		}
	}
	c.retry = nil
	switch {
	case errs:
		c.errFails, c.pendFails = c.errFails+1, 0
		c.retry = c.after(doubled(c.minBackoff, c.maxBackoff, c.errFails))
	case pend:
		c.errFails, c.pendFails = 0, c.pendFails+1
		c.retry = c.after(doubled(pendingRetry, pendingRetryMax, c.pendFails))
	default:
		c.errFails, c.pendFails = 0, 0
	}
}

// doubled is first doubled for each of n-1 failures, capped at most.
func doubled(first, most time.Duration, n int) time.Duration {
	d := first
	for i := 1; i < n && d < most; i++ {
		d *= 2
	}
	return min(d, most)
}

// syncClaims follows the usbfs nodes of pending queues whose device is
// present (A27): another process in the container may hold the node, and
// the queue can become listable when it closes it. A node that triggered
// (released) stays out until its queue leaves pending or the queue retry
// fires for its URL, so a misjudged holder costs one reconcile, never a loop.
// The watch on a changed set is in place before the scan, so no close is
// lost between them.
func (c *Core) syncClaims(ctx context.Context, qs []device.QueueSpec, out []device.QueueResult, urlOf []string, attached []device.USBDevice) {
	if c.Claimed == nil || c.WatchNodes == nil {
		return
	}
	pend := map[string]string{}
	for i, q := range qs {
		k := q.Device.Key()
		if out[i].State != device.QueuePending || urlOf[i] == "" || k == (device.USBKey{}) {
			continue
		}
		for _, a := range attached {
			if a.Key() == k {
				pend[a.Node()] = urlOf[i]
			}
		}
	}
	maps.DeleteFunc(c.released, func(n, _ string) bool { _, ok := pend[n]; return !ok })
	want := maps.Clone(pend)
	maps.DeleteFunc(want, func(n, _ string) bool { _, ok := c.released[n]; return ok })
	watching := true
	if !maps.Equal(want, c.claimNodes) {
		if c.claimStop != nil {
			c.claimStop()
			c.claimStop = nil
		}
		c.claimNodes = want
		if len(want) > 0 {
			wctx, stop := context.WithCancel(ctx)
			err := c.WatchNodes(wctx, slices.Sorted(maps.Keys(want)), c.nodeChanged)
			c.problem("claims", "USB node events unavailable; pending queues wait for their retry", err)
			if err != nil {
				stop()
				watching = false
			} else {
				c.claimStop = stop
			}
		}
	} else {
		watching = c.claimStop != nil
	}
	claimed := map[string]bool{}
	if watching {
		for n := range want {
			if c.Claimed(n) {
				claimed[n] = true
			}
		}
	}
	c.mu.Lock()
	c.claimed = claimed
	c.mu.Unlock()
}

// nodeChanged records an event on a node claimed at the last scan ("": all
// of them) and wakes Loop, which looks at it in the next cycle. It runs on
// WatchNodes' goroutine.
func (c *Core) nodeChanged(node string) {
	c.mu.Lock()
	hit := node == "" || c.claimed[node]
	if hit {
		if c.closes == nil {
			c.closes = map[string]bool{}
		}
		c.closes[node] = true
	}
	c.mu.Unlock()
	if hit {
		c.poke(nil)
	}
}

// claimsReleased handles the node events since the last cycle: a node that
// was claimed at the last scan and is no longer claimed lets PAPPL list its
// device at once (DeviceChanged lifts findBackoff) and reconciles its URL.
func (c *Core) claimsReleased(closes map[string]bool, d *dirty) {
	if len(closes) == 0 {
		return
	}
	c.mu.Lock()
	claimed := maps.Clone(c.claimed)
	c.mu.Unlock()
	for node, url := range c.claimNodes {
		if !claimed[node] || !closes[""] && !closes[node] || c.Claimed(node) {
			continue
		}
		c.client(url).DeviceChanged()
		d.url(url)
		d.reset = true
		c.released[node] = url
		c.mu.Lock()
		delete(c.claimed, node)
		c.mu.Unlock()
	}
}

// syncWatchers keeps one PAPPL system watch per URL in urls and stops the
// others.
func (c *Core) syncWatchers(ctx context.Context, wg *sync.WaitGroup, urls []string) {
	for u, stop := range c.watchers {
		if !slices.Contains(urls, u) {
			stop()
			delete(c.watchers, u)
		}
	}
	for _, u := range urls {
		if _, ok := c.watchers[u]; ok {
			continue
		}
		wctx, stop := context.WithCancel(ctx)
		c.watchers[u] = stop
		cl := c.client(u)
		wg.Go(func() { c.watchPAPPL(wctx, u, cl) })
	}
}

// watchPAPPL marks url's queues dirty on each PAPPL queue event and after
// every (re)subscription. Without subscriptions (ErrUnsupported) it stops:
// the device's apps all support them (A24), and the URL's queues still
// reconcile on every other event. A refused subscription (ErrRefused)
// subscribes again after one lease, by when leaked subscriptions have expired.
func (c *Core) watchPAPPL(ctx context.Context, url string, cl *pappl.Client) {
	key := "watch " + url
	for {
		err := cl.Watch(ctx, func() {
			c.problem(key, "", nil)
			c.poke(func(d *dirty) { d.url(url); d.reset = true })
		})
		if ctx.Err() != nil {
			return
		}
		c.problem(key, "PAPPL events unavailable for "+url, err)
		if errors.Is(err, ippnotify.ErrUnsupported) {
			return
		}
		// shortcut: leaked subscriptions expire on the server's clock with no event; cancelling our own leaked ones (Get-Subscriptions plus Cancel-Subscription) would make it reactive
		if sleep(ctx, ippnotify.Lease*time.Second) != nil {
			return
		}
	}
}

// syncBrowse keeps one Browse running for types; a change of types restarts
// it with an empty service list.
func (c *Core) syncBrowse(ctx context.Context, wg *sync.WaitGroup, types []string) {
	if c.Browse == nil || c.browsing && slices.Equal(types, c.browseTypes) {
		return
	}
	if c.browseStop != nil {
		c.browseStop()
		c.browseStop = nil
	}
	types = slices.Clone(types)
	c.browsing, c.browseTypes = true, types
	c.mu.Lock()
	c.browseGen++
	gen := c.browseGen
	c.services = nil
	c.mu.Unlock()
	if len(types) == 0 {
		return
	}
	bctx, stop := context.WithCancel(ctx)
	c.browseStop = stop
	wg.Go(func() { c.browse(bctx, gen, types) })
}

// browse runs Browse once, storing each update and waking Loop. Browse
// returns only when ctx ends or the bus is lost, and the latter ends Loop.
func (c *Core) browse(ctx context.Context, gen int, types []string) {
	err := c.Browse(ctx, types, func(s []device.DNSSDService) {
		c.mu.Lock()
		current := c.browseGen == gen
		if current {
			c.services = slices.Clone(s)
		}
		c.mu.Unlock()
		if current {
			c.poke(nil)
		}
	})
	if ctx.Err() != nil {
		return
	}
	if err == nil {
		err = errors.New("stopped")
	}
	c.abort(fmt.Errorf("DNS-SD browse: %w", err))
}

// sleep waits d or until ctx ends, returning ctx.Err() then.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// problem logs a recurring failure only when it starts and when it ends, so a
// daemon that stays down does not log every cycle. Safe from any goroutine.
// A recovery may pass an empty msg: it logs the one logged at the start.
func (c *Core) problem(key, msg string, err error) {
	c.mu.Lock()
	was, failing := c.failing[key]
	if err != nil && !failing {
		c.failing[key] = msg
	} else if err == nil {
		delete(c.failing, key)
	}
	c.mu.Unlock()
	switch {
	case err != nil && !failing:
		slog.Warn(msg, "err", err)
	case err == nil && failing:
		slog.Info(was + ": recovered")
	}
}

// Config is `agent run`'s input (C2).
type Config struct {
	PanelURL    string // PAGEWIRE_PANEL_URL: the agent endpoint base
	Token       string // PAGEWIRE_AGENT_TOKEN; exactly one of Token and TokenFile
	TokenFile   string // PAGEWIRE_AGENT_TOKEN_FILE, re-read on every report
	Name        string // PAGEWIRE_DEVICE_NAME; "": the host name
	SysRoot     string // "": /sys
	DevRoot     string // "": /dev
	DBusAddress string // "": device.DBusAddress
	// Settings are the shared device settings (services.Load); Settings.DataDir
	// holds drivers, blobs and state.
	Settings       services.Settings
	DriverLock     string       // PAGEWIRE_DRIVER_LOCK
	DriverRegistry string       // PAGEWIRE_DRIVER_REGISTRY; "": the lock's
	Browse         Browser      // nil: dnssd.Browse on the bus connection
	Client         *http.Client // nil: a client with a timeout of AgentWait plus 15 s
}

// nameRE is a valid device name after lower-casing (C2).
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

// Run runs the device container's agent until ctx is done: it connects to the
// system bus once, probes, runs the services worker and reports to the panel.
// It returns an error on bad input, and when the bus connection is lost while
// ctx is live (s6 then restarts the agent).
func Run(ctx context.Context, cfg Config) error {
	core, report, err := newRun(cfg)
	if err != nil {
		return err
	}
	lock, err := drivers.ReadLock(cfg.DriverLock)
	if err != nil {
		return err
	}
	addr := cfg.DBusAddress
	if addr == "" {
		addr = device.DBusAddress
	}
	conn, err := dbus.Connect(addr)
	if err != nil {
		return fmt.Errorf("system bus: %w", err)
	}
	defer func() { _ = conn.Close() }()

	parent := ctx
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	avahiUp := make(chan struct{})
	go func() {
		if err := dnssd.WaitRunning(ctx, conn); err != nil {
			if ctx.Err() == nil {
				cancel(fmt.Errorf("wait for Avahi: %w", err))
			}
			return
		}
		close(avahiUp)
	}()
	s := cfg.Settings
	cat := catalog.Default()
	tracker := drain.New(drain.Options{
		ProcRoot: "/proc", Self: os.Getpid(),
		Jobs:    func(uri string) drain.JobSource { return printing.New(uri) },
		Scanner: func(url string) (drain.ScanStatus, error) { return scanning.NewMFP(url) },
	})
	worker := services.New(services.Options{
		Settings:   s,
		Drivers:    &drivers.Store{Root: filepath.Join(s.DataDir, "drivers"), Lock: lock, Registry: cfg.DriverRegistry},
		Catalog:    cat,
		BlobClient: &http.Client{Timeout: 10 * time.Minute},
		Open:       services.OpenNode,
		Scan:       func(cmd string) error { return s6.Scan(s.ScanDir, cmd) },
		Control:    s6.Control,
		Drain:      tracker,
		AvahiUp:    avahiUp,
		Wake:       core.Wake,
	})
	retryStage := core.Recheck
	core.Recheck = func() { worker.Recheck(); retryStage() }
	core.Desired = func(ds *device.DesiredState, attached []device.USBDevice, queues []device.QueueResult, svcs []device.DNSSDService) {
		if ds == nil {
			return // no answer yet: a nil spec would remove the services a restarted agent adopts
		}
		worker.SetDesired(ds.Spec, attached, queues, svcs)
	}
	core.Activity = worker.SetActivity
	core.Local = func() LocalStatus {
		st := worker.Status()
		return LocalStatus{
			Phase: st.Phase, Message: st.Message, USBDenied: st.USBDenied, Drains: st.Drains,
			Ports: s.Ports, AdvertiseAddress: services.Advertise(s), ReachAddress: s.ReachAddress,
		}
	}
	core.Blobs = func() []device.BlobStatus { return worker.Status().Blobs }
	core.LocalEvents = worker.Events
	core.ServiceEvents = worker.ServiceEvents
	core.Gate = worker.Gate
	core.Hold = worker.Holding
	core.SystemURL = worker.SystemURL
	core.Claimed, core.WatchNodes = claims("/proc", devRoot(cfg), appNames(cat))
	if core.Browse == nil {
		core.Browse = func(ctx context.Context, types []string, update func([]device.DNSSDService)) error {
			return dnssd.Browse(ctx, conn, types, update)
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := worker.Run(ctx); err != nil && ctx.Err() == nil {
			cancel(fmt.Errorf("services: %w", err))
		}
	}()
	err = core.Loop(ctx, report)
	cause := context.Cause(ctx)
	cancel(nil)
	<-done
	switch {
	case err != nil:
		return err
	case parent.Err() == nil && cause != nil:
		return cause
	}
	return nil
}

func devRoot(cfg Config) string {
	if cfg.DevRoot == "" {
		return "/dev"
	}
	return cfg.DevRoot
}

// appNames are the catalog's printer applications.
func appNames(cat *catalog.Catalog) []string {
	var apps []string
	for _, f := range cat.Printers {
		if f.App != "" {
			apps = append(apps, f.App)
		}
	}
	return apps
}

// newRun builds the Core and report function of `agent run` that need no bus:
// the probe, the USB source, the EULA stager and the panel transport.
func newRun(cfg Config) (*Core, device.ReportFunc, error) {
	if cfg.PanelURL == "" {
		return nil, nil, errors.New("agent run needs PAGEWIRE_PANEL_URL")
	}
	if (cfg.Token == "") == (cfg.TokenFile == "") {
		return nil, nil, errors.New("agent run needs exactly one of PAGEWIRE_AGENT_TOKEN and PAGEWIRE_AGENT_TOKEN_FILE")
	}
	host, _ := os.Hostname()
	name := cfg.Name
	if name == "" {
		name = host
	}
	name = strings.ToLower(name)
	if !nameRE.MatchString(name) {
		return nil, nil, fmt.Errorf("PAGEWIRE_DEVICE_NAME %q: want 1-63 of a-z 0-9 . -, starting and ending with a letter or digit", name)
	}
	sysRoot, dev := cfg.SysRoot, devRoot(cfg)
	if sysRoot == "" {
		sysRoot = "/sys"
	}
	core := NewCore(host, Probe(sysRoot, dev))
	core.Workload = name
	core.ProbeNodes = ProbeNodes(dev)
	// The control plane follows moved, gone and new devices through this list.
	core.Attached = func() []device.USBDevice {
		devs, err := usb.Enumerate(sysRoot)
		if err != nil {
			return nil
		}
		return devs
	}
	core.USBEvents = usb.Watch
	core.Reprobe = NewReprober(sysRoot, dev)
	stager := &Stager{Wake: core.Wake}
	if cfg.Settings.DataDir != "" {
		stager.Dir = filepath.Join(cfg.Settings.DataDir, "blobs")
	}
	core.Stage = stager.Stage
	core.Recheck = stager.Retry
	core.Browse = cfg.Browse
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: device.AgentWait + 15*time.Second} // the hold plus the round trip
	}
	token := func() (string, error) { return cfg.Token, nil }
	if cfg.TokenFile != "" {
		token = func() (string, error) {
			b, err := os.ReadFile(cfg.TokenFile) //nolint:gosec // path from PAGEWIRE_AGENT_TOKEN_FILE
			return string(b), err
		}
	}
	return core, httpReport(cfg.PanelURL, token, client), nil
}

func httpReport(baseURL string, token func() (string, error), client *http.Client) device.ReportFunc {
	url := strings.TrimSuffix(baseURL, "/") + device.AgentReportPath
	return func(ctx context.Context, r device.AgentReport) (device.DesiredState, error) {
		var ds device.DesiredState
		tok, err := token()
		if err != nil {
			return ds, err
		}
		body, err := json.Marshal(r)
		if err != nil {
			return ds, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return ds, err
		}
		req.Header.Set("Authorization", device.TokenScheme+" "+strings.TrimSpace(tok))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return ds, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return ds, fmt.Errorf("control plane answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ds); err != nil {
			return ds, fmt.Errorf("decode desired state: %w", err)
		}
		return ds, nil
	}
}
