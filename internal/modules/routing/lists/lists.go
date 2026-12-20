// Package lists manages routing lists, their ordered services, effective views (ADR 0013),
// the server-hostname guard, and list warnings.
package lists

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

var (
	ErrNotFound      = errors.New("lists: no such list")
	ErrDefault       = errors.New("lists: the default list can't be deleted")
	ErrStaleOrder    = errors.New("lists: the services changed meanwhile")
	ErrNotMember     = errors.New("lists: the service is not in the list")
	ErrMoveTo        = errors.New("lists: the targets must move to another list")
	ErrRulesInUse    = errors.New("lists: Mihomo configs still use this list's rule-provider")
	ErrRulesDisabled = errors.New("lists: this list's rule-provider is off")
	targetWord       = map[string]string{"router": "router", "shadowrocket": "Shadowrocket", "mihomo": "Mihomo"}
)

const (
	MaxName, MaxDescription = 60, 1000
	refusalsShown           = 5
	refusalsSince           = 7 * 24 * time.Hour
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
	HasRulesToken     bool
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
	Kind, Text, Href string
	At               time.Time
}
type membershipRow struct {
	ListID    int64 `db:"list_id"`
	OwnerID   int64 `db:"owner_id"`
	Name      string
	IsDefault bool `db:"is_default"`
	Position  int
}
type targetRow struct {
	Target
	OwnerID   int64   `db:"owner_id"`
	LastFetch db.Time `db:"last_fetch"`
}
type Deps struct {
	DB        *db.DB
	Vault     *vault.Vault
	Events    *events.Catalog
	Services  *services.Service
	Hostnames servers.ServerHostnames
	Marker    change.Marker
	BaseURL   *url.URL
	Now       func() time.Time
	Log       *slog.Logger
}
type Service struct{ d Deps }

func New(d Deps) *Service               { store.InitDeps(&d.Now, &d.Log, &d.Marker); return &Service{d: d} }
func Subject(id int64) events.Subject   { return events.IntSubject("routing_list", id) }
func WritesAll(scope access.Scope) bool { return scope.Writes(0) }

