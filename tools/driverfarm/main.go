// Command driverfarm cuts driver bundles out of image stages and links them
// into the device image.
//
//	driverfarm delta -name hplip -base /in/base -full /in/full -o /out
//	driverfarm farm -root /in/root -bundle hplip=/in/hplip … -target /data/drivers/current -o /out
//
// delta copies every entry of full that is absent from base or differs from it
// (type, mode, owner, symlink target, content), keeping symlinks and
// hardlinks. Package databases and runtime directories are skipped. A base
// entry that full lacks or changed fails the run: a bundle can only add files.
//
// farm walks the union of the bundles in sorted order. It descends into paths
// that are real directories in root, fails on a path root holds as anything
// else, skips paths below a linked ancestor and links the rest as
// OUT/P -> target/P.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "driverfarm:", err)
		os.Exit(1)
	}
}

const usage = "usage: driverfarm delta -name family -base DIR -full DIR -o DIR\n" +
	"       driverfarm farm -root DIR -bundle name=DIR [-bundle ...] -target DIR -o DIR"

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "delta":
		fs := flag.NewFlagSet("delta", flag.ContinueOnError)
		name := fs.String("name", "", "family name, used in error messages")
		base := fs.String("base", "", "base image root")
		full := fs.String("full", "", "<family>-full image root")
		out := fs.String("o", "", "output directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *name == "" || *base == "" || *full == "" || *out == "" || fs.NArg() > 0 {
			return errors.New(usage)
		}
		return delta(*name, *base, *full, *out, stdout)
	case "farm":
		fs := flag.NewFlagSet("farm", flag.ContinueOnError)
		var bundles []bundle
		fs.Func("bundle", "name=DIR of a bundle (repeatable)", func(v string) error {
			n, dir, ok := strings.Cut(v, "=")
			if !ok || n == "" || dir == "" {
				return fmt.Errorf("want name=DIR, got %q", v)
			}
			if slices.ContainsFunc(bundles, func(b bundle) bool { return b.name == n }) {
				return fmt.Errorf("bundle %q given twice", n)
			}
			bundles = append(bundles, bundle{n, dir})
			return nil
		})
		root := fs.String("root", "", "image root without the farm")
		target := fs.String("target", "", "directory the links point into")
		out := fs.String("o", "", "output directory")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if len(bundles) == 0 || *root == "" || *target == "" || *out == "" || fs.NArg() > 0 {
			return errors.New(usage)
		}
		return farm(*root, bundles, *target, *out)
	}
	return errors.New(usage)
}

// skipped are paths (relative to the image root) that delta neither copies
// nor checks: package databases, caches, logs, account files and runtime
// mounts, which every apt run rewrites.
var skipped = []string{
	"var/lib/dpkg", "var/lib/apt", "var/cache", "var/log", "etc/ld.so.cache",
	"etc/passwd", "etc/passwd-", "etc/group", "etc/group-",
	"etc/shadow", "etc/shadow-", "etc/gshadow", "etc/gshadow-",
	"run", "tmp", "proc", "sys", "dev", "root",
}

func isSkipped(p string) bool {
	return slices.ContainsFunc(skipped, func(s string) bool { return p == s || strings.HasPrefix(p, s+"/") })
}

// entry is one walked path with its lstat info.
type entry struct {
	abs  string
	info fs.FileInfo
}

// walk lists every entry below root (not root itself) by relative path,
// without following symlinks.
func walk(root string) (map[string]entry, []string, error) {
	m := map[string]entry{}
	var order []string
	err := filepath.WalkDir(root, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		m[rel] = entry{abs, info}
		order = append(order, rel)
		return nil
	})
	return m, order, err
}

func owner(fi fs.FileInfo) (uid, gid int) {
	st := fi.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid)
}

// same reports whether a and b have the same type, mode, owner, symlink
// target and content. Directory contents are compared entry by entry instead.
func same(a, b entry) (bool, error) {
	au, ag := owner(a.info)
	bu, bg := owner(b.info)
	if a.info.Mode() != b.info.Mode() || au != bu || ag != bg {
		return false, nil
	}
	switch {
	case a.info.Mode()&fs.ModeSymlink != 0:
		ta, err := os.Readlink(a.abs)
		if err != nil {
			return false, err
		}
		tb, err := os.Readlink(b.abs)
		return ta == tb, err
	case a.info.Mode().IsRegular():
		if a.info.Size() != b.info.Size() {
			return false, nil
		}
		return sameContent(a.abs, b.abs)
	}
	return true, nil
}

