//go:build desktop

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// httpBaseToWs converts an http(s):// base URL into its ws(s):// equivalent,
// stripped to scheme://host (no path, no trailing slash) — the base a pane's
// WS dialer appends /api/ws... to.
func httpBaseToWs(httpBase string) (string, error) {
	u, err := url.Parse(httpBase)
	if err != nil {
		return "", fmt.Errorf("invalid backend URL %q: %w", httpBase, err)
	}
	switch u.Scheme {
	case "http", "":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("unsupported backend scheme %q", u.Scheme)
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host, "/"), nil
}

// connections.go implements the multi-backend connection REGISTRY that powers
// the desktop workspace (local + cloud panes shown simultaneously). Each open
// connection is a live backend the demux asset proxy routes a pane's
// /x/<connID>/* traffic to. This is the layer that lifts the historical
// single-active-connection constraint: opening a cloud connection no longer
// tears down the local one — both stay live, each in its own workspace pane.
//
// A pane is an iframe at /x/<connID>/ served the same studio SPA bundle,
// scoped by an injected window.__ITERION_SCOPE__. The iframe never touches the
// Wails IPC (window.go) — its result callbacks would be evaluated into the
// main frame, not the iframe — so everything a pane needs (API, WS base, WS
// ticket) is reached over HTTP through the demux proxy. The native bindings
// stay owned by the main frame (the workspace shell).

// activeConn is one open backend in the workspace registry. A local entry
// points at a per-project daemon/embedded server (jar == nil, DisableAuth);
// a cloud entry points at a remote instance and carries the token jar the
// demux proxy injects a Bearer from, plus the cancel for its own background
// refresh loop (each cloud connection refreshes independently).
type activeConn struct {
	id        string
	kind      string // "local" | "cloud"
	serverURL string // trailing-slash base: http://127.0.0.1:<port>/ or https://<cloud>/
	jar       *cloudTokenJar
	cancel    context.CancelFunc // cloud refresh loop; nil for local
}

// lookupConn returns the open connection with the given id, or nil.
func (a *App) lookupConn(id string) *activeConn {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.conns == nil {
		return nil
	}
	return a.conns[id]
}

// registerConnLocked inserts (replacing any prior entry, tearing down its
// refresh loop) a connection into the registry. Caller holds a.mu.
func (a *App) registerConnLocked(c *activeConn) {
	if a.conns == nil {
		a.conns = make(map[string]*activeConn)
	}
	if prev, ok := a.conns[c.id]; ok && prev.cancel != nil {
		prev.cancel()
	}
	a.conns[c.id] = c
}

// dropConnsOnServerLocked removes every connection registered on serverURL
// (a server that stopped), stopping its refresh loop. Caller holds a.mu.
func (a *App) dropConnsOnServerLocked(serverURL string) {
	if serverURL == "" {
		return
	}
	for id, c := range a.conns {
		if c.serverURL != serverURL {
			continue
		}
		if c.cancel != nil {
			c.cancel()
		}
		delete(a.conns, id)
	}
}

