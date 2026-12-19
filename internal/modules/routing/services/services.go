// Package services manages upstream and custom services, their snapshots, and history.
package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	Interactive       = 45 * time.Second
	MaxRows           = 5000
	MaxNote           = 200
	MaxName           = 60
	MaxDescription    = 1000
	snapshotRetention = 90 * 24 * time.Hour
	historyCols       = `id, service_id, status, selector, portal, kind, '' AS suffix, '' AS exact, '[]' AS skipped, suffix_count, exact_count, hash, added, removed, reason, lost_pct, forced_by, in_round, dismissed_at, fetched_at, accepted_at`
)

var (
	ErrNotFound     = errors.New("services: no such service")
	ErrCustom       = errors.New("services: a custom service has no source")
	ErrNotCustom    = errors.New("services: not a custom service")
	ErrEmptyResolve = errors.New("services: resolves to no usable names")
	origins         = []string{"", "discovery", "import", "router"}
)

type TagTakenError struct {
	Tag      string
	Existing Item
}

func (e *TagTakenError) Error() string {
	return fmt.Sprintf("services: tag %s is taken by %s", e.Tag, e.Existing.Selector)
}

type SwitchTagError struct{ Want, Got string }

func (e *SwitchTagError) Error() string {
	return fmt.Sprintf("services: a switch keeps the tag: the selector has tag %s, not %s", e.Got, e.Want)
}

type InListsError struct{ Lists []string }

func (e *InListsError) Error() string { return "services: in " + strings.Join(e.Lists, ", ") }

type EmptyResolveError struct {
	Selector string
	Skipped  int
}

func (e *EmptyResolveError) Error() string {
	return fmt.Sprintf("%s has no names RouterOS can use (%d skipped)", e.Selector, e.Skipped)
}
func (e *EmptyResolveError) Is(target error) bool { return target == ErrEmptyResolve }

type Item struct {
	ID, OwnerID                 int64
	Tag                         string
	Source                      selector.Source
	Selector, Name, Description string
	Origin, LastError           string
	LastChecked, CreatedAt      time.Time
	Failures                    int
}

func (it Item) MayChange(scope access.Scope) bool { return scope.Writes(it.OwnerID) }

type Snapshot struct {
	ID, ServiceID           int64
	Status, Selector        string
	Portal, Kind            string
	Set                     snapshot.Set
	SuffixCount, ExactCount int
	Added, Removed          int
	Reason, ForcedBy        string
	LostPct                 int
	InRound                 bool
	Dismissed               time.Time
	FetchedAt, AcceptedAt   time.Time
}

func (s Snapshot) Count() int { return s.SuffixCount + s.ExactCount }

type Row struct {
	Item
	Count, Suffix, Exact int
	State                string
	Lists                []string
	SavedAt              time.Time
}
type Filter struct {
	Source, State string
	List          int64
	NoList        bool
	Page          int
}
type Prepared struct {
	Selector selector.Selector
	Tag      string
	Resolved sources.Resolved
}

func (p Prepared) Stored() string { return p.Selector.String() }

type Custom struct {
	Name, Tag, Description, Origin string
	Owner                          int64
}
type DomainRow struct {
	Domain string `db:"domain"`
	Exact  bool   `db:"exact"`
	Note   string `db:"note"`
}
type Edit struct {
	Name, Tag, Description string
	Rows                   []DomainRow
}
type Report struct {
	Added    []domain.Name
	Merged   []string
	Refused  []Refuse
	Punycode []domain.Name
}
type Refuse struct{ Line, Reason string }
type Saved struct {
	Changed bool
	Report  Report
}

type Deps struct {
	DB       *db.DB
	Events   *events.Catalog
	Resolver *sources.Resolver
	Marker   change.Marker
	Now      func() time.Time
	Log      *slog.Logger
	Check    func(ctx context.Context, tx *sqlx.Tx, serviceID int64, s snapshot.Set) error
	Refused  func(ctx context.Context, err error, actor string)
}

type Service struct{ d Deps }

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Marker == nil {
		d.Marker = change.None{}
	}
	return &Service{d: d}
}

func Subject(id int64) events.Subject { return events.IntSubject("service", id) }

