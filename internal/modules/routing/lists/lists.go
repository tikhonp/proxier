// Package lists manages routing lists, their ordered services, effective views (ADR 0013),
// the server-hostname guard, and list warnings.
package lists

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

var (
	ErrNotFound   = errors.New("lists: no such list")
	ErrDefault    = errors.New("lists: the default list can't be deleted")
	ErrStaleOrder = errors.New("lists: the services changed meanwhile")
	ErrNotMember  = errors.New("lists: the service is not in the list")
	ErrMoveTo     = errors.New("lists: the targets must move to another list")
	targetWord    = map[string]string{"router": "router", "shadowrocket": "Shadowrocket"}
)

const (
	MaxName        = 60
	MaxDescription = 1000
	refusalsShown  = 5
	refusalsSince  = 7 * 24 * time.Hour
)

type GuardError struct {
	List, Service, Domain, Server, Hostname string
	ListIDs                                 []int64
}

func (e *GuardError) Error() string {
	return fmt.Sprintf("lists: %s (%s) in %s would cover %s, the hostname of %s", e.Domain, e.Service, e.List, e.Hostname, e.Server)
}

type HasTargetsError struct{ Targets []string }

func (e *HasTargetsError) Error() string {
	return "lists: followed by " + strings.Join(e.Targets, ", ")
}

type List struct {
	ID, OwnerID       int64
	Name, Description string
	Default           bool
	CreatedAt         time.Time
}
type Target struct {
	Kind, Name, State string
	ID, OwnerID       int64
	LastFetch         time.Time
}
type Row struct {
	List
	Services, Domains, Warnings int
	Targets                     []Target
}
type Membership struct {
	List     List
	Position int
}
type Member struct {
	Position int
	Service  services.Item
	Snapshot services.Snapshot
	Owned    own.Owned
}
type View struct {
	List    List
	Members []Member
	Result  own.Result
}
type Warning struct {
	Kind       string
	At         time.Time
	Text, Href string
}

type memberRow struct {
	ServiceID int64 `db:"service_id"`
	Position  int   `db:"position"`
}
type membershipRow struct {
	ListID    int64  `db:"list_id"`
	OwnerID   int64  `db:"owner_id"`
	Name      string `db:"name"`
	IsDefault bool   `db:"is_default"`
	Position  int    `db:"position"`
}
type targetRow struct {
	Kind      string  `db:"kind"`
	ID        int64   `db:"id"`
	OwnerID   int64   `db:"owner_id"`
	Name      string  `db:"name"`
	State     string  `db:"state"`
	LastFetch db.Time `db:"last_fetch"`
}

type Deps struct {
	DB        *db.DB
	Events    *events.Catalog
	Services  *services.Service
	Hostnames servers.ServerHostnames
	Marker    change.Marker
	Now       func() time.Time
	Log       *slog.Logger
}

type Service struct{ d Deps }

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Marker == nil {
		d.Marker = change.None{}
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{d: d}
}

func Subject(id int64) events.Subject   { return events.IntSubject("routing_list", id) }
func WritesAll(scope access.Scope) bool { return scope.Writes(0) }

func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, sub events.Subject, actor string, p map[string]any) error {
	return store.Record(ctx, tx, s.d.Events, s.d.Now, typ, sub, actor, p)
}

func toList(l store.List) List {
	return List{ID: l.ID, OwnerID: l.OwnerID, Name: l.Name, Description: l.Description, Default: l.IsDefault, CreatedAt: l.CreatedAt.Time}
}

func getList(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (store.List, error) {
	l, err := store.GetList(ctx, q, id, scope)
	return store.NotFound(l, err, ErrNotFound)
}

func toChange(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (store.List, error) {
	l, err := getList(ctx, q, id, scope)
	if err == nil && !scope.Writes(l.OwnerID) {
		return l, access.Forbidden(access.Routing)
	}
	return l, err
}

func (s *Service) writeList(ctx context.Context, id int64, scope access.Scope, fn func(tx *sqlx.Tx, l store.List) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		l, err := toChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		return fn(tx, l)
	})
}

