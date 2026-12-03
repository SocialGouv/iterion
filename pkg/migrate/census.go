package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
)

// CensusItem is one named, versioned count an operator reads before a
// cut: what the store still holds that the cut must drain, answer or
// carry. Unlike a Step it changes nothing and owes no apply, so its census
// is reported and never recorded: a ledger entry authorises an apply, and
// a census item authorises none. It reads through the same read-only
// Source a step's census receives, and `iterion migrate epoch --census`
// runs every registered item after the steps' censuses.
type CensusItem interface {
	// ID is the item's stable identity in the report. It shares the step
	// id shape and namespace: no item is named like a step.
	ID() string
	// Version is bumped whenever what the item counts changes, so two
	// reports agree on an item only when they counted the same thing.
	// Never below 1.
	Version() int
	// Summary is one line an operator reads in the report.
	Summary() string
	// Census counts on the read-only source. It writes nothing.
	Census(ctx context.Context, src Source) (ItemCensus, error)
}

// ItemCensus is what a census item counted on one store.
type ItemCensus struct {
	// Applies is false when the store's backend holds nothing the item
	// counts (a filesystem store has no tenants); Reason then says why,
	// and every other field stays empty. A count of zero is a census that
	// applied and found nothing, never an item that did not apply.
	Applies bool
	Reason  string
	// Fingerprint identifies the records the item read, as a step's
	// census fingerprint does (NewFingerprint, records in a stable order).
	Fingerprint string
	// Count is the number the operator gates on. Never negative.
	Count int64
	// Breakdown splits the count, or names the totals it was read against,
	// by key. Never negative.
	Breakdown map[string]int64
	// Refs name the records the operator acts on, sorted and unique.
	Refs []string
	// Notes are signals beside the count.
	Notes []string
}

func (c ItemCensus) validate(id string) error {
	if !c.Applies {
		if c.Reason == "" {
			return fmt.Errorf("migrate: census item %s: does not apply and gives no reason", id)
		}
		if c.Fingerprint != "" || c.Count != 0 || len(c.Breakdown) != 0 || len(c.Refs) != 0 {
			return fmt.Errorf("migrate: census item %s: does not apply and still reports counts", id)
		}
		return nil
	}
	if c.Fingerprint == "" {
		return fmt.Errorf("migrate: census item %s: census returned an empty fingerprint", id)
	}
	if c.Count < 0 {
		return fmt.Errorf("migrate: census item %s: census returned a negative count %d", id, c.Count)
	}
	for k, v := range c.Breakdown {
		if v < 0 {
			return fmt.Errorf("migrate: census item %s: breakdown %q is negative (%d)", id, k, v)
		}
	}
	if !slices.IsSorted(c.Refs) || len(slices.Compact(slices.Clone(c.Refs))) != len(c.Refs) {
		return fmt.Errorf("migrate: census item %s: refs are not sorted and unique", id)
	}
	return nil
}

// ItemReport is one census item's result.
type ItemReport struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Summary string `json:"summary"`
	Applies bool   `json:"applies"`
	Reason  string `json:"reason,omitempty"`
	Count   int64  `json:"count"`
	// Fingerprint folds the item's id and version, the fingerprint of the
	// records it read and every number it reports: two reports of the item
	// share it exactly when they say the same thing about the same records.
	Fingerprint string           `json:"fingerprint,omitempty"`
	Breakdown   map[string]int64 `json:"breakdown,omitempty"`
	Refs        []string         `json:"refs,omitempty"`
	Notes       []string         `json:"notes,omitempty"`
	Error       string           `json:"error,omitempty"`
}

// CensusReport is the census of every registered item on one store.
type CensusReport struct {
	// Fingerprint folds every item's fingerprint, in registry order. It is
	// empty when an item failed: the report is then not a census of the
	// store.
	Fingerprint string       `json:"fingerprint,omitempty"`
	Items       []ItemReport `json:"items"`
}

// CensusItems runs every registered census item on the read-only source,
// in registry order. It writes nothing, the ledger included: running it
// twice on an unchanged store returns the same report. A failing item is
// reported with its error and the others still run; the failures are
// joined into the returned error.
func (r *Runner) CensusItems(ctx context.Context) (CensusReport, error) {
	if r.Registry == nil {
		return CensusReport{}, errors.New("migrate: runner has no registry")
	}
	if r.Handles == nil {
		return CensusReport{}, errors.New("migrate: runner has no store handles")
	}
	report := CensusReport{Items: []ItemReport{}}
	var failed []error
	src := r.Handles.Source()
	for _, it := range r.Registry.CensusItems() {
		rep, err := censusItem(ctx, it, src)
		if err != nil {
			rep.Error = err.Error()
			failed = append(failed, err)
		}
		report.Items = append(report.Items, rep)
	}
	if len(failed) > 0 {
		return report, errors.Join(failed...)
	}
	fp := NewFingerprint("census-report")
	for _, it := range report.Items {
		fp.Add(it.ID, it.Fingerprint)
	}
	report.Fingerprint = fp.Sum()
	return report, nil
}

func censusItem(ctx context.Context, it CensusItem, src Source) (ItemReport, error) {
	rep := ItemReport{ID: it.ID(), Version: it.Version(), Summary: it.Summary()}
	c, err := it.Census(ctx, src)
	if err != nil {
		return rep, fmt.Errorf("migrate: census item %s: %w", rep.ID, err)
	}
	if err := c.validate(rep.ID); err != nil {
		return rep, err
	}
	rep.Applies, rep.Reason, rep.Count = c.Applies, c.Reason, c.Count
	rep.Refs, rep.Notes = slices.Clone(c.Refs), slices.Clone(c.Notes)
	if len(c.Breakdown) > 0 {
		rep.Breakdown = make(map[string]int64, len(c.Breakdown))
		for k, v := range c.Breakdown {
			rep.Breakdown[k] = v
		}
	}
	rep.Fingerprint = itemFingerprint(rep, c.Fingerprint)
	return rep, nil
}

// itemFingerprint folds what a report says of an item: the item, the
// records it read and every number and name it reports.
func itemFingerprint(rep ItemReport, records string) string {
	fp := NewFingerprint(rep.ID)
	fp.Add("version", strconv.Itoa(rep.Version))
	fp.Add("applies", strconv.FormatBool(rep.Applies), rep.Reason)
	fp.Add("records", records)
	fp.Add("count", strconv.FormatInt(rep.Count, 10))
	keys := make([]string, 0, len(rep.Breakdown))
	for k := range rep.Breakdown {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fp.Add("breakdown", k, strconv.FormatInt(rep.Breakdown[k], 10))
	}
	fp.Add(append([]string{"refs"}, rep.Refs...)...)
	fp.Add(append([]string{"notes"}, rep.Notes...)...)
	return fp.Sum()
}
