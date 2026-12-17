FROM golang:1.25.11-alpine AS go-toolchain

FROM node:22-alpine AS build

ENV CI=true

# Build toolchain (python3/py3-setuptools/make/g++) is needed when a native
# module's prebuilt binary download fails and node-gyp falls back to compiling
# from source — it stays out of the runtime image. py3-setuptools provides the
# distutils module node-gyp needs on Python 3.12+.
RUN apk add --no-cache python3 py3-setuptools make g++

RUN npm install -g corepack && corepack enable

COPY --from=go-toolchain /usr/local/go/ /usr/local/go/

ENV PATH="/usr/local/go/bin:${PATH}"

RUN apk add --no-cache git

WORKDIR /daytona

# Yarn caching layer
COPY package.json yarn.lock .yarnrc.yml ./
RUN yarn install --immutable

# Nx config
COPY nx.json .nxignore ./

# Go dependency layer (cached unless go.mod/go.sum change)
COPY go.work go.work.sum ./
COPY apps/runner/go.mod apps/runner/go.sum apps/runner/
COPY apps/daemon/go.mod apps/daemon/go.sum apps/daemon/
COPY libs/common-go/go.mod libs/common-go/go.sum libs/common-go/
COPY libs/api-client-go/go.mod libs/api-client-go/go.sum libs/api-client-go/
RUN head -1 go.work > go.work.tmp && printf '\nuse (\n\t./apps/runner\n\t./apps/daemon\n\t./libs/common-go\n\t./libs/api-client-go\n)\n' >> go.work.tmp && mv go.work.tmp go.work

ENV NX_DAEMON=false
ENV GONOSUMDB=github.com/daytonaio/daytona

RUN go -C apps/runner mod download \
  && go -C apps/daemon mod download \
  && go -C libs/common-go mod download \
  && go -C libs/api-client-go mod download

# Go source
COPY apps/runner/ apps/runner/
COPY apps/daemon/ apps/daemon/
COPY libs/common-go/ libs/common-go/
COPY libs/api-client-go/ libs/api-client-go/
COPY libs/computer-use/ libs/computer-use/

# Pre-built computer-use binary and build script
COPY dist/libs/computer-use-amd64 dist/libs/computer-use-amd64

# Pin google.golang.org/genproto to a post-split version. The trimmed workspace
# lacks snapshot-manager -> distribution/v3 which normally bumps genproto past the
# split. Without this, in-toto-golang pulls in a pre-split version that conflicts
# with the split genproto/googleapis/{api,rpc} modules.
RUN GOWORK=off go -C apps/runner mod edit -require google.golang.org/genproto@v0.0.0-20240903143218-8af14fe29dc1

ARG VERSION=0.0.1
RUN --mount=type=cache,target=/root/.cache/go-build \
  SKIP_COMPUTER_USE_BUILD=true VERSION=$VERSION yarn nx build runner --configuration=production --nxBail=true

# -----------------------------------------------------------------------------
# Sysbox-hardened Runner (ruiinsurance/daytona#29). Only built with
# `--target runner-sysbox`; the default `runner` target at the end of this file
# is unchanged. See apps/runner/sysbox/README.md for build inputs.
# -----------------------------------------------------------------------------

# The Alpine build above links musl dynamically. The glibc Sysbox image needs a
# static binary from the same sources, with the same embedded daemon/plugin.
FROM build AS build-sysbox
ARG VERSION=0.0.1
RUN --mount=type=cache,target=/root/.cache/go-build \
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-X 'github.com/daytonaio/runner/internal.Version=${VERSION}'" \
  -o /daytona/dist/apps/runner-sysbox ./apps/runner/cmd/runner \
  && test -z "$(go version -m /daytona/dist/apps/runner-sysbox | grep -E 'CGO_ENABLED=1')"

# Docker Engine 28.5.2, containerd, runc, docker-init and hack/dind exactly as
# shipped in the production Runner base image (static release binaries).
FROM docker:28.5.2-dind-alpine3.22@sha256:2a232a42256f70d78e3cc5d2b5d6b3276710a0de0596c145f627ecfae90282ac AS docker-dind

