// Package subs manages subscriptions: settings, servers, preview, reactions
// to server lifecycle events, and the usage port.
package subs

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

var (
	ErrNotFound   = errors.New("subs: no such subscription")
	ErrHasLinks   = errors.New("subs: links still point to the subscription")
	ErrNotServed  = errors.New("subs: the server is not active")
	ErrStaleOrder = errors.New("subs: the servers changed meanwhile")
)

const (
	MaxName        = 60
	MaxTitle       = 60
	MaxDescription = 1000
	MinUpdateHours = 1
	MaxUpdateHours = 168
	MaxGraceMin    = 10080
)

type Subscription struct {
	ID, OwnerID                                         int64
	Name, Title, Description, DefaultFormat, ScoreNames string
	Formats                                             []string
	UpdateHours                                         int
	Hide                                                output.Hide
	AutoAdd                                             bool
	AutoAddSince, CreatedAt                             time.Time
}
type Settings struct {
	Name, Title, Description, DefaultFormat, ScoreNames string
	Formats, HideStates                                 []string
	UpdateHours, GraceMinutes                           int
	HideOn, AutoAdd                                     bool
}
type Member struct {
	ServerID   int64
	Name, Flag string
	Position   int
	InService  bool
	Server     output.Server
}
type Row struct {
	Subscription
	Members []Member
	Links   int
}
type Holder struct{ Name, State string }
type Deps struct {
	DB       *db.DB
	Events   *events.Catalog
	Settings *settings.Store
	I18n     *i18n.Catalog
	Catalog  servers.EndpointCatalog
	Now      func() time.Time
	Log      *slog.Logger
}
type Service struct{ d Deps }

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}

func (s *Service) HasCatalog() bool   { return s.d.Catalog != nil }
func Subject(id int64) events.Subject { return events.IntSubject("subscription", id) }
func (s *Service) now() db.Time       { return db.At(s.d.Now()) }

func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, id int64, actor string, payload map[string]any) error {
	_, err := s.d.Events.Record(ctx, tx, events.Event{Time: s.now(), Type: typ, Subject: Subject(id), Actor: actor, Payload: payload})
	return err
}

func fromRow(r store.Subscription) Subscription {
	return Subscription{
		ID: r.ID, OwnerID: r.OwnerID, Name: r.Name, Title: r.Title, Description: r.Description,
		Formats: []string(r.Formats), DefaultFormat: r.DefaultFormat, ScoreNames: r.ScoreNames, UpdateHours: r.UpdateHours,
		Hide:    output.Hide{On: r.HideUnhealthy, States: []string(r.HideStates), Grace: time.Duration(r.HideGraceMin) * time.Minute},
		AutoAdd: r.AutoAdd, AutoAddSince: r.AutoAddSince.Time, CreatedAt: r.CreatedAt.Time,
	}
}

func inOrder(order, picked []string) (out []string) {
	for _, o := range order {
		if slices.Contains(picked, o) {
			out = append(out, o)
		}
	}
	return out
}

func checkNames(fe store.FieldErrors, name, title, description string) {
	if n := utf8.RuneCountInString(name); n == 0 {
		fe["name"] = "subs.err.name_required"
	} else if n > MaxName {
		fe["name"] = "subs.err.name_long"
	}
	if utf8.RuneCountInString(title) > MaxTitle {
		fe["title"] = "subs.err.title_long"
	}
	if utf8.RuneCountInString(description) > MaxDescription {
		fe["description"] = "subs.err.description_long"
	}
}

func checkNameTaken(ctx context.Context, tx *sqlx.Tx, fe store.FieldErrors, name string, except int64) error {
	if fe["name"] != "" {
		return nil
	}
	taken, err := store.NameTaken(ctx, tx, name, except)
	if taken {
		fe["name"] = "subs.err.name_taken"
	}
	return err
}

func toChange(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (store.Subscription, error) {
	r, err := store.GetSubscription(ctx, q, id, scope)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return r, ErrNotFound
	case err != nil:
		return r, err
	case !scope.Writes(r.OwnerID):
		return r, access.Forbidden(access.Subscriptions)
	default:
		return r, nil
	}
}