func listMembers(ctx context.Context, q sqlx.QueryerContext, listID int64) ([]memberRow, error) {
	return db.Select[memberRow](ctx, q, `SELECT service_id, position FROM routing_list_services WHERE list_id = ? ORDER BY position`, listID)
}

func membershipsOf(ctx context.Context, q sqlx.QueryerContext, serviceID int64, scope access.Scope) ([]membershipRow, error) {
	return db.Select[membershipRow](ctx, q, `SELECT m.list_id, l.owner_id, l.name, l.is_default, m.position FROM routing_list_services m JOIN routing_lists l ON l.id = m.list_id WHERE m.service_id = ? AND ? IN (0, l.owner_id) ORDER BY l.name`, serviceID, scope)
}

func listTargets(ctx context.Context, q sqlx.QueryerContext, listID int64) ([]targetRow, error) {
	return db.Select[targetRow](ctx, q, `SELECT 'router' AS kind, id, owner_id, name, state, NULL AS last_fetch FROM routing_routers WHERE list_id = ?
		UNION ALL SELECT 'shadowrocket', id, owner_id, name, CASE enabled WHEN 1 THEN 'enabled' ELSE 'disabled' END, last_fetch_at FROM routing_shadowrocket WHERE list_id = ? ORDER BY 1, 4`, listID, listID)
}

func setPositions(ctx context.Context, x sqlx.ExtContext, listID int64, serviceIDs []int64) error {
	for i, id := range serviceIDs {
		if err := db.Exec(ctx, x, `UPDATE routing_list_services SET position = ? WHERE list_id = ? AND service_id = ?`, i+1, listID, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (List, error) {
	l, err := getList(ctx, s.d.DB.R, id, scope)
	return toList(l), err
}

func (s *Service) Default(ctx context.Context) (List, error) {
	l, err := store.DefaultList(ctx, s.d.DB.R)
	l, err = store.NotFound(l, err, ErrNotFound)
	return toList(l), err
}

func (s *Service) All(ctx context.Context, scope access.Scope) ([]List, error) {
	rows, err := store.Lists(ctx, s.d.DB.R, scope)
	return store.Map(rows, toList), err
}

func (s *Service) List(ctx context.Context, scope access.Scope) ([]Row, error) {
	all, err := s.All(ctx, scope)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	srv, err := s.servers(ctx)
	if err != nil {
		return nil, err
	}
	return store.MapErr(all, func(l List) (Row, error) {
		v, err := s.view(ctx, l, srv, nil)
		if err != nil {
			return Row{}, err
		}
		t, err := s.Targets(ctx, l.ID)
		if err != nil {
			return Row{}, err
		}
		w, err := s.warnings(ctx, v)
		return Row{List: l, Services: len(v.Members), Domains: v.Result.Count(), Targets: t, Warnings: len(w)}, err
	})
}

func fields(ctx context.Context, q sqlx.QueryerContext, id int64, name, desc string) (store.FieldErrors, error) {
	fe := store.FieldErrors{}
	if n := utf8.RuneCountInString(name); n < 1 || n > MaxName {
		fe["name"] = "lists.err.name"
	} else if taken, err := store.Taken(ctx, q, "routing_lists", "name", name, id); err != nil {
		return nil, err
	} else if taken {
		fe["name"] = "lists.err.name_taken"
	}
	if utf8.RuneCountInString(desc) > MaxDescription {
		fe["description"] = "lists.err.description"
	}
	return fe, nil
}

func (s *Service) Create(ctx context.Context, owner int64, name, desc, actor string) (int64, error) {
	name, desc = strings.TrimSpace(name), strings.TrimSpace(desc)
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if fe, err := fields(ctx, tx, 0, name, desc); err != nil {
			return err
		} else if len(fe) > 0 {
			return fe
		}
		var err error
		if id, err = db.Insert(ctx, tx, `INSERT INTO routing_lists (owner_id, name, description, is_default, created_at) VALUES (?, ?, ?, 0, ?)`, owner, name, desc, db.At(s.d.Now())); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.list_created", Subject(id), actor, map[string]any{"name": name})
	})
}

func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, name, desc, actor string) (bool, error) {
	name, desc = strings.TrimSpace(name), strings.TrimSpace(desc)
	changed := false
	return changed, s.writeList(ctx, id, scope, func(tx *sqlx.Tx, cur store.List) error {
		if fe, err := fields(ctx, tx, id, name, desc); err != nil {
			return err
		} else if len(fe) > 0 {
			return fe
		}
		var changes []string
		payload := map[string]any{}
		if name != cur.Name {
			changes = append(changes, "name")
			payload["from"], payload["to"] = cur.Name, name
		}
		if desc != cur.Description {
			changes = append(changes, "description")
		}
		if len(changes) == 0 {
			return nil
		}
		changed = true
		if err := db.Exec(ctx, tx, `UPDATE routing_lists SET name = ?, description = ? WHERE id = ?`, name, desc, id); err != nil {
			return err
		}
		payload["changes"] = strings.Join(changes, ", ")
		return s.record(ctx, tx, "routing.list_updated", Subject(id), actor, payload)
	})
}

