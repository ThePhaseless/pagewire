//go:build integration

// Package integration runs the device container from compose.test.yaml (s6,
// dbus, avahi, ippeveprinter, AirSane with the SANE test backend,
// ps-printer-app from a driver bundle and the agent, all on the host network)
// and plays the panel for its agent. See README.md.
package integration

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenPrinting/goipp"

	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/ippcaps"
	"github.com/ThePhaseless/pagewire/internal/ippnotify"
	"github.com/ThePhaseless/pagewire/internal/pappl"
	"github.com/ThePhaseless/pagewire/internal/printing"
	"github.com/ThePhaseless/pagewire/internal/scanning"
)

// Fixed host ports from compose.test.yaml and the spec below.
const (
	controlPlaneAddr = "127.0.0.1:18081"
	papplSystemURI   = "ipp://127.0.0.1:18001/ipp/system"
	papplWebURL      = "http://127.0.0.1:18001"
	airsaneWebURL    = "http://127.0.0.1:18090"
	simPrinterURI    = "ipp://127.0.0.1:18631/ipp/print"
	simPrinter2URI   = "ipp://127.0.0.1:18632/ipp/print" // the two-queue print test's second device
	simPrinter2Addr  = "127.0.0.1:18632"
	queueName        = "it"
	workloadName     = "it" // PAGEWIRE_DEVICE_NAME in compose.test.yaml
	simLocation      = "Integration test"
)

// wantPorts are compose.test.yaml's PAGEWIRE_IPP_PORT, PAGEWIRE_IPPUSB_PORTS and PAGEWIRE_ESCL_PORT.
var wantPorts = device.Ports{IPP: 18001, IPPUSBMin: 18600, IPPUSBMax: 18609, ESCL: 18090}

// testSpec is the device spec the panel would send: one ps printer (a fixed
// fake USB key, never attached; its queues print to ippeveprinter), two
// simulated printers and the simulated scanner. it-sim-2 has an empty
// location, so its env file holds only a newline.
func testSpec() *device.Spec {
	return &device.Spec{
		Mode: device.ModeUSB,
		Node: workloadName,
		Printers: []device.PrinterSpec{
			{ID: "it-ps", Family: "ps", USB: device.USBKey{VendorID: "ffff", ProductID: "0001", Serial: "it"}},
			{ID: "it-ps-2", Family: "ps", USB: device.USBKey{VendorID: "ffff", ProductID: "0001", Serial: "it-2"}},
			{ID: "it-sim", Family: "sim", Name: "pagewire-it-sim", Location: simLocation, Port: 18631},
			{ID: "it-sim-2", Family: "sim", Name: "pagewire-it-sim-2", Location: "", Port: 18632},
		},
		Scanners: []device.ScannerSpec{{ID: "it-scan", Family: "sim"}},
	}
}

// controlPlane answers agent reports with its DesiredState and keeps every
// report. Like the panel, it holds a report that asks to wait
// (AgentReport.Wait) for the version the agent holds, until update changes
// the state, device.AgentWait passes or the request ends.
type controlPlane struct {
	token string

	mu      sync.Mutex
	desired device.DesiredState
	changed chan struct{} // closed and replaced by update
	reports []device.AgentReport
	subs    []chan struct{} // poked on each report
	errs    []string
}

func (cp *controlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != device.AgentReportPath {
		http.NotFound(w, r)
		return
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), device.TokenScheme+" ")
	if subtle.ConstantTimeCompare([]byte(got), []byte(cp.token)) != 1 {
		cp.fail("agent sent a wrong token")
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	}
	var rep device.AgentReport
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&rep); err != nil {
		cp.fail("malformed report: " + err.Error())
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cp.mu.Lock()
	cp.reports = append(cp.reports, rep)
	for _, ch := range cp.subs {
		poke(ch)
	}
	desired, changed := cp.desiredLocked()
	cp.mu.Unlock()
	if rep.Wait && rep.DesiredVersion == desired.Version {
		hold := time.NewTimer(device.AgentWait)
		select {
		case <-changed:
		case <-hold.C:
		case <-r.Context().Done():
		}
		hold.Stop()
		cp.mu.Lock()
		desired, _ = cp.desiredLocked()
		cp.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(desired)
}

// desiredLocked is the desired state with its Version, and the channel
// update closes when it changes; cp.mu must be held.
func (cp *controlPlane) desiredLocked() (device.DesiredState, <-chan struct{}) {
	if cp.changed == nil {
		cp.changed = make(chan struct{})
	}
	d := cp.desired
	d.Version = device.DesiredStateVersion(d)
	return d, cp.changed
}

// update changes the desired state and releases held reports. f gets a copy
// of the spec to change, so a state already handed out never changes; the
// hashes follow the spec, because the version leaves the spec to them.
func (cp *controlPlane) update(f func(ds *device.DesiredState, spec *device.Spec)) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	spec := *cp.desired.Spec
	spec.Printers, spec.Scanners = slices.Clone(spec.Printers), slices.Clone(spec.Scanners)
	ds := cp.desired
	ds.Queues = slices.Clone(ds.Queues)
	f(&ds, &spec)
	spec.Hash = device.SpecHash(&spec)
	ds.Spec, ds.Hash = &spec, spec.Hash
	cp.desired = ds
	if cp.changed != nil {
		close(cp.changed)
	}
	cp.changed = make(chan struct{})
}

func (cp *controlPlane) setQueues(q []device.QueueSpec) {
	cp.update(func(ds *device.DesiredState, _ *device.Spec) { ds.Queues = q })
}

func (cp *controlPlane) setDefaults(d device.PrintSettings) {
	cp.update(func(ds *device.DesiredState, _ *device.Spec) { ds.Queues[0].Defaults = d })
}

// events returns a channel poked on every report until the test ends: the
// event source for waits on the agent.
func (cp *controlPlane) events(t *testing.T) <-chan struct{} {
	ch := make(chan struct{}, 1)
	cp.mu.Lock()
	cp.subs = append(cp.subs, ch)
	cp.mu.Unlock()
	t.Cleanup(func() {
		cp.mu.Lock()
		defer cp.mu.Unlock()
		cp.subs = slices.DeleteFunc(cp.subs, func(c chan struct{}) bool { return c == ch })
	})
	return ch
}

// latest is the last report, or nil.
func (cp *controlPlane) latest() *device.AgentReport {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if len(cp.reports) == 0 {
		return nil
	}
	r := cp.reports[len(cp.reports)-1]
	return &r
}

