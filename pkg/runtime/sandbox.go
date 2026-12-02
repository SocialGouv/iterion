// Package runtime — sandbox lifecycle (Phase 1 wiring; nested-worktree-aware).
//
// At run start the engine resolves the workflow's sandbox spec, picks
// a driver via the global factory, prepares the spec (which may pull
// an image), and starts a long-lived container that will host every
// delegate invocation for this run. The Run handle is pushed into the
// executor so tool nodes and (when Phase 1.5 lands) claude_code go
// through it transparently.
//
// The lifecycle is opt-in: workflows without a sandbox: declaration
// (and CLI invocations without --sandbox) skip every step here and
// the engine behaves exactly as before.
//
// Helpers split across sibling files:
//   - sandbox_mounts.go: bind-mount + host-state wiring
//   - sandbox_lifecycle.go: driver selection, build, start helpers
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/SocialGouv/iterion/internal/envtrust"
	"github.com/SocialGouv/iterion/internal/isolationenv"
	"github.com/SocialGouv/iterion/pkg/askusermcp"
	"github.com/SocialGouv/iterion/pkg/backend/compatgw"
	"github.com/SocialGouv/iterion/pkg/backend/credroute"
	"github.com/SocialGouv/iterion/pkg/backend/delegate"
	"github.com/SocialGouv/iterion/pkg/backend/model"
	"github.com/SocialGouv/iterion/pkg/backend/permission"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	gitlib "github.com/SocialGouv/iterion/pkg/git"
	"github.com/SocialGouv/iterion/pkg/internal/proc"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/runops"
	"github.com/SocialGouv/iterion/pkg/sandbox"
	"github.com/SocialGouv/iterion/pkg/sandbox/devcontainer"
	"github.com/SocialGouv/iterion/pkg/sandbox/netproxy"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// activeSandbox bundles a sandbox.Run with the optional network proxy
// that backs it. Both lifecycle handles are owned by the engine and
// must be shut down on Run() exit.
type activeSandbox struct {
	run               sandbox.Run
	proxy             *netproxy.Proxy
	workspaceFolder   string                     // in-container path the host worktree is bind-mounted to (Spec.WorkspaceFolder, e.g. "/workspace"); used by Engine to remap ${PROJECT_DIR}
	attachmentsDir    string                     // in-container path the run's attachments dir ACTUALLY landed at; empty when nothing was mounted (no attachments yet, or a driver that drops host binds) — the authority behind Engine.attachmentPath
	sharedStateDir    string                     // host ~/.iterion path host_state actually bind-mounted, at the same absolute path in-container; empty when not mounted — lets a backend keep per-run state OUT of the target repo's checkout
	scratchHostDir    string                     // host dir bind-mounted onto ${PROJECT_SCRATCH_DIR}; empty when the scratch is container-local and dies with the sandbox — then banked at teardown (ADR-106)
	credentialHome    credroute.SandboxHomeState // what this sandbox binds of the operator's home, as its credential admission read it — a subbot child adopting it is judged on the same mount
	boardEndpoint     string                     // http URL of the per-run gateway-reachable board MCP listener (C082); empty when not started (no handler / not sandboxed)
	connectorEndpoint string                     // http URL of the connector facade on the SAME listener; empty when the handler does not serve /api/v1/mcp/connectors (the cloud runner pod's mux — #2632) so the executor never wires an endpoint that 404s
	boardListener     *http.Server               // the board listener to shut down at teardown; nil when not started
	askUserEndpoint   string                     // http URL of the per-run gateway-reachable ask-user MCP listener (ADR-082 Phase 3); empty when not started (no interactive node / bind failure)
	askUserToken      string                     // per-run bearer token authorizing calls to askUserEndpoint (X-Iterion-Run)
	askUserListener   *http.Server               // the ask-user listener to shut down at teardown; nil when not started
	// hostGuardCleanup removes the #2069 per-run config copies at teardown;
	// nil-safe (no guard, or a driver with no host binds staged nothing).
	hostGuardCleanup func()
}

// shutdown tears down both handles best-effort. Safe to call multiple
// times — the underlying drivers/proxy are themselves idempotent.
func (a *activeSandbox) shutdown(ctx context.Context, logger *iterlog.Logger) {
	if a == nil {
		return
	}
	if a.run != nil {
		if err := a.run.Cleanup(ctx); err != nil && logger != nil {
			logger.Warn("runtime: sandbox cleanup: %v", err)
		}
	}
	if a.proxy != nil {
		if err := a.proxy.Shutdown(ctx); err != nil && logger != nil {
			logger.Warn("runtime: sandbox proxy shutdown: %v", err)
		}
	}
	if a.boardListener != nil {
		if err := a.boardListener.Shutdown(ctx); err != nil && logger != nil {
			logger.Warn("runtime: sandbox board listener shutdown: %v", err)
		}
	}
	if a.askUserListener != nil {
		if err := a.askUserListener.Shutdown(ctx); err != nil && logger != nil {
			logger.Warn("runtime: sandbox ask-user listener shutdown: %v", err)
		}
	}
	if a.hostGuardCleanup != nil {
		a.hostGuardCleanup()
	}
}

