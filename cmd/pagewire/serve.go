package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ThePhaseless/pagewire/internal/api"
	"github.com/ThePhaseless/pagewire/internal/apitypes"
	"github.com/ThePhaseless/pagewire/internal/backend/devices"
	"github.com/ThePhaseless/pagewire/internal/backend/sim"
	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/config"
	"github.com/ThePhaseless/pagewire/internal/config/store"
	"github.com/ThePhaseless/pagewire/internal/config/watch"
	"github.com/ThePhaseless/pagewire/internal/controller"
	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/ippnotify"
	"github.com/ThePhaseless/pagewire/internal/printing"
	"github.com/ThePhaseless/pagewire/internal/scanning"
	"github.com/ThePhaseless/pagewire/ui"
)

const (
	migrationItem = "config-migration"
	lastGoodName  = "pagewire.last-good.yaml"
	tokenItem     = "agent-token"
	noAgentToken  = "set PAGEWIRE_AGENT_TOKEN or PAGEWIRE_AGENT_TOKEN_FILE (at least 32 characters) on the panel and every device container" //nolint:gosec // a hint, not a credential
	// The print handler streams the upload to the printer inside the request,
	// and only SSE and downloads lift the write deadline, so it must cover a
	// full upload (up to 500 MiB) plus the IPP submit on a slow link.
	publicWriteTimeout = 10 * time.Minute
	shutdownTimeout    = 10 * time.Second
)

type serveFlags struct {
	listen, internalListen, configPath, dataDir string
	backend, simDevice, esclClient, logLevel    string
	uiDir, allowedHosts, proxySecretHeader      string
	proxySecretFile, simScanDelay               string
	agentTokenFile                              string
	proxySecret                                 string // from PAGEWIRE_PROXY_SECRET or the file; never a flag
	agentToken                                  string // from PAGEWIRE_AGENT_TOKEN or the file; never a flag
	internalListenSet                           bool
	scanDelay                                   time.Duration // parsed --sim-scan-delay
}

// loopbackHosts is the default Host allowlist.
var loopbackHosts = []string{"localhost", "127.0.0.1", "[::1]"}

// The files that mark a container; a var so tests can point it at temp files.
var containerMarkers = []string{"/.dockerenv", "/run/.containerenv"}

// defaultBackend picks --backend's default: devices inside a container
// (Docker, Podman or Kubernetes), else sim.
func defaultBackend() string {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" ||
		slices.ContainsFunc(containerMarkers, func(m string) bool { _, err := os.Stat(m); return err == nil }) {
		return controller.BackendDevices
	}
	return controller.BackendSim
}

func parseServeFlags(args []string) (serveFlags, error) {
	var f serveFlags
	fl := serveFlagSet(&f, os.Stderr)
	if err := fl.Parse(args); err != nil {
		return f, err
	}
	if fl.NArg() > 0 {
		return f, fmt.Errorf("serve takes no arguments, got %q", fl.Args())
	}
	if f.backend != controller.BackendDevices && f.backend != controller.BackendSim {
		return f, fmt.Errorf("--backend must be devices or sim, got %q", f.backend)
	}
	if f.esclClient != "mfp" && f.esclClient != "xml" {
		return f, fmt.Errorf("--escl-client must be mfp or xml, got %q", f.esclClient)
	}
	if f.backend == controller.BackendSim && f.simDevice != "none" && len(catalog.Fixture(f.simDevice).Devices) == 0 {
		return f, fmt.Errorf("--sim-device: unknown fixture %q", f.simDevice)
	}
	if f.backend == controller.BackendSim {
		d, err := time.ParseDuration(f.simScanDelay)
		if err != nil || d < 0 {
			return f, fmt.Errorf("--sim-scan-delay must be a duration such as 30s, got %q", f.simScanDelay)
		}
		f.scanDelay = d
	}
	fl.Visit(func(fg *flag.Flag) { f.internalListenSet = f.internalListenSet || fg.Name == "internal-listen" })
	f.internalListenSet = f.internalListenSet || os.Getenv("PAGEWIRE_INTERNAL_LISTEN") != ""
	secret, err := readProxySecret(os.Getenv("PAGEWIRE_PROXY_SECRET"), f.proxySecretFile)
	if err != nil {
		return f, err
	}
	f.proxySecret = secret
	if f.agentToken, err = readAgentToken(os.Getenv("PAGEWIRE_AGENT_TOKEN"), f.agentTokenFile); err != nil {
		return f, err
	}
	return f, setLogLevel(f.logLevel)
}

