package pappl_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/ippnotify"
	"github.com/ThePhaseless/pagewire/internal/pappl"
	"github.com/ThePhaseless/pagewire/internal/pappl/papplfake"
)

// watch runs c.Watch until the returned cancel, sending every changed call on
// the channel and the result on done.
func watch(t *testing.T, c *pappl.Client) (changed <-chan struct{}, done <-chan error, cancel func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch, errc := make(chan struct{}, 16), make(chan error, 1)
	go func() {
		errc <- c.Watch(ctx, func() {
			select {
			case ch <- struct{}{}:
			default:
			}
		})
	}()
	t.Cleanup(cancel)
	return ch, errc, cancel
}

func waitChanged(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("no changed call: %s", what)
	}
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not return")
		return nil
	}
}

// A queue deleted in PAPPL's web UI reaches the agent through the system
// subscription, while the Get-Notifications is held, with no clock involved.
func TestWatchQueueDeletedExternally(t *testing.T) {
	fake, c := newSystem(t, papplfake.Options{Devices: hpDevices(), Drivers: hpDrivers})
	mustOK(t, reconcile(t, c, want("P"), dev("ABC123", hpID)))
	ch, _, _ := watch(t, c)
	waitChanged(t, ch, "after subscribing")
	deadline := time.Now().Add(5 * time.Second)
	for fake.GetNotificationsCalls() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	fake.DeleteExternally("P")
	waitChanged(t, ch, "after DeleteExternally")
}

func TestWatchUnsupported(t *testing.T) {
	_, c := newSystem(t, papplfake.Options{NoSubscriptions: true})
	_, done, _ := watch(t, c)
	if err := waitDone(t, done); !errors.Is(err, ippnotify.ErrUnsupported) {
		t.Errorf("Watch = %v, want ErrUnsupported", err)
	}
}

func TestWatchRefusedAtCap(t *testing.T) {
	_, c := newSystem(t, papplfake.Options{MaxSubscriptions: 1})
	ch, _, _ := watch(t, c)
	waitChanged(t, ch, "first watch subscribed")
	_, done, _ := watch(t, c)
	if err := waitDone(t, done); !errors.Is(err, ippnotify.ErrRefused) {
		t.Errorf("second Watch = %v, want ErrRefused", err)
	}
}

func TestWatchCancelUnsubscribes(t *testing.T) {
	fake, c := newSystem(t, papplfake.Options{})
	ch, done, cancel := watch(t, c)
	waitChanged(t, ch, "after subscribing")
	if n := fake.Subscriptions(); n != 1 {
		t.Fatalf("subscriptions = %d, want 1", n)
	}
	cancel()
	if err := waitDone(t, done); !errors.Is(err, context.Canceled) {
		t.Errorf("Watch = %v, want context.Canceled", err)
	}
	if n := fake.Subscriptions(); n != 0 {
		t.Errorf("subscriptions after cancel = %d, want 0", n)
	}
}

// A pending drain holds the queue once; the printer-config-changed event the
// hold emits reconciles again and sends nothing, and clearing the hold
// releases once.
func TestReconcileHoldAppliedOnceNoLoop(t *testing.T) {
	fake, c := newSystem(t, papplfake.Options{Devices: hpDevices(), Drivers: hpDrivers})
	w := want("P")
	w.Device = dev("ABC123", hpID)
	ws := []device.QueueSpec{w}
	mustOK(t, pappl.Reconcile(ctx(t), c, ws, nil)[0])
	ch, _, _ := watch(t, c)
	waitChanged(t, ch, "after subscribing")
	sets := fake.SetCalls()

	holding := true
	hold := func(id string) bool { return holding && id == w.ID }
	for _, step := range []struct {
		what           string
		hold           bool
		holds, release int
	}{{"hold", true, 1, 0}, {"release", false, 1, 1}} {
		holding = step.hold
		mustOK(t, pappl.Reconcile(ctx(t), c, ws, hold)[0])
		waitChanged(t, ch, step.what+" emits printer-config-changed")
		ps, err := c.Printers(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		if len(ps) != 1 || ps[0].HoldNewJobs != step.hold || onlyPrinter(t, fake).HoldNewJobs != step.hold {
			t.Fatalf("%s: printers = %+v, want HoldNewJobs %v", step.what, ps, step.hold)
		}
		// The event's reconcile finds the attribute matching and sends nothing.
		mustOK(t, pappl.Reconcile(ctx(t), c, ws, hold)[0])
		if h, r := fake.HoldCalls(), fake.ReleaseCalls(); h != step.holds || r != step.release {
			t.Errorf("%s: Hold-New-Jobs %d, Release-Held-New-Jobs %d; want %d, %d", step.what, h, r, step.holds, step.release)
		}
	}
	if n := fake.SetCalls(); n != sets {
		t.Errorf("Set-Printer-Attributes calls = %d, want %d (none for the hold)", n, sets)
	}
	select {
	case <-ch:
		t.Error("a reconcile after the hold's own event emitted another event")
	default:
	}
}

// A nil hold releases a queue left holding, e.g. by a drain before a restart.
func TestReconcileNilHoldReleases(t *testing.T) {
	fake, c := newSystem(t, papplfake.Options{Devices: hpDevices(), Drivers: hpDrivers})
	r := reconcile(t, c, want("P"), dev("ABC123", hpID))
	mustOK(t, r)
	if err := c.HoldNewJobs(ctx(t), r.PrinterURI); err != nil {
		t.Fatal(err)
	}
	if err := c.HoldNewJobs(ctx(t), r.PrinterURI); err == nil {
		t.Error("second HoldNewJobs = nil, want not-possible")
	}
	mustOK(t, reconcile(t, c, want("P"), dev("ABC123", hpID)))
	if p := onlyPrinter(t, fake); p.HoldNewJobs || fake.ReleaseCalls() != 1 {
		t.Errorf("printer = %+v, release calls %d; want released once", p, fake.ReleaseCalls())
	}
}
