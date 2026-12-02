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
	"slices"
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
	m.recordedRouter.Handle("GET /api/v1/native/board", ok)
	problems := unrecordedServedRoutes("probe", m, candidates)
	if len(problems) != 1 || !strings.Contains(problems[0], "GET /api/v1/native/board") {
		t.Fatalf("a route mounted past the recorder was not named: %v", problems)
	}
}

// httpImportNames returns the names a parsed file imports net/http under,
// or a problem naming a dot-import, under which net/http's identifiers read
// unqualified and no selector scan sees them.
func httpImportNames(fset *token.FileSet, f *ast.File) (map[string]bool, string) {
	names := map[string]bool{}
	for _, imp := range f.Imports {
		if imp.Path.Value != `"net/http"` {
			continue
		}
		name := "http"
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." {
			return nil, fset.Position(imp.Pos()).String() + ": dot-imports net/http — its identifiers are reachable unqualified"
		}
		names[name] = true
	}
	return names, ""
}

// isHTTPSelector reports whether sel is net/http's name, under one of the
// names the file imports net/http by.
func isHTTPSelector(sel *ast.SelectorExpr, httpNames map[string]bool, name string) bool {
	id, ok := sel.X.(*ast.Ident)
	return ok && httpNames[id.Name] && sel.Sel.Name == name
}

// recordedRouterField is the recording mux's router field. A selector
// naming it is a reach to the router: the name is distinctive, so no
// unrelated field or method of the package trips the guard by sharing it.
const recordedRouterField = "recordedRouter"

// muxEscapes names every reach, in one parsed source file, past the
// recording mux: a selector on its recordedRouter field (the
// `s.mux.recordedRouter.HandleFunc(...)` shape) and any use of net/http's
// own mux — its type or its constructor, called or not, under whatever name
// the file imports net/http by. The check is structural (go/ast), so a
// comment or a string never trips it and no spelling slips past it.
func muxEscapes(fset *token.FileSet, f *ast.File) []string {
	httpNames, dot := httpImportNames(fset, f)
	if dot != "" {
		return []string{dot}
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch {
		case sel.Sel.Name == recordedRouterField:
			out = append(out, fset.Position(sel.Sel.Pos()).String()+": reaches the recording mux's router")
		case isHTTPSelector(sel, httpNames, "ServeMux"), isHTTPSelector(sel, httpNames, "NewServeMux"):
			out = append(out, fset.Position(sel.Sel.Pos()).String()+": uses net/http's "+sel.Sel.Name)
		}
		return true
	})
	return out
}

// recorderRouterCalls is the one router method each function of
// route_recorder.go may call: the registrars, which record what they mount,
// and the two serving reads. A new function that touches the router is
// refused until it is written here.
var recorderRouterCalls = map[string]string{
	"recordingMux.Handle":     "Handle",
	"recordingMux.HandleFunc": "HandleFunc",
	"recordingMux.ServeHTTP":  "ServeHTTP",
	"recordingMux.Handler":    "Handler",
	"rawRegistrar.Handle":     "Handle",
	"rawRegistrar.HandleFunc": "HandleFunc",
}

// enclosingDeclName names the declaration a node stack is inside:
// "Recv.Method", "Func", or "package scope".
func enclosingDeclName(stack []ast.Node) string {
	for _, n := range stack {
		fd, ok := n.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Recv == nil || len(fd.Recv.List) == 0 {
			return fd.Name.Name
		}
		recv := fd.Recv.List[0].Type
		if star, ok := recv.(*ast.StarExpr); ok {
			recv = star.X
		}
		if id, ok := recv.(*ast.Ident); ok {
			return id.Name + "." + fd.Name.Name
		}
		return fd.Name.Name
	}
	return "package scope"
}

// inRecordedRouterField reports whether a node stack sits in the type of
// the recordingMux.recordedRouter field.
func inRecordedRouterField(stack []ast.Node) bool {
	inType := false
	for _, n := range stack {
		if ts, ok := n.(*ast.TypeSpec); ok {
			inType = ts.Name.Name == "recordingMux"
		}
		if fl, ok := n.(*ast.Field); ok && inType && len(fl.Names) == 1 && fl.Names[0].Name == recordedRouterField {
			return true
		}
	}
	return false
}

