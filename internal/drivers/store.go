package drivers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

const (
	defaultMaxLayer = 512 << 20
	defaultStall    = 2 * time.Minute
	genFile         = ".pagewire-gen.json"

	mediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// FamilyError is one family's failure; Ensure joins one per failed family.
type FamilyError struct {
	Family string
	Err    error
}

func (e *FamilyError) Error() string { return "driver " + e.Family + ": " + e.Err.Error() }
func (e *FamilyError) Unwrap() error { return e.Err }

// Store installs driver bundles under Root: the OCI layout cache in oci/, the
// generations in gen-<n>/ and the link current -> gen-<n>. Ensure is not
// safe for concurrent use.
type Store struct {
	Root     string // <data>/drivers
	Lock     Lock
	Registry string           // "" = Lock.Registry
	Client   *http.Client     // nil = http.DefaultClient; never a retrying client (the caller retries)
	Platform ocispec.Platform // zero = linux/GOARCH
	MaxLayer int64            // 0 = 512 MiB
	Stall    time.Duration    // 0 = 2 min; a fetch that reads nothing this long fails
}

// image is one family's verified bundle, its layers in the cache.
type image struct {
	family string
	digest string
	layers []ocispec.Descriptor
}

// Current returns family -> digest of the installed generation.
func (s *Store) Current() map[string]string {
	b, err := os.ReadFile(filepath.Join(s.Root, "current", genFile))
	if err != nil {
		return nil
	}
	var m map[string]string
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// Ensure makes current hold exactly families at their pinned digests and
// returns the families added or changed. A failed family is a *FamilyError in
// the joined error; the others still install. It never retries.
func (s *Store) Ensure(ctx context.Context, families []string, progress func(family string, done, total int64)) ([]string, error) {
	if progress == nil {
		progress = func(string, int64, int64) {}
	}
	old := s.Current()
	var errs []error
	var pins []Pin
	var names []string
	want := map[string]string{}
	for _, f := range order(families, old) {
		p, err := s.Lock.pin(f)
		if err != nil {
			errs = append(errs, &FamilyError{Family: f, Err: err})
			continue
		}
		pins, names, want[f] = append(pins, p), append(names, f), p.Digest
	}
	// Unchanged: touch neither the cache nor the registry, so a pass never
	// rebuilds the running generation from a damaged cache.
	if maps.Equal(want, old) {
		return nil, errors.Join(errs...)
	}
	var images []image
	for i, f := range names {
		img, err := s.fetch(ctx, f, pins[i], progress)
		if err != nil {
			errs = append(errs, &FamilyError{Family: f, Err: err})
			continue
		}
		images = append(images, img)
	}
	var changed []string
	for {
		got := map[string]string{}
		for _, img := range images {
			got[img.family] = img.digest
		}
		if maps.Equal(got, old) {
			break
		}
		failed, err := s.install(ctx, images, got)
		if failed == "" && err != nil {
			return nil, errors.Join(append(errs, err)...)
		}
		if failed == "" {
			for f, d := range got {
				if old[f] != d {
					changed = append(changed, f)
				}
			}
			slices.Sort(changed)
			break
		}
		errs = append(errs, &FamilyError{Family: failed, Err: err})
		images = slices.DeleteFunc(images, func(img image) bool { return img.family == failed })
	}
	if len(errs) == 0 {
		if err := s.prune(); err != nil {
			return changed, err
		}
	}
	return changed, errors.Join(errs...)
}

// order dedupes families: the installed ones first, then the new ones, each
// sorted, so a conflict fails the family being added.
func order(families []string, old map[string]string) []string {
	var have, add []string
	for _, f := range families {
		if _, ok := old[f]; ok {
			have = append(have, f)
		} else {
			add = append(add, f)
		}
	}
	slices.Sort(have)
	slices.Sort(add)
	return append(slices.Compact(have), slices.Compact(add)...)
}

func (s *Store) fetch(ctx context.Context, family string, pin Pin, progress func(string, int64, int64)) (image, error) {
	repo, err := s.repository(pin.Image)
	if err != nil {
		return image{}, err
	}
	root := digest.Digest(pin.Digest)
	m, err := s.meta(ctx, repo, ocispec.Descriptor{Digest: root})
	if err != nil {
		return image{}, err
	}
	want := s.platform()
	if isIndex(m) {
		i := slices.IndexFunc(m.Manifests, func(d ocispec.Descriptor) bool { return matches(d.Platform, want) })
		if i < 0 {
			return image{}, fmt.Errorf("image index %s has no %s manifest", root, platformString(want))
		}
		if m, err = s.meta(ctx, repo, m.Manifests[i]); err != nil {
			return image{}, err
		}
		if isIndex(m) {
			return image{}, fmt.Errorf("image index %s nests another index", root)
		}
	}
	if m.MediaType != "" && m.MediaType != ocispec.MediaTypeImageManifest && m.MediaType != mediaTypeDockerManifest {
		return image{}, fmt.Errorf("image %s has media type %s", root, m.MediaType)
	}
	cfg, err := s.blob(ctx, repo, m.Config, nil)
	if err != nil {
		return image{}, fmt.Errorf("config: %w", err)
	}
	var c ocispec.Image
	if b, err := os.ReadFile(cfg); err != nil { //nolint:gosec // cfg is a verified blob in the cache
		return image{}, err
	} else if err := json.Unmarshal(b, &c); err != nil {
		return image{}, fmt.Errorf("config: %w", err)
	}
	if !matches(&c.Platform, want) {
		return image{}, fmt.Errorf("image %s is %s, want %s", root, platformString(c.Platform), platformString(want))
	}
	var total, done int64
	for _, l := range m.Layers {
		if !layerAllowed(l.MediaType) {
			return image{}, fmt.Errorf("layer %s has media type %s; only gzip tar layers are supported", l.Digest, l.MediaType)
		}
		total += l.Size
	}
	for _, l := range m.Layers {
		if _, err := s.blob(ctx, repo, l, func(n int64) {
			done += n
			progress(family, done, total)
		}); err != nil {
			return image{}, err
		}
	}
	progress(family, total, total)
	return image{family: family, digest: pin.Digest, layers: m.Layers}, nil
}

func (s *Store) repository(name string) (*remote.Repository, error) {
	reg := s.Registry
	if reg == "" {
		reg = s.Lock.Registry
	}
	repo, err := remote.NewRepository(strings.TrimSuffix(reg, "/") + "/" + name)
	if err != nil {
		return nil, err
	}
	// Set explicitly: a nil Client would fall back to oras's retrying auth.DefaultClient.
	repo.Client = &auth.Client{Client: s.Client, Cache: auth.NewCache()}
	repo.PlainHTTP = loopback(repo.Reference.Registry)
	return repo, nil
}

func loopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func (s *Store) platform() ocispec.Platform {
	if s.Platform.OS == "" {
		return ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH}
	}
	return s.Platform
}

func matches(p *ocispec.Platform, want ocispec.Platform) bool {
	return p != nil && p.OS == want.OS && p.Architecture == want.Architecture &&
		(want.Variant == "" || p.Variant == "" || p.Variant == want.Variant)
}

func platformString(p ocispec.Platform) string {
	s := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}

// manifest holds the fields of an image index or image manifest.
type manifest struct {
	MediaType string               `json:"mediaType"`
	Manifests []ocispec.Descriptor `json:"manifests"`
	Config    ocispec.Descriptor   `json:"config"`
	Layers    []ocispec.Descriptor `json:"layers"`
}

func isIndex(m manifest) bool {
	switch m.MediaType {
	case ocispec.MediaTypeImageIndex, mediaTypeDockerManifestList:
		return true
	case "":
		return m.Manifests != nil
	}
	return false
}

// meta reads an index or manifest blob, from the cache or the registry.
func (s *Store) meta(ctx context.Context, repo *remote.Repository, d ocispec.Descriptor) (manifest, error) {
	p, err := s.blob(ctx, repo, d, nil)
	if err != nil {
		return manifest{}, err
	}
	b, err := os.ReadFile(p) //nolint:gosec // p is a verified blob in the cache
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return manifest{}, fmt.Errorf("manifest %s: %w", d.Digest, err)
	}
	return m, nil
}

