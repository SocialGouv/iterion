package server

import (
	"net/http"
	"sort"
	"strings"
	"sync"
)

// recordingMux is the ONE routing table of the server, and the choke point
// every registration crosses: the *http.ServeMux that serves requests is
// the unexported recordedRouter field. TestEveryServerMuxIsARecordingMux
// refuses any other source of the package that names this field or uses an
// *http.ServeMux of its own, and holds this file to calling the router only
// from its registrars, which record what they mount, and its two serving
// reads, so a pattern cannot be mounted without being recorded. It keeps two
// tables over the same router:
//
//   - the PUBLISHED table, filled through Handle/HandleFunc — the source of
//     truth behind GET /api/openapi.json and GET /api/routes, so the
//     published spec can never drift from the code;
//   - the RAW table, filled through the ServeMux registrar — the specialized
//     sub-trees (native board, dispatcher, the run-token MCP and forge
//     surfaces) mounted by registrars of other packages, which route exactly
//     like the published ones and stay out of the published spec. The REST
//     inventory annex (rest_inventory.go) and the mux walk
//     (openapi_mux_walk_test.go) read it, so a sub-tree is inventoried even
//     though it is not published.
type recordingMux struct {
	recordedRouter *http.ServeMux

	// ServeMux is the raw registrar. The field keeps the spelling the
	// route witnesses parse at the mount sites (`s.mux.ServeMux`,
	// internal/routescan and the annex's mount scan), so a mount reads the
	// same whether its routes are published or raw.
	ServeMux *rawRegistrar

	mu     sync.Mutex
	routes []RouteInfo
	raw    []RouteInfo
}

// rawRegistrar mounts a pattern on the recording mux's router and records
// it in the RAW table. It satisfies the registrar interfaces the sub-tree
// packages accept (native.RouteMux, dispatcher.RouteMux, hostmcp.RouteMux).
type rawRegistrar struct {
	m *recordingMux
}

// RouteInfo is a single recorded route: an HTTP method (empty = any) and the
// path pattern as registered (Go 1.22 ServeMux syntax, e.g. "/api/orgs/{id}").
type RouteInfo struct {
	Method  string `json:"method"`
	Pattern string `json:"pattern"`
}

func newRecordingMux() *recordingMux {
	m := &recordingMux{recordedRouter: http.NewServeMux()}
	m.ServeMux = &rawRegistrar{m: m}
	return m
}

func (m *recordingMux) Handle(pattern string, h http.Handler) {
	m.recordedRouter.Handle(pattern, h)
	m.record(&m.routes, pattern)
}

func (m *recordingMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	m.recordedRouter.HandleFunc(pattern, h)
	m.record(&m.routes, pattern)
}

// ServeHTTP routes the request through the one router both tables mount on.
func (m *recordingMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.recordedRouter.ServeHTTP(w, r)
}

// Handler reports the handler and the registered pattern a request routes
// to (http.ServeMux.Handler), for the readers that label a request by its
// route.
func (m *recordingMux) Handler(r *http.Request) (http.Handler, string) {
	return m.recordedRouter.Handler(r)
}

func (r *rawRegistrar) Handle(pattern string, h http.Handler) {
	r.m.recordedRouter.Handle(pattern, h)
	r.m.record(&r.m.raw, pattern)
}

func (r *rawRegistrar) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	r.m.recordedRouter.HandleFunc(pattern, h)
	r.m.record(&r.m.raw, pattern)
}

// record splits a "METHOD /path" pattern (method optional) and stores it in
// table. It runs after the router accepted the pattern, so a table holds
// only what is mounted.
func (m *recordingMux) record(table *[]RouteInfo, pattern string) {
	method, path := splitRoutePattern(pattern)
	m.mu.Lock()
	defer m.mu.Unlock()
	*table = append(*table, RouteInfo{Method: method, Pattern: path})
}

// Routes returns a stable, sorted copy of the PUBLISHED routes.
func (m *recordingMux) Routes() []RouteInfo {
	m.mu.Lock()
	out := append([]RouteInfo(nil), m.routes...)
	m.mu.Unlock()
	sortRouteInfos(out)
	return out
}

// RawRoutes returns a stable, sorted copy of the RAW sub-tree routes.
func (m *recordingMux) RawRoutes() []RouteInfo {
	m.mu.Lock()
	out := append([]RouteInfo(nil), m.raw...)
	m.mu.Unlock()
	sortRouteInfos(out)
	return out
}

// MountedRoutes returns every route the router serves: the published and
// the raw tables together, sorted.
func (m *recordingMux) MountedRoutes() []RouteInfo {
	m.mu.Lock()
	out := append(append([]RouteInfo(nil), m.routes...), m.raw...)
	m.mu.Unlock()
	sortRouteInfos(out)
	return out
}

func sortRouteInfos(out []RouteInfo) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pattern != out[j].Pattern {
			return out[i].Pattern < out[j].Pattern
		}
		return out[i].Method < out[j].Method
	})
}

// splitRoutePattern parses a Go 1.22 ServeMux pattern into (method, path).
// "GET /api/foo" → ("GET", "/api/foo"); "/api/foo" → ("", "/api/foo"). A
// host component (rare here) is left attached to the path verbatim.
func splitRoutePattern(pattern string) (method, path string) {
	p := strings.TrimSpace(pattern)
	if i := strings.IndexByte(p, ' '); i >= 0 {
		method = strings.ToUpper(strings.TrimSpace(p[:i]))
		path = strings.TrimSpace(p[i+1:])
		return method, path
	}
	return "", p
}
