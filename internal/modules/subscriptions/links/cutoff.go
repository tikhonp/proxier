package links

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

var (
	ErrNoRotator    = errors.New("links: no rotator")
	ErrNotRetryable = errors.New("links: only a failed rotation can be retried")
)

const (
	ReasonNotInService   = "not in service"
	ReasonNothing        = "no rotatable values"
	ReasonRotationOff    = "rotation off"
	CutOffSubscriberName = "subscriptions.cutoff"
)

type CutOffPlan struct {
	Link                  Link
	Rotate, Skip          []PlanServer
	OtherLinks, OtherSubs int
	RotationOff           bool
}

type PlanServer struct {
	ServerID             int64
	Name, Health, Reason string
}

type CutOff struct {
	ID        int64
	CreatedAt time.Time
	CreatedBy string
	Items     []CutOffItem
}

func (c CutOff) Busy() bool {
	return slices.ContainsFunc(c.Items, func(it CutOffItem) bool { return it.State == "waiting" || it.State == "running" })
}

type CutOffItem struct {
	Position                 int
	ServerID, JobID          int64
	ServerName, State, Error string
}

func (s *Service) CanCutOff() bool { return s.d.Rotator != nil }
func (s *Service) Rotates(ctx context.Context) (bool, error) {
	return s.d.Settings.GetBool(ctx, conf.CutOffRotates)
}

func (s *Service) request(ctx context.Context, serverID int64, actor string) (req jobs.Request, reason string, err error) {
	if on, err := s.Rotates(ctx); err != nil || !on {
		return req, ReasonRotationOff, err
	}
	req, err = s.d.Rotator.RotationRequest(ctx, serverID, actor)
	switch {
	case errors.Is(err, servers.ErrNotActive):
		return req, ReasonNotInService, nil
	case errors.Is(err, servers.ErrNothingToRotate):
		return req, ReasonNothing, nil
	}
	return req, "", err
}

func (s *Service) PlanCutOff(ctx context.Context, linkID int64, scope access.Scope) (CutOffPlan, error) {
	if s.d.Rotator == nil {
		return CutOffPlan{}, ErrNoRotator
	}
	r, err := ToChange(ctx, s.d.DB.R, linkID, scope)
	if err != nil {
		return CutOffPlan{}, err
	}
	l := fromRow(r)
	members, err := s.d.Subs.Members(ctx, l.SubscriptionID, access.All)
	if err != nil {
		return CutOffPlan{}, err
	}
	on, err := s.Rotates(ctx)
	if err != nil {
		return CutOffPlan{}, err
	}
	p := CutOffPlan{Link: l, RotationOff: !on}
	var rotating []int64
	for _, m := range members {
		ps := PlanServer{ServerID: m.ServerID, Name: m.Name}
		if m.InService {
			ps.Health = m.Server.Health
		}
		if _, ps.Reason, err = s.request(ctx, m.ServerID, ""); err != nil {
			return CutOffPlan{}, err
		}
		if ps.Reason != "" {
			p.Skip = append(p.Skip, ps)
		} else {
			p.Rotate, rotating = append(p.Rotate, ps), append(rotating, m.ServerID)
		}
	}
	p.OtherLinks, p.OtherSubs, err = store.OtherActiveLinks(ctx, s.d.DB.R, rotating, linkID, s.now())
	return p, err
}

func (s *Service) CutOff(ctx context.Context, linkID int64, scope access.Scope, actor string) (int64, error) {
	if s.d.Rotator == nil {
		return 0, ErrNoRotator
	}
	var id int64
	err := s.change(ctx, linkID, scope, func(tx *sqlx.Tx, l store.Link) error {
		if l.State == "active" {
			if err := store.SetLinkState(ctx, tx, linkID, "disabled", s.now(), db.Time{}); err != nil {
				return err
			}
			if err := s.record(ctx, tx, "link.disabled", linkID, actor, nil); err != nil {
				return err
			}
		}
		members, err := store.Members(ctx, tx, int64(l.SubscriptionID))
		if err != nil {
			return err
		}
		if id, err = store.InsertCutOff(ctx, tx, linkID, s.now(), actor); err != nil {
			return err
		}
		var rotate, skipped []string
		for i, m := range members {
			it := store.CutOffItem{CutOffID: id, Position: i + 1, ServerID: m.ServerID, ServerName: m.ServerName, State: "waiting"}
			if _, it.Error, err = s.request(ctx, m.ServerID, actor); err != nil {
				return err
			}
			if it.Error != "" {
				it.State, skipped = "skipped", append(skipped, m.ServerName)
			} else {
				rotate = append(rotate, m.ServerName)
			}
			if err := store.InsertCutOffItem(ctx, tx, it); err != nil {
				return err
			}
		}
		if err := s.advance(ctx, tx, id, actor); err != nil {
			return err
		}
		return s.record(ctx, tx, "link.cut_off", linkID, actor, map[string]any{
			"servers": strings.Join(rotate, ", "), "skipped": strings.Join(skipped, ", "),
		})
	})
	if err == nil {
		s.d.Jobs.Kick()
	}
	return id, err
}