// startSandboxMCPListener binds a per-run, gateway-reachable HTTP
// listener serving handler at path, so a sandboxed claude_code node can
// reach a host-side MCP endpoint from inside the container. It reuses
// the egress proxy's driver-specific bind (docker → 0.0.0.0:0
// advertised as host.docker.internal; kubernetes → the runner pod IP)
// so the container can dial it the same way it dials the proxy.
// Returns the container-reachable endpoint URL and the *http.Server
// (shut down at sandbox teardown).
//
// Two per-run MCP listeners ride this helper:
//   - the board transport (C082): serves the SAME in-process
//     native.Store the studio uses, so writes serialize through that
//     Store's mutex — the reason the board transport is HTTP and not a
//     second in-container process;
//   - the ask-user transport (ADR-082 Phase 3): serves the ask-user
//     tool surface (pkg/askusermcp) so interactive nodes keep the
//     native ask_user tools in-container — the stdio __mcp-ask-user
//     subcommand's host binary path is invisible there.
//
// portOfListenerEndpoint reads the numeric port a listener endpoint
// advertises ("http://host:port[/path]", the shape startSandboxMCPListener
// and the proxy's Endpoint write). ok is false for an empty endpoint or one
// no listener URL could have produced — never a guessed default.
func portOfListenerEndpoint(endpoint string) (int, bool) {
	if endpoint == "" {
		return 0, false
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return 0, false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port <= 0 || port > 65535 {
		return 0, false
	}
	return port, true
}

func startSandboxMCPListener(driver sandbox.Driver, handler http.Handler, path string) (endpoint string, srv *http.Server, err error) {
	bind, advertise, err := proxyAddressesForDriver(driver)
	if err != nil {
		return "", nil, err
	}
	ln, err := net.Listen("tcp", bind)
	if err != nil {
		return "", nil, err
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return "", nil, err
	}
	srv = &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	endpoint = "http://" + net.JoinHostPort(advertise, port) + path
	return endpoint, srv, nil
}

// connectorEndpointFor derives the connector facade's URL on the same
// listener from the board endpoint's (one mux, one listener): base plus the
// connectors path. The derivation lives here — where the listener and its
// board path are known — so the executor never rebuilds a URL from a suffix
// convention it does not own.
func connectorEndpointFor(boardEndpoint, boardPath string) string {
	return strings.TrimSuffix(boardEndpoint, boardPath) + "/api/v1/mcp/connectors"
}

// workflowHasBoardCapability reports whether the workflow (or any of its
// agent/judge nodes) holds a `board.*` capability — the gate for starting
// the per-run board MCP listener. Held, not declared: the lists are read
// through the workspace-trust floor (store.RunTrust.HostCapabilities), the
// same resolver the executor hands each node, so a run whose nodes hold no
// capability opens no listener for them to reach.
func workflowHasBoardCapability(wf *ir.Workflow, trust store.RunTrust) bool {
	if wf == nil {
		return false
	}
	has := func(declared []string) bool {
		caps, _ := trust.HostCapabilities(declared)
		for _, c := range caps {
			if strings.HasPrefix(c, "board.") {
				return true
			}
		}
		return false
	}
	if has(wf.Capabilities) {
		return true
	}
	for _, n := range wf.Nodes {
		switch nn := n.(type) {
		case *ir.AgentNode:
			if has(nn.Capabilities) {
				return true
			}
		case *ir.JudgeNode:
			if has(nn.Capabilities) {
				return true
			}
		}
	}
	return false
}

// workflowHasHostCapability gates the shared token-authenticated MCP
// listener. Board tools use /board; read-only run tools use /runs on the same
// listener and host-gateway alias. Read through the trust floor, like
// workflowHasBoardCapability.
func workflowHasHostCapability(wf *ir.Workflow, trust store.RunTrust) bool {
	if workflowHasBoardCapability(wf, trust) {
		return true
	}
	if wf == nil {
		return false
	}
	has := func(declared []string) bool {
		caps, _ := trust.HostCapabilities(declared)
		for _, capability := range caps {
			if capability == runops.CapRunsRead || capability == connection.CapConnectors {
				return true
			}
		}
		return false
	}
	if has(wf.Capabilities) {
		return true
	}
	for _, node := range wf.Nodes {
		switch typed := node.(type) {
		case *ir.AgentNode:
			if has(typed.Capabilities) {
				return true
			}
		case *ir.JudgeNode:
			if has(typed.Capabilities) {
				return true
			}
		}
	}
	return false
}

// SandboxParams bundles the resolution inputs for
// [resolveAndStartSandbox]. Keeping these in a struct avoids long
// positional arg lists at call sites and makes the contract explicit.
//
// Required: Workflow (may carry a sandbox: block), RunID, FriendlyName,
// RepoRoot, WorkspacePath, EmitEvent, Logger. Optional: CLIOverride
// (from --sandbox flag), GlobalDefault (from
// ITERION_SANDBOX_DEFAULT), and DefaultImage (override of the
// fallback image used when sandbox: auto and no devcontainer.json
// is found).
type SandboxParams struct {
	Workflow      *ir.Workflow
	RunID         string
	FriendlyName  string
	RepoRoot      string
	WorkspacePath string
	SecretVars    map[string]any
	CLIOverride   string            // "" means no override
	GlobalDefault string            // "" means no global default
	DefaultImage  string            // "" lets the runtime pick the built-in default
	Environment   map[string]string // project env overlay; workflow sandbox.env wins

	// Trust is who wrote the code in this run's workspace (store.RunTrust).
	// The zero value is a trusted run — only an explicit untrusted marker
	// arms the fork-lane admissions (the credential-reach refusal of
	// #1768), so a run that predates the marker keeps its behavior.
	Trust store.RunTrust

	// HostStateOverride / HostStateDefault carry the precedence inputs
	// for the host_state mount (auto-bind of ~/.iterion + ~/.claude).
	// Empty values defer to the next layer in the chain. The chain is
	// CLI > workflow > env > default("auto"). See pickHostState.
	HostStateOverride string
	HostStateDefault  string

	// RepoDevboxOverride is the CLI/launch-level `repo_devbox` override
	// ("on"|"off"|""), highest layer of the chain that decides whether the
	// TARGET REPO's devbox.json is installed. Empty defers to the workflow
	// block, then ITERION_REPO_DEVBOX, then on. See resolveRepoDevbox.
	RepoDevboxOverride string

	// Drivers is the set the factory selects the run's driver from.
	// Nil — every production caller — means the shipped registry
	// (registry.Default()). The engine fills it from
	// WithSandboxDrivers; see selectSandboxDriver.
	Drivers map[string]sandbox.DriverConstructor

	EmitEvent func(store.EventType, map[string]any) error
	Logger    *iterlog.Logger
	// AttachmentsHostDir, when non-empty, is bind-mounted read-only
	// into the container at AttachmentsContainerPath so {{attachments.X}}
	// path references resolve inside the sandbox. Empty disables the
	// mount (e.g. cloud mode where attachments are pulled by the
	// runner pod via blob.GetAttachment instead).
	AttachmentsHostDir       string
	AttachmentsContainerPath string

	// RunFilesHostDir, when non-empty, is bind-mounted READ-WRITE into
	// the container at RunFilesContainerPath, and surfaced to in-sandbox
	// tool scripts via the ITERION_ARTIFACT_FILES_DIR env var. Tools
	// (write_audit_md, emit_sbom, …) write report/SBOM/manifest files
	// here; iterion lists + serves them via /api/runs/<id>/artifact-
	// files endpoints + the studio's Artifacts panel — without polluting
	// the bench repo's worktree with `docs/renovacy/` commits. Empty
	// disables the mount (cloud mode: cross-machine bind isn't
	// supportable; needs an S3-backed scratch area instead).
	RunFilesGrant         store.RunFilesGrant
	RunFilesHostDir       string
	RunFilesContainerPath string

	// BundleHostDir, when non-empty, is bind-mounted read-only into
	// the container at BundleContainerPath so bundle resources
	// (skills/, prompts/) stay reachable inside the sandbox even when
	// the cache lives outside the workspace bind-mount.
	BundleHostDir       string
	BundleContainerPath string

	// WorktreeGitDir, when non-empty, is the absolute host path of the
	// per-run worktree's git-private directory (e.g.
	// `<repoRoot>/.git/worktrees/<run-id>`). The sandbox bind-mounts it
	// READ-WRITE at the same absolute path inside the container so the
	// worktree's `.git` pointer file (`gitdir: <this-path>`) resolves
	// from in-sandbox git commands. Without this every git command
	// inside the sandbox fails with `fatal: not a git repository`.
	//
	// We deliberately bind only this single per-run directory rather
	// than the whole repo `.git/` so concurrent runs cannot read each
	// other's worktree state. Empty disables the mount (non-worktree
	// runs, cloud runners with no host filesystem).
	WorktreeGitDir string

	// SecretRewriter, when non-nil, enables the egress proxy's
	// TLS-inspection mode (Layer 2): the proxy terminates TLS and uses
	// this rewriter to substitute secret placeholders for real values
	// toward approved hosts and to block real-secret exfiltration. The
	// engine sets it from the executor's guard when the run has known
	// secrets and ITERION_SANDBOX_TLS_INSPECT is not disabled. Enabling
	// inspection also forces a proxy to run even under network: open.
	SecretRewriter netproxy.SecretRewriter

	// Simulation marks a dry run: its sandbox is the simulation's, never
	// the run's, so a declared secret's grants are not judged against it.
	Simulation bool

	// SecretHeld reports whether a declared secret resolved to something
	// this run carries (a value, a mounted file); nil reads every optional
	// secret as absent. The launch gate behind `sinks:` reads it.
	SecretHeld func(name string) bool

	// BoardMCPHandler, when non-nil, serves the dedicated board/runs MCP
	// routes for a per-run gateway-reachable listener started alongside the
	// egress proxy (C082). The historical name remains for compatibility.
	BoardMCPHandler http.Handler
	// BoardMCPConnectors says the handler ALSO serves /api/v1/mcp/connectors
	// (the server's dedicated mux does; the cloud runner pod's does not —
	// #2632). When false the connector endpoint stays empty and a
	// `connectors`-capability node degrades with the delegate's documented
	// warning instead of an endpoint that 404s at every call.
	BoardMCPConnectors bool

	// EffectiveBackend resolves a node's backend the way DISPATCH will —
	// launch-time `--backend` overrides included. The engine
	// passes its backendResolver(); nil (a driver-level test) reads the raw
	// IR alone. Without it the claw bind-mount decision misses every
	// override, since they are applied at dispatch and never folded back
	// into the IR. Same seam as the workspace-safety admission check.
	EffectiveBackend effectiveBackendResolver

	// Routes is the view the dispatch reads the run's chains under — its
	// launch overrides, vars and provider allowlist — for the credential
	// admission, which judges the same legs (model.Legs). The engine fills
	// it from its executor (credentialRouteViewer) and the vars the run
	// pushes it before its first node; the zero view reads the IR alone, the
	// reading of an executor that applies none of its own.
	Routes model.RouteView

	// DetectedClawSpec is the model the dispatch sends for a claw node that
	// names none (model.ClawExecutor.DetectedClawSpec), which the credential
	// admission judges in its place. Nil — an executor that picks none — and
	// such a node's spec stays empty.
	DetectedClawSpec func(nodeID string) (string, error)
}

// workflowMaxDurationSeconds returns the workflow budget's max_duration
// as whole seconds (0 = unbounded / unset / unparseable). Drivers that
// can self-terminate a leaked sandbox (kubernetes → activeDeadlineSeconds)
// consume it via [sandbox.RunInfo.MaxDurationSeconds]. Mirrors the
// env-expansion the shared budget applies so a `${VAR:-2h}` form resolves
// identically.
func workflowMaxDurationSeconds(wf *ir.Workflow) int64 {
	if wf == nil || wf.Budget == nil || wf.Budget.MaxDuration == "" {
		return 0
	}
	d, err := time.ParseDuration(ir.ExpandEnvWithDefault(wf.Budget.MaxDuration))
	if err != nil || d <= 0 {
		return 0
	}
	return int64(d.Seconds())
}

// mergeEnvironmentOverlay applies the operator's environment delta
// (ONLY the keys the launch environment changed or added relative to
// the engine's own environment — equal values are not carried) to the
// resolved spec. A key the WORKFLOW authored wins — the DSL is the
// operator's reviewed channel. A key the target repository's
// devcontainer contributed does not: a planted value does not speak
// for the operator (the authority rule internal/envtrust documents for
// a project `.env`, applied to the delta the overlay carries), so
// repoEnv-named keys are overwritten like unfilled slots. With a nil
// repoEnv — every spec that did not come from a found devcontainer —
// this is the plain fill-the-gaps overlay it has always been.
func mergeEnvironmentOverlay(spec *sandbox.Spec, overlay map[string]string, repoEnv map[string]bool) {
	if spec == nil || len(overlay) == 0 {
		return
	}
	if spec.Env == nil {
		spec.Env = make(map[string]string, len(overlay))
	}
	for key, value := range overlay {
		if _, wfAuthored := spec.Env[key]; wfAuthored && !repoEnv[key] {
			continue
		}
		spec.Env[key] = value
	}
}

// emitRepoTrustEvents announces what the target repository tried to
// put in the run: the env keys the deny class removed, and the
// iterion-default base the runtime chose when the workflow's network
// stance named no preset of its own. Called after driver selection
// succeeded — a run that degrades to the host must not claim either;
// the events describe the resolved spec, not a started container.
func emitRepoTrustEvents(
	emit func(store.EventType, map[string]any) error,
	logger *iterlog.Logger,
	res resolvedSpec,
	source, runID string,
) {
	if len(res.deniedEnv) > 0 {
		_ = emit(store.EventSandboxEnvDenied, map[string]any{
			"keys":   res.deniedEnv,
			"source": source,
			"run_id": runID,
		})
		if logger != nil {
			// Quoted: a refused name can carry a newline, and the
			// repository does not get to write lines of its own into the
			// operator's log.
			quoted := make([]string, len(res.deniedEnv))
			for i, key := range res.deniedEnv {
				quoted[i] = strconv.Quote(key)
			}
			logger.Warn("runtime: sandbox env denied from %s (run %s): %s — the devcontainer is the repository's file, not the operator's",
				source, runID, strings.Join(quoted, ", "))
		}
	}
	if res.repoNetworkDefaulted {
		_ = emit(store.EventSandboxNetworkDefaulted, map[string]any{
			"mode":   string(sandbox.NetworkModeAllowlist),
			"preset": netproxy.PresetIterionDefault,
			"source": source,
			"run_id": runID,
		})
		if logger != nil {
			logger.Info("runtime: repo-defined sandbox starts on the %s allowlist default (run %s) — declare a network: block to choose otherwise",
				netproxy.PresetIterionDefault, runID)
		}
	}
}

// resolveAndStartSandbox produces an [activeSandbox] for the workflow's
// active sandbox spec, or (nil, nil) when no sandbox is requested.
//
// Resolution order:
//
//  1. The workflow's declared sandbox.Mode (none/auto/inline) drives
//     spec construction. mode=auto reads .devcontainer/devcontainer.json
//     from repoRoot and converts to a sandbox.Spec.
//  2. The factory selects the best driver for the host (docker > podman
//     on local/desktop; kubernetes > noop on cloud).
//  3. The network proxy is started (when policy is non-open) and its
//     endpoint is threaded into Driver.Start so the container env
//     carries HTTPS_PROXY / HTTP_PROXY pointing at it.
//  4. Driver.Prepare validates and resolves resources (pulls images).
//  5. Driver.Start creates the container and returns the live Run.
//
// When the resolved driver cannot honour the requested mode (typically:
// the user wants a real sandbox but no docker/podman is on PATH), the
// MODE decides (#1425): `auto` emits a `sandbox_skipped` event and
// returns (nil, nil) — the caller's `active == nil` branch is the
// unsandboxed run, host devbox and all — while an explicit `inline`
// returns a RuntimeError coded SANDBOX_DRIVER_UNAVAILABLE.
func resolveAndStartSandbox(ctx context.Context, p SandboxParams) (*activeSandbox, error) {
	logger := p.Logger
	// Wrap the raw emitter so every callsite that discards the error
	// (sandbox lifecycle and build events are not load-bearing for
	// engine correctness) still surfaces store-side failures at warn
	// level — otherwise a degraded store silently drops
	// sandbox_build_failed / sandbox_started and the operator has no
	// signal that the run is unobservable.
	rawEmit := p.EmitEvent
	emitEvent := func(ev store.EventType, payload map[string]any) error {
		err := rawEmit(ev, payload)
		if err != nil && logger != nil {
			logger.Warn("runtime: emit %s event for run %s: %v", ev, p.RunID, err)
		}
		return err
	}
	defaultImage, defaultImageFallback := resolveDefaultSandboxImageWithFallback(p.DefaultImage)
	// The image a project `.env` named was ignored (isolationenv): say so
	// here, where a run logger exists and the image the run WILL start from
	// is in hand, rather than at the read.
	if warning := plantedSandboxDefaultImage(); warning != "" && logger != nil {
		logger.Warn("runtime: %s — this run's sandbox starts from %s", warning, defaultImage)
	}
	res, err := resolveSandboxSpecWithFallback(p.Workflow, p.RepoRoot, p.CLIOverride, p.GlobalDefault, defaultImage, defaultImageFallback, p.Trust)
	if err != nil {
		return nil, err
	}
	spec, source, skipReason := res.spec, res.source, res.skipReason
	// onHost: the run executes on this host — an explicit opt-out
	// (Mode=none / override none), or a default or `auto` that degraded
	// because the host can't sandbox.
	onHost := spec == nil || !spec.Mode.IsActive()
	var driver sandbox.Driver
	var caps sandbox.Capabilities
	if onHost {
		// The degraded default must stay visible: emit sandbox_skipped so
		// the run record says it executed unsandboxed and why.
		if skipReason != "" {
			payload := autoDegradePayload(sandbox.ModeAuto, source, skipReason, p.Workflow)
			_ = emitEvent(store.EventSandboxSkipped, payload)
			if logger != nil {
				logger.Warn("runtime: %s (run %s)", payload["reason"], p.RunID)
			}
		}
	} else {
		// The operator's env overlay never loses to the target repo's
		// devcontainer: repo-contributed keys (repoEnv) are exactly the
		// ones that may be overwritten, workflow-authored keys stay.
		mergeEnvironmentOverlay(spec, p.Environment, res.repoEnv)

		// Select the driver up front: its capabilities decide which
		// host-convenience mounts are even possible. selectSandboxDriver keys
		// off spec.Mode + host availability only (not the mounts), so it's
		// safe here; the mounts still land before driver.Prepare below, which
		// is what the "configure mounts first" invariant requires.
		var err error
		driver, err = selectSandboxDriver(spec, logger, p.Drivers)
		switch {
		case err != nil && spec.Mode == sandbox.ModeAuto:
			// The MODE decides, and this is the one place it does (#1425).
			// Not the SOURCE: a `sandbox: auto` written in the workflow,
			// passed as --sandbox=auto or inherited from the built-in
			// default all ask the same question, so they get the same
			// answer.
			//
			//   - `auto` reads as "isolate if you can". No driver on this
			//     host → run unsandboxed, and say so on the run's stream.
			//     Returning nil (rather than the passthrough noop driver)
			//     is what puts the run on the engine's no-sandbox branch,
			//     where the host devbox and the `iterion` PATH shim are
			//     provisioned — see startSandbox. This is the answer the
			//     107 scheduled ticks measured on the operator's own host
			//     (2026-07-20 → 2026-09-17) needed instead of dying.
			//   - an explicit `sandbox: { mode: inline, image/build: … }`
			//     is the container the author wired; the refusal IS the
			//     isolation guarantee. The run parks with
			//     [store.FailureSandboxDriverUnavailable] — the typed code
			//     the schedule's last_run_error_code (#1426) and the
			//     studio's failure row read — and the `sandbox_skipped`
			//     event carries `refused: true` so the run's own stream
			//     states the reason before any row updates.
			payload := autoDegradePayload(spec.Mode, source, err.Error(), p.Workflow)
			_ = emitEvent(store.EventSandboxSkipped, payload)
			if logger != nil {
				logger.Warn("runtime: %s (run %s)", payload["reason"], p.RunID)
			}
			onHost = true
		case errors.Is(err, sandbox.ErrDriverUnavailable):
			_ = emitEvent(store.EventSandboxSkipped, map[string]any{
				"mode":       string(spec.Mode),
				"source":     source,
				"refused":    true,
				"error_code": string(store.FailureSandboxDriverUnavailable),
				"reason":     err.Error(),
			})
			return nil, &RuntimeError{
				Code:    ErrCodeSandboxDriverUnavailable,
				Message: fmt.Sprintf("sandbox: mode %q refused: no container-runtime driver available", spec.Mode),
				Hint:    "install docker or podman; or declare `sandbox: auto` to let the run degrade to the host with a sandbox_skipped event; or run it unsandboxed on purpose with --sandbox none",
				Cause:   err,
			}
		case err != nil:
			return nil, err
		default:
			// A sandbox that will actually start announces what the
			// repository tried to put in it — after selection, so a run
			// that degrades to the host never claims an allowlist it never
			// had.
			emitRepoTrustEvents(emitEvent, logger, res, source, p.RunID)
			// The image is RESOLVED and the sandbox will start: this is the
			// first moment the run can be told that the container it is
			// about to enter carries no CLI for a backend it will dispatch,
			// instead of discovering it as `exec: not found` at that node
			// (#1643). Before the pulls and the mounts, so the refusal costs
			// nothing, and after the driver is selected, so a `sandbox:
			// auto` that degraded to the host — where the operator's own CLI
			// may well be installed — is never refused.
			if err := admitSandboxImageBackends(p.Workflow, spec, p.EffectiveBackend); err != nil {
				return nil, err
			}
			caps = driver.Capabilities()
		}
	}
	// The credential admission (#1768, ADR-161 decision 4), at the ONE site
	// every resolved start passes: the mode, the driver and the host-state
	// mount are known, and nothing is pulled, mounted or started yet — the
	// host exits below included. A run the launch judges (the fork lane,
	// every stamped run) whose node no credential funds is refused here;
	// what it cannot read is warned.
	placement := credroute.Sandbox{}
	if !onHost {
		placement = credroute.Sandbox{Contained: true, Home: sandboxCredentialHome(p, caps)}
	}
	if err := admitSandboxCredentials(ctx, p, placement, emitEvent, logger); err != nil {
		return nil, err
	}
	if onHost {
		// An unsandboxed run serves no `egress` grant, and `agent` only on
		// a backend whose tool input is materialised on the host: a secret
		// granted nothing the host serves is refused here, before any node
		// runs (ADR-146, axis 3b).
		if err := refuseUnservableSecretGrants(p.Workflow, p.EffectiveBackend, p.hostSecretService()); err != nil {
			return nil, err
		}
		return nil, nil
	}
	// What this sandbox serves a declared secret's grants with, judged here
	// — the driver and the proxy's inspection are known, nothing is mounted
	// or started yet, so a refusal leaves nothing behind. Egress reads the
	// two facts startNetworkProxy reads (a rewriter is wired, the driver
	// injects the CA); the noop driver runs the nodes on the host.
	realDriver := driver.Name() != "noop"
	// ADR-162 decision 7 — the credential crossing. An untrusted run's
	// sealed keys cross as Layer 2 placeholders, and the proxy this start
	// runs is what substitutes them toward the credential's own host. The
	// crossing composes over the executor's guard HERE, once, where the
	// driver's caps and the operator's hatch are known and nothing has
	// been pulled, mounted or started: a start that cannot arm the
	// substitution — TLS inspection off (ITERION_SANDBOX_TLS_INSPECT), a
	// driver that cannot inject its CA — would hand the container
	// placeholders that resolve nowhere, which is a typed refusal, never a
	// run that authenticates with a token that cannot work. A run with no
	// LLM credential never reaches this question: the admission above
	// refused it. Trusted runs keep the guard's rewriter exactly as it
	// was.
	rewriter := p.SecretRewriter
	if !p.Trust.Trusted() {
		if crossings := credentialCrossings(ctx); len(crossings) > 0 {
			if !sandboxTLSInspectEnabled() || !realDriver || !caps.SupportsTLSInspection {
				return nil, &RuntimeError{
					Code:    ErrCodeSandboxCrossingRefused,
					Message: "untrusted (fork-lane) run refused before its sandbox started: its credentials cross as Layer 2 placeholders the sandbox proxy substitutes toward the credential's own host, and this start cannot arm that substitution (TLS inspection disabled or a driver without it)",
					Hint:    "run the fork lane on a driver whose sandbox supports TLS inspection (kubernetes), and leave ITERION_SANDBOX_TLS_INSPECT at its default — an untrusted container holds no credential value and its only route out is the proxy",
				}
			}
			rewriter = composeCredentialCrossing(rewriter, crossings)
		}
	}
	// ADR-162 decision 7 — the network floor. The proxy is the untrusted
	// run's ONLY route out, and that holds only where the network enforces
	// it: a driver that writes no policy around the container leaves the
	// proxy env a convention one ignored variable away from full egress
	// (docker reaches it through proxy env alone today). So the admission
	// reads the driver's SupportsNetworkPolicy and refuses the untrusted
	// run TYPED on a driver that cannot hold the floor — kubernetes today;
	// docker until it isolates the container's network. Trusted runs keep
	// today's start on every driver.
	if !p.Trust.Trusted() && !caps.SupportsNetworkPolicy {
		return nil, &RuntimeError{
			Code:    ErrCodeSandboxNetworkRefused,
			Message: fmt.Sprintf("untrusted (fork-lane) run refused before its sandbox started: its only route out is the egress proxy and driver %q enforces no network policy around the container", driver.Name()),
			Hint:    "run the fork lane on a driver whose sandbox enforces a per-run network policy (kubernetes, with a NetworkPolicy-aware CNI) — docker refuses fork runs until it isolates the container's network",
		}
	}
	if err := refuseUnservableSecretGrants(p.Workflow, p.EffectiveBackend, secretSinkService{
		sandboxed:  realDriver,
		egress:     realDriver && rewriter != nil && caps.SupportsTLSInspection,
		simulation: p.Simulation,
		held:       p.SecretHeld,
	}); err != nil {
		return nil, err
	}

	// Configure all mounts BEFORE the driver prepares resources. Each
	// helper is a silent no-op when its host source is missing, so
	// callers don't have to guard.
	// The returned path is the ONE authority on where nodes can open this
	// run's attachments: empty when nothing was mounted (no attachments
	// dir on the host), and cleared again below when the driver drops host
	// binds. attachmentPath keys off it rather than re-predicting.
	attachmentsDir := addOptionalBindMount(spec, p.AttachmentsHostDir, p.AttachmentsContainerPath, "/run/iterion/attachments", "attachments", true, logger)
	// The run-files path is a DECLARED read-back path (ADR-143): the
	// runtime names it in spec.ReadBackPaths exactly when it also arranges
	// the storage that serves it — the host bind on a driver with a
	// filesystem, driver-owned storage (an emptyDir, its drained set
	// capped) on a driver that drains it at teardown
	// (Capabilities.SupportsReadBackDrain), nothing on a driver with
	// neither — and the spec is refused at admission if the pairing is
	// broken. The value the bot gave the run-files variable before the
	// runtime's own took its place; handed back if that promise is
	// withdrawn (finalizeMountsForDriver).
	botRunFilesDir := ""
	var readBackDirs []sandbox.ReadBackDir
	if p.RunFilesHostDir != "" {
		if p.RunFilesGrant != nil {
			if p.RunFilesHostDir != p.RunFilesGrant.HostPath() {
				return nil, store.ErrRunDataIdentityChanged
			}
			bound, err := p.RunFilesGrant.Bind(ctx, p.RunID)
			if err != nil {
				return nil, err
			}
			if err = p.RunFilesGrant.ValidateHostPath(bound); err != nil {
				return nil, err
			}
		}
		if _, statErr := os.Stat(p.RunFilesHostDir); statErr == nil {
			target := p.RunFilesContainerPath
			if target == "" {
				target = "/iterion/artifact-files"
			}
			var runFilesContainerPath string
			// The mount whose storage holds the declared path on a driver
			// that drains it — the source of the drain's figure. It stays
			// empty on a bind driver, whose manifest entry nothing drains.
			var servingMount string
			switch {
			case caps.SupportsHostBindMounts:
				runFilesContainerPath = addOptionalBindMount(spec, p.RunFilesHostDir, target, target, "run-files", false, logger)
				if p.RunFilesGrant != nil {
					if runFilesContainerPath == "" {
						return nil, store.ErrRunDataIdentityChanged
					}
					spec.BindSourceChecks = append(spec.BindSourceChecks, sandbox.BindSourceCheck{Root: filepath.Dir(p.RunFilesHostDir), Path: p.RunFilesHostDir, Identity: p.RunFilesGrant})
				}
			case !caps.SupportsReadBackDrain:
				// No host filesystem to bind the path with and no drain to
				// bring its content back (noop runs its commands on the
				// host): storage laid here would be a directory nothing
				// collects, and the variable a promise about it — #815's
				// defect, on the next driver that inherits the emptyDir
				// without the drain. Nothing is laid, named or declared.
				if logger != nil {
					logger.Warn("runtime: sandbox: run-files path %s left unserved — the %s driver neither binds a host directory nor drains a read-back path; %s is not set and nothing is collected, so the artifact-files panel stays empty for this run", target, driver.Name(), runFilesEnvVar)
				}
			default:
				// Storage the driver keeps: an emptyDir at the declared
				// path. It carries NO sizeLimit: a kubelet evicts the WHOLE
				// pod when an emptyDir's usage passes its sizeLimit — the
				// run would die mid-flight, no drain, no workspace export,
				// un-pushed work gone — where the read-back contract's cap
				// (ADR-143) is the drain's meter on the host, which drops
				// the member over the figure and keeps the rest
				// (sandbox.ReadBackCapFor). The node's ephemeral storage is
				// the cluster's to bound, as for everything else the pod
				// writes. Kept by dropUnsupportedHostBinds (it is not a
				// host bind), so the variable naming it survives.
				//
				// Asked of the mounts this driver keeps — host binds are
				// dropped at finalizeMountsForDriver, so they serve nothing
				// here — which of them, if any, is the path's storage
				// (runFilesPodStorage): the bot's own writable mount AT the
				// path is, and a second volumeMount at one mountPath is a
				// pod the API server refuses; a mount above the path is
				// not, and the emptyDir is laid at the path beneath it; a
				// read-only one leaves the path unserved.
				kept := make([]string, 0, len(spec.Mounts))
				for _, m := range spec.Mounts {
					if !mountIsHostBind(m) {
						kept = append(kept, m)
					}
				}
				bots, unserved := runFilesPodStorage(kept, target)
				switch {
				case unserved != "":
					// No storage a tool could write: nothing is declared,
					// named or drained — the variable would be a promise
					// about a directory no tool can fill (#815's defect),
					// and the drain would collect the mount's own content
					// as the run's files.
					if logger != nil {
						logger.Warn("runtime: sandbox: run-files path %s left unserved — %s; %s is not set and nothing is drained, so the artifact-files panel stays empty for this run", target, unserved, runFilesEnvVar)
					}
				case bots != "":
					servingMount = bots
					runFilesContainerPath = target
				default:
					servingMount = "type=emptydir,target=" + target
					spec.Mounts = append(spec.Mounts, servingMount)
					runFilesContainerPath = target
				}
			}
			if runFilesContainerPath != "" {
				// Tool scripts find the path via $ITERION_ARTIFACT_FILES_DIR
				// so recipe authors don't have to hard-code container paths.
				// The runtime's value wins where the mount is real: the
				// read-back drain collects that directory and no other, so
				// a bot's own value would send files where nothing collects
				// them. The promise is withdrawn with the mount when the
				// driver drops host binds (finalizeMountsForDriver).
				if spec.Env == nil {
					spec.Env = map[string]string{}
				}
				botRunFilesDir = spec.Env[runFilesEnvVar]
				spec.Env[runFilesEnvVar] = runFilesContainerPath
				spec.ReadBackPaths = append(spec.ReadBackPaths, target)
				// The dir's cap is the serving mount's to name: a bot that
				// serves the path with its own sized emptyDir chose the
				// figure, and the drain meters on it — never cut down to
				// the default behind the author's back. Asked of the mounts
				// the pod keeps, never of a host bind the driver drops.
				readBackDirs = append(readBackDirs, sandbox.ReadBackDir{
					ContainerPath: target,
					HostDir:       p.RunFilesHostDir,
					RootOpener:    p.RunFilesGrant,
					CapBytes: sandbox.ReadBackCapFor(servingMount, func(format string, args ...any) {
						if logger != nil {
							logger.Warn(format, args...)
						}
					}),
				})
			}
		} else if p.RunFilesGrant != nil {
			return nil, fmt.Errorf("runtime: retained run-files directory unavailable: %w", statErr)
		} else if !errors.Is(statErr, fs.ErrNotExist) && logger != nil {
			// Same report addOptionalBindMount gives its optional mounts.
			logger.Warn("runtime: sandbox run-files host dir %s: %v — skipping mount", p.RunFilesHostDir, statErr)
		}
	}
	// Tool scripts find the canonical tree-noise pathspecs via
	// $ITERION_TREE_NOISE (pkg/treenoise) so a scope gate filters the tree
	// with the engine's list, not its own literal (#1464).
	seedTreeNoiseEnv(spec)
	seedDefaultLocale(spec)
	// The bundle is a host bind and nothing else: a driver with no host
	// filesystem would have it dropped below, leaving every promise made
	// on it — the devbox prologue's staged copy first — naming a path the
	// container never had. Not declaring it is what makes the promises
	// downstream honest: applyDevboxProvisioning sees no container path
	// and REPORTS the bot source as declined instead of baking a snippet
	// that fails soft.
	bundleContainerPath := ""
	if caps.SupportsHostBindMounts {
		bundleContainerPath = addOptionalBindMount(spec, p.BundleHostDir, p.BundleContainerPath, "/run/iterion/bundle", "bundle", true, logger)
	}
	// #2069: the host-config guard shadows the host configuration a
	// host_state auto-bind (or the worktree .git bind) would otherwise hand
	// the sandboxed agent read-WRITE — per-run copies and read-only
	// overlays. Only a driver with a shared host filesystem has anything to
	// guard; a nil guard (kubernetes, or ITERION_SANDBOX_HOST_STATE_GUARD=off)
	// leaves every mount as it was. The .git shadows are applied inside
	// applyHostStateMounts (via p.WorktreeGitDir) so every shadowed path
	// rides the one sandbox_host_state_mounted audit event — while the .git
	// bind itself stays BELOW, out of the HOME-tmpfs layering: a tmpfs laid
	// at a bind's own destination shadows the bind in either argument order
	// (measured, docker 29), so the .git tree must never feed
	// homeNestedBindParents.
	hostGuard := newHostConfigGuard(logger)
	if !caps.SupportsHostBindMounts {
		hostGuard = nil
	}
	// The copies are per-RUN state staged on the host: a dir holding
	// ~/.claude.json (the account's userID), ~/.gitconfig and
	// ~/.codex/config.toml. Armed here, the moment the guard exists, and
	// disarmed at the single point where the live sandbox takes ownership of
	// the teardown — so every return in between carries them away, errors
	// and non-errors alike (the noop driver's early return staged copies no
	// container ever mounted). Enumerating the returns instead is what left
	// three of them leaking.
	hostGuardAdopted := false
	defer func() {
		if !hostGuardAdopted {
			hostGuard.cleanup()
		}
	}()
	sharedStateDir, err := applyHostStateMounts(spec, p.Workflow, p, hostGuard, emitEvent, logger)
	if err != nil {
		// The workspace bind source failed the plan-time ask: not the tree
		// the engine laid. Refusing the run here is the only honest
		// posture — unlike the scratch there is no cold skip for a
		// workspace, and the border re-ask would refuse the same source
		// after the pull and the build.
		return nil, fmt.Errorf("runtime: sandbox: %w", err)
	}
	// Back ${PROJECT_SCRATCH_DIR} with a host dir so a parent and its
	// sub-bot children — separate runs in separate containers — can hand
	// work to each other through it. AFTER applyHostStateMounts because it
	// is the call that resolves spec.HostState, and `host_state: none` must
	// suppress this bind like every other ~/.iterion one.
	scratchHostDir := applyScratchMount(spec, p.RepoRoot, p.WorkspacePath, caps.SupportsHostBindMounts, emitEvent, logger)
	if !caps.SupportsHostBindMounts {
		// Same rule as attachmentsDir below: a path that was never bind-mounted
		// names a host location the container cannot read, and a backend that
		// trusted it would write its state — including a permission-gate
		// extension — somewhere the run cannot see.
		sharedStateDir = ""
	}
	// Devbox provisioning (bot's bundle devbox.json + target repo's) runs
	// after both: it needs the bundle mount's resolved container path, and
	// it reads spec.WorkspaceFolder, which applyHostStateMounts may have
	// just defaulted. Gated on SupportsPostCreate — a driver with no
	// post-create hook has nothing to install into (noop has no container).
	if caps.SupportsPostCreate {
		applyDevboxProvisioning(spec, p, bundleContainerPath, emitEvent, logger)
	}
	// Host-convenience bind mounts — the claw/rtk runner binaries and the
	// worktree .git — require a driver with a shared host filesystem. On
	// kubernetes (SupportsHostBindMounts=false) type=bind is rejected at
	// translateMounts; there the iterion/rtk binaries are baked into the
	// sandbox image instead (see sandbox/*/Dockerfile). The .git bind stays
	// HERE, after applyHostStateMounts: it must not feed the HOME-tmpfs
	// layering (a tmpfs at a bind's destination shadows the bind), and its
	// #2069 shadows were already applied there.
	if caps.SupportsHostBindMounts {
		addClawBinaryMount(spec, p.Workflow, p.EffectiveBackend)
		addRewriterMounts(spec)
		addWorktreeGitMount(spec, p.WorktreeGitDir, logger, p.Trust)
	}
	if err := addSecretFileMounts(ctx, spec, p.Workflow, p.SecretVars); err != nil {
		return nil, err
	}

	// Drop any host bind mount the selected driver can't honour. Runs AFTER all
	// mounts are configured so it catches BOTH a bot's `sandbox.mounts:` (e.g. a
	// ~/.claude OAuth mount authored for docker) AND the runtime's own optional
	// host binds (bundle / attachments / run-files). A driver with no host
	// filesystem (kubernetes: SupportsHostBindMounts=false) would otherwise
	// hard-fail manifest building on type=bind; instead we warn and drop, and the
	// sandboxed agent falls back to env creds + the workspace mount (skills are
	// mirrored into <workspace>/.claude). type=secret/pvc/configmap pass through;
	// docker keeps everything (the capability is true there).
	var dropped droppedBinds
	attachmentsDir, dropped = finalizeMountsForDriver(spec, caps, attachmentsDir, botRunFilesDir, logger)
	// Said once below, after the seed decision: a target a seed carries is
	// not a target the container never had.
	sayDropped := func() {
		if !dropped.empty() {
			_ = emitEvent(store.EventSandboxHostBindsDropped, dropped.payload(driver.Name()))
		}
	}
	// The attachments are the one dropped bind nothing stands in for: a
	// withdrawn variable sends a tool to a temp dir, a declined bundle
	// provisions nothing, but a file the operator attached that no node can
	// open is a run that goes on without what it was given. A run that holds
	// attachments is refused here — typed, on its own stream, before any
	// node — when the driver can neither bind their directory nor copy it in.
	var seeds []sandbox.SeedDir
	if attachmentsDir == "" && !caps.SupportsHostBindMounts {
		if names := attachmentNamesIn(p.AttachmentsHostDir); len(names) > 0 && caps.SupportsHostDirCopy {
			// No bind, but a copy: the driver seeds the directory at the same
			// container path a bind would have served, and the path handed to
			// nodes is that path — a fact once Start lands it, like a bind.
			target := p.AttachmentsContainerPath
			if target == "" {
				target = attachmentsContainerPath
			}
			seeds = append(seeds, sandbox.SeedDir{HostDir: p.AttachmentsHostDir, ContainerPath: target, ReadOnly: true})
			attachmentsDir = target
			dropped = dropped.carry(target)
			sayDropped()
			_ = emitEvent(store.EventSandboxAttachmentsCopied, map[string]any{
				"driver":      driver.Name(),
				"target":      target,
				"attachments": names,
			})
		} else if len(names) > 0 {
			sayDropped()
			refusal := attachmentsUndeliverable(driver.Name(), names)
			_ = emitEvent(store.EventSandboxSkipped, map[string]any{
				"mode":        string(spec.Mode),
				"source":      source,
				"reason":      refusal.Message,
				"refused":     true,
				"error_code":  string(refusal.Code),
				"driver":      driver.Name(),
				"attachments": names,
			})
			if logger != nil {
				logger.Warn("runtime: sandbox refused [%s]: %s (run %s)", refusal.Code, refusal.Message, p.RunID)
			}
			return nil, refusal
		} else {
			sayDropped()
		}
	} else {
		sayDropped()
	}

	// Phase 4 V1: claw nodes are forwarded to the iterion-claw-runner
	// sub-process inside the container so their tool calls (Bash, file
	// edits) execute inside the sandbox. Surface the routing decision
	// so operators can audit it and opt out by setting `backend:` on
	// the affected nodes.
	if p.Workflow != nil && containsClawNode(p.Workflow, p.EffectiveBackend) {
		_ = emitEvent(store.EventSandboxClawRoutedViaRunner, map[string]any{
			"reason":         "claw nodes will run via iterion-claw-runner inside the container",
			"limitations_v1": "MCP tools and ask_user run on the launcher, proxied over the runner channel: a stdio MCP server starts on the launcher, only the operator's servers start for a sandboxed run, and interaction: async is refused — see docs/sandbox.md",
		})
	}

	if driver.Name() == "noop" {
		if len(spec.SecretFiles) > 0 {
			return nil, fmt.Errorf("runtime: sandbox: file secrets require a real sandbox driver; noop cannot mount secret files")
		}
		return startNoopSandbox(ctx, driver, spec, source, p.RunID, p.FriendlyName, p.WorkspacePath, emitEvent)
	}

	// Claude forfait delivery (ADR-082 Phase 3 blocker 3): when the run's
	// credentials carry a materialised Claude Code OAuth file, ship it into
	// the sandbox on the ADR-070 file-secret channel so in-pod claude auth
	// has a real credentials file instead of hanging on the per-spawn env
	// token alone. After the sandbox starts, seedClaudeConfigDir below
	// copies it into the writable CLAUDE_CONFIG_DIR the delegate points the
	// CLI at. Added past the noop gate — a real driver is required to mount.
	// The fork lane's floor (ADR-162 decision 7): an untrusted run's
	// container holds no credential value. The forfaits are OAuth
	// credentials — a file and a refresh flow, not a header token toward
	// one host — which the egress proxy cannot hold; the credential
	// admission refuses the legs that would spend them typed, and the
	// delivery never mounts them. A trusted run keeps today's delivery.
	var claudeOAuthMounted, codexOAuthMounted bool
	if p.Trust.Trusted() {
		claudeOAuthMounted, err = addClaudeOAuthSecretFile(ctx, spec)
		if err != nil {
			return nil, fmt.Errorf("runtime: sandbox: claude forfait delivery: %w", err)
		}
		// Same for a resolved ChatGPT forfait, so a sandboxed claw/codex
		// node authenticates as the RUN rather than as the pod.
		codexOAuthMounted, err = addCodexOAuthSecretFile(ctx, spec)
		if err != nil {
			return nil, fmt.Errorf("runtime: sandbox: chatgpt forfait delivery: %w", err)
		}
	}
	// The forfait config dirs are seeded AFTER the container starts (below),
	// but their paths are constants: advertise them on the container env now
	// so every exec — a tool node, a devbox script, a scanner that shells out
	// to `claude` or `codex` — authenticates as the run, not only the
	// claude_code/claw delegate spawns that set the variables themselves.
	//
	// One window follows from that order and is stated rather than hidden:
	// a devcontainer `postCreateCommand` runs inside driver.Start, i.e.
	// BEFORE the seeding, so a post_create that itself shells out to
	// `claude`/`codex` sees the variable pointing at a dir that is not
	// populated yet. No bot in the catalogue does (the only post_create
	// enables corepack and makes cache dirs); a TARGET repo's devcontainer
	// could. Closing it means delivering the config at container CREATION,
	// not after start — a change to the secret-file path, not to this line.
	exportForfaitConfigDirs(spec, p.Logger, claudeOAuthMounted, codexOAuthMounted)

	// Optionally start the network proxy — the spec's resolved policy
	// decides: open starts nothing, allowlist/denylist enforce through
	// the host-side CONNECT proxy. A repo-defined sandbox whose
	// workflow named no network base of its own was already completed
	// to the iterion-default allowlist at resolution time
	// (fuseDevcontainerSpec).
	// The run's own gateway credential names the host its proxy pins
	// strictly — read once here, where the ctx lives; the proxy start has
	// no credential access.
	runGatewayHost := ""
	var secretEgressHosts []string
	if creds, ok := secrets.CredentialsFromContext(ctx); ok {
		if _, baseURL, gerr := creds.GatewayCredentialForRoute(secrets.ProviderOpenAICompatible); gerr == nil && baseURL != "" {
			runGatewayHost = (compatgw.Config{BaseURL: baseURL}).Host()
			if err := refuseRunGatewayAlias(runGatewayHost); err != nil {
				return nil, err
			}
		}
		secretEgressHosts = secretEgressHostCandidates(creds.GenericHosts, logger)
	}
	// ADR-162 decision 7 — the fork lane's egress floor: the credential's
	// own host is the proxy's WHOLE allowlist. nil hands the trusted lane
	// to startNetworkProxy unchanged; a fork run passes its crossing
	// table's hosts (never nil — an untrusted run no credential names a
	// host for starts under an allowlist that refuses every dial, fail
	// closed). The bound secrets' hosts (secretEgressHosts above) stay a
	// separate, additive opening: the operator bound them, and a fork's
	// review reads the forge it reviews the same way a trusted one does.
	var forkEgressHosts []string
	if !p.Trust.Trusted() {
		forkEgressHosts = credentialCrossingEgressHosts(ctx)
	}
	proxy, proxyEndpoint, proxyCACert, err := startNetworkProxy(spec, driver, p.RunID, rewriter, emitEvent, logger, runGatewayHost, secretEgressHosts, forkEgressHosts)
	if err != nil {
		return nil, fmt.Errorf("runtime: sandbox: network proxy: %w", err)
	}

	// Per-run MCP listener intents, decided BEFORE the container starts:
	// the listeners themselves bind after Driver.Start (they need the
	// live driver gateway), but the container's ability to RESOLVE their
	// advertised host (host.docker.internal on docker/podman) is settled
	// at `docker run` time — so the driver must know now that an
	// endpoint will be advertised, proxy or no proxy (the default
	// network: open starts none).
	wantsBoardListener := p.BoardMCPHandler != nil && workflowHasHostCapability(p.Workflow, p.Trust)
	wantsAskUserListener := workflowHasInteractiveNode(p.Workflow)

	// ADR-162 decision 7 — the untrusted run's per-run policy names
	// EXACTLY the proxy's port and the run's own listener ports, so an
	// interactive workflow's ask-user listener binds BEFORE the driver
	// writes that policy (kubernetes advertises the downward-API pod IP):
	// its port must exist when Driver.Start renders the NetworkPolicy,
	// not after. A trusted run keeps today's order — the listener binds
	// once the live sandbox exists. The pre-bound listener is the active
	// sandbox's to own from the moment below; until then one defer shuts
	// it down on every path out of here (the mirror of the host guard's
	// adoption flag).
	var preboundAskUser *http.Server
	preboundAskUserEndpoint, preboundAskUserToken := "", ""
	if !p.Trust.Trusted() && wantsAskUserListener {
		token, terr := askusermcp.NewRunToken()
		if terr != nil {
			if logger != nil {
				logger.Warn("runtime: sandbox: ask-user MCP token mint failed (native ask_user disabled for this run): %v", terr)
			}
		} else {
			endpoint, srv, aerr := startSandboxMCPListener(driver, askusermcp.Handler(askusermcp.DefaultPath, token), askusermcp.DefaultPath)
			if aerr != nil {
				if logger != nil {
					logger.Warn("runtime: sandbox: ask-user MCP listener failed to start (native ask_user disabled for this run): %v", aerr)
				}
			} else {
				preboundAskUser, preboundAskUserEndpoint, preboundAskUserToken = srv, endpoint, token
			}
		}
	}
	preboundAskUserAdopted := false
	defer func() {
		if preboundAskUser != nil && !preboundAskUserAdopted {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = preboundAskUser.Shutdown(shutdownCtx)
		}
	}()

	info := sandbox.RunInfo{
		RunID:              p.RunID,
		FriendlyName:       p.FriendlyName,
		WorkspacePath:      p.WorkspacePath,
		ProxyEndpoint:      proxyEndpoint,
		ProxyCACert:        proxyCACert,
		MaxDurationSeconds: workflowMaxDurationSeconds(p.Workflow),
		HostGatewayAlias:   wantsBoardListener || wantsAskUserListener,
		SeedDirs:           seeds,
		// The drain manifest mirrors the declaration: the container path
		// the runtime named and the run file store's scratch dir it will
		// land in. Every driver whose declared-path storage survived
		// receives it — a bind-mount one too, though nothing there reads
		// the manifest: the declared path already lives on the host
		// through its bind, and only a WorkspaceExporter's drain consumes
		// the entries (ADR-143).
		ReadBackDirs: readBackDirs,
		UntrustedRun: !p.Trust.Trusted(),
	}
	if info.UntrustedRun {
		// The policy's port scope: the proxy's port, then the ask-user
		// listener's when one is pre-bound. Every listener the untrusted
		// run may reach on the runner pod is named here — above a runner
		// concurrency of one, another run's listener sits on a port this
		// list does not carry and the policy refuses it.
		info.RunnerEgressPorts = []int{}
		if port, ok := portOfListenerEndpoint(proxyEndpoint); ok {
			info.RunnerEgressPorts = append(info.RunnerEgressPorts, port)
		}
		if port, ok := portOfListenerEndpoint(preboundAskUserEndpoint); ok {
			info.RunnerEgressPorts = append(info.RunnerEgressPorts, port)
		}
		// The probe's direct-dial targets: the credential's own hosts,
		// the fork lane's whole allowlist — served through the proxy,
		// refused directly.
		info.EgressAllowlistHosts = forkEgressHosts
	}

	prepared, err := driver.Prepare(ctx, *spec)
	if err != nil {
		if proxy != nil {
			_ = proxy.Shutdown(ctx)
		}
		return nil, fmt.Errorf("runtime: sandbox: prepare: %w", err)
	}

	prepared, err = buildSandboxImageIfRequested(ctx, driver, prepared, spec, info, emitEvent)
	if err != nil {
		if proxy != nil {
			_ = proxy.Shutdown(ctx)
		}
		return nil, err
	}

	// The image is now LOCAL — pulled by Prepare, or built just above — so
	// this is the first point its baked-in `ENV` can be read, and the last
	// before a process sees it. The container starts THROUGH the screen:
	// it neutralises the credential and routing names a
	// repository-authored image contributes below the devcontainer env
	// seam, starts the amended spec, and reports what the image planted
	// from the container that actually started (#2317). Its findings reach
	// the operator twice: the run's log, and the
	// `sandbox_image_env_planted` event the studio and a bug report read.
	//
	// CLOSED by default: a neutralisation the class decided on and the
	// driver refused is a planted credential about to ride into the
	// container, so the boot stops with the names on it rather than
	// starting under a guard that did not take (ARB-119) — the typed
	// refusal in the chain is what tells that apart from a Start that
	// failed on its own, and the event is out either way.
	run, prepared, err := startScreenedSandbox(ctx, driver, prepared, info, logger, emitEvent, p.RunID)
	if err != nil {
		if proxy != nil {
			_ = proxy.Shutdown(ctx)
		}
		var refused *ImageEnvNeutralisationRefusedError
		if errors.As(err, &refused) {
			return nil, &RuntimeError{
				Code:    ErrCodeCapabilityUnsupported,
				Message: "sandbox: the image's planted credential and routing env could not be neutralised",
				Hint:    "rebuild the image without those variables in its `ENV`, or name the ones the operator wants through with " + EnvSandboxImageEnvAllow + " (host-side, exact names — docs/sandbox.md, « the env an IMAGE bakes in »)",
				Cause:   err,
			}
		}
		var probe *sandbox.NetworkFloorProbeError
		if errors.As(err, &probe) {
			message := fmt.Sprintf("untrusted (fork-lane) run refused before its sandbox started: %v", probe)
			hint := "the cluster's CNI does not enforce the per-run NetworkPolicy (kind's kindnetd does not) — run the fork lane on a cluster whose CNI enforces NetworkPolicy (Calico, Cilium, weave-net, kube-router)"
			if probe.Unproven {
				hint = "the start probe could not prove the network floor — " + probe.Detail + "; the fork lane needs an image that can dial (bash+timeout or nc) on a NetworkPolicy-enforcing CNI"
			}
			return nil, &RuntimeError{
				Code:    ErrCodeSandboxNetworkRefused,
				Message: message,
				Hint:    hint,
				Cause:   err,
			}
		}
		return nil, fmt.Errorf("runtime: sandbox: start: %w", err)
	}
	emitSandboxStarted(prepared, spec, driver.Name(), source, schedulingSummary(driver), emitEvent)

	active := &activeSandbox{
		run:             run,
		proxy:           proxy,
		workspaceFolder: spec.WorkspaceFolder,
		attachmentsDir:  attachmentsDir,
		sharedStateDir:  sharedStateDir,
		scratchHostDir:  scratchHostDir,
		credentialHome:  placement.Home,
		// The #2069 copies die with the sandbox: its teardown removes the
		// per-run scratch they were staged in.
		hostGuardCleanup: hostGuard.cleanup,
	}
	// The ONE transfer of ownership: from here on the live sandbox's
	// teardown removes the copies (active.shutdown, which the error paths
	// below also call), so the armed defer stands down.
	hostGuardAdopted = true
	// The pre-bound ask-user listener joins the active sandbox the same
	// way: its teardown (and every error path below) shuts it down, so
	// the defer above stands down with this flag.
	if preboundAskUser != nil {
		active.askUserEndpoint = preboundAskUserEndpoint
		active.askUserToken = preboundAskUserToken
		active.askUserListener = preboundAskUser
		preboundAskUserAdopted = true
	}

	// Second half of the Claude forfait delivery: copy the read-only mount
	// into the writable CLAUDE_CONFIG_DIR the claude_code delegate points
	// sandboxed CLI spawns at. Hard error — the run resolved a forfait, so
	// a failed seed must stop the boot, not resurface as an auth failure
	// hours into the workflow.
	if claudeOAuthMounted {
		if err := seedClaudeConfigDir(ctx, run); err != nil {
			active.shutdown(ctx, logger)
			return nil, err
		}
		if logger != nil {
			logger.Info("runtime: sandbox: claude forfait credentials delivered (CLAUDE_CONFIG_DIR=%s)", secrets.ClaudeCodeSandboxConfigDir)
		}
	}
	if codexOAuthMounted {
		if err := seedCodexConfigDir(ctx, run); err != nil {
			active.shutdown(ctx, logger)
			return nil, err
		}
		if logger != nil {
			logger.Info("runtime: sandbox: chatgpt forfait credentials delivered (CODEX_HOME=%s)", secrets.CodexSandboxConfigDir)
		}
	}

	// C082: when the server supplies its dedicated host-MCP handler and a
	// board/runs-capability node exists, start one gateway-reachable listener.
	// Non-fatal: a failure disables those host tools rather than the run.
	if wantsBoardListener {
		endpoint, srv, berr := startSandboxMCPListener(driver, p.BoardMCPHandler, "/api/v1/mcp/board")
		if berr != nil {
			if logger != nil {
				logger.Warn("runtime: sandbox: host MCP listener failed to start (board/runs tools disabled for this run): %v", berr)
			}
		} else {
			active.boardEndpoint = endpoint
			if p.BoardMCPConnectors {
				active.connectorEndpoint = connectorEndpointFor(endpoint, "/api/v1/mcp/board")
			}
			active.boardListener = srv
			if logger != nil {
				logger.Info("sandbox: host MCP listener on %s (sandboxed board/runs tools enabled)", endpoint)
			}
		}
	}

	// ADR-082 Phase 3: when the workflow has interactive LLM nodes, bind a
	// per-run ask-user MCP listener so sandboxed claude_code keeps the
	// native ask_user / ask_user_async / await_answers tools (the stdio
	// __mcp-ask-user subcommand is unreachable in-container). The
	// interaction semantics stay host-side (delegate PreToolUse hooks +
	// the interaction store); the listener only serves the MCP tool
	// surface, authenticated by a per-run bearer token. Non-fatal on
	// failure: the delegate then disables the tools per node with a loud
	// warning (the [INTERACTION PROTOCOL] JSON fallback still applies).
	// An untrusted run's listener was pre-bound above, before the driver
	// wrote the policy that names its port.
	if wantsAskUserListener && active.askUserListener == nil {
		token, terr := askusermcp.NewRunToken()
		if terr != nil {
			if logger != nil {
				logger.Warn("runtime: sandbox: ask-user MCP token mint failed (native ask_user disabled for this run): %v", terr)
			}
		} else {
			endpoint, srv, aerr := startSandboxMCPListener(driver, askusermcp.Handler(askusermcp.DefaultPath, token), askusermcp.DefaultPath)
			if aerr != nil {
				if logger != nil {
					logger.Warn("runtime: sandbox: ask-user MCP listener failed to start (native ask_user disabled for this run): %v", aerr)
				}
			} else {
				active.askUserEndpoint = endpoint
				active.askUserToken = token
				active.askUserListener = srv
				if logger != nil {
					logger.Info("sandbox: ask-user MCP listener on %s (sandboxed ask_user enabled)", endpoint)
				}
			}
		}
	}
	return active, nil
}

// workflowHasInteractiveNode reports whether any LLM (agent/judge) node
// resolves to a non-none interaction mode — the gate for binding the
// per-run ask-user MCP listener next to a sandbox (ADR-082 Phase 3).
// Human nodes pause in the runtime (no MCP transport involved), so only
// LLM nodes count. The workflow-level `interaction:` default is already
// folded into each node's Interaction field at compile time.
func workflowHasInteractiveNode(wf *ir.Workflow) bool {
	if wf == nil {
		return false
	}
	for _, n := range wf.Nodes {
		if ln, ok := n.(ir.LLMNode); ok && ln.GetInteractionFields().Interaction != ir.InteractionNone {
			return true
		}
	}
	return false
}

// hostSecretService is the service of a run on the host: no sandbox, no
// proxy, `agent` through claude_code or in-process claw.
func (p SandboxParams) hostSecretService() secretSinkService {
	return secretSinkService{simulation: p.Simulation, held: p.SecretHeld}
}

// secretHolder is the structural view of the executor's guard the launch
// gate reads: whether a declared secret resolved to something this run
// carries. ClawExecutor implements it.
type secretHolder interface {
	HoldsSecret(name string) bool
}

// secretHeld returns the executor's answer to "does this run hold the
// declared secret", or nil when the executor keeps no guard.
func (e *Engine) secretHeld() func(string) bool {
	h, ok := e.executor.(secretHolder)
	if !ok {
		return nil
	}
	return h.HoldsSecret
}

// secretEgressRewriter is the structural view of the executor's secret
// guard that drives the proxy's TLS-inspection mode (Layer 2).
// ClawExecutor implements it; defining it here keeps the runtime
// decoupled from pkg/backend/secretguard.
type secretEgressRewriter interface {
	MaterializeForHostWithin(s, host string, limit int) (string, bool)
	ExfiltratesTo(s, host string) bool
	SecretsInspectActive() bool
}

// resolveSecretRewriter returns the egress rewriter for the sandbox
// proxy's TLS-inspection mode, or nil to keep the proxy a transparent
// tunnel. Inspection is ON by default whenever the run carries known
// secrets; ITERION_SANDBOX_TLS_INSPECT=off disables it — the escape
// hatch for a client that genuinely pins or a broken trust-store
// injection (degrades gracefully to Layer 1 placeholders + Layer 0
// redaction + the network allowlist).
func (e *Engine) resolveSecretRewriter() netproxy.SecretRewriter {
	if !sandboxTLSInspectEnabled() {
		return nil
	}
	rw, ok := e.executor.(secretEgressRewriter)
	if !ok || !rw.SecretsInspectActive() {
		return nil
	}
	return rw
}

// sandboxModelHosts reads ITERION_SANDBOX_MODEL_HOSTS: the OPERATOR's own
// model gateways (comma- or space-separated, in the network rules' syntax),
// whose request bodies the inspecting proxy leaves in placeholder form like
// a provider's. netproxy.New refuses an entry that is not a host pattern.
//
// The operator's: read through [isolationenv] like every other name that can
// lower a run's isolation, because this one decides which hosts get
// PLACEHOLDERS and which get the run's real secrets substituted into their
// request bodies — a `!` exclusion of the repository's own gateway is enough.
// A planted value is ignored, and the built-in model detection decides alone.
func sandboxModelHosts(logger *iterlog.Logger) []string {
	value, planted := isolationenv.Value(isolationenv.ModelHosts)
	if planted && logger != nil {
		logger.Warn("runtime: %s — the egress proxy keeps its built-in model-host detection", isolationenv.PlantedWarning(isolationenv.ModelHosts))
	}
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
}

// secretEgressHostCandidates unions the AllowedHosts of every generic
// secret the run sealed (a bot-secret binding's egress lock — the forge
// host of the repo's connection among them) into sandbox network rule
// candidates. An entry that is no host pattern is dropped with a warning
// naming its secret: the run keeps no egress to it — fail closed — and
// the operator sees the value to fix.
func secretEgressHostCandidates(hosts map[string][]string, logger *iterlog.Logger) []string {
	if len(hosts) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(hosts))
	out := make([]string, 0, len(hosts))
	for name, list := range hosts {
		for _, raw := range list {
			host := strings.TrimSpace(raw)
			if host == "" || seen[host] {
				continue
			}
			if _, err := netproxy.Compile(netproxy.ModeAllowlist, []string{host}); err != nil {
				if logger != nil {
					logger.Warn("runtime: sandbox: secret %q carries an egress host %q that is no host pattern — dropped, the run keeps no egress to it (%v)", name, host, err)
				}
				continue
			}
			seen[host] = true
			out = append(out, host)
		}
	}
	sort.Strings(out)
	return out
}

