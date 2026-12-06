package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// tree builds a directory from path → content; a content starting with "->"
// makes a symlink, a path ending in "/" an empty directory.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, c := range files {
		abs := filepath.Join(root, p)
		if strings.HasSuffix(p, "/") {
			if err := os.MkdirAll(abs, 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatal(err)
		}
		var err error
		if target, ok := strings.CutPrefix(c, "->"); ok {
			err = os.Symlink(target, abs)
		} else {
			err = os.WriteFile(abs, []byte(c), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// list returns every entry below root as "path" or "path -> target".
func list(t *testing.T, root string) []string {
	t.Helper()
	m, order, err := walk(root)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range order {
		if m[p].info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(m[p].abs)
			p += " -> " + target
		}
		out = append(out, p)
	}
	return out
}

func runDelta(t *testing.T, base, full map[string]string) (string, string, error) {
	t.Helper()
	b, f := tree(t, base), tree(t, full)
	return runDeltaDirs(t, b, f)
}

func runDeltaDirs(t *testing.T, b, f string) (string, string, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out")
	var stdout bytes.Buffer
	err := run([]string{"delta", "-name", "hplip", "-base", b, "-full", f, "-o", out}, &stdout)
	return out, stdout.String(), err
}

func TestDeltaCopiesNewAndKeepsIdentical(t *testing.T) {
	base := map[string]string{"usr/lib/libc.so": "libc", "etc/hosts": "h", "usr/bin/x": "->y"}
	full := map[string]string{
		"usr/lib/libc.so": "libc", "etc/hosts": "h", "usr/bin/x": "->y",
		"usr/lib/libhp.so": "hp", "usr/lib/libhp.so.1": "->libhp.so", "usr/share/hp/": "",
	}
	out, _, err := runDelta(t, base, full)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"usr", "usr/lib", "usr/lib/libhp.so", "usr/lib/libhp.so.1 -> libhp.so", "usr/share", "usr/share/hp"}
	if got := list(t, out); !slices.Equal(got, want) {
		t.Errorf("delta = %q, want %q", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "usr/lib/libhp.so")); string(b) != "hp" { //nolint:gosec // test temp dir
		t.Errorf("libhp.so = %q", b)
	}
}

func TestDeltaSkipList(t *testing.T) {
	base := map[string]string{"var/lib/dpkg/status": "a", "etc/passwd": "a", "etc/ld.so.cache": "a", "tmp/gone": "x", "var/lib/dpkg-keep": "a"}
	full := map[string]string{
		"var/lib/dpkg/status": "b", "var/lib/dpkg/info/hp.list": "new", "etc/passwd": "b", "etc/passwd-": "b",
		"etc/ld.so.cache": "b", "var/cache/apt/x": "c", "var/log/apt/x": "c", "run/x": "r", "root/.x": "r",
		"var/lib/dpkg-keep": "a", "var/lib/dpkg-new": "n",
	}
	out, stdout, err := runDelta(t, base, full)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"var", "var/lib", "var/lib/dpkg-new"}
	if got := list(t, out); !slices.Equal(got, want) {
		t.Errorf("delta = %q, want %q", got, want)
	}
	for _, p := range []string{"var/lib/dpkg/status", "var/lib/dpkg/info/hp.list", "etc/passwd", "etc/passwd-", "etc/ld.so.cache", "tmp/gone", "run/x"} {
		if !strings.Contains(stdout, "skipped: "+p+"\n") {
			t.Errorf("stdout lacks skipped %s:\n%s", p, stdout)
		}
	}
}

func TestDeltaChangedBaseFile(t *testing.T) {
	base := map[string]string{"usr/lib/libhpmud.so.0": "v1", "usr/lib/libsane-hpaio.so": "v1", "usr/bin/same": "s", "usr/bin/link": "->a"}
	full := map[string]string{"usr/lib/libhpmud.so.0": "v2", "usr/lib/libsane-hpaio.so": "v1-longer", "usr/bin/same": "s", "usr/bin/link": "->b", "usr/new": "n"}
	_, _, err := runDelta(t, base, full)
	if err == nil {
		t.Fatal("delta succeeded on changed base files")
	}
	msg := err.Error()
	for _, want := range []string{
		"usr/lib/libhpmud.so.0", "usr/lib/libsane-hpaio.so", "usr/bin/link",
		"hplip-full changed files of base",
		"the family's package line or a step of base after its apt run was edited",
		"the cache kept base's apt layer but lost the family's",
		"docker buildx build --no-cache-filter base",
		"gh cache list, gh cache delete <key>",
		"After editing base or a <family>-full package line, always build with --no-cache-filter base.",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "usr/bin/same") || strings.Contains(msg, "usr/new") {
		t.Errorf("error lists an unchanged path:\n%s", msg)
	}
}

