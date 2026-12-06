// Package consistency checks facts that are written down in more than one file
// (toolchain pins, image targets, ports, CI settings) against each other.
package consistency

import (
	"encoding/json"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/services"
)

const root = "../.."

var dockerfiles = []string{"Dockerfile", deviceFile}

// deviceFile builds the device image and the driver bundles.
const deviceFile = "images/device/Dockerfile"

func read(t *testing.T, rel string) string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(root), rel)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// stage is one FROM block of a Dockerfile, with its continuation lines joined.
type stage struct {
	image, name string
	lines       []string
}

func parseDockerfile(t *testing.T, rel string) []stage {
	t.Helper()
	text := strings.ReplaceAll(read(t, rel), "\\\n", " ")
	var stages []stage
	for line := range strings.SplitSeq(text, "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && strings.EqualFold(f[0], "FROM") {
			args := slices.DeleteFunc(f[1:], func(s string) bool { return strings.HasPrefix(s, "--") })
			if len(args) == 0 {
				t.Fatalf("%s: FROM without an image: %q", rel, line)
			}
			s := stage{image: args[0]}
			if len(args) >= 3 && strings.EqualFold(args[1], "AS") {
				s.name = args[2]
			}
			stages = append(stages, s)
			continue
		}
		if len(stages) > 0 {
			stages[len(stages)-1].lines = append(stages[len(stages)-1].lines, line)
		}
	}
	if len(stages) == 0 {
		t.Fatalf("%s: no FROM lines", rel)
	}
	return stages
}

func findStage(stages []stage, name string) *stage {
	for i := range stages {
		if stages[i].name == name {
			return &stages[i]
		}
	}
	return nil
}

// exposed returns the ports of a stage's EXPOSE lines.
func exposed(s *stage) []string {
	var out []string
	for _, l := range s.lines {
		f := strings.Fields(l)
		if len(f) > 0 && f[0] == "EXPOSE" {
			out = append(out, f[1:]...)
		}
	}
	return out
}

func miseTool(t *testing.T, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `\s*=\s*"([^"]+)"`).FindStringSubmatch(read(t, "mise.toml"))
	if m == nil {
		t.Fatalf("mise.toml has no %s pin", name)
	}
	return m[1]
}

func TestToolchainPins(t *testing.T) {
	check := func(file, image, want string) {
		t.Helper()
		n := 0
		for _, s := range parseDockerfile(t, file) {
			ref, ok := strings.CutPrefix(s.image, image+":")
			if !ok {
				continue
			}
			n++
			tag, _, _ := strings.Cut(ref, "@")
			if v, _, _ := strings.Cut(tag, "-"); v != want {
				t.Errorf("%s: %s tag %q, mise.toml pins %s", file, image, tag, want)
			}
		}
		if n == 0 {
			t.Errorf("%s: no %s: stage", file, image)
		}
	}
	goVersion, bunVersion := miseTool(t, "go"), miseTool(t, "bun")
	check("Dockerfile", "golang", goVersion)
	check(deviceFile, "golang", goVersion)
	check("Dockerfile", "oven/bun", bunVersion)
}

var (
	digestRe    = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	driverRefRe = regexp.MustCompile(`^\$\{DRIVER_([A-Z]+)_REF:-scratch\}$`)
)

func TestFromLinesPinned(t *testing.T) {
	for _, file := range dockerfiles {
		declared := map[string]bool{}
		for _, s := range parseDockerfile(t, file) {
			switch {
			case s.image == "${PUSHED_IMAGE}":
				// The image CI pushed for this commit, read by the sources stage (never built in local mode).
				if !strings.HasPrefix(s.name, "pushed-") {
					t.Errorf("%s: FROM ${PUSHED_IMAGE} in stage %q, allowed only in pushed-* stages", file, s.name)
				}
			case s.image == "lists-${SOURCES_LISTS}":
				if !declared["lists-local"] || !declared["lists-pushed"] {
					t.Errorf("%s: FROM lists-${SOURCES_LISTS} before both lists-local and lists-pushed", file)
				}
			case s.image == "drivers-${DRIVERS}":
				if !declared["drivers-local"] || !declared["drivers-pushed"] {
					t.Errorf("%s: FROM drivers-${DRIVERS} before both drivers-local and drivers-pushed", file)
				}
			case driverRefRe.MatchString(s.image):
				// A bundle CI pushed for this commit, by digest (never built with DRIVERS=local).
				if m := driverRefRe.FindStringSubmatch(s.image); s.name != "pushed-driver-"+strings.ToLower(m[1]) {
					t.Errorf("%s: FROM %s in stage %q, allowed only in pushed-driver-%s", file, s.image, s.name, strings.ToLower(m[1]))
				}
			case s.image != "scratch" && !declared[s.image] && !digestRe.MatchString(s.image):
				t.Errorf("%s: FROM %s is neither scratch, an earlier stage nor pinned as tag@sha256:<digest>", file, s.image)
			}
			if s.name != "" {
				declared[s.name] = true
			}
		}
	}
}

func TestStaticPkgConfigWrapper(t *testing.T) {
	text := read(t, "Dockerfile")
	if !regexp.MustCompile(`(?m)^ENV PKG_CONFIG=/usr/local/bin/pkg-config-static\s*$`).MatchString(text) {
		t.Error("Dockerfile does not set ENV PKG_CONFIG=/usr/local/bin/pkg-config-static")
	}
	found := false
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, "/usr/local/bin/pkg-config-static") && strings.Contains(line, "pkgconf --static") {
			found = true
		}
	}
	if !found {
		t.Error("Dockerfile has no line writing the pkg-config-static wrapper with `pkgconf --static`")
	}
}

func TestAptPackageNames(t *testing.T) {
	for _, file := range dockerfiles {
		for _, s := range parseDockerfile(t, file) {
			for _, l := range s.lines {
				if !strings.Contains(l, "apt-get install") {
					continue
				}
				for _, w := range strings.Fields(l) {
					switch strings.Trim(w, `'"`) {
					case "sane-backends":
						t.Errorf("%s: sane-backends is a source package only; install libsane1 (and libsane-hpaio)", file)
					case "libpng16-16":
						t.Errorf("%s: libpng16-16 is virtual on Ubuntu 26.04; name libpng16-16t64", file)
					}
				}
			}
		}
	}
}

func TestHPLIPVersion(t *testing.T) {
	s := findStage(parseDockerfile(t, deviceFile), "hplip-full")
	if s == nil {
		t.Fatalf("%s: no stage hplip-full", deviceFile)
	}
	m := regexp.MustCompile(`hplip=([0-9][0-9.]*[0-9])`).FindStringSubmatch(strings.Join(s.lines, "\n"))
	if m == nil {
		t.Fatalf("%s stage hplip-full pins no hplip= version", deviceFile)
	}
	pinned := m[1]
	c, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	b, ok := c.Blob("hplip-plugin")
	if !ok {
		t.Fatal("catalog has no hplip-plugin blob")
	}
	e, ok := c.EULA(b.EULA)
	if !ok {
		t.Fatalf("catalog has no EULA %s", b.EULA)
	}
	if e.Version != pinned {
		t.Errorf("catalog EULA %s version %s, driver image hplip=%s", e.ID, e.Version, pinned)
	}
	u := regexp.MustCompile(`hplip-([0-9.]+)-plugin\.run$`).FindStringSubmatch(b.URL)
	if u == nil || u[1] != pinned {
		t.Errorf("blob URL %s does not carry hplip %s", b.URL, pinned)
	}
}

