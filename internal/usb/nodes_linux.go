package usb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

const nodeEvents = unix.IN_OPEN | unix.IN_CLOSE_WRITE | unix.IN_CLOSE_NOWRITE

// WatchNodes adds an inotify watch for IN_OPEN, IN_CLOSE_WRITE and
// IN_CLOSE_NOWRITE on each of paths and returns once every watch is in place,
// so no event after the caller's next read is lost. Until ctx ends it then
// calls changed, from its own goroutine, with the path after each such event,
// and with "" on IN_Q_OVERFLOW (re-read everything). It returns an error, with
// nothing left running, when inotify or a watch cannot be set up.
// nodes_other.go returns errors.ErrUnsupported.
func WatchNodes(ctx context.Context, paths []string, changed func(path string)) error {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("inotify: %w", err)
	}
	wds := map[int32]string{}
	for _, p := range paths {
		wd, err := unix.InotifyAddWatch(fd, p, nodeEvents)
		if err != nil {
			_ = unix.Close(fd)
			return fmt.Errorf("inotify watch %s: %w", p, err)
		}
		wds[int32(wd)] = p //nolint:gosec // inotify watch descriptors are small ints
	}
	f := os.NewFile(uintptr(fd), "inotify")
	// Closing the file unblocks Read when ctx ends.
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	go func() {
		defer func() {
			stop()
			_ = f.Close()
		}()
		buf := make([]byte, 16<<10)
		for {
			n, err := f.Read(buf)
			if err != nil || ctx.Err() != nil {
				return
			}
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off])) //nolint:gosec // the kernel writes whole events
				off += unix.SizeofInotifyEvent + int(ev.Len)
				switch {
				case ev.Mask&unix.IN_Q_OVERFLOW != 0:
					changed("")
				case ev.Mask&nodeEvents != 0:
					if p, ok := wds[ev.Wd]; ok {
						changed(p)
					}
				}
			}
		}
	}()
	return nil
}

// Holders returns the pids under procRoot ("/proc") with an open fd whose
// link target equals path, ascending, leaving out those skip reports. Pids
// that vanish or deny access during the scan are skipped.
func Holders(procRoot, path string, skip func(pid int) bool) ([]int, error) {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	pids := []int{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || skip != nil && skip(pid) {
			continue
		}
		dir := filepath.Join(procRoot, e.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			if target, err := os.Readlink(filepath.Join(dir, fd.Name())); err == nil && target == path {
				pids = append(pids, pid)
				break
			}
		}
	}
	slices.Sort(pids)
	return pids, nil
}
