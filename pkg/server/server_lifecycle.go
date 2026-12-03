package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/SocialGouv/iterion/pkg/alert"
	"github.com/SocialGouv/iterion/pkg/auth/oidc"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/eventbus"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/lease"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/secure/httpdial"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/usernotify"
	"github.com/SocialGouv/iterion/pkg/usernotify/webpush"
)

// Forge refresh cadence. The invariant is Lead > tick period: a GitHub App
// installation token lives 1h and RunOnce only refreshes what expires within
// Lead, so with Lead below the tick period a token can go from "not yet due"
// to "expired" between two ticks. The refresh then lands AT expiry — and
// because the next mint inherits that phase (mint at T ⇒ expiry T+1h ⇒ next
// mint at the first tick ≥ T+1h−Lead), the connection locks onto an
// always-refreshed-at-death cycle: any run whose launch minute sits just
// before the lock point is sealed a token with seconds of life, its clones
// and pushes failing "Invalid username or token" / "could not read Username"
// (Senti's hourly `17 * * * *` vs a :17:24 lock, 2026-09-03). With
// Lead > tick, every token is re-minted 5–15 minutes BEFORE expiry, so a
// sealed token always carries at least Lead − tick of remaining life.
const (
	forgeRefreshLead = 15 * time.Minute
	forgeRefreshTick = 10 * time.Minute
)