FROM ubuntu:24.04@sha256:71ce974fca8456629225ce15108a7d8907a5a24da3afc1d45936d043dbf0d8eb AS sysbox-artifacts
ARG TARGETARCH
ARG SYSBOX_VERSION=0.7.2
ARG SYSBOX_DEB_SHA256_AMD64=50cde0e1124c2f028792ca66ab6b3949730ec38768dca1ef93d669802275ddd9
ARG SYSBOX_DEB_SHA256_ARM64=b565c1ae4fbd4df4892e771edf121e4308db5b4699402b45768d00cda52ea2e9
ARG SYSBOX_DEB_BASE_URL=https://github.com/nestybox/sysbox/releases/download
RUN set -eux; \
  apt-get update; \
  apt-get install -y --no-install-recommends ca-certificates curl; \
  case "$TARGETARCH" in \
    amd64) sha256="$SYSBOX_DEB_SHA256_AMD64" ;; \
    arm64) sha256="$SYSBOX_DEB_SHA256_ARM64" ;; \
    *) echo "unsupported architecture $TARGETARCH" >&2; exit 1 ;; \
  esac; \
  deb="sysbox-ce_${SYSBOX_VERSION}.linux_${TARGETARCH}.deb"; \
  curl -fsSL --retry 3 -o "/tmp/$deb" "$SYSBOX_DEB_BASE_URL/v${SYSBOX_VERSION}/$deb"; \
  echo "$sha256  /tmp/$deb" | sha256sum -c -; \
  # Extract binaries only: the package postinst rewrites daemon.json (bip
  # 172.20.0.1/16 collides with runner-bridge) and expects systemd.
  dpkg-deb -x "/tmp/$deb" /tmp/sysbox; \
  install -D -m 0755 -t /out/usr/bin \
    /tmp/sysbox/usr/bin/sysbox-runc /tmp/sysbox/usr/bin/sysbox-mgr /tmp/sysbox/usr/bin/sysbox-fs; \
  install -D -m 0644 /tmp/sysbox/usr/share/doc/sysbox-ce/copyright /out/usr/share/doc/sysbox-ce/copyright

# The fixed Suna mount-s3 wrapper, supplied as a named build context:
#   --build-context suna-runner=<suna-enterprise>/infra/daytona/runner
FROM scratch AS mount-s3-source
COPY --from=suna-runner mount-s3 /mount-s3

FROM ubuntu:24.04@sha256:71ce974fca8456629225ce15108a7d8907a5a24da3afc1d45936d043dbf0d8eb AS runner-sysbox-base
ARG APT_SNAPSHOT=20261215T000000Z
ARG MOUNT_S3_SHA256
ARG SYSBOX_VERSION=0.7.2
ENV DEBIAN_FRONTEND=noninteractive

