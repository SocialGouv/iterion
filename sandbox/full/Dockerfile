# syntax=docker/dockerfile:1.29@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# iterion-sandbox-full — opt-in richer variant of iterion-sandbox-slim
# with common language toolchains AND operator/ops tooling pre-installed
# at the system level. Users select it via:
#
#   --sandbox-default-image ghcr.io/socialgouv/iterion-sandbox-full:<tag>
#
# (or the equivalent ITERION_SANDBOX_DEFAULT_IMAGE env var). The slim
# variant remains the implicit default to keep first-pull cheap.
#
# Toolchains covered:
#   - Languages: Go (apt), Python 3, pnpm (via corepack inherited).
#   - Node version management: fnm.
#   - Go version management: g (stefanmaric/g).
#   - VCS: gh (GitHub CLI).
#   - Data shaping: jq (inherited from slim), yq (mikefarah).
#   - Kubernetes ops: kubectl, helm.
#   - Dev env: direnv. (devbox + Nix inherited from slim base.)
#
# Heavier language stacks (Rust, JVM, Ruby, …) remain out of scope —
# users who need them should publish their own image, or declare the
# extras in a workspace-local devbox.json.

ARG BASE=ghcr.io/socialgouv/iterion-sandbox-slim-base:edge@sha256:62ea54154be995c81a18397db922fbbb8886de7e8c322c2972d8f6eceea7528e
FROM ${BASE} AS sandbox

USER root

# ---------------------------------------------------------------------
# Layer 1 — apt-installable toolchains + ops dependencies.
#
#   (Go is NOT from apt — installed from the official tarball in Layer 1b
#    below, pinned to match devbox.json's go@1.26. `g` (Layer 4) switches
#    Go versions per bot when needed.)
#   python3 + venv   — many tool-node shell snippets shell out to python.
#   direnv           — operator-grade env-loading; `direnv allow` works
#                      out of the box for repos that ship a `.envrc`.
#   unzip            — needed by the fnm binary install below.
#   gnupg, ca-cert,
#   curl             — already present via slim, but reaffirmed for
#                      the apt-repo setups below.
# ---------------------------------------------------------------------
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    rm -f /etc/apt/apt.conf.d/docker-clean \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
        python3 \
        python3-pip \
        python3-venv \
        direnv \
        unzip \
        ca-certificates \
        curl \
        gnupg \
 && corepack enable pnpm

# ---------------------------------------------------------------------
# Layer 1b — Go toolchain, pinned to match devbox.json's go@1.26 (the
# repo's host source of truth). Installed from the official go.dev tarball
# rather than apt's older golang-go so a `go 1.26` go.mod builds in-sandbox
# WITHOUT a per-run GOTOOLCHAIN download — apt shipped Go 1.24, which forced
# every in-sandbox Go build/test (and the whole_improve_loop verify gate) to
# fetch the toolchain on the fly: slow, and it starved the in-loop fixers of
# their step budget (the placeholder cause, run 019ec9d5). Newer/older repos
# still auto-fetch their own pinned toolchain via the default GOTOOLCHAIN=auto.
# ---------------------------------------------------------------------
ARG GO_VERSION=1.26.11
RUN ARCH=$(dpkg --print-architecture) \
 && curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" -o /tmp/go.tgz \
 && rm -rf /usr/local/go \
 && tar -C /usr/local -xzf /tmp/go.tgz \
 && rm /tmp/go.tgz
ENV PATH="/usr/local/go/bin:${PATH}"

# ---------------------------------------------------------------------
# Layer 2 — gh (GitHub CLI) via official deb repo. Pinned to the apt
# stable line so updates roll with the rest of the image rebuild.
# ---------------------------------------------------------------------
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
        | gpg --dearmor -o /usr/share/keyrings/githubcli-archive-keyring.gpg \
 && chmod go+r /usr/share/keyrings/githubcli-archive-keyring.gpg \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
        > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends gh

# ---------------------------------------------------------------------
# Layer 2b — glab (GitLab CLI), sibling to gh. Revi publishes code
# reviews onto GitLab merge requests (inline comments + one-click
# ```suggestion blocks) via `glab`. Single static binary from the
# gitlab-org/cli goreleaser archive; the dpkg arch matches the asset
# name, and the binary lives at bin/glab inside the tarball.
# ---------------------------------------------------------------------
# renovate: datasource=gitlab-releases depName=gitlab-org/cli
ARG GLAB_VERSION=1.133.0
RUN ARCH=$(dpkg --print-architecture) \
 && curl -fsSL "https://gitlab.com/gitlab-org/cli/-/releases/v${GLAB_VERSION}/downloads/glab_${GLAB_VERSION}_linux_${ARCH}.tar.gz" \
        | tar -xz -C /usr/local/bin --strip-components=1 bin/glab \
 && chmod +x /usr/local/bin/glab