func sameContent(a, b string) (bool, error) {
	fa, err := os.Open(a) //nolint:gosec // paths come from walking the given roots
	if err != nil {
		return false, err
	}
	defer fa.Close()      //nolint:errcheck // read-only
	fb, err := os.Open(b) //nolint:gosec // paths come from walking the given roots
	if err != nil {
		return false, err
	}
	defer fb.Close() //nolint:errcheck // read-only
	ba, bb := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, ea := io.ReadFull(fa, ba)
		nb, eb := io.ReadFull(fb, bb)
		if !bytes.Equal(ba[:na], bb[:nb]) {
			return false, nil
		}
		if ea == io.EOF || ea == io.ErrUnexpectedEOF {
			return eb == io.EOF || eb == io.ErrUnexpectedEOF, nil
		}
		if ea != nil {
			return false, ea
		}
		if eb != nil {
			return false, eb
		}
	}
}

func delta(name, baseDir, fullDir, outDir string, stdout io.Writer) error {
	base, _, err := walk(baseDir)
	if err != nil {
		return err
	}
	full, order, err := walk(fullDir)
	if err != nil {
		return err
	}
	rootInfo, err := os.Lstat(fullDir)
	if err != nil {
		return err
	}
	w := &writer{out: outDir, full: full, links: map[[2]uint64]string{}}
	if err := w.dir(".", entry{fullDir, rootInfo}); err != nil {
		return err
	}
	var changed, missing []string
	for _, p := range order {
		f := full[p]
		b, inBase := base[p]
		equal := false
		if inBase {
			if equal, err = same(b, f); err != nil {
				return err
			}
		}
		switch {
		case equal:
		case isSkipped(p):
			_, _ = fmt.Fprintln(stdout, "skipped:", p)
		case inBase:
			changed = append(changed, p)
		default:
			if err := w.copy(p, f); err != nil {
				return err
			}
		}
	}
	for p := range base {
		if _, ok := full[p]; !ok {
			if isSkipped(p) {
				_, _ = fmt.Fprintln(stdout, "skipped:", p)
			} else {
				missing = append(missing, p)
			}
		}
	}
	if err := w.finish(); err != nil {
		return err
	}
	var errs []error
	if len(missing) > 0 {
		slices.Sort(missing)
		errs = append(errs, fmt.Errorf("%s-full lacks entries of base:\n  %s", name, strings.Join(missing, "\n  ")))
	}
	if len(changed) > 0 {
		errs = append(errs, fmt.Errorf("%s-full changed these files of base:\n  %s\n%s", name, strings.Join(changed, "\n  "), changedHelp(name)))
	}
	return errors.Join(errs...)
}

func changedHelp(name string) string {
	return name + "-full changed files of base: its apt run upgraded a base package, " +
		"because the cached apt layer of base is older than the Ubuntu archive " +
		"(a family package depends on an exact version of a base package, see CONTRIBUTING). " +
		"This happens when the family's package line or a step of base after its apt run was edited, " +
		"or when the cache kept base's apt layer but lost the family's. " +
		"Rebuild base without its cache: locally docker buildx build --no-cache-filter base …; " +
		"in CI delete the GitHub Actions caches of the failing scopes (gh cache list, gh cache delete <key>) and re-run. " +
		"After editing base or a <family>-full package line, always build with --no-cache-filter base."
}

// writer creates the delta tree. Directory modes are applied last, so a
// read-only directory can still receive its entries.
type writer struct {
	out   string
	full  map[string]entry
	dirs  []string
	meta  map[string]entry
	links map[[2]uint64]string // full's (dev, inode) of a copied file → its output path
}

// dir creates out/p (once) with full's metadata recorded for finish.
func (w *writer) dir(p string, e entry) error {
	if w.meta == nil {
		w.meta = map[string]entry{}
	}
	if _, ok := w.meta[p]; ok {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(w.out, p), 0o700); err != nil {
		return err
	}
	w.meta[p] = e
	w.dirs = append(w.dirs, p)
	return nil
}

// parents creates the ancestors of p in out with full's metadata.
func (w *writer) parents(p string) error {
	parent := filepath.Dir(p)
	if parent == "." {
		return nil
	}
	if err := w.parents(parent); err != nil {
		return err
	}
	return w.dir(parent, w.full[parent])
}

