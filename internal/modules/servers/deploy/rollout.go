package deploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

// SubscriberName is the event subscriber that advances rollouts.
const SubscriberName = "servers.rollout"

var (
	ErrMixedTemplates = errors.New("deploy: a rollout upgrades the servers of one template")
	ErrNothingToRoll  = errors.New("deploy: no server was chosen")
	ErrRolloutProblem = errors.New("deploy: a server cannot be upgraded; the plan shows why")
)

// RolloutItemPlan is one server of a rollout screen.
type RolloutItemPlan struct {
	ServerID      int64
	Name          string
	From, To      int
	FilesChanged  int
	MissingParams []string
	Skip          string
	Problem       string
}

type plannedRolloutItem struct {
	plan RolloutItemPlan
	comp *computed
}

type rolloutTarget struct {
	TemplateID int64
	Version    int
}

// PlanRollout shows what upgrading the chosen servers to their template's default version would do.
func (s *Service) PlanRollout(ctx context.Context, serverIDs []int64) ([]RolloutItemPlan, error) {
	return s.PlanRolloutWith(ctx, serverIDs, nil)
}

// PlanRolloutWith is PlanRollout with per-server parameter values.
func (s *Service) PlanRolloutWith(ctx context.Context, serverIDs []int64, params map[int64]map[string]string) ([]RolloutItemPlan, error) {
	items, _, err := s.planRollout(ctx, serverIDs, params)
	if err != nil {
		return nil, err
	}
	out := make([]RolloutItemPlan, len(items))
	for i, it := range items {
		out[i] = it.plan
	}
	return out, nil
}

func (s *Service) planRollout(ctx context.Context, serverIDs []int64, params map[int64]map[string]string) ([]plannedRolloutItem, rolloutTarget, error) {
	if len(serverIDs) == 0 {
		return nil, rolloutTarget{}, ErrNothingToRoll
	}
	var servers []store.Server
	seen := map[int64]bool{}
	for _, id := range serverIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		srv, err := store.GetServer(ctx, s.DB.R, id)
		if err != nil {
			return nil, rolloutTarget{}, err
		}
		servers = append(servers, srv)
	}
	tpl := servers[0].TemplateID
	for _, srv := range servers {
		if srv.TemplateID != tpl {
			return nil, rolloutTarget{}, ErrMixedTemplates
		}
	}
	info, err := s.Templates.Get(ctx, tpl)
	if err != nil {
		return nil, rolloutTarget{}, err
	}
	if info.DefaultVersion == 0 {
		return nil, rolloutTarget{}, errors.New("the template has no default version")
	}
	to := rolloutTarget{TemplateID: tpl, Version: info.DefaultVersion}
	slices.SortFunc(servers, func(a, b store.Server) int { return cmp.Compare(a.Name, b.Name) })
	out := make([]plannedRolloutItem, 0, len(servers))
	for _, srv := range servers {
		it := plannedRolloutItem{plan: RolloutItemPlan{ServerID: srv.ID, Name: srv.Name, From: srv.TemplateVersion, To: to.Version}}
		switch {
		case srv.State != "active" || srv.Retiring():
			it.plan.Skip = "servers.rollout.skip.not_active"
		case srv.TemplateVersion == to.Version:
			it.plan.Skip = "servers.rollout.skip.current"
		default:
			c, err := s.compute(ctx, srv, Target{Kind: KindUpgrade, Version: to.Version, Params: params[srv.ID]}, nil)
			var re *RenderError
			switch {
			case errors.As(err, &re):
				it.plan.Problem = re.Message
			case err != nil:
				return nil, to, err
			default:
				it.comp = c
				it.plan.FilesChanged, it.plan.MissingParams = len(c.Plan.Files), c.Plan.MissingParams
			}
		}
		out = append(out, it)
	}
	return out, to, nil
}

