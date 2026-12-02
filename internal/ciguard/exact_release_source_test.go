package ciguard

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"gopkg.in/yaml.v3"
)

// The source half of ADR-181 D1's release guards: no build that ships a
// binary or an image can be handed the iterion_exact tag. The artifact half
// is scripts/ci/exact-tag-probe.sh (exact_release_probe_test.go); this file
// also pins where every shipped build runs it.

const (
	exactTag                = "iterion_exact"
	exactProbeScript        = "scripts/ci/exact-tag-probe.sh"
	exactProbeHeredocMarker = "EXACT_TAG_PROBE"
	exactWorkflowDir        = ".github/workflows"
)

// exactAllowedBuildTags are the only tags a shipped build may name: the
// desktop wrapper's. A tag outside this set — or one read from a variable —
// is a finding, so a new tag reaches a release only through this list.
var exactAllowedBuildTags = map[string]bool{"desktop": true, "webkit2_41": true}

// exactImageBuildArgs are the only build ARGs a workflow hands an image
// build. GOFLAGS or a tags ARG would carry build tags past every literal
// check; a new ARG reaches an image build only through this list.
var exactImageBuildArgs = map[string]bool{"VERSION": true, "COMMIT": true, "BASE": true, "ITERION_IMAGE": true}

// exactBaseImages are the only external images a Dockerfile stage may start
// FROM, by repository: upstream toolchains and runtimes, none of which ships
// an iterion binary. A stage FROM another image could hand the image a binary
// no probe built, through a COPY --from of its alias or as the final stage's
// own content; a new base reaches an image build only through this list.
// `${ITERION_IMAGE}` (its default held by its own rule) and `${BASE}` (the
// sandbox chain's base, a build-arg) are the variables a FROM may name.
var exactBaseImages = map[string]bool{
	"scratch": true, "node": true, "golang": true, "debian": true,
	"jetpackio/devbox": true, "ghcr.io/actions/actions-runner": true,
	"${ITERION_IMAGE}": true, "${BASE}": true,
}

// exactImageRepository strips an image reference's digest and tag.
func exactImageRepository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}

// The workflows that upload, push, publish or build anything, each with what
// this guard holds it to. TestNoReleaseBuildCanBeHandedTheExactTag derives
// that set from the files — a ship marker, an opaque step (a docker:// or
// local action, another repository's reusable workflow) or a build command —
// and requires it to equal the union of these four maps, so a new workflow
// that ships or builds is red until it is classified.
var (
	// exactBinaryWorkflows build Go binaries and ship them: every build step
	// is followed by the probe.
	exactBinaryWorkflows = map[string]string{
		"release.yml":         "the CLI release binaries, attached to the GitHub release",
		"desktop-release.yml": "the desktop binaries and the .deb's CLI, attached to the GitHub release",
	}
	// exactImageWorkflows build and push images: every Dockerfile they build
	// is held to the Dockerfile rules.
	exactImageWorkflows = map[string]string{
		"_build-image.yml":    "the reusable image build every image workflow calls",
		"_finalize.yml":       "the sandbox finalize images, which copy the binary from the iterion image",
		"image.yml":           "the iterion server image, where the binary is built",
		"runner-image.yml":    "the devbox runner image, which copies the binary from the iterion image",
		"release-images.yml":  "the release runner and sandbox images",
		"sandbox-images.yml":  "the sandbox base and finalize images",
		"ci-runner-image.yml": "the ARC CI runner image, which carries no iterion binary",
	}
	// exactNonBinaryUploads upload something that is not a shipped binary.
	// They may carry no release or image marker, and no path they upload may
	// name a binary they build.
	exactNonBinaryUploads = map[string]string{
		"docs.yml":                "the documentation site, HTML only",
		"a11y-advisory.yml":       "audit JSON reports; the binary it builds stays on the runner",
		"studio-e2e-advisory.yml": "the Playwright report; the binary it builds stays on the runner",
		"tests.yml":               "test-capability reports",
	}
	// exactBuildOnlyWorkflows build binaries or images and ship nothing.
	// They may carry no ship or opaque marker, must declare their token
	// permissions with no write grant, and may read no secret but
	// GITHUB_TOKEN: what they build has no way out of the run.
	exactBuildOnlyWorkflows = map[string]string{
		"execenv-qualification.yml": "builds the execenv qualification images and runs them on the runner",
	}
)

// exactAccountedShips lists, per binary or image workflow, the only ship
// markers it may carry: each is a route this guard reads — an upload of the
// binaries its probed builds write, an image build of a Dockerfile it
// resolves, a call to a classified local reusable workflow. Any other marker
// (goreleaser, ko, a bake file, a docker:// or local action, another
// repository's reusable workflow) builds or ships where neither the probe nor
// the Dockerfile rules reach, so it is a finding until accounted here.
var exactAccountedShips = map[string][]string{
	"release.yml":         {"uses actions/upload-artifact", "uses softprops/action-gh-release", "runs helm push"},
	"desktop-release.yml": {"uses actions/upload-artifact", "uses softprops/action-gh-release"},
	"_build-image.yml":    {"uses SocialGouv/buildkit-operator", "uses docker/build-push-action", "runs imagetools create", "runs buildx bake"},
	"_finalize.yml":       {"calls _build-image.yml"},
	"image.yml":           {"calls _build-image.yml"},
	"runner-image.yml":    {"calls _build-image.yml"},
	"release-images.yml":  {"calls _build-image.yml", "calls _finalize.yml"},
	"sandbox-images.yml":  {"calls _build-image.yml", "calls _finalize.yml"},
	"ci-runner-image.yml": {"uses actions/upload-artifact", "runs docker push"},
}

// exactAccountedUploads lists, per binary workflow, the upload-artifact paths
// it may upload besides the binaries its probe reads and their sidecars
// (binaryWorkflowFindings): files that are no binary, or packages made from
// the probed binaries.
var exactAccountedUploads = map[string][]string{
	"release.yml": {"iterion-sbom.spdx.json", "iterion-sbom.cdx.json"},
	// The desktop packages, their tarball, .deb and signatures, named after
	// the matrix artifact: the steps after the probes make them from the
	// probed desktop binary and CLI.
	"desktop-release.yml": {"${{ matrix.artifact_name }}*"},
}

// exactEnvUpload is an upload path naming a binary through the env context,
// or one of its sidecars.
var exactEnvUpload = regexp.MustCompile(`^\$\{\{\s*env\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}(?:\.sha256|\.sig|\.pem)?$`)

// exactExtraSources are build sources ADR-181 D1 names that no workflow
// reaches through a parsed step: scripts/build.sh runs from release-it's
// after:bump hook (.release-it.mjs) inside version.yml's release cut.
var exactExtraSources = []string{"scripts/build.sh"}

// Upload and push markers. A step `uses:` one of these actions (GitHub
// resolves the name case-insensitively), or runs one of these commands, ships
// something out of the run; so does an image build that pushes.
var (
	exactShipActions = []string{
		"actions/upload-artifact@", "actions/upload-pages-artifact@", "actions/deploy-pages@",
		"softprops/action-gh-release@", "ncipollo/release-action@", "svenstaro/upload-release-action@",
		"goreleaser/goreleaser-action@", "docker/build-push-action@", "docker/bake-action@",
		"SocialGouv/buildkit-operator@", "redhat-actions/push-to-registry@",
	}
	exactShipCommand = regexp.MustCompile(`(?i)\b(?:docker\s+(?:image\s+)?push|(?:podman|buildah)\s+(?:image\s+)?push|imagetools\s+create|buildx\s+bake|helm\s+push|gh\s+release\s+(?:create|upload)|oras\s+push|crane\s+(?:push|copy|append)|skopeo\s+copy|ko\s+(?:build|publish|resolve|apply)|goreleaser|npm\s+publish)\b|uploads\.github\.com|/releases/\S*/assets|--upload-file\b|\bcurl\b.*\s-T\s`)
	exactBuildPushes = regexp.MustCompile(`--push\b|push=true|type=registry`)
	// exactUploadOnlyActions are the only markers a non-binary upload may carry.
	exactUploadOnlyActions = []string{"actions/upload-artifact@", "actions/upload-pages-artifact@", "actions/deploy-pages@"}
)

// exactGoCLI is a go or wails command up to its subcommand: go takes -C
// (change directory) before it, spelled -C or --C, with = or a space.
const exactGoCLI = `\b(?:go|wails)(?:\s+--?C(?:=|\s+)\S+)?\s+`