// Addr returns the actual bound address (host:port) once ListenAndServe has
// successfully created its listener. It blocks until the listener is ready or
// the context is cancelled. Used by the desktop host when Port=0 was passed
// and the OS picks the port.
func (s *Server) Addr() string {
	<-s.addrReady
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Handler exposes the fully configured HTTP surface for an in-process host.
// The returned handler keeps the server's auth, CSRF, route recording and
// WebSocket behavior intact; callers only rewrite the URL prefix before
// dispatching to it.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// StartEmbedded starts the local background services without opening a
// listener. WorkspaceHost uses this so one process can keep several complete
// project runtimes alive behind a single public HTTP address.
func (s *Server) StartEmbedded() error {
	s.embeddedOnce.Do(func() {
		if s.forgeRoutingDefaultErr != nil {
			s.embeddedErr = s.forgeRoutingDefaultErr
			return
		}
		if s.cfg.Mode == "cloud" {
			s.embeddedErr = fmt.Errorf("server: cloud runtime cannot be embedded in a local workspace host")
			return
		}
		if s.cfg.Superseded {
			s.embeddedErr = fmt.Errorf("server: superseded runtime cannot start embedded workers")
			return
		}
		if s.cfg.RecoveryPassive {
			if s.runs != nil {
				if s.cfg.EventsBus != nil {
					s.runs.SetEventPublisher(s.cfg.EventsBus)
				} else {
					s.localEvents = eventbus.NewInProcBus(s.logger)
					s.runs.SetEventPublisher(s.localEvents)
				}
			}
			return
		}
		if s.runs != nil {
			s.goUntilShutdown("server.stagedUploadReaper", s.runStagedUploadReaper)
		}
		if s.pipelineAdmissionEnabled() {
			s.goUntilShutdown("server.pipelineAdmissionLoop", s.runPipelineAdmissionLoop)
		}
		s.wirePipelineReservations(s.runs)
		if s.runs != nil && s.cfg.NativeTrackerStore != nil {
			s.watchCoord = startWatchCoordinator(s.runs, s.cfg.NativeTrackerStore, s.logger)
		}
		if s.cfg.NativeTrackerStore != nil && s.cfg.TriggerStore != nil {
			var nudger trigger.Nudger
			if s.cfg.Dispatcher != nil {
				nudger = s.cfg.Dispatcher
			}
			var launcher trigger.Launcher
			if s.runs != nil {
				launcher = s.triggerLauncher()
			}
			s.triggerCoord = StartTriggerCoordinator(
				s.cfg.NativeTrackerStore,
				s.cfg.TriggerStore,
				nudger,
				launcher,
				s.scheduleGate(),
				s.cfg.EventsBus,
				s.logger,
				s.cfg.Store,
			)
		}
		if s.runs != nil {
			if s.cfg.EventsBus != nil {
				s.runs.SetEventPublisher(s.cfg.EventsBus)
			} else if s.triggerCoord != nil {
				s.runs.SetEventPublisher(s.triggerCoord.Bus())
			} else {
				s.localEvents = eventbus.NewInProcBus(s.logger)
				s.runs.SetEventPublisher(s.localEvents)
			}
		}
		s.startAssistantRunWatches()
		s.startAssistantMissions()
		s.startUserNotify()
		s.startOperatorAlerts()
		s.startGateReconciler()
		s.startForgePublishGrantExpiry()
		s.startBoardSync()
		s.startGateAutofix()
		s.startOutcomeRouter()
	})
	return s.embeddedErr
}

// ListenAndServe starts the HTTP server.
func (s *Server) ListenAndServe() error {
	if s.forgeRoutingDefaultErr != nil {
		// A refused configuration is a boot failure, before the bind.
		close(s.addrReady)
		return s.forgeRoutingDefaultErr
	}
	ln, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		// Even on error, signal Addr() so callers don't block forever.
		close(s.addrReady)
		return err
	}
	s.listener = ln
	// Reflect the OS-chosen port back into the config so logging and the
	// origin allowlist see the real port (Port=0 mode).
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.cfg.Port = tcpAddr.Port
	}
	// The listener bind is the last fallible boot step. Only now may a new
	// generation advance the durable high-water mark: a bad dependency,
	// configuration, metrics bind, or HTTP bind must leave the previous
	// generation restartable. No request or background worker can race this
	// callback because Serve has not started yet.
	if s.cfg.ClaimRunnerEpoch != nil {
		highWater, superseded, claimErr := s.cfg.ClaimRunnerEpoch()
		if claimErr != nil {
			_ = ln.Close()
			close(s.addrReady)
			return fmt.Errorf("server: claim rollout epoch: %w", claimErr)
		}
		s.cfg.HighWaterEpoch = highWater
		s.cfg.Superseded = superseded
	}
	close(s.addrReady)
	// A process that started below the durable rollout high-water mark is
	// deliberately kept alive so /healthz and /readyz explain why the pod is
	// parked. It must not, however, start any of the background coordinators
	// below: several of them win one-shot CAS claims before launching a run,
	// and the queue fence would then reject that launch after the claim was
	// irreversibly consumed. Serve diagnostics only; readiness keeps this pod
	// out of the Service and the queue layer remains the publication backstop.
	if s.cfg.Superseded {
		s.logger.Error("server: superseded epoch — background workers disabled; serving diagnostics only")
		s.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				s.handleHealthz(w, r)
			case "/readyz":
				s.handleReadyz(w, r)
			default:
				s.httpErrorCode(w, r, http.StatusServiceUnavailable, "server_generation_superseded", "server generation superseded")
			}
		})
		return s.server.Serve(ln)
	}

	if s.cfg.RecoveryPassive {
		// The event publisher is part of an explicit run's normal persistence
		// and streaming path. This local bus has no subscribers in passive
		// mode, so it cannot wake a watch or reconciliation worker; retaining
		// it lets a Copi turn resumed by the operator stream its own outcome.
		if s.runs != nil {
			if s.cfg.EventsBus != nil {
				s.runs.SetEventPublisher(s.cfg.EventsBus)
			} else {
				s.localEvents = eventbus.NewInProcBus(s.logger)
				s.runs.SetEventPublisher(s.localEvents)
			}
		}
		s.logger.Warn("server: RECOVERY-PASSIVE mode active — no autonomous workers are running; assistant chat and explicit run controls remain available")
		displayHost := s.cfg.Bind
		if displayHost == "127.0.0.1" || displayHost == "::1" || displayHost == "" {
			displayHost = "localhost"
		}
		s.logger.Info("Recovery-passive editor server listening on http://%s:%d", displayHost, s.cfg.Port)
		return s.server.Serve(ln)
	}
	// Sweep abandoned staged uploads in the background. Without this,
	// attachments uploaded for runs that never launched (operator closed
	// the modal, browser crashed mid-upload, etc.) accumulate — under
	// <store>/uploads/ on a local store, as staged_uploads records and
	// their blobs in cloud — until the disk or the bucket fills. The reaper
	// sweeps through the run store's staging seam (store.StagingStore),
	// removing what is older than uploadStagingTTL, says a failure at warn
	// level, and stops when s.shutdown closes.
	if s.runs != nil {
		s.goUntilShutdown("server.stagedUploadReaper", s.runStagedUploadReaper)
	}
	// Studio's built-in pipeline launcher: start ready tickets (dragged into
	// Todo) when a concurrency slot frees. Only when no external dispatcher
	// owns the board (which would otherwise race to claim the same tickets).
	if s.pipelineAdmissionEnabled() {
		s.goUntilShutdown("server.pipelineAdmissionLoop", s.runPipelineAdmissionLoop)
	}
	// Teach the run service's concurrency gate about slots held open by
	// pipelines that died and need a human. Wired regardless of the admission
	// loop: the FIFO drain and every non-board launch path go through the same
	// gate, and they run even when an external dispatcher owns the board.
	s.wirePipelineReservations(s.runs)
	// MVP3b: fan native-board issue-state transitions out to runs that
	// subscribed (Run.WatchedIssueIDs). No-op when no native tracker is
	// wired or the events tail can't start.
	if s.runs != nil && s.cfg.NativeTrackerStore != nil {
		s.watchCoord = startWatchCoordinator(s.runs, s.cfg.NativeTrackerStore, s.logger)
	}
	// Event-driven trigger spine: tail board transitions → match stored
	// subscriptions → promote matching cards (the dispatcher then claims
	// them). No-op when no TriggerStore is wired. The dispatcher Manager
	// doubles as the nudger so a promoted card dispatches now, not at poll.
	if s.cfg.NativeTrackerStore != nil && s.cfg.TriggerStore != nil {
		var nudger trigger.Nudger
		if s.cfg.Dispatcher != nil {
			nudger = s.cfg.Dispatcher
		}
		var launcher trigger.Launcher
		if s.runs != nil {
			launcher = s.triggerLauncher()
		}
		s.triggerCoord = StartTriggerCoordinator(s.cfg.NativeTrackerStore, s.cfg.TriggerStore, nudger, launcher, s.scheduleGate(), s.cfg.EventsBus, s.logger, s.cfg.Store)
	}
	// Cloud counterpart: the multi-tenant Mongo board spine (board_events
	// poll-tail → NATS bus → evaluator with the atomic consume effect).
	// Distinct from the local branch above — cloud wires no
	// NativeTrackerStore; the board dispatcher below stays the promote
	// path's launch authority and 5s safety net.
	if s.cfg.NativeTrackerStore == nil && s.cfg.CloudBoardCoordinator != nil && s.cfg.TriggerStore != nil && s.runs != nil {
		s.cloudTriggerCoord = StartCloudTriggerCoordinator(
			s.cfg.CloudBoardCoordinator, s.cfg.TriggerStore,
			s.triggerLauncher(),
			s.boardProjection(), s.cfg.EventsBus, s.logger, s.cfg.Store)
	}
	// Wire the run-completion source onto the process's single event spine
	// (the injected EventsBus, which the trigger coordinator also rides
	// when active; its own InProcBus otherwise) so every consumer —
	// trigger evaluator, usernotify — sees the same run-outcome stream.
	if s.runs != nil {
		if s.cfg.EventsBus != nil {
			s.runs.SetEventPublisher(s.cfg.EventsBus)
		} else if s.triggerCoord != nil {
			s.runs.SetEventPublisher(s.triggerCoord.Bus())
		} else {
			s.localEvents = eventbus.NewInProcBus(s.logger)
			s.runs.SetEventPublisher(s.localEvents)
		}
	}
	s.startAssistantRunWatches()
	s.startAssistantMissions()
	s.startUserNotify()
	s.startOperatorAlerts()
	s.startGateReconciler()
	s.startForgePublishGrantExpiry()
	s.startBoardSync()
	s.startGateAutofix()
	s.startOutcomeRouter()
	s.startRunOutcomeSpine()
	s.startConnectorWorker()
	s.startConnectorPollers()
	// Sweep abandoned OIDC PendingAuth entries — a user who clicks
	// "Sign in with Google" then closes the tab never returns to
	// trigger the lazy eviction inside Take, so without this the
	// in-memory store grows unbounded under brute-force attempts
	// or distracted users.
	if mss, ok := s.oidcStates.(*oidc.MemoryStateStore); ok {
		s.goUntilShutdown("server.oidcStateSweeper", func(ctx context.Context) {
			mss.StartSweeper(ctx, 0) // 0 = use store TTL as interval
		})
	}
	// Forge OAuth token refresh: keep oauth_app connection tokens (and their
	// managed forge_token secrets) fresh so bot runs never read an expired
	// credential. PAT connections are skipped by the worker. No-op when the
	// forge orchestrator isn't wired (local mode).
	if s.forgeTokenRefreshStarts() {
		worker := &forge.RefreshWorker{
			Connections:    s.forgeConnections,
			Secrets:        s.genericSecrets,
			Sealer:         s.sealer,
			RefresherFor:   s.forgeRefresherFor,
			SecurityMinter: s.forgeSecurityTokenMinter,
			Lead:           forgeRefreshLead,
		}
		// One sweep renews both credential families: the connections' own
		// tokens, then the per-repository bots whose expiry falls within the
		// rotation lead — the same ticker, since each sweep is one cheap
		// expiry query when nothing is due.
		sweep := func(ctx context.Context) lease.PassVerdict {
			return s.forgeCredentialSweep(ctx, worker)
		}
		s.goUntilShutdown("server.forgeTokenRefresh", func(ctx context.Context) {
			s.runElectedForgeTokenRefresh(ctx, forgeRefreshTick, sweep)
		})
	}
	s.startOAuthForfaitRefresh()
	// Forge → board issue sync (cloud only): periodically mirror every
	// sync-enabled repo's forge issues onto its team board. Off unless a
	// cloud board + the integration store are wired. The sweep runs on ONE
	// elected replica — its reads spend the forge's request budget, which
	// every replica listing every repo's window multiplies. See board_forge.go.
	if s.boardIssueSyncStarts() {
		s.goUntilShutdown("server.forgeBoardIssueSync", func(ctx context.Context) {
			s.runBoardSyncWorker(ctx, forgeBoardSyncInterval)
		})
	}
	// Price-feed refresh sweep (cloud only, ADR-163): one elected
	// replica refreshes every due feed on its own period and writes the
	// durable state; a feed's staleness steps down to the operator floor
	// with a warning, never a refusal. Off unless both tenant stores are
	// wired — local mode has no feed and the operator table is the floor.
	if s.priceFeedSyncStarts() {
		s.goUntilShutdown("server.priceFeedSync", func(ctx context.Context) {
			s.runElectedPriceFeedSync(ctx)
		})
	}
	// Key pools' signal reconciler (ADR-164, cloud only): warms the
	// attached pools' OAuth entries' usage readings so the launch-path
	// margin predicate pays no probe latency. Election inside the loop.
	if s.poolSignalSyncStarts() {
		s.goUntilShutdown("server.poolSignalSync", func(ctx context.Context) {
			s.runElectedPoolSignalSync(ctx)
		})
	}
	// Orphan-run sweeper (cloud only): flips queued/running rows whose
	// runner died without a terminal write to failed_resumable. Needs
	// both the Mongo store (stale scan capability) and the queue (KV
	// lease check) — silently absent otherwise (local mode).
	if lister, ok := s.cfg.Store.(staleRunLister); ok && s.queue != nil {
		s.goUntilShutdown("server.queueSweeper", func(ctx context.Context) {
			s.runQueueSweeper(ctx, lister, s.queue)
		})
	}
	// Warm evictor (ADR-183, cloud only): parks the oldest run held warm in
	// a pool whose runner queue has a backlog. Election inside the loop.
	if s.warmEvictorStarts() {
		s.goUntilShutdown("server.warmEvictor", func(ctx context.Context) {
			s.runElectedWarmEvictor(ctx)
		})
	}
	// Abandoned-lease sweeper: gives a lending contributor back the
	// concurrency slot of a run whose pod died without reporting.
	if s.credPool != nil {
		s.goUntilShutdown("server.credPoolSweeper", func(ctx context.Context) {
			s.runCredPoolSweeper(ctx)
		})
	}
	// Retry sweeper (cloud only): resumes runs whose provider quota window
	// has reopened. Needs only the store — unlike the orphan sweeper it
	// asks no question of the queue, because the retry instant was decided
	// when the run failed. Multi-replica-safe via the store CAS.
	if lister, ok := s.cfg.Store.(retryDueLister); ok && s.runs != nil {
		s.goUntilShutdown("server.retrySweeper", func(ctx context.Context) {
			s.runRetrySweeper(ctx, lister)
		})
	} else if s.cfg.ScheduledBots != nil {
		// Cloud mode without the capability: a type assertion that quietly
		// fails here (a store wrapped in a decorator, say) means every
		// quota-blocked run stays parked forever with nothing to bring it
		// back — and no other signal would say so. The local store not
		// implementing it is expected and stays silent.
		s.warnf("retry sweeper NOT started: the store does not implement ListRunsDueForRetry — " +
			"runs parked on a provider quota window will never resume on their own")
	}
	// Platform-override shadow observer: polls whether a stored platform
	// override is holding back a newer baked bundle, and publishes it as a
	// gauge an alert can read. The two reporters it sits on are passive —
	// the admin inventory waits for a caller, the resolve-time warning for a
	// launch — so a bot nobody launches rots unseen (#2354). Gauge-only, no
	// durable state, hence no election and no cloud twin owed.
	s.startOverrideShadowObserver()
	// Shared-gateway gauge (ADR-167 T2): per gateway host, the alive subbot
	// trees holding its capacity subject, read off the one listing the
	// run-admission ledger counts. Gauge-only, no durable state, hence no
	// election: every replica publishes the same reading.
	s.startGatewayAliveRunsObserver()
	// Merge-gate sweeper (cloud only): the reconciliation net under the
	// reconciler's lossy outcome event. Same cadence as the retry sweeper next
	// door, and needed for the same reason — a required check nobody answers
	// blocks a pull request indefinitely, and a dropped event leaves no trace
	// saying so. Unlike it, the sweep runs on ONE elected replica: its offers
	// spend the forge's request budget, not a store claim.
	if lister, ok := s.gateSweepStart(); ok {
		s.goUntilShutdown("server.gateSweeper", func(ctx context.Context) {
			s.runElectedGateSweeper(ctx, lister)
		})
	} else if s.cfg.ScheduledBots != nil && s.forgePublishTokens != nil {
		// Cloud mode with gating wired but no sweep: the event path is then the
		// SOLE trigger, and its misses are exactly the invisible ones.
		s.warnf("merge-gate sweeper NOT started: the store does not implement ListNotifiableRuns — " +
			"a review whose outcome event is dropped will leave its required check absent forever")
	}
	if s.webhookDeliveries != nil && s.webhookConfigs != nil {
		s.goUntilShutdown("server.webhookRetrySweeper", s.runWebhookRetrySweeper)
	}
	// Webhook push-debounce sweeper: launches synchronize reviews parked for
	// their quiet window (webhooks_debounce.go). Multi-replica-safe via the
	// store lease. Absent when no deferred store is wired or the window is 0.
	if s.webhookDeferred != nil && s.syncDebounce > 0 {
		s.goUntilShutdown("server.webhookDeferSweeper", func(ctx context.Context) {
			s.runWebhookDeferSweeper(ctx)
		})
	}
	// Cloud scheduler: fire due cron-scheduled bots. Multi-replica-safe via the
	// store CAS (no leader election). Absent in local mode (ScheduledBots nil).
	if s.cfg.ScheduledBots != nil {
		s.goUntilShutdown("server.cloudScheduler", func(ctx context.Context) {
			(&cloudsched.Ticker{
				Store:    s.cfg.ScheduledBots,
				Launch:   s.launchScheduledBot,
				Logger:   s.logger,
				Gate:     s.cloudScheduleGate,
				Audit:    s.cloudScheduleAudit,
				Interval: schedulerTickInterval(),
			}).Run(ctx)
		})
		// Schedule-outcome watch: push the schedule row's own health to the
		// operator channel, which is the only reader that is not polled.
		if s.opsAlerts != nil {
			s.goUntilShutdown("server.scheduleOutcomeWatch", s.runScheduleOutcomeWatch)
		} else {
			s.warnf("server: schedule-outcome watch NOT started: operator alerts are disabled " +
				"(no ITERION_ALERTS_WEBHOOK_URL, or no episode-claim store) — a schedule that stops producing runs shows only on its own row")
		}
	}
	// Org purge sweeper: nightly hard-purge of soft-deleted orgs past their
	// grace, on the ONE replica holding its lease (runElectedOrgPurge): the
	// purge is idempotent, its S3 cost is not.
	if s.orgPurgeStarts() {
		s.goUntilShutdown("server.orgPurgeSweeper", s.runElectedOrgPurge)
	}
	// Cloud board dispatcher: claim + run eligible cards across all tenants.
	// Multi-replica-safe via the per-card Claim CAS (no leader election).
	if s.cfg.CloudBoardCoordinator != nil {
		marker := "board-dispatcher:" + uuid.NewString()
		// Shutdown WAITS on this (bounded): the drain's final writes —
		// release the claim, leave the card in place — run on a detached
		// 10s context, and a process that exits without waiting kills
		// them anyway, which is exactly the stranded-claim state the
		// drain arm exists to prevent. Written under stateMu: the bare
		// field write raced Shutdown's read (-race), and a SIGTERM during
		// boot skipped the wait entirely.
		done := make(chan struct{})
		s.stateMu.Lock()
		s.boardDispDone = done
		s.stateMu.Unlock()
		go func() {
			defer close(done)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				<-s.shutdown
				cancel()
			}()
			d := newBoardDispatcher(s.cfg.CloudBoardCoordinator, s.processBoardCard, marker, 4, s.logger)
			// Pre-claim admission: a card that cannot be launched is skipped
			// in its column, never claimed and parked.
			d.admit = s.admitBoardCard
			// Parked-card sweep wiring: read a run's status tenant-scoped,
			// and clear the denormalized ⏸ badge when the sweep moves a card.
			d.statusFor = s.boardRunStatus
			d.clearBadge = func(tenant, id string) { s.setCardAwaitingInput(tenant, id, false) }
			// Fork-adoption sweep wiring: full run record + the issue's runs
			// (tenant-scoped) to resolve a finished fork, and the CloudBoardFor
			// seam to adopt it onto the stranded card.
			d.runFor = s.boardRun
			d.issueRuns = s.boardIssueRuns
			d.adoptRun = s.adoptCardRun
			d.run(ctx)
		}()
	}
	// Truthful URL in the log: if the operator chose a non-loopback bind we
	// print the actual address so they know the studio is exposed beyond the
	// local machine. Previously we always printed http://localhost:<port>
	// regardless of the bind interface.
	displayHost := s.cfg.Bind
	if displayHost == "127.0.0.1" || displayHost == "::1" || displayHost == "" {
		displayHost = "localhost"
	}
	s.logger.Info("Editor server listening on http://%s:%d", displayHost, s.cfg.Port)
	return s.server.Serve(ln)
}