// since is every report from index i on, and the next index.
func (cp *controlPlane) since(i int) ([]device.AgentReport, int) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	return slices.Clone(cp.reports[min(i, len(cp.reports)):]), len(cp.reports)
}

// awaitReport waits, report by report, for a report that ok accepts.
func (cp *controlPlane) awaitReport(ctx context.Context, t *testing.T, events <-chan struct{}, d time.Duration, what string, ok func(*device.AgentReport) bool) *device.AgentReport {
	t.Helper()
	var rep *device.AgentReport
	await(ctx, t, d, "an agent report with "+what, events, func() (bool, string) {
		rep = cp.latest()
		return rep != nil && ok(rep), fmt.Sprintf("last %+v", rep)
	})
	return rep
}

func (cp *controlPlane) fail(msg string) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	cp.errs = append(cp.errs, msg)
}

func (cp *controlPlane) errors() []string {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	return slices.Clone(cp.errs)
}

func TestDevicePod(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Minute) // below go test's default 10 m
	defer cancel()

	raw, err := os.ReadFile("token")
	if err != nil {
		t.Fatalf("read the agent token (written before compose up): %v", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		t.Fatal("test/integration/token is empty")
	}

	spec := testSpec()
	spec.Hash = device.SpecHash(spec)
	cp := &controlPlane{token: token, desired: device.DesiredState{Hash: spec.Hash, Spec: spec, Browse: device.BrowseTypes}}
	reports := cp.events(t)
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", controlPlaneAddr)
	if err != nil {
		t.Fatalf("listen as the control plane: %v", err)
	}
	srv := &http.Server{Handler: cp, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// ps-printer-app starts once the agent has pulled the ps bundle from the
	// local registry, so its driver is known only then.
	driver := genericPostScriptDriver(ctx, t, reports)
	t.Logf("PAPPL driver: %s", driver)

	want := device.QueueSpec{
		ID:        "it-ps",
		Name:      queueName,
		Location:  simLocation,
		Driver:    driver,
		DeviceURI: "cups:" + simPrinterURI,
		Schemes:   []string{"ipp"},
		// The catalog port the panel names; the agent maps it to PAGEWIRE_IPP_PORT.
		SystemURI: device.PAPPLSystemURI(8001),
		Device:    device.USBDevice{DeviceID: "MFG:Generic;MDL:PostScript Printer;CMD:POSTSCRIPT;"},
		Defaults:  device.PrintSettings{Media: "iso_a4_210x297mm", Sides: "one-sided"},
	}
	cp.setQueues([]device.QueueSpec{want})

	rep := waitReport(ctx, t, cp, reports, want, 120*time.Second)
	if rep.Workload != workloadName {
		t.Errorf("workload = %q, want %s", rep.Workload, workloadName)
	}
	// An agent built before the long-poll sends neither, and the hold checks below would pass on its 5 s cycle.
	if rep.Instance == "" || rep.Seq == 0 {
		t.Errorf("report instance %q seq %d, want an event-driven agent", rep.Instance, rep.Seq)
	}
	if q := rep.Queues[0]; q.ID != want.ID || q.DeviceURI != "cups:"+simPrinterURI || !strings.HasPrefix(q.PrinterURI, "ipp://127.0.0.1:18001/") {
		t.Errorf("queue %+v, want id %s, device URI cups:%s and a printer URI on port 18001", q, want.ID, simPrinterURI)
	}
	queueURI := rep.Queues[0].PrinterURI
	t.Logf("PAPPL queue: %s", queueURI)
	// waitReport reads through Get-Printers. Get-Printer-Attributes, which the
	// panel's watcher and the app's web pages use, runs pappl-retrofit's status
	// callback, whose first run on a new queue puts the driver's defaults back.
	if q, err := pappl.New(papplSystemURI).Printer(ctx, queueURI); err != nil || q.Caps.MediaDefault != want.Defaults.Media {
		t.Errorf("get-printer-attributes: media-default %q, %v; want %s still set", q.Caps.MediaDefault, err, want.Defaults.Media)
	}

	sample, err := os.ReadFile("../../internal/printing/testdata/sample.pdf")
	if err != nil {
		t.Fatal(err)
	}

	// Phase running means every planned service is up: printer-app-ps,
	// sim-printer-0 and -1 and airsane, each started by its template from the
	// env files Go wrote. ps-printer-app answering proves the bundle installed.
	t.Run("report shows the device running", func(t *testing.T) {
		rep := cp.awaitReport(ctx, t, reports, 60*time.Second, "phase running", func(r *device.AgentReport) bool {
			return r.Phase == device.PhaseRunning
		})
		if rep.Ports != wantPorts {
			t.Errorf("ports %+v, want %+v", rep.Ports, wantPorts)
		}
		if strings.Contains(rep.Message, "driver") {
			t.Errorf("message %q, want no driver problem", rep.Message)
		}
		if len(rep.Drains) != 0 || len(rep.USBDenied) != 0 {
			t.Errorf("drains %+v, usbDenied %v; want none", rep.Drains, rep.USBDenied)
		}
		if _, err := pappl.New(papplSystemURI).Printers(ctx); err != nil {
			t.Errorf("ps-printer-app from the ps bundle: %v", err)
		}
		// it-sim-2's env/LOCATION holds only "\n": the template reads it as "".
		if loc, err := printerLocation(ctx, simPrinter2URI); err != nil || loc != "" {
			t.Errorf("it-sim-2 printer-location %q, %v; want empty", loc, err)
		}
	})

	t.Run("print through PAPPL to ippeveprinter", func(t *testing.T) {
		before := completedJobs(ctx, t, simPrinterURI)
		// ps-printer-app's queue pushes printer events: one fires within 10 s of a submit.
		w := startWatch(ctx, t, printing.New(queueURI).Watch)
		w.waitSubscribed(ctx, t, "the PAPPL queue")
		submitted := time.Now()
		printAndWatch(ctx, t, queueURI, sample, 60*time.Second)
		w.firedWithin(ctx, t, submitted, 10*time.Second, "a printer event from the PAPPL queue")
		// The PAPPL job completes once the CUPS ipp backend has ended, and that
		// backend waits for ippeveprinter's job (waitjob), so the job below is
		// there at once.
		await(ctx, t, 60*time.Second, "a new completed job on ippeveprinter", simJobPoll(ctx), func() (bool, string) {
			n := completedJobs(ctx, t, simPrinterURI)
			return n > before, fmt.Sprintf("%d completed jobs, %d before", n, before)
		})
	})

	t.Run("print to ippeveprinter directly", func(t *testing.T) {
		// ippeveprinter either pushes printer events or refuses the
		// subscription in a way the controller falls back to polling for.
		w := startWatch(ctx, t, printing.New(simPrinterURI).Watch)
		var subscribed bool
		await(ctx, t, 10*time.Second, "ippeveprinter to answer the subscription", w.ev, func() (bool, string) {
			if w.calls() > 0 {
				subscribed = true
				return true, ""
			}
			done, err := w.result()
			return done, fmt.Sprintf("watch returned: %v", err)
		})
		submitted := time.Now()
		printAndWait(ctx, t, simPrinterURI, sample)
		if subscribed {
			w.firedWithin(ctx, t, submitted, 10*time.Second, "a printer event from ippeveprinter")
			t.Log("ippeveprinter supports IPP notifications")
			return
		}
		switch _, err := w.result(); {
		case errors.Is(err, ippnotify.ErrUnsupported), errors.Is(err, ippnotify.ErrRefused):
			t.Logf("ippeveprinter has no IPP notifications for pagewire: %v", err)
		default:
			t.Fatalf("printer watch on ippeveprinter: %v, want an event, ErrUnsupported or ErrRefused", err)
		}
	})

	t.Run("scan through AirSane", func(t *testing.T) {
		url := scannerURL(t, rep.Services)
		t.Logf("eSCL: %s", url)
		for _, client := range []struct {
			name string
			new  func(string) (scanning.Scanner, error)
		}{{"mfp", scanning.NewMFP}, {"xml", scanning.NewXML}} {
			t.Run(client.name, func(t *testing.T) {
				s, err := client.new(url)
				if err != nil {
					t.Fatal(err)
				}
				// The _uscan._tcp advertisement can come before AirSane accepts
				// connections; the agent's reports carry the next look.
				await(ctx, t, 60*time.Second, "AirSane eSCL to accept connections", reports, func() (bool, string) {
					if _, err := s.Capabilities(ctx); err != nil {
						return false, err.Error()
					}
					return true, ""
				})
				scanOnePage(ctx, t, s)
			})
		}
		// --web-interface=false: AirSane serves eSCL only, no status page or scan form.
		for _, u := range []string{airsaneWebURL + "/", url, url + "/"} {
			if code, body := httpStatus(ctx, t, http.MethodGet, u, ""); code != http.StatusNotFound {
				t.Errorf("GET %s: %d %q, want 404", u, code, body)
			}
		}
	})

	// Every default the queue reports and PAPPL accepts reads back as set, so
	// the agent's set-only-on-change guard does not resend it on every reconcile. A
	// default the printer refuses (ps-printer-app refuses output-bin-default
	// face-down while listing it as supported) is left out of the check.
	t.Run("queue defaults read back", func(t *testing.T) {
		c := pappl.New(papplSystemURI)
		q := onlyQueue(ctx, t, c)
		w := startWatch(ctx, t, printing.New(q.URI).Watch) // printer-config-changed
		w.waitSubscribed(ctx, t, "the PAPPL queue")
		fitted, dropped := device.FitPrint(otherDefaults(q.Caps), q.Caps)
		if len(dropped) != 0 {
			t.Fatalf("dropped %+v from values the queue reports", dropped)
		}
		t.Logf("caps %+v; setting %+v", q.Caps, fitted)
		cp.setDefaults(fitted) // the agent then wants the same and leaves the queue alone
		rejected, err := c.SetDefaults(ctx, q.URI, ippcaps.Defaults(fitted))
		if err != nil {
			t.Fatalf("set-printer-attributes: %v", err)
		}
		refused := func(attrs ...string) bool {
			return slices.ContainsFunc(rejected, func(a goipp.Attribute) bool { return slices.Contains(attrs, a.Name) })
		}
		t.Logf("refused: %v", rejected)
		// The agent may still be applying the previous desired defaults.
		await(ctx, t, 30*time.Second, "every set default to read back", w.ev, func() (bool, string) {
			got := onlyQueue(ctx, t, c).Caps
			var bad []string
			media := []string{"media-default", "media-col-default"}
			for _, k := range []struct {
				kind            string
				attrs           []string
				set, read, zero any
			}{
				{"media", media, fitted.Media, got.MediaDefault, ""},
				{"mediaSource", media, fitted.MediaSource, got.MediaSourceDefault, ""},
				{"mediaType", media, fitted.MediaType, got.MediaTypeDefault, ""},
				{"sides", []string{"sides-default"}, fitted.Sides, got.SidesDefault, ""},
				{"colorMode", []string{"print-color-mode-default"}, fitted.ColorMode, got.ColorModeDefault, ""},
				{"quality", []string{"print-quality-default"}, fitted.Quality, got.QualityDefault, ""},
				{"resolution", []string{"printer-resolution-default"}, fitted.Resolution, got.ResolutionDefault, 0},
				{"contentOptimize", []string{"print-content-optimize-default"}, fitted.ContentOptimize, got.ContentOptimizeDefault, ""},
				{"orientation", []string{"orientation-requested-default"}, fitted.Orientation, got.OrientationDefault, ""},
				{"outputBin", []string{"output-bin-default"}, fitted.OutputBin, got.OutputBinDefault, ""},
			} {
				if k.set != k.zero && k.set != k.read && !refused(k.attrs...) {
					bad = append(bad, fmt.Sprintf("%s set %v, reads %v", k.kind, k.set, k.read))
				}
			}
			return len(bad) == 0, strings.Join(bad, "; ")
		})
	})

	// The agent's report is held; a desired change releases it and the agent
	// applies the new default well before its next heartbeat.
	t.Run("desired change reaches the queue", func(t *testing.T) {
		c := pappl.New(papplSystemURI)
		q := onlyQueue(ctx, t, c)
		w := startWatch(ctx, t, printing.New(q.URI).Watch) // printer-config-changed
		w.waitSubscribed(ctx, t, "the PAPPL queue")
		cp.mu.Lock()
		d := cp.desired.Queues[0].Defaults
		cp.mu.Unlock()
		// The first queue's media (waitReport saw it read back), else another supported one.
		d.Media = want.Defaults.Media
		if d.Media == q.Caps.MediaDefault {
			i := slices.IndexFunc(q.Caps.Media, func(m string) bool { return m != q.Caps.MediaDefault })
			if i < 0 {
				t.Skipf("the queue lists one media size (%v); nothing to change", q.Caps.Media)
			}
			d.Media = q.Caps.Media[i]
		}
		cp.setDefaults(d)
		await(ctx, t, 5*time.Second, "media-default "+d.Media+" on the queue", w.ev, func() (bool, string) {
			got := onlyQueue(ctx, t, c).Caps.MediaDefault
			return got == d.Media, "media-default " + got
		})
	})

	// The patched PAPPL refuses every admin page and printer action with 403,
	// even over loopback, the client address upstream trusts most.
	t.Run("PAPPL web admin refused", func(t *testing.T) {
		u, err := url.Parse(queueURI)
		if err != nil {
			t.Fatal(err)
		}
		// PAPPL registers printer web pages under uriname, the resource without /ipp/print (printer.c:363).
		p := strings.TrimPrefix(u.Path, "/ipp/print")
		if p == "" || p == u.Path {
			t.Fatalf("queue URI %s has no /ipp/print/<name> path", queueURI)
		}
		check := func(method, path, body string, want int) {
			t.Helper()
			if code, got := httpStatus(ctx, t, method, papplWebURL+path, body); code != want {
				t.Errorf("%s %s: %d %q, want %d", method, path, code, got, want)
			}
		}
		// Status pages stay readable, so the 403s below come from the gate, not a wrong path.
		check(http.MethodGet, "/", "", http.StatusOK)
		check(http.MethodGet, p+"/", "", http.StatusOK)
		for _, path := range []string{
			"/addprinter", "/config", "/network", "/security",
			"/tls-install-crt", "/tls-new-crt", "/tls-new-csr",
			"/addppd", // ps-printer-app's PPD upload
			p + "/config", p + "/delete", p + "/printing", p + "/media", p + "/jobs", p + "/cancelall",
		} {
			check(http.MethodGet, path, "", http.StatusForbidden)
		}
		check(http.MethodPost, p+"/", "action=pause-printer", http.StatusForbidden)
	})

	// PAPPL's printer admin IPP operations answer only local clients, while
	// printing and status stay open to the LAN.
	t.Run("PAPPL IPP admin refused to remote clients", func(t *testing.T) {
		// Everything runs on the host network, so the host's own LAN address is
		// a non-localhost peer for PAPPL: httpAddrIsLocalhost admits 127/8 and
		// ::1 only. PAPPL accepts IP-literal Host headers. The dial sends no packet.
		c, err := (&net.Dialer{}).DialContext(ctx, "udp4", "192.0.2.1:9")
		if err != nil {
			t.Fatalf("need a non-loopback IPv4 address to reach PAPPL as a remote client: %v", err)
		}
		a, _ := c.LocalAddr().(*net.UDPAddr)
		_ = c.Close()
		if a == nil || a.IP.IsLoopback() || a.IP.IsUnspecified() {
			t.Fatalf("need a non-loopback IPv4 address to reach PAPPL as a remote client, got %v", c.LocalAddr())
		}
		ip := a.IP.String()
		u, err := url.Parse(queueURI)
		if err != nil || u.Port() == "" {
			t.Fatalf("queue URI %s: %v, want a host:port", queueURI, err)
		}
		remote := *u
		remote.Host = net.JoinHostPort(ip, u.Port())
		remoteURI := remote.String()

		// Undo whatever an unpatched PAPPL let through, over loopback, so later
		// subtests find the queue as it was. The parent ctx, because the
		// subtest's own is gone by the time cleanups run.
		t.Cleanup(func() {
			for _, op := range []goipp.Op{goipp.OpResumePrinter, goipp.OpEnablePrinter} {
				if code, _ := ippDo(ctx, t, queueURI, op); code != http.StatusOK {
					t.Logf("cleanup %v over loopback: HTTP %d", op, code)
				}
			}
		})

		if code, _ := ippDo(ctx, t, remoteURI, goipp.OpPausePrinter); code != http.StatusForbidden {
			t.Fatalf("Pause-Printer from %s: HTTP %d, want 403: PAPPL does not see this address as remote, so the checks below prove nothing", ip, code)
		}

		if _, err := printing.New(remoteURI).Attributes(ctx); err != nil {
			t.Errorf("Get-Printer-Attributes from %s: %v", ip, err)
		}
		// Disable before Enable, so on an unpatched PAPPL Enable undoes Disable.
		for _, op := range []goipp.Op{goipp.OpDisablePrinter, goipp.OpEnablePrinter, goipp.OpCancelCurrentJob} {
			if code, rsp := ippDo(ctx, t, remoteURI, op); code != http.StatusForbidden {
				t.Errorf("%v from %s: HTTP %d (%s), want 403", op, ip, code, ippStatus(rsp))
			}
		}

		code, rsp := ippDo(ctx, t, queueURI, goipp.OpGetPrinterAttributes,
			goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("printer-is-accepting-jobs")))
		accepting := false
		if rsp != nil {
			for _, at := range rsp.Printer {
				if at.Name == "printer-is-accepting-jobs" && len(at.Values) > 0 {
					b, _ := at.Values[0].V.(goipp.Boolean)
					accepting = bool(b)
				}
			}
		}
		if code != http.StatusOK || !accepting {
			t.Errorf("printer-is-accepting-jobs over loopback: HTTP %d, accepting %v, want 200 and true", code, accepting)
		}
		if a, err := printing.New(queueURI).Attributes(ctx); err != nil || a.State == "stopped" {
			t.Errorf("queue state over loopback: %q, %v; want it not stopped", a.State, err)
		}

		// A LAN client prints in full: Print-Job, the job's events and its attributes.
		// Last and in its own subtest, so a failed print hides none of the checks above.
		t.Run("full print", func(t *testing.T) {
			printAndWatch(ctx, t, remoteURI, sample, 60*time.Second)
		})
	})

	// Two queues of one printer application print at the same time. Before
	// pappl-retrofit-filter-reap.patch each job's cfFilterChain() reaped the
	// other's filters and both stayed processing for good (pappl-retrofit issue 36).
	t.Run("two queues print at once", func(t *testing.T) {
		cp.mu.Lock()
		first := cp.desired.Queues[0]
		cp.mu.Unlock()
		second := first
		second.ID, second.Name, second.DeviceURI = "it-ps-2", queueName+"-2", "cups:"+simPrinter2URI
		ok := func(r *device.AgentReport) bool {
			return len(r.Queues) == 2 && !slices.ContainsFunc(r.Queues, func(q device.QueueResult) bool {
				return q.State != device.QueueOK || q.PrinterURI == ""
			})
		}
		cp.setQueues([]device.QueueSpec{first, second})
		// Back to one queue for the subtests after this one, which expect it.
		t.Cleanup(func() {
			cp.setQueues([]device.QueueSpec{first})
			cp.awaitReport(ctx, t, reports, 30*time.Second, "one queue", func(r *device.AgentReport) bool { return len(r.Queues) == 1 })
			onlyQueue(ctx, t, pappl.New(papplSystemURI))
		})
		rep := cp.awaitReport(ctx, t, reports, 30*time.Second, "both queues ok", ok)
		// Parallel subtests start together once this function returns.
		for _, q := range rep.Queues {
			t.Run(q.ID, func(t *testing.T) {
				t.Parallel()
				printAndWatch(ctx, t, q.PrinterURI, sample, 60*time.Second)
			})
		}
	})

	// After the two-queue subtest, the only user of it-sim-2. Removing it
	// renames no other sim-printer service, so nothing else restarts.
	t.Run("removed simulated printer closes its port", func(t *testing.T) {
		cp.update(func(_ *device.DesiredState, s *device.Spec) {
			s.Printers = slices.DeleteFunc(s.Printers, func(p device.PrinterSpec) bool { return p.ID == "it-sim-2" })
		})
		await(ctx, t, 60*time.Second, "port 18632 closed", reports, func() (bool, string) {
			c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", simPrinter2Addr)
			if err != nil {
				return true, ""
			}
			_ = c.Close()
			return false, "still accepting connections"
		})
	})

	// A changed location restarts sim-printer-0 (s6 r), but only once the job
	// it prints has ended. ippeveprinter cannot pause, takes one job at a
	// time, "prints" each for 5-15 s and forgets its jobs on a restart, so the
	// job must never be seen canceled or aborted, and is followed until the
	// restart.
	t.Run("restart waits for the job", func(t *testing.T) {
		c := printing.New(simPrinterURI)
		id, err := c.Submit(ctx, "sample.pdf", "it", "application/pdf", bytes.NewReader(sample), printing.PrintOptions{Copies: 1})
		if err != nil {
			t.Fatalf("submit to %s: %v", simPrinterURI, err)
		}
		f := followJob(ctx, t, c, id)
		newLocation := simLocation + " moved"
		_, from := cp.since(1 << 30)
		cp.update(func(_ *device.DesiredState, s *device.Spec) {
			for i := range s.Printers {
				if s.Printers[i].ID == "it-sim" {
					s.Printers[i].Location = newLocation
				}
			}
		})
		waiting := func(r device.AgentReport) bool {
			return slices.ContainsFunc(r.Drains, func(d device.Drain) bool {
				return d.Scope == "sim-printer-0" && slices.Contains(d.Waiting, device.Activity{Kind: device.ActivityJob, ID: "it-sim", Job: id})
			})
		}
		await(ctx, t, 60*time.Second, fmt.Sprintf("a sim-printer-0 drain waiting for job %d", id), reports, func() (bool, string) {
			reps, _ := cp.since(from)
			if slices.ContainsFunc(reps, waiting) {
				return true, ""
			}
			if r := cp.latest(); r != nil && len(r.Drains) == 0 {
				if loc, err := printerLocation(ctx, simPrinterURI); err == nil && loc == newLocation {
					t.Fatalf("job %d ended before the drain read it; ippeveprinter's processing window is 5-15 s", id)
				}
			}
			return false, fmt.Sprintf("drains %+v", cp.latest().Drains)
		})
		if loc, err := printerLocation(ctx, simPrinterURI); err != nil || loc != simLocation {
			t.Errorf("printer-location during the drain %q, %v; want the old %q", loc, err, simLocation)
		}
		if j, err := c.Job(ctx, id); err != nil || (j.State != "pending" && j.State != "processing") {
			t.Errorf("job %d at the drain report: %+v, %v; want pending or processing", id, j, err)
		}
		cp.awaitReport(ctx, t, reports, 60*time.Second, "no drains", func(r *device.AgentReport) bool { return len(r.Drains) == 0 })
		await(ctx, t, 60*time.Second, "the new printer-location on ippeveprinter", reports, func() (bool, string) {
			loc, err := printerLocation(ctx, simPrinterURI)
			return err == nil && loc == newLocation, fmt.Sprintf("%q, %v", loc, err)
		})
		// The follower already failed the test on canceled or aborted; a
		// restarted ippeveprinter has forgotten the job (not-found).
		states := f.stop()
		t.Logf("job %d as followed: %v", id, states)
		if bad := slices.DeleteFunc(states, func(s string) bool {
			return slices.Contains([]string{"pending", "processing", "completed", "not-found", "unreachable"}, s)
		}); len(bad) > 0 {
			t.Errorf("job %d was %v; want only pending, processing, completed or gone after the restart", id, bad)
		}
	})

	// A panel scan holds back an airsane restart: adding an airsane scanner
	// changes dll.conf, so airsane must restart, and the drain waits for the
	// scan the panel reports in Activity.
	t.Run("panel activity is waited for", func(t *testing.T) {
		scan := device.Activity{Kind: device.ActivityScan, ID: "it-scan"}
		cp.update(func(ds *device.DesiredState, s *device.Spec) {
			ds.Activity = []device.Activity{scan}
			s.Scanners = append(s.Scanners, device.ScannerSpec{
				ID: "it-scan-usb", Family: "airsane", SaneBackends: []string{"pixma"},
				USB: device.USBKey{VendorID: "ffff", ProductID: "0002", Serial: "it"},
			})
		})
		cp.awaitReport(ctx, t, reports, 60*time.Second, "an airsane drain waiting for the panel scan", func(r *device.AgentReport) bool {
			return slices.ContainsFunc(r.Drains, func(d device.Drain) bool {
				return d.Scope == "airsane" && slices.Contains(d.Waiting, scan)
			})
		})
		cp.update(func(ds *device.DesiredState, _ *device.Spec) { ds.Activity = nil })
		cp.awaitReport(ctx, t, reports, 60*time.Second, "the airsane drain ended", func(r *device.AgentReport) bool {
			return !slices.ContainsFunc(r.Drains, func(d device.Drain) bool { return d.Scope == "airsane" })
		})
	})

	// Last, because the queue comes back as a new printer: the agent's system
	// watch sees the delete and re-creates the queue at once.
	t.Run("deleted queue comes back", func(t *testing.T) {
		c := pappl.New(papplSystemURI)
		w := startWatch(ctx, t, c.Watch)
		w.waitSubscribed(ctx, t, "the PAPPL system")
		old := onlyQueue(ctx, t, c)
		deleted := time.Now()
		if err := c.DeletePrinter(ctx, old.ID); err != nil {
			t.Fatal(err)
		}
		w.firedWithin(ctx, t, deleted, 5*time.Second, "a system event for the delete")
		await(ctx, t, time.Until(deleted.Add(5*time.Second)), "the agent to re-create the queue", w.ev, func() (bool, string) {
			printers, err := c.Printers(ctx)
			if err != nil {
				return false, err.Error()
			}
			return len(printers) == 1 && printers[0].Name == queueName && printers[0].ID != old.ID, fmt.Sprintf("printers %+v", printers)
		})
	})

	if errs := cp.errors(); len(errs) > 0 {
		t.Errorf("control plane saw bad agent requests: %v", errs)
	}
}

