package notify

import (
	"context"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

// SubjectOwner is module.SubjectOwner: who owns the subject of an event.
type SubjectOwner interface {
	Owner(ctx context.Context, s events.Subject) (member int64, ok bool, err error)
}

// AddOwner registers a module whose things have owners.
func (s *Service) AddOwner(o SubjectOwner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owners = append(s.owners, o)
}

func inAudience(t events.Type, g access.Grant, owns bool) bool {
	switch t.Audience {
	case events.AudienceSubject:
		return owns
	case events.AudienceSettings:
		return g.Can(access.Settings, access.LevelManage)
	}
	return owns || managesArea(g, t.Module)
}

func managesArea(g access.Grant, module string) bool {
	switch a := access.AreaOfModule(module); a {
	case access.Servers, access.Settings:
		return g.Can(access.Servers, access.LevelManage) || g.Can(access.Settings, access.LevelManage)
	default:
		return g.Can(a, a.Top())
	}
}

func mayReceive(t events.Type, g access.Grant) bool {
	if t.Audience != events.AudienceArea {
		return inAudience(t, g, true)
	}
	a := access.AreaOfModule(t.Module)
	return managesArea(g, t.Module) || a.ManageLevel() == access.LevelOwn && g.Sees(a)
}

func (s *Service) recipients(ctx context.Context, tx *sqlx.Tx, e events.Event, t events.Type) ([]auth.Member, error) {
	rules, err := db.SelectMap[int64, bool](ctx, tx, `SELECT member_id AS k, enabled AS v FROM notification_rules WHERE event_type = ?`, e.Type)
	if err != nil {
		return nil, err
	}
	owner, owned, err := s.owner(ctx, e.Subject)
	if err != nil {
		return nil, err
	}
	roster, err := s.a.Roster(ctx)
	if err != nil {
		return nil, err
	}
	var out []auth.Member
	for _, m := range roster {
		if m.Removed() || !m.SetUp() {
			continue
		}
		on, chosen := rules[m.ID]
		if !chosen {
			on = t.Notify
		}
		if on && inAudience(t, m.Grant, owned && owner == m.ID) {
			out = append(out, m.Member)
		}
	}
	return out, nil
}

func (s *Service) owner(ctx context.Context, sub events.Subject) (int64, bool, error) {
	switch sub.Type {
	case "":
		return 0, false, nil
	case "member", "admin":
		id := auth.SubjectMember(sub)
		return id, id > 0, nil
	}
	s.mu.RLock()
	owners := append([]SubjectOwner(nil), s.owners...)
	s.mu.RUnlock()
	for _, o := range owners {
		id, ok, err := o.Owner(ctx, sub)
		if err != nil || ok {
			return id, ok, err
		}
	}
	return 0, false, nil
}
