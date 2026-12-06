// Package drivers installs the driver bundles a device needs. Each family's
// bundle is an OCI image pinned by digest in the image's lock file; Store pulls
// it into an OCI layout cache, verifies every blob, unpacks the layers into a
// fresh generation directory and switches the current link to it.
package drivers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/opencontainers/go-digest"
)

// ErrUnpinned is returned for a family whose lock entry has no digest: PR and
// renovate builds pin no driver image.
var ErrUnpinned = errors.New("this build pins no driver image")

// Lock is the driver lock written into the device image at build time.
type Lock struct {
	Registry string         `json:"registry"`
	Drivers  map[string]Pin `json:"drivers"`
}

// Pin names one family's bundle: the repository under Lock.Registry and the
// digest of its image index or image manifest.
type Pin struct {
	Image  string `json:"image"`
	Digest string `json:"digest"`
}

// ReadLock reads the lock file at path. Empty digests are allowed; a pull of
// such a family fails with ErrUnpinned.
func ReadLock(path string) (Lock, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path is the operator's lock file
	if err != nil {
		return Lock{}, err
	}
	var l Lock
	if err := json.Unmarshal(b, &l); err != nil {
		return Lock{}, fmt.Errorf("driver lock %s: %w", path, err)
	}
	return l, nil
}

// pin returns the family's pin with a validated sha256 digest.
func (l Lock) pin(family string) (Pin, error) {
	p, ok := l.Drivers[family]
	if !ok || p.Image == "" {
		return Pin{}, fmt.Errorf("the driver lock has no image for %s", family)
	}
	if p.Digest == "" {
		return Pin{}, fmt.Errorf("%w for %s; use a release image or set PAGEWIRE_DRIVER_LOCK", ErrUnpinned, family)
	}
	if err := checkDigest(digest.Digest(p.Digest)); err != nil {
		return Pin{}, fmt.Errorf("driver lock entry %s: %w", family, err)
	}
	return p, nil
}

// checkDigest accepts only a well-formed sha256 digest, so it is safe as a
// cache path component.
func checkDigest(d digest.Digest) error {
	if err := d.Validate(); err != nil { // before Algorithm, which panics on a malformed digest
		return fmt.Errorf("digest %q: %w", d, err)
	}
	if d.Algorithm() != digest.SHA256 {
		return fmt.Errorf("digest %q is not sha256", d)
	}
	return nil
}