// StartRollout upgrades the chosen servers to their template's default version, one at a time.
func (s *Service) StartRollout(ctx context.Context, serverIDs []int64, params map[int64]map[string]string, actor string) (int64, error) {
	items, to, err := s.planRollout(ctx, serverIDs, params)
	if err != nil {
		return 0, err
	}
	errs := FieldErrors{}
	type prepared struct {
		plan           RolloutItemPlan
		public, secret map[string]string
	}
	rows := make([]prepared, 0, len(items))
	for _, it := range items {
		p := prepared{plan: it.plan, public: map[string]string{}, secret: map[string]string{}}
		if it.plan.Skip == "" {
			if it.plan.Problem != "" {
				return 0, ErrRolloutProblem
			}
			for k, m := range it.comp.Errs {
				errs["server."+strconv.FormatInt(it.plan.ServerID, 10)+"."+k] = m
			}
			for _, par := range it.comp.Man.Parameters {
				v, ok := params[it.plan.ServerID][par.Key]
				if !ok {
					continue
				}
				if par.Secret {
					p.secret[par.Key] = v
				} else {
					p.public[par.Key] = v
				}
			}
		}
		rows = append(rows, p)
	}
	if len(errs) > 0 {
		return 0, errs
	}

	var id int64
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		if id, err = store.InsertRollout(ctx, tx, to.TemplateID, to.Version, actor, db.At(s.Now())); err != nil {
			return err
		}
		var names []string
		for i, p := range rows {
			it := store.RolloutItem{RolloutID: id, Position: i, ServerID: p.plan.ServerID, FromVersion: p.plan.From, Params: marshalParams(p.public),
				ParamsSecret: sealed.SealRolloutParams(s.Vault, id, i, p.secret), State: "waiting"}
			if p.plan.Skip != "" {
				it.State, it.Error = "skipped", p.plan.Skip
			} else {
				names = append(names, p.plan.Name)
			}
			if err := store.InsertRolloutItem(ctx, tx, it); err != nil {
				return err
			}
		}
		if _, err := s.Events.Record(ctx, tx, events.Event{Type: "server.rollout_started", Subject: rolloutSubject(id), Actor: actor,
			Payload: map[string]any{"servers": names, "to_version": to.Version}}); err != nil {
			return err
		}
		ro, err := store.GetRollout(ctx, tx, id)
		if err != nil {
			return err
		}
		return s.advance(ctx, tx, ro, actor)
	})
	if err != nil {
		return 0, err
	}
	s.Jobs.Kick()
	return id, nil
}

func rolloutSubject(id int64) events.Subject {
	return events.Subject{Type: "rollout", ID: strconv.FormatInt(id, 10)}
}

func (s *Service) advance(ctx context.Context, tx *sqlx.Tx, ro store.Rollout, actor string) error {
	if ro.State != "running" {
		return nil
	}
	items, err := store.RolloutItems(ctx, tx, ro.ID)
	if err != nil || slices.ContainsFunc(items, func(it store.RolloutItem) bool { return it.State == "running" }) {
		return err
	}
	for _, it := range items {
		if it.State != "waiting" {
			continue
		}
		if started, err := s.startItem(ctx, tx, ro, it, actor); err != nil || started {
			return err
		}
	}
	if err := store.SetRolloutState(ctx, tx, ro.ID, "done"); err != nil {
		return err
	}
	return s.finishRollout(ctx, tx, ro.ID, actor)
}

