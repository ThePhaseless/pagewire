package drivers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// registry is a minimal OCI distribution server: GET and HEAD of manifests
// and blobs by digest, with a request log.
type registry struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	content map[digest.Digest]blobEntry
	served  map[digest.Digest][]byte // overrides the bytes served for a digest
	fail    map[digest.Digest]int    // status to answer for a digest
	log     []string
}

type blobEntry struct {
	mediaType string
	data      []byte
}

func newRegistry(t *testing.T) *registry {
	r := &registry{t: t, content: map[digest.Digest]blobEntry{}, served: map[digest.Digest][]byte{}, fail: map[digest.Digest]int{}}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *registry) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, req.Method+" "+req.URL.Path)
	if req.URL.Path == "/v2/" {
		return
	}
	i := strings.LastIndex(req.URL.Path, "/")
	d := digest.Digest(req.URL.Path[i+1:])
	if code := r.fail[d]; code != 0 {
		w.WriteHeader(code)
		return
	}
	e, ok := r.content[d]
	if !ok {
		http.NotFound(w, req)
		return
	}
	data := e.data
	if b, ok := r.served[d]; ok {
		data = b
	}
	if strings.Contains(req.URL.Path, "/manifests/") {
		w.Header().Set("Content-Type", e.mediaType)
		w.Header().Set("Docker-Content-Digest", d.String())
	}
	if req.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		return
	}
	_, _ = w.Write(data)
}

func (r *registry) put(mediaType string, data []byte) ocispec.Descriptor {
	d := digest.FromBytes(data)
	r.mu.Lock()
	r.content[d] = blobEntry{mediaType, data}
	r.mu.Unlock()
	return ocispec.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(data))}
}

func (r *registry) putJSON(mediaType string, v any) ocispec.Descriptor {
	b, err := json.Marshal(v)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.put(mediaType, b)
}

func (r *registry) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.log)
}

// image pushes a single-layer image for arch and returns its manifest
// descriptor and its index descriptor.
func (r *registry) image(arch string, entries ...entry) (manifest, index ocispec.Descriptor) {
	cfg := r.putJSON(ocispec.MediaTypeImageConfig, ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: arch}})
	layer := r.put(ocispec.MediaTypeImageLayerGzip, gzipTar(r.t, entries...))
	m := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: cfg, Layers: []ocispec.Descriptor{layer}}
	m.SchemaVersion = 2
	md := r.putJSON(ocispec.MediaTypeImageManifest, m)
	md.Platform = &ocispec.Platform{OS: "linux", Architecture: arch}
	other := md
	other.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	idx := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{other, md}}
	idx.SchemaVersion = 2
	return md, r.putJSON(ocispec.MediaTypeImageIndex, idx)
}