func loadCI(t *testing.T) map[string]any {
	t.Helper()
	var ci map[string]any
	if err := yaml.Unmarshal([]byte(read(t, ".github/workflows/ci.yml")), &ci); err != nil {
		t.Fatal(err)
	}
	return ci
}

// get walks nested maps by key; a missing key gives nil.
func get(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func str(v any) string { s, _ := v.(string); return s }

func list(v any) []any { l, _ := v.([]any); return l }

func hasSourcesStage(t *testing.T, file string) bool {
	return findStage(parseDockerfile(t, file), "sources") != nil
}

// families returns the catalog's PAPPL families: id -> application.
func families(t *testing.T) map[string]string {
	t.Helper()
	c, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range c.Printers {
		if p.Image != "" {
			out[p.ID] = p.App
		}
	}
	if len(out) == 0 {
		t.Fatal("catalog has no driver images")
	}
	return out
}

// exposes reports whether an EXPOSE list holds port, alone or inside a lo-hi range.
func exposes(ports []string, port int) bool {
	for _, p := range ports {
		lo, hi, isRange := strings.Cut(strings.TrimSuffix(p, "/tcp"), "-")
		if !isRange {
			hi = lo
		}
		a, errA := strconv.Atoi(lo)
		b, errB := strconv.Atoi(hi)
		if errA == nil && errB == nil && a <= port && port <= b {
			return true
		}
	}
	return false
}

func TestCatalogFamiliesMatchImages(t *testing.T) {
	c, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	stages := parseDockerfile(t, deviceFile)
	device := findStage(stages, "device")
	if device == nil {
		t.Fatalf("%s has no device target", deviceFile)
	}
	ports := exposed(device)
	matrix := list(get(loadCI(t), "jobs", "build-drivers", "strategy", "matrix", "include"))
	n := 0
	for _, p := range c.Printers {
		if p.Image == "" {
			continue
		}
		n++
		family, ok := strings.CutPrefix(p.Image, "pagewire-driver-")
		if !ok || family != p.ID {
			t.Errorf("printer %s: image %q is not pagewire-driver-%s", p.ID, p.Image, p.ID)
			continue
		}
		for _, name := range []string{family + "-full", "driver-" + family} {
			if findStage(stages, name) == nil {
				t.Errorf("printer %s: %s has no stage %s", p.ID, deviceFile, name)
			}
		}
		if !exposes(ports, p.Port) {
			t.Errorf("device target EXPOSE %v lacks catalog port %d of %s", ports, p.Port, p.ID)
		}
		if !slices.ContainsFunc(matrix, func(e any) bool {
			return str(get(e, "image")) == p.Image && str(get(e, "file")) == deviceFile && str(get(e, "target")) == "driver-"+family
		}) {
			t.Errorf("printer %s: no build-drivers matrix entry {image: %s, file: %s, target: driver-%s}", p.ID, p.Image, deviceFile, family)
		}
	}
	if n == 0 {
		t.Fatal("catalog has no driver images")
	}
	if len(matrix) != n {
		t.Errorf("build-drivers has %d matrix entries, the catalog %d driver images", len(matrix), n)
	}

	sim, _ := c.Printer("sim")
	want := []int{sim.Port}
	for _, s := range c.Scanners {
		if s.ID == "airsane" {
			want = append(want, s.Port)
		}
	}
	for _, p := range want {
		if p == 0 || !exposes(ports, p) {
			t.Errorf("device target EXPOSE %v lacks catalog port %d", ports, p)
		}
	}
}

// imageMatrix is every entry of the build and build-drivers matrices.
func imageMatrix(ci map[string]any) []any {
	return append(list(get(ci, "jobs", "build", "strategy", "matrix", "include")),
		list(get(ci, "jobs", "build-drivers", "strategy", "matrix", "include"))...)
}

func TestCITargets(t *testing.T) {
	ci := loadCI(t)
	matrix := imageMatrix(ci)
	if len(matrix) == 0 {
		t.Fatal("build jobs have no matrix")
	}
	for _, e := range matrix {
		file := str(get(e, "file"))
		if target := str(get(e, "target")); hasSourcesStage(t, file) && (target == "" || target == "sources") {
			t.Errorf("build matrix entry %v: %s ends with a sources stage, so it needs an explicit non-sources target", e, file)
		}
	}
	for _, job := range []string{"integration", "static", "indexes"} {
		n := 0
		for _, step := range list(get(ci, "jobs", job, "steps")) {
			file := str(get(step, "with", "file"))
			if file == "" || !hasSourcesStage(t, file) {
				continue
			}
			n++
			if target := str(get(step, "with", "target")); target == "" || target == "sources" {
				t.Errorf("%s step %q builds %s without an explicit non-sources target", job, str(get(step, "name")), file)
			}
		}
		if n == 0 {
			t.Errorf("%s job builds no device or driver image", job)
		}
	}
}

func TestCIMetaTags(t *testing.T) {
	tags := str(get(loadCI(t), "jobs", "build", "with", "meta-tags"))
	// type=sha,format=long gives sha-<commit>, which the sources job reads back as PUSHED_IMAGE.
	for _, want := range []string{"type=ref,event=branch", "type=semver,pattern={{version}}", "type=sha,format=long"} {
		if !strings.Contains(tags, want) {
			t.Errorf("build meta-tags lack %s", want)
		}
	}
}

func TestSourcesJobsKeepLatest(t *testing.T) {
	jobs, _ := get(loadCI(t), "jobs").(map[string]any)
	n := 0
	for name, job := range jobs {
		if str(get(job, "with", "target")) != "sources" {
			continue
		}
		n++
		if !strings.Contains(str(get(job, "with", "meta-flavor")), "latest=false") {
			t.Errorf("job %s builds target sources without meta-flavor latest=false", name)
		}
	}
	if n == 0 {
		t.Error("no CI job builds target sources")
	}
}

// expr strips the ${{ }} wrapper of a GitHub Actions expression.
func expr(s string) string {
	s = strings.TrimSpace(s)
	if in, ok := strings.CutPrefix(s, "${{"); ok {
		if in, ok = strings.CutSuffix(in, "}}"); ok {
			return strings.TrimSpace(in)
		}
	}
	return s
}

func lines(s string) []string {
	var out []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// A pushing run must never be cancelled between pushing images and pushing their sources,
// and sources must run for every pushed ref, even when one build leg failed.
func TestSourcesRunForEveryPush(t *testing.T) {
	ci := loadCI(t)
	if got, want := str(get(ci, "concurrency", "cancel-in-progress")), "${{ github.event_name == 'pull_request' }}"; got != want {
		t.Errorf("concurrency.cancel-in-progress = %q, want %q", got, want)
	}
	if got, want := expr(str(get(ci, "jobs", "sources", "if"))), "!cancelled() && github.event_name != 'pull_request' && "+renovateRef+" && needs.build.result != 'skipped'"; got != want {
		t.Errorf("sources if = %q, want %q", got, want)
	}
	tags := lines(str(get(ci, "jobs", "sources", "with", "meta-tags")))
	for _, want := range []string{
		"type=ref,event=branch,suffix=-sources",
		"type=semver,pattern={{version}},suffix=-sources",
		"type=semver,pattern={{major}}.{{minor}},suffix=-sources",
		"type=semver,pattern={{major}},suffix=-sources",
	} {
		if !slices.Contains(tags, want) {
			t.Errorf("sources meta-tags lack %s", want)
		}
	}
	args := lines(str(get(ci, "jobs", "sources", "with", "build-args")))
	for _, want := range []string{
		"VERSION=${{ needs.version.outputs.version }}",
		"SOURCES_LISTS=pushed",
		"PUSHED_IMAGE=" + str(get(ci, "jobs", "sources", "with", "meta-images")) + ":sha-${{ github.sha }}",
		"PUSHED_DIR=${{ matrix.pushed-dir }}",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("sources build-args %q lack %s", args, want)
		}
	}
	for _, job := range []string{"build", "build-drivers"} {
		if got, want := str(get(ci, "jobs", "sources", "with", "meta-images")), str(get(ci, "jobs", job, "with", "meta-images")); got != want {
			t.Errorf("sources meta-images %q, %s meta-images %q", got, job, want)
		}
		if slices.ContainsFunc(lines(str(get(ci, "jobs", job, "with", "build-args"))), func(l string) bool {
			return strings.HasPrefix(l, "SOURCES_LISTS=") || strings.HasPrefix(l, "PUSHED_IMAGE=")
		}) {
			t.Errorf("%s job passes SOURCES_LISTS or PUSHED_IMAGE; the image builds use the local defaults", job)
		}
	}
	// Each sources leg reads its package lists from the image of its own build leg: the device
	// image's from /usr/share/pagewire, a bundle's from /usr/share/pagewire/driver-<family>.
	var built []string
	for _, e := range imageMatrix(ci) {
		if hasSourcesStage(t, str(get(e, "file"))) {
			built = append(built, str(get(e, "image")))
		}
	}
	var legs []string
	for _, e := range list(get(ci, "jobs", "sources", "strategy", "matrix", "include")) {
		image, dir := str(get(e, "image")), str(get(e, "pushed-dir"))
		legs = append(legs, image)
		want := "/usr/share/pagewire"
		if family, ok := strings.CutPrefix(image, "pagewire-driver-"); ok {
			want += "/driver-" + family
		}
		if dir != want || str(get(e, "file")) != deviceFile {
			t.Errorf("sources leg %s: file %q pushed-dir %q, want %s and %s", image, str(get(e, "file")), dir, deviceFile, want)
		}
	}
	slices.Sort(built)
	slices.Sort(legs)
	if !slices.Equal(built, legs) {
		t.Errorf("sources legs %v, images built from a Dockerfile with a sources stage %v", legs, built)
	}
}

// ci-ok accepts a skipped sources job only on a pull request or a renovate/** run, which push nothing.
const ciOkSkipped = `skipped) test "${{ github.event_name }}" = pull_request || test "${{ startsWith(github.ref, 'refs/heads/renovate/') }}" = true ;;`

func TestCIOkSources(t *testing.T) {
	steps := list(get(loadCI(t), "jobs", "ci-ok", "steps"))
	var run []string
	for _, s := range steps {
		run = append(run, lines(str(get(s, "run")))...)
	}
	for _, want := range []string{
		`case "${{ needs.sources.result }}" in`,
		"success) ;;",
		ciOkSkipped,
		"*) exit 1 ;;",
	} {
		if !slices.Contains(run, want) {
			t.Errorf("ci-ok run lacks %q", want)
		}
	}
	for _, l := range run {
		if strings.HasPrefix(l, "skipped)") && l != ciOkSkipped {
			t.Errorf("ci-ok accepts a skipped sources job with %q", l)
		}
	}
}

var (
	globalArgRe   = regexp.MustCompile(`(?m)^ARG ([A-Z0-9_]+)=(\S+)`)
	renovateArgRe = regexp.MustCompile(`(?m)^ARG ([A-Z0-9_]+)=(\S+)[ \t]+# renovate:.*$`)
	commitRe      = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Upstreams are built by commit, so a moved tag cannot change what an image contains.
// Renovate's custom managers must still see every pin.
func TestUpstreamPinsAreCommits(t *testing.T) {
	var cfg struct {
		CustomManagers []struct {
			MatchStrings []string `json:"matchStrings"`
		} `json:"customManagers"`
	}
	if err := json.Unmarshal([]byte(read(t, "renovate.json")), &cfg); err != nil {
		t.Fatal(err)
	}
	var managers []*regexp.Regexp
	for _, m := range cfg.CustomManagers {
		for _, s := range m.MatchStrings {
			managers = append(managers, regexp.MustCompile(s))
		}
	}
	for _, file := range []string{deviceFile} {
		text := read(t, file)
		pins := renovateArgRe.FindAllStringSubmatch(text, -1)
		if len(pins) == 0 {
			t.Errorf("%s: no ARG pins with a renovate comment", file)
		}
		for _, p := range pins {
			if !commitRe.MatchString(p[2]) {
				t.Errorf("%s: ARG %s=%s is not a 40-hex commit", file, p[1], p[2])
			}
			n := 0
			for _, re := range managers {
				if re.MatchString(p[0] + "\n") {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%s: %d renovate custom managers match %q, want 1", file, n, p[0])
			}
		}
		for _, a := range globalArgRe.FindAllStringSubmatch(text, -1) {
			if strings.HasSuffix(a[1], "_VERSION") || strings.HasSuffix(a[1], "_COMMIT") {
				if !slices.ContainsFunc(pins, func(p []string) bool { return p[1] == a[1] }) {
					t.Errorf("%s: ARG %s has no renovate comment", file, a[1])
				}
			}
		}
	}
}

// Every apt-get update in a stage a shipped image is built from records the time before and
// after it, and lists-local copies those times beside each package list, so sources-fetch can
// fetch a version the live archive has since superseded from the snapshot of that time. Those
// stages install from the live archive: snapshots are only for apt-source-fetch.sh.
func TestAptSnapshotsRecorded(t *testing.T) {
	rec := regexp.MustCompile(`date -u \+%Y%m%dT%H%M%SZ >> /usr/share/pagewire/(driver-[a-z]+/)?apt-snapshots\.txt`)
	aptChange := regexp.MustCompile(`apt-get (update|install|upgrade)\b`)
	listCopy := regexp.MustCompile(`^COPY --from=(\S+) /usr/share/pagewire/(?:driver-[a-z]+/)?(source-packages|apt-snapshots)\.txt /lists/`)
	file := deviceFile
	stages := parseDockerfile(t, file)
	local := findStage(stages, "lists-local")
	if local == nil {
		t.Fatalf("%s: no lists-local stage", file)
	}
	copies := map[string]map[string]bool{}
	for _, l := range local.lines {
		if m := listCopy.FindStringSubmatch(l); m != nil {
			if copies[m[1]] == nil {
				copies[m[1]] = map[string]bool{}
			}
			copies[m[1]][m[2]] = true
		}
	}
	if len(copies) == 0 {
		t.Errorf("%s: lists-local copies no package lists", file)
	}
	shipped := map[string]bool{}
	for name, kinds := range copies {
		if !kinds["source-packages"] || !kinds["apt-snapshots"] {
			t.Errorf("%s: lists-local copies %v from %s, want both source-packages.txt and apt-snapshots.txt", file, kinds, name)
		}
		for s := findStage(stages, name); s != nil && !shipped[s.name]; s = findStage(stages, s.image) {
			shipped[s.name] = true
		}
	}
	for name := range shipped {
		for _, l := range findStage(stages, name).lines {
			first := aptChange.FindStringIndex(l)
			if first == nil {
				continue
			}
			if strings.Contains(l, "--snapshot") {
				t.Errorf("%s: stage %s: install from the live archive; snapshots are only for apt-source-fetch.sh: %s", file, name, strings.Join(strings.Fields(l), " "))
			}
			all := rec.FindAllStringIndex(l, -1)
			if len(all) < 2 || all[0][0] > first[0] || all[len(all)-1][0] < strings.LastIndex(l, "apt-get") {
				t.Errorf("%s: stage %s runs apt-get without recording the time before and after it: %s", file, name, strings.Join(strings.Fields(l), " "))
			}
		}
	}

	// A change to base's COPY or ENV inputs must rerun base's apt run with the families'.
	base := findStage(stages, "base")
	if base == nil {
		t.Fatalf("%s: no stage base", file)
	}
	apt := slices.IndexFunc(base.lines, func(l string) bool { return strings.Contains(l, "apt-get update") })
	if apt < 0 {
		t.Fatalf("%s stage base: no apt-get update", file)
	}
	for _, l := range base.lines[apt+1:] {
		if f := strings.Fields(l); len(f) > 0 && (f[0] == "COPY" || f[0] == "ENV") {
			t.Errorf("%s stage base: %q after the apt run. base: put COPY and ENV before the apt run, so a change to them reruns base's apt with the families' (CONTRIBUTING, Driver bundles and the cached base)", file, strings.TrimSpace(l))
		}
	}
}

// The sources stage reads its package lists either from the local final stages (the default)
// or, in CI, from the amd64 and arm64 images pushed for this commit.
func TestSourcesListSwitch(t *testing.T) {
	for _, file := range []string{deviceFile} {
		text := strings.ReplaceAll(read(t, file), "\\\n", " ")
		for _, want := range []string{
			`(?m)^ARG SOURCES_LISTS=local\s*$`,
			`(?m)^ARG PUSHED_IMAGE=scratch\s*$`,
			`(?m)^ARG PUSHED_DIR=/usr/share/pagewire\s*$`,
			`(?m)^FROM --platform=linux/amd64 \$\{PUSHED_IMAGE\} AS pushed-amd64\s*$`,
			`(?m)^FROM --platform=linux/arm64 \$\{PUSHED_IMAGE\} AS pushed-arm64\s*$`,
			`(?m)^FROM lists-\$\{SOURCES_LISTS\} AS lists\s*$`,
			`(?m)^COPY --from=pushed-amd64 \$\{PUSHED_DIR\}/source-packages.txt /lists/`,
			`(?m)^COPY --from=pushed-arm64 \$\{PUSHED_DIR\}/source-packages.txt /lists/`,
			`(?m)^COPY --from=lists /lists/ /sources/lists/\s*$`,
			`sort -u /sources/lists/\*`,
			`(?m)^COPY --from=pushed-amd64 \$\{PUSHED_DIR\}/apt-snapshots.txt /lists/snapshots/`,
			`(?m)^COPY --from=pushed-arm64 \$\{PUSHED_DIR\}/apt-snapshots.txt /lists/snapshots/`,
			`sh /usr/local/bin/apt-source-fetch.sh /sources/source-packages.txt /sources/lists/snapshots/\*`,
			`(?m)^COPY .*\b` + regexp.QuoteMeta(file) + `\b.* /sources/build/`,
		} {
			if !regexp.MustCompile(want).MatchString(text) {
				t.Errorf("%s: no line matching %s", file, want)
			}
		}
		stages := parseDockerfile(t, file)
		for _, name := range []string{"lists-local", "lists-pushed"} {
			if s := findStage(stages, name); s == nil || s.image != "scratch" {
				t.Errorf("%s: stage %s missing or not FROM scratch", file, name)
			}
		}
		// A global ARG is visible in a stage only after the stage declares it.
		if s := findStage(stages, "lists-pushed"); s != nil && !slices.ContainsFunc(s.lines, func(l string) bool { return strings.TrimSpace(l) == "ARG PUSHED_DIR" }) {
			t.Errorf("%s: stage lists-pushed does not declare ARG PUSHED_DIR", file)
		}
	}
}

// Ubuntu source packages are downloaded only through images/apt-source-fetch.sh, which each
// stage that downloads them COPYs and runs: it falls back to the recorded snapshots, because a
// superseded version is gone from the live Sources index while the snapshot of its build keeps it.
func TestAptSourceFetchShared(t *testing.T) {
	const script = "images/apt-source-fetch.sh"
	text := read(t, script)
	for _, want := range []string{
		`(?m)^set -eu$`,
		`(?m)^apt-get .*\bupdate$`,
		`\bsort -ru\b`,
		`apt-get .*\bupdate --snapshot \S+`,
		`apt-get .*\bsource --snapshot \S+ --only-source --download-only`,
		`Acquire::Retries=`,
		`in no recorded snapshot`,
	} {
		if !regexp.MustCompile(want).MatchString(text) {
			t.Errorf("%s: no line matching %s", script, want)
		}
	}
	for file, names := range map[string][]string{
		deviceFile: {"sane-desc", "sources-fetch"},
	} {
		stages := parseDockerfile(t, file)
		for _, s := range stages {
			for _, l := range s.lines {
				// Comments may name the command; only instructions count.
				if !strings.HasPrefix(strings.TrimSpace(l), "#") && strings.Contains(l, "apt-get source") {
					t.Errorf("%s: stage %s runs apt-get source itself, not through %s", file, s.name, script)
				}
			}
		}
		for _, name := range names {
			s := findStage(stages, name)
			if s == nil {
				t.Errorf("%s: no stage %s", file, name)
				continue
			}
			text := strings.Join(s.lines, "\n")
			for _, want := range []string{
				`(?m)^COPY ` + regexp.QuoteMeta(script) + ` /usr/local/bin/\s*$`,
				`(?m)^RUN .*\bsh /usr/local/bin/apt-source-fetch\.sh \S+ \S*snapshots`,
			} {
				if !regexp.MustCompile(want).MatchString(text) {
					t.Errorf("%s: stage %s has no line matching %s", file, name, want)
				}
			}
		}
	}
}

// Each device image and driver bundle says where its corresponding source is: a SOURCES file
// and a label naming <image>:<version without v>-sources, the tag the sources job publishes.
// A bundle (FROM scratch) carries the label; its <family>-full stage writes the files into
// /usr/share/pagewire/driver-<family>/, the directory the bundle ships.
func TestSourcesReference(t *testing.T) {
	ci := loadCI(t)
	prefix, ok := strings.CutSuffix(str(get(ci, "jobs", "build", "with", "meta-images")), "${{ matrix.image }}")
	if !ok {
		t.Fatal("build meta-images does not end with ${{ matrix.image }}")
	}
	ref := prefix + "${IMAGE}:${VERSION#v}-sources"
	n := 0
	for _, e := range imageMatrix(ci) {
		file, target, image := str(get(e, "file")), str(get(e, "target")), str(get(e, "image"))
		if !hasSourcesStage(t, file) {
			continue
		}
		n++
		stages := parseDockerfile(t, file)
		args := []string{"ARG VERSION", "ARG IMAGE=" + image, "ARG SOURCES_REF=" + ref}
		has := func(name string, want ...string) *stage {
			s := findStage(stages, name)
			if s == nil {
				t.Errorf("%s: no stage %s", file, name)
				return nil
			}
			for _, w := range want {
				if !slices.ContainsFunc(s.lines, func(l string) bool { return strings.TrimSpace(l) == w }) {
					t.Errorf("%s stage %s: no line %q", file, name, w)
				}
			}
			return s
		}
		has(target, append(args, `LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"`)...)
		files, dir := target, "/usr/share/pagewire/"
		if family, ok := strings.CutPrefix(target, "driver-"); ok {
			files, dir = family+"-full", dir+target+"/"
		}
		if s := has(files, append(args, "COPY NOTICE THIRD_PARTY_NOTICES.md "+dir)...); s != nil && !slices.ContainsFunc(s.lines, func(l string) bool {
			return strings.HasPrefix(l, "RUN ") && strings.Contains(l, `"${SOURCES_REF}" > `+dir+"SOURCES")
		}) {
			t.Errorf("%s stage %s: no RUN writing \"${SOURCES_REF}\" to %sSOURCES", file, files, dir)
		}
	}
	if n != 6 {
		t.Errorf("%d build matrix entries with a sources stage, want 6 (device and five drivers)", n)
	}
}

// renovateRef keeps ci.yml runs on renovate/** branches (dispatched by indexes.yml) from publishing.
const renovateRef = "!startsWith(github.ref, 'refs/heads/renovate/')"

// Runs on renovate/** build and test everything but push no images and no sources.
func TestRenovateRunsDoNotPush(t *testing.T) {
	ci := loadCI(t)
	for _, job := range []string{"build-drivers", "build"} {
		if got, want := expr(str(get(ci, "jobs", job, "with", "push"))), "github.event_name != 'pull_request' && "+renovateRef; got != want {
			t.Errorf("%s push = %q, want %q", job, got, want)
		}
	}
	// The device image pins the bundles this run pushed, and only a pushing run has any.
	if !slices.ContainsFunc(list(get(ci, "jobs", "driver-lock", "steps")), func(s any) bool {
		return expr(str(get(s, "env", "PUSH"))) == "github.event_name != 'pull_request' && "+renovateRef
	}) {
		t.Errorf("driver-lock has no step with env PUSH = the build push condition")
	}
	if got, want := expr(str(get(ci, "jobs", "sources", "if"))), "!cancelled() && github.event_name != 'pull_request' && "+renovateRef+" && needs.build.result != 'skipped'"; got != want {
		t.Errorf("sources if = %q, want %q", got, want)
	}
	// indexes.yml dispatches ci.yml; the key's value is null, so check the key.
	if on, _ := get(ci, "on").(map[string]any); on == nil {
		t.Error("ci.yml has no on map")
	} else if _, ok := on["workflow_dispatch"]; !ok {
		t.Error("ci.yml on lacks workflow_dispatch, which indexes.yml uses to start CI on its commit")
	}
}

func stepsBuilding(steps []any, file, target string) int {
	n := 0
	for _, s := range steps {
		if str(get(s, "with", "file")) == file && str(get(s, "with", "target")) == target {
			n++
		}
	}
	return n
}

// The driver and SANE indexes are generated from the images: CI checks them, and indexes.yml
// regenerates them on Renovate branches.
func TestIndexJob(t *testing.T) {
	ci := loadCI(t)
	steps := list(get(ci, "jobs", "indexes", "steps"))
	if stepsBuilding(steps, deviceFile, "driver-index") != 1 || stepsBuilding(steps, deviceFile, "sane-index") != 1 {
		t.Errorf("ci.yml indexes job does not build driver-index and sane-index from %s", deviceFile)
	}
	// Drift from an Ubuntu package update blocks merges, never image publishing.
	if !slices.Contains(list(get(ci, "jobs", "ci-ok", "needs")), any("indexes")) {
		t.Error("ci-ok needs lacks indexes")
	}
	if slices.Contains(list(get(ci, "jobs", "build", "needs")), any("indexes")) {
		t.Error("build needs indexes; drift must not stop main or a tag from publishing")
	}
	var okRun []string
	for _, s := range list(get(ci, "jobs", "ci-ok", "steps")) {
		okRun = append(okRun, lines(str(get(s, "run")))...)
	}
	if !slices.Contains(okRun, `test "${{ needs.indexes.result }}" = success`) {
		t.Error("ci-ok does not test needs.indexes.result")
	}
	// Caches are scoped by ref: only main writes, every other ref restores main's.
	n := 0
	for _, s := range steps {
		with, _ := get(s, "with").(map[string]any)
		if to, ok := with["cache-to"]; ok {
			n++
			if !strings.Contains(str(to), "refs/heads/main") {
				t.Errorf("indexes step %q writes its cache from any ref: %q", str(get(s, "name")), str(to))
			}
		}
	}
	if n == 0 {
		t.Error("indexes job has no cache-to")
	}

	stages := parseDockerfile(t, deviceFile)
	for _, target := range []string{"driver-index", "sane-index"} {
		if findStage(stages, target) == nil {
			t.Errorf("%s: no stage %s", deviceFile, target)
		}
	}
	if last := stages[len(stages)-1].name; last != "sources" {
		t.Errorf("%s: last stage %q, want sources (the default target)", deviceFile, last)
	}

	// Each <family>-full dumps its list with the app's PPD_DIRS, so the dump follows that ENV line.
	targets := 0
	for _, e := range list(get(ci, "jobs", "build-drivers", "strategy", "matrix", "include")) {
		family, ok := strings.CutPrefix(str(get(e, "target")), "driver-")
		if str(get(e, "file")) != deviceFile || !ok {
			continue
		}
		targets++
		target := family + "-full"
		s := findStage(stages, target)
		if s == nil {
			t.Errorf("%s: no stage %s", deviceFile, target)
			continue
		}
		env := slices.IndexFunc(s.lines, func(l string) bool {
			l = strings.TrimSpace(l)
			return strings.HasPrefix(l, "ENV ") && strings.Contains(l, "PPD_DIRS=")
		})
		dump := slices.IndexFunc(s.lines, func(l string) bool {
			l = strings.TrimSpace(l)
			return strings.HasPrefix(l, "RUN ") && strings.Contains(l, "drivers > /usr/share/pagewire/driver-"+family+"/drivers.txt")
		})
		switch {
		case env < 0 || dump < 0:
			t.Errorf("%s stage %s: needs an ENV ... PPD_DIRS= line and a RUN dumping drivers to /usr/share/pagewire/driver-%s/drivers.txt", deviceFile, target, family)
		case dump < env:
			t.Errorf("%s stage %s: the drivers.txt dump runs before the ENV ... PPD_DIRS= line", deviceFile, target)
		}
	}
	if targets != 5 {
		t.Errorf("%d build-drivers matrix entries, want 5", targets)
	}

	var wf map[string]any
	if err := yaml.Unmarshal([]byte(read(t, ".github/workflows/indexes.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	branches := list(get(wf, "on", "push", "branches"))
	if !slices.Contains(branches, any("renovate/**")) {
		t.Errorf("indexes.yml push branches %v lack renovate/**", branches)
	}
	// The index paths catch Renovate rebases, which drop the regeneration commit. The generators use
	// only the standard library, so go.mod and go.sum cannot change an index.
	paths := list(get(wf, "on", "push", "paths"))
	for _, want := range []string{"images/**", "tools/**", "internal/catalog/drivers.tsv.gz", "internal/catalog/sane-usb.tsv"} {
		if !slices.Contains(paths, any(want)) {
			t.Errorf("indexes.yml push paths lack %s", want)
		}
	}
	for _, bad := range []string{"go.mod", "go.sum"} {
		if slices.Contains(paths, any(bad)) {
			t.Errorf("indexes.yml push paths list %s", bad)
		}
	}
	if on, _ := get(wf, "on").(map[string]any); on == nil {
		t.Error("indexes.yml has no on map")
	} else if _, ok := on["workflow_dispatch"]; !ok {
		t.Error("indexes.yml on lacks workflow_dispatch")
	}
	if p, _ := get(wf, "permissions").(map[string]any); len(p) != 1 || str(p["contents"]) != "read" {
		t.Errorf("indexes.yml workflow permissions %v, want contents: read", p)
	}
	jobs, _ := get(wf, "jobs").(map[string]any)
	if len(jobs) != 1 {
		t.Fatalf("indexes.yml has %d jobs, want 1", len(jobs))
	}
	for name, job := range jobs {
		if p, _ := get(job, "permissions").(map[string]any); len(p) != 2 || str(p["contents"]) != "write" || str(p["actions"]) != "write" {
			t.Errorf("indexes.yml job %s permissions %v, want exactly contents: write and actions: write", name, p)
		}
		if !strings.Contains(str(get(job, "if")), "refs/heads/renovate/") {
			t.Errorf("indexes.yml job %s if %q does not limit it to renovate/** branches", name, str(get(job, "if")))
		}
		var cfg struct {
			GitIgnoredAuthors []string `json:"gitIgnoredAuthors"`
		}
		if err := json.Unmarshal([]byte(read(t, "renovate.json")), &cfg); err != nil {
			t.Fatal(err)
		}
		dispatch := false
		for _, s := range list(get(job, "steps")) {
			run := str(get(s, "run"))
			for _, l := range lines(run) {
				if strings.Contains(l, "git push") && (strings.Contains(l, "--force") || strings.Contains(l+" ", " -f ")) {
					t.Errorf("indexes.yml force-pushes: %q", l)
				}
			}
			if !strings.Contains(run, "gh workflow run ci.yml --ref") {
				continue
			}
			dispatch = true
			// Renovate keeps rebasing a branch whose extra commits come from ignored authors.
			m := regexp.MustCompile(`user\.email\s+['"]?([^'"\s]+)`).FindStringSubmatch(run)
			if m == nil {
				t.Error("indexes.yml commit step sets no git user.email")
			} else if !slices.Contains(cfg.GitIgnoredAuthors, m[1]) {
				t.Errorf("indexes.yml commits as %s, which renovate.json gitIgnoredAuthors %v lacks", m[1], cfg.GitIgnoredAuthors)
			}
		}
		if !dispatch {
			t.Error("indexes.yml has no step running gh workflow run ci.yml --ref")
		}
	}
}

func TestE2EScript(t *testing.T) {
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal([]byte(read(t, "ui/package.json")), &pkg); err != nil {
		t.Fatal(err)
	}
	if e2e := pkg.Scripts["e2e"]; !strings.HasPrefix(e2e, "PAGEWIRE_E2E=1 ") {
		t.Errorf("ui/package.json e2e script %q does not start with PAGEWIRE_E2E=1", e2e)
	}
}

func TestConsoleAllowlistEmpty(t *testing.T) {
	text := read(t, "ui/e2e/harness.ts")
	decl := regexp.MustCompile(`(?m)^\s*(export\s+)?const\s+consoleAllowlist\b[^=]*=\s*(.*)$`).FindAllStringSubmatch(text, -1)
	if len(decl) != 1 {
		t.Fatalf("ui/e2e/harness.ts declares consoleAllowlist %d times, want 1", len(decl))
	}
	if v := strings.TrimSpace(decl[0][2]); v != "[];" && v != "[]" {
		t.Errorf("consoleAllowlist = %s, want []", v)
	}
	if regexp.MustCompile(`consoleAllowlist\s*\.\s*(push|unshift|splice)\b`).MatchString(text) {
		t.Error("ui/e2e/harness.ts adds entries to consoleAllowlist")
	}
}

// The fork gate (AGENTS.md, "Fork gate") is applied and tested in pappl-base, every
// <family>-full checks that its application resolves the gated calls to it, and farm-check
// checks it again on each application as the device image's farm resolves it.
func TestForkGate(t *testing.T) {
	stages := parseDockerfile(t, deviceFile)
	has := func(s *stage, sub ...string) bool {
		return slices.ContainsFunc(s.lines, func(l string) bool {
			for _, w := range sub {
				if !strings.Contains(l, w) {
					return false
				}
			}
			return true
		})
	}
	base := findStage(stages, "pappl-base")
	if base == nil {
		t.Fatalf("%s: no stage pappl-base", deviceFile)
	}
	for _, want := range []string{
		"patch -p1 < /src/pappl-retrofit-fork-gate.patch",
		"-lpappl-retrofit",            // the gated self-test build
		"/tmp/fork-gate-test-ungated", // the ungated one
		"/src/check-fork-gate.sh",
	} {
		if !has(base, want) {
			t.Errorf("%s stage pappl-base: no line with %q", deviceFile, want)
		}
	}
	check := findStage(stages, "farm-check")
	if check == nil {
		t.Fatalf("%s: no stage farm-check", deviceFile)
	}
	for family, app := range families(t) {
		s := findStage(stages, family+"-full")
		if s == nil {
			t.Errorf("%s: no stage %s-full", deviceFile, family)
			continue
		}
		if !has(s, "ARG APP="+app) || !has(s, `check-fork-gate.sh "/usr/local/bin/${APP}"`) {
			t.Errorf("%s stage %s-full: does not run check-fork-gate.sh on /usr/local/bin/%s", deviceFile, family, app)
		}
		if !has(check, "check-fork-gate.sh", app) {
			t.Errorf("%s stage farm-check: does not run check-fork-gate.sh on %s", deviceFile, app)
		}
	}
}

// The filter chain patch (AGENTS.md, "Filter chain") is applied in pappl-base and its
// self-test runs there against the patched library and against cfFilterChain() itself.
func TestFilterChainPatch(t *testing.T) {
	base := findStage(parseDockerfile(t, deviceFile), "pappl-base")
	if base == nil {
		t.Fatalf("%s: no stage pappl-base", deviceFile)
	}
	for _, want := range []string{
		"patch -p1 < /src/pappl-retrofit-filter-reap.patch",
		"-DRUN_CHAIN=_prFilterChain", // the patched self-test build
		"-DRUN_CHAIN=cfFilterChain",  // the unpatched one
	} {
		if !slices.ContainsFunc(base.lines, func(l string) bool { return strings.Contains(l, want) }) {
			t.Errorf("%s stage pappl-base: no line with %q", deviceFile, want)
		}
	}
}

// The device image starts s6 through its init as uid 65532, ships only after farm-check passed,
// and every bundle records the exact base versions it was built against, which farm-check
// compares with the device image's base.
func TestDeviceStage(t *testing.T) {
	stages := parseDockerfile(t, deviceFile)
	trimmed := func(s *stage) []string {
		var out []string
		for _, l := range s.lines {
			out = append(out, strings.TrimSpace(l))
		}
		return out
	}
	contains := func(name, sub string) bool {
		s := findStage(stages, name)
		return s != nil && slices.ContainsFunc(s.lines, func(l string) bool {
			return !strings.HasPrefix(strings.TrimSpace(l), "#") && strings.Contains(l, sub)
		})
	}
	device := findStage(stages, "device")
	if device == nil {
		t.Fatalf("%s: no stage device", deviceFile)
	}
	for _, want := range []string{
		`ENTRYPOINT ["/usr/local/lib/pagewire/init"]`,
		"USER ${NONROOT_UID}:${NONROOT_UID}",
		`LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"`,
		"COPY --from=farm-check /ok /usr/share/pagewire/farm-checked",
	} {
		if !slices.Contains(trimmed(device), want) {
			t.Errorf("%s stage device: no line %q", deviceFile, want)
		}
	}
	if device.image != "device-nofarm" {
		t.Errorf("%s stage device is FROM %s, want device-nofarm", deviceFile, device.image)
	}
	for family := range families(t) {
		if !contains(family+"-full", "> /usr/share/pagewire/driver-"+family+"/base-pins.txt") {
			t.Errorf("%s stage %s-full: does not write /usr/share/pagewire/driver-%s/base-pins.txt", deviceFile, family, family)
		}
	}
	if !contains("farm-check", "base-pins.txt") {
		t.Errorf("%s stage farm-check: does not compare the bundles' base-pins.txt with the image", deviceFile)
	}
	if !contains("device-nofarm", "/etc/pagewire/s6/tpl/*") || !contains("device-nofarm", "^IFS= read -r") {
		t.Errorf("%s stage device-nofarm: no RUN that runs each template's IFS= read -r lines from /etc/pagewire/s6/tpl/* on env files in Go's format", deviceFile)
	}
}

// The device image's go stage builds the same binary as the panel's, without the UI.
func TestDeviceGoStageMatchesPanel(t *testing.T) {
	// body drops the comment and blank lines before the next FROM, which belong to that stage.
	body := func(file string) []string {
		s := findStage(parseDockerfile(t, file), "go")
		if s == nil {
			t.Fatalf("%s: no stage go", file)
		}
		out := append([]string{"FROM " + s.image}, s.lines...)
		for len(out) > 0 {
			if l := strings.TrimSpace(out[len(out)-1]); l != "" && !strings.HasPrefix(l, "#") {
				break
			}
			out = out[:len(out)-1]
		}
		return out
	}
	panel, dev := body("Dockerfile"), body(deviceFile)
	i := slices.Index(panel, "COPY --from=ui /src/ui/dist ./ui/dist")
	if i < 0 {
		t.Fatal("Dockerfile stage go: no COPY --from=ui /src/ui/dist ./ui/dist")
	}
	want := slices.Concat(panel[:i], []string{
		"# The agent serves no UI; .dockerignore drops ui/dist, and ui/embed.go needs the directory to compile.",
		"RUN mkdir -p ui/dist && touch ui/dist/.keep",
	}, panel[i+1:])
	if !slices.Equal(dev, want) {
		t.Errorf("%s stage go differs from the panel's:\n got %q\nwant %q", deviceFile, dev, want)
	}
}

// The s6 run scripts the device image ships (C3): event waits only, and a template reads
// each value with one whole IFS= read -r line from its env/ file, which Go writes with a
// trailing newline (internal/s6 WriteService).
func TestS6Templates(t *testing.T) {
	const dir = "images/device/s6"
	for _, kind := range []string{services.KindIPPUSB, services.KindPrinterApp, services.KindAirSane, services.KindSimPrinter} {
		read(t, dir+"/tpl/"+kind)
	}
	for _, name := range []string{"dbus", "avahi", "agent"} {
		read(t, dir+"/"+name+"/run")
	}
	read(t, dir+"/init")
	banned := regexp.MustCompile(`\b(eval|sleep|while|until)\b|avahi-daemon -c`)
	envRead := regexp.MustCompile(`^IFS= read -r ([A-Z_]+) < env/([A-Z_]+)$`)
	err := fs.WalkDir(os.DirFS(root), dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		text := read(t, path)
		if m := banned.FindString(text); m != "" {
			t.Errorf("%s: contains %q; s6 scripts wait on events only", path, m)
		}
		l := strings.Split(text, "\n")
		if len(l) < 2 || l[0] != "#!/bin/sh" || l[1] != "set -eu" {
			t.Errorf("%s: does not start with #!/bin/sh and set -eu", path)
		}
		for _, line := range l {
			if !strings.Contains(line, "env/") {
				continue
			}
			if m := envRead.FindStringSubmatch(line); m == nil || m[1] != m[2] {
				t.Errorf("%s: %q; read each value with one line IFS= read -r VAR < env/VAR", path, line)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The deploy/compose layouts (A12, A2): the panel without capabilities, engine
// socket or published UI; the device as uid 65532 without capabilities, with USB
// through the read-only node tree, the cgroup rule and the udev group.
func TestComposeStatic(t *testing.T) {
	files, err := fs.Glob(os.DirFS(root), "deploy/compose/*.yaml")
	if err != nil || len(files) < 3 {
		t.Fatalf("deploy/compose layouts %v, %v; want host, ports and macvlan", files, err)
	}
	strs := func(v any) []string {
		var out []string
		for _, e := range list(v) {
			out = append(out, str(e))
		}
		return out
	}
	hardened := func(file, name string, svc any, user string) {
		if got := str(get(svc, "user")); got != user {
			t.Errorf("%s %s: user %q, want %q", file, name, got, user)
		}
		if b, _ := get(svc, "read_only").(bool); !b {
			t.Errorf("%s %s: read_only is not true", file, name)
		}
		if got := strs(get(svc, "cap_drop")); !slices.Equal(got, []string{"ALL"}) {
			t.Errorf("%s %s: cap_drop %v, want [ALL]", file, name, got)
		}
		if get(svc, "cap_add") != nil {
			t.Errorf("%s %s: has cap_add", file, name)
		}
		if b, _ := get(svc, "privileged").(bool); b {
			t.Errorf("%s %s: privileged", file, name)
		}
		if !slices.Contains(strs(get(svc, "security_opt")), "no-new-privileges:true") {
			t.Errorf("%s %s: security_opt lacks no-new-privileges:true", file, name)
		}
	}
	for _, file := range files {
		var c map[string]any
		if err := yaml.Unmarshal([]byte(read(t, file)), &c); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		panel, device := get(c, "services", "panel"), get(c, "services", "device")
		if panel == nil || device == nil {
			t.Errorf("%s: want services panel and device", file)
			continue
		}
		hardened(file, "panel", panel, "65532:65532")
		for _, v := range strs(get(panel, "volumes")) {
			if strings.Contains(v, ".sock") {
				t.Errorf("%s panel: mounts an engine socket: %s", file, v)
			}
		}
		for _, p := range strs(get(panel, "ports")) {
			if p != "127.0.0.1:8081:8081" {
				t.Errorf("%s panel: publishes %s; only the agent endpoint 127.0.0.1:8081:8081 may be published", file, p)
			}
		}
		hardened(file, "device", device, "65532:65532")
		if g := strs(get(device, "group_add")); len(g) != 1 || !strings.HasPrefix(g[0], "${PAGEWIRE_USB_GID:?") {
			t.Errorf("%s device: group_add %v, want the PAGEWIRE_USB_GID udev group", file, g)
		}
		usb := false
		for _, v := range strs(get(device, "volumes")) {
			if strings.HasPrefix(v, "/dev/") {
				if v != "/dev/bus/usb:/dev/bus/usb:ro" {
					t.Errorf("%s device: mounts %s; the only host path is /dev/bus/usb:/dev/bus/usb:ro", file, v)
				}
				usb = true
			}
		}
		if !usb {
			t.Errorf("%s device: does not mount /dev/bus/usb:/dev/bus/usb:ro", file)
		}
		if got := strs(get(device, "device_cgroup_rules")); !slices.Equal(got, []string{"c 189:* rw"}) {
			t.Errorf("%s device: device_cgroup_rules %v, want [c 189:* rw]", file, got)
		}
		if get(device, "devices") != nil {
			t.Errorf("%s device: has devices; USB goes through the cgroup rule", file)
		}
		if !slices.ContainsFunc(strs(get(device, "tmpfs")), func(m string) bool { return m == "/run" || strings.HasPrefix(m, "/run:") }) {
			t.Errorf("%s device: /run is not a tmpfs", file)
		}
	}
}

// Scripts wait on events (C7): no sleep, and no while or until loop.
func TestNoPollingScripts(t *testing.T) {
	files := []string{"test/integration/static.sh", "test/k8s-hotplug/spike.sh"}
	err := fs.WalkDir(os.DirFS(root), "images/device/s6", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sleep := regexp.MustCompile(`\bsleep\b`)
	// A loop keyword where a command starts; "--until" or "wait until" in prose does not match.
	loop := regexp.MustCompile(`(^|[;&|({]|\b(do|then|else))\s*(while|until)\s`)
	for _, f := range files {
		for i, line := range strings.Split(read(t, f), "\n") {
			if sleep.MatchString(line) || loop.MatchString(line) {
				t.Errorf("%s:%d: %q; scripts wait on an event with one deadline (timeout N), never in a loop or a sleep", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}

// Every kept poll is declared (C9): a ticker, Tick or Sleep in shipped Go code,
// or anywhere in the integration test, carries a shortcut: comment on its line
// or within the three lines above, and the UI uses no setInterval. Unit tests
// are out of scope.
func TestPollsDeclared(t *testing.T) {
	timer := regexp.MustCompile(`\btime\.(NewTicker|Tick|Sleep)\(`)
	var sites []string
	check := func(p string) {
		lines := strings.Split(read(t, p), "\n")
		for i, line := range lines {
			if !timer.MatchString(line) {
				continue
			}
			sites = append(sites, p)
			declared := false
			for j := max(0, i-3); j <= i; j++ {
				declared = declared || strings.Contains(lines[j], "shortcut:")
			}
			if !declared {
				t.Errorf("%s:%d: %q has no shortcut: comment on its line or the three above; say why it polls and what would make it reactive, and list it in AGENTS.md", p, i+1, strings.TrimSpace(line))
			}
		}
	}
	for _, dir := range []string{"cmd", "internal", "tools", "test/integration"} {
		err := fs.WalkDir(os.DirFS(root), dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
				return err
			}
			if dir != "test/integration" && strings.HasSuffix(p, "_test.go") {
				return nil
			}
			check(p)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("declared polls: %v", slices.Compact(sites))
	err := fs.WalkDir(os.DirFS(root), "ui/src", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !slices.Contains([]string{".ts", ".tsx"}, path.Ext(p)) || strings.Contains(p, ".test.") {
			return err
		}
		if strings.Contains(read(t, p), "setInterval(") {
			t.Errorf("%s calls setInterval; wait on an event (C9)", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
