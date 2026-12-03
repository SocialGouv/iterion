// Package sweepguard holds the guards over every package under
// internal/sweep as a set.
//
// The parallel-isolation guard: a test that calls t.Parallel() there may not
// reach the environment, the working directory, the goroutine census, a
// process-wide setter of another package, or a package variable it swaps.
// The sweeps came out of packages that each guard their own parallel tests
// (bots, pkg/server, pkg/backend/model), and those guards read only their own
// directory. One guard here, discovering the sweep directories instead of
// listing them, keeps every sweep package — today's and the next one — under
// the same rule without a copy of the guard in each.
//
// The twin guard: no top-level declaration of a _test.go file under bots/,
// pkg/ or internal/sweep/ is byte-identical to one in another package. A
// sweep moved out of its source package keeps needing the helpers it read
// there, and a test helper cannot be imported, so the move tempts a copy; a
// list edited in one copy only would silently change what one guard covers.
// The shared helpers live in non-test packages both sides import
// (internal/catalogtest, internal/clitest, internal/clifixture,
// internal/enginefixture, internal/astexpr).
package sweepguard
