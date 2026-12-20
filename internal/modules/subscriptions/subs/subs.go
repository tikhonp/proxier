// Package subs manages subscriptions: settings, servers, preview, lifecycle reactions, and usage.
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
	MaxName, MaxTitle, MaxDescription = 60, 60, 1000
	MinUpdateHours, MaxUpdateHours    = 1, 168
	MaxGraceMin                       = 10080
	subCols                           = `s.id, s.owner_id AS ownerid, s.name, s.title, s.description, s.formats, s.default_format AS defaultformat, s.score_names AS scorenames, s.update_hours AS updatehours, s.hide_unhealthy AS hideunhealthy, s.hide_states AS hidestates, s.hide_grace_min AS hidegracemin, s.auto_add AS autoadd, s.auto_add_since AS autoaddsince, s.created_at AS createdat`
	memberCols                        = `subscription_id AS subscriptionid, server_id AS serverid, server_name AS servername, position`
)

type (
	Subscription struct {
		ID, OwnerID                                         int64
		Name, Title, Description, DefaultFormat, ScoreNames string
		Formats                                             []string
		UpdateHours                                         int
		Hide                                                output.Hide
		AutoAdd                                             bool
		AutoAddSince, CreatedAt                             time.Time
	}
	Settings struct {
		Name, Title, Description, DefaultFormat, ScoreNames string
		Formats, HideStates                                 []string
		UpdateHours, GraceMinutes                           int
		HideOn, AutoAdd                                     bool
	}
	Member struct {
		ServerID   int64
		Name, Flag string
		Position   int
		InService  bool
		Server     output.Server
	}
	Row struct {
		Subscription
		Members []Member
		Links   int
	}
	Holder struct{ Name, State string }
	Deps   struct {
		DB       *db.DB
		Events   *events.Catalog
		Settings *settings.Store
		I18n     *i18n.Catalog
		Catalog  servers.EndpointCatalog
		Now      func() time.Time
		Log      *slog.Logger
	}
	Service struct{ d Deps }
	subRow  struct {
		Subscription
		Formats, HideStates     db.CSV
		HideUnhealthy           bool
		HideGraceMin            int
		AutoAddSince, CreatedAt db.Time
	}
	listSubRow struct {
		subRow
		Links int
	}
	memberRow struct {
		SubscriptionID, ServerID int64
		ServerName               string
		Position                 int
	}
)

