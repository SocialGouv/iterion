package ciguard

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The source half of ADR-181 D1's release guards. The guarantee is the
// artifact probe at every shipping boundary: scripts/ci/exact-tag-probe.sh
// before each step of a binary workflow that signs, uploads or releases, and
// the exact-tag-probe stage at the end of each Dockerfile an image workflow
// builds. Both read what a Go binary records, so how it was built — which
// flag, variable or spelling handed it the tag — is not this guard's
// question. This guard holds three decidable things:
//
//  1. every workflow that ships is classified, so a new one is red until it
//     is, and each class ships only through the routes its guard reads: a
//     step shipping through a repository script it runs, or a binary
//     workflow using an action this guard does not know, is a finding
//     (exactClassificationFindings);
//  2. every shipping step of a binary workflow is immediately preceded by a
//     probe step over the paths it ships, and every Dockerfile an image
//     workflow builds ends with the probe stage gating its image
//     (exactBinaryWorkflowFindings, exactDockerfileProbe);
//  3. the tag's name appears in no build source of what ships — a tripwire
//     that reports the intent early (exactTripwireFindings).

const (
	exactTag         = "iterion_exact"
	exactProbeScript = "scripts/ci/exact-tag-probe.sh"
	exactWorkflowDir = ".github/workflows"
)

// The workflows that ship, by what this guard holds them to.
// TestNoReleaseShipsUnprobed derives the shipping set from the files — a
// ship marker in a step, an opaque step (a docker:// or local action,
// another repository's reusable workflow), a call to a local workflow that
// ships — and requires it to equal the union of these maps both ways.
var (
	// exactBinaryWorkflows ship files: every shipping step is immediately
	// preceded by a probe step over what it ships.
	exactBinaryWorkflows = map[string]string{
		"release.yml":         "the CLI release binaries and the Helm chart",
		"desktop-release.yml": "the desktop packages, attached to the GitHub release",
	}
	// exactImageWorkflows build and push images: every Dockerfile they build
	// ends with the exact-tag-probe stage.
	exactImageWorkflows = map[string]string{
		"_build-image.yml":    "the reusable image build every image workflow calls",
		"_finalize.yml":       "the sandbox finalize images",
		"image.yml":           "the iterion server image",
		"runner-image.yml":    "the devbox runner image",
		"release-images.yml":  "the release runner and sandbox images",
		"sandbox-images.yml":  "the sandbox base and finalize images",
		"ci-runner-image.yml": "the ARC CI runner image, handed between its jobs as an artifact",
	}
	// exactNonBinaryUploads upload run artifacts or pages that are no release
	// and no image: they may carry no other ship marker.
	exactNonBinaryUploads = map[string]string{
		"docs.yml":                "the documentation site, HTML only",
		"a11y-advisory.yml":       "audit JSON reports",
		"studio-e2e-advisory.yml": "the Playwright report",
		"tests.yml":               "test-capability reports",
	}
)

// exactExtraSources are build sources ADR-181 D1 names that no shipping
// workflow reaches through a step: scripts/build.sh runs from release-it's
// after:bump hook (.release-it.mjs) inside version.yml's release cut.
var exactExtraSources = []string{"scripts/build.sh"}

