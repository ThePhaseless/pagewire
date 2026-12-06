//go:build !linux

package usb

import (
	"context"
	"errors"
)

// WatchNodes needs Linux inotify; elsewhere it returns errors.ErrUnsupported.
func WatchNodes(ctx context.Context, paths []string, changed func(path string)) error {
	return errors.ErrUnsupported
}

// WatchAttrib needs Linux inotify; elsewhere it returns errors.ErrUnsupported.
func WatchAttrib(ctx context.Context, paths []string, changed func(path string)) error {
	return errors.ErrUnsupported
}

// Holders needs Linux /proc; elsewhere it returns errors.ErrUnsupported.
func Holders(procRoot, path string, skip func(pid int) bool) ([]int, error) {
	return nil, errors.ErrUnsupported
}