func item(s store.Service) Item {
	return Item{
		ID: s.ID, OwnerID: s.OwnerID, Tag: s.Tag, Source: selector.Source(s.Source), Selector: s.Selector,
		Name: s.Name, Description: s.Description, Origin: s.Origin, LastChecked: s.LastCheckedAt.Time,
		LastError: s.LastError, Failures: s.Failures, CreatedAt: s.CreatedAt.Time,
	}
}

func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, id int64, actor string, p map[string]any) error {
	return store.Record(ctx, tx, s.d.Events, s.d.Now, typ, Subject(id), actor, p)
}

func toChange(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (store.Service, error) {
	r, err := store.GetService(ctx, q, id, scope.Writable())
	if r, err = store.NotFound(r, err, ErrNotFound); err != nil {
		return r, err
	}
	if !scope.Writes(r.OwnerID) {
		return r, access.Forbidden(access.Routing)
	}
	return r, nil
}

func listsOf(ctx context.Context, q sqlx.QueryerContext, serviceID int64, scope access.Scope) ([]string, error) {
	return db.Select[string](ctx, q, `SELECT l.name FROM routing_list_services m JOIN routing_lists l ON l.id = m.list_id WHERE m.service_id = ? AND ? IN (0, l.owner_id) ORDER BY l.name`, serviceID, scope)
}

func insertService(ctx context.Context, x sqlx.ExtContext, s store.Service) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO routing_services (owner_id, tag, source, selector, name, description, origin, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		s.OwnerID, s.Tag, s.Source, s.Selector, s.Name, s.Description, s.Origin, s.CreatedAt)
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Item, error) {
	r, err := store.GetService(ctx, s.d.DB.R, id, scope.Writable())
	r, err = store.NotFound(r, err, ErrNotFound)
	return item(r), err
}

func (s *Service) ByTag(ctx context.Context, tag string, scope access.Scope) (Item, error) {
	r, err := store.ServiceByTag(ctx, s.d.DB.R, tag, scope.Writable())
	r, err = store.NotFound(r, err, ErrNotFound)
	return item(r), err
}

func (s *Service) BySelector(ctx context.Context, sel string) (Item, error) {
	r, err := db.Get[store.Service](ctx, s.d.DB.R, `SELECT `+store.ServiceCols+` FROM routing_services WHERE selector = ? AND source <> 'custom' ORDER BY id LIMIT 1`, sel)
	r, err = store.NotFound(r, err, ErrNotFound)
	return item(r), err
}

func (s *Service) List(ctx context.Context, scope access.Scope, f Filter) ([]Row, error) {
	rows, err := db.Select[struct {
		store.Service
		SuffixCount int     `db:"suffix_count"`
		ExactCount  int     `db:"exact_count"`
		AcceptedAt  db.Time `db:"accepted_at"`
	}](ctx, s.d.DB.R, `SELECT s.id, s.owner_id, s.tag, s.source, s.selector, s.name, s.description, s.origin, s.last_checked_at, s.last_error,
		s.failures, s.failing_notified, s.created_at, coalesce(a.suffix_count, 0) AS suffix_count, coalesce(a.exact_count, 0) AS exact_count, a.accepted_at
		FROM routing_services s LEFT JOIN routing_snapshots a ON a.service_id = s.id AND a.status = 'accepted'
		WHERE (? = '' OR s.source = ?) AND (s.owner_id = 0 OR ? IN (0, s.owner_id)) ORDER BY s.tag`, f.Source, f.Source, scope.Writable())
	if err != nil {
		return nil, err
	}
	var in map[int64]bool
	if f.List != 0 {
		if in, err = store.ServicesInList(ctx, s.d.DB.R, f.List); err != nil {
			return nil, err
		}
	}
	states, err := store.States(ctx, s.d.DB.R)
	if err != nil {
		return nil, err
	}
	out := make([]Row, 0, len(rows))
	for _, r := range rows {
		if (in != nil && !in[r.ID]) || (f.State != "" && states[r.ID] != f.State) {
			continue
		}
		ls, err := listsOf(ctx, s.d.DB.R, r.ID, scope)
		if err != nil {
			return nil, err
		}
		if f.NoList && len(ls) > 0 {
			continue
		}
		out = append(out, Row{
			Item: item(r.Service), Count: r.SuffixCount + r.ExactCount, Suffix: r.SuffixCount, Exact: r.ExactCount,
			State: states[r.ID], Lists: ls, SavedAt: r.AcceptedAt.Time,
		})
	}
	return out, nil
}

