package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/SocialGouv/iterion/pkg/cli"
	iterconfig "github.com/SocialGouv/iterion/pkg/config"
	"github.com/SocialGouv/iterion/pkg/migrate"
	"github.com/SocialGouv/iterion/pkg/migrate/epoch"
	"github.com/SocialGouv/iterion/pkg/store"
	mongostore "github.com/SocialGouv/iterion/pkg/store/mongo"
)

var migrateEpochOpts struct {
	census     bool
	apply      bool
	resume     bool
	verify     bool
	steps      []string
	storeDir   string
	configPath string
}

// `iterion migrate epoch` runs the registered data-migration steps
// (pkg/migrate/epoch) against one store and its ledger.
var migrateEpochCmd = &cobra.Command{
	Use:   "epoch (--census | --apply | --resume | --verify)",
	Short: "Run the registered data-migration steps against a store and its ledger",
	Long: `Run the data-migration steps this binary registers, in order, against one
store, recording every action in its ledger: the schema_migrations
collection in cloud mode (ITERION_MODE=cloud, ITERION_MONGO_URI), the
schema_migrations.json file under the store root otherwise (--store-dir,
default: the store the working directory resolves to).

  --census  count and fingerprint what each step would change, reading the
            store through a read-only handle; record the census. Then run
            every census item (the v8 cut's preflight, pkg/migrate/preflight)
            on the same handle: what the store still holds that the cut must
            drain, answer or carry. The items record nothing, and a store
            that did not change gives the same report and fingerprint.
  --apply   apply each step whose census still matches the store (same
            fingerprint, same count), then verify it at zero. A step already
            applied with nothing left is a no-op, recorded as such. A step
            whose last apply was interrupted is refused.
  --resume  --apply, continuing a step whose apply was interrupted.
  --verify  count what each step still has to change; exit non-zero unless
            every step is applied and at zero.

--json prints {mode, backend, location, steps, preflight, unknown, error};
preflight is {fingerprint, items: [{id, version, summary, applies, reason,
count, fingerprint, breakdown, refs, notes, error}]}. A step needing a
capability this binary does not compile in refuses to apply. The boot floor of 'iterion server' and 'iterion runner' reads the
same ledger (see --` + migrate.FloorHatchFlag + ` on either).`,
	Args: cobra.NoArgs,
	RunE: runMigrateEpoch,
}

func init() {
	f := migrateEpochCmd.Flags()
	f.BoolVar(&migrateEpochOpts.census, "census", false, "Count and fingerprint what each step would change, read-only, and record it")
	f.BoolVar(&migrateEpochOpts.apply, "apply", false, "Apply each step whose census still matches the store")
	f.BoolVar(&migrateEpochOpts.resume, "resume", false, "Apply, continuing a step whose apply was interrupted")
	f.BoolVar(&migrateEpochOpts.verify, "verify", false, "Count what each step still has to change; fail unless all are applied and at zero")
	f.StringSliceVar(&migrateEpochOpts.steps, "step", nil, "Only these step ids (repeatable; default every registered step)")
	f.StringVar(&migrateEpochOpts.storeDir, "store-dir", "", "Filesystem store to migrate (local mode; default: the resolved store of the working directory)")
	f.StringVar(&migrateEpochOpts.configPath, "config", "", "Path to YAML config (env vars take precedence)")
}

type migrateEpochResult struct {
	Mode     string           `json:"mode"`
	Backend  migrate.Backend  `json:"backend"`
	Location string           `json:"location"`
	Steps    []migrate.Report `json:"steps"`
	// Preflight is the census items' report; --census only.
	Preflight *migrate.CensusReport `json:"preflight,omitempty"`
	Unknown   []migrateUnknown      `json:"unknown,omitempty"`
	Error     string                `json:"error,omitempty"`
}

