package store

import (
	"context"
	"fmt"
)

// RunCreateSpec describes one atomic birth. Empty Status chooses the backend's
// historical initial status. No global switch changes legacy creation methods.
type RunCreateSpec struct {
	ID           string
	WorkflowName string
	ParentRunID  string
	FilePath     string
	BotID        string
	Inputs       map[string]any
	Status       RunStatus
	// Format and DataProtocol are an explicit binding, which ResolveBirth
	// honours while the store births legacy. A NewRunInvocation spec sets
	// neither: the store mints its binding.
	Format ValueFormat
	// DataProtocol is independent of numeric format. A build without the
	// iterion_exact tag admits protocol 0 only (RequireRunDataStorage).
	DataProtocol RunDataProtocol

	// storeBinding marks a NewRunInvocation spec: ResolveBirth sets Format
	// and DataProtocol inside the birth. parentFormat and parentData are the
	// binding of the parent the port read from its context; the store reads
	// the parent under them.
	storeBinding bool
	parentFormat RunValueFormat
	parentData   RunDataBinding
}

// Normalize validates explicit birth choices without changing caller data.
func (s RunCreateSpec) Normalize(ctx context.Context) (RunCreateSpec, error) {
	if ctx == nil {
		return s, fmt.Errorf("%w: nil context", ErrInvalidValueFormat)
	}
	if err := ctx.Err(); err != nil {
		return s, err
	}
	if err := RequireRunDataStorage(s.DataProtocol); err != nil {
		return s, err
	}
	b, err := (RunValueFormat{RunID: s.ID, Format: s.Format}).validate()
	if err != nil {
		return s, err
	}
	s.Format = b.Format
	if s.Status != "" && !s.Status.CanStartExecution() {
		return s, fmt.Errorf("%w: invalid birth status %q", ErrInvalidValueFormat, s.Status)
	}
	if _, bound := ctx.Value(runValueFormatKey{}).(RunValueFormat); bound {
		f, err := ValueFormatForWrite(ctx, s.ID)
		if err != nil {
			return s, err
		}
		if f != s.Format {
			return s, fmt.Errorf("%w: birth differs from binding", ErrValueFormatChanged)
		}
	}
	return s, nil
}

// RunValueFormatCreator persists format, parent and initial scheduling fields
// in the first exclusive write. Implementations must reject unsupported formats
// before effects; creating legacy then saving format two violates this contract.
// They resolve the binding with ResolveBirth inside the write's lock or
// transaction.
type RunValueFormatCreator interface {
	CreateRunWithValueFormat(context.Context, RunCreateSpec) (*Run, error)
}

func AsRunValueFormatCreator(s RunStore) RunValueFormatCreator {
	return capability[RunValueFormatCreator](s)
}

// CreateRunWithValueFormat uses the common birth capability. Legacy simple
// callers can retain the old API; an exact request never degrades to CreateRun
// plus SaveRun, or silently drops its scheduling/parent fields. A store without
// the capability births through its CreateRun, which knows the historical
// binding only: any other protocol is refused, never born protocol 0.
func CreateRunWithValueFormat(ctx context.Context, s RunStore, spec RunCreateSpec) (*Run, error) {
	spec, err := spec.Normalize(ctx)
	if err != nil {
		return nil, err
	}
	if cap := AsRunValueFormatCreator(s); cap != nil {
		return cap.CreateRunWithValueFormat(ctx, spec)
	}
	if s == nil {
		return nil, ErrValueFormatCapability
	}
	if spec.DataProtocol != HistoricalRunData {
		return nil, fmt.Errorf("%w: run %s requests protocol %d, and %T has no RunValueFormatCreator: its CreateRun births protocol 0", ErrRunDataCapability, spec.ID, spec.DataProtocol, s)
	}
	if spec.Format != LegacyValueFormat || spec.Status != "" || spec.FilePath != "" || spec.BotID != "" || spec.ParentRunID != "" {
		return nil, ErrValueFormatCapability
	}
	if err := RequireLegacyBirth(ctx, s); err != nil {
		return nil, err
	}
	return s.CreateRun(ctx, spec.ID, spec.WorkflowName, spec.Inputs)
}