func (r *registry) store(t *testing.T, pins map[string]string) *Store {
	lock := Lock{Registry: strings.TrimPrefix(r.srv.URL, "http://") + "/thephaseless", Drivers: map[string]Pin{}}
	for f, d := range pins {
		lock.Drivers[f] = Pin{Image: "pagewire-driver-" + f, Digest: d}
	}
	return &Store{Root: filepath.Join(t.TempDir(), "drivers"), Lock: lock, Client: r.srv.Client()}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gens(t *testing.T, s *Store) []string {
	t.Helper()
	g, err := filepath.Glob(filepath.Join(s.Root, "gen-*"))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func familyErr(t *testing.T, err error, family string) *FamilyError {
	t.Helper()
	var fe *FamilyError
	if !errors.As(err, &fe) || fe.Family != family {
		t.Fatalf("err = %v, want a FamilyError for %s", err, family)
	}
	return fe
}

func TestEnsureIndexAndIdempotent(t *testing.T) {
	r := newRegistry(t)
	_, idx := r.image(runtime.GOARCH, entry{Name: "usr/bin/ps-printer-app", Mode: 0o755, Body: "ps"})
	s := r.store(t, map[string]string{"ps": idx.Digest.String()})
	var last [2]int64
	changed, err := s.Ensure(ctx(t), []string{"ps"}, func(f string, done, total int64) { last = [2]int64{done, total} })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(changed, []string{"ps"}) {
		t.Errorf("changed = %v", changed)
	}
	if last[0] != last[1] || last[1] == 0 {
		t.Errorf("progress = %v", last)
	}
	if got := readFile(t, filepath.Join(s.Root, "current/usr/bin/ps-printer-app")); got != "ps" {
		t.Errorf("content = %q", got)
	}
	if l, _ := os.Readlink(filepath.Join(s.Root, "current")); l != "gen-1" {
		t.Errorf("current -> %q, want relative gen-1", l)
	}
	if cur := s.Current(); cur["ps"] != idx.Digest.String() || len(cur) != 1 {
		t.Errorf("Current = %v", cur)
	}
	n := len(r.requests())
	changed, err = s.Ensure(ctx(t), []string{"ps"}, nil)
	if err != nil || changed != nil {
		t.Fatalf("second Ensure = %v, %v", changed, err)
	}
	if len(r.requests()) != n {
		t.Errorf("second Ensure made requests: %v", r.requests()[n:])
	}
	if g := gens(t, s); len(g) != 1 || filepath.Base(g[0]) != "gen-1" {
		t.Errorf("gens = %v", g)
	}
}

func TestEnsureBareManifest(t *testing.T) {
	r := newRegistry(t)
	md, _ := r.image(runtime.GOARCH, entry{Name: "usr/bin/x", Body: "bare"})
	s := r.store(t, map[string]string{"ps": md.Digest.String()})
	if _, err := s.Ensure(ctx(t), []string{"ps"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(s.Root, "current/usr/bin/x")); got != "bare" {
		t.Errorf("content = %q", got)
	}
}

func TestEnsureBareManifestWrongArch(t *testing.T) {
	r := newRegistry(t)
	md, _ := r.image("s390x", entry{Name: "x", Body: "x"})
	s := r.store(t, map[string]string{"ps": md.Digest.String()})
	s.Platform = ocispec.Platform{OS: "linux", Architecture: "arm64"}
	_, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	fe := familyErr(t, err, "ps")
	if want := "is linux/s390x, want linux/arm64"; !strings.Contains(fe.Error(), want) {
		t.Errorf("err = %v, want %q", fe, want)
	}
	if s.Current() != nil {
		t.Error("a refused image was installed")
	}
}

func TestEnsureIndexWithoutPlatform(t *testing.T) {
	r := newRegistry(t)
	_, idx := r.image("s390x", entry{Name: "x", Body: "x"})
	s := r.store(t, map[string]string{"ps": idx.Digest.String()})
	s.Platform = ocispec.Platform{OS: "linux", Architecture: "arm64"}
	_, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	if fe := familyErr(t, err, "ps"); !strings.Contains(fe.Error(), "no linux/arm64 manifest") {
		t.Errorf("err = %v", fe)
	}
}

func TestEnsureDigestMismatch(t *testing.T) {
	r := newRegistry(t)
	md, idx := r.image(runtime.GOARCH, entry{Name: "x", Body: "x"})
	var m ocispec.Manifest
	_ = json.Unmarshal(r.content[md.Digest].data, &m)
	r.served[m.Layers[0].Digest] = gzipTar(t, entry{Name: "x", Body: "y"})
	s := r.store(t, map[string]string{"ps": idx.Digest.String()})
	_, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	_ = familyErr(t, err, "ps")
	if s.Current() != nil {
		t.Error("tampered layer installed")
	}
	if _, err := os.Stat(s.blobPath(m.Layers[0].Digest)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tampered blob cached: %v", err)
	}
}

func TestEnsureUnpinnedAndPartial(t *testing.T) {
	r := newRegistry(t)
	_, idx := r.image(runtime.GOARCH, entry{Name: "hp", Body: "hp"})
	s := r.store(t, map[string]string{"ps": "", "hplip": idx.Digest.String()})
	changed, err := s.Ensure(ctx(t), []string{"ps", "hplip"}, nil)
	if !errors.Is(err, ErrUnpinned) {
		t.Fatalf("err = %v, want ErrUnpinned", err)
	}
	fe := familyErr(t, err, "ps")
	if !strings.Contains(fe.Error(), "for ps; use a release image or set PAGEWIRE_DRIVER_LOCK") {
		t.Errorf("err = %v", fe)
	}
	if !slices.Equal(changed, []string{"hplip"}) {
		t.Errorf("changed = %v, want hplip still installed", changed)
	}
	if cur := s.Current(); len(cur) != 1 || cur["hplip"] == "" {
		t.Errorf("Current = %v", cur)
	}
}

func TestEnsureOversize(t *testing.T) {
	r := newRegistry(t)
	_, idx := r.image(runtime.GOARCH, entry{Name: "x", Body: strings.Repeat("x", 4096)})
	s := r.store(t, map[string]string{"ps": idx.Digest.String()})
	s.MaxLayer = 64
	_, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	if fe := familyErr(t, err, "ps"); !strings.Contains(fe.Error(), "more than 64") {
		t.Errorf("err = %v", fe)
	}
}

func TestEnsureNoRetry(t *testing.T) {
	r := newRegistry(t)
	md, idx := r.image(runtime.GOARCH, entry{Name: "x", Body: "x"})
	var m ocispec.Manifest
	_ = json.Unmarshal(r.content[md.Digest].data, &m)
	layer := m.Layers[0].Digest
	r.fail[layer] = http.StatusServiceUnavailable
	s := r.store(t, map[string]string{"ps": idx.Digest.String()})
	_, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	_ = familyErr(t, err, "ps")
	n := 0
	for _, l := range r.requests() {
		if strings.HasSuffix(l, layer.String()) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("layer requested %d times, want exactly 1: %v", n, r.requests())
	}
}

func TestEnsureOfflineFromCache(t *testing.T) {
	r := newRegistry(t)
	md, _ := r.image(runtime.GOARCH, entry{Name: "x", Body: "cached"})
	s := r.store(t, map[string]string{"ps": md.Digest.String()})
	if _, err := s.Ensure(ctx(t), []string{"ps"}, nil); err != nil {
		t.Fatal(err)
	}
	r.srv.Close()
	for _, p := range append(gens(t, s), filepath.Join(s.Root, "current")) {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	changed, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	if err != nil || !slices.Equal(changed, []string{"ps"}) {
		t.Fatalf("offline Ensure = %v, %v", changed, err)
	}
	if got := readFile(t, filepath.Join(s.Root, "current/x")); got != "cached" {
		t.Errorf("content = %q", got)
	}
}

func TestEnsurePrune(t *testing.T) {
	r := newRegistry(t)
	psM, psIdx := r.image(runtime.GOARCH, entry{Name: "ps", Body: "ps"})
	_, hpIdx := r.image(runtime.GOARCH, entry{Name: "hp", Body: "hp"})
	s := r.store(t, map[string]string{"ps": psIdx.Digest.String(), "hplip": hpIdx.Digest.String()})
	if _, err := s.Ensure(ctx(t), []string{"ps", "hplip"}, nil); err != nil {
		t.Fatal(err)
	}
	changed, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	if err != nil || changed != nil {
		t.Fatalf("Ensure = %v, %v", changed, err)
	}
	if _, err := os.Lstat(filepath.Join(s.Root, "current/hp")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("hplip files still installed: %v", err)
	}
	if _, err := os.Stat(s.blobPath(hpIdx.Digest)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("hplip index not pruned: %v", err)
	}
	var m ocispec.Manifest
	_ = json.Unmarshal(r.content[psM.Digest].data, &m)
	for _, d := range []digest.Digest{psIdx.Digest, psM.Digest, m.Config.Digest, m.Layers[0].Digest} {
		if _, err := os.Stat(s.blobPath(d)); err != nil {
			t.Errorf("ps blob %s pruned: %v", d, err)
		}
	}
	entries, _ := os.ReadDir(s.blobDir())
	if len(entries) != 4 {
		t.Errorf("cache holds %d blobs, want 4", len(entries))
	}
	var idx ocispec.Index
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(s.Root, "oci/index.json"))), &idx); err != nil ||
		len(idx.Manifests) != 1 || idx.Manifests[0].Digest != psIdx.Digest {
		t.Errorf("index.json = %+v, %v", idx, err)
	}
	if g := gens(t, s); len(g) != 1 {
		t.Errorf("old generations kept: %v", g)
	}
}

func TestEnsureFailedSwitchKeepsOld(t *testing.T) {
	r := newRegistry(t)
	_, psIdx := r.image(runtime.GOARCH, entry{Name: "ps", Body: "ps"})
	_, hpIdx := r.image(runtime.GOARCH, entry{Name: "hp", Body: "hp"})
	s := r.store(t, map[string]string{"ps": psIdx.Digest.String(), "hplip": hpIdx.Digest.String()})
	if _, err := s.Ensure(ctx(t), []string{"ps"}, nil); err != nil {
		t.Fatal(err)
	}
	// A non-empty current.new cannot be replaced by the new link.
	if err := os.MkdirAll(filepath.Join(s.Root, "current.new", "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ensure(ctx(t), []string{"ps", "hplip"}, nil); err == nil {
		t.Fatal("Ensure succeeded")
	}
	if cur := s.Current(); len(cur) != 1 || cur["ps"] == "" {
		t.Errorf("Current = %v, want the old generation", cur)
	}
	if got := readFile(t, filepath.Join(s.Root, "current/ps")); got != "ps" {
		t.Errorf("old content = %q", got)
	}
	if g := gens(t, s); len(g) != 1 || filepath.Base(g[0]) != "gen-1" {
		t.Errorf("gens = %v, want only gen-1", g)
	}
}

func TestEnsureConflictFailsAddedFamily(t *testing.T) {
	r := newRegistry(t)
	// "ps" sorts after "hplip", but ps is installed first, so hplip is the later one.
	_, psIdx := r.image(runtime.GOARCH, entry{Name: "usr/share/f", Body: "ps"})
	_, hpIdx := r.image(runtime.GOARCH, entry{Name: "usr/share/f", Body: "hp"})
	s := r.store(t, map[string]string{"ps": psIdx.Digest.String(), "hplip": hpIdx.Digest.String()})
	if _, err := s.Ensure(ctx(t), []string{"ps"}, nil); err != nil {
		t.Fatal(err)
	}
	changed, err := s.Ensure(ctx(t), []string{"hplip", "ps"}, nil)
	if fe := familyErr(t, err, "hplip"); !strings.Contains(fe.Error(), "also installed by ps") {
		t.Errorf("err = %v", fe)
	}
	if changed != nil {
		t.Errorf("changed = %v", changed)
	}
	if got := readFile(t, filepath.Join(s.Root, "current/usr/share/f")); got != "ps" {
		t.Errorf("content = %q", got)
	}
	if g := gens(t, s); len(g) != 1 {
		t.Errorf("gens = %v", g)
	}
}

func TestLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:5000": true, "localhost:5000": true, "[::1]:5000": true, "localhost": true,
		"ghcr.io": false, "10.0.0.1:5000": false, "registry.local:5000": false,
	} {
		if got := loopback(host); got != want {
			t.Errorf("loopback(%q) = %v", host, got)
		}
	}
}