// migrateUnknown is a ledger entry of a step this binary does not know.
type migrateUnknown struct {
	StepID string        `json:"step_id"`
	State  migrate.State `json:"state"`
	// ApplyRecorded is true when the ledger records an apply of the step,
	// finished or not.
	ApplyRecorded bool `json:"apply_recorded"`
	// recorded names the entry as the boot floor's refusal does
	// (migrate.Entry.Recorded).
	recorded string
}

func migrateEpochMode() (string, error) {
	var modes []string
	for name, on := range map[string]bool{
		"census": migrateEpochOpts.census, "apply": migrateEpochOpts.apply,
		"resume": migrateEpochOpts.resume, "verify": migrateEpochOpts.verify,
	} {
		if on {
			modes = append(modes, name)
		}
	}
	if len(modes) != 1 {
		return "", fmt.Errorf("%w: migrate epoch: pass exactly one of --census, --apply, --resume, --verify", cli.ErrUserInput)
	}
	return modes[0], nil
}

func runMigrateEpoch(cmd *cobra.Command, _ []string) error {
	mode, err := migrateEpochMode()
	if err != nil {
		return err
	}
	cfg, err := iterconfig.Load(iterconfig.LoadOptions{
		YAMLPath:         migrateEpochOpts.configPath,
		DefaultLogFormat: iterconfig.LogFormatHuman,
	})
	if err != nil {
		return fmt.Errorf("migrate epoch: load config: %w", err)
	}
	reg, err := epoch.Registry()
	if err != nil {
		return err
	}
	if _, err := reg.Select(migrateEpochOpts.steps); err != nil {
		return fmt.Errorf("%w: %w", cli.ErrUserInput, err)
	}
	ctx := cmd.Context()
	ledger, handles, closeTarget, err := openMigrateEpochTarget(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeTarget()

	host, _ := os.Hostname()
	runner := &migrate.Runner{
		Registry:     reg,
		Ledger:       ledger,
		Handles:      handles,
		Capabilities: epoch.Capabilities(),
		Actor:        fmt.Sprintf("iterion %s on %s pid %d", cli.Version(), host, os.Getpid()),
	}
	var reports []migrate.Report
	var preflight *migrate.CensusReport
	switch mode {
	case "census":
		reports, err = runner.Census(ctx, migrateEpochOpts.steps)
		items, ierr := runner.CensusItems(ctx)
		preflight, err = &items, errors.Join(err, ierr)
	case "apply":
		reports, err = runner.Apply(ctx, migrateEpochOpts.steps, migrate.ApplyOptions{})
	case "resume":
		reports, err = runner.Apply(ctx, migrateEpochOpts.steps, migrate.ApplyOptions{Resume: true})
	case "verify":
		reports, err = runner.Verify(ctx, migrateEpochOpts.steps)
	}
	res := migrateEpochResult{Mode: mode, Backend: handles.Backend(), Location: handles.Location(), Steps: reports, Preflight: preflight}
	if res.Steps == nil {
		res.Steps = []migrate.Report{}
	}
	unknown, uerr := runner.Unknown(ctx)
	err = errors.Join(err, uerr)
	for _, e := range unknown {
		res.Unknown = append(res.Unknown, migrateUnknown{StepID: e.StepID, State: e.State, ApplyRecorded: e.Apply != nil, recorded: e.Recorded()})
	}
	if err != nil {
		res.Error = err.Error()
	}

	p := newPrinter()
	if jsonOutput {
		p.JSON(res)
		if err != nil {
			return fmt.Errorf("%v: %w", err, cli.ErrReported)
		}
		return nil
	}
	printMigrateEpoch(p, res, len(reg.Steps()))
	return err
}

// openMigrateEpochTarget opens the ledger and handles of the store the
// configuration names: the Mongo database in cloud mode, a filesystem
// store otherwise.
func openMigrateEpochTarget(ctx context.Context, cfg iterconfig.Config) (migrate.Ledger, *migrate.Handles, func(), error) {
	if cfg.Mode == iterconfig.ModeCloud {
		if migrateEpochOpts.storeDir != "" {
			return nil, nil, nil, fmt.Errorf("%w: migrate epoch: --store-dir names a filesystem store and ITERION_MODE=cloud migrates the Mongo database", cli.ErrUserInput)
		}
		if cfg.Mongo.URI == "" {
			return nil, nil, nil, errors.New("migrate epoch: ITERION_MODE=cloud needs ITERION_MONGO_URI")
		}
		mdb, err := mongostore.OpenMigrationDatabase(ctx, cfg.Mongo.URI, cfg.Mongo.DB)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("migrate epoch: %w", err)
		}
		closeDB := func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mdb.Close(closeCtx)
		}
		h, err := migrate.ForMongo(mdb.DB())
		if err != nil {
			closeDB()
			return nil, nil, nil, err
		}
		return mongostore.NewSchemaMigrations(mdb.DB()), h, closeDB, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("migrate epoch: working directory: %w", err)
	}
	root := store.ResolveStoreDir(cwd, migrateEpochOpts.storeDir)
	h, err := migrate.OpenFS(root)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("migrate epoch: %w", err)
	}
	return migrate.NewFSLedger(root), h, func() { _ = h.Close() }, nil
}