// cgroupMemoryMax holds the container's cgroup v2 memory limit.
const cgroupMemoryMax = "/sys/fs/cgroup/memory.max"

// setMemoryLimit sets the Go soft memory limit to 80% of the cgroup memory
// limit in path, unless GOMEMLIMIT is set. The 20% left over covers memory the
// Go runtime does not count but the cgroup does (kernel socket
// buffers, page tables, mapped binary pages), so the GC works harder before
// the OOM killer acts.
func setMemoryLimit(path string) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	limit := cgroupMemoryLimit(path)
	if limit <= 0 {
		slog.Debug("no cgroup v2 memory limit found; Go memory limit not set", "path", path)
		return
	}
	debug.SetMemoryLimit(limit / 5 * 4)
	slog.Debug("memory limit from cgroup", "cgroupBytes", limit, "goMemLimitBytes", limit/5*4)
}

// cgroupMemoryLimit returns the limit in a cgroup v2 memory.max file in bytes,
// or 0 when the file is missing or says "max" (no limit).
// shortcut: cgroup v2 only; on a cgroup v1 host set GOMEMLIMIT by hand.
func cgroupMemoryLimit(path string) int64 {
	b, err := os.ReadFile(path) //nolint:gosec // the cgroup path, or a temp file in tests
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// readProxySecret takes the proxy secret from the environment or a file,
// never both. An empty file is an error; an unset secret is "".
func readProxySecret(fromEnv, file string) (string, error) {
	if file == "" {
		return fromEnv, nil
	}
	if fromEnv != "" {
		return "", errors.New("set PAGEWIRE_PROXY_SECRET or --proxy-secret-file, not both")
	}
	b, err := os.ReadFile(file) //nolint:gosec // the operator names the secret file
	if err != nil {
		return "", fmt.Errorf("--proxy-secret-file: %w", err)
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return "", fmt.Errorf("--proxy-secret-file %s is empty", file)
	}
	return secret, nil
}

// readAgentToken takes the agent token from the environment or a file, never
// both. An unset or empty token is "", which serve reports as the agent-token
// reconcile item.
func readAgentToken(fromEnv, file string) (string, error) {
	if file == "" {
		return strings.TrimSpace(fromEnv), nil
	}
	if fromEnv != "" {
		return "", errors.New("set PAGEWIRE_AGENT_TOKEN or --agent-token-file, not both")
	}
	b, err := os.ReadFile(file) //nolint:gosec // the operator names the token file
	if err != nil {
		return "", fmt.Errorf("--agent-token-file: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// allowedHostsFor is the Host allowlist for --allowed-hosts: loopback names
// when empty, none for "*", else the comma-separated names.
func allowedHostsFor(value string) []string {
	if strings.TrimSpace(value) == "*" {
		return nil
	}
	var hosts []string
	for h := range strings.SplitSeq(value, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) > 0 {
		return hosts
	}
	return loopbackHosts
}

// serveFlagSet defines serve's flags into f, with usage written to out.
func serveFlagSet(f *serveFlags, out io.Writer) *flag.FlagSet {
	fl := flag.NewFlagSet("serve", flag.ContinueOnError)
	fl.SetOutput(out)
	fl.StringVar(&f.listen, "listen", env("PAGEWIRE_LISTEN", ":8080"), "public listen address (env PAGEWIRE_LISTEN)")
	fl.StringVar(&f.internalListen, "internal-listen", env("PAGEWIRE_INTERNAL_LISTEN", ":8081"), "agent listen address (env PAGEWIRE_INTERNAL_LISTEN)")
	fl.StringVar(&f.configPath, "config", env("PAGEWIRE_CONFIG", "/data/pagewire.yaml"), "config file (env PAGEWIRE_CONFIG)")
	fl.StringVar(&f.dataDir, "data-dir", env("PAGEWIRE_DATA_DIR", "/data"), "data directory (env PAGEWIRE_DATA_DIR)")
	fl.StringVar(&f.backend, "backend", env("PAGEWIRE_BACKEND", defaultBackend()), "devices or sim (env PAGEWIRE_BACKEND; default devices inside a container, else sim)")
	fl.StringVar(&f.simDevice, "sim-device", env("PAGEWIRE_SIM_DEVICE", "ippusb-mfp"), "sim USB devices: a fixture such as ippusb-mfp or office, or none (env PAGEWIRE_SIM_DEVICE)")
	// hidden test seam (e2e scan cancel): sim backend only, holds each scanned page this long
	fl.StringVar(&f.simScanDelay, "sim-scan-delay", env("PAGEWIRE_SIM_SCAN_DELAY", "0s"), "")
	fl.StringVar(&f.esclClient, "escl-client", env("PAGEWIRE_ESCL_CLIENT", "mfp"), "mfp or xml (env PAGEWIRE_ESCL_CLIENT)")
	fl.StringVar(&f.logLevel, "log-level", env("PAGEWIRE_LOG_LEVEL", "info"), "debug, info, warn or error (env PAGEWIRE_LOG_LEVEL)")
	fl.StringVar(&f.agentTokenFile, "agent-token-file", env("PAGEWIRE_AGENT_TOKEN_FILE", ""),
		"devices: file holding the device containers' agent token; or set env PAGEWIRE_AGENT_TOKEN, not both (env PAGEWIRE_AGENT_TOKEN_FILE)")
	fl.StringVar(&f.allowedHosts, "allowed-hosts", env("PAGEWIRE_ALLOWED_HOSTS", ""),
		"comma-separated host names the UI and API answer; others get 421. * turns the check off (env PAGEWIRE_ALLOWED_HOSTS; default: localhost,127.0.0.1,[::1])")
	fl.StringVar(&f.proxySecretHeader, "proxy-secret-header", env("PAGEWIRE_PROXY_SECRET_HEADER", api.DefaultProxySecretHeader),
		"header that must carry the proxy secret on /api/ requests (env PAGEWIRE_PROXY_SECRET_HEADER)")
	fl.StringVar(&f.proxySecretFile, "proxy-secret-file", env("PAGEWIRE_PROXY_SECRET_FILE", ""),
		"file holding the proxy secret; or set env PAGEWIRE_PROXY_SECRET, not both (env PAGEWIRE_PROXY_SECRET_FILE)")
	fl.StringVar(&f.uiDir, "ui-dir", "", "") // hidden: serve a directory instead of the embedded UI (bun run dev)
	fl.Usage = func() {
		_, _ = fmt.Fprintln(fl.Output(), "usage: pagewire serve [flags]")
		fl.VisitAll(func(fg *flag.Flag) {
			switch {
			case fg.Name == "ui-dir", fg.Name == "sim-scan-delay":
			case fg.DefValue == "":
				_, _ = fmt.Fprintf(fl.Output(), "  --%s\t%s\n", fg.Name, fg.Usage)
			default:
				_, _ = fmt.Fprintf(fl.Output(), "  --%s\t%s (default %q)\n", fg.Name, fg.Usage, fg.DefValue)
			}
		})
		_, _ = fmt.Fprintln(fl.Output(), "environment only:\n"+
			"  PAGEWIRE_PROXY_SECRET\tproxy secret (see --proxy-secret-file)\n"+
			"  PAGEWIRE_AGENT_TOKEN\tagent token, at least 32 characters (see --agent-token-file)")
	}
	return fl
}

// serve runs the control plane until ctx is done. onListen, when set, gets the
// bound public and internal addresses once the listeners are up; internal is
// nil with the sim backend, which opens no internal listener.
func serve(ctx context.Context, args []string, onListen func(public, internal net.Addr)) error {
	f, err := parseServeFlags(args)
	if err != nil {
		return err
	}
	setMemoryLimit(cgroupMemoryMax)
	// Everything below stops when serve returns, also on a listen error.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	uiFS, err := uiFiles(f.uiDir)
	if err != nil {
		return err
	}

	known := catalog.Known()
	check := func(b []byte) (*config.Config, error) { return config.Check(b, known) }
	newScanner := scanning.NewMFP
	if f.esclClient == "xml" {
		newScanner = scanning.NewXML
	}

	var backend device.Backend
	var simBackend *sim.Backend
	var devicesBackend *devices.Backend
	var usbAvailable bool
	if f.backend == controller.BackendDevices {
		devicesBackend = devices.New(nil)
		backend = devicesBackend
		// Setup counts the reporting device containers.
		usbAvailable = true
	} else {
		simBackend = sim.New(sim.Options{Fixture: f.simDevice, DataDir: f.dataDir, ScanDelay: f.scanDelay})
		backend = simBackend
		usbAvailable = f.simDevice != "none"
	}

	hub := api.NewHub()
	ctrl := controller.New(controller.Options{
		Backend: backend, BackendName: f.backend,
		USBAvailable: usbAvailable,
		Scanner: func(url string) controller.ScannerObserver {
			s, err := newScanner(url)
			if err != nil {
				return failedScanner{err}
			}
			return s
		},
		PublishEULA: func(e apitypes.EULA) { hub.Publish(apitypes.EventEULA, e) },
	})
	if simBackend != nil {
		simBackend.SetReporter(ctrl.AgentReport)
		// The sim devices live in this process; stop them on the way out.
		defer func() {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
			defer cancel()
			if err := simBackend.Apply(sctx, nil); err != nil {
				slog.Warn("stop simulated devices", "err", err)
			}
		}()
	}

	agent := api.Agent{Report: ctrl.AgentReport}
	if devicesBackend != nil {
		devicesBackend.SetReporter(ctrl.AgentReport)
		agent = api.Agent{Report: devicesBackend.Report, Token: f.agentToken}
		if len(f.agentToken) < api.MinAgentToken {
			slog.Error("no usable agent token: device containers cannot report", "hint", noAgentToken)
			ctrl.SetReconcileItem(tokenItem, false, noAgentToken)
		}
	}

	checkDataDir(f.dataDir, ctrl)

	// The scan service writes to scanIn; the relay forwards each event to the
	// API and refreshes the controller, so Status follows a pagewire scan at once.
	scanIn, scanEvents := make(chan apitypes.Scan, 16), make(chan apitypes.Scan, 16)
	var wg sync.WaitGroup // every goroutine below; waited for on return
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case sc := <-scanIn:
				select {
				case scanEvents <- sc:
				case <-ctx.Done():
					return
				}
				ctrl.Refresh()
			}
		}
	})
	scans := scanning.New(scanning.Options{
		Dir: filepath.Join(f.dataDir, "scans"),
		Scanner: func(id string) scanning.Scanner {
			url, err := scannerURL(ctrl.Current(), id)
			if err != nil {
				return nil
			}
			s, err := newScanner(url)
			if err != nil {
				return nil
			}
			return s
		},
		Retention: func() time.Duration {
			return time.Duration(ctrl.Config().Scan.RetentionDays) * 24 * time.Hour
		},
		Events:  scanIn,
		Context: ctx,
		Busy:    func(id string) func() { return ctrl.Busy(device.ActivityScan, id) },
	})

	// One store for the API and the v1 rewrite: every write is migrated to v2
	// first, so a v1 PUT answers the ETag of the v2 file it wrote.
	st := store.New(f.configPath, func(b []byte) error { _, err := check(b); return err }, store.WithNormalize(migrateAdapter))
	var ready, readFailed, migrationFailed atomic.Bool
	seen := func(etag string) {
		ready.Store(true)
		if readFailed.Swap(false) {
			ctrl.SetReconcileItem("config", true, "config file read")
		}
		hub.Publish(apitypes.EventConfig, apitypes.ConfigEvent{Etag: etag})
	}
	w := &watch.Watcher[config.Config]{
		Dir:  filepath.Dir(f.configPath),
		Name: filepath.Base(f.configPath),
		Parse: func(b []byte) (config.Config, error) {
			c, err := check(b)
			if err != nil {
				return config.Config{}, err
			}
			return *c, nil
		},
		OnApply: func(c config.Config, etag string) {
			ctrl.ConfigApplied(&c, etag)
			scans.RetentionChanged()
			rewriteV1(st, f.configPath, etag, ctrl, &migrationFailed)
			seen(etag)
		},
		OnInvalid: func(err error, etag string, lastGood *config.Config) {
			ctrl.ConfigInvalid(err, etag, lastGood)
			seen(etag)
		},
		OnMissing: func() {
			ctrl.ConfigMissing()
			seen("")
		},
		LastGoodPath: filepath.Join(f.dataDir, lastGoodName),
	}

	public, internal := api.New(api.Deps{
		Store:       st,
		Check:       check,
		LastGood:    w.LastGood,
		Config:      ctrl.Config,
		Status:      ctrl,
		Setup:       ctrl,
		Printers:    printers{ctrl},
		PrinterCaps: func(id string) (device.PrinterCaps, bool) { return printerCaps(ctrl.Current(), id) },
		Scans:       scanAdapter{Service: scans, status: ctrl.Current, newScanner: newScanner},
		ScanEvents:  scanEvents,
		Agent:       agent,
		UI:          uiFS,
		Hub:         hub,
		OnJob:       ctrl.Refresh,
		Ready:       ready.Load,
		BaseContext: ctx,
		Busy:        ctrl.Busy,
		Refuse:      ctrl.Refuse,

		AllowedHosts:      allowedHostsFor(f.allowedHosts),
		ProxySecret:       f.proxySecret,
		ProxySecretHeader: f.proxySecretHeader,
	})

	// The first Status a client sees already reflects the file.
	if err := w.Start(ctx); err != nil {
		// The watcher already logged a watch failure; seen() never clears this item.
		if errors.Is(err, watch.ErrWatchUnavailable) {
			ctrl.SetReconcileItem("config-watch", false, fmt.Sprintf("cannot watch %s; config changes apply within 30 s", filepath.Dir(f.configPath)))
		}
		// No callback ran, so the first read itself failed.
		if !ready.Load() {
			slog.Error("first config read failed; the controller waits for the first read", "path", f.configPath, "err", err)
			readFailed.Store(true)
			ctrl.SetReconcileItem("config", false, err.Error())
		}
	}
	wg.Go(func() { ctrl.Run(ctx) })
	wg.Go(func() { scans.RunJanitor(ctx) })
	defer func() { cancel(); wg.Wait() }()

	var lc net.ListenConfig
	pubLn, err := lc.Listen(ctx, "tcp", f.listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", f.listen, err)
	}
	base := func(net.Listener) context.Context { return ctx }
	servers := []*http.Server{
		{Handler: public, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: publicWriteTimeout, IdleTimeout: 2 * time.Minute, BaseContext: base},
	}
	listeners := []net.Listener{pubLn}
	var intAddr net.Addr
	intDesc := "none (sim)"
	if simBackend == nil {
		intLn, err := lc.Listen(ctx, "tcp", f.internalListen)
		if err != nil {
			_ = pubLn.Close()
			return fmt.Errorf("listen %s: %w", f.internalListen, err)
		}
		intAddr = intLn.Addr()
		intDesc = intAddr.String()
		listeners = append(listeners, intLn)
		// device.AgentWait (the agent's long-poll hold) must stay below this WriteTimeout.
		servers = append(servers, &http.Server{Handler: internal, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, BaseContext: base})
	} else if f.internalListenSet {
		// The sim agent reports in-process; the flag stays accepted for scripts that pass it.
		slog.Info("--internal-listen is ignored with the sim backend: its agent reports in-process", "internal-listen", f.internalListen)
	}
	errc := make(chan error, len(servers))
	for i, ln := range listeners {
		go func() { errc <- servers[i].Serve(ln) }()
	}
	slog.Info("pagewire serving", "version", version, "listen", pubLn.Addr().String(), "internal", intDesc, "backend", f.backend)
	if onListen != nil {
		onListen(pubLn.Addr(), intAddr)
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(sctx); err != nil {
			slog.Warn("shutdown", "err", err)
		}
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

// checkDataDir creates <data-dir>/scans and proves it writable; a failure is
// logged and shown as the data-dir reconcile item, and serving continues.
func checkDataDir(dir string, ctrl *controller.Controller) {
	scans := filepath.Join(dir, "scans")
	err := os.MkdirAll(scans, 0o750)
	if err == nil {
		var f *os.File
		if f, err = os.CreateTemp(scans, ".write-test-*"); err == nil {
			_ = f.Close()
			err = os.Remove(f.Name())
		}
	}
	if err != nil {
		slog.Error("data directory is not writable", "dir", dir, "err", err)
		ctrl.SetReconcileItem("data-dir", false, fmt.Sprintf("data directory %s is not writable: %v", dir, err))
	}
}

func uiFiles(dir string) (fs.FS, error) {
	if dir != "" {
		return os.DirFS(dir), nil
	}
	return fs.Sub(ui.Dist, "dist")
}

// migrateAdapter is the store's normaliser: config.Migrate without its bool.
// Any migration error is a config error, so the API answers 422 for it.
func migrateAdapter(b []byte) ([]byte, error) {
	out, _, err := config.Migrate(b)
	var el *config.ErrorList
	if err != nil && !errors.As(err, &el) {
		err = &config.ErrorList{Errors: []config.FieldError{{Message: err.Error()}}}
	}
	return out, err
}

// rewriteV1 rewrites the config file as pagewire/v2 when it is still the
// pagewire/v1 file the watcher applied (etag). The running config is the
// in-memory migration whatever happens here. The config-migration item
// appears only after a failure, and turns ok once a later callback finds the
// file rewritten or v2. The watcher calls back only when the content changes,
// so a failed rewrite is retried on the next edit of the file or the next
// restart, not periodically.
func rewriteV1(st *store.Store, path, etag string, ctrl *controller.Controller, failed *atomic.Bool) {
	fail := func(err error) {
		failed.Store(true)
		slog.Warn("config file is pagewire/v1 and could not be rewritten", "path", path, "err", err)
		ctrl.SetReconcileItem(migrationItem, false, fmt.Sprintf(
			"The config file is pagewire/v1 and could not be rewritten as pagewire/v2: %v. pagewire runs the migrated config.", err))
	}
	raw, cur, err := st.Read()
	if errors.Is(err, store.ErrNotExist) {
		return // removed since the watcher read it; OnMissing follows
	}
	if err != nil {
		fail(err)
		return
	}
	if cur != etag {
		return // changed since the watcher read it; the callback for the new content retries
	}
	if config.IsV1(raw) {
		migrated, _, err := config.Migrate(raw)
		if err == nil {
			_, err = st.Replace(etag, migrated)
		}
		if err != nil {
			fail(err)
			return
		}
		slog.Info("config file rewritten as pagewire/v2", "path", path)
	}
	if failed.Swap(false) {
		ctrl.SetReconcileItem(migrationItem, true, "config file rewritten as pagewire/v2")
	}
}

// failedScanner reports a scanner URL that could not be turned into a client.
type failedScanner struct{ err error }

func (s failedScanner) Status(context.Context) (scanning.State, error) {
	return scanning.StateUnknown, s.err
}

func (s failedScanner) Capabilities(context.Context) (scanning.Caps, error) {
	return scanning.Caps{}, s.err
}

// printerCaps is the capabilities of enabled printer id, true only while it is
// available and has reported them (document formats are always reported).
func printerCaps(st apitypes.Status, id string) (device.PrinterCaps, bool) {
	for _, p := range st.Printers {
		if p.ID == id && p.Enabled && p.Available && len(p.Capabilities.Formats) > 0 {
			return p.Capabilities, true
		}
	}
	return device.PrinterCaps{}, false
}

// printerURI is the endpoint of enabled printer id: api.ErrUnknownPrinter for
// an unknown or disabled id, api.ErrNoPrinter while it has none.
func printerURI(st apitypes.Status, id string) (string, error) {
	for _, p := range st.Printers {
		if p.ID == id && p.Enabled {
			if p.URI == "" {
				return "", api.ErrNoPrinter
			}
			return p.URI, nil
		}
	}
	return "", api.ErrUnknownPrinter
}

// servedByIPPUSB reports whether printer id's decided family is ipp-usb.
func servedByIPPUSB(st apitypes.Status, id string) bool {
	for _, p := range st.Printers {
		if p.ID == id {
			return p.Decision != nil && p.Decision.Family == "ipp-usb"
		}
	}
	return false
}

// scannerURL is the endpoint of enabled scanner id: api.ErrUnknownScanner
// for an unknown or disabled id, scanning.ErrNoScanner while it has none.
func scannerURL(st apitypes.Status, id string) (string, error) {
	for _, s := range st.Scanners {
		if s.ID == id && s.Enabled {
			if s.URL == "" {
				return "", scanning.ErrNoScanner
			}
			return s.URL, nil
		}
	}
	return "", api.ErrUnknownScanner
}

// printers are the API's printers, looked up in the controller's Status.
type printers struct{ ctrl *controller.Controller }

func (p printers) Printer(id string) (api.Printer, error) {
	a := printerAdapter{p.ctrl, id}
	if _, err := a.client(); err != nil {
		return nil, err
	}
	return a, nil
}

// printerAdapter is one printer; each call reads its current URI, so a job
// watcher follows the printer to a new address.
type printerAdapter struct {
	ctrl *controller.Controller
	id   string
}

func (p printerAdapter) client() (*printing.Client, error) {
	uri, err := printerURI(p.ctrl.Current(), p.id)
	if err != nil {
		return nil, err
	}
	return printing.New(uri), nil
}

func (p printerAdapter) Submit(ctx context.Context, name, user, format string, r io.Reader, opts apitypes.PrintOptions) (int, error) {
	c, err := p.client()
	if err != nil {
		return 0, err
	}
	return c.Submit(ctx, name, user, format, r, opts)
}

func (p printerAdapter) Jobs(ctx context.Context, limit int) ([]apitypes.Job, error) {
	c, err := p.client()
	if err != nil {
		return nil, err
	}
	return c.Jobs(ctx, limit)
}

func (p printerAdapter) Job(ctx context.Context, id int) (apitypes.Job, error) {
	c, err := p.client()
	if err != nil {
		return apitypes.Job{}, err
	}
	return c.Job(ctx, id)
}

func (p printerAdapter) Cancel(ctx context.Context, id int) error {
	c, err := p.client()
	if err != nil {
		return err
	}
	return c.Cancel(ctx, id)
}

var _ api.JobWatcher = printerAdapter{}

// WatchJob follows job id through the printer's IPP job notifications
// (api.JobWatcher), on the printer's current URI. An ipp-usb printer answers
// ippnotify.ErrUnsupported, so the job is polled: ipp-usb ties up one of the
// device's few IPP-USB interfaces per request in flight, and a held
// Get-Notifications would leave the print job and LAN clients without one.
func (p printerAdapter) WatchJob(ctx context.Context, id int, changed func()) error {
	if servedByIPPUSB(p.ctrl.Current(), p.id) {
		return fmt.Errorf("printer %s is served by ipp-usb: %w", p.id, ippnotify.ErrUnsupported)
	}
	c, err := p.client()
	if err != nil {
		return err
	}
	return c.WatchJob(ctx, id, changed)
}

func (p printerAdapter) Formats(ctx context.Context) ([]string, error) {
	c, err := p.client()
	if err != nil {
		return nil, err
	}
	a, err := c.Attributes(ctx)
	return a.Formats, err
}

// scanAdapter is the scan service plus each scanner's capabilities.
type scanAdapter struct {
	*scanning.Service
	status     func() apitypes.Status
	newScanner func(string) (scanning.Scanner, error)
}

func (s scanAdapter) Caps(ctx context.Context, id string) (apitypes.ScannerCaps, error) {
	url, err := scannerURL(s.status(), id)
	if err != nil {
		return apitypes.ScannerCaps{}, err
	}
	sc, err := s.newScanner(url)
	if err != nil {
		return apitypes.ScannerCaps{}, err
	}
	return sc.Capabilities(ctx)
}