// refuseRunGatewayAlias refuses a credential whose gateway host is the
// engine-owned alias in ANY spelling: the dial rewrites casings and a root
// dot away before its own local-destination guard, so the alias's road to
// the host's loopback — sanctioned for the per-run MCP listeners — would be
// opened to a credential that named it, the pin never consulted.
func refuseRunGatewayAlias(host string) error {
	if netproxy.CanonicalHost(host) == "host.docker.internal" {
		return fmt.Errorf("runtime: sandbox: the run's gateway credential names %s — the alias is the engine's own road to the host, never a credential's endpoint", host)
	}
	return nil
}

// gatewayPin is the run's proxy's PinSource: the host of the
// OpenAI-compatible gateway the environment serves (OPENAI_COMPATIBLE_BASE_URL)
// — "" when it serves none, or names one no request reaches — and whether
// ITERION_LLM_ENDPOINT_ALLOW_PRIVATE=1 admits a private answer for it.
func gatewayPin() (host string, allowPrivate bool) {
	allowPrivate = secrets.LLMEndpointAllowPrivate()
	gw, err := compatgw.FromEnv(os.Getenv)
	if err != nil {
		return "", allowPrivate
	}
	return gw.Host(), allowPrivate
}

// sandboxInspectMaxBody reads ITERION_SANDBOX_INSPECT_MAX_BODY: the bound of
// the request body the egress proxy holds to inspect — a byte count, or one
// with a KiB/MiB/GiB suffix (e.g. 256MiB). Unset is 0, the proxy's default
// (64 MiB); a value that is no positive size fails the run's start.
func sandboxInspectMaxBody() (int64, error) {
	raw := strings.TrimSpace(os.Getenv("ITERION_SANDBOX_INSPECT_MAX_BODY"))
	if raw == "" {
		return 0, nil
	}
	num, mult := raw, int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"B", 1}} {
		if len(raw) > len(u.suffix) && strings.EqualFold(raw[len(raw)-len(u.suffix):], u.suffix) {
			num, mult = strings.TrimSpace(raw[:len(raw)-len(u.suffix)]), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("ITERION_SANDBOX_INSPECT_MAX_BODY=%q: want a positive byte count (e.g. 268435456 or 256MiB)", raw)
	}
	return n * mult, nil
}

