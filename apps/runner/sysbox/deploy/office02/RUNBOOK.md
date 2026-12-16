# office02 Sysbox pilot runbook

Scope: `office02` (`192.168.7.12`, `ruiboshiR3pro-7-12`) only.

- The Runner stays `unschedulable=true` for the whole pilot.
- Do not run any of this on `prod01`–`prod06` or `office01`. Every script refuses unless the host owns `192.168.7.12`.
- Nothing changes in suna-web, suna-api, daytona-api, daytona-proxy or the runtime Snapshot `kortix-sandbox-vruntime-20261211112453-amd64`.

## 0. Inputs (record in the issue before the window)

| Input | Value |
| --- | --- |
| Old image (rollback target) | `v0.190.0-issue784-d8795da6-uat` RepoDigest from `docker inspect -f '{{.Image}}' daytona-runner-office02` |
| New image | `<registry>/daytona-runner-sysbox@sha256:…` built from this branch (`README.md` › Build) |
| Base Compose file | existing office02 Runner Compose file (`BASE_COMPOSE`) |
| Override | `compose.sysbox.override.yml` (this directory) |
| Sysbox data root | `/app/suna-production/daytona-runner-office02-sysbox` (new, empty) |
| daemon.json | `/etc/suna-capacity-node/runner-daemon.json`, mounted read-only and left unchanged (record its sha256) |

### Host changes

- One new empty directory: the Sysbox data root.
- The Runner container is recreated with three changes: `cgroup: private`, `CONTAINER_RUNTIME=sysbox-runc`, and the new image.
- Nothing else changes. No subuid/subgid edits on the host (the image pins `sysbox:165536:65536` internally), no kernel modules, no sysctl, no package installs.

## 1. Preflight (read-only)

```bash
sudo ./preflight-host.sh                 # must end with "all checks passed"
sudo ./preflight-host.sh --idmap-probe   # optional: temporary ID-mapped bind on /app
```

**Abort if any of these:**
- kernel < 5.19
- cgroup is not v2
- `/app` is not XFS with `ftype=1` and `prjquota`
- the inner Docker has **any** legacy runc or privileged container (office02 must be empty)
- the data root overlaps the Docker or volume root
- the data root has < 50G free

## 2. Cut over (maintenance window, office02 only)

```bash
install -d -m 0710 -o root -g root /app/suna-production/daytona-runner-office02-sysbox
export DAYTONA_RUNNER_SYSBOX_IMAGE='<registry>/daytona-runner-sysbox@sha256:<digest>'
docker pull "$DAYTONA_RUNNER_SYSBOX_IMAGE"
cd "$(dirname "$BASE_COMPOSE")"
docker compose -f "$BASE_COMPOSE" -f /path/to/compose.sysbox.override.yml config --quiet
docker compose -f "$BASE_COMPOSE" -f /path/to/compose.sysbox.override.yml up -d --no-deps runner
docker logs -f daytona-runner-office02   # expect: preflight ok → sysbox-mgr ready → sysbox-fs ready
                                         #         → dockerd ready → sysbox probe ok → daytona-runner started
```

**Abort and roll back if any of these:**
- the container restarts in a loop
- `sysbox probe ok` is missing after 5 minutes
- the health status is not `healthy`

## 3. Verification matrix

```bash
sudo ./verify-office02.sh                                   # 1. runner healthy, :3003, ready in daytona-api
# create an isolated canary sandbox pinned to office02 (or recover 5c051dd8-… onto it), then:
sudo DNS_TARGETS='registry www.qq.com' HTTPS_TARGETS='https://www.qq.com' \
     PROXY_OPENCODE_URL='http://<prod01>:4000/<opencode path for the canary>' \
     ./verify-office02.sh --sandbox <sandbox-id>             # 2.–5.
```

| # | Check | How |
| --- | --- | --- |
| 1 | `daytona-runner-office02` healthy on `:3003`, `ready` in daytona-api, still unschedulable | `verify-office02.sh` §1 (`/runners/me`, token stays in the container) |
| 2 | Canary has `Runtime=sysbox-runc`, `Privileged=false`, no host namespaces or devices | §2 |
| 3 | `uid_map` is `0 165536 65536`; `sysrq-trigger` cannot be opened for writing in `/proc` or a fresh procfs; `/proc/sys` is sysbox-fs | §3 (open-for-append only; **no write**) |
| 4 | `/workspace` and `/config` writable by `911:911`; OpenCode `:8000` answers directly and via the prod01 `:4000` proxy; intranet and internet DNS and HTTPS work | §4 |
| 5 | Host-side workspace is `911:911` with no IDs ≥ 165536 | §5 |
| 5b | Backup → COS → restore round trip | Trigger `workspace-backup-worker` for the canary, then restore with `workspace-restore-worker` into a new sandbox ID. Run `verify-office02.sh --compare <orig host dir> <restored host dir>` and start a sandbox on the restored workspace; the files must read as `911:911`. |
| 6 | Pre-admission rollback | Step 4 below, exercised once during the pilot |

Destructive SysRq testing (writing to the trigger) is **disposable-VM only** and never runs on office02.

## 4. Rollback (pre-admission)

1. Destroy the canary sandboxes through Daytona. Sysbox containers cannot start under the old image.
2. Run:

   ```bash
   sudo BASE_COMPOSE=/path/to/office02-runner-compose.yml ./rollback.sh
   ```

   This refuses while any `sysbox-runc` container exists. It then recreates the service from the base file only (the old image, `CONTAINER_RUNTIME` unset), waits for `healthy`, and asserts that `sysbox-runc` is gone.
3. The Docker data root, `/mnt` volumes and daemon.json are untouched. The Sysbox data root stays in place for forensics; delete it only after the pilot is closed.

After real (non-canary) sandboxes have been admitted on Sysbox, an image swap is **not** a valid rollback. Evacuating them (snapshot/recreate onto a runc Runner) needs a separate decision.

## 5. Hardening markers

After cutover, `verify-office02.sh` asserts all of the following:
- the container label `io.suna.runner.hardening=sysbox-runc`
- healthy `sysbox-mgr`, `sysbox-fs` and `sysbox-runc` entries in `GET /info` `serviceHealth`, which daytona-api persists in `daytona.runner."serviceHealth"`
- the `sysbox` marker in `appVersion`

The optional DB tag is a reviewed manual change. `tags` is not used for scheduling in `d8795da6`. Run it only with explicit approval, against the daytona database:

```sql
UPDATE runner SET tags = array_append(array_remove(tags, 'hardening:none'), 'hardening:sysbox-runc')
WHERE name = '<office02 runner name>' AND NOT ('hardening:sysbox-runc' = ANY(tags));
```

On rollback, swap the tag back to `hardening:none`.

## 6. Operational notes

- **Restarts.** Each restart of the outer Runner wipes `/var/lib/sysbox` (sysbox-mgr behaviour). Keep `stop_grace_period: 5m` so the supervisor can stop sandboxes first and Sysbox can sync nested Docker data back into each sandbox rootfs. `docker kill` or a host crash loses nested Docker images; workspace files are unaffected.
- **Fail-fast.** If sysbox-mgr, sysbox-fs, dockerd or daytona-runner dies, the container exits non-zero and Compose restarts it. While Sysbox is unhealthy, `Ping` reports unhealthy to daytona-api and new creates are refused.
