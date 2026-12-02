//go:build desktop

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"

	cli "github.com/SocialGouv/iterion/pkg/cli"
	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// AppInfo is the public shape of GetAppInfo().
type AppInfo struct {
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	License       string `json:"license"`
	Homepage      string `json:"homepage"`
	IssueTracker  string `json:"issue_tracker"`
	Documentation string `json:"documentation"`
}

// GetServerURL returns the absolute http://127.0.0.1:<port>/ address the
// embedded studio server is bound to, or "" if the server failed to start.
// The studio uses this binding for absolute URLs that cannot be
// proxied through Wails' AssetServer — most notably WebSocket dialer URLs
// for /api/ws and /api/ws/runs/* (Wails AssetServer rejects WS upgrades
// with 501). HTTP API calls flow through the AssetServer reverse-proxy
// (cmd/iterion-desktop/asset_proxy.go) and don't need this binding.
func (a *App) GetServerURL() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.serverURL
}

// GetDaemonURLForStore returns the live daemon URL serving the given
// iterion store path. The Home banner's cross-store active-runs widget
// uses this to deep-link into a run that may be served by a different
// daemon than the one the SPA is currently attached to.
//
// Lookup chain:
//  1. Per-project store (~/.iterion/projects/<key>) → look up
//     ~/.iterion/daemons/<key>.json, return URL if live.
//  2. Per-project store with no live daemon → spawn one via the same
//     code path as the project switcher.
//  3. Global store (~/.iterion) OR an unrecognised path → fall back to
//     the current daemon (a.serverURL). The current daemon serves the
//     global slot, so the same URL is still correct.
//
// Returns "" when no fallback is available (e.g. spawn timed out + no
// current daemon URL). The SPA treats "" as "stay where you are and
// just navigate with relative links" so the worst case is the old
// same-daemon behaviour, not a hard error.
func (a *App) GetDaemonURLForStore(storePath string) (string, error) {
	// Daemons opted out (ITERION_DESKTOP_ATTACH_DAEMON=0): neither attach to
	// one nor spawn one; the embedded server is the only one to point at.
	// Its own URL, not serverURL (a cloud connection may hold that); "" when
	// it is stopped, which the SPA reads as "use relative links".
	if !attachDaemonEnabled() {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return a.embeddedURL, nil
	}
	if url, ok := findDaemonForStorePath(storePath); ok {
		return url, nil
	}
	// Try to spawn a daemon for the project if the store is per-project
	// but no live daemon exists yet. Skipped for the global slot — we'd
	// have no project dir to seed the spawn.
	if key, ok := projectKeyForStorePath(storePath); ok {
		if projectDir := projectDirFromKey(key); projectDir != "" {
			if url, err := spawnDaemonForProject(projectDir); err == nil {
				return url, nil
			}
		}
	}
	// Fallback: current daemon. Returns "" when the embedded server
	// hasn't bound yet, which the SPA reads as "use relative links".
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.serverURL, nil
}

// GetSessionToken returns the JWT the SPA should attach as `?t=<jwt>` on
// cross-origin WS dials. The desktop binary runs the embedded server with
// DisableAuth=true (see asset_proxy.go) so the middleware short-circuits
// auth checks and the token isn't actually consumed — but the SPA's
// desktopBridge.getDesktopWsBase() calls Promise.all([GetServerURL,
// GetSessionToken]) and rejects the whole pair if EITHER binding is
// missing, which used to leave the run console stuck on "reconnecting"
// because Wails rejected the call to a method that didn't exist on the
// Go side. Returning "" satisfies the Promise contract and the SPA's
// `if (token) u.searchParams.set("t", token)` check skips the param
// for empty strings, so no spurious query is appended either.
//
// For a CLOUD connection it returns the live access JWT held by the token
// jar, so the SPA's WS dialer can authenticate `wss://<cloud>/api/ws?t=<jwt>`
// (the cross-origin channel — HttpOnly cookies don't attach from the wails
// origin). For a LOCAL connection the embedded server runs DisableAuth=true
// so no token is needed and this stays "".
func (a *App) GetSessionToken() string {
	if jar := a.activeCloudJar(); jar != nil {
		return jar.AccessToken()
	}
	return ""
}