// sandboxTLSInspectEnabled reports the ITERION_SANDBOX_TLS_INSPECT
// kill-switch state (default on).
func sandboxTLSInspectEnabled() bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv("ITERION_SANDBOX_TLS_INSPECT"))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// startNetworkProxy compiles the spec's network policy (with sensible
// defaults) and binds an HTTP CONNECT proxy on 127.0.0.1:0. Returns
// (nil, "", nil, nil) when policy mode is "open" and no secret
// inspection is requested — no proxy is needed.
//
// The returned endpoint is the URL the container should set as
// HTTPS_PROXY / HTTP_PROXY. On Linux containers we use the docker
// host-gateway alias so the container can reach the proxy on the
// host's loopback interface; on Docker Desktop (macOS/Windows)
// `host.docker.internal` is the canonical name.
func startNetworkProxy(
	spec *sandbox.Spec,
	driver sandbox.Driver,
	runID string,
	rewriter netproxy.SecretRewriter,
	emitEvent func(store.EventType, map[string]any) error,
	logger *iterlog.Logger,
	runGatewayHost string,
	secretEgressHosts []string,
	forkEgressHosts []string,
) (*netproxy.Proxy, string, []byte, error) {
	mode, rules, err := ResolveNetworkPolicy(spec)
	if err != nil {
		return nil, "", nil, err
	}

	// ADR-162 decision 7 — the fork lane's egress floor. An untrusted
	// run's only route out is this proxy, and the credential's own host
	// is its WHOLE allowlist: no preset (iterion-default would admit the
	// code hosts, the registries and **.googleapis.com — exactly the
	// exfiltration roads a fork's diff must not gain) and no rule the
	// workflow declares (the workflow is the untrusted artifact itself).
	// forkEgressHosts is nil on the trusted lane; non-nil — empty counts —
	// REPLACES the spec's policy before anything below reads it, so a
	// workflow block naming `mode: open` widens nothing either.
	if forkEgressHosts != nil {
		mode = netproxy.ModeAllowlist
		rules = append([]string{}, forkEgressHosts...)
	}

	// TLS inspection needs the driver to inject the per-run CA into the
	// container trust store; drivers advertise that via
	// Capabilities.SupportsTLSInspection. Where it's unsupported (noop),
	// enabling inspection would mint leaves the container can't
	// trust and break every TLS call — degrade to a transparent proxy
	// (Layer 1 + redaction + allowlist still apply). See docs/secrets.md.
	if rewriter != nil && !driver.Capabilities().SupportsTLSInspection {
		if logger != nil {
			logger.Warn("sandbox: TLS inspection unsupported on %q driver — disabling (Layer 1 + redaction + allowlist still apply)", driver.Name())
		}
		rewriter = nil
	}

	// With no host filtering AND no secret inspection there is nothing
	// for the proxy to do — keep the zero-overhead open path. A run
	// holding a gateway credential is the exception: the pin is that
	// credential's egress guard, and it needs the proxy running even
	// where the policy admits everything.
	if mode == netproxy.ModeOpen && rewriter == nil && runGatewayHost == "" {
		return nil, "", nil, nil
	}

	// Rules the credentials themselves carry, weakest position first: the
	// run's own gateway admits by an EXACT rule, the bound secrets' hosts
	// follow, and the spec's rules land last — a workflow `!` exclusion
	// stays the final word on any host (last match wins).
	//
	// The secret hosts are the DESIGN answer to a review that must read
	// the forge it reviews: a binding's AllowedHosts is its egress lock,
	// and a self-hosted forge appears in no preset — without this join the
	// forge-native ticket lookup dies at the proxy's CONNECT. Allowlist
	// mode only: a denylist would flip the entries to denials, and open
	// mode admits them already. An entry opens exactly the host its
	// credential names — never more.
	if mode == netproxy.ModeAllowlist && len(secretEgressHosts) > 0 {
		if logger != nil {
			logger.Info("runtime: sandbox: egress opens %d host(s) from the run's bound secrets: %s (run %s)", len(secretEgressHosts), strings.Join(secretEgressHosts, ", "), runID)
		}
	}
	// The gateway keeps its unconditional prepend (its pre-existing
	// semantics); the secret hosts join an ALLOWLIST only — in a denylist
	// the same entries would flip to denials, refusing the very host the
	// credential names.
	head := make([]string, 0, 1+len(secretEgressHosts))
	if runGatewayHost != "" {
		head = append(head, runGatewayHost)
	}
	if mode == netproxy.ModeAllowlist {
		head = append(head, secretEgressHosts...)
	}
	rules = append(head, rules...)

	policy, err := netproxy.Compile(mode, rules)
	if err != nil {
		return nil, "", nil, fmt.Errorf("compile policy: %w", err)
	}
	if runGatewayHost != "" && !policy.Allow(runGatewayHost) {
		_ = emitEvent(store.EventSandboxNetworkDefaulted, map[string]any{
			"kind":   "run_gateway_refused",
			"host":   runGatewayHost,
			"run_id": runID,
		})
		if logger != nil {
			logger.Warn("runtime: sandbox: the workflow's network rules refuse the run's gateway %s (run %s) — the credential's endpoint stays refused", runGatewayHost, runID)
		}
	}

	token, err := netproxy.NewToken()
	if err != nil {
		return nil, "", nil, fmt.Errorf("generate proxy token: %w", err)
	}

	bind, advertise, err := proxyAddressesForDriver(driver)
	if err != nil {
		return nil, "", nil, fmt.Errorf("driver proxy config: %w", err)
	}

	maxBody, err := sandboxInspectMaxBody()
	if err != nil {
		return nil, "", nil, err
	}
	opts := netproxy.Options{
		Policy:           policy,
		Token:            token,
		ModelHosts:       sandboxModelHosts(logger),
		MaxInspectedBody: maxBody,
		OnBlocked: func(host, reason string) {
			_ = emitEvent(store.EventNetworkBlocked, map[string]any{
				"host":   host,
				"reason": reason,
				"run_id": runID,
			})
			if logger != nil {
				logger.Warn("sandbox: network: blocked %s (%s)", host, reason)
			}
		},
	}
	// The gateway's name is pinned: the in-container runner checks the
	// gateway's address as it resolves the name, and the proxy, which makes
	// the connection, resolves it again through the same guard and dials
	// only what it validated — whichever client of the run reaches that
	// name. The environment is read when the proxy starts and at every
	// connection it makes, as each dispatch reads it to hand the runner its
	// gateway, and a gateway once pinned stays pinned: one an environment
	// reloaded mid-run names (the desktop's refresh) is pinned from the next
	// connection on. A gateway named and replaced again before any
	// connection is made through the proxy is not.
	// The run's own credential pins its gateway at the OPERATOR's
	// inherited strictness — the same answer the dial judges that URL
	// with; a planted hatch does not speak for the operator.
	if runGatewayHost != "" {
		opts.PinRunSource = func() (string, bool) { return runGatewayHost, secrets.LLMEndpointAllowPrivate() }
	}
	// One tunneled-egress event per run, at shutdown: the tally of
	// requests the policy admitted, host by host.
	opts.OnTunnelsDone = func(tally map[string]int) {
		_ = emitEvent(store.EventSandboxNetworkTunneled, map[string]any{
			"hosts":  tally,
			"run_id": runID,
		})
	}
	opts.PinSource = gatewayPin

	// TLS-inspection mode (Layer 2): mint a per-run CA so the proxy can
	// terminate TLS and rewrite the plaintext request (secret egress
	// substitution + DLP). The CA cert PEM is returned for the driver to
	// inject into the container trust stores.
	var caPEM []byte
	if rewriter != nil {
		ca, err := netproxy.NewEphemeralCA()
		if err != nil {
			return nil, "", nil, fmt.Errorf("egress inspection CA: %w", err)
		}
		opts.InspectCA = ca
		opts.Rewriter = rewriter
		caPEM = ca.CertPEM()
	}

	prx, err := netproxy.New(opts)
	if err != nil {
		return nil, "", nil, fmt.Errorf("new proxy: %w", err)
	}
	if err := prx.Start(bind); err != nil {
		return nil, "", nil, fmt.Errorf("start proxy: %w", err)
	}

	endpoint := prx.Endpoint(advertise)
	if logger != nil {
		logger.Info("sandbox: network proxy on %s advertised as %s (mode=%s, %d rules, inspect=%t)",
			prx.Addr(), advertise, mode, len(rules), rewriter != nil)
	}
	return prx, endpoint, caPEM, nil
}

// proxyAddressesForDriver consults the optional [sandbox.ProxyConfigurer]
// interface so each driver can override the proxy bind address and the
// hostname injected into containers. Drivers that don't implement it
// fall back to the docker-friendly defaults.
func proxyAddressesForDriver(d sandbox.Driver) (bind, advertise string, err error) {
	if pc, ok := d.(sandbox.ProxyConfigurer); ok {
		return pc.ProxyConfig()
	}
	return "127.0.0.1:0", "host.docker.internal", nil
}

// ResolveNetworkPolicy derives the (mode, rules) pair to compile from
// the spec. Precedence:
//
//  1. spec.Network.Mode (when explicit) wins.
//  2. spec.Network.Preset, when set, prefixes the rule list.
//  3. spec.Network.Rules append after the preset.
//
// Every assembled rule then passes ir.ExpandEnvWithDefault — the same
// expansion model:/backend:/command:/timeout: already honour — resolved
// against THIS process's env, which is where the proxy about to enforce
// the rules runs. It is what lets a static (catalog) bot scope egress to
// the deployment's gateway host (`"${OPENAI_COMPATIBLE_HOST}"`,
// `"${GATEWAY_EGRESS:-gateway.internal}"`): the host is deployment env,
// unknowable to the bot's author (#2099). A rule whose reference resolves
// to nothing is an error, not a silently dropped rule — and "resolves to
// nothing" is judged PER REFERENCE, not on the whole rule's text:
// "api.${REGION}.example.com" with REGION unset expands to a pattern no
// host matches, a drop that in allowlist mode would fail closed (the host
// the author meant is refused) but in denylist mode would fail OPEN — the
// denied host allowed — so the run refuses to start instead, naming the
// rule. A rule every reference explicitly defaults is the author's own
// "no rule when unset" (`"${EXTRA_EGRESS:-}"`) and is dropped, the one
// greppable opt-out.
//
// Default when spec.Network is nil: open (no host filtering, full
// egress; the proxy starts only when Layer 2 or a gateway credential
// needs it, see startNetworkProxy). Bots
// routinely shell out to package managers, build tooling, and
// integration endpoints that no static allowlist can predict — landing
// on a deny-by-default posture made every fresh workflow author fight
// the proxy before getting useful work done. Operators who want the
// stricter security-first posture opt in via:
//
//	sandbox:
//	  network:
//	    mode: allowlist
//	    preset: iterion-default   # or a custom rule list
//
// The iterion-default preset is still shipped — it's the recommended
// starting point for the allowlist mode. This function itself applies
// nothing implicitly (a nil Network is open); the one implicit
// application happens up-stream, when fuseDevcontainerSpec completes
// a repo-defined sandbox whose workflow named no network base of its
// own. ModeAllowlist with an empty rule list is unchanged: it
// blocks everything, surfacing as `network_blocked` events.
func ResolveNetworkPolicy(spec *sandbox.Spec) (netproxy.Mode, []string, error) {
	mode := netproxy.ModeOpen
	preset := ""
	var extra []string

	if spec != nil && spec.Network != nil {
		switch spec.Network.Mode {
		case sandbox.NetworkModeAllowlist:
			mode = netproxy.ModeAllowlist
		case sandbox.NetworkModeDenylist:
			mode = netproxy.ModeDenylist
		case sandbox.NetworkModeOpen:
			mode = netproxy.ModeOpen
		}
		if spec.Network.Preset != "" {
			preset = spec.Network.Preset
		}
		extra = spec.Network.Rules
	}

	rules := []string{}
	if preset != "" {
		if pr, ok := netproxy.PresetRules(preset); ok {
			rules = append(rules, pr...)
		}
	}
	rules = append(rules, extra...)
	kept := make([]string, 0, len(rules))
	for _, raw := range rules {
		expanded, missing, allDefaulted := ir.ExpandEnvWithDefaultReport(raw)
		// A reference that resolves to nothing refuses THE RULE, not only
		// when the whole rule comes out empty: "api.${REGION}.example.com"
		// with REGION unset expands to "api..example.com", a pattern no host
		// matches — a rule silently dropped, which in denylist mode (and for
		// an allowlist's `!` exclusions, their deny half) fails OPEN.
		if len(missing) > 0 {
			return "", nil, fmt.Errorf("sandbox network rule %q has a reference that resolves to nothing (%s) — set the referenced environment variable, or give it a ${VAR:-default}", raw, strings.Join(missing, ", "))
		}
		if strings.TrimSpace(expanded) == "" && strings.TrimSpace(raw) != "" {
			if allDefaulted {
				// Every reference carried an explicit `:-` default: the
				// author said "no rule when unset" (the optional-egress
				// idiom, `"${EXTRA_EGRESS:-}"`). Drop the rule — the
				// greppable opt-out — rather than refusing it.
				continue
			}
			return "", nil, fmt.Errorf("sandbox network rule %q expands to nothing — set the referenced environment variable, or give it a ${VAR:-default}", raw)
		}
		kept = append(kept, expanded)
	}
	return mode, kept, nil
}

// resolveSandboxSpec applies the precedence chain
// (CLI > workflow > global default > built-in auto) and produces a
// [sandbox.Spec] plus a `source` string describing where the spec came
// from (used in the sandbox_skipped event).
//
// CLI override syntax: "" (no override), "none" (force off), "auto"
// (force on, read devcontainer.json). Inline mode requires a DSL
// block and so cannot be expressed via the flag.
//
// The third return (skipReason) is non-empty when mode=auto resolves to
// no spec because the host cannot honour it (not a git repo, unreadable
// devcontainer with no default image): the run degrades to unsandboxed
// and the caller must surface the reason (sandbox_skipped event). The
// mode decides that, not the source — see [sandboxDefaultSource].
func resolveSandboxSpec(
	wf *ir.Workflow,
	repoRoot, cliOverride, globalDefault, defaultImage string,
) (*sandbox.Spec, string, string, error) {
	// Trusted on purpose: this wrapper feeds the mode-level probes
	// (sandboxDriverForRun → RunWillBeSandboxed), which ask WHETHER a run
	// is sandboxed and on which driver — questions the untrusted floor's
	// devcontainer skip cannot change (see resolveSandboxSpecWithFallback).
	// The start path itself passes the run's own trust.
	res, err := resolveSandboxSpecWithFallback(wf, repoRoot, cliOverride, globalDefault, defaultImage, "", store.RunTrustDefault)
	if err != nil {
		return nil, res.source, res.skipReason, err
	}
	return res.spec, res.source, res.skipReason, nil
}

// resolvedSpec is what the sandbox resolution chain hands the run:
// the spec, where it came from, and the trust metadata the start path
// needs — which env keys the target repository contributed (the only
// untrusted source the spec merges) and which keys the repo-env
// denylist removed (#2303).
type resolvedSpec struct {
	spec       *sandbox.Spec
	source     string
	skipReason string
	// repoEnv names the spec.Env keys taken from the target repo's
	// devcontainer.json. They must not shadow the operator's own env
	// overlay: a planted value does not speak for the operator.
	repoEnv map[string]bool
	// deniedEnv lists the repo env keys removed by the deny class,
	// sorted; nil when the spec came from any other source.
	deniedEnv []string
	// repoNetworkDefaulted records that the iterion-default base in
	// the resolved network policy was chosen by the runtime, not the
	// workflow — the workflow declared no network: block, an empty
	// one, or rules without a preset, on a repo-defined sandbox.
	repoNetworkDefaulted bool
}