// recorderLeaks names every way route_recorder.go itself could hand the
// router out past its tables: a function calling a router method
// recorderRouterCalls does not grant it, the router taken as a value
// (returned, assigned, passed, converted, a method value), a net/http mux
// built outside newRecordingMux or more than once, and net/http's ServeMux
// type named anywhere but the router field.
func recorderLeaks(fset *token.FileSet, f *ast.File) []string {
	httpNames, dot := httpImportNames(fset, f)
	if dot != "" {
		return []string{dot}
	}
	var out []string
	built := 0
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		decl := enclosingDeclName(stack)
		pos := fset.Position(sel.Sel.Pos()).String()
		switch {
		case sel.Sel.Name == recordedRouterField:
			var method string
			if len(stack) >= 3 {
				if outer, ok := stack[len(stack)-2].(*ast.SelectorExpr); ok && outer.X == sel {
					if call, ok := stack[len(stack)-3].(*ast.CallExpr); ok && call.Fun == outer {
						method = outer.Sel.Name
					}
				}
			}
			switch {
			case method == "":
				out = append(out, pos+": "+decl+" takes the router as a value — it would leave the recorder")
			case recorderRouterCalls[decl] != method:
				out = append(out, pos+": "+decl+" calls the router's "+method+" — recorderRouterCalls does not grant it")
			}
		case isHTTPSelector(sel, httpNames, "NewServeMux"):
			built++
			if decl != "newRecordingMux" {
				out = append(out, pos+": "+decl+" builds a net/http mux — only newRecordingMux may")
			}
		case isHTTPSelector(sel, httpNames, "ServeMux"):
			if !inRecordedRouterField(stack) {
				out = append(out, pos+": "+decl+" names net/http's ServeMux outside the recordingMux."+recordedRouterField+" field")
			}
		}
		return true
	})
	if built != 1 {
		out = append(out, fmt.Sprintf("%s: builds %d net/http mux(es) — want exactly the one newRecordingMux builds", fset.Position(f.Package).Filename, built))
	}
	return out
}

// The router is reachable only through the recording mux: no non-test
// source of the package but route_recorder.go names the recordedRouter
// field or net/http's mux, and route_recorder.go calls the router only from
// the functions recorderRouterCalls grants, so no registrar can mount a
// pattern the inventory and the walk do not see.
func TestEveryServerMuxIsARecordingMux(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the server package: %v", err)
	}
	fset := token.NewFileSet()
	read, recorderRead := 0, false
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		read++
		if name == "route_recorder.go" {
			recorderRead = true
			for _, leak := range recorderLeaks(fset, f) {
				t.Errorf("%s — the router leaves the recorder there, so a route can be mounted past its tables, the REST inventory and the mux walk", leak)
			}
			continue
		}
		for _, escape := range muxEscapes(fset, f) {
			t.Errorf("%s — a route mounted there escapes the recording mux's tables, the REST inventory and the mux walk; mount through newRecordingMux's Handle/HandleFunc or its ServeMux registrar", escape)
		}
	}
	if read < 100 || !recorderRead {
		t.Fatalf("read %d source file(s) of the server package, route_recorder.go read: %v — the guard went blind", read, recorderRead)
	}
}