// jobFollower records each state of one ippeveprinter job, read on every
// simJobPoll tick, and fails the test on canceled or aborted.
type jobFollower struct {
	mu     sync.Mutex
	states []string
	cancel context.CancelFunc
	done   chan struct{}
}

func followJob(ctx context.Context, t *testing.T, c *printing.Client, id int) *jobFollower {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	f := &jobFollower{cancel: cancel, done: make(chan struct{})}
	t.Cleanup(func() { f.stop() })
	tick := simJobPoll(ctx)
	go func() {
		defer close(f.done)
		for {
			state := "unreachable" // the restart window
			j, err := c.Job(ctx, id)
			switch {
			case err == nil:
				state = j.State
			case errors.Is(err, printing.ErrNotFound):
				state = "not-found"
			}
			if state == "canceled" || state == "aborted" {
				t.Errorf("job %d on ippeveprinter ended %s: %v", id, state, j.Reasons)
			}
			f.mu.Lock()
			if len(f.states) == 0 || f.states[len(f.states)-1] != state {
				f.states = append(f.states, state)
			}
			f.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-tick:
			}
		}
	}()
	return f
}

// stop ends the following and returns the states seen, each change once.
func (f *jobFollower) stop() []string {
	f.cancel()
	<-f.done
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.states)
}