func (s *Store) blobDir() string { return filepath.Join(s.Root, "oci", "blobs", "sha256") }

func (s *Store) blobPath(d digest.Digest) string { return filepath.Join(s.blobDir(), d.Encoded()) }

// blob returns the cache path of d, fetching it when the cache lacks a copy
// whose sha256 matches. A descriptor without size and media type is fetched
// as a manifest by digest. read reports the bytes read.
func (s *Store) blob(ctx context.Context, repo *remote.Repository, d ocispec.Descriptor, read func(int64)) (string, error) {
	if read == nil {
		read = func(int64) {}
	}
	if err := checkDigest(d.Digest); err != nil {
		return "", err
	}
	p := s.blobPath(d.Digest)
	if n, ok := cached(p, d.Digest); ok {
		read(n)
		return p, nil
	}
	maxSize := s.MaxLayer
	if maxSize <= 0 {
		maxSize = defaultMaxLayer
	}
	if d.Size > maxSize {
		return "", fmt.Errorf("blob %s is %d bytes, more than %d", d.Digest, d.Size, maxSize)
	}
	// A whole-request timeout would cut off large bundles; instead the fetch
	// fails once it reads nothing for Stall, so a dead connection cannot hang Ensure.
	stall := s.Stall
	if stall <= 0 {
		stall = defaultStall
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(stall, func() { cancel(fmt.Errorf("blob %s: no data for %s", d.Digest, stall)) })
	defer timer.Stop()
	progress := read
	read = func(n int64) {
		timer.Reset(stall)
		progress(n)
	}
	var rc io.ReadCloser
	var err error
	if d.MediaType == "" && d.Size == 0 {
		var got ocispec.Descriptor
		got, rc, err = repo.FetchReference(ctx, d.Digest.String())
		d.Size = got.Size
	} else {
		rc, err = repo.Fetch(ctx, d)
	}
	if err != nil && ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	if err := s.layout(); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(s.blobDir(), ".tmp-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h, readFunc(read)), io.LimitReader(rc, maxSize+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return "", context.Cause(ctx)
	case err != nil:
		return "", err
	case n > maxSize:
		return "", fmt.Errorf("blob %s is more than %d bytes", d.Digest, maxSize)
	case d.Size > 0 && n != d.Size:
		return "", fmt.Errorf("blob %s is %d bytes, want %d", d.Digest, n, d.Size)
	case hex.EncodeToString(h.Sum(nil)) != d.Digest.Encoded():
		return "", fmt.Errorf("blob %s: content does not match its digest", d.Digest)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { //nolint:gosec // blobs are public image content
		return "", err
	}
	return p, os.Rename(tmp.Name(), p)
}

type readFunc func(int64)

func (f readFunc) Write(p []byte) (int, error) {
	f(int64(len(p)))
	return len(p), nil
}

// cached reports whether p holds content matching d, and its size.
func cached(p string, d digest.Digest) (int64, bool) {
	f, err := os.Open(p) //nolint:gosec // p is built from a validated digest
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, err == nil && hex.EncodeToString(h.Sum(nil)) == d.Encoded()
}

// layout creates the OCI layout skeleton the cache lives in.
func (s *Store) layout() error {
	if err := os.MkdirAll(s.blobDir(), 0o755); err != nil { //nolint:gosec // public image content
		return err
	}
	marker := filepath.Join(s.Root, "oci", ocispec.ImageLayoutFile)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	return os.WriteFile(marker, []byte(`{"imageLayoutVersion":"`+ocispec.ImageLayoutVersion+`"}`), 0o644) //nolint:gosec // public
}

// install unpacks images into a new generation and switches current to it.
// An unpack failure names the family and removes the generation; a failed
// switch keeps the old one.
func (s *Store) install(ctx context.Context, images []image, digests map[string]string) (failed string, err error) {
	if err := os.MkdirAll(s.Root, 0o755); err != nil { //nolint:gosec // the farm links point in here for every service
		return "", err
	}
	gens, err := filepath.Glob(filepath.Join(s.Root, "gen-*"))
	if err != nil {
		return "", err
	}
	n := 0
	for _, g := range gens {
		if i, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(g), "gen-")); err == nil && i > n {
			n = i
		}
	}
	name := "gen-" + strconv.Itoa(n+1)
	dir := filepath.Join(s.Root, name)
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // see above
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	u := newUnpacker(root)
	for _, img := range images {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		paths := make([]string, len(img.layers))
		for i, l := range img.layers {
			paths[i] = s.blobPath(l.Digest)
		}
		if err := u.unpack(img.family, paths); err != nil {
			return img.family, err
		}
	}
	b, err := json.Marshal(digests)
	if err != nil {
		return "", err
	}
	if err := root.WriteFile(genFile, b, 0o644); err != nil {
		return "", err
	}
	next := filepath.Join(s.Root, "current.new")
	if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.Symlink(name, next); err != nil {
		return "", err
	}
	if err := os.Rename(next, filepath.Join(s.Root, "current")); err != nil {
		return "", err
	}
	ok = true
	for _, g := range gens {
		_ = os.RemoveAll(g) // shortcut: a leftover is removed at the next switch
	}
	return "", nil
}