var (
	exactGoCommand = regexp.MustCompile(exactGoCLI + `(?:build|install|run|test|vet|generate|dev)\b`)
	exactGoBuild   = regexp.MustCompile(exactGoCLI + `build\b`)
	// exactGoInstall captures go install's arguments, up to the next shell
	// list operator, pipe, closing parenthesis or comment; an iterion target
	// is a build.
	exactGoInstall = regexp.MustCompile(exactGoCLI + `install\b([^;&|)#]*)`)
	// exactImageBuild is an image build by any of the CLIs a runner carries.
	exactImageBuild = regexp.MustCompile(`\b(?:docker|podman|buildah)\s+(?:buildx\s+|image\s+)?(?:build|bud)\b`)
	// exactProbeCall is the one form a probe step runs the probe in: a plain
	// command whose failure fails the step — no list operator, no pipe, no
	// command substitution among its arguments (exactProbeStepFindings also
	// refuses `$(`).
	exactProbeCall    = regexp.MustCompile(`^\s*sh\s+` + regexp.QuoteMeta(exactProbeScript) + "((?:\\s+[^\\s|;&`]+)+)\\s*$")
	exactTagsOperand  = regexp.MustCompile(`(?:^|\s)--?tags(?:=|\s+)("[^"]*"|'[^']*'|\S+)`)
	exactGoflagsValue = regexp.MustCompile(`\bGOFLAGS=("[^"]*"|'[^']*'|\S*)`)
	exactOutputFlag   = regexp.MustCompile(`(?:^|\s)-o\s+("[^"]*"|'[^']*'|\S+)`)
	exactTaskCall     = regexp.MustCompile(`(?:^|[\s;&|(])task\s+"?([A-Za-z0-9_.:${}][A-Za-z0-9_.:${}-]*)"?`)
	exactTaskVar      = regexp.MustCompile(`\\\$\\\{[A-Za-z_][A-Za-z0-9_]*\\\}`)
	// exactFrom captures a FROM's image and its stage alias.
	exactFrom         = regexp.MustCompile(`(?i)^FROM\s+(?:--\S+\s+)*(\S+)(?:\s+AS\s+(\S+))?\s*$`)
	exactProbeRun     = regexp.MustCompile(`^RUN\s+sh\s+-s\s+--\s+(.+?)\s+<<'` + exactProbeHeredocMarker + `'$`)
	exactArgFeedsTags = regexp.MustCompile(`(?i)goflags|tags`)
	// exactIterionImage is the iterion image an ITERION_IMAGE build-arg may
	// name: its owner is the lowercased github.repository_owner every image
	// workflow derives, never a variable this guard cannot read.
	exactIterionImage  = regexp.MustCompile(`^ghcr\.io/\$\{\{\s*(?:needs\.prep\.outputs\.owner_lc|inputs\.owner_lc)\s*\}\}/iterion:.+$`)
	exactEnvGoflagsOld = regexp.MustCompile(`(?i)^ENV\s+GOFLAGS\s+(.*)$`)
	exactErrexitOff    = regexp.MustCompile(`\bset\s+(?:\+[A-Za-z]*e|\+o\s+errexit\b)`)
	exactBareVar       = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)`)
	exactSecretRef     = regexp.MustCompile(`\bsecrets\b(\.[A-Za-z_][A-Za-z0-9_]*|\[[^\]]*\]|:\s*inherit)?`)
	// exactCopyFrom is a COPY --from or a RUN --mount from: BuildKit reads
	// mount keys case-insensitively.
	exactCopyFrom     = regexp.MustCompile(`(?i)--(?:from=|mount=\S*\bfrom=)("[^"]*"|[^\s,]+)`)
	exactGithubEnvSet = regexp.MustCompile(`^\s*echo\s+"([A-Za-z_][A-Za-z0-9_]*)=([^"]*)"\s*>>\s*"?\$\{?GITHUB_ENV\}?"?\s*$`)
)

type exactStep struct {
	Name            string         `yaml:"name"`
	Uses            string         `yaml:"uses"`
	If              string         `yaml:"if"`
	Shell           string         `yaml:"shell"`
	Run             string         `yaml:"run"`
	ContinueOnError yaml.Node      `yaml:"continue-on-error"`
	Env             map[string]any `yaml:"env"`
	With            map[string]any `yaml:"with"`
}

type exactJob struct {
	Uses            string         `yaml:"uses"`
	If              string         `yaml:"if"`
	ContinueOnError yaml.Node      `yaml:"continue-on-error"`
	Permissions     yaml.Node      `yaml:"permissions"`
	Env             map[string]any `yaml:"env"`
	With            map[string]any `yaml:"with"`
	Steps           []exactStep    `yaml:"steps"`
}

type exactWorkflow struct {
	Permissions yaml.Node           `yaml:"permissions"`
	Env         map[string]any      `yaml:"env"`
	Jobs        map[string]exactJob `yaml:"jobs"`
}

// exactTree is what the guard reads from one repository root.
type exactTree struct {
	root      string
	workflows map[string]exactWorkflow // by base name
	texts     map[string]string        // workflow base name → raw text
	taskfile  exactTaskfile
}

type exactTaskfile struct {
	Includes yaml.Node            `yaml:"includes"`
	Env      yaml.Node            `yaml:"env"`
	Vars     yaml.Node            `yaml:"vars"`
	Tasks    map[string]yaml.Node `yaml:"tasks"`
}

type exactTask struct {
	Dir  string      `yaml:"dir"`
	Cmds []yaml.Node `yaml:"cmds"`
	Deps []yaml.Node `yaml:"deps"`
}

