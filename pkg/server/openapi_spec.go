package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	iterlog "github.com/SocialGouv/iterion/pkg/log"

	"github.com/SocialGouv/iterion/pkg/audit"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/auth/orgsso"
	"github.com/SocialGouv/iterion/pkg/botsource"
	"github.com/SocialGouv/iterion/pkg/budgetfloor"
	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/connector/intake"
	"github.com/SocialGouv/iterion/pkg/connector/poller"
	"github.com/SocialGouv/iterion/pkg/credpool"
	"github.com/SocialGouv/iterion/pkg/credusage"
	"github.com/SocialGouv/iterion/pkg/dispatcher"
	"github.com/SocialGouv/iterion/pkg/dispatcher/native"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/modelprefs"
	"github.com/SocialGouv/iterion/pkg/orgusage"
	"github.com/SocialGouv/iterion/pkg/pat"
	"github.com/SocialGouv/iterion/pkg/platformcfg"
	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/usagecap"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// BuildOpenAPISpec constructs the COMPLETE OpenAPI document offline, with no
// network or database. It wires a Server with in-memory stubs for every
// optional dependency so routes() registers the full cloud surface, then runs
// the generator. Handlers are never invoked — the stubs exist only to satisfy
// the non-nil gates in routes(), which register routes deref-free.
//
// This is the single source of truth for the published spec and the generated
// client: `iterion openapi` prints it and CI regenerates+diffs the committed
// artifacts from it, so the client can never drift from the code.
func BuildOpenAPISpec() (map[string]any, error) {
	tmp, err := os.MkdirTemp("", "iterion-openapi-spec-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	cfg, err := specConfig(tmp)
	if err != nil {
		return nil, err
	}
	s := New(cfg, iterlog.New(iterlog.LevelError, nil))
	doc := s.buildOpenAPI()
	// Pin the version to a stable literal: the committed openapi.json (and the
	// generated client) must be invariant across commits/builds so the CI
	// drift-guard compares only real API changes, not the injected build SHA.
	// The LIVE spec (`iterion remote openapi`) keeps the real build version.
	if info, ok := doc["info"].(map[string]any); ok {
		info["version"] = "current"
	}
	return doc, nil
}

// InventorySubtreeRoutes lists, offline, every /api route the binary mounts
// through the RAW registrar — the sub-trees registrars of other packages
// mount (native board, dispatcher, run-token MCP endpoints) and the raw
// literals — on the main mux AND on the dedicated host-MCP gateway mux. The
// wiring is the spec build's plus the two local-only sub-tree owners (the
// native tracker store and the dispatcher manager, over a temp directory),
// so every sub-tree registers; the cloud board mounts the native registrar
// at the same prefix, so its patterns are the native store's. The REST
// inventory annex reads it (rest_inventory.go): these routes have no
// literal pattern the source scan could read.
func InventorySubtreeRoutes() ([]RouteInfo, error) {
	tmp, err := os.MkdirTemp("", "iterion-rest-inventory-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	cfg, err := specConfig(tmp)
	if err != nil {
		return nil, err
	}
	logger := iterlog.New(iterlog.LevelError, nil)
	board, err := native.NewStore(filepath.Join(tmp, "board"))
	if err != nil {
		return nil, fmt.Errorf("inventory native store: %w", err)
	}
	manager, err := dispatcher.NewManager(dispatcher.ManagerOptions{
		StoreDir:    filepath.Join(tmp, "dispatcher-store"),
		NativeStore: board,
		Logger:      logger,
	})
	if err != nil {
		return nil, fmt.Errorf("inventory dispatcher manager: %w", err)
	}
	cfg.NativeTrackerStore = board
	cfg.Dispatcher = manager
	s := New(cfg, logger)
	return s.rawAPIRoutes(), nil
}

// rawAPIRoutes is the /api part of the server's raw tables: the main mux's
// and the host-MCP gateway mux's, deduplicated and sorted.
func (s *Server) rawAPIRoutes() []RouteInfo {
	all := s.mux.RawRoutes()
	var runStore store.RunStore
	if s.runs != nil {
		runStore = s.runs.RunStore()
	}
	if s.boardMCPTokens != nil {
		all = append(all, s.hostMCPMux(runStore).RawRoutes()...)
	}
	seen := map[RouteInfo]bool{}
	var out []RouteInfo
	for _, r := range all {
		if seen[r] || !strings.HasPrefix(r.Pattern, "/api/") {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	sortRouteInfos(out)
	return out
}

// specConfig is the offline wiring of the spec build: a Config with an
// in-memory stub for every optional dependency, so routes() registers the
// full cloud surface. tmp roots the run store.
func specConfig(tmp string) (Config, error) {
	runStore, err := store.New(tmp)
	if err != nil {
		return Config{}, fmt.Errorf("temp run store: %w", err)
	}

	// A REAL auth service over a memory identity store, not a bare
	// &auth.Service{}: the team-scoped families (team OAuth-forfait, …)
	// register only when authStore() resolves, and a nil store silently
	// left every one of them out of the published spec and the generated
	// client. Nothing here is ever invoked; the store only has to exist.
	signer, err := auth.NewJWTSigner(strings.Repeat("0", 43), 15*time.Minute)
	if err != nil {
		return Config{}, fmt.Errorf("spec signer: %w", err)
	}
	authSvc, err := auth.NewService(auth.Config{
		Store:      identity.NewMemoryStore(),
		Sessions:   auth.NewMemorySessionStore(),
		Signer:     signer,
		RefreshTTL: time.Hour,
	})
	if err != nil {
		return Config{}, fmt.Errorf("spec auth service: %w", err)
	}

	return Config{
		StoreDir:                tmp,
		WorkDir:                 tmp,
		SkipProjectRegistration: true,
		DisableAuth:             true,

		// Gate fields — non-nil stubs so every register*() fires. None are
		// invoked here (registration only calls s.mux.Handle).
		AuthService:       authSvc,
		Sealer:            specNoopSealer{},
		ApiKeys:           secrets.NewMemoryApiKeyStore(),
		GenericSecrets:    secrets.NewMemoryGenericSecretStore(),
		BotBindings:       secrets.NewMemoryBotSecretBindingStore(),
		OAuthForfait:      secrets.NewMemoryOAuthStore(),
		OAuthPending:      secrets.NewMemoryOAuthPendingStore(),
		WebhookConfigs:    webhooks.NewMemoryConfigStore(),
		WebhookDeliveries: webhooks.NewMemoryDeliveryStore(),
		WebhookCounter:    webhooks.NewMemoryCounter(),
		ConnectorIntakes:  intake.NewMemoryStore(),
		ConnectorPollers:  poller.NewMemoryStore(),
		ForgeConnections:  connection.NewMemoryForgeStore(),
		// The connector-connection CRUD (#2759) registers on these three;
		// the memory twin and the baked catalog are its in-memory stand-ins.
		Connections:                 connection.NewMemoryStore(),
		ConnectorCatalog:            connection.BakedCatalog(),
		ForgeIntegrations:           forge.NewMemoryRepoIntegrationStore(),
		BoardBindings:               forge.NewMemoryBoardBindingStore(),
		ProvisionApprovals:          forge.NewMemoryProvisionApprovalStore(),
		ForgeOAuthApps:              forge.NewMemoryOAuthAppStore(),
		OrgSSO:                      orgsso.NewMemoryStore(),
		OrgDomains:                  orgsso.NewMemoryDomainStore(),
		PATs:                        pat.NewMemoryStore(),
		TriggerStore:                trigger.NewMemorySubscriptionStore(),
		OrgUsage:                    orgusage.NewMemoryCounter(),
		CredUsage:                   credusage.NewMemoryCounter(),
		CredPoolPools:               credpool.NewMemoryPoolStore(),
		CredPoolPledges:             credpool.NewMemoryPledgeStore(),
		CredPoolLeases:              credpool.NewMemoryLeaseStore(),
		CredPoolLedger:              credpool.NewMemoryLedger(),
		Audit:                       audit.NewMemoryStore(),
		UsageCapSettings:            usagecap.NewMemorySettingsStore(),
		UsageCaps:                   usagecap.NewMemStore(),
		BotSources:                  botsource.NewMemoryStore(),
		BotRolesSettings:            platformcfg.NewMemoryStore[platformcfg.BotRoles](),
		RunnerPoolsSettings:         platformcfg.NewMemoryStore[platformcfg.RunnerPools](),
		SandboxSettings:             platformcfg.NewMemoryStore[platformcfg.Sandbox](),
		BotVarsSettings:             platformcfg.NewMemoryStore[platformcfg.BotVars](),
		MaintenanceSettings:         platformcfg.NewMemoryStore[platformcfg.Maintenance](),
		BudgetFloorSettings:         platformcfg.NewMemoryStore[budgetfloor.Policy](),
		PlatformCredentialsSettings: platformcfg.NewMemoryStore[platformcfg.PlatformCredentials](),
		Store:                       runStore,
		ModelPrefs:                  modelprefs.NewMemStore(),
		FleetRegistry:               specNoFleet{},
	}, nil
}

// specNoFleet is an empty fleet registry: it only makes the fleet route
// register. Never read here.
type specNoFleet struct{}

func (specNoFleet) FleetMembers(context.Context) ([]queue.FleetMember, error) { return nil, nil }

// specNoopSealer is a non-functional secrets.Sealer used only to satisfy the
// routes() gate during offline spec generation. It is never called.
type specNoopSealer struct{}

func (specNoopSealer) Seal(plaintext, aad []byte) ([]byte, error) { return plaintext, nil }
func (specNoopSealer) Open(sealed, aad []byte) ([]byte, error)    { return sealed, nil }