func (s *Service) rec(w *store.Tx, typ string, sub events.Subject, actor string, p map[string]any) {
	w.Record(s.d.Events, s.d.Now, typ, sub, actor, p)
}
func toList(l store.List) List {
	return List{ID: l.ID, OwnerID: l.OwnerID, Name: l.Name, Description: l.Description, Default: l.IsDefault, HasRulesToken: l.HasRulesToken, CreatedAt: l.CreatedAt.Time}
}
func rulesTokenAAD(id int64) string {
	return "routing_list:" + strconv.FormatInt(id, 10) + ":rules_token"
}
func (s *Service) base() string {
	if s.d.BaseURL == nil {
		return ""
	}
	return strings.TrimSuffix(s.d.BaseURL.String(), "/")
}
func getList(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (store.List, error) {
	l, err := store.GetList(ctx, q, id, scope)
	return store.NotFound(l, err, ErrNotFound)
}
func (s *Service) writeList(ctx context.Context, id int64, scope access.Scope, fn func(w *store.Tx, l store.List)) error {
	return store.WriteOwned(ctx, s.d.DB, scope, func(q sqlx.QueryerContext) (store.List, int64, error) {
		l, err := getList(ctx, q, id, scope)
		return l, l.OwnerID, err
	}, fn)
}
func memberIDs(ctx context.Context, q sqlx.QueryerContext, listID int64) ([]int64, error) {
	return db.Select[int64](ctx, q, `SELECT service_id FROM routing_list_services WHERE list_id = ? ORDER BY position`, listID)
}
func membershipsOf(ctx context.Context, q sqlx.QueryerContext, serviceID int64, scope access.Scope) ([]membershipRow, error) {
	return db.Select[membershipRow](ctx, q, `SELECT m.list_id, l.owner_id, l.name, l.is_default, m.position FROM routing_list_services m JOIN routing_lists l ON l.id = m.list_id WHERE m.service_id = ? AND ? IN (0, l.owner_id) ORDER BY l.name`, serviceID, scope)
}
func listTargets(ctx context.Context, q sqlx.QueryerContext, listID int64) ([]targetRow, error) {
	return db.Select[targetRow](ctx, q, `SELECT 'router' AS kind, id, owner_id, name, state, NULL AS last_fetch FROM routing_routers WHERE list_id = ?
		UNION ALL SELECT 'shadowrocket', id, owner_id, name, CASE enabled WHEN 1 THEN 'enabled' ELSE 'disabled' END, last_fetch_at FROM routing_shadowrocket WHERE list_id = ?
		UNION ALL SELECT 'mihomo', id, owner_id, name, CASE enabled WHEN 1 THEN 'enabled' ELSE 'disabled' END, last_fetch_at FROM routing_mihomo_configs WHERE list_id = ? ORDER BY 1, 4`, listID, listID, listID)
}
func setPositions(w *store.Tx, listID int64, serviceIDs []int64) {
	for i, id := range serviceIDs {
		w.Exec(`UPDATE routing_list_services SET position = ? WHERE list_id = ? AND service_id = ?`, i+1, listID, id)
	}
}

type memberRow struct {
	Svc  store.Service  `db:"s"`
	Snap store.Snapshot `db:"a"`
}

func prefixCols(alias, cols string, nonNull bool) string {
	parts := strings.Split(cols, ", ")
	for i, c := range parts {
		expr := alias + "." + c
		if nonNull && c != "skipped" && !strings.HasSuffix(c, "_at") {
			expr = "coalesce(" + expr + ", 0)"
		}
		parts[i] = expr + ` AS "` + alias + "." + c + `"`
	}
	return strings.Join(parts, ", ")
}

var memberQuery = `SELECT ` + prefixCols("s", store.ServiceCols, false) + `, ` + prefixCols("a", store.SnapshotCols, true) +
	` FROM routing_list_services m JOIN routing_services s ON s.id = m.service_id` +
	` LEFT JOIN routing_snapshots a ON a.service_id = s.id AND a.status = 'accepted'` +
	` WHERE m.list_id = ? ORDER BY m.position`

func loadMembers(ctx context.Context, q sqlx.QueryerContext, listID int64) ([]Member, []own.Member, error) {
	rows, err := db.Select[memberRow](ctx, q, memberQuery, listID)
	if err != nil {
		return nil, nil, err
	}
	ms, oms := make([]Member, len(rows)), make([]own.Member, len(rows))
	for i, r := range rows {
		if r.Snap.ID == 0 {
			return nil, nil, store.ErrNotFound
		}
		it, snap := services.ItemOf(r.Svc), services.FromRow(r.Snap)
		ms[i], oms[i] = Member{Position: i + 1, Service: it, Snapshot: snap}, own.Member{ServiceID: it.ID, Tag: it.Tag, Set: snap.Set}
	}
	return ms, oms, nil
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
func (s *Service) Targets(ctx context.Context, id int64) ([]Target, error) {
	rows, err := listTargets(ctx, s.d.DB.R, id)
	return store.Map(rows, func(r targetRow) Target {
		out := r.Target
		out.OwnerID, out.LastFetch = r.OwnerID, r.LastFetch.Time
		return out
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
		var err error
		v := store.Load(&err, func() (View, error) { return s.view(ctx, l, srv, nil) })
		t := store.Load(&err, func() ([]Target, error) { return s.Targets(ctx, l.ID) })
		w := store.Load(&err, func() ([]Warning, error) { return s.warnings(ctx, v) })
		return Row{List: l, Services: len(v.Members), Domains: v.Result.Count(), Targets: t, Warnings: len(w)}, err
	})
}

func fields(ctx context.Context, q sqlx.QueryerContext, id int64, name, desc string) error {
	fe := store.FieldErrors{}
	err := store.CheckName(ctx, q, "routing_lists", "name", name, id, MaxName, fe, "name", "lists.err.name", "lists.err.name_taken")
	if utf8.RuneCountInString(desc) > MaxDescription {
		fe["description"] = "lists.err.description"
	}
	return store.FieldErr(fe, err)
}

func (s *Service) Create(ctx context.Context, owner int64, name, desc, actor string) (id int64, err error) {
	name, desc = strings.TrimSpace(name), strings.TrimSpace(desc)
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		if w.Fail(fields(ctx, w.Tx, 0, name, desc)) {
			return
		}
		id = w.Insert(`INSERT INTO routing_lists (owner_id, name, description, is_default, created_at) VALUES (?, ?, ?, 0, ?)`, owner, name, desc, db.At(s.d.Now()))
		s.rec(w, "routing.list_created", Subject(id), actor, map[string]any{"name": name})
	})
	return id, err
}