func (s *Service) advance(ctx context.Context, tx *sqlx.Tx, cutoffID int64, actor string) error {
	items, err := store.CutOffItems(ctx, tx, cutoffID)
	if err != nil || slices.ContainsFunc(items, func(it store.CutOffItem) bool { return it.State == "running" }) {
		return err
	}
	for _, it := range items {
		if it.State != "waiting" {
			continue
		}
		req, reason, err := s.request(ctx, it.ServerID, actor)
		if err != nil {
			return err
		}
		if reason != "" {
			if err := store.SetCutOffItem(ctx, tx, cutoffID, it.Position, "skipped", 0, reason); err != nil {
				return err
			}
			continue
		}
		e, err := s.d.Jobs.Enqueue(ctx, tx, req)
		if err != nil {
			return err
		}
		return store.SetCutOffItem(ctx, tx, cutoffID, it.Position, "running", e.ID, "")
	}
	return nil
}

func (s *Service) RetryCutOff(ctx context.Context, linkID int64, scope access.Scope, position int, actor string) error {
	if s.d.Rotator == nil {
		return ErrNoRotator
	}
	err := s.change(ctx, linkID, scope, func(tx *sqlx.Tx, _ store.Link) error {
		c, err := store.LatestCutOff(ctx, tx, linkID)
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotRetryable
		}
		if err != nil {
			return err
		}
		items, err := store.CutOffItems(ctx, tx, c.ID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(items, func(it store.CutOffItem) bool { return it.Position == position })
		if i < 0 || items[i].State != "failed" {
			return ErrNotRetryable
		}
		if err := store.SetCutOffItem(ctx, tx, c.ID, position, "waiting", 0, ""); err != nil {
			return err
		}
		return s.advance(ctx, tx, c.ID, actor)
	})
	if err == nil {
		s.d.Jobs.Kick()
	}
	return err
}

func (s *Service) LatestCutOff(ctx context.Context, linkID int64) (CutOff, bool, error) {
	c, err := store.LatestCutOff(ctx, s.d.DB.R, linkID)
	if errors.Is(err, store.ErrNotFound) {
		return CutOff{}, false, nil
	}
	if err != nil {
		return CutOff{}, false, err
	}
	rows, err := store.CutOffItems(ctx, s.d.DB.R, c.ID)
	if err != nil {
		return CutOff{}, false, err
	}
	out := CutOff{ID: c.ID, CreatedAt: c.CreatedAt.Time, CreatedBy: c.CreatedBy, Items: make([]CutOffItem, len(rows))}
	for i, r := range rows {
		out.Items[i] = CutOffItem{Position: r.Position, ServerID: r.ServerID, ServerName: r.ServerName, State: r.State, JobID: int64(r.JobID), Error: r.Error}
	}
	return out, true, nil
}

func (s *Service) CutOffSubscriber() events.Subscriber {
	return events.Subscriber{Name: CutOffSubscriberName, Types: []string{"server.credentials_rotated", "server.redeploy_failed"}, Handle: s.onRotationEnded}
}

func (s *Service) onRotationEnded(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
	jobID, ok := events.JobID(e.Actor)
	if s.d.Rotator == nil || !ok || (e.Type == "server.redeploy_failed" && e.Payload["kind"] != "rotate") {
		return nil
	}
	it, err := store.RunningCutOffItem(ctx, tx, jobID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	state, msg := "done", ""
	if e.Type == "server.redeploy_failed" {
		state = "failed"
		if events.Bool(e.Payload, "cancelled") {
			msg = "cancelled"
		} else {
			msg, _ = e.Payload["error"].(string)
		}
	}
	if err := store.SetCutOffItem(ctx, tx, it.CutOffID, it.Position, state, jobID, msg); err != nil {
		return err
	}
	return s.advance(ctx, tx, it.CutOffID, "event:"+strconv.FormatInt(e.ID, 10))
}
