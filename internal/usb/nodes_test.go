//go:build linux

package usb

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestWatchNodesOpenAndClose(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "001"), filepath.Join(dir, "002")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan string, 16)
	if err := WatchNodes(ctx, []string{a, b}, func(p string) { ch <- p }); err != nil {
		t.Fatal(err)
	}
	// The watches are in place once WatchNodes returned.
	f, err := os.Open(b) //nolint:gosec // a temp file
	if err != nil {
		t.Fatal(err)
	}
	expect := func(want, what string) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Errorf("%s: changed(%q), want %q", what, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no changed call", what)
		}
	}
	expect(b, "open")
	_ = f.Close()
	expect(b, "close")
}

// A chmod or chown (host udevd applying its rule) of a node the caller cannot
// read yet (devtmpfs creates it root:root 0600) is an event.
func TestWatchAttribChmod(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	dir := t.TempDir()
	a, other := filepath.Join(dir, "005"), filepath.Join(dir, "006")
	for _, p := range []string{a, other} {
		if err := os.WriteFile(p, nil, 0o000); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan string, 16)
	if err := WatchAttrib(ctx, []string{a}, func(p string) { ch <- p }); err != nil {
		t.Fatal(err)
	}
	// A node not asked for is no event.
	if err := os.Chmod(other, 0o660); err != nil { //nolint:gosec // a temp file
		t.Fatal(err)
	}
	if err := os.Chmod(a, 0o660); err != nil { //nolint:gosec // a temp file
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got != a {
			t.Errorf("changed(%q), want %q", got, a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no changed call after chmod")
	}
	f, err := os.Open(a) //nolint:gosec // a temp file
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := os.Chmod(a, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got != a {
			t.Errorf("open or close reported: changed(%q), want %q from the second chmod", got, a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no changed call after the second chmod")
	}
}

func TestWatchNodesMissingPath(t *testing.T) {
	if err := WatchNodes(context.Background(), []string{filepath.Join(t.TempDir(), "gone")}, func(string) {}); err == nil {
		t.Error("WatchNodes on a missing path = nil, want an error")
	}
}

// fakeProc builds procRoot/<pid>/fd/<n> symlinks: fds maps pid to link targets.
func fakeProc(t *testing.T, fds map[string][]string) string {
	t.Helper()
	root := t.TempDir()
	for pid, targets := range fds {
		dir := filepath.Join(root, pid, "fd")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for i, target := range targets {
			if err := os.Symlink(target, filepath.Join(dir, string(rune('0'+i)))); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func TestHolders(t *testing.T) {
	node := "/dev/bus/usb/001/004"
	root := fakeProc(t, map[string][]string{
		"100":  {"/dev/null", node},
		"9":    {node},
		"42":   {node}, // skipped (the caller's own pid)
		"7":    {"/dev/bus/usb/001/005"},
		"self": {node}, // not a pid
	})
	// A pid without an fd directory (vanished or denied) is skipped.
	if err := os.MkdirAll(filepath.Join(root, "55"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := Holders(root, node, func(pid int) bool { return pid == 42 })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []int{9, 100}) {
		t.Errorf("Holders = %v, want [9 100]", got)
	}
	if got, err := Holders(root, "/dev/bus/usb/002/001", nil); err != nil || len(got) != 0 {
		t.Errorf("Holders(unheld) = %v, %v; want none", got, err)
	}
	if _, err := Holders(filepath.Join(root, "missing"), node, nil); err == nil {
		t.Error("Holders on a missing procRoot = nil error")
	}
}

// The real /proc lists this process as a holder of a file it has open.
func TestHoldersRealProc(t *testing.T) {
	p := filepath.Join(t.TempDir(), "node")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p) //nolint:gosec // a temp file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	got, err := Holders("/proc", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, os.Getpid()) {
		t.Errorf("Holders(/proc) = %v, want it to contain %d", got, os.Getpid())
	}
	if got, _ := Holders("/proc", p, func(pid int) bool { return pid == os.Getpid() }); slices.Contains(got, os.Getpid()) {
		t.Errorf("Holders with own pid skipped = %v", got)
	}
}
