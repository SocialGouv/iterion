//go:build iterion_exact

package store

// protocolOneStorage and unboundProtocolOneRefusal are
// storetest.ProtocolOneStorage and storetest.UnboundProtocolOneRefusal for
// this package's internal tests, which cannot import storetest (it imports
// pkg/store). The build tag of this file, not exactQualificationBuild, selects
// them: the iterion_exact build stores protocol 1, and the binding gate
// (CheckRunDataBinding) refuses it to a context without the run's original
// binding.
const protocolOneStorage = true

var unboundProtocolOneRefusal = ErrRunDataBindingRequired
