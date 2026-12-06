package services

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/ThePhaseless/pagewire/internal/blobs"
	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
)

// Catalog lookups InstallBlobs uses; tests point them at a synthetic vendor.
var (
	lookupBlob = func(id string) (catalog.Blob, bool) { return catalog.Default().Blob(id) }
	blobKey    = catalog.BlobKey // func(id string) (openpgp.EntityList, error)
)

// InstallBlobs installs every ref into dir/<id> and returns one status per
// ref, in order. A failure is a status, never an error: an optional blob
// that fails leaves the set usable, and a required one shows as failed with
// its error.
func InstallBlobs(ctx context.Context, dir string, refs []device.BlobRef, accepted []device.EULARef, client *http.Client) []device.BlobStatus {
	out := make([]device.BlobStatus, 0, len(refs))
	for _, ref := range refs {
		st := installBlob(ctx, dir, ref, accepted, client)
		slog.Info("blob", "id", st.ID, "version", st.Version, "state", st.State, "message", st.Message, "optional", ref.Optional)
		out = append(out, st)
	}
	return out
}

func installBlob(ctx context.Context, dir string, ref device.BlobRef, accepted []device.EULARef, client *http.Client) device.BlobStatus {
	b, ok := lookupBlob(ref.ID)
	if !ok {
		return device.BlobStatus{ID: ref.ID, Version: ref.Version, State: device.BlobFailed, Message: "unknown blob " + ref.ID}
	}
	opt := blobs.Options{Client: client}
	if b.Enabled && b.Verify.PGPKey != "" {
		keys, err := blobKey(ref.ID)
		if err != nil {
			return device.BlobStatus{ID: ref.ID, Version: ref.Version, State: device.BlobFailed, Message: err.Error()}
		}
		opt.Keys = keys
	}
	return blobs.Fetch(ctx, b, accepted, dir, opt)
}
