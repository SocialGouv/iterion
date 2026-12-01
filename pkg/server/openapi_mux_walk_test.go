package server

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/dispatcher"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/usernotify/webpush"
)

// The runtime mux walk: build the server in the wirings a deployment runs —
// a CLOUD one (the spec build's stubs plus every cloud-gated family: the
// per-team board, the run queue, web push, the schedule store) and a LOCAL
// one (the native board, the dispatcher manager, the layered secret store)
// — take every mux that serves /api in each (the main mux and the dedicated
// host-MCP gateway mux), and hold what they mount to three truths:
//
//   - RECORDED: every pattern the router serves is in the recording mux's
//     tables. The router cannot be enumerated, so the walk asks it: each
//     annex row and each recorded route is turned into a request, and the
//     pattern the router answers with must be a recorded one. With the
//     router unexported (route_recorder.go) and every mux of the package a
//     recording mux (TestEveryServerMuxIsARecordingMux), this is the walk's
//     proof the tables are the routing table.
//   - INVENTORIED: the mounted /api routes and the annex rows are the same
//     set — a mounted route the annex lacks is a surface nobody listed (the
//     prerequisite of serving /api under an alias, L6-21), an annex row no
//     wiring mounts is a ghost.
//   - PUBLISHED OR NAMED: every mounted /api route is in openapi.json or
//     named, with its reason, by unpublishedAPIRoutes — and a named route is
//     mounted and unpublished, or the entry is stale.
//
// One /api front routes through no mux: WorkspaceHost (workspace.go), the
// `iterion studio` workspace mode's public handler, answers through a path
// switch. The walk cannot ask it, so TestTheWorkspaceHostRoutesAreInventoried
// holds its inventory (workspaceHostAPIRoutes) to the path literals of its
// source instead; its forwards land on project servers whose muxes the walk
// holds.

// walkedMux is one mux that serves /api in one wiring.
type walkedMux struct {
	name string
	mux  *recordingMux
}

// walkedMuxes builds both wirings and returns every mux that serves /api.
func walkedMuxes(t *testing.T) []walkedMux {
	t.Helper()
	var out []walkedMux
	for _, w := range []struct {
		name  string
		build func(*testing.T) *Server
	}{
		{"cloud", newCloudWalkServer},
		{"local", newLocalWalkServer},
	} {
		s := w.build(t)
		out = append(out, walkedMux{name: w.name + " main mux", mux: s.mux})
		if s.boardMCPTokens == nil {
			t.Fatalf("the %s wiring carries no host-MCP token registry — the gateway mux would not be walked", w.name)
		}
		out = append(out, walkedMux{name: w.name + " host-MCP gateway mux", mux: s.hostMCPMux(s.runs.RunStore())})
	}
	return out
}

// newCloudWalkServer is the spec build's wiring plus every cloud-gated
// family the spec build leaves off.
func newCloudWalkServer(t *testing.T) *Server {
	t.Helper()
	cfg, err := specConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.CloudBoardFor = func(string) native.BoardStore { return nil }
	cfg.IssueTenantResolver = func(context.Context, string) (string, error) { return "", nil }
	cfg.Queue = newFakeDLQQueue()
	cfg.ScheduledBots = cloudsched.NewMemoryStore()
	cfg.PushSubscriptions = webpush.NewMemSubscriptionStore()
	cfg.WebPushVAPIDPublicKey = "pub"
	cfg.WebPushVAPIDPrivateKey = "priv"
	return newWalkServer(t, cfg)
}