// The escape scan must name each spelling of a mount past the recorder and
// stay silent on the recording mux's own registrars and on an unrelated
// field named router.
func TestTheMuxEscapeScanBites(t *testing.T) {
	const clean = `package server
import "net/http"
type spine struct{ router func() string }
func (s *Server) ok(sp spine) {
	s.mux.HandleFunc("GET /api/a", nil)
	s.mux.ServeMux.HandleFunc("GET /api/b", nil) // http.NewServeMux() in a comment
	_ = "s.mux.recordedRouter.Handle"
	_ = sp.router()
	var _ http.Handler
}
`
	cases := []struct{ name, body, want string }{
		{"the router field", `s.mux.recordedRouter.HandleFunc("GET /api/hidden", nil)`, "reaches the recording mux's router"},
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
		t.Fatalf("the recording mux's own registrars or an unrelated router field reddened: %v", got)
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

// The recorder scan must stay silent on route_recorder.go as it stands and
// name each way the file could hand the router out.
func TestTheRecorderLeakScanBites(t *testing.T) {
	source, err := os.ReadFile("route_recorder.go")
	if err != nil {
		t.Fatalf("read route_recorder.go: %v", err)
	}
	scan := func(src string) []string {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "route_recorder.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse the probe: %v\n%s", err, src)
		}
		return recorderLeaks(fset, f)
	}
	if got := scan(string(source)); len(got) > 0 {
		t.Fatalf("route_recorder.go as it stands reddened: %v", got)
	}
	cases := []struct{ name, old, new, want string }{
		{"an accessor", "", "func (m *recordingMux) Router() *http.ServeMux { return m.recordedRouter }", "recordingMux.Router takes the router as a value"},
		{"an unrecorded registrar", "", "func (m *recordingMux) Quiet(p string, h http.Handler) { m.recordedRouter.Handle(p, h) }", "recordingMux.Quiet calls the router's Handle"},
		{"a conversion in a granted function", "m.recordedRouter.ServeHTTP(w, r)", "http.Handler(m.recordedRouter).ServeHTTP(w, r)", "recordingMux.ServeHTTP takes the router as a value"},
		{"a second mux", "", "var spare = http.NewServeMux()", "package scope builds a net/http mux"},
	}
	for _, c := range cases {
		src := string(source) + "\n" + c.new + "\n"
		if c.old != "" {
			if !strings.Contains(string(source), c.old) {
				t.Fatalf("%s: route_recorder.go no longer holds %q — rewrite the probe", c.name, c.old)
			}
			src = strings.Replace(string(source), c.old, c.new, 1)
		}
		got := scan(src)
		found := false
		for _, g := range got {
			found = found || strings.Contains(g, c.want)
		}
		if !found {
			t.Errorf("%s: want a leak containing %q, got %v", c.name, c.want, got)
		}
	}
}

// workspaceAPILiteral is a path literal that addresses the API: absolute
// ("/api/...") as WorkspaceHost.ServeHTTP spells it, or relative to the
// "/x/{id}/" scope ("api/...") as serveScoped spells it.
var workspaceAPILiteral = regexp.MustCompile(`^/?api(/|$)`)

// httpMethodNames maps net/http's method constants, and the method names a
// source may spell out, to the method they name.
var httpMethodNames = map[string]string{
	"MethodGet": "GET", "MethodHead": "HEAD", "MethodPost": "POST", "MethodPut": "PUT",
	"MethodPatch": "PATCH", "MethodDelete": "DELETE", "MethodConnect": "CONNECT",
	"MethodOptions": "OPTIONS", "MethodTrace": "TRACE",
	"GET": "GET", "HEAD": "HEAD", "POST": "POST", "PUT": "PUT", "PATCH": "PATCH",
	"DELETE": "DELETE", "CONNECT": "CONNECT", "OPTIONS": "OPTIONS", "TRACE": "TRACE",
}

// workspaceMatchSite returns the nodes of the innermost match site of the
// literal on top of stack — the case clause whose list holds it, or the if
// statement whose condition holds it — or nil when the literal matches
// nothing there (a prefix trimmed, a path built).
func workspaceMatchSite(stack []ast.Node) []ast.Node {
	lit := stack[len(stack)-1]
	holds := func(e ast.Node) bool { return e.Pos() <= lit.Pos() && lit.End() <= e.End() }
	for i := len(stack) - 2; i >= 0; i-- {
		switch s := stack[i].(type) {
		case *ast.CaseClause:
			for _, e := range s.List {
				if holds(e) {
					site := make([]ast.Node, 0, len(s.List)+len(s.Body))
					for _, e := range s.List {
						site = append(site, e)
					}
					for _, b := range s.Body {
						site = append(site, b)
					}
					return site
				}
			}
		case *ast.IfStmt:
			if holds(s.Cond) {
				return []ast.Node{s.Cond, s.Body}
			}
		case *ast.FuncDecl, *ast.FuncLit:
			return nil
		}
	}
	return nil
}