func readExactTree(t *testing.T, root string) exactTree {
	t.Helper()
	tree := exactTree{root: root, workflows: map[string]exactWorkflow{}, texts: map[string]string{}}
	entries, err := os.ReadDir(filepath.Join(root, exactWorkflowDir))
	if err != nil {
		t.Fatalf("read %s: %v", exactWorkflowDir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || (!strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml")) {
			continue
		}
		text := string(mustRead(t, filepath.Join(root, exactWorkflowDir, name)))
		var wf exactWorkflow
		if err := yaml.Unmarshal([]byte(text), &wf); err != nil {
			t.Fatalf("parse %s/%s: %v", exactWorkflowDir, name, err)
		}
		tree.workflows[name] = wf
		tree.texts[name] = text
	}
	if len(tree.workflows) == 0 {
		t.Fatalf("no workflow under %s — the guard would cover nothing", filepath.Join(root, exactWorkflowDir))
	}
	if err := yaml.Unmarshal(mustRead(t, filepath.Join(root, "Taskfile.yml")), &tree.taskfile); err != nil {
		t.Fatalf("parse Taskfile.yml: %v", err)
	}
	return tree
}

// exactCode drops comment lines and joins backslash continuations: the text
// a shell acts on, one logical line per element. As the shell does, it drops
// the backslash and joins the next line as is, so a word split across lines
// reads whole.
func exactCode(text string) []string {
	var lines []string
	var cur strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if strings.HasSuffix(strings.TrimRight(line, " \t"), `\`) {
			cur.WriteString(strings.TrimSuffix(strings.TrimRight(line, " \t"), `\`))
			continue
		}
		cur.WriteString(line)
		lines = append(lines, cur.String())
		cur.Reset()
	}
	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}
	return lines
}

func exactUnquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

func exactDynamic(v string) bool {
	return strings.Contains(v, "$") || strings.Contains(v, "{{")
}

// exactLineFindings holds one logical line of build source to the tag rules:
// the tag literal nowhere, GOFLAGS literal and tag-free, and every -tags
// operand of a go/wails command a literal list of allowed tags.
func exactLineFindings(where, line string) []string {
	var findings []string
	if strings.Contains(line, exactTag) {
		findings = append(findings, fmt.Sprintf("%s: [tag] names %s in build source: %q", where, exactTag, strings.TrimSpace(line)))
	}
	for _, m := range exactGoflagsValue.FindAllStringSubmatch(line, -1) {
		findings = append(findings, exactGoflagsFindings(where, exactUnquote(m[1]))...)
	}
	if exactGoCommand.MatchString(line) {
		for _, m := range exactTagsOperand.FindAllStringSubmatch(line, -1) {
			findings = append(findings, exactTagListFindings(where, exactUnquote(m[1]))...)
		}
	}
	return findings
}

func exactGoflagsFindings(where, value string) []string {
	switch {
	case exactDynamic(value):
		return []string{fmt.Sprintf("%s: [goflags] GOFLAGS is read from a variable (%q): build tags could ride it past this guard — write it literally", where, value)}
	case strings.Contains(value, "-tags"):
		return []string{fmt.Sprintf("%s: [goflags] GOFLAGS sets build tags (%q): a shipped build names its tags on its command line, from the allowed set", where, value)}
	}
	return nil
}

func exactTagListFindings(where, value string) []string {
	if exactDynamic(value) {
		return []string{fmt.Sprintf("%s: [tags] -tags is read from a variable (%q): a shipped build names its tags literally", where, value)}
	}
	var findings []string
	for _, tag := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' }) {
		if !exactAllowedBuildTags[tag] {
			findings = append(findings, fmt.Sprintf("%s: [tags] -tags names %q, outside the tags a shipped build may carry (%v)", where, tag, slices.Sorted(maps.Keys(exactAllowedBuildTags))))
		}
	}
	return findings
}

// exactEnvFindings holds an env map (workflow, job, step or task level).
func exactEnvFindings(where string, env map[string]any) []string {
	var findings []string
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := fmt.Sprint(env[k])
		if strings.Contains(k, exactTag) || strings.Contains(v, exactTag) {
			findings = append(findings, fmt.Sprintf("%s: [tag] env %s names %s", where, k, exactTag))
		}
		if k == "GOFLAGS" {
			findings = append(findings, exactGoflagsFindings(where+" env GOFLAGS", v)...)
		}
	}
	return findings
}

// exactGoValueFlags are the go install flags that take their value as the
// next word when written without `=`.
var exactGoValueFlags = map[string]bool{
	"C": true, "p": true, "asmflags": true, "buildmode": true, "compiler": true, "gccgoflags": true,
	"gcflags": true, "installsuffix": true, "ldflags": true, "mod": true, "modfile": true,
	"overlay": true, "pgo": true, "pkgdir": true, "tags": true, "toolexec": true, "covermode": true,
	"coverpkg": true, "o": true,
}

// exactIterionInstalls returns the targets of every go install on a line
// that may build iterion. Only a `path@version` target outside
// github.com/SocialGouv is a third-party tool: go installs it apart from the
// main module. Every other target — none (go reads it as `.`, the package of
// the working or -C directory), `all`, a pattern, a local or an unversioned
// path, resolved in the main module's build list — is an iterion build.
func exactIterionInstalls(line string) []string {
	var targets []string
	for _, m := range exactGoInstall.FindAllStringSubmatch(line, -1) {
		words := exactShellWords(m[1])
		named := 0
		for i := 0; i < len(words); i++ {
			word := exactUnquote(words[i])
			if flag, ok := strings.CutPrefix(word, "-"); ok {
				flag = strings.TrimPrefix(flag, "-")
				if !strings.Contains(flag, "=") && exactGoValueFlags[flag] {
					i++
				}
				continue
			}
			named++
			lower := strings.ToLower(word)
			if pkg, _, versioned := strings.Cut(lower, "@"); versioned && !strings.HasPrefix(pkg, "github.com/socialgouv/") {
				continue
			}
			targets = append(targets, word)
		}
		if named == 0 {
			targets = append(targets, ".")
		}
	}
	return targets
}

// exactCompiles reports whether a code line compiles a Go binary: a go or
// wails build, or a go install of an iterion package.
func exactCompiles(line string) bool {
	return exactGoBuild.MatchString(line) || len(exactIterionInstalls(line)) > 0
}

// exactMarkers lists, per workflow, what makes it ship — an upload, push or
// publish, or an opaque step (a docker:// or local action, another
// repository's reusable workflow) whose effect this guard cannot read — and
// what makes it build: a compile or an image build, in its run scripts or in
// the Taskfile tasks they call. A call to a local reusable workflow carries
// the callee's markers.
func (tree exactTree) exactMarkers(t *testing.T) (ships, builds map[string][]string) {
	t.Helper()
	ships, builds = map[string][]string{}, map[string][]string{}
	calls := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(tree.workflows)) {
		wf := tree.workflows[name]
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			if job.Uses != "" {
				if callee, ok := strings.CutPrefix(job.Uses, "./"+exactWorkflowDir+"/"); ok {
					calls[name] = append(calls[name], callee)
				} else {
					ships[name] = append(ships[name], "calls "+job.Uses+", whose steps this guard cannot read")
				}
			}
			for _, step := range job.Steps {
				uses := strings.ToLower(step.Uses)
				for _, prefix := range exactShipActions {
					if strings.HasPrefix(uses, strings.ToLower(prefix)) {
						ships[name] = append(ships[name], "uses "+strings.TrimSuffix(prefix, "@"))
					}
				}
				if strings.HasPrefix(uses, "docker://") || strings.HasPrefix(uses, "./") {
					ships[name] = append(ships[name], "uses "+step.Uses+", whose steps this guard cannot read")
				}
				tasks, _ := tree.taskCalls(exactWorkflowDir+"/"+name, step.Run)
				built := false
				for _, line := range append(exactCode(step.Run), tree.taskClosureCode(t, tasks)...) {
					for _, m := range exactShipCommand.FindAllString(line, -1) {
						ships[name] = append(ships[name], "runs "+strings.TrimSpace(m))
					}
					if exactImageBuild.MatchString(line) && exactBuildPushes.MatchString(line) {
						ships[name] = append(ships[name], "runs an image build that pushes")
					}
					if !built && (exactCompiles(line) || exactImageBuild.MatchString(line)) {
						builds[name] = append(builds[name], strings.TrimSpace(line))
						built = true
					}
				}
			}
		}
	}
	for _, markers := range []map[string][]string{ships, builds} {
		for changed := true; changed; {
			changed = false
			for _, caller := range slices.Sorted(maps.Keys(calls)) {
				for _, callee := range calls[caller] {
					marker := "calls " + callee
					if len(markers[callee]) > 0 && !slices.Contains(markers[caller], marker) {
						markers[caller] = append(markers[caller], marker)
						changed = true
					}
				}
			}
		}
	}
	return ships, builds
}

// classificationFindings requires the set of workflows that ship or build,
// derived from the files, to equal the classified one, both ways, and holds
// each class to what it claims: a non-binary upload or a build-only workflow
// to its markers and token, a binary or image workflow to its accounted ship
// markers, a binary workflow to no image build and an image workflow to no
// compile outside a Dockerfile.
func (tree exactTree) classificationFindings(t *testing.T) []string {
	t.Helper()
	var findings []string
	ships, builds := tree.exactMarkers(t)
	classified := map[string]string{}
	for _, m := range []map[string]string{exactBinaryWorkflows, exactImageWorkflows, exactNonBinaryUploads, exactBuildOnlyWorkflows} {
		for k, v := range m {
			classified[k] = v
		}
	}
	derived := slices.Sorted(maps.Keys(ships))
	derived = append(derived, slices.Collect(maps.Keys(builds))...)
	slices.Sort(derived)
	for _, name := range slices.Compact(derived) {
		if _, ok := classified[name]; ok {
			continue
		}
		var what []string
		if len(ships[name]) > 0 {
			what = append(what, "ships ("+strings.Join(ships[name], ", ")+")")
		}
		if len(builds[name]) > 0 {
			what = append(what, fmt.Sprintf("builds (%q)", builds[name][0]))
		}
		findings = append(findings, fmt.Sprintf("%s/%s: [unclassified] %s and the release guard does not cover it: add it to exactBinaryWorkflows (probe every build), exactImageWorkflows (Dockerfile rules), exactNonBinaryUploads (with why nothing it ships is a binary) or exactBuildOnlyWorkflows (builds, ships nothing)", exactWorkflowDir, name, strings.Join(what, " and ")))
	}
	for _, name := range slices.Sorted(maps.Keys(classified)) {
		_, buildOnly := exactBuildOnlyWorkflows[name]
		_, present := tree.workflows[name]
		switch {
		case !present:
			findings = append(findings, fmt.Sprintf("%s/%s: [stale] classified by the release guard but absent", exactWorkflowDir, name))
		case buildOnly && len(builds[name]) == 0:
			findings = append(findings, fmt.Sprintf("%s/%s: [stale] classified as build-only but builds nothing", exactWorkflowDir, name))
		case !buildOnly && len(ships[name]) == 0:
			findings = append(findings, fmt.Sprintf("%s/%s: [stale] classified by the release guard but uploads and pushes nothing", exactWorkflowDir, name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(exactNonBinaryUploads)) {
		for _, m := range ships[name] {
			uploadOnly := false
			for _, prefix := range exactUploadOnlyActions {
				uploadOnly = uploadOnly || m == "uses "+strings.TrimSuffix(prefix, "@")
			}
			if !uploadOnly {
				findings = append(findings, fmt.Sprintf("%s/%s: [unclassified] classified as a non-binary upload but %s — it releases or pushes: classify it as a binary or image workflow", exactWorkflowDir, name, m))
			}
		}
		findings = append(findings, tree.uploadedBinaryFindings(name)...)
		findings = append(findings, tree.tokenFindings(name, false)...)
	}
	for _, name := range slices.Sorted(maps.Keys(exactBuildOnlyWorkflows)) {
		for _, m := range ships[name] {
			findings = append(findings, fmt.Sprintf("%s/%s: [unclassified] classified as build-only but %s: classify it as a binary, image or non-binary upload workflow", exactWorkflowDir, name, m))
		}
		findings = append(findings, tree.tokenFindings(name, true)...)
	}
	for _, name := range slices.Sorted(maps.Keys(classified)) {
		_, binary := exactBinaryWorkflows[name]
		_, image := exactImageWorkflows[name]
		if !binary && !image {
			continue
		}
		where := exactWorkflowDir + "/" + name
		for _, m := range ships[name] {
			if !slices.Contains(exactAccountedShips[name], m) {
				findings = append(findings, fmt.Sprintf("%s: [ship] %s, a route neither the probe nor the Dockerfile rules read: what it builds ships unchecked (accounted: %q)", where, m, exactAccountedShips[name]))
			}
		}
		compiles, images := tree.exactBuildLines(t, name)
		if binary {
			for _, line := range images {
				findings = append(findings, fmt.Sprintf("%s: [ship] builds an image (%q): a binary workflow ships probed binaries, and no Dockerfile rule reads this build", where, line))
			}
		}
		if image {
			for _, line := range compiles {
				findings = append(findings, fmt.Sprintf("%s: [ship] compiles in a run step (%q): an image workflow builds binaries only inside a Dockerfile it resolves, where the probe runs", where, line))
			}
		}
	}
	return findings
}

// exactBuildLines returns the compile and image-build lines of a workflow's
// run steps and of the Taskfile tasks they call.
func (tree exactTree) exactBuildLines(t *testing.T, name string) (compiles, images []string) {
	t.Helper()
	wf := tree.workflows[name]
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		for _, step := range wf.Jobs[jobName].Steps {
			tasks, _ := tree.taskCalls(exactWorkflowDir+"/"+name, step.Run)
			for _, line := range append(exactCode(step.Run), tree.taskClosureCode(t, tasks)...) {
				if exactCompiles(line) {
					compiles = append(compiles, strings.TrimSpace(line))
				}
				if exactImageBuild.MatchString(line) {
					images = append(images, strings.TrimSpace(line))
				}
			}
		}
	}
	return compiles, images
}

// exactTokenWrites lists the write grants of a permissions block.
func exactTokenWrites(n yaml.Node) []string {
	var grants []string
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value != "read-all" {
			grants = append(grants, n.Value)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i+1].Value != "read" && n.Content[i+1].Value != "none" {
				grants = append(grants, n.Content[i].Value+": "+n.Content[i+1].Value)
			}
		}
	}
	return grants
}

// tokenFindings holds what a workflow that ships no binary may write with:
// its permissions are declared (an undeclared token gets the repository's
// default, which may grant write); a non-binary upload grants no contents or
// packages write, nor write-all; a build-only workflow grants no write at all
// and reads no secret but GITHUB_TOKEN.
func (tree exactTree) tokenFindings(name string, buildOnly bool) []string {
	where := exactWorkflowDir + "/" + name
	wf := tree.workflows[name]
	var findings []string
	declared := wf.Permissions.Kind != 0
	if !declared {
		declared = len(wf.Jobs) > 0
		for _, job := range wf.Jobs {
			declared = declared && job.Permissions.Kind != 0
		}
	}
	if !declared {
		findings = append(findings, fmt.Sprintf("%s: [token] declares no permissions: its token gets the repository default, which may grant the write it would ship with", where))
	}
	grants := exactTokenWrites(wf.Permissions)
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		grants = append(grants, exactTokenWrites(wf.Jobs[jobName].Permissions)...)
	}
	for _, g := range grants {
		scope, _, _ := strings.Cut(g, ":")
		if buildOnly || scope == "contents" || scope == "packages" || g == "write-all" {
			findings = append(findings, fmt.Sprintf("%s: [token] grants %q: what it builds could leave the run with that token", where, g))
		}
	}
	if buildOnly {
		for _, line := range exactCode(tree.texts[name]) {
			for _, m := range exactSecretRef.FindAllStringSubmatch(line, -1) {
				if m[1] != ".GITHUB_TOKEN" {
					findings = append(findings, fmt.Sprintf("%s: [token] reads secrets%s: a credential what it builds could leave the run with", where, m[1]))
				}
			}
		}
	}
	return findings
}

// uploadedBinaryFindings refuses a non-binary upload whose upload paths name
// a binary the same workflow builds.
func (tree exactTree) uploadedBinaryFindings(name string) []string {
	wf := tree.workflows[name]
	var outputs, paths []string
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		for _, step := range wf.Jobs[jobName].Steps {
			for _, line := range exactCode(step.Run) {
				if exactGoBuild.MatchString(line) {
					for _, m := range exactOutputFlag.FindAllStringSubmatch(line, -1) {
						outputs = append(outputs, exactUnquote(m[1]))
					}
				}
			}
			if p, ok := step.With["path"].(string); ok {
				for _, line := range strings.Split(p, "\n") {
					if line = strings.TrimSpace(line); line != "" {
						paths = append(paths, line)
					}
				}
			}
		}
	}
	var findings []string
	for _, out := range outputs {
		for _, p := range paths {
			matched, _ := path.Match(p, out)
			baseMatched, _ := path.Match(path.Base(p), path.Base(out))
			if matched || baseMatched || strings.HasPrefix(out, strings.TrimSuffix(p, "/")+"/") {
				findings = append(findings, fmt.Sprintf("%s/%s: [unclassified] classified as a non-binary upload but uploads %q, which matches the binary it builds (%q)", exactWorkflowDir, name, p, out))
			}
		}
	}
	return findings
}

// workflowFindings holds a binary or image workflow's text, its steps' run
// scripts as YAML decodes them (where a continuation joins lines as the
// shell does) and its env maps.
func (tree exactTree) workflowFindings(name string) []string {
	where := exactWorkflowDir + "/" + name
	var findings []string
	for i, line := range exactCode(tree.texts[name]) {
		findings = append(findings, exactLineFindings(fmt.Sprintf("%s:%d", where, i+1), line)...)
	}
	wf := tree.workflows[name]
	findings = append(findings, exactEnvFindings(where, wf.Env)...)
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		job := wf.Jobs[jobName]
		findings = append(findings, exactEnvFindings(where+" job "+jobName, job.Env)...)
		for _, step := range job.Steps {
			stepWhere := fmt.Sprintf("%s job %s step %q", where, jobName, step.Name)
			findings = append(findings, exactEnvFindings(stepWhere, step.Env)...)
			for _, line := range exactCode(step.Run) {
				findings = append(findings, exactLineFindings(stepWhere, line)...)
			}
		}
	}
	return findings
}

// taskCalls returns the Taskfile tasks a run script calls, a `${VAR}` in a
// name matching any task name segment.
func (tree exactTree) taskCalls(where, run string) ([]string, []string) {
	var tasks, findings []string
	for _, line := range exactCode(run) {
		for _, m := range exactTaskCall.FindAllStringSubmatch(line, -1) {
			name := m[1]
			if !strings.Contains(name, "$") {
				if _, ok := tree.taskfile.Tasks[name]; !ok {
					findings = append(findings, fmt.Sprintf("%s: [task] calls task %q, which Taskfile.yml does not define", where, name))
					continue
				}
				tasks = append(tasks, name)
				continue
			}
			re := regexp.MustCompile("^" + exactTaskVar.ReplaceAllString(regexp.QuoteMeta(name), "[^:]+") + "$")
			var matched []string
			for task := range tree.taskfile.Tasks {
				if re.MatchString(task) {
					matched = append(matched, task)
				}
			}
			if len(matched) == 0 {
				findings = append(findings, fmt.Sprintf("%s: [task] calls task %q, which matches no Taskfile.yml task", where, name))
			}
			tasks = append(tasks, matched...)
		}
	}
	slices.Sort(tasks)
	return slices.Compact(tasks), findings
}

// taskClosureOf walks deps and cmds task calls from roots.
func (tree exactTree) taskClosureOf(t *testing.T, roots []string) (map[string]exactTask, []string) {
	t.Helper()
	closure := map[string]exactTask{}
	var findings []string
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if _, seen := closure[name]; seen {
			continue
		}
		node, ok := tree.taskfile.Tasks[name]
		if !ok {
			findings = append(findings, fmt.Sprintf("Taskfile.yml: [task] %q is called by a shipped build and not defined", name))
			continue
		}
		var task exactTask
		if err := node.Decode(&task); err != nil {
			t.Fatalf("decode Taskfile.yml task %q: %v", name, err)
		}
		closure[name] = task
		for _, dep := range task.Deps {
			if called, ok := taskCallName(t, name, dep, true); ok {
				queue = append(queue, called)
			}
		}
		for _, cmd := range task.Cmds {
			if called, ok := taskCallName(t, name, cmd, false); ok {
				queue = append(queue, called)
			}
		}
	}
	return closure, findings
}

// taskClosureCode returns the code lines of every task in the closure of
// roots: what those tasks run.
func (tree exactTree) taskClosureCode(t *testing.T, roots []string) []string {
	t.Helper()
	closure, _ := tree.taskClosureOf(t, roots)
	var code []string
	for _, name := range slices.Sorted(maps.Keys(closure)) {
		text, err := yaml.Marshal(tree.taskfile.Tasks[name])
		if err != nil {
			t.Fatal(err)
		}
		code = append(code, exactCode(string(text))...)
	}
	return code
}

// taskfileFindings holds the task closure every shipped build calls, and the
// Taskfile's global env and vars, which reach every task. A task no shipped
// build calls (the iterion_exact qualification lane) is not this guard's.
func (tree exactTree) taskfileFindings(t *testing.T, roots []string) (findings []string, wailsDirs []string) {
	t.Helper()
	if tree.taskfile.Includes.Kind != 0 {
		findings = append(findings, "Taskfile.yml: [task] declares includes: the shipped builds' task closure would be walked without the included files")
	}
	for key, node := range map[string]*yaml.Node{"env": &tree.taskfile.Env, "vars": &tree.taskfile.Vars} {
		if node.Kind == 0 {
			continue
		}
		text, err := yaml.Marshal(node)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range exactCode(string(text)) {
			findings = append(findings, exactLineFindings("Taskfile.yml global "+key, line)...)
			if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && strings.TrimSpace(k) == "GOFLAGS" {
				findings = append(findings, exactTaskGoflagsFindings("Taskfile.yml global "+key+" GOFLAGS", v)...)
			}
		}
	}
	closure, closureFindings := tree.taskClosureOf(t, roots)
	findings = append(findings, closureFindings...)
	for _, name := range slices.Sorted(maps.Keys(closure)) {
		text, err := yaml.Marshal(tree.taskfile.Tasks[name])
		if err != nil {
			t.Fatal(err)
		}
		wails := false
		for _, line := range exactCode(string(text)) {
			findings = append(findings, exactLineFindings("Taskfile.yml task "+name, line)...)
			if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && strings.TrimSpace(k) == "GOFLAGS" {
				findings = append(findings, exactTaskGoflagsFindings("Taskfile.yml task "+name+" env GOFLAGS", v)...)
			}
			wails = wails || regexp.MustCompile(`\bwails\s+build\b`).MatchString(line)
		}
		if wails {
			wailsDirs = append(wailsDirs, closure[name].Dir)
		}
	}
	slices.Sort(wailsDirs)
	return findings, slices.Compact(wailsDirs)
}

// exactTaskGoflagsFindings holds a Taskfile GOFLAGS value, as the text after
// its key on the marshalled line: empty (a block mapping such as `sh:`
// follows) or a flow mapping or sequence is computed where this guard cannot
// read it.
func exactTaskGoflagsFindings(where, raw string) []string {
	v := strings.TrimSpace(raw)
	if v == "" || strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
		return []string{fmt.Sprintf("%s: [goflags] GOFLAGS is not a literal string (%q): its value is computed where this guard cannot read it", where, v)}
	}
	return exactGoflagsFindings(where, exactUnquote(v))
}

// exactWailsFindings holds a wails.json: wails adds its `build:tags` to the build.
func exactWailsFindings(t *testing.T, root, rel string) []string {
	t.Helper()
	raw := mustRead(t, filepath.Join(root, rel))
	var findings []string
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, exactTag) {
			findings = append(findings, fmt.Sprintf("%s:%d: [tag] names %s", rel, i+1, exactTag))
		}
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	if tags, ok := cfg["build:tags"]; ok {
		findings = append(findings, exactTagListFindings(rel+" build:tags", fmt.Sprint(tags))...)
	}
	return findings
}

// binaryWorkflowFindings pins the probe in a binary workflow: the step after
// every step that runs a go or wails build runs the probe, under the same
// condition, on every binary the step's own script builds with `go build -o`;
// no step go installs an iterion package; every path an upload-artifact step
// uploads is a binary a probe step reads, given as `${{ env.X }}` for the
// `${X}` it probes, one of its .sha256, .sig or .pem sidecars, or a path
// exactAccountedUploads lists.
func (tree exactTree) binaryWorkflowFindings(t *testing.T, name string) []string {
	t.Helper()
	where := exactWorkflowDir + "/" + name
	wf := tree.workflows[name]
	var findings []string
	builds := 0
	probedArgs := map[string]bool{}
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		job := wf.Jobs[jobName]
		steps := job.Steps
		for i, step := range steps {
			tasks, _ := tree.taskCalls(where, step.Run)
			own := exactCode(step.Run)
			compiles, universal := false, false
			for _, line := range append(slices.Clone(own), tree.taskClosureCode(t, tasks)...) {
				compiles = compiles || exactGoBuild.MatchString(line)
				universal = universal || strings.Contains(line, "darwin/universal")
			}
			for _, line := range own {
				for _, target := range exactIterionInstalls(line) {
					findings = append(findings, fmt.Sprintf("%s job %s: [probe] step %q go installs %s: a shipped binary is built with go build -o and probed, never installed", where, jobName, step.Name, target))
				}
			}
			if !compiles {
				continue
			}
			builds++
			var args, probeFindings []string
			if i+1 < len(steps) {
				args, probeFindings = exactProbeStepFindings(fmt.Sprintf("%s job %s", where, jobName), job, steps[i+1])
			}
			findings = append(findings, probeFindings...)
			for _, a := range args {
				probedArgs[exactShellVars(exactUnquote(a))] = true
			}
			if len(args) == 0 {
				findings = append(findings, fmt.Sprintf("%s job %s: [probe] step %q builds a shipped binary and the next step does not run %s on it", where, jobName, step.Name, exactProbeScript))
				continue
			}
			if steps[i+1].If != step.If {
				findings = append(findings, fmt.Sprintf("%s job %s: [probe] step %q runs if %q but its probe %q runs if %q: the binary can ship unprobed", where, jobName, step.Name, step.If, steps[i+1].Name, steps[i+1].If))
			}
			findings = append(findings, exactProbedOutputFindings(fmt.Sprintf("%s job %s", where, jobName), step, own, args)...)
			if universal {
				findings = append(findings, exactUniversalFindings(fmt.Sprintf("%s job %s", where, jobName), step, steps[i+1])...)
			}
		}
	}
	if builds == 0 {
		findings = append(findings, fmt.Sprintf("%s: [probe] classified as a binary workflow and no step builds a binary — the build moved where this guard cannot see it", where))
	}
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		for _, step := range wf.Jobs[jobName].Steps {
			if !strings.HasPrefix(strings.ToLower(step.Uses), "actions/upload-artifact@") {
				continue
			}
			paths, ok := step.With["path"].(string)
			if !ok {
				findings = append(findings, fmt.Sprintf("%s job %s: [ship] an upload-artifact step whose path is not a string this guard reads: %v", where, jobName, step.With["path"]))
				continue
			}
			for _, p := range strings.Split(paths, "\n") {
				p = strings.TrimSpace(p)
				if p == "" || slices.Contains(exactAccountedUploads[name], p) {
					continue
				}
				if m := exactEnvUpload.FindStringSubmatch(p); m != nil && probedArgs["${"+m[1]+"}"] {
					continue
				}
				findings = append(findings, fmt.Sprintf("%s job %s: [ship] uploads %q, neither a binary its probe reads (`${{ env.X }}` for a probed ${X}, or its .sha256, .sig or .pem) nor a path exactAccountedUploads lists: a binary another step writes there ships unprobed", where, jobName, p))
			}
		}
	}
	return findings
}

// exactProbeStepFindings returns the arguments a probe step hands the probe,
// and holds the step to failing on a refused binary: every line that names
// the probe is a plain `sh scripts/ci/exact-tag-probe.sh BINARY...` call,
// the step runs under bash or sh (which GitHub runs with -e), turns no
// errexit off, and neither it nor its job continues on error.
func exactProbeStepFindings(where string, job exactJob, step exactStep) (args, findings []string) {
	code := exactCode(step.Run)
	for _, line := range code {
		if !strings.Contains(line, exactProbeScript) {
			continue
		}
		m := exactProbeCall.FindStringSubmatch(line)
		if m == nil || strings.Contains(m[1], "$(") {
			findings = append(findings, fmt.Sprintf("%s: [probe] step %q names %s outside a plain `sh %s BINARY...` call, whose failure fails the step: %q", where, step.Name, exactProbeScript, exactProbeScript, strings.TrimSpace(line)))
			continue
		}
		args = append(args, strings.Fields(m[1])...)
	}
	if len(args) == 0 {
		return nil, findings
	}
	if step.Shell != "bash" && step.Shell != "sh" {
		findings = append(findings, fmt.Sprintf("%s: [probe] step %q runs under shell %q: only `shell: bash` or `shell: sh`, which GitHub runs with -e, fail the step on a refused binary", where, step.Name, step.Shell))
	}
	for _, line := range code {
		if exactErrexitOff.MatchString(line) {
			findings = append(findings, fmt.Sprintf("%s: [probe] step %q turns errexit off (%q): a refused binary would not fail the step", where, step.Name, strings.TrimSpace(line)))
		}
	}
	for _, c := range []struct {
		what string
		node yaml.Node
	}{{"step " + strconv.Quote(step.Name), step.ContinueOnError}, {"its job", job.ContinueOnError}} {
		if c.node.Kind != 0 && (c.node.Kind != yaml.ScalarNode || c.node.Value != "false") {
			findings = append(findings, fmt.Sprintf("%s: [probe] %s sets continue-on-error %q: a refused binary would not stop the job before it ships", where, c.what, c.node.Value))
		}
	}
	return args, findings
}

// exactProbedOutputFindings requires the probe's arguments to name every
// binary the build step's own script writes with `go build -o`, directly or
// through a variable the step exports to GITHUB_ENV.
func exactProbedOutputFindings(where string, step exactStep, own, args []string) []string {
	exported := map[string]string{}
	var outputs []string
	for _, line := range own {
		if exactGoBuild.MatchString(line) {
			for _, m := range exactOutputFlag.FindAllStringSubmatch(line, -1) {
				outputs = append(outputs, exactShellVars(exactUnquote(m[1])))
			}
		}
		if m := exactGithubEnvSet.FindStringSubmatch(line); m != nil {
			exported["${"+m[1]+"}"] = exactShellVars(m[2])
		}
	}
	named := map[string]bool{}
	for _, a := range args {
		a = exactShellVars(exactUnquote(a))
		named[a] = true
		if v, ok := exported[a]; ok {
			named[v] = true
		}
	}
	var findings []string
	for _, out := range outputs {
		if !named[out] {
			findings = append(findings, fmt.Sprintf("%s: [probe] step %q builds %s and its probe step does not name it (it probes %v)", where, step.Name, out, args))
		}
	}
	return findings
}

// exactShellVars writes every $NAME as ${NAME}, so two spellings of one
// shell variable compare equal.
func exactShellVars(s string) string {
	return exactBareVar.ReplaceAllString(s, "$${$1}")
}

// exactUniversalFindings pins the darwin universal build: wails merges the
// slices with the lipo on PATH, so the build step puts the probe's
// --before-lipo hook first on PATH, and the probe step refuses a build where
// the hook probed fewer than two slices, then probes each slice of the merged
// binary, refusing one whose `lipo -archs` fails or lists fewer than two.
// `go version -m` alone would read only the first slice.
func exactUniversalFindings(where string, build, probe exactStep) []string {
	code := strings.Join(exactCode(build.Run), "\n")
	probeCode := strings.Join(exactCode(probe.Run), "\n")
	var findings []string
	for _, want := range []string{"--before-lipo", `PATH="$hook:$PATH" task `} {
		if !strings.Contains(code, want) {
			findings = append(findings, fmt.Sprintf("%s: [probe] step %q builds a darwin universal binary without the lipo hook (%q): its slices are merged unprobed", where, build.Name, want))
		}
	}
	for _, want := range []string{"exact-tag-probe-lipo/slices", `"${probed:-0}" -lt 2 ]`, `archs="$(lipo -archs "$bin")"`, `read -r -a arch_list <<< "$archs"`, `"${#arch_list[@]}" -lt 2 ]`, `for arch in "${arch_list[@]}"; do`, "-thin"} {
		if !strings.Contains(probeCode, want) {
			findings = append(findings, fmt.Sprintf("%s: [probe] step %q probes a darwin universal binary without checking each slice (%q)", where, probe.Name, want))
		}
	}
	return findings
}

// imageBuilds lists the Dockerfiles the image workflows build: every
// _build-image.yml call's `file:`, every docker/build-push-action step's
// `file:` and every docker, podman or buildah build's `-f`/`--file` or
// context, outside _build-image.yml itself, whose `file:` is its callers'.
// An image workflow that resolves none, or a build whose Dockerfile it
// cannot resolve, is a finding. It also holds the build-args each call
// passes, each own step's build-args (exactOwnBuildArgFindings) and each
// image build's --build-arg, and refuses a named build context in any image
// workflow, its own steps included: a `build-contexts` input or a
// `--build-context` flag replaces a stage or a base image the Dockerfile
// rules accepted.
func (tree exactTree) imageBuilds() (dockerfiles []string, findings []string) {
	for _, name := range slices.Sorted(maps.Keys(exactImageWorkflows)) {
		where := exactWorkflowDir + "/" + name
		wf := tree.workflows[name]
		resolved := 0
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			if job.Uses == "./"+exactWorkflowDir+"/_build-image.yml" {
				file, _ := job.With["file"].(string)
				if file == "" || exactDynamic(file) {
					findings = append(findings, fmt.Sprintf("%s job %s: [image] builds Dockerfile %q, which this guard cannot resolve to a file", where, jobName, file))
				} else {
					dockerfiles = append(dockerfiles, file)
					resolved++
				}
				if raw, ok := job.With["build-args"]; ok {
					args, isString := raw.(string)
					if !isString {
						findings = append(findings, fmt.Sprintf("%s job %s: [build-arg] build-args is not a string this guard reads: %v", where, jobName, raw))
					}
					for _, line := range strings.Split(args, "\n") {
						if line = strings.TrimSpace(line); line != "" {
							findings = append(findings, exactBuildArgFindings(where+" job "+jobName, line)...)
						}
					}
				}
			}
			for _, step := range job.Steps {
				findings = append(findings, exactOwnBuildArgFindings(fmt.Sprintf("%s job %s step %q", where, jobName, step.Name), name, step)...)
				if _, ok := step.With["build-contexts"]; ok {
					findings = append(findings, fmt.Sprintf("%s job %s: [image] step %q passes build-contexts: a named context replaces a stage or base image this guard accepted", where, jobName, step.Name))
				}
				for _, line := range exactCode(step.Run) {
					if strings.Contains(line, "--build-context") {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] step %q passes --build-context: a named context replaces a stage or base image this guard accepted", where, jobName, step.Name))
					}
				}
			}
			if name == "_build-image.yml" {
				continue
			}
			for _, step := range job.Steps {
				if strings.HasPrefix(strings.ToLower(step.Uses), "docker/build-push-action@") {
					context, _ := step.With["context"].(string)
					file, _ := step.With["file"].(string)
					if file == "" {
						file = path.Join(cmp.Or(context, "."), "Dockerfile")
					}
					if exactDynamic(file) {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] step %q builds Dockerfile %q, which this guard cannot resolve to a file", where, jobName, step.Name, file))
						continue
					}
					dockerfiles = append(dockerfiles, file)
					resolved++
				}
				for _, line := range exactCode(step.Run) {
					loc := exactImageBuild.FindStringIndex(line)
					if loc == nil {
						continue
					}
					fields := strings.Fields(line[loc[1]:])
					file := ""
					for i, f := range fields {
						switch {
						case (f == "-f" || f == "--file") && i+1 < len(fields):
							file = exactUnquote(fields[i+1])
						case strings.HasPrefix(f, "-f=") || strings.HasPrefix(f, "--file="):
							_, v, _ := strings.Cut(f, "=")
							file = exactUnquote(v)
						case f == "--build-arg" && i+1 < len(fields):
							findings = append(findings, exactBuildArgFindings(where+" job "+jobName, exactUnquote(fields[i+1]))...)
						case strings.HasPrefix(f, "--build-arg="):
							findings = append(findings, exactBuildArgFindings(where+" job "+jobName, exactUnquote(strings.TrimPrefix(f, "--build-arg=")))...)
						case strings.HasPrefix(f, "--build-arg"):
							findings = append(findings, fmt.Sprintf("%s job %s: [build-arg] an image build passes %s, whose build ARGs this guard does not read: %q", where, jobName, f, line))
						}
					}
					if len(fields) == 0 {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] an image build without a context: %q", where, jobName, line))
						continue
					}
					context := exactUnquote(fields[len(fields)-1])
					if file == "" {
						file = path.Join(context, "Dockerfile")
					}
					if strings.HasPrefix(context, "-") || exactDynamic(file) {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] an image build whose Dockerfile this guard cannot resolve: %q", where, jobName, line))
						continue
					}
					dockerfiles = append(dockerfiles, file)
					resolved++
				}
			}
		}
		if resolved == 0 && name != "_build-image.yml" {
			findings = append(findings, fmt.Sprintf("%s: [image] classified as an image workflow and builds no Dockerfile this guard resolves — the build moved where this guard cannot see it", where))
		}
	}
	slices.Sort(dockerfiles)
	return slices.Compact(dockerfiles), findings
}

// exactBuildArgFindings holds one KEY=VALUE build-arg an image workflow hands
// a build: its key in exactImageBuildArgs, an ITERION_IMAGE the iterion image.
// BuildKit takes the last value of a repeated key, so each one is held.
func exactBuildArgFindings(where, arg string) []string {
	var findings []string
	key, value, _ := strings.Cut(arg, "=")
	if !exactImageBuildArgs[key] {
		findings = append(findings, fmt.Sprintf("%s: [build-arg] passes build ARG %s, outside %v: an ARG reaching the build can carry tags past this guard", where, key, slices.Sorted(maps.Keys(exactImageBuildArgs))))
	}
	if key == "ITERION_IMAGE" && !exactIterionImage.MatchString(value) {
		findings = append(findings, fmt.Sprintf("%s: [build-arg] ITERION_IMAGE=%s is not the iterion image the probed Dockerfile builds", where, value))
	}
	return findings
}

// exactOwnBuildArgFindings holds the build-args an image workflow's own step
// hands its build action. In _build-image.yml it is exactly
// `${{ inputs.build-args }}`, which imageBuilds holds at every caller;
// anywhere else each line is a literal KEY=VALUE: an expression can expand to
// any number of lines.
func exactOwnBuildArgFindings(where, workflow string, step exactStep) []string {
	raw, ok := step.With["build-args"]
	if !ok {
		return nil
	}
	args, isString := raw.(string)
	if workflow == "_build-image.yml" {
		if strings.TrimSpace(args) != "${{ inputs.build-args }}" {
			return []string{fmt.Sprintf("%s: [build-arg] build-args is %q, not exactly ${{ inputs.build-args }}: a build-arg its callers do not pass reaches every image build", where, fmt.Sprint(raw))}
		}
		return nil
	}
	if !isString {
		return []string{fmt.Sprintf("%s: [build-arg] build-args is not a string this guard reads: %v", where, raw)}
	}
	var findings []string
	for _, line := range strings.Split(args, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if strings.Contains(line, "${{") {
			findings = append(findings, fmt.Sprintf("%s: [build-arg] build-args line %q holds an expression, which can expand to build-args this guard never reads", where, line))
			continue
		}
		findings = append(findings, exactBuildArgFindings(where, line)...)
	}
	return findings
}

// dockerInstruction is one logical Dockerfile instruction and the bodies of
// the heredocs it opens, as BuildKit's parser reads them.
type dockerInstruction struct {
	stage   int
	keyword string // the instruction, lower-cased
	text    string
	// heredocs are the bodies the instruction opens, in order, each line
	// newline-terminated.
	heredocs []dockerHeredoc
	// unterminated is the delimiter of a heredoc no line ends: this guard
	// read the rest of the file as its body.
	unterminated string
	// unread is a word holding `<<` that this guard does not read as a
	// heredoc BuildKit opens the same way.
	unread string
}

type dockerHeredoc struct{ name, body string }

var (
	// exactDockerKeyword is an instruction's first word: BuildKit splits it
	// off at [\t\v\f\r ] and matches it case-insensitively.
	exactDockerKeyword = regexp.MustCompile(`^[^\t\v\f\r ]+`)
	// exactDockerContinuation is BuildKit's line continuation with the
	// default escape token: a trailing backslash not itself escaped, or a
	// lone one. BuildKit drops it and joins the next line as is.
	exactDockerContinuation = regexp.MustCompile(`([^\\])\\[ \t]*$|^\\[ \t]*$`)
	// exactHeredocWord is BuildKit's heredoc word (parser.reHeredoc).
	exactHeredocWord = regexp.MustCompile(`^(\d*)<<(-?)\s*([^<]*)$`)
	// exactHeredocName is the delimiter this guard reads as BuildKit does:
	// plain, or wholly single- or double-quoted, with no expansion.
	exactHeredocName = regexp.MustCompile(`^(?:'([A-Za-z0-9_.-]+)'|"([A-Za-z0-9_.-]+)"|([A-Za-z0-9_.-]+))$`)
	// exactDockerDirective is a syntax or escape parser directive.
	exactDockerDirective = regexp.MustCompile(`(?i)^\s*(?:#|//)\s*(syntax|escape)\s*=\s*(.*?)\s*$`)
	// exactDockerInstructions are the instructions BuildKit's Dockerfile
	// frontend runs; it refuses any other.
	exactDockerInstructions = map[string]bool{
		"add": true, "arg": true, "cmd": true, "copy": true, "entrypoint": true, "env": true,
		"expose": true, "from": true, "healthcheck": true, "label": true, "maintainer": true,
		"onbuild": true, "run": true, "shell": true, "stopsignal": true, "user": true,
		"volume": true, "workdir": true,
	}
)

// exactShellWords splits a line into words as BuildKit's heredoc scan does
// (shell.Lex with raw quotes and escapes): at unicode whitespace outside
// quotes, a backslash escaping the next rune outside single quotes, quotes
// and escapes kept in the word.
func exactShellWords(s string) []string {
	var words []string
	var w strings.Builder
	quote := rune(0)
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case quote == '\'':
			w.WriteRune(c)
			if c == '\'' {
				quote = 0
			}
		case c == '\\':
			w.WriteRune(c)
			if i+1 < len(rs) {
				i++
				w.WriteRune(rs[i])
			}
		case quote == '"':
			w.WriteRune(c)
			if c == '"' {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
			w.WriteRune(c)
		case unicode.IsSpace(c):
			if w.Len() > 0 {
				words = append(words, w.String())
				w.Reset()
			}
		default:
			w.WriteRune(c)
		}
	}
	if w.Len() > 0 {
		words = append(words, w.String())
	}
	return words
}