// newLocalWalkServer is the local studio's wiring: the native board, the
// dispatcher manager and the layered secret store over a temp directory.
func newLocalWalkServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	logger := iterlog.New(iterlog.LevelError, nil)
	board, err := native.NewStore(filepath.Join(dir, "board"))
	if err != nil {
		t.Fatalf("native store: %v", err)
	}
	manager, err := dispatcher.NewManager(dispatcher.ManagerOptions{
		StoreDir:    filepath.Join(dir, "dispatcher-store"),
		NativeStore: board,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("dispatcher manager: %v", err)
	}
	global, err := secrets.NewFileGenericSecretStore(filepath.Join(dir, "secrets.json"))
	if err != nil {
		t.Fatalf("global secret store: %v", err)
	}
	cfg, err := specConfig(filepath.Join(dir, "spec"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.WorkDir = dir
	cfg.StoreDir = filepath.Join(dir, ".iterion")
	cfg.NativeTrackerStore = board
	cfg.Dispatcher = manager
	cfg.GenericSecrets = secrets.NewLayeredGenericSecretStore(global, nil)
	return newWalkServer(t, cfg)
}

func newWalkServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	s := New(cfg, iterlog.New(iterlog.LevelError, nil))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	if s.runs == nil {
		t.Fatal("the walk wiring did not wire the run console service")
	}
	return s
}

var walkWildcard = regexp.MustCompile(`\{[^}]*\}`)

// probePath turns a registered pattern into a path the pattern matches.
func probePath(pattern string) string {
	return walkWildcard.ReplaceAllStringFunc(pattern, func(w string) string {
		switch {
		case w == "{$}":
			return ""
		case strings.HasSuffix(w, "...}"):
			return "probe/rest"
		default:
			return "probe"
		}
	})
}

// unrecordedServedRoutes asks the router which pattern serves each
// candidate and names every answer the recording mux's tables do not hold:
// a route mounted past the recorder.
func unrecordedServedRoutes(name string, m *recordingMux, candidates []RouteInfo) []string {
	recorded := map[RouteInfo]bool{}
	for _, r := range m.MountedRoutes() {
		recorded[r] = true
	}
	var problems []string
	seen := map[string]bool{}
	for _, c := range candidates {
		method := c.Method
		if method == "" {
			method = "GET"
		}
		req := httptest.NewRequest(method, probePath(c.Pattern), nil)
		_, pattern := m.Handler(req)
		if pattern == "" || seen[pattern] {
			continue
		}
		seen[pattern] = true
		served := RouteInfo{}
		served.Method, served.Pattern = splitRoutePattern(pattern)
		if !recorded[served] {
			problems = append(problems, name+" serves "+pattern+" and its recording mux never recorded it — a route mounted past the recorder is invisible to the inventory")
		}
	}
	sort.Strings(problems)
	return problems
}

// walkProblems is the walk's verdict on the mounted /api routes (each with
// the muxes that mount it), the annex rows, the published spec and the
// named unpublished routes.
func walkProblems(mounted map[RouteInfo][]string, annex map[RouteInfo]bool, spec map[specPair]bool, named map[RouteInfo]string) []string {
	var problems []string
	for r, where := range mounted {
		if !annex[r] {
			problems = append(problems, routeInfoString(r)+" is mounted ("+strings.Join(where, ", ")+") and absent from "+RESTInventoryAnnexPath+" — run `task restapi:gen`")
		}
		published := inSpec(InventoryRoute{Method: r.Method, Pattern: r.Pattern}, spec)
		family, isNamed := named[r]
		switch {
		case !published && !isNamed:
			problems = append(problems, routeInfoString(r)+" is mounted ("+strings.Join(where, ", ")+"), absent from openapi.json, and no unpublished family names it — publish it, or name it with its reason in unpublishedAPIRoutes")
		case published && isNamed:
			problems = append(problems, routeInfoString(r)+" is published and still named by the unpublished family "+family+" — drop the stale entry")
		}
	}
	for r := range annex {
		if _, ok := mounted[r]; !ok {
			problems = append(problems, routeInfoString(r)+" is an annex row no walked mux mounts — a ghost row, or a family the walk's wirings no longer light")
		}
	}
	for r, family := range named {
		if _, ok := mounted[r]; !ok {
			problems = append(problems, routeInfoString(r)+" is named by the unpublished family "+family+" and no walked mux mounts it — drop the stale entry")
		}
	}
	sort.Strings(problems)
	return problems
}

func TestEveryMountedAPIRouteIsInventoriedAndPublishedOrNamed(t *testing.T) {
	t.Parallel()
	committed, err := os.ReadFile(filepath.Join("..", "..", RESTInventoryAnnexPath))
	if err != nil {
		t.Fatalf("read the committed annex: %v — run `task restapi:gen` and commit", err)
	}
	rows := annexRoutes(t, string(committed))
	if len(rows) < restAnnexPairFloor {
		t.Fatalf("read %d rows from %s, floor %d — the parse went blind and the walk would judge nothing", len(rows), RESTInventoryAnnexPath, restAnnexPairFloor)
	}
	annex := map[RouteInfo]bool{}
	for _, r := range rows {
		annex[r] = true
	}
	spec, err := readSpecPairs(filepath.Join("..", "..", "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	families, err := unpublishedFamilies()
	if err != nil {
		t.Fatal(err)
	}

	mounted := map[RouteInfo][]string{}
	raw := 0
	for _, w := range walkedMuxes(t) {
		candidates := append(w.mux.MountedRoutes(), rows...)
		for _, problem := range unrecordedServedRoutes(w.name, w.mux, candidates) {
			t.Error(problem)
		}
		for _, r := range w.mux.MountedRoutes() {
			if strings.HasPrefix(r.Pattern, "/api/") {
				mounted[r] = append(mounted[r], w.name)
			}
		}
		raw += len(w.mux.RawRoutes())
	}
	// The floors are the walk's blindness nets: a wiring that stops lighting
	// the sub-trees, or a recorder that stops recording them, would leave
	// the walk judging the literal table only.
	if len(mounted) < restAnnexPairFloor {
		t.Fatalf("the walk mounted %d /api route(s), floor %d — a wiring went dark and the walk judges a fraction of the surface", len(mounted), restAnnexPairFloor)
	}
	if raw < subtreeRouteFloor {
		t.Fatalf("the walk recorded %d raw route(s) across its muxes, floor %d — the sub-trees are no longer recorded", raw, subtreeRouteFloor)
	}
	t.Logf("walked %d mounted /api route(s) (%d raw registration(s)) against %d annex row(s)", len(mounted), raw, len(annex))
	for _, problem := range walkProblems(mounted, annex, spec, unpublishedIndex(families)) {
		t.Error(problem)
	}
}

// The verdict must redden on each defect it exists for, and stay silent on
// an agreeing surface.
func TestTheWalkVerdictBites(t *testing.T) {
	published := RouteInfo{Method: "GET", Pattern: "/api/orgs"}
	unpublished := RouteInfo{Method: "POST", Pattern: "/api/v1/mcp/board"}
	spec := map[specPair]bool{{"GET", "/api/orgs"}: true}
	mounted := map[RouteInfo][]string{published: {"main"}, unpublished: {"gateway"}}
	annex := map[RouteInfo]bool{published: true, unpublished: true}
	named := map[RouteInfo]string{unpublished: "run-token-mcp"}
	if problems := walkProblems(mounted, annex, spec, named); len(problems) > 0 {
		t.Fatalf("an agreeing surface reddened: %v", problems)
	}

	cases := []struct {
		name    string
		mutate  func(m map[RouteInfo][]string, a map[RouteInfo]bool, n map[RouteInfo]string)
		problem string
	}{
		{"a mounted route the annex lacks", func(m map[RouteInfo][]string, a map[RouteInfo]bool, _ map[RouteInfo]string) {
			delete(a, unpublished)
		}, "POST /api/v1/mcp/board is mounted (gateway) and absent from"},
		{"an unpublished route no family names", func(_ map[RouteInfo][]string, _ map[RouteInfo]bool, n map[RouteInfo]string) {
			delete(n, unpublished)
		}, "no unpublished family names it"},
		{"a named route that is published", func(_ map[RouteInfo][]string, _ map[RouteInfo]bool, n map[RouteInfo]string) {
			n[published] = "stale"
		}, "GET /api/orgs is published and still named"},
		{"a named route no mux mounts", func(_ map[RouteInfo][]string, _ map[RouteInfo]bool, n map[RouteInfo]string) {
			n[RouteInfo{Method: "GET", Pattern: "/api/gone"}] = "stale"
		}, "GET /api/gone is named by the unpublished family stale and no walked mux mounts it"},
		{"an annex row no mux mounts", func(_ map[RouteInfo][]string, a map[RouteInfo]bool, _ map[RouteInfo]string) {
			a[RouteInfo{Method: "GET", Pattern: "/api/ghost"}] = true
		}, "GET /api/ghost is an annex row no walked mux mounts"},
	}
	for _, c := range cases {
		m := map[RouteInfo][]string{}
		for k, v := range mounted {
			m[k] = v
		}
		a := map[RouteInfo]bool{}
		for k, v := range annex {
			a[k] = v
		}
		n := map[RouteInfo]string{}
		for k, v := range named {
			n[k] = v
		}
		c.mutate(m, a, n)
		problems := walkProblems(m, a, spec, n)
		if len(problems) != 1 || !strings.Contains(problems[0], c.problem) {
			t.Errorf("%s: want one problem containing %q, got %v", c.name, c.problem, problems)
		}
	}
}

// The recorder probe must name a pattern the router serves and no table
// holds — the shape of a mount past the recorder — and stay silent when
// every served pattern is recorded.
func TestTheRecorderProbeBites(t *testing.T) {
	m := newRecordingMux()
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	m.Handle("GET /api/orgs/{id}", ok)
	m.ServeMux.Handle("POST /api/v1/native/issues", ok)
	candidates := []RouteInfo{
		{Method: "GET", Pattern: "/api/orgs/{id}"},
		{Method: "POST", Pattern: "/api/v1/native/issues"},
		{Method: "GET", Pattern: "/api/v1/native/board"},
	}
	if problems := unrecordedServedRoutes("probe", m, candidates); len(problems) > 0 {
		t.Fatalf("a fully recorded mux reddened: %v", problems)
	}
	// Mounted on the router itself, past both tables.
	m.router.Handle("GET /api/v1/native/board", ok)
	problems := unrecordedServedRoutes("probe", m, candidates)
	if len(problems) != 1 || !strings.Contains(problems[0], "GET /api/v1/native/board") {
		t.Fatalf("a route mounted past the recorder was not named: %v", problems)
	}
}

// muxEscapes names every reach, in one parsed source file, past the
// recording mux: a selector on the unexported router field (the
// `s.mux.router.HandleFunc(...)` shape) and any use of net/http's own mux —
// its type or its constructor, called or not, under whatever name the file
// imports net/http by. The check is structural (go/ast), so a comment or a
// string never trips it and no spelling slips past it.
func muxEscapes(fset *token.FileSet, f *ast.File) []string {
	httpNames := map[string]bool{}
	for _, imp := range f.Imports {
		if imp.Path.Value != `"net/http"` {
			continue
		}
		name := "http"
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." {
			return []string{fset.Position(imp.Pos()).String() + ": dot-imports net/http — its mux is reachable unqualified"}
		}
		httpNames[name] = true
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch {
		case sel.Sel.Name == "router":
			out = append(out, fset.Position(sel.Sel.Pos()).String()+": reaches the recording mux's router")
		case sel.Sel.Name == "ServeMux" || sel.Sel.Name == "NewServeMux":
			if id, ok := sel.X.(*ast.Ident); ok && httpNames[id.Name] {
				out = append(out, fset.Position(sel.Sel.Pos()).String()+": uses net/http's "+sel.Sel.Name)
			}
		}
		return true
	})
	return out
}

// The router is reachable only through the recording mux: no non-test
// source of the package but route_recorder.go names the router field or
// net/http's mux, so no registrar can mount a pattern the inventory and the
// walk do not see.
func TestEveryServerMuxIsARecordingMux(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the server package: %v", err)
	}
	fset := token.NewFileSet()
	read := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "route_recorder.go" {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		read++
		for _, escape := range muxEscapes(fset, f) {
			t.Errorf("%s — a route mounted there escapes the recording mux's tables, the REST inventory and the mux walk; mount through newRecordingMux's Handle/HandleFunc or its ServeMux registrar", escape)
		}
	}
	if read < 100 {
		t.Fatalf("read %d source file(s) of the server package — the guard went blind", read)
	}
}