// forgeCredentialSweep is one pass of the elected forge token refresh: both
// credential families, the connections' own tokens then the per-repository
// bots, on the same ticker since each is one cheap expiry query when nothing
// is due. The pass reports what it did, which is what decides whether this
// replica keeps the term (#2685): both workers already count what they
// renewed and name the first failure they met, so the verdict travels from
// the pass instead of being guessed from the absence of progress — nothing
// due is (0, nil), an idle pass, which says nothing about this replica's
// reach and is the normal state of a fleet whose tokens are all fresh.
//
// Both workers answer how many credentials they renewed and the FIRST failure
// they met, not how many they tried — so an error means at least one more
// item was attempted and did not succeed. The recorder is AttemptedUnlessDone:
// the ctx is the term's, and its end reaches a worker mid-sweep as the
// cancellation of its store and forge calls — that cancellation records
// nothing (pkg/lease UnlessDone).
func (s *Server) forgeCredentialSweep(ctx context.Context, worker *forge.RefreshWorker) lease.PassVerdict {
	var pass lease.Pass
	record := func(what string, renewed int, err error) {
		if err != nil && s.logger != nil {
			s.logger.Warn("%s: %v", what, err)
		}
		attempted := renewed
		if err != nil {
			attempted++
		}
		pass.AttemptedUnlessDone(ctx, attempted, renewed, err)
	}
	renewed, err := worker.RunOnce(ctx)
	record("forge token refresh", renewed, err)
	rotated, err := s.forgeOrchestrator.RotateDueProjectBots(ctx, 0)
	record("forge project bot rotation", rotated, err)
	return pass.Verdict()
}