// printerLocation reads printer-location with Get-Printer-Attributes.
func printerLocation(ctx context.Context, uri string) (string, error) {
	m := goipp.NewRequest(goipp.DefaultVersion, goipp.OpGetPrinterAttributes, 1)
	m.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	m.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
	m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(uri)))
	m.Operation.Add(goipp.MakeAttribute("requested-attributes", goipp.TagKeyword, goipp.String("printer-location")))
	enc, err := m.EncodeBytes()
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.Replace(uri, "ipp://", "http://", 1), bytes.NewReader(enc))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", goipp.ContentType)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %s", resp.Status)
	}
	rsp := &goipp.Message{}
	if err := rsp.Decode(io.LimitReader(resp.Body, 1<<20)); err != nil {
		return "", err
	}
	for _, at := range rsp.Printer {
		if at.Name == "printer-location" && len(at.Values) > 0 {
			return at.Values[0].V.String(), nil
		}
	}
	return "", nil
}

// watcher runs an IPP notification watch until the test ends and records
// when changed was called; the first call follows the subscribe. ev is poked
// on each call and closed when the watch returns.
type watcher struct {
	n    atomic.Int32
	ev   chan struct{}
	mu   sync.Mutex
	at   []time.Time
	err  error
	done bool
}

func startWatch(ctx context.Context, t *testing.T, watch func(context.Context, func()) error) *watcher {
	t.Helper()
	w := &watcher{ev: make(chan struct{}, 1)}
	wctx, cancel := context.WithCancel(ctx)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		err := watch(wctx, func() {
			w.mu.Lock()
			w.at = append(w.at, time.Now())
			w.mu.Unlock()
			w.n.Add(1)
			poke(w.ev)
		})
		w.mu.Lock()
		w.err, w.done = err, true
		w.mu.Unlock()
		close(w.ev)
	}()
	t.Cleanup(func() { cancel(); <-exited })
	return w
}