func (s *Service) Counts(ctx context.Context, scope access.Scope) (all, custom int, err error) {
	c, err := db.Get[struct {
		All    int `db:"a"`
		Custom int `db:"c"`
	}](ctx, s.d.DB.R, `SELECT count(*) AS a, coalesce(sum(source = 'custom'), 0) AS c FROM routing_services WHERE `+store.SharedOr, scope.Writable())
	return c.All, c.Custom, err
}

func (s *Service) ListsOf(ctx context.Context, id int64, scope access.Scope) ([]string, error) {
	return listsOf(ctx, s.d.DB.R, id, scope)
}

func FromRow(r store.Snapshot) Snapshot {
	return Snapshot{
		ID: r.ID, ServiceID: r.ServiceID, Status: r.Status, Selector: r.Selector, Portal: r.Portal, Kind: r.Kind,
		Set: r.Set(), SuffixCount: r.SuffixCount, ExactCount: r.ExactCount, Added: r.Added, Removed: r.Removed, Reason: r.Reason,
		LostPct: r.LostPct, ForcedBy: r.ForcedBy, InRound: r.InRound, Dismissed: r.DismissedAt.Time,
		FetchedAt: r.FetchedAt.Time, AcceptedAt: r.AcceptedAt.Time,
	}
}

func (s *Service) Accepted(ctx context.Context, id int64) (Snapshot, error) {
	r, err := store.AcceptedSnapshot(ctx, s.d.DB.R, id)
	r, err = store.NotFound(r, err, ErrNotFound)
	return FromRow(r), err
}

func (s *Service) Snapshots(ctx context.Context, id int64) ([]Snapshot, error) {
	rows, err := db.Select[store.Snapshot](ctx, s.d.DB.R, `SELECT `+historyCols+` FROM routing_snapshots WHERE service_id = ? ORDER BY id DESC`, id)
	return store.Map(rows, FromRow), err
}

func (s *Service) Snapshot(ctx context.Context, id, snap int64) (Snapshot, Snapshot, error) {
	r, err := db.Get[store.Snapshot](ctx, s.d.DB.R, `SELECT `+store.SnapshotCols+` FROM routing_snapshots WHERE service_id = ? AND id = ?`, id, snap)
	if r, err = store.NotFound(r, err, ErrNotFound); err != nil {
		return Snapshot{}, Snapshot{}, err
	}
	p, ok, err := db.GetOpt[store.Snapshot](ctx, s.d.DB.R, `SELECT `+store.SnapshotCols+` FROM routing_snapshots WHERE service_id = ? AND id < ? AND accepted_at IS NOT NULL ORDER BY id DESC LIMIT 1`, id, snap)
	if err != nil || !ok {
		return FromRow(r), Snapshot{}, err
	}
	return FromRow(r), FromRow(p), nil
}

func (s *Service) CustomRows(ctx context.Context, id int64) ([]DomainRow, error) {
	return db.Select[DomainRow](ctx, s.d.DB.R, `SELECT domain, exact, note FROM routing_custom_domains WHERE service_id = ? ORDER BY domain`, id)
}

func (s *Service) Remove(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		cur, err := toChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		if ls, err := listsOf(ctx, tx, id, access.All); err != nil {
			return err
		} else if len(ls) > 0 {
			return &InListsError{Lists: ls}
		}
		if err := store.DeleteByID(ctx, tx, "routing_services", id); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.service_removed", id, actor, map[string]any{"selector": cur.Selector, "tag": cur.Tag})
	})
}

func (s *Service) Prune(ctx context.Context) (int64, error) {
	return db.PruneBatches(ctx, s.d.DB, store.PruneBatch, `DELETE FROM routing_snapshots WHERE id IN (
		SELECT r.id FROM routing_snapshots r WHERE r.fetched_at < ? AND (r.status = 'superseded' OR r.status = 'rejected' AND (
			r.dismissed_at IS NOT NULL OR r.id < coalesce((SELECT a.id FROM routing_snapshots a WHERE a.service_id = r.service_id AND a.status = 'accepted'), 0)
			OR r.id <> (SELECT max(n.id) FROM routing_snapshots n WHERE n.service_id = r.service_id AND n.status = 'rejected'))) LIMIT ?)`, db.At(s.d.Now().Add(-snapshotRetention)))
}

