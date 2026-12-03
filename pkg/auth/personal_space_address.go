package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/SocialGouv/iterion/pkg/identity"
)

// personalSlugAttempts is how many slugs a personal space's creation tries
// for one address: the address's slug, then its -2 … -N variants
// (createPersonalOrg, createPersonalSpaceIn).
const personalSlugAttempts = 10

// FollowAddressInPersonalSpace rewrites the slug and the name of the
// personal organization and team account userID created, where they are
// still ones derived from an address the account held — the address it left
// (from), or any older one its history keeps (identity.User.EmailHistory):
// the slug from the slugified address (or a -N variant a collision chose),
// the name from the address itself (an account with no name). They become
// what the address it moved to (to) derives, so no address it left stays on
// what the account and the platform's administrators read — a rename that
// failed at one change is made at the next. A slug or a name that is not
// derived from one of its addresses was chosen by someone and stays, and a
// personal space of another account this one is a member of is not touched.
//
// It runs after the address change is committed, detached from the request
// so a client that hangs up does not stop it halfway. A failure does not undo
// the change: it is answered beside what was renamed, for the caller's audit
// line, and the account can rename its space itself. It answers one line per
// organization or team it rewrote, naming its id and the fields it moved.
func (s *Service) FollowAddressInPersonalSpace(ctx context.Context, userID, from, to string) ([]string, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), noticeSendTimeout)
	defer cancel()
	var renamed []string
	var errs []error

	held := []string{from}
	u, err := s.store.GetUser(rctx, userID)
	if err != nil {
		errs = append(errs, fmt.Errorf("read the address history of user %s: %w", userID, err))
	}
	for _, a := range u.EmailHistory {
		if a != from && a != to {
			held = append(held, a)
		}
	}

	oms, err := s.store.ListOrgMembershipsByUser(rctx, userID)
	if err != nil {
		errs = append(errs, fmt.Errorf("list the organizations of user %s: %w", userID, err))
	}
	for _, om := range oms {
		o, err := s.store.GetOrg(rctx, om.OrgID)
		if errors.Is(err, identity.ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("read organization %s: %w", om.OrgID, err))
			continue
		}
		if !o.Personal || o.CreatedBy != userID {
			continue
		}
		line, err := renameDerived(o.ID, o.Slug, o.Name, held, to, "org", func(p identity.OrgPatch) error {
			_, err := s.store.PatchOrg(rctx, o.ID, p)
			return err
		}, identity.ErrOrgSlugAlreadyTaken, func(name, slug *string) identity.OrgPatch {
			return identity.OrgPatch{Name: name, Slug: slug}
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("rename personal organization %s: %w", o.ID, err))
		} else if line != "" {
			renamed = append(renamed, "org "+line)
		}
	}

	ms, err := s.store.ListMembershipsByUser(rctx, userID)
	if err != nil {
		errs = append(errs, fmt.Errorf("list the teams of user %s: %w", userID, err))
	}
	for _, m := range ms {
		t, err := s.store.GetTeam(rctx, m.TeamID)
		if errors.Is(err, identity.ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("read team %s: %w", m.TeamID, err))
			continue
		}
		if !t.Personal || t.CreatedBy != userID {
			continue
		}
		line, err := renameDerived(t.ID, t.Slug, t.Name, held, to, "team", func(p identity.TeamPatch) error {
			_, err := s.store.PatchTeam(rctx, t.ID, p)
			return err
		}, identity.ErrSlugAlreadyTaken, func(name, slug *string) identity.TeamPatch {
			return identity.TeamPatch{Name: name, Slug: slug}
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("rename personal team %s: %w", t.ID, err))
		} else if line != "" {
			renamed = append(renamed, "team "+line)
		}
	}

	err = errors.Join(errs...)
	if err != nil && s.logger != nil {
		s.logger.Error("auth: the personal space of user %s still carries the address it left: %v (renamed: %v)", userID, err, renamed)
	}
	return renamed, err
}

// renameDerived moves one personal organization or team (id, its current
// slug and name) to the address to, for whichever of the two fields is still
// one an address in held (the addresses the account left) derived, trying
// the slug to derives and its -N variants while another holds it. It answers
// a line naming what moved, empty when nothing was derived from them.
func renameDerived[P any](id, slug, name string, held []string, to, fallback string, patch func(P) error, taken error, build func(name, slug *string) P) (string, error) {
	var newName *string
	slugMoves := false
	for _, addr := range held {
		if name == addr && newName == nil {
			n := to
			newName = &n
		}
		slugMoves = slugMoves || slugDerivedFrom(slug, addr)
	}
	if newName == nil && !slugMoves {
		return "", nil
	}
	if !slugMoves {
		if err := patch(build(newName, nil)); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s: name", id), nil
	}
	base := identity.SlugifyTeamName(to)
	if base == "" {
		base = fallback
	}
	for attempt := 0; attempt < personalSlugAttempts; attempt++ {
		next := base
		if attempt > 0 {
			next = fmt.Sprintf("%s-%d", base, attempt+1)
		}
		if next == slug {
			// The address it moved to derives the slug it already has.
			if newName == nil {
				return "", nil
			}
			if err := patch(build(newName, nil)); err != nil {
				return "", err
			}
			return fmt.Sprintf("%s: name", id), nil
		}
		err := patch(build(newName, &next))
		if errors.Is(err, taken) {
			continue
		}
		if err != nil {
			return "", err
		}
		moved := fmt.Sprintf("%s: slug %s -> %s", id, slug, next)
		if newName != nil {
			moved += ", name"
		}
		return moved, nil
	}
	return "", fmt.Errorf("no free slug among %s and its %d variants", base, personalSlugAttempts-1)
}

// slugDerivedFrom reports whether slug is one a personal space's creation
// derives from addr: the slugified address, or that slug with the -N suffix a
// collision appended. An address that slugifies to nothing derived the
// fallback slug, which carries none of it: false.
func slugDerivedFrom(slug, addr string) bool {
	base := identity.SlugifyTeamName(addr)
	if base == "" {
		return false
	}
	if slug == base {
		return true
	}
	for n := 2; n <= personalSlugAttempts; n++ {
		if slug == fmt.Sprintf("%s-%d", base, n) {
			return true
		}
	}
	return false
}
