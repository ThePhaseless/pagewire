package drivers

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// entry is one tar entry of a test layer; Type 0 means a regular file.
type entry struct {
	Name string
	Type byte
	Mode int64
	Body string
	Link string
}

func gzipTar(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := &tar.Header{Name: e.Name, Typeflag: e.Type, Mode: e.Mode, Linkname: e.Link}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(e.Body))
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.Body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// unpackInto extracts one single-layer family per argument, in order, into
// a fresh directory and returns the directory and the per-family errors.
func unpackInto(t *testing.T, fams ...[]entry) (string, []error) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "gen")
	if err := os.Mkdir(out, 0o750); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	u := newUnpacker(root)
	var errs []error
	for i, es := range fams {
		p := filepath.Join(dir, "layer"+string(rune('a'+i)))
		if err := os.WriteFile(p, gzipTar(t, es...), 0o600); err != nil {
			t.Fatal(err)
		}
		errs = append(errs, u.unpack("fam"+string(rune('a'+i)), []string{p}))
	}
	return out, errs
}

func TestUnpackModes(t *testing.T) {
	out, errs := unpackInto(t, []entry{
		{Name: "usr/", Type: tar.TypeDir, Mode: 0o700},
		{Name: "usr/bin/app", Mode: 0o4700, Body: "x"},
		{Name: "usr/share/doc", Mode: 0o600, Body: "d"},
		{Name: "usr/share/w", Mode: 0o666, Body: "w"},
		{Name: "usr/lib/link", Type: tar.TypeSymlink, Link: "/usr/share/doc"},
		{Name: "usr/bin/hard", Type: tar.TypeLink, Link: "usr/bin/app"},
	})
	if errs[0] != nil {
		t.Fatal(errs[0])
	}
	for name, want := range map[string]os.FileMode{
		"usr":           os.ModeDir | 0o755,
		"usr/bin":       os.ModeDir | 0o755,
		"usr/bin/app":   0o755,
		"usr/share/doc": 0o644,
		"usr/share/w":   0o644,
		"usr/bin/hard":  0o755,
	} {
		fi, err := os.Lstat(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != want {
			t.Errorf("%s: mode %v, want %v", name, fi.Mode(), want)
		}
	}
	if l, err := os.Readlink(filepath.Join(out, "usr/lib/link")); err != nil || l != "/usr/share/doc" {
		t.Errorf("symlink = %q, %v; want verbatim /usr/share/doc", l, err)
	}
	a, _ := os.Stat(filepath.Join(out, "usr/bin/app"))
	h, _ := os.Stat(filepath.Join(out, "usr/bin/hard"))
	if !os.SameFile(a, h) {
		t.Error("hard link is not the same file")
	}
}

func TestUnpackRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		entries []entry
		want    string
	}{
		"traversal":        {[]entry{{Name: "../escape", Body: "x"}}, "leaves the bundle"},
		"nested traversal": {[]entry{{Name: "usr/../../escape", Body: "x"}}, "leaves the bundle"},
		"symlink escape": {[]entry{
			{Name: "etc", Type: tar.TypeSymlink, Link: "/etc"},
			{Name: "etc/passwd", Body: "x"},
		}, "escapes"},
		"relative symlink escape": {[]entry{
			{Name: "up", Type: tar.TypeSymlink, Link: "../.."},
			{Name: "up/x", Body: "x"},
		}, "escapes"},
		"device":    {[]entry{{Name: "dev/sda", Type: tar.TypeBlock}}, "not allowed"},
		"char":      {[]entry{{Name: "dev/null", Type: tar.TypeChar}}, "not allowed"},
		"fifo":      {[]entry{{Name: "fifo", Type: tar.TypeFifo}}, "not allowed"},
		"whiteout":  {[]entry{{Name: "usr/.wh.lib", Body: ""}}, "whiteout"},
		"hard link": {[]entry{{Name: "x", Type: tar.TypeLink, Link: "missing"}}, "not a file"},
	} {
		t.Run(name, func(t *testing.T) {
			_, errs := unpackInto(t, tc.entries)
			if errs[0] == nil || !strings.Contains(errs[0].Error(), tc.want) {
				t.Fatalf("err = %v, want %q", errs[0], tc.want)
			}
		})
	}
}

func TestUnpackSizeLimit(t *testing.T) {
	old := maxUnpack
	maxUnpack = 10
	t.Cleanup(func() { maxUnpack = old })
	_, errs := unpackInto(t, []entry{{Name: "a", Body: "123456"}, {Name: "b", Body: "123456"}})
	if errs[0] == nil || !strings.Contains(errs[0].Error(), "more than 10 bytes") {
		t.Fatalf("err = %v", errs[0])
	}
}

func TestUnpackConflict(t *testing.T) {
	_, errs := unpackInto(t,
		[]entry{{Name: "usr/", Type: tar.TypeDir}, {Name: "usr/same", Body: "s"}, {Name: "usr/diff", Body: "1"}, {Name: "usr/l", Type: tar.TypeSymlink, Link: "same"}},
		[]entry{{Name: "usr/", Type: tar.TypeDir}, {Name: "usr/same", Body: "s"}, {Name: "usr/l", Type: tar.TypeSymlink, Link: "same"}},
		[]entry{{Name: "usr/diff", Body: "2"}},
		[]entry{{Name: "usr/l", Type: tar.TypeSymlink, Link: "other"}},
	)
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("identical content must not conflict: %v %v", errs[0], errs[1])
	}
	for _, err := range errs[2:] {
		if err == nil || !strings.Contains(err.Error(), "also installed by fama") {
			t.Errorf("err = %v, want a conflict with fama", err)
		}
	}
}

func TestUnpackLaterLayerReplaces(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "gen")
	_ = os.Mkdir(out, 0o750)
	root, err := os.OpenRoot(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	l1, l2 := filepath.Join(dir, "l1"), filepath.Join(dir, "l2")
	_ = os.WriteFile(l1, gzipTar(t, entry{Name: "f", Body: "old"}, entry{Name: "s", Type: tar.TypeSymlink, Link: "f"}), 0o600)
	_ = os.WriteFile(l2, gzipTar(t, entry{Name: "f", Body: "new"}, entry{Name: "s", Body: "file"}), 0o600)
	if err := newUnpacker(root).unpack("ps", []string{l1, l2}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "f")); string(b) != "new" { //nolint:gosec // test temp dir
		t.Errorf("f = %q", b)
	}
	if fi, _ := os.Lstat(filepath.Join(out, "s")); !fi.Mode().IsRegular() {
		t.Errorf("s mode = %v, want a regular file", fi.Mode())
	}
}