func (w *watcher) calls() int { return int(w.n.Load()) }

// result is whether the watch returned, and its return value.
func (w *watcher) result() (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.done, w.err
}

func (w *watcher) waitSubscribed(ctx context.Context, t *testing.T, what string) {
	t.Helper()
	await(ctx, t, 10*time.Second, "a subscription on "+what, w.ev, func() (bool, string) {
		if done, err := w.result(); done {
			t.Fatalf("watch on %s returned: %v", what, err)
		}
		return w.calls() > 0, "not subscribed yet"
	})
}

// firedWithin fails unless changed was called after from and by from+d.
func (w *watcher) firedWithin(ctx context.Context, t *testing.T, from time.Time, d time.Duration, what string) {
	t.Helper()
	await(ctx, t, time.Until(from.Add(d)), what, w.ev, func() (bool, string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, at := range w.at {
			if at.After(from) {
				return !at.After(from.Add(d)), fmt.Sprintf("first call %s after the start", at.Sub(from))
			}
		}
		return false, fmt.Sprintf("no call since the start; watch returned %v (%v)", w.err, w.done)
	})
}

// genericPostScriptDriver asks ps-printer-app for every driver and returns
// the first one whose name or description mentions generic PostScript.
// Driverless entries are skipped: libppd makes them for printers it finds on
// the network (here ippeveprinter), and PAPPL refuses them for any other
// device. Level 1 drivers come last: their foomatic PPD renders with
// Ghostscript's pswrite device, which Ghostscript 10 no longer has.
func genericPostScriptDriver(ctx context.Context, t *testing.T, reports <-chan struct{}) string {
	t.Helper()
	c := pappl.New(papplSystemURI)
	var drivers []pappl.Driver
	// The agent reports the bundle install and the service start; a listing
	// that fails right after the start is retried at the next report.
	await(ctx, t, 4*time.Minute, "ps-printer-app to list its drivers", reports, func() (bool, string) {
		var err error
		drivers, err = c.FindDrivers(ctx, "")
		if err != nil {
			return false, err.Error()
		}
		return len(drivers) > 0, "no drivers listed"
	})
	var level1 string
	for _, d := range drivers {
		s := strings.ToLower(d.Name + " " + d.Description)
		switch {
		case !strings.Contains(s, "generic") || !strings.Contains(s, "postscript") || strings.Contains(s, "driverless"):
		case strings.Contains(s, "level 1"):
			if level1 == "" {
				level1 = d.Name
			}
		default:
			return d.Name
		}
	}
	if level1 != "" {
		return level1
	}
	list := make([]string, 0, len(drivers))
	for _, d := range drivers {
		list = append(list, d.Name+" ("+d.Description+")")
	}
	t.Fatalf("no generic PostScript driver among %d drivers:\n%s", len(drivers), strings.Join(list, "\n"))
	return ""
}

