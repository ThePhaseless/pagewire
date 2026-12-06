// Package dnssd browses and resolves DNS-SD services through Avahi's D-Bus API,
// keeping only services published from this host.
package dnssd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/ThePhaseless/pagewire/internal/device"
)

const (
	avahiService = "org.freedesktop.Avahi"
	serverIface  = avahiService + ".Server"
	browserIface = avahiService + ".ServiceBrowser"

	ifaceUnspec int32 = -1
	protoUnspec int32 = -1

	// lookupResultLocal is AVAHI_LOOKUP_RESULT_LOCAL: the service browser
	// sets it on ItemNew for records this host announced.
	lookupResultLocal uint32 = 8

	resolveTimeout = 2 * time.Second

	busService       = "org.freedesktop.DBus"
	nameOwnerChanged = busService + ".NameOwnerChanged"
	nameHasNoOwner   = busService + ".Error.NameHasNoOwner"
	stateChanged     = serverIface + ".StateChanged"

	// stateRunning is AVAHI_SERVER_RUNNING, the D-Bus `i` of GetState and StateChanged.
	stateRunning int32 = 2

	// watchInitial bounds Watch's wait for every browser's first AllForNow.
	watchInitial = 2 * time.Second
	// watchSettle debounces Watch's later updates: Avahi announces in bursts.
	watchSettle = 250 * time.Millisecond
	// resolveRetry and resolveRetryMax bound Watch's retries of resolves that
	// fail while Avahi runs; a StateChanged to RUNNING retries them at once.
	// shortcut: a resolve that fails while Avahi runs has no signal; a ServiceResolver object per instance would, once Avahi is shown to emit Found after Failure
	resolveRetry    = time.Second
	resolveRetryMax = 30 * time.Second
	// sessionRetry and sessionRetryMax bound Browse's restarts after a session
	// error while Avahi reports RUNNING; a NameOwnerChanged or StateChanged cuts the wait short.
	// shortcut: a failed browser or address read while Avahi runs sends no signal when it would succeed; a cause-specific Avahi signal would make it reactive
	sessionRetry    = time.Second
	sessionRetryMax = 30 * time.Second
)

var (
	// errAvahiState ends a session when Avahi leaves RUNNING.
	errAvahiState = errors.New("avahi: server not running")
	// errAvahiRestart ends a session when Avahi's bus name changes owner.
	errAvahiRestart = errors.New("avahi: daemon restarted or exited")
	errBusClosed    = errors.New("avahi: bus connection closed")
)

// busObject is the part of dbus.BusObject Watch uses; tests fake it.
type busObject interface {
	CallWithContext(ctx context.Context, method string, flags dbus.Flags, args ...any) *dbus.Call
}

// Watch runs one long-lived ServiceBrowser per type in the "local" domain and calls
// update with this host's services, sorted by type and name, once every browser has sent
// its first AllForNow or watchInitial passes, then after each change to the instance
// set, settled for watchSettle and only when the list differs. Instances whose resolve
// failed are resolved again after 1 s, doubling to 30 s, and at once when Avahi reports
// RUNNING again. It returns ctx.Err() when ctx ends, and an error when Avahi's bus name
// changes owner (restart or exit), Avahi leaves RUNNING, a browser fails, or the bus
// connection closes: the browsers are gone then, so the caller starts a new Watch. It
// frees its browsers on return and never closes conn. Browse wraps it in that loop.
//
// shortcut: a TXT change of an instance already seen is not re-resolved (the keys pagewire
// reads, usb_MFG, usb_MDL and ty, are static); re-resolve on a timer if that starts to matter.
func Watch(ctx context.Context, conn *dbus.Conn, types []string, update func([]device.DNSSDService)) error {
	b, done, err := subscribe(ctx, conn)
	if err != nil {
		return err
	}
	defer done()
	return b.watch(ctx, types, watchInitial, update)
}

// WaitRunning returns nil once Avahi owns its bus name and its server state is RUNNING,
// checking again at each NameOwnerChanged for Avahi and each Server.StateChanged. It
// returns ctx.Err() when ctx ends, and an error when the bus connection closes or
// GetState fails other than with NameHasNoOwner.
func WaitRunning(ctx context.Context, conn *dbus.Conn) error {
	b, done, err := subscribe(ctx, conn)
	if err != nil {
		return err
	}
	defer done()
	return b.waitRunning(ctx)
}