// oauthRefreshWorker builds the forfait refresh sweep, or nil when this
// deployment has nothing to sweep with (no store, no sealer, no client id
// for either kind). One builder for both callers — the periodic loop and
// the out-of-band kick a connect fires — so neither can drift into
// sweeping with a different lead or a different logger.
func (s *Server) oauthRefreshWorker() *secrets.OAuthRefreshWorker {
	if s.oauthStore == nil || s.sealer == nil || (s.cfg.AnthropicOAuthClientID == "" && s.cfg.CodexOAuthClientID == "") {
		return nil
	}
	return &secrets.OAuthRefreshWorker{
		Store:             s.oauthStore,
		Sealer:            s.sealer,
		HTTP:              s.httpClient,
		AnthropicClientID: s.cfg.AnthropicOAuthClientID,
		CodexClientID:     s.cfg.CodexOAuthClientID,
		Lead:              30 * time.Minute,
		Logger:            s.logger,
	}
}

// kickOAuthRefresh runs ONE sweep out of band, off the request that
// triggered it. It exists for the connect path: a credential uploaded
// already expired is accepted on the promise that the worker renews it,
// and without this that promise is up to a ticker period away — minutes in
// which every run drawing the credential is handed a token the server
// knows is dead.
//
// Detached from the request context (which dies with the response), bounded
// on its own, and joined by the shutdown like the periodic sweep it borrows
// its worker from: the sweep CLAIMS each record before exchanging at the
// provider, so a process that exits mid-sweep leaves a record fenced by a
// claim nobody holds until RefreshClaimTTL runs out. Best-effort throughout:
// the upload has already succeeded, and a provider that is down must not turn
// into a failed connect. The claim makes it safe to overlap with the periodic
// sweep — whichever gets there first does the exchange.
func (s *Server) kickOAuthRefresh(ownerKey string, kind secrets.OAuthKind) {
	worker := s.oauthRefreshWorker()
	if worker == nil {
		return
	}
	s.goUntilShutdown("server.oauthRefreshOnConnect", func(parent context.Context) {
		// The JOIN is what this site owes, not the cancel. The sweep claims a
		// record before exchanging and hands the claim back on the SAME
		// context, so a context cancelled at the shutdown signal turns every
		// release into "context canceled" and leaves the record fenced for
		// RefreshClaimTTL — the very failure the join exists to prevent. The
		// kick keeps its own deadline instead, and the shutdown waits for it
		// inside the join budget.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), oauthConnectRefreshTimeout)
		defer cancel()
		// The count is the SWEEP's, not this owner's: RunOnce is a full pass
		// over every due record, and reading "owner=X … rotated 3" as three
		// rotations of X's credential would be wrong on any deployment with
		// more than one. The owner/kind name what TRIGGERED the pass.
		if n, err := worker.RunOnce(ctx); err != nil {
			s.logger.Warn("oauth-forfait refresh, swept on connect of owner=%s kind=%s: %v", ownerKey, kind, err)
		} else if n > 0 {
			s.logger.Info("oauth-forfait refresh, swept on connect of owner=%s kind=%s: rotated %d token(s) across all due records", ownerKey, kind, n)
		}
	})
}