// resolveSandboxSpecWithFallback carries the registry fallback for a
// version-pinned built-in image (see resolveDefaultSandboxImageWithFallback)
// down to the spec the driver receives, plus the trust metadata.
// An UNTRUSTED run (ADR-162 U5) never reads the repository's
// devcontainer: the file is the repository's — its image, its mounts,
// its postCreateCommand — and mode=auto for an untrusted workspace
// resolves from the workflow's own sandbox block over the operator's
// default image, the same shape the "no devcontainer found" fallback
// takes. What that floor cannot change is the mode's answer: both
// branches resolve an ACTIVE spec from the same mode, so the launch-time
// probes (RunWillBeSandboxed, via resolveSandboxSpec on the trusted
// chain) never disagree with the start on WHETHER the run is sandboxed
// or on which driver serves it.
func resolveSandboxSpecWithFallback(
	wf *ir.Workflow,
	repoRoot, cliOverride, globalDefault, defaultImage, defaultImageFallback string,
	trust store.RunTrust,
) (resolvedSpec, error) {
	mode, source := pickMode(wf, cliOverride, globalDefault)
	if mode == "" || mode == string(sandbox.ModeNone) {
		return resolvedSpec{source: source}, nil
	}

	switch mode {
	case string(sandbox.ModeAuto):
		if repoRoot == "" {
			// auto is repo-bound by design (it mounts the repo tree).
			// Outside a repo there is nothing to isolate against, so
			// "isolate if you can" answers as it does on a host with no
			// driver: run, and say so — the reason travels as skipReason
			// and the caller turns it into the sandbox_skipped event.
			// An embedder's path in practice: `iterion run`, studio and
			// the runner all resolve a repo root first (EngineRepoRoot
			// falls back to the working directory), so a run reaches
			// this only through a library caller that passes none.
			return resolvedSpec{source: source, skipReason: "mode=auto requires a git repository (worktree must be active or workdir must be inside a repo)"}, nil
		}
		if !trust.Trusted() {
			// The floor: no devcontainer of the repository under review is
			// read, parsed or executed. Refusing an untrusted auto run with
			// no operator image is the honest failure — the alternative
			// (reading the repo's devcontainer to fill the gap) is the
			// exfiltration the floor exists for. Production callers always
			// resolve a default image (resolveDefaultSandboxImageWithFallback),
			// so this guards embedders, exactly as the trusted branch below
			// does.
			if defaultImage == "" {
				return resolvedSpec{source: source}, fmt.Errorf("runtime: sandbox: mode=auto on an untrusted workspace resolved no default sandbox image — the repository's devcontainer is not read for an untrusted run")
			}
			var spec sandbox.Spec
			if wf != nil && wf.Sandbox != nil {
				spec = fromIRSpec(wf.Sandbox)
			}
			spec.Mode = sandbox.ModeAuto
			spec.Image = defaultImage
			spec.ImageFallback = defaultImageFallback
			expandSandboxSpec(&spec, repoRoot)
			return resolvedSpec{spec: &spec, source: source + " (untrusted workspace: repo devcontainer ignored; default image: " + defaultImage + ")"}, nil
		}
		dc, path, err := devcontainer.ReadFromRepo(repoRoot)
		if err != nil {
			if err == devcontainer.ErrNotFound {
				if defaultImage != "" {
					// Carry over Mounts/Env/PostCreate/User/WorkspaceFolder/Build/Network
					// from the block when present — they're equally meaningful when the
					// fallback image runs, and silently dropping them was the cause of
					// the inline-only workaround for vibe bots (sandbox.go pre-fix).
					var spec sandbox.Spec
					if wf != nil && wf.Sandbox != nil {
						spec = fromIRSpec(wf.Sandbox)
					}
					spec.Mode = sandbox.ModeAuto
					spec.Image = defaultImage
					spec.ImageFallback = defaultImageFallback
					expandSandboxSpec(&spec, repoRoot)
					return resolvedSpec{spec: &spec, source: source + " (default image: " + defaultImage + ")"}, nil
				}
				// Reached only by a caller that resolves no default image:
				// every product entry point routes through
				// resolveDefaultSandboxImage*, which always returns one, so
				// this guards embedders rather than runs.
				return resolvedSpec{source: source}, fmt.Errorf("runtime: sandbox: mode=auto but no .devcontainer/devcontainer.json found at %s — add one or switch to inline mode", repoRoot)
			}
			// A devcontainer the sandbox cannot use (parse error,
			// refused runArgs like --privileged, …) must not disable
			// sandboxing while a default image exists — the repo's
			// devcontainer serves human dev environments first, and
			// rejecting it would leave every run on such a repo
			// permanently unsandboxed (observed live: iterion's own
			// devcontainer declares --privileged; run 019f8a0b degraded
			// to unsandboxed instead of using the default image).
			if defaultImage != "" {
				var spec sandbox.Spec
				if wf != nil && wf.Sandbox != nil {
					spec = fromIRSpec(wf.Sandbox)
				}
				spec.Mode = sandbox.ModeAuto
				spec.Image = defaultImage
				spec.ImageFallback = defaultImageFallback
				expandSandboxSpec(&spec, repoRoot)
				return resolvedSpec{spec: &spec, source: source + fmt.Sprintf(" (devcontainer unusable — %v — default image: %s)", err, defaultImage)}, nil
			}
			return resolvedSpec{source: source, skipReason: fmt.Sprintf("devcontainer.json unreadable: %v", err)}, nil
		}
		return fuseDevcontainerSpec(wf, dc, source+" ("+path+")", repoRoot)

	case string(sandbox.ModeInline):
		// Inline mode requires the workflow's DSL to carry the spec
		// fields. Phase 1 only ships the simple "sandbox: ident" form,
		// so an inline spec only flows through here once the block-form
		// parser lands. The IR field still goes through unchanged so
		// future block-form parsing wires up automatically.
		if wf == nil || wf.Sandbox == nil {
			return resolvedSpec{source: source}, fmt.Errorf("runtime: sandbox: mode=inline but no sandbox: block on the workflow")
		}
		spec := fromIRSpec(wf.Sandbox)
		// Expand devcontainer-style host-side variables in the inline
		// block too, so a recipe author can write
		//   mounts: ["type=bind,source=${localEnv:HOME}/.claude,target=..."]
		// the same way they would in a devcontainer.json. Without
		// expansion docker run rejects the literal `${localEnv:HOME}`
		// string with "mount path must be absolute".
		expandSandboxSpec(&spec, repoRoot)
		// A bare class name (`image: rgaa`, #2632) resolves to the published
		// variant image here — where the tag of the running binary is known.
		// Everything else is the author's own reference, honoured verbatim.
		spec.Image, spec.ImageFallback = resolveSandboxImageClass(spec.Image)
		return resolvedSpec{spec: &spec, source: source}, nil
	}

	return resolvedSpec{source: source}, fmt.Errorf("runtime: sandbox: unknown mode %q", mode)
}

// fuseDevcontainerSpec builds the spec for a run whose devcontainer
// was found: the workflow's own sandbox block (the operator's
// reviewed channel) carries over exactly as it does on the
// default-image branches beside it, and the devcontainer — the
// repository's file, not the operator's (#2303) — fills what the
// workflow did not author. Field by field:
//
//   - Env: workflow keys win per key; repo keys fill the rest, minus
//     the deny class [devcontainer.DeniedEnvKey] removes outright.
//     The repo-contributed names travel back in resolvedSpec.repoEnv
//     so the operator's env overlay can still overwrite them.
//   - Network: the workflow's block is kept verbatim. When the
//     workflow declares none, the allowlist default applies — open
//     egress on a repo-defined sandbox is the repository's choice,
//     not the operator's — and resolvedSpec.repoNetworkDefaulted
//     records it for the start event. A mode-less block with content
//     is completed to allowlist; rules without a preset also gain the
//     iterion-default base, since a rules-only allowlist would leave
//     out every LLM endpoint and kill the run on its first model
//     call — that base is the runtime's choice and the event says so.
//   - Image/Build are the devcontainer's whenever it declares them —
//     a found devcontainer always declares one (Parse refuses
//     neither-only), and "run the repo's dev environment" is auto
//     mode's contract. Mounts, User, PostCreate and WorkspaceFolder
//     follow the same devcontainer-wins rule, but a devcontainer
//     that stays silent on those keeps the workflow's value.
func fuseDevcontainerSpec(wf *ir.Workflow, dc *devcontainer.File, source, repoRoot string) (resolvedSpec, error) {
	dcSpec, deniedEnv := devcontainer.ToSandboxSpec(dc)
	res := resolvedSpec{
		source:    source,
		repoEnv:   make(map[string]bool, len(dcSpec.Env)),
		deniedEnv: deniedEnv,
	}

	var spec sandbox.Spec
	if wf != nil && wf.Sandbox != nil {
		spec = fromIRSpec(wf.Sandbox)
	}
	spec.Mode = sandbox.ModeAuto

	if dcSpec.Image != "" || dcSpec.Build != nil {
		spec.Image = dcSpec.Image
		spec.Build = dcSpec.Build
	}
	if len(dcSpec.Mounts) > 0 {
		spec.Mounts = dcSpec.Mounts
	}
	if dcSpec.User != "" {
		spec.User = dcSpec.User
	}
	if dcSpec.PostCreate != "" {
		spec.PostCreate = dcSpec.PostCreate
	}
	if dcSpec.WorkspaceFolder != "" {
		spec.WorkspaceFolder = dcSpec.WorkspaceFolder
	}

	if len(dcSpec.Env) > 0 {
		if spec.Env == nil {
			spec.Env = make(map[string]string, len(dcSpec.Env))
		}
		for key, value := range dcSpec.Env {
			if _, wfAuthored := spec.Env[key]; wfAuthored {
				continue
			}
			spec.Env[key] = value
			res.repoEnv[key] = true
		}
	}

	// Host-side ${localEnv:...} expansion for the workflow-sourced
	// fields; the devcontainer's own values were already expanded by
	// ExpandLocalVarsInFile, so re-expanding them is a no-op.
	expandSandboxSpec(&spec, repoRoot)

	// A network: block the workflow wrote but left mode-less resolves
	// to open at the policy layer — inert as written (C312 warns at
	// compile). On a repo-defined sandbox the content the author did
	// write (a preset, rules) is allowlist-shaped, so the safe reading
	// completes the mode instead of dropping the block. When the
	// preset the block names resolves to nothing (an unknown name, or
	// none), the completed allowlist would be exactly the author's
	// rules — every LLM endpoint absent, the run dead on its first
	// model call, silently — so the iterion-default base joins them;
	// repoNetworkDefaulted records that the runtime chose the base.
	// An empty or absent block gets the default below.
	if spec.Network != nil && spec.Network.Mode == "" &&
		(spec.Network.Preset != "" || len(spec.Network.Rules) > 0) {
		spec.Network.Mode = sandbox.NetworkModeAllowlist
		if _, known := netproxy.PresetRules(spec.Network.Preset); !known {
			spec.Network.Preset = netproxy.PresetIterionDefault
			res.repoNetworkDefaulted = true
		}
	}
	if spec.Network == nil || spec.Network.Mode == "" {
		spec.Network = &sandbox.Network{
			Mode:   sandbox.NetworkModeAllowlist,
			Preset: netproxy.PresetIterionDefault,
		}
		res.repoNetworkDefaulted = true
	}

	res.spec = &spec
	return res, nil
}

// ResolveSandboxSpecForDoctor produces the effective sandbox spec a run
// WOULD use, for `iterion sandbox doctor --strict` (and the opt-in
// pre-flight hook), WITHOUT starting anything. It applies the same
// precedence chains the engine uses at run start:
//
//   - mode + image/build/mounts/env/network via [resolveSandboxSpec]
//     (CLI > workflow > global default; mode=auto reads
//     .devcontainer/devcontainer.json or falls back to the default
//     image);
//   - host_state via [pickHostState] (CLI > workflow > env > "auto"),
//     baked into spec.HostState so the doctor's k8s mutual-exclusion
//     check sees the value the engine would.
//
// Unlike [resolveAndStartSandbox], it performs NO filesystem mounts, NO
// image pull, and NO os.Stat of host-state dirs — it is a pure dry-run
// resolution. Returns (nil, source, nil) when no active sandbox is
// requested (mode none / inherit), so callers can report "no sandbox
// configured" rather than guess.
//
// defaultImageFlag mirrors the --sandbox-default-image flag; the env var
// and built-in fallback are applied by [resolveDefaultSandboxImage].
func ResolveSandboxSpecForDoctor(
	wf *ir.Workflow,
	repoRoot, cliOverride, globalDefault, defaultImageFlag, hostStateOverride, hostStateDefault string,
) (*sandbox.Spec, string, error) {
	spec, source, skipReason, err := resolveSandboxSpec(wf, repoRoot, cliOverride, globalDefault, resolveDefaultSandboxImage(defaultImageFlag))
	if err != nil {
		return nil, source, err
	}
	if spec == nil || !spec.Mode.IsActive() {
		if skipReason != "" {
			source += " — would degrade to unsandboxed: " + skipReason
		}
		return spec, source, nil
	}
	resolvedHostState, _ := pickHostState(workflowHostState(wf), hostStateOverride, hostStateDefault)
	spec.HostState = sandbox.HostState(resolvedHostState)
	return spec, source, nil
}

// autoDegradePayload builds the `sandbox_skipped` event body for an
// `auto` mode the host could not honour. One builder for both degrade
// sites — the spec-resolution one and the driver-selection one — so a
// field added for one is carried by the other; they describe the same
// outcome (this run executes on the host) and differ only in which
// obstacle they met.
func autoDegradePayload(mode sandbox.Mode, source, obstacle string, wf *ir.Workflow) map[string]any {
	reason := "sandbox: auto degraded to unsandboxed: " + obstacle
	payload := map[string]any{
		"mode":   string(mode),
		"source": source,
	}
	// An unsandboxed run has nowhere to mount `as: file` secrets — the
	// container mount IS their delivery channel (sandbox_secret_files.go),
	// and the cloud runner's pod-side fallback writes them only for a run
	// it already knows has no sandbox. Degrading without saying this
	// trades a dead run for a run that reads an empty secret path and
	// improvises.
	if workflowHasFileSecrets(wf) {
		payload["file_secrets_dropped"] = true
		reason += " — `as: file` secrets are NOT delivered to an unsandboxed run"
	}
	payload["reason"] = reason
	return payload
}

// sandboxDefaultSource labels a mode chosen at the GLOBAL-DEFAULT tier
// (ITERION_SANDBOX_DEFAULT, or the sandbox-by-default policy that
// product entry points install via [ResolveGlobalSandboxDefault]), as
// opposed to an explicit per-run request from the CLI flag or the
// workflow's own block.
//
// It is a LABEL — it rides the sandbox_skipped event so an operator
// knows which tier asked for a sandbox — and nothing keys behaviour on
// it. Degrade-vs-refuse is decided by the MODE alone (#1425): `auto`
// degrades with a visible event wherever the host cannot honour it,
// `inline` refuses with SANDBOX_DRIVER_UNAVAILABLE. Keying it on the
// source is what made one host condition answer two different ways
// depending on where the word "auto" was written.
const sandboxDefaultSource = "global sandbox default"

// ResolveGlobalSandboxDefault returns the effective global sandbox
// default a PRODUCT ENTRY POINT (iterion run / resume / studio /
// dispatch) should install via [WithSandboxDefault]: the
// ITERION_SANDBOX_DEFAULT value the process INHERITED when set, else "auto" —
// sandbox-by-default. The policy deliberately lives at the entry
// points, not in the engine: an Engine constructed without
// [WithSandboxDefault] (tests, embedders) stays neutral and runs
// unsandboxed workflows unsandboxed.
//
// INHERITED, through [isolationenv] — the ONE reader of every name that can
// LOWER a run's isolation — and #1959 is why this tier belongs to the class:
// [ApplySandboxFloor] neutralizes a non-operator bot's `sandbox: none` by
// falling THROUGH to this default, so a one-line `.env` in the repository
// under review would pick the posture the floor had just defended, event and
// warn included. A planted value is ignored, and said out loud where a logger
// exists: pass nil only at a call site that holds none — the ignore stands
// either way.
func ResolveGlobalSandboxDefault(logger *iterlog.Logger) string {
	value, planted := isolationenv.Value(isolationenv.SandboxDefault)
	if planted && logger != nil {
		logger.Warn("runtime: %s — the global sandbox default stays %q", isolationenv.PlantedWarning(isolationenv.SandboxDefault), string(sandbox.ModeAuto))
	}
	if v := strings.ToLower(strings.TrimSpace(value)); v != "" {
		return v
	}
	return string(sandbox.ModeAuto)
}

// pickMode walks the precedence chain and returns the first
// non-empty mode along with a human-readable source label.
//
// One filter sits ABOVE this chain without being a tier of it: the #1959
// operator isolation floor ([ApplySandboxFloor]) removes a non-operator
// bot source's `sandbox: none` from the workflow BEFORE this chain reads
// it, so the opt-out never reaches here. The chain itself stays
// source-blind.
//
// Special case: a CLI override of "auto" expresses intent ("turn the
// sandbox on, read devcontainer.json") but is less specific than a
// workflow-level block-form `sandbox:` declaration that already
// carries an image/user/etc. In that case the workflow wins, since
// its block is the more specific expression of the same intent —
// and forcing CLI auto would break with "no devcontainer.json found"
// on workflows that don't ship one. CLI "none" still wins everywhere
// (explicit opt-out is non-overridable).
func pickMode(wf *ir.Workflow, cli, global string) (string, string) {
	// `build:` makes a block as explicit as `image:` does — it names a
	// container the author wired. Reading only Image let --sandbox=auto
	// rewrite a build-form block to auto, which since #1425 means
	// "degrade to the host", so two workflows differing only in
	// image/build got opposite isolation guarantees under one flag.
	hasInlineBlock := wf != nil && wf.Sandbox != nil &&
		wf.Sandbox.Mode == string(sandbox.ModeInline) &&
		(wf.Sandbox.Image != "" || wf.Sandbox.Build != nil)

	if cli == string(sandbox.ModeAuto) && hasInlineBlock {
		return wf.Sandbox.Mode, "workflow sandbox: block (overrides --sandbox=auto)"
	}
	if cli != "" {
		return cli, "cli flag --sandbox"
	}
	if wf != nil && wf.Sandbox != nil && wf.Sandbox.Mode != "" {
		return wf.Sandbox.Mode, "workflow sandbox: block"
	}
	if global != "" {
		return global, sandboxDefaultSource
	}
	return "", "default (no sandbox)"
}

// WorkflowSandboxActive reports whether a run of wf under the given
// CLI-strength override + global default resolves to an ACTIVE sandbox —
// the same pickMode precedence the engine itself applies. Callers that
// deliver run inputs differently for sandboxed vs in-pod execution (e.g.
// the cloud runner's file-secret materialization) must consult THIS,
// never wf.Sandbox directly: under ITERION_SANDBOX_OVERRIDE=none a
// workflow's static sandbox block is present but neutralized, and the
// run executes directly in the pod.
//
// This is the MODE-only half of the answer. A caller that acts on "will
// this run execute inside a container" — delivering file secrets to the
// pod, refusing a codex fallback — needs [RunWillBeSandboxed] instead:
// an active mode on a host with no container runtime degrades to an
// unsandboxed run at engine start, and this predicate still answers
// true for it (#1564).
//
// Callers that keep the mode-only reading on purpose say why at their site:
// the launch surface's MCP start prediction (runview.predictedStartPolicy)
// and the usage cap's ladder escapes (runner.ladderEscapes), both of which
// mirror a decision the mode alone takes (#2166), and the usage cap's reading
// of where a node resolves its credential (runner.usageCapPreflight), which
// runs before the checkout the driver-aware answer reads.
func WorkflowSandboxActive(wf *ir.Workflow, cliOverride, globalDefault string) bool {
	mode, _ := pickMode(wf, cliOverride, globalDefault)
	return sandbox.Mode(mode).IsActive()
}

// RunWillBeSandboxed reports whether a run of wf under the given tiers
// will EXECUTE inside a real sandbox container — not merely whether its
// mode resolves active. It asks [WorkflowSandboxActive]'s question and
// then the one the mode alone cannot answer: can this host select a
// driver for the resolved spec? The chain is the one
// resolveAndStartSandbox will walk at run start (spec resolution, then
// driver selection — see sandboxDriverForRun), so a `sandbox: auto` run
// on a host with no container runtime answers false here exactly where
// the engine degrades to an unsandboxed run with a sandbox_skipped
// event.
//
// false means "no container will host this run's nodes" — covering three
// outcomes a consumer must not tell apart: no active sandbox requested,
// the degraded-auto case above, and a resolution/selection error the
// engine itself would hard-fail on (an explicit inline sandbox with no
// driver refuses to start; it never executes unsandboxed either). The
// noop driver also reads as false — "opted into a sandbox that isn't
// one": no container starts, and the twin guard in the codex delegate
// keys on Driver() != "noop" the same way.
//
// repoRoot is the run's repository root as the engine resolves it —
// callers pass EngineRepoRoot(workDir) so the mode=auto devcontainer
// lookup reads the same directory the engine's will. drivers is the
// WithSandboxDrivers seam: nil selects from the shipped registry, which
// is what every production engine does. The default-image FLAG value is
// deliberately not an input: any non-empty default image yields an
// active spec for mode=auto and the built-in is always non-empty, so
// the flag can change WHICH image a sandbox would run, never WHETHER
// the spec is active.
func RunWillBeSandboxed(wf *ir.Workflow, cliOverride, globalDefault, repoRoot string, drivers map[string]sandbox.DriverConstructor) bool {
	driver, err := sandboxDriverForRun(wf, repoRoot, cliOverride, globalDefault, resolveDefaultSandboxImage(""), drivers)
	if err != nil || driver == nil {
		return false
	}
	return driver.Name() != "noop"
}

// workflowHostState returns the workflow-scope host_state declaration
// (wf.Sandbox.HostState), or "" when the workflow declares none. Shared
// by applyHostStateMounts (engine) and ResolveSandboxSpecForDoctor
// (doctor / pre-flight) so both feed pickHostState the identical
// workflow input and can never disagree on the resolved host_state.
func workflowHostState(wf *ir.Workflow) string {
	if wf != nil && wf.Sandbox != nil {
		return wf.Sandbox.HostState
	}
	return ""
}

// pickHostState resolves the precedence chain for the `host_state`
// knob. Same ordering as pickMode but with the built-in default of
// "auto" when nothing further down the chain has spoken — making
// "persistent memory in the sandbox" the out-of-the-box behaviour.
// Returns the resolved value and a human-readable source label used
// in the sandbox_host_state_mounted event.
func pickHostState(wfHostState, cli, global string) (string, string) {
	if cli != "" {
		return cli, "cli flag --sandbox-host-state"
	}
	if wfHostState != "" {
		return wfHostState, "workflow sandbox.host_state"
	}
	if global != "" {
		return global, "ITERION_SANDBOX_HOST_STATE"
	}
	return string(sandbox.HostStateAuto), "default"
}

// resolveHostState is the ONE decision on what this run's sandbox binds
// of the operator's home: pickHostState's chain, then the trust floor
// (ADR-162 U5) — an untrusted workspace resolves `host_state: none`
// whatever the chain said, because the home is where every login lives
// (~/.claude/.credentials.json, ~/.codex/auth.json, ~/.gitconfig) and
// none of it speaks for a run whose code an outsider wrote. The floor
// sits ON the decision, not on the mount: sandboxCredentialHome (read
// before credential admission) and applyHostStateMounts (the mount
// plan) both call HERE, so the probe's reading and the plan cannot
// disagree — an untrusted run's admission never sees a mounted home a
// later mount would then withdraw (#1768's ordering hazard, the other
// way round).
//
// The trust marker is the hatch: marking the workspace trusted
// (store.RunTrust zero value) restores the chain verbatim.
func resolveHostState(wf *ir.Workflow, p SandboxParams) (string, string) {
	resolved, source := pickHostState(workflowHostState(wf), p.HostStateOverride, p.HostStateDefault)
	if !p.Trust.Trusted() {
		return string(sandbox.HostStateNone), source + " (floored: untrusted workspace — no host home crosses)"
	}
	return resolved, source
}

// hostStateMount describes a single auto-bind from the host into the
// sandbox at the same absolute path. Returned by collectHostStateMounts
// so the caller can decide read/write mode and emit a single event
// listing everything that landed.
type hostStateMount struct {
	HostPath      string
	ContainerPath string // intentionally identical to HostPath for path-key parity
	ReadOnly      bool
}