func (s *Service) write(ctx context.Context, id int64, scope access.Scope, fn func(*sqlx.Tx, store.Subscription) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		old, err := toChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		return fn(tx, old)
	})
}

func (s *Service) Create(ctx context.Context, owner int64, name, title, description, actor string) (int64, error) {
	name, title, description = strings.TrimSpace(name), strings.TrimSpace(title), strings.TrimSpace(description)
	if title == "" {
		title = name
	}
	fe := store.FieldErrors{}
	checkNames(fe, name, title, description)
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := checkNameTaken(ctx, tx, fe, name, 0); err != nil {
			return err
		}
		if len(fe) > 0 {
			return fe
		}
		var err error
		if id, err = store.InsertSubscription(ctx, tx, owner, name, title, description, s.now()); err != nil {
			return err
		}
		return s.record(ctx, tx, "subscription.created", id, actor, map[string]any{"name": name})
	})
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Subscription, error) {
	r, err := store.GetSubscription(ctx, s.d.DB.R, id, scope)
	if errors.Is(err, store.ErrNotFound) {
		return Subscription{}, ErrNotFound
	}
	return fromRow(r), err
}

func (s *Service) inService(ctx context.Context) (map[int64]servers.ServerEndpoints, error) {
	out := map[int64]servers.ServerEndpoints{}
	if s.d.Catalog == nil {
		return out, nil
	}
	list, err := s.d.Catalog.Active(ctx)
	for _, se := range list {
		out[se.ServerID] = se
	}
	return out, err
}

func member(m store.Member, active map[int64]servers.ServerEndpoints) Member {
	out := Member{ServerID: m.ServerID, Name: m.ServerName, Position: m.Position}
	if se, ok := active[m.ServerID]; ok {
		out.InService, out.Flag = true, se.Flag
		out.Server = output.Server{ID: se.ServerID, Name: se.Name, Health: se.Health, HealthSince: se.HealthSince, Endpoints: se.Endpoints, Scores: se.Scores}
	}
	return out
}

func (s *Service) List(ctx context.Context, scope access.Scope) ([]Row, error) {
	all, err := store.ListSubscriptions(ctx, s.d.DB.R, scope)
	if err != nil {
		return nil, err
	}
	members, err := store.AllMembers(ctx, s.d.DB.R)
	if err != nil {
		return nil, err
	}
	links, err := store.LinkCounts(ctx, s.d.DB.R)
	if err != nil {
		return nil, err
	}
	active, err := s.inService(ctx)
	if err != nil {
		return nil, err
	}
	bySub := map[int64][]Member{}
	for _, m := range members {
		bySub[m.SubscriptionID] = append(bySub[m.SubscriptionID], member(m, active))
	}
	out := make([]Row, len(all))
	for i, r := range all {
		out[i] = Row{Subscription: fromRow(r), Members: bySub[r.ID], Links: links[r.ID]}
	}
	return out, nil
}

func (s *Service) loadMembers(ctx context.Context, id int64) ([]Member, error) {
	rows, err := store.Members(ctx, s.d.DB.R, id)
	if err != nil {
		return nil, err
	}
	active, err := s.inService(ctx)
	out := make([]Member, len(rows))
	for i, m := range rows {
		out[i] = member(m, active)
	}
	return out, err
}

func (s *Service) Members(ctx context.Context, id int64, scope access.Scope) ([]Member, error) {
	if _, err := s.Get(ctx, id, scope); err != nil {
		return nil, err
	}
	return s.loadMembers(ctx, id)
}