func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, name, desc, actor string) (changed bool, err error) {
	name, desc = strings.TrimSpace(name), strings.TrimSpace(desc)
	err = s.writeList(ctx, id, scope, func(w *store.Tx, cur store.List) {
		if w.Fail(fields(ctx, w.Tx, id, name, desc)) {
			return
		}
		changes, payload := []string(nil), map[string]any{}
		if name != cur.Name {
			changes, payload["from"], payload["to"] = append(changes, "name"), cur.Name, name
		}
		if desc != cur.Description {
			changes = append(changes, "description")
		}
		if len(changes) == 0 {
			return
		}
		changed = true
		w.Exec(`UPDATE routing_lists SET name = ?, description = ? WHERE id = ?`, name, desc, id)
		payload["changes"] = strings.Join(changes, ", ")
		s.rec(w, "routing.list_updated", Subject(id), actor, payload)
	})
	return changed, err
}

func (s *Service) MakeDefault(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.writeList(ctx, id, scope, func(w *store.Tx, cur store.List) {
		if cur.IsDefault || w.Fail(store.CanWrite(scope, 0)) {
			return
		}
		w.Exec(`UPDATE routing_lists SET is_default = 0 WHERE is_default = 1 AND id <> ?`, id)
		w.Exec(`UPDATE routing_lists SET is_default = 1 WHERE id = ?`, id)
		s.rec(w, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "default"})
	})
}

func (s *Service) Delete(ctx context.Context, id, moveTo int64, scope access.Scope, actor string) error {
	return s.writeList(ctx, id, scope, func(w *store.Tx, l store.List) {
		if l.IsDefault && w.Fail(ErrDefault) {
			return
		}
		targets := store.Load(&w.Err, func() ([]targetRow, error) { return listTargets(ctx, w.Tx, id) })
		if w.Err != nil {
			return
		}
		var moved []string
		if len(targets) > 0 {
			if moveTo == 0 {
				w.Fail(&HasTargetsError{Targets: store.Map(targets, func(t targetRow) string { return t.Name + " (" + targetWord[t.Kind] + ")" })})
				return
			}
			to, err := getList(ctx, w.Tx, moveTo, scope.Writable())
			if errors.Is(err, ErrNotFound) || (err == nil && to.ID == id) {
				w.Fail(ErrMoveTo)
				return
			}
			if w.Fail(err) {
				return
			}
			var routers []int64
			var movedMihomo bool
			for _, t := range targets {
				moved = append(moved, t.Name)
				switch t.Kind {
				case "router":
					routers = append(routers, t.ID)
					w.SetCol("routing_routers", "list_id", to.ID, t.ID)
					s.rec(w, "routing.router_updated", events.IntSubject("router", t.ID), actor, map[string]any{"changes": "list", "from": l.Name, "to": to.Name})
				case "mihomo":
					movedMihomo = true
					w.SetCol("routing_mihomo_configs", "list_id", to.ID, t.ID)
					s.rec(w, "routing.mihomo_config_updated", events.IntSubject("mihomo_config", t.ID), actor, map[string]any{"changes": "list", "from": l.Name, "to": to.Name})
				default:
					w.SetCol("routing_shadowrocket", "list_id", to.ID, t.ID)
					s.rec(w, "routing.shadowrocket_updated", events.IntSubject("shadowrocket", t.ID), actor, map[string]any{"changes": "list", "from": l.Name, "to": to.Name})
				}
			}
			if movedMihomo {
				w.Do(func() error { _, _, err := s.EnsureRulesTokenTx(ctx, w.Tx, to.ID, actor); return err })
			}
			if len(routers) > 0 {
				w.Mark(s.d.Marker, change.Change{Routers: routers, Actor: actor, Why: l.Name + " deleted: now " + to.Name})
			}
		}
		w.DeleteByID("routing_lists", id)
		s.rec(w, "routing.list_deleted", Subject(id), actor, map[string]any{"name": l.Name, "moved": strings.Join(moved, ", ")})
	})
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
	case p["changes"] == "rules_token":
		return "rules_token"
	}
	return "fields"
}

