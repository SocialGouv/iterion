package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/SocialGouv/iterion/pkg/botsetup"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/bundle"
)

// remote bots push — a team bot from a local bundle directory or a packed
// .botz, written to the team bot store through the same PUT the studio editor
// uses (the server compiles it before it lands):
//
//	iterion remote bots push bots/triage-bot
//	iterion remote bots push triage-bot.botz --replace
//	iterion remote bots setup triage-bot   # what connecting it still needs

// RemoteBotsPushOptions are the flags of `remote bots push`.
type RemoteBotsPushOptions struct {
	// Team is the --team flag ("" resolves the active team).
	Team string
	// Slug names the team bot ("" takes the manifest name, else the
	// directory or file name).
	Slug string
	// Replace overwrites an existing team bot of that slug.
	Replace bool
	// AllowFold is the hatch on the fold refusal (botSourcePutReq.AllowFold).
	AllowFold bool
}

// RemoteBotsPush pushes the bundle at src (a directory or a .botz archive)
// as a team bot.
func RemoteBotsPush(ctx context.Context, c *RemoteClient, p *Printer, src string, opts RemoteBotsPushOptions) error {
	files, executables, err := readBundleSource(src)
	if err != nil {
		return err
	}
	slug := opts.Slug
	if slug == "" {
		slug = defaultBundleSlug(src, files)
	}
	if err := botsource.ValidSlug(slug); err != nil {
		return fmt.Errorf("%w (pass --slug to name the bot explicitly)", err)
	}
	team, err := c.ResolveTeam(ctx, opts.Team)
	if err != nil {
		return err
	}
	res, err := pushBundle(ctx, c, "/api/teams/"+team+"/bot-sources/"+slug, slug, files, executables, opts.Replace, opts.AllowFold, "")
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "pushed %q (%d files) to team %s as v%d — `iterion remote bots setup %s` shows what connecting it still needs\n",
		slug, len(files), team, res.version, slug)
	PrintRemoteJSON(p, res.raw)
	return nil
}

// readBundleSource reads a bundle directory, or a .botz archive extracted
// into a private temporary directory, into a file map, with the paths of its
// executable files.
func readBundleSource(src string) (map[string]string, []string, error) {
	info, err := os.Stat(src)
	if err != nil {
		return nil, nil, fmt.Errorf("bundle: %w", err)
	}
	dir := src
	if !info.IsDir() {
		tmp, err := os.MkdirTemp("", "iterion-bot-push-*")
		if err != nil {
			return nil, nil, fmt.Errorf("create extraction directory: %w", err)
		}
		defer func() {
			if err := os.RemoveAll(tmp); err != nil {
				fmt.Fprintf(os.Stderr, "warning: extraction directory %s not removed: %v\n", tmp, err)
			}
		}()
		if err := extractBotz(src, tmp); err != nil {
			return nil, nil, err
		}
		dir = tmp
	}
	files, err := botsource.ReadBundleDir(dir, botsource.StoreReadLimits)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(files[botsource.MainBotFile]) == "" {
		return nil, nil, fmt.Errorf("bundle %q has no %s", src, botsource.MainBotFile)
	}
	return files, botsource.ExecutableFiles(dir), nil
}

// extractBotz extracts the archive at path under the store's caps
// (botsource.ArchiveLimits): what is pushed has to fit one bot source.
func extractBotz(path, dest string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if _, err := bundle.ExtractArchiveAt(f, info.Size(), dest, botsource.ArchiveLimits); err != nil {
		return fmt.Errorf("extract %s: %w", path, err)
	}
	return nil
}

// defaultBundleSlug is the manifest's name, else the directory or archive
// name without its .botz extension.
func defaultBundleSlug(src string, files map[string]string) string {
	bs := botsource.BotSource{Files: files}
	if m := bs.Manifest(); m != nil && strings.TrimSpace(m.Name) != "" {
		return strings.TrimSpace(m.Name)
	}
	return strings.TrimSuffix(filepath.Base(filepath.Clean(src)), ".botz")
}

// pushResult is a landed bundle write.
type pushResult struct {
	raw     []byte
	version int
}