// oauthConnectRefreshTimeout bounds that kick. Generous enough for the
// exchange's three attempts at the 15s client timeout, short enough that a
// hanging provider cannot keep a goroutine (and a refresh claim) alive
// across the next periodic sweep.
const oauthConnectRefreshTimeout = time.Minute

// startOAuthForfaitRefresh runs the OAuth-forfait refresh sweep: proactively
// rotate Claude Code (and Codex) subscription access tokens before they
// expire so neither an interactive run nor an automated
// (webhook/dispatcher/cron) run ever reads a stale credential. Covers
// personal AND org-scoped records. No-op without a store/sealer or any
// configured client id.
//
// Its own method so the boot sweep below is reachable from a test — the
// hazard it closes is invisible in a unit test of RunOnce, which is exactly
// how it went missing.
func (s *Server) startOAuthForfaitRefresh() {
	worker := s.oauthRefreshWorker()
	if worker == nil {
		return
	}
	s.goUntilShutdown("server.oauthForfaitRefresh", func(ctx context.Context) {
		sweep := func() {
			if n, err := worker.RunOnce(ctx); err != nil && s.logger != nil {
				s.logger.Warn("oauth-forfait refresh: %v", err)
			} else if n > 0 && s.logger != nil {
				s.logger.Info("oauth-forfait refresh: rotated %d token(s)", n)
			}
		}
		// Boot sweep, for the same reason as the forge worker above: a
		// restart re-phases the ticker onto this pod's start time, so a
		// token the old replica was about to rotate would otherwise sit
		// expired until this replica's first tick — ten minutes in which the
		// publisher hands out a credential it knows is dead (it seals what
		// the store holds; no tier checks the expiry). It also covers a
		// connect: an expired-but-refreshable record is accepted on the
		// promise that "the refresh worker renews it on its next pass", and
		// after a restart that pass is a full period away.
		sweep()
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				sweep()
			}
		}
	})
}