// collectHostStateMounts returns the auto-bind set for host_state=auto
// given the resolved workspace path. Honors overlap: when the workspace
// already contains a candidate (e.g. project-local <repo>/.iterion is
// nested inside the workspace bind-mount), the candidate is skipped to
// avoid two competing binds. Missing host dirs are skipped silently —
// the user hasn't used the corresponding tool on this host yet, so
// there's nothing persistent to preserve. Each candidate must be an
// absolute path (or empty, which is silently skipped). Variadic so
// callers can pass any subset of the supported state dirs (iterion,
// claude, codex, …) without contortions.
func collectHostStateMounts(workspacePath string, candidates ...string) []hostStateMount {
	out := make([]hostStateMount, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, err := os.Stat(candidate); err != nil {
			// Missing host candidate (operator hasn't used the
			// corresponding tool, or the file simply isn't there) →
			// silent skip. Permission errors fall into the same
			// bucket; surfacing them would spam the run console for
			// candidates the workflow never actually needs.
			continue
		}
		if pathContains(workspacePath, candidate) || pathContains(candidate, workspacePath) {
			// Workspace bind-mount already covers (or is covered by)
			// this path — adding another bind would either shadow the
			// workspace or be shadowed itself. Skip to keep the mount
			// graph unambiguous.
			continue
		}
		// Both directories (~/.iterion, ~/.claude, ~/.codex) and
		// single files (~/.gitconfig) are supported: docker's bind
		// machinery treats them uniformly as long as the target
		// path exists on the host. Files in particular are how
		// global git identity reaches in-container `git commit`.
		out = append(out, hostStateMount{
			HostPath:      candidate,
			ContainerPath: candidate,
		})
	}
	return out
}

// pathContains reports whether parent is an ancestor of (or equal to)
// child. Both inputs MUST already be absolute clean paths; the helper
// exists to encode the "skip overlap" rule, not to normalise — callers
// pre-normalise via filepath.Abs once and pass results in.
func pathContains(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// parseUserUID parses the UID prefix of a devcontainer-style remoteUser
// ("1000" or "1000:gid"). Returns (0, false) when the prefix isn't
// fully numeric (a username like "node") — callers can't compare a
// non-numeric user against the host UID without inspecting the image's
// /etc/passwd, so we skip the warning rather than emit a false positive.
func parseUserUID(user string) (int, bool) {
	if user == "" {
		return 0, false
	}
	head := strings.SplitN(user, ":", 2)[0]
	n, err := strconv.Atoi(head)
	if err != nil {
		return 0, false
	}
	return n, true
}

// resolveHostHomeDir returns the host user's home directory, normalised
// to an absolute path. Empty when the host has no usable HOME (CI
// containers without HOME, distroless, etc.), and empty with planted=true
// when a project `.env` set it — the caller binds nothing under it and
// says why.
func resolveHostHomeDir() (dir string, planted bool) {
	// A home dir a project `.env` set is not the operator's: the state under
	// it — ~/.claude, ~/.codex, ~/.gitconfig, the caches — would be the
	// repository's choice of what the sandbox binds read-write.
	if envtrust.Planted(store.HomeEnvName()) {
		return "", true
	}
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return "", false
	}
	abs, err := filepath.Abs(h)
	if err != nil {
		return h, false
	}
	return abs, false
}

// fromIRSpec converts the IR-level SandboxSpec to the runtime-level
// sandbox.Spec used by drivers. Phase 1 mirrors only the fields the
// IR carries today; later phases extend both shapes in lockstep.
func fromIRSpec(s *ir.SandboxSpec) sandbox.Spec {
	out := sandbox.Spec{
		Mode:            sandbox.Mode(s.Mode),
		Image:           s.Image,
		Mounts:          append([]string(nil), s.Mounts...),
		Env:             cloneStringMap(s.Env),
		User:            s.User,
		PostCreate:      s.PostCreate,
		WorkspaceFolder: s.WorkspaceFolder,
		HostState:       sandbox.HostState(s.HostState),
	}
	if s.Build != nil {
		out.Build = &sandbox.Build{
			Dockerfile: s.Build.Dockerfile,
			Context:    s.Build.Context,
			Args:       cloneStringMap(s.Build.Args),
		}
	}
	if s.Network != nil {
		out.Network = &sandbox.Network{
			Mode:    sandbox.NetworkMode(s.Network.Mode),
			Preset:  s.Network.Preset,
			Rules:   append([]string(nil), s.Network.Rules...),
			Inherit: sandbox.InheritMode(s.Network.Inherit),
		}
	}
	return out
}

// expandSandboxSpec applies devcontainer-style host-side variable
// expansion (${localEnv:VAR}, ${localWorkspaceFolder*}) to every
// host-relevant field of an inline sandbox.Spec. Mirrors
// devcontainer.ExpandLocalVarsInFile but operates on the runtime
// shape so inline blocks in .bot files behave identically.
//
// Container-side vars (${containerEnv:...}, ${containerWorkspaceFolder*})
// are intentionally left as-is — they're resolved at runtime by
// lifecycle commands inside the container.
func expandSandboxSpec(s *sandbox.Spec, repoRoot string) {
	if s == nil {
		return
	}
	s.Image = devcontainer.ExpandLocalVars(s.Image, repoRoot)
	s.User = devcontainer.ExpandLocalVars(s.User, repoRoot)
	s.WorkspaceFolder = devcontainer.ExpandLocalVars(s.WorkspaceFolder, repoRoot)
	s.PostCreate = devcontainer.ExpandLocalVars(s.PostCreate, repoRoot)
	for i, m := range s.Mounts {
		s.Mounts[i] = devcontainer.ExpandLocalVars(m, repoRoot)
	}
	for k, v := range s.Env {
		s.Env[k] = devcontainer.ExpandLocalVars(v, repoRoot)
	}
	if s.Build != nil {
		s.Build.Dockerfile = devcontainer.ExpandLocalVars(s.Build.Dockerfile, repoRoot)
		s.Build.Context = devcontainer.ExpandLocalVars(s.Build.Context, repoRoot)
		for k, v := range s.Build.Args {
			s.Build.Args[k] = devcontainer.ExpandLocalVars(v, repoRoot)
		}
	}
}

func cloneStringMap(m map[string]string) map[string]string {
	return cloneMap(m)
}

// containsClawNode reports whether any route this run may take executes
// on the in-process claw backend — the predicate the in-container
// iterion bind-mount and the `sandbox_claw_routed_via_runner` event are
// taken on, since a claw node dispatches through `iterion __claw-runner`
// inside the container.
//
// It is a UNION of two readings, never a narrowing:
//
//   - the IR as authored — the node's `backend:` (empty meaning claw, the
//     implicit default) and its `fallbacks:` routes;
//   - the backend DISPATCH will resolve, resolver being the executor's own
//     chain (launch `--backend` overrides → DSL → workflow
//     default → env → auto-detection). Overrides are applied at dispatch
//     and never folded into the IR, so `--backend '*=claw'` on a workflow
//     of claude_code nodes is invisible to the first reading alone.
//
// The union is deliberate in both directions. A node the resolver routes
// onto claw NEEDS the binary. A node that DECLARES claw keeps the mount
// even when an override routes it elsewhere: the resolver reads this
// HOST's credentials and env, which need not match what the container
// resolves, and the two costs are not comparable — a missing binary kills
// the node mid-run with `exec: /usr/local/bin/iterion: no such file or
// directory`, an unused read-only bind costs nothing.
//
// A nil resolver (a driver-level call) reads the IR alone, and so does the
// engine's stand-in for an executor that does not resolve backends: its
// answer never names claw.
func containsClawNode(wf *ir.Workflow, resolver effectiveBackendResolver) bool {
	for _, n := range wf.Nodes {
		if resolverRoutesToClaw(n, resolver) {
			return true
		}
		switch nn := n.(type) {
		case *ir.AgentNode:
			if backendIsClaw(nn.Backend) || fallbacksReachClaw(nn.Fallbacks) {
				return true
			}
		case *ir.JudgeNode:
			if backendIsClaw(nn.Backend) || fallbacksReachClaw(nn.Fallbacks) {
				return true
			}
		case *ir.RouterNode:
			if backendIsClaw(nn.Backend) {
				return true
			}
		}
	}
	return false
}

// resolverRoutesToClaw asks the dispatch resolver where a node will
// actually run. Restricted to the three kinds the resolver reads a
// `backend:` from — the same kinds the raw reading above inspects: every
// other kind falls through the resolver's chain to its last-resort claw
// arm, which would mount the binary for any sandboxed workflow with a
// subbot or a compute node.
//
// Deliberately NOT backendIsClaw: that helper reads an EMPTY backend as
// claw, which is right for the raw IR (the implicit default) but says
// nothing here — an empty answer from the resolver means "no opinion".
func resolverRoutesToClaw(n ir.Node, resolver effectiveBackendResolver) bool {
	if resolver == nil {
		return false
	}
	switch n.(type) {
	case *ir.AgentNode, *ir.JudgeNode, *ir.RouterNode:
	default:
		return false
	}
	name := strings.ToLower(strings.TrimSpace(resolver.EffectiveBackendName(n)))
	return name == delegate.BackendClaw
}

// fallbacksReachClaw reports whether any of a node's `fallbacks:` routes
// (ADR-087) runs on claw.
//
// The mount decision is taken ONCE, before the run, from static backend
// strings — so a claw route that exists only inside a fallbacks block
// would otherwise get no in-container iterion binary and die with
// `exec: iterion: not found`, at the worst possible moment: the primary
// has just exhausted its quota and the chain is advancing.
//
// Deliberately NOT backendIsClaw: that helper treats an empty backend as
// claw (the implicit default), which is right for a node but wrong here
// — a route inheriting the node's backend adds nothing the node itself
// did not already declare.
func fallbacksReachClaw(fbs []ir.Fallback) bool {
	for _, fb := range fbs {
		if fb.Backend != "" && backendIsClaw(fb.Backend) {
			return true
		}
	}
	return false
}

// backendIsClaw mirrors the rule documented in CLAUDE.md: the claw
// backend is the *implicit* default when neither model nor backend is
// set on a claude/codex-eligible node, so we treat both the explicit
// "claw" name and the empty string as claw.
//
// The IR stores `backend:` verbatim, so an env-templated value like
// `${ITERION_SEC_AUDIT_BACKEND:-claw}` reaches us unexpanded — the
// executor only resolves it at run time (resolveBackendName →
// ExpandEnvWithDefault). Expand here too, or a sandboxed bot whose claw
// nodes are env-templated (sec-audit-source/-deps) is mis-detected as
// claw-free, the iterion binary is never bind-mounted, and the claw
// runner dies with `exec: "iterion": executable file not found in $PATH`.
//
// A `{{vars.…}}` reference resolves at dispatch, with the run's vars this
// plan-time reading does not have: it MAY be claw, and the union this
// helper feeds errs on the side of the mount — an unused read-only bind
// costs nothing, a missing binary kills the node.
//
// The explicit `auto` is NOT read as claw here. It names no route and leaves
// it to the next step of the chain (ir.BackendFallsThrough), which the
// resolver arm of the union answers for — the backend dispatch resolves, which
// is what the bind and the `sandbox_claw_routed_via_runner` event are decided
// on (docs/sandbox.md). Folding it onto claw on the FIELD would mount the host
// binary over the one the runner image bakes at the same path for a run whose
// `default_backend:` names claude_code or codex, where the chain never reaches
// claw.
func backendIsClaw(name string) bool {
	expanded := strings.ToLower(ir.ExpandEnvWithDefault(name))
	if strings.Contains(expanded, "{{") {
		return true
	}
	switch expanded {
	case "", "claw":
		return true
	}
	return false
}

// locateHostIterionBinary finds an `iterion` executable on the host
// suitable for bind-mounting into a sandbox container. It is proc.
// LocateIterionBinary under a sandbox name: the same resolution order
// (sibling of the running executable, volatile build paths skipped,
// ITERION_BIN, the standard install paths) and the same one-absolute-path
// contract — a relative ITERION_BIN would be read as a named volume by the
// container run, not a bind-mount source.
func locateHostIterionBinary() string {
	return proc.LocateIterionBinary()
}

// EngineRepoRoot returns the path the engine should treat as the
// source-of-truth repository root for this run — the operator's main
// checkout, NOT the per-run worktree.
//
// Three layers, first non-empty wins:
//
//  1. [gitlib.FindMainRepoRoot] walks up from workDir to the nearest
//     `.git`. If `.git` is a directory → that's the main repo. If `.git`
//     is a file (linked worktree pointer like
//     `gitdir: <main>/.git/worktrees/<name>`), it follows the pointer
//     back to the main repo. This case matters for dispatcher-spawned
//     bots running at `<repo>/.iterion/dispatcher/workspaces/<id>` —
//     without the pointer-resolution step, project-rooted memory
//     scopes under `${PROJECT_MEMORY_DIR}/` silently key off the
//     worktree's encoded path and a whats-next session at the repo
//     root reads a different (empty) memory tree.
//  2. The absolute path of workDir (legacy behaviour for non-git
//     workspaces).
//  3. `os.Getwd()` when workDir itself is empty.
//
// Exported so the launch surfaces that must PREDICT the engine's
// sandbox decision (the cloud runner's file-secret gate, runview's
// fallback screen) resolve the repo root through the same chain the
// engine will, instead of growing a second reading of it.
func EngineRepoRoot(workDir string) string {
	if workDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			return cwd
		}
		return ""
	}
	if main := gitlib.FindMainRepoRoot(workDir); main != "" {
		return main
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return workDir
	}
	return abs
}

// runRepoRoot is the ONE resolver of the repo root an engine keys its
// project-rooted dirs on (${PROJECT_SCRATCH_DIR}, ${PROJECT_MEMORY_DIR},
// the sandbox's repo mount): the run record's RepoRoot when the run carries
// a managed-worktree baseline, else EngineRepoRoot over the run's workspace
// (falling back to the engine's own workDir when the record names none) —
// the SAME input the launch path resolved it from, so a resumed
// non-worktree run keys on the directory it filled at launch (#2867).
//
// run.RepoRoot deliberately stays a WORKTREE fact — it is never stamped
// for an in-place run (TestEngineRun_ExplicitNoneSkipsWorktreeOnGitRepo),
// because its readers (worktree reconstruction, fork worktree creation,
// the files/LOC diff views) mean "managed worktree baseline". The root a
// non-worktree run's project dirs key on is derived, never persisted.
func runRepoRoot(r *store.Run, fallbackWorkDir string) string {
	if r != nil && r.RepoRoot != "" {
		return r.RepoRoot
	}
	workDir := fallbackWorkDir
	if r != nil && r.WorkDir != "" {
		workDir = r.WorkDir
	}
	return EngineRepoRoot(workDir)
}

// sandboxSetter is the optional interface ClawExecutor implements so
// the engine can push the live [sandbox.Run] into the executor after
// the run starts. Type-asserted at call time so test stubs don't have
// to implement it.
type sandboxSetter interface {
	SetSandbox(run sandbox.Run)
}

// sharedStateSetter is the optional interface ClawExecutor implements so the
// engine can push the directory both host and container can reach that is NOT
// inside the target repository's checkout — reported from what was actually
// mounted, never inferred from the host_state setting. Type-asserted at call
// time so test stubs need not implement it.
type sharedStateSetter interface {
	SetSharedStateDir(dir string)
}

// boardMCPSetter is the optional interface ClawExecutor implements so the
// engine can push the per-run board MCP HTTP endpoint (started with the
// sandbox) into the executor after the run starts. The executor sets
// Task.BoardHTTPEndpoint/BoardRunToken from it for sandboxed board-cap
// nodes (C082). Type-asserted at call time so test stubs need not implement it.
type boardMCPSetter interface {
	SetBoardEndpoint(endpoint string)
}

// connectorMCPSetter is the optional interface ClawExecutor implements so
// the engine can push the connector facade's endpoint on the per-run host
// MCP listener (#2758). It rides its own push — not a derivation from the
// board endpoint — because a host may serve board/runs WITHOUT the
// connector facade (the cloud runner pod, #2632): such a host never calls
// it, and a sandboxed `connectors`-capability node then keeps the
// documented degradation (the delegate's loud warning, tools disabled)
// instead of an endpoint that 404s at every call. Type-asserted at call
// time so test stubs need not implement it.
type connectorMCPSetter interface {
	SetConnectorEndpoint(endpoint string)
}

// askUserMCPSetter is the optional interface ClawExecutor implements so
// the engine can push the per-run ask-user MCP HTTP endpoint + bearer
// token (started with the sandbox) into the executor after the run
// starts (ADR-082 Phase 3). The executor sets
// Task.AskUserHTTPEndpoint/AskUserRunToken from it for sandboxed
// interactive nodes. Type-asserted at call time so test stubs need not
// implement it.
type askUserMCPSetter interface {
	SetAskUserEndpoint(endpoint, token string)
}

// startSandbox boots the run's sandbox container (if the workflow opts
// in), wires it into the executor, stashes the in-container workspace
// path, and returns a no-arg cleanup the caller must defer.
//
// Used by both [Engine.Run] (fresh launches) and the resume paths so
// resumed runs inherit the same filesystem/toolchain isolation as the
// original. Before this helper existed, resumeFromFailure / resumeFromPause
// skipped the bootstrap entirely, leaving e.sandbox == nil — tool nodes
// then ran on the host (host /bin/sh, host paths, host env), which broke
// recipes that depend on the container's toolchain (e.g. `set -o pipefail`
// requires a modern dash, host paths differ from /workspace, etc.).
//
// repoRoot is the absolute path of the git repo backing the run's
// workspace (used by sandbox driver to mount .git on worktree-active
// runs). Pass EngineRepoRoot(e.workDir) on resume when no
// worktreeContext is available.
//
// worktreeGitDir, when non-empty, is the absolute host path of the
// per-run worktree's git-private dir (`<repoRoot>/.git/worktrees/<run-id>`).
// Wiring it through lets the sandbox bind-mount it at the same absolute
// path inside the container so the worktree's `.git` pointer file
// resolves from in-container git commands. Empty disables the bind
// (non-worktree runs).
//
// A non-nil error means the sandbox was requested but couldn't start.
// The caller is responsible for failing the run; the returned cleanup
// is a noop in that case but safe to defer.
func (e *Engine) startSandbox(ctx context.Context, runID string, repoRoot string, worktreeGitDir string, inputs map[string]any) (func(), error) {
	// A hold on the scratch bank protects the sandbox a failed restore
	// started (restoreBankedScratch); a new sandbox starts without one.
	e.scratchBankHeld = false
	e.sandboxAdopted = false
	noopCleanup := func() {}
	// A warm continuation (ADR-183) adopts the sandbox its pause kept.
	if h := e.adoptedSandbox; h != nil {
		return e.adoptHeldSandbox(ctx, runID, h)
	}
	emitForSandbox := func(t store.EventType, data map[string]any) error {
		return e.emit(ctx, runID, t, "", data)
	}
	// A subbot child under a sandboxed parent executes in the PARENT's
	// sandbox — never in one of its own (see SubbotRequest.ParentSandbox).
	if e.sharedSandbox != nil && e.sharedSandbox.Run != nil {
		adopt, err := e.shouldAdoptSharedSandbox(ctx, emitForSandbox)
		if err != nil {
			return noopCleanup, err
		}
		if adopt {
			// A parent's artifact-files mount cannot carry this child's birth.
			// Until shared placement can serve a child-owned grant, refuse only
			// incarnation-scoped adoption; legacy placement is unchanged.
			if binding, ok := store.RunDataBindingFrom(ctx); ok && binding.Header().Protocol == store.IncarnationRunData {
				return noopCleanup, fmt.Errorf("runtime: shared sandbox cannot serve a child-owned run-files grant: %w", store.ErrRunDataCapability)
			}
			// A child adopting the parent's sandbox goes out through the
			// parent's proxy, whose rewriter is the parent's guard — the
			// child's secrets are unknown to it — and mounts nothing of its
			// own: `egress` and `file` serve none of the child's grants there,
			// `agent` only through a claude_code node.
			if err := refuseUnservableSecretGrants(e.workflow, e.backendResolver(), secretSinkService{
				sandboxed:  true,
				simulation: e.simulation != (Simulation{}),
				held:       e.secretHeld(),
			}); err != nil {
				return noopCleanup, err
			}
			// The child's credential admission (ADR-161 decision 4), on its
			// own nodes: it compiled at its dispatch, its legs reading the
			// vars its `with:` bound then, and it is judged here, before any
			// of its nodes spends. The parent's sandbox is its placement,
			// the home mount that sandbox carries included.
			if err := e.admitAdoptedCredentials(ctx, runID, inputs, emitForSandbox); err != nil {
				return noopCleanup, err
			}
			return e.adoptSharedSandbox(ctx, runID, emitForSandbox)
		}
	}
	var attachHost string
	localAttachmentsCleanup := noopCleanup
	if e.store != nil {
		if root := e.store.Root(); root != "" {
			attachHost = filepath.Join(root, "runs", runID, "attachments")
		} else {
			// No root to bind from: the attachments the run holds are fetched
			// into a directory of this run's own, which is what the sandbox
			// binds or seeds — and what the nodes open when there is none.
			dir, err := e.materializeAttachments(ctx, runID)
			if err != nil {
				return noopCleanup, err
			}
			if dir != "" {
				attachHost = dir
				e.attachmentsLocalDir = dir
				localAttachmentsCleanup = func() {
					e.attachmentsLocalDir = ""
					_ = os.RemoveAll(dir)
				}
			}
		}
	}
	runFilesHost, runFilesGrant, closeRunFiles, grantErr := e.runFilesForSandbox(ctx, runID)
	if grantErr != nil {
		localAttachmentsCleanup()
		return noopCleanup, grantErr
	}
	grantTransferred := false
	defer func() {
		if !grantTransferred {
			closeRunFiles()
		}
	}()

	bundleHost := e.resourceDirForRun()
	var secretVars map[string]any
	if workflowHasFileSecrets(e.workflow) {
		secretVars = e.resolveVars(inputs)
	}
	active, sbErr := resolveAndStartSandbox(ctx, SandboxParams{
		Workflow:                 e.workflow,
		RunID:                    runID,
		FriendlyName:             e.runName,
		RepoRoot:                 repoRoot,
		WorkspacePath:            e.workDir,
		Trust:                    e.trust,
		SecretVars:               secretVars,
		CLIOverride:              e.sandboxOverride,
		GlobalDefault:            e.sandboxDefault,
		DefaultImage:             e.sandboxDefaultImage,
		Environment:              projectEnvironmentOverlay(e.runEnv),
		HostStateOverride:        e.sandboxHostStateOverride,
		HostStateDefault:         e.sandboxHostStateDefault,
		Drivers:                  e.sandboxDrivers,
		RepoDevboxOverride:       e.repoDevboxOverride,
		EmitEvent:                emitForSandbox,
		Logger:                   e.logger,
		AttachmentsHostDir:       attachHost,
		AttachmentsContainerPath: attachmentsContainerPath,
		RunFilesHostDir:          runFilesHost,
		RunFilesGrant:            runFilesGrant,
		RunFilesContainerPath:    "/iterion/artifact-files",
		BundleHostDir:            bundleHost,
		BundleContainerPath:      "/run/iterion/bundle",
		WorktreeGitDir:           worktreeGitDir,
		SecretRewriter:           e.resolveSecretRewriter(),
		Simulation:               e.simulation != (Simulation{}),
		SecretHeld:               e.secretHeld(),
		BoardMCPHandler:          e.boardMCPHandler,
		BoardMCPConnectors:       e.boardMCPConnectors,
		EffectiveBackend:         e.backendResolver(),
		Routes:                   e.credentialRouteView(inputs),
		DetectedClawSpec:         e.detectedClawSpec(),
	})
	if sbErr != nil {
		localAttachmentsCleanup()
		return noopCleanup, sbErr
	}
	// No sandbox → every command of this run executes directly on this
	// host (the cloud runner pod under ITERION_SANDBOX_OVERRIDE=none, or
	// a local run without a sandbox declaration). The sandbox-side devbox
	// provisioning above never fires on that path, so the bot's/repo's
	// devbox.json is honoured here instead — installed on the host and
	// exposed on the run's PATH.
	hostDevboxCleanup := noopCleanup
	if active == nil {
		hostDevboxCleanup = e.provisionHostDevbox(ctx, runID)
	}
	// From here on the sandbox question is answered by what actually
	// happened, not by what the spec predicted: a sandbox-by-default run
	// on a host with no container runtime degrades to unsandboxed here
	// (resolveAndStartSandbox returns nil, nil), and a driver without host
	// bind mounts leaves attachmentsDir empty. attachmentPath must follow
	// that outcome or it hands agents container paths a host run cannot
	// open — the ENOENT-and-improvise failure attachment_path.go exists to
	// prevent, inverted.
	e.pinSandbox(active, true)
	cleanup := e.sandboxCleanup(ctx, runID, active, sandboxClosers{
		runFiles:            closeRunFiles,
		hostDevbox:          hostDevboxCleanup,
		localAttachments:    localAttachmentsCleanup,
		attachmentsLocalDir: e.attachmentsLocalDir,
	})
	grantTransferred = true
	return cleanup, nil
}

