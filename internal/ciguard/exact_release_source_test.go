package ciguard

import (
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
	"strings"
	"testing"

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

// The workflows that upload, push or publish anything, each with what this
// guard holds it to. TestNoReleaseBuildCanBeHandedTheExactTag derives the
// uploading set from the files and requires it to equal the union of these
// three maps, so a new uploading workflow is red until it is classified.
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
)

// exactExtraSources are build sources ADR-181 D1 names that no workflow
// reaches through a parsed step: scripts/build.sh runs from release-it's
// after:bump hook (.release-it.mjs) inside version.yml's release cut.
var exactExtraSources = []string{"scripts/build.sh"}

// Upload and push markers. A step `uses:` one of these actions, or runs one
// of these commands, ships something out of the run.
var (
	exactShipActions = []string{
		"actions/upload-artifact@", "actions/upload-pages-artifact@", "actions/deploy-pages@",
		"softprops/action-gh-release@", "ncipollo/release-action@", "svenstaro/upload-release-action@",
		"goreleaser/goreleaser-action@", "docker/build-push-action@", "docker/bake-action@",
		"SocialGouv/buildkit-operator@",
	}
	exactShipCommand = regexp.MustCompile(`\b(?:docker\s+(?:image\s+)?push|imagetools\s+create|buildx\s+bake|helm\s+push|gh\s+release\s+(?:create|upload)|oras\s+push|crane\s+(?:push|copy|append)|skopeo\s+copy)\b`)
	// exactUploadOnlyActions are the only markers a non-binary upload may carry.
	exactUploadOnlyActions = []string{"actions/upload-artifact@", "actions/upload-pages-artifact@", "actions/deploy-pages@"}
)