// pushSinkOptions is the web-push sink's configuration. An endpoint is a URL
// a signed-in user registered: every push to it dials through the SSRF guard,
// which refuses a private, link-local or metadata address however the name
// resolves.
func (s *Server) pushSinkOptions() webpush.SinkOptions {
	return webpush.SinkOptions{
		VAPIDPublicKey:  s.cfg.WebPushVAPIDPublicKey,
		VAPIDPrivateKey: s.cfg.WebPushVAPIDPrivateKey,
		Subscriber:      s.cfg.WebPushSubscriber,
		HTTPClient:      httpdial.SafeClient(s.outboundStrict(), pushSendTimeout),
	}
}

// startUserNotify builds the usernotify dispatcher (web-push sink), attaches
// it to the event spine, and starts the reconciliation sweep. No-op when the
// feature is off. The dispatcher subscribes on the shared EventsBus (cloud
// NATSBus — queue-group delivery dedups across replicas) or, locally, on the
// trigger coordinator's in-proc bus.
func (s *Server) startUserNotify() {
	if !s.webPushEnabled() || s.runs == nil {
		return
	}
	rs := s.runs.RunStore()
	if rs == nil {
		return
	}
	s.pushSink = webpush.NewSink(s.cfg.PushSubscriptions, s.pushSinkOptions(), s.logger)
	s.userNotify = usernotify.NewDispatcher(rs, s.cfg.NotificationPrefs, s.cfg.NotificationSent, s.cfg.PublicURL, s.logger, s.pushSink)
	// A conversational assistant parked on a standby is not waiting on the
	// operator, so it must not push "your run is waiting on you".
	s.userNotify.SetPauseSuppressor(s.hasActiveVeille)

	bus := s.cfg.EventsBus
	if bus == nil && s.triggerCoord != nil {
		bus = s.triggerCoord.Bus()
	}
	if bus != nil {
		cancel, err := s.userNotify.Attach(bus)
		if err != nil {
			s.logger.Warn("server: usernotify bus subscribe failed (sweep-only delivery): %v", err)
		} else {
			s.userNotifyCancel = cancel
		}
	}

	if s.cfg.NotifiableRuns != nil {
		sweeper := usernotify.NewSweeper(s.userNotify, s.cfg.NotifiableRuns, s.logger)
		s.goUntilShutdown("server.userNotifySweep", sweeper.Start)
	}
	s.logger.Info("server: user notifications enabled (web push)")
}