func (s *Service) RulesToken(ctx context.Context, id int64, scope access.Scope) (string, bool, error) {
	if _, err := getList(ctx, s.d.DB.R, id, scope); err != nil {
		return "", false, err
	}
	blob, err := db.Get[[]byte](ctx, s.d.DB.R, `SELECT rules_token FROM routing_lists WHERE id = ?`, id)
	if err != nil || len(blob) == 0 {
		return "", false, err
	}
	tok, err := s.d.Vault.OpenString(blob, rulesTokenAAD(id))
	return tok, err == nil, err
}

func (s *Service) RulesURLs(ctx context.Context, id int64, scope access.Scope) (txtURL, yamlURL string, ok bool, err error) {
	tok, ok, err := s.RulesToken(ctx, id, scope)
	if err != nil || !ok {
		return "", "", ok, err
	}
	b := s.base() + "/r/" + tok
	return b + "/rules.txt", b + "/rules.yaml", true, nil
}

func (s *Service) MaskedRulesURLs() (txtURL, yamlURL string) {
	b := s.base() + "/r/" + strings.Repeat("•", 16)
	return b + "/rules.txt", b + "/rules.yaml"
}

func (s *Service) EnsureRulesTokenTx(ctx context.Context, tx *sqlx.Tx, id int64, actor string) (string, bool, error) {
	blob, err := db.Get[[]byte](ctx, tx, `SELECT rules_token FROM routing_lists WHERE id = ?`, id)
	if err != nil {
		return "", false, store.Pick(errors.Is(err, store.ErrNotFound), ErrNotFound, err)
	}
	if len(blob) > 0 {
		tok, err := s.d.Vault.OpenString(blob, rulesTokenAAD(id))
		return tok, false, err
	}
	tok := vault.NewToken()
	w := &store.Tx{Ctx: ctx, Tx: tx}
	w.Exec(`UPDATE routing_lists SET rules_token = ?, rules_token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(tok, rulesTokenAAD(id)), s.d.Vault.Lookup(tok), id)
	s.rec(w, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "rules_token", "action": "enabled"})
	return tok, true, w.Err
}

func (s *Service) EnableRulesToken(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.writeList(ctx, id, scope, func(w *store.Tx, _ store.List) {
		w.Do(func() error { _, _, err := s.EnsureRulesTokenTx(ctx, w.Tx, id, actor); return err })
	})
}

func (s *Service) RegenerateRulesToken(ctx context.Context, id int64, scope access.Scope, actor string) error {
	tok := vault.NewToken()
	return s.writeList(ctx, id, scope, func(w *store.Tx, cur store.List) {
		if !cur.HasRulesToken {
			w.Fail(ErrRulesDisabled)
			return
		}
		w.Exec(`UPDATE routing_lists SET rules_token = ?, rules_token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(tok, rulesTokenAAD(id)), s.d.Vault.Lookup(tok), id)
		s.rec(w, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "rules_token", "action": "regenerated"})
	})
}

func (s *Service) DisableRulesToken(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.writeList(ctx, id, scope, func(w *store.Tx, cur store.List) {
		if !cur.HasRulesToken {
			return
		}
		used, err := db.Exists(ctx, w.Tx, `SELECT count(*) FROM routing_mihomo_configs WHERE list_id = ?`, id)
		if w.Fail(err) || (used && w.Fail(ErrRulesInUse)) {
			return
		}
		w.Exec(`UPDATE routing_lists SET rules_token = NULL, rules_token_lookup = NULL WHERE id = ?`, id)
		s.rec(w, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "rules_token", "action": "disabled"})
	})
}

