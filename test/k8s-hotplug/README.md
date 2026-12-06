# Kubernetes hotplug spike

`spike.sh` checks the assumption behind hotplug on Kubernetes: when the device container restarts, the kubelet and containerd expand the device plugin's directory path (`/dev/bus/usb` in `deploy/examples/generic-device-plugin.yaml`) again, so a USB node created after the pod started shows up in the new container and the device cgroup allows it. It also checks what the non-root device container (uid and gid 65532) needs: with `device_ownership_from_security_context = true` in containerd, those nodes belong to the pod's `runAsUser` and `runAsGroup`, before and after the restart.

**Result (2026-12-05 as uid 0, 2026-12-06 as uid 65532): pass. U16 ships the default restart mode: the device container ends itself (`q`, exit 0) when a needed USB device is missing from it. `PAGEWIRE_USB_RESTART=off` stays an opt-out and is not set in `deploy/device`.**

## Running it

Run it only on a machine where a throwaway local kind cluster is fine. It needs Docker, the Go toolchain from `mise.toml` (kind is built with `go run`), and a `kubectl` within one minor version of the kind node image. `mise.toml` does not pin kubectl, so that CI jobs don't download it for a script that only runs locally. If the mise `kubectl` shim has no version set, run kubectl through mise for this one invocation:

```sh
mise x kubectl@1.37.2 -- bash test/k8s-hotplug/spike.sh
```

The script writes its own kubeconfig to a temp directory, so `~/.kube/config` and its current context are left alone. It refuses to start if a kind cluster named `pagewire-hotplug` already exists, and an exit trap deletes the cluster it created. The `kindest/node` image (about 1.3 GB) stays in Docker's image store afterwards.

## What it does

1. Creates the kind cluster `pagewire-hotplug` from a kind config on stdin whose `containerdConfigPatches` set `device_ownership_from_security_context = true` in `[plugins."io.containerd.cri.v1.runtime"]` (containerd 2.x), waits for the node to be Ready (`kubectl wait`), and fails unless `containerd config dump` on the node shows the option.
2. Creates the fake USB node `/dev/pwfake/001/001` (char 189:250) on the kind node.
3. Deploys generic-device-plugin 0.2.0, pinned by digest, with the directory form `{"path":"/dev/pwfake"}` as resource `devic.es/pwfake`, and waits for the rollout.
4. Starts a bare busybox pod (`restartPolicy: Always`) that requests `devic.es/pwfake: 1` and runs as `runAsUser: 65532`, `runAsGroup: 65532`, `runAsNonRoot: true`, like the device container. Its script creates the FIFO `/tmp/fifo`, tries to open every node under `/dev/pwfake`, prints the error and the node's owner (`stat -c '%u %g'`), then blocks reading the FIFO. The first container must show `001` owned by `65532 65532`, and its open must fail with neither `Operation not permitted` (EPERM, the cgroup) nor `Permission denied` (EACCES, the runtime did not hand the node to uid 65532).
5. Creates `/dev/pwfake/001/002` (char 189:251) on the node and checks that the running container does not see it.
6. Ends the container by writing to its FIFO (`kubectl exec … sh -c 'echo > /tmp/fifo'`). The script's `read` returns and it exits 0, the same way the device container ends itself with s6's `q`. The kubelet then restarts it.
7. Waits for `restartCount=1`; this wait is the assertion. It then waits for Ready and opens every node in the new container. The spike passes when `002` is listed, owned by `65532 65532`, and its open fails with the same error as `001` in the first container. That error means the cgroup allowed the open and no real device sits behind the number. A cgroup denial would print `Operation not permitted` (EPERM).

Every wait is `kubectl wait` or `kubectl rollout status`, each with its own `--timeout`. The script has no sleeps and no polling loops.

The container is not ended with `kubectl exec … kill 1`. The busybox shell is PID 1 of its PID namespace and installs no SIGTERM handler, and the kernel drops signals sent from inside the namespace to an init without a handler (`SIGNAL_UNKILLABLE`, plan finding E29). The kill would do nothing, and the restart wait would time out even on a cluster where restarts work.

## Recorded run (2026-12-06, uid 65532)

**Result: pass.** Same versions as the uid-0 run below (kind v0.33.0, `kindest/node:v1.37.0`, containerd 2.3.4, the same plugin and busybox digests, kubectl v1.37.2 through `mise x kubectl@1.37.2`, same host). The container was ended through its FIFO; its last state was `Completed`, exit 0.

