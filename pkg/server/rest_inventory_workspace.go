package server

import (
	"fmt"
	"strings"
)

// workspaceHostRoute is one /api route WorkspaceHost (workspace.go) answers
// through its own path switch rather than a recording mux. `iterion studio`
// in workspace mode serves WorkspaceHost.Handler() as its public handler, in
// front of one complete project server per registered project.
type workspaceHostRoute struct {
	Method  string // "" = any method
	Pattern string // the path a client calls, in ServeMux pattern spelling
	// Sources are the path literals the WorkspaceHost sources match the
	// request against to reach this route: an exact path, or the prefix of
	// a forward.
	Sources []string
	Answer  string
}

// workspaceHostAPIRoutes is the inventory of WorkspaceHost's /api surface.
// No mux records it, so the mux walk cannot hold it: the AST scan of
// TestTheWorkspaceHostRoutesAreInventoried holds this list, both ways, to
// the path literals of every non-test source declaring a WorkspaceHost
// method, and the Method of the entries sharing a literal to the methods
// the case clause or if condition matching it names, so a path or a method
// added to the switch is unlisted until it is written here. A path the code
// computes (a prefix stripped, then compared) is out of the scan's reach.
var workspaceHostAPIRoutes = []workspaceHostRoute{
	{Method: "GET", Pattern: "/api/projects", Sources: []string{"/api/projects"}, Answer: "the host: the registered projects"},
	{Method: "POST", Pattern: "/api/projects", Sources: []string{"/api/projects"}, Answer: "the host: register a project (a cross-origin `Origin` is refused)"},
	{Method: "GET", Pattern: "/api/projects/current", Sources: []string{"/api/projects/current"}, Answer: "the host: the current project"},
	{Method: "POST", Pattern: "/api/projects/switch", Sources: []string{"/api/projects/switch"}, Answer: "the host: switch the current project (a cross-origin `Origin` is refused)"},
	{Method: "DELETE", Pattern: "/api/projects/{id}", Sources: []string{"/api/projects/"}, Answer: "the host: unregister a project (a cross-origin `Origin` is refused)"},
	{Method: "GET", Pattern: "/api/workspace/runtimes", Sources: []string{"/api/workspace/runtimes"}, Answer: "the host: each project runtime's state"},
	{Pattern: "/api/{path...}", Sources: []string{"/api/"}, Answer: "forwarded to the current project's server, whose mux the walk holds"},
	{Pattern: "/x/{id}/api/project/identity", Sources: []string{"api/project/identity"}, Answer: "the host: project `{id}`'s runtime identity"},
	{Method: "POST", Pattern: "/x/{id}/api/workspace/handoffs", Sources: []string{"api/workspace/handoffs"}, Answer: "the host: open a run handoff from project `{id}` (a cross-origin `Origin` is refused)"},
	{Method: "POST", Pattern: "/x/{id}/api/workspace/handoffs/redeem", Sources: []string{"api/workspace/handoffs/redeem"}, Answer: "the host: redeem a handoff ticket into project `{id}` (a cross-origin `Origin` is refused)"},
	{Method: "POST", Pattern: "/x/{id}/api/workspace/handoffs/bind", Sources: []string{"api/workspace/handoffs/bind"}, Answer: "the host: bind a handoff to a destination run of project `{id}` (a cross-origin `Origin` is refused)"},
	{Method: "POST", Pattern: "/x/{id}/api/workspace/handoffs/complete", Sources: []string{"api/workspace/handoffs/complete"}, Answer: "the host: complete a handoff with its destination run's result (a cross-origin `Origin` is refused)"},
	{Pattern: "/x/{id}/api/projects/{path...}", Sources: []string{"api/projects", "api/projects/"}, Answer: "re-dispatched, the bare `/x/{id}/api/projects` included, to the host's own unscoped `/api/projects` routes"},
	{Pattern: "/x/{id}/api/{path...}", Sources: []string{"api", "api/"}, Answer: "forwarded, the bare `/x/{id}/api` included and the prefix stripped, to project `{id}`'s server, whose mux the walk holds"},
}

// renderWorkspaceHostSection renders the annex's section for
// workspaceHostAPIRoutes. Its table has its own columns, so the readers of
// the recording-mux rows never take a workspace-host row for one of theirs.
func renderWorkspaceHostSection(b *strings.Builder) {
	b.WriteString("\n## Workspace host (`iterion studio` workspace mode)\n\n")
	b.WriteString("WorkspaceHost ([workspace.go](../pkg/server/workspace.go)) is the public\n" +
		"handler of `iterion studio` in workspace mode, in front of one complete\n" +
		"project server per registered project. It answers the routes below\n" +
		"through its own path switch, not a recording mux: no table above holds\n" +
		"them and the mux walk does not reach them. The AST scan of\n" +
		"pkg/server/openapi_mux_walk_test.go holds this list, both ways, to the\n" +
		"path literals of every source declaring a WorkspaceHost method, and each\n" +
		"matched literal to the methods its case clause or if condition names; a\n" +
		"path the code computes is out of its reach. The routes the host answers\n" +
		"itself carry no operator gate; a forwarded route meets its project\n" +
		"server's. The table has no Spec column: the `/api/projects` rows share\n" +
		"their paths with the published project routes above and a forward\n" +
		"reaches what its server publishes, while the host's other routes are in\n" +
		"no spec.\n\n")
	b.WriteString("| Method | Path | Answered by |\n|---|---|---|\n")
	for _, r := range workspaceHostAPIRoutes {
		fmt.Fprintf(b, "| `%s` | `%s` | %s |\n", displayMethod(r.Method), r.Pattern, r.Answer)
	}
}