func TestEnsureUnchangedReadsNothing(t *testing.T) {
	r := newRegistry(t)
	_, idx := r.image(runtime.GOARCH, entry{Name: "x", Body: "x"})
	s := r.store(t, map[string]string{"ps": idx.Digest.String()})
	if _, err := s.Ensure(ctx(t), []string{"ps"}, nil); err != nil {
		t.Fatal(err)
	}
	// With the cache gone and the registry down, an unchanged set must still
	// leave the running generation alone.
	r.srv.Close()
	if err := os.RemoveAll(filepath.Join(s.Root, "oci")); err != nil {
		t.Fatal(err)
	}
	changed, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	if err != nil || changed != nil {
		t.Fatalf("Ensure = %v, %v", changed, err)
	}
	if l, _ := os.Readlink(filepath.Join(s.Root, "current")); l != "gen-1" {
		t.Errorf("current -> %q, want gen-1", l)
	}
}

func TestEnsureDockerMediaTypes(t *testing.T) {
	r := newRegistry(t)
	cfg := r.putJSON("application/vnd.docker.container.image.v1+json", ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH}})
	layer := r.put(mediaTypeDockerLayerGzip, gzipTar(t, entry{Name: "d", Body: "docker"}))
	md := r.putJSON(mediaTypeDockerManifest, map[string]any{
		"schemaVersion": 2, "mediaType": mediaTypeDockerManifest, "config": cfg, "layers": []ocispec.Descriptor{layer},
	})
	md.Platform = &ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH}
	list := r.putJSON(mediaTypeDockerManifestList, map[string]any{
		"schemaVersion": 2, "mediaType": mediaTypeDockerManifestList, "manifests": []ocispec.Descriptor{md},
	})
	for name, d := range map[string]digest.Digest{"list": list.Digest, "manifest": md.Digest} {
		t.Run(name, func(t *testing.T) {
			s := r.store(t, map[string]string{"ps": d.String()})
			if _, err := s.Ensure(ctx(t), []string{"ps"}, nil); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, filepath.Join(s.Root, "current/d")); got != "docker" {
				t.Errorf("content = %q", got)
			}
		})
	}
}

