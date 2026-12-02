package server

import (
	"fmt"
	"sort"
	"strings"
)

// unpublishedFamily names mounted /api routes the published spec leaves
// out, and why. Routes are spelled exactly as registered ("METHOD /path"),
// one per mounted (method, pattern): a route added to a family's registrar
// is unnamed until it is written here, so it reddens the generation and the
// mux walk instead of inheriting a reason nobody reviewed.
type unpublishedFamily struct {
	Key    string
	Reason string
	Routes []string
}

// unpublishedAPIRoutes is the reasoned allowlist of the spec: every mounted
// /api route that openapi.json does not publish belongs to exactly one
// family. Two kinds of reason:
//
//   - BY DESIGN: the run-token surfaces. They authenticate a run's
//     X-Iterion-Run token, which the host mints per launch or per node and
//     hands to the run's sandbox; an API client holding an operator session
//     cannot call them, so a client generated from the spec has no use for
//     them.
//   - UNWIRED IN THE SPEC BUILD: client routes the studio calls, whose
//     family registers only behind a store or deployment shape the offline
//     spec build (specConfig, openapi_spec.go) leaves nil. Each reason names
//     the gate; publishing one is a stub in specConfig, then
//     `task openapi:gen` (openapi.json and the studio's schema.ts), and the
//     family's entry leaves this list — the generation refuses a named
//     route the spec publishes.
var unpublishedAPIRoutes = []unpublishedFamily{
	{
		Key:    "run-token-mcp",
		Reason: "BY DESIGN. The host-MCP endpoints a sandboxed run calls (board, runs, connector facade): JSON-RPC over Streamable HTTP, authenticated by the run's `X-Iterion-Run` token the host mints per node — the operator-JWT gate lets them through (isPublicPath) and the handler refuses a missing or unknown token; a `GET` is the transport's 405 probe. The board and runs endpoints mount on the main mux and on the dedicated host-MCP gateway listener (hostMCPMux), the connector facade on the gateway listener only; an operator session cannot call them, so a generated client has no use for them.",
		Routes: []string{
			"GET /api/v1/mcp/board",
			"POST /api/v1/mcp/board",
			"GET /api/v1/mcp/board/",
			"POST /api/v1/mcp/board/",
			"GET /api/v1/mcp/connectors",
			"POST /api/v1/mcp/connectors",
			"GET /api/v1/mcp/connectors/",
			"POST /api/v1/mcp/connectors/",
			"GET /api/v1/mcp/runs",
			"POST /api/v1/mcp/runs",
			"GET /api/v1/mcp/runs/",
			"POST /api/v1/mcp/runs/",
		},
	},
	{
		Key:    "run-token-forge",
		Reason: "BY DESIGN. The deterministic forge delivery seam a run's tail calls (publish a review, read the pull request, preflight a delivery, dispatch a workflow, read and dismiss the repository's security alerts, launch a reviewing bot on a pull request the run opened): authenticated by the per-launch `X-Iterion-Run` grant injectForgePublishVars mints, registered on the raw mux and past the operator-JWT gate (isPublicPath); not a client API.",
		Routes: []string{
			"POST /api/v1/forge/delivery-preflight",
			"POST /api/v1/forge/dismiss-alerts",
			"POST /api/v1/forge/dispatch-workflow",
			"POST /api/v1/forge/launch-review",
			"POST /api/v1/forge/publish-review",
			"GET /api/v1/forge/pull-request",
			"POST /api/v1/forge/security-alerts",
		},
	},
	{
		Key:    "local-only-dispatcher",
		Reason: "BY DESIGN. The local studio's dispatcher control surface: mounted only when the server owns a dispatcher manager (Config.Dispatcher, wired by the local studio); a cloud server never mounts it — its board dispatch is boarddispatch.go's — and the published spec is the cloud surface.",
		Routes: []string{
			"GET /api/v1/dispatcher/config",
			"PUT /api/v1/dispatcher/config",
			"POST /api/v1/dispatcher/defaults/apply",
			"GET /api/v1/dispatcher/issues/{id}",
			"POST /api/v1/dispatcher/issues/{id}/cancel",
			"POST /api/v1/dispatcher/pause",
			"POST /api/v1/dispatcher/refresh",
			"POST /api/v1/dispatcher/reload",
			"POST /api/v1/dispatcher/resume",
			"POST /api/v1/dispatcher/start",
			"GET /api/v1/dispatcher/state",
			"GET /api/v1/dispatcher/status",
			"POST /api/v1/dispatcher/stop",
			"GET /api/v1/dispatcher/ws",
		},
	},
	{
		Key:    "local-only-secrets",
		Reason: "BY DESIGN. The local single-operator secret store: mounted only off cloud mode, with the layered generic secret store (`Mode != \"cloud\"`, server_routes.go); a cloud server never mounts it — its secrets are the team-scoped families — and the published spec is the cloud surface.",
		Routes: []string{
			"GET /api/local/secrets",
			"POST /api/local/secrets",
			"DELETE /api/local/secrets/{secret_id}",
			"PATCH /api/local/secrets/{secret_id}",
		},
	},
	{
		Key:    "board-unwired",
		Reason: "PUBLICATION OWED. The kanban board REST family the studio calls (api/native.ts), mounted by the native registrar on a cloud server (CloudBoardFor, per-team boards, boardWriteAuth) and on a local one (NativeTrackerStore, requireAuth). The offline spec build wires neither board store; publishing it is a board stub in specConfig, then `task openapi:gen`.",
		Routes: []string{
			"GET /api/v1/native/board",
			"PUT /api/v1/native/board",
			"POST /api/v1/native/board/fields",
			"POST /api/v1/native/board/fields/reorder",
			"DELETE /api/v1/native/board/fields/{name}",
			"PATCH /api/v1/native/board/fields/{name}",
			"POST /api/v1/native/board/states",
			"POST /api/v1/native/board/states/reorder",
			"DELETE /api/v1/native/board/states/{name}",
			"PATCH /api/v1/native/board/states/{name}",
			"POST /api/v1/native/board/views",
			"DELETE /api/v1/native/board/views/{name}",
			"GET /api/v1/native/issues",
			"POST /api/v1/native/issues",
			"DELETE /api/v1/native/issues/{id}",
			"GET /api/v1/native/issues/{id}",
			"PATCH /api/v1/native/issues/{id}",
			"POST /api/v1/native/issues/{id}/comments",
			"POST /api/v1/native/issues/{id}/transition",
			"GET /api/v1/native/labels",
			"POST /api/v1/native/labels/merge",
			"POST /api/v1/native/labels/rename",
			"DELETE /api/v1/native/labels/{label}",
		},
	},
	{
		Key:    "board-forge-unwired",
		Reason: "PUBLICATION OWED. The cloud forge↔board routes the studio calls (api/native.ts, api/forgeConnections.ts): card push, linked pull requests, CI and merge, and the per-repo sync toggle, manual sync and hooks (registerBoardForgeRoutes). They mount only with CloudBoardFor, which the offline spec build leaves nil; publishing them is the same board stub, then `task openapi:gen`.",
		Routes: []string{
			"PATCH /api/teams/{id}/forge/integrations/{iid}",
			"GET /api/teams/{id}/forge/integrations/{iid}/hooks",
			"POST /api/teams/{id}/forge/integrations/{iid}/sync",
			"GET /api/v1/native/issues/{id}/pulls",
			"POST /api/v1/native/issues/{id}/pulls",
			"GET /api/v1/native/issues/{id}/pulls/{number}/ci",
			"POST /api/v1/native/issues/{id}/pulls/{number}/merge",
			"POST /api/v1/native/issues/{id}/push",
		},
	},
	{
		Key:    "dlq-unwired",
		Reason: "PUBLICATION OWED. The super-admin DLQ inspection and replay the studio's DLQ page calls (api/dlq.ts). They mount only with the run queue (Config.Queue, the NATS backend), which the offline spec build leaves nil; publishing them is a queue stub in specConfig, then `task openapi:gen`.",
		Routes: []string{
			"GET /api/admin/dlq",
			"DELETE /api/admin/dlq/{seq}",
			"GET /api/admin/dlq/{seq}",
			"POST /api/admin/dlq/{seq}/replay",
		},
	},
	{
		Key:    "web-push-unwired",
		Reason: "PUBLICATION OWED. The browser push subscriptions, notification preferences and test push the studio calls (api/notifications.ts). They mount only with a push subscription store and a VAPID keypair (webPushEnabled), which the offline spec build leaves unset; publishing them is a stub store and keypair in specConfig, then `task openapi:gen`.",
		Routes: []string{
			"GET /api/v1/notifications/prefs",
			"PUT /api/v1/notifications/prefs",
			"DELETE /api/v1/notifications/push/subscriptions",
			"POST /api/v1/notifications/push/subscriptions",
			"POST /api/v1/notifications/push/test",
		},
	},
	{
		Key:    "schedules-unwired",
		Reason: "PUBLICATION OWED. The team-scoped recurring bot schedules the studio calls (api/schedules.ts). They mount only with the cloud schedule store (Config.ScheduledBots), which the offline spec build leaves nil; publishing them is a memory schedule store in specConfig, then `task openapi:gen`.",
		Routes: []string{
			"GET /api/teams/{id}/schedules",
			"POST /api/teams/{id}/schedules",
			"DELETE /api/teams/{id}/schedules/{sid}",
			"PATCH /api/teams/{id}/schedules/{sid}",
		},
	},
}

