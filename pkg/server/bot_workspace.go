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
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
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
	var selected *forge.RepoIntegration
	if s.forgeIntegrations != nil {
		rows, e := s.forgeIntegrations.ListByTenant(ctx, team)
		if e != nil {
			s.httpErrorFor(w, r, http.StatusServiceUnavailable, "repository contexts unavailable")
			return
		}
		for _, row := range rows {
			if row.TenantID != team || row.Retired || !slices.ContainsFunc(row.BotIDs, func(b string) bool { return sameBot(b, bot.entry.Name) }) {
				continue
			}
			out.Installations = append(out.Installations, workspaceInstallation{row.ID, row.ConnectionID, row.RepoFullName, row.Provider})
			if row.ID == target {
				selected = &row
			}
		}
	} else if target != "all" && target != "none" {
		s.httpErrorFor(w, r, http.StatusServiceUnavailable, "repository contexts unavailable")
		return
	}
	if target != "all" && target != "none" && selected == nil {
		s.httpErrorFor(w, r, http.StatusNotFound, "installation is not available for this bot in this team")
		return
	}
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
	var readErr error
	runs, err := s.runs.ListCtx(ctx, runview.ListFilter{Limit: limit + 1, Match: func(run *store.Run) bool {
		// The store scopes cloud reads; keep the explicit guard for filesystem
		// and memory stores too. Legacy name-only identities are not exact proof.
		if run.TenantID != team || run.BotID == "" || !botMatch(run) {
			return false
		}
		ok, e := matchSource(run)
		if e != nil {
			readErr = e
		}
		return ok
	}})
	if err != nil || readErr != nil {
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
		out.HistoryNotice += " This view uses recorded webhook or schedule identities. Runs with missing, deleted or unproven source associations are not included; repository names alone are not used."
	}
	s.writeJSONFor(w, r, out)
}

// The predicate runs BEFORE the list limit on both indexed and filesystem
// stores. Source-store failures fail the response; missing historical records
// merely cannot prove attribution. No guess from BotOrigin (code repository).
func (s *Server) workspaceRunTarget(ctx context.Context, team, target string, selected *forge.RepoIntegration) (func(*store.Run) (bool, error), error) {
	if target == "all" {
		return func(*store.Run) (bool, error) { return true, nil }, nil
	}
	schedules := map[string]bool{}
	if s.scheduledBots != nil {
		rows, err := s.scheduledBots.ListByTenant(ctx, team)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.TenantID != team {
				continue
			}
			schedules[row.ID] = (selected != nil && row.RepoIntegrationID == selected.ID) || (target == "none" && row.RepoIntegrationID == "")
		}
	}
	if s.cfg.TriggerStore != nil {
		rows, err := s.cfg.TriggerStore.ListByTenant(ctx, team)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.TenantID != team {
				continue
			}
			match := (selected != nil && row.ForgeBinding == trigger.ForgeBindingForIntegration(selected.ID)) || (target == "none" && row.ForgeBinding == "")
			// An ambiguous ID across the two schedule stores is not proof.
			if _, collision := schedules[row.ID]; collision {
				schedules[row.ID] = false
			} else {
				schedules[row.ID] = match
			}
		}
	}
	return func(run *store.Run) (bool, error) {
		if run.Source == nil {
			return false, nil
		}
		src := run.Source
		if src.Kind == store.RunSourceKindSchedule && src.ScheduleID != "" {
			// The schedule's repository is editable. Classify the run's sealed
			// target, never today's schedule; editing it must not rewrite history.
			if target == "none" && (run.RepoURL != "" || run.ProjectPath != "") {
				return false, nil
			}
			return schedules[src.ScheduleID], nil
		}
		if selected == nil || selected.WebhookID == "" || src.Kind != store.RunSourceKindWebhook || src.DeliveryID == "" {
			return false, nil
		}
		if s.webhookDeliveries == nil {
			return false, errors.New("delivery store unavailable")
		}
		d, err := s.webhookDeliveries.Get(ctx, src.DeliveryID)
		if errors.Is(err, webhooks.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return d.TenantID == team && d.WebhookID == selected.WebhookID, nil
	}, nil
}
