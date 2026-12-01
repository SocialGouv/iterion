//go:build !iterion_exact

package store

// exactQualificationBuild is false in every build without the iterion_exact
// tag, which is every release build: protocol 1 stays refused with
// ErrRunDataCapability (RequireRunDataStorage).
const exactQualificationBuild = false
