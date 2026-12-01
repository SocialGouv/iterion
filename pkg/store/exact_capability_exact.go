//go:build iterion_exact

package store

// exactQualificationBuild is true only under the iterion_exact tag, which
// only the qualification lane compiles (task test:exact): protocol 1 is
// admitted so the incarnation suites run instead of skipping. It is not the
// exact-births capability: this build advertises no token
// (CapabilityTokens), so it never satisfies a store where exact-births is
// applied.
const exactQualificationBuild = true