// pushBundle writes files to the bot-source resource at path (a team bot or a
// platform override), shared by `remote bots push` and `remote admin bots
// push`. It reads the stored bundle first — the digest rule: what the write
// replaces, it carries the id, version and digests that read issued, so a bot
// deleted and re-created, or written, since is a 409 and not overwritten. An
// absent bot is a creation; an existing one is replaced only with replace.
// The server's warnings go to stderr, the JSON answer is returned.
func pushBundle(ctx context.Context, c *RemoteClient, path, slug string, files map[string]string, executables []string, replace, allowFold bool, query string) (pushResult, error) {
	for _, x := range executables {
		fmt.Fprintf(os.Stderr, "warning: %s is executable — the bot store drops file modes (materialized 0644), so a step invoking it directly will fail; call it through its interpreter instead\n", x)
	}
	payload := map[string]any{"files": files}
	if allowFold {
		payload["allow_fold"] = true
	}
	var stored struct {
		ID         string            `json:"id"`
		Version    int               `json:"version"`
		FileSHA256 map[string]string `json:"file_sha256"`
	}
	_, err := c.Call(ctx, "GET", path, nil, &stored)
	var apiErr *APIError
	switch {
	case err == nil:
		if !replace {
			return pushResult{}, fmt.Errorf("bot %q exists (v%d); push again with --replace to overwrite it", slug, stored.Version)
		}
		payload["id"] = stored.ID
		payload["version"] = stored.Version
		payload["stored_sha256"] = stored.FileSHA256
	case errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound:
	default:
		return pushResult{}, fmt.Errorf("read the stored bot %q before writing it: %w", slug, err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return pushResult{}, err
	}
	raw, err := c.Call(ctx, "PUT", path+query, json.RawMessage(body), nil)
	if err != nil {
		return pushResult{}, err
	}
	var resp struct {
		Version  int      `json:"version"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return pushResult{}, fmt.Errorf("decode PUT %s response: %w", path, err)
	}
	for _, w := range resp.Warnings {
		fmt.Fprintln(os.Stderr, "WARNING: "+w)
	}
	return pushResult{raw: raw, version: resp.Version}, nil
}

// RemoteBotsSetup prints what connecting a bot still needs in the team: the
// six setup steps of name, or, with no name, the setup chip of every bot the
// team owns or wired.
func RemoteBotsSetup(ctx context.Context, c *RemoteClient, p *Printer, team, name string) error {
	team, err := c.ResolveTeam(ctx, team)
	if err != nil {
		return err
	}
	if name == "" {
		var sum botsetup.BotSetupSummary
		raw, err := c.Call(ctx, "GET", "/api/teams/"+team+"/bots/setup-summary", nil, &sum)
		if err != nil {
			return err
		}
		if p.Format == OutputJSON {
			PrintRemoteJSON(p, raw)
			return nil
		}
		printSetupSummary(p, sum)
		return nil
	}
	var setup botsetup.BotSetup
	raw, err := c.Call(ctx, "GET", "/api/teams/"+team+"/bots/"+url.PathEscape(name)+"/setup", nil, &setup)
	if err != nil {
		return err
	}
	if p.Format == OutputJSON {
		PrintRemoteJSON(p, raw)
		return nil
	}
	printSetup(p, setup)
	return nil
}

func printSetup(p *Printer, s botsetup.BotSetup) {
	p.Header(fmt.Sprintf("%s · %s · %s", s.Bot, s.Origin, setupVerdict(s.Overall, s.AttentionCount)))
	steps := []struct {
		id     string
		status botsetup.Status
	}{
		{botsetup.StepSource, s.Source.Status},
		{botsetup.StepRepositories, s.Repositories.Status},
		{botsetup.StepTriggers, s.Triggers.Status},
		{botsetup.StepSecrets, s.Secrets.Status},
		{botsetup.StepFunding, s.Funding.Status},
		{botsetup.StepFirstRun, s.FirstRun.Status},
	}
	rows := make([][]string, 0, len(steps))
	for _, st := range steps {
		detail := st.status.Summary
		if st.status.Error != "" {
			detail += " — " + st.status.Error
		}
		rows = append(rows, []string{st.id, string(st.status.State), detail})
	}
	p.Table([]string{"STEP", "STATE", "SUMMARY"}, rows)
	if len(s.Secrets.Unbound) > 0 {
		p.KV("unbound secrets", strings.Join(s.Secrets.Unbound, ", "))
	}
	if s.Funding.Reason != "" {
		p.KV("funding", s.Funding.Reason)
	}
}

func printSetupSummary(p *Printer, sum botsetup.BotSetupSummary) {
	names := make([]string, 0, len(sum.Bots))
	for name := range sum.Bots {
		names = append(names, name)
	}
	sort.Strings(names)
	rows := make([][]string, 0, len(names))
	for _, name := range names {
		e := sum.Bots[name]
		verdict := setupVerdict(e.Overall, e.AttentionCount)
		if !e.Configured {
			verdict = "not set up"
		}
		rows = append(rows, []string{name, verdict, strings.Join(e.Partial, ", ")})
	}
	p.Table([]string{"BOT", "SETUP", "NOT EVALUATED"}, rows)
}

func setupVerdict(overall botsetup.State, count int) string {
	if overall == botsetup.StateOK {
		return "ready"
	}
	return fmt.Sprintf("needs attention (%d)", count)
}