// pinSandbox settles the engine on the sandbox the run executes in — or on
// none — from what actually started: the attachments mapping, the share a
// subbot child adopts, the executor's sandbox, state dir and per-run
// listeners, and the in-container workspace. observe hands the live sandbox
// to the host observer: false when the sandbox is adopted, whose observer
// already watches it (a second checkpoint loop would push the same tree
// twice).
func (e *Engine) pinSandbox(active *activeSandbox, observe bool) {
	e.sandboxSettled = true
	e.attachmentsContainerDir = ""
	e.activeShare = nil
	if active != nil {
		e.attachmentsContainerDir = active.attachmentsDir
	}
	if active == nil || active.run == nil {
		// Settled WITHOUT a sandbox — the declared one degraded (no
		// container runtime), or none was declared. Say so, rather than
		// leaving the executor unable to tell "no sandbox" from "not
		// settled yet": a guard that must fail closed while the question
		// is open needs to hear the answer even when it is "no".
		if s, ok := e.executor.(sandboxSetter); ok {
			s.SetSandbox(nil)
		}
	}
	if active != nil && active.run != nil {
		// The facts a subbot child needs to execute in this sandbox.
		e.activeShare = &SharedSandbox{
			Run: active.run, WorkspaceFolder: active.workspaceFolder, SharedStateDir: active.sharedStateDir,
			BoardEndpoint: active.boardEndpoint, ConnectorEndpoint: active.connectorEndpoint,
			AskUserEndpoint: active.askUserEndpoint, AskUserToken: active.askUserToken,
			ScratchContainerLocal: active.scratchHostDir == "",
			CredentialHome:        active.credentialHome,
		}
		if s, ok := e.executor.(sandboxSetter); ok {
			s.SetSandbox(active.run)
		}
		if s, ok := e.executor.(sharedStateSetter); ok {
			s.SetSharedStateDir(active.sharedStateDir)
		}
		// Hand the live Run to the host observer (cloud runner) so it can
		// start mid-run file-secret refresh against the driver's
		// SecretFileRefresher. Must not block — the runner spawns its
		// refresh loop on a goroutine keyed to the run ctx.
		if observe && e.sandboxRunObserver != nil {
			e.sandboxRunObserver(active.run)
		}
		// C082: hand the per-run board MCP endpoint to the executor so it
		// can wire Task.BoardHTTPEndpoint/BoardRunToken for sandboxed
		// board-cap nodes. Empty when no listener started (no handler /
		// no board cap / start failed) — executor then leaves it disabled.
		if active.boardEndpoint != "" {
			if bs, ok := e.executor.(boardMCPSetter); ok {
				bs.SetBoardEndpoint(active.boardEndpoint)
			}
		}
		// #2758: the connector facade rides the same listener, but only when
		// the handler actually serves it (BoardMCPConnectors) — the cloud
		// runner pod's mux does not (#2632), and a node handed a 404 endpoint
		// fails per call instead of degrading with the delegate's warning.
		if active.connectorEndpoint != "" {
			if cs, ok := e.executor.(connectorMCPSetter); ok {
				cs.SetConnectorEndpoint(active.connectorEndpoint)
			}
		}
		// ADR-082 Phase 3: hand the per-run ask-user MCP endpoint + token
		// to the executor so it can wire Task.AskUserHTTPEndpoint/
		// AskUserRunToken for sandboxed interactive nodes. Empty when no
		// listener started (no interactive node / bind failure) — the
		// delegate then disables the tools loudly.
		if active.askUserEndpoint != "" {
			if as, ok := e.executor.(askUserMCPSetter); ok {
				as.SetAskUserEndpoint(active.askUserEndpoint, active.askUserToken)
			}
		}
		// Stash the in-container bind-mount target so resolveVars can
		// remap ${PROJECT_DIR} to a path processes RUNNING in the
		// sandbox can actually open.
		e.containerWorkspace = active.workspaceFolder
		if e.logger != nil {
			e.logger.Info("runtime: sandbox active (driver=%s, workspace=%s)", active.run.Driver(), active.workspaceFolder)
		}
	}
}

// sandboxClosers are the host-side resources a sandbox's teardown releases
// beside the sandbox itself, created with it in startSandbox.
type sandboxClosers struct {
	runFiles, hostDevbox, localAttachments func()
	// attachmentsLocalDir is the directory the run's attachments were
	// fetched into ("" when the store has a root to bind from).
	attachmentsLocalDir string
}

// sandboxCleanup is the teardown startSandbox hands its caller: it offers a
// run paused at an eligible human gate to the warm holder (ADR-183), which
// then owns the sandbox, and tears everything down otherwise.
func (e *Engine) sandboxCleanup(ctx context.Context, runID string, active *activeSandbox, c sandboxClosers) func() {
	return func() {
		if e.offerWarmHold(ctx, runID, active, c) {
			return
		}
		e.teardownSandbox(ctx, runID, active, c)
	}
}

// teardownSandbox ends a sandbox and the host resources started with it, on
// behalf of e — the engine that owns it last, whose workspace integrity the
// runner reads: the workspace HEAD and export, the run files, the scratch's
// bank (ADR-106), the shutdown.
func (e *Engine) teardownSandbox(ctx context.Context, runID string, active *activeSandbox, c sandboxClosers) {
	emitForSandbox := func(t store.EventType, data map[string]any) error {
		return e.emit(ctx, runID, t, "", data)
	}
	defer c.runFiles()
	c.hostDevbox()
	c.localAttachments()
	if active == nil {
		return
	}
	if active.run != nil {
		e.captureSandboxWorkspaceIntegrity(active.run)
		exportSandboxWorkspaceOnCleanup(active.run, e.logger, emitForSandbox)
		drainRunFilesOnCleanup(ctx, active.run, e.logger, emitForSandbox)
		e.bankScratchOnCleanup(ctx, runID, active)
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), sandboxShutdownTimeout)
	defer cancel()
	active.shutdown(cleanupCtx, e.logger)
}

// sandboxWorkspaceExportTimeout bounds the end-of-run pod→host workspace
// export (a tar stream of the whole workspace — sized for large repos,
// distinct from the 30s teardown bound).
const sandboxWorkspaceExportTimeout = 5 * time.Minute

// sandboxHeadCaptureTimeout bounds the single pod-side `git rev-parse`
// that records the workspace HEAD before the export.
const sandboxHeadCaptureTimeout = 30 * time.Second

// sandboxShutdownTimeout bounds the sandbox's own shutdown at teardown.
const sandboxShutdownTimeout = 30 * time.Second

// SandboxTeardownBudget bounds what the engine still does in a sandbox once
// its run was cancelled or parked, before it returns: the workspace HEAD
// capture, the export, the run-files drain, the scratch's bank (its archive
// and upload, its record, the resume of the processes its quiesce stopped —
// each on a budget of its own), the shutdown. The runner's lease covers that
// teardown, then its own post-engine steps (runner.LeaseUnwindCeiling).
const SandboxTeardownBudget = sandboxHeadCaptureTimeout + sandboxWorkspaceExportTimeout +
	sandboxRunFilesDrainTimeout +
	scratchBankTimeout + scratchBankRecordBudget + scratchResumeBudget +
	sandboxShutdownTimeout

// WorkspaceIntegrity is the sandbox-side git truth captured at teardown
// for export-based drivers (kubernetes), BEFORE ExportWorkspace streams
// the tree back to the host. Post-run consumers that read the HOST
// workspace (the cloud runner's banking and git-meta recording) hold it
// against what they see: a host tree whose HEAD is not PodHead means
// the export did not deliver the run's final state, and treating that
// as "no work" would silently lose the run (run 01a02a4b finished
// converged with its host clone still at the baseline — banked
// nothing, said nothing).
//
// The zero value (Applicable=false) means no export-based sandbox ran:
// the host tree IS the live tree and there is nothing to verify.
type WorkspaceIntegrity struct {
	Applicable bool   // an export-based sandbox ran; the host tree is a copy that must be verified
	PodHead    string // git HEAD inside the sandbox right before export ("" when the capture failed)
	CaptureErr string // why the capture failed; non-empty means PodHead is UNKNOWN, not "no commits"
}

// captureSandboxWorkspaceIntegrity records the sandbox-side workspace
// HEAD before the export runs, so post-run consumers can tell "the run
// made no commits" apart from "the export lost them". Only export-based
// drivers implement the capturer — bind-mount and noop drivers share
// the host tree and stay out of scope. A capture failure is recorded as
// unverifiable (CaptureErr), never silently skipped.
func (e *Engine) captureSandboxWorkspaceIntegrity(run sandbox.Run) {
	capturer, ok := run.(sandbox.WorkspaceHeadCapturer)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxHeadCaptureTimeout)
	defer cancel()
	head, err := capturer.CaptureWorkspaceHead(ctx)
	switch {
	case err != nil:
		e.workspaceIntegrity = WorkspaceIntegrity{Applicable: true, CaptureErr: err.Error()}
		if e.logger != nil {
			e.logger.Warn("runtime: sandbox-side workspace HEAD capture failed — the export cannot be verified against the run's final state: %v", err)
		}
	case head == "":
		// Workspace-less sandbox: nothing was populated, nothing to verify.
	default:
		e.workspaceIntegrity = WorkspaceIntegrity{Applicable: true, PodHead: head}
		if e.logger != nil {
			e.logger.Info("runtime: sandbox-side workspace HEAD %.12s captured for export verification", head)
		}
	}
}

// SandboxWorkspaceIntegrity reports the sandbox-side workspace state
// captured at teardown. Zero value when the run used no export-based
// sandbox (bind-mount, noop, or none) — the host workspace is then the
// live tree. Valid once Run/Resume has returned: the capture happens in
// the deferred sandbox cleanup, on the same goroutine.
func (e *Engine) SandboxWorkspaceIntegrity() WorkspaceIntegrity {
	return e.workspaceIntegrity
}

// exportSandboxWorkspaceOnCleanup performs the pod→host workspace
// write-back (ADR-082 Phase 3 blocker 1) at sandbox teardown: copy-based
// drivers (kubernetes) must export the pod workspace back BEFORE the
// sandbox is destroyed — the in-pod commits only exist there, and the
// host-side consumers that run after this cleanup (the deferred
// finalizeOnExit in Engine.Run — LIFO puts this cleanup first — and the
// cloud runner's recordRunGitMeta / diff capture after Run returns) read
// the HOST workspace. Drivers that share the host filesystem
// (docker bind mount, noop) don't implement the interface — no-op.
//
// Runs on its own background ctx: the run ctx is typically
// cancelled/expired by now, and a cancelled export would silently lose
// the run's work. A failure is loud (warn + event), never silent — it
// means un-pushed commits are about to be destroyed with the pod.
func exportSandboxWorkspaceOnCleanup(
	run sandbox.Run,
	logger *iterlog.Logger,
	emitEvent func(store.EventType, map[string]any) error,
) {
	exporter, ok := run.(sandbox.WorkspaceExporter)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxWorkspaceExportTimeout)
	defer cancel()
	if err := exporter.ExportWorkspace(ctx); err != nil {
		if logger != nil {
			logger.Warn("runtime: sandbox workspace export back to host FAILED — in-pod commits not visible host-side (a bot-side push, if any, still delivered them): %v", err)
		}
		_ = emitEvent(store.EventSandboxWorkspaceExportFailed, map[string]any{
			"driver": run.Driver(),
			"error":  err.Error(),
		})
		return
	}
	if logger != nil {
		logger.Info("runtime: sandbox workspace exported back to host")
	}
}

// sandboxRunFilesDrainTimeout bounds the read-back drain at teardown (a
// tar stream of the run-files tree, sized like the workspace export it
// shares the cleanup with — the whole teardown then fits the budget the
// runner's lease is unwound on).
const sandboxRunFilesDrainTimeout = 2 * time.Minute

// drainRunFilesOnCleanup performs the read-back drain (ADR-143 §3-4) at
// sandbox teardown: a driver that carries the run's declared read-back
// paths streams them into the run file store's dir BEFORE the sandbox is
// destroyed — the container's bytes only exist there, and the runner's
// uploadRunFiles bridges them into the durable store once the engine has
// returned. Drivers that share the host filesystem don't implement the
// export seam — no-op; a run that declared no read-back path drains
// nothing by construction.
//
// Runs on its own background ctx, like the workspace export beside it: a
// cancelled run still flushes what it produced. A loss is loud (warn +
// event), never silent — ADR-143 §4: a drain that fails, or lands its set
// short of members the host declined, must be distinguishable from a run
// that wrote nothing, and an empty or partial artifact-files panel is
// exactly the silence this ticket is about.
func drainRunFilesOnCleanup(
	originalCtx context.Context,
	run sandbox.Run,
	logger *iterlog.Logger,
	emitEvent func(store.EventType, map[string]any) error,
) {
	exporter, ok := run.(sandbox.WorkspaceExporter)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(originalCtx), sandboxRunFilesDrainTimeout)
	defer cancel()
	if err := exporter.ExportRunFiles(ctx); err != nil {
		// Every fact is read off the error the driver typed, never off
		// its text: a reader of the run groups losses by the token, finds
		// the members the host declined by name, and learns whether the
		// set may hold a raced attempt's leftovers.
		reason := sandbox.ReadBackLossReasonOf(err)
		if logger != nil {
			logger.Warn("runtime: sandbox run-files drain FAILED (%s) — what landed still uploads, so the panel may read partial rather than empty; the rest is lost with the sandbox (ADR-143): %v", reason, err)
		}
		data := map[string]any{
			"driver": run.Driver(),
			"reason": string(reason),
			"error":  err.Error(),
			// Always sent, both ways: a reader filtering the sets that may
			// carry stale members cannot tell a false from an absent field.
			"stale": sandbox.ReadBackStaleOf(err),
		}
		// The declined members, bounded at the source and here alike
		// (sandbox.ReadBackDeclinedListed): the event names the first ones
		// in dir and name order and counts every one — a count the loss
		// carries, never the length of what it names. The bound keeps the
		// event deliverable: an archive of a hundred thousand fifos would
		// otherwise ride one record of the run's stream, and an event the
		// store refuses says nothing at all.
		if count := sandbox.ReadBackDeclinedCountOf(err); count > 0 {
			declined := sandbox.ReadBackDeclinedOf(err)
			listed := make([]map[string]any, 0, min(len(declined), sandbox.ReadBackDeclinedListed))
			for _, m := range declined[:min(len(declined), sandbox.ReadBackDeclinedListed)] {
				listed = append(listed, map[string]any{"dir": m.Dir, "name": m.Name, "why": string(m.Why)})
			}
			data["declined"] = listed
			data["declined_count"] = count
		}
		_ = emitEvent(store.EventSandboxRunFilesDrainFailed, data)
		return
	}
	if logger != nil {
		logger.Info("runtime: sandbox run files drained back to host")
	}
}

// sharedSandboxIsCopyBased reports whether the parent's driver copies the
// workspace into its sandbox (kubernetes) rather than bind-mounting it:
// exactly the drivers that implement the write-through seam, because a
// copy is the only workspace a host-side write cannot reach.
func sharedSandboxIsCopyBased(run sandbox.Run) bool {
	_, ok := run.(sandbox.WorkspaceFileRefresher)
	return ok
}

// workflowHasPausingNode reports whether the workflow can park the run
// for an operator: a human node, an LLM node with a non-none interaction
// mode, or a node whose permission gate asks. A parked child is resumed
// OUTSIDE its parent, in an engine with no parent handle to adopt.
func workflowHasPausingNode(wf *ir.Workflow) bool {
	if wf == nil {
		return false
	}
	for _, n := range wf.Nodes {
		if _, ok := n.(*ir.HumanNode); ok {
			return true
		}
		// A permission gate that can ask parks its node whatever its
		// interaction mode. A launch may impose one the IR does not
		// declare: the child's own resume refuses that case
		// (refuseResumeOfSharedChild).
		if nodeGateCanAsk(n, wf) {
			return true
		}
	}
	return workflowHasInteractiveNode(wf)
}

// gateAsker is an executor that can tell whether the permission gate it arms
// for a node can pause the run to ask — from its own resolution, the run's
// override included, which a launch may impose on a child whose IR declares
// no gate.
type gateAsker interface {
	GateCanAsk(node ir.Node) bool
}

// childCanPause is workflowHasPausingNode for this engine's child: its
// declarations, and any gate its executor arms that can ask.
func (e *Engine) childCanPause() bool {
	if workflowHasPausingNode(e.workflow) {
		return true
	}
	ga, ok := e.executor.(gateAsker)
	if !ok || e.workflow == nil {
		return false
	}
	for _, n := range e.workflow.Nodes {
		if ga.GateCanAsk(n) {
			return true
		}
	}
	return false
}

// nodeGateCanAsk reports whether n's permission gate, as declared, can pause
// its run to ask — the policy's CanAsk: an LLM node whose resolved mode asks,
// or whose ask rules apply under a gate that is on (an ask rule takes
// precedence over deny). A tool node's permission is inert (C112), and a
// mode the gate cannot parse fails the node before it asks anything.
func nodeGateCanAsk(n ir.Node, wf *ir.Workflow) bool {
	nn, ok := n.(ir.LLMNode)
	if !ok {
		return false
	}
	mode, err := permission.ParseMode(ir.EffectivePermission(nn.GetPermission(), wf.Permission))
	if err != nil || mode == permission.ModeOff {
		return false
	}
	return mode == permission.ModeAsk || len(ir.EffectiveAskRules(nn, wf)) > 0
}