// Browse keeps a Watch session running while Avahi reports RUNNING and calls update
// with its lists. When a session ends it calls update with an empty list. After Avahi
// restarted or left RUNNING it waits with WaitRunning; after any other session error
// (a local address read, ServiceBrowserNew or a browser Failure) it logs once per streak
// and waits sessionRetry, doubling to sessionRetryMax and reset after a session that
// delivered an update, or until a NameOwnerChanged or StateChanged, whichever comes
// first. It returns only when ctx ends or the bus connection closes.
func Browse(ctx context.Context, conn *dbus.Conn, types []string, update func([]device.DNSSDService)) error {
	b, done, err := subscribe(ctx, conn)
	if err != nil {
		return err
	}
	defer done()
	return b.browse(ctx, types, update)
}

// subscribe adds the signal matches every session needs and returns a browser reading
// them from one channel, so no signal is lost between WaitRunning and Watch; done undoes it.
func subscribe(ctx context.Context, conn *dbus.Conn) (*browser, func(), error) {
	matches := [][]dbus.MatchOption{
		{dbus.WithMatchSender(avahiService), dbus.WithMatchInterface(browserIface)},
		{dbus.WithMatchSender(avahiService), dbus.WithMatchInterface(serverIface), dbus.WithMatchMember("StateChanged")},
		{
			dbus.WithMatchSender(busService), dbus.WithMatchInterface(busService),
			dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, avahiService),
		},
	}
	// Large buffer: godbus delivers overflow from goroutines, which can reorder signals.
	ch := make(chan *dbus.Signal, 256)
	done := func() {
		conn.RemoveSignal(ch)
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		for _, m := range matches {
			_ = conn.RemoveMatchSignalContext(cctx, m...)
		}
	}
	// Subscribe before creating browsers: Avahi may emit ItemNew before ServiceBrowserNew returns.
	for _, m := range matches {
		if err := conn.AddMatchSignalContext(ctx, m...); err != nil {
			done()
			return nil, nil, fmt.Errorf("avahi: add signal match: %w", err)
		}
	}
	conn.Signal(ch)
	return &browser{
		server:  conn.Object(avahiService, "/"),
		object:  func(p dbus.ObjectPath) busObject { return conn.Object(avahiService, p) },
		signals: ch,
		addrs:   localAddrs,
	}, done, nil
}

// avahiEvent reports whether s says Avahi's owner or server state changed.
func avahiEvent(s *dbus.Signal) bool {
	return s.Name == stateChanged ||
		s.Name == nameOwnerChanged && len(s.Body) > 0 && s.Body[0] == avahiService
}

func (b *browser) waitRunning(ctx context.Context) error {
	for {
		var state int32
		// NoAutoStart: with no owner the bus answers NameHasNoOwner instead of trying activation.
		err := b.server.CallWithContext(ctx, serverIface+".GetState", dbus.FlagNoAutoStart).Store(&state)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var de dbus.Error
		switch {
		case err == nil && state == stateRunning:
			// Signals queued so far predate this answer: a stale StateChanged would end the next session.
			for len(b.signals) > 0 {
				if _, ok := <-b.signals; !ok {
					return errBusClosed
				}
			}
			return nil
		case err != nil && (!errors.As(err, &de) || de.Name != nameHasNoOwner):
			return fmt.Errorf("avahi: get state: %w", err)
		}
		if err := b.nextEvent(ctx, nil); err != nil {
			return err
		}
	}
}

// nextEvent waits for an Avahi owner or state change, or for timer when it is not nil.
func (b *browser) nextEvent(ctx context.Context, timer <-chan time.Time) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer:
			return nil
		case s, ok := <-b.signals:
			if !ok {
				return errBusClosed
			}
			if avahiEvent(s) {
				return nil
			}
		}
	}
}