// methodsNamed collects the HTTP methods a match site names: net/http's
// method constants and the method names spelled as strings.
func methodsNamed(site []ast.Node, httpNames map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, n := range site {
		ast.Inspect(n, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && httpNames[id.Name] && strings.HasPrefix(x.Sel.Name, "Method") {
					if m, ok := httpMethodNames[x.Sel.Name]; ok {
						out[m] = true
					}
				}
			case *ast.BasicLit:
				if v, err := strconv.Unquote(x.Value); err == nil && x.Kind == token.STRING {
					if m, ok := httpMethodNames[v]; ok && m == v {
						out[m] = true
					}
				}
			}
			return true
		})
	}
	return out
}

// methodSet renders a method set, "any" standing for the empty method.
func methodSet(set map[string]bool) string {
	var out []string
	for m := range set {
		if m == "" {
			m = "any"
		}
		out = append(out, m)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// workspaceHostSources diffs the API path literals of the WorkspaceHost
// sources against the Sources workspaceHostAPIRoutes declares, both ways,
// and, for each literal a case clause or an if condition matches, the
// methods that site names (none = any method) against the Methods of the
// entries declaring the literal. A site that names a method to refuse it
// reads as serving it, so the scan errs loud there; a path the code
// computes (a prefix stripped, then compared) is out of its reach.
func workspaceHostSources(fset *token.FileSet, files []*ast.File, routes []workspaceHostRoute) []string {
	declared := map[string]map[string]bool{}
	for _, r := range routes {
		for _, src := range r.Sources {
			if declared[src] == nil {
				declared[src] = map[string]bool{}
			}
			declared[src][r.Method] = true
		}
	}
	served := map[string]map[string]bool{}
	where := map[string]string{}
	var problems []string
	for _, f := range files {
		httpNames, dot := httpImportNames(fset, f)
		if dot != "" {
			problems = append(problems, dot)
			continue
		}
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			v, err := strconv.Unquote(lit.Value)
			if err != nil || !workspaceAPILiteral.MatchString(v) {
				return true
			}
			if served[v] == nil {
				served[v] = map[string]bool{}
				where[v] = fset.Position(lit.Pos()).String()
			}
			if site := workspaceMatchSite(stack); site != nil {
				methods := methodsNamed(site, httpNames)
				if len(methods) == 0 {
					methods[""] = true
				}
				for m := range methods {
					served[v][m] = true
				}
			}
			return true
		})
	}
	for v, methods := range served {
		want, ok := declared[v]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: WorkspaceHost matches the path %q and no workspaceHostAPIRoutes entry (rest_inventory_workspace.go) declares it — inventory the route, then `task restapi:gen`", where[v], v))
			continue
		}
		if len(methods) > 0 && methodSet(methods) != methodSet(want) {
			problems = append(problems, fmt.Sprintf("%s: WorkspaceHost serves the path %q for %s and workspaceHostAPIRoutes declares %s — make the entries say what the code serves, then `task restapi:gen`", where[v], v, methodSet(methods), methodSet(want)))
		}
	}
	for src := range declared {
		if served[src] == nil {
			problems = append(problems, fmt.Sprintf("workspaceHostAPIRoutes declares the path %q and no WorkspaceHost source matches it — a ghost entry", src))
		}
	}
	sort.Strings(problems)
	return problems
}

// declaresWorkspaceHostMethod reports whether a parsed file declares a
// method on WorkspaceHost.
func declaresWorkspaceHostMethod(f *ast.File) bool {
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || len(fd.Recv.List) == 0 {
			continue
		}
		recv := fd.Recv.List[0].Type
		if star, ok := recv.(*ast.StarExpr); ok {
			recv = star.X
		}
		if id, ok := recv.(*ast.Ident); ok && id.Name == "WorkspaceHost" {
			return true
		}
	}
	return false
}

