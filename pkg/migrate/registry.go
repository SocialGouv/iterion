package migrate

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"regexp"
	"slices"
	"strings"
)

// stepIDShape is the accepted form of a step id: lower-case words joined
// by dashes or dots, starting with a letter or digit. It is a ledger key
// and a CLI argument, so it stays free of spaces, slashes and case.
var stepIDShape = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// Registry is the ordered list of steps a binary knows. Order is apply
// order: a step may rely on every step before it being applied.
type Registry struct {
	steps []Step
	byID  map[string]Step
}

// NewRegistry validates and orders steps. Ids must be well-formed and
// unique.
func NewRegistry(steps ...Step) (*Registry, error) {
	r := &Registry{byID: make(map[string]Step, len(steps))}
	for _, s := range steps {
		if s == nil {
			return nil, fmt.Errorf("migrate: registry: nil step at position %d", len(r.steps))
		}
		id := s.ID()
		if !stepIDShape.MatchString(id) {
			return nil, fmt.Errorf("migrate: registry: step id %q is not of the form %s", id, stepIDShape)
		}
		if _, dup := r.byID[id]; dup {
			return nil, fmt.Errorf("migrate: registry: step id %q registered twice", id)
		}
		for _, c := range s.Requirements().Capabilities {
			if c == "" {
				return nil, fmt.Errorf("migrate: registry: step %q requires an empty capability name", id)
			}
		}
		r.byID[id] = s
		r.steps = append(r.steps, s)
	}
	return r, nil
}

// Steps returns the steps in apply order.
func (r *Registry) Steps() []Step { return slices.Clone(r.steps) }

// Lookup finds a step by id.
func (r *Registry) Lookup(id string) (Step, bool) {
	s, ok := r.byID[id]
	return s, ok
}

// Select returns the steps named by ids, in apply order, or every step
// when ids is empty. An id the registry does not know is refused.
func (r *Registry) Select(ids []string) ([]Step, error) {
	if len(ids) == 0 {
		return r.Steps(), nil
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		if _, ok := r.byID[id]; !ok {
			return nil, fmt.Errorf("migrate: step %q is not registered in this binary (known: %s)", id, r.idList())
		}
		want[id] = true
	}
	var out []Step
	for _, s := range r.steps {
		if want[s.ID()] {
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *Registry) idList() string {
	if len(r.steps) == 0 {
		return "none"
	}
	ids := make([]string, len(r.steps))
	for i, s := range r.steps {
		ids[i] = s.ID()
	}
	return strings.Join(ids, ", ")
}

// Capabilities is the set of capabilities a binary compiles in.
type Capabilities map[string]bool

// NewCapabilities builds a set from names.
func NewCapabilities(names ...string) Capabilities {
	c := make(Capabilities, len(names))
	for _, n := range names {
		c[n] = true
	}
	return c
}

// Missing returns the names of want the set does not hold, sorted.
func (c Capabilities) Missing(want []string) []string {
	var out []string
	for _, w := range want {
		if !c[w] {
			out = append(out, w)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Fingerprint accumulates the identity of the records a census read into
// a stable digest. Each part is length-prefixed, so ("ab","c") and
// ("a","bc") differ.
type Fingerprint struct {
	h hash.Hash
}

// NewFingerprint starts a fingerprint seeded with the step id, so two
// steps reading the same records never share one.
func NewFingerprint(stepID string) *Fingerprint {
	f := &Fingerprint{h: sha256.New()}
	f.Add(stepID)
	return f
}

// Add folds one record's identity into the fingerprint. Callers add
// records in a stable order (sorted by id): the digest is order-sensitive.
func (f *Fingerprint) Add(parts ...string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(parts)))
	f.h.Write(n[:])
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		f.h.Write(n[:])
		f.h.Write([]byte(p))
	}
}

// Sum returns the digest as "sha256:<hex>".
func (f *Fingerprint) Sum() string {
	return "sha256:" + hex.EncodeToString(f.h.Sum(nil))
}