// The escape scan must name each spelling of a mount past the recorder and
// stay silent on the recording mux's own registrars.
func TestTheMuxEscapeScanBites(t *testing.T) {
	const clean = `package server
import "net/http"
func (s *Server) ok() {
	s.mux.HandleFunc("GET /api/a", nil)
	s.mux.ServeMux.HandleFunc("GET /api/b", nil) // http.NewServeMux() in a comment
	_ = "s.mux.router.Handle"
	var _ http.Handler
}
`
	cases := []struct{ name, body, want string }{
		{"the router field", `s.mux.router.HandleFunc("GET /api/hidden", nil)`, "reaches the recording mux's router"},
		{"the constructor", `_ = http.NewServeMux()`, "uses net/http's NewServeMux"},
		{"the constructor as a value", `f := http.NewServeMux; _ = f`, "uses net/http's NewServeMux"},
		{"new of the type", `_ = new(http.ServeMux)`, "uses net/http's ServeMux"},
		{"a composite literal", `_ = &http.ServeMux{}`, "uses net/http's ServeMux"},
		{"an aliased import", `_ = nethttp.NewServeMux()`, "uses net/http's NewServeMux"},
	}
	scan := func(src string) []string {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "probe.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse the probe: %v\n%s", err, src)
		}
		return muxEscapes(fset, f)
	}
	if got := scan(clean); len(got) > 0 {
		t.Fatalf("the recording mux's own registrars reddened: %v", got)
	}
	for _, c := range cases {
		src := strings.Replace(clean, "\tvar _ http.Handler\n", "\tvar _ http.Handler\n\t"+c.body+"\n", 1)
		if c.name == "an aliased import" {
			src = strings.Replace(src, `import "net/http"`, `import nethttp "net/http"`, 1)
			src = strings.Replace(src, "var _ http.Handler", "var _ nethttp.Handler", 1)
		}
		got := scan(src)
		if len(got) != 1 || !strings.Contains(got[0], c.want) {
			t.Errorf("%s: want one escape containing %q, got %v", c.name, c.want, got)
		}
	}
	if got := scan("package server\nimport . \"net/http\"\nvar _ = NewServeMux\n"); len(got) != 1 || !strings.Contains(got[0], "dot-imports net/http") {
		t.Errorf("a dot-import: want one escape naming it, got %v", got)
	}
}