var (
	// exactShipActions ship what they are handed out of the run (GitHub
	// resolves an action's name case-insensitively).
	exactShipActions = []string{
		"actions/upload-artifact@", "actions/upload-pages-artifact@", "actions/deploy-pages@",
		"softprops/action-gh-release@", "ncipollo/release-action@", "svenstaro/upload-release-action@",
		"goreleaser/goreleaser-action@", "docker/build-push-action@", "docker/bake-action@",
		"SocialGouv/buildkit-operator@", "redhat-actions/push-to-registry@",
	}
	// exactShipCommand is code shipping out of the run: a push, a copy to a
	// registry or a bucket, an upload, a release, a publish, a file
	// signature, a call of the release API. It is read in a run step, in the
	// string inputs of a step (a github-script script), and in the
	// repository scripts a run step runs.
	exactShipCommand = regexp.MustCompile(`(?i)\b(?:docker\s+(?:image\s+|manifest\s+)?push|docker(?:-|\s+)compose\b.*\bpush|(?:podman|buildah)\s+(?:image\s+|manifest\s+)?push|imagetools\s+create|buildx\s+bake|buildctl\b.*\bpush=true|helm\s+push|gh\s+release\s+(?:create|upload)|oras\s+(?:push|cp|copy)|crane\s+(?:push|copy|cp|append|mutate|tag)|skopeo\s+(?:copy|sync)|regctl\s+image\s+(?:copy|import)|ko\s+(?:build|publish|resolve|apply)|goreleaser|(?:p?npm|yarn(?:\s+npm)?)\s+publish|cosign\s+sign-blob|aws\s+s3\s+(?:cp|sync|mv)|gsutil\s+(?:cp|rsync|mv)|rclone\s+(?:copy|sync|move)|uploadReleaseAsset|createRelease|updateRelease)\b|scripts/desktop/(?:sign-release|generate-manifest)\.sh\b|uploads\.github\.com|/releases/\S*/assets|--upload-file\b|\bcurl\b.*\s-T\s`)
	exactImageBuild  = regexp.MustCompile(`\b(?:docker|podman|buildah)\s+(?:buildx\s+|image\s+)?(?:build|bud)\b`)
	exactBuildPushes = regexp.MustCompile(`--push\b|push=true|type=registry`)

	// What each class may ship through. A binary workflow ships files whose
	// paths a probe step can name; an image workflow ships images and hands
	// them between its jobs; a non-binary upload hands run artifacts and pages.
	exactBinaryShipActions = []string{"actions/upload-artifact@", "softprops/action-gh-release@"}
	// exactBinaryQuietActions are the other actions a binary workflow may
	// use: each hands nothing out of the run (sbom-action only with its two
	// upload inputs false, which exactClassificationFindings requires). Any
	// other action in a binary workflow is a finding: this guard cannot read
	// what it ships.
	exactBinaryQuietActions = []string{
		"actions/checkout@", "actions/download-artifact@", "actions/setup-go@", "actions/setup-node@",
		"anchore/sbom-action@", "Azure/setup-helm@", "docker/login-action@", "sigstore/cosign-installer@",
		"SocialGouv/token-bureau@",
	}
	exactBinaryShipCommand   = regexp.MustCompile(`(?i)\b(?:helm\s+push|gh\s+release\s+(?:create|upload)|cosign\s+sign-blob)\b|scripts/desktop/(?:sign-release|generate-manifest)\.sh\b`)
	exactImageShipActions    = []string{"docker/build-push-action@", "SocialGouv/buildkit-operator@", "redhat-actions/push-to-registry@", "actions/upload-artifact@"}
	exactImageShipCommand    = regexp.MustCompile(`(?i)\b(?:docker\s+(?:image\s+)?push|(?:podman|buildah)\s+(?:image\s+)?push|imagetools\s+create|buildx\s+bake)\b`)
	exactNonBinaryShipAction = []string{"actions/upload-artifact@", "actions/upload-pages-artifact@", "actions/deploy-pages@"}

	// exactProbeCall is the one shape a probe step runs: the probe under sh
	// over literal words, a plain command whose failure fails the step.
	exactProbeCall = regexp.MustCompile(`^\s*sh\s+` + regexp.QuoteMeta(exactProbeScript) + `\s+--payload((?:\s+\S+)+)\s*$`)
	// exactProbeWord is one literal path word: no list operator, pipe,
	// redirection, subshell or command substitution.
	exactProbeWord = regexp.MustCompile("^[^|;&<>()`]+$")
	// exactExpr is a GitHub expression; the runner substitutes it before the
	// shell reads the line, so it is one word however it is spaced.
	exactExpr      = regexp.MustCompile(`\$\{\{\s*(.*?)\s*\}\}`)
	exactShellVar  = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`)
	exactStatusFn  = regexp.MustCompile(`(?i)\b(?:always|failure|cancelled)\s*\(`)
	exactTaskCall  = regexp.MustCompile(`(?:^|[\s;&|(])task\s+(?:-{1,2}[A-Za-z][A-Za-z-]*(?:=\S+)?\s+)*"?([A-Za-z0-9_.:${}][A-Za-z0-9_.:${}-]*)"?`)
	exactTaskVar   = regexp.MustCompile(`\\\$\\\{[A-Za-z_][A-Za-z0-9_]*\\\}`)
	exactScriptRef = regexp.MustCompile(`(?:^|[\s"'=])(?:\./)?(scripts/[A-Za-z0-9_./-]+\.(?:sh|bash|mjs|js|py))\b`)
)

type exactStep struct {
	Name             string         `yaml:"name"`
	Uses             string         `yaml:"uses"`
	If               string         `yaml:"if"`
	Shell            string         `yaml:"shell"`
	Run              string         `yaml:"run"`
	WorkingDirectory string         `yaml:"working-directory"`
	ContinueOnError  yaml.Node      `yaml:"continue-on-error"`
	Env              map[string]any `yaml:"env"`
	With             map[string]any `yaml:"with"`
}

type exactDefaults struct {
	Run struct {
		WorkingDirectory string `yaml:"working-directory"`
	} `yaml:"run"`
}

type exactJob struct {
	Uses     string         `yaml:"uses"`
	With     map[string]any `yaml:"with"`
	Defaults exactDefaults  `yaml:"defaults"`
	Steps    []exactStep    `yaml:"steps"`
}

type exactWorkflow struct {
	Defaults exactDefaults       `yaml:"defaults"`
	Jobs     map[string]exactJob `yaml:"jobs"`
}

// exactTree is what the guard reads from one repository root.
type exactTree struct {
	root      string
	workflows map[string]exactWorkflow // by base name
	texts     map[string]string        // workflow base name → raw text
	scripts   map[string]bool          // repository scripts read for their ship commands
}

func readExactTree(t *testing.T, root string) exactTree {
	t.Helper()
	tree := exactTree{root: root, workflows: map[string]exactWorkflow{}, texts: map[string]string{}, scripts: map[string]bool{}}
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
	return tree
}

// exactCode drops comment lines and joins backslash continuations: the text
// a shell acts on, one logical line per element.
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
		if strings.TrimSpace(cur.String()) != "" {
			lines = append(lines, cur.String())
		}
		cur.Reset()
	}
	if strings.TrimSpace(cur.String()) != "" {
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

// exactUsesAny reports whether a step's uses names one of the actions.
func exactUsesAny(uses string, actions []string) bool {
	uses = strings.ToLower(uses)
	for _, a := range actions {
		if strings.HasPrefix(uses, strings.ToLower(a)) {
			return true
		}
	}
	return false
}

// stepShipMarkers lists what makes one step ship, read from the step itself:
// a ship action, an opaque action, a ship command in its run script or in
// one of its string inputs.
func stepShipMarkers(step exactStep) []string {
	var markers []string
	uses := strings.ToLower(step.Uses)
	for _, prefix := range exactShipActions {
		if strings.HasPrefix(uses, strings.ToLower(prefix)) {
			markers = append(markers, "uses "+strings.TrimSuffix(prefix, "@"))
		}
	}
	if strings.HasPrefix(uses, "docker://") || strings.HasPrefix(uses, "./") {
		markers = append(markers, "uses "+step.Uses+", whose steps this guard cannot read")
	}
	for _, line := range exactCode(step.Run) {
		for _, m := range exactShipCommand.FindAllString(line, -1) {
			markers = append(markers, "runs "+strings.TrimSpace(m))
		}
		if exactImageBuild.MatchString(line) && exactBuildPushes.MatchString(line) {
			markers = append(markers, "runs an image build that pushes")
		}
	}
	for _, key := range slices.Sorted(maps.Keys(step.With)) {
		input, ok := step.With[key].(string)
		if !ok {
			continue
		}
		for _, line := range exactCode(input) {
			for _, m := range exactShipCommand.FindAllString(line, -1) {
				markers = append(markers, fmt.Sprintf("hands its %s input %s", key, strings.TrimSpace(m)))
			}
		}
	}
	return markers
}

// exactScriptRefs lists the repository scripts code names.
func exactScriptRefs(code string) []string {
	var refs []string
	for _, line := range exactCode(code) {
		for _, m := range exactScriptRef.FindAllStringSubmatch(line, -1) {
			refs = append(refs, m[1])
		}
	}
	return refs
}

// exactScriptShipMarkers lists the ship commands of the repository scripts a
// step runs, and of the scripts those name, transitively; a script this
// guard cannot read is a marker too. The probe script ships nothing.
func (tree exactTree) exactScriptShipMarkers(step exactStep) []string {
	var markers []string
	seen := map[string]bool{exactProbeScript: true}
	for queue := exactScriptRefs(step.Run); len(queue) > 0; {
		rel := queue[0]
		queue = queue[1:]
		if seen[rel] {
			continue
		}
		seen[rel] = true
		tree.scripts[rel] = true
		text, err := os.ReadFile(filepath.Join(tree.root, rel))
		if err != nil {
			markers = append(markers, fmt.Sprintf("runs %s, which this guard cannot read (%v)", rel, err))
			continue
		}
		for _, line := range exactCode(string(text)) {
			for _, m := range exactShipCommand.FindAllString(line, -1) {
				markers = append(markers, fmt.Sprintf("runs %s, which runs %s", rel, strings.TrimSpace(m)))
			}
		}
		queue = append(queue, exactScriptRefs(string(text))...)
	}
	return markers
}

// exactAllShipMarkers is what makes one step ship: its own markers and those
// of the scripts it runs.
func (tree exactTree) exactAllShipMarkers(step exactStep) []string {
	return append(stepShipMarkers(step), tree.exactScriptShipMarkers(step)...)
}

// exactShipMarkers lists, per workflow, what makes it ship: a ship marker in
// a step, an opaque step, a call to another repository's reusable workflow,
// or a call to a local workflow that ships.
func (tree exactTree) exactShipMarkers() map[string][]string {
	ships := map[string][]string{}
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
				ships[name] = append(ships[name], tree.exactAllShipMarkers(step)...)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, caller := range slices.Sorted(maps.Keys(calls)) {
			for _, callee := range calls[caller] {
				marker := "calls " + callee
				if len(ships[callee]) > 0 && !slices.Contains(ships[caller], marker) {
					ships[caller] = append(ships[caller], marker)
					changed = true
				}
			}
		}
	}
	for name, markers := range ships {
		if len(markers) == 0 {
			delete(ships, name)
		}
	}
	return ships
}

// exactClassificationFindings requires the derived shipping set to equal the
// classified one, both ways, and each class to ship only through the routes
// its guard reads.
func (tree exactTree) exactClassificationFindings() []string {
	var findings []string
	ships := tree.exactShipMarkers()
	classified := map[string]string{}
	for _, m := range []map[string]string{exactBinaryWorkflows, exactImageWorkflows, exactNonBinaryUploads} {
		maps.Copy(classified, m)
	}
	for _, name := range slices.Sorted(maps.Keys(ships)) {
		if _, ok := classified[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s/%s: [unclassified] ships (%s) and the release guard does not cover it: add it to exactBinaryWorkflows (a probe step before every shipping step), exactImageWorkflows (its Dockerfiles end with the probe stage) or exactNonBinaryUploads (with why nothing it uploads is a release or an image)", exactWorkflowDir, name, strings.Join(ships[name], ", ")))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(classified)) {
		if _, present := tree.workflows[name]; !present {
			findings = append(findings, fmt.Sprintf("%s/%s: [stale] classified by the release guard but absent", exactWorkflowDir, name))
		} else if len(ships[name]) == 0 {
			findings = append(findings, fmt.Sprintf("%s/%s: [stale] classified by the release guard but ships nothing", exactWorkflowDir, name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(classified)) {
		wf, present := tree.workflows[name]
		if !present {
			continue
		}
		_, binary := exactBinaryWorkflows[name]
		_, image := exactImageWorkflows[name]
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			where := fmt.Sprintf("%s/%s job %s", exactWorkflowDir, name, jobName)
			if job.Uses != "" {
				callee, local := strings.CutPrefix(job.Uses, "./"+exactWorkflowDir+"/")
				_, calleeImage := exactImageWorkflows[callee]
				if !local || (len(ships[callee]) > 0 && (!image || !calleeImage)) {
					findings = append(findings, fmt.Sprintf("%s: [route] calls %s, which ships: only an image workflow calls a shipping workflow, and only a classified local image workflow", where, job.Uses))
				}
			}
			for _, step := range job.Steps {
				if binary && step.Uses != "" && !exactUsesAny(step.Uses, exactBinaryShipActions) && !exactUsesAny(step.Uses, exactBinaryQuietActions) {
					findings = append(findings, fmt.Sprintf("%s step %q: [route] uses %s, which is neither a ship action this guard reads nor a known quiet one: this guard cannot read what it ships", where, cmp.Or(step.Name, step.Uses), step.Uses))
				}
				if binary && exactUsesAny(step.Uses, []string{"anchore/sbom-action@"}) {
					for _, input := range []string{"upload-artifact", "upload-release-assets"} {
						if fmt.Sprint(step.With[input]) != "false" {
							findings = append(findings, fmt.Sprintf("%s step %q: [route] sets %s to %v, not false: the action uploads what no probe step reads", where, cmp.Or(step.Name, step.Uses), input, step.With[input]))
						}
					}
				}
				scripted := tree.exactScriptShipMarkers(step)
				markers := append(stepShipMarkers(step), scripted...)
				if len(markers) == 0 {
					continue
				}
				var allowed bool
				switch {
				case binary:
					allowed = (step.Uses != "" && exactUsesAny(step.Uses, exactBinaryShipActions)) ||
						(step.Uses == "" && exactRunShipsOnly(step.Run, exactBinaryShipCommand, false))
				case image:
					allowed = (step.Uses != "" && exactUsesAny(step.Uses, exactImageShipActions)) ||
						(step.Uses == "" && exactRunShipsOnly(step.Run, exactImageShipCommand, true))
				default:
					allowed = step.Uses != "" && exactUsesAny(step.Uses, exactNonBinaryShipAction)
				}
				if len(scripted) > 0 {
					// A script hides what it ships, and from which Dockerfile.
					allowed = false
				}
				if !allowed {
					findings = append(findings, fmt.Sprintf("%s step %q: [route] %s, a route its class (%s) does not ship through: the probe does not read what it ships", where, step.Name, strings.Join(markers, ", "), exactClassName(name)))
				}
			}
		}
	}
	return findings
}

func exactClassName(name string) string {
	switch {
	case exactBinaryWorkflows[name] != "":
		return "binary workflow"
	case exactImageWorkflows[name] != "":
		return "image workflow"
	}
	return "non-binary upload"
}

// exactRunShipsOnly reports whether every ship marker of a run script is
// one re matches; an image build that pushes passes only when pushes is set.
func exactRunShipsOnly(run string, re *regexp.Regexp, pushes bool) bool {
	for _, line := range exactCode(run) {
		for _, m := range exactShipCommand.FindAllString(line, -1) {
			if !re.MatchString(m) {
				return false
			}
		}
		if !pushes && exactImageBuild.MatchString(line) && exactBuildPushes.MatchString(line) {
			return false
		}
	}
	return true
}

// exactProbeArgs returns the paths a probe step names, or why the step is no
// probe step: the probe under sh over literal words, in bash, with no
// working directory and nothing that lets the step pass when the probe
// fails.
func exactProbeArgs(step exactStep) ([]string, string) {
	code := exactCode(step.Run)
	if step.Uses != "" || len(code) != 1 {
		return nil, "it does not run the probe alone"
	}
	m := exactProbeCall.FindStringSubmatch(exactNormalize(code[0]))
	if m == nil {
		return nil, fmt.Sprintf("its run %q is not `sh %s --payload PATH...` over literal paths", strings.TrimSpace(code[0]), exactProbeScript)
	}
	if step.Shell != "bash" {
		return nil, fmt.Sprintf("it runs in shell %q, not bash (the one shell every runner OS gives the probe)", step.Shell)
	}
	if step.WorkingDirectory != "" {
		return nil, "it sets a working directory, so its paths are not the shipping step's"
	}
	if v := strings.TrimSpace(step.ContinueOnError.Value); v != "" && v != "false" {
		return nil, fmt.Sprintf("it sets continue-on-error: %s, so a refusal does not fail the job", v)
	}
	var args []string
	for _, f := range strings.Fields(m[1]) {
		if !exactProbeWord.MatchString(f) || strings.Contains(f, "$(") {
			return nil, fmt.Sprintf("its path %q is no literal word", f)
		}
		if u := exactUnquote(f); u != f && strings.ContainsAny(exactExpr.ReplaceAllString(u, ""), "*?[") {
			return nil, fmt.Sprintf("its path %s quotes a glob, so the shell hands the probe the pattern itself, which names no file", f)
		}
		args = append(args, exactUnquote(f))
	}
	return args, ""
}

// exactRedirect is a redirection word: its operator alone (its target is the
// next word) or with its target.
var exactRedirect = regexp.MustCompile(`^\d*(?:>>?|<)&?(\S*)$`)

// exactOperands returns the words each shipping command of a run script
// takes after its marker, up to the first list operator or pipe: the paths
// it ships and the files it writes beside them. A flag is no operand (a flag
// with a path takes it as --flag=PATH), nor a redirection or a URL.
func exactOperands(run string) []string {
	var ops []string
	for _, line := range exactCode(exactNormalize(run)) {
		for _, loc := range exactShipCommand.FindAllStringIndex(line, -1) {
			skip := false
			for _, w := range strings.Fields(line[loc[1]:]) {
				if skip {
					skip = false
					continue
				}
				if w == "|" || w == "||" || w == "&&" || w == ";" || w == "&" {
					break
				}
				if r := exactRedirect.FindStringSubmatch(w); r != nil {
					skip = r[1] == ""
					continue
				}
				if strings.HasPrefix(w, "-") || strings.Contains(w, "://") {
					continue
				}
				trimmed := strings.TrimRight(w, ";)")
				if trimmed != "" {
					ops = append(ops, exactUnquote(trimmed))
				}
				if trimmed != w {
					break
				}
			}
		}
	}
	return ops
}

// exactNormalize writes every GitHub expression without its inner spacing,
// so the same expression reads the same wherever it is written.
func exactNormalize(s string) string {
	return exactExpr.ReplaceAllStringFunc(s, func(e string) string {
		return "${{" + strings.Join(strings.Fields(exactExpr.FindStringSubmatch(e)[1]), "") + "}}"
	})
}

// exactShippedPaths returns the paths a declarative shipping step ships: an
// upload's path, a release's files. A negated pattern only narrows what
// ships. ok is false for a run step, whose paths live in its script.
func exactShippedPaths(step exactStep) (paths []string, ok bool, finding string) {
	var key string
	switch {
	case exactUsesAny(step.Uses, []string{"actions/upload-artifact@"}):
		key = "path"
	case exactUsesAny(step.Uses, []string{"softprops/action-gh-release@"}):
		key = "files"
	default:
		return nil, false, ""
	}
	raw, isString := step.With[key].(string)
	if !isString || strings.TrimSpace(raw) == "" {
		return nil, true, fmt.Sprintf("its %s is %v, not the list of paths this guard reads", key, step.With[key])
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "!") {
			continue
		}
		if bare := exactExpr.ReplaceAllString(line, ""); strings.Contains(bare, "**") || strings.ContainsAny(bare, "[{") {
			return nil, true, fmt.Sprintf("its %s %q uses a glob form the probe's shell expands differently from the action", key, line)
		}
		paths = append(paths, exactNormalize(line))
	}
	return paths, true, ""
}

// exactBinaryWorkflowFindings holds a binary workflow to its probe steps:
// every shipping step is immediately preceded, in its job, by a probe step
// over the paths it ships, which runs whenever the shipping step does and
// fails the job when it refuses.
func (tree exactTree) exactBinaryWorkflowFindings(name string) []string {
	var findings []string
	wf := tree.workflows[name]
	if wf.Defaults.Run.WorkingDirectory != "" {
		findings = append(findings, fmt.Sprintf("%s/%s: [probe] defaults.run.working-directory moves every probe away from the paths its shipping step names", exactWorkflowDir, name))
	}
	shipping := 0
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		job := wf.Jobs[jobName]
		if job.Defaults.Run.WorkingDirectory != "" {
			findings = append(findings, fmt.Sprintf("%s/%s job %s: [probe] defaults.run.working-directory moves every probe away from the paths its shipping step names", exactWorkflowDir, name, jobName))
		}
		for i, step := range job.Steps {
			if len(tree.exactAllShipMarkers(step)) == 0 {
				continue
			}
			shipping++
			where := fmt.Sprintf("%s/%s job %s step %q", exactWorkflowDir, name, jobName, cmp.Or(step.Name, step.Uses))
			if exactStatusFn.MatchString(step.If) {
				findings = append(findings, fmt.Sprintf("%s: [probe] runs if %q, a status function that runs it after its probe failed", where, step.If))
			}
			if i == 0 {
				findings = append(findings, where+": [probe] ships and no probe step precedes it")
				continue
			}
			probe := job.Steps[i-1]
			args, why := exactProbeArgs(probe)
			if why != "" {
				findings = append(findings, fmt.Sprintf("%s: [probe] ships and the step before it (%q) is no probe step: %s", where, cmp.Or(probe.Name, probe.Uses), why))
				continue
			}
			if probe.If != "" && probe.If != step.If {
				findings = append(findings, fmt.Sprintf("%s: [probe] its probe runs if %q and it runs if %q: it can ship what no probe read", where, probe.If, step.If))
			}
			for _, arg := range args {
				for _, m := range exactShellVar.FindAllStringSubmatch(arg, -1) {
					if fmt.Sprint(probe.Env[m[1]]) != fmt.Sprint(step.Env[m[1]]) {
						findings = append(findings, fmt.Sprintf("%s: [probe] its probe reads $%s as %v and it as %v: the same words name different files", where, m[1], probe.Env[m[1]], step.Env[m[1]]))
					}
				}
			}
			paths, declarative, finding := exactShippedPaths(step)
			switch {
			case finding != "":
				findings = append(findings, fmt.Sprintf("%s: [probe] %s", where, finding))
			case declarative:
				for _, p := range paths {
					if !slices.Contains(args, p) {
						findings = append(findings, fmt.Sprintf("%s: [probe] ships %q and its probe step does not name it (probed: %q)", where, p, args))
					}
				}
			default:
				if step.WorkingDirectory != "" {
					findings = append(findings, fmt.Sprintf("%s: [probe] sets a working directory, so its paths are not its probe's", where))
				}
				ops := exactOperands(step.Run)
				for _, arg := range args {
					if !slices.Contains(ops, arg) {
						findings = append(findings, fmt.Sprintf("%s: [probe] its probe names %q, which no command of it that ships takes (operands: %q): the probe reads something else than it ships", where, arg, ops))
					}
				}
				for _, op := range ops {
					if !slices.Contains(args, op) {
						findings = append(findings, fmt.Sprintf("%s: [probe] ships %q and its probe step does not name it (probed: %q)", where, op, args))
					}
				}
			}
		}
	}
	if shipping == 0 {
		findings = append(findings, fmt.Sprintf("%s/%s: [probe] classified as a binary workflow and no step ships", exactWorkflowDir, name))
	}
	return findings
}

// exactImageProbeMarker opens the block every Dockerfile an image workflow
// builds ends with.
const exactImageProbeMarker = "\n# No Go binary this image ships carries the Exact build tag (ADR-181 D1).\n"

// exactImageProbeBlock is that block: %[1]s is the stage the image ships,
// %[2]s the Go image the probe runs in. The probe stage reads the buildinfo
// of every Go binary in the shipped stage and fails on the tag; the last
// stage is the shipped one, made only once the probe passed. It reads the
// shipped stage's final filesystem, not the layers under it: a tagged
// binary that a later instruction of that stage deletes or overwrites
// still ships in a lower layer.
const exactImageProbeBlock = exactImageProbeMarker + `# The exact-tag-probe stage reads the buildinfo of every Go binary in the
# %[1]s stage, however it got there, and fails the build when one was
# built with the tag; the image this file builds is the last stage, made only
# once the probe passed, with the probe's report. internal/ciguard's
# exact_release_* tests pin this block in every Dockerfile an image workflow
# builds and run its command over fixture trees.
FROM --platform=$BUILDPLATFORM %[2]s AS exact-tag-probe
WORKDIR /exact-tag-probe
RUN --mount=type=bind,from=%[1]s,target=/image \
    GOTOOLCHAIN=local go version -m /image > go-binaries && \
    awk -F '\t' 'function flush() { if (bin != "") print bin "\t" tags } !/^\t/ { flush(); bin = $0; tags = "-tags=" } $2 == "build" && $3 ~ /^-tags=/ { tags = $3; if ($3 ~ /iterion_exact/) { print "exact-tag-probe: " bin " refused, built with " $3 > "/dev/stderr"; bad = 1 } } END { flush(); exit bad }' go-binaries > report

FROM %[1]s
COPY --from=exact-tag-probe /exact-tag-probe/report /usr/share/iterion/exact-tag-probe.txt
`

var (
	// exactNamedContext is a named build context handed on a command line or
	// in a build action's build-contexts input; exactBakeContexts the
	// contexts of a bake target.
	exactNamedContext = regexp.MustCompile(`--build-context[=\s]+"?([A-Za-z0-9_.-]+)=|^\s*(?:build-contexts:\s*\|?\s*)?([A-Za-z0-9_.-]+)=(?:docker-image|target|oci-layout|https?|\.|/)`)
	exactBakeContexts = regexp.MustCompile(`"contexts"\s*:\s*\{([^}]*)\}`)
	// exactBakeTarget is a bake target declared inline: its context and its
	// Dockerfile.
	exactBakeTarget     = regexp.MustCompile(`"context"\s*:\s*"([^"$]+)"\s*,\s*"dockerfile"\s*:\s*"([^"$]+)"`)
	exactProbeStageFrom = regexp.MustCompile(`(?m)^FROM --platform=\$BUILDPLATFORM (golang:[^\s@]+@sha256:[0-9a-f]{64}) AS exact-tag-probe$`)
	exactProbeMount     = regexp.MustCompile(`(?m)^RUN --mount=type=bind,from=([A-Za-z0-9_.-]+),target=/image \\$`)
)

// exactDockerfileProbe splits a Dockerfile into its own instructions and the
// probe block it ends with, and returns the stage that block ships.
func exactDockerfileProbe(text string) (head, block, stage, finding string) {
	i := strings.LastIndex(text, exactImageProbeMarker)
	if i < 0 {
		return text, "", "", "[image] does not end with the exact-tag-probe stage: what it builds ships unprobed"
	}
	head, block = text[:i], text[i:]
	from := exactProbeStageFrom.FindStringSubmatch(block)
	mount := exactProbeMount.FindStringSubmatch(block)
	if from == nil || mount == nil {
		return head, block, "", "[image] its exact-tag-probe block names no Go image or no shipped stage"
	}
	stage = mount[1]
	if want := fmt.Sprintf(exactImageProbeBlock, stage, from[1]); block != want {
		return head, block, stage, fmt.Sprintf("[image] its exact-tag-probe block is not the pinned one (or something follows it): want\n%s", want)
	}
	if !regexp.MustCompile(`(?im)^FROM\s+.*\s+AS\s+` + regexp.QuoteMeta(stage) + `\s*$`).MatchString(head) {
		return head, block, stage, fmt.Sprintf("[image] its probe reads stage %q, which no FROM before it names", stage)
	}
	if regexp.MustCompile(`(?im)^FROM\s+.*\s+AS\s+exact-tag-probe\s*$`).MatchString(head) {
		return head, block, stage, "[image] a stage before the probe block is named exact-tag-probe too"
	}
	return head, block, stage, ""
}

// exactImageBuilds returns the Dockerfiles the image workflows build, and
// what they hand those builds that could bypass the probe stage: a target
// stage, a named context replacing a stage.
func (tree exactTree) exactImageBuilds() (dockerfiles, contexts, findings []string) {
	for _, name := range slices.Sorted(maps.Keys(exactImageWorkflows)) {
		where := exactWorkflowDir + "/" + name
		wf, present := tree.workflows[name]
		if !present {
			continue
		}
		for _, line := range exactCode(tree.texts[name]) {
			if regexp.MustCompile(`(?:^|\s)(?:target:|--target\b|"target"\s*:)`).MatchString(line) {
				findings = append(findings, fmt.Sprintf("%s: [image] selects a build target (%q): the image is the Dockerfile's last stage, which the probe gates", where, strings.TrimSpace(line)))
			}
			for _, m := range exactNamedContext.FindAllStringSubmatch(line, -1) {
				contexts = append(contexts, where+": "+cmp.Or(m[1], m[2]))
			}
			if m := exactBakeContexts.FindStringSubmatch(line); m != nil {
				for _, k := range regexp.MustCompile(`"([^"]+)"\s*:`).FindAllStringSubmatch(m[1], -1) {
					contexts = append(contexts, where+": "+k[1])
				}
			}
		}
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			if job.Uses == "./"+exactWorkflowDir+"/_build-image.yml" {
				file, _ := job.With["file"].(string)
				if file == "" || strings.Contains(file, "$") {
					findings = append(findings, fmt.Sprintf("%s job %s: [image] builds Dockerfile %q, which this guard cannot resolve to a file", where, jobName, file))
				} else {
					dockerfiles = append(dockerfiles, file)
				}
			}
			for _, step := range job.Steps {
				if exactUsesAny(step.Uses, []string{"docker/build-push-action@", "SocialGouv/buildkit-operator@"}) {
					file, _ := step.With["file"].(string)
					context, _ := step.With["context"].(string)
					if file == "" {
						file = path.Join(cmp.Or(context, "."), "Dockerfile")
					}
					if name == "_build-image.yml" && file == "${{ inputs.file }}" {
						continue // resolved at every caller above
					}
					if strings.Contains(file, "$") {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] step %q builds Dockerfile %q, which this guard cannot resolve", where, jobName, step.Name, file))
						continue
					}
					dockerfiles = append(dockerfiles, file)
				}
				if regexp.MustCompile(`\bbuildx\s+bake\b`).MatchString(step.Run) {
					targets := exactBakeTarget.FindAllStringSubmatch(step.Run, -1)
					if len(targets) == 0 {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] step %q bakes targets it does not declare inline as {\"context\": ..., \"dockerfile\": ...}: this guard cannot resolve their Dockerfiles", where, jobName, step.Name))
					}
					for _, m := range targets {
						dockerfiles = append(dockerfiles, path.Join(m[1], m[2]))
					}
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
						}
					}
					if len(fields) == 0 {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] an image build without a context: %q", where, jobName, line))
						continue
					}
					context := exactUnquote(fields[len(fields)-1])
					file = cmp.Or(file, path.Join(context, "Dockerfile"))
					if strings.HasPrefix(context, "-") || strings.Contains(file, "$") {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] an image build whose Dockerfile this guard cannot resolve: %q", where, jobName, line))
						continue
					}
					dockerfiles = append(dockerfiles, file)
				}
			}
		}
	}
	slices.Sort(dockerfiles)
	return slices.Compact(dockerfiles), contexts, findings
}

