# pagewire device image: s6-svscan as PID 1 supervising dbus, avahi and the agent, which
# writes the ipp-usb, printer application, AirSane and ippeveprinter services from the
# desired state. The driver bundles (pagewire-driver-<family>) are built here too: each is
# the files its <family>-full stage adds over base, pulled at run time into /data/drivers.
# The SANE backends include xerox_mfp rebuilt with a patch from images/device/patches/.
# Always build with an explicit target:
#   docker buildx build -f images/device/Dockerfile --target device .
#   docker buildx build -f images/device/Dockerfile --target driver-ps .
#   (driver-ps, driver-hplip, driver-gutenprint, driver-ghostscript, driver-legacy)
#   docker buildx build -f images/device/Dockerfile --target sources -o type=local,dest=out .
# The device target builds the five bundles locally by default (DRIVERS=local). CI builds
# and pushes the bundles first and passes DRIVERS=pushed and DRIVER_<FAMILY>_REF=<image>@<digest>,
# which the image's driver lock (/usr/share/pagewire/drivers.lock) pins.
# The index targets build internal/catalog/sane-usb.tsv and internal/catalog/drivers.tsv.gz:
#   docker buildx build -f images/device/Dockerfile --target sane-index -o type=local,dest=.cache/idx .
#   docker buildx build -f images/device/Dockerfile --target driver-index -o type=local,dest=.cache/idx .
# The sources target lists the packages of the local device image and bundles by default. CI
# passes SOURCES_LISTS=pushed, PUSHED_IMAGE=<the image it pushed for this commit> and, for a
# bundle, PUSHED_DIR=/usr/share/pagewire/driver-<family>, so the list is the union of that
# image's amd64 and arm64 package lists instead.
# After editing base or a <family>-full package line, rebuild base and every stage FROM it:
#   --no-cache-filter base,ps-full,hplip-full,gutenprint-full,ghostscript-full,legacy-full,device-nofarm
# BuildKit keeps a cached stage built on an older base when only base is named, so naming base
# alone makes driverfarm delta fail (CONTRIBUTING, Driver bundles and the cached base).

# Upstreams are built by commit; the Renovate comment keeps the release tag or branch.
ARG IPP_USB_COMMIT=057c7ac8739e557d12796378f3c180136cb3e274 # renovate: datasource=github-tags depName=OpenPrinting/ipp-usb currentValue=0.9.34
ARG AIRSANE_COMMIT=e96627ae7a85e700fbb353b23deacfba868869ad # renovate: datasource=github-tags depName=SimulPiscator/AirSane currentValue=v0.4.16
ARG PAPPL_COMMIT=6db8e137557ad84662e78d24fdb2a591c621f4ac # renovate: datasource=github-tags depName=michaelrsweet/pappl currentValue=v1.4.12
ARG PAPPL_RETROFIT_COMMIT=9f0d34031e0a1c16acb58c2dffc1413bc8f6b497 # renovate: datasource=github-tags depName=OpenPrinting/pappl-retrofit currentValue=1.0b3
ARG PS_PRINTER_APP_COMMIT=5ce06c52f8a3a00420587f885e7eb4a238d586ee # renovate: datasource=git-refs depName=https://github.com/OpenPrinting/ps-printer-app currentValue=master
ARG HPLIP_PRINTER_APP_COMMIT=90478d9edd063df2756e1a1045aaf1bc4012e3f5 # renovate: datasource=git-refs depName=https://github.com/OpenPrinting/hplip-printer-app currentValue=master
ARG GUTENPRINT_PRINTER_APP_COMMIT=fbfce9086b3e612447eec729240ab68986608857 # renovate: datasource=git-refs depName=https://github.com/OpenPrinting/gutenprint-printer-app currentValue=master
ARG GHOSTSCRIPT_PRINTER_APP_COMMIT=acf18a476bee525b88526ff8e0154f004b361914 # renovate: datasource=git-refs depName=https://github.com/OpenPrinting/ghostscript-printer-app currentValue=master
ARG VERSION=dev
ARG SOURCES_LISTS=local
# A sentinel: the pushed-* stages that read it are never built in local mode.
ARG PUSHED_IMAGE=scratch
# Where the pushed image keeps its package lists: a bundle CI passes /usr/share/pagewire/driver-<family>.
ARG PUSHED_DIR=/usr/share/pagewire
# local builds every bundle here; pushed takes the bundles CI pushed, by digest. An empty or
# unset ref stands for scratch: the pushed-driver-* stages are built only with DRIVERS=pushed.
ARG DRIVERS=local
ARG DRIVER_PS_REF=
ARG DRIVER_HPLIP_REF=
ARG DRIVER_GUTENPRINT_REF=
ARG DRIVER_GHOSTSCRIPT_REF=
ARG DRIVER_LEGACY_REF=
# Fixed system uids of the users base creates (also recorded in LABELs below).
ARG MESSAGEBUS_UID=101
ARG AVAHI_UID=102
ARG NONROOT_UID=65532

FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS ipp-usb
ARG BUILDKIT_SBOM_SCAN_STAGE=true
ARG IPP_USB_COMMIT
RUN apt-get update \
 && apt-get install -y --no-install-recommends libusb-1.0-0-dev libavahi-client-dev \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY images/device/patches/ipp-usb-nonroot.patch /tmp/
