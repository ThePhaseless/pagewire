//go:build linux

// Package s6 drives s6-svscan and s6-supervise (s6 2.13) through their files:
// it writes command bytes to their control FIFOs, reads supervise/status,
// writes and removes service directories, and watches status with inotify.
// It never starts a process.
package s6

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// TemplateDir holds the run scripts that service directories link to.
const TemplateDir = "/etc/pagewire/s6/tpl"

const hashFile = "pagewire.hash"

// ErrNoSupervisor: nothing reads the control FIFO (the supervisor or
// s6-svscan is not running).
var ErrNoSupervisor = errors.New("s6: no supervisor")

// Control writes cmd (s6-svc letters such as "r") to serviceDir/supervise/control.
func Control(serviceDir, cmd string) error {
	return writeFIFO(filepath.Join(serviceDir, "supervise", "control"), cmd)
}

// Scan writes cmd (s6-svscanctl letters such as "a", "an" or "q") to
// scanDir/.s6-svscan/control.
func Scan(scanDir, cmd string) error {
	return writeFIFO(filepath.Join(scanDir, ".s6-svscan", "control"), cmd)
}

func writeFIFO(path, cmd string) error {
	// O_NONBLOCK: open fails with ENXIO instead of blocking when no reader exists.
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENXIO) {
		return fmt.Errorf("%s: %w", path, ErrNoSupervisor)
	}
	if err != nil {
		return fmt.Errorf("s6: open %s: %w", path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	// A write below PIPE_BUF is atomic, so it is whole or fails.
	if _, err := unix.Write(fd, []byte(cmd)); err != nil {
		return fmt.Errorf("s6: write %s: %w", path, err)
	}
	return nil
}

// Status is the part of supervise/status the agent uses. PID 0 means down.
type Status struct {
	PID           uint64
	WantUp, Ready bool
}

// ReadStatus parses serviceDir/supervise/status: 43 bytes, pid big-endian at
// 24..31, flags at 42 (bit 2 want up, bit 3 ready).
func ReadStatus(serviceDir string) (Status, error) {
	path := filepath.Join(serviceDir, "supervise", "status")
	b, err := os.ReadFile(path) //nolint:gosec // the agent's own scandir
	if err != nil {
		return Status{}, fmt.Errorf("s6: %w", err)
	}
	if len(b) != 43 {
		return Status{}, fmt.Errorf("s6: %s is %d bytes, want 43", path, len(b))
	}
	return Status{PID: binary.BigEndian.Uint64(b[24:32]), WantUp: b[42]&4 != 0, Ready: b[42]&8 != 0}, nil
}

// WriteService makes scanDir/name a service running the template kind with
// env, unless its pagewire.hash already equals hash (then it writes nothing
// and returns false). A new service is built as .new-<name> and renamed into
// place; the caller sends "a" to s6-svscan. An existing one gets its env
// swapped in one rename and its hash written last; the caller sends "r".
//
// Each env/<VAR> holds the value plus one "\n" (templates read it with
// IFS= read -r under set -e, which fails at EOF without a newline). A value
// containing "\n" or NUL, or a name outside [A-Z_]+, is refused before
// anything is written.
func WriteService(scanDir, name, kind string, env map[string]string, hash string) (changed bool, err error) {
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if k == "" || strings.Trim(k, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_") != "" {
			return false, fmt.Errorf("s6: service %s: env name %q is not [A-Z_]+", name, k)
		}
		if strings.ContainsAny(env[k], "\n\x00") {
			return false, fmt.Errorf("s6: service %s: env %s contains a newline or NUL", name, k)
		}
	}
	dir := filepath.Join(scanDir, name)
	old, err := os.ReadFile(filepath.Join(dir, hashFile)) //nolint:gosec // the agent's own scandir
	if err == nil && string(old) == hash {
		return false, nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return true, createService(scanDir, name, kind, env, hash)
	}
	return true, rewriteService(dir, kind, env, hash)
}