// prune removes the cached blobs not reachable from the installed families'
// digests and records those roots in the layout's index.json.
func (s *Store) prune() error {
	keep := map[string]bool{}
	var roots []ocispec.Descriptor
	var walk func(d digest.Digest) string
	walk = func(d digest.Digest) string {
		if checkDigest(d) != nil {
			return ""
		}
		keep[d.Encoded()] = true
		b, err := os.ReadFile(s.blobPath(d))
		if err != nil {
			return ""
		}
		var m manifest
		if json.Unmarshal(b, &m) != nil {
			return ""
		}
		for _, c := range m.Manifests {
			walk(c.Digest)
		}
		for _, l := range append(m.Layers, m.Config) {
			if checkDigest(l.Digest) == nil {
				keep[l.Digest.Encoded()] = true
			}
		}
		return m.MediaType
	}
	cur := s.Current()
	for _, f := range slices.Sorted(maps.Keys(cur)) {
		d := digest.Digest(cur[f])
		mt := walk(d)
		fi, err := os.Stat(s.blobPath(d))
		if err != nil {
			continue
		}
		roots = append(roots, ocispec.Descriptor{
			MediaType: mt, Digest: d, Size: fi.Size(),
			Annotations: map[string]string{ocispec.AnnotationRefName: f},
		})
	}
	entries, err := os.ReadDir(s.blobDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(s.blobDir(), e.Name())); err != nil {
				return err
			}
		}
	}
	if err := s.layout(); err != nil {
		return err
	}
	idx := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: roots}
	idx.SchemaVersion = 2
	b, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.Root, "oci", ".index.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil { //nolint:gosec // public
		return err
	}
	return os.Rename(tmp, filepath.Join(s.Root, "oci", ocispec.ImageIndexFile))
}