// parseExactDockerfile reads a Dockerfile as BuildKit's parser does: a
// leading byte-order mark dropped, comment lines skipped, a continuation
// joined with the next line as is (comment and blank lines inside it
// skipped), the instruction named by its first word, and the heredocs a
// RUN, COPY or ADD in shell form opens read in order, each ended by its
// delimiter alone on a line (trailing CR and LF trimmed, leading tabs too
// for `<<-`). Where it cannot be sure BuildKit opens the same heredocs —
// a `<<` outside a plain delimiter word of such an instruction, or in an
// instruction holding a `${` or `$(` — it marks the instruction unread
// instead of guessing.
func parseExactDockerfile(text string) []dockerInstruction {
	var out []dockerInstruction
	lines := strings.Split(strings.TrimPrefix(text, "\ufeff"), "\n")
	trimEOL := func(s string) string { return strings.TrimRight(s, "\r\n") }
	isComment := func(s string) bool { return strings.HasPrefix(strings.TrimLeftFunc(s, unicode.IsSpace), "#") }
	cont := func(s string) (string, bool) {
		if exactDockerContinuation.MatchString(s) {
			return exactDockerContinuation.ReplaceAllString(s, "$1"), true
		}
		return s, false
	}
	stage := -1
	for i := 0; i < len(lines); i++ {
		first := strings.TrimLeftFunc(trimEOL(lines[i]), unicode.IsSpace)
		if isComment(first) {
			continue
		}
		line, more := cont(first)
		if !more && line == "" {
			continue
		}
		for more && i+1 < len(lines) {
			i++
			next := trimEOL(lines[i])
			if isComment(next) || strings.TrimLeftFunc(next, unicode.IsSpace) == "" {
				continue
			}
			var part string
			part, more = cont(next)
			line += part
		}
		d := dockerInstruction{text: strings.TrimSpace(line)}
		if d.text == "" {
			continue
		}
		d.keyword = strings.ToLower(exactDockerKeyword.FindString(d.text))
		if d.keyword == "from" {
			stage++
		}
		d.stage = stage
		if strings.Contains(d.text, "<<") {
			words := exactShellWords(d.text)
			heredocKeyword := d.keyword
			if heredocKeyword == "onbuild" && len(words) > 1 {
				heredocKeyword = strings.ToLower(words[1])
			}
			capable := heredocKeyword == "run" || heredocKeyword == "copy" || heredocKeyword == "add"
			for _, w := range words[1:] {
				if strings.HasPrefix(w, "--") {
					continue
				}
				// A first argument opening a JSON array may be exec form,
				// where BuildKit opens no heredoc.
				capable = capable && !strings.HasPrefix(w, "[")
				break
			}
			if strings.Contains(d.text, "${") || strings.Contains(d.text, "$(") {
				d.unread = d.text
			}
			var opened []struct {
				name  string
				chomp bool
			}
			for _, w := range words {
				if !strings.Contains(w, "<<") {
					continue
				}
				m := exactHeredocWord.FindStringSubmatch(w)
				var n []string
				if m != nil {
					n = exactHeredocName.FindStringSubmatch(m[3])
				}
				if !capable || n == nil {
					d.unread = cmp.Or(d.unread, w)
					continue
				}
				opened = append(opened, struct {
					name  string
					chomp bool
				}{n[1] + n[2] + n[3], m[2] == "-"})
			}
			for _, h := range opened {
				var body strings.Builder
				terminated := false
				for i++; i < len(lines); i++ {
					end := trimEOL(lines[i])
					if h.chomp {
						end = strings.TrimLeft(end, "\t")
					}
					if end == h.name {
						terminated = true
						break
					}
					body.WriteString(strings.TrimSuffix(lines[i], "\r"))
					body.WriteString("\n")
				}
				d.heredocs = append(d.heredocs, dockerHeredoc{name: h.name, body: body.String()})
				if !terminated {
					d.unterminated = h.name
					break
				}
			}
		}
		out = append(out, d)
	}
	return out
}