// workspaceAPILiteral is a path literal that addresses the API: absolute
// ("/api/...") as WorkspaceHost.ServeHTTP spells it, or relative to the
// "/x/{id}/" scope ("api/...") as serveScoped spells it.
var workspaceAPILiteral = regexp.MustCompile(`^/?api(/|$)`)

// workspaceHostSources diffs the API path literals of a parsed source file
// against the sources workspaceHostAPIRoutes declares, both ways.
func workspaceHostSources(fset *token.FileSet, f *ast.File, routes []workspaceHostRoute) []string {
	declared := map[string]bool{}
	for _, r := range routes {
		for _, src := range r.Sources {
			declared[src] = true
		}
	}
	found := map[string]bool{}
	var problems []string
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		v, err := strconv.Unquote(lit.Value)
		if err != nil || !workspaceAPILiteral.MatchString(v) {
			return true
		}
		found[v] = true
		if !declared[v] {
			problems = append(problems, fmt.Sprintf("%s: WorkspaceHost matches the path %q and no workspaceHostAPIRoutes entry (rest_inventory_workspace.go) declares it — inventory the route, then `task restapi:gen`", fset.Position(lit.Pos()), v))
		}
		return true
	})
	for src := range declared {
		if !found[src] {
			problems = append(problems, fmt.Sprintf("workspaceHostAPIRoutes declares the path %q and workspace.go never matches it — a ghost entry", src))
		}
	}
	sort.Strings(problems)
	return problems
}