// SaveTextFile pops the OS-native save dialog seeded with
// suggestedFilename and writes content to the chosen path. Returns
// the absolute path of the saved file, or "" if the user cancelled.
//
// The SPA's "download log" affordance routes through this binding in
// desktop mode because Wails' embedded WebKit doesn't trigger a real
// download from `<a download>` clicks (it just renders text/plain
// inline in a popup that the runtime then closes). Going through a
// Wails dialog gives the user a native save UX and writes via Go.
func (a *App) SaveTextFile(suggestedFilename string, content string) (string, error) {
	path, err := wruntime.SaveFileDialog(a.ctx, wruntime.SaveDialogOptions{
		Title:                "Save file",
		DefaultFilename:      suggestedFilename,
		CanCreateDirectories: true,
	})
	if err != nil {
		return "", fmt.Errorf("save dialog: %w", err)
	}
	if path == "" {
		// User cancelled.
		return "", nil
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// SaveBinaryFile is the binary counterpart of SaveTextFile. The SPA
// can't ship raw bytes through the JSON-bridge boundary, so callers
// base64-encode the payload first; this binding decodes it before
// writing. Used by the Artifacts panel's Download flow in desktop
// mode (where <a download> blob URLs are silently swallowed by the
// embedded WebKit).
func (a *App) SaveBinaryFile(suggestedFilename string, base64Data string) (string, error) {
	data, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return "", fmt.Errorf("decode base64: %w", err)
	}
	path, err := wruntime.SaveFileDialog(a.ctx, wruntime.SaveDialogOptions{
		Title:                "Save file",
		DefaultFilename:      suggestedFilename,
		CanCreateDirectories: true,
	})
	if err != nil {
		return "", fmt.Errorf("save dialog: %w", err)
	}
	if path == "" {
		// User cancelled.
		return "", nil
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// GetAppInfo returns version + commit + platform metadata for the About tab.
func (a *App) GetAppInfo() AppInfo {
	return AppInfo{
		Version:       cli.RawVersion(),
		Commit:        cli.RawCommit(),
		OS:            goruntime.GOOS,
		Arch:          goruntime.GOARCH,
		License:       "MIT",
		Homepage:      "https://github.com/SocialGouv/iterion",
		IssueTracker:  "https://github.com/SocialGouv/iterion/issues",
		Documentation: "https://socialgouv.github.io/iterion/",
	}
}

// Quit asks Wails to terminate the app cleanly. Triggers OnBeforeClose
// then OnShutdown.
func (a *App) Quit() {
	wruntime.Quit(a.ctx)
}

// SetWindowTitle updates the native window title. The SPA calls this
// from useDocumentTitle so the title bar stays in sync with the open
// file / run / project. On Linux WebKit2GTK `document.title` does NOT
// automatically propagate to the window manager — only the explicit
// runtime call does. macOS / Windows behave the same way under Wails.
func (a *App) SetWindowTitle(title string) {
	if title == "" {
		title = "Iterion"
	}
	wruntime.WindowSetTitle(a.ctx, title)
}

// OpenExternal opens the given URL in the user's default browser.
//
// Restricted to http(s) URLs: a Wails binding is callable from any
// JavaScript context inside the WebView, so without a scheme check
// a future XSS or a malicious workflow output that finds its way
// onto an attribute could trigger arbitrary URI handlers — file://,
// javascript://, ms-msdt: on Windows, custom app schemes, etc.
func (a *App) OpenExternal(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		// allowed
	default:
		return fmt.Errorf("unsupported url scheme %q (only http/https allowed)", u.Scheme)
	}
	wruntime.BrowserOpenURL(a.ctx, u.String())
	return nil
}

// RevealInFinder reveals the given path in the OS file manager (Finder /
// Explorer / xdg-open). The path must resolve under the current project
// directory or its store directory; otherwise the request is rejected
// (defence-in-depth against a hostile WebView script — XSS, leaked
// artifact path handler, etc. — that could otherwise enumerate or
// surface arbitrary host paths to the OS shell, with knock-on effects
// like thumbnail handlers, virus scanners, and explorer/select pinning
// a sensitive file path in the UI).
func (a *App) RevealInFinder(path string) error {
	if path == "" {
		return fmt.Errorf("empty path")
	}
	if err := a.checkRevealPath(path); err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch goruntime.GOOS {
	case "darwin":
		cmd = exec.Command("open", "-R", path)
	case "windows":
		// `explorer /select,<path>` must be a SINGLE argument — Windows
		// shell32 doesn't join positional args around `/select,`, so
		// passing them separately opens the folder without selecting.
		cmd = exec.Command("explorer", "/select,"+path)
	default:
		cmd = exec.Command("xdg-open", filepath.Dir(path))
	}
	return cmd.Start()
}

// checkRevealPath enforces that `path` resolves (after Abs + EvalSymlinks
// on the longest existing prefix) under the current project's Dir or its
// StoreDir. Returns nil on success; an error otherwise. Designed to fail
// closed: if the project config is unavailable, the call is rejected.
func (a *App) checkRevealPath(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve path: %w", err)
	}
	abs = filepath.Clean(abs)
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.config == nil {
		return fmt.Errorf("reveal: project config unavailable")
	}
	p := a.config.CurrentProject()
	if p == nil {
		return fmt.Errorf("reveal: no current project")
	}
	roots := []string{p.Dir}
	if p.StoreDir != "" {
		roots = append(roots, p.StoreDir)
	}
	for _, root := range roots {
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if r, err := filepath.EvalSymlinks(rootAbs); err == nil {
			rootAbs = r
		}
		rel, err := filepath.Rel(rootAbs, abs)
		if err != nil {
			continue
		}
		if rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)) {
			return nil
		}
	}
	return fmt.Errorf("reveal: path %q is outside the current project / store", abs)
}

