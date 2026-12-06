// Package devices is the panel-side backend for device containers: each
// pagewire-device container reports to the panel as its workload, and the
// panel's view of the workloads is built from those reports alone. Specs
// reach the containers through the DesiredState answer to each report, so
// Apply has nothing to do.
package devices

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ThePhaseless/pagewire/internal/device"
)

// nodeTTL is how long a workload stays in USBNodes after its last report.
const nodeTTL = 10 * time.Minute

// dupWindow: an instance seen again within it after another instance
// reported means two containers share the workload name.
const dupWindow = 2 * device.AgentWait

var (
	_ device.Backend    = (*Backend)(nil)
	_ device.NodeLister = (*Backend)(nil)
)

// summary is what Observe needs of a workload's reports.
type summary struct {
	phase, message, reach, advertise string
	last                             time.Time
	instance                         string
	seen                             map[string]time.Time // instance -> last report, within dupWindow
	dupAt                            time.Time            // last flip back to a recently seen instance
}

// Backend is the devices device.Backend and device.NodeLister.
type Backend struct {
	now func() time.Time

	mu       sync.Mutex
	reporter device.ReportFunc
	sums     map[string]*summary
}

// New returns a backend that has seen no report.
func New(now func() time.Time) *Backend {
	if now == nil {
		now = time.Now
	}
	return &Backend{now: now, sums: map[string]*summary{}}
}

// SetReporter sets the controller's report handler that Report forwards to.
func (b *Backend) SetReporter(f device.ReportFunc) {
	b.mu.Lock()
	b.reporter = f
	b.mu.Unlock()
}

// Report records r's summary and forwards r to the reporter.
func (b *Backend) Report(ctx context.Context, r device.AgentReport) (device.DesiredState, error) {
	now := b.now()
	b.mu.Lock()
	s := b.sums[r.Workload]
	if s == nil {
		s = &summary{seen: map[string]time.Time{}}
		b.sums[r.Workload] = s
	}
	for id, t := range s.seen {
		if now.Sub(t) >= dupWindow {
			delete(s.seen, id)
		}
	}
	if r.Instance != "" {
		if _, recent := s.seen[r.Instance]; recent && r.Instance != s.instance {
			s.dupAt = now
		}
		s.seen[r.Instance] = now
	}
	s.phase, s.message = r.Phase, r.Message
	s.reach, s.advertise = r.ReachAddress, r.AdvertiseAddress
	s.last, s.instance = now, r.Instance
	report := b.reporter
	b.mu.Unlock()
	// Without the mutex: the reporter may hold the answer for up to AgentWait.
	if report == nil {
		return device.DesiredState{}, nil
	}
	return report(ctx, r)
}

// Apply returns nil: specs reach the agents through DesiredState.
func (b *Backend) Apply(context.Context, []*device.Spec) error { return nil }

// Observe returns one Observation per workload that has reported, sorted by
// workload.
func (b *Backend) Observe(context.Context) ([]device.Observation, error) {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	obs := make([]device.Observation, 0, len(b.sums))
	for _, w := range slices.Sorted(maps.Keys(b.sums)) {
		s := b.sums[w]
		o := device.Observation{Workload: w, Phase: s.phase, Message: s.message, HostIP: s.reach, AdvertiseAddress: s.advertise}
		if o.Phase == "" {
			o.Phase = device.PhasePending
		}
		if o.HostIP == "" {
			o.HostIP = s.advertise
		}
		if o.AdvertiseAddress == "" {
			o.AdvertiseAddress = o.HostIP
		}
		if !s.dupAt.IsZero() && now.Sub(s.dupAt) < dupWindow {
			o.Phase = device.PhaseFailed
			o.Message = "Two device containers report as " + w + "; give each its own PAGEWIRE_DEVICE_NAME"
		}
		obs = append(obs, o)
	}
	return obs, nil
}

// USBNodes returns, sorted, the workloads that reported within nodeTTL. It
// never fails.
func (b *Backend) USBNodes(context.Context) ([]string, error) {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	nodes := []string{}
	for w, s := range b.sums {
		if now.Sub(s.last) < nodeTTL {
			nodes = append(nodes, w)
		}
	}
	slices.Sort(nodes)
	return nodes, nil
}