// WorkspaceHost routes through a path switch, not a mux, so neither the
// recorder nor the walk sees it: its inventory is held to the path literals
// of workspace.go instead, both ways.
func TestTheWorkspaceHostRoutesAreInventoried(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "workspace.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse workspace.go: %v", err)
	}
	if len(workspaceHostAPIRoutes) < 10 {
		t.Fatalf("workspaceHostAPIRoutes holds %d route(s) — the inventory went blind", len(workspaceHostAPIRoutes))
	}
	for _, p := range workspaceHostSources(fset, f, workspaceHostAPIRoutes) {
		t.Error(p)
	}
}

// The source diff must name an undeclared literal and a ghost entry, and
// stay silent on an agreeing pair.
func TestTheWorkspaceHostScanBites(t *testing.T) {
	const src = `package server
func route(p, sub string) {
	switch p {
	case "/api/workspace/runtimes": // "/api/in-a-comment"
	}
	_ = sub == "api/project/identity"
	_ = "not/api/a-path"
}
`
	routes := []workspaceHostRoute{
		{Pattern: "/api/workspace/runtimes", Sources: []string{"/api/workspace/runtimes"}},
		{Pattern: "/x/{id}/api/project/identity", Sources: []string{"api/project/identity"}},
	}
	scan := func(src string, routes []workspaceHostRoute) []string {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "workspace.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse the probe: %v", err)
		}
		return workspaceHostSources(fset, f, routes)
	}
	if got := scan(src, routes); len(got) > 0 {
		t.Fatalf("an agreeing pair reddened: %v", got)
	}
	if got := scan(strings.Replace(src, `_ = "not/api/a-path"`, `_ = sub == "api/workspace/handoffs"`, 1), routes); len(got) != 1 || !strings.Contains(got[0], `"api/workspace/handoffs" and no workspaceHostAPIRoutes entry`) {
		t.Errorf("an undeclared literal: want one problem naming it, got %v", got)
	}
	ghost := append(append([]workspaceHostRoute(nil), routes...), workspaceHostRoute{Pattern: "/api/gone", Sources: []string{"/api/gone"}})
	if got := scan(src, ghost); len(got) != 1 || !strings.Contains(got[0], `"/api/gone" and workspace.go never matches it`) {
		t.Errorf("a ghost entry: want one problem naming it, got %v", got)
	}
}
