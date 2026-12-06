# Running pagewire on Kubernetes

This guide covers what a cluster needs before `deploy/base` and `deploy/device` work, and the values in them that you have to change. Names in angle brackets, such as `<node>`, are placeholders.

pagewire runs as two static workloads that you apply yourself. pagewire never creates, changes or deletes a workload object, and it uses no Kubernetes API:

- `deploy/base`: the namespace `printing`, the panel Deployment `pagewire` (UI, API and the agent endpoint), a ClusterIP Service, the data PVC and a NetworkPolicy.
- `deploy/device`: the DaemonSet `pagewire-device`, one device container on each node labelled `pagewire.thephaseless.github.io/usb=true`. It holds dbus, Avahi, the agent and, as the config asks for them, ipp-usb, one printer application per driver family, AirSane and simulated printers, all supervised by s6.

## Order of setup

1. Pass the USB devices through to the node (below) and label each node that has them:

   ```sh
   kubectl label node <node> pagewire.thephaseless.github.io/usb=true
   ```

2. Deploy generic-device-plugin with the directory form, and set `device_ownership_from_security_context` in the container runtime of each USB node (both below).
3. Create the agent token, at least 32 characters, before either workload starts:

   ```sh
   kubectl create namespace printing
   kubectl -n printing create secret generic pagewire-agent-token --from-literal=token=$(openssl rand -hex 32)
   ```

4. Change the values marked `CHANGE ME` (see the sections below), then apply the panel and the device DaemonSet:

   ```sh
   kustomize build deploy/base | kubectl apply -f -
   kustomize build deploy/device | kubectl apply -f -
   kubectl apply -f deploy/examples/admission-policy.yaml
   ```

5. Open the UI through your ingress. With no config file the wizard starts, shows what each device container found on USB, and writes the file.

## USB passthrough to the node

Each printer and scanner has to be visible to the node it is plugged into. On bare metal, plug it in. On a virtual machine, pass the USB device through to the VM in your hypervisor, preferably by vendor and product ID so it survives a port change. Then check that the node sees it, for example in `/sys/bus/usb/devices/*/idVendor` or with `lsusb` on the node.

## Device plugin