// exactDockerfileFindings holds one Dockerfile an image workflow builds.
// Every go build, in an instruction or a heredoc body, is probed later in
// its stage; no iterion package is go installed; every COPY --from or RUN
// --mount from names a stage of this file, and every stage starts FROM an
// earlier stage or an accepted base image, so an image's binary comes from a
// build this rule reads. The file is read as BuildKit reads it
// (parseExactDockerfile), and what this guard cannot read that way is a
// finding: a `<<` it does not read as the heredoc BuildKit opens, a heredoc
// that never ends, an instruction BuildKit does not run, ONBUILD (whose
// instructions run in the images built FROM this one), an escape directive
// (it changes how lines join) and a syntax directive naming another frontend
// than docker/dockerfile (which may build anything from this file).
func exactDockerfileFindings(t *testing.T, root, rel string, probe string) []string {
	t.Helper()
	text := string(mustRead(t, filepath.Join(root, rel)))
	instrs := parseExactDockerfile(text)
	var findings []string
	for i, line := range strings.Split(text, "\n") {
		m := exactDockerDirective.FindStringSubmatch(line)
		switch {
		case m == nil:
		case strings.EqualFold(m[1], "escape"):
			findings = append(findings, fmt.Sprintf("%s:%d: [image] an escape directive (%q): it changes how BuildKit joins lines, and this guard reads them with the default escape", rel, i+1, strings.TrimSpace(line)))
		case !slices.Contains([]string{"docker/dockerfile", "docker.io/docker/dockerfile"}, exactImageRepository(m[2])):
			findings = append(findings, fmt.Sprintf("%s:%d: [image] a syntax directive naming frontend %q, not docker/dockerfile: another frontend may build anything from this file", rel, i+1, m[2]))
		}
	}
	args := map[string]string{}
	type built struct {
		stage, index int
		out          string
	}
	var builds []built
	stages := map[string]bool{}
	probed := map[int]map[string]int{} // stage → probed path → instruction index
	compiled := func(where string, i int, d dockerInstruction, line string) {
		if exactGoBuild.MatchString(line) {
			outs := exactOutputFlag.FindAllStringSubmatch(line, -1)
			if len(outs) == 0 {
				findings = append(findings, fmt.Sprintf("%s: [probe] go build without -o: the probe cannot name what it built", where))
			}
			for _, m := range outs {
				builds = append(builds, built{d.stage, i, exactUnquote(m[1])})
			}
		}
		for _, target := range exactIterionInstalls(line) {
			findings = append(findings, fmt.Sprintf("%s: [probe] go install %s: an iterion binary is built with go build -o and probed, never installed unprobed", where, target))
		}
	}
	for i, d := range instrs {
		where := fmt.Sprintf("%s instruction %d", rel, i+1)
		findings = append(findings, exactLineFindings(where, d.text)...)
		switch {
		case !exactDockerInstructions[d.keyword]:
			findings = append(findings, fmt.Sprintf("%s: [image] %q is no instruction BuildKit runs: this guard cannot tell what the file builds", where, d.keyword))
		case d.keyword == "onbuild":
			findings = append(findings, fmt.Sprintf("%s: [image] ONBUILD: its instructions run in the images built FROM this one, where this guard does not read them", where))
		}
		if d.unread != "" {
			findings = append(findings, fmt.Sprintf("%s: [image] %q holds a `<<` this guard does not read as the heredoc BuildKit opens: write a plain delimiter word (`<<EOF`, `<<'EOF'`) of a RUN, COPY or ADD", where, d.unread))
		}
		if m := exactEnvGoflagsOld.FindStringSubmatch(d.text); m != nil {
			findings = append(findings, exactGoflagsFindings(where, strings.TrimSpace(m[1]))...)
		}
		if d.keyword == "arg" {
			for _, field := range strings.Fields(d.text)[1:] {
				name, value, _ := strings.Cut(field, "=")
				args[name] = value
				if exactArgFeedsTags.MatchString(name) {
					findings = append(findings, fmt.Sprintf("%s: [build-arg] declares ARG %s: a build ARG that feeds GOFLAGS or tags carries them past this guard", where, name))
				}
			}
		}
		if d.keyword == "from" && strings.Contains(d.text, "${ITERION_IMAGE}") {
			if !strings.HasPrefix(args["ITERION_IMAGE"], "ghcr.io/socialgouv/iterion:") {
				findings = append(findings, fmt.Sprintf("%s: [image] stage FROM ${ITERION_IMAGE} defaults to %q, not the iterion image the probed Dockerfile builds", where, args["ITERION_IMAGE"]))
			}
		}
		for _, m := range exactCopyFrom.FindAllStringSubmatch(d.text, -1) {
			if d.keyword != "copy" && d.keyword != "run" {
				break
			}
			from := strings.ToLower(exactUnquote(m[1]))
			if index, err := strconv.Atoi(from); !stages[from] && (err != nil || index < 0 || index >= d.stage) {
				findings = append(findings, fmt.Sprintf("%s: [image] reads --from=%s, which names no earlier stage of this file: a binary taken from another image is never probed", where, m[1]))
			}
		}
		if d.keyword == "from" {
			m := exactFrom.FindStringSubmatch(d.text)
			switch {
			case m == nil:
				findings = append(findings, fmt.Sprintf("%s: [image] a FROM this guard cannot parse: %q", where, d.text))
			case !stages[strings.ToLower(m[1])] && !exactBaseImages[exactImageRepository(m[1])]:
				findings = append(findings, fmt.Sprintf("%s: [image] stage FROM %s, outside the base images this guard accepts (%v): its content — a binary no probe built — reaches the image as the final stage or through a COPY --from", where, m[1], slices.Sorted(maps.Keys(exactBaseImages))))
			}
			if m != nil && m[2] != "" {
				stages[strings.ToLower(m[2])] = true
			}
		}
		if d.unterminated != "" {
			findings = append(findings, fmt.Sprintf("%s: [image] heredoc <<%s never ends: this guard read the rest of the file as its body, where BuildKit may read instructions", where, d.unterminated))
		}
		compiled(where, i, d, d.text)
		for _, h := range d.heredocs {
			if h.name != exactProbeHeredocMarker {
				for j, line := range exactCode(h.body) {
					lineWhere := fmt.Sprintf("%s heredoc <<%s line %d", where, h.name, j+1)
					findings = append(findings, exactLineFindings(lineWhere, line)...)
					compiled(lineWhere, i, d, line)
				}
				continue
			}
			if h.body != probe {
				findings = append(findings, fmt.Sprintf("%s: [probe] the probe heredoc differs from %s: copy the script byte for byte", where, exactProbeScript))
			}
			m := exactProbeRun.FindStringSubmatch(d.text)
			if m == nil || len(d.heredocs) != 1 {
				findings = append(findings, fmt.Sprintf("%s: [probe] the probe heredoc runs as %q, not `RUN sh -s -- BINARY... <<'%s'`", where, d.text, exactProbeHeredocMarker))
				continue
			}
			if probed[d.stage] == nil {
				probed[d.stage] = map[string]int{}
			}
			for _, bin := range strings.Fields(m[1]) {
				probed[d.stage][exactUnquote(bin)] = i
			}
		}
	}
	for _, b := range builds {
		if at, ok := probed[b.stage][b.out]; !ok || at < b.index {
			findings = append(findings, fmt.Sprintf("%s instruction %d: [probe] builds %s and no later probe heredoc of its stage names it: the image can ship it unprobed", rel, b.index+1, b.out))
		}
	}
	return findings
}