RUN git init -q . \
 && git fetch -q --depth 1 https://github.com/OpenPrinting/ipp-usb.git "${IPP_USB_COMMIT}" \
 && git checkout -q FETCH_HEAD \
 && mkdir -p /out/upstream /out/quirks \
 && git archive --prefix="ipp-usb-${IPP_USB_COMMIT}/" -o "/out/upstream/ipp-usb-${IPP_USB_COMMIT}.tar.gz" HEAD \
 # images/device/patches/ipp-usb-nonroot.patch removes ipp-usb's uid-0 check: the device container runs as uid 65532
 && git apply /tmp/ipp-usb-nonroot.patch && cp /tmp/ipp-usb-nonroot.patch /out/ \
 && go build -trimpath -mod=vendor -tags nethttpomithttp2 -ldflags "-s -w" -o /out/ipp-usb . \
 && cp ipp-usb-quirks/*.conf /out/quirks/ \
 # The binary links the Go standard library and the vendored goipp, each under its own licence.
 && cp "$(go env GOROOT)/LICENSE" /out/LICENSE.go \
 && cp vendor/github.com/OpenPrinting/goipp/LICENSE /out/LICENSE.goipp \
 # The quirks directory this image installs to is one ipp-usb searches by default.
 && grep -q 'DefaultPathGlobalQuirksDir = "/usr/share/ipp-usb/quirks"' paths.go \
 # What the agent's ipp-usb.conf and quirks/pagewire.conf rely on: blacklist quirks, also
 # honoured after the model-name pull; the local quirks directory /etc/ipp-usb/quirks, which
 # base links to /run/pagewire/ipp-usb/quirks; and the [auth uid] section.
 && grep -q 'QuirkNmBlacklist' quirks.go \
 && grep -q 'PullByModelName(Conf.Quirks' usbtransport.go \
 && grep -q 'DefaultPathLocalQuirksDir = "/etc/ipp-usb/quirks"' paths.go \
 && grep -q 'AuthOpsConfig' auth.go

FROM ubuntu:26.04@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db AS airsane
ARG BUILDKIT_SBOM_SCAN_STAGE=true
ARG AIRSANE_COMMIT
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git make cmake g++ \
      libsane-dev libavahi-client-dev libjpeg-dev libpng-dev libusb-1.0-0-dev \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
RUN git init -q . \
 && git fetch -q --depth 1 https://github.com/SimulPiscator/AirSane.git "${AIRSANE_COMMIT}" \
 && git checkout -q FETCH_HEAD \
 && mkdir -p /out/upstream \
 && git archive --prefix="AirSane-${AIRSANE_COMMIT}/" -o "/out/upstream/AirSane-${AIRSANE_COMMIT}.tar.gz" HEAD \
 && cmake -S . -B build -DCMAKE_BUILD_TYPE=MinSizeRel \
 && cmake --build build -j"$(nproc)" \
 && install -D -m 0755 build/airsaned /out/airsaned

# PAPPL and pappl-retrofit, both under /usr/local. The rock's PAPPL edits are in
# images/driver/patches/pappl-max-vendor.patch (PAPPL_MAX_VENDOR is still 32 in 1.4.12).
# images/driver/patches/pappl-web-admin-closed.patch is pagewire's own: it closes the
# web interface's admin pages and printer actions when no auth service is set.
# images/driver/patches/pappl-ipp-admin-local.patch is pagewire's own too: Disable-Printer,
# Enable-Printer and Cancel-Current-Job answer only local clients.
# images/driver/patches/pappl-retrofit-fd-leak.patch is upstream's fix for the
# descriptors 1.0b3 leaks on every device listing; drop it with the first tag that has it.
# images/driver/patches/pappl-retrofit-fork-gate.patch is pagewire's own: a fork gate in
# libpappl-retrofit, so the filter functions libcupsfilters and libppd run in a forked child
# never inherit a lock another thread holds (pappl-retrofit issue 35). pappl-base tests it with
# images/driver/fork-gate-test.c, and each final stage checks that its application uses it.
# images/driver/patches/pappl-retrofit-filter-reap.patch is pagewire's own too: each job's
# filter chain runs in a child process of its own, so two jobs printing at once no longer reap
# each other's filters and hang (pappl-retrofit issue 36). pappl-base tests it with
# images/driver/filter-chain-test.c.
FROM ubuntu:26.04@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db AS pappl-base
ARG BUILDKIT_SBOM_SCAN_STAGE=true
ARG PAPPL_COMMIT
ARG PAPPL_RETROFIT_COMMIT
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git build-essential \
      autoconf automake libtool autotools-dev autopoint gettext pkg-config perl-base \
      libcups2-dev libcupsfilters-dev libppd-dev libgnutls28-dev libavahi-client-dev \
      libjpeg-dev libpng-dev libusb-1.0-0-dev libpam0g-dev zlib1g-dev \
 && rm -rf /var/lib/apt/lists/*
COPY images/driver/patches/pappl-max-vendor.patch images/driver/patches/pappl-web-admin-closed.patch images/driver/patches/pappl-ipp-admin-local.patch images/driver/patches/pappl-retrofit-fd-leak.patch images/driver/patches/pappl-retrofit-fork-gate.patch images/driver/patches/pappl-retrofit-filter-reap.patch images/driver/fork-gate-test.c images/driver/filter-chain-test.c /src/
WORKDIR /src/pappl
# The installed patch is the notice of modification that Apache-2.0 4(b) asks for.
RUN git init -q . \
 && git fetch -q --depth 1 https://github.com/michaelrsweet/pappl.git "${PAPPL_COMMIT}" \
 && git checkout -q FETCH_HEAD \
 && mkdir -p /out/upstream \
 && git archive --prefix="pappl-${PAPPL_COMMIT}/" -o "/out/upstream/pappl-${PAPPL_COMMIT}.tar.gz" HEAD \
 && patch -p1 < /src/pappl-max-vendor.patch \
 && patch -p1 < /src/pappl-web-admin-closed.patch \
 && patch -p1 < /src/pappl-ipp-admin-local.patch \
 && ./configure --prefix=/usr/local --enable-libjpeg --enable-libpng --enable-libusb --with-dnssd=avahi \
 && make -j"$(nproc)" \
 && make install \
 && install -D -m 0644 -t /out/licenses/pappl LICENSE NOTICE /src/pappl-max-vendor.patch /src/pappl-web-admin-closed.patch /src/pappl-ipp-admin-local.patch
WORKDIR /src/pappl-retrofit
RUN git init -q . \
 && git fetch -q --depth 1 https://github.com/OpenPrinting/pappl-retrofit.git "${PAPPL_RETROFIT_COMMIT}" \
 && git checkout -q FETCH_HEAD \
 && git archive --prefix="pappl-retrofit-${PAPPL_RETROFIT_COMMIT}/" -o "/out/upstream/pappl-retrofit-${PAPPL_RETROFIT_COMMIT}.tar.gz" HEAD \
 && patch -p1 < /src/pappl-retrofit-fd-leak.patch \
 && patch -p1 < /src/pappl-retrofit-fork-gate.patch \
 && patch -p1 < /src/pappl-retrofit-filter-reap.patch \
 && ./autogen.sh \
 && ./configure --prefix=/usr/local \
 && make -j"$(nproc)" \
 && make install \
 && ldconfig \
 && install -D -m 0644 -t /out/licenses/pappl-retrofit LICENSE NOTICE COPYING /src/pappl-retrofit-fd-leak.patch /src/pappl-retrofit-fork-gate.patch /src/pappl-retrofit-filter-reap.patch \
 # pappl-retrofit runs CUPS backends from "/usr/lib/<app>/backend" (a
 # symlink to CUPS's serverbin that the apps' "make install" makes only for
 # prefix /usr), not from CUPS's /usr/lib/cups/backend. The targets below
 # set BACKEND_DIR and FILTER_DIR, which pappl-retrofit reads at start-up.
 && grep -q '"/usr/lib/%s/backend"' pappl-retrofit/pappl-retrofit.c \
 && grep -q 'getenv("BACKEND_DIR")' pappl-retrofit/pappl-retrofit.c \
 # pagewire's Find-Devices asks for type other-local, which lists the "cups"
 # scheme only because pappl-retrofit registers it for every device type.
 && grep -q 'papplDeviceAddScheme("cups", PAPPL_DEVTYPE_ALL' pappl-retrofit/pappl-retrofit.c \
 # The legacy target ships legacy-printer-app, which build-app.sh deletes from the others.
 && grep -q 'PR_COPTIONS_NO_PAPPL_BACKENDS' legacy/legacy-printer-app.c \
 && grep -q 'PR_COPTIONS_CUPS_BACKENDS' legacy/legacy-printer-app.c

# The fork gate's self-test (images/driver/fork-gate-test.c), built against the installed library
# and without it: every hang case must hang without the gate, or it tests nothing.
# Exit 2: a child hung; 3: a child exited 70, the gate's "would wait forever" exit.
# The syslog case checks that the syslog wrappers pass the arguments on.
RUN cc -O2 -Wall -Wextra -Werror -o /tmp/fork-gate-test /src/fork-gate-test.c -Wl,--no-as-needed -L/usr/local/lib -lpappl-retrofit \
 && cc -O2 -Wall -Wextra -Werror -o /tmp/fork-gate-test-ungated /src/fork-gate-test.c \
 && for c in wake wake-rw condwait owncond cancel tz timegm; do \
      /tmp/fork-gate-test "$c" 2>/tmp/fork-gate.err && ! test -s /tmp/fork-gate.err \
        || { echo "fork gate: case $c failed" >&2; cat /tmp/fork-gate.err >&2; exit 1; }; \
    done \
 && out=$(/tmp/fork-gate-test syslog 2>&1 >/dev/null) && test "$out" = "fork-gate-test: syslog 42" \
        || { echo "fork gate: case syslog printed: $out" >&2; exit 1; } \
 && for c in held held-rw; do \
      rc=0; /tmp/fork-gate-test "$c" 2>/tmp/fork-gate.err || rc=$?; \
      { test "$rc" -eq 3 && grep -q 'forking anyway' /tmp/fork-gate.err && grep -q 'would wait forever' /tmp/fork-gate.err; } \
        || { echo "fork gate: failsafe case $c exited $rc" >&2; cat /tmp/fork-gate.err >&2; exit 1; }; \
    done \
 && for c in wake wake-rw held held-rw; do \
      rc=0; /tmp/fork-gate-test-ungated "$c" >/dev/null || rc=$?; \
      test "$rc" -eq 2 || { echo "fork gate: case $c did not hang without the gate (exit $rc)" >&2; exit 1; }; \
    done \
 && rm -f /tmp/fork-gate-test /tmp/fork-gate-test-ungated /tmp/fork-gate.err

# The filter chain's self-test (images/driver/filter-chain-test.c), built against the patched
# library's _prFilterChain() and against cfFilterChain() as 1.0b3 called it from the job thread:
# steal and reap must fail without the patch, or they test nothing (both and orphan fail only
# sometimes without it, and pipefail passes: the unpatched chain returns without waiting).
# Exit 2: a chain hung; 3: a child reaped by the wrong waiter.
RUN cc -O2 -Wall -Wextra -Werror -DRUN_CHAIN=_prFilterChain -o /tmp/filter-chain-test /src/filter-chain-test.c -L/usr/local/lib -lpappl-retrofit -lcupsfilters -lcups \
 && cc -O2 -Wall -Wextra -Werror -DRUN_CHAIN=cfFilterChain -o /tmp/filter-chain-test-unpatched /src/filter-chain-test.c -lcupsfilters -lcups \
 && for c in steal reap both orphan pipefail; do \
      /tmp/filter-chain-test "$c" 2>/tmp/filter-chain.err && ! test -s /tmp/filter-chain.err \
        || { echo "filter chain: case $c failed" >&2; cat /tmp/filter-chain.err >&2; exit 1; }; \
    done \
 && for c in steal:2 reap:3; do \
      rc=0; /tmp/filter-chain-test-unpatched "${c%:*}" 2>/dev/null || rc=$?; \
      test "$rc" -eq "${c#*:}" || { echo "filter chain: case ${c%:*} exited $rc without the patch, want ${c#*:}" >&2; exit 1; }; \
    done \
 && rm -f /tmp/filter-chain-test /tmp/filter-chain-test-unpatched /tmp/filter-chain.err

# Each retrofit app at its pinned commit, built as the rock's app part builds it
# ("make LDFLAGS=-ljpeg", then "make install"), under /usr/local.
# Every app must use pappl-retrofit's CUPS backends only, never PAPPL's own.
COPY --chmod=0755 <<'SCRIPT' /src/build-app.sh
#!/bin/sh
# usage: build-app.sh <app> <commit>
set -eux
app="$1"
mkdir -p /src/app
cd /src/app
git init -q .
git fetch -q --depth 1 "https://github.com/OpenPrinting/${app}.git" "$2"
git checkout -q FETCH_HEAD
mkdir -p /out/upstream
git archive --prefix="${app}-$2/" -o "/out/upstream/${app}-$2.tar.gz" HEAD
grep -q 'PR_COPTIONS_NO_PAPPL_BACKENDS' "${app}.c"
grep -q 'PR_COPTIONS_CUPS_BACKENDS' "${app}.c"
make -j"$(nproc)" prefix=/usr/local LDFLAGS=-ljpeg
make install prefix=/usr/local
# The rock ships pappl-retrofit's test page as the app's test page.
cp /usr/local/share/legacy-printer-app/testpage.pdf "/usr/local/share/${app}/"
# Drop build-only files, the unused legacy-printer-app and the app's serverbin
# (BACKEND_DIR and FILTER_DIR point at /usr/lib/cups instead).
cd /usr/local
rm -rf include lib/pkgconfig lib/*.a lib/*.la bin/pappl-makeresheader bin/legacy-printer-app lib/legacy-printer-app share/legacy-printer-app "lib/${app}"
cd /src/app
install -D -m 0644 -t "/out/licenses/${app}" LICENSE NOTICE
SCRIPT

# Run by each final stage: the fork gate works only while every library resolves the calls it
# wraps to libpappl-retrofit, which must come before libc in the application's load order.
COPY --chmod=0755 <<'SCRIPT' /src/check-fork-gate.sh
#!/bin/sh
# usage: check-fork-gate.sh <application>
set -eu
gated='pthread_mutex_(lock|trylock|timedlock|clocklock|unlock)|pthread_rwlock_(rdlock|wrlock|tryrdlock|trywrlock|timedrdlock|timedwrlock|clockrdlock|clockwrlock|unlock)|pthread_cond_(wait|timedwait|clockwait)|pthread_create|gmtime_r|localtime_r|gmtime|localtime|mktime|timegm|timelocal|ctime|ctime_r|strptime|strftime|tzset|__gmtime_r|strftime_l|__strftime_l|wcsftime|wcsftime_l|__wcsftime_l|syslog|vsyslog|__syslog_chk|__vsyslog_chk|openlog|closelog|setlogmask'
b=$(LD_BIND_NOW=1 LD_DEBUG=bindings "$1" --version 2>&1 || true)
# Where the hang was traced: libcups' string pool mutex and PAPPL's rwlocks.
printf '%s\n' "$b" | grep -q "binding file [^ ]*/libcups\.so\.2 .* to /usr/local/lib/libpappl-retrofit\.so[^ ]* .*\`pthread_mutex_lock'" \
  || { echo "$1: libcups' pthread_mutex_lock does not resolve to the fork gate" >&2; exit 1; }
printf '%s\n' "$b" | grep -q "binding file /usr/local/lib/libpappl\.so[^ ]* .* to /usr/local/lib/libpappl-retrofit\.so[^ ]* .*\`pthread_rwlock_rdlock'" \
  || { echo "$1: libpappl's pthread_rwlock_rdlock does not resolve to the fork gate" >&2; exit 1; }
# No library resolves a gated call past the gate to libc.
if printf '%s\n' "$b" | grep -E " to [^ ]*/libc\.so\.6 .*\`($gated)'" | grep -v 'binding file /usr/local/lib/libpappl-retrofit\.so'; then
  echo "$1: the calls above bypass the fork gate" >&2
  exit 1
fi
SCRIPT

FROM pappl-base AS ps-build
ARG BUILDKIT_SBOM_SCAN_STAGE=true
ARG PS_PRINTER_APP_COMMIT
RUN /src/build-app.sh ps-printer-app "${PS_PRINTER_APP_COMMIT}"

FROM pappl-base AS hplip-build
ARG BUILDKIT_SBOM_SCAN_STAGE=true
ARG HPLIP_PRINTER_APP_COMMIT
# hplip-printer-app also links libcurl and libcrypto (its own plug-in downloader).
RUN apt-get update \
 && apt-get install -y --no-install-recommends libcurl4-openssl-dev libssl-dev \
 && rm -rf /var/lib/apt/lists/* \
 && /src/build-app.sh hplip-printer-app "${HPLIP_PRINTER_APP_COMMIT}"

FROM pappl-base AS gutenprint-build
ARG BUILDKIT_SBOM_SCAN_STAGE=true
ARG GUTENPRINT_PRINTER_APP_COMMIT
RUN /src/build-app.sh gutenprint-printer-app "${GUTENPRINT_PRINTER_APP_COMMIT}"

FROM pappl-base AS ghostscript-build
ARG BUILDKIT_SBOM_SCAN_STAGE=true
ARG GHOSTSCRIPT_PRINTER_APP_COMMIT
RUN /src/build-app.sh ghostscript-printer-app "${GHOSTSCRIPT_PRINTER_APP_COMMIT}"

# pappl-retrofit's own legacy-printer-app (classic CUPS drivers), already built and
# installed by pappl-base. Drop the same build-only files and serverbin as build-app.sh.
FROM pappl-base AS legacy-build
ARG BUILDKIT_SBOM_SCAN_STAGE=true
RUN cd /usr/local \
 && rm -rf include lib/pkgconfig lib/*.a lib/*.la bin/pappl-makeresheader lib/legacy-printer-app \
 && test -x bin/legacy-printer-app && test -s share/legacy-printer-app/testpage.pdf

# The pagewire binary for the agent: the panel image's go stage (root Dockerfile), without the UI.
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS go
ARG BUILDKIT_SBOM_SCAN_STAGE=true
RUN apk add --no-cache build-base pkgconf libjpeg-turbo-dev libjpeg-turbo-static libjpeg-turbo-doc libpng-dev libpng-static zlib-static
# cmd/go uses only the first word of $PKG_CONFIG, so --static goes through a wrapper
# (it adds libpng's private -lz and -lm to the static link).
RUN printf '#!/bin/sh\nexec pkgconf --static "$@"\n' > /usr/local/bin/pkg-config-static && chmod +x /usr/local/bin/pkg-config-static
ENV PKG_CONFIG=/usr/local/bin/pkg-config-static
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# The agent serves no UI; .dockerignore drops ui/dist, and ui/embed.go needs the directory to compile.
RUN mkdir -p ui/dist && touch ui/dist/.keep
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags "-s -w -linkmode external -extldflags -static -X main.version=${VERSION}" -o /out/pagewire ./cmd/pagewire \
 && go tool go-licenses save ./cmd/pagewire --save_path /out/licenses/go \
 # go-licenses skips the standard library, which is linked into the binary too.
 && cp "$(go env GOROOT)/LICENSE" /out/licenses/go/LICENSE-go-stdlib
# Licence texts of the statically linked C libraries. Alpine ships no licence file for musl,
# libpng or zlib, so libpng's and zlib's come from their headers. musl's COPYRIGHT is committed
# (extracted from the checksummed musl-1.2.6 release tarball), so the build does not depend on
# musl.libc.org being reachable.
RUN mkdir -p /out/licenses/c/musl /out/licenses/c/libjpeg-turbo /out/licenses/c/libpng /out/licenses/c/zlib /out/data \
 && cp images/licenses/musl-1.2.6-COPYRIGHT /out/licenses/c/musl/COPYRIGHT \
 && cp /usr/share/doc/libjpeg-turbo/LICENSE.md /usr/share/doc/libjpeg-turbo/README.ijg /out/licenses/c/libjpeg-turbo/ \
 && awk '/COPYRIGHT NOTICE, DISCLAIMER, and LICENSE/,/\*\//' /usr/include/libpng16/png.h > /out/licenses/c/libpng/LICENSE \
 && sed -n '1,/\*\//p' /usr/include/zlib.h > /out/licenses/c/zlib/LICENSE \
 && for f in musl/COPYRIGHT libjpeg-turbo/LICENSE.md libjpeg-turbo/README.ijg libpng/LICENSE zlib/LICENSE; do test -s "/out/licenses/c/$f" || { echo "empty licence file $f" >&2; exit 1; }; done

# The image's base and every bundle's: dbus, avahi, the SANE backends, ippeveprinter, CUPS
# (for its usb, socket and ipp backends; cupsd is never started), the libraries PAPPL and
# pappl-retrofit link against, PAPPL itself and s6. Each <family>-full installs on top of it.
FROM ubuntu:26.04@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db AS base
ARG DEBIAN_FRONTEND=noninteractive
ARG MESSAGEBUS_UID
ARG AVAHI_UID
ARG NONROOT_UID
# Users first, so the dbus and avahi-daemon packages keep these uids.
RUN groupadd --system --gid "${MESSAGEBUS_UID}" messagebus \
 && useradd --system --uid "${MESSAGEBUS_UID}" --gid messagebus --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin messagebus \
 && groupadd --system --gid "${AVAHI_UID}" avahi \
 && useradd --system --uid "${AVAHI_UID}" --gid avahi --home-dir /run/avahi-daemon --no-create-home --shell /usr/sbin/nologin avahi \
 && groupadd --gid "${NONROOT_UID}" nonroot \
 && useradd --uid "${NONROOT_UID}" --gid nonroot --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin nonroot
# Before the apt run: a PAPPL bump or patch edit then reruns base's apt as well as the families',
# so base and the bundles install from the same archive state (see CONTRIBUTING). legacy-build is
# pappl-base without the build-only files; a directory COPY keeps the libraries' symlinks.
COPY --from=legacy-build /usr/local/lib/ /usr/local/lib/
COPY --from=pappl-base /out/licenses/pappl/ /usr/share/licenses/pappl/
COPY --from=pappl-base /out/licenses/pappl-retrofit/ /usr/share/licenses/pappl-retrofit/
# NO_DRIVERLESS_PPDS: no driverless (ippfind) drivers; IPP printers are ipp-usb's job.
ENV BACKEND_DIR=/usr/lib/cups/backend \
    FILTER_DIR=/usr/lib/cups/filter \
    NO_DRIVERLESS_PPDS=1
# The UTC times before and after the apt run name the Ubuntu snapshots
# (snapshot.ubuntu.com) that hold the image's package versions, for sources-fetch.
# shortcut: a mirror lagging the publisher can make both times name a newer state; record each suite's InRelease Date if sources-fetch ever names such a line.
# avahi runs as uid 65532 with the other daemons (SECURITY.md). avahi-daemon --no-drop-root requires
# its runtime dir to belong to the avahi user and group, so avahi is created as AVAHI_UID (so the
# package keeps it) and mapped to NONROOT_UID afterwards. pappl-retrofit runs a CUPS backend as
# non-root only if group or others may read and execute it; Ubuntu ships usb as 0744.
RUN mkdir -p /usr/share/pagewire \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/apt-snapshots.txt \
 && apt-get update \
 && apt-get upgrade -y \
 && apt-get install -y --no-install-recommends \
      dbus avahi-daemon libavahi-client3 libusb-1.0-0 libsane1 libsane-hpaio \
      cups-ipp-utils libjpeg8 libpng16-16t64 ca-certificates \
      cups libcups2t64 libcupsfilters2t64 libppd2 libgnutls30t64 libpam0g zlib1g s6 \
 && rm -rf /var/lib/apt/lists/* \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/apt-snapshots.txt \
 && test "$(id -u messagebus)" = "${MESSAGEBUS_UID}" \
 && test "$(id -u avahi)" = "${AVAHI_UID}" \
 && test -x /usr/lib/cups/backend/usb && test -x /usr/lib/cups/backend/socket && test -x /usr/lib/cups/backend/ipp \
 && chmod go+rx /usr/lib/cups/backend/usb \
 && sed -i "s/^avahi:x:${AVAHI_UID}:${AVAHI_UID}:/avahi:x:${NONROOT_UID}:${NONROOT_UID}:/" /etc/passwd \
 && sed -i "s/^avahi:x:${AVAHI_UID}:/avahi:x:${NONROOT_UID}:/" /etc/group \
 && find / -xdev -uid "${AVAHI_UID}" -exec chown -h "${NONROOT_UID}:${NONROOT_UID}" {} + \
 && test "$(id -u avahi)" = "${NONROOT_UID}" \
 && ldconfig
# After the apt run: the link targets live in /run and /data, which do not exist at build time.
# Editing this RUN reruns the families' apt runs on the cached apt layer above; build with the
# --no-cache-filter list at the top of this file.
# State the daemons write goes to /run/state (kept across container restarts on Kubernetes),
# spools to /tmp/state, generated configs to /run/pagewire. The HP plug-in paths point into
# /data/blobs, where the plug-in is installed after the user accepts HP's licence; the image never
# contains it. mkdir the parents, remove whatever is at each link path, then link, so no link
# lands inside a directory.
RUN link() { mkdir -p "$(dirname "$2")" && rm -rf "$2" && ln -s "$1" "$2"; } \
 && for a in ps-printer-app hplip-printer-app gutenprint-printer-app ghostscript-printer-app legacy-printer-app; do \
      link "/run/state/apps/$a/lib" "/var/lib/$a" && link "/tmp/state/apps/$a/spool" "/var/spool/$a" || exit 1; \
    done \
 && link /run/state/fontconfig /var/cache/fontconfig \
 && link /run/pagewire/ipp-usb /etc/ipp-usb \
 && link /run/state/ipp-usb /var/ipp-usb \
 && link /run/state/ipp-usb-log /var/log/ipp-usb \
 && for p in prnt/plugins scan/plugins fax/plugins data/firmware; do \
      link "/data/blobs/hplip-plugin/$p" "/usr/share/hplip/$p" || exit 1; \
    done \
 && link /data/blobs/hplip-plugin/hplip.state /var/lib/hp/hplip.state \
 && install -d -m 0755 -o "${NONROOT_UID}" -g "${NONROOT_UID}" /data
# The source packages the sources target downloads as the corresponding source of
# this image. No later step of the device image installs or removes packages (device-nofarm
# only replaces libsane1's xerox_mfp file with one built from the same source); each bundle
# lists the source packages its own apt run added. base-packages.txt names base's binary
# packages for the bundles' base-pins.txt.
RUN mkdir -p /usr/share/pagewire \
 && dpkg-query -W -f '${source:Package}=${source:Version}\n' | LC_ALL=C sort -u > /usr/share/pagewire/source-packages.txt \
 && test -s /usr/share/pagewire/source-packages.txt \
 && dpkg-query -W -f '${Package}\n' | LC_ALL=C sort -u > /usr/share/pagewire/base-packages.txt \
 && test -s /usr/share/pagewire/base-packages.txt

# The sane-backends .desc files of the installed version: pixma, epson2 and others
# hard-code their USB IDs, which only these files list (the image has no /usr/share/doc).
FROM ubuntu:26.04@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db AS sane-desc
RUN sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/ubuntu.sources \
 && apt-get update \
 && apt-get install -y --no-install-recommends bzip2 xz-utils
COPY images/apt-source-fetch.sh /usr/local/bin/
COPY --from=base /usr/share/pagewire/source-packages.txt /usr/share/pagewire/apt-snapshots.txt /src/
WORKDIR /src
RUN grep '^sane-backends=' source-packages.txt > sane-backends.txt \
 && chown _apt /src \
 && sh /usr/local/bin/apt-source-fetch.sh sane-backends.txt apt-snapshots.txt \
 && mkdir -p /out \
 && tar -xf "$(ls sane-backends_*.orig.tar.* | grep -v '\.asc$')" -C /out --strip-components=2 \
      --wildcards '*/doc/descriptions/*.desc' '*/doc/descriptions-external/*.desc' \
 && ls /out/descriptions/*.desc /out/descriptions-external/*.desc > /dev/null

# libsane1's xerox_mfp backend rebuilt from the same Ubuntu source package with
# images/device/patches/sane-backends-xerox_mfp-adf.patch, which offers the ADF
# sources only on devices that report an ADF. Only this backend is built.
FROM sane-desc AS xerox-mfp
ARG BUILDKIT_SBOM_SCAN_STAGE=true
RUN apt-get update \
 && apt-get install -y --no-install-recommends build-essential autoconf automake libtool \
      autoconf-archive autopoint gettext pkg-config dpkg-dev python3-minimal \
      libusb-1.0-0-dev libjpeg-dev libxml2-dev
COPY --from=base /usr/lib/*-linux-gnu/sane/ /distro-sane/
COPY images/device/patches/sane-backends-xerox_mfp-adf.patch /src/
WORKDIR /src
RUN dpkg-source -x "$(ls sane-backends_*.dsc)" /src/sane \
 && cd /src/sane \
 # The patch's assumptions: one source list for every device, has_adf read before init_options().
 && grep -qF 'dev->opt[OPT_SOURCE].constraint.string_list = doc_sources;' backend/xerox_mfp.c \
 && grep -qF 'dev->has_adf = ((dev->res[0x26] & 0x03) != 0);' backend/xerox_mfp.c \
 && patch -p1 --fuzz=0 < /src/sane-backends-xerox_mfp-adf.patch \
 && export DEB_BUILD_MAINT_OPTIONS=hardening=+all && eval "$(dpkg-buildflags --export=sh)" \
 && autoreconf -fi \
 && ma="$(dpkg-architecture -qDEB_HOST_MULTIARCH)" \
 # debian/rules' configure flags that reach this backend; BACKENDS limits the build to it.
 && ./configure --prefix=/usr --libdir="/usr/lib/${ma}" --sysconfdir=/etc --localstatedir=/var \
      --enable-pthread --with-usb --disable-locking BACKENDS=xerox_mfp \
 && make -C lib -j"$(nproc)" && make -C sanei -j"$(nproc)" \
 && make -C backend -j"$(nproc)" libsane-xerox_mfp.la \
 && so="$(readlink backend/.libs/libsane-xerox_mfp.so.1)" \
 # It replaces libsane1's file of the same name: same libraries and exported symbols.
 && test -f "/distro-sane/${so}" \
 && readelf -d "/distro-sane/${so}" | grep NEEDED | sort > /tmp/needed.distro \
 && readelf -d "backend/.libs/${so}" | grep NEEDED | sort > /tmp/needed.new \
 && cmp /tmp/needed.distro /tmp/needed.new \
 && nm -D --defined-only "/distro-sane/${so}" | awk '{print $3}' | sort > /tmp/syms.distro \
 && nm -D --defined-only "backend/.libs/${so}" | awk '{print $3}' | sort > /tmp/syms.new \
 && cmp /tmp/syms.distro /tmp/syms.new \
 && mkdir -p "/xerox-mfp/usr/lib/${ma}/sane" \
 && strip --strip-unneeded -o "/xerox-mfp/usr/lib/${ma}/sane/${so}" "backend/.libs/${so}" \
 && chmod 0644 "/xerox-mfp/usr/lib/${ma}/sane/${so}" \
 && install -D -m 0644 -t /xerox-mfp/usr/share/licenses/sane-backends LICENSE COPYING \
      /src/sane-backends-xerox_mfp-adf.patch

# The driver families: each <family>-full is base plus the family's packages and printer
# application, and the bundle driver-<family> is what it adds (driverfarm delta). Everything a
# bundle ships beside the application sits in /usr/share/pagewire/driver-<family>/: its PPD
# directories as symlink trees (the farm shares /usr/share/ppd and the like between the
# installed families), the envdir the printer-app service runs the application with, the
# driver list, the package lists and base-pins.txt.
FROM base AS ps-full
ARG DEBIAN_FRONTEND=noninteractive
ARG APP=ps-printer-app
RUN mkdir -p /usr/share/pagewire/driver-ps \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-ps/apt-snapshots.txt \
 && apt-get update \
 && apt-get install -y --no-install-recommends foomatic-db-compressed-ppds ghostscript cups-filters-core-drivers printer-driver-min12xxw \
 && rm -rf /var/lib/apt/lists/* \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-ps/apt-snapshots.txt
COPY --from=ps-build /usr/local /usr/local
COPY --from=ps-build /out/licenses /usr/share/licenses
# The PPD directories the application reads (/usr/local/share/ppd, /usr/share/ppd, /usr/share/cups/model,
# /usr/lib/cups/driver, /usr/share/cups/drv), as symlink trees in /usr/share/pagewire/driver-ps/ppd/1-5 (empty where absent).
RUN mkdir -p /usr/share/pagewire/driver-ps/ppd \
 && n=0 && for s in /usr/local/share/ppd /usr/share/ppd /usr/share/cups/model /usr/lib/cups/driver /usr/share/cups/drv; do \
      n=$((n + 1)); \
      if [ -d "$s" ]; then cp -as "$s" "/usr/share/pagewire/driver-ps/ppd/$n"; else mkdir "/usr/share/pagewire/driver-ps/ppd/$n"; fi || exit 1; \
    done \
 && ldconfig \
 && test -x /usr/lib/cups/backend/usb && test -x /usr/lib/cups/backend/socket && test -x /usr/lib/cups/backend/ipp \
 && if ldd "/usr/local/bin/${APP}" | grep 'not found'; then exit 1; fi \
 # The envdir the printer-app service runs the application with, in the one-line format of the
 # service env files (internal/s6 WriteService); s6-envdir strips the newline.
 && mkdir -p /usr/share/pagewire/driver-ps/env \
 && printf '%s\n' /usr/lib/cups/backend > /usr/share/pagewire/driver-ps/env/BACKEND_DIR \
 && printf '%s\n' /usr/lib/cups/filter > /usr/share/pagewire/driver-ps/env/FILTER_DIR \
 && printf '%s\n' 1 > /usr/share/pagewire/driver-ps/env/NO_DRIVERLESS_PPDS \
 && printf '%s\n' "/usr/local/share/${APP}" > /usr/share/pagewire/driver-ps/env/TESTPAGE_DIR \
 && printf '%s\n' "/usr/share/pagewire/driver-ps/ppd/1:/usr/share/pagewire/driver-ps/ppd/2:/usr/share/pagewire/driver-ps/ppd/3:/usr/share/pagewire/driver-ps/ppd/4:/usr/share/pagewire/driver-ps/ppd/5:/var/lib/${APP}/ppd" > /usr/share/pagewire/driver-ps/env/PPD_DIRS \
 # The source packages this bundle adds to base's.
 && LC_ALL=C sort -u /usr/share/pagewire/source-packages.txt > /tmp/base-sources \
 && dpkg-query -W -f '${source:Package}=${source:Version}\n' | LC_ALL=C sort -u > /tmp/full-sources \
 && LC_ALL=C comm -13 /tmp/base-sources /tmp/full-sources > /usr/share/pagewire/driver-ps/source-packages.txt \
 && rm /tmp/base-sources /tmp/full-sources \
 && test -s /usr/share/pagewire/driver-ps/source-packages.txt \
 # The base packages this bundle's packages depend on with (= version); farm-check compares them with the device image.
 && dpkg-query -W -f '${Package}\t${Depends}\n' \
    | awk -F'\t' 'NR==FNR{b[$1];next} !($1 in b){n=split($2,d,/, */);for(i=1;i<=n;i++)if(d[i]~/\(= /){split(d[i],x," ");sub(/:any$/,"",x[1]);if(x[1] in b)print x[1]}}' /usr/share/pagewire/base-packages.txt - \
    | LC_ALL=C sort -u | xargs -r dpkg-query -W -f '${Package}=${Version}\n' | LC_ALL=C sort -u \
    > /usr/share/pagewire/driver-ps/base-pins.txt
RUN --mount=type=bind,from=pappl-base,source=/src/check-fork-gate.sh,target=/tmp/check-fork-gate.sh sh /tmp/check-fork-gate.sh "/usr/local/bin/${APP}"
ENV TESTPAGE_DIR=/usr/local/share/${APP} \
    PPD_DIRS=/usr/share/pagewire/driver-ps/ppd/1:/usr/share/pagewire/driver-ps/ppd/2:/usr/share/pagewire/driver-ps/ppd/3:/usr/share/pagewire/driver-ps/ppd/4:/usr/share/pagewire/driver-ps/ppd/5:/var/lib/${APP}/ppd
# The driver list for the index, after the ENV line so it sees the service's PPD_DIRS,
# BACKEND_DIR and NO_DRIVERLESS_PPDS (the envdir above holds the same values). /var/lib/<app>
# links into /run/state, which the printer-app service creates at run time.
RUN mkdir -p "/run/state/apps/${APP}/lib/ppd" \
 && "/usr/local/bin/${APP}" drivers > /usr/share/pagewire/driver-ps/drivers.txt && test -s /usr/share/pagewire/driver-ps/drivers.txt \
 && rm -rf /run/state
COPY NOTICE THIRD_PARTY_NOTICES.md /usr/share/pagewire/driver-ps/
# Where this bundle's source is: the tag CI's sources job publishes (v1.2.3 -> 1.2.3-sources,
# main -> main-sources). Declared late, so a new VERSION rebuilds only this layer.
ARG VERSION
ARG IMAGE=pagewire-driver-ps
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
RUN printf '%s\n' "${SOURCES_REF}" > /usr/share/pagewire/driver-ps/SOURCES

FROM base AS hplip-full
ARG DEBIAN_FRONTEND=noninteractive
ARG APP=hplip-printer-app
RUN mkdir -p /usr/share/pagewire/driver-hplip \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-hplip/apt-snapshots.txt \
 && apt-get update \
 && apt-get install -y --no-install-recommends 'hplip=3.24.4*' printer-driver-hpcups hplip-data libcurl4t64 libssl3t64 \
 && rm -rf /var/lib/apt/lists/* \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-hplip/apt-snapshots.txt
COPY --from=hplip-build /usr/local /usr/local
COPY --from=hplip-build /out/licenses /usr/share/licenses
# The PPD directories the application reads (/usr/local/share/ppd, /usr/share/ppd, /usr/share/cups/model,
# /usr/lib/cups/driver, /usr/share/cups/drv), as symlink trees in /usr/share/pagewire/driver-hplip/ppd/1-5 (empty where absent).
# apt may have replaced a link base made at an HP plug-in path: restore them, so the bundle leaves them out.
RUN mkdir -p /usr/share/pagewire/driver-hplip/ppd \
 && n=0 && for s in /usr/local/share/ppd /usr/share/ppd /usr/share/cups/model /usr/lib/cups/driver /usr/share/cups/drv; do \
      n=$((n + 1)); \
      if [ -d "$s" ]; then cp -as "$s" "/usr/share/pagewire/driver-hplip/ppd/$n"; else mkdir "/usr/share/pagewire/driver-hplip/ppd/$n"; fi || exit 1; \
    done \
 && for p in prnt/plugins scan/plugins fax/plugins data/firmware; do \
      rm -rf "/usr/share/hplip/$p" && ln -s "/data/blobs/hplip-plugin/$p" "/usr/share/hplip/$p" || exit 1; \
    done \
 && rm -rf /var/lib/hp/hplip.state && ln -s /data/blobs/hplip-plugin/hplip.state /var/lib/hp/hplip.state \
 && ldconfig \
 && test -x /usr/lib/cups/backend/usb && test -x /usr/lib/cups/backend/socket && test -x /usr/lib/cups/backend/ipp \
 && test -x /usr/lib/cups/backend/hp \
 && if ldd "/usr/local/bin/${APP}" | grep 'not found'; then exit 1; fi \
 # The envdir the printer-app service runs the application with, in the one-line format of the
 # service env files (internal/s6 WriteService); s6-envdir strips the newline.
 && mkdir -p /usr/share/pagewire/driver-hplip/env \
 && printf '%s\n' /usr/lib/cups/backend > /usr/share/pagewire/driver-hplip/env/BACKEND_DIR \
 && printf '%s\n' /usr/lib/cups/filter > /usr/share/pagewire/driver-hplip/env/FILTER_DIR \
 && printf '%s\n' 1 > /usr/share/pagewire/driver-hplip/env/NO_DRIVERLESS_PPDS \
 && printf '%s\n' "/usr/local/share/${APP}" > /usr/share/pagewire/driver-hplip/env/TESTPAGE_DIR \
 && printf '%s\n' "/usr/share/pagewire/driver-hplip/ppd/1:/usr/share/pagewire/driver-hplip/ppd/2:/usr/share/pagewire/driver-hplip/ppd/3:/usr/share/pagewire/driver-hplip/ppd/4:/usr/share/pagewire/driver-hplip/ppd/5:/var/lib/${APP}/ppd" > /usr/share/pagewire/driver-hplip/env/PPD_DIRS \
 # The source packages this bundle adds to base's.
 && LC_ALL=C sort -u /usr/share/pagewire/source-packages.txt > /tmp/base-sources \
 && dpkg-query -W -f '${source:Package}=${source:Version}\n' | LC_ALL=C sort -u > /tmp/full-sources \
 && LC_ALL=C comm -13 /tmp/base-sources /tmp/full-sources > /usr/share/pagewire/driver-hplip/source-packages.txt \
 && rm /tmp/base-sources /tmp/full-sources \
 && test -s /usr/share/pagewire/driver-hplip/source-packages.txt \
 # The base packages this bundle's packages depend on with (= version); farm-check compares them with the device image.
 && dpkg-query -W -f '${Package}\t${Depends}\n' \
    | awk -F'\t' 'NR==FNR{b[$1];next} !($1 in b){n=split($2,d,/, */);for(i=1;i<=n;i++)if(d[i]~/\(= /){split(d[i],x," ");sub(/:any$/,"",x[1]);if(x[1] in b)print x[1]}}' /usr/share/pagewire/base-packages.txt - \
    | LC_ALL=C sort -u | xargs -r dpkg-query -W -f '${Package}=${Version}\n' | LC_ALL=C sort -u \
    > /usr/share/pagewire/driver-hplip/base-pins.txt
RUN --mount=type=bind,from=pappl-base,source=/src/check-fork-gate.sh,target=/tmp/check-fork-gate.sh sh /tmp/check-fork-gate.sh "/usr/local/bin/${APP}"
ENV TESTPAGE_DIR=/usr/local/share/${APP} \
    PPD_DIRS=/usr/share/pagewire/driver-hplip/ppd/1:/usr/share/pagewire/driver-hplip/ppd/2:/usr/share/pagewire/driver-hplip/ppd/3:/usr/share/pagewire/driver-hplip/ppd/4:/usr/share/pagewire/driver-hplip/ppd/5:/var/lib/${APP}/ppd
# The driver list for the index, after the ENV line so it sees the service's PPD_DIRS,
# BACKEND_DIR and NO_DRIVERLESS_PPDS (the envdir above holds the same values). /var/lib/<app>
# links into /run/state, which the printer-app service creates at run time.
RUN mkdir -p "/run/state/apps/${APP}/lib/ppd" \
 && "/usr/local/bin/${APP}" drivers > /usr/share/pagewire/driver-hplip/drivers.txt && test -s /usr/share/pagewire/driver-hplip/drivers.txt \
 && rm -rf /run/state
COPY NOTICE THIRD_PARTY_NOTICES.md /usr/share/pagewire/driver-hplip/
# Where this bundle's source is: the tag CI's sources job publishes (v1.2.3 -> 1.2.3-sources,
# main -> main-sources). Declared late, so a new VERSION rebuilds only this layer.
ARG VERSION
ARG IMAGE=pagewire-driver-hplip
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
RUN printf '%s\n' "${SOURCES_REF}" > /usr/share/pagewire/driver-hplip/SOURCES

FROM base AS gutenprint-full
ARG DEBIAN_FRONTEND=noninteractive
ARG APP=gutenprint-printer-app
RUN mkdir -p /usr/share/pagewire/driver-gutenprint \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-gutenprint/apt-snapshots.txt \
 && apt-get update \
 && apt-get install -y --no-install-recommends printer-driver-gutenprint libgutenprint9 \
 && rm -rf /var/lib/apt/lists/* \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-gutenprint/apt-snapshots.txt
COPY --from=gutenprint-build /usr/local /usr/local
COPY --from=gutenprint-build /out/licenses /usr/share/licenses
# The PPD directories the application reads (/usr/local/share/ppd, /usr/share/ppd, /usr/share/cups/model,
# /usr/lib/cups/driver, /usr/share/cups/drv), as symlink trees in /usr/share/pagewire/driver-gutenprint/ppd/1-5 (empty where absent).
RUN mkdir -p /usr/share/pagewire/driver-gutenprint/ppd \
 && n=0 && for s in /usr/local/share/ppd /usr/share/ppd /usr/share/cups/model /usr/lib/cups/driver /usr/share/cups/drv; do \
      n=$((n + 1)); \
      if [ -d "$s" ]; then cp -as "$s" "/usr/share/pagewire/driver-gutenprint/ppd/$n"; else mkdir "/usr/share/pagewire/driver-gutenprint/ppd/$n"; fi || exit 1; \
    done \
 && ldconfig \
 && test -x /usr/lib/cups/backend/usb && test -x /usr/lib/cups/backend/socket && test -x /usr/lib/cups/backend/ipp \
 && if ldd "/usr/local/bin/${APP}" | grep 'not found'; then exit 1; fi \
 # The envdir the printer-app service runs the application with, in the one-line format of the
 # service env files (internal/s6 WriteService); s6-envdir strips the newline.
 && mkdir -p /usr/share/pagewire/driver-gutenprint/env \
 && printf '%s\n' /usr/lib/cups/backend > /usr/share/pagewire/driver-gutenprint/env/BACKEND_DIR \
 && printf '%s\n' /usr/lib/cups/filter > /usr/share/pagewire/driver-gutenprint/env/FILTER_DIR \
 && printf '%s\n' 1 > /usr/share/pagewire/driver-gutenprint/env/NO_DRIVERLESS_PPDS \
 && printf '%s\n' "/usr/local/share/${APP}" > /usr/share/pagewire/driver-gutenprint/env/TESTPAGE_DIR \
 && printf '%s\n' "/usr/share/pagewire/driver-gutenprint/ppd/1:/usr/share/pagewire/driver-gutenprint/ppd/2:/usr/share/pagewire/driver-gutenprint/ppd/3:/usr/share/pagewire/driver-gutenprint/ppd/4:/usr/share/pagewire/driver-gutenprint/ppd/5:/var/lib/${APP}/ppd" > /usr/share/pagewire/driver-gutenprint/env/PPD_DIRS \
 # The source packages this bundle adds to base's.
 && LC_ALL=C sort -u /usr/share/pagewire/source-packages.txt > /tmp/base-sources \
 && dpkg-query -W -f '${source:Package}=${source:Version}\n' | LC_ALL=C sort -u > /tmp/full-sources \
 && LC_ALL=C comm -13 /tmp/base-sources /tmp/full-sources > /usr/share/pagewire/driver-gutenprint/source-packages.txt \
 && rm /tmp/base-sources /tmp/full-sources \
 && test -s /usr/share/pagewire/driver-gutenprint/source-packages.txt \
 # The base packages this bundle's packages depend on with (= version); farm-check compares them with the device image.
 && dpkg-query -W -f '${Package}\t${Depends}\n' \
    | awk -F'\t' 'NR==FNR{b[$1];next} !($1 in b){n=split($2,d,/, */);for(i=1;i<=n;i++)if(d[i]~/\(= /){split(d[i],x," ");sub(/:any$/,"",x[1]);if(x[1] in b)print x[1]}}' /usr/share/pagewire/base-packages.txt - \
    | LC_ALL=C sort -u | xargs -r dpkg-query -W -f '${Package}=${Version}\n' | LC_ALL=C sort -u \
    > /usr/share/pagewire/driver-gutenprint/base-pins.txt
RUN --mount=type=bind,from=pappl-base,source=/src/check-fork-gate.sh,target=/tmp/check-fork-gate.sh sh /tmp/check-fork-gate.sh "/usr/local/bin/${APP}"
ENV TESTPAGE_DIR=/usr/local/share/${APP} \
    PPD_DIRS=/usr/share/pagewire/driver-gutenprint/ppd/1:/usr/share/pagewire/driver-gutenprint/ppd/2:/usr/share/pagewire/driver-gutenprint/ppd/3:/usr/share/pagewire/driver-gutenprint/ppd/4:/usr/share/pagewire/driver-gutenprint/ppd/5:/var/lib/${APP}/ppd
# The driver list for the index, after the ENV line so it sees the service's PPD_DIRS,
# BACKEND_DIR and NO_DRIVERLESS_PPDS (the envdir above holds the same values). /var/lib/<app>
# links into /run/state, which the printer-app service creates at run time.
RUN mkdir -p "/run/state/apps/${APP}/lib/ppd" \
 && "/usr/local/bin/${APP}" drivers > /usr/share/pagewire/driver-gutenprint/drivers.txt && test -s /usr/share/pagewire/driver-gutenprint/drivers.txt \
 && rm -rf /run/state
COPY NOTICE THIRD_PARTY_NOTICES.md /usr/share/pagewire/driver-gutenprint/
# Where this bundle's source is: the tag CI's sources job publishes (v1.2.3 -> 1.2.3-sources,
# main -> main-sources). Declared late, so a new VERSION rebuilds only this layer.
ARG VERSION
ARG IMAGE=pagewire-driver-gutenprint
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
RUN printf '%s\n' "${SOURCES_REF}" > /usr/share/pagewire/driver-gutenprint/SOURCES

FROM base AS ghostscript-full
ARG DEBIAN_FRONTEND=noninteractive
ARG APP=ghostscript-printer-app
RUN mkdir -p /usr/share/pagewire/driver-ghostscript \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-ghostscript/apt-snapshots.txt \
 && apt-get update \
 && apt-get install -y --no-install-recommends ghostscript foomatic-db-compressed-ppds printer-driver-foo2zjs printer-driver-min12xxw \
 && rm -rf /var/lib/apt/lists/* \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-ghostscript/apt-snapshots.txt
COPY --from=ghostscript-build /usr/local /usr/local
COPY --from=ghostscript-build /out/licenses /usr/share/licenses
# The PPD directories the application reads (/usr/local/share/ppd, /usr/share/ppd, /usr/share/cups/model,
# /usr/lib/cups/driver, /usr/share/cups/drv), as symlink trees in /usr/share/pagewire/driver-ghostscript/ppd/1-5 (empty where absent).
RUN mkdir -p /usr/share/pagewire/driver-ghostscript/ppd \
 && n=0 && for s in /usr/local/share/ppd /usr/share/ppd /usr/share/cups/model /usr/lib/cups/driver /usr/share/cups/drv; do \
      n=$((n + 1)); \
      if [ -d "$s" ]; then cp -as "$s" "/usr/share/pagewire/driver-ghostscript/ppd/$n"; else mkdir "/usr/share/pagewire/driver-ghostscript/ppd/$n"; fi || exit 1; \
    done \
 && ldconfig \
 && test -x /usr/lib/cups/backend/usb && test -x /usr/lib/cups/backend/socket && test -x /usr/lib/cups/backend/ipp \
 && if ldd "/usr/local/bin/${APP}" | grep 'not found'; then exit 1; fi \
 # The envdir the printer-app service runs the application with, in the one-line format of the
 # service env files (internal/s6 WriteService); s6-envdir strips the newline.
 && mkdir -p /usr/share/pagewire/driver-ghostscript/env \
 && printf '%s\n' /usr/lib/cups/backend > /usr/share/pagewire/driver-ghostscript/env/BACKEND_DIR \
 && printf '%s\n' /usr/lib/cups/filter > /usr/share/pagewire/driver-ghostscript/env/FILTER_DIR \
 && printf '%s\n' 1 > /usr/share/pagewire/driver-ghostscript/env/NO_DRIVERLESS_PPDS \
 && printf '%s\n' "/usr/local/share/${APP}" > /usr/share/pagewire/driver-ghostscript/env/TESTPAGE_DIR \
 && printf '%s\n' "/usr/share/pagewire/driver-ghostscript/ppd/1:/usr/share/pagewire/driver-ghostscript/ppd/2:/usr/share/pagewire/driver-ghostscript/ppd/3:/usr/share/pagewire/driver-ghostscript/ppd/4:/usr/share/pagewire/driver-ghostscript/ppd/5:/var/lib/${APP}/ppd" > /usr/share/pagewire/driver-ghostscript/env/PPD_DIRS \
 # The source packages this bundle adds to base's.
 && LC_ALL=C sort -u /usr/share/pagewire/source-packages.txt > /tmp/base-sources \
 && dpkg-query -W -f '${source:Package}=${source:Version}\n' | LC_ALL=C sort -u > /tmp/full-sources \
 && LC_ALL=C comm -13 /tmp/base-sources /tmp/full-sources > /usr/share/pagewire/driver-ghostscript/source-packages.txt \
 && rm /tmp/base-sources /tmp/full-sources \
 && test -s /usr/share/pagewire/driver-ghostscript/source-packages.txt \
 # The base packages this bundle's packages depend on with (= version); farm-check compares them with the device image.
 && dpkg-query -W -f '${Package}\t${Depends}\n' \
    | awk -F'\t' 'NR==FNR{b[$1];next} !($1 in b){n=split($2,d,/, */);for(i=1;i<=n;i++)if(d[i]~/\(= /){split(d[i],x," ");sub(/:any$/,"",x[1]);if(x[1] in b)print x[1]}}' /usr/share/pagewire/base-packages.txt - \
    | LC_ALL=C sort -u | xargs -r dpkg-query -W -f '${Package}=${Version}\n' | LC_ALL=C sort -u \
    > /usr/share/pagewire/driver-ghostscript/base-pins.txt
RUN --mount=type=bind,from=pappl-base,source=/src/check-fork-gate.sh,target=/tmp/check-fork-gate.sh sh /tmp/check-fork-gate.sh "/usr/local/bin/${APP}"
ENV TESTPAGE_DIR=/usr/local/share/${APP} \
    PPD_DIRS=/usr/share/pagewire/driver-ghostscript/ppd/1:/usr/share/pagewire/driver-ghostscript/ppd/2:/usr/share/pagewire/driver-ghostscript/ppd/3:/usr/share/pagewire/driver-ghostscript/ppd/4:/usr/share/pagewire/driver-ghostscript/ppd/5:/var/lib/${APP}/ppd
# The driver list for the index, after the ENV line so it sees the service's PPD_DIRS,
# BACKEND_DIR and NO_DRIVERLESS_PPDS (the envdir above holds the same values). /var/lib/<app>
# links into /run/state, which the printer-app service creates at run time.
RUN mkdir -p "/run/state/apps/${APP}/lib/ppd" \
 && "/usr/local/bin/${APP}" drivers > /usr/share/pagewire/driver-ghostscript/drivers.txt && test -s /usr/share/pagewire/driver-ghostscript/drivers.txt \
 && rm -rf /run/state
COPY NOTICE THIRD_PARTY_NOTICES.md /usr/share/pagewire/driver-ghostscript/
# Where this bundle's source is: the tag CI's sources job publishes (v1.2.3 -> 1.2.3-sources,
# main -> main-sources). Declared late, so a new VERSION rebuilds only this layer.
ARG VERSION
ARG IMAGE=pagewire-driver-ghostscript
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
RUN printf '%s\n' "${SOURCES_REF}" > /usr/share/pagewire/driver-ghostscript/SOURCES

FROM base AS legacy-full
ARG DEBIAN_FRONTEND=noninteractive
ARG APP=legacy-printer-app
# Free classic CUPS drivers. Ghostscript for pappl-retrofit's PDF and PostScript conversions.
ARG LEGACY_DRIVERS="printer-driver-splix printer-driver-brlaser printer-driver-ptouch printer-driver-c2esp printer-driver-sag-gdi printer-driver-escpr"
RUN mkdir -p /usr/share/pagewire/driver-legacy \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-legacy/apt-snapshots.txt \
 && apt-get update \
 && apt-get install -y --no-install-recommends ${LEGACY_DRIVERS} ghostscript \
 && rm -rf /var/lib/apt/lists/* \
 && date -u +%Y%m%dT%H%M%SZ >> /usr/share/pagewire/driver-legacy/apt-snapshots.txt
COPY --from=legacy-build /usr/local /usr/local
COPY --from=legacy-build /out/licenses /usr/share/licenses
# The app lists only /usr/share/pagewire/driver-legacy/ppd/1: links to exactly these packages'
# .drv and PPD files and driver executables, not cups-filters' generic sample drivers.
RUN mkdir -p /usr/share/pagewire/driver-legacy/ppd/1 \
 && for p in ${LEGACY_DRIVERS}; do \
      n=0; \
      for f in $(dpkg -L "$p" | grep -E '^/usr/share/cups/drv/[^/]+\.drv$|^/usr/share/(ppd|cups/model)/.+\.ppd(\.gz)?$|^/usr/lib/cups/driver/[^/]+$'); do \
        if [ -f "$f" ]; then ln -s "$f" /usr/share/pagewire/driver-legacy/ppd/1/ || exit 1; n=$((n + 1)); fi; \
      done; \
      if [ "$n" -eq 0 ]; then echo "$p ships no driver files" >&2; exit 1; fi; \
    done \
 && ldconfig \
 && test -x /usr/lib/cups/backend/usb && test -x /usr/lib/cups/backend/socket && test -x /usr/lib/cups/backend/ipp \
 && if ldd "/usr/local/bin/${APP}" | grep 'not found'; then exit 1; fi \
 # The envdir the printer-app service runs the application with, in the one-line format of the
 # service env files (internal/s6 WriteService); s6-envdir strips the newline.
 && mkdir -p /usr/share/pagewire/driver-legacy/env \
 && printf '%s\n' /usr/lib/cups/backend > /usr/share/pagewire/driver-legacy/env/BACKEND_DIR \
 && printf '%s\n' /usr/lib/cups/filter > /usr/share/pagewire/driver-legacy/env/FILTER_DIR \
 && printf '%s\n' 1 > /usr/share/pagewire/driver-legacy/env/NO_DRIVERLESS_PPDS \
 && printf '%s\n' "/usr/local/share/${APP}" > /usr/share/pagewire/driver-legacy/env/TESTPAGE_DIR \
 && printf '%s\n' "/usr/share/pagewire/driver-legacy/ppd/1:/var/lib/${APP}/ppd" > /usr/share/pagewire/driver-legacy/env/PPD_DIRS \
 # The source packages this bundle adds to base's.
 && LC_ALL=C sort -u /usr/share/pagewire/source-packages.txt > /tmp/base-sources \
 && dpkg-query -W -f '${source:Package}=${source:Version}\n' | LC_ALL=C sort -u > /tmp/full-sources \
 && LC_ALL=C comm -13 /tmp/base-sources /tmp/full-sources > /usr/share/pagewire/driver-legacy/source-packages.txt \
 && rm /tmp/base-sources /tmp/full-sources \
 && test -s /usr/share/pagewire/driver-legacy/source-packages.txt \
 # The base packages this bundle's packages depend on with (= version); farm-check compares them with the device image.
 && dpkg-query -W -f '${Package}\t${Depends}\n' \
    | awk -F'\t' 'NR==FNR{b[$1];next} !($1 in b){n=split($2,d,/, */);for(i=1;i<=n;i++)if(d[i]~/\(= /){split(d[i],x," ");sub(/:any$/,"",x[1]);if(x[1] in b)print x[1]}}' /usr/share/pagewire/base-packages.txt - \
    | LC_ALL=C sort -u | xargs -r dpkg-query -W -f '${Package}=${Version}\n' | LC_ALL=C sort -u \
    > /usr/share/pagewire/driver-legacy/base-pins.txt
RUN --mount=type=bind,from=pappl-base,source=/src/check-fork-gate.sh,target=/tmp/check-fork-gate.sh sh /tmp/check-fork-gate.sh "/usr/local/bin/${APP}"
# The legacy drivers come first: pappl-retrofit marks every driver in the last directory "user-added".
ENV TESTPAGE_DIR=/usr/local/share/${APP} \
    PPD_DIRS=/usr/share/pagewire/driver-legacy/ppd/1:/var/lib/${APP}/ppd
# The driver list for the index, after the ENV line so it sees the service's PPD_DIRS,
# BACKEND_DIR and NO_DRIVERLESS_PPDS (the envdir above holds the same values). /var/lib/<app>
# links into /run/state, which the printer-app service creates at run time.
RUN mkdir -p "/run/state/apps/${APP}/lib/ppd" \
 && "/usr/local/bin/${APP}" drivers > /usr/share/pagewire/driver-legacy/drivers.txt && test -s /usr/share/pagewire/driver-legacy/drivers.txt \
 && rm -rf /run/state
COPY NOTICE THIRD_PARTY_NOTICES.md /usr/share/pagewire/driver-legacy/
# Where this bundle's source is: the tag CI's sources job publishes (v1.2.3 -> 1.2.3-sources,
# main -> main-sources). Declared late, so a new VERSION rebuilds only this layer.
ARG VERSION
ARG IMAGE=pagewire-driver-legacy
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
RUN printf '%s\n' "${SOURCES_REF}" > /usr/share/pagewire/driver-legacy/SOURCES

# The bundles: what each <family>-full adds over base. driverfarm delta fails when a family's
# apt run changed a file of base (see its message and CONTRIBUTING).
FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS driverfarm-tool
WORKDIR /src
COPY go.mod go.sum ./
COPY tools/driverfarm/ tools/driverfarm/
RUN GOTOOLCHAIN=local CGO_ENABLED=0 go build -o /usr/local/bin/driverfarm ./tools/driverfarm

FROM driverfarm-tool AS ps-delta
RUN --mount=from=base,target=/in/base --mount=from=ps-full,target=/in/full driverfarm delta -name ps -base /in/base -full /in/full -o /out

FROM scratch AS driver-ps
COPY --from=ps-delta /out/ /
ARG VERSION
ARG IMAGE=pagewire-driver-ps
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"

FROM driverfarm-tool AS hplip-delta
RUN --mount=from=base,target=/in/base --mount=from=hplip-full,target=/in/full driverfarm delta -name hplip -base /in/base -full /in/full -o /out

FROM scratch AS driver-hplip
COPY --from=hplip-delta /out/ /
ARG VERSION
ARG IMAGE=pagewire-driver-hplip
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"

FROM driverfarm-tool AS gutenprint-delta
RUN --mount=from=base,target=/in/base --mount=from=gutenprint-full,target=/in/full driverfarm delta -name gutenprint -base /in/base -full /in/full -o /out

FROM scratch AS driver-gutenprint
COPY --from=gutenprint-delta /out/ /
ARG VERSION
ARG IMAGE=pagewire-driver-gutenprint
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"

FROM driverfarm-tool AS ghostscript-delta
RUN --mount=from=base,target=/in/base --mount=from=ghostscript-full,target=/in/full driverfarm delta -name ghostscript -base /in/base -full /in/full -o /out

FROM scratch AS driver-ghostscript
COPY --from=ghostscript-delta /out/ /
ARG VERSION
ARG IMAGE=pagewire-driver-ghostscript
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"

FROM driverfarm-tool AS legacy-delta
RUN --mount=from=base,target=/in/base --mount=from=legacy-full,target=/in/full driverfarm delta -name legacy -base /in/base -full /in/full -o /out

FROM scratch AS driver-legacy
COPY --from=legacy-delta /out/ /
ARG VERSION
ARG IMAGE=pagewire-driver-legacy
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"

# The bundles the device image links in, chosen by DRIVERS.
FROM scratch AS drivers-local
COPY --from=driver-ps / /bundles/ps/
COPY --from=driver-hplip / /bundles/hplip/
COPY --from=driver-gutenprint / /bundles/gutenprint/
COPY --from=driver-ghostscript / /bundles/ghostscript/
COPY --from=driver-legacy / /bundles/legacy/

FROM ${DRIVER_PS_REF:-scratch} AS pushed-driver-ps
FROM ${DRIVER_HPLIP_REF:-scratch} AS pushed-driver-hplip
FROM ${DRIVER_GUTENPRINT_REF:-scratch} AS pushed-driver-gutenprint
FROM ${DRIVER_GHOSTSCRIPT_REF:-scratch} AS pushed-driver-ghostscript
FROM ${DRIVER_LEGACY_REF:-scratch} AS pushed-driver-legacy

FROM scratch AS drivers-pushed
COPY --from=pushed-driver-ps / /bundles/ps/
COPY --from=pushed-driver-hplip / /bundles/hplip/
COPY --from=pushed-driver-gutenprint / /bundles/gutenprint/
COPY --from=pushed-driver-ghostscript / /bundles/ghostscript/
COPY --from=pushed-driver-legacy / /bundles/legacy/

FROM drivers-${DRIVERS} AS drivers

# The device image without the driver farm: what the farm's links must not shadow.
FROM base AS device-nofarm
ARG NONROOT_UID
COPY --from=ipp-usb /out/ipp-usb /usr/local/sbin/ipp-usb
COPY --from=ipp-usb /out/quirks/ /usr/share/ipp-usb/quirks/
COPY --from=ipp-usb /src/LICENSE /usr/share/licenses/ipp-usb/LICENSE
COPY --from=ipp-usb /out/LICENSE.go /out/LICENSE.goipp /out/ipp-usb-nonroot.patch /usr/share/licenses/ipp-usb/
# /usr/local/bin stays a real directory (it holds airsaned), so the farm links each printer
# application in it on its own.
COPY --from=airsane /out/airsaned /usr/local/bin/airsaned
COPY --from=airsane /src/LICENSE /usr/share/licenses/airsane/LICENSE
# libsane1's xerox_mfp backend, replaced by the patched build (same file name, checked in xerox-mfp).
COPY --from=xerox-mfp /xerox-mfp/ /
COPY images/device/dbus.conf images/device/avahi-daemon.conf /etc/pagewire/
# The s6 run scripts (agent prepare links the scandir's services to them) and the entrypoint.
COPY --chmod=0755 images/device/s6/dbus/run /etc/pagewire/s6/dbus/run
COPY --chmod=0755 images/device/s6/avahi/run /etc/pagewire/s6/avahi/run
COPY --chmod=0755 images/device/s6/agent/run /etc/pagewire/s6/agent/run
COPY --chmod=0755 images/device/s6/tpl/ /etc/pagewire/s6/tpl/
COPY --chmod=0755 images/device/s6/init /usr/local/lib/pagewire/init
COPY --from=go /out/pagewire /pagewire
COPY --from=go /out/licenses /licenses
RUN test -x /usr/bin/dbus-daemon && test -x /usr/sbin/avahi-daemon && test -x /usr/sbin/ippeveprinter \
 && test -x /usr/bin/s6-svscan && test -x /usr/bin/s6-svwait && test -x /usr/bin/s6-envdir \
 && test -e "/usr/lib/$(uname -m)-linux-gnu/sane/libsane-hpaio.so.1" \
 && test -e "/usr/lib/$(uname -m)-linux-gnu/sane/libsane-test.so.1" \
 && tr '\0' '\n' < "/usr/lib/$(uname -m)-linux-gnu/sane/libsane-xerox_mfp.so.1" | grep -qx '%s: ADF present: %s' \
 && if ldd /usr/local/sbin/ipp-usb /usr/local/bin/airsaned "/usr/lib/$(uname -m)-linux-gnu/sane/libsane-xerox_mfp.so.1" | grep 'not found'; then exit 1; fi
# The env files Go writes (internal/s6 WriteService) end in one newline; every template must read them under set -eu.
RUN d=$(mktemp -d) && mkdir "$d/env" && cd "$d" \
 && printf '%s\n' ps > env/FAMILY && printf '%s\n' ps-printer-app > env/APP && printf '%s\n' 8001 > env/PORT \
 && printf '%s\n' ' Sim printer ' > env/NAME && printf '\n' > env/LOCATION \
 && for t in /etc/pagewire/s6/tpl/*; do grep -E '^IFS= read -r [A-Z_]+ < env/[A-Z_]+$' "$t" | sh -eu \
      || { echo "s6 template $t cannot read its env files" >&2; exit 1; }; done \
 && sh -euc 'IFS= read -r N < env/NAME; test "$N" = " Sim printer "; IFS= read -r L < env/LOCATION; test -z "$L"' \
 && cd / && rm -rf "$d"
# ipp-usb accepts the configuration the agent writes (internal/services ippUSBConf), as uid 65532:
# unpatched ipp-usb exits 1 for any uid but 0.
RUN --mount=type=bind,source=internal/services/testdata/ipp-usb.conf,target=/run/pagewire/ipp-usb/ipp-usb.conf setpriv --reuid="${NONROOT_UID}" --regid="${NONROOT_UID}" --clear-groups /usr/local/sbin/ipp-usb check
# The driver lock: each family's bundle by the digest CI pushed; empty for DRIVERS=local, whose
# pulls fail with "this build pins no driver image".
ARG DRIVER_PS_REF
ARG DRIVER_HPLIP_REF
ARG DRIVER_GUTENPRINT_REF
ARG DRIVER_GHOSTSCRIPT_REF
ARG DRIVER_LEGACY_REF
RUN digest() { case "$1" in *@sha256:*) printf '%s' "${1#*@}" ;; esac; } \
 && printf '{"registry":"ghcr.io/thephaseless","drivers":{"ps":{"image":"pagewire-driver-ps","digest":"%s"},"hplip":{"image":"pagewire-driver-hplip","digest":"%s"},"gutenprint":{"image":"pagewire-driver-gutenprint","digest":"%s"},"ghostscript":{"image":"pagewire-driver-ghostscript","digest":"%s"},"legacy":{"image":"pagewire-driver-legacy","digest":"%s"}}}\n' \
      "$(digest "${DRIVER_PS_REF}")" "$(digest "${DRIVER_HPLIP_REF}")" "$(digest "${DRIVER_GUTENPRINT_REF}")" "$(digest "${DRIVER_GHOSTSCRIPT_REF}")" "$(digest "${DRIVER_LEGACY_REF}")" \
      > /usr/share/pagewire/drivers.lock

# The driver farm: a link /P -> /data/drivers/current/P for every path the bundles add.
FROM driverfarm-tool AS farm
RUN --mount=from=device-nofarm,target=/in/root --mount=from=drivers,target=/in/drivers \
    driverfarm farm -root /in/root -bundle ps=/in/drivers/bundles/ps -bundle hplip=/in/drivers/bundles/hplip -bundle gutenprint=/in/drivers/bundles/gutenprint -bundle ghostscript=/in/drivers/bundles/ghostscript -bundle legacy=/in/drivers/bundles/legacy -target /data/drivers/current -o /out

# The device image with every bundle installed, as the agent installs them: each library
# resolves, each application lists the drivers its bundle was built with, each bundle was cut
# from a base whose exact-version dependencies match this image's, and the fork gate holds.
FROM device-nofarm AS farm-check
ARG NONROOT_UID
COPY --from=farm /out/ /
COPY --from=drivers /bundles/ps/ /data/drivers/current/
COPY --from=drivers /bundles/hplip/ /data/drivers/current/
COPY --from=drivers /bundles/gutenprint/ /data/drivers/current/
COPY --from=drivers /bundles/ghostscript/ /data/drivers/current/
COPY --from=drivers /bundles/legacy/ /data/drivers/current/
RUN find /data/drivers/current -type f | while read -r f; do \
      if [ "$(head -c 4 "$f" | tail -c 3)" = ELF ] && ldd "$f" 2>/dev/null | grep 'not found'; then echo "farm-check: $f" >&2; exit 1; fi; \
    done \
 && test -x /usr/lib/cups/backend/usb && test -x /usr/lib/cups/backend/socket && test -x /usr/lib/cups/backend/ipp \
 && test -x /usr/lib/cups/backend/hp \
 && setpriv --reuid="${NONROOT_UID}" --regid="${NONROOT_UID}" --clear-groups sh -c 'for b in usb hp; do test -r "/usr/lib/cups/backend/$b" && test -x "/usr/lib/cups/backend/$b" || { echo "farm-check: CUPS backend $b is not readable and executable by uid 65532 (pappl-retrofit skips it)" >&2; exit 1; }; done' \
 && for a in ps:ps-printer-app hplip:hplip-printer-app gutenprint:gutenprint-printer-app ghostscript:ghostscript-printer-app legacy:legacy-printer-app; do \
      f=${a%%:*} && app=${a#*:} && mkdir -p "/run/state/apps/$app/lib/ppd" \
      && s6-envdir "/usr/share/pagewire/driver-$f/env" "/usr/local/bin/$app" drivers | cmp - "/usr/share/pagewire/driver-$f/drivers.txt" \
      || { echo "farm-check: $app lists other drivers in the device image than in $f-full" >&2; exit 1; }; \
    done \
 && rm -rf /run/state
RUN for f in ps hplip gutenprint ghostscript legacy; do \
      p=/data/drivers/current/usr/share/pagewire/driver-$f/base-pins.txt; \
      cut -d= -f1 "$p" | xargs -r dpkg-query -W -f '${Package}=${Version}\n' | LC_ALL=C sort -u | diff "$p" - \
        || { echo "farm-check: bundle $f was built on a base whose exact-version dependencies differ from this image's base (lines above: < bundle, > image). The bundle and the device image came from base layers of different cache states: rebuild with --no-cache-filter base,ps-full,hplip-full,gutenprint-full,ghostscript-full,legacy-full,device-nofarm; in CI delete the GitHub Actions caches of scopes pagewire-device and pagewire-driver-$f and re-run the workflow." >&2; exit 1; }; \
    done
RUN --mount=type=bind,from=pappl-base,source=/src/check-fork-gate.sh,target=/tmp/check-fork-gate.sh \
    for app in ps-printer-app hplip-printer-app gutenprint-printer-app ghostscript-printer-app legacy-printer-app; do sh /tmp/check-fork-gate.sh "/usr/local/bin/$app" || exit 1; done \
 && touch /ok

FROM device-nofarm AS device
ARG MESSAGEBUS_UID
ARG AVAHI_UID
ARG NONROOT_UID
COPY --from=farm /out/ /
COPY --from=farm-check /ok /usr/share/pagewire/farm-checked
COPY NOTICE THIRD_PARTY_NOTICES.md /usr/share/pagewire/
# Where this image's source is: the tag CI's sources job publishes (v1.2.3 -> 1.2.3-sources,
# main -> main-sources). Declared late, so a new VERSION rebuilds only this layer.
ARG VERSION
ARG IMAGE=pagewire-device
ARG SOURCES_REF=ghcr.io/thephaseless/${IMAGE}:${VERSION#v}-sources
RUN printf '%s\n' "${SOURCES_REF}" > /usr/share/pagewire/SOURCES
LABEL io.github.thephaseless.pagewire.sources="${SOURCES_REF}"
LABEL io.github.thephaseless.pagewire.uid.messagebus="${MESSAGEBUS_UID}" \
      io.github.thephaseless.pagewire.uid.avahi="${AVAHI_UID}" \
      io.github.thephaseless.pagewire.uid.nonroot="${NONROOT_UID}"
# As non-root, libcups and PAPPL keep TLS credentials in $HOME/.cups/ssl; /run/state survives container restarts.
ENV HOME=/run/state
# uid 65532 with no capabilities is the only mode (SECURITY.md); agent prepare refuses any other uid or gid.
USER ${NONROOT_UID}:${NONROOT_UID}
ENTRYPOINT ["/usr/local/lib/pagewire/init"]
EXPOSE 8001-8005 8090 8631 60000-60009 5353/udp

# The SANE USB index (internal/catalog/sane-usb.tsv) from the device image's backends.
FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS sane-index-build
WORKDIR /src
COPY go.mod go.sum ./
COPY tools/saneindex/ tools/saneindex/
COPY --from=device-nofarm /etc/sane.d/ /in/sane.d/
COPY --from=device-nofarm /usr/lib/*-linux-gnu/sane/ /in/libs/
COPY --from=sane-desc /out/ /in/desc/
RUN mkdir /out \
 && GOTOOLCHAIN=local CGO_ENABLED=0 go run ./tools/saneindex -o /out/sane-usb.tsv \
      -conf /in/sane.d -dll /in/sane.d/dll.conf -libs /in/libs \
      -desc /in/desc/descriptions -desc /in/desc/descriptions-external

FROM scratch AS sane-index
COPY --from=sane-index-build /out/ /


# The driver index (internal/catalog/drivers.tsv.gz) from the five families' driver lists.
FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS driver-index-build
WORKDIR /src
COPY go.mod go.sum ./
COPY tools/driverindex/ tools/driverindex/
COPY --from=ps-full /usr/share/pagewire/driver-ps/drivers.txt /in/ps.txt
COPY --from=hplip-full /usr/share/pagewire/driver-hplip/drivers.txt /in/hplip.txt
COPY --from=gutenprint-full /usr/share/pagewire/driver-gutenprint/drivers.txt /in/gutenprint.txt
COPY --from=ghostscript-full /usr/share/pagewire/driver-ghostscript/drivers.txt /in/ghostscript.txt
COPY --from=legacy-full /usr/share/pagewire/driver-legacy/drivers.txt /in/legacy.txt
RUN mkdir -p /out \
 && GOTOOLCHAIN=local CGO_ENABLED=0 go run ./tools/driverindex -o /out/drivers.tsv.gz \
      -in ps=/in/ps.txt -in hplip=/in/hplip.txt -in gutenprint=/in/gutenprint.txt \
      -in ghostscript=/in/ghostscript.txt -in legacy=/in/legacy.txt

FROM scratch AS driver-index
COPY --from=driver-index-build /out/ /

# Package lists for the sources target, chosen by SOURCES_LISTS.
FROM scratch AS lists-local
COPY --from=device /usr/share/pagewire/source-packages.txt /lists/device.txt
COPY --from=device /usr/share/pagewire/apt-snapshots.txt /lists/snapshots/device.txt
COPY --from=ps-full /usr/share/pagewire/driver-ps/source-packages.txt /lists/ps.txt
COPY --from=ps-full /usr/share/pagewire/driver-ps/apt-snapshots.txt /lists/snapshots/ps.txt
COPY --from=hplip-full /usr/share/pagewire/driver-hplip/source-packages.txt /lists/hplip.txt
COPY --from=hplip-full /usr/share/pagewire/driver-hplip/apt-snapshots.txt /lists/snapshots/hplip.txt
COPY --from=gutenprint-full /usr/share/pagewire/driver-gutenprint/source-packages.txt /lists/gutenprint.txt
COPY --from=gutenprint-full /usr/share/pagewire/driver-gutenprint/apt-snapshots.txt /lists/snapshots/gutenprint.txt
COPY --from=ghostscript-full /usr/share/pagewire/driver-ghostscript/source-packages.txt /lists/ghostscript.txt
COPY --from=ghostscript-full /usr/share/pagewire/driver-ghostscript/apt-snapshots.txt /lists/snapshots/ghostscript.txt
COPY --from=legacy-full /usr/share/pagewire/driver-legacy/source-packages.txt /lists/legacy.txt
COPY --from=legacy-full /usr/share/pagewire/driver-legacy/apt-snapshots.txt /lists/snapshots/legacy.txt

# The pushed stages only COPY, so the arm64 one needs no emulation.
FROM --platform=linux/amd64 ${PUSHED_IMAGE} AS pushed-amd64
FROM --platform=linux/arm64 ${PUSHED_IMAGE} AS pushed-arm64

FROM scratch AS lists-pushed
ARG PUSHED_DIR
COPY --from=pushed-amd64 ${PUSHED_DIR}/source-packages.txt /lists/amd64.txt
COPY --from=pushed-arm64 ${PUSHED_DIR}/source-packages.txt /lists/arm64.txt
COPY --from=pushed-amd64 ${PUSHED_DIR}/apt-snapshots.txt /lists/snapshots/amd64.txt
COPY --from=pushed-arm64 ${PUSHED_DIR}/apt-snapshots.txt /lists/snapshots/arm64.txt

FROM lists-${SOURCES_LISTS} AS lists

# Corresponding source: the union of the package lists, plus git archives of the pinned
# commits of everything built from source, the patches and the build files.
FROM ubuntu:26.04@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db AS sources-fetch
# docker-clean turns apt's binary caches off; without them each apt-get call below takes 10 times as long.
RUN sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/ubuntu.sources \
 && rm -f /etc/apt/apt.conf.d/docker-clean
COPY images/apt-source-fetch.sh /usr/local/bin/
COPY --from=lists /lists/ /sources/lists/
WORKDIR /sources/ubuntu
# apt-source-fetch.sh falls back to the recorded snapshots for versions Ubuntu has superseded.
RUN sort -u /sources/lists/*.txt > /sources/source-packages.txt \
 && chown _apt /sources/ubuntu \
 && sh /usr/local/bin/apt-source-fetch.sh /sources/source-packages.txt /sources/lists/snapshots/*.txt \
 && test "$(ls *.dsc | wc -l)" = "$(wc -l < /sources/source-packages.txt)"
# Upstream sources as git archives of the pinned commits the binaries were built from.
COPY --from=ipp-usb /out/upstream/ /sources/upstream/
COPY --from=airsane /out/upstream/ /sources/upstream/
COPY --from=pappl-base /out/upstream/ /sources/upstream/
COPY --from=ps-build /out/upstream/ /sources/upstream/
COPY --from=hplip-build /out/upstream/ /sources/upstream/
COPY --from=gutenprint-build /out/upstream/ /sources/upstream/
COPY --from=ghostscript-build /out/upstream/ /sources/upstream/
# The patches applied to the upstreams and Ubuntu source packages built here, and the patches' self-tests.
COPY images/driver/patches/ /sources/patches/
COPY images/device/patches/ /sources/patches/
COPY images/driver/fork-gate-test.c images/driver/filter-chain-test.c /sources/patches/
# How the images were built.
COPY images/device/Dockerfile images/device/dbus.conf images/device/avahi-daemon.conf images/apt-source-fetch.sh /sources/build/
COPY images/device/s6/ /sources/build/s6/

FROM scratch AS sources
COPY --from=sources-fetch /sources /sources