// exactTaskfile is the part of Taskfile.yml the tripwire reads.
type exactTaskfile struct {
	Env   yaml.Node            `yaml:"env"`
	Vars  yaml.Node            `yaml:"vars"`
	Tasks map[string]yaml.Node `yaml:"tasks"`
}

// exactTaskClosure returns the Taskfile tasks the binary workflows call,
// with every task they reach through deps and cmds, and the code of each.
func (tree exactTree) exactTaskClosure(t *testing.T, tf exactTaskfile) (map[string]string, []string) {
	t.Helper()
	var queue, findings []string
	for _, name := range slices.Sorted(maps.Keys(exactBinaryWorkflows)) {
		wf := tree.workflows[name]
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			for _, step := range wf.Jobs[jobName].Steps {
				for _, line := range exactCode(step.Run) {
					for _, m := range exactTaskCall.FindAllStringSubmatch(line, -1) {
						re := regexp.MustCompile("^" + exactTaskVar.ReplaceAllString(regexp.QuoteMeta(m[1]), "[^:]+") + "$")
						matched := 0
						for task := range tf.Tasks {
							if re.MatchString(task) {
								queue = append(queue, task)
								matched++
							}
						}
						if matched == 0 {
							findings = append(findings, fmt.Sprintf("%s/%s job %s: [tripwire] calls task %q, which Taskfile.yml does not define", exactWorkflowDir, name, jobName, m[1]))
						}
					}
				}
			}
		}
	}
	closure := map[string]string{}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if _, seen := closure[name]; seen {
			continue
		}
		node, ok := tf.Tasks[name]
		if !ok {
			findings = append(findings, fmt.Sprintf("Taskfile.yml: [tripwire] task %q is called by a shipped build and not defined", name))
			continue
		}
		text, err := yaml.Marshal(&node)
		if err != nil {
			t.Fatal(err)
		}
		closure[name] = string(text)
		var task struct {
			Cmds []yaml.Node `yaml:"cmds"`
			Deps []yaml.Node `yaml:"deps"`
		}
		if err := node.Decode(&task); err != nil {
			t.Fatalf("decode Taskfile.yml task %q: %v", name, err)
		}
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