RUN set -eux; \
  test -n "$MOUNT_S3_SHA256"; \
  # Pin the Ubuntu archive to a snapshot for reproducible package versions;
  # pass --build-arg APT_SNAPSHOT= to use the image's default mirrors.
  # snapshot.ubuntu.com is HTTPS-only, so CA certificates come first from the
  # (GPG-verified) default archive.
  if [ -n "$APT_SNAPSHOT" ]; then \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates; \
    echo "APT::Snapshot \"$APT_SNAPSHOT\";" > /etc/apt/apt.conf.d/50daytona-snapshot; \
  fi; \
  apt-get update; \
  apt-get install -y --no-install-recommends \
    busybox-static ca-certificates curl fuse3 git iproute2 iptables jq kmod mount openssl \
    pigz procps rsync s3fs util-linux xz-utils; \
  rm -rf /var/lib/apt/lists/* /etc/apt/apt.conf.d/50daytona-snapshot; \
  mkdir -p /usr/share/daytona-sysbox; \
  dpkg-query -W -f='${Package}=${Version}\n' > /usr/share/daytona-sysbox/packages.txt

COPY --from=docker-dind /usr/local/bin/ /usr/local/bin/
COPY --from=docker-dind /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/
COPY --from=sysbox-artifacts /out/ /
COPY --from=mount-s3-source --chmod=0755 /mount-s3 /usr/local/bin/mount-s3
COPY --chmod=0644 apps/runner/sysbox/lib.sh /usr/local/lib/daytona-sysbox/lib.sh
COPY --chmod=0755 apps/runner/sysbox/entrypoint.sh /usr/local/bin/daytona-sysbox-entrypoint
COPY --chmod=0755 apps/runner/sysbox/healthcheck.sh /usr/local/bin/daytona-sysbox-healthcheck
COPY --chmod=0755 apps/runner/sysbox/probe.sh /usr/share/daytona-sysbox/probe-rootfs/probe.sh

RUN set -eux; \
  test "$(sha256sum /usr/local/bin/mount-s3 | awk '{ print $1 }')" = "$MOUNT_S3_SHA256"; \
  # suna-enterprise's release contract checks for the fuse2 name.
  ln -s /usr/bin/fusermount3 /usr/local/bin/fusermount; \
  for tool in s3fs fusermount fusermount3 mount umount mountpoint unshare jq rsync iptables; do command -v "$tool"; done; \
  /usr/local/bin/mount-s3 --version; \
  dockerd --version | grep -F 'version 28.5.2,'; \
  docker --version; containerd --version; ctr --version; runc --version; \
  containerd-shim-runc-v2 -v; docker-init --version; \
  sysbox-runc --version | grep -F "$SYSBOX_VERSION"; \
  sysbox-mgr --version | grep -F "$SYSBOX_VERSION"; \
  sysbox-fs --version | grep -F "$SYSBOX_VERSION"; \
  # sysbox-mgr reuses a single 65536-ID range named "sysbox"; pin it so
  # shifted host IDs are predictable (165536-231071) for audits.
  useradd --system --no-create-home --shell /usr/sbin/nologin sysbox; \
  echo 'sysbox:165536:65536' >> /etc/subuid; \
  echo 'sysbox:165536:65536' >> /etc/subgid; \
  mkdir -p /etc/docker /etc/iptables /var/lib/sysbox /var/lib/docker; \
  echo '{"insecure-registries": ["registry:6000"]}' > /etc/docker/daemon.json; \
  rootfs=/usr/share/daytona-sysbox/probe-rootfs; \
  mkdir -p "$rootfs/bin" "$rootfs/proc" "$rootfs/sys" "$rootfs/dev" "$rootfs/tmp" "$rootfs/probe" "$rootfs/etc"; \
  cp /bin/busybox "$rootfs/bin/busybox"; \
  for applet in sh cat chown dd echo grep mkdir mount rm stat umount; do ln -s busybox "$rootfs/bin/$applet"; done; \
  tar -C "$rootfs" --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -c . | sha256sum | cut -c1-16 > /usr/share/daytona-sysbox/probe-image-id; \
  sha256sum /usr/bin/sysbox-* /usr/local/bin/dockerd /usr/local/bin/containerd /usr/local/bin/runc /usr/local/bin/mount-s3 \
    > /usr/share/daytona-sysbox/binaries.sha256

ENV CONTAINER_RUNTIME=sysbox-runc
LABEL io.suna.runner.hardening="sysbox-runc"
WORKDIR /usr/local/bin
VOLUME /var/lib/docker
HEALTHCHECK --interval=10s --timeout=10s --start-period=120s --retries=6 CMD ["/usr/local/bin/daytona-sysbox-healthcheck"]
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/docker-init", "--", "/usr/local/bin/daytona-sysbox-entrypoint"]

FROM runner-sysbox-base AS runner-sysbox
ARG VERSION=0.0.1
ARG DAYTONA_SOURCE_COMMIT
LABEL org.opencontainers.image.source="https://github.com/ruiinsurance/daytona" \
  org.opencontainers.image.revision="${DAYTONA_SOURCE_COMMIT}" \
  org.opencontainers.image.version="${VERSION}" \
  io.daytona.runner.runtime="sysbox-runc" \
  io.suna.runner.hardening="sysbox-runc" \
  io.daytona.runner.sysbox-version="0.7.2"
COPY --from=build-sysbox --chmod=0755 /daytona/dist/apps/runner-sysbox /usr/local/bin/daytona-runner
RUN set -eux; \
  printf '%s' "$DAYTONA_SOURCE_COMMIT" | grep -Eq '^[0-9a-f]{40}$'; \
  # appVersion (GET / and daytona.runner."appVersion") must say it is hardened.
  case "$VERSION" in *sysbox*) ;; *) echo "VERSION must contain 'sysbox', e.g. v0.190.0-issue29-sysbox-<shortsha>" >&2; exit 1 ;; esac; \
  sha256sum /usr/local/bin/daytona-runner >> /usr/share/daytona-sysbox/binaries.sha256

FROM docker:28.5.2-dind-alpine3.22 AS runner

RUN apk update && apk upgrade --no-cache openssl pcre2 \
  && apk add --no-cache curl rsync

WORKDIR /usr/local/bin

COPY --from=build /daytona/dist/apps/runner daytona-runner

RUN chmod +x daytona-runner

RUN mkdir -p /etc/docker && echo '{"insecure-registries": ["registry:6000"]}' > /etc/docker/daemon.json

HEALTHCHECK CMD [ "curl", "-f", "http://localhost:3003/" ]

ENTRYPOINT ["sh", "-c", "/usr/local/bin/dockerd-entrypoint.sh & daytona-runner"]