func (b *browser) browse(ctx context.Context, types []string, update func([]device.DNSSDService)) error {
	retryMin := cmp.Or(b.sessionRetry, sessionRetry)
	var retry time.Duration // 0: not in a failure streak
	for {
		err := b.waitRunning(ctx)
		got := false
		if err == nil {
			err = b.watch(ctx, types, watchInitial, func(s []device.DNSSDService) {
				got = true
				update(s)
			})
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errBusClosed) || errors.Is(err, dbus.ErrClosed) {
			return err
		}
		update([]device.DNSSDService{})
		if got {
			retry = 0
		}
		if errors.Is(err, errAvahiState) || errors.Is(err, errAvahiRestart) {
			continue // the next waitRunning waits for the event
		}
		if retry == 0 {
			slog.Warn("dnssd: browse failed, retrying while it keeps failing", "err", err)
		}
		retry = min(max(2*retry, retryMin), sessionRetryMax)
		t := time.NewTimer(retry)
		err = b.nextEvent(ctx, t.C)
		t.Stop()
		if err != nil {
			return err
		}
	}
}

type browser struct {
	server  busObject
	object  func(dbus.ObjectPath) busObject
	signals <-chan *dbus.Signal
	local   map[netip.Addr]bool
	// addrs, when set, refreshes local before each Watch update: addresses change while it runs.
	addrs func() (map[netip.Addr]bool, error)
	// retry is the first wait before Watch resolves again the instances whose
	// resolve failed; it doubles to resolveRetryMax. 0: resolveRetry.
	retry time.Duration
	// sessionRetry is Browse's first wait after a session error while Avahi runs;
	// it doubles to sessionRetryMax. 0: sessionRetry.
	sessionRetry time.Duration
}

type item struct {
	iface, proto      int32
	name, typ, domain string
}

// resolve returns nil without error when the instance resolves to a non-local address.
func (b *browser) resolve(ctx context.Context, it item) (*device.DNSSDService, error) {
	var (
		iface, proto, aproto int32
		name, typ, domain    string
		host, addr           string
		port                 uint16
		txt                  [][]byte
		flags                uint32
	)
	// Local records answer at once; a stale LAN entry would otherwise hold the caller for Avahi's own timeout.
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	err := b.server.CallWithContext(ctx, serverIface+".ResolveService", 0,
		it.iface, it.proto, it.name, it.typ, it.domain, protoUnspec, uint32(0)).
		Store(&iface, &proto, &name, &typ, &domain, &host, &aproto, &addr, &port, &txt, &flags)
	if err != nil {
		return nil, err
	}
	if !isLocal(b.local, addr) {
		return nil, nil
	}
	return &device.DNSSDService{Type: it.typ, Name: it.name, Host: host, Port: int(port), TXT: parseTXT(txt)}, nil
}

// parseTXT decodes TXT records per RFC 6763 section 6: key=value, a bare key is an
// empty value, records without a key are ignored, and only a key's first occurrence counts.
func parseTXT(recs [][]byte) map[string]string {
	m := make(map[string]string, len(recs))
	for _, r := range recs {
		k, v, _ := strings.Cut(string(r), "=")
		if k == "" {
			continue
		}
		if _, dup := m[k]; !dup {
			m[k] = v
		}
	}
	return m
}

func isLocal(local map[netip.Addr]bool, addr string) bool {
	a, err := netip.ParseAddr(addr)
	return err == nil && local[a.Unmap().WithZone("")]
}

func localAddrs() (map[netip.Addr]bool, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("dnssd: interface addresses: %w", err)
	}
	m := make(map[netip.Addr]bool, len(addrs))
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				m[ip.Unmap()] = true
			}
		}
	}
	return m, nil
}