The device DaemonSet mounts no host path. It asks for `/dev/bus/usb` as the extended resource `devic.es/usb`, which [generic-device-plugin](https://github.com/squat/generic-device-plugin) provides. `deploy/examples/generic-device-plugin.yaml` is a DaemonSet you can start from. It uses the directory form:

```text
--device={"name":"usb","groups":[{"paths":[{"path":"/dev/bus/usb"}],"count":1}]}
```

The container runtime expands a directory path into the device nodes under it when it creates the container, and grants the container's device cgroup exactly those nodes. A printer plugged in after that has a node the running container does not have. The vendor and product form (`usb` entries) does not help there: it also hands out only the nodes that existed when the container was created.

Every device on the node reaches the device container, including one you told pagewire not to use. "Don't use" in the wizard or Settings only stops pagewire configuring the device; ipp-usb blacklists every device that no config entry binds to it, but AirSane exports every scanner whose SANE backend is loaded. Leave a device you do not want served unplugged, or off the VM.

### USB node ownership

The device container runs as uid and gid 65532, with no capabilities (see `SECURITY.md`). The device plugin's nodes keep their owner from the host (root, mode 0664), so uid 65532 cannot open them, unless the node's container runtime creates them owned by the pod's `runAsUser` and `runAsGroup`. Turn that on in the runtime of every node with USB devices, then restart the runtime there.

containerd 2.x (`version = 3` in `/etc/containerd/config.toml`):

```toml
[plugins.'io.containerd.cri.v1.runtime']
  device_ownership_from_security_context = true
```

containerd 1.x (`version = 2`):

```toml
[plugins."io.containerd.grpc.v1.cri"]
  device_ownership_from_security_context = true
```

CRI-O (`/etc/crio/crio.conf`, or a file in `/etc/crio/crio.conf.d/`):

```toml
[crio.runtime]
device_ownership_from_security_context = true
```

The setting applies to every non-root pod on that node that gets devices, not only to pagewire. Without it, the Status page shows `usb-access/<device name>` for each device at once, with no restart. Check it from the cluster:

```sh
kubectl -n printing exec ds/pagewire-device -- sh -c 'ls -ln /dev/bus/usb/*/*'   # owner and group: 65532 65532
```

### Hotplug: the container restarts itself

When a USB device the agent needs is missing from its container (one bound in the config, or a new printer, IPP-over-USB device or scanner the SANE index knows, plugged in after the container started), it ends its own container (s6's `q`, exit 0). The kubelet starts it again in the same pod, and the runtime expands `/dev/bus/usb` again, now with the new node. This happens at most once per device at each USB address; the record is in `/data/state/usb-restarts.json`, and an entry older than 24 hours, or whose node opens again, is dropped. Every new device found in one pass shares one restart. A device still unopenable after its restart shows on the Status page under the reconcile item `usb-access/<device name>`, and pagewire does not restart for it again. A device that is present but cannot be opened (no `device_ownership_from_security_context`, see "USB node ownership") causes no restart and shows under `usb-access/<device name>` at once. A plain still-image device with no SANE backend causes no restart unless the config binds it, because cameras look the same.

`test/k8s-hotplug/spike.sh` checks this on a throwaway kind cluster. The recorded run (`test/k8s-hotplug/README.md`, Kubernetes 1.37.0, containerd 2.3.4, generic-device-plugin 0.2.0) passed: a node created after the container started was missing in it, and present and allowed by the device cgroup after a self-restart.

The restart waits for idle first, as every restart the device container starts on its own does (README, "Restarts wait for idle"): it starts once the print jobs and scans running on that node have ended, or after 30 minutes at most. Until then the PAPPL queues accept and hold new jobs, the panel refuses new uploads and scans for that node's printers and scanners (503 `device-restarting`), and the Status page shows "Restart pending: <reason>. Waiting for <the jobs and scans still running>." The restart itself stops every printer and scanner on that node until the container is up again. The `/run` and `/tmp` emptyDirs belong to the pod and survive a container restart, so the PAPPL state in `/run/state` and the spool files in `/tmp/state` keep the held jobs, and the printer applications release them after the restart.

A pod deletion or a node drain is not a self-restart: it is not drained, and it loses jobs still waiting in the queues, as `terminationGracePeriodSeconds: 15` in `deploy/device/daemonset.yaml` says.

To turn the self-restart off, set `PAGEWIRE_USB_RESTART=off` on the device container (commented out in the DaemonSet). It then only reports a needed USB device missing from the container; delete the pod after plugging in a device.

## Namespace, Pod Security and admission policy

`deploy/base/namespace.yaml` creates the namespace `printing` with the `privileged` Pod Security level. Only the device DaemonSet needs it, for `hostNetwork: true`, which puts mDNS and the IPP and eSCL ports on the node's LAN address. It mounts no host path and runs no privileged container: it runs as uid 65532 with every capability dropped, no privilege escalation, a read-only root file system and the `RuntimeDefault` seccomp profile. With the Multus or LoadBalancer variant (below) no pod uses the host network, and the namespace can use the `baseline` level.

The `privileged` level allows much more than `hostNetwork`. `deploy/examples/admission-policy.yaml` takes the rest back: a ValidatingAdmissionPolicy, bound to the namespace `printing`, that allows `hostNetwork` only for pods labelled `app.kubernetes.io/name: pagewire-device` and refuses privileged containers, `hostPath` volumes, `hostPID`, `hostIPC`, added capabilities, `allowPrivilegeEscalation: true`, containers that do not drop `ALL` capabilities or lack `readOnlyRootFilesystem`, and `Unconfined` seccomp or AppArmor profiles on the pod or a container. It covers containers, init containers and ephemeral containers, so `kubectl debug` into the namespace needs a `--custom` profile that sets `readOnlyRootFilesystem: true` and drops `ALL` capabilities. It is cluster-scoped, so it is not part of `deploy/base`. Apply it yourself (Kubernetes 1.30 or newer). If you rename the namespace, change the binding's `namespaceSelector` too.

## The agent token

The panel and every device container share one token, the key `token` of the Secret `pagewire-agent-token`, which you create (see "Order of setup"). Both mount it as a file (`PAGEWIRE_AGENT_TOKEN_FILE`). The device container re-reads the file for every report; the panel reads it once at start, so after rotating the Secret, restart the panel (`kubectl -n printing rollout restart deploy/pagewire`) once the kubelet has updated the mounted file. With a token shorter than 32 characters the panel answers every report with 401 and shows the `agent-token` item under reconcile.

The device container reaches the panel at `http://pagewire.printing.svc:8081` (`PAGEWIRE_PANEL_URL`). The connection is plain HTTP inside the cluster, so anyone who can capture traffic between the node and the panel pod can read the token and send false reports. Use a CNI with transparent encryption if your cluster network is shared with machines you do not trust.

## Volumes and `/data`

The panel's `pagewire-data` claim (`deploy/base/pvc.yaml`, 2Gi, ReadWriteOnce) holds the config file and stored scans. Use a volume that delivers inotify events. Network RWX file systems do not; on a network or FUSE volume pagewire notices it and re-reads the config file every 30 s instead.

The device container has three emptyDirs:

- `/run` (memory, 64Mi): the s6 service directories, the daemons' config and the PAPPL state.
- `/tmp` (disk): the print spools.
- `/data` (disk, no `sizeLimit`): the driver bundles (`/data/drivers`: the downloaded layers in `oci/` and the unpacked files in `gen-<n>/`), vendor files such as HP's plug-in (`/data/blobs`) and the USB restart record (`/data/state`).

An emptyDir is lost with the pod, but nothing in it needs to survive: after a pod is recreated the device container downloads its driver bundles again (from the registry, by the pinned digest) and downloads and installs the vendor files again, as the config's accepted licences allow. That costs a download, not a setting. A container restart inside the pod keeps all three.

Expect `/data` to hold about 2 × (the sum of the unpacked bundles in use) + (the sum of their compressed layers), plus the vendor files: while a bundle is switched, the old and the new generation exist side by side for a moment. Measured on linux/arm64 for this release:

| Bundle | Unpacked | Compressed |
|---|---|---|
| `pagewire-driver-ps` | 59 MB | 13 MB |
| `pagewire-driver-hplip` | 111 MB | 28 MB |
| `pagewire-driver-gutenprint` | 15 MB | 2.4 MB |
| `pagewire-driver-ghostscript` | 65 MB | 14 MB |
| `pagewire-driver-legacy` | 60 MB | 13 MB |

All five come to about 690 MB; one hplip printer to about 250 MB. The DaemonSet sets no `sizeLimit` on purpose: when an emptyDir exceeds it, the kubelet evicts the whole pod, which stops every printer on the node, where a full disk only fails one download. To cap it anyway, set `sizeLimit` with that margin, for example `1Gi` when you use all five families.

## Ingress, forward auth and allowed hosts

pagewire has no login. Route only port 8080 (the Service's `http` port) through an ingress that authenticates every request, for example Traefik with Authentik forward auth. When the proxy sets `X-Authentik-Username`, print jobs carry that user name. Never route port 8081.

- `PAGEWIRE_ALLOWED_HOSTS` (flag `--allowed-hosts`) is a comma-separated list of host names the UI and API answer to. `deploy/base/deployment.yaml` sets `pagewire.example.com`, marked `CHANGE ME`: set your ingress host name. A request with any other `Host` header gets 421 with problem type `misdirected-request`, which stops DNS-rebinding pages from reaching the API. The port is ignored and case does not matter. `/healthz` and `/readyz` are exempt. Unset, pagewire answers only `localhost`, `127.0.0.1` and `[::1]`. `*` turns the check off.
- `PAGEWIRE_PROXY_SECRET` is a shared secret that your proxy adds to every request, in the header `X-Pagewire-Proxy-Secret` (change it with `PAGEWIRE_PROXY_SECRET_HEADER` or `--proxy-secret-header`). When it is set, an `/api/` request without the right header gets 401 with problem type `unauthorized`, so the API refuses requests that bypassed the proxy. The UI files, `/healthz`, `/readyz` and port 8081 are exempt. `deploy/base/deployment.yaml` has a commented example that takes it from a Secret through `secretKeyRef`; you can also mount it as a file and set `--proxy-secret-file` (`PAGEWIRE_PROXY_SECRET_FILE`). There is no flag that takes the secret itself. Setting both the variable and the file, or giving an empty file, stops pagewire at startup.

## NetworkPolicy

`deploy/base/networkpolicy.yaml` allows two kinds of traffic to the panel:

- Port 8080 only from the ingress controller's namespace. `kubernetes.io/metadata.name: ingress-controller` is marked `CHANGE ME`: set the namespace your ingress controller runs in.
- Port 8081 from anywhere. The device DaemonSet uses the host network, so its reports come from node addresses, not from pod IPs a `podSelector` could match; depending on the CNI that is the node's LAN address or its address inside the pod network. The token is the guard. To narrow the rule, add an `ipBlock` with the CIDR your nodes report from, or one `/32` per labelled node; the file shows the shape.

## Network modes

The DaemonSet uses the node's network by default. Two variants in `deploy/examples` avoid the host network:

- `device-multus.yaml`: a patch for the DaemonSet that turns `hostNetwork` off, attaches the pod to a Multus network `pagewire-lan` (a NetworkAttachmentDefinition you create; the file has a commented example) and sets `PAGEWIRE_INTERFACE=net1`, so mDNS and the advertise address use that interface. Clients on the LAN see the pod's own LAN address and find it through mDNS.
- `device-loadbalancer.yaml`: a Service of type LoadBalancer with `externalTrafficPolicy: Local` for ports 8001-8005, 8090 and 60000-60009, plus a DaemonSet patch with `hostNetwork: false`, `PAGEWIRE_MDNS=off` and `PAGEWIRE_ADVERTISE_ADDRESS` set to the LoadBalancer's IP address. It needs a LoadBalancer implementation that hands out LAN addresses (MetalLB is one). mDNS does not cross the load balancer, so clients add the printers and scanners by the addresses on the Status page. One Service fits one USB node.

In both, the panel reaches the device container at its pod address, which it takes from the report connection. The README's "Network modes" table compares all layouts.

## LAN-only IPP and eSCL

The device container serves IPP, eSCL and mDNS on the node's LAN address, the way a network printer does. Keep these ports on the LAN: do not forward them to the internet. mDNS does not cross routers or VPNs, so clients on another subnet need the manual addresses from the Status page. `SECURITY.md` explains what these daemons expose.

## Image tags

Until the first release, `deploy/base` and `deploy/device` both use the tag `main` (in the manifests and in each `kustomization.yaml`), with `imagePullPolicy: Always`, so the panel and the device containers pull each new `main` and speak the same agent protocol. Renovate pins the digest after `main` publishes. After the first release, set `newTag: <version>@sha256:<digest>` in both `kustomization.yaml` files, the panel and the device image from the same release, and drop `imagePullPolicy: Always`.

GHCR packages may be private after CI first pushes them. Make each `pagewire*` package public in its package settings, or give the cluster a pull secret. The driver bundles (`pagewire-driver-*`) are pulled by the device container itself, anonymously; for a registry mirror or an offline cluster, see "Drivers and vendor files" in the README.

## Memory limit and GOMEMLIMIT

The panel container has a 256Mi memory limit. At start, pagewire reads that limit from the cgroup (`/sys/fs/cgroup/memory.max`, cgroup v2) and sets the Go memory limit to 80% of it, about 205 MiB by default. When pagewire converts a PNG for printing, it decodes up to 128 MiB of pixels at a time. The Go memory limit makes the garbage collector work harder as the heap nears it, and the remaining 20% covers memory the cgroup counts but Go does not, such as kernel buffers and page tables. To change it, change only `resources.limits.memory`. Setting `GOMEMLIMIT` on the container overrides the 80% rule, and on a node that still uses cgroup v1 pagewire sets no limit unless you set `GOMEMLIMIT`.

The device container's limit is 1536Mi, for all daemons together.

## Migrating from the device-pod setup

Earlier versions let the panel create the device pods through the Kubernetes API. To move to the static DaemonSet:

1. Apply the new `deploy/base`. It updates the Deployment `pagewire` in place and keeps the `pagewire-data` claim.
2. Delete what the old panel created: `kubectl -n printing delete deploy,configmap -l app.kubernetes.io/managed-by=pagewire`.
3. Delete `secret/pagewire-agent-token`: its ownerReference points at the Deployment you keep, so it would stay with the old value. Create the new one as in "Order of setup".
4. Delete the old permissions: `kubectl -n printing delete role/pagewire rolebinding/pagewire serviceaccount/pagewire` and `kubectl delete clusterrole/pagewire-nodes clusterrolebinding/pagewire-nodes`.
5. Switch generic-device-plugin to the directory form of `deploy/examples/generic-device-plugin.yaml`.
6. Label the USB nodes, then apply `deploy/device` and the admission policy.
7. Once the HP plug-in, if you use it, has downloaded again into the device container, delete `pvc/pagewire-blobs`.

`PAGEWIRE_USB_RESOURCE`, `PAGEWIRE_K8S_NAMESPACE`, `PAGEWIRE_K8S_OWNER`, `--agent-url`, `--blob-pvc` and `PAGEWIRE_IMAGE_OVERRIDES` are gone; remove them from your panel Deployment.
