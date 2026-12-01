package ciguard

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	mainWatchWatchPath  = "../../scripts/ci/mainwatch/watch.go"
	mainWatchGitHubPath = "../../scripts/ci/mainwatch/github.go"
)

// TestMainWatchWeighsRunsAsHeavyGateDoes ties two readings main-watch shares
// with heavy-gate.sh: the race-shard job-name predicate that weighs a run
// heavy is the same regular expression in both, and the events main-watch
// lists main's runs of are the events heavy_candidate accepts. It ties what
// each reads, not what each concludes: main-watch also requires a green rerun
// to have passed the jobs its first attempt failed, which heavy-gate does not
// check, and it never judges a dispatch run.
func TestMainWatchWeighsRunsAsHeavyGateDoes(t *testing.T) {
	gate := string(mustRead(t, heavyGateScriptPath))
	watch := string(mustRead(t, mainWatchWatchPath))
	github := string(mustRead(t, mainWatchGitHubPath))

	jq := regexp.MustCompile(`select\(\.name \| test\("((?:[^"\\]|\\.)*)"\)\)`).FindStringSubmatch(gate)
	if jq == nil {
		t.Fatalf("%s: no `select(.name | test(\"…\"))` shard predicate found", heavyGateScript)
	}
	gateShard := strings.ReplaceAll(jq[1], `\\`, `\`)
	goRe := regexp.MustCompile("raceShard = regexp\\.MustCompile\\(`([^`]*)`\\)").FindStringSubmatch(watch)
	if goRe == nil {
		t.Fatalf("%s: no raceShard regular expression found", mainWatchWatchPath)
	}
	if goRe[1] != gateShard {
		t.Errorf("main-watch's raceShard is %q, %s's shard predicate %q: the two would weigh a run differently", goRe[1], heavyGateScript, gateShard)
	}

	def := regexp.MustCompile(`(?s)def heavy_candidate\(\$repo\):(.*?);`).FindStringSubmatch(gate)
	if def == nil {
		t.Fatalf("%s: no heavy_candidate definition found", heavyGateScript)
	}
	var gateEvents []string
	for _, m := range regexp.MustCompile(`\.event == "([a-z_]+)"`).FindAllStringSubmatch(def[1], -1) {
		gateEvents = append(gateEvents, m[1])
	}
	body := regexp.MustCompile(`(?s)func \(c \*restClient\) MainRuns\(.*?\n}\n`).FindString(github)
	if body == "" {
		t.Fatalf("%s: no restClient.MainRuns found", mainWatchGitHubPath)
	}
	var watchEvents []string
	for _, m := range regexp.MustCompile(`list\("([a-z_]+)"\)`).FindAllStringSubmatch(body, -1) {
		watchEvents = append(watchEvents, m[1])
	}
	for _, m := range regexp.MustCompile(`range \[\]string\{([^}]*)\}`).FindAllStringSubmatch(body, -1) {
		for _, e := range regexp.MustCompile(`"([a-z_]+)"`).FindAllStringSubmatch(m[1], -1) {
			watchEvents = append(watchEvents, e[1])
		}
	}
	slices.Sort(gateEvents)
	slices.Sort(watchEvents)
	if len(gateEvents) == 0 || !slices.Equal(gateEvents, watchEvents) {
		t.Errorf("main-watch lists runs of %v, %s's heavy_candidate accepts %v: a green heavy run one reads would be invisible to the other", watchEvents, heavyGateScript, gateEvents)
	}
}