func (s *Service) ByRulesToken(ctx context.Context, token string) (List, error) {
	l, err := db.Get[store.List](ctx, s.d.DB.R, `SELECT id, owner_id, name, description, is_default, created_at, 1 AS has_rules_token FROM routing_lists WHERE rules_token_lookup = ?`, s.d.Vault.Lookup(token))
	l, err = store.NotFound(l, err, ErrNotFound)
	return toList(l), err
}

func (s *Service) View(ctx context.Context, id int64, exclude map[string]string) (View, error) {
	var err error
	l := store.Load(&err, func() (List, error) { return s.Get(ctx, id, access.All) })
	srv := store.Load(&err, func() ([]own.Server, error) { return s.servers(ctx) })
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, l, srv, exclude)
}

func (s *Service) view(ctx context.Context, l List, srv []own.Server, exclude map[string]string) (View, error) {
	ms, oms, err := loadMembers(ctx, s.d.DB.R, l.ID)
	if err != nil {
		return View{}, err
	}
	v := View{List: l, Members: ms, Result: own.Compute(oms, srv, exclude)}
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
	l, err := getList(ctx, tx, id, scope)
	if err == nil {
		err = store.CanWrite(scope, l.OwnerID)
	}
	cur := store.Load(&err, func() ([]int64, error) { return memberIDs(ctx, tx, id) })
	if err != nil {
		return err
	}
	in := make(map[int64]bool, len(cur))
	for _, sid := range cur {
		in[sid] = true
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
		a, err := store.AcceptedSnapshot(ctx, tx, svc.ID)
		if err != nil {
			return err
		}
		if ge := guard(a.Set(), srv); ge != nil {
			ge.List, ge.Service, ge.ListIDs = l.Name, svc.Tag, []int64{id}
			return ge
		}
	}
	w, at, tags := &store.Tx{Ctx: ctx, Tx: tx}, db.At(s.d.Now()), make([]string, len(add))
	for i, svc := range add {
		w.Exec(`INSERT INTO routing_list_services (list_id, service_id, position, added_at) VALUES (?, ?, ?, ?)`, id, svc.ID, len(cur)+i+1, at)
		tags[i] = svc.Tag
	}
	joined := strings.Join(tags, ", ")
	w.Mark(s.d.Marker, change.Change{Lists: []int64{id}, Actor: actor, Why: l.Name + ": added " + joined})
	s.rec(w, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "services", "added": joined})
	return w.Err
}

func (s *Service) Remove(ctx context.Context, id int64, scope access.Scope, serviceID int64, actor string) error {
	return s.writeList(ctx, id, scope, func(w *store.Tx, l store.List) {
		svc, err := store.GetService(ctx, w.Tx, serviceID, access.All)
		if svc, err = store.NotFound(svc, err, ErrNotMember); w.Fail(err) {
			return
		}
		if removed, err := db.ExecChanged(ctx, w.Tx, `DELETE FROM routing_list_services WHERE list_id = ? AND service_id = ?`, id, serviceID); w.Fail(err) || (!removed && w.Fail(ErrNotMember)) {
			return
		}
		if rest, err := memberIDs(ctx, w.Tx, id); !w.Fail(err) {
			setPositions(w, id, rest)
			w.Mark(s.d.Marker, change.Change{Lists: []int64{id}, Actor: actor, Why: l.Name + ": removed " + svc.Tag})
			s.rec(w, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "services", "removed": svc.Tag})
		}
	})
}

func (s *Service) Move(ctx context.Context, id int64, scope access.Scope, serviceID int64, down bool, actor string) (own.Result, own.Result, error) {
	return s.reorder(ctx, id, scope, actor, func(cur []int64) ([]int64, error) {
		i := slices.Index(cur, serviceID)
		if i < 0 {
			return nil, ErrStaleOrder
		}
		j, next := i+store.Pick(down, 1, -1), slices.Clone(cur)
		if j >= 0 && j < len(next) {
			next[i], next[j] = next[j], next[i]
		}
		return next, nil
	})
}

