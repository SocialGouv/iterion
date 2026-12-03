package server

import (
	"math"

	"github.com/SocialGouv/iterion/pkg/identity"
)

// The one limit resolver (ADR-175 D0). Every tenant limit the gate
// enforces, the org-admin route clamps and the usage views show is folded
// here, layer by layer, and nowhere else: no other site in this package
// reads Server.orgDefaults (a source test pins it).
//
// Tenant layers (the team, the org) read one convention:
//   - 0 inherits the next layer;
//   - a negative value is explicitly unbounded at this layer;
//   - a positive value is the limit.
//
// The env layer, ITERION_ORG_DEFAULT_*, keeps its own meaning: a positive
// value is the limit, anything else is no limit. Below it the built-in
// default is unbounded. The fork-author bound's built-in (20 runs / $20,
// ADR-162) is already folded into its env value at boot.

// limitField names one resolvable limit.
type limitField int

const (
	// limitTeamConcurrency is the team's active-run cap and
	// limitTeamLaunchRate its launches per minute (foldExecutorCap): the
	// platform's override, then the team's own value under the env
	// default, then env. D1 adds the org layer here.
	limitTeamConcurrency limitField = iota
	limitTeamLaunchRate
	// limitOrgMonthlyRuns and limitOrgMonthlyCostUSD are the org's monthly
	// budget: org, then env.
	limitOrgMonthlyRuns
	limitOrgMonthlyCostUSD
	// limitTeamMonthlyRuns and limitTeamMonthlyCostUSD are a team's
	// ceilings under its org's month (D2): the team, and nothing below it
	// until D3's plan layer. A team that sets none has no ceiling of its
	// own; the org's limit, a separate field, still applies.
	limitTeamMonthlyRuns
	limitTeamMonthlyCostUSD
	// limitForkAuthorRuns and limitForkAuthorCostUSD are the fork review
	// lane's per-contributor bound (ADR-162): org, then env.
	limitForkAuthorRuns
	limitForkAuthorCostUSD
)

// limitLayer names the layer a resolved limit came from.
type limitLayer string

const (
	// limitLayerOverride is a super-admin's override of a team's executor
	// cap (Team.*Override), the one layer that may lift it past env.
	limitLayerOverride limitLayer = "override"
	limitLayerTeam     limitLayer = "team"
	limitLayerOrg      limitLayer = "org"
	limitLayerEnv      limitLayer = "env"
	limitLayerBuiltin  limitLayer = "builtin"
)

// resolvedLimit is a folded limit: bounded with its value, or unbounded,
// and the layer that decided.
type resolvedLimit struct {
	value   float64
	bounded bool
	layer   limitLayer
}

// runs is the limit in the usage counter's convention for a count: the
// value, or 0 for no cap. A value past what an int holds is held at the
// largest int: converting it would wrap to a negative, which every caller
// reads as no cap.
func (r resolvedLimit) runs() int {
	if !r.bounded {
		return 0
	}
	if r.value >= math.MaxInt {
		return math.MaxInt
	}
	return int(r.value)
}

// usd is the limit in the usage counter's convention for dollars: the
// value, or 0 for no cap.
func (r resolvedLimit) usd() float64 {
	if !r.bounded {
		return 0
	}
	return r.value
}

// exceeds reports whether v, a value written at the layer above which r
// was resolved, would lift a limit past r: an explicit unbounded (v < 0)
// or a value above r, when r is bounded.
func (r resolvedLimit) exceeds(v float64) bool {
	return r.bounded && (v < 0 || v > r.value)
}

// tenantLayer is one tenant layer's raw value.
type tenantLayer struct {
	layer limitLayer
	value float64
}

// foldLimit folds the tenant layers in order, then the env value.
func foldLimit(env float64, tenants ...tenantLayer) resolvedLimit {
	for _, t := range tenants {
		switch {
		case t.value > 0:
			return resolvedLimit{value: t.value, bounded: true, layer: t.layer}
		case t.value < 0:
			return resolvedLimit{layer: t.layer}
		}
	}
	if env > 0 {
		return resolvedLimit{value: env, bounded: true, layer: limitLayerEnv}
	}
	return resolvedLimit{layer: limitLayerBuiltin}
}

// foldExecutorCap folds a team executor cap. The platform's override, when
// set, decides — above env if the super-admin says so. Otherwise the
// team's own value, the org admin's, is the cap only under env: once a
// platform default exists it bounds the team, whatever the team stored
// and whenever it stored it — a value written while no default was set
// must not keep the team past a default set later.
func foldExecutorCap(env, override, team float64) resolvedLimit {
	if override != 0 {
		return foldLimit(env, tenantLayer{limitLayerOverride, override})
	}
	r := foldLimit(env, tenantLayer{limitLayerTeam, team})
	if env > 0 && (!r.bounded || r.value > env) {
		return resolvedLimit{value: env, bounded: true, layer: limitLayerEnv}
	}
	return r
}

// resolveLimit folds field f for a team of an org. A field whose layers
// do not include the org or the team ignores the value passed for it;
// pass identity.Team{} to resolve what the layers above the team decide.
func (s *Server) resolveLimit(f limitField, org identity.Org, t identity.Team) resolvedLimit {
	d := s.orgDefaults
	team := func(v float64) tenantLayer { return tenantLayer{limitLayerTeam, v} }
	orgL := func(v float64) tenantLayer { return tenantLayer{limitLayerOrg, v} }
	switch f {
	case limitTeamConcurrency:
		return foldExecutorCap(float64(d.MaxConcurrentRuns), float64(t.MaxConcurrentRunsOverride), float64(t.MaxConcurrentRuns))
	case limitTeamLaunchRate:
		return foldExecutorCap(float64(d.LaunchRatePerMin), float64(t.LaunchRatePerMinOverride), float64(t.LaunchRatePerMin))
	case limitOrgMonthlyRuns:
		return foldLimit(float64(d.MonthlyRunQuota), orgL(float64(org.MonthlyRunQuota)))
	case limitOrgMonthlyCostUSD:
		return foldLimit(d.MonthlyCostCapUSD, orgL(org.MonthlyCostCapUSD))
	case limitTeamMonthlyRuns:
		return foldLimit(0, team(float64(t.MonthlyRunQuota)))
	case limitTeamMonthlyCostUSD:
		return foldLimit(0, team(t.MonthlyCostCapUSD))
	case limitForkAuthorRuns:
		return foldLimit(float64(d.ForkAuthorRunQuota), orgL(float64(org.ForkAuthorRunQuota)))
	case limitForkAuthorCostUSD:
		return foldLimit(d.ForkAuthorCostCapUSD, orgL(org.ForkAuthorCostCapUSD))
	}
	panic("server: resolveLimit: unknown limit field")
}
