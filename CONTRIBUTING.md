# Contributing

Bug reports and pull requests are welcome. For a security problem, follow `SECURITY.md` instead of opening an issue.

## Set up

Install [mise](https://mise.jdx.dev), then run `mise install` in the repository. It installs the pinned Go, Bun and lint tools from `mise.toml` and `mise.lock`. The Go build also needs the C headers for libjpeg and libpng:

```sh
sudo apt-get install -y --no-install-recommends pkg-config libjpeg-turbo8-dev libpng-dev
```

Run the tools through `mise x --` so the pinned versions apply.

## Run the tests

Go, from the repository root:

```sh
mise x -- go vet ./...
mise x -- golangci-lint run
mise x -- go test -race -count=1 ./...
mise x -- go run ./cmd/pagewire validate examples/pagewire.yaml examples/simulated.yaml
```

UI, in `ui/`:

```sh
bun install --frozen-lockfile
bun run gen && bun run typecheck && bun run lint && bun run test && bun run build
```

Browser tests run the real binary with the simulated backend. Install the browser once, then run them in `ui/`:

```sh
bunx playwright-core install chromium-headless-shell
bun run e2e
```

The integration tests run the real daemons in Docker, and `test/integration/README.md` has the steps:

- `TestDevicePod` runs the device image alone against a fake panel. It pulls the ps driver bundle from a local registry (`registry:3` on 127.0.0.1:5000), so the steps push the bundle there and write its digest into `test/integration/drivers.lock`.
- `TestStaticLayout` (`bash test/integration/static.sh host` or `ports`, build tags `integration,static`) runs a layout of `deploy/compose` with the locally built panel and device images, restarts both containers and checks their hardening. CI runs it against Docker and rootful Podman.

`test/k8s-hotplug/spike.sh` checks on a throwaway kind cluster that a restarted device container sees a USB node created after it started. It runs only where such a cluster is fine, never in CI; its README records the last result.

Kubernetes manifests and workflows:

```sh
mise x -- kustomize build deploy/base | mise x -- kubeconform -strict -summary -kubernetes-version 1.37.0 -
mise x -- kustomize build deploy/device | mise x -- kubeconform -strict -summary -kubernetes-version 1.37.0 -
mise x -- kubeconform -strict -summary -kubernetes-version 1.37.0 deploy/examples/*.yaml
mise x -- kube-linter lint deploy/base deploy/device
mise x -- actionlint
```

The driver index (`internal/catalog/drivers.tsv.gz`) and the SANE index (`internal/catalog/sane-usb.tsv`) are generated from `images/device/Dockerfile` and committed; the dispatcher embeds them. Regenerate both after you change `images/` or `tools/driverindex`/`tools/saneindex`:

```sh
docker buildx build -f images/device/Dockerfile --target driver-index -o type=local,dest=.cache/idx/driver-index .
docker buildx build -f images/device/Dockerfile --target sane-index -o type=local,dest=.cache/idx/sane-index .
cp .cache/idx/driver-index/drivers.tsv.gz .cache/idx/sane-index/sane-usb.tsv internal/catalog/
```

This builds all five driver families and the device image's base, so the first run takes a while. CI's `indexes` job builds the same targets for linux/amd64 and compares the content (the gzip bytes may differ). Generate on amd64 when you can; if your arm64 build and CI disagree, use CI's files.

The images install Ubuntu packages without pinning them, so an Ubuntu update to a driver or SANE package can make the `indexes` job fail on any branch, `main` included, without a change in the repository. The job's error says so. To fix it, download the `indexes` artifact from the failed run (or run the commands above), copy `driver-index/drivers.tsv.gz` and `sane-index/sane-usb.tsv` into `internal/catalog/`, and open a pull request with both files, for example as `chore(catalog): regenerate driver and SANE indexes`. Until it merges, pull requests cannot pass `ci-ok`; images from `main` and tags still publish.

On `renovate/**` branches you do not need to do this: the Indexes workflow (`.github/workflows/indexes.yml`) regenerates both files, commits them as `github-actions[bot]` and starts CI on that commit. When Renovate rebases the branch, the rebase drops that commit, and the push starts the workflow again. CI runs on `renovate/**` branches never push images or `-sources` images.

## Driver bundles and the cached base

A driver bundle (`pagewire-driver-<family>`) holds only the files its `<family>-full` stage adds over the `base` stage of `images/device/Dockerfile`, and the device image uses it over its own `base`. Some family packages depend on an exact version of a `base` package. Today these are hplip (libhpmud0, libsane-hpaio and libglib2.0-0t64) and legacy (libcups2t64). Every build runs a plain `apt-get update` against the live Ubuntu archive, with normal layer caching. When a family's apt layer reruns on a cached base apt layer that is older than an Ubuntu update of hplip, glib or cups, apt upgrades the `base` package inside the family stage, and `driverfarm delta` fails with "<family>-full changed files of base". Cups and glib get security updates several times a year, so expect this now and then.

What reruns a family's apt layer on a cached base apt layer:

- an edit to the family's package line, yours or a Renovate hplip bump;
- an edit to the links RUN or the package-list RUN of `base`, the two steps after its apt run;
- a cache that kept base's apt layer but lost the family's.

Everything else that changes `base` sits above its apt RUN and reruns that too: the `ubuntu:26.04` digest, a PAPPL or pappl-retrofit bump, a patch edit, the ENV. Keep new COPY and ENV lines of `base` above its apt RUN; `TestAptSnapshotsRecorded` checks it.

The rule: after editing `base` or a `<family>-full` package line, rebuild `base` and every stage built from it without their cache:

```sh
docker buildx build --no-cache-filter base,ps-full,hplip-full,gutenprint-full,ghostscript-full,legacy-full,device-nofarm ...
```

Naming `base` alone is not enough: BuildKit still reuses a cached `<family>-full` or `device-nofarm` stage that was built on the older `base`, and `driverfarm delta` fails all the same. The top of `images/device/Dockerfile` keeps the same list.

When it fails anyway: locally build again with that `--no-cache-filter` list; in CI delete the GitHub Actions caches of the failing scopes (`gh cache list`, then `gh cache delete <key>`) and re-run the workflow. Renovate's next `ubuntu:26.04` digest update also rebuilds `base`.

Across builds, `farm-check` (part of every device image build) compares each bundle's `/usr/share/pagewire/driver-<family>/base-pins.txt`, the exact versions its packages need, with the packages of the device image's `base`. A failure there means the device image and the bundle came from base layers of different cache states. The same fix applies, to the scopes `pagewire-device` and `pagewire-driver-<family>`.

To list a family's couplings, build its full stage and read the file:

```sh
docker buildx build --load -f images/device/Dockerfile --target hplip-full -t pw-hplip-full .
docker run --rm --network none --entrypoint cat pw-hplip-full /usr/share/pagewire/driver-hplip/base-pins.txt
```

## Generated code

If you change a type in `internal/config` or `internal/apitypes`, regenerate the schemas and the UI's Zod code in the same commit:

```sh
UPDATE_SCHEMA=1 mise x -- go test ./internal/schema
(cd ui && bun run gen)
```

`AGENTS.md` lists the project's rules, for example that Go code never starts processes.

## Commits and pull requests

- Write [Conventional Commits](https://www.conventionalcommits.org): `feat(config): ...`, `fix(api): ...`, `docs: ...`.
- Write tests first for every change in behaviour.
- Change `go.mod`, `go.sum`, `ui/package.json` or `ui/bun.lock` in a commit of their own.
- A pull request can merge once the `ci-ok` check passes. That one check covers every CI job.