func (s *Service) newSnapshot(serviceID int64, sel, portal, kind string, set snapshot.Set, old *snapshot.Set) store.Snapshot {
	now := db.At(s.d.Now())
	r := store.Snapshot{
		ServiceID: serviceID, Status: "accepted", Selector: sel, Portal: portal, Kind: kind,
		Suffix: snapshot.Encode(set.Suffix), Exact: snapshot.Encode(set.Exact), Skipped: db.JSON[[]snapshot.Skipped]{V: set.Skipped},
		SuffixCount: len(set.Suffix), ExactCount: len(set.Exact), Hash: set.Hash(), FetchedAt: now, AcceptedAt: now,
	}
	if old != nil {
		d := snapshot.Compare(*old, set)
		r.Added, r.Removed = d.Added(), d.Removed()
	}
	return r
}

func acceptedSet(ctx context.Context, q sqlx.QueryerContext, id int64) (snapshot.Set, string, error) {
	a, err := store.AcceptedSnapshot(ctx, q, id)
	return a.Set(), a.Hash, err
}

// ---- Upstream add & switch --------------------------------------------------

func (s *Service) parseAndResolve(ctx context.Context, raw string, checkTag bool) (Prepared, error) {
	sel, err := selector.Parse(raw)
	if err != nil {
		return Prepared{}, err
	}
	tag, err := sel.Tag()
	if err != nil {
		return Prepared{}, err
	}
	if checkTag {
		if err := s.tagFree(ctx, s.d.DB.R, tag); err != nil {
			return Prepared{}, err
		}
	}
	res, stored, err := s.resolve(ctx, sel)
	p := Prepared{Selector: sel, Tag: tag, Resolved: res}
	if err != nil {
		if checkTag {
			return Prepared{}, err
		}
		return p, err
	}
	p.Selector, err = selector.Parse(stored)
	return p, err
}

func (s *Service) Prepare(ctx context.Context, raw string) (Prepared, error) {
	return s.parseAndResolve(ctx, raw, true)
}
func (s *Service) Preview(ctx context.Context, raw string) (Prepared, error) {
	return s.parseAndResolve(ctx, raw, false)
}

func (s *Service) CreateTx(ctx context.Context, tx *sqlx.Tx, p Prepared, actor string) (int64, error) {
	if err := s.tagFree(ctx, tx, p.Tag); err != nil {
		return 0, err
	}
	stored := p.Stored()
	id, err := insertService(ctx, tx, store.Service{Tag: p.Tag, Source: string(p.Selector.Source), Selector: stored, CreatedAt: db.At(s.d.Now())})
	if err != nil {
		return 0, err
	}
	if _, err := store.InsertSnapshot(ctx, tx, s.newSnapshot(id, stored, p.Resolved.Portal, p.Resolved.Kind, p.Resolved.Set, nil)); err != nil {
		return 0, err
	}
	return id, s.record(ctx, tx, "routing.service_added", id, actor, map[string]any{"selector": stored, "tag": p.Tag, "source": string(p.Selector.Source), "origin": ""})
}

func (s *Service) Add(ctx context.Context, raw, actor string) (int64, error) {
	p, err := s.Prepare(ctx, raw)
	if err != nil {
		return 0, err
	}
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		id, err = s.CreateTx(ctx, tx, p, actor)
		return err
	})
}

func (s *Service) tagFree(ctx context.Context, q sqlx.QueryerContext, tag string) error {
	ex, err := store.ServiceByTag(ctx, q, tag, access.All)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return &TagTakenError{Tag: tag, Existing: item(ex)}
}

