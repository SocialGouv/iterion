package ciguard

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// exactSourceCopy copies every file the source guard reads — the workflows,
// Taskfile.yml, the probe script and each covered build source — into a
// fresh root, and returns it with the covered set.
func exactSourceCopy(t *testing.T) (string, map[string]string) {
	t.Helper()
	findings, covered := exactSourceFindings(t, "../..")
	if len(findings) > 0 {
		t.Fatalf("the source guard is red on this tree (%d findings, first: %s) — the injection witnesses need a green baseline", len(findings), findings[0])
	}
	files := []string{"Taskfile.yml", exactProbeScript}
	entries, err := os.ReadDir(filepath.Join("../..", exactWorkflowDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			files = append(files, exactWorkflowDir+"/"+e.Name())
		}
	}
	files = append(files, slices.Collect(maps.Keys(covered))...)
	root := t.TempDir()
	written := map[string]string{}
	for _, rel := range files {
		written[rel] = string(mustRead(t, filepath.Join("../..", rel)))
	}
	writeFiles(t, root, written)
	return root, covered
}

// exactImageYmlTail is the last line of image.yml's build job, where a
// route appends a job.
const exactImageYmlTail = "      multiarch: ${{ startsWith(github.ref, 'refs/tags/v') }}\n"

// exactEdit replaces the one occurrence of old in root/rel.
func exactEdit(t *testing.T, root, rel, old, replacement string) {
	t.Helper()
	full := filepath.Join(root, rel)
	text := string(mustRead(t, full))
	if n := strings.Count(text, old); n != 1 {
		t.Fatalf("%s holds %d occurrences of %q, want exactly 1 — the injection would land elsewhere or nowhere", rel, n, old)
	}
	if err := os.WriteFile(full, []byte(strings.Replace(text, old, replacement, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// exactExpectFinding runs the guard over root and requires a finding about
// rel under rule.
func exactExpectFinding(t *testing.T, root, rel, rule string) {
	t.Helper()
	findings, _ := exactSourceFindings(t, root)
	for _, f := range findings {
		if (strings.HasPrefix(f, rel+" ") || strings.HasPrefix(f, rel+":")) && strings.Contains(f, rule) {
			return
		}
	}
	t.Fatalf("no %s finding on %s; the guard reported:\n%s", rule, rel, strings.Join(findings, "\n"))
}

// exactInjectGOFLAGS sets GOFLAGS=-tags=iterion_exact where the file kind
// reaches every build it runs: a workflow's top-level env, a Dockerfile ENV,
// the Taskfile's global env, wails.json's build:tags, a script's go build.
func exactInjectGOFLAGS(t *testing.T, root, rel, kind string) (rule string) {
	t.Helper()
	full := filepath.Join(root, rel)
	text := string(mustRead(t, full))
	switch kind {
	case "workflow":
		if strings.Contains(text, "\nenv:\n") {
			exactEdit(t, root, rel, "\nenv:\n", "\nenv:\n  GOFLAGS: -tags=iterion_exact\n")
		} else {
			exactEdit(t, root, rel, "\njobs:\n", "\nenv:\n  GOFLAGS: -tags=iterion_exact\njobs:\n")
		}
		return "[tag]"
	case "dockerfile":
		if err := os.WriteFile(full, []byte(text+"ENV GOFLAGS=-tags=iterion_exact\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return "[goflags]"
	case "taskfile":
		exactEdit(t, root, rel, "\nenv:\n", "\nenv:\n  GOFLAGS: -tags=iterion_exact\n")
		return "[goflags]"
	case "wails":
		exactEdit(t, root, rel, `"outputfilename"`, `"build:tags": "desktop,iterion_exact",`+"\n  "+`"outputfilename"`)
		return "[tags]"
	case "shell":
		exactEdit(t, root, rel, "go build", "go build -tags iterion_exact")
		return "[tags]"
	}
	t.Fatalf("no injection for %s (%s)", rel, kind)
	return ""
}

// TestExactSourceGuardRefusesEveryRoute proves the source guard against a
// copy of the tree: the tag injected into each covered file turns it red on
// that file, and so does each route the literal check alone would miss — a
// tag list or GOFLAGS read from a variable or computed, a tags build ARG, an
// unprobed binary (in an instruction or a heredoc, installed, or copied from
// another image), a dropped, narrowed or swallowed probe step, a drifted
// probe copy, a Dockerfile named in a form the derivation must parse, a
// stage FROM an image outside the accepted bases, a heredoc whose end this
// guard would misread, a new workflow that ships or builds by any marker, a
// binary or image workflow that gains a ship or build route neither the probe
// nor the Dockerfile rules read, a build-only workflow that gains a way out. The tag added where no shipped build reads it (the test
// workflows, a test task) stays green: the iterion_exact qualification lane
// lives there.
//
// Mutations seen red, each on its own subtest: every marker, probe-step,
// Dockerfile, image-derivation and token rule switched off or reverted to
// its narrower form.
func TestExactSourceGuardRefusesEveryRoute(t *testing.T) {
	_, covered := exactSourceCopy(t)
	for _, rel := range slices.Sorted(maps.Keys(covered)) {
		t.Run("tag injected into "+rel, func(t *testing.T) {
			root, _ := exactSourceCopy(t)
			rule := exactInjectGOFLAGS(t, root, rel, covered[rel])
			exactExpectFinding(t, root, rel, rule)
		})
	}

	routes := []struct {
		name, rel, old, replacement, rule string
	}{
		{"release.yml reads -tags from a variable", ".github/workflows/release.yml",
			"go build -mod=vendor", `go build -tags "${EXTRA_TAGS}" -mod=vendor`, "[tags]"},
		{"the Dockerfile reads GOFLAGS from a build ARG", "Dockerfile",
			`ENV CGO_ENABLED=0 GOFLAGS="-mod=vendor -trimpath"`, "ARG EXTRA_FLAGS\n" + `ENV CGO_ENABLED=0 GOFLAGS="-mod=vendor -trimpath ${EXTRA_FLAGS}"`, "[goflags]"},
		{"the Dockerfile declares a tags build ARG", "Dockerfile",
			"ARG COMMIT=unknown\nARG TARGETOS\n", "ARG COMMIT=unknown\nARG GO_TAGS=\nARG TARGETOS\n", "[build-arg]"},
		{"image.yml passes a GOFLAGS build-arg", ".github/workflows/image.yml",
			"        COMMIT=${{ github.sha }}\n", "        COMMIT=${{ github.sha }}\n        GOFLAGS=-mod=vendor\n", "[build-arg]"},
		{"runner-image.yml copies the binary from another image", ".github/workflows/runner-image.yml",
			"/iterion:edge", "/iterion-unprobed:edge", "[build-arg]"},
		{"the Dockerfile ships a binary its probe does not name", "Dockerfile",
			"RUN sh -s -- /out/iterion /out/iterion-execenv-guest <<", "RUN sh -s -- /out/iterion <<", "[probe]"},
		{"the Dockerfile installs iterion unprobed", "Dockerfile",
			"\n# The guest is a leaf", "\nRUN go install ./cmd/iterion\n# The guest is a leaf", "[probe]"},
		{"the Dockerfile's probe copy drifts", "Dockerfile",
			"forbidden_tag=iterion_exact\n", "forbidden_tag=iterion_exacT\n", "[probe]"},
		{"release.yml drops its probe step", ".github/workflows/release.yml",
			"      - name: Probe the binary's build tags\n        shell: bash\n        run: sh scripts/ci/exact-tag-probe.sh \"${BIN}\"\n", "", "[probe]"},
		{"desktop-release.yml probes the CLI under a narrower condition", ".github/workflows/desktop-release.yml",
			"      - name: Probe the CLI binary's build tags\n        if: matrix.package == 'appimage'\n",
			"      - name: Probe the CLI binary's build tags\n        if: matrix.platform == 'linux/amd64'\n", "[probe]"},
		{"desktop-release.yml merges the darwin slices without the lipo hook", ".github/workflows/desktop-release.yml",
			`PATH="$hook:$PATH" task desktop:build:darwin:universal`, "task desktop:build:darwin:universal", "[probe]"},
		{"a desktop build task names the tag", "Taskfile.yml",
			"wails build -tags desktop -platform darwin/universal", "wails build -tags desktop,iterion_exact -platform darwin/universal", "[tag]"},
		{"a desktop build task reads its tags from a variable", "Taskfile.yml",
			"wails build -tags desktop,webkit2_41 -platform linux/arm64", `wails build -tags "desktop,webkit2_41,$EXTRA" -platform linux/arm64`, "[tags]"},
		{"the .deb's CLI task reads GOFLAGS from a variable", "Taskfile.yml",
			"      GOOS: linux\n      GOARCH: arm64\n", "      GOOS: linux\n      GOARCH: arm64\n      GOFLAGS: \"{{.EXTRA}}\"\n", "[goflags]"},
		{"a non-binary upload uploads the binary it builds", ".github/workflows/a11y-advisory.yml",
			"            /tmp/tmp.*/*.err\n", "            /tmp/tmp.*/*.err\n            iterion\n", "[unclassified]"},
		{"release.yml swallows a refused probe with || true", ".github/workflows/release.yml",
			`run: sh scripts/ci/exact-tag-probe.sh "${BIN}"` + "\n", `run: sh scripts/ci/exact-tag-probe.sh "${BIN}" || true` + "\n", "[probe]"},
		{"desktop-release.yml probes a command substitution", ".github/workflows/desktop-release.yml",
			`sh scripts/ci/exact-tag-probe.sh "build/bin/${ARTIFACT_NAME}"`, `sh scripts/ci/exact-tag-probe.sh "$(command -v go)"`, "[probe]"},
		{"release.yml's probe step continues on error", ".github/workflows/release.yml",
			"      - name: Probe the binary's build tags\n        shell: bash\n", "      - name: Probe the binary's build tags\n        continue-on-error: true\n        shell: bash\n", "[probe]"},
		{"release.yml's probe step runs under a shell without -e", ".github/workflows/release.yml",
			"      - name: Probe the binary's build tags\n        shell: bash\n", "      - name: Probe the binary's build tags\n        shell: bash {0}\n", "[probe]"},
		{"desktop-release.yml's probe step turns errexit off", ".github/workflows/desktop-release.yml",
			"          set -euo pipefail\n          case \"$GOOS_GOARCH\" in\n            linux/*)\n              sh scripts", "          set +e\n          case \"$GOOS_GOARCH\" in\n            linux/*)\n              sh scripts", "[probe]"},
		{"release.yml builds a second binary its probe does not name", ".github/workflows/release.yml",
			`-o "${OUTPUT}" ./cmd/iterion` + "\n", `-o "${OUTPUT}" ./cmd/iterion` + "\n          go build -mod=vendor -trimpath -o \"${OUTPUT}-guest\" ./cmd/iterion-execenv-guest\n", "[probe]"},
		{"release.yml go installs iterion after the probe", ".github/workflows/release.yml",
			"      # ─── Supply-chain attestation", "      - name: Rebuild\n        run: GOBIN=$PWD go install ./cmd/iterion\n\n      # ─── Supply-chain attestation", "[probe]"},
		{"desktop-release.yml drops the two-slice threshold", ".github/workflows/desktop-release.yml",
			`if [ "${probed:-0}" -lt 2 ]; then`, `if [ "${probed:-0}" -lt 0 ]; then`, "[probe]"},
		{"the Dockerfile rebuilds the binary in a heredoc after the probe", "Dockerfile",
			"\nEXACT_TAG_PROBE\n", "\nEXACT_TAG_PROBE\nRUN <<EOF\ngo build -o /out/iterion ./cmd/iterion\nEOF\n", "[probe]"},
		{"the Dockerfile copies the binary from another image", "Dockerfile",
			"COPY --from=go-builder /out/iterion /usr/local/bin/iterion", "COPY --from=ghcr.io/someone/iterion:edge /usr/local/bin/iterion /usr/local/bin/iterion", "[image]"},
		{"the Dockerfile sets GOFLAGS in the legacy ENV form", "Dockerfile",
			`ENV CGO_ENABLED=0 GOFLAGS="-mod=vendor -trimpath"`, "ENV CGO_ENABLED=0\nENV GOFLAGS -mod=vendor -trimpath -tags=othertag", "[goflags]"},
		{"runner-image.yml names the iterion image's owner from a variable", ".github/workflows/runner-image.yml",
			"ITERION_IMAGE=ghcr.io/${{ needs.prep.outputs.owner_lc }}/iterion:edge", "ITERION_IMAGE=ghcr.io/${{ vars.ITERION_OWNER }}/iterion:edge", "[build-arg]"},
		{"the .deb's CLI task computes GOFLAGS", "Taskfile.yml",
			"      GOOS: linux\n      GOARCH: arm64\n", "      GOOS: linux\n      GOARCH: arm64\n      GOFLAGS:\n        sh: cat ci/goflags.txt\n", "[goflags]"},
		{"ci-runner-image.yml builds through a command this guard cannot resolve", ".github/workflows/ci-runner-image.yml",
			`run: docker build --pull --tag "$CI_RUNNER_IMAGE"`, `run: make image TAG="$CI_RUNNER_IMAGE"`, "[image]"},
		{"a build-only workflow gains a write token", ".github/workflows/execenv-qualification.yml",
			"permissions:\n  contents: read\n", "permissions:\n  contents: read\n  id-token: write\n", "[token]"},
		{"a build-only workflow reads a secret", ".github/workflows/execenv-qualification.yml",
			"echo '${{ secrets.GITHUB_TOKEN }}'", "echo '${{ secrets.REGISTRY_PAT }}'", "[token]"},
		{"a build-only workflow uploads", ".github/workflows/execenv-qualification.yml",
			"      - name: Require native architecture\n", "      - uses: actions/upload-artifact@v7\n        with:\n          path: out\n      - name: Require native architecture\n", "[unclassified]"},
		{"release.yml releases through goreleaser", ".github/workflows/release.yml",
			"      - name: Create GitHub release\n", "      - uses: goreleaser/goreleaser-action@v6\n        with:\n          args: release --clean\n\n      - name: Create GitHub release\n", "[ship]"},
		{"release.yml runs a local action after the probe", ".github/workflows/release.yml",
			"      # ─── Supply-chain attestation", "      - name: Build the guest\n        uses: ./.github/actions/build-guest\n\n      # ─── Supply-chain attestation", "[ship]"},
		{"release.yml builds an image", ".github/workflows/release.yml",
			"      # ─── Supply-chain attestation", "      - name: Image\n        run: docker build -t iterion-local .\n\n      # ─── Supply-chain attestation", "[ship]"},
		{"image.yml pushes a ko build", ".github/workflows/image.yml",
			exactImageYmlTail, exactImageYmlTail + "\n  ko:\n    needs: prep\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v7\n      - run: ko build --bare --push ./cmd/iterion\n", "[ship]"},
		{"image.yml pushes through a bake file", ".github/workflows/image.yml",
			exactImageYmlTail, exactImageYmlTail + "\n  bake:\n    needs: prep\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v7\n      - uses: docker/bake-action@v6\n        with:\n          files: docker-bake.hcl\n          push: true\n", "[ship]"},
		{"ci-runner-image.yml compiles the binary its image build copies", ".github/workflows/ci-runner-image.yml",
			"run: docker build --pull --tag", "run: go build -o ci/arc-runner/iterion ./cmd/iterion && docker build --pull --tag", "[ship]"},
		{"a <<- heredoc hides a COPY --from another image", "Dockerfile",
			"COPY --from=go-builder /out/iterion /usr/local/bin/iterion\n", "RUN <<-EOF\n\techo preparing\n\tEOF\nCOPY --from=ghcr.io/someone/iterion:edge /usr/local/bin/iterion /usr/local/bin/iterion\n", "[image] reads --from=ghcr.io/someone/iterion:edge"},
		{"a heredoc never ends", "Dockerfile",
			"COPY --from=go-builder /out/iterion /usr/local/bin/iterion\n", "COPY --from=go-builder /out/iterion /usr/local/bin/iterion\nRUN <<NEVER_ENDS\necho preparing\n", "[image] heredoc <<NEVER_ENDS never ends"},
	}
	for _, r := range routes {
		t.Run(r.name, func(t *testing.T) {
			root, _ := exactSourceCopy(t)
			exactEdit(t, root, r.rel, r.old, r.replacement)
			exactExpectFinding(t, root, r.rel, r.rule)
		})
	}

	t.Run("the Dockerfile starts a stage FROM another image and copies its binary", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		exactEdit(t, root, "Dockerfile", "\nFROM debian:12-slim@", "\nFROM ghcr.io/someone/iterion:edge AS prebuilt\n\nFROM debian:12-slim@")
		exactEdit(t, root, "Dockerfile", "COPY --from=go-builder /out/iterion /usr/local/bin/iterion", "COPY --from=prebuilt /usr/local/bin/iterion /usr/local/bin/iterion")
		exactExpectFinding(t, root, "Dockerfile", "[image] stage FROM ghcr.io/someone/iterion:edge")
	})
	t.Run("a lowercase from ${ITERION_IMAGE} defaults to another image", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		exactEdit(t, root, "Dockerfile.runner-devbox", "\nARG ITERION_IMAGE=ghcr.io/socialgouv/iterion:", "\nARG ITERION_IMAGE=ghcr.io/someone/iterion:")
		exactEdit(t, root, "Dockerfile.runner-devbox", "FROM ${ITERION_IMAGE} AS iterion-bin", "from ${ITERION_IMAGE} AS iterion-bin")
		exactExpectFinding(t, root, "Dockerfile.runner-devbox", "[image] stage FROM ${ITERION_IMAGE} defaults to")
	})
	t.Run("a new uploading workflow is unclassified", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		rel := exactWorkflowDir + "/publish-thing.yml"
		writeFiles(t, root, map[string]string{rel: "name: publish\non: push\njobs:\n  ship:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go build -o thing ./cmd/iterion\n      - uses: actions/upload-artifact@v7\n        with:\n          path: thing\n"})
		exactExpectFinding(t, root, rel, "[unclassified]")
	})
	t.Run("a new workflow calling the image build is unclassified", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		rel := exactWorkflowDir + "/another-image.yml"
		writeFiles(t, root, map[string]string{rel: "name: img\non: push\njobs:\n  build:\n    uses: ./.github/workflows/_build-image.yml\n    with:\n      image-name: x\n      routing-name: x\n      context: .\n      file: Dockerfile\n      is-pr: false\n"})
		exactExpectFinding(t, root, rel, "[unclassified]")
	})

	newWorkflows := []struct{ name, body string }{
		{"pushes with docker buildx build --push", "      - run: docker buildx build --push -t ghcr.io/socialgouv/iterion:x .\n"},
		{"pushes with podman", "      - run: podman push ghcr.io/socialgouv/iterion:x\n"},
		{"uploads a release asset with curl", "      - run: curl --data-binary @iterion \"https://uploads.github.com/repos/o/r/releases/1/assets?name=iterion\"\n"},
		{"uploads through a differently cased action name", "      - uses: Actions/Upload-Artifact@v7\n        with:\n          path: iterion\n"},
		{"runs a docker:// action", "      - uses: docker://goreleaser/goreleaser:latest\n"},
		{"runs a local action", "      - uses: ./.github/actions/ship\n"},
		{"builds and ships nothing", "      - run: go build -o iterion ./cmd/iterion\n"},
	}
	for _, w := range newWorkflows {
		t.Run("a new workflow that "+w.name+" is unclassified", func(t *testing.T) {
			root, _ := exactSourceCopy(t)
			rel := exactWorkflowDir + "/zz-new.yml"
			writeFiles(t, root, map[string]string{rel: "name: new\non: push\njobs:\n  ship:\n    runs-on: ubuntu-latest\n    steps:\n" + w.body})
			exactExpectFinding(t, root, rel, "[unclassified]")
		})
	}
	t.Run("a new workflow calling another repository's reusable workflow is unclassified", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		rel := exactWorkflowDir + "/zz-new.yml"
		writeFiles(t, root, map[string]string{rel: "name: new\non: push\njobs:\n  ship:\n    uses: SocialGouv/workflows/.github/workflows/release-binary.yml@v1\n"})
		exactExpectFinding(t, root, rel, "[unclassified]")
	})
	t.Run("an image workflow builds a tagged Dockerfile through buildx", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		exactEdit(t, root, exactWorkflowDir+"/ci-runner-image.yml", "run: docker build --pull --tag", "run: docker buildx build --load --pull --tag")
		exactInjectGOFLAGS(t, root, "ci/arc-runner/Dockerfile", "dockerfile")
		exactExpectFinding(t, root, "ci/arc-runner/Dockerfile", "[goflags]")
	})
	t.Run("an image workflow names its Dockerfile with --file=", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		exactEdit(t, root, exactWorkflowDir+"/ci-runner-image.yml", "run: docker build --pull --tag", "run: docker build --file=ci/arc-runner/Dockerfile.exact --pull --tag")
		writeFiles(t, root, map[string]string{"ci/arc-runner/Dockerfile.exact": "FROM scratch\nENV GOFLAGS=-tags=iterion_exact\n"})
		exactExpectFinding(t, root, "ci/arc-runner/Dockerfile.exact", "[goflags]")
	})

	t.Run("the tag where no shipped build reads it stays green", func(t *testing.T) {
		root, _ := exactSourceCopy(t)
		exactEdit(t, root, exactWorkflowDir+"/tests.yml", "\njobs:\n", "\nenv:\n  GOFLAGS: -tags=iterion_exact\njobs:\n")
		exactEdit(t, root, "Taskfile.yml", "go test -tags live -count=1 -run '^$' ./...", "go test -tags live,iterion_exact -count=1 -run '^$' ./...")
		if findings, _ := exactSourceFindings(t, root); len(findings) > 0 {
			t.Fatalf("the guard reached a build no release ships:\n%s", strings.Join(findings, "\n"))
		}
	})
}
