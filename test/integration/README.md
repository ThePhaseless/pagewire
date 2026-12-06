# Integration test

Build the three images first: `docker buildx build --load -t pagewire:dev .`, `docker buildx build --load -f images/device/Dockerfile --target device -t pagewire-device:dev .` and `docker buildx build --load -f images/device/Dockerfile --target driver-ps -t pagewire-driver-ps:dev .`. `images/device/Dockerfile` ends in a `sources` stage, so always pass `--target`. `compose.test.yaml` runs the device image as `localhost/pagewire-device:dev`, so tag it that way too (`docker tag pagewire-device:dev localhost/pagewire-device:dev`).

Then run from the repo root. The device pulls the ps driver bundle by digest, so push it to a local registry first and pin the digest the registry serves in `test/integration/drivers.lock`:

```sh
docker run -d --name registry -p 127.0.0.1:5000:5000 registry:3
grep -m1 -q 'listening on' <(timeout 60 docker logs -f registry 2>&1)
docker tag pagewire-driver-ps:dev localhost:5000/pagewire-driver-ps:it
docker push localhost:5000/pagewire-driver-ps:it
digest=$(docker buildx imagetools inspect localhost:5000/pagewire-driver-ps:it --format '{{.Manifest.Digest}}')
printf '{"registry":"localhost:5000","drivers":{"ps":{"image":"pagewire-driver-ps","digest":"%s"}}}\n' "$digest" > test/integration/drivers.lock
printf %s "$(openssl rand -hex 16)" > test/integration/token
docker compose -f compose.test.yaml up -d
go test -tags integration -count=1 -run '^TestDevicePod$' ./test/integration/...
docker compose -f compose.test.yaml down -v; docker rm -f registry
```

The device container uses the host network, so stop any avahi-daemon on the host first (`ss -ulpn | grep 5353` must print nothing): two mDNS responders on one host share port 5353 and make browsing unreliable, so the test may miss the advertised services.

## Static layouts

`TestStaticLayout` (build tags `integration,static`) runs a layout of `deploy/compose` with the locally built panel and device images: a simulated printer and scanner through the panel, a panel restart that must leave the device's services running, a device restart, the containers' hardening and a clean device stop. `test/integration/static.sh` starts the layout, runs the test once per phase and restarts the containers in between; the test itself starts no process.

Build the two images under fully qualified names, so Podman does not look them up on docker.io: `docker buildx build --load -t localhost/pagewire:dev .` and `docker buildx build --load -f images/device/Dockerfile --target device -t localhost/pagewire-device:dev .`.

Then run from the repo root, for the `host` or the `ports` layout:

```sh
docker network create proxy
printf %s "$(openssl rand -hex 16)" > test/integration/token
bash test/integration/static.sh host
```

`static.sh` runs `go test -tags integration,static -count=1 -run '^TestStaticLayout$' ./test/integration/...` for each phase, prints the logs when a step fails, and always ends with `docker compose down -v`, so every run starts from an empty config. The host layout puts the device on the host network, so free port 5353 first, as above. CI runs the same script against rootful Podman too, with `DOCKER_HOST=unix:///run/podman/podman.sock`.