func createService(scanDir, name, kind string, env map[string]string, hash string) error {
	tmp := filepath.Join(scanDir, ".new-"+name)
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := os.Mkdir(tmp, 0o750); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := os.Symlink(filepath.Join(TemplateDir, kind), filepath.Join(tmp, "run")); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := writeEnv(filepath.Join(tmp, "env"), env); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, hashFile), []byte(hash), 0o600); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(scanDir, name)); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	return nil
}

// rewriteService replaces env, run and pagewire.hash inside a live service
// directory; supervise/ stays.
func rewriteService(dir, kind string, env map[string]string, hash string) error {
	// Without its hash a half-rewritten service never matches, so the next
	// WriteService redoes it even when the wanted hash is the old one again.
	if err := os.Remove(filepath.Join(dir, hashFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("s6: %w", err)
	}
	tmpEnv := filepath.Join(dir, ".env-new")
	if err := os.RemoveAll(tmpEnv); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := writeEnv(tmpEnv, env); err != nil {
		return err
	}
	envDir := filepath.Join(dir, "env")
	// A directory cannot be renamed over a non-empty one: swap the two, then drop the old.
	err := unix.Renameat2(unix.AT_FDCWD, tmpEnv, unix.AT_FDCWD, envDir, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.ENOENT) {
		err = os.Rename(tmpEnv, envDir)
	}
	if err != nil {
		return fmt.Errorf("s6: swap %s: %w", envDir, err)
	}
	if err := os.RemoveAll(tmpEnv); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	tmpRun := filepath.Join(dir, ".run-new")
	_ = os.Remove(tmpRun)
	if err := os.Symlink(filepath.Join(TemplateDir, kind), tmpRun); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := os.Rename(tmpRun, filepath.Join(dir, "run")); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	tmpHash := filepath.Join(dir, ".hash-new")
	if err := os.WriteFile(tmpHash, []byte(hash), 0o600); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := os.Rename(tmpHash, filepath.Join(dir, hashFile)); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	return nil
}

func writeEnv(dir string, env map[string]string) error {
	if err := os.Mkdir(dir, 0o750); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	for k, v := range env {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v+"\n"), 0o600); err != nil {
			return fmt.Errorf("s6: %w", err)
		}
	}
	return nil
}