func grab[T any](ep *error, fn func() (T, error)) (v T) {
	if *ep == nil {
		v, *ep = fn()
	}
	return v
}
func exec(ctx context.Context, tx *sqlx.Tx, ep *error, q string, args ...any) {
	if *ep == nil {
		*ep = db.Exec(ctx, tx, q, args...)
	}
}
func changed(kv ...any) string {
	var out []string
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1].(bool) {
			out = append(out, kv[i].(string))
		}
	}
	return strings.Join(out, ", ")
}
func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}
func (s *Service) HasCatalog() bool   { return s.d.Catalog != nil }
func Subject(id int64) events.Subject { return events.IntSubject("subscription", id) }
func (r subRow) sub() Subscription {
	s := r.Subscription
	s.Formats, s.AutoAddSince, s.CreatedAt = []string(r.Formats), r.AutoAddSince.Time, r.CreatedAt.Time
	s.Hide = output.Hide{On: r.HideUnhealthy, States: []string(r.HideStates), Grace: time.Duration(r.HideGraceMin) * time.Minute}
	return s
}
func getSub(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (subRow, error) {
	r, err := db.Get[subRow](ctx, q, `SELECT `+subCols+` FROM subs_subscriptions s WHERE s.id = ? AND ? IN (0, s.owner_id)`, id, scope)
	if errors.Is(err, db.ErrNotFound) {
		return subRow{}, ErrNotFound
	}
	return r, err
}
func getMembers(ctx context.Context, q sqlx.QueryerContext, subID int64) ([]memberRow, error) {
	return db.Select[memberRow](ctx, q, `SELECT `+memberCols+` FROM subs_subscription_servers WHERE subscription_id = ? ORDER BY position`, subID)
}
func inOrder(order, picked []string) (out []string) {
	for _, o := range order {
		if slices.Contains(picked, o) {
			out = append(out, o)
		}
	}
	return out
}
func prepNames(fe db.FieldErrors, name, title, desc string) (string, string, string) {
	name, title, desc = strings.TrimSpace(name), strings.TrimSpace(title), strings.TrimSpace(desc)
	if title == "" {
		title = name
	}
	if n := utf8.RuneCountInString(name); n == 0 {
		fe["name"] = "subs.err.name_required"
	} else if n > MaxName {
		fe["name"] = "subs.err.name_long"
	}
	if utf8.RuneCountInString(title) > MaxTitle {
		fe["title"] = "subs.err.title_long"
	}
	if utf8.RuneCountInString(desc) > MaxDescription {
		fe["description"] = "subs.err.description_long"
	}
	return name, title, desc
}
func checkFields(ctx context.Context, tx *sqlx.Tx, fe db.FieldErrors, name string, except int64) error {
	if fe["name"] == "" {
		if taken, err := db.Exists(ctx, tx, `SELECT count(*) FROM subs_subscriptions WHERE name = ? AND id <> ?`, name, except); err != nil {
			return err
		} else if taken {
			fe["name"] = "subs.err.name_taken"
		}
	}
	if len(fe) > 0 {
		return fe
	}
	return nil
}
func toChange(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (subRow, error) {
	r, err := getSub(ctx, q, id, scope)
	if err == nil && !scope.Writes(r.OwnerID) {
		err = access.Forbidden(access.Subscriptions)
	}
	return r, err
}
func (s *Service) write(ctx context.Context, id int64, scope access.Scope, fn func(*sqlx.Tx, subRow) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		old, err := toChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		return fn(tx, old)
	})
}
func (s *Service) rec(ctx context.Context, tx *sqlx.Tx, ep *error, typ string, id int64, actor string, p map[string]any) {
	if *ep == nil {
		_, *ep = s.d.Events.Record(ctx, tx, events.Event{Time: db.At(s.d.Now()), Type: typ, Subject: Subject(id), Actor: actor, Payload: p})
	}
}