// unpublishedFamilies validates the allowlist: keys unique, a reason per
// family, every route spelled "METHOD /api/..." and named by one family
// only.
func unpublishedFamilies() ([]unpublishedFamily, error) {
	keys := map[string]bool{}
	owner := map[RouteInfo]string{}
	for _, f := range unpublishedAPIRoutes {
		if f.Key == "" || strings.TrimSpace(f.Reason) == "" {
			return nil, fmt.Errorf("unpublishedAPIRoutes: family %q carries no key or no reason — a route kept out of the spec is kept out for a stated reason", f.Key)
		}
		if keys[f.Key] {
			return nil, fmt.Errorf("unpublishedAPIRoutes: the key %q names two families", f.Key)
		}
		keys[f.Key] = true
		if len(f.Routes) == 0 {
			return nil, fmt.Errorf("unpublishedAPIRoutes: family %q names no route", f.Key)
		}
		for _, spelled := range f.Routes {
			r, err := parseUnpublishedRoute(spelled)
			if err != nil {
				return nil, fmt.Errorf("unpublishedAPIRoutes: family %q: %w", f.Key, err)
			}
			if prev, ok := owner[r]; ok {
				return nil, fmt.Errorf("unpublishedAPIRoutes: %q is named by both %q and %q", spelled, prev, f.Key)
			}
			owner[r] = f.Key
		}
	}
	return unpublishedAPIRoutes, nil
}