// OpenConnection activates the connection with the given id (a local project
// or a cloud connection from the MRU) into the workspace registry and returns
// its Project. Idempotent: re-opening an already-open connection refreshes it.
// The workspace shell calls this before mounting the pane iframe at
// /x/<connID>/; the pane then reaches the backend over the demux proxy.
//
// Opening does NOT change the "current" connection or reload the window — the
// workspace holds several panes at once; there is no single active backend.
func (a *App) OpenConnection(id string) (*Project, error) {
	a.mu.RLock()
	p := a.config.ProjectByID(id)
	a.mu.RUnlock()
	if p == nil {
		return nil, fmt.Errorf("connection not found: %s", id)
	}
	if p.IsCloud() {
		if err := a.openCloudConn(a.ctx, p); err != nil {
			return nil, err
		}
	} else {
		if err := a.openLocalConn(p); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// openLocalConn attaches (or spawns) the per-project daemon for a local
// project and registers it. Reuses the existing daemon lifecycle so a project
// already open in another pane shares the one daemon.
func (a *App) openLocalConn(p *Project) error {
	// Daemons opted out (ITERION_DESKTOP_ATTACH_DAEMON=0): the one embedded
	// server is the only local backend, so no path here starts a daemon.
	if !attachDaemonEnabled() {
		return a.openOnEmbeddedServer(p)
	}
	// Already open — reuse the live entry (e.g. the startup-registered current
	// connection, which may point at the in-process embedded server rather than
	// a daemon). Re-deriving here would spawn a redundant daemon and shadow it.
	if existing := a.lookupConn(p.ID); existing != nil && existing.serverURL != "" {
		return nil
	}
	dir := p.Dir
	if dir == "" {
		dir = defaultFallbackProjectDir()
	}
	url, ok := findDaemonForProject(dir)
	if !ok {
		spawned, err := spawnDaemonForProject(dir)
		if err != nil {
			return fmt.Errorf("spawn daemon for %s: %w", dir, err)
		}
		url = spawned
	}
	a.mu.Lock()
	a.registerConnLocked(&activeConn{id: p.ID, kind: ProjectKindLocal, serverURL: url})
	a.mu.Unlock()
	return nil
}

// openOnEmbeddedServer opens a local project with daemons off: the project
// the embedded server serves now opens on it, registered afresh on the
// server's current URL; any other project would need a daemon of its own and
// is refused with the ways out. What the server serves is read from it, not
// remembered: a pane's project switcher (POST /api/projects/switch) swaps its
// work dir in place, on the same URL, without the App hearing of it.
func (a *App) openOnEmbeddedServer(p *Project) error {
	a.mu.RLock()
	serverURL := a.embeddedURL
	a.mu.RUnlock()
	if serverURL == "" {
		return fmt.Errorf("ITERION_DESKTOP_ATTACH_DAEMON is off and the embedded server is not running, so %q cannot open: restart Studio", p.Name)
	}
	served, err := embeddedServedDir(serverURL)
	if err != nil {
		return fmt.Errorf("open %q on the embedded server: %w", p.Name, err)
	}
	dir := p.Dir
	if dir == "" {
		dir = defaultFallbackProjectDir()
	}
	if !sameDir(served, dir) {
		return fmt.Errorf("ITERION_DESKTOP_ATTACH_DAEMON is off, so one embedded server serves one project at a time, and it serves %s, not %q: switch it to %q with the project switcher (Ctrl+P) of the pane it serves, or unset ITERION_DESKTOP_ATTACH_DAEMON and restart Studio to give each project its own daemon", served, p.Name, p.Name)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.embeddedURL != serverURL {
		return fmt.Errorf("the embedded server restarted while %q was opening: open it again", p.Name)
	}
	a.registerConnLocked(&activeConn{id: p.ID, kind: ProjectKindLocal, serverURL: serverURL})
	return nil
}

// embeddedInfoTimeout bounds the read of what the in-process server serves,
// so a wedged server fails the open instead of hanging it.
const embeddedInfoTimeout = 5 * time.Second

// embeddedServedDir returns the work dir the studio server at serverURL
// serves now, from its GET /api/server/info (the work_dir field a local
// server always reports).
func embeddedServedDir(serverURL string) (string, error) {
	client := &http.Client{Timeout: embeddedInfoTimeout}
	endpoint := strings.TrimRight(serverURL, "/") + "/api/server/info"
	resp, err := client.Get(endpoint)
	if err != nil {
		return "", fmt.Errorf("read what it serves: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("read what it serves: GET %s returned %s", endpoint, resp.Status)
	}
	var info struct {
		WorkDir string `json:"work_dir"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		return "", fmt.Errorf("read what it serves: decode GET %s: %w", endpoint, err)
	}
	if info.WorkDir == "" {
		return "", fmt.Errorf("read what it serves: GET %s reports no work_dir", endpoint)
	}
	return info.WorkDir, nil
}

// sameDir reports whether two paths name the same directory: equal once
// cleaned, or the same file on disk (a symlink, or a case-insensitive
// filesystem spelling it differently). A path that cannot be stat'ed is
// not the same as another.
func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

// openCloudConn opens a cloud connection into the workspace registry: it
// resolves the connection's ONE jar (the current connection's active jar
// when that is this connection — a pane reuses it instead of building a
// second jar over the same keychain entry), hydrates a jar it just built,
// mints a fresh access token through it, and registers it with the loop
// that renews it. A failed rehydrate leaves the entry unauthenticated: the
// demux proxy has no Bearer, the cloud 401s, and the pane's SPA shows its
// login view.
func (a *App) openCloudConn(ctx context.Context, p *Project) error {
	// Reuse an already-open jar so re-opening doesn't spawn a second refresh
	// loop or drop a live token.
	if existing := a.lookupConn(p.ID); existing != nil && existing.jar != nil {
		return nil
	}
	// ONE jar per connection: resolveConnectionJar hands back the live jar
	// when the connection has one (a cloud connection already current —
	// activated at startup or by a switch — holds its jar outside this
	// registry), so opening its pane neither builds a second jar over the
	// entry nor spawns a second presenter over the session.
	prev := a.cloudJarFor(p.ID)
	jar := resolveConnectionJar(prev, p.ID, p.CloudURL, a.keychain)
	if prev == nil {
		hydrated, err := jar.hydrate()
		if err != nil {
			log.Printf("desktop: cloud hydrate for %s failed: %v (the session is kept: its refreshes read the keychain again)", p.ID, err)
		}
		if hydrated {
			logCloudRehydrate(p.ID, jar.refreshNow(ctx))
		}
	}
	a.mu.Lock()
	c := &activeConn{id: p.ID, kind: ProjectKindCloud, serverURL: cloudServerURL(p.CloudURL), jar: jar}
	if a.ctx != nil && jar != a.cloudJar {
		// A jar of its own gets a loop of its own; the active jar is renewed
		// by the active loop and the entry borrows it (as the startup
		// registration does).
		rctx, cancel := context.WithCancel(a.ctx)
		c.cancel = cancel
		go a.runCloudRefreshLoop(rctx, jar)
	}
	a.registerConnLocked(c)
	a.mu.Unlock()
	return nil
}

// CloseConnection removes a connection from the workspace registry (the pane
// is closing). Local daemons are LEFT RUNNING by design so their in-flight
// runs survive — other panes or a later re-open re-attach to them (matching
// the pre-workspace SwitchProject policy). A cloud connection's background
// refresh loop is stopped, but the persisted refresh token is kept (closing a
// pane is not a logout). The machine's PANE CLOSED transition runs first
// (cloudTokenJar.closeForPane): a connection that owes the cloud a sign-out
// presentation either leaves it on its keychain entry — what a reopen
// presents before it adopts — or, when the keychain cannot carry it, presents
// it; a close that would DROP it (the keychain refuses both) is refused and
// the pane stays open with its jar.
func (a *App) CloseConnection(id string) error {
	a.mu.RLock()
	c := a.conns[id]
	a.mu.RUnlock()
	if c == nil {
		return nil
	}
	if c.jar != nil {
		// The presentation is a network call: it must not hold the app lock,
		// and a close it refuses leaves the entry — jar and loop — in place.
		if err := c.jar.closeForPane(a.ctx); err != nil {
			return err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// The entry the close was decided for is the entry that goes: a sign-in
	// that replaced it while the presentation ran keeps its own close.
	if cur, ok := a.conns[id]; ok && cur == c {
		if cur.cancel != nil {
			cur.cancel()
		}
		delete(a.conns, id)
	}
	return nil
}

// GetOpenConnections returns the ids of the connections currently open in the
// workspace, so the shell can restore its panes after a reload. The order is
// stable: the current connection first when it is open (the shell activates
// the first id, so a reload after a switch shows the switched-to pane), then
// the others by id.
func (a *App) GetOpenConnections() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]string, 0, len(a.conns))
	for id := range a.conns {
		out = append(out, id)
	}
	slices.Sort(out)
	if a.config != nil {
		if cur := a.config.CurrentProject(); cur != nil {
			if i := slices.Index(out, cur.ID); i > 0 {
				out = slices.Insert(slices.Delete(out, i, i+1), 0, cur.ID)
			}
		}
	}
	return out
}

// connWsInfo is the JSON a pane fetches from /x/<connID>/_ws/info to learn how
// to open a WebSocket to its backend directly (WS can't traverse the Wails
// asset origin, which 501s upgrades). ws_base is the absolute ws://|wss:// base
// (no trailing slash); needs_ticket is true for cloud (the pane then POSTs
// /x/<connID>/_ws/ticket per dial).
type connWsInfo struct {
	WsBase      string `json:"ws_base"`
	NeedsTicket bool   `json:"needs_ticket"`
}

// wsInfoForConn derives the WS dial info for an open connection.
func wsInfoForConn(c *activeConn) (connWsInfo, error) {
	base, err := httpBaseToWs(c.serverURL)
	if err != nil {
		return connWsInfo{}, err
	}
	return connWsInfo{WsBase: base, NeedsTicket: c.kind == ProjectKindCloud}, nil
}

// mintWsTicketForConn mints a single-use WS ticket for a cloud connection so
// the pane can authenticate wss://<cloud>/api/ws?ticket=. Returns "" for a
// local connection (its daemon runs DisableAuth) or when no live token exists.
func (a *App) mintWsTicketForConn(ctx context.Context, c *activeConn) (string, error) {
	if c.jar == nil {
		return "", nil
	}
	tok := c.jar.AccessToken()
	if tok == "" {
		return "", nil
	}
	return cloudMintWSTicket(ctx, newCloudHTTPClient(), c.jar.baseURL, tok)
}

// emitProjectsChanged notifies the workspace shell that the connection list or
// registry changed so it can re-read ListConnections / GetOpenConnections.
func (a *App) emitProjectsChanged() {
	if a.ctx != nil {
		wruntime.EventsEmit(a.ctx, eventProjectsChanged)
	}
}