// waitReport waits for a report with the queue ok and both service types
// browsed, and for PAPPL to hold exactly the wanted queue. Checking PAPPL
// itself matters when the stack is reused: an earlier run's queue reports ok
// until the agent replaces it.
func waitReport(ctx context.Context, t *testing.T, cp *controlPlane, reports <-chan struct{}, want device.QueueSpec, d time.Duration) device.AgentReport {
	t.Helper()
	var rep device.AgentReport
	c := pappl.New(papplSystemURI)
	await(ctx, t, d, "an agent report with the queue ok and both service types", reports, func() (bool, string) {
		r := cp.latest()
		if r == nil {
			return false, "no report yet"
		}
		rep = *r
		var types []string
		for _, s := range r.Services {
			types = append(types, s.Type+" "+s.Name)
		}
		state := fmt.Sprintf("queues %+v, services %q", r.Queues, types)
		if len(r.Queues) != 1 || r.Queues[0].State != device.QueueOK || r.Queues[0].PrinterURI == "" ||
			!hasService(r.Services, device.ServiceIPP) || !hasService(r.Services, device.ServiceUScan) {
			return false, state
		}
		printers, err := c.Printers(ctx)
		if err != nil {
			return false, state + "; get-printers: " + err.Error()
		}
		state += fmt.Sprintf("; PAPPL printers %+v", printers)
		// Location is not compared: PAPPL 1.4.12's Set-Printer-Attributes passes
		// printer-location to papplPrinterSetGeoLocation (printer-ipp.c), so it never sticks.
		return len(printers) == 1 && printers[0].Name == want.Name && printers[0].DeviceURI == want.DeviceURI &&
			printers[0].Driver == want.Driver && printers[0].Caps.MediaDefault == want.Defaults.Media &&
			printers[0].URI == r.Queues[0].PrinterURI, state
	})
	return rep
}