func (s *Service) Update(ctx context.Context, id int64, scope access.Scope, st Settings, actor string) (bool, error) {
	st.Name, st.Title, st.Description = strings.TrimSpace(st.Name), strings.TrimSpace(st.Title), strings.TrimSpace(st.Description)
	if st.Title == "" {
		st.Title = st.Name
	}
	fe := store.FieldErrors{}
	checkNames(fe, st.Name, st.Title, st.Description)
	if !slices.Contains(output.ScoreModes, st.ScoreNames) {
		fe["score_names"] = "subs.err.score_names"
	}
	formats := inOrder(output.Names(), st.Formats)
	if len(formats) == 0 {
		fe["formats"] = "subs.err.no_format"
	} else if !slices.Contains(formats, st.DefaultFormat) {
		fe["default_format"] = "subs.err.default_not_allowed"
	}
	if st.UpdateHours < MinUpdateHours || st.UpdateHours > MaxUpdateHours {
		fe["update_hours"] = "subs.err.update_hours"
	}
	states := inOrder(output.HideStates, st.HideStates)
	if st.HideOn && len(states) == 0 {
		fe["hide_states"] = "subs.err.hide_states"
	}
	if st.GraceMinutes < 0 || st.GraceMinutes > MaxGraceMin {
		fe["grace"] = "subs.err.grace"
	}
	changed := false
	return changed, s.write(ctx, id, scope, func(tx *sqlx.Tx, old store.Subscription) error {
		if err := checkNameTaken(ctx, tx, fe, st.Name, id); err != nil {
			return err
		}
		if len(fe) > 0 {
			return fe
		}
		next := old
		next.Name, next.Title, next.Description, next.ScoreNames = st.Name, st.Title, st.Description, st.ScoreNames
		next.Formats, next.DefaultFormat, next.UpdateHours = db.CSV(formats), st.DefaultFormat, st.UpdateHours
		next.HideUnhealthy, next.HideGraceMin, next.AutoAdd = st.HideOn, st.GraceMinutes, st.AutoAdd
		if len(states) > 0 {
			next.HideStates = db.CSV(states)
		}
		if st.AutoAdd && !old.AutoAdd {
			next.AutoAddSince = s.now()
		} else if !st.AutoAdd {
			next.AutoAddSince = db.Time{}
		}
		var changes []string
		for _, c := range []struct {
			k string
			d bool
		}{
			{"name", old.Name != next.Name}, {"title", old.Title != next.Title}, {"description", old.Description != next.Description},
			{"formats", !slices.Equal(old.Formats, next.Formats)}, {"default format", old.DefaultFormat != next.DefaultFormat},
			{"score in endpoint names", old.ScoreNames != next.ScoreNames}, {"update interval", old.UpdateHours != next.UpdateHours},
			{"hide unhealthy", old.HideUnhealthy != next.HideUnhealthy}, {"hidden states", !slices.Equal(old.HideStates, next.HideStates)},
			{"grace", old.HideGraceMin != next.HideGraceMin}, {"auto add", old.AutoAdd != next.AutoAdd},
		} {
			if c.d {
				changes = append(changes, c.k)
			}
		}
		if len(changes) == 0 {
			return nil
		}
		if err := store.UpdateSubscription(ctx, tx, next); err != nil {
			if store.Unique(err, "subs_subscriptions.name") {
				return store.FieldErrors{"name": "subs.err.name_taken"}
			}
			return err
		}
		changed = true
		return s.record(ctx, tx, "subscription.updated", id, actor, map[string]any{"changes": strings.Join(changes, ", ")})
	})
}

func (s *Service) holders(ctx context.Context, q sqlx.QueryerContext, id int64) ([]Holder, error) {
	links, err := store.LinksOf(ctx, q, id)
	var out []Holder
	for _, l := range links {
		if l.State != "deleted" {
			out = append(out, Holder{l.Name, l.State})
		}
	}
	return out, err
}

func (s *Service) Holders(ctx context.Context, id int64, scope access.Scope) ([]Holder, error) {
	if _, err := s.Get(ctx, id, scope); err != nil {
		return nil, err
	}
	return s.holders(ctx, s.d.DB.R, id)
}

func (s *Service) Delete(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, sub store.Subscription) error {
		if h, err := s.holders(ctx, tx, id); err != nil {
			return err
		} else if len(h) > 0 {
			return ErrHasLinks
		}
		if err := store.DeleteSubscription(ctx, tx, id); err != nil {
			return err
		}
		return s.record(ctx, tx, "subscription.deleted", id, actor, map[string]any{"name": sub.Name})
	})
}