func (s *Service) startItem(ctx context.Context, tx *sqlx.Tx, ro store.Rollout, it store.RolloutItem, actor string) (bool, error) {
	srv, err := store.GetServer(ctx, tx, it.ServerID)
	if err != nil {
		return false, err
	}
	switch {
	case srv.State != "active" || srv.Retiring():
		return false, store.SetRolloutItem(ctx, tx, ro.ID, it.Position, "skipped", 0, "servers.rollout.skip.not_active")
	case srv.TemplateVersion == ro.ToVersion:
		return false, store.SetRolloutItem(ctx, tx, ro.ID, it.Position, "skipped", 0, "servers.rollout.skip.current")
	}
	secret, err := sealed.OpenRolloutParams(s.Vault, ro.ID, it.Position, it.ParamsSecret)
	if err != nil {
		return false, err
	}
	p := deployPayload{
		base:         base{ServerID: srv.ID, Kind: KindUpgrade, Rollout: ro.ID},
		ToVersion:    ro.ToVersion,
		Params:       store.ParseParams(it.Params),
		SecretParams: slices.Sorted(maps.Keys(secret)),
	}
	secrets := make(map[string]string, len(secret))
	for k, v := range secret {
		secrets[paramSecretPrefix+k] = v
	}
	e, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{Type: JobDeploy, Payload: p, Secrets: secrets, ResourceKey: serverKey(srv.ID), CreatedBy: actor})
	if err != nil {
		return false, err
	}
	return true, store.SetRolloutItem(ctx, tx, ro.ID, it.Position, "running", e.ID, "")
}

func (s *Service) finishRollout(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error {
	ro, err := store.GetRollout(ctx, tx, id)
	if err != nil || ro.State == "running" {
		return err
	}
	items, err := store.RolloutItems(ctx, tx, id)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, it := range items {
		if it.State == "running" {
			return nil
		}
		counts[it.State]++
	}
	if first, err := store.FinishRollout(ctx, tx, id, db.At(s.Now())); err != nil || !first {
		return err
	}
	_, err = s.Events.Record(ctx, tx, events.Event{Type: "server.rollout_finished", Subject: rolloutSubject(id), Actor: actor,
		Payload: map[string]any{"state": ro.State, "done": counts["done"], "failed": counts["failed"], "not_started": counts["waiting"], "skipped": counts["skipped"]}})
	return err
}

// StopRollout stops a running rollout so no further items start.
func (s *Service) StopRollout(ctx context.Context, id int64, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		ro, err := store.GetRollout(ctx, tx, id)
		if err != nil {
			return err
		}
		if ro.State != "running" {
			return ErrNotAllowed
		}
		if err := store.SetRolloutState(ctx, tx, id, "cancelled"); err != nil {
			return err
		}
		return s.finishRollout(ctx, tx, id, actor)
	})
}

// Subscriber advances rollouts when their deploy jobs finish.
func (s *Service) Subscriber() events.Subscriber {
	return events.Subscriber{
		Name: SubscriberName, Types: []string{"server.redeployed", "server.redeploy_failed"},
		Handle: s.onRolloutEvent,
	}
}

func (s *Service) onRolloutEvent(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
	rid := payloadInt(e.Payload, "rollout")
	jobID, ok := jobOf(e.Actor)
	if rid == 0 || !ok {
		return nil
	}
	ro, err := store.GetRollout(ctx, tx, rid)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	it, found, err := store.RolloutItemForJob(ctx, tx, rid, jobID)
	if err != nil || !found || it.State != "running" {
		return err
	}
	if e.Type == "server.redeployed" {
		if err := store.SetRolloutItem(ctx, tx, rid, it.Position, "done", 0, ""); err != nil {
			return err
		}
		if err := s.advance(ctx, tx, ro, events.ActorSystem); err != nil {
			return err
		}
	} else {
		msg, _ := e.Payload["error"].(string)
		if cancelled, _ := e.Payload["cancelled"].(bool); cancelled {
			msg = "cancelled"
		}
		if err := store.SetRolloutItem(ctx, tx, rid, it.Position, "failed", 0, msg); err != nil {
			return err
		}
		if ro.State == "running" {
			if err := store.SetRolloutState(ctx, tx, rid, "stopped"); err != nil {
				return err
			}
		}
	}
	return s.finishRollout(ctx, tx, rid, events.ActorSystem)
}

func payloadInt(p map[string]any, key string) int64 {
	switch v := p[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	}
	return 0
}

func jobOf(actor string) (int64, bool) {
	rest, ok := strings.CutPrefix(actor, "job:")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	return n, err == nil
}
