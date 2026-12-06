package services

import (
	"context"
	"net/http"
	"runtime"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/ThePhaseless/pagewire/internal/blobs"
	"github.com/ThePhaseless/pagewire/internal/blobs/blobtest"
	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
)

const (
	vendorRun = "https://vendor.invalid/plugin.run"
	vendorSig = "https://vendor.invalid/plugin.run.asc"
)

// vendor is a synthetic blob vendor whose files the test can change between installs.
type vendor struct {
	mu    sync.Mutex
	files map[string][]byte
	key   *openpgp.Entity
}

// newVendor points the catalog lookups at a vendor serving a signed archive.
func newVendor(t *testing.T) *vendor {
	t.Helper()
	v := &vendor{key: blobtest.NewKey()}
	run := blobtest.Archive(runtime.GOARCH)
	v.files = map[string][]byte{vendorRun: run, vendorSig: blobtest.Sign(v.key, run)}
	oldBlob, oldKey := lookupBlob, blobKey
	t.Cleanup(func() { lookupBlob, blobKey = oldBlob, oldKey })
	lookupBlob = func(id string) (catalog.Blob, bool) {
		b, ok := catalog.Default().Blob(id)
		if !ok {
			return b, false
		}
		b.URL = vendorRun
		b.Verify = catalog.Verify{PGPSignatureURL: vendorSig, PGPKey: "test"}
		return b, true
	}
	blobKey = func(string) (openpgp.EntityList, error) { return openpgp.EntityList{v.key}, nil }
	return v
}

func (v *vendor) client() *http.Client {
	return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		v.mu.Lock()
		files := map[string][]byte{}
		for k, b := range v.files {
			files[k] = b
		}
		v.mu.Unlock()
		return blobtest.Transport(files).RoundTrip(r)
	})}
}

// drop makes url answer 404.
func (v *vendor) drop(url string) []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	b := v.files[url]
	delete(v.files, url)
	return b
}

func (v *vendor) put(url string, b []byte) {
	v.mu.Lock()
	v.files[url] = b
	v.mu.Unlock()
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var pluginAccepted = []device.EULARef{{ID: "hplip-plugin", Version: "3.24.4", TextSHA256: blobs.TextSHA256([]byte(blobtest.License))}}

func TestInstallBlobs(t *testing.T) {
	v := newVendor(t)
	dir := t.TempDir()
	refs := []device.BlobRef{
		{ID: "hplip-plugin", Version: "3.24.4", Optional: true},
		{ID: "nope", Version: "1"},
	}
	run := v.drop(vendorRun)
	st := InstallBlobs(context.Background(), dir, refs, pluginAccepted, v.client())
	if len(st) != 2 || st[0].State != device.BlobFailed || st[1].State != device.BlobFailed || st[1].Message != "unknown blob nope" {
		t.Fatalf("statuses %+v", st)
	}
	v.put(vendorRun, run)
	st = InstallBlobs(context.Background(), dir, refs[:1], pluginAccepted, v.client())
	if len(st) != 1 || st[0].State != device.BlobInstalled {
		t.Fatalf("statuses %+v", st)
	}
	// Not accepted: missing, with no request.
	st = InstallBlobs(context.Background(), t.TempDir(), refs[:1], nil, &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("request to %s", r.URL)
		return nil, http.ErrHandlerTimeout
	})})
	if st[0].State != device.BlobMissing {
		t.Errorf("not accepted: %+v", st)
	}
}