func (s *Service) MakeDefault(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.writeList(ctx, id, scope, func(tx *sqlx.Tx, cur store.List) error {
		if cur.IsDefault {
			return nil
		}
		if !WritesAll(scope) {
			return access.Forbidden(access.Routing)
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_lists SET is_default = 0 WHERE is_default = 1 AND id <> ?`, id); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_lists SET is_default = 1 WHERE id = ?`, id); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "default"})
	})
}

func (s *Service) Delete(ctx context.Context, id, moveTo int64, scope access.Scope, actor string) error {
	return s.writeList(ctx, id, scope, func(tx *sqlx.Tx, l store.List) error {
		if l.IsDefault {
			return ErrDefault
		}
		targets, err := listTargets(ctx, tx, id)
		if err != nil {
			return err
		}
		var moved []string
		if len(targets) > 0 {
			if moveTo == 0 {
				return &HasTargetsError{Targets: store.Map(targets, func(t targetRow) string { return t.Name + " (" + targetWord[t.Kind] + ")" })}
			}
			to, err := getList(ctx, tx, moveTo, scope.Writable())
			if errors.Is(err, ErrNotFound) || (err == nil && to.ID == id) {
				return ErrMoveTo
			}
			if err != nil {
				return err
			}
			var routers []int64
			for _, t := range targets {
				moved = append(moved, t.Name)
				tbl, evType := "routing_shadowrocket", "routing.shadowrocket_updated"
				if t.Kind == "router" {
					tbl, evType = "routing_routers", "routing.router_updated"
					routers = append(routers, t.ID)
				}
				if err := store.SetCol(ctx, tx, tbl, "list_id", to.ID, t.ID); err != nil {
					return err
				}
				if err := s.record(ctx, tx, evType, events.IntSubject(t.Kind, t.ID), actor, map[string]any{"changes": "list", "from": l.Name, "to": to.Name}); err != nil {
					return err
				}
			}
			if len(routers) > 0 {
				if err := s.d.Marker.Mark(ctx, tx, change.Change{Routers: routers, Actor: actor, Why: l.Name + " deleted: now " + to.Name}); err != nil {
					return err
				}
			}
		}
		if err := store.DeleteByID(ctx, tx, "routing_lists", id); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.list_deleted", Subject(id), actor, map[string]any{"name": l.Name, "moved": strings.Join(moved, ", ")})
	})
}

func (s *Service) Targets(ctx context.Context, id int64) ([]Target, error) {
	rows, err := listTargets(ctx, s.d.DB.R, id)
	return store.Map(rows, func(r targetRow) Target {
		return Target{Kind: r.Kind, ID: r.ID, OwnerID: r.OwnerID, Name: r.Name, State: r.State, LastFetch: r.LastFetch.Time}
	}), err
}

func (s *Service) ListsOf(ctx context.Context, serviceID int64, scope access.Scope) ([]List, error) {
	ms, err := s.Memberships(ctx, serviceID, scope)
	return store.Map(ms, func(m Membership) List { return m.List }), err
}

