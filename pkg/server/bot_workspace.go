package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/store"
)

// Workspace is a read model, not a second binding store. An installation ID
// never falls back to a replacement with the same repository name. Only these
// explicitly projected fields leave the server; integration records hold secrets.
type workspaceInstallation struct {
	ID           string         `json:"id"`
	ConnectionID string         `json:"connection_id"`
	Repository   string         `json:"repository"`
	Provider     forge.Provider `json:"provider"`
}

type botWorkspace struct {
	TeamID        string                  `json:"team_id"`
	Bot           string                  `json:"bot"`
	Target        string                  `json:"target"` // all | none | installation ID
	Installations []workspaceInstallation `json:"installations"`
	Runs          []runview.RunSummary    `json:"runs"`
	HasMore       bool                    `json:"has_more"`
	HistoryNotice string                  `json:"history_notice"`
}

func (s *Server) handleBotWorkspace(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	team := r.PathValue("id")
	if !s.canViewTeam(r.Context(), id, team) {
		s.httpErrorFor(w, r, http.StatusForbidden, "not a viewer of this team")
		return
	}
	ctx := teamPathTenantCtx(r)
	bot, found, err := s.resolveSetupBot(ctx, team, r.PathValue("bot_id"))
	if err != nil {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "bot context unavailable")
		return
	}
	if !found {
		s.httpErrorFor(w, r, http.StatusNotFound, "bot context not found")
		return
	}
	target := r.URL.Query().Get("target")
	if target == "" {
		target = "all"
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 {
			s.httpErrorFor(w, r, http.StatusBadRequest, "limit must be positive")
			return
		}
	}
	out := botWorkspace{TeamID: team, Bot: bot.entry.Name, Target: target, Installations: []workspaceInstallation{}, Runs: []runview.RunSummary{}}
	installations, selected, status, err := s.workspaceInstallations(ctx, team, bot.entry.Name, target)
	if err != nil {
		s.httpErrorFor(w, r, status, "%s", err)
		return
	}
	out.Installations = installations
	if s.runs == nil {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "run history unavailable")
		return
	}
	matchSource, err := s.workspaceRunTarget(ctx, team, target, selected)
	if err != nil {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "run sources unavailable")
		return
	}
	botMatch := setupRunOf(team, bot)
	runs, err := s.runs.ListCtx(ctx, runview.ListFilter{Limit: limit + 1, Match: func(run *store.Run) bool {
		// The store scopes cloud reads; keep the explicit guard for filesystem
		// and memory stores too. Legacy name-only identities are not exact proof.
		if run.TenantID != team || run.BotID == "" || !botMatch(run) {
			return false
		}
		return matchSource(run)
	}})
	if err != nil {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "run history unavailable")
		return
	}
	out.HasMore = len(runs) > limit
	if out.HasMore {
		runs = runs[:limit]
	}
	out.Runs = runs
	if out.Runs == nil {
		out.Runs = []runview.RunSummary{}
	}
	out.HistoryNotice = "Only runs with a recorded bot identity are included."
	if target != "all" {
		out.HistoryNotice += " This view uses retained webhook deliveries or repository bindings recorded at launch. Older schedules without a binding snapshot remain in All contexts; repository names and current schedule settings cannot prove historical scope."
	}
	s.writeJSONFor(w, r, out)
}

// The predicate runs BEFORE the list limit on both indexed and filesystem
// stores. Source-store failures fail the response; missing historical records
// merely cannot prove attribution. No guess from BotOrigin (code repository).
func (s *Server) workspaceRunTarget(ctx context.Context, team, target string, selected *forge.RepoIntegration) (func(*store.Run) bool, error) {
	if target == "all" {
		return func(*store.Run) bool { return true }, nil
	}
	deliveries := map[string]struct{}{}
	if selected != nil && selected.WebhookID != "" {
		if s.webhookDeliveries == nil {
			return nil, errors.New("delivery store unavailable")
		}
		ids, err := s.webhookDeliveries.ListIDsByWebhook(ctx, team, selected.WebhookID)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			deliveries[id] = struct{}{}
		}
	}
	return func(run *store.Run) bool {
		if run.Source == nil {
			return false
		}
		src := run.Source
		if src.Kind == store.RunSourceKindSchedule && src.ScheduleID != "" {
			// Launch provenance survives edits/deletion of the schedule. A clone
			// URL may be technical state storage, not an installed repository.
			if target == "none" {
				return src.RepoBindingKind == store.RunRepoBindingNone && src.RepoBindingID == ""
			}
			return selected != nil && src.RepoBindingKind == store.RunRepoBindingIntegration && src.RepoBindingID == selected.ID
		}
		if selected == nil || selected.WebhookID == "" || src.Kind != store.RunSourceKindWebhook || src.DeliveryID == "" {
			return false
		}
		_, found := deliveries[src.DeliveryID]
		return found
	}, nil
}

// workspaceInstallations is shared by history and configuration. Exact IDs,
// team ownership and bot membership are checked before either projection.
func (s *Server) workspaceInstallations(ctx context.Context, team, bot, target string) ([]workspaceInstallation, *forge.RepoIntegration, int, error) {
	out := []workspaceInstallation{}
	var selected *forge.RepoIntegration
	if s.forgeIntegrations != nil {
		rows, err := s.forgeIntegrations.ListByTenant(ctx, team)
		if err != nil {
			return nil, nil, http.StatusServiceUnavailable, errors.New("repository contexts unavailable")
		}
		for _, row := range rows {
			if row.TenantID != team || row.Retired || !slices.ContainsFunc(row.BotIDs, func(b string) bool { return sameBot(b, bot) }) {
				continue
			}
			out = append(out, workspaceInstallation{row.ID, row.ConnectionID, row.RepoFullName, row.Provider})
			if row.ID == target {
				selected = &row
			}
		}
	} else if target != "all" && target != "none" {
		return nil, nil, http.StatusServiceUnavailable, errors.New("repository contexts unavailable")
	}
	if target != "all" && target != "none" && selected == nil {
		return nil, nil, http.StatusNotFound, errors.New("installation is not available for this bot in this team")
	}
	return out, selected, http.StatusOK, nil
}