// parseUnpublishedRoute reads one "METHOD /api/..." allowlist spelling.
// The method is mandatory ("ANY" for a method-less registration), so a
// typo cannot widen an entry to every verb.
func parseUnpublishedRoute(spelled string) (RouteInfo, error) {
	method, path := splitRoutePattern(spelled)
	if method == "" || !strings.HasPrefix(path, "/api/") {
		return RouteInfo{}, fmt.Errorf("%q is not spelled \"METHOD /api/...\"", spelled)
	}
	if method == "ANY" {
		method = ""
	}
	return RouteInfo{Method: method, Pattern: path}, nil
}

// unpublishedIndex maps every named route to its family key. The families
// are validated first (unpublishedFamilies), so the parse cannot fail here.
func unpublishedIndex(families []unpublishedFamily) map[RouteInfo]string {
	out := map[RouteInfo]string{}
	for _, f := range families {
		for _, spelled := range f.Routes {
			if r, err := parseUnpublishedRoute(spelled); err == nil {
				out[r] = f.Key
			}
		}
	}
	return out
}

// nameUnpublishedRows stamps each unpublished row with its family key and
// names every disagreement between the rows and the allowlist, both ways:
// an unpublished row no family names, a named route no row mounts (stale:
// the route is gone or renamed), and a named route the spec now publishes
// (stale: its reason no longer holds).
func nameUnpublishedRows(routes []InventoryRoute, families []unpublishedFamily) []string {
	named := unpublishedIndex(families)
	rows := map[RouteInfo]bool{}
	var problems []string
	for i, r := range routes {
		key := RouteInfo{Method: r.Method, Pattern: r.Pattern}
		rows[key] = true
		family, ok := named[key]
		switch {
		case r.InSpec && ok:
			problems = append(problems, fmt.Sprintf("%s is published by openapi.json and still named by the unpublished family %q — drop the stale entry", routeInfoString(key), family))
		case !r.InSpec && !ok:
			problems = append(problems, fmt.Sprintf("%s is mounted and absent from openapi.json, and no unpublished family names it — publish it, or name it with its reason", routeInfoString(key)))
		case !r.InSpec:
			routes[i].Unpublished = family
		}
	}
	for r, family := range named {
		if !rows[r] {
			problems = append(problems, fmt.Sprintf("%s is named by the unpublished family %q and no mounted /api route matches it — drop the stale entry", routeInfoString(r), family))
		}
	}
	sort.Strings(problems)
	return problems
}

func routeInfoString(r RouteInfo) string {
	if r.Method == "" {
		return "ANY " + r.Pattern
	}
	return r.Method + " " + r.Pattern
}
