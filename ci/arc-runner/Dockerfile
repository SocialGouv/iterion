# Keep ARC's immutable runner binary current through Renovate's Docker manager.
FROM ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300 AS runner

USER root
# Go's race detector needs the C compiler and libc headers.
RUN apt-get update \
    && apt-get install --yes --no-install-recommends gcc libc6-dev \
    && rm -rf /var/lib/apt/lists/*

# Toolchains in the layout actions/setup-go and actions/setup-node read before
# they download: <tool cache>/<tool>/<version>/x64 plus an x64.complete marker.
# The runner takes its tool cache from RUNNER_TOOL_CACHE; its default,
# /home/runner/_work/_tool, sits under the volume ARC mounts over _work and
# would hide anything baked there. GO_VERSION follows the Go setup-go reads
# in go.mod (internal/ciguard holds the two together); NODE_VERSION follows
# Renovate, and its sha256 must move with it. A job whose go.mod asks for
# another version still gets it, downloaded by setup-go as before, and the
# `test` job warns about it, reading what was baked from
# $RUNNER_TOOL_CACHE/iterion-ci-runner.env.
ENV RUNNER_TOOL_CACHE=/opt/hostedtoolcache
ARG GO_VERSION=1.26.11
ARG GO_SHA256=9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec
# renovate: datasource=node-version depName=node versioning=node
ARG NODE_VERSION=24.22.1
ARG NODE_SHA256=eb6728e77c576a35162c122c45ccadf224d89ff00abc8dae46cc2897c6002d7c
RUN set -eu \
    && go_dir="$RUNNER_TOOL_CACHE/go/$GO_VERSION/x64" \
    && curl -fsSL -o /tmp/go.tgz "https://dl.google.com/go/go$GO_VERSION.linux-amd64.tar.gz" \
    && echo "$GO_SHA256  /tmp/go.tgz" | sha256sum -c - \
    && mkdir -p "$go_dir" \
    && tar -xzf /tmp/go.tgz -C "$go_dir" --strip-components=1 \
    && touch "$go_dir.complete" \
    && node_dir="$RUNNER_TOOL_CACHE/node/$NODE_VERSION/x64" \
    && curl -fsSL -o /tmp/node.tgz "https://nodejs.org/dist/v$NODE_VERSION/node-v$NODE_VERSION-linux-x64.tar.gz" \
    && echo "$NODE_SHA256  /tmp/node.tgz" | sha256sum -c - \
    && mkdir -p "$node_dir" \
    && tar -xzf /tmp/node.tgz -C "$node_dir" --strip-components=1 \
    && touch "$node_dir.complete" \
    && rm -f /tmp/go.tgz /tmp/node.tgz \
    && printf 'GO_VERSION=%s\nNODE_VERSION=%s\n' "$GO_VERSION" "$NODE_VERSION" > "$RUNNER_TOOL_CACHE/iterion-ci-runner.env" \
    && chown -R runner:docker "$RUNNER_TOOL_CACHE"
# Pinned actions, baked where the runner looks before it reaches codeload.
# ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE is the runner's own mechanism
# (actions/runner 2.337.0: src/Runner.Common/Constants.cs,
# src/Runner.Worker/ActionManager.cs): for `uses: <owner>/<repo>@<sha>` the
# worker copies <cache>/<owner>_<repo>/<sha>.tar.gz into the job's temp
# directory and extracts it exactly as it would a download — no symlink, no
# write into the cache, upstream's entrypoint and command untouched. Like the
# tool cache above it must sit OUTSIDE /home/runner/_work, which ARC mounts a
# volume over.
#
# Why (#2435): an ephemeral runner starts with an empty _actions, so every job
# downloads every action again, and codeload.github.com answers 429 under
# load — four merge-queue ejections on 2026-10-15, measured by a third party
# with no ARC involved too. The list is GENERATED from every `uses:` of the
# workflows (scripts/ci/baked-actions-manifest.sh, held to the tree by
# internal/ciguard), so the image cannot bake a stale set; the cache is keyed
# by the sha the Actions service resolves, which is the pin itself.
ENV ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE=/opt/actions-archive-cache
COPY baked-actions.txt /opt/hostedtoolcache/iterion-ci-runner-actions.txt
RUN set -eu \
    && mkdir -p "$ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE" \
    && while read -r repo sha path; do \
           [ -n "$repo" ] || continue; \
           dir="$ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE/$(printf '%s' "$repo" | tr / _)"; \
           mkdir -p "$dir"; \
           if [ ! -s "$dir/$sha.tar.gz" ]; then \
               curl -fsSL --retry 5 --retry-delay 5 \
                   -o "$dir/$sha.tar.gz" "https://codeload.github.com/$repo/tar.gz/$sha"; \
           fi; \
       done < "$RUNNER_TOOL_CACHE/iterion-ci-runner-actions.txt" \
    && chown -R runner:docker "$ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE" \
           "$RUNNER_TOOL_CACHE/iterion-ci-runner-actions.txt"

USER runner

LABEL org.opencontainers.image.source="https://github.com/SocialGouv/iterion" \
      org.opencontainers.image.description="ARC Actions runner with a C compiler, Go and Node for iterion's CI"

# No Go binary this image ships carries the Exact build tag (ADR-181 D1).
# The exact-tag-probe stage reads the buildinfo of every Go binary in the
# runner stage, however it got there, and fails the build when one was
# built with the tag; the image this file builds is the last stage, made only
# once the probe passed, with the probe's report. internal/ciguard's
# exact_release_* tests pin this block in every Dockerfile an image workflow
# builds and run its command over fixture trees.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS exact-tag-probe
WORKDIR /exact-tag-probe
RUN --mount=type=bind,from=runner,target=/image \
    GOTOOLCHAIN=local go version -m /image > go-binaries && \
    awk -F '\t' 'function flush() { if (bin != "") print bin "\t" tags } !/^\t/ { flush(); bin = $0; tags = "-tags=" } $2 == "build" && $3 ~ /^-tags=/ { tags = $3; if ($3 ~ /iterion_exact/) { print "exact-tag-probe: " bin " refused, built with " $3 > "/dev/stderr"; bad = 1 } } END { flush(); exit bad }' go-binaries > report

FROM runner
COPY --from=exact-tag-probe /exact-tag-probe/report /usr/share/iterion/exact-tag-probe.txt
