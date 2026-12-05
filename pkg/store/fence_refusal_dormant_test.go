//go:build !iterion_exact

package store

// protocolOneStorage and unboundProtocolOneRefusal are
// storetest.ProtocolOneStorage and storetest.UnboundProtocolOneRefusal for
// this package's internal tests, which cannot import storetest (it imports
// pkg/store). The build tag of this file, not exactQualificationBuild, selects
// them: without iterion_exact the capability gate (RequireRunDataStorage)
// refuses protocol 1 before any binding is compared.
const protocolOneStorage = false

var unboundProtocolOneRefusal = ErrRunDataCapability
