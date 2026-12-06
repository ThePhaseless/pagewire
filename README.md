# pagewire

pagewire turns USB printers, scanners and multifunction devices, any number of each, into network printers and scanners that phones, tablets and computers find by themselves, plus a web page for printing and scanning from any browser. It runs on Kubernetes or on Docker or Podman hosts as two containers you deploy yourself, and drives the OpenPrinting daemons (ipp-usb, PAPPL printer applications, AirSane, Avahi) for you. You describe the devices in one YAML file, or let the setup wizard write it.

Clients see IPP printers that driverless (IPP Everywhere) clients can use, and eSCL scanners. These are the protocols that AirPrint and Mopria clients speak. pagewire is not certified by Apple, the Mopria Alliance or the Printer Working Group, and it is not affiliated with them. AirPrint, Mopria and IPP Everywhere are trademarks of their owners (see `NOTICE`).

## Status

pagewire has no release yet. It has been tested with the simulated backend and, in CI, with the device container and its real daemons but no printer attached: Avahi, the PostScript PAPPL printer application, AirSane with the SANE `test` backend, and `ippeveprinter`. It has not yet been run with a physical printer, so expect rough edges on real hardware, and please report what you find.

pagewire supports USB printers and multifunction devices that speak IPP over USB, and those that a free driver in its driver bundles lists by model: HPLIP, the classic CUPS drivers (SpliX, brlaser, Epson ESC/P-R, ptouch, c2esp, SAG-GDI), the PostScript and Ghostscript (foomatic) drivers, and Gutenprint. Printers that no driver lists by model but that report PostScript or PCL get a generic driver. Scanners work through ipp-usb or through AirSane and the SANE backends Ubuntu ships.

## How it works