var (
	exactGoCommand    = regexp.MustCompile(`\b(?:go|wails)\s+(?:build|install|run|test|vet|generate|dev)\b`)
	exactGoBuild      = regexp.MustCompile(`\b(?:go|wails)\s+build\b`)
	exactTagsOperand  = regexp.MustCompile(`(?:^|\s)--?tags(?:=|\s+)("[^"]*"|'[^']*'|\S+)`)
	exactGoflagsValue = regexp.MustCompile(`\bGOFLAGS=("[^"]*"|'[^']*'|\S*)`)
	exactOutputFlag   = regexp.MustCompile(`(?:^|\s)-o\s+("[^"]*"|'[^']*'|\S+)`)
	exactTaskCall     = regexp.MustCompile(`(?:^|[\s;&|(])task\s+"?([A-Za-z0-9_.:${}][A-Za-z0-9_.:${}-]*)"?`)
	exactTaskVar      = regexp.MustCompile(`\\\$\\\{[A-Za-z_][A-Za-z0-9_]*\\\}`)
	exactHeredocStart = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?\s*$`)
	exactProbeRun     = regexp.MustCompile(`^RUN\s+sh\s+-s\s+--\s+(.+?)\s+<<'` + exactProbeHeredocMarker + `'$`)
	exactDockerArg    = regexp.MustCompile(`^ARG\s+([A-Za-z_][A-Za-z0-9_]*)(?:=(\S*))?`)
	exactArgFeedsTags = regexp.MustCompile(`(?i)goflags|tags`)
	exactDockerBuild  = regexp.MustCompile(`\bdocker\s+build\b`)
	exactIterionImage = regexp.MustCompile(`^ghcr\.io/\$\{\{[^}]+\}\}/iterion:.+$`)
)

type exactStep struct {
	Name string         `yaml:"name"`
	Uses string         `yaml:"uses"`
	If   string         `yaml:"if"`
	Run  string         `yaml:"run"`
	Env  map[string]any `yaml:"env"`
	With map[string]any `yaml:"with"`
}

type exactJob struct {
	Uses  string         `yaml:"uses"`
	If    string         `yaml:"if"`
	Env   map[string]any `yaml:"env"`
	With  map[string]any `yaml:"with"`
	Steps []exactStep    `yaml:"steps"`
}

type exactWorkflow struct {
	Env  map[string]any      `yaml:"env"`
	Jobs map[string]exactJob `yaml:"jobs"`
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
// a shell or a Dockerfile parser acts on, one logical line per element.
func exactCode(text string) []string {
	var lines []string
	var cur strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if strings.HasSuffix(strings.TrimRight(line, " \t"), `\`) {
			cur.WriteString(strings.TrimSuffix(strings.TrimRight(line, " \t"), `\`))
			cur.WriteString(" ")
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

// shipMarkers lists what makes a workflow's steps upload, push or publish.
func (tree exactTree) shipMarkers() map[string][]string {
	direct := map[string][]string{}
	calls := map[string][]string{}
	for name, wf := range tree.workflows {
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			if callee, ok := strings.CutPrefix(job.Uses, "./"+exactWorkflowDir+"/"); ok {
				calls[name] = append(calls[name], callee)
			}
			for _, step := range job.Steps {
				for _, prefix := range exactShipActions {
					if strings.HasPrefix(step.Uses, prefix) {
						direct[name] = append(direct[name], "uses "+strings.TrimSuffix(prefix, "@"))
					}
				}
				for _, line := range exactCode(step.Run) {
					if m := exactShipCommand.FindString(line); m != "" {
						direct[name] = append(direct[name], "runs "+m)
					}
				}
			}
		}
	}
	markers := map[string][]string{}
	for name, m := range direct {
		markers[name] = append(markers[name], m...)
	}
	for changed := true; changed; {
		changed = false
		for caller, callees := range calls {
			for _, callee := range callees {
				marker := "calls " + callee
				if len(markers[callee]) > 0 && !slices.Contains(markers[caller], marker) {
					markers[caller] = append(markers[caller], marker)
					changed = true
				}
			}
		}
	}
	return markers
}

// classificationFindings requires the uploading set derived from the files
// to equal the classified one, both ways.
func (tree exactTree) classificationFindings() []string {
	var findings []string
	markers := tree.shipMarkers()
	classified := map[string]string{}
	for _, m := range []map[string]string{exactBinaryWorkflows, exactImageWorkflows, exactNonBinaryUploads} {
		for k, v := range m {
			classified[k] = v
		}
	}
	for _, name := range slices.Sorted(maps.Keys(markers)) {
		if _, ok := classified[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s/%s: [unclassified] uploads or pushes (%s) and the release guard does not cover it: add it to exactBinaryWorkflows (probe every build), exactImageWorkflows (Dockerfile rules) or exactNonBinaryUploads (with why nothing it ships is a binary)", exactWorkflowDir, name, strings.Join(markers[name], ", ")))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(classified)) {
		if _, ok := tree.workflows[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s/%s: [stale] classified by the release guard but absent", exactWorkflowDir, name))
		} else if len(markers[name]) == 0 {
			findings = append(findings, fmt.Sprintf("%s/%s: [stale] classified by the release guard but uploads and pushes nothing", exactWorkflowDir, name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(exactNonBinaryUploads)) {
		for _, m := range markers[name] {
			uploadOnly := false
			for _, prefix := range exactUploadOnlyActions {
				uploadOnly = uploadOnly || m == "uses "+strings.TrimSuffix(prefix, "@")
			}
			if !uploadOnly {
				findings = append(findings, fmt.Sprintf("%s/%s: [unclassified] classified as a non-binary upload but %s — it releases or pushes: classify it as a binary or image workflow", exactWorkflowDir, name, m))
			}
		}
		findings = append(findings, tree.uploadedBinaryFindings(name)...)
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

// workflowFindings holds a binary or image workflow's text and env maps.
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
			findings = append(findings, exactEnvFindings(fmt.Sprintf("%s job %s step %q", where, jobName, step.Name), step.Env)...)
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
				findings = append(findings, exactGoflagsFindings("Taskfile.yml global "+key+" GOFLAGS", exactUnquote(strings.TrimSpace(v)))...)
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
				findings = append(findings, exactGoflagsFindings("Taskfile.yml task "+name+" env GOFLAGS", exactUnquote(strings.TrimSpace(v)))...)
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
// every step that compiles a shipped binary runs the probe, under the same
// condition.
func (tree exactTree) binaryWorkflowFindings(t *testing.T, name string) []string {
	t.Helper()
	where := exactWorkflowDir + "/" + name
	wf := tree.workflows[name]
	var findings []string
	builds := 0
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		steps := wf.Jobs[jobName].Steps
		for i, step := range steps {
			tasks, _ := tree.taskCalls(where, step.Run)
			code := append(exactCode(step.Run), tree.taskClosureCode(t, tasks)...)
			compiles, universal := false, false
			for _, line := range code {
				compiles = compiles || exactGoBuild.MatchString(line)
				universal = universal || strings.Contains(line, "darwin/universal")
			}
			if !compiles {
				continue
			}
			builds++
			if i+1 == len(steps) || !exactRunsProbe(steps[i+1]) {
				findings = append(findings, fmt.Sprintf("%s job %s: [probe] step %q builds a shipped binary and the next step does not run %s on it", where, jobName, step.Name, exactProbeScript))
				continue
			}
			if steps[i+1].If != step.If {
				findings = append(findings, fmt.Sprintf("%s job %s: [probe] step %q runs if %q but its probe %q runs if %q: the binary can ship unprobed", where, jobName, step.Name, step.If, steps[i+1].Name, steps[i+1].If))
			}
			if universal {
				findings = append(findings, exactUniversalFindings(fmt.Sprintf("%s job %s", where, jobName), step, steps[i+1])...)
			}
		}
	}
	if builds == 0 {
		findings = append(findings, fmt.Sprintf("%s: [probe] classified as a binary workflow and no step builds a binary — the build moved where this guard cannot see it", where))
	}
	return findings
}

// exactUniversalFindings pins the darwin universal build: wails merges the
// slices with the lipo on PATH, so the build step puts the probe's
// --before-lipo hook first on PATH, and the probe step refuses a build where
// the hook probed fewer than two slices, then probes each slice of the merged
// binary. `go version -m` alone would read only the first slice.
func exactUniversalFindings(where string, build, probe exactStep) []string {
	code := strings.Join(exactCode(build.Run), "\n")
	probeCode := strings.Join(exactCode(probe.Run), "\n")
	var findings []string
	for _, want := range []string{"--before-lipo", `PATH="$hook:$PATH" task `} {
		if !strings.Contains(code, want) {
			findings = append(findings, fmt.Sprintf("%s: [probe] step %q builds a darwin universal binary without the lipo hook (%q): its slices are merged unprobed", where, build.Name, want))
		}
	}
	for _, want := range []string{"exact-tag-probe-lipo/slices", "-thin"} {
		if !strings.Contains(probeCode, want) {
			findings = append(findings, fmt.Sprintf("%s: [probe] step %q probes a darwin universal binary without checking each slice (%q)", where, probe.Name, want))
		}
	}
	return findings
}

func exactRunsProbe(step exactStep) bool {
	for _, line := range exactCode(step.Run) {
		if strings.Contains(line, exactProbeScript) {
			return true
		}
	}
	return false
}

// imageBuilds lists the Dockerfiles the image workflows build: every
// _build-image.yml call's `file:`, every `docker build` context. It also
// holds the build-args each call passes.
func (tree exactTree) imageBuilds() (dockerfiles []string, findings []string) {
	for _, name := range slices.Sorted(maps.Keys(exactImageWorkflows)) {
		where := exactWorkflowDir + "/" + name
		wf := tree.workflows[name]
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			if job.Uses == "./"+exactWorkflowDir+"/_build-image.yml" {
				file, _ := job.With["file"].(string)
				if file == "" || exactDynamic(file) {
					findings = append(findings, fmt.Sprintf("%s job %s: [image] builds Dockerfile %q, which this guard cannot resolve to a file", where, jobName, file))
				} else {
					dockerfiles = append(dockerfiles, file)
				}
				args, _ := job.With["build-args"].(string)
				for _, line := range strings.Split(args, "\n") {
					if line = strings.TrimSpace(line); line == "" {
						continue
					}
					key, value, _ := strings.Cut(line, "=")
					if !exactImageBuildArgs[key] {
						findings = append(findings, fmt.Sprintf("%s job %s: [build-arg] passes build ARG %s, outside %v: an ARG reaching the build can carry tags past this guard", where, jobName, key, slices.Sorted(maps.Keys(exactImageBuildArgs))))
					}
					if key == "ITERION_IMAGE" && !exactIterionImage.MatchString(value) {
						findings = append(findings, fmt.Sprintf("%s job %s: [build-arg] ITERION_IMAGE=%s is not the iterion image the probed Dockerfile builds", where, jobName, value))
					}
				}
			}
			for _, step := range job.Steps {
				for _, line := range exactCode(step.Run) {
					loc := exactDockerBuild.FindStringIndex(line)
					if loc == nil {
						continue
					}
					fields := strings.Fields(line[loc[1]:])
					file := ""
					for i := 0; i+1 < len(fields); i++ {
						if fields[i] == "-f" || fields[i] == "--file" {
							file = exactUnquote(fields[i+1])
						}
					}
					if len(fields) == 0 {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] `docker build` without a context", where, jobName))
						continue
					}
					context := exactUnquote(fields[len(fields)-1])
					if file == "" {
						file = path.Join(context, "Dockerfile")
					}
					if strings.HasPrefix(context, "-") || exactDynamic(file) {
						findings = append(findings, fmt.Sprintf("%s job %s: [image] `docker build` whose Dockerfile this guard cannot resolve: %q", where, jobName, line))
						continue
					}
					dockerfiles = append(dockerfiles, file)
				}
			}
		}
	}
	slices.Sort(dockerfiles)
	return slices.Compact(dockerfiles), findings
}

// dockerInstruction is one logical Dockerfile instruction, or the body of a
// heredoc it opens.
type dockerInstruction struct {
	stage   int
	text    string
	heredoc string // delimiter, when text opens a heredoc
	body    string // the heredoc's body, each line newline-terminated
}

func parseExactDockerfile(text string) []dockerInstruction {
	var out []dockerInstruction
	lines := strings.Split(text, "\n")
	stage := -1
	var cur strings.Builder
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if cur.Len() == 0 && strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if cur.Len() > 0 && strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		trimmed := strings.TrimRight(line, " \t")
		if strings.HasSuffix(trimmed, `\`) {
			cur.WriteString(strings.TrimSuffix(trimmed, `\`))
			cur.WriteString(" ")
			continue
		}
		cur.WriteString(line)
		instr := strings.TrimSpace(cur.String())
		cur.Reset()
		if instr == "" {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(instr), "FROM ") {
			stage++
		}
		d := dockerInstruction{stage: stage, text: instr}
		if m := exactHeredocStart.FindStringSubmatch(instr); m != nil {
			d.heredoc = m[1]
			var body strings.Builder
			for i++; i < len(lines) && lines[i] != d.heredoc; i++ {
				body.WriteString(lines[i])
				body.WriteString("\n")
			}
			d.body = body.String()
		}
		out = append(out, d)
	}
	return out
}

// exactDockerfileFindings holds one Dockerfile an image workflow builds.
func exactDockerfileFindings(t *testing.T, root, rel string, probe string) []string {
	t.Helper()
	instrs := parseExactDockerfile(string(mustRead(t, filepath.Join(root, rel))))
	var findings []string
	args := map[string]string{}
	type built struct {
		stage, index int
		out          string
	}
	var builds []built
	probed := map[int]map[string]int{} // stage → probed path → instruction index
	for i, d := range instrs {
		where := fmt.Sprintf("%s instruction %d", rel, i+1)
		findings = append(findings, exactLineFindings(where, d.text)...)
		if m := exactDockerArg.FindStringSubmatch(d.text); m != nil {
			args[m[1]] = m[2]
			if exactArgFeedsTags.MatchString(m[1]) {
				findings = append(findings, fmt.Sprintf("%s: [build-arg] declares ARG %s: a build ARG that feeds GOFLAGS or tags carries them past this guard", where, m[1]))
			}
		}
		if strings.HasPrefix(d.text, "FROM ") && strings.Contains(d.text, "${ITERION_IMAGE}") {
			if !strings.HasPrefix(args["ITERION_IMAGE"], "ghcr.io/socialgouv/iterion:") {
				findings = append(findings, fmt.Sprintf("%s: [image] stage FROM ${ITERION_IMAGE} defaults to %q, not the iterion image the probed Dockerfile builds", where, args["ITERION_IMAGE"]))
			}
		}
		if regexp.MustCompile(`\bgo\s+build\b`).MatchString(d.text) {
			outs := exactOutputFlag.FindAllStringSubmatch(d.text, -1)
			if len(outs) == 0 {
				findings = append(findings, fmt.Sprintf("%s: [probe] go build without -o: the probe cannot name what it built", where))
			}
			for _, m := range outs {
				builds = append(builds, built{d.stage, i, exactUnquote(m[1])})
			}
		}
		if m := regexp.MustCompile(`\bgo\s+install\s+(.*)$`).FindStringSubmatch(d.text); m != nil {
			for _, target := range strings.Fields(m[1]) {
				target = exactUnquote(target)
				if strings.HasPrefix(target, "./") || strings.HasPrefix(strings.ToLower(target), "github.com/socialgouv/iterion") {
					findings = append(findings, fmt.Sprintf("%s: [probe] go install %s: an iterion binary is built with go build -o and probed, never installed unprobed", where, target))
				}
			}
		}
		switch d.heredoc {
		case "":
		case exactProbeHeredocMarker:
			if d.body != probe {
				findings = append(findings, fmt.Sprintf("%s: [probe] the probe heredoc differs from %s: copy the script byte for byte", where, exactProbeScript))
			}
			m := exactProbeRun.FindStringSubmatch(d.text)
			if m == nil {
				findings = append(findings, fmt.Sprintf("%s: [probe] the probe heredoc runs as %q, not `RUN sh -s -- BINARY... <<'%s'`", where, d.text, exactProbeHeredocMarker))
				continue
			}
			if probed[d.stage] == nil {
				probed[d.stage] = map[string]int{}
			}
			for _, bin := range strings.Fields(m[1]) {
				probed[d.stage][exactUnquote(bin)] = i
			}
		default:
			for j, line := range exactCode(d.body) {
				findings = append(findings, exactLineFindings(fmt.Sprintf("%s heredoc line %d", where, j+1), line)...)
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
	findings = append(findings, tree.classificationFindings()...)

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
// D1 over this tree: every workflow that uploads or pushes is classified,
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