// exactTripwireFindings reports the tag's name in a build source of what
// ships: the shipping workflows, the Dockerfiles the image workflows build
// (outside their pinned probe block), the Taskfile tasks the binary
// workflows call with the Taskfile's global env and vars, the wails.json of
// every directory those tasks run wails in, the repository scripts the
// binary workflows run, and scripts/build.sh. The probe script names the
// tag and builds nothing.
func (tree exactTree) exactTripwireFindings(t *testing.T, dockerfiles []string) (findings []string, covered map[string]string) {
	t.Helper()
	covered = map[string]string{}
	scan := func(rel, text string) {
		for i, line := range strings.Split(text, "\n") {
			if strings.Contains(line, exactTag) {
				findings = append(findings, fmt.Sprintf("%s:%d: [tripwire] names %s in the build source of what ships: %q", rel, i+1, exactTag, strings.TrimSpace(line)))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(tree.texts)) {
		if exactBinaryWorkflows[name] != "" || exactImageWorkflows[name] != "" {
			covered[exactWorkflowDir+"/"+name] = "workflow"
			scan(exactWorkflowDir+"/"+name, tree.texts[name])
		}
	}
	for _, rel := range dockerfiles {
		head, _, _, _ := exactDockerfileProbe(string(mustRead(t, filepath.Join(tree.root, rel))))
		covered[rel] = "dockerfile"
		scan(rel, head)
	}
	var tf exactTaskfile
	if err := yaml.Unmarshal(mustRead(t, filepath.Join(tree.root, "Taskfile.yml")), &tf); err != nil {
		t.Fatalf("parse Taskfile.yml: %v", err)
	}
	closure, taskFindings := tree.exactTaskClosure(t, tf)
	findings = append(findings, taskFindings...)
	if len(closure) > 0 {
		covered["Taskfile.yml"] = "taskfile"
		for _, global := range []yaml.Node{tf.Env, tf.Vars} {
			text, err := yaml.Marshal(&global)
			if err != nil {
				t.Fatal(err)
			}
			scan("Taskfile.yml (global env and vars)", string(text))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(closure)) {
		scan(fmt.Sprintf("Taskfile.yml task %s", name), closure[name])
		var task struct {
			Dir string `yaml:"dir"`
		}
		node := tf.Tasks[name]
		if err := node.Decode(&task); err != nil {
			t.Fatal(err)
		}
		if task.Dir != "" && strings.Contains(closure[name], "wails ") {
			rel := path.Join(task.Dir, "wails.json")
			covered[rel] = "wails"
			scan(rel, string(mustRead(t, filepath.Join(tree.root, rel))))
		}
	}
	scripts := slices.Clone(exactExtraSources)
	for _, name := range slices.Sorted(maps.Keys(exactBinaryWorkflows)) {
		wf := tree.workflows[name]
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			for _, step := range wf.Jobs[jobName].Steps {
				for _, ref := range exactScriptRefs(step.Run) {
					if ref != exactProbeScript {
						scripts = append(scripts, ref)
					}
				}
			}
		}
	}
	slices.Sort(scripts)
	for _, rel := range slices.Compact(scripts) {
		covered[rel] = "script"
		scan(rel, string(mustRead(t, filepath.Join(tree.root, rel))))
	}
	return findings, covered
}

// exactSourceFindings is the whole guard over one repository root.
func exactSourceFindings(t *testing.T, root string) (findings []string, covered map[string]string) {
	t.Helper()
	tree := readExactTree(t, root)
	findings = append(findings, tree.exactClassificationFindings()...)
	for _, name := range slices.Sorted(maps.Keys(exactBinaryWorkflows)) {
		if _, ok := tree.workflows[name]; ok {
			findings = append(findings, tree.exactBinaryWorkflowFindings(name)...)
		}
	}
	dockerfiles, contexts, imageFindings := tree.exactImageBuilds()
	findings = append(findings, imageFindings...)
	gated := map[string]bool{"exact-tag-probe": true}
	for _, rel := range dockerfiles {
		_, _, stage, finding := exactDockerfileProbe(string(mustRead(t, filepath.Join(root, rel))))
		if finding != "" {
			findings = append(findings, rel+": "+finding)
		}
		gated[stage] = true
	}
	for _, c := range contexts {
		where, name, _ := strings.Cut(c, ": ")
		if gated[name] {
			findings = append(findings, fmt.Sprintf("%s: [image] hands a build the named context %q, which replaces the probe stage or the stage it reads", where, name))
		}
	}
	tripwire, covered := tree.exactTripwireFindings(t, dockerfiles)
	findings = append(findings, tripwire...)
	for rel := range tree.scripts {
		if covered[rel] == "" {
			covered[rel] = "ship commands"
		}
	}
	slices.Sort(findings)
	return findings, covered
}

// TestNoReleaseShipsUnprobed is the source guard of ADR-181 D1 over this
// tree: every workflow that ships is classified, every shipping step of a
// binary workflow is immediately preceded by a probe step over what it
// ships, every Dockerfile an image workflow builds ends with the probe stage
// gating its image, and the tag's name is in no build source of what ships.
//
// Mutations seen red on this tree are listed on
// TestExactSourceGuardRefusesEachBreach, which breaks a copy of each file.
func TestNoReleaseShipsUnprobed(t *testing.T) {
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
		"Dockerfile", "Dockerfile.runner-devbox", "sandbox/finalize/Dockerfile", "ci/arc-runner/Dockerfile",
		"Taskfile.yml", "cmd/iterion-desktop/wails.json", "scripts/build.sh",
	} {
		if covered[want] == "" {
			t.Errorf("the guard did not cover %s, a build source of what ships: the derivation from the workflows broke", want)
		}
	}
}

// exactSourceFiles reads every file the source guard reads — the workflows,
// Taskfile.yml and each covered build source — after checking the guard is
// green on this tree.
func exactSourceFiles(t *testing.T) map[string]string {
	t.Helper()
	findings, covered := exactSourceFindings(t, "../..")
	if len(findings) > 0 {
		t.Fatalf("the source guard is red on this tree (%d findings, first: %s) — the breach witnesses need a green baseline", len(findings), findings[0])
	}
	files := []string{"Taskfile.yml"}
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
	read := map[string]string{}
	for _, rel := range files {
		read[rel] = string(mustRead(t, filepath.Join("../..", rel)))
	}
	return read
}

// exactEdit replaces the one occurrence of old in root/rel.
func exactEdit(t *testing.T, root, rel, old, replacement string) {
	t.Helper()
	full := filepath.Join(root, rel)
	text := string(mustRead(t, full))
	if n := strings.Count(text, old); n != 1 {
		t.Fatalf("%s holds %d occurrences of %q, want exactly 1 — the breach would land elsewhere or nowhere", rel, n, old)
	}
	if err := os.WriteFile(full, []byte(strings.Replace(text, old, replacement, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestExactSourceGuardRefusesEachBreach breaks a copy of this tree in each
// way the guard exists to refuse, one breach per case, and requires the
// finding that names it; one case adds a tag to a build nothing ships and
// requires no finding.
//
// Mutations seen red: exactBinaryWorkflowFindings' adjacency read
// `probe := job.Steps[i-1]` made to take the nearest earlier probe step
// instead — "probe step removed before the upload" passed; the tripwire's
// Taskfile scan dropped — "tag in a desktop build task" passed; the
// quoted-glob check made false — "probe that quotes a glob" passed; a probe
// argument matched as a substring of the run script instead of an operand
// — "chart probe naming the command" passed; the check that every operand
// is probed made false — both signing-step cases passed; exactScriptShipMarkers
// reading no script — the three script cases passed; its transitive read
// dropped — "another script runs" passed; a script's ship command allowed
// as its class's route — both upload-script cases passed; the binary
// workflows' action list check made false — "an action this guard does not
// know" passed; the sbom-action input check made false — "SBOM action
// uploading" passed; exactTaskCall back to a name right after `task` —
// "called with a flag" passed.
func TestExactSourceGuardRefusesEachBreach(t *testing.T) {
	const (
		release = exactWorkflowDir + "/release.yml"
		desktop = exactWorkflowDir + "/desktop-release.yml"
		ciImage = exactWorkflowDir + "/ci-runner-image.yml"
		docs    = exactWorkflowDir + "/docs.yml"
	)
	uploadProbe := "      - name: Probe what the artifact uploads\n        shell: bash\n        run: sh scripts/ci/exact-tag-probe.sh --payload iterion-${{ matrix.goos }}-${{ matrix.goarch }}* iterion-sbom.spdx.json iterion-sbom.cdx.json\n\n"
	dockerBuild := `run: docker build --pull --tag "$CI_RUNNER_IMAGE" --label "org.opencontainers.image.revision=$GITHUB_SHA" ci/arc-runner`
	files := exactSourceFiles(t)
	for _, tc := range []struct {
		name   string
		breach func(t *testing.T, root string)
		want   string // a substring of the finding; empty: no finding
	}{
		{"probe step removed before the upload", func(t *testing.T, root string) {
			exactEdit(t, root, release, uploadProbe, "")
		}, `release.yml job build-binaries step "actions/upload-artifact@043fb46d1a93c77aae656e7c1c64a875d1fc6a0a": [probe] ships and the step before it ("Sign binary (cosign keyless OIDC)") is no probe step`},
		{"probe step moved one step earlier", func(t *testing.T, root string) {
			exactEdit(t, root, release, uploadProbe, "")
			exactEdit(t, root, release, "      - name: Sign binary (cosign keyless OIDC)\n", uploadProbe+"      - name: Sign binary (cosign keyless OIDC)\n")
		}, `release.yml job build-binaries step "actions/upload-artifact@043fb46d1a93c77aae656e7c1c64a875d1fc6a0a": [probe] ships and the step before it ("Sign binary (cosign keyless OIDC)") is no probe step`},
		{"probe names fewer paths than the upload ships", func(t *testing.T, root string) {
			exactEdit(t, root, release, " iterion-sbom.spdx.json iterion-sbom.cdx.json\n\n      - uses: actions/upload-artifact", " iterion-sbom.spdx.json\n\n      - uses: actions/upload-artifact")
		}, `ships "iterion-sbom.cdx.json" and its probe step does not name it`},
		{"probe of a signing step names another file", func(t *testing.T, root string) {
			exactEdit(t, root, release, `--payload "${BIN}"`, `--payload "${BINARY}"`)
		}, `its probe names "${BINARY}", which no command of it that ships takes`},
		{"probe reads the same words with another env", func(t *testing.T, root string) {
			exactEdit(t, root, desktop, "      - name: Probe the artefacts before signing them\n        shell: bash\n        env:\n          ARTIFACT_NAME: ${{ matrix.artifact_name }}\n", "      - name: Probe the artefacts before signing them\n        shell: bash\n        env:\n          ARTIFACT_NAME: ${{ matrix.platform }}\n")
		}, `its probe reads $ARTIFACT_NAME as ${{ matrix.platform }}`},
		{"probe that cannot fail the job", func(t *testing.T, root string) {
			exactEdit(t, root, desktop, "      - name: Probe what the release attaches\n", "      - name: Probe what the release attaches\n        continue-on-error: true\n")
		}, "continue-on-error: true, so a refusal does not fail the job"},
		{"probe piped into another command", func(t *testing.T, root string) {
			exactEdit(t, root, release, "--payload artifacts/*\n", "--payload artifacts/* | tee probe.log\n")
		}, `its path "|" is no literal word`},
		{"probe in another shell", func(t *testing.T, root string) {
			exactEdit(t, root, desktop, "      - name: Probe what the release attaches\n        shell: bash\n", "      - name: Probe what the release attaches\n        shell: pwsh\n")
		}, `it runs in shell "pwsh", not bash`},
		{"probe skipped when the upload runs", func(t *testing.T, root string) {
			exactEdit(t, root, desktop, "      - name: Probe what the artifact uploads\n", "      - name: Probe what the artifact uploads\n        if: matrix.package == 'zip'\n")
		}, `its probe runs if "matrix.package == 'zip'" and it runs if ""`},
		{"release that runs after a failed probe", func(t *testing.T, root string) {
			exactEdit(t, root, desktop, "      - name: Attach artefacts to release\n", "      - name: Attach artefacts to release\n        if: always()\n")
		}, `runs if "always()", a status function`},
		{"binary workflow pushing an image", func(t *testing.T, root string) {
			exactEdit(t, root, release, "      - name: Push chart to OCI\n", "      - name: Push an image\n        run: docker push ghcr.io/socialgouv/iterion:x\n\n      - name: Push chart to OCI\n")
		}, `[route] runs docker push, a route its class (binary workflow) does not ship through`},
		{"non-binary upload releasing", func(t *testing.T, root string) {
			exactEdit(t, root, docs, "        uses: actions/upload-pages-artifact@", "        run: gh release upload v1 site.zip\n      - uses: actions/upload-pages-artifact@")
		}, `[route] runs gh release upload, a route its class (non-binary upload) does not ship through`},
		{"new uploading workflow nobody classified", func(t *testing.T, root string) {
			writeFiles(t, root, map[string]string{exactWorkflowDir + "/exact-lane.yml": "on: push\njobs:\n  lane:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/upload-artifact@v7\n        with:\n          name: report\n          path: report.json\n"})
		}, "exact-lane.yml: [unclassified] ships (uses actions/upload-artifact)"},
		{"classified workflow gone", func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, docs)); err != nil {
				t.Fatal(err)
			}
		}, "docs.yml: [stale] classified by the release guard but absent"},
		{"Dockerfile without the probe stage", func(t *testing.T, root string) {
			text := string(mustRead(t, filepath.Join(root, "sandbox/rgaa/Dockerfile")))
			head, _, _, _ := exactDockerfileProbe(text)
			writeFiles(t, root, map[string]string{"sandbox/rgaa/Dockerfile": head})
		}, "sandbox/rgaa/Dockerfile: [image] does not end with the exact-tag-probe stage"},
		{"probe stage that never refuses", func(t *testing.T, root string) {
			exactEdit(t, root, "Dockerfile", "bad = 1", "bad = 0")
		}, "Dockerfile: [image] its exact-tag-probe block is not the pinned one"},
		{"instruction after the probe gate", func(t *testing.T, root string) {
			exactEdit(t, root, "ci/arc-runner/Dockerfile", "/usr/share/iterion/exact-tag-probe.txt\n", "/usr/share/iterion/exact-tag-probe.txt\nCOPY tool /usr/local/bin/tool\n")
		}, "ci/arc-runner/Dockerfile: [image] its exact-tag-probe block is not the pinned one"},
		{"probe reading a stage the file never names", func(t *testing.T, root string) {
			exactEdit(t, root, "Dockerfile.runner-devbox", " AS runner\n", " AS devbox\n")
		}, `Dockerfile.runner-devbox: [image] its probe reads stage "runner", which no FROM before it names`},
		{"new Dockerfile built without the probe stage", func(t *testing.T, root string) {
			writeFiles(t, root, map[string]string{"Dockerfile.extra": "FROM debian:12-slim\nCOPY iterion /usr/local/bin/iterion\n"})
			exactEdit(t, root, ciImage, dockerBuild, `run: docker build --pull --tag "$CI_RUNNER_IMAGE" -f Dockerfile.extra ci/arc-runner`)
		}, "Dockerfile.extra: [image] does not end with the exact-tag-probe stage"},
		{"bake target with a Dockerfile nobody probes", func(t *testing.T, root string) {
			writeFiles(t, root, map[string]string{"sandbox/finalize/Dockerfile.bake": "FROM debian:12-slim\n"})
			exactEdit(t, root, exactWorkflowDir+"/_build-image.yml", `"context": "sandbox/finalize", "dockerfile": "Dockerfile",`, `"context": "sandbox/finalize", "dockerfile": "Dockerfile.bake",`)
		}, "sandbox/finalize/Dockerfile.bake: [image] does not end with the exact-tag-probe stage"},
		{"bake file this guard cannot read", func(t *testing.T, root string) {
			exactEdit(t, root, ciImage, dockerBuild, `run: docker buildx bake -f docker-bake.hcl --push runner`)
		}, "bakes targets it does not declare inline"},
		{"image build selecting a target", func(t *testing.T, root string) {
			exactEdit(t, root, ciImage, dockerBuild, `run: docker build --pull --target runner --tag "$CI_RUNNER_IMAGE" ci/arc-runner`)
		}, "[image] selects a build target"},
		{"image build replacing the shipped stage", func(t *testing.T, root string) {
			exactEdit(t, root, ciImage, dockerBuild, `run: docker build --pull --build-context runner=docker-image://debian:12-slim --tag "$CI_RUNNER_IMAGE" ci/arc-runner`)
		}, `hands a build the named context "runner"`},
		{"tag in a release workflow", func(t *testing.T, root string) {
			exactEdit(t, root, desktop, "      GOTOOLCHAIN: auto\n", "      GOTOOLCHAIN: auto\n      GOFLAGS: -tags=iterion_exact\n")
		}, "desktop-release.yml:"},
		{"tag in a Dockerfile's own instructions", func(t *testing.T, root string) {
			exactEdit(t, root, "Dockerfile", "ENV CGO_ENABLED=0 ", "ENV GOFLAGS=-tags=iterion_exact\nENV CGO_ENABLED=0 ")
		}, "Dockerfile:"},
		{"tag in a desktop build task", func(t *testing.T, root string) {
			exactEdit(t, root, "Taskfile.yml", "-nsis -o iterion-desktop-windows-amd64.exe", "-nsis -tags iterion_exact -o iterion-desktop-windows-amd64.exe")
		}, "Taskfile.yml task desktop:build:windows:amd64"},
		{"tag in the Taskfile's global vars", func(t *testing.T, root string) {
			exactEdit(t, root, "Taskfile.yml", "\nvars:\n", "\nvars:\n  EXTRA_TAGS: iterion_exact\n")
		}, "Taskfile.yml (global env and vars)"},
		{"tag in scripts/build.sh", func(t *testing.T, root string) {
			exactEdit(t, root, "scripts/build.sh", "CGO_ENABLED=0 go build", "CGO_ENABLED=0 go build -tags iterion_exact")
		}, "scripts/build.sh:"},
		{"tag in a script a release step runs", func(t *testing.T, root string) {
			exactEdit(t, root, "scripts/desktop/build-appimage.sh", "set -euo pipefail\n", "set -euo pipefail\nexport GOFLAGS=-tags=iterion_exact\n")
		}, "scripts/desktop/build-appimage.sh:"},
		{"tag in the wails.json the desktop build reads", func(t *testing.T, root string) {
			text := string(mustRead(t, filepath.Join(root, "cmd/iterion-desktop/wails.json")))
			writeFiles(t, root, map[string]string{"cmd/iterion-desktop/wails.json": strings.Replace(text, "{", "{\n  \"build:tags\": \"iterion_exact\",", 1)})
		}, "cmd/iterion-desktop/wails.json:"},
		{"probe that quotes a glob", func(t *testing.T, root string) {
			exactEdit(t, root, release, "--payload iterion-${{ matrix.goos }}-${{ matrix.goarch }}* iterion-sbom", "--payload 'iterion-${{ matrix.goos }}-${{ matrix.goarch }}*' iterion-sbom")
		}, "quotes a glob, so the shell hands the probe the pattern itself"},
		{"chart probe naming the command, not the chart", func(t *testing.T, root string) {
			exactEdit(t, root, release, "--payload dist/iterion-*.tgz\n", "--payload helm\n")
		}, `its probe names "helm", which no command of it that ships takes`},
		{"signing probe naming the signature, not the binary", func(t *testing.T, root string) {
			exactEdit(t, root, release, `--payload "${BIN}"`, `--payload "${BIN}.sig"`)
		}, `ships "${BIN}" and its probe step does not name it`},
		{"signing step that also uploads a file its probe does not name", func(t *testing.T, root string) {
			exactEdit(t, root, release, "            --output-certificate=\"${BIN}.pem\"\n", "            --output-certificate=\"${BIN}.pem\"\n          gh release upload \"$GITHUB_REF_NAME\" build/other-binary\n")
		}, `ships "build/other-binary" and its probe step does not name it`},
		{"release uploading through a repository script", func(t *testing.T, root string) {
			writeFiles(t, root, map[string]string{"scripts/ci/upload-assets.sh": "#!/bin/sh\ngh release upload \"$1\" build/iterion-exact\n"})
			exactEdit(t, root, release, "\n  # No `needs:` — chart packaging", "\n      - name: Upload extra assets\n        run: bash scripts/ci/upload-assets.sh \"${GITHUB_REF_NAME}\"\n\n  # No `needs:` — chart packaging")
		}, "[route] runs scripts/ci/upload-assets.sh, which runs gh release upload"},
		{"release uploading through a script another script runs", func(t *testing.T, root string) {
			writeFiles(t, root, map[string]string{
				"scripts/ci/release-extras.sh": "#!/bin/sh\nbash scripts/ci/upload-assets.sh \"$1\"\n",
				"scripts/ci/upload-assets.sh":  "#!/bin/sh\ngh release upload \"$1\" build/iterion-exact\n",
			})
			exactEdit(t, root, release, "\n  # No `needs:` — chart packaging", "\n      - name: Release extras\n        run: bash scripts/ci/release-extras.sh \"${GITHUB_REF_NAME}\"\n\n  # No `needs:` — chart packaging")
		}, "[route] runs scripts/ci/upload-assets.sh, which runs gh release upload"},
		{"workflow running a script this guard cannot read", func(t *testing.T, root string) {
			writeFiles(t, root, map[string]string{exactWorkflowDir + "/exact-lane.yml": "on: push\njobs:\n  lane:\n    runs-on: ubuntu-latest\n    steps:\n      - run: bash scripts/ci/generated-at-run-time.sh\n"})
		}, "exact-lane.yml: [unclassified] ships (runs scripts/ci/generated-at-run-time.sh, which this guard cannot read"},
		{"release uploading through an action this guard does not know", func(t *testing.T, root string) {
			exactEdit(t, root, release, "\n  # No `needs:` — chart packaging", "\n      - uses: shogo82148/actions-upload-release-asset@v1\n        with:\n          asset_path: build/iterion-exact\n\n  # No `needs:` — chart packaging")
		}, "[route] uses shogo82148/actions-upload-release-asset@v1, which is neither a ship action this guard reads nor a known quiet one"},
		{"SBOM action uploading to the release", func(t *testing.T, root string) {
			exactEdit(t, root, release, "          output-file: iterion-sbom.cdx.json\n          upload-artifact: false\n          upload-release-assets: false\n", "          output-file: iterion-sbom.cdx.json\n          upload-artifact: false\n          upload-release-assets: true\n")
		}, "[route] sets upload-release-assets to true, not false"},
		{"tag in a desktop build task called with a flag", func(t *testing.T, root string) {
			exactEdit(t, root, desktop, "linux/amd64)      task desktop:build:linux:amd64 ;;", "linux/amd64)      task --silent desktop:build:linux:amd64 ;;")
			exactEdit(t, root, "Taskfile.yml", "  desktop:build:linux:amd64:\n    desc: Build Iterion Desktop for Linux amd64 (production with DevTools enabled)\n", "  desktop:build:linux:amd64:\n    desc: Build Iterion Desktop for Linux amd64 (production with DevTools enabled)\n    env:\n      GOFLAGS: -tags=iterion_exact\n")
		}, "Taskfile.yml task desktop:build:linux:amd64"},
		{"tag in a task nothing that ships calls", func(t *testing.T, root string) {
			exactEdit(t, root, "Taskfile.yml", "\ntasks:\n", "\ntasks:\n  test:exact:\n    cmds:\n      - go test -tags iterion_exact ./pkg/store/...\n")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, files)
			tc.breach(t, root)
			findings, _ := exactSourceFindings(t, root)
			if tc.want == "" {
				if len(findings) > 0 {
					t.Fatalf("the guard refused a tag no shipped build reads:\n%s", strings.Join(findings, "\n"))
				}
				return
			}
			for _, f := range findings {
				if strings.Contains(f, tc.want) {
					return
				}
			}
			t.Fatalf("no finding names %q; findings:\n%s", tc.want, strings.Join(findings, "\n"))
		})
	}
}

// TestExactSourceGuardReadsEveryShipRoute adds a workflow nobody classified
// that ships through one route each, in a run step or in a github-script
// script, and requires the [unclassified] finding naming it.
//
// Mutations seen red: exactShipCommand back to its former routes — every
// case passed; the string inputs of a step left unread — the github-script
// case passed.
func TestExactSourceGuardReadsEveryShipRoute(t *testing.T) {
	files := exactSourceFiles(t)
	lane := func(step string) string {
		return "on: push\njobs:\n  lane:\n    runs-on: ubuntu-latest\n    steps:\n" + step
	}
	run := func(cmd string) string {
		return lane("      - run: |\n          " + cmd + "\n")
	}
	for _, tc := range []struct{ name, workflow, want string }{
		{"pnpm publish", run("cd sdks/js && corepack pnpm publish --no-git-checks"), "runs pnpm publish"},
		{"yarn npm publish", run("yarn npm publish"), "runs yarn npm publish"},
		{"docker compose push", run("docker compose -f compose.yml push"), "runs docker compose -f compose.yml push"},
		{"docker manifest push", run("docker manifest push ghcr.io/socialgouv/iterion:edge"), "runs docker manifest push"},
		{"crane cp", run("crane cp ghcr.io/socialgouv/iterion:a ghcr.io/socialgouv/iterion:edge"), "runs crane cp"},
		{"oras cp", run("oras cp ghcr.io/socialgouv/a:1 ghcr.io/socialgouv/a:edge"), "runs oras cp"},
		{"skopeo sync", run("skopeo sync --src docker --dest docker a b"), "runs skopeo sync"},
		{"regctl image copy", run("regctl image copy a b"), "runs regctl image copy"},
		{"buildctl push=true", run("buildctl build --frontend dockerfile.v0 --output type=image,name=ghcr.io/socialgouv/iterion:edge,push=true"), "runs buildctl build"},
		{"aws s3 cp", run("aws s3 cp iterion-linux-amd64 s3://bucket/"), "runs aws s3 cp"},
		{"gsutil cp", run("gsutil cp iterion-linux-amd64 gs://bucket/"), "runs gsutil cp"},
		{"rclone copy", run("rclone copy dist remote:bucket"), "runs rclone copy"},
		{"github-script uploadReleaseAsset", lane("      - uses: actions/github-script@v8\n        with:\n          script: |\n            await github.rest.repos.uploadReleaseAsset({ owner: 'o', repo: 'r', release_id: 1, name: 'iterion', data: '' })\n"), "hands its script input uploadReleaseAsset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, files)
			writeFiles(t, root, map[string]string{exactWorkflowDir + "/exact-lane.yml": tc.workflow})
			findings, _ := exactSourceFindings(t, root)
			want := "exact-lane.yml: [unclassified] ships (" + tc.want
			for _, f := range findings {
				if strings.Contains(f, want) {
					return
				}
			}
			t.Fatalf("no finding names %q; findings:\n%s", want, strings.Join(findings, "\n"))
		})
	}
}
