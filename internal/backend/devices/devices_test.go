package devices

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ThePhaseless/pagewire/internal/device"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Unix(1_700_000_000, 0)} }
func report(t *testing.T, b *Backend, r device.AgentReport) {
	t.Helper()
	if _, err := b.Report(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

func observe(t *testing.T, b *Backend) []device.Observation {
	t.Helper()
	obs, err := b.Observe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return obs
}

func TestObserveMapping(t *testing.T) {
	b := New(newClock().now)
	if obs := observe(t, b); len(obs) != 0 {
		t.Fatalf("no reports: got %+v", obs)
	}
	report(t, b, device.AgentReport{Workload: "b", Instance: "1", Phase: device.PhaseRunning, Message: "ok", ReachAddress: "10.0.0.2", AdvertiseAddress: "192.168.1.2"})
	report(t, b, device.AgentReport{Workload: "a", Instance: "2", AdvertiseAddress: "192.168.1.3"})
	report(t, b, device.AgentReport{Workload: "c", Instance: "3", ReachAddress: "10.0.0.4"})
	want := []device.Observation{
		{Workload: "a", Phase: device.PhasePending, HostIP: "192.168.1.3", AdvertiseAddress: "192.168.1.3"},
		{Workload: "b", Phase: device.PhaseRunning, Message: "ok", HostIP: "10.0.0.2", AdvertiseAddress: "192.168.1.2"},
		{Workload: "c", Phase: device.PhasePending, HostIP: "10.0.0.4", AdvertiseAddress: "10.0.0.4"},
	}
	if got := observe(t, b); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if err := b.Apply(context.Background(), []*device.Spec{{Node: "x"}}); err != nil {
		t.Fatal(err)
	}
}

func TestReportForwardsToReporter(t *testing.T) {
	b := New(newClock().now)
	if ds, err := b.Report(context.Background(), device.AgentReport{Workload: "a"}); err != nil || !reflect.DeepEqual(ds, device.DesiredState{}) {
		t.Fatalf("no reporter: %+v, %v", ds, err)
	}
	var got device.AgentReport
	b.SetReporter(func(_ context.Context, r device.AgentReport) (device.DesiredState, error) {
		got = r
		return device.DesiredState{Hash: "h"}, nil
	})
	ds, err := b.Report(context.Background(), device.AgentReport{Workload: "a", Seq: 7})
	if err != nil || ds.Hash != "h" || got.Seq != 7 {
		t.Fatalf("ds %+v err %v forwarded %+v", ds, err, got)
	}
}

func TestUSBNodesForgets(t *testing.T) {
	c := newClock()
	b := New(c.now)
	nodes := func() []string {
		t.Helper()
		n, err := b.USBNodes(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := nodes(); n == nil || len(n) != 0 {
		t.Fatalf("empty: got %#v", n)
	}
	report(t, b, device.AgentReport{Workload: "old"})
	c.add(5 * time.Minute)
	report(t, b, device.AgentReport{Workload: "new"})
	report(t, b, device.AgentReport{Workload: "mid"})
	if n := nodes(); !reflect.DeepEqual(n, []string{"mid", "new", "old"}) {
		t.Fatalf("got %v", n)
	}
	c.add(5 * time.Minute)
	if n := nodes(); !reflect.DeepEqual(n, []string{"mid", "new"}) {
		t.Fatalf("after 10 min: got %v", n)
	}
	report(t, b, device.AgentReport{Workload: "old"})
	if n := nodes(); !reflect.DeepEqual(n, []string{"mid", "new", "old"}) {
		t.Fatalf("reported again: got %v", n)
	}
}

func TestDuplicates(t *testing.T) {
	c := newClock()
	b := New(c.now)
	phase := func() device.Observation { t.Helper(); return observe(t, b)[0] }
	r := func(inst string) {
		report(t, b, device.AgentReport{Workload: "w", Instance: inst, Phase: device.PhaseRunning})
	}

	// A restart (new instance, the old one never returns) is no duplicate.
	r("a")
	c.add(time.Second)
	r("b")
	c.add(time.Second)
	r("b")
	if o := phase(); o.Phase != device.PhaseRunning {
		t.Fatalf("restart: %+v", o)
	}

	// An old instance seen long ago coming back is no duplicate either.
	c.add(dupWindow)
	r("a")
	if o := phase(); o.Phase != device.PhaseRunning {
		t.Fatalf("late return: %+v", o)
	}

	// Flipping back within the window is.
	c.add(time.Second)
	r("b")
	c.add(time.Second)
	r("a")
	o := phase()
	if o.Phase != device.PhaseFailed || o.Message != "Two device containers report as w; give each its own PAGEWIRE_DEVICE_NAME" {
		t.Fatalf("flip back: %+v", o)
	}

	// It holds while the flips go on, and clears dupWindow after the last one.
	c.add(dupWindow - time.Second)
	r("a")
	if o := phase(); o.Phase != device.PhaseFailed {
		t.Fatalf("within window: %+v", o)
	}
	c.add(time.Second)
	if o := phase(); o.Phase != device.PhaseRunning {
		t.Fatalf("after window: %+v", o)
	}

	// Old agents without an instance never count.
	report(t, b, device.AgentReport{Workload: "o", Phase: device.PhaseRunning})
	report(t, b, device.AgentReport{Workload: "o", Instance: "x", Phase: device.PhaseRunning})
	report(t, b, device.AgentReport{Workload: "o", Phase: device.PhaseRunning})
	if o := observe(t, b)[0]; o.Workload != "o" || o.Phase != device.PhaseRunning {
		t.Fatalf("empty instance: %+v", o)
	}
}

func TestReporterMayObserve(t *testing.T) {
	b := New(nil)
	b.SetReporter(func(ctx context.Context, r device.AgentReport) (device.DesiredState, error) {
		if _, err := b.Observe(ctx); err != nil {
			return device.DesiredState{}, err
		}
		if _, err := b.USBNodes(ctx); err != nil {
			return device.DesiredState{}, err
		}
		return device.DesiredState{}, nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := b.Report(context.Background(), device.AgentReport{Workload: "w"})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Report deadlocked with a reporter that calls Observe")
	}
}