func (s *Service) Memberships(ctx context.Context, serviceID int64, scope access.Scope) ([]Membership, error) {
	rows, err := membershipsOf(ctx, s.d.DB.R, serviceID, scope)
	return store.Map(rows, func(r membershipRow) Membership {
		return Membership{List: List{ID: r.ListID, OwnerID: r.OwnerID, Name: r.Name, Default: r.IsDefault}, Position: r.Position}
	}), err
}

func (s *Service) Size(ctx context.Context, id int64) (int, error) {
	return db.Count(ctx, s.d.DB.R, `SELECT count(*) FROM routing_list_services WHERE list_id = ?`, id)
}

func Change(p map[string]any) string {
	switch {
	case p["added"] != nil:
		return "added"
	case p["removed"] != nil:
		return "removed"
	case p["reordered"] == true:
		return "reordered"
	case p["changes"] == "default":
		return "default"
	}
	return "fields"
}

func (s *Service) View(ctx context.Context, id int64, exclude map[string]string) (View, error) {
	l, err := s.Get(ctx, id, access.All)
	if err != nil {
		return View{}, err
	}
	srv, err := s.servers(ctx)
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, l, srv, exclude)
}

func (s *Service) view(ctx context.Context, l List, srv []own.Server, exclude map[string]string) (View, error) {
	rows, err := listMembers(ctx, s.d.DB.R, l.ID)
	if err != nil {
		return View{}, err
	}
	v := View{List: l, Members: make([]Member, 0, len(rows))}
	ms := make([]own.Member, 0, len(rows))
	for _, r := range rows {
		it, err := s.d.Services.Get(ctx, r.ServiceID, access.All)
		if err != nil {
			return View{}, err
		}
		acc, err := s.d.Services.Accepted(ctx, r.ServiceID)
		if err != nil {
			return View{}, err
		}
		v.Members = append(v.Members, Member{Position: r.Position, Service: it, Snapshot: acc})
		ms = append(ms, own.Member{ServiceID: it.ID, Tag: it.Tag, Set: acc.Set})
	}
	v.Result = own.Compute(ms, srv, exclude)
	for i := range v.Members {
		v.Members[i].Owned = v.Result.Services[i]
	}
	return v, nil
}

func (s *Service) servers(ctx context.Context) ([]own.Server, error) {
	if s.d.Hostnames == nil {
		return nil, nil
	}
	list, err := s.d.Hostnames.Servers(ctx)
	return store.Map(list, func(sh servers.ServerHostname) own.Server { return own.Server{Name: sh.Name, Hostnames: sh.Hostnames} }), err
}

func members(ctx context.Context, q sqlx.QueryerContext, listID int64) ([]own.Member, error) {
	rows, err := listMembers(ctx, q, listID)
	if err != nil {
		return nil, err
	}
	return store.MapErr(rows, func(r memberRow) (own.Member, error) {
		svc, err := store.GetService(ctx, q, r.ServiceID, access.All)
		if err != nil {
			return own.Member{}, err
		}
		set, err := accepted(ctx, q, r.ServiceID)
		return own.Member{ServiceID: svc.ID, Tag: svc.Tag, Set: set}, err
	})
}

func accepted(ctx context.Context, q sqlx.QueryerContext, serviceID int64) (snapshot.Set, error) {
	a, err := store.AcceptedSnapshot(ctx, q, serviceID)
	return a.Set(), err
}

func (s *Service) Add(ctx context.Context, id int64, scope access.Scope, serviceIDs []int64, actor string) error {
	err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error { return s.AddTx(ctx, tx, id, scope, serviceIDs, actor) })
	s.Refused(ctx, err, actor)
	return err
}
func (s *Service) AddTx(ctx context.Context, tx *sqlx.Tx, id int64, scope access.Scope, serviceIDs []int64, actor string) error {
	return s.addTx(ctx, tx, id, scope, serviceIDs, true, actor)
}
func (s *Service) AppendTx(ctx context.Context, tx *sqlx.Tx, id int64, scope access.Scope, serviceIDs []int64, actor string) error {
	return s.addTx(ctx, tx, id, scope, serviceIDs, false, actor)
}