func TestDeltaChangedMode(t *testing.T) {
	b := tree(t, map[string]string{"usr/bin/a": "x"})
	f := tree(t, map[string]string{"usr/bin/a": "x"})
	if err := os.Chmod(filepath.Join(f, "usr/bin/a"), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runDeltaDirs(t, b, f); err == nil || !strings.Contains(err.Error(), "usr/bin/a") {
		t.Errorf("err = %v, want changed usr/bin/a", err)
	}
}

func TestDeltaMissingBaseEntry(t *testing.T) {
	_, _, err := runDelta(t, map[string]string{"usr/lib/gone.so": "x", "usr/keep": "k"}, map[string]string{"usr/keep": "k"})
	if err == nil || !strings.Contains(err.Error(), "hplip-full lacks entries of base") || !strings.Contains(err.Error(), "usr/lib/gone.so") {
		t.Errorf("err = %v, want missing usr/lib/gone.so", err)
	}
}

func TestDeltaHardlinks(t *testing.T) {
	b := tree(t, map[string]string{"usr/bin/old": "o"})
	f := tree(t, map[string]string{"usr/bin/old": "o", "usr/bin/a": "same inode"})
	if err := os.Link(filepath.Join(f, "usr/bin/a"), filepath.Join(f, "usr/bin/b")); err != nil {
		t.Fatal(err)
	}
	out, _, err := runDeltaDirs(t, b, f)
	if err != nil {
		t.Fatal(err)
	}
	ia, err := os.Stat(filepath.Join(out, "usr/bin/a"))
	if err != nil {
		t.Fatal(err)
	}
	ib, err := os.Stat(filepath.Join(out, "usr/bin/b"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(ia, ib) || ia.Sys().(*syscall.Stat_t).Nlink != 2 {
		t.Errorf("usr/bin/a and usr/bin/b are not one file with two names")
	}
}

func runFarm(t *testing.T, root string, bundles ...string) (string, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out")
	args := []string{"farm", "-root", root, "-target", "/data/drivers/current", "-o", out}
	for _, b := range bundles {
		args = append(args, "-bundle", b)
	}
	return out, run(args, &bytes.Buffer{})
}

func TestFarmLinks(t *testing.T) {
	root := tree(t, map[string]string{"usr/local/bin/airsaned": "a", "usr/share/doc/": "", "usr/lib/": ""})
	hp := tree(t, map[string]string{
		"usr/local/bin/hplip-printer-app": "app", "usr/share/hplip/data/x": "d", "usr/share/hplip/y": "e",
		"usr/share/doc/libhp/copyright": "c", "usr/lib/libhp.so": "->libhp.so.1",
	})
	ps := tree(t, map[string]string{"usr/local/bin/ps-printer-app": "app", "usr/share/hplip/data/x": "d"})
	out, err := runFarm(t, root, "hplip="+hp, "ps="+ps)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"usr", "usr/lib",
		"usr/lib/libhp.so -> /data/drivers/current/usr/lib/libhp.so",
		"usr/local", "usr/local/bin",
		"usr/local/bin/hplip-printer-app -> /data/drivers/current/usr/local/bin/hplip-printer-app",
		"usr/local/bin/ps-printer-app -> /data/drivers/current/usr/local/bin/ps-printer-app",
		"usr/share", "usr/share/doc",
		"usr/share/doc/libhp -> /data/drivers/current/usr/share/doc/libhp",
		"usr/share/hplip -> /data/drivers/current/usr/share/hplip",
	}
	if got := list(t, out); !slices.Equal(got, want) {
		t.Errorf("farm =\n%q\nwant\n%q", got, want)
	}
}

func TestFarmShadowing(t *testing.T) {
	for name, root := range map[string]map[string]string{
		"file":    {"usr/bin/tool": "image"},
		"symlink": {"usr/bin/tool": "->elsewhere"},
		"dir":     {"usr/bin/tool/": ""},
	} {
		t.Run(name, func(t *testing.T) {
			bundle := map[string]string{"usr/bin/tool": "bundle"}
			if name == "dir" {
				bundle = map[string]string{"usr/bin/tool": "bundle file"}
			}
			_, err := runFarm(t, tree(t, root), "legacy="+tree(t, bundle))
			if err == nil || err.Error() != "bundle legacy shadows image path usr/bin/tool" {
				t.Errorf("err = %v", err)
			}
		})
	}
	// A bundle directory over an image symlink (such as a link base makes into /run/state) shadows it too.
	_, err := runFarm(t, tree(t, map[string]string{"etc/cups/ssl": "->/run/state/cups-ssl"}),
		"hplip="+tree(t, map[string]string{"etc/cups/ssl/x": "x"}))
	if err == nil || !strings.Contains(err.Error(), "shadows image path etc/cups/ssl") {
		t.Errorf("err = %v", err)
	}
}

func TestFarmConflictingBundles(t *testing.T) {
	root := tree(t, map[string]string{"usr/": ""})
	// The conflict sits below a linked directory and is still found.
	a := tree(t, map[string]string{"usr/share/ppd/x": "one"})
	b := tree(t, map[string]string{"usr/share/ppd/x": "two"})
	if _, err := runFarm(t, root, "a="+a, "b="+b); err == nil || !strings.Contains(err.Error(), "bundles a and b hold different content at usr/share/ppd/x") {
		t.Errorf("err = %v", err)
	}
	c := tree(t, map[string]string{"usr/share/ppd/x/": ""})
	if _, err := runFarm(t, root, "a="+a, "c="+c); err == nil || !strings.Contains(err.Error(), "different content at usr/share/ppd/x") {
		t.Errorf("file vs dir: err = %v", err)
	}
	same := tree(t, map[string]string{"usr/share/ppd/x": "one"})
	if _, err := runFarm(t, root, "a="+a, "same="+same); err != nil {
		t.Errorf("identical files: %v", err)
	}
}

func TestFarmFlags(t *testing.T) {
	root := tree(t, nil)
	if _, err := runFarm(t, root, "a="+root, "a="+root); err == nil || !strings.Contains(err.Error(), "given twice") {
		t.Errorf("duplicate bundle: err = %v", err)
	}
	if err := run([]string{"delta", "-base", root, "-full", root, "-o", root}, &bytes.Buffer{}); err == nil {
		t.Error("delta without -name succeeded")
	}
}