func (s *Service) resolve(ctx context.Context, sel selector.Selector) (sources.Resolved, string, error) {
	ctx, cancel := context.WithTimeout(ctx, Interactive)
	defer cancel()
	res, err := s.d.Resolver.Resolve(ctx, sel)
	if err != nil {
		return res, "", err
	}
	stored := sel.Pin(res.Portal).String()
	if res.Set.Count() == 0 {
		return res, "", &EmptyResolveError{Selector: stored, Skipped: len(res.Set.Skipped)}
	}
	return res, stored, nil
}

func (s *Service) Switch(ctx context.Context, id int64, scope access.Scope, raw, actor string) error {
	r, err := toChange(ctx, s.d.DB.R, id, scope)
	if err != nil {
		return err
	}
	if selector.Source(r.Source) == selector.Custom {
		return ErrCustom
	}
	sel, err := selector.Parse(raw)
	if err != nil {
		return err
	}
	tag, err := sel.Tag()
	if err != nil {
		return err
	}
	if tag != r.Tag {
		return &SwitchTagError{Want: r.Tag, Got: tag}
	}
	if sel.String() == r.Selector {
		return nil
	}
	res, stored, err := s.resolve(ctx, sel)
	if err != nil || stored == r.Selector {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		cur, err := toChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_services SET source = ?, selector = ? WHERE id = ?`, string(sel.Source), stored, id); err != nil {
			return err
		}
		old, hash, err := acceptedSet(ctx, tx, id)
		if err != nil {
			return err
		}
		if res.Set.Hash() != hash {
			if _, err := store.Accept(ctx, tx, s.newSnapshot(id, stored, res.Portal, res.Kind, res.Set, &old)); err != nil {
				return err
			}
			if err := s.d.Marker.Mark(ctx, tx, change.Change{Services: []int64{id}, Actor: actor, Why: tag + " switched source"}); err != nil {
				return err
			}
		}
		return s.record(ctx, tx, "routing.service_updated", id, actor, map[string]any{"changes": "source", "from": cur.Selector, "to": stored})
	})
}

// ---- Custom services --------------------------------------------------------

func reason(err error) string {
	switch {
	case errors.Is(err, domain.ErrIP):
		return "services.paste.ip"
	case errors.Is(err, domain.ErrUnsupported):
		return "services.paste.unsupported"
	}
	return "services.paste.invalid"
}

func (s *Service) Paste(text string, current []DomainRow) ([]DomainRow, Report) {
	var rep Report
	rows := normaliseRows(current)
	have := make(map[string]bool, len(rows))
	for _, r := range rows {
		have[r.Domain] = true
	}
	var pasted []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n, err := domain.Normalise(line)
		if err != nil {
			rep.Refused = append(rep.Refused, Refuse{Line: line, Reason: reason(err)})
			continue
		}
		if n.Unicode != "" {
			rep.Punycode = append(rep.Punycode, n)
		}
		rows, pasted = append(rows, DomainRow{Domain: n.Domain, Exact: n.Exact}), append(pasted, n.Domain)
	}
	rows, rep.Merged = merge(rows)
	kept, seen := make(map[string]bool, len(rows)), map[string]bool{}
	for _, r := range rows {
		kept[r.Domain] = true
	}
	for _, d := range pasted {
		if kept[d] && !have[d] && !seen[d] {
			seen[d] = true
			rep.Added = append(rep.Added, domain.Name{Domain: d, Unicode: domain.Unicode(d)})
		}
	}
	return rows, rep
}

func normaliseRows(in []DomainRow) []DomainRow {
	out := make([]DomainRow, 0, len(in))
	for _, r := range in {
		if strings.TrimSpace(r.Domain) == "" {
			continue
		}
		if n, err := domain.Normalise(r.Domain); err == nil {
			r.Domain, r.Exact = n.Domain, r.Exact || n.Exact
		}
		out = append(out, r)
	}
	return out
}

func merge(rows []DomainRow) ([]DomainRow, []string) {
	var merged []string
	var out []DomainRow
	idx := map[string]int{}
	for _, r := range rows {
		if i, ok := idx[r.Domain]; ok {
			merged = append(merged, r.Domain)
			out[i].Exact = out[i].Exact && r.Exact
			if out[i].Note == "" {
				out[i].Note = r.Note
			}
			continue
		}
		idx[r.Domain] = len(out)
		out = append(out, r)
	}
	return out, merged
}

func (s *Service) fields(ctx context.Context, q sqlx.QueryerContext, id int64, name, tag, desc string, fe store.FieldErrors) (string, error) {
	if n := utf8.RuneCountInString(name); n < 1 || n > MaxName {
		fe["name"] = "services.err.name"
	} else if taken, err := db.Exists(ctx, q, `SELECT count(*) FROM routing_services WHERE source = 'custom' AND name = ? AND id <> ?`, name, id); err != nil {
		return "", err
	} else if taken {
		fe["name"] = "services.err.name_taken"
	}
	if tag == "" {
		tag = selector.Slug(name)
	}
	switch {
	case tag == "":
		fe["tag"] = "services.err.tag_empty"
	case selector.ValidTag(tag) != nil:
		fe["tag"] = "services.err.tag"
	default:
		if taken, err := store.Taken(ctx, q, "routing_services", "tag", tag, id); err != nil {
			return "", err
		} else if taken {
			fe["tag"] = "services.err.tag_taken"
		}
	}
	if utf8.RuneCountInString(desc) > MaxDescription {
		fe["description"] = "services.err.description"
	}
	return tag, nil
}

func checkRows(in []DomainRow, fe store.FieldErrors) []DomainRow {
	var rows []DomainRow
	for i, r := range in {
		if strings.TrimSpace(r.Domain) == "" {
			continue
		}
		key := fmt.Sprintf("row.%d", i+1)
		n, err := domain.Normalise(r.Domain)
		if err != nil {
			fe[key] = reason(err)
			continue
		}
		if r.Note = strings.TrimSpace(r.Note); utf8.RuneCountInString(r.Note) > MaxNote {
			fe[key] = "services.err.note"
			continue
		}
		rows = append(rows, DomainRow{Domain: n.Domain, Exact: r.Exact || n.Exact, Note: r.Note})
	}
	if len(rows) > MaxRows {
		fe["rows"] = "services.err.too_many"
	}
	return rows
}

func rowSet(rows []DomainRow) snapshot.Set {
	var suffix, exact []string
	for _, r := range rows {
		if r.Exact {
			exact = append(exact, r.Domain)
		} else {
			suffix = append(suffix, r.Domain)
		}
	}
	return snapshot.New(suffix, exact, nil)
}

func sortedRows(rows []DomainRow) []DomainRow {
	out := slices.Clone(rows)
	slices.SortFunc(out, func(a, b DomainRow) int { return strings.Compare(a.Domain, b.Domain) })
	return out
}

func replaceCustomDomains(ctx context.Context, tx *sqlx.Tx, id int64, rows []DomainRow) error {
	if err := db.Exec(ctx, tx, `DELETE FROM routing_custom_domains WHERE service_id = ?`, id); err != nil {
		return err
	}
	for _, r := range rows {
		if err := db.Exec(ctx, tx, `INSERT INTO routing_custom_domains (service_id, domain, exact, note) VALUES (?, ?, ?, ?)`, id, r.Domain, r.Exact, r.Note); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) CreateCustom(ctx context.Context, c Custom, actor string) (int64, error) {
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, err = s.CreateCustomTx(ctx, tx, c, snapshot.New(nil, nil, nil), actor)
		return err
	})
}

func (s *Service) CreateCustomTx(ctx context.Context, tx *sqlx.Tx, c Custom, set snapshot.Set, actor string) (int64, error) {
	name, tag, desc := strings.TrimSpace(c.Name), strings.ToLower(strings.TrimSpace(c.Tag)), strings.TrimSpace(c.Description)
	if !slices.Contains(origins, c.Origin) {
		return 0, fmt.Errorf("services: unknown origin %q", c.Origin)
	}
	if c.Owner <= 0 {
		return 0, errors.New("services: a custom service needs its owner")
	}
	in := make([]DomainRow, 0, set.Count())
	for _, n := range set.Suffix {
		in = append(in, DomainRow{Domain: n})
	}
	for _, n := range set.Exact {
		in = append(in, DomainRow{Domain: n, Exact: true})
	}
	fe := store.FieldErrors{}
	rows, _ := merge(checkRows(in, fe))
	tag, err := s.fields(ctx, tx, 0, name, tag, desc, fe)
	if err != nil {
		return 0, err
	}
	if len(fe) > 0 {
		return 0, fe
	}
	id, err := insertService(ctx, tx, store.Service{
		OwnerID: c.Owner, Tag: tag, Source: string(selector.Custom), Name: name, Description: desc, Origin: c.Origin, CreatedAt: db.At(s.d.Now()),
	})
	if err != nil {
		return 0, err
	}
	if len(rows) > 0 {
		if err := replaceCustomDomains(ctx, tx, id, sortedRows(rows)); err != nil {
			return 0, err
		}
	}
	if _, err := store.InsertSnapshot(ctx, tx, s.newSnapshot(id, "", "", "", rowSet(rows), nil)); err != nil {
		return 0, err
	}
	return id, s.record(ctx, tx, "routing.service_added", id, actor, map[string]any{"selector": "", "tag": tag, "source": string(selector.Custom), "origin": c.Origin})
}

func (s *Service) SaveCustom(ctx context.Context, id int64, scope access.Scope, e Edit, actor string) (Saved, error) {
	fe := store.FieldErrors{}
	rows, merged := merge(checkRows(e.Rows, fe))
	rep := Report{Merged: merged}
	for _, r := range rows {
		if u := domain.Unicode(r.Domain); u != "" {
			rep.Punycode = append(rep.Punycode, domain.Name{Domain: r.Domain, Exact: r.Exact, Unicode: u})
		}
	}
	name, tag, desc := strings.TrimSpace(e.Name), strings.ToLower(strings.TrimSpace(e.Tag)), strings.TrimSpace(e.Description)
	set, saved, refused := rowSet(rows), Saved{Report: rep}, false
	err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		cur, err := toChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		if cur.Source != string(selector.Custom) {
			return ErrNotCustom
		}
		if tag, err = s.fields(ctx, tx, id, name, tag, desc, fe); err != nil {
			return err
		}
		if len(fe) > 0 {
			return fe
		}
		if s.d.Check != nil {
			if err := s.d.Check(ctx, tx, id, set); err != nil {
				refused = true
				return err
			}
		}
		oldRows, err := db.Select[DomainRow](ctx, tx, `SELECT domain, exact, note FROM routing_custom_domains WHERE service_id = ? ORDER BY domain`, id)
		if err != nil {
			return err
		}
		old, hash, err := acceptedSet(ctx, tx, id)
		if err != nil {
			return err
		}
		var changes []string
		payload := map[string]any{}
		if name != cur.Name {
			changes = append(changes, "name")
		}
		if tag != cur.Tag {
			changes = append(changes, "tag")
			payload["from"], payload["to"] = cur.Tag, tag
		}
		if desc != cur.Description {
			changes = append(changes, "description")
		}
		newRows := sortedRows(rows)
		if !slices.Equal(oldRows, newRows) {
			changes = append(changes, "domains")
			d := snapshot.Compare(old, set)
			payload["added"], payload["removed"] = d.Added(), d.Removed()
			if err := replaceCustomDomains(ctx, tx, id, newRows); err != nil {
				return err
			}
		}
		if len(changes) == 0 {
			return nil
		}
		saved.Changed = true
		if err := db.Exec(ctx, tx, `UPDATE routing_services SET name = ?, tag = ?, description = ? WHERE id = ?`, name, tag, desc, id); err != nil {
			return err
		}
		snapChanged := set.Hash() != hash
		if snapChanged {
			if _, err := store.Accept(ctx, tx, s.newSnapshot(id, "", "", "", set, &old)); err != nil {
				return err
			}
		}
		if snapChanged || tag != cur.Tag {
			why := tag + " changed"
			if tag != cur.Tag {
				why = cur.Tag + " renamed to " + tag
			}
			if err := s.d.Marker.Mark(ctx, tx, change.Change{Services: []int64{id}, Actor: actor, Why: why}); err != nil {
				return err
			}
		}
		payload["changes"] = strings.Join(changes, ", ")
		return s.record(ctx, tx, "routing.service_updated", id, actor, payload)
	})
	if err != nil {
		if refused && s.d.Refused != nil {
			s.d.Refused(ctx, err, actor)
		}
		return Saved{}, err
	}
	return saved, nil
}