func (s *Service) SetOrder(ctx context.Context, id int64, scope access.Scope, serviceIDs, expect []int64, actor string) (own.Result, own.Result, error) {
	return s.reorder(ctx, id, scope, actor, func(cur []int64) ([]int64, error) {
		a, b := slices.Clone(cur), slices.Clone(serviceIDs)
		slices.Sort(a)
		slices.Sort(b)
		if (expect != nil && !slices.Equal(cur, expect)) || !slices.Equal(a, b) {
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
	err = s.writeList(ctx, id, scope, func(w *store.Tx, l store.List) {
		_, ms, err := loadMembers(ctx, w.Tx, id)
		if w.Fail(err) {
			return
		}
		cur, byID := make([]int64, len(ms)), make(map[int64]own.Member, len(ms))
		for i, m := range ms {
			cur[i], byID[m.ServiceID] = m.ServiceID, m
		}
		order, err := next(cur)
		if w.Fail(err) {
			return
		}
		before = own.Compute(ms, srv, nil)
		if slices.Equal(order, cur) {
			after = before
			return
		}
		after = own.Compute(store.Map(order, func(sid int64) own.Member { return byID[sid] }), srv, nil)
		setPositions(w, id, order)
		w.Mark(s.d.Marker, change.Change{Lists: []int64{id}, Actor: actor, Why: l.Name + " reordered"})
		s.rec(w, "routing.list_updated", Subject(id), actor, map[string]any{"changes": "order", "reordered": true})
	})
	return before, after, err
}

// ---- Server-hostname guard & warnings ---------------------------------------

func guard(set snapshot.Set, srv []own.Server) *GuardError {
	if len(srv) == 0 {
		return nil
	}
	for _, g := range []struct {
		names []string
		exact bool
	}{{set.Suffix, false}, {set.Exact, true}} {
		for _, n := range g.names {
			if server, host, ok := own.Covering(n, g.exact, srv); ok {
				return &GuardError{Domain: n, Server: server, Hostname: host}
			}
		}
	}
	return nil
}

func (s *Service) guardSet(ctx context.Context, set snapshot.Set) (*GuardError, error) {
	srv, err := s.servers(ctx)
	if err != nil {
		return nil, err
	}
	return guard(set, srv), nil
}

func (s *Service) CheckService(ctx context.Context, tx *sqlx.Tx, serviceID int64, set snapshot.Set) error {
	ms, err := membershipsOf(ctx, tx, serviceID, access.All)
	if err != nil || len(ms) == 0 {
		return err
	}
	ge, err := s.guardSet(ctx, set)
	if err != nil || ge == nil {
		return err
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
	ge, err := s.guardSet(ctx, set)
	if err != nil || ge == nil {
		return err
	}
	l, err := s.Get(ctx, listIDs[0], access.All)
	if err != nil {
		return err
	}
	ge.List, ge.Service, ge.ListIDs = l.Name, tag, listIDs
	return ge
}

func (s *Service) addCreated(ctx context.Context, tag string, set snapshot.Set, listIDs []int64, scope access.Scope, actor string, create func(*sqlx.Tx) (int64, error)) (id int64, err error) {
	if err = s.CheckSet(ctx, tag, set, listIDs); err == nil {
		err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
			id, w.Err = create(w.Tx)
			for _, l := range listIDs {
				w.Do(func() error { return s.AddTx(ctx, w.Tx, l, scope, []int64{id}, actor) })
			}
		})
	}
	if err != nil {
		s.Refused(ctx, err, actor)
		return 0, err
	}
	return id, nil
}

func (s *Service) AddNew(ctx context.Context, sel string, listIDs []int64, scope access.Scope, actor string) (int64, error) {
	p, err := s.d.Services.Prepare(ctx, sel)
	if err != nil {
		return 0, err
	}
	return s.addCreated(ctx, p.Tag, p.Resolved.Set, listIDs, scope, actor, func(tx *sqlx.Tx) (int64, error) { return s.d.Services.CreateTx(ctx, tx, p, actor) })
}

func (s *Service) AddCustom(ctx context.Context, scope access.Scope, c services.Custom, set snapshot.Set, listIDs []int64, actor string) (int64, error) {
	return s.addCreated(ctx, cmp.Or(strings.ToLower(strings.TrimSpace(c.Tag)), selector.Slug(c.Name)), set, listIDs, scope, actor, func(tx *sqlx.Tx) (int64, error) {
		return s.d.Services.CreateCustomTx(ctx, tx, c, set, actor)
	})
}

func (s *Service) RecordRefusal(ctx context.Context, ge *GuardError, listIDs []int64, actor string) error {
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		p := map[string]any{"domain": ge.Domain, "server": ge.Server, "hostname": ge.Hostname, "service": ge.Service}
		for _, id := range listIDs {
			s.rec(w, "routing.list_refused_server_hostname", Subject(id), actor, p)
		}
	})
}