func (s *Service) Create(ctx context.Context, owner int64, name, title, description, actor string) (id int64, err error) {
	fe := db.FieldErrors{}
	name, title, description = prepNames(fe, name, title, description)
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		err := checkFields(ctx, tx, fe, name, 0)
		id = grab(&err, func() (int64, error) {
			return db.Insert(ctx, tx, `INSERT INTO subs_subscriptions (owner_id, name, title, description, formats, created_at) VALUES (?, ?, ?, ?, ?, ?)`, owner, name, title, description, db.CSV(output.Names()), db.At(s.d.Now()))
		})
		s.rec(ctx, tx, &err, "subscription.created", id, actor, map[string]any{"name": name})
		return err
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}
func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Subscription, error) {
	r, err := getSub(ctx, s.d.DB.R, id, scope)
	return r.sub(), err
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
func toMember(m memberRow, active map[int64]servers.ServerEndpoints) Member {
	out := Member{ServerID: m.ServerID, Name: m.ServerName, Position: m.Position}
	if se, ok := active[m.ServerID]; ok {
		out.InService, out.Flag = true, se.Flag
		out.Server = output.Server{ID: se.ServerID, Name: se.Name, Health: se.Health, HealthSince: se.HealthSince, Endpoints: se.Endpoints, Scores: se.Scores}
	}
	return out
}

func (s *Service) List(ctx context.Context, scope access.Scope) ([]Row, error) {
	all, err := db.Select[listSubRow](ctx, s.d.DB.R, `SELECT `+subCols+`, (SELECT count(*) FROM subs_links l WHERE l.subscription_id = s.id AND l.state <> 'deleted') AS links FROM subs_subscriptions s WHERE ? IN (0, s.owner_id) ORDER BY s.name, s.id`, scope)
	members := grab(&err, func() ([]memberRow, error) {
		return db.Select[memberRow](ctx, s.d.DB.R, `SELECT `+memberCols+` FROM subs_subscription_servers ORDER BY subscription_id, position`)
	})
	active := grab(&err, func() (map[int64]servers.ServerEndpoints, error) { return s.inService(ctx) })
	if err != nil {
		return nil, err
	}
	bySub, out := map[int64][]Member{}, make([]Row, len(all))
	for _, m := range members {
		bySub[m.SubscriptionID] = append(bySub[m.SubscriptionID], toMember(m, active))
	}
	for i, r := range all {
		out[i] = Row{r.sub(), bySub[r.ID], r.Links}
	}
	return out, nil
}
func (s *Service) loadMembers(ctx context.Context, id int64) ([]Member, error) {
	rows, err := getMembers(ctx, s.d.DB.R, id)
	active := grab(&err, func() (map[int64]servers.ServerEndpoints, error) { return s.inService(ctx) })
	out := make([]Member, len(rows))
	for i, m := range rows {
		out[i] = toMember(m, active)
	}
	return out, err
}
func (s *Service) Members(ctx context.Context, id int64, scope access.Scope) ([]Member, error) {
	_, err := s.Get(ctx, id, scope)
	ms := grab(&err, func() ([]Member, error) { return s.loadMembers(ctx, id) })
	return ms, err
}

func (s *Service) Update(ctx context.Context, id int64, scope access.Scope, st Settings, actor string) (bool, error) {
	fe := db.FieldErrors{}
	st.Name, st.Title, st.Description = prepNames(fe, st.Name, st.Title, st.Description)
	formats, states := inOrder(output.Names(), st.Formats), inOrder(output.HideStates, st.HideStates)
	bad := func(cond bool, field, key string) {
		if cond {
			fe[field] = key
		}
	}
	bad(!slices.Contains(output.ScoreModes, st.ScoreNames), "score_names", "subs.err.score_names")
	bad(len(formats) == 0, "formats", "subs.err.no_format")
	bad(len(formats) > 0 && !slices.Contains(formats, st.DefaultFormat), "default_format", "subs.err.default_not_allowed")
	bad(st.UpdateHours < MinUpdateHours || st.UpdateHours > MaxUpdateHours, "update_hours", "subs.err.update_hours")
	bad(st.HideOn && len(states) == 0, "hide_states", "subs.err.hide_states")
	bad(st.GraceMinutes < 0 || st.GraceMinutes > MaxGraceMin, "grace", "subs.err.grace")
	ch := false
	err := s.write(ctx, id, scope, func(tx *sqlx.Tx, old subRow) error {
		if err := checkFields(ctx, tx, fe, st.Name, id); err != nil {
			return err
		}
		hideStates, autoSince := old.HideStates, old.AutoAddSince
		if len(states) > 0 {
			hideStates = db.CSV(states)
		}
		if st.AutoAdd && !old.AutoAdd {
			autoSince = db.At(s.d.Now())
		} else if !st.AutoAdd {
			autoSince = db.Time{}
		}
		changes := changed(
			"name", old.Name != st.Name, "title", old.Title != st.Title, "description", old.Description != st.Description,
			"formats", !slices.Equal(old.Formats, db.CSV(formats)), "default format", old.DefaultFormat != st.DefaultFormat,
			"score in endpoint names", old.ScoreNames != st.ScoreNames, "update interval", old.UpdateHours != st.UpdateHours,
			"hide unhealthy", old.HideUnhealthy != st.HideOn, "hidden states", !slices.Equal(old.HideStates, hideStates),
			"grace", old.HideGraceMin != st.GraceMinutes, "auto add", old.AutoAdd != st.AutoAdd,
		)
		if changes == "" {
			return nil
		}
		err := db.Exec(ctx, tx, `UPDATE subs_subscriptions SET name = ?, title = ?, description = ?, formats = ?, default_format = ?, update_hours = ?, hide_unhealthy = ?, hide_states = ?, hide_grace_min = ?, auto_add = ?, auto_add_since = ?, score_names = ? WHERE id = ?`,
			st.Name, st.Title, st.Description, db.CSV(formats), st.DefaultFormat, st.UpdateHours, st.HideOn, hideStates, st.GraceMinutes, st.AutoAdd, autoSince, st.ScoreNames, id)
		if db.Unique(err, "subs_subscriptions.name") {
			return db.FieldErrors{"name": "subs.err.name_taken"}
		}
		if s.rec(ctx, tx, &err, "subscription.updated", id, actor, map[string]any{"changes": changes}); err == nil {
			ch = true
		}
		return err
	})
	return ch && err == nil, err
}
func (s *Service) Holders(ctx context.Context, id int64, scope access.Scope) ([]Holder, error) {
	_, err := s.Get(ctx, id, scope)
	hs := grab(&err, func() ([]Holder, error) {
		return db.Select[Holder](ctx, s.d.DB.R, `SELECT name, state FROM subs_links WHERE subscription_id = ? AND state <> 'deleted' ORDER BY name, id`, id)
	})
	return hs, err
}
func (s *Service) Delete(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, sub subRow) (err error) {
		if has, err := db.Exists(ctx, tx, `SELECT count(*) FROM subs_links WHERE subscription_id = ? AND state <> 'deleted'`, id); err != nil {
			return err
		} else if has {
			return ErrHasLinks
		}
		exec(ctx, tx, &err, `DELETE FROM subs_subscriptions WHERE id = ?`, id)
		s.rec(ctx, tx, &err, "subscription.deleted", id, actor, map[string]any{"name": sub.Name})
		return
	})
}
func (s *Service) Usage(ctx context.Context, serverID int64) ([]string, int, error) {
	names, err := db.Select[string](ctx, s.d.DB.R, `SELECT s.name FROM subs_subscriptions s JOIN subs_subscription_servers m ON m.subscription_id = s.id WHERE m.server_id = ? ORDER BY s.name, s.id`, serverID)
	if err != nil || len(names) == 0 {
		return names, 0, err
	}
	n, err := db.Count(ctx, s.d.DB.R, `SELECT count(*) FROM subs_links WHERE subscription_id IN (SELECT subscription_id FROM subs_subscription_servers WHERE server_id = ?) AND state = 'active' AND (expires_at IS NULL OR expires_at > ?)`, serverID, db.At(s.d.Now()))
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
func (s *Service) BuildOutput(ctx context.Context, loc *i18n.Localizer, sub Subscription, members []Member, link output.Link, query, override string, masked bool) (output.Response, string, string, error) {
	f, err := output.PickFormat(query, sub.Formats, sub.DefaultFormat, override)
	contact := grab(&err, func() (string, error) { return s.d.Settings.Get(ctx, "general.admin_contact") })
	resp := grab(&err, func() (output.Response, error) {
		return output.Build(loc, output.Request{Link: link, Title: sub.Title, UpdateHours: sub.UpdateHours, Format: f, Servers: InService(members), Hide: sub.Hide, Contact: contact, Now: s.d.Now(), Masked: masked, ScoreNames: sub.ScoreNames})
	})
	return resp, f, contact, err
}
func (s *Service) Preview(ctx context.Context, id int64, scope access.Scope, format string, masked bool) (output.Response, []Member, error) {
	sub, err := s.Get(ctx, id, scope)
	members := grab(&err, func() ([]Member, error) { return s.loadMembers(ctx, id) })
	if err != nil {
		return output.Response{}, nil, err
	}
	resp, _, _, err := s.BuildOutput(ctx, i18n.From(ctx), sub, members, output.Link{State: "active"}, format, "", masked)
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
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, _ subRow) error { return s.append(ctx, tx, id, add, actor, nil) })
}
func (s *Service) recServers(ctx context.Context, tx *sqlx.Tx, ep *error, id int64, actor, added, removed string, reordered bool, extra map[string]any) {
	p := map[string]any{"added": added, "removed": removed, "reordered": reordered}
	maps.Copy(p, extra)
	s.rec(ctx, tx, ep, "subscription.servers_changed", id, actor, p)
}
func (s *Service) append(ctx context.Context, tx *sqlx.Tx, id int64, add []servers.ServerEndpoints, actor string, extra map[string]any) error {
	members, err := getMembers(ctx, tx, id)
	var names []string
	now := db.At(s.d.Now())
	for _, se := range add {
		if err == nil && !slices.ContainsFunc(members, func(m memberRow) bool { return m.ServerID == se.ServerID }) {
			members, names = append(members, memberRow{ServerID: se.ServerID}), append(names, se.Name)
			exec(ctx, tx, &err, `INSERT INTO subs_subscription_servers (subscription_id, server_id, server_name, position, added_at) VALUES (?, ?, ?, ?, ?)`, id, se.ServerID, se.Name, len(members), now)
		}
	}
	if len(names) > 0 {
		s.recServers(ctx, tx, &err, id, actor, strings.Join(names, ", "), "", false, extra)
	}
	return err
}
func (s *Service) RemoveServer(ctx context.Context, id int64, scope access.Scope, serverID int64, actor string) error {
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, _ subRow) error {
		if removed, err := s.remove(ctx, tx, id, serverID, actor, nil); err != nil || removed {
			return err
		}
		return ErrNotFound
	})
}
func (s *Service) remove(ctx context.Context, tx *sqlx.Tx, id, serverID int64, actor string, extra map[string]any) (bool, error) {
	members, err := getMembers(ctx, tx, id)
	i := slices.IndexFunc(members, func(m memberRow) bool { return m.ServerID == serverID })
	if err != nil || i < 0 {
		return false, err
	}
	name := members[i].ServerName
	exec(ctx, tx, &err, `DELETE FROM subs_subscription_servers WHERE subscription_id = ? AND server_id = ?`, id, serverID)
	for j, m := range slices.Delete(members, i, i+1) {
		exec(ctx, tx, &err, `UPDATE subs_subscription_servers SET position = ? WHERE subscription_id = ? AND server_id = ?`, j+1, id, m.ServerID)
	}
	s.recServers(ctx, tx, &err, id, actor, "", name, false, extra)
	return err == nil, err
}
func (s *Service) Move(ctx context.Context, id int64, scope access.Scope, serverID int64, down bool, actor string) error {
	return s.reorder(ctx, id, scope, actor, func(cur []int64) ([]int64, error) {
		i := slices.Index(cur, serverID)
		if i < 0 {
			return nil, ErrStaleOrder
		}
		j, next := i-1, slices.Clone(cur)
		if down {
			j = i + 1
		}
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
	return s.write(ctx, id, scope, func(tx *sqlx.Tx, _ subRow) error {
		members, err := getMembers(ctx, tx, id)
		cur := make([]int64, len(members))
		for i, m := range members {
			cur[i] = m.ServerID
		}
		order := grab(&err, func() ([]int64, error) { return next(cur) })
		if err != nil || slices.Equal(order, cur) {
			return err
		}
		for i, sid := range order {
			exec(ctx, tx, &err, `UPDATE subs_subscription_servers SET position = ? WHERE subscription_id = ? AND server_id = ?`, i+1, id, sid)
		}
		s.recServers(ctx, tx, &err, id, actor, "", "", true, nil)
		return err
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
				ids, err := db.Select[int64](ctx, tx, `SELECT subscription_id FROM subs_subscription_servers WHERE server_id = ? ORDER BY subscription_id`, id)
				for _, sid := range ids {
					if err == nil {
						_, err = s.remove(ctx, tx, sid, id, events.ActorSystem, map[string]any{"reason": "retired"})
					}
				}
				return err
			}
			if s.d.Catalog == nil {
				return nil
			}
			ids, err := db.Select[int64](ctx, tx, `SELECT id FROM subs_subscriptions WHERE auto_add = 1 AND auto_add_since <= ? ORDER BY id`, e.Time)
			if err != nil || len(ids) == 0 {
				return err
			}
			se, ok, err := s.d.Catalog.Server(ctx, id)
			for _, sid := range ids {
				if err == nil && ok {
					err = s.append(ctx, tx, sid, []servers.ServerEndpoints{se}, events.ActorSystem, map[string]any{"auto": true})
				}
			}
			return err
		},
	}
}