func printMigrateEpoch(p *cli.Printer, res migrateEpochResult, registered int) {
	p.Header(fmt.Sprintf("migrate epoch --%s", res.Mode))
	p.KV("store", fmt.Sprintf("%s %s", res.Backend, res.Location))
	if registered == 0 {
		p.Line("No migration step is registered in this binary: the runner ships dormant.")
	} else {
		count := map[string]string{"census": "TO CHANGE", "apply": "CHANGED", "resume": "CHANGED", "verify": "REMAINING"}[res.Mode]
		rows := make([][]string, 0, len(res.Steps))
		for _, r := range res.Steps {
			detail := r.Fingerprint
			if len(r.Notes) > 0 {
				detail = strings.Join(r.Notes, "; ")
			}
			if r.Error != "" {
				detail = r.Error
			}
			rows = append(rows, []string{r.StepID, string(r.Outcome), string(r.State), fmt.Sprint(r.Count), detail})
		}
		p.Table([]string{"STEP", "OUTCOME", "STATE", count, "DETAIL"}, rows)
	}
	if res.Preflight != nil {
		printMigrateEpochPreflight(p, *res.Preflight)
	}
	for _, u := range res.Unknown {
		p.Line("! the ledger records step %s (%s), which this binary does not know", u.StepID, u.recorded)
	}
}

// printMigrateEpochPreflight prints the census items: one row each, its
// count and breakdown, its reason when it does not apply, its error when
// it failed; the names it lists are in --json.
func printMigrateEpochPreflight(p *cli.Printer, rep migrate.CensusReport) {
	p.Blank()
	p.Header("census preflight")
	rows := make([][]string, 0, len(rep.Items))
	for _, it := range rep.Items {
		count, detail := fmt.Sprint(it.Count), migrateEpochBreakdown(it.Breakdown)
		switch {
		case it.Error != "":
			count, detail = "-", it.Error
		case !it.Applies:
			count, detail = "n/a", it.Reason
		case len(it.Refs) > 0:
			detail = strings.TrimSpace(fmt.Sprintf("%s (%d named in --json)", detail, len(it.Refs)))
		}
		rows = append(rows, []string{it.ID, fmt.Sprintf("v%d", it.Version), count, detail})
		for _, n := range it.Notes {
			rows = append(rows, []string{"", "", "", "note: " + n})
		}
	}
	p.Table([]string{"ITEM", "VERSION", "COUNT", "DETAIL"}, rows)
	if rep.Fingerprint != "" {
		p.KV("fingerprint", rep.Fingerprint)
	}
}

// migrateEpochBreakdown renders a breakdown as "key=value" pairs in key
// order, its zero entries left out.
func migrateEpochBreakdown(b map[string]int64) string {
	keys := make([]string, 0, len(b))
	for k, v := range b {
		if v != 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, b[k])
	}
	return strings.Join(parts, " ")
}