func (s *Service) Refused(ctx context.Context, err error, actor string) {
	if ge, ok := errors.AsType[*GuardError](err); ok {
		if rerr := s.RecordRefusal(context.WithoutCancel(ctx), ge, ge.ListIDs, actor); rerr != nil {
			s.d.Log.Error("routing: recording a guard refusal", "err", rerr)
		}
	}
}

func (s *Service) Covering(ctx context.Context, hostnames []string) (out []servers.RoutedName, err error) {
	if len(hostnames) == 0 {
		return nil, nil
	}
	rows, err := db.Select[struct{ List, Tag, Suffix, Exact string }](ctx, s.d.DB.R, `SELECT l.name AS list, s.tag, a.suffix, a.exact
		FROM routing_lists l JOIN routing_list_services m ON m.list_id = l.id
		JOIN routing_services s ON s.id = m.service_id JOIN routing_snapshots a ON a.service_id = s.id AND a.status = 'accepted'
		ORDER BY l.is_default DESC, l.name, m.position`)
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	hit := func(names []string, exact bool, tag, list string) {
		for _, name := range names {
			for _, h := range hostnames {
				if !found[h] && (h == name || (!exact && domain.Covers(name, h))) {
					found[h], out = true, append(out, servers.RoutedName{Hostname: h, Domain: name, Service: tag, List: list})
				}
			}
		}
	}
	for _, r := range rows {
		hit(snapshot.Decode(r.Suffix), false, r.Tag, r.List)
		hit(snapshot.Decode(r.Exact), true, r.Tag, r.List)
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
	var guarded []Warning
	for _, m := range v.Members {
		href := "/routing/services/" + strconv.FormatInt(m.Service.ID, 10)
		if m.Service.Source != "custom" {
			if w, waiting, err := store.Waiting(ctx, s.d.DB.R, m.Service.ID); err != nil {
				return nil, err
			} else if waiting {
				old, loc := int64(m.Snapshot.Count()), i18n.From(ctx)
				out = append(out, Warning{
					Kind: "rejected", At: w.FetchedAt.Time, Href: href,
					Text: i18n.N(ctx, store.Pick(w.Reason == "empty", "lists.warning.rejected_empty", "lists.warning.rejected"), old,
						i18n.Args{"source": m.Service.Selector, "old": loc.Number(old), "new": loc.Number(int64(w.SuffixCount + w.ExactCount)), "pct": w.LostPct}),
				})
			} else if m.Service.Failures > 0 {
				out = append(out, Warning{Kind: "failing", Href: href, Text: i18n.N(ctx, "lists.warning.failing", int64(m.Service.Failures), i18n.Args{"source": m.Service.Selector, "error": m.Service.LastError})})
			}
		}
		src := cmp.Or(m.Service.Selector, m.Service.Tag)
		for _, d := range m.Owned.Dropped {
			if d.Reason == own.ReasonGuarded {
				guarded = append(guarded, Warning{Kind: "guarded", Href: href, Text: i18n.T(ctx, "lists.warning.guarded", i18n.Args{"source": src, "domain": d.Name, "hostname": d.Via, "server": d.By})})
			}
		}
	}
	return append(out, guarded...), nil
}