func (w *writer) copy(p string, e entry) error {
	if err := w.parents(p); err != nil {
		return err
	}
	dst := filepath.Join(w.out, p)
	mode := e.info.Mode()
	uid, gid := owner(e.info)
	switch {
	case mode.IsDir():
		return w.dir(p, e)
	case mode&fs.ModeSymlink != 0:
		t, err := os.Readlink(e.abs)
		if err != nil {
			return err
		}
		if err := os.Symlink(t, dst); err != nil {
			return err
		}
		return os.Lchown(dst, uid, gid)
	case mode.IsRegular():
		st := e.info.Sys().(*syscall.Stat_t)
		key := [2]uint64{uint64(st.Dev), st.Ino} //nolint:unconvert // Dev differs in type across platforms
		if first, ok := w.links[key]; ok {
			return os.Link(first, dst)
		}
		if err := copyFile(e.abs, dst); err != nil {
			return err
		}
		if err := os.Lchown(dst, uid, gid); err != nil {
			return err
		}
		if err := os.Chmod(dst, mode); err != nil { // after chown, which clears setuid
			return err
		}
		w.links[key] = dst
		return nil
	}
	return fmt.Errorf("%s: unsupported file type %s", p, mode.Type())
}

func copyFile(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // paths come from walking the given roots
	if err != nil {
		return err
	}
	defer in.Close()                                                       //nolint:errcheck // read-only
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // output tree
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close() //nolint:errcheck,gosec // the copy error wins
		return err
	}
	return out.Close()
}

// finish applies the recorded directory metadata, deepest first.
func (w *writer) finish() error {
	for _, p := range slices.Backward(w.dirs) {
		e := w.meta[p]
		dst := filepath.Join(w.out, p)
		uid, gid := owner(e.info)
		if err := os.Lchown(dst, uid, gid); err != nil {
			return err
		}
		if err := os.Chmod(dst, e.info.Mode()); err != nil {
			return err
		}
	}
	return nil
}

type bundle struct{ name, dir string }

func farm(root string, bundles []bundle, target, outDir string) error {
	type held struct {
		bundle string
		entry
	}
	union := map[string][]held{}
	for _, b := range bundles {
		m, order, err := walk(b.dir)
		if err != nil {
			return err
		}
		for _, p := range order {
			union[p] = append(union[p], held{b.name, m[p]})
		}
	}
	paths := make([]string, 0, len(union))
	for p := range union {
		paths = append(paths, p)
	}
	slices.Sort(paths) // an ancestor sorts before its descendants

	if err := mirrorDir(root, ".", outDir); err != nil {
		return err
	}
	linked := map[string]bool{}
	for _, p := range paths {
		hs := union[p]
		first := hs[0]
		for _, h := range hs[1:] {
			if first.info.IsDir() && h.info.IsDir() {
				continue
			}
			eq := first.info.IsDir() == h.info.IsDir()
			if eq {
				var err error
				// Owner and mode count as content: farm-check copies every bundle into one tree.
				if eq, err = same(first.entry, h.entry); err != nil {
					return err
				}
			}
			if !eq {
				return fmt.Errorf("bundles %s and %s hold different content at %s", first.bundle, h.bundle, p)
			}
		}
		if underLinked(p, linked) {
			continue
		}
		ri, err := os.Lstat(filepath.Join(root, p))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Symlink(filepath.Join(target, p), filepath.Join(outDir, p)); err != nil {
				return err
			}
			linked[p] = true
		case err != nil:
			return err
		case ri.IsDir() && first.info.IsDir():
			if err := mirrorDir(root, p, outDir); err != nil {
				return err
			}
		default:
			return fmt.Errorf("bundle %s shadows image path %s", first.bundle, p)
		}
	}
	return nil
}

func underLinked(p string, linked map[string]bool) bool {
	for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
		if linked[d] {
			return true
		}
	}
	return false
}

// mirrorDir creates out/p with the mode and owner of root/p, so copying the
// farm onto the image leaves the image's directories as they were.
func mirrorDir(root, p, outDir string) error {
	ri, err := os.Lstat(filepath.Join(root, p))
	if err != nil {
		return err
	}
	dst := filepath.Join(outDir, p)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	uid, gid := owner(ri)
	if err := os.Lchown(dst, uid, gid); err != nil {
		return err
	}
	return os.Chmod(dst, ri.Mode())
}
