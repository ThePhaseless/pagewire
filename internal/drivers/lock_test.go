package drivers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "drivers.lock")
	d := "sha256:" + strings.Repeat("a", 64)
	body := `{"registry":"ghcr.io/thephaseless","drivers":{"ps":{"image":"pagewire-driver-ps","digest":"` + d + `"},` +
		`"hplip":{"image":"pagewire-driver-hplip","digest":""},"bad":{"image":"x","digest":"sha256:../../etc"},` +
		`"garbage":{"image":"x","digest":"garbage"},"md5":{"image":"x","digest":"md5:` + strings.Repeat("a", 32) + `"}}}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := ReadLock(p)
	if err != nil {
		t.Fatal(err)
	}
	if l.Registry != "ghcr.io/thephaseless" {
		t.Errorf("registry = %q", l.Registry)
	}
	if pin, err := l.pin("ps"); err != nil || pin.Digest != d || pin.Image != "pagewire-driver-ps" {
		t.Errorf("pin(ps) = %+v, %v", pin, err)
	}
	if _, err := l.pin("hplip"); !errors.Is(err, ErrUnpinned) ||
		err.Error() != "this build pins no driver image for hplip; use a release image or set PAGEWIRE_DRIVER_LOCK" {
		t.Errorf("pin(hplip) = %v", err)
	}
	for _, f := range []string{"bad", "garbage", "md5", "missing"} {
		if _, err := l.pin(f); err == nil || errors.Is(err, ErrUnpinned) {
			t.Errorf("pin(%s) = %v, want a lock error", f, err)
		}
	}
	if _, err := ReadLock(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("missing lock read")
	}
}