// WorkspaceHost routes through a path switch, not a mux, so neither the
// recorder nor the walk sees it: its inventory is held, both ways, to the
// path literals of every non-test source that declares a WorkspaceHost
// method, and each matched literal to the methods its site names.
func TestTheWorkspaceHostRoutesAreInventoried(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the server package: %v", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	var names []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if declaresWorkspaceHostMethod(f) {
			files = append(files, f)
			names = append(names, name)
		}
	}
	if !slices.Contains(names, "workspace.go") || !slices.Contains(names, "workspace_handoff.go") {
		t.Fatalf("the WorkspaceHost sources read are %v, without workspace.go or workspace_handoff.go — the scan went blind", names)
	}
	if len(workspaceHostAPIRoutes) < 10 {
		t.Fatalf("workspaceHostAPIRoutes holds %d route(s) — the inventory went blind", len(workspaceHostAPIRoutes))
	}
	for _, p := range workspaceHostSources(fset, files, workspaceHostAPIRoutes) {
		t.Error(p)
	}
}

// The source diff must name an undeclared literal in any WorkspaceHost
// source, a method the code serves and the inventory does not declare (or
// the reverse), and a ghost entry, and stay silent on an agreeing set.
func TestTheWorkspaceHostScanBites(t *testing.T) {
	const host = `package server
import "net/http"
func (h *WorkspaceHost) route(r *http.Request, p, sub string) {
	switch p {
	case "/api/workspace/runtimes": // "/api/in-a-comment"
		if r.Method != http.MethodGet {
			return
		}
	}
	if sub == "api/project/identity" {
		return
	}
	_ = "not/api/a-path"
}
`
	const sibling = `package server
func (h *WorkspaceHost) sibling(p string) bool {
	return false
}
`
	routes := []workspaceHostRoute{
		{Method: "GET", Pattern: "/api/workspace/runtimes", Sources: []string{"/api/workspace/runtimes"}},
		{Pattern: "/x/{id}/api/project/identity", Sources: []string{"api/project/identity"}},
	}
	scan := func(hostSrc, siblingSrc string, routes []workspaceHostRoute) []string {
		fset := token.NewFileSet()
		var files []*ast.File
		for name, src := range map[string]string{"workspace.go": hostSrc, "workspace_handoff.go": siblingSrc} {
			f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse the %s probe: %v\n%s", name, err, src)
			}
			files = append(files, f)
		}
		return workspaceHostSources(fset, files, routes)
	}
	if got := scan(host, sibling, routes); len(got) > 0 {
		t.Fatalf("an agreeing set reddened: %v", got)
	}
	edit := func(src, old, new string) string {
		if !strings.Contains(src, old) {
			t.Fatalf("the probe no longer holds %q", old)
		}
		return strings.Replace(src, old, new, 1)
	}
	cases := []struct {
		name, host, sibling, want string
	}{
		{"an undeclared literal", edit(host, `_ = "not/api/a-path"`, `_ = sub == "api/workspace/handoffs"`), sibling, `"api/workspace/handoffs" and no workspaceHostAPIRoutes entry`},
		{"an undeclared literal in a sibling source", host, edit(sibling, "return false", `return p == "/api/workspace/zz-sibling"`), `workspace_handoff.go:3:`},
		{"a method served and not declared", edit(host, "r.Method != http.MethodGet {", "r.Method != http.MethodGet && r.Method != http.MethodDelete {"), sibling, `serves the path "/api/workspace/runtimes" for DELETE, GET and workspaceHostAPIRoutes declares GET`},
		{"a method check dropped", edit(host, "r.Method != http.MethodGet {", `r.URL == nil {`), sibling, `serves the path "/api/workspace/runtimes" for any and workspaceHostAPIRoutes declares GET`},
		{"a method spelled out", edit(host, `sub == "api/project/identity" {`, `sub == "api/project/identity" && r.Method == "POST" {`), sibling, `serves the path "api/project/identity" for POST and workspaceHostAPIRoutes declares any`},
	}
	for _, c := range cases {
		if got := scan(c.host, c.sibling, routes); len(got) != 1 || !strings.Contains(got[0], c.want) {
			t.Errorf("%s: want one problem containing %q, got %v", c.name, c.want, got)
		}
	}
	ghost := append(append([]workspaceHostRoute(nil), routes...), workspaceHostRoute{Pattern: "/api/gone", Sources: []string{"/api/gone"}})
	if got := scan(host, sibling, ghost); len(got) != 1 || !strings.Contains(got[0], `"/api/gone" and no WorkspaceHost source matches it`) {
		t.Errorf("a ghost entry: want one problem naming it, got %v", got)
	}
}