// onlyQueue is the printer app's one queue.
func onlyQueue(ctx context.Context, t *testing.T, c *pappl.Client) pappl.Printer {
	t.Helper()
	printers, err := c.Printers(ctx)
	if err != nil || len(printers) != 1 {
		t.Fatalf("get-printers: %+v, %v; want one queue", printers, err)
	}
	return printers[0]
}

// otherDefaults picks, for every kind caps reports, a supported value other
// than the current default when there is one.
func otherDefaults(caps device.PrinterCaps) device.PrintSettings {
	str := func(supported []string, def string) string {
		for _, v := range supported {
			if v != def {
				return v
			}
		}
		return def
	}
	num := func(supported []int, def int) int {
		for _, v := range supported {
			if v != def {
				return v
			}
		}
		return def
	}
	return device.PrintSettings{
		Media:           str(caps.Media, caps.MediaDefault),
		MediaSource:     str(caps.MediaSources, caps.MediaSourceDefault),
		MediaType:       str(caps.MediaTypes, caps.MediaTypeDefault),
		Sides:           str(caps.Sides, caps.SidesDefault),
		ColorMode:       str(caps.ColorModes, caps.ColorModeDefault),
		Quality:         str(caps.Qualities, caps.QualityDefault),
		Resolution:      num(caps.Resolutions, caps.ResolutionDefault),
		ContentOptimize: str(caps.ContentOptimize, caps.ContentOptimizeDefault),
		Orientation:     str(caps.Orientations, caps.OrientationDefault),
		NumberUp:        num(caps.NumberUp, caps.NumberUpDefault),
		PrintScaling:    str(caps.PrintScalings, caps.PrintScalingDefault),
		OutputBin:       str(caps.OutputBins, caps.OutputBinDefault),
		Finishings:      str(caps.Finishings, caps.FinishingsDefault),
	}
}

func hasService(services []device.DNSSDService, typ string) bool {
	return slices.ContainsFunc(services, func(s device.DNSSDService) bool { return s.Type == typ && s.Name != "" })
}

// scannerURL builds the eSCL root URL from the browsed _uscan._tcp instance:
// its port and TXT rs on the loopback address, as the controller does with the
// node IP.
func scannerURL(t *testing.T, services []device.DNSSDService) string {
	t.Helper()
	for _, s := range services {
		if s.Type == device.ServiceUScan {
			return fmt.Sprintf("http://127.0.0.1:%d/%s", s.Port, strings.Trim(s.TXT["rs"], "/"))
		}
	}
	t.Fatalf("no %s service in %+v", device.ServiceUScan, services)
	return ""
}

// printAndWait submits doc to ippeveprinter at uri and waits for the job to
// complete. ippeveprinter has no job notifications, so simJobPoll paces it.
func printAndWait(ctx context.Context, t *testing.T, uri string, doc []byte) {
	t.Helper()
	c := printing.New(uri)
	id, err := c.Submit(ctx, "sample.pdf", "it", "application/pdf", bytes.NewReader(doc), printing.PrintOptions{Copies: 1})
	if err != nil {
		t.Fatalf("submit to %s: %v", uri, err)
	}
	await(ctx, t, 60*time.Second, fmt.Sprintf("job %d on %s to complete", id, uri), simJobPoll(ctx), func() (bool, string) {
		j, err := c.Job(ctx, id)
		if err != nil {
			return false, err.Error()
		}
		switch j.State {
		case "canceled", "aborted":
			t.Fatalf("job %d on %s ended %s: %v", id, uri, j.State, j.Reasons)
		}
		return j.State == "completed", fmt.Sprintf("%s %v", j.State, j.Reasons)
	})
}

