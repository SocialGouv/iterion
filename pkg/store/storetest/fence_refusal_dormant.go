//go:build !iterion_exact

package storetest

import "github.com/SocialGouv/iterion/pkg/store"

// ProtocolOneStorage is false in a build without the iterion_exact tag, which
// is every release build: protocol 1 is no storage there. The build tag of
// this file, not store.QualifyIncarnation, selects the value, so a witness
// keyed on it fails when the default build starts admitting protocol 1.
const ProtocolOneStorage = false

// UnboundProtocolOneRefusal is the refusal a mutator or a reader of a
// protocol-1 run gets from a context that carries no data binding of that
// run. In a build without iterion_exact the capability gate
// (store.RequireRunDataStorage) answers it, before any binding is compared.
var UnboundProtocolOneRefusal = store.ErrRunDataCapability