# ---------------------------------------------------------------------
# Layer 3 — single-binary tools. Each install respects $TARGETARCH so
# the multi-arch buildx pipeline produces a working image on both
# amd64 and arm64.
#
#   yq (mikefarah)   — YAML query/manipulation. Pinned for stability.
#   kubectl          — Kubernetes CLI. Pinned to a recent stable line.
#   helm             — Kubernetes package manager (official install
#                      script auto-pins to latest stable v3).
#   fnm              — Node version manager (Schniz/fnm). The slim
#                      base ships Node 24 system-wide; fnm is for
#                      bots that need a specific Node version.
# ---------------------------------------------------------------------
# renovate: datasource=github-releases depName=mikefarah/yq
ARG YQ_VERSION=v4.54.3
# renovate: datasource=github-releases depName=kubernetes/kubernetes
ARG KUBECTL_VERSION=v1.36.7
# renovate: datasource=github-releases depName=Schniz/fnm
ARG FNM_VERSION=v1.38.1

RUN ARCH=$(dpkg --print-architecture) \
 && curl -fsSL "https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_linux_${ARCH}" \
        -o /usr/local/bin/yq \
 && chmod +x /usr/local/bin/yq \
 && curl -fsSL "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${ARCH}/kubectl" \
        -o /usr/local/bin/kubectl \
 && chmod +x /usr/local/bin/kubectl \
 && curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 \
        | DESIRED_VERSION="" bash

# fnm — Schniz/fnm. The release artefact name uses `linux` for amd64
# and `arm64` for arm64 (not the dpkg `amd64`/`arm64` convention), so
# we re-derive the suffix here from `uname -m`.
RUN case "$(uname -m)" in \
        x86_64)  FNM_ARCH="linux" ;; \
        aarch64) FNM_ARCH="arm64" ;; \
        *)       echo "fnm: unsupported arch $(uname -m)" && exit 1 ;; \
    esac \
 && curl -fsSL "https://github.com/Schniz/fnm/releases/download/${FNM_VERSION}/fnm-${FNM_ARCH}.zip" \
        -o /tmp/fnm.zip \
 && unzip -j /tmp/fnm.zip fnm -d /usr/local/bin \
 && chmod +x /usr/local/bin/fnm \
 && rm /tmp/fnm.zip

# ---------------------------------------------------------------------
# Layer 4 — `g` (stefanmaric/g) for Go version management. The binary
# is a self-contained bash script; we drop it into /usr/local/bin
# directly. `g` requires GOPATH + GOROOT at invocation time — bots
# that want to switch Go versions should export those (e.g. into
# `/home/devbox/.g/go` + `/home/devbox/go`) before calling
# `g install <version>`. We intentionally do NOT set them globally so
# the tarball `go` (1.26, Layer 1b) keeps working out of the box for the
# common case where one Go version is enough.
# ---------------------------------------------------------------------
RUN curl -fsSL https://raw.githubusercontent.com/stefanmaric/g/master/bin/g \
        -o /usr/local/bin/g \
 && chmod +x /usr/local/bin/g \
 && install -d -o devbox -g devbox /home/devbox/.g /home/devbox/go

# Numeric UID (not the `devbox` name) so the image runs under platforms
# that forbid non-numeric / root-capable users (OpenShift `restricted`
# SCC, k8s `runAsNonRoot`). uid 1000 == devbox.
USER 1000
WORKDIR /workspace

# Sanity check at build time — fail fast if any tool is missing/broken
# rather than producing a broken image users discover at runtime.
# `g` is checked via `command -v` rather than `--version`: the latter
# inspects $GOROOT and bots that haven't exported it yet would see a
# scary error even though the binary is fine.
RUN gh --version \
 && yq --version \
 && kubectl version --client --output=yaml \
 && helm version --short \
 && fnm --version \
 && command -v g \
 && direnv --version \
 && go version \
 && python3 --version \
 && pnpm --version

# No Go binary this image ships carries the Exact build tag (ADR-181 D1).
# The exact-tag-probe stage reads the buildinfo of every Go binary in the
# sandbox stage, however it got there, and fails the build when one was
# built with the tag; the image this file builds is the last stage, made only
# once the probe passed, with the probe's report. internal/ciguard's
# exact_release_* tests pin this block in every Dockerfile an image workflow
# builds and run its command over fixture trees.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS exact-tag-probe
WORKDIR /exact-tag-probe
RUN --mount=type=bind,from=sandbox,target=/image \
    GOTOOLCHAIN=local go version -m /image > go-binaries && \
    awk -F '\t' 'function flush() { if (bin != "") print bin "\t" tags } !/^\t/ { flush(); bin = $0; tags = "-tags=" } $2 == "build" && $3 ~ /^-tags=/ { tags = $3; if ($3 ~ /iterion_exact/) { print "exact-tag-probe: " bin " refused, built with " $3 > "/dev/stderr"; bad = 1 } } END { flush(); exit bad }' go-binaries > report

FROM sandbox
COPY --from=exact-tag-probe /exact-tag-probe/report /usr/share/iterion/exact-tag-probe.txt