// printAndWatch submits doc to uri and follows the job through IPP job
// notifications until it ends, failing unless it completed within d. A job
// the printer application leaves in processing is the filter fork deadlock
// the fork gate patch fixes (pappl-retrofit issue 35), or jobs reaping each
// other's filters, which the filter-reap patch fixes (issue 36).
func printAndWatch(ctx context.Context, t *testing.T, uri string, doc []byte, d time.Duration) {
	t.Helper()
	c := printing.New(uri)
	id, err := c.Submit(ctx, "sample.pdf", "it", "application/pdf", bytes.NewReader(doc), printing.PrintOptions{Copies: 1})
	if err != nil {
		t.Fatalf("submit to %s: %v", uri, err)
	}
	wctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	ended := func(state string) bool { return state == "completed" || state == "canceled" || state == "aborted" }
	var state string
	var reasons []string
	// WatchJob calls back after subscribing too, so a job that ended before it is seen.
	werr := c.WatchJob(wctx, id, func() {
		if j, err := c.Job(wctx, id); err == nil {
			state, reasons = j.State, j.Reasons
			if ended(state) {
				cancel()
			}
		}
	})
	if !ended(state) {
		if j, err := c.Job(ctx, id); err == nil {
			state, reasons = j.State, j.Reasons
		}
	}
	switch {
	case state == "completed":
	case ended(state):
		t.Fatalf("job %d on %s ended %s: %v", id, uri, state, reasons)
	case errors.Is(wctx.Err(), context.DeadlineExceeded):
		t.Fatalf("job %d on %s still %s %v after %s: the printer application never finished the job (fork deadlock, issue 35, or jobs reaping each other's filters, issue 36)", id, uri, state, reasons, d)
	default:
		t.Fatalf("watch job %d on %s: %v (state %q)", id, uri, werr, state)
	}
}

// completedJobs counts the printer's completed jobs (Get-Jobs which-jobs=completed).
func completedJobs(ctx context.Context, t *testing.T, uri string) int {
	t.Helper()
	jobs, err := printing.New(uri).Jobs(ctx, -1)
	if err != nil {
		t.Fatalf("get-jobs on %s: %v", uri, err)
	}
	n := 0
	for _, j := range jobs {
		if j.State == "completed" {
			n++
		}
	}
	return n
}

func scanOnePage(ctx context.Context, t *testing.T, s scanning.Scanner) {
	t.Helper()
	caps, err := s.Capabilities(ctx)
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	if !slices.Contains(caps.Sources, "platen") || len(caps.Resolutions) == 0 || len(caps.ColorModes) == 0 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	res := slices.Min(caps.Resolutions) // the SANE test pattern is quick at any resolution; the lowest is quickest
	set := scanning.Settings{Source: "platen", Resolution: res, ColorMode: caps.ColorModes[0], Format: "jpeg"}
	job, err := s.Start(ctx, set)
	if err != nil {
		t.Fatalf("start %+v: %v", set, err)
	}
	var pages [][]byte
	for {
		rc, err := s.NextPage(ctx, job)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("page %d: %v", len(pages)+1, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read page %d: %v", len(pages)+1, err)
		}
		pages = append(pages, b)
	}
	if len(pages) != 1 {
		t.Fatalf("got %d pages from the platen, want 1", len(pages))
	}
	img, err := jpeg.Decode(bytes.NewReader(pages[0]))
	if err != nil {
		t.Fatalf("page is not a JPEG: %v", err)
	}
	if b := img.Bounds(); b.Dx() == 0 || b.Dy() == 0 {
		t.Fatalf("empty page: %v", b)
	}
	var pdf bytes.Buffer
	page := func(i int) (io.ReadSeekCloser, error) {
		return struct {
			io.ReadSeeker
			io.Closer
		}{bytes.NewReader(pages[i]), io.NopCloser(nil)}, nil
	}
	if err := scanning.WriteJPEGPDF(&pdf, len(pages), page, res); err != nil {
		t.Fatalf("pdf: %v", err)
	}
	if !bytes.HasPrefix(pdf.Bytes(), []byte("%PDF-")) {
		t.Fatalf("pdf output starts %q", pdf.Bytes()[:min(8, pdf.Len())])
	}
}

// httpStatus sends one request without following redirects and returns the
// status and the first 200 bytes of the body. A non-empty body is sent as a form.
func httpStatus(ctx context.Context, t *testing.T, method, u, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	c := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	return resp.StatusCode, string(b)
}

// ippDo sends one IPP request for op to uri (ipp:// sent as http://) with
// printer-uri and requesting-user-name, plus extra operation attributes, and
// returns the HTTP status and, on 200, the decoded response.
func ippDo(ctx context.Context, t *testing.T, uri string, op goipp.Op, extra ...goipp.Attribute) (int, *goipp.Message) {
	t.Helper()
	m := goipp.NewRequest(goipp.DefaultVersion, op, 1)
	m.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
	m.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
	m.Operation.Add(goipp.MakeAttribute("printer-uri", goipp.TagURI, goipp.String(uri)))
	m.Operation.Add(goipp.MakeAttribute("requesting-user-name", goipp.TagName, goipp.String("it")))
	for _, a := range extra {
		m.Operation.Add(a)
	}
	enc, err := m.EncodeBytes()
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.Replace(uri, "ipp://", "http://", 1), bytes.NewReader(enc))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", goipp.ContentType)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%v %s: %v", op, uri, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	rsp := &goipp.Message{}
	if err := rsp.Decode(io.LimitReader(resp.Body, 1<<20)); err != nil {
		t.Fatalf("%v %s: decode response: %v", op, uri, err)
	}
	return resp.StatusCode, rsp
}

// ippStatus is rsp's IPP status for a failure message, or "no IPP response".
func ippStatus(rsp *goipp.Message) string {
	if rsp == nil {
		return "no IPP response"
	}
	return "IPP " + goipp.Status(rsp.Code).String()
}

// await evaluates cond at the start and on each event until it holds, and
// fails with cond's last state when d or ctx ends: one deadline per wait. A
// closed events channel stops delivering; the deadline still applies.
func await(ctx context.Context, t *testing.T, d time.Duration, what string, events <-chan struct{}, cond func() (bool, string)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		ok, state := cond()
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no %s within %s: %v; last state: %s", what, d, ctx.Err(), state)
		case _, open := <-events:
			if !open {
				events = nil
			}
		}
	}
}

// poke sends on ch without blocking; ch has room for one pending event.
func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// simJobPoll is the event source for jobs on ippeveprinter: one tick a
// second until ctx ends.
func simJobPoll(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	// shortcut: ippeveprinter has no IPP notifications; a simulated printer with notifications would make it reactive
	tick := time.NewTicker(time.Second)
	go func() {
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				poke(ch)
			}
		}
	}()
	return ch
}
