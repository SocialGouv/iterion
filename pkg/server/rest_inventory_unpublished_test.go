package server

import (
	"strings"
	"testing"
)

// A raw sub-tree route takes the rung of the strictest mount containing
// it, keeps the scanned row when the literal scan already holds it, and is
// refused when no mount line contains it.
func TestMergeSubtreeRoutesTakesTheStrictestMountAndRefusesAnOrphan(t *testing.T) {
	scanned := []InventoryRoute{{Method: "POST", Pattern: "/api/v1/forge/publish-review", Rung: "open", File: "server_routes.go"}}
	mounts := []subtreeMount{
		{prefix: "/api/v1/native", wrapper: "s.requireAuth", file: "server_routes.go"},
		{prefix: "/api/v1/native", wrapper: "s.boardWriteAuth", file: "board_cloud_routes.go"},
		{prefix: "/api/v1/mcp/board", file: "server_routes.go"},
	}
	raw := []RouteInfo{
		{Method: "POST", Pattern: "/api/v1/forge/publish-review"},
		{Method: "GET", Pattern: "/api/v1/native/issues"},
		{Method: "POST", Pattern: "/api/v1/mcp/board"},
		{Method: "GET", Pattern: "/api/v1/mcp/board/"},
	}
	got, err := mergeSubtreeRoutes(scanned, raw, mounts)
	if err != nil {
		t.Fatal(err)
	}
	want := map[RouteInfo]InventoryRoute{
		{Method: "POST", Pattern: "/api/v1/forge/publish-review"}: scanned[0],
		{Method: "GET", Pattern: "/api/v1/native/issues"}:         {Method: "GET", Pattern: "/api/v1/native/issues", Rung: "session + write rung", File: "board_cloud_routes.go"},
		{Method: "POST", Pattern: "/api/v1/mcp/board"}:            {Method: "POST", Pattern: "/api/v1/mcp/board", Rung: "open", File: "server_routes.go"},
		{Method: "GET", Pattern: "/api/v1/mcp/board/"}:            {Method: "GET", Pattern: "/api/v1/mcp/board/", Rung: "open", File: "server_routes.go"},
	}
	if len(got) != len(want) {
		t.Fatalf("merged %d rows, want %d: %+v", len(got), len(want), got)
	}
	for _, r := range got {
		if w := want[RouteInfo{Method: r.Method, Pattern: r.Pattern}]; r != w {
			t.Errorf("row %s %s = %+v, want %+v", r.Method, r.Pattern, r, w)
		}
	}
	// A prefix is a path prefix, not a string one: /api/v1/nativeX is not
	// under /api/v1/native.
	_, err = mergeSubtreeRoutes(nil, []RouteInfo{{Method: "GET", Pattern: "/api/v1/nativeX/issues"}}, mounts)
	if err == nil || !strings.Contains(err.Error(), "no sub-tree mount line") {
		t.Fatalf("a raw route no mount contains must refuse the generation, got %v", err)
	}
}

// The mount scan reads the wrapper of a middleware mount and refuses one it
// cannot name.
func TestSubtreeMountScanReadsTheWrapper(t *testing.T) {
	mounts, err := scanSubtreeMounts(".")
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]bool{}
	for _, m := range mounts {
		byKey[m.file+" "+m.prefix+" "+m.wrapper] = true
	}
	for _, want := range []string{
		"board_cloud_routes.go /api/v1/native s.boardWriteAuth",
		"server_routes.go /api/v1/native s.requireAuth",
		"server_routes.go /api/v1/dispatcher s.requireAuth",
		"server_routes.go /api/v1/mcp/board ",
		"mcp_board_handler.go /api/v1/mcp/connectors ",
	} {
		if !byKey[want] {
			t.Errorf("the mount scan did not read %q; read %v", want, byKey)
		}
	}
	m := subtreeMountRe.FindStringSubmatch(`	api.RegisterRoutesWithMiddleware(s.mux.ServeMux, "/api/v1/native", wrap(s.requireAuth))`)
	if m == nil || subtreeWrapperRe.FindStringSubmatch(m[3]) != nil {
		t.Fatalf("a wrapper spelled as a call must be unreadable to the wrapper scan, got %v", m)
	}
}

// The allowlist gate names an unpublished row no family names, a named
// route no row mounts, and a named route the spec publishes — and stamps
// the family key on the rows it names.
func TestNameUnpublishedRowsBitesBothWays(t *testing.T) {
	families := []unpublishedFamily{{Key: "run-token-mcp", Reason: "r", Routes: []string{"POST /api/v1/mcp/board"}}}
	routes := []InventoryRoute{
		{Method: "GET", Pattern: "/api/orgs", InSpec: true},
		{Method: "POST", Pattern: "/api/v1/mcp/board"},
	}
	if problems := nameUnpublishedRows(routes, families); len(problems) > 0 {
		t.Fatalf("an agreeing allowlist reddened: %v", problems)
	}
	if routes[1].Unpublished != "run-token-mcp" || routes[0].Unpublished != "" {
		t.Fatalf("the family key was not stamped on the unpublished row only: %+v", routes)
	}

	unnamed := []InventoryRoute{{Method: "POST", Pattern: "/api/v1/mcp/board"}, {Method: "GET", Pattern: "/api/v1/mcp/runs"}}
	if p := nameUnpublishedRows(unnamed, families); len(p) != 1 || !strings.Contains(p[0], "GET /api/v1/mcp/runs is mounted and absent from openapi.json") {
		t.Errorf("an unnamed unpublished row was not named: %v", p)
	}
	gone := []InventoryRoute{{Method: "GET", Pattern: "/api/orgs", InSpec: true}}
	if p := nameUnpublishedRows(gone, families); len(p) != 1 || !strings.Contains(p[0], "no mounted /api route matches it") {
		t.Errorf("a stale entry for a route that no longer exists was not named: %v", p)
	}
	published := []InventoryRoute{{Method: "POST", Pattern: "/api/v1/mcp/board", InSpec: true}}
	if p := nameUnpublishedRows(published, families); len(p) != 1 || !strings.Contains(p[0], "is published by openapi.json and still named") {
		t.Errorf("a stale entry for a published route was not named: %v", p)
	}
}

// The committed allowlist validates: unique keys, a reason per family, each
// route spelled with its method and named once.
func TestTheUnpublishedAllowlistValidates(t *testing.T) {
	if _, err := unpublishedFamilies(); err != nil {
		t.Fatal(err)
	}
	if _, err := parseUnpublishedRoute("/api/v1/mcp/board"); err == nil {
		t.Error("a route spelled without its method must refuse")
	}
	if r, err := parseUnpublishedRoute("ANY /api/anything"); err != nil || r.Method != "" {
		t.Errorf("ANY spells a method-less registration, got %+v %v", r, err)
	}
}
