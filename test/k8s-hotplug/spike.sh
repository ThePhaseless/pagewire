#!/usr/bin/env bash
# Kubernetes hotplug spike (plan step J.1). Proves that a container restart
# picks up a USB device node created after the pod started, when the device
# plugin hands out the directory form (/dev/pwfake). Local only: it creates and
# deletes a throwaway kind cluster with its own kubeconfig. See README.md.
set -euo pipefail

command -v kubectl >/dev/null || { echo "spike: kubectl not found; install one within one minor version of the kind node image" >&2; exit 1; }

KIND_VERSION=v0.33.0
CLUSTER=pagewire-hotplug
NODE="$CLUSTER-control-plane"
PLUGIN_IMAGE=ghcr.io/squat/generic-device-plugin:0.2.0@sha256:66c8d5c270eb2b721f1064c549b9b7898152a6d2f0163380a5d37dc7636c20ff
BUSYBOX_IMAGE=docker.io/library/busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec
EPERM="Operation not permitted"

kind() { go run "sigs.k8s.io/kind@$KIND_VERSION" "$@"; }

work=$(mktemp -d)
# Own kubeconfig: kind would otherwise write ~/.kube/config and switch its context.
export KUBECONFIG="$work/kubeconfig"
cleanup() {
	if [[ ${created:-} == 1 ]]; then kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" || true; fi
	rm -rf "$work"
}
trap cleanup EXIT

echo "== versions"
kubectl version --client
echo "kind: $(kind version)"
echo "plugin: $PLUGIN_IMAGE"
echo "busybox: $BUSYBOX_IMAGE"

if kind get clusters | grep -qx "$CLUSTER"; then
	echo "spike: kind cluster $CLUSTER already exists; delete it first" >&2
	exit 1
fi
kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG"
created=1
[[ $(kubectl config current-context) == "kind-$CLUSTER" ]]
kubectl wait --for=condition=Ready node --all --timeout=180s
kubectl get node -o jsonpath='node: {.items[0].status.nodeInfo.kubeletVersion} {.items[0].status.nodeInfo.containerRuntimeVersion} {.items[0].status.nodeInfo.osImage}{"\n"}'
docker inspect -f 'node image: {{.Config.Image}}' "$NODE"

echo "== fake USB node 001 on the node"
docker exec "$NODE" sh -c 'mkdir -p /dev/pwfake/001 && mknod /dev/pwfake/001/001 c 189 250'

kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: generic-device-plugin
  namespace: kube-system
spec:
  selector:
    matchLabels: {app: generic-device-plugin}
  template:
    metadata:
      labels: {app: generic-device-plugin}
    spec:
      tolerations: [{operator: Exists}]
      containers:
        - name: generic-device-plugin
          image: $PLUGIN_IMAGE
          args: ['--device={"name":"pwfake","groups":[{"paths":[{"path":"/dev/pwfake"}],"count":1}]}']
          securityContext: {privileged: true}
          volumeMounts:
            - {name: device-plugin, mountPath: /var/lib/kubelet/device-plugins}
            - {name: dev, mountPath: /dev}
      volumes:
        - {name: device-plugin, hostPath: {path: /var/lib/kubelet/device-plugins}}
        - {name: dev, hostPath: {path: /dev}}
EOF
kubectl -n kube-system rollout status ds/generic-device-plugin --timeout=120s
kubectl wait --for=create sa/default --timeout=60s

# The container lists its nodes, tries to open each, then blocks on a FIFO.
# Writing the FIFO ends PID 1 normally (exit 0), like the agent's own `q`.
kubectl apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: hotplug
spec:
  containers:
    - name: probe
      image: $BUSYBOX_IMAGE
      command:
        - sh
        - -c
        - |
          mkfifo /tmp/fifo
          for f in \$(find /dev/pwfake -type c | sort); do
            if (exec 3<>"\$f") 2>/tmp/err; then echo "\$f: opened"; else echo "\$f: \$(sed 's/.*: //' /tmp/err)"; fi
          done
          echo probe-ready
          read _ < /tmp/fifo
          exit 0
      resources:
        limits: {devic.es/pwfake: 1}
EOF
kubectl wait --for=condition=Ready pod/hotplug --timeout=120s
kubectl wait --for=jsonpath='{.status.containerStatuses[0].started}'=true pod/hotplug --timeout=30s
echo "== first container"
first=$(kubectl logs pod/hotplug)
echo "$first"
grep -qx probe-ready <<<"$first"
baseline=$(sed -n 's|^/dev/pwfake/001/001: ||p' <<<"$first")
[[ -n $baseline && $baseline != "$EPERM" ]] || { echo "RESULT: fail (001 not usable in the first container: '$baseline')"; exit 1; }

echo "== hotplug node 002 on the node"
docker exec "$NODE" mknod /dev/pwfake/001/002 c 189 251
running=$(kubectl exec pod/hotplug -- ls /dev/pwfake/001)
echo "running container sees: $running"
if grep -qx 002 <<<"$running"; then echo "RESULT: fail (002 already visible without a restart)"; exit 1; fi

echo "== end the container through its FIFO"
kubectl exec pod/hotplug -- sh -c 'echo > /tmp/fifo' || true
kubectl wait --for=jsonpath='{.status.containerStatuses[0].restartCount}'=1 pod/hotplug --timeout=120s
kubectl get pod hotplug -o jsonpath='last state: {.status.containerStatuses[0].lastState.terminated.reason} exit {.status.containerStatuses[0].lastState.terminated.exitCode}{"\n"}'
kubectl wait --for=condition=Ready pod/hotplug --timeout=120s

echo "== restarted container"
# shellcheck disable=SC2016 # expands inside the pod
after=$(kubectl exec pod/hotplug -- sh -c 'for f in $(find /dev/pwfake -type c | sort); do if (exec 3<>"$f") 2>/tmp/err; then echo "$f: opened"; else echo "$f: $(sed "s/.*: //" /tmp/err)"; fi; done')
echo "$after"
got=$(sed -n 's|^/dev/pwfake/001/002: ||p' <<<"$after")
if [[ $got == "$baseline" ]]; then
	echo "RESULT: pass (002 present after the restart and gives '$got', same as 001)"
else
	echo "RESULT: fail (002 after the restart: '${got:-missing}', expected '$baseline')"
	exit 1
fi
