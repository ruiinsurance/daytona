# Sysbox-hardened Daytona Runner

Issue: [ruiinsurance/daytona#29](https://github.com/ruiinsurance/daytona/issues/29) (umbrella: ruiinsurance/suna-enterprise#642).
Base: `d8795da6e285825a7cd32b01eb7ce4fd39f29c26` (`v0.190.0-issue784-d8795da6-uat`).

This directory adds an **opt-in** Runner variant for hosts with kernel ≥ 5.19 (pilot: `office02`, Rocky Linux 10.3, `6.12.0-264.16.1.el10_3`). Ordinary sandboxes run unprivileged under `sysbox-runc` instead of `Privileged=true` runc. Nested Docker and inner `--privileged` containers keep working, but only inside a user namespace, with procfs/sysfs virtualized by sysbox-fs. That closes the `/proc/sysrq-trigger` host-crash path from #642.

> [!IMPORTANT]
> Default Runners are unchanged. With `CONTAINER_RUNTIME` unset (or `runc`), the HostConfig stays the same as before: `Privileged=true` for CPU sandboxes, no `Runtime` set. The default `runner` image target is also untouched. Every other value of `CONTAINER_RUNTIME` now stops the Runner at startup.

## Topology

```text
office02 kernel 6.12 (XFS /app, cgroup v2)
└── daytona-runner-office02 (trusted, privileged, cgroupns=private)   <- this image
    ├── docker-init (tini, PID 1) -> daytona-sysbox-entrypoint (supervisor)
    ├── sysbox-mgr  (/var/lib/sysbox <- dedicated host dir, /run/sysbox/sysmgr.sock)
    ├── sysbox-fs   (/run/sysbox/sysfs.sock, FUSE /var/lib/sysboxfs)
    ├── dockerd 28.5.2 (same /var/lib/docker, runtimes: runc [default] + sysbox-runc)
    └── daytona-runner (CONTAINER_RUNTIME=sysbox-runc)
        └── sandbox: Runtime=sysbox-runc, Privileged=false, userns 0 -> 165536
            └── nested dockerd / --privileged containers stay inside that userns
```

## Go policy (`apps/runner/pkg/docker/runtime_policy.go`)

| Path | Default (`""`/`runc`) | `sysbox-runc` |
| --- | --- | --- |
| Startup (`NewDockerClient`) | allowlist check only | Fails closed unless all of these hold: dockerd reports `sysbox-runc` at `/usr/bin/sysbox-runc`, overlay2, cgroup v2, kernel ≥ 5.19, `GPU_ENABLED=false`, `MOUNT_KVM_TO_ANDROID_SANDBOX=false`, and both Sysbox gRPC sockets accept connections (bounded retry). The check runs before any Docker mutation. |
| `getContainerHostConfig` | unchanged | `Runtime=sysbox-runc`, `Privileged=false`. The XFS `StorageOpt.size` and resource limits are unchanged. |
| `Create` / `RecoverLocalWorkspace` | unchanged | Android or `GpuQuota>0` → 400. Immediately before `ContainerCreate`, the final HostConfig must use exactly `sysbox-runc` with no privileged mode, no host pid/net/ipc/uts/userns/cgroupns, and no devices or device requests. The Sysbox daemons are probed on every create. There is no fallback. |
| `ContainerDiskResize` | unchanged | Same final guard. A legacy privileged runc container cannot be recreated on a Sysbox Runner; the original name is restored. |
| `Ping` (health reported to daytona-api) | unchanged | Also probes the Sysbox daemons, so a broken Sysbox makes the Runner unhealthy. |

Tests: `go -C apps/runner test -race ./pkg/docker/... ./pkg/runner/...` (`runtime_policy_test.go`).

## Feasibility evidence (Sysbox CE v0.7.2, tag commit `f1c8b73c05ef`)

Live office02 probe (operator, 2026-12-16): Rocky 10.3, `6.12.0-264.16.1.el10_3`, cgroup v2, `user.max_user_namespaces=1028433`, `unshare --user --map-root-user` PASS, `mount --bind -o X-mount.idmap=b:0:165536:65536` on `/app` XFS (`ftype=1,pquota`) PASS (host `911:911` seen as `166447:166447`), `/dev/fuse` present, Docker 28.5.2 overlay2. Host subuid `ruiapp:524288:65536` does not overlap the Sysbox range 165536–231071. Low `kernel.keys.*` / `fs.inotify.max_user_instances` defaults are being raised via `/etc/sysctl.d/99-suna-sysbox.conf` (preflight warns below 20000 / 400000 / 16384). Direct XFS `/var/lib/sysbox` is the default; an ext4 loopback is the documented fallback only if sysbox-mgr's own ID-mapping self-test fails on XFS.

| Question | Answer | Source / enforcement |
| --- | --- | --- |
| Kernel 6.12 on EL10 | Supported path. Kernels ≥ 5.12 need no shiftfs, and ≥ 5.19 get ID-mapped overlayfs, so the rootfs is never chowned. | `docs/distro-compat.md`. Go and the supervisor require ≥ 5.19. |
| `/var/lib/sysbox` on XFS | Allowed in code: only tmpfs, overlayfs and shiftfs are rejected (`sysbox-mgr/utils.go:setupDockerVolMgr`). The `ext4\|btrfs` note in `troubleshoot.md` is not enforced. sysbox-mgr self-tests ID-mapping and overlayfs-on-ID-mapping **on the data root**. | The supervisor refuses to start unless sysbox-mgr logs `ID-mapped mounts supported by kernel: yes` **and** `Overlayfs on ID-mapped mounts supported by kernel: yes`. CI exercises an XFS `pquota` loopback. |
| `/var/lib/sysbox` persistence | **Not persistent.** sysbox-mgr runs `os.RemoveAll(data-root)` on every start (`cleanupWorkDirs`). Inner-Docker data is synced back into the sandbox rootfs only on an orderly stop. | Use a dedicated, otherwise empty bind. The supervisor and preflight refuse any overlap with the Docker root or volume root, and any directory containing Docker or Daytona data. Shutdown order is runner → dockerd → sysbox-fs → sysbox-mgr, with `stop_grace_period: 5m`. |
| `StorageOpt.size` on XFS `pquota` | dockerd's overlay2 driver applies the project quota to the upper dir before the OCI runtime runs. | The startup probe creates the Sysbox canary with `--storage-opt size=64M` and requires a 96M write to fail. CI checks a 2G quota on an XFS loopback. |
| Workspace ownership (`911:911`) | Sysbox ID-maps bind mounts. Host 911 appears as 911 inside, sandbox writes land as 911 on the host, and sandbox root lands as 0, never 165536+. sysbox-runc decides this **per bind source** (`needUidShiftOnBindSrc`): it maps only when the source root's owner lies outside 165536–231071 and the source filesystem supports ID-mapped mounts (`IDMapMountSupportedOnPath`). Otherwise it silently skips mapping. | sysbox-mgr runs with `--fsuid-map-fail-on-error`. Because the skip is silent, the startup probe on `LOCAL_VOLUME_ROOT` is the fail-closed control: it checks ownership in both directions. Preflight and verify scan for IDs ≥ 165536. CI does a `tar --numeric-owner` / `--same-owner` round trip. |
| glibc / FUSE packaging | The release binaries are static (`netgo,osusergo`). sysbox-fs needs `fusermount3`. sysbox-mgr shells out to `rsync`, `modprobe` and `iptables`. The Ubuntu userland is the upstream-supported one. | Final stage is `ubuntu:24.04@sha256:71ce974f…`. |
| Package `postinst` | Rewrites `daemon.json` `bip` to `172.20.0.1/16`, which collides with `runner-bridge`, and expects systemd. | Not run. The three binaries are extracted with `dpkg-deb -x`. |

Artifact pins: `sysbox-ce_0.7.2.linux_amd64.deb` `50cde0e1124c2f028792ca66ab6b3949730ec38768dca1ef93d669802275ddd9`. Binaries inside:
- `sysbox-runc` `fc974e035e8b6f9543cf0f391ebc5dd3a56ae2f05e0fa8ff78b9b23f6f75c681`
- `sysbox-mgr` `0418e6fc58262ef0249b0c66f49d61d153fcb6fc812d465555afe3bb41439d9b`
- `sysbox-fs` `4878cffe08ec480e0970bc055586a61f5abed97c5c2bed398fb4d8647500a442`

v0.7.2 is required, not v0.6.7: it fixes `:ro` bind mounts being remounted read-write from inside a container (GHSA-2m3j-rq9r-wgjr, GHSA-73r3-r76m-fg8q, GHSA-j5mr-7rj2-7p5x). Daytona mounts the daemon binary read-only into every sandbox. The license is Apache-2.0 (`/usr/share/doc/sysbox-ce/copyright` in the image).

## Image (`apps/runner/Dockerfile`, targets `runner-sysbox-base` / `runner-sysbox`)

- `build-sysbox`: rebuilds the Runner from this commit with `CGO_ENABLED=0`, reusing the embedded daemon and computer-use plugin from the `build` stage.
- `docker-dind`: copies Docker 28.5.2, containerd, runc, docker-init and `hack/dind` byte-for-byte from `docker:28.5.2-dind-alpine3.22@sha256:2a232a42…`, the production Runner base.
- `sysbox-artifacts`: downloads the pinned `.deb`, verifies its SHA-256 and extracts the binaries.
- `runner-sysbox-base`: Ubuntu 24.04 plus `fuse3`, `s3fs`, `util-linux`, `rsync`, `iptables` and `jq`. It also contains `/usr/local/bin/mount-s3`, taken from the suna-enterprise source and verified against `MOUNT_S3_SHA256`. ENTRYPOINT is `docker-init -- daytona-sysbox-entrypoint`, with a Sysbox-aware HEALTHCHECK. Package versions are recorded in `/usr/share/daytona-sysbox/packages.txt` and binary hashes in `binaries.sha256`.

Build (linux/amd64, from the repo root, with `dist/libs/computer-use-amd64` prebuilt exactly as for the standard Runner):

```bash
SUNA=/path/to/suna-enterprise            # reviewed commit
docker buildx build --platform linux/amd64 --target runner-sysbox \
  -f apps/runner/Dockerfile \
  --build-context suna-runner="$SUNA/infra/daytona/runner" \
  --build-arg MOUNT_S3_SHA256="$(sha256sum "$SUNA/infra/daytona/runner/mount-s3" | cut -d' ' -f1)" \
  --build-arg VERSION=v0.190.0-issue29-sysbox-$(git rev-parse --short=8 HEAD) \
  --build-arg DAYTONA_SOURCE_COMMIT="$(git rev-parse HEAD)" \
  -t <registry>/daytona-runner-sysbox:<tag> --push .
# Deploy only by RepoDigest: <registry>/daytona-runner-sysbox@sha256:...
```

`APT_SNAPSHOT` (default `20261215T000000Z`) pins `snapshot.ubuntu.com`. Pass `--build-arg APT_SNAPSHOT=` to use the default mirrors; the resulting `packages.txt` is the record. `SYSBOX_DEB_BASE_URL` can point at an internal mirror, and the checksum is still enforced.

> [!WARNING]
> The suna-enterprise wrapper `infra/daytona/runner/Dockerfile` runs `apk add`, so it cannot be layered on this glibc image. The image already ships `fuse3`/`s3fs`/`util-linux`, the checksum-verified `mount-s3` and a `fusermount` → `fusermount3` link. Use the `runner-sysbox` image directly, or add a Debian-flavoured wrapper there.

## Supervisor (`entrypoint.sh`)

1. **Preflight.** Checks `CONTAINER_RUNTIME=sysbox-runc`, kernel ≥ 5.19, cgroup v2 with visible controllers, user namespaces, `/dev/fuse`, `fusermount3` and the Sysbox binaries. `/var/lib/sysbox` must be a dedicated mount, not on overlay/tmpfs, and must not overlap or look like the Docker or volume roots. All of this happens before anything can be wiped.
2. **`dind true`.** Delegates cgroup v2 controllers, then starts **sysbox-mgr** (`--fsuid-map-fail-on-error`) and waits for a live gRPC answer on `sysmgr.sock`. It then asserts the ID-mapping capability log lines and starts **sysbox-fs**.
3. **dockerd config.** Copies the mounted `/etc/docker/daemon.json` to `/run/daytona-sysbox/daemon.json` and adds only `runtimes.sysbox-runc`. Every other key, including `insecure-registries` and `dns`, must be byte-for-byte identical. It refuses `userns-remap`, `default-runtime=sysbox-runc` and a conflicting `sysbox-runc` definition. The mounted file itself is never written.
4. **`dind dockerd`.** Starts dockerd with that config and requires `sysbox-runc` at `/usr/bin/sysbox-runc` with `runc` still the default.
5. **Disposable probe.** Runs an offline busybox image with `--runtime sysbox-runc` and checks:
   - the inspected HostConfig is `sysbox-runc false`
   - `uid_map` is shifted
   - `/proc/sys` is served by sysbox-fs
   - `sysrq-trigger` cannot be opened for writing, either in `/proc` or in a freshly mounted procfs
   - 911/root ownership on `LOCAL_VOLUME_ROOT` is unshifted
   - the XFS quota is enforced
6. **daytona-runner.** Starts the Runner. If any critical process exits, the supervisor stops the rest in order and exits 1.

## Marking hardened vs standard Runners

None of these markers needs a daytona-api change.

| Layer | Standard Runner (`runc`) | Sysbox-hardened Runner |
| --- | --- | --- |
| Heartbeat / `GET /info` → `daytona.runner."serviceHealth"` | `docker`, `local-volume` | adds `sysbox-mgr`, `sysbox-fs` and `sysbox-runc`, each with `healthy` and an `errorReason` when unhealthy |
| `GET /` and `daytona.runner."appVersion"` | `v0.190.0-issue784-d8795da6-uat` | `v0.190.0-issue29-sysbox-<shortsha>`; the `runner-sysbox` build fails if `VERSION` lacks `sysbox` |
| Image label | none on the unchanged default image; document as `io.suna.runner.hardening=runc` | `io.suna.runner.hardening=sysbox-runc` (also `io.daytona.runner.runtime=sysbox-runc`) |
| Container label / env (Compose) | `io.suna.runner.hardening=runc` if labelled | `io.suna.runner.hardening=sysbox-runc`, `io.suna.runner.hardening-profile=sysbox_hardened`, `RUNNER_HARDENING_PROFILE=sysbox_hardened` |
| Ops inventory (Ansible) | `runner_hardening_profile: standard_runc` (default) | `runner_hardening_profile: sysbox_hardened` (office02 only) |
| Optional DB tag | `hardening:none` | `hardening:sysbox-runc` |

`daytona.runner.tags` is safe to use for these markers. In `d8795da6` it is written only at runner creation (`runner.service.ts`) and returned by `RunnerDto`; no scheduling query filters on it. There is no update API, so setting tags on an existing runner is a reviewed manual SQL step, recorded in RUNBOOK.md.

## Tests

| Command | Where |
| --- | --- |
| `go -C apps/runner test -race ./pkg/docker/... ./pkg/runner/...` | Linux |
| `apps/runner/sysbox/tests/test-lib.sh` | anywhere (bash + jq) |
| `apps/runner/sysbox/deploy/office02/tests/test-deploy-contract.sh` | anywhere |
| `sudo apps/runner/sysbox/tests/smoke-sysbox-in-docker.sh [--xfs]` | disposable Linux VM / CI only |
| `.github/workflows/issue29-sysbox-runner-checks.yml` | GitHub Actions |

## Residual risks / non-goals

- **Shared ID range.** Sysbox CE gives every sandbox the same host range (165536–231071). Sandboxes are separated by namespaces, not by distinct UID ranges. A per-sandbox range needs Sysbox-EE semantics.
- **Inner-Docker data.** Images and containers created inside a sandbox live under `/var/lib/sysbox/docker/<id>`. They are synced into the sandbox rootfs only on an orderly stop. A crash of the outer Runner loses them (workspace files are unaffected), and they are not covered by the overlay `StorageOpt.size` quota.
- **Daytona backup commits.** No rootfs chown happens because ID-mapped overlayfs is enforced, which removes the #642 shifted-UID hazard. A committed-layer ownership scan (#642 R7) is not part of this issue.
- **Daytona daemon binds.** Bind mounts from the outer overlay rootfs (daemon binary, computer-use plugin) rely on ID-mapped overlayfs. They are read-only and protected by the v0.7.2 read-only anchors.
- **Removed listener.** The production DinD entrypoint also exposed dockerd on TLS `:2376` inside the Runner network namespace. The hardened supervisor serves only the unix socket.
- **Scope.** GPU and Android sandboxes are rejected on Sysbox Runners. KVM/GPU Runner classes are out of scope.