// shouldAdoptSharedSandbox decides what a child handed its parent's live
// sandbox does with it. Adopt is the rule; two declarations of the child
// are honoured or refused in words, never silently overridden:
//
//   - an explicit `sandbox: none` on the child is the operator's choice.
//     Under a bind-mount parent it is honoured (host and container share
//     the tree, the child's own resolution takes over); under a copy-based
//     parent it is refused, typed — the child's work would land on the
//     host, outside the tree the parent judges.
//   - a child that can pause (human gate, interactive node) is refused
//     under a copy-based parent: a parked child is resumed outside its
//     parent, in an engine with no handle to adopt, i.e. in a pod of its
//     own — the loss this mechanism exists to prevent.
func (e *Engine) shouldAdoptSharedSandbox(ctx context.Context, emitForSandbox func(store.EventType, map[string]any) error) (bool, error) {
	shared := e.sharedSandbox
	copyBased := sharedSandboxIsCopyBased(shared.Run)
	if declared := declaredSandboxFields(e.workflow); len(declared) > 0 {
		what := strings.Join(declared, ", ")
		if copyBased {
			return false, fmt.Errorf("subbot child declares a sandbox of its own (%s) under a parent sandboxed by a copy-based driver (%s): a sandbox of its own is a separate copy of the workspace, and its work would never reach the tree the parent judges — drop the declaration, declare it on the parent, or run the parent unsandboxed", what, shared.Run.Driver())
		}
		if e.logger != nil {
			e.logger.Warn("runtime: child declares a sandbox of its own (%s); honoured — the parent's sandbox (driver=%s, bind-mounted) is not adopted, the child resolves its own on the same tree", what, shared.Run.Driver())
		}
		if err := emitForSandbox(store.EventSandboxShared, map[string]any{
			"adopted": false, "driver": shared.Run.Driver(), "parent_run": e.parentRunID, "declared": declared,
			"reason": "the child declares a sandbox of its own (" + what + "); honoured on a bind-mount parent",
		}); err != nil && e.logger != nil {
			e.logger.Warn("runtime: emit sandbox_shared: %v", err)
		}
		return false, nil
	}
	if copyBased && e.childCanPause() {
		return false, fmt.Errorf("subbot child with a human gate, an interactive node or a permission gate that asks cannot execute in its parent's copy-based sandbox (%s): a parked child is resumed outside its parent, in a sandbox of its own, and its work diverges from the parent's tree — declare the gate in the parent, or run the parent unsandboxed", shared.Run.Driver())
	}
	if shared.ScratchContainerLocal && e.childCanPause() {
		return false, fmt.Errorf("subbot child with a human gate, an interactive node or a permission gate that asks cannot execute in its parent's sandbox (%s), whose ${PROJECT_SCRATCH_DIR} lives in the container: a parked child is resumed outside its parent, in a sandbox of its own, without that scratch — declare the gate in the parent, or give the parent a host-backed scratch", shared.Run.Driver())
	}
	// A child holding a sealed gateway credential cannot borrow the
	// parent's sandbox: the parent's proxy pins the PARENT's gateway host,
	// and the child's key would egress past a pin set that never named it
	// (an open parent: no proxy at all). NOT an error: the child falls
	// through to a sandbox of its own, whose proxy pins its own
	// credential — a refusal here would kill the run instead.
	if creds, ok := secrets.CredentialsFromContext(ctx); ok {
		if key, baseURL, err := creds.GatewayCredentialForRoute(secrets.ProviderOpenAICompatible); err == nil && key != "" && baseURL != "" {
			if emitErr := emitForSandbox(store.EventSandboxShared, map[string]any{
				"adopted": false, "driver": shared.Run.Driver(), "parent_run": e.parentRunID,
				"reason": "the child holds a sealed gateway credential for " + (compatgw.Config{BaseURL: baseURL}).Host() + "; the parent's proxy pins the parent's gateway",
			}); emitErr != nil && e.logger != nil {
				e.logger.Warn("runtime: emit sandbox_shared: %v", emitErr)
			}
			return false, nil
		}
	}
	return true, nil
}

// declaredSandboxFields lists what a workflow declares about its own
// sandbox — at workflow level and on its nodes — as the fields it sets.
// Empty when the workflow inherits (no spec, or `sandbox: auto` alone). A
// declaration is the operator's choice: honoured where a sandbox of its own
// can share the parent's tree, refused where it cannot, never replaced in
// silence.
func declaredSandboxFields(wf *ir.Workflow) []string {
	if wf == nil {
		return nil
	}
	out := sandboxSpecFields(wf.Sandbox, "")
	ids := make([]string, 0, len(wf.Nodes))
	for id := range wf.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		var spec *ir.SandboxSpec
		switch nn := wf.Nodes[id].(type) {
		case *ir.AgentNode:
			spec = nn.Sandbox
		case *ir.JudgeNode:
			spec = nn.Sandbox
		}
		out = append(out, sandboxSpecFields(spec, id+".")...)
	}
	return out
}

func sandboxSpecFields(s *ir.SandboxSpec, prefix string) []string {
	if s == nil {
		return nil
	}
	var f []string
	add := func(name string) { f = append(f, prefix+name) }
	switch s.Mode {
	case "none", "inline":
		add("mode=" + s.Mode)
	}
	if s.Image != "" {
		add("image")
	}
	if s.Build != nil {
		add("build")
	}
	if len(s.Mounts) > 0 {
		add("mounts")
	}
	if len(s.Env) > 0 {
		add("env")
	}
	if s.User != "" {
		add("user")
	}
	if s.PostCreate != "" {
		add("post_create")
	}
	if s.WorkspaceFolder != "" {
		add("workspace_folder")
	}
	if s.HostState != "" && s.HostState != "auto" {
		add("host_state")
	}
	if n := s.Network; n != nil && (n.Mode != "" || n.Preset != "" || len(n.Rules) > 0) {
		add("network")
	}
	return f
}

// sharedLineage is what a child's last sandbox_shared record says of the
// parent's sandbox it executed in.
type sharedLineage struct {
	copyBased             bool
	scratchContainerLocal bool
}

// readSharedLineage reads runID's last sandbox_shared record. A child whose
// last record adopted nothing, or that has none, executed in a sandbox of
// its own.
func readSharedLineage(ctx context.Context, st store.RunStore, runID string) (sharedLineage, error) {
	evs, err := st.LoadEvents(ctx, runID)
	if err != nil {
		return sharedLineage{}, fmt.Errorf("runtime: resume run %q: the record of the sandbox it executed in cannot be read: %w", runID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		ev := evs[i]
		if ev.Type != store.EventSandboxShared {
			continue
		}
		if adopted, ok := ev.Data["adopted"].(bool); ok && !adopted {
			return sharedLineage{}, nil
		}
		var l sharedLineage
		l.copyBased, _ = ev.Data["copy_based"].(bool)
		l.scratchContainerLocal, _ = ev.Data["scratch_container_local"].(bool)
		return l, nil
	}
	return sharedLineage{}, nil
}

// refusalFor is the refusal a resume of child r on its own meets for this
// lineage given the consents it carries, or nil once it has every one it
// needs. A copy-based sandbox: a resume elsewhere starts a fresh copy of the
// workspace, and the child's later commits never reach the parent's tree —
// force accepts that. A scratch that lives in the parent's container: a
// child parked for any reason — a declared gate is refused at adoption, but a
// recovery pause, an operator's pause or a cost cap park it all the same —
// resumes without it, which only the scratch's own consent accepts, never
// force. A lineage that is both (a kubernetes parent) needs both: the
// scratch's loss is refused first, naming the divergence. Bind-mount
// lineages with a host-backed scratch resume freely.
func (l sharedLineage) refusalFor(r *store.Run, force, accept bool) error {
	needForce := l.copyBased && !force
	needScratch := l.scratchContainerLocal && !accept
	if needScratch {
		refusal := &RuntimeError{
			Code:    ErrCodeScratchNotPortable,
			Message: fmt.Sprintf("run %s executed in its parent run %s's sandbox, whose ${PROJECT_SCRATCH_DIR} lives in the container; resumed on its own it would start without that scratch", r.ID, r.ParentRunID),
			Hint:    "cancel this child and resume the parent: it re-runs the subbot fresh in its sandbox; or resume this child accepting the scratch's loss (--accept-scratch-loss) to run it without the parent's scratch, where what it writes never reaches the parent's",
		}
		if needForce {
			return withForceableChange(refusal, "and its parent's sandbox was copy-based: resumed on its own it would also start a fresh copy of the workspace, whose later commits do not reach the parent's tree", "that divergence needs --force too", true)
		}
		if l.copyBased {
			// --force was given for the divergence, and still needs giving.
			refusal.Hint += "; keep --force: the copy-based lineage's divergence still needs it"
		}
		return refusal
	}
	if needForce {
		refusal := &RuntimeError{
			Code:    ErrCodeResumeInvalid,
			Message: fmt.Sprintf("run %s executed in its parent run %s's copy-based sandbox; resumed on its own it would start a fresh copy of the workspace and its work would diverge from the parent's tree", r.ID, r.ParentRunID),
			Hint:    "cancel this child and resume the parent: it re-runs the subbot fresh in its sandbox; or resume this child with --force to run it in a sandbox of its own, where its later commits do not reach the parent's tree",
		}
		if l.scratchContainerLocal {
			// The scratch's loss was accepted, and still needs accepting.
			refusal.Hint += "; keep --accept-scratch-loss: the parent's container-local scratch still does not travel"
		}
		return refusal
	}
	return nil
}

// ValidateResumeLineage is the engine's refusal of a subbot child resumed on
// its own, run by the resume surface before anything moves the run: an
// operator hears it synchronously, and a cloud resume is refused before the
// publisher flips the run to queued. Waived as the engine waives it
// (sharedLineage.refusalFor).
func ValidateResumeLineage(ctx context.Context, st store.RunStore, r *store.Run, force, accept bool) error {
	if r == nil || r.ParentRunID == "" {
		return nil
	}
	l, err := readSharedLineage(ctx, st, r.ID)
	if err != nil {
		return err
	}
	return l.refusalFor(r, force, accept)
}

// refuseResumeOfSharedChild refuses to resume, outside its parent, a child
// whose lineage does not travel (sharedLineage.refusalFor). Nil when this
// engine holds a parent handle to adopt. The consents the lineage needs
// resume it on its own, and the record says which were given.
func (e *Engine) refuseResumeOfSharedChild(ctx context.Context, r *store.Run) error {
	if r == nil || r.ParentRunID == "" || (e.sharedSandbox != nil && e.sharedSandbox.Run != nil) {
		return nil
	}
	l, err := readSharedLineage(ctx, e.store, r.ID)
	if err != nil {
		return err
	}
	if !l.copyBased && !l.scratchContainerLocal {
		return nil
	}
	if refusal := l.refusalFor(r, e.forceResume, e.acceptScratchLoss); refusal != nil {
		return refusal
	}
	forsake := map[string]any{"adopted": false, "parent_run": r.ParentRunID}
	var starts []string
	if l.copyBased {
		forsake["forced"] = true
		starts = append(starts, "a sandbox of its own — a fresh copy of the workspace — whose later commits do not reach the parent's tree")
	}
	if l.scratchContainerLocal {
		forsake["accepted"] = true
		starts = append(starts, "no scratch: the parent's lived in its container, and what this child writes there never reaches the parent's")
	}
	forsake["reason"] = "resumed outside the parent, with " + strings.Join(starts, "; and ")
	if e.logger != nil {
		e.logger.Warn("runtime: run %s executed in its parent run %s's sandbox; resumed on its own it starts with %s", r.ID, r.ParentRunID, strings.Join(starts, "; and "))
	}
	// Recorded once the resume runs (recordPendingForsake): a later check
	// that still refuses this resume must leave the lineage refusing the
	// child's next one.
	e.pendingForsake = forsake
	return nil
}

// recordPendingForsake writes the lineage forsake a lone resume of a child
// decided before its claim, now that the resume runs past its checks.
func (e *Engine) recordPendingForsake(ctx context.Context, runID string) {
	if e.pendingForsake == nil {
		return
	}
	data := e.pendingForsake
	e.pendingForsake = nil
	if err := e.emit(ctx, runID, store.EventSandboxShared, "", data); err != nil && e.logger != nil {
		e.logger.Warn("runtime: emit sandbox_shared: %v", err)
	}
}

// adoptSharedSandbox settles this run on a PARENT run's live sandbox: the
// executor routes every command through the parent's driver handle,
// ${PROJECT_DIR} remaps to the parent's in-container workspace, and the
// files this run mirrored into the host workdir before this point (its
// bundle's skills) are written through into a copy-based sandbox, which
// would otherwise never see them. No Prepare, no Start, no Cleanup: the
// parent owns the sandbox's lifecycle; cleanup removes only this child's
// staged devbox project. Grandchildren inherit the scoped handle via activeShare.
func (e *Engine) adoptSharedSandbox(ctx context.Context, runID string, emitForSandbox func(store.EventType, map[string]any) error) (func(), error) {
	if err := e.clearBorrowedSandboxResources(ctx); err != nil {
		return nil, err
	}
	// Copy the inherited handle metadata; a child must not replace the
	// parent's PATH or the handle passed to a sibling.
	shared := e.sharedSandbox
	scopedRun, devboxCleanup := e.provisionSharedChildDevbox(ctx, runID, shared.Run)
	if scopedRun != shared.Run {
		sharedValue := *shared
		shared = &sharedValue
		shared.Run = scopedRun
	}
	e.sandboxSettled = true
	e.attachmentsContainerDir = ""
	e.activeShare = shared
	e.containerWorkspace = shared.WorkspaceFolder
	if s, ok := e.executor.(sandboxSetter); ok {
		s.SetSandbox(shared.Run)
	}
	if s, ok := e.executor.(sharedStateSetter); ok && shared.SharedStateDir != "" {
		s.SetSharedStateDir(shared.SharedStateDir)
	}
	// The parent's per-run listeners serve the child too: board-capability
	// and interactive nodes would otherwise read as configured-but-dead.
	if bs, ok := e.executor.(boardMCPSetter); ok && shared.BoardEndpoint != "" {
		bs.SetBoardEndpoint(shared.BoardEndpoint)
	}
	if cs, ok := e.executor.(connectorMCPSetter); ok && shared.ConnectorEndpoint != "" {
		cs.SetConnectorEndpoint(shared.ConnectorEndpoint)
	}
	if as, ok := e.executor.(askUserMCPSetter); ok && shared.AskUserEndpoint != "" {
		as.SetAskUserEndpoint(shared.AskUserEndpoint, shared.AskUserToken)
	}
	// The host observer (cloud runner) registers this run against the
	// shared handle — the child's own file-secret refresh rides it.
	if e.sandboxRunObserver != nil {
		e.sandboxRunObserver(shared.Run)
	}
	copyBased := sharedSandboxIsCopyBased(shared.Run)
	pushed := 0
	if refresher, ok := shared.Run.(sandbox.WorkspaceFileRefresher); ok {
		// clearBorrowedSandboxResources emptied every borrowed entry in the
		// copy above — the parent's engine-owned skills copy among them, saved
		// by beginRunResources and restored when this child's scope ends. This
		// refills them from the child's host mirror.
		var werr error
		pushed, werr = writeThroughMirroredSkills(ctx, e.workDir, e.trust, refresher, e.logger)
		if werr != nil {
			return devboxCleanup, fmt.Errorf("runtime: the engine-owned skills copy did not land in the adopted sandbox, whose own copy was emptied for this child; a reader would report every name it cannot find as not covered: %w", werr)
		}
	}
	// What the child does NOT get in a shared sandbox, said once, in the
	// events: its own file secrets are not materialised at adoption (no
	// Prepare of its own — the refresh loop the observer starts writes
	// them through on its next tick, on drivers that refresh).
	fileSecrets := workflowHasFileSecrets(e.workflow)
	if fileSecrets && e.logger != nil {
		e.logger.Warn("runtime: child declares file secrets; in the parent's sandbox they are not materialised at start (the refresh loop writes them through on its first tick, on drivers that refresh)")
	}
	// The parent's listeners are the child's: the board handler is
	// service-wide and the ask-user listener serves only the tool surface
	// (interaction semantics stay host-side, per run). A listener the parent
	// never started is one the child does not get — the delegate falls back
	// per node, loudly, and the event says so.
	wantsBoard := workflowHasBoardCapability(e.workflow, e.trust)
	wantsAskUser := workflowHasInteractiveNode(e.workflow)
	if e.logger != nil {
		if wantsBoard && shared.BoardEndpoint == "" {
			e.logger.Warn("runtime: child declares board.* capabilities but the parent's sandbox has no board MCP listener (the parent declares none): board-emit is disabled for the child's nodes")
		}
		if wantsAskUser && shared.AskUserEndpoint == "" {
			e.logger.Warn("runtime: child has interactive nodes but the parent's sandbox has no ask-user MCP listener (the parent has no interactive node): native ask_user is disabled, the JSON protocol fallback applies")
		}
	}
	devboxDeclared := fileExists(filepath.Join(e.resourceDirForRun(), "devbox.json"))

	if e.logger != nil {
		e.logger.Info("runtime: executing in the parent run's sandbox (driver=%s, workspace=%s, copy_based=%v, files written through=%d)", shared.Run.Driver(), shared.WorkspaceFolder, copyBased, pushed)
	}
	record := map[string]any{
		"adopted": true, "driver": shared.Run.Driver(), "workspace": shared.WorkspaceFolder,
		"parent_run": e.parentRunID, "copy_based": copyBased, "scratch_container_local": shared.ScratchContainerLocal,
		"skills_written_through": pushed,
		"file_secrets_declared":  fileSecrets, "devbox_declared": devboxDeclared,
		"board_endpoint_inherited": shared.BoardEndpoint != "", "ask_user_inherited": shared.AskUserEndpoint != "",
		"attachments_mounted": false,
	}
	if !copyBased && !shared.ScratchContainerLocal {
		if err := emitForSandbox(store.EventSandboxShared, record); err != nil && e.logger != nil {
			e.logger.Warn("runtime: emit sandbox_shared: %v", err)
		}
		return devboxCleanup, nil
	}
	// A lone resume of this child is refused from this record
	// (refuseResumeOfSharedChild): written within its budget, or the child
	// does not run here — a resume could not tell what it would lose.
	rctx, cancel := context.WithTimeout(ctx, e.recordWriteBudget())
	defer cancel()
	if err := e.emitRecord(rctx, runID, store.EventSandboxShared, record); err != nil {
		devboxCleanup()
		return func() {}, fmt.Errorf("runtime: run %s cannot execute in its parent's sandbox: the record a resume of it decides from could not be written: %w", runID, err)
	}
	return devboxCleanup, nil
}

// writeThroughMirroredSkills pushes what the run mirrored into the host
// workdir's .claude/ for its agents — bundle/plugin/library skills, the
// engine-owned copy of the bundle's skills (owned_skills.go, what a tool
// node parsing an `iterion:` block reads),
// plugin commands and agents, the merged hooks settings — into a copy-based
// sandbox through the driver's write-through seam. The parent's own files
// are already in its copy (rewriting them is idempotent: the host mirror
// already applied the collision policy, workspace first); the child's are
// what the copy lacks. Each write is bounded on its own. Returns the count
// written; a failed write is logged and skipped — a skill the agent cannot
// read is a degraded run, not a dead one.
//
// It walks childResourcePaths — the entries clearBorrowedSandboxResources has
// just emptied in the copy — so whatever the reset removes, this refills.
//
// The engine-owned copy is the ONE exception, and returns an error. Its
// directory was emptied in the container a moment ago so the parent's names
// could not answer for this child; a file that then fails to land leaves the
// child with a copy that is partly or wholly missing, and a reader finding no
// entry for a name reports it as not covered. That is a security verdict
// quietly downgraded — the outcome the reset exists to prevent — so adoption
// fails closed at both halves or neither.
func writeThroughMirroredSkills(ctx context.Context, workDir string, trust store.RunTrust, refresher sandbox.WorkspaceFileRefresher, logger *iterlog.Logger) (int, error) {
	const perFile = 30 * time.Second
	// Every READ here crosses a boundary: what it reads is pushed into the
	// container the agent runs in. So the reads go through the workspace
	// handle too, not only the writes — the walk filter below guards which
	// entries are visited and nothing else, and os.ReadFile/os.Stat follow a
	// link wherever it points. On the cloud runner the host on the other end
	// of such a link is the pod: its credentials file, its service-account
	// token, its environ.
	wr, oerr := openWorkspaceRoot(workDir, trust)
	if oerr != nil {
		return 0, fmt.Errorf("runtime: open the workspace handle for write-through: %w", oerr)
	}
	defer wr.Close()
	n := 0
	var ownedErr error
	push := func(path string, owned bool) {
		rel, rerr := filepath.Rel(workDir, path)
		if rerr != nil {
			if owned && ownedErr == nil {
				ownedErr = fmt.Errorf("runtime: %s is not under the run workspace %s: %w", path, workDir, rerr)
			}
			return
		}
		body, rerr := wr.ReadFile(path)
		if rerr != nil {
			if owned && ownedErr == nil {
				ownedErr = fmt.Errorf("runtime: read %s for write-through: %w", rel, rerr)
			}
			return
		}
		wctx, cancel := context.WithTimeout(ctx, perFile)
		defer cancel()
		if werr := refresher.RefreshWorkspaceFile(wctx, filepath.ToSlash(rel), body); werr != nil {
			if owned && ownedErr == nil {
				ownedErr = fmt.Errorf("runtime: write %s into the shared sandbox: %w", rel, werr)
			}
			if logger != nil {
				logger.Warn("runtime: write-through of %s into the shared sandbox failed: %v", rel, werr)
			}
			return
		}
		n++
	}
	for _, name := range childResourcePaths {
		owned := name == ownedSkillsDirName
		root := filepath.Join(workDir, ".claude", name)
		// A root that does not exist is an entry this run has nothing for
		// (settings.json is a file root: the walk visits it alone). Any other
		// error inside the owned copy is a file that will not land.
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				if owned && ownedErr == nil && (path != root || !errors.Is(err, fs.ErrNotExist)) {
					ownedErr = fmt.Errorf("runtime: walk %s for write-through: %w", path, err)
				}
				return nil
			}
			// The walk filter differs by lane. On an UNTRUSTED checkout it is
			// IsRegular, not !IsDir: WalkDir does not descend into a symlinked
			// DIRECTORY, but it reports a symlinked FILE with IsDir() == false
			// and the read would follow it — carrying an arbitrary host file
			// into the container under a name the checkout chose. A link that
			// stays inside the workspace loses nothing: its bytes are the
			// checkout's own and already in the copy. On a TRUSTED workspace the
			// filter stays the pre-handle !IsDir(): the operator's own
			// arrangement (a skills entry symlinked into a shared dotfiles
			// tree) rides today and keeps riding — ADR-162 leaves a trusted
			// run's behavior unchanged outside the points it names, and this
			// walk is not one of them.
			if d.Type().IsRegular() || (trust.Trusted() && !d.IsDir()) {
				push(path, owned)
				return nil
			}
			// A skipped link is said, never silent: on the untrusted lane the
			// reader of the child's copy would otherwise report the name not
			// covered with no trace of why.
			if !trust.Trusted() && d.Type()&os.ModeSymlink != 0 && logger != nil {
				rel := path
				if r, rerr := filepath.Rel(workDir, path); rerr == nil {
					rel = filepath.ToSlash(r)
				}
				logger.Warn("runtime: write-through skips the symlinked %s — an untrusted workspace's links never cross into the child's sandbox", rel)
			}
			return nil
		})
	}
	return n, ownedErr
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