// ── Project bindings ─────────────────────────────────────────────────────

// ListProjects returns the recent projects, MRU-ordered.
func (a *App) ListProjects() []Project {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.config == nil {
		return nil
	}
	out := make([]Project, len(a.config.RecentProjects))
	copy(out, a.config.RecentProjects)
	return out
}

// ListConnections is the semantic name for the unified MRU list — it holds
// both local projects (Kind "local") and remote cloud connections (Kind
// "cloud"). It is an alias of ListProjects: the switcher reads this so the
// intent is explicit, while ListProjects stays for backwards compatibility.
func (a *App) ListConnections() []Project {
	return a.ListProjects()
}

// GetCurrentProject returns the active project, or nil.
func (a *App) GetCurrentProject() *Project {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.config == nil {
		return nil
	}
	return a.config.CurrentProject()
}

// addProject registers the given directory as the current project and
// persists config. The caller must validate dir before calling this helper.
func (a *App) addProject(abs string) (*Project, error) {
	a.mu.Lock()
	p := a.config.AddProject(abs)
	if err := a.config.Save(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	return &p, nil
}

// addAndSwitchProject registers the given directory as a project and switches
// the embedded studio server to it before returning. Keeping the
// config/current project and backend workdir in lockstep is required for both
// first-run onboarding and the normal project switcher; otherwise the SPA can
// show the new currentProject while /api/* still writes to the previous
// workdir.
func (a *App) addAndSwitchProject(dir string) (*Project, error) {
	abs, err := validateProjectDir(dir)
	if err != nil {
		return nil, err
	}
	p, err := a.addProject(abs)
	if err != nil {
		return nil, err
	}
	if _, err := a.restartServerForCurrentProject(a.ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// AddProject registers the given directory as a project, switches the backend
// to it, and emits project:switched so the already-mounted studio reloads
// onto the new project's server state. Use AddProjectSilently during first-run
// onboarding, where the Welcome flow must continue through API keys / CLI
// checks before the final deliberate reload.
func (a *App) AddProject(dir string) (*Project, error) {
	p, err := a.addAndSwitchProject(dir)
	if err != nil {
		return nil, err
	}
	wruntime.EventsEmit(a.ctx, eventProjectsChanged)
	wruntime.EventsEmit(a.ctx, eventProjectSwitched, p)
	return p, nil
}

// AddProjectSilently registers the given directory as the current project,
// persisting it without restarting the embedded studio server. Scoped to
// first-run onboarding: the Welcome flow needs to keep its React state
// (current step, picked dir, configured API keys) until FirstRunDone is
// persisted at the end of the wizard. A WindowReloadApp triggered mid-flow
// resets the Welcome state to step 1 and the user perceives "nothing
// happened" after picking/scaffolding a folder. The actual server restart
// + reload is deferred to MarkFirstRunDone.
func (a *App) AddProjectSilently(dir string) (*Project, error) {
	abs, err := validateProjectDir(dir)
	if err != nil {
		return nil, err
	}
	return a.addProject(abs)
}

func validateProjectDir(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("empty directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("path not found: %w", err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("not a directory: %s", abs)
	}
	return abs, nil
}

// RemoveProject drops the project from recents. Filesystem unaffected.
//
// If the removed project was the current one, the studio server must
// be restarted to point at the new CurrentProjectID (the MRU head, as
// chosen by config.RemoveProject). Without this restart the WebView's
// serverURL keeps pointing at the now-orphan daemon of the deleted
// project, and follow-up API calls show "errors un peu partout dans
// l'interface" — observed in production when a project switch from
// modjo to git-ai-trace was followed by deleting git-ai-trace: the
// silent CurrentProjectID flip left modjo's WebView talking to the
// dead git-ai-trace daemon URL.
func (a *App) RemoveProject(id string) error {
	// Snapshot the project's Dir before mutation so we can stop its
	// daemon and clear its discovery file after the config write.
	removed := a.config.ProjectByID(id)
	a.mu.Lock()
	prevCurrent := a.config.CurrentProjectID
	if !a.config.RemoveProject(id) {
		a.mu.Unlock()
		return fmt.Errorf("project not found: %s", id)
	}
	newCurrent := a.config.CurrentProjectID
	if err := a.config.Save(); err != nil {
		a.mu.Unlock()
		return err
	}
	a.mu.Unlock()

	// Always fire projects:changed so every mounted useDesktop instance
	// re-reads ListProjects/GetCurrentProject. Without this, a
	// non-current-project delete only refreshes the component that
	// called removeProject — the rest of the SPA keeps showing the
	// deleted project in their lists until the next manual refresh.
	wruntime.EventsEmit(a.ctx, eventProjectsChanged)

	// Restart the studio server only when the delete actually changed
	// the current project (i.e. operator deleted the one they were
	// looking at). Deleting any other project leaves the GUI's
	// serverURL untouched and is a pure config write.
	if prevCurrent == id && newCurrent != "" {
		current, err := a.restartServerForCurrentProject(a.ctx)
		if err != nil {
			return err
		}
		wruntime.EventsEmit(a.ctx, eventProjectSwitched, current)
	}

	// Cascade: stop the orphaned daemon (if any) for the removed project.
	// Always runs — even when the removed project was current. In daemon-
	// attached mode, restartServerForCurrentProject above only attaches
	// the GUI to the NEW project's daemon; it does not stop the old one
	// (other projects' daemons survive a SwitchProject by design so their
	// in-flight runs keep going). On RemoveProject the operator's intent
	// is for the project to be GONE, so its daemon must be cleaned up
	// regardless of whether it was the one the GUI was pointing at.
	if removed != nil {
		a.stopDaemonForRemovedProject(removed.Dir)
	}
	return nil
}

// stopDaemonForRemovedProject asks the per-project daemon (if any) to
// stop (stopRegisteredDaemon) and removes its discovery file. Best-effort
// — the daemon also removes the file on graceful shutdown, but doing it here
// makes the post-condition explicit and survives a daemon that fails
// to clean up on its way down. An entry that names another project (two
// directories can share a registry key) is left alone, and so is the
// entry of a live daemon the stop did not reach: it still holds the
// project, and the quit dialog lists daemons from their entries.
func (a *App) stopDaemonForRemovedProject(projectDir string) {
	if projectDir == "" {
		return
	}
	target := daemonInfoPath(projectDir)
	if target == "" {
		return
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return
	}
	var info daemonInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		_ = os.Remove(target)
		return
	}
	if info.ProjectDir != "" && !sameProjectDir(info.ProjectDir, projectDir) {
		log.Printf("desktop: registry entry %s names project %s, not the removed %s: left alone", target, info.ProjectDir, projectDir)
		return
	}
	if err := stopRegisteredDaemon(info); err != nil {
		log.Printf("desktop: stop daemon pid=%d of removed project %s: %v", info.PID, projectDir, err)
		if !errors.Is(err, errStaleRegistryEntry) {
			return
		}
	}
	_ = os.Remove(target)
}

// SwitchProject restarts the studio server pointing at the given project.
// The frontend reloads the window via the "project:switched" event.
func (a *App) SwitchProject(id string) error {
	a.mu.Lock()
	if !a.config.SetCurrentProject(id) {
		a.mu.Unlock()
		return fmt.Errorf("project not found: %s", id)
	}
	if err := a.config.Save(); err != nil {
		a.mu.Unlock()
		return err
	}
	a.mu.Unlock()

	// Stop & restart server. We do this OUTSIDE the lock since Stop is
	// blocking and Start re-acquires it briefly.
	current, err := a.restartServerForCurrentProject(a.ctx)
	if err != nil {
		return err
	}
	wruntime.EventsEmit(a.ctx, eventProjectsChanged)
	wruntime.EventsEmit(a.ctx, eventProjectSwitched, current)
	return nil
}

// PickProjectDirectory opens a native folder picker. Returns "" if the user
// cancelled.
func (a *App) PickProjectDirectory() (string, error) {
	dir, err := wruntime.OpenDirectoryDialog(a.ctx, wruntime.OpenDialogOptions{
		Title: "Choose a project folder",
	})
	if err != nil {
		return "", err
	}
	return dir, nil
}

// ── Keychain bindings ────────────────────────────────────────────────────

// GetKnownSecretKeys returns the canonical list of API key names the UI
// should present to the user.
func (a *App) GetKnownSecretKeys() []string {
	out := make([]string, len(KnownAPIKeys))
	copy(out, KnownAPIKeys)
	return out
}

// SecretStatus is the wire shape used by Settings UI. We deliberately
// never expose the secret value to JS — only presence flags.
type SecretStatus struct {
	Key      string `json:"key"`
	Stored   bool   `json:"stored"`
	Shadowed bool   `json:"shadowed"`
}

// GetSecretStatuses returns presence/shadow status for every known key.
// Values are NEVER returned to JS — see SecretStatus.
func (a *App) GetSecretStatuses() []SecretStatus {
	a.mu.RLock()
	kc := a.keychain
	shadowedByShell := make(map[string]bool, len(a.shellEnvKeys))
	for k, v := range a.shellEnvKeys {
		shadowedByShell[k] = v
	}
	a.mu.RUnlock()
	out := make([]SecretStatus, 0, len(KnownAPIKeys))
	for _, k := range KnownAPIKeys {
		stored := false
		if kc != nil {
			if v, err := kc.Get(k); err == nil && v != "" {
				stored = true
			}
		}
		out = append(out, SecretStatus{Key: k, Stored: stored, Shadowed: shadowedByShell[k]})
	}
	return out
}

// SetSecret stores the secret in the OS keychain and immediately injects
// it into the process env (unless an env var of the same name already exists,
// in which case the env wins — consistent with the precedence rule).
func (a *App) SetSecret(key, value string) error {
	a.mu.RLock()
	kc := a.keychain
	shadowed := a.shellEnvKeys != nil && a.shellEnvKeys[key]
	a.mu.RUnlock()
	if kc == nil {
		return fmt.Errorf("keychain unavailable")
	}
	if err := kc.Set(key, value); err != nil {
		return err
	}
	if !shadowed {
		_ = os.Setenv(key, value)
		a.mu.Lock()
		if a.injectedEnvKeys == nil {
			a.injectedEnvKeys = make(map[string]bool, len(KnownAPIKeys))
		}
		if a.injectedEnvValue == nil {
			a.injectedEnvValue = make(map[string]string, len(KnownAPIKeys))
		}
		a.injectedEnvKeys[key] = true
		a.injectedEnvValue[key] = value
		a.mu.Unlock()
	}
	return nil
}

// DeleteSecret removes the entry from the keychain. If Iterion injected
// that key into the current process env, it is removed immediately too.
// Env vars that existed in the launching shell are never unset.
func (a *App) DeleteSecret(key string) error {
	a.mu.RLock()
	kc := a.keychain
	shadowed := a.shellEnvKeys != nil && a.shellEnvKeys[key]
	a.mu.RUnlock()
	if kc == nil {
		return fmt.Errorf("keychain unavailable")
	}
	if err := kc.Delete(key); err != nil {
		return err
	}
	if !shadowed {
		a.mu.Lock()
		injected := a.injectedEnvKeys != nil && a.injectedEnvKeys[key]
		injectedValue := ""
		if a.injectedEnvValue != nil {
			injectedValue = a.injectedEnvValue[key]
		}
		if injected {
			delete(a.injectedEnvKeys, key)
			delete(a.injectedEnvValue, key)
		}
		a.mu.Unlock()
		if injected {
			if cur, ok := os.LookupEnv(key); ok && cur == injectedValue {
				_ = os.Unsetenv(key)
			}
		}
	}
	return nil
}

// ── External-CLI bindings ────────────────────────────────────────────────

// DetectExternalCLIs checks for the presence of `claude`, `codex`, `git`.
// 60s in-memory cache; pass force=true to bypass.
func (a *App) DetectExternalCLIs(force bool) []CLIStatus {
	return DetectExternalCLIs(force)
}

// ── First-run / config bindings ──────────────────────────────────────────

// IsFirstRunPending reports whether the welcome flow should be shown.
func (a *App) IsFirstRunPending() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.config == nil {
		return true
	}
	return !a.config.FirstRunDone
}

// MarkFirstRunDone flips the FirstRunDone flag, persists config, and (if a
// project is now selected) restarts the embedded studio server pointing at
// it before issuing the single re-bootstrap of the SPA. AddProjectSilently
// intentionally skipped this restart so the Welcome wizard could keep its
// React state through API-keys / CLI-check steps; this is the unique point
// where the deferred restart fires.
func (a *App) MarkFirstRunDone() error {
	a.mu.Lock()
	a.config.FirstRunDone = true
	if err := a.config.Save(); err != nil {
		a.mu.Unlock()
		return err
	}
	hasProject := a.config.CurrentProject() != nil
	a.mu.Unlock()

	if !hasProject {
		// User somehow finished onboarding without picking a project.
		// Nothing to switch to — leave the server on its fallback dir.
		return nil
	}
	if _, err := a.restartServerForCurrentProject(a.ctx); err != nil {
		return err
	}
	return nil
}

// ── Updater bindings ─────────────────────────────────────────────────────

// CheckForUpdate consults the manifest. Returns nil if up-to-date.
func (a *App) CheckForUpdate() (*Release, error) {
	a.mu.RLock()
	u := a.updater
	channel := a.config.Updater.Channel
	a.mu.RUnlock()
	if u == nil {
		return nil, fmt.Errorf("updater unavailable")
	}
	if channel == "" {
		channel = ChannelStable
	}
	return u.CheckForUpdate(a.ctx, channel)
}

// DownloadAndApplyUpdate downloads + verifies + swaps the binary.
func (a *App) DownloadAndApplyUpdate() error {
	a.mu.RLock()
	u := a.updater
	a.mu.RUnlock()
	if u == nil {
		return fmt.Errorf("updater unavailable")
	}
	rel, err := u.CheckForUpdate(a.ctx, a.config.Updater.Channel)
	if err != nil {
		return err
	}
	if rel == nil {
		return fmt.Errorf("no update available")
	}
	progress := func(p float64) {
		wruntime.EventsEmit(a.ctx, eventUpdateProgress, p)
	}
	if err := u.DownloadAndApply(a.ctx, rel, progress); err != nil {
		return err
	}
	wruntime.EventsEmit(a.ctx, eventUpdateApplied, rel)
	return nil
}
