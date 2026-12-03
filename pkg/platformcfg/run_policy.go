package platformcfg

import (
	"time"

	"github.com/SocialGouv/iterion/pkg/runpolicy"
)

// ColRunPolicies holds the run policy (pkg/runpolicy) of every level: one
// document per level, ids runpolicy.ScopePlatform, org:<id>, team:<id> and
// bot:<team>/<bot>. Tenant data beside one platform document, like the
// credential-pool attachments, so not platform_settings.
const ColRunPolicies = "run_policies"

// RunPolicyRecord is one level's stored run policy. The zero UpdatedAt of an
// absent document is the first write's CAS token.
type RunPolicyRecord struct {
	Policy    *runpolicy.Policy `bson:"policy"     json:"policy"`
	UpdatedAt time.Time         `bson:"updated_at" json:"updated_at"`
	UpdatedBy string            `bson:"updated_by" json:"updated_by"`
}
