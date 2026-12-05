//go:build iterion_exact

package storetest

import "github.com/SocialGouv/iterion/pkg/store"

// ProtocolOneStorage is true in the iterion_exact build the qualification
// lane compiles: protocol 1 is storage there. The build tag of this file, not
// store.QualifyIncarnation, selects the value, so a witness keyed on it fails
// when the tagged build refuses protocol 1 again.
const ProtocolOneStorage = true

// UnboundProtocolOneRefusal is the refusal a mutator or a reader of a
// protocol-1 run gets from a context that carries no data binding of that
// run. The iterion_exact build admits protocol-1 storage, so the binding gate
// (store.CheckRunDataBinding) answers it: a protocol-1 run is read and
// written only under its original binding (store.ObserveRun).
var UnboundProtocolOneRefusal = store.ErrRunDataBindingRequired
