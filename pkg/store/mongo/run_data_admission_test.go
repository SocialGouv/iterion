package mongo

import (
	"errors"
	"testing"

	"github.com/SocialGouv/iterion/pkg/store"
)

// Deliberately disconnected: refusing an unsupported protocol must precede
// database, blob, or lease effects, in both public creation entry points.
// Protocol 1 is unsupported where this build refuses it; the iterion_exact
// build admits it, and its birth reaches the database.
func TestDataProtocolAdmissionRefusesBeforeMongoIO(t *testing.T) {
	t.Parallel()
	protocols := []store.RunDataProtocol{-1, 2}
	if store.QualifyIncarnation() != nil {
		protocols = append(protocols, store.IncarnationRunData)
	}
	for _, protocol := range protocols {
		spec := store.RunCreateSpec{ID: "r", DataProtocol: protocol}
		want := store.ErrUnsupportedRunDataProtocol
		if protocol == store.IncarnationRunData {
			want = store.ErrRunDataCapability
		}
		s := &Store{}
		if _, err := s.CreateRunWithValueFormat(t.Context(), spec); !errors.Is(err, want) {
			t.Fatalf("direct protocol %d: %v", protocol, err)
		}
		reservation := &runBirth{id: spec.ID, store: s}
		if _, err := reservation.Publish(t.Context(), spec); !errors.Is(err, want) {
			t.Fatalf("reserved protocol %d: %v", protocol, err)
		}
	}
}
