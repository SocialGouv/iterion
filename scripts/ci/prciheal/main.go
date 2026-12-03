package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, newGHCLI); err != nil {
		fmt.Fprintln(os.Stderr, "pr-ci-heal:", err)
		os.Exit(1)
	}
}

// run parses the flags, judges the run and makes the one write a rerun
// decision asks for, unless -dry-run.
func run(ctx context.Context, args []string, stdout io.Writer, client func(repo string) GitHub) error {
	fs := flag.NewFlagSet("prciheal", flag.ContinueOnError)
	id := fs.Int64("run-id", 0, "the completed 🧪 Tests run to judge")
	repo := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "owner/name of the repository")
	dry := fs.Bool("dry-run", false, "print the decision, rerun nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id <= 0 {
		return errors.New("-run-id is required")
	}
	if !strings.Contains(*repo, "/") {
		return fmt.Errorf("-repo %q is not owner/name (GITHUB_REPOSITORY unset?)", *repo)
	}
	gh := client(*repo)
	d, err := decide(ctx, gh, *repo, *id)
	if err != nil {
		return err
	}
	if d.Rerun == 0 {
		fmt.Fprintln(stdout, "pr-ci-heal: nothing to do:", d.Reason)
		return nil
	}
	if *dry {
		fmt.Fprintln(stdout, "pr-ci-heal: dry run, would rerun:", d.Reason)
		return nil
	}
	if err := gh.Rerun(ctx, d.Rerun); err != nil {
		return fmt.Errorf("%s — the rerun failed: %w", d.Reason, err)
	}
	fmt.Fprintln(stdout, "::notice::pr-ci-heal: "+d.Reason)
	return nil
}

// ghCLI answers through the `gh` CLI, authenticated by GH_TOKEN.
type ghCLI struct{ repo string }

func newGHCLI(repo string) GitHub { return ghCLI{repo: repo} }

// api runs `gh api` and decodes each JSON value it prints into next: one
// value for a plain call, one per item for a `--paginate --jq '.x[]'` listing.
func (g ghCLI) api(ctx context.Context, next func(*json.Decoder) error, args ...string) error {
	cmd := exec.CommandContext(ctx, "gh", append([]string{"api"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("gh api %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	if next == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		if err := next(dec); err != nil {
			return fmt.Errorf("gh api %s: decode: %w", strings.Join(args, " "), err)
		}
	}
	return nil
}

func (g ghCLI) path(format string, a ...any) string {
	return "repos/" + g.repo + fmt.Sprintf(format, a...)
}

func (g ghCLI) Run(ctx context.Context, id int64) (Run, error) {
	var r Run
	return r, g.api(ctx, func(d *json.Decoder) error { return d.Decode(&r) }, g.path("/actions/runs/%d", id))
}

func (g ghCLI) Jobs(ctx context.Context, runID int64) ([]Job, error) {
	var jobs []Job
	err := g.api(ctx, func(d *json.Decoder) error {
		var j Job
		err := d.Decode(&j)
		jobs = append(jobs, j)
		return err
	}, "--paginate", "--jq", ".jobs[]", g.path("/actions/runs/%d/jobs?filter=latest&per_page=100", runID))
	return jobs, err
}

func (g ghCLI) HeadRuns(ctx context.Context, sha string) ([]Run, error) {
	var runs []Run
	err := g.api(ctx, func(d *json.Decoder) error {
		var r Run
		err := d.Decode(&r)
		runs = append(runs, r)
		return err
	}, "--paginate", "--jq", ".workflow_runs[]", g.path("/actions/workflows/tests.yml/runs?event=pull_request&head_sha=%s&per_page=100", sha))
	return runs, err
}

func (g ghCLI) PullRequest(ctx context.Context, number int) (PullRequest, error) {
	var pr PullRequest
	return pr, g.api(ctx, func(d *json.Decoder) error { return d.Decode(&pr) }, g.path("/pulls/%d", number))
}

func (g ghCLI) Rerun(ctx context.Context, runID int64) error {
	return g.api(ctx, nil, "--method", "POST", g.path("/actions/runs/%d/rerun", runID))
}