func TestEnsureStalledLayerFails(t *testing.T) {
	r := newRegistry(t)
	md, idx := r.image(runtime.GOARCH, entry{Name: "x", Body: strings.Repeat("x", 4096)})
	var m ocispec.Manifest
	_ = json.Unmarshal(r.content[md.Digest].data, &m)
	layer := m.Layers[0]
	// The layer sends a few bytes, then nothing while the connection stays open.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, layer.Digest.String()) {
			w.Header().Set("Content-Length", strconv.FormatInt(layer.Size, 10))
			_, _ = w.Write(r.content[layer.Digest].data[:10])
			w.(http.Flusher).Flush()
			<-req.Context().Done()
			return
		}
		r.serve(w, req)
	}))
	t.Cleanup(srv.Close)
	s := r.store(t, map[string]string{"ps": idx.Digest.String()})
	s.Lock.Registry = strings.TrimPrefix(srv.URL, "http://") + "/thephaseless"
	s.Client = srv.Client()
	s.Stall = 200 * time.Millisecond
	_, err := s.Ensure(ctx(t), []string{"ps"}, nil)
	if fe := familyErr(t, err, "ps"); !strings.Contains(fe.Error(), "no data for 200ms") {
		t.Errorf("err = %v, want the stall error", fe)
	}
}
