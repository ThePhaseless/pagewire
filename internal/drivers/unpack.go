package drivers

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const mediaTypeDockerLayerGzip = "application/vnd.docker.image.rootfs.diff.tar.gzip"

// maxUnpack caps the bytes one family writes into a generation; a var so
// tests can lower it.
var maxUnpack int64 = 4 << 30

func layerAllowed(mediaType string) bool {
	return mediaType == ocispec.MediaTypeImageLayerGzip || mediaType == mediaTypeDockerLayerGzip
}

type kind byte

const (
	kindDir kind = iota + 1
	kindFile
	kindSymlink
)

// owner records which family wrote a path and what it holds: the content
// sha256 of a file, the target of a symlink.
type owner struct {
	family string
	kind   kind
	sum    string
}

// unpacker extracts the layers of several families into one generation
// directory, refusing a path two families fill differently.
type unpacker struct {
	root   *os.Root
	owners map[string]owner
}

func newUnpacker(root *os.Root) *unpacker {
	return &unpacker{root: root, owners: map[string]owner{}}
}

// unpack extracts the gzip tar layers at the given paths, in order, as family.
func (u *unpacker) unpack(family string, layers []string) error {
	budget := &limitedReader{left: maxUnpack}
	for _, p := range layers {
		if err := u.layer(family, p, budget); err != nil {
			return err
		}
	}
	return nil
}

func (u *unpacker) layer(family, p string, budget *limitedReader) error {
	f, err := os.Open(p) //nolint:gosec // p is a verified blob in the cache
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("layer %s: %w", path.Base(p), err)
	}
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("layer %s: %w", path.Base(p), err)
		}
		name, err := entryName(hdr.Name)
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		budget.r = tr
		if err := u.entry(family, name, hdr, budget); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
}

// entryName cleans a tar name and refuses one that climbs out or is a
// whiteout (bundles are additive deltas; nothing may delete a base file).
func entryName(raw string) (string, error) {
	name := strings.TrimPrefix(raw, "/")
	for elem := range strings.SplitSeq(name, "/") {
		if elem == ".." {
			return "", fmt.Errorf("%s: path leaves the bundle", raw)
		}
		if strings.HasPrefix(elem, ".wh.") {
			return "", fmt.Errorf("%s: whiteout entries are not allowed", raw)
		}
	}
	return path.Clean(name), nil
}

func (u *unpacker) entry(family, name string, hdr *tar.Header, r io.Reader) error {
	prev, owned := u.owners[name]
	other := owned && prev.family != family
	switch hdr.Typeflag {
	case tar.TypeDir:
		if other && prev.kind == kindDir {
			return nil
		}
		if other {
			return conflict(prev)
		}
		if owned && prev.kind != kindDir {
			if err := u.root.Remove(name); err != nil {
				return err
			}
		}
		if err := u.root.MkdirAll(name, 0o755); err != nil {
			return err
		}
		u.owners[name] = owner{family: family, kind: kindDir}
		return u.root.Chmod(name, 0o755)
	case tar.TypeReg:
		if other {
			sum, err := hashOf(r)
			if err != nil {
				return err
			}
			if prev.kind != kindFile || prev.sum != sum {
				return conflict(prev)
			}
			return nil
		}
		if err := u.prepare(name, owned); err != nil {
			return err
		}
		f, err := u.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(io.MultiWriter(f, h), r)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		u.owners[name] = owner{family: family, kind: kindFile, sum: hex.EncodeToString(h.Sum(nil))}
		return u.root.Chmod(name, fileMode(hdr.Mode))
	case tar.TypeSymlink:
		if other {
			if prev.kind != kindSymlink || prev.sum != hdr.Linkname {
				return conflict(prev)
			}
			return nil
		}
		if err := u.prepare(name, owned); err != nil {
			return err
		}
		u.owners[name] = owner{family: family, kind: kindSymlink, sum: hdr.Linkname}
		return u.root.Symlink(hdr.Linkname, name)
	case tar.TypeLink:
		target, err := entryName(hdr.Linkname)
		if err != nil {
			return err
		}
		t, ok := u.owners[target]
		if !ok || t.kind != kindFile {
			return fmt.Errorf("hard link to %s, which is not a file of the bundle", target)
		}
		if other {
			if prev.kind != kindFile || prev.sum != t.sum {
				return conflict(prev)
			}
			return nil
		}
		if err := u.prepare(name, owned); err != nil {
			return err
		}
		u.owners[name] = owner{family: family, kind: kindFile, sum: t.sum}
		return u.root.Link(target, name)
	default:
		return fmt.Errorf("entry type %q is not allowed", hdr.Typeflag)
	}
}

// prepare makes room for a non-directory entry: it removes what an earlier
// layer of the same family left there and creates the parent directories.
func (u *unpacker) prepare(name string, owned bool) error {
	if owned {
		if err := u.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if dir := path.Dir(name); dir != "." {
		return u.root.MkdirAll(dir, 0o755)
	}
	return nil
}

func conflict(prev owner) error {
	return fmt.Errorf("also installed by %s with different content", prev.family)
}

func hashOf(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fileMode keeps the owner bits, gives group and others read and execute
// where the owner has them, and drops write, setuid, setgid and sticky.
func fileMode(m int64) os.FileMode {
	owner := os.FileMode(m & 0o700) //nolint:gosec // masked to the owner bits
	out := owner
	if owner&0o400 != 0 {
		out |= 0o044
	}
	if owner&0o100 != 0 {
		out |= 0o011
	}
	return out
}

// limitedReader reads from the current tar entry and fails once a family has
// written more than its budget.
type limitedReader struct {
	r    io.Reader
	left int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.left -= int64(n)
	if l.left < 0 {
		return n, fmt.Errorf("the bundle unpacks to more than %d bytes", maxUnpack)
	}
	return n, err
}