// startOperatorAlerts builds the operator-alert dispatcher — the cloud twin
// of the in-process alert Manager, which is fed by file tails and in-process
// engine observers only and therefore never sees a runner pod's failures
// (the 2026-08-31 five silent parked digests). Bus-fed with a sweep net,
// episodes deduped through the shared sent-notifications claim store.
func (s *Server) startOperatorAlerts() {
	if s.cfg.AlertsWebhookURL == "" || s.runs == nil {
		return
	}
	if s.cfg.NotificationSent == nil {
		// Without the claim store every replica AND the sweep would re-send
		// each episode. Loud refusal beats a spamming alert channel.
		s.logger.Warn("server: operator alerts configured but no episode-claim store wired — disabled (wire NotificationSent)")
		return
	}
	rs := s.runs.RunStore()
	if rs == nil {
		return
	}
	var sinks []alert.Sink
	if wh := alert.NewWebhookSink(s.cfg.AlertsWebhookURL, s.logger); wh != nil {
		sinks = append(sinks, wh)
	}
	if tk := alert.NewTrackerSink(); tk != nil {
		sinks = append(sinks, tk)
	}
	d := &alert.OpsDispatcher{
		Runs:    rs,
		Claims:  s.cfg.NotificationSent,
		Sinks:   sinks,
		BaseURL: s.cfg.PublicURL,
		Logger:  s.logger,
	}
	s.opsAlerts = d
	bus := s.cfg.EventsBus
	if bus == nil && s.triggerCoord != nil {
		bus = s.triggerCoord.Bus()
	}
	if bus != nil {
		cancel, err := bus.Subscribe(alert.OpsSubscriberName, trigger.Matcher{
			Sources: []trigger.Source{trigger.SourceRun},
			Kinds:   []string{trigger.KindRunFailed},
		}, d.Handle)
		if err != nil {
			s.logger.Warn("server: operator-alert bus subscribe failed (sweep-only delivery): %v", err)
		} else {
			s.opsAlertsCancel = cancel
		}
	}
	if s.cfg.NotifiableRuns != nil {
		s.goUntilShutdown("server.opsAlertsSweep", func(ctx context.Context) {
			d.RunOpsSweep(ctx, s.cfg.NotifiableRuns)
		})
	}
	s.logger.Info("server: operator alerts enabled (parked/failed runs → webhook)")
}

// drainBudgetShare is the fraction of the caller's shutdown deadline the
// run-console drain may consume; the remainder is reserved for the HTTP
// shutdown so in-flight requests keep a real window.
const drainBudgetShare = 2.0 / 3.0

// drainBudget derives a context holding drainBudgetShare of ctx's
// remaining deadline. An undeadlined ctx passes through unchanged
// (nothing to divide).
func drainBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Duration(float64(remaining)*drainBudgetShare))
}

// ShutdownDelay reports the configured lame-duck window so an entrypoint
// can size its Shutdown context to cover it plus the teardown itself.
func (s *Server) ShutdownDelay() time.Duration { return s.cfg.ShutdownDelay }