func (s *Service) Usage(ctx context.Context, serverID int64) ([]string, int, error) {
	names, err := store.ServerSubscriptionNames(ctx, s.d.DB.R, serverID)
	if err != nil || len(names) == 0 {
		return names, 0, err
	}
	n, err := store.ActiveLinksOfServer(ctx, s.d.DB.R, serverID, s.now())
	return names, n, err
}

func InService(members []Member) (out []output.Server) {
	for _, m := range members {
		if m.InService {
			out = append(out, m.Server)
		}
	}
	return out
}

func (s *Service) Preview(ctx context.Context, id int64, scope access.Scope, format string, masked bool) (output.Response, []Member, error) {
	sub, err := s.Get(ctx, id, scope)
	if err != nil {
		return output.Response{}, nil, err
	}
	f, err := output.PickFormat(format, sub.Formats, sub.DefaultFormat, "")
	if err != nil {
		return output.Response{}, nil, err
	}
	members, err := s.loadMembers(ctx, id)
	if err != nil {
		return output.Response{}, nil, err
	}
	contact, err := s.d.Settings.Get(ctx, "general.admin_contact")
	if err != nil {
		return output.Response{}, nil, err
	}
	resp, err := output.Build(i18n.From(ctx), output.Request{
		Link: output.Link{State: "active"}, Title: sub.Title, UpdateHours: sub.UpdateHours, Format: f,
		Servers: InService(members), Hide: sub.Hide, Contact: contact, Now: s.d.Now(), Masked: masked, ScoreNames: sub.ScoreNames,
	})
	return resp, members, err
}

func (s *Service) Addable(ctx context.Context, id int64, scope access.Scope) ([]servers.ServerEndpoints, error) {
	members, err := s.Members(ctx, id, scope)
	if err != nil || s.d.Catalog == nil {
		return nil, err
	}
	list, err := s.d.Catalog.Active(ctx)
	var out []servers.ServerEndpoints
	for _, se := range list {
		if !slices.ContainsFunc(members, func(m Member) bool { return m.ServerID == se.ServerID }) {
			out = append(out, se)
		}
	}
	slices.SortFunc(out, func(a, b servers.ServerEndpoints) int { return cmp.Compare(a.Name, b.Name) })
	return out, err
}

func (s *Service) AddServers(ctx context.Context, id int64, scope access.Scope, serverIDs []int64, actor string) error {
	if _, err := toChange(ctx, s.d.DB.R, id, scope); err != nil {
		return err
	}
	if s.d.Catalog == nil {
		return ErrNotServed
	}
	var add []servers.ServerEndpoints
	for _, sid := range serverIDs {
		if slices.ContainsFunc(add, func(se servers.ServerEndpoints) bool { return se.ServerID == sid }) {
			continue
		}
		if se, ok, err := s.d.Catalog.Server(ctx, sid); err != nil {
			return err
		} else if !ok {
			return ErrNotServed
		} else {
			add = append(add, se)
		}
	}
	slices.SortFunc(add, func(a, b servers.ServerEndpoints) int { return cmp.Compare(a.Name, b.Name) })
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, _ store.Subscription) error {
		_, err := s.append(ctx, tx, id, add, actor, nil)
		return err
	})
}

func (s *Service) append(ctx context.Context, tx *sqlx.Tx, id int64, add []servers.ServerEndpoints, actor string, extra map[string]any) (bool, error) {
	members, err := store.Members(ctx, tx, id)
	if err != nil {
		return false, err
	}
	var names []string
	for _, se := range add {
		if slices.ContainsFunc(members, func(m store.Member) bool { return m.ServerID == se.ServerID }) {
			continue
		}
		members = append(members, store.Member{ServerID: se.ServerID})
		if err := store.AddMember(ctx, tx, id, se.ServerID, se.Name, len(members), s.now()); err != nil {
			return false, err
		}
		names = append(names, se.Name)
	}
	if len(names) == 0 {
		return false, nil
	}
	p := map[string]any{"added": strings.Join(names, ", "), "removed": "", "reordered": false}
	maps.Copy(p, extra)
	return true, s.record(ctx, tx, "subscription.servers_changed", id, actor, p)
}