// RemoveService stops scanDir/name and deletes it: it watches the
// supervisor's supervise/lock for IN_CLOSE_WRITE, renames the directory to
// .trash-<name>-<suffix>, sends "an" to s6-svscan, and deletes the directory
// once the lock closes (s6-supervise holds it open for its whole life). It
// waits on that event alone, or until ctx ends; a trash directory left then
// is ignored by s6-svscan and cleared by the next prepare.
func RemoveService(ctx context.Context, scanDir, name string) error {
	dir := filepath.Join(scanDir, name)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	in, err := newInotify()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	defer context.AfterFunc(ctx, func() { _ = in.Close() })()

	supervised := true
	if _, err := unix.InotifyAddWatch(in.fd, filepath.Join(dir, "supervise", "lock"), unix.IN_CLOSE_WRITE); errors.Is(err, unix.ENOENT) {
		supervised = false
	} else if err != nil {
		return fmt.Errorf("s6: watch %s lock: %w", name, err)
	}
	// The watch is set before the probe, so a supervisor that exits in
	// between still raises the event. An ENXIO here means it died earlier
	// and no event will come.
	if supervised {
		if err := Control(dir, ""); errors.Is(err, ErrNoSupervisor) || errors.Is(err, fs.ErrNotExist) {
			supervised = false
		}
	}

	// MkdirTemp gives a name no earlier agent run used; rename(2) replaces
	// the empty directory (os.Rename refuses an existing directory).
	trash, err := os.MkdirTemp(scanDir, ".trash-"+name+"-")
	if err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	if err := unix.Rename(dir, trash); err != nil {
		_ = os.Remove(trash)
		return fmt.Errorf("s6: rename %s: %w", dir, err)
	}
	if err := Scan(scanDir, "an"); err != nil && supervised {
		return err
	}
	if supervised {
		if err := in.wait(func(unix.InotifyEvent, string) bool { return true }); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
	if err := os.RemoveAll(trash); err != nil {
		return fmt.Errorf("s6: %w", err)
	}
	return nil
}

// Watch calls changed when a service named by names() starts or stops
// (s6-supervise renames supervise/status), gets its supervise/ directory, or
// is added to or removed from scanDir, and once as soon as its first watches
// are in place (a change before that raised no event). It re-reads names()
// and re-adds its watches on every event, before calling changed; names and
// changed run on Watch's goroutine. A name whose directory does not exist yet
// is skipped. It returns nil when ctx ends, or an error at once when a watch
// cannot be added (before the first changed call); the caller runs it again
// on its next event.
func Watch(ctx context.Context, scanDir string, names func() []string, changed func()) error {
	in, err := newInotify()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	defer context.AfterFunc(ctx, func() { _ = in.Close() })()

	scanWD, err := unix.InotifyAddWatch(in.fd, scanDir,
		unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVED_TO|unix.IN_MOVED_FROM|unix.IN_ONLYDIR)
	if err != nil {
		return fmt.Errorf("s6: watch %s: %w", scanDir, err)
	}
	add := func() error {
		for _, n := range names() {
			dir := filepath.Join(scanDir, n)
			// The service directory first, for supervise/ appearing, then
			// supervise/, for status: in this order a supervise/ created
			// between the two adds is either watched or raises an event.
			for _, w := range []struct {
				path string
				mask uint32
			}{
				{dir, unix.IN_CREATE | unix.IN_MOVED_TO},
				{filepath.Join(dir, "supervise"), unix.IN_MOVED_TO},
			} {
				_, err := unix.InotifyAddWatch(in.fd, w.path, w.mask|unix.IN_ONLYDIR)
				if err != nil && !errors.Is(err, unix.ENOENT) {
					return fmt.Errorf("s6: watch %s: %w", w.path, err)
				}
			}
		}
		return nil
	}
	if err := add(); err != nil {
		return err
	}
	changed()
	for {
		hit := false
		err := in.wait(func(ev unix.InotifyEvent, name string) bool {
			switch {
			case ev.Mask&unix.IN_Q_OVERFLOW != 0:
				hit = true
			case int(ev.Wd) == scanWD:
				// .new-, .trash- and .s6-svscan are not services.
				hit = hit || (name != "" && !strings.HasPrefix(name, "."))
			default:
				hit = hit || name == "supervise" || name == "status"
			}
			return false
		})
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if !hit {
			continue
		}
		if err := add(); err != nil {
			return err
		}
		changed()
	}
}

type inotify struct {
	*os.File
	fd int
}

func newInotify() (inotify, error) {
	// IN_NONBLOCK makes the os.File pollable, so Close unblocks a Read.
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return inotify{}, fmt.Errorf("s6: inotify: %w", err)
	}
	return inotify{os.NewFile(uintptr(fd), "inotify"), fd}, nil
}

// wait reads one batch of events and passes each to f; it returns after the
// batch, or earlier when f returns true.
func (in inotify) wait(f func(ev unix.InotifyEvent, name string) bool) error {
	buf := make([]byte, 64<<10)
	n, err := in.Read(buf)
	if err != nil {
		return fmt.Errorf("s6: inotify read: %w", err)
	}
	for off := 0; off+unix.SizeofInotifyEvent <= n; {
		ev := unix.InotifyEvent{
			Wd:   int32(binary.NativeEndian.Uint32(buf[off:])), //nolint:gosec // the kernel's int32 bits
			Mask: binary.NativeEndian.Uint32(buf[off+4:]),
			Len:  binary.NativeEndian.Uint32(buf[off+12:]),
		}
		end := off + unix.SizeofInotifyEvent + int(ev.Len)
		name := strings.TrimRight(string(buf[off+unix.SizeofInotifyEvent:end]), "\x00")
		if f(ev, name) {
			return nil
		}
		off = end
	}
	return nil
}