// beginDrain opens the lame-duck window: /readyz starts answering 503
// while the listener is still accepting, then we wait ShutdownDelay for
// the endpoints controller to pull this pod out of the Service. Without
// that pause the socket closes while traffic is still being routed here,
// which is a connection-refused — a 502 for a studio user, a dropped
// delivery for a forge webhook.
//
// The wait is bounded by ctx, so a caller whose deadline is already tight
// skips ahead rather than sitting out the full delay. Note that a SECOND
// signal does NOT shorten it: both entrypoints derive the shutdown context
// from context.Background(), so once the exit sequence starts it runs to
// completion or to its own deadline.
func (s *Server) beginDrain(ctx context.Context) {
	s.draining.Store(true)
	if s.cfg.ShutdownDelay <= 0 {
		return
	}
	s.logger.Info("server: draining — /readyz now 503, waiting %s for endpoint removal", s.cfg.ShutdownDelay)
	timer := time.NewTimer(s.cfg.ShutdownDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// Shutdown gracefully shuts down the server.
//
// Order matters. The lame-duck flip comes first (see beginDrain), then the
// run console service drains in-process workflow goroutines, and the
// HTTP-level shutdown drains in-flight requests last. The workflow drain
// precedes it so any cancel events reach the on-disk store before the file
// watcher stops broadcasting and clients drop.
//
// Drain (rather than Stop) is intentional: it flips each in-flight
// run to failed_resumable and emits EventRunInterrupted so the next
// boot can offer one-click resume and clients can distinguish
// shutdown-induced termination from user-initiated cancel.
func (s *Server) Shutdown(ctx context.Context) error {
	s.beginDrain(ctx)
	if s.runs != nil {
		// Sub-budget: Drain and the HTTP shutdown below share the caller's
		// deadline, so a drain that eats all of it would leave
		// server.Shutdown an already-expired context — cutting in-flight
		// requests at the exact moment we're trying to let them finish.
		drainCtx, cancel := drainBudget(ctx)
		s.runs.Drain(drainCtx)
		cancel()
	}
	// Stop the dispatcher before the HTTP server tears down so its
	// shutdown() path can release in-flight claims to a clean state.
	// Without this the daemon's SIGTERM (watchexec restart, operator
	// Ctrl+C) would orphan claimed-by-self tickets on disk and the
	// next dispatcher start would skip them (ListCandidates filters
	// Claimed=true) until the operator manually edited the JSON.
	// See ticket 012cb3a2 / 7221c7be.
	if s.cfg.Dispatcher != nil {
		// Shutdown (not Stop) so a server SIGTERM / Ctrl-C / watchexec
		// rebuild preserves the operator's last-known intent in
		// runtime.json. Stop persists `desired=stopped` — that's
		// operator-driven only.
		s.cfg.Dispatcher.Shutdown()
	}
	// Drain the NON-BUS halves of every consumer BEFORE opening the shared
	// bus-cancel budget: watchCoord's <-wc.done is ctx-less and its worker
	// fans out Mongo LoadRun/QueueMessage on context.Background; each
	// TriggerCoordinator's Scheduler.Stop / BoardSource.Stop (and the
	// cloud coordinator's cloudBoardSource.Stop) is also ctx-less. If we
	// started subCancelCtx first, any of these could eat the whole
	// 500 ms window before a single bus cancel got it, and every later
	// subscriber would see an expired ctx and be cut mid-write — the
	// exact shape this PR exists to prevent. #1477 R503821 caught this
	// on the follow-up round.
	if s.watchCoord != nil {
		s.watchCoord.Close()
	}
	if s.cloudTriggerCoord != nil {
		s.cloudTriggerCoord.StopSource()
	}
	if s.triggerCoord != nil {
		s.triggerCoord.StopSource()
	}
	// ONE shared budget covers EVERY bus-subscription cancel below (#1477's
	// medium finding): the pre-fix code composed N × DefaultSubscribeCancelBudget
	// serially, so seven slow-Mongo subscribers could eat up to 3.5s of the
	// grace period before joinBackgroundWorkers spent its own budget — the
	// exact shape #1257 rejects for loops, arriving from the bus side.
	// Mirroring pkg/server.joinBackgroundWorkers' single joinCtx. Only
	// bus-subscription cancels below draw on the shared budget — the
	// two non-bus source drains above are already done.
	subCancelCtx, subCancelDone := context.WithTimeout(ctx, eventbus.DefaultSubscribeCancelBudget)
	defer subCancelDone()
	if s.cloudTriggerCoord != nil {
		s.cloudTriggerCoord.CancelSub(subCancelCtx)
	}
	if s.triggerCoord != nil {
		s.triggerCoord.CancelSub(subCancelCtx)
	}
	if s.opsAlertsCancel != nil {
		s.opsAlertsCancel(subCancelCtx)
	}
	if s.userNotifyCancel != nil {
		s.userNotifyCancel(subCancelCtx)
	}
	// Take the lifecycle handles once. Cancellation is immediate; never join
	// while holding stateMu or before draining HTTP requests.
	s.stateMu.Lock()
	watchCancel, watchDone := s.assistantWatchCancel, s.assistantWatchDone
	s.assistantWatchCancel, s.assistantWatchDone = nil, nil
	s.stateMu.Unlock()
	if watchCancel != nil {
		watchCancel(subCancelCtx)
	}
	missionDone := s.stopAssistantMissions(subCancelCtx)
	if s.gateAutofixCancel != nil {
		s.gateAutofixCancel(subCancelCtx)
		s.gateAutofixCancel = nil
	}
	if s.outcomeRouterCancel != nil {
		s.outcomeRouterCancel(subCancelCtx)
		s.outcomeRouterCancel = nil
	}
	if s.runOutcomeSpineCancel != nil {
		s.runOutcomeSpineCancel(subCancelCtx)
		s.runOutcomeSpineCancel = nil
	}
	if s.boardSyncCancel != nil {
		s.boardSyncCancel()
	}
	if s.gateReconcileCancel != nil {
		s.gateReconcileCancel(subCancelCtx)
	}
	if s.forgePublishExpiryCancel != nil {
		s.forgePublishExpiryCancel(subCancelCtx)
		s.forgePublishExpiryCancel = nil
	}
	if s.watcher != nil {
		s.watcher.Stop()
	}
	s.hub.Stop()
	// Close shutdown last so background goroutines (upload reaper)
	// observe it after the drain has settled and HTTP handlers have
	// stopped accepting new requests.
	select {
	case <-s.shutdown:
		// already closed (idempotent shutdown)
	default:
		close(s.shutdown)
	}
	// The board dispatcher's drain (in-flight cards left in place, claims
	// released on a detached 10s context) runs concurrently with the HTTP
	// shutdown below — waiting for it BEFORE server.Shutdown carved a
	// third serial segment out of the grace period and starved the HTTP
	// drain the budget arithmetic was sized for. Wait AFTER instead: the
	// only requirement is that the PROCESS not exit mid-release, and the
	// dispatcher drains while HTTP connections wind down.
	err := s.server.Shutdown(ctx)
	s.stateMu.RLock()
	boardDone := s.boardDispDone
	s.stateMu.RUnlock()
	if boardDone != nil { // nil when the cloud board dispatcher never started
		// Waited BEFORE the join, which is what makes the join the LAST
		// thing this shutdown waits for: a card this drain is finishing can
		// ask for one more best-effort write on its way out, and a registry
		// closed while the process is still waiting here would refuse
		// exactly that write — the shape joinBackgroundWorkers already
		// covers for the goroutines IT waits for. The drain is not itself in
		// the registry, so the join's budget does not bound it.
		//
		// Bounded by ctx only: a caller shutting down with no deadline
		// waits for the drain however long it takes (the drain's own claim
		// releases run on a detached 10s context, so in practice this is
		// bounded by that — but the bound is the drain's, not ours).
		select {
		case <-boardDone:
		case <-ctx.Done():
			s.logger.Warn("shutdown: board dispatcher drain still running at the deadline — in-flight claim releases may be cut")
		}
	}
	// Every background loop is joined here, after the drain: the two assistant
	// coordinators cancelled above, plus everything started through
	// goUntilShutdown. One budget covers them all at once — so the process does
	// not exit while a sweep is mid-write, and a sweep that ignores its cancel
	// cannot hold the exit. Nothing waits after it, so this is where the
	// registry closes.
	s.joinBackgroundWorkers(ctx,
		backgroundWorker{name: "server.assistantWatch", done: watchDone},
		backgroundWorker{name: "server.assistantMissions", done: missionDone},
	)
	// Last, so the forge request tally reports every call this process made —
	// the drain's and the joined writes' included.
	s.flushForgeTally()
	return err
}