func (s *Service) RemoveServer(ctx context.Context, id int64, scope access.Scope, serverID int64, actor string) error {
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, _ store.Subscription) error {
		if removed, err := s.remove(ctx, tx, id, serverID, actor, nil); err != nil {
			return err
		} else if !removed {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Service) remove(ctx context.Context, tx *sqlx.Tx, id, serverID int64, actor string, extra map[string]any) (bool, error) {
	members, err := store.Members(ctx, tx, id)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(members, func(m store.Member) bool { return m.ServerID == serverID })
	if i < 0 {
		return false, nil
	}
	name := members[i].ServerName
	if _, err := store.RemoveMember(ctx, tx, id, serverID); err != nil {
		return false, err
	}
	if err := store.SetPositions(ctx, tx, id, memberIDs(slices.Delete(members, i, i+1))); err != nil {
		return false, err
	}
	p := map[string]any{"added": "", "removed": name, "reordered": false}
	maps.Copy(p, extra)
	return true, s.record(ctx, tx, "subscription.servers_changed", id, actor, p)
}

func memberIDs(members []store.Member) []int64 {
	out := make([]int64, len(members))
	for i, m := range members {
		out[i] = m.ServerID
	}
	return out
}

func (s *Service) Move(ctx context.Context, id int64, scope access.Scope, serverID int64, down bool, actor string) error {
	return s.reorder(ctx, id, scope, actor, func(cur []int64) ([]int64, error) {
		i := slices.Index(cur, serverID)
		if i < 0 {
			return nil, ErrStaleOrder
		}
		j := i - 1
		if down {
			j = i + 1
		}
		next := slices.Clone(cur)
		if j >= 0 && j < len(next) {
			next[i], next[j] = next[j], next[i]
		}
		return next, nil
	})
}

func (s *Service) SetOrder(ctx context.Context, id int64, scope access.Scope, serverIDs []int64, actor string) error {
	return s.reorder(ctx, id, scope, actor, func(cur []int64) ([]int64, error) {
		a, b := slices.Clone(cur), slices.Clone(serverIDs)
		slices.Sort(a)
		slices.Sort(b)
		if !slices.Equal(a, b) {
			return nil, ErrStaleOrder
		}
		return serverIDs, nil
	})
}

func (s *Service) reorder(ctx context.Context, id int64, scope access.Scope, actor string, next func([]int64) ([]int64, error)) error {
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, _ store.Subscription) error {
		members, err := store.Members(ctx, tx, id)
		if err != nil {
			return err
		}
		cur := memberIDs(members)
		order, err := next(cur)
		if err != nil || slices.Equal(order, cur) {
			return err
		}
		if err := store.SetPositions(ctx, tx, id, order); err != nil {
			return err
		}
		return s.record(ctx, tx, "subscription.servers_changed", id, actor, map[string]any{"added": "", "removed": "", "reordered": true})
	})
}

func (s *Service) Subscriber() events.Subscriber {
	return events.Subscriber{
		Name: "subscriptions.servers", Types: []string{"server.activated", "server.retired"},
		Handle: func(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
			id, ok := e.Subject.Int64()
			if e.Subject.Type != "server" || !ok {
				return nil
			}
			if e.Type == "server.retired" {
				subs, err := store.SubscriptionsOfServer(ctx, tx, id)
				for _, sid := range subs {
					if _, err = s.remove(ctx, tx, sid, id, events.ActorSystem, map[string]any{"reason": "retired"}); err != nil {
						return err
					}
				}
				return err
			}
			if s.d.Catalog == nil {
				return nil
			}
			auto, err := store.AutoAddSubscriptions(ctx, tx)
			if err != nil {
				return err
			}
			var want []store.Subscription
			for _, sub := range auto {
				if !sub.AutoAddSince.After(e.Time.Time) {
					want = append(want, sub)
				}
			}
			if len(want) == 0 {
				return nil
			}
			se, ok, err := s.d.Catalog.Server(ctx, id)
			if err != nil || !ok {
				return err
			}
			for _, sub := range want {
				if _, err := s.append(ctx, tx, sub.ID, []servers.ServerEndpoints{se}, events.ActorSystem, map[string]any{"auto": true}); err != nil {
					return err
				}
			}
			return nil
		},
	}
}