Output after the cluster came up (exit status 0). The two `level=warning` lines are containerd's stderr from `config dump`: kind's node config is version 2, and containerd migrates it, the patched section included.

```text
node/pagewire-hotplug-control-plane condition met
node: v1.37.0 containerd://2.3.4 Debian GNU/Linux 13 (trixie)
node image: kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
time="2026-12-06T02:50:49Z" level=warning msg="Configuration migrated from version 2, use `containerd config migrate` to avoid migration" t="18.04µs"
time="2026-12-06T02:50:49Z" level=warning msg="Ignoring unknown key in TOML for plugin" error="strict mode: fields in the document are missing in the target struct" key=tolerate_missing_hugepages_controller plugin=io.containerd.cri.v1.runtime
    device_ownership_from_security_context = true
== fake USB node 001 on the node
daemonset.apps/generic-device-plugin created
Waiting for daemon set "generic-device-plugin" rollout to finish: 0 of 1 updated pods are available...
daemon set "generic-device-plugin" successfully rolled out
serviceaccount/default condition met
pod/hotplug created
pod/hotplug condition met
pod/hotplug condition met
== first container
/dev/pwfake/001/001: No such device
/dev/pwfake/001/001 owner: 65532 65532
probe-ready
== hotplug node 002 on the node
running container sees: 001
== end the container through its FIFO
pod/hotplug condition met
last state: Completed exit 0
pod/hotplug condition met
== restarted container
/dev/pwfake/001/001: No such device
/dev/pwfake/001/001 owner: 65532 65532
/dev/pwfake/001/002: No such device
/dev/pwfake/001/002 owner: 65532 65532
RESULT: pass (002 present after the restart, owned by 65532 65532, and gives 'No such device', same as 001)
Deleting cluster "pagewire-hotplug" ...
Deleted nodes: ["pagewire-hotplug-control-plane"]
```

uid 65532 got ENODEV, not EACCES, on both nodes, so the runtime handed the device-plugin nodes to the pod's uid and gid, including the node expanded again at the restart.

## Recorded run (2026-12-05, uid 0)

This run used the earlier script: the probe ran as uid 0, and the kind cluster had no `device_ownership_from_security_context`.


Versions:

| Component | Version |
|---|---|
| kind | v0.33.0 (go1.27.1, linux/arm64) |
| node image | `kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5` (kubelet v1.37.0, Debian 13 trixie) |
| containerd | 2.3.4 |
| generic-device-plugin | `ghcr.io/squat/generic-device-plugin:0.2.0@sha256:66c8d5c270eb2b721f1064c549b9b7898152a6d2f0163380a5d37dc7636c20ff` |
| busybox | `docker.io/library/busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec` |
| kubectl (client) | v1.37.2, through `mise x kubectl@1.37.2` |
| host | Docker 29.10.1, Linux 7.0.0-1017-oracle, arm64 |

How the container was ended: a write to its FIFO. Its last state was `Completed`, exit 0.

Output after the cluster came up (exit status 0):

```text
node/pagewire-hotplug-control-plane condition met
node: v1.37.0 containerd://2.3.4 Debian GNU/Linux 13 (trixie)
node image: kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
== fake USB node 001 on the node
daemonset.apps/generic-device-plugin created
Waiting for daemon set "generic-device-plugin" rollout to finish: 0 of 1 updated pods are available...
daemon set "generic-device-plugin" successfully rolled out
serviceaccount/default condition met
pod/hotplug created
pod/hotplug condition met
pod/hotplug condition met
== first container
/dev/pwfake/001/001: No such device
probe-ready
== hotplug node 002 on the node
running container sees: 001
== end the container through its FIFO
pod/hotplug condition met
last state: Completed exit 0
pod/hotplug condition met
== restarted container
/dev/pwfake/001/001: No such device
/dev/pwfake/001/002: No such device
RESULT: pass (002 present after the restart and gives 'No such device', same as 001)
Deleting cluster "pagewire-hotplug" ...
Deleted nodes: ["pagewire-hotplug-control-plane"]
```

`No such device` is ENODEV, the errno the plan expected. The node opened only after the restart, and the cgroup allowed it, so the plan's source-only finding E8 (containerd re-expands a directory device path on a container restart) holds on this stack.

If a later run fails, or the spike cannot be run where the manifests are tested, set `PAGEWIRE_USB_RESTART=off` in `deploy/device/daemonset.yaml`, so the agent only reports a needed USB device missing from the container, and document "delete the pod after plugging in a device" (plan J.1).
