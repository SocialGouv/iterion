# syntax=docker/dockerfile:1.29@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# iterion-sandbox-browser — opt-in variant of iterion-sandbox-slim
# that bundles Chromium + Playwright MCP for the run console's
# Browser pane (PR 3 of the browser-simulation feature).
#
# Why this is a separate variant rather than piggybacking on
# iterion-sandbox-full: most workflows that use `full` (Go/Python/
# pnpm dev tooling) don't need a browser, and the reverse is also
# true. Splitting keeps first-pull costs predictable per use case.
#
# Operators select it via the standard launch flag:
#
#   --sandbox-default-image ghcr.io/socialgouv/iterion-sandbox-browser:<tag>
#
# (or ITERION_SANDBOX_DEFAULT_IMAGE env var). Workflows that declare
# a Playwright MCP server (matched by the C060 IR diagnostic) MUST
# point sandbox.image at this variant — slim and full do not ship
# Chromium and the MCP child crashes on first `browser_*` call.
#
# Image budget target: < 1.2 GB compressed. Chromium + Playwright
# add ~280 MB on top of slim's ~250 MB.

ARG BASE=ghcr.io/socialgouv/iterion-sandbox-slim-base:edge@sha256:62ea54154be995c81a18397db922fbbb8886de7e8c322c2972d8f6eceea7528e
FROM ${BASE} AS sandbox

USER root

# Headless Chromium (Debian's chromium package = full headless +
# headed support; we only use --headless --remote-debugging-pipe).
# Plus the runtime fonts + libs Chromium needs to render pages.
#
# fonts-noto-color-emoji + fonts-liberation cover the typical "page
# looks broken because emoji/sans fallbacks are missing" case
# without bloating the image with a CJK/Indic spread.
# apt cache mounts keep the ~280 MB chromium download warm on the operator
# daemon (dropping docker-clean so apt doesn't purge it); the mounts never
# land in the image layer, so no rm -rf cleanup is needed.
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    rm -f /etc/apt/apt.conf.d/docker-clean \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
        chromium \
        fonts-liberation \
        fonts-noto-color-emoji \
        libnss3 \
        libxss1 \
        libxtst6 \
        libgbm1 \
        libasound2

# Playwright MCP — the npm package the runtime spawns via stdio.
# Pinned global install for reproducibility; bumps land via PR.
# We rely on Node 24 inherited from slim. Corepack-managed pnpm is
# already enabled in the base image.
# renovate: datasource=npm depName=@playwright/mcp versioning=npm
ARG PLAYWRIGHT_MCP_VERSION=0.0.78
RUN --mount=type=cache,target=/root/.npm \
    npm install -g "@playwright/mcp@${PLAYWRIGHT_MCP_VERSION}"

# Chromium expects a writable XDG_CACHE dir; default to the devbox
# user's home so each run gets a fresh, isolated cache.
ENV CHROMIUM_FLAGS="--headless --no-sandbox --disable-dev-shm-usage --remote-debugging-pipe"

# The rgaa-audit bot's rendered layer launches the browser the ultra11y engine
# is told about: Playwright's own resolution never finds Debian's Chromium, so
# the image names it once here (the bot reads ULTRA11Y_BROWSER_PATH when its
# browser_path var is empty, and the engine's `status --browser`/`scan` take it
# as --browser-path). internal/sweep/sandboximages/rgaa_audit_sandbox_browser_test.go holds this line,
# the apt package above and the bot's reader together.
ENV ULTRA11Y_BROWSER_PATH=/usr/bin/chromium

# Numeric UID (not the `devbox` name) so the image runs under platforms
# that forbid non-numeric / root-capable users (OpenShift `restricted`
# SCC, k8s `runAsNonRoot`). uid 1000 == devbox.
USER 1000
WORKDIR /workspace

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