func (s *Service) addTx(ctx context.Context, tx *sqlx.Tx, id int64, scope access.Scope, serviceIDs []int64, byTag bool, actor string) error {
	l, err := toChange(ctx, tx, id, scope)
	if err != nil {
		return err
	}
	cur, err := listMembers(ctx, tx, id)
	if err != nil {
		return err
	}
	in := make(map[int64]bool, len(cur))
	for _, m := range cur {
		in[m.ServiceID] = true
	}
	var add []store.Service
	for _, sid := range serviceIDs {
		if in[sid] {
			continue
		}
		in[sid] = true
		svc, err := store.GetService(ctx, tx, sid, scope.Writable())
		if svc, err = store.NotFound(svc, err, services.ErrNotFound); err != nil {
			return err
		}
		add = append(add, svc)
	}
	if len(add) == 0 {
		return nil
	}
	if byTag {
		slices.SortFunc(add, func(a, b store.Service) int { return strings.Compare(a.Tag, b.Tag) })
	}
	srv, err := s.servers(ctx)
	if err != nil {
		return err
	}
	for _, svc := range add {
		set, err := accepted(ctx, tx, svc.ID)
		if err != nil {
			return err
		}
		if ge := guard(set.Suffix, set.Exact, srv); ge != nil {
			ge.List, ge.Service, ge.ListIDs = l.Name, svc.Tag, []int64{id}
			return ge
		}
	}
	at, tags := db.At(s.d.Now()), make([]string, len(add))
	for i, svc := range add {
		if err := db.Exec(ctx, tx, `INSERT INTO routing_list_services (list_id, service_id, position, added_at) VALUES (?, ?, ?, ?)`, id, svc.ID, len(cur)+i+1, at); err != nil {
			return err
		}
		tags[i] = svc.Tag
	}
	joined := strings.Join(tags, ", ")
	if err := s.d.Marker.Mark(ctx, tx, change.Change{Lists: []int64{id}, Actor: actor, Why: l.Name + ": added " + joined}); err != nil {
		return err
	}
	return s.record(ctx, tx, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "services", "added": joined})
}

func (s *Service) Remove(ctx context.Context, id int64, scope access.Scope, serviceID int64, actor string) error {
	return s.writeList(ctx, id, scope, func(tx *sqlx.Tx, l store.List) error {
		svc, err := store.GetService(ctx, tx, serviceID, access.All)
		if svc, err = store.NotFound(svc, err, ErrNotMember); err != nil {
			return err
		}
		if removed, err := db.ExecChanged(ctx, tx, `DELETE FROM routing_list_services WHERE list_id = ? AND service_id = ?`, id, serviceID); err != nil {
			return err
		} else if !removed {
			return ErrNotMember
		}
		rest, err := listMembers(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := setPositions(ctx, tx, id, store.Map(rest, func(m memberRow) int64 { return m.ServiceID })); err != nil {
			return err
		}
		if err := s.d.Marker.Mark(ctx, tx, change.Change{Lists: []int64{id}, Actor: actor, Why: l.Name + ": removed " + svc.Tag}); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "services", "removed": svc.Tag})
	})
}