// exactSourceFindings runs the whole source guard over the repository at
// root. It returns every finding and the build sources it covered (path →
// kind), so the guard can be proven against a copy of each.
func exactSourceFindings(t *testing.T, root string) (findings []string, covered map[string]string) {
	t.Helper()
	tree := readExactTree(t, root)
	covered = map[string]string{}
	findings = append(findings, tree.classificationFindings(t)...)

	var taskRoots []string
	for _, name := range slices.Sorted(maps.Keys(exactBinaryWorkflows)) {
		if _, ok := tree.workflows[name]; !ok {
			continue
		}
		covered[exactWorkflowDir+"/"+name] = "workflow"
		findings = append(findings, tree.workflowFindings(name)...)
		findings = append(findings, tree.binaryWorkflowFindings(t, name)...)
		wf := tree.workflows[name]
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			for _, step := range wf.Jobs[jobName].Steps {
				tasks, taskFindings := tree.taskCalls(fmt.Sprintf("%s/%s step %q", exactWorkflowDir, name, step.Name), step.Run)
				taskRoots = append(taskRoots, tasks...)
				findings = append(findings, taskFindings...)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(exactImageWorkflows)) {
		if _, ok := tree.workflows[name]; !ok {
			continue
		}
		covered[exactWorkflowDir+"/"+name] = "workflow"
		findings = append(findings, tree.workflowFindings(name)...)
	}

	if len(taskRoots) > 0 {
		covered["Taskfile.yml"] = "taskfile"
		taskFindings, wailsDirs := tree.taskfileFindings(t, taskRoots)
		findings = append(findings, taskFindings...)
		for _, dir := range wailsDirs {
			rel := path.Join(dir, "wails.json")
			covered[rel] = "wails"
			findings = append(findings, exactWailsFindings(t, root, rel)...)
		}
	}

	probe := string(mustRead(t, filepath.Join(root, exactProbeScript)))
	dockerfiles, imageFindings := tree.imageBuilds()
	findings = append(findings, imageFindings...)
	for _, rel := range dockerfiles {
		covered[rel] = "dockerfile"
		findings = append(findings, exactDockerfileFindings(t, root, rel, probe)...)
	}

	for _, rel := range exactExtraSources {
		covered[rel] = "shell"
		for i, line := range exactCode(string(mustRead(t, filepath.Join(root, rel)))) {
			findings = append(findings, exactLineFindings(fmt.Sprintf("%s:%d", rel, i+1), line)...)
		}
	}
	sort.Strings(findings)
	return findings, covered
}

// TestNoReleaseBuildCanBeHandedTheExactTag is the source guard of ADR-181
// D1 over this tree: every workflow that ships or builds is classified,
// every shipped build's sources — the workflows, the Dockerfiles they build
// with their ENV and ARGs, the Taskfile tasks desktop-release calls and the
// wails.json wails reads, scripts/build.sh — name no iterion_exact tag by any
// route, and every shipped build runs the artifact probe.
//
// Mutations seen red on this tree: release.yml's probe step deleted (the
// [probe] finding on its "Build binary" step); /out/iterion-execenv-guest
// dropped from the Dockerfile probe's arguments; a workflow uploading an
// artifact added unclassified. TestExactSourceGuardRefusesEveryRoute injects
// each tag route into a copy of each covered file.
func TestNoReleaseBuildCanBeHandedTheExactTag(t *testing.T) {
	findings, covered := exactSourceFindings(t, "../..")
	for _, f := range findings {
		t.Error(f)
	}
	for _, rel := range slices.Sorted(maps.Keys(covered)) {
		t.Logf("covered %s (%s)", rel, covered[rel])
	}
	for _, want := range []string{
		".github/workflows/release.yml", ".github/workflows/desktop-release.yml",
		".github/workflows/image.yml", ".github/workflows/_build-image.yml",
		"Dockerfile", "Taskfile.yml", "cmd/iterion-desktop/wails.json", "scripts/build.sh",
	} {
		if covered[want] == "" {
			t.Errorf("the guard did not cover %s, a build source ADR-181 D1 names: the derivation from the workflows broke", want)
		}
	}
}

// TestNoTrackedDotenvFeedsTheShippedTasks: Taskfile.yml loads its dotenv
// files into every task, the shipped desktop builds included. Untracked, they
// never reach a CI checkout; a tracked one would be a build input this guard
// does not read.
func TestNoTrackedDotenvFeedsTheShippedTasks(t *testing.T) {
	var tf struct {
		Dotenv []string `yaml:"dotenv"`
	}
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &tf); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	for _, f := range tf.Dotenv {
		out, err := exec.Command("git", "-C", "../..", "ls-files", "--", f).Output()
		if err != nil {
			t.Fatalf("git ls-files %s: %v", f, err)
		}
		if strings.TrimSpace(string(out)) != "" {
			t.Errorf("Taskfile.yml loads %s into every task and git tracks it: a CI checkout feeds it to the shipped builds", f)
		}
	}
}