| Part | Runs as | What it does |
|---|---|---|
| Panel | Image `pagewire`: the Deployment `pagewire` on Kubernetes, the `panel` service with Compose | Web UI and REST API on `:8080`, the agent endpoint on `:8081`. Reads `/data/pagewire.yaml`, picks drivers from its catalog and tells each device container what to run. It uses no Kubernetes API and no Docker socket |
| Device container | Image `pagewire-device`, one on each machine with USB devices: the DaemonSet `pagewire-device` on Kubernetes, the `device` service with Compose | s6-svscan runs as PID 1 and supervises dbus, Avahi and the agent. The agent adds the daemons the config needs: ipp-usb, one PAPPL printer application per driver family in use, AirSane, and simulated printers |
| Agent | `/pagewire agent run` in the device container, the same binary as the panel | Probes USB, downloads the driver bundles and vendor files, sets up one PAPPL print queue per printer over loopback IPP, browses DNS-SD, and reports to the panel. Each report waits up to 20 s for a change from the panel. It opens no port |
| Driver bundles | Images `pagewire-driver-<family>`, pulled by the agent | One printer application and its Ubuntu driver packages per family, unpacked into `/data/drivers` of the device container (see [Drivers and vendor files](#drivers-and-vendor-files-eulas)) |
| Simulated backend | Inside the panel (`--backend=sim`) | In-process virtual printers and scanners, for trying pagewire and for tests |

The panel and the device containers are static: you deploy them, and pagewire never creates, changes or deletes a container or a Kubernetes object. A config change makes a device container start, stop or restart daemons inside itself. pagewire never runs commands either: it talks IPP, eSCL and D-Bus, and drives s6 through its control FIFOs.

pagewire picks the driver by itself, from the printer's IEEE-1284 device ID and an index of every driver the printer applications list. The index is generated from the driver bundles at build time (`internal/catalog/drivers.tsv.gz`), so it holds no hand-written vendor rules. It leaves out drivers that need `hpijs`, which the bundles do not ship:

1. A printer that speaks IPP over USB gets ipp-usb, which also handles its scanner. No driver is needed.
2. Otherwise pagewire looks the printer's maker and model up in the index. When several driver families list it, the order in `driverPriority` in `internal/catalog/catalog.yaml` decides: HPLIP, the classic CUPS drivers, PostScript, Gutenprint, then Ghostscript. Within a family a driver the family recommends wins.
3. Otherwise a printer whose device ID lists PostScript or PCL gets the matching generic driver.
4. Otherwise no driver matches. A scanner on the same device still runs, the wizard and Status show the device ID the printer reported, and the configured printer stays degraded with "No printer driver matches this device. Choose a driver in Settings."

Scanners go through AirSane, which loads the SANE backends listed for the device's USB IDs in a second generated index (`internal/catalog/sane-usb.tsv`), or a default set when the device is not listed. Status shows which step chose the driver, and its name.

You can override all of this per device in the config: a printer's `driver` picks the family (`ps`, `hplip`, `gutenprint`, `ghostscript`, `legacy` or `ipp-usb`), its `driverName` the exact driver name a printer application lists, and a scanner's `backend` picks `ipp-usb` or `airsane`. A family without a `driverName` gets its best match for the printer, else its generic driver, else the application's own automatic choice. A `driverName` with `driver: auto` goes to the first family in `driverPriority` that lists it. pagewire rejects a `driverName` with `driver: ipp-usb` or in simulated mode. A `driverName` the chosen family does not list, such as a typo or a driver an update dropped, leaves pagewire's own choice running (within the chosen family, if you set one) and the printer degraded until you change it. If a printer application lacks the driver the index picked, because the bundle and the index come from different package versions, the queue falls back to the application's own automatic choice and the printer shows as degraded. A `driverName` you set never falls back: the queue reports the error instead.

To find a name, read the list each driver bundle carries. A bundle is built `FROM scratch` and holds no shell, so copy the file out of it:

```sh
id=$(docker create ghcr.io/thephaseless/pagewire-driver-legacy:main none)
docker cp "$id":/usr/share/pagewire/driver-legacy/drivers.txt - | tar -xO
docker rm "$id"
```

Each line starts with the name. Lines whose device ID has `DRV:Dhpijs` are drivers that need `hpijs`; they are not in the index and cannot be chosen.

## Requirements

- A Linux machine for each group of USB printers and scanners, running Kubernetes, Docker Engine or rootful Podman. The panel can run on any of them, or elsewhere.
- No other mDNS responder (avahi-daemon) on a machine whose device container uses the host network: two responders on one host make discovery unreliable.
- Free ports where the device container serves the LAN: 8001 to 8005 (printer applications), 8090 (AirSane) and 60000 to 60009 (ipp-usb), plus 5353/udp for mDNS.
- An authenticating reverse proxy in front of the web UI (see [Reverse proxy](#reverse-proxy)).
- Internet access from the device containers to `ghcr.io` for the driver bundles, or a mirror or an offline copy (see [Drivers and vendor files](#drivers-and-vendor-files-eulas)).

## Quick start (simulated printer)

```sh
docker compose up
```

Compose builds the panel image from source, which takes several minutes the first time. The container's health check turns healthy about 30 s after it starts.

Open http://127.0.0.1:8080. The setup wizard detects a simulated IPP-over-USB printer, writes the config, and brings up a virtual printer and scanner you can print to and scan from in the browser. Nothing touches real hardware.

`compose.yaml` is a demo. It runs only the simulated backend. For a real printer, use one of the layouts in `deploy/compose` (see [Deploying with Docker or Podman](#deploying-with-docker-or-podman)) or Kubernetes (see [Deploying on Kubernetes](#deploying-on-kubernetes)).

It publishes port 8080 on 127.0.0.1 only. If you change that to reach it from another machine, also set `PAGEWIRE_ALLOWED_HOSTS` to the host name or IP address you open it with, or to `*`. By default pagewire answers only `localhost`, `127.0.0.1` and `[::1]`, and any other host gets 421.

## Deploying on Kubernetes

`deploy/base` holds the panel (namespace `printing`, the Deployment, a ClusterIP Service, the data PVC and a NetworkPolicy), and `deploy/device` the device DaemonSet for the nodes you label `pagewire.thephaseless.github.io/usb=true`. Neither needs a service account or any RBAC. `docs/kubernetes.md` walks through the setup in order: USB passthrough, generic-device-plugin with `/dev/bus/usb` as a directory, the agent token Secret, the values marked `CHANGE ME`, hotplug, Pod Security and the admission policy, volumes, the ingress and allowed hosts, the NetworkPolicy, the Multus and LoadBalancer variants, image tags and the memory limit.

## Deploying with Docker or Podman

`deploy/compose` has three layouts for one Linux host with USB printers and scanners. Each runs the panel and one device container in the Compose project `pagewire`; they differ in how the device container meets the LAN (see [Network modes](#network-modes)):

| File | Device container | Use it when |
|---|---|---|
| `compose.host.yaml` | On the host network. Reaches the panel at `http://127.0.0.1:8081`, which the panel publishes on loopback only | The host may serve mDNS and the printer ports itself. The usual choice |
| `compose.macvlan.yaml` | Its own address on the LAN (`lan0`, macvlan on `PAGEWIRE_LAN_PARENT`, default `eth0`), plus the bridge network `pagewire` to reach the panel | The host runs its own mDNS responder or uses the printer ports. Set a free LAN address and your subnet in the file. Needs Docker Engine 28.1 and Compose 2.36 or newer |
| `compose.ports.yaml` | On the bridge network `pagewire`, with 8001-8005, 8090 and 60000-60009 published on `PAGEWIRE_PUBLISH_ADDRESS` (default all addresses). mDNS is off | The host network is not an option. Clients add the printers by address. Set `PAGEWIRE_ADVERTISE_ADDRESS` to the host's LAN address |

In all three the device container runs as uid and gid 65532 with every capability dropped, a read-only root file system and no privilege escalation. It mounts `/dev/bus/usb` read-only and reaches the USB device nodes through the device cgroup rule `c 189:* rw` and the host group of the udev rule in [USB access with Docker or Podman](#usb-access-with-docker-or-podman), which `group_add` adds to the container, so a printer plugged in later works without a restart. `/run` is a 64 MB tmpfs with mode 1777 (every process runs as 65532), `/tmp` (print spools) an anonymous volume on disk, and `/data` the volume `device-data`. The panel runs as uid 65532 and keeps its config and scans in the volume `panel-data`.

Start it from a checkout of this repository:

```sh
printf %s "$(openssl rand -hex 16)" > deploy/compose/agent-token
docker network create proxy   # once, unless your reverse proxy's network already exists
PAGEWIRE_ALLOWED_HOSTS=print.example.com PAGEWIRE_DEVICE_NAME=$(hostname) \
  PAGEWIRE_USB_GID=$(getent group pagewire-usb | cut -d: -f3) \
  docker compose -f deploy/compose/compose.host.yaml up -d
```

- The token file holds the shared agent token, at least 32 characters; it is git-ignored. `PAGEWIRE_TOKEN_FILE` points the layouts at another file.
- The panel publishes no UI port. Put it on your reverse proxy's network (`PAGEWIRE_PROXY_NETWORK`, default `proxy`, which must exist) and route your host name to `panel:8080`. `PAGEWIRE_ALLOWED_HOSTS` is required and holds that host name.
- `PAGEWIRE_DEVICE_NAME` names the device container in the UI; use the host name.
- `PAGEWIRE_USB_GID` is required: the gid of the host group `pagewire-usb` that the udev rule gives the USB device nodes (see [USB access with Docker or Podman](#usb-access-with-docker-or-podman)). Without it Compose stops before starting anything.
- `PAGEWIRE_IMAGE` and `PAGEWIRE_DEVICE_IMAGE` replace the two images, for example to pin a release by digest (see [Images](#images)).
- To require the proxy secret, add `PAGEWIRE_PROXY_SECRET` or `PAGEWIRE_PROXY_SECRET_FILE` to the panel's `environment` (see [Reverse proxy](#reverse-proxy)).

Then open your host name. With no config file the wizard starts, shows what the device container found on USB, and writes the file.

On Podman, enable the root API socket and point Docker Compose at it:

```sh
sudo systemctl enable --now podman.socket
DOCKER_HOST=unix:///run/podman/podman.sock docker compose -f deploy/compose/compose.host.yaml up -d
```

On Ubuntu with AppArmor 4 (24.04 and later) Podman confines each container under `containers-default-<version>` stacked with the `crun` profile, and that profile's signal rule then denies every signal between the container's own processes ([Launchpad bug 2040483](https://bugs.launchpad.net/bugs/2040483)). The device container still runs, but `podman stop` cannot shut its services down and kills them after the grace period. Until Ubuntu ships the fix, the one setting that helps is running that host's Podman containers without AppArmor, as CI does: `apparmor_profile = "unconfined"` in the `[containers]` table of `/etc/containers/containers.conf` (unloading the crun profile is not enough). It applies to every container on that host, so weigh it against stopping the device container by `SIGKILL`. Check for the problem with `sudo dmesg | grep 'apparmor="DENIED" operation="signal"'`.

CI runs the host and ports layouts on Docker and on rootful Podman through its socket. `podman compose` also works when its provider is docker-compose; podman-compose (the Python tool) is untested.

### USB access with Docker or Podman

The device container runs as uid 65532, and the host's USB device nodes belong to root (group `lp` for printers on most distributions), so it cannot open them by itself. A udev rule gives every USB device node the host group `pagewire-usb`, and Compose adds that group to the container. Run once on each host with USB devices:

```sh
sudo groupadd --system pagewire-usb
echo 'SUBSYSTEM=="usb", ENV{DEVTYPE}=="usb_device", GROUP="pagewire-usb"' | sudo tee /etc/udev/rules.d/70-pagewire-usb.rules
sudo udevadm control --reload && sudo udevadm trigger --subsystem-match=usb --action=change
ls -ln /dev/bus/usb/*/*   # group column: the gid of pagewire-usb
```

- udev keeps its default mode 0664, so the group can read and write the nodes. A device plugged in later gets the group too.
- The rule covers every USB device on the host, as the cgroup rule `c 189:* rw` does.
- The rule replaces the group earlier rules give a node. On systemd distributions `50-udev-default.rules` gives printers and IPP-over-USB devices group `lp`, and some distributions give scanners a group of their own. After this rule those nodes belong to `pagewire-usb`, and host users and tools that relied on `lp` (a host CUPS, `hp-toolbox`) lose access unless they join `pagewire-usb`. The file name starts with `70-` so that udev applies it after those rules and its group is the one that sticks.
- A host that must keep `lp` can grant the group through an ACL instead: replace `GROUP="pagewire-usb"` with `RUN+="/usr/bin/setfacl -m g:pagewire-usb:rw $env{DEVNAME}"` (it needs the `acl` package). pagewire does not test this variant; `getfacl` on a node shows whether it applied.
- Pass the group's gid as `PAGEWIRE_USB_GID=$(getent group pagewire-usb | cut -d: -f3)` in the start command. Group names differ between hosts, so Compose takes the number.

### Device containers on other hosts

For USB devices on a second machine, set up the udev rule there too (see [USB access with Docker or Podman](#usb-access-with-docker-or-podman)), and run only the device service, with the same token, that machine's `PAGEWIRE_USB_GID` and a unique `PAGEWIRE_DEVICE_NAME`:

```sh
docker compose -f deploy/compose/compose.host.yaml up -d device
```

In an override file, set `PAGEWIRE_PANEL_URL` on it to the panel's agent endpoint as that machine can reach it, for example `https://print-agent.example.com` routed by your reverse proxy to `panel:8081`, and `PAGEWIRE_REACH_ADDRESS` to that machine's LAN address, so the panel can query its printers and scanners. Compose still reads the whole file, so `PAGEWIRE_ALLOWED_HOSTS` must be set to some value there too. Over plain HTTP the token crosses the network in clear; use HTTPS between hosts (see `SECURITY.md`).

### Limits

- Rootless Docker and rootless Podman are not supported: they cannot open USB device nodes or apply device-cgroup rules.
- SELinux hosts need `setsebool -P container_use_devices on` for the USB devices.
- One device container per host. Two would want the same ports, and each would claim every USB device of the host.
- Logs: the containers use the engine's default log driver. Configure log rotation in the daemon (`/etc/docker/daemon.json`).

Stopping and cleaning up: `docker compose -f deploy/compose/<layout> down` stops both containers. `down -v` also removes the config and stored scans (`panel-data`) and the downloaded drivers and vendor files (`device-data`); leave out `-v` to keep them.

## Network modes

How a device container meets the LAN decides how clients find its printers and scanners, and which addresses pagewire shows. The device container advertises its services by mDNS when `PAGEWIRE_MDNS` is on, and Status shows each printer's and scanner's manual address with the advertise address.

| Mode | Where | mDNS | Advertise address (what LAN clients use) | Reach address (what the panel uses) |
|---|---|---|---|---|
| Host network | `compose.host.yaml`; the Kubernetes DaemonSet | On, on the host's interfaces | The source address of the host's default route, or the first IPv4 address of `PAGEWIRE_INTERFACE` | The address the device's reports arrive from |
| macvlan | `compose.macvlan.yaml` | On, on `lan0` | The container's own LAN address on `lan0` | Its address on the bridge network `pagewire` |
| Published ports | `compose.ports.yaml` | Off | `PAGEWIRE_ADVERTISE_ADDRESS`, the host's LAN address | Its address on the bridge network `pagewire` |
| LoadBalancer | `deploy/examples/device-loadbalancer.yaml` | Off | `PAGEWIRE_ADVERTISE_ADDRESS`, the LoadBalancer's IP | The pod's IP |
| Multus | `deploy/examples/device-multus.yaml` | On, on `net1` | The pod's address on `net1` | The pod's IP |

- `PAGEWIRE_ADVERTISE_ADDRESS` and `PAGEWIRE_REACH_ADDRESS` override the automatic choice in any mode.
- With mDNS off, clients add the printers and scanners by the addresses on the Status page.
- The host cannot reach a macvlan address of its own, which is why the macvlan layout also joins the bridge network. Other machines on the LAN can.

## Device container settings

The device container reads these environment variables. Each one is also a flag of `pagewire agent run`: `PAGEWIRE_IPP_PORT` is `--ipp-port`, and so on.

| Variable | Default | What it sets |
|---|---|---|
| `PAGEWIRE_PANEL_URL` | required | The panel's agent endpoint, such as `http://panel:8081` |
| `PAGEWIRE_AGENT_TOKEN` or `PAGEWIRE_AGENT_TOKEN_FILE` | exactly one is required | The shared agent token, at least 32 characters. The file is re-read for every report |
| `PAGEWIRE_DEVICE_NAME` | the host name | The name of this device container in the UI; unique per installation |
| `PAGEWIRE_INTERFACE` | none | The interface mDNS and the automatic advertise address use |
| `PAGEWIRE_ADVERTISE_ADDRESS` | automatic | The IP address LAN clients reach the printers and scanners at |
| `PAGEWIRE_REACH_ADDRESS` | the reports' source address | The IP address the panel connects to |
| `PAGEWIRE_USB_RESTART` | `on` | `on` restarts the container once for a USB device it needs that is missing from it (Kubernetes hotplug); `off` only reports it. A device present but not openable is reported at once |
| `PAGEWIRE_MDNS` | `on` | `off` stops Avahi from advertising on the LAN |
| `PAGEWIRE_IPP_PORT` | `8001` | The first of five consecutive printer-application ports |
| `PAGEWIRE_IPPUSB_PORTS` | `60000-60009` | The ipp-usb port range, 1 to 100 ports |
| `PAGEWIRE_ESCL_PORT` | `8090` | AirSane's eSCL port |
| `PAGEWIRE_DATA_DIR` | `/data` | Driver bundles, vendor files and state |
| `PAGEWIRE_DRIVER_LOCK` | `/usr/share/pagewire/drivers.lock` | The driver lock (see [Drivers and vendor files](#drivers-and-vendor-files-eulas)) |
| `PAGEWIRE_DRIVER_REGISTRY` | the lock's (`ghcr.io/thephaseless`) | A registry mirror for the driver bundles |
| `PAGEWIRE_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |

An invalid value, or port ranges that overlap, stops the container at start with a message naming the variable.

## Restarts wait for idle

A device container restarts a daemon, or itself, only once the work in progress on it has ended:

- A daemon restarts when what it was started with changes: its settings or config files, the USB device nodes of the devices it serves (a device plugged in again gets a new node), or, for a printer application (`printer-app-<family>`), an installed vendor file. A simulated printer restarts when its name or location changes.
- The whole container restarts once for a USB device it needs that is missing from it (`PAGEWIRE_USB_RESTART`, see "Hotplug" in `docs/kubernetes.md`). With Docker or Podman this does not happen: the bind-mounted `/dev/bus/usb` shows new device nodes, and the cgroup rule and udev group allow them. Host udev gives a new node its group a moment after the device appears; the agent watches the nodes it cannot open yet and checks them again as soon as their group or mode changes. If Status keeps showing `usb-access/<device name>`, the udev rule is missing or `PAGEWIRE_USB_GID` names another group (see [USB access with Docker or Podman](#usb-access-with-docker-or-podman)).

While a restart is pending:

- The printer applications concerned accept new jobs from the LAN and hold them; they print after the restart.
- The panel refuses new uploads and scans for the printers and scanners concerned with 503 `device-restarting` ("<name> restarts once the work in progress ends; try again after the restart"). The Print page shows "New jobs wait until the device restarts", or "Restarting soon; printing resumes after the restart", and the Scan page "Restarting soon; scanning resumes after the restart".
- The Status page shows "Restart pending: <reason>. Waiting for <the jobs and scans still running>." and "It restarts at <time> at the latest."

The device container learns that a PAPPL job ended from the printer application's IPP job events. ipp-usb printers, printers that refuse job subscriptions, simulated printers and scanners send no events, so for them it asks every 10 s (IPP Get-Jobs, eSCL ScannerStatus), and only while a restart is pending. After 30 minutes it restarts anyway.

## Reverse proxy

pagewire has no login. Serve the panel's port 8080 only through a reverse proxy that authenticates every request, for example Traefik or Caddy with Authentik forward auth. When the proxy sets `X-Authentik-Username`, print jobs carry that user name. The Compose layouts and the Kubernetes Service publish no UI port of their own.

- `PAGEWIRE_ALLOWED_HOSTS` is the host name your proxy serves; requests with any other `Host` get 421 (`misdirected-request`), which blocks DNS rebinding.
- `PAGEWIRE_PROXY_SECRET` (or a file in `PAGEWIRE_PROXY_SECRET_FILE`) is a secret your proxy adds to every request in the header `X-Pagewire-Proxy-Secret` (`PAGEWIRE_PROXY_SECRET_HEADER` renames it). With it set, an `/api/` request without it gets 401, so requests that bypass the proxy fail.
- Port 8081 is the agent endpoint, not part of the UI. Route it only when device containers on other hosts need it, and preferably over HTTPS.

`docs/kubernetes.md` covers both settings in detail.

## Configuration

One file, by default `/data/pagewire.yaml`. `examples/pagewire.yaml` shows every key with comments, and `schema/config.schema.json` is its JSON Schema (editors with the YAML language server pick it up from the first line). Only `apiVersion` and `name` are required, and inside each printer or scanner only `id` and `name`.

```yaml
apiVersion: pagewire/v2
name: Home
printers:
  - id: office
    name: Office printer
    usb: {vendorId: "03f0", productId: "2754"}
scanners:
  - id: office-scanner
    name: Office scanner
    usb: {vendorId: "03f0", productId: "2754"}
```

- `name`: required, 1 to 63 characters, no control characters, not starting with `-`. The UI title.
- `printers` and `scanners`: one entry per device role. A multifunction device used for both is one printer entry and one scanner entry with the same `usb` selector. Each entry has:
  - `id`: required, 1 to 32 lower-case letters, digits or dashes, not starting or ending with a dash, and unique across printers and scanners. The API and the UI address the device by it.
  - `name`: required, with the same rules as the top-level `name`; printer names are unique, ignoring case. For PAPPL and simulated printers it is the queue and DNS-SD name. ipp-usb and AirSane advertise the device's own names, so for them `name` changes only what the UI shows. The Status page always shows the advertised name as it was actually browsed.
  - `location` (0 to 127 characters) and `enabled` (default `true`; `false` keeps the entry but stops serving it).
  - `mode`: `usb` (default) or `simulated`. At most one scanner may be simulated.
  - `usb`: `vendorId`, `productId` and an optional `serial` that select the device. An entry without it takes the first device with that role that no other entry selects, so at most one usb printer and one usb scanner may leave it out. The wizard and Settings always write it.
  - printers: `driver` and `driverName` (see How it works); scanners: `backend`, `auto`, `ipp-usb` or `airsane`.
  - `defaults`: see below.
- `ignoredDevices`: USB devices, and the roles of each, that the wizard does not offer again ("Don't use"). This does not hide the device from the daemons in the device container, which see every USB device of their host; see "Device plugin" in `docs/kubernetes.md`.
- `print.maxUploadMiB`, `scan.retentionDays` and `licenses` apply to the whole installation.

### Option defaults

Every key under a printer's or scanner's `defaults` is optional. Leave a key out to use the device's own default.

| Printer key | Values |
|---|---|
| `media` | a PWG media name, such as `iso_a4_210x297mm` or `na_letter_8.5x11in` |
| `mediaSource` | a tray the printer reports, such as `auto`, `main`, `tray-1` or `manual` |
| `mediaType` | a media type the printer reports, such as `stationery` or `photographic-glossy` |
| `sides` | `one-sided`, `two-sided-long-edge`, `two-sided-short-edge` |
| `colorMode` | `auto`, `color`, `monochrome` |
| `quality` | `draft`, `normal`, `high` |
| `resolution` | dots per inch, 75 to 2400 |
| `contentOptimize` | `auto`, `graphic`, `photo`, `text`, `text-and-graphic` |
| `orientation` | `portrait`, `landscape`, `reverse-landscape`, `reverse-portrait` |
| `numberUp` | pages per sheet, 1 to 16 |
| `printScaling` | `auto`, `auto-fit`, `fill`, `fit`, `none` |
| `outputBin` | an output bin the printer reports, such as `face-down` or `tray-1` |
| `finishings` | one finishing the printer reports, such as `none`, `staple` or `punch` |

| Scanner key | Values |
|---|---|
| `source` | `platen`, `adf`, `adf-duplex` |
| `resolution` | 75 to 1200 |
| `colorMode` | `color`, `grayscale`, `blackandwhite` |
| `intent` | `document`, `text-and-graphic`, `photo`, `preview`, `object`, `business-card` |
| `format` | `pdf` (when left out) or `jpeg`, the file pagewire saves |

Where the defaults apply:

- The Print and Scan pages preselect them.
- On a printer with a PAPPL driver, pagewire also sets `media`, `mediaSource`, `mediaType`, `sides`, `colorMode`, `quality`, `resolution`, `contentOptimize`, `orientation` and `outputBin` as the queue's defaults, so they reach jobs from every client on the LAN. PAPPL cannot set `numberUp`, `printScaling` or `finishings`, so those apply only to jobs printed from the web page.
- Every default of an ipp-usb or simulated printer applies only to jobs printed from the web page: those printers have no queue pagewire configures.
- A default the device does not offer is skipped, and the device uses its own default instead. The Status page shows a warning on that device's card, and saving the device in Settings while it is connected removes the key.

The options come from the device: the printer's IPP attributes and the scanner's eSCL capabilities. The Print and Scan pages hide an option the device does not let you change, because it reports one value or none. Settings and the wizard's defaults step show every option, and grey out one the device cannot change with the reason beside it, such as "This printer only prints one-sided." Once pagewire has read a printer's options, a print request with an option the printer does not offer prints without it and answers with a warning. Once it has read a scanner's capabilities, a scan with a source, colour mode, intent or resolution the scanner does not offer is refused with 422 `invalid-settings`.

pagewire offers no page ranges, job priority, hold or banner pages, label-printer darkness and speed, finishing templates, media margins or colour, scanner image adjustments such as brightness and contrast, or scan areas. Page ranges are free text per job, priority and holds are job administration, and the image adjustments are continuous values with no list to pick from; pagewire always scans the whole area.

### Editing the file

Edit the file through Settings in the UI or by hand. The UI changes only the keys you touched and keeps your comments and blank lines, with one exception: an edit to a printer or scanner rewrites the whole `printers` or `scanners` list, so comments inside that list are lost. The UI sends `If-Match` with the file's ETag, so an edit made on disk in the meantime is never overwritten silently. Hand edits are picked up within seconds.

What happens when a value changes:

| Change | Effect |
|---|---|
| A printer's `defaults` and `location` | Reach the PAPPL queue right away. Nothing restarts |
| A scanner's `defaults` and `location` | Apply on the next visit to the Scan page |
| `print.maxUploadMiB` | Applies to the next upload |
| `scan.retentionDays` | Applies right away: expired scans are deleted when the file is applied, then each scan as it expires; `0` keeps scans forever |
| A printer's `name` with a PAPPL driver | The queue is deleted and recreated under the new name, which drops jobs still waiting in it |
| Adding, removing, enabling or disabling a device; `mode`, `usb`, `driver` or `backend`; accepted EULAs; `name` and `location` of a simulated printer | The device container of that device's host starts or stops the daemons concerned, downloading a driver bundle or vendor file first when needed. A daemon whose setup changes restarts once its jobs and scans have ended (see [Restarts wait for idle](#restarts-wait-for-idle)). The container itself keeps running |
| A printer's `driverName` | Within the same driver family, the queue is deleted and recreated with the new driver right away, which drops jobs still waiting in it. When the name belongs to another family, the device container switches printer applications as for `driver` |

The panel itself never restarts for a config change. An invalid file keeps the last valid config running. The UI shows each error with its line and column and offers to restore the last working settings. While the file is invalid, the upload limit and scan retention follow the last valid config. While it is missing, they follow the defaults.

`pagewire validate <file>...` checks files the same way and prints `file:line:col: message`.

### Migrating from pagewire/v1

pagewire still reads a `pagewire/v1` file, the single-device format with `device`, `location`, `print.defaults` and `scan.defaults`. It turns it into one printer (id `printer`) and one scanner (id `scanner`, named `<name> scanner`) with the same device, driver and defaults; `device.scanner: none` gives no scanner and lists the device under `ignoredDevices` as a scanner. `pagewire validate`, the API and the file watcher all accept v1 this way.

The server rewrites a v1 file as v2 on disk once, when it reads it, and keeps the comments outside the replaced keys. A file that uses flow style, anchors or tags on those keys is rewritten without its comments, under a header line that says so. A v1 body sent to `PUT /api/v1/config` is stored as v2.

When the file cannot be rewritten, for example because its directory is read-only, pagewire runs the migrated config anyway and shows a `config-migration` item under reconcile on the Status page: "The config file is pagewire/v1 and could not be rewritten as pagewire/v2: <error>. pagewire runs the migrated config." It tries again only when the file's content changes or the service restarts, not on a timer. Once a rewrite succeeds, the item turns ok with "config file rewritten as pagewire/v2". An install that never had a v1 file has no such item.

### Server flags

`pagewire serve` runs the panel. Each flag has an environment variable:

| Flag | Environment | Default |
|---|---|---|
| `--listen` | `PAGEWIRE_LISTEN` | `:8080` |
| `--internal-listen` | `PAGEWIRE_INTERNAL_LISTEN` | `:8081`, the agent endpoint; ignored with the sim backend, which opens no agent port |
| `--config` | `PAGEWIRE_CONFIG` | `/data/pagewire.yaml` |
| `--data-dir` | `PAGEWIRE_DATA_DIR` | `/data` (scans in `/data/scans`) |
| `--backend` | `PAGEWIRE_BACKEND` | `devices` inside a container or Kubernetes, else `sim` |
| `--sim-device` | `PAGEWIRE_SIM_DEVICE` | `ippusb-mfp`; any fixture in `internal/catalog/fixtures`, such as `office` (several printers and scanners), or `none` |
| `--escl-client` | `PAGEWIRE_ESCL_CLIENT` | `mfp`; `xml` selects the fallback client |
| `--log-level` | `PAGEWIRE_LOG_LEVEL` | `info` |
| `--agent-token-file` | `PAGEWIRE_AGENT_TOKEN_FILE` | empty; read once at start |
| | `PAGEWIRE_AGENT_TOKEN` | empty; set this or `--agent-token-file`, not both |
| `--allowed-hosts` | `PAGEWIRE_ALLOWED_HOSTS` | `localhost,127.0.0.1,[::1]`; `*` turns the check off |
| `--proxy-secret-header` | `PAGEWIRE_PROXY_SECRET_HEADER` | `X-Pagewire-Proxy-Secret` |
| `--proxy-secret-file` | `PAGEWIRE_PROXY_SECRET_FILE` | empty |
| | `PAGEWIRE_PROXY_SECRET` | empty; set this or `--proxy-secret-file`, not both |

An empty environment variable counts as unset, so it falls back to the default.

With the `devices` backend the panel needs the agent token, at least 32 characters. Without it, it answers every device report with 401, and Status shows the reconcile item `agent-token`: "set PAGEWIRE_AGENT_TOKEN or PAGEWIRE_AGENT_TOKEN_FILE (at least 32 characters) on the panel and every device container".

## Drivers and vendor files (EULAs)

Everything pagewire needs for printing and scanning is free software. The device image holds the daemons that every installation needs; the printer applications and their drivers come as one driver bundle per family (`pagewire-driver-ps`, `-hplip`, `-gutenprint`, `-ghostscript`, `-legacy`), which a device container downloads only when the config needs that family:

1. The device image pins each bundle by digest in `/usr/share/pagewire/drivers.lock`, written when CI builds the image, so a device container always runs the bundles built with it.
2. The agent downloads the bundle from the registry, checks each part against its sha256, keeps the parts in `/data/drivers/oci` (an OCI image layout) and unpacks them into a new `/data/drivers/gen-<n>`. Then it switches `/data/drivers/current` to it and starts the printer application. A layer may be at most 512 MiB, and one family may unpack to at most 4 GiB. A download that receives no data for 2 minutes fails and is retried as below.
3. When a download fails, the printer stays degraded and the agent tries again after 30 s, doubling up to 30 minutes. "Detect and add devices" in Settings, or "Detect again" in the setup wizard, retries at once; the status message calls this "Check again".

A device image you build yourself pins no bundle: each download fails with "this build pins no driver image for <family>; use a release image or set PAGEWIRE_DRIVER_LOCK". `PAGEWIRE_DRIVER_LOCK` takes a lock file of the same shape, such as the one `test/integration/README.md` writes for a local registry.

Without access to `ghcr.io`:

- Mirror: copy each bundle by digest into your own registry (`oras cp` or `crane copy` keep the digest) under the same repository names, and set `PAGEWIRE_DRIVER_REGISTRY` to the registry and path that replace `ghcr.io/thephaseless`, for example `registry.example.com/pagewire`. The registry must allow anonymous pulls. pagewire uses plain HTTP only for a registry on `localhost` or a loopback address.
- Offline: read the digests from the lock (`docker run --rm --entrypoint cat ghcr.io/thephaseless/pagewire-device:<tag> /usr/share/pagewire/drivers.lock`), copy each bundle into an OCI layout on a machine with access, for example `oras cp --to-oci-layout ghcr.io/thephaseless/pagewire-driver-hplip@sha256:<digest> ./drivers-oci:hplip`, and copy the contents of `./drivers-oci` into `/data/drivers/oci` of the device container (`docker cp ./drivers-oci/. <container>:/data/drivers/oci/`). The agent finds every part there and downloads nothing.

Expect `/data` to hold about twice the unpacked size of the bundles in use plus their compressed size, because the old and the new generation exist side by side while a bundle is switched. Measured on linux/arm64 for this release: all five bundles come to about 310 MB unpacked and 72 MB compressed, so about 690 MB of `/data`; one hplip printer needs about 250 MB plus HP's plug-in. `docs/kubernetes.md` has the size per bundle.

Some HP devices also need HP's proprietary plug-in, which pagewire never ships. HP's licence text is inside the plug-in archive, so pagewire shows it like HP's own installer does:

1. The agent downloads the plug-in archive from OpenPrinting's mirror into `/data/blobs` of the device container, before you accept anything. It checks HP's detached OpenPGP signature against the key committed in `internal/catalog/keys/` and the sha256 pinned in `internal/catalog/catalog.yaml`. Both must match.
2. It reads HP's licence text from inside the verified archive. The wizard and Settings show that exact text.
3. When you accept, the config records the licence id, its version and the sha256 of the text you saw:

   ```yaml
   licenses:
     acceptedEulas:
       - id: hplip-plugin
         version: "3.24.4"
         textSha256: <sha256 shown in Settings>
   ```

4. The agent checks the archive again and installs the plug-in only if the licence text inside it still has that sha256. It unpacks it into `/data/blobs`, where HPLIP's paths in the device image point, and restarts the HPLIP printer application once its jobs have ended.

If the text in the archive ever changes, pagewire does not install or use the plug-in, and Settings asks you to read and accept the new text. HP's text is never stored in this repository.

Without internet access, the download fails, the licence shows as failed, and the plug-in cannot be accepted. The agent tries again after 5 minutes, doubling up to 6 hours, and the detect buttons above retry at once. Status and Settings show each file's state: installed, missing, failed or not available.

When HPLIP's driver for the printer needs the plug-in (its name contains `requires-proprietary-plugin`), the plug-in is required: the device stays degraded and its printer application does not start until you accept HP's licence and the plug-in is installed. For any other device that HPLIP drives, the plug-in is optional, and an optional file never holds a printer back: if the download fails, the printer application starts without it and Status reports the failure. When you override the driver, the plug-in is required only if the driver you chose needs it. Otherwise it stays optional and is still offered for the scanner and firmware.

## Printing from the web page

The web page sends a file as it is when the printer accepts its format. Otherwise pagewire converts a few image formats:

- PNG becomes JPEG when the printer takes JPEG.
- PNG and JPEG become a one-page PDF when the printer takes PDF. A JPEG is embedded unchanged. A CMYK JPEG cannot be embedded and is refused with 415: save it as an RGB JPEG or a PDF.
- Anything else the printer does not take, such as a Word document or plain text, is refused with 415 (`unsupported-format`). Print it to PDF first.

Limits:

| Limit | Answer |
|---|---|
| An upload larger than `print.maxUploadMiB` (default 50 MiB) | 413 `too-large` |
| A PNG whose decoded pixels would take more than 128 MiB | 413 `image-too-large` |
| A damaged image | 400 `invalid-image` |
| An option value that is not valid, such as a tray name with spaces or more than 99 copies | 422 `invalid-options` |
| A printer id that is unknown or disabled | 404 `printer-not-found` |
| A second PNG conversion while one is running | 429 `too-many-jobs` |
| More than 32 print jobs from the web page still being followed | 429 `too-many-jobs` |

## Scanning

A scanned page may be at most 256 MiB, and stored scans may take 1 GiB in total. When stored scans reach 1 GiB, new scans are refused with 507 (`storage-full`) until you delete old scans or they expire after `scan.retentionDays`. A running scan can be cancelled; it leaves no file. A scan for a scanner id that is unknown or disabled gets 404 (`scanner-not-found`), and settings that are not valid, or that the scanner does not offer, get 422 (`invalid-settings`).

## Security

- The web UI has no login of its own. Serve it only through an authenticating reverse proxy (see [Reverse proxy](#reverse-proxy)). `PAGEWIRE_ALLOWED_HOSTS` blocks DNS rebinding (421 for other host names), and `PAGEWIRE_PROXY_SECRET` makes the API refuse requests that bypassed the proxy (401).
- State-changing API calls are refused across origins (Go's `http.CrossOriginProtection`). Pages are served with a strict Content-Security-Policy, `nosniff`, `no-referrer` and same-origin opener and resource policies. API responses and scan downloads are sent with `Cache-Control: no-store`.
- Each device container dials out to the panel's agent endpoint with the shared token. The panel refuses every report while its token is shorter than 32 characters. Within one host or a cluster network the connection is plain HTTP; between hosts, use HTTPS. The device container opens no port of pagewire's own.
- The panel needs no Kubernetes permissions and no Docker socket; it cannot start or change a container.
- On the LAN each device container serves IPP, eSCL and mDNS, like a network printer would: on the host's address with the host network, on its own address with macvlan or Multus, and only the published ports with published ports or a LoadBalancer. The printer applications' admin pages refuse every client and their IPP admin operations answer only local clients, AirSane serves no web page, and ipp-usb passes only printing and scanning, not the printer's own web console. A web page open in a browser on the LAN can still send print and scan requests to these ports. Treat the LAN as trusted, or restrict these ports on the host.
- The panel runs as uid 65532. The device container runs as uid 65532 with every capability dropped, a read-only root file system and no privilege escalation; it reaches USB devices through a host group (Docker, Podman) or node ownership set by the container runtime (Kubernetes). It is not privileged and mounts no host path except `/dev/bus/usb`, read-only. `SECURITY.md` explains the trade-offs.
- Driver bundles are pulled by digest and checked part by part; vendor files are checked against a pinned sha256 and the vendor's signature.

Report vulnerabilities as described in `SECURITY.md`.

## Images

| Image | Contents |
|---|---|
| `ghcr.io/thephaseless/pagewire` | The panel: the static Go binary with the UI, on distroless |
| `ghcr.io/thephaseless/pagewire-device` | The device container: s6, dbus, Avahi, ipp-usb, AirSane, the SANE backends, PAPPL, CUPS filters and Ghostscript, `ippeveprinter`, and the same Go binary as the agent |
| `ghcr.io/thephaseless/pagewire-driver-ps`, `-hplip`, `-gutenprint`, `-ghostscript`, `-legacy` | Driver bundles, `FROM scratch`: one retrofit printer application and its Ubuntu driver packages, as the files they add to the device image. `-legacy` holds pappl-retrofit's `legacy-printer-app` with free classic CUPS drivers (SpliX, brlaser, Epson ESC/P-R, ptouch, c2esp, SAG-GDI). They are not run as containers |

All images are built for linux/amd64 and linux/arm64, with SBOM and provenance attestations. Tags:

- `main` follows the main branch. Use it until the first release.
- `1.2.3`, `1.2` and `1` come from release tags, and `latest` points at the newest release.
- `sha-<commit>` names the images built from one commit. It is a tag, so pin by digest when you need an exact image.
- `<tag>-sources` holds the corresponding source of the device image and the driver bundles for every published branch and version tag: `main-sources`, `1.2.3-sources`, `1.2-sources`, `1-sources`. The source for `latest` is the newest `<version>-sources`. The device image names its source image in `/usr/share/pagewire/SOURCES` and each bundle in `/usr/share/pagewire/driver-<family>/SOURCES`, and both carry the label `io.github.thephaseless.pagewire.sources`.

Use the panel and the device image from the same release: they speak the same agent protocol. The manifests and Compose layouts use `main` with an always-pull policy until the first release. After it, pin both images to `<version>@sha256:<digest>`. The driver bundles need no pinning of their own: the device image pins them.

## Connecting devices

Phones, tablets and computers on the same network find the printers and scanners by themselves when mDNS is on. Each device card on the Status page has these steps too, with that device's actual name and addresses.

- Windows: Settings, Bluetooth & devices, Printers & scanners, Add device, then pick the printer. Windows 11 adds the scanner the same way. If it does not appear, choose Add manually, then "Add a printer using an IP address or hostname", set the device type to IPP Device and paste the printer address from Status.
  - Windows protected print mode: with it on, Windows supports only Mopria-certified printers. pagewire is not certified, so Windows may refuse to add it. To use pagewire from that PC, turn the mode off under Settings, Bluetooth & devices, Printers & scanners, Printer preferences, or print from the web page instead. On a managed PC, Group Policy may keep the mode on.
- macOS and iOS: on iPhone and iPad, choose Print from the share menu and pick the printer; there is nothing to install. On a Mac, add it in System Settings, Printers & Scanners. Scan from the same pane or from Image Capture.
- Android: open a document or photo, choose Print, Select a printer, All printers, then pick it. The built-in print service handles it. To scan, use the web page or an app that supports eSCL.
- Linux: most desktops list the printer by themselves. Otherwise run `lpadmin -p pagewire -E -m everywhere -v <printer address>`. Scanning works through sane-airscan, for example in Document Scanner or Skanlite.

The web page shows each job's state live, from sent through printing to completed, for jobs sent from the web page. Jobs sent from other devices appear in the selected printer's list, and it refreshes when that printer's state changes.

### Tailscale and other VPNs

mDNS does not cross a tailnet, so other devices on the VPN do not discover the printers and scanners. Add them with the manual IPP and eSCL addresses from the Status page, using the VPN address of the machine that runs the device container.

## Development

Install the toolchain with [mise](https://mise.jdx.dev) (`mise install`, pins in `mise.toml`), plus the C headers the Go build links against:

```sh
sudo apt-get install -y --no-install-recommends pkg-config libjpeg-turbo8-dev libpng-dev
```

```sh
mise x -- go test -race -count=1 ./...
mise x -- golangci-lint run
(cd ui && bun install --frozen-lockfile && bun run gen && bun run typecheck && bun run lint && bun run test && bun run build)
(cd ui && bunx playwright-core install chromium-headless-shell && bun run e2e)    # browser tests against the real binary
```

Run it locally with the simulated backend and a live UI build:

```sh
(cd ui && bun run dev) &
mise x -- go run ./cmd/pagewire serve --backend=sim --data-dir .cache/data --config .cache/data/pagewire.yaml --ui-dir ui/dist
```

Images: `images/device/Dockerfile` builds the device image and the driver bundles and ends with a `sources` stage, so always name the target.

```sh
docker buildx build --load -t pagewire:dev .
docker buildx build --load -f images/device/Dockerfile --target device -t pagewire-device:dev .
docker buildx build --load -f images/device/Dockerfile --target driver-ps -t pagewire-driver-ps:dev .   # or driver-hplip, driver-gutenprint, driver-ghostscript, driver-legacy
```

A device image built this way pins no driver bundle (see [Drivers and vendor files](#drivers-and-vendor-files-eulas)); `test/integration/README.md` shows how to serve a local bundle from a local registry.

The driver and SANE indexes are generated from these images and committed. After a change to the images, regenerate them as `CONTRIBUTING.md` describes; CI fails while they differ. After editing the `base` stage or a `<family>-full` package line, build with the `--no-cache-filter` list at the top of `images/device/Dockerfile` (`CONTRIBUTING.md`, "Driver bundles and the cached base", says why).

`test/integration/README.md` covers the device container and Compose layout tests, and `test/k8s-hotplug/README.md` the Kubernetes hotplug check. `CONTRIBUTING.md` explains how to send a change, and `AGENTS.md` lists the project's conventions.

## Releasing

- A release is a `v*.*.*` tag on `main`, for example `v1.2.3`. CI then publishes every image as `1.2.3`, `1.2`, `1` and `latest`, plus `sha-<commit>`. Every push to `main` publishes `main` and `sha-<commit>`. CI pushes the driver bundles first and builds the device image with their digests in its driver lock.
- For every pushed branch and tag, CI also publishes `-sources` images of the device image and the driver bundles (`main-sources`, `1.2.3-sources`, `1.2-sources`, `1-sources`). Their package lists come from the amd64 and arm64 images that the same run pushed. The source for `latest` is the newest `<version>-sources`.
- Runs on `renovate/**` branches build and test every image but push neither images nor `-sources` images, also when started by hand.
- The committed driver and SANE indexes must match what the images produce. The `indexes` CI job checks this; a mismatch fails `ci-ok` and blocks merging, but never stops `main` or a tag from publishing images. On Renovate branches the Indexes workflow regenerates them. An Ubuntu package update can cause a mismatch on any branch with no change in the repository; `CONTRIBUTING.md` describes the fix.
- Runs triggered by a push are never cancelled, so a run cannot stop between pushing images and pushing their sources. Only pull request runs cancel older runs. If one image fails to build, the other images still get their `-sources` image, and the run fails (`ci-ok`).
- CI cannot hold `latest` back until the sources job has finished. A failed sources job fails `ci-ok`; fix it and re-run before announcing the release.
- `sha-<commit>` tags are tags, not digests. Pin digests for exact images.
- Before tagging, refresh `THIRD_PARTY_NOTICES.md` from the built images (its last section lists the commands).
- Bumping hplip in `images/device/Dockerfile` (stage `hplip-full`) also means bumping the `hplip-plugin` EULA version, the blob version, the blob URL and the blob's `sha256` in `internal/catalog/catalog.yaml`. Check the new plug-in against its `.asc` signature before pinning its sha256. Build the bump with the `--no-cache-filter` list at the top of that Dockerfile, which starts with `base`: hplip depends on exact versions of `libhpmud0`, `libsane-hpaio` and `libglib2.0-0t64` in `base` (see `CONTRIBUTING.md`, "Driver bundles and the cached base").
- Repository settings: a branch ruleset on `main` that requires the `ci-ok` check, and a tag ruleset that restricts who can create `v*` tags.

## Migrating from the device-container setup

Earlier versions had the panel create the device containers or pods itself, through the Docker Engine API or the Kubernetes API. The config file stays as it is; only the deployment changes.

Docker or Podman:

1. Stop the old stack: `docker compose -f compose.docker.yaml down` (from a checkout of the old version, with the same `-f compose.docker-proxy.yaml` if you used it).
2. Remove the device containers and volumes the old panel created:

   ```sh
   docker ps -aq --filter label=io.github.thephaseless.pagewire.managed-by=pagewire | xargs -r docker rm -fv
   docker volume ls -q --filter label=io.github.thephaseless.pagewire.managed-by=pagewire | xargs -r docker volume rm
   ```

   This also removes `pagewire-blobs`; the HP plug-in downloads again once the device container runs, because its EULA is still accepted in the config.
3. `DOCKER_GID`, the Engine socket mount and `compose.docker-proxy.yaml` are gone; drop them from your scripts.
4. Create the agent token (see [Deploying with Docker or Podman](#deploying-with-docker-or-podman)).
5. To keep the config and stored scans, reuse the old data volume as `panel-data` in an override file:

   ```yaml
   volumes:
     panel-data:
       external: true
       name: pagewire-docker_data
   ```

6. Start the new layout once the old device containers are gone, so their ports (5353, 8001-8005, 8090, 8631, 60000-60009) are free.

Kubernetes: see "Migrating from the device-pod setup" in `docs/kubernetes.md`.

`PAGEWIRE_USB_RESOURCE`, `PAGEWIRE_K8S_NAMESPACE`, `PAGEWIRE_K8S_OWNER`, `PAGEWIRE_IMAGE_OVERRIDES`, `PAGEWIRE_HOST_IP`, `--agent-url`, `--blob-pvc`, `--image-registry`, `--image-tag`, `--docker-host` and `--docker-container` no longer exist. The panel refuses to start with one of those flags and ignores the variables; remove them.

## Licence

pagewire is licensed under the Apache License 2.0 (`LICENSE`, `NOTICE`). The images also contain third-party software under its own licences, listed in `THIRD_PARTY_NOTICES.md`, including how to get the corresponding source.