func (s *Service) Move(ctx context.Context, id int64, scope access.Scope, serviceID int64, down bool, actor string) (before, after own.Result, err error) {
	return s.reorder(ctx, id, scope, actor, func(cur []int64) ([]int64, error) {
		i := slices.Index(cur, serviceID)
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

func (s *Service) SetOrder(ctx context.Context, id int64, scope access.Scope, serviceIDs, expect []int64, actor string) (own.Result, own.Result, error) {
	return s.reorder(ctx, id, scope, actor, func(cur []int64) ([]int64, error) {
		if expect != nil && !slices.Equal(cur, expect) {
			return nil, ErrStaleOrder
		}
		a, b := slices.Clone(cur), slices.Clone(serviceIDs)
		slices.Sort(a)
		slices.Sort(b)
		if !slices.Equal(a, b) {
			return nil, ErrStaleOrder
		}
		return serviceIDs, nil
	})
}

func (s *Service) reorder(ctx context.Context, id int64, scope access.Scope, actor string, next func(cur []int64) ([]int64, error)) (before, after own.Result, err error) {
	srv, err := s.servers(ctx)
	if err != nil {
		return before, after, err
	}
	err = s.writeList(ctx, id, scope, func(tx *sqlx.Tx, l store.List) error {
		ms, err := members(ctx, tx, id)
		if err != nil {
			return err
		}
		cur, byID := make([]int64, len(ms)), make(map[int64]own.Member, len(ms))
		for i, m := range ms {
			cur[i], byID[m.ServiceID] = m.ServiceID, m
		}
		order, err := next(cur)
		if err != nil {
			return err
		}
		before = own.Compute(ms, srv, nil)
		if slices.Equal(order, cur) {
			after = before
			return nil
		}
		after = own.Compute(store.Map(order, func(sid int64) own.Member { return byID[sid] }), srv, nil)
		if err := setPositions(ctx, tx, id, order); err != nil {
			return err
		}
		if err := s.d.Marker.Mark(ctx, tx, change.Change{Lists: []int64{id}, Actor: actor, Why: l.Name + " reordered"}); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "order", "reordered": true})
	})
	return before, after, err
}

// ---- Server-hostname guard & warnings ---------------------------------------

func guard(suffix, exact []string, srv []own.Server) *GuardError {
	if len(srv) == 0 {
		return nil
	}
	for _, set := range []struct {
		names []string
		exact bool
	}{{suffix, false}, {exact, true}} {
		for _, n := range set.names {
			if server, host, ok := own.Covering(n, set.exact, srv); ok {
				return &GuardError{Domain: n, Server: server, Hostname: host}
			}
		}
	}
	return nil
}

func (s *Service) CheckService(ctx context.Context, tx *sqlx.Tx, serviceID int64, set snapshot.Set) error {
	ms, err := membershipsOf(ctx, tx, serviceID, access.All)
	if err != nil || len(ms) == 0 {
		return err
	}
	srv, err := s.servers(ctx)
	if err != nil {
		return err
	}
	ge := guard(set.Suffix, set.Exact, srv)
	if ge == nil {
		return nil
	}
	svc, err := store.GetService(ctx, tx, serviceID, access.All)
	if err != nil {
		return err
	}
	ge.List, ge.Service, ge.ListIDs = ms[0].Name, svc.Tag, store.Map(ms, func(m membershipRow) int64 { return m.ListID })
	return ge
}

func (s *Service) CheckSet(ctx context.Context, tag string, set snapshot.Set, listIDs []int64) error {
	if len(listIDs) == 0 {
		return nil
	}
	srv, err := s.servers(ctx)
	if err != nil {
		return err
	}
	ge := guard(set.Suffix, set.Exact, srv)
	if ge == nil {
		return nil
	}
	l, err := s.Get(ctx, listIDs[0], access.All)
	if err != nil {
		return err
	}
	ge.List, ge.Service, ge.ListIDs = l.Name, tag, listIDs
	return ge
}

func (s *Service) AddNew(ctx context.Context, sel string, listIDs []int64, scope access.Scope, actor string) (int64, error) {
	p, err := s.d.Services.Prepare(ctx, sel)
	if err != nil {
		return 0, err
	}
	if err := s.CheckSet(ctx, p.Tag, p.Resolved.Set, listIDs); err != nil {
		s.Refused(ctx, err, actor)
		return 0, err
	}
	var id int64
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		if id, err = s.d.Services.CreateTx(ctx, tx, p, actor); err != nil {
			return err
		}
		for _, l := range listIDs {
			if err := s.AddTx(ctx, tx, l, scope, []int64{id}, actor); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.Refused(ctx, err, actor)
		return 0, err
	}
	return id, nil
}

func (s *Service) RecordRefusal(ctx context.Context, ge *GuardError, listIDs []int64, actor string) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		p := map[string]any{"domain": ge.Domain, "server": ge.Server, "hostname": ge.Hostname, "service": ge.Service}
		for _, id := range listIDs {
			if err := s.record(ctx, tx, "routing.list_refused_server_hostname", Subject(id), actor, p); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) Refused(ctx context.Context, err error, actor string) {
	if ge, ok := errors.AsType[*GuardError](err); ok {
		if rerr := s.RecordRefusal(context.WithoutCancel(ctx), ge, ge.ListIDs, actor); rerr != nil {
			s.d.Log.Error("routing: recording a guard refusal", "err", rerr)
		}
	}
}

func (s *Service) Covering(ctx context.Context, hostnames []string) ([]servers.RoutedName, error) {
	if len(hostnames) == 0 {
		return nil, nil
	}
	all, err := s.All(ctx, access.All)
	if err != nil {
		return nil, err
	}
	var out []servers.RoutedName
	found := map[string]bool{}
	hit := func(names []string, exact bool, tag, list string) {
		for _, name := range names {
			for _, h := range hostnames {
				if !found[h] && (h == name || (!exact && domain.Covers(name, h))) {
					found[h] = true
					out = append(out, servers.RoutedName{Hostname: h, Domain: name, Service: tag, List: list})
				}
			}
		}
	}
	for _, l := range all {
		ms, err := members(ctx, s.d.DB.R, l.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			hit(m.Set.Suffix, false, m.Tag, l.Name)
			hit(m.Set.Exact, true, m.Tag, l.Name)
		}
	}
	return out, nil
}

func (s *Service) Warnings(ctx context.Context, id int64) ([]Warning, error) {
	v, err := s.View(ctx, id, nil)
	if err != nil {
		return nil, err
	}
	return s.warnings(ctx, v)
}

func (s *Service) warnings(ctx context.Context, v View) ([]Warning, error) {
	refused, err := events.List(ctx, s.d.DB.R, events.Filter{
		Type: "routing.list_refused_server_hostname", Subject: Subject(v.List.ID),
		Since: s.d.Now().Add(-refusalsSince), Limit: refusalsShown,
	})
	if err != nil {
		return nil, err
	}
	out := store.Map(refused, func(e events.Event) Warning {
		return Warning{Kind: "refused", At: e.Time.Time, Text: i18n.T(ctx, "lists.warning.refused", i18n.Args(e.Payload)), Href: "/activity?subject=" + Subject(v.List.ID).String()}
	})
	for _, m := range v.Members {
		if w, err := s.refreshWarning(ctx, m); err != nil {
			return nil, err
		} else if w != nil {
			out = append(out, *w)
		}
	}
	for _, m := range v.Members {
		src := m.Service.Selector
		if src == "" {
			src = m.Service.Tag
		}
		for _, d := range m.Owned.Dropped {
			if d.Reason == own.ReasonGuarded {
				out = append(out, Warning{
					Kind: "guarded",
					Text: i18n.T(ctx, "lists.warning.guarded", i18n.Args{"source": src, "domain": d.Name, "hostname": d.Via, "server": d.By}),
					Href: "/routing/services/" + strconv.FormatInt(m.Service.ID, 10),
				})
			}
		}
	}
	return out, nil
}

func (s *Service) refreshWarning(ctx context.Context, m Member) (*Warning, error) {
	if m.Service.Source == "custom" {
		return nil, nil
	}
	href := "/routing/services/" + strconv.FormatInt(m.Service.ID, 10)
	if w, waiting, err := store.Waiting(ctx, s.d.DB.R, m.Service.ID); err != nil {
		return nil, err
	} else if waiting {
		old, loc, key := int64(m.Snapshot.Count()), i18n.From(ctx), "lists.warning.rejected"
		if w.Reason == "empty" {
			key = "lists.warning.rejected_empty"
		}
		return &Warning{
			Kind: "rejected", At: w.FetchedAt.Time, Href: href,
			Text: i18n.N(ctx, key, old, i18n.Args{"source": m.Service.Selector, "old": loc.Number(old), "new": loc.Number(int64(w.SuffixCount + w.ExactCount)), "pct": w.LostPct}),
		}, nil
	}
	if m.Service.Failures > 0 {
		return &Warning{Kind: "failing", Href: href, Text: i18n.N(ctx, "lists.warning.failing", int64(m.Service.Failures), i18n.Args{"source": m.Service.Selector, "error": m.Service.LastError})}, nil
	}
	return nil, nil
}