func (b *browser) watch(ctx context.Context, types []string, initial time.Duration, update func([]device.DNSSDService)) error {
	if b.addrs != nil {
		m, err := b.addrs()
		if err != nil {
			return err
		}
		b.local = m
	}
	browsers := map[dbus.ObjectPath]string{} // browser path -> type
	defer func() {
		// Free also after ctx is cancelled: leaked browsers count against Avahi's per-client limit.
		// Not FlagNoReplyExpected: on a closed conn godbus returns a Call whose nil Done blocks forever.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		for p := range browsers {
			b.object(p).CallWithContext(fctx, browserIface+".Free", 0)
		}
	}()
	for _, typ := range types {
		var p dbus.ObjectPath
		err := b.server.CallWithContext(ctx, serverIface+".ServiceBrowserNew", 0,
			ifaceUnspec, protoUnspec, typ, "local", uint32(0)).Store(&p)
		if err != nil {
			return fmt.Errorf("avahi: browse %s: %w", typ, err)
		}
		browsers[p] = typ
	}

	var (
		pending  = maps.Clone(browsers)           // until the first AllForNow
		items    []item                           // local instances in arrival order
		resolved = map[item]device.DNSSDService{} // local results only: addresses can change
		last     []device.DNSSDService
		started  bool
	)
	retryMin := cmp.Or(b.retry, resolveRetry)
	retry := retryMin
	// publish reports whether any resolve failed.
	publish := func() (bool, error) {
		failed := false
		if b.addrs != nil {
			if m, err := b.addrs(); err == nil {
				b.local = m
			}
		}
		out := []device.DNSSDService{}
		done := map[[2]string]bool{}
		for _, it := range items {
			key := [2]string{it.typ, it.name}
			if done[key] {
				continue // same instance on another interface or protocol
			}
			svc, ok := resolved[it]
			if !ok {
				r, err := b.resolve(ctx, it)
				if err != nil {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					failed = true // vanished or stale: retried with backoff or at the next change
					continue
				}
				if r == nil {
					continue // another host's address, for now
				}
				svc, resolved[it] = *r, *r
			}
			done[key] = true
			out = append(out, svc)
		}
		slices.SortFunc(out, func(a, c device.DNSSDService) int {
			return cmp.Or(cmp.Compare(a.Type, c.Type), cmp.Compare(a.Name, c.Name))
		})
		if !started || !reflect.DeepEqual(out, last) {
			started, last = true, out
			update(slices.Clone(out))
		}
		return failed, nil
	}

	deadline := time.NewTimer(initial)
	defer deadline.Stop()
	settle := time.NewTimer(watchSettle)
	settle.Stop()
	defer settle.Stop()
	// publishRetry publishes and, when a resolve failed, arms settle to try
	// again after the backoff.
	publishRetry := func() error {
		failed, err := publish()
		switch {
		case err != nil:
			return err
		case failed:
			settle.Reset(retry)
			retry = min(2*retry, resolveRetryMax)
		default:
			retry = retryMin
		}
		return nil
	}
	for {
		if !started && len(pending) == 0 {
			deadline.Stop()
			if err := publishRetry(); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			clear(pending)
		case <-settle.C:
			if err := publishRetry(); err != nil {
				return err
			}
		case s, ok := <-b.signals:
			if !ok {
				return errBusClosed
			}
			if s.Name == nameOwnerChanged {
				if len(s.Body) > 0 && s.Body[0] == avahiService {
					return errAvahiRestart
				}
				continue
			}
			if s.Name == stateChanged {
				var state int32
				var msg string
				if dbus.Store(s.Body, &state, &msg) != nil {
					continue
				}
				if state != stateRunning {
					return fmt.Errorf("%w (state %d)", errAvahiState, state)
				}
				if started {
					// Failed resolves may have hit a busy daemon: try them now.
					settle.Stop()
					retry = retryMin
					if err := publishRetry(); err != nil {
						return err
					}
				}
				continue
			}
			typ, mine := browsers[s.Path]
			if !mine {
				continue
			}
			changed := false
			switch strings.TrimPrefix(s.Name, browserIface+".") {
			case "ItemNew":
				var it item
				var flags uint32
				// Only instances this host announced: another LAN host can
				// announce any address, this node's included.
				if dbus.Store(s.Body, &it.iface, &it.proto, &it.name, &it.typ, &it.domain, &flags) == nil &&
					flags&lookupResultLocal != 0 && !slices.Contains(items, it) {
					items, changed = append(items, it), true
				}
			case "ItemRemove":
				var it item
				var flags uint32
				if dbus.Store(s.Body, &it.iface, &it.proto, &it.name, &it.typ, &it.domain, &flags) == nil {
					if i := slices.Index(items, it); i >= 0 {
						items, changed = slices.Delete(items, i, i+1), true
						delete(resolved, it)
					}
				}
			case "Failure":
				return fmt.Errorf("avahi: browse %s failed: %v", typ, s.Body)
			case "AllForNow":
				delete(pending, s.Path)
			}
			if changed && started {
				settle.Reset(watchSettle)
			}
		}
	}
}
