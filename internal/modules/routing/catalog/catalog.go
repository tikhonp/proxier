// Package catalog maintains local generations of upstream sources (v2fly and iplist portals)
// for instant search, domain lookup, and selector spelling.
package catalog

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

const (
	MaxResults                            = 200
	lookupChunk                           = 500
	MatchExact, MatchSuffix, MatchAbove   = "exact", "suffix", "above"
	JobRefresh                            = "routing.catalog_refresh"
	FailingAfter                          = 3
	archiveMax, unpackedMax, commitAnswer = 32 << 20, 128 << 20, 4 << 10
	exportMax, writeBatch, stmtBatch      = 16 << 20, 5000, 1000
	exportTemplate                        = "{group}|{site}|{data}"

	sourceCols  = `source, generation, refreshed_at, revision, entries, failures, failing_since, last_error, notified`
	liveEntries = `routing_catalog_entries e JOIN routing_catalog_sources s ON s.source = e.source AND s.generation = e.generation`
	liveDomains = `routing_catalog_domains d JOIN routing_catalog_sources s ON s.source = d.source AND s.generation = d.generation`
)

var (
	Subject      = events.Subject{Type: "routing", ID: "catalog"}
	sha          = regexp.MustCompile(`^[0-9a-f]{40}$`)
	v2flyName    = regexp.MustCompile(`^[a-z0-9][a-z0-9._!-]{0,62}$`)
	iplistName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,252}$`)
	errUnchanged = errors.New("catalog: unchanged")
)

type Entry struct {
	Source, Kind, Name string
	Group              string `db:"grp"`
	Sites, Domains     int
}
type Result struct {
	Entry
	Selector, Portal string
	Selectable       bool
	Service          *services.Item
	Lists            []string
	Age              time.Duration
}
type Query struct {
	Q, Source, Kind, Portal string
	Limit                   int
	Scope                   access.Scope
}
type SourceStatus struct {
	Source                    string
	RefreshedAt, FailingSince time.Time
	Entries, Failures         int
	LastError                 string
}
type Holder struct {
	Selector string
	Names    int
}
type Suggestion struct {
	Selector, Kind, Portal, Match, Name string
	Domains                             int
	Via                                 []string
	Service                             *services.Item
	Lists                               []string
}
type Deps struct {
	DB        *db.DB
	Events    *events.Catalog
	Settings  *settings.Store
	Jobs      *jobs.System
	Services  *services.Service
	Lists     *lists.Service
	Fetch     *sources.Fetcher
	Endpoints sources.Endpoints
	Now       func() time.Time
	Log       *slog.Logger
}
type Service struct{ d Deps }

type sourceRow struct {
	Source, Revision  string
	LastError         string `db:"last_error"`
	Generation        int64
	Entries, Failures int
	Notified          bool
	RefreshedAt       db.Time `db:"refreshed_at"`
	FailingSince      db.Time `db:"failing_since"`
}
type entryRow struct {
	Entry
	Generation int64
}
type domainRow struct {
	Source, Name, Domain, Attrs string
	Generation                  int64
	Exact                       bool
}
type includeRow struct {
	List, Included, Filter string
	Generation             int64
}
type generation struct {
	source, revision string
	entries          []entryRow
	domains          []domainRow
	includes         []includeRow
}
type catalogPayload struct {
	Wrote  map[string]int  `json:"wrote,omitempty"`
	Failed map[string]bool `json:"failed,omitempty"`
}

func New(d Deps) *Service { store.InitDeps(&d.Now, &d.Log, nil); return &Service{d: d} }
func portalOf(source string) string {
	if p, ok := strings.CutPrefix(source, "iplist:"); ok {
		return p
	}
	return ""
}
func (s *Service) sources(ctx context.Context, q sqlx.QueryerContext) ([]sourceRow, error) {
	return db.Select[sourceRow](ctx, q, `SELECT `+sourceCols+` FROM routing_catalog_sources ORDER BY CASE source WHEN 'v2fly' THEN 0 WHEN 'iplist:main' THEN 1 WHEN 'iplist:beta' THEN 2 ELSE 3 END`)
}
func (s *Service) getSource(ctx context.Context, source string) (sourceRow, error) {
	return db.Get[sourceRow](ctx, s.d.DB.R, `SELECT `+sourceCols+` FROM routing_catalog_sources WHERE source = ?`, source)
}
func (s *Service) Status(ctx context.Context) ([]SourceStatus, error) {
	rows, err := s.sources(ctx, s.d.DB.R)
	return store.Map(rows, func(r sourceRow) SourceStatus {
		return SourceStatus{Source: r.Source, RefreshedAt: r.RefreshedAt.Time, Entries: r.Entries, Failures: r.Failures, FailingSince: r.FailingSince.Time, LastError: r.LastError}
	}), err
}
func (s *Service) Counts(ctx context.Context) (map[string]int, error) {
	return db.SelectMap[string, int](ctx, s.d.DB.R, `SELECT e.source AS k, count(*) AS v FROM `+liveEntries+` GROUP BY e.source`)
}
func (s *Service) Matches(ctx context.Context, q Query) (int, int, error) {
	text := strings.ToLower(strings.TrimSpace(q.Q))
	if text == "" {
		return 0, 0, nil
	}
	c, err := db.Get[struct{ V, I int }](ctx, s.d.DB.R, `SELECT coalesce(sum(e.source = 'v2fly'), 0) AS v, coalesce(sum(e.source LIKE 'iplist:%'), 0) AS i FROM `+liveEntries+` WHERE instr(e.name, ?) > 0`, text)
	return c.V, c.I, err
}

func (s *Service) servicesBySelector(ctx context.Context, scope access.Scope) (map[string]services.Row, error) {
	svcs, err := s.d.Services.List(ctx, scope, services.Filter{})
	bySel := make(map[string]services.Row, len(svcs))
	for _, r := range svcs {
		if r.Selector != "" {
			bySel[r.Selector] = r
		}
	}
	return bySel, err
}
func attachService(bySel map[string]services.Row, sel string) (*services.Item, []string) {
	if row, ok := bySel[sel]; ok {
		it := row.Item
		return &it, row.Lists
	}
	return nil, nil
}

func (s *Service) Search(ctx context.Context, q Query) (results []Result, more int, err error) {
	text := strings.ToLower(strings.TrimSpace(q.Q))
	if text == "" {
		return nil, 0, nil
	}
	limit := store.Pick(q.Limit > 0 && q.Limit <= MaxResults, q.Limit, MaxResults)
	where, args := []string{"instr(e.name, ?) > 0"}, []any{text}
	if q.Source == "v2fly" || q.Source == "iplist" {
		where = append(where, store.Pick(q.Source == "v2fly", "e.source = 'v2fly'", "e.source LIKE 'iplist:%'"))
	}
	if slices.Contains([]string{"list", "site", "group"}, q.Kind) {
		where, args = append(where, "e.kind = ?"), append(args, q.Kind)
	}
	if slices.Contains(selector.Portals, q.Portal) {
		where, args = append(where, "e.source = ?"), append(args, "iplist:"+q.Portal)
	}
	from := ` FROM ` + liveEntries + ` WHERE ` + strings.Join(where, " AND ")
	type searchRow struct {
		Entry
		RefreshedAt db.Time `db:"refreshed_at"`
	}
	total := store.Load(&err, func() (int, error) { return db.Count(ctx, s.d.DB.R, `SELECT count(*)`+from, args...) })
	rows := store.Load(&err, func() ([]searchRow, error) {
		return db.Select[searchRow](ctx, s.d.DB.R, `SELECT e.source, e.kind, e.name, e.grp, e.sites, e.domains, s.refreshed_at`+from+
			` ORDER BY CASE e.kind WHEN 'list' THEN 0 WHEN 'group' THEN 1 ELSE 2 END, e.name, CASE e.source WHEN 'iplist:main' THEN 1 WHEN 'iplist:beta' THEN 2 WHEN 'iplist:russia' THEN 3 ELSE 0 END LIMIT ?`, append(args, limit)...)
	})
	sp := store.Load(&err, func() (*speller, error) {
		return s.speller(ctx, iplistNames(rows, func(r searchRow) (string, string) { return r.Source, r.Name }))
	})
	bySel := store.Load(&err, func() (map[string]services.Row, error) { return s.servicesBySelector(ctx, q.Scope) })
	if err != nil {
		return nil, 0, err
	}
	now := s.d.Now()
	for _, r := range rows {
		p := portalOf(r.Source)
		res := Result{Entry: r.Entry, Portal: p, Selector: sp.selectorFor(r.Source, r.Name), Selectable: r.Source == "v2fly" || sp.selectable(p, r.Kind, r.Name)}
		if !r.RefreshedAt.IsZero() {
			res.Age = now.Sub(r.RefreshedAt.Time)
		}
		if res.Selectable {
			res.Service, res.Lists = attachService(bySel, res.Selector)
		}
		results = append(results, res)
	}
	return results, total - len(results), nil
}

func iplistNames[T any](rows []T, fn func(T) (source, name string)) (out []string) {
	for _, r := range rows {
		if src, name := fn(r); src != "v2fly" {
			out = append(out, name)
		}
	}
	return out
}

func Spell(portal, name string, has func(portal, name string) bool) string {
	for _, p := range selector.Portals {
		if p == portal {
			break
		}
		if has(p, name) {
			return "iplist:" + portal + ":" + name
		}
	}
	return "iplist:" + name
}

type speller struct{ any, site map[[2]string]bool }

func (s *Service) speller(ctx context.Context, names []string) (*speller, error) {
	sp := &speller{any: map[[2]string]bool{}, site: map[[2]string]bool{}}
	for i := 0; i < len(names); i += lookupChunk {
		rows, err := db.SelectIn[struct{ Source, Kind, Name string }](ctx, s.d.DB.R, `SELECT e.source, e.kind, e.name FROM `+liveEntries+` WHERE e.source LIKE 'iplist:%' AND e.name IN (?)`, names[i:min(i+lookupChunk, len(names))])
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			k := [2]string{portalOf(r.Source), r.Name}
			sp.any[k] = true
			if r.Kind == "site" {
				sp.site[k] = true
			}
		}
	}
	return sp, nil
}
func (sp *speller) has(portal, name string) bool     { return sp.any[[2]string{portal, name}] }
func (sp *speller) spell(portal, name string) string { return Spell(portal, name, sp.has) }
func (sp *speller) selectable(portal, kind, name string) bool {
	return kind != "group" || !sp.site[[2]string{portal, name}]
}
func (sp *speller) selectorFor(source, name string) string {
	return store.Pick(source == "v2fly", "v2fly:"+name, sp.spell(portalOf(source), name))
}

func (s *Service) Offers(ctx context.Context, tag string) (out []string, err error) {
	ok, err := db.Exists(ctx, s.d.DB.R, `SELECT count(*) FROM `+liveEntries+` WHERE e.source = 'v2fly' AND e.kind = 'list' AND e.name = ?`, tag)
	sp := store.Load(&err, func() (*speller, error) { return s.speller(ctx, []string{tag}) })
	if err != nil {
		return nil, err
	}
	if ok {
		out = append(out, "v2fly:"+tag)
	}
	for _, p := range selector.Portals {
		if sp.has(p, tag) {
			return append(out, sp.spell(p, tag)), nil
		}
	}
	return out, nil
}

func (s *Service) WhereAre(ctx context.Context, names []string, except string) ([]Holder, time.Time, error) {
	type holding struct {
		Source, Name, Domain string
		RefreshedAt          db.Time `db:"refreshed_at"`
	}
	var rows []holding
	var err error
	for i := 0; i < len(names) && err == nil; i += lookupChunk {
		part, perr := db.SelectIn[holding](ctx, s.d.DB.R, `SELECT DISTINCT d.source, d.name, d.domain, s.refreshed_at FROM `+liveDomains+` WHERE d.domain IN (?)`, names[i:min(i+lookupChunk, len(names))])
		rows, err = append(rows, part...), perr
	}
	sp := store.Load(&err, func() (*speller, error) {
		return s.speller(ctx, iplistNames(rows, func(r holding) (string, string) { return r.Source, r.Name }))
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	held, refreshed := map[string]map[string]bool{}, map[string]time.Time{}
	for _, r := range rows {
		if sel := sp.selectorFor(r.Source, r.Name); sel != except {
			if held[sel] == nil {
				held[sel] = map[string]bool{}
			}
			held[sel][r.Domain], refreshed[sel] = true, r.RefreshedAt.Time
		}
	}
	out := make([]Holder, 0, len(held))
	for sel, n := range held {
		out = append(out, Holder{Selector: sel, Names: len(n)})
	}
	slices.SortFunc(out, func(a, b Holder) int {
		return cmp.Or(cmp.Compare(b.Names, a.Names), strings.Compare(a.Selector, b.Selector))
	})
	if len(out) == 0 {
		return nil, time.Time{}, nil
	}
	return out, refreshed[out[0].Selector], nil
}

func (s *Service) Lookup(ctx context.Context, host, registrable string) ([]Suggestion, error) {
	on := []string{host}
	for _, p := range domain.Parents(host) {
		if !domain.Covers(registrable, p) {
			break
		}
		on = append(on, p)
	}
	type lrow struct {
		Source, Name, Domain, Attrs string
		Exact                       bool
		Domains                     int
	}
	var err error
	rows := store.Load(&err, func() ([]lrow, error) {
		return db.SelectIn[lrow](ctx, s.d.DB.R, `SELECT d.source, d.name, d.domain, d.exact, d.attrs, coalesce(e.domains, 0) AS domains FROM `+liveDomains+
			` LEFT JOIN routing_catalog_entries e ON e.source = d.source AND e.generation = d.generation AND e.kind = CASE d.source WHEN 'v2fly' THEN 'list' ELSE 'site' END AND e.name = d.name WHERE d.domain IN (?)`,
			append(slices.Clone(on), domain.Parents(registrable)...))
	})
	sp := store.Load(&err, func() (*speller, error) {
		return s.speller(ctx, iplistNames(rows, func(r lrow) (string, string) { return r.Source, r.Name }))
	})
	bySel := store.Load(&err, func() (map[string]services.Row, error) { return s.servicesBySelector(ctx, access.All) })
	if err != nil {
		return nil, err
	}
	rank, best, attrs := map[string]int{MatchExact: 0, MatchSuffix: 1, MatchAbove: 2}, map[string]Suggestion{}, map[string]string{}
	for _, r := range rows {
		match := MatchAbove
		if slices.Contains(on, r.Domain) {
			match = store.Pick(r.Exact, MatchExact, MatchSuffix)
		} else if r.Exact {
			continue
		}
		sg := Suggestion{Selector: sp.selectorFor(r.Source, r.Name), Kind: store.Pick(r.Source == "v2fly", "list", "site"), Portal: portalOf(r.Source), Match: match, Name: r.Domain, Domains: r.Domains}
		if b, ok := best[sg.Selector]; !ok || rank[match] < rank[b.Match] {
			best[sg.Selector], attrs[sg.Selector] = sg, r.Attrs
		}
	}
	out := make([]Suggestion, 0, len(best))
	for sel, sg := range best {
		if sg.Kind == "list" {
			if sg.Via, err = s.includers(ctx, strings.TrimPrefix(sel, "v2fly:"), attrs[sel]); err != nil {
				return nil, err
			}
		}
		sg.Service, sg.Lists = attachService(bySel, sel)
		out = append(out, sg)
	}
	slices.SortFunc(out, func(a, b Suggestion) int {
		return cmp.Or(cmp.Compare(store.Rank(a.Match != MatchAbove), store.Rank(b.Match != MatchAbove)),
			cmp.Compare(store.Rank(a.Kind == "list"), store.Rank(b.Kind == "list")),
			cmp.Compare(a.Domains, b.Domains), strings.Compare(a.Selector, b.Selector))
	})
	return out, nil
}

func (s *Service) includers(ctx context.Context, list, attrs string) (out []string, err error) {
	have, seen, next := strings.Fields(attrs), map[string]bool{list: true}, []string{list}
	for len(next) > 0 {
		rows, err := db.SelectIn[includeRow](ctx, s.d.DB.R, `SELECT i.generation, i.list, i.included, i.filter FROM routing_catalog_includes i JOIN routing_catalog_sources s ON s.source = 'v2fly' AND s.generation = i.generation WHERE i.included IN (?)`, next)
		if err != nil {
			return nil, err
		}
		next = nil
		for _, r := range rows {
			if !seen[r.List] && takes(r.Filter, have) {
				seen[r.List], out, next = true, append(out, r.List), append(next, r.List)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

func takes(filter string, attrs []string) bool {
	return !slices.ContainsFunc(strings.Fields(filter), func(f string) bool {
		if a, ok := strings.CutPrefix(f, "@-"); ok {
			return slices.Contains(attrs, "@"+a)
		}
		return !slices.Contains(attrs, f)
	})
}

// ---- Fetching, writing & refresh job ----------------------------------------

func (s *Service) fetchBody(ctx context.Context, u string, max int64) ([]byte, error) {
	status, body, err := s.d.Fetch.Get(ctx, u, max)
	if err == nil && status != http.StatusOK {
		err = &sources.HTTPError{URL: u, Status: status}
	}
	return body, err
}

func (s *Service) fetchV2fly(ctx context.Context, cur sourceRow) (generation, error) {
	ep, hdr := s.d.Endpoints, http.Header{"Accept": {"application/vnd.github.sha"}}
	if tok, err := s.d.Settings.Get(ctx, conf.GitHubToken); err == nil && tok != "" {
		hdr.Set("Authorization", "Bearer "+tok)
	}
	commit := ""
	if status, body, err := s.d.Fetch.GetWith(ctx, ep.GitHubAPI+"repos/v2fly/domain-list-community/commits/master", commitAnswer, hdr); err == nil && status == http.StatusOK {
		if c := strings.TrimSpace(string(body)); sha.MatchString(c) {
			commit = c
		}
	}
	if ctx.Err() != nil {
		return generation{}, ctx.Err()
	}
	if commit != "" && commit == cur.Revision && cur.Generation > 0 {
		return generation{}, errUnchanged
	}
	body, err := s.fetchBody(ctx, ep.Codeload+"v2fly/domain-list-community/tar.gz/"+cmp.Or(commit, "master"), archiveMax)
	files := store.Load(&err, func() (map[string]string, error) { return unpack(body) })
	if err != nil {
		return generation{}, err
	}
	g := build(files)
	g.revision = commit
	return g, nil
}

func unpack(archive []byte) (map[string]string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("v2fly archive: %w", err)
	}
	tr, files := tar.NewReader(gz), map[string]string{}
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("v2fly archive: %w", err)
		}
		parts := strings.Split(h.Name, "/")
		if h.Typeflag != tar.TypeReg || len(parts) != 3 || parts[1] != "data" || !v2flyName.MatchString(parts[2]) {
			continue
		}
		if total += h.Size; h.Size > sources.MaxListBytes || total > unpackedMax {
			return nil, fmt.Errorf("%w: the v2fly archive", sources.ErrTooBig)
		}
		b, err := io.ReadAll(io.LimitReader(tr, sources.MaxListBytes))
		if err != nil {
			return nil, fmt.Errorf("v2fly archive: %w", err)
		}
		files[parts[2]] = string(b)
	}
	if len(files) == 0 {
		return nil, errors.New("v2fly archive: no lists under data/")
	}
	return files, nil
}

func build(files map[string]string) generation {
	parsed := make(map[string]sources.List, len(files))
	for name, text := range files {
		parsed[name] = sources.ParseList(text)
	}
	local, g := &sources.Local{Files: parsed}, generation{source: "v2fly"}
	for name, l := range parsed {
		count := sources.Count(l.Entries)
		if entries, err := local.Resolve(name); err == nil {
			count = sources.Count(entries)
		}
		g.entries = append(g.entries, entryRow{Entry: Entry{Source: "v2fly", Kind: "list", Name: name, Domains: count}})
		for _, e := range l.Entries {
			g.domains = append(g.domains, domainRow{Source: "v2fly", Name: name, Domain: e.Name, Exact: e.Exact, Attrs: strings.Join(store.Map(e.Attrs, func(a string) string { return "@" + a }), " ")})
		}
		for _, inc := range l.Includes {
			g.includes = append(g.includes, includeRow{List: name, Included: inc.Name, Filter: inc.Filter()})
		}
	}
	return g
}

func (s *Service) fetchIplist(ctx context.Context, p sources.Portal, cur sourceRow) (generation, error) {
	body, err := s.fetchBody(ctx, p.Base+"?format=custom&data=domains&wildcard=1&template="+url.QueryEscape(exportTemplate), exportMax)
	if err != nil {
		return generation{}, err
	}
	sum := sha256.Sum256(body)
	rev := hex.EncodeToString(sum[:])
	if rev == cur.Revision && cur.Generation > 0 && cur.Entries > 0 {
		return generation{}, errUnchanged
	}
	g := parseExport("iplist:"+p.Name, string(body))
	if len(g.entries) == 0 {
		return generation{}, errors.New("iplist export: no valid domains")
	}
	g.revision = rev
	return g, nil
}

func parseExport(source, body string) generation {
	type site struct {
		group   string
		domains map[string]bool
	}
	sites, gSites, gDom, order := map[string]*site{}, map[string]map[string]bool{}, map[string]map[string]bool{}, []string(nil)
	for line := range strings.Lines(body) {
		parts := strings.SplitN(strings.TrimSpace(line), "|", 3)
		if len(parts) != 3 {
			continue
		}
		g, sn, d := strings.ToLower(strings.TrimSpace(parts[0])), strings.ToLower(strings.TrimSpace(parts[1])), strings.ToLower(strings.TrimSpace(parts[2]))
		if !iplistName.MatchString(g) || !iplistName.MatchString(sn) || !domain.Valid(d) {
			continue
		}
		if sites[sn] == nil {
			sites[sn], order = &site{group: g, domains: map[string]bool{}}, append(order, sn)
		}
		if gSites[g] == nil {
			gSites[g], gDom[g] = map[string]bool{}, map[string]bool{}
		}
		sites[sn].domains[d], gSites[g][sn], gDom[g][d] = true, true, true
	}
	gen := generation{source: source}
	for g, ss := range gSites {
		gen.entries = append(gen.entries, entryRow{Entry: Entry{Source: source, Kind: "group", Name: g, Sites: len(ss), Domains: len(gDom[g])}})
	}
	for _, sn := range order {
		st := sites[sn]
		gen.entries = append(gen.entries, entryRow{Entry: Entry{Source: source, Kind: "site", Name: sn, Group: st.group, Domains: len(st.domains)}})
		for d := range st.domains {
			gen.domains = append(gen.domains, domainRow{Source: source, Name: sn, Domain: d})
		}
	}
	return gen
}

func (s *Service) write(ctx context.Context, g generation) error {
	cur, err := s.getSource(ctx, g.source)
	if err == nil {
		err = s.deleteStale(ctx, g.source, cur.Generation, false)
	}
	if err != nil {
		return err
	}
	gen := cur.Generation + 1
	for i := range g.entries {
		g.entries[i].Generation = gen
	}
	for i := range g.domains {
		g.domains[i].Generation = gen
	}
	for i := range g.includes {
		g.includes[i].Generation = gen
	}
	if err = insertBatches(ctx, s.d.DB, `INSERT OR IGNORE INTO routing_catalog_entries (source, generation, kind, name, grp, sites, domains) VALUES (:source, :generation, :kind, :name, :grp, :sites, :domains)`, g.entries); err != nil {
		return err
	}
	if err = insertBatches(ctx, s.d.DB, `INSERT INTO routing_catalog_domains (source, generation, name, domain, exact, attrs) VALUES (:source, :generation, :name, :domain, :exact, :attrs)`, g.domains); err != nil {
		return err
	}
	if err = insertBatches(ctx, s.d.DB, `INSERT OR IGNORE INTO routing_catalog_includes (generation, list, included, filter) VALUES (:generation, :list, :included, :filter)`, g.includes); err != nil {
		return err
	}
	if err = store.WriteExec(ctx, s.d.DB, `UPDATE routing_catalog_sources SET generation = ?, refreshed_at = ?, revision = ?, entries = ?, failures = 0, last_error = '', failing_since = NULL, notified = 0 WHERE source = ?`, gen, db.At(s.d.Now()), g.revision, len(g.entries), g.source); err != nil {
		return err
	}
	return s.deleteStale(ctx, g.source, gen, false)
}

func insertBatches[T any](ctx context.Context, d *db.DB, query string, rows []T) error {
	for i := 0; i < len(rows); i += writeBatch {
		part := rows[i:min(i+writeBatch, len(rows))]
		if err := d.Write(ctx, func(tx *sqlx.Tx) error { return store.InsertBatch(ctx, tx, query, part, stmtBatch) }); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) deleteStale(ctx context.Context, source string, keep int64, olderOnly bool) error {
	op := store.Pick(olderOnly, "<", "<>")
	for _, tbl := range []string{"routing_catalog_domains", "routing_catalog_entries"} {
		if _, err := db.PruneBatches(ctx, s.d.DB, store.PruneBatch, `DELETE FROM `+tbl+` WHERE rowid IN (SELECT rowid FROM `+tbl+` WHERE source = ? AND generation `+op+` ? LIMIT ?)`, source, keep); err != nil {
			return err
		}
	}
	if source == "v2fly" {
		_, err := db.PruneBatches(ctx, s.d.DB, store.PruneBatch, `DELETE FROM routing_catalog_includes WHERE rowid IN (SELECT rowid FROM routing_catalog_includes WHERE generation `+op+` ? LIMIT ?)`, keep)
		return err
	}
	return nil
}

func (s *Service) Prune(ctx context.Context) error {
	id, err := s.ActiveJob(ctx)
	srcs := store.Load(&err, func() ([]sourceRow, error) { return s.sources(ctx, s.d.DB.R) })
	for _, src := range srcs {
		if err == nil {
			err = s.deleteStale(ctx, src.Source, src.Generation, id != 0)
		}
	}
	return err
}

func (s *Service) request(actor string) jobs.Request {
	return jobs.Request{Type: JobRefresh, CoalescingKey: "catalog", Subject: Subject, CreatedBy: actor}
}
func (s *Service) RefreshNow(ctx context.Context, actor string) (int64, error) {
	e, err := s.d.Jobs.EnqueueNow(ctx, s.request(actor))
	return e.ID, err
}
func (s *Service) ActiveJob(ctx context.Context) (int64, error) {
	list, err := s.d.Jobs.List(ctx, jobs.Filter{Type: JobRefresh, States: []jobs.State{jobs.Queued, jobs.Running, jobs.Interrupted}, Limit: 1})
	if err != nil || len(list) == 0 {
		return 0, err
	}
	return list[0].ID, nil
}
func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{{Name: JobRefresh, Queue: jobs.Refresh, MaxAttempts: 1, Steps: []jobs.Step{
		jobs.CancellableStep("v2fly", s.step(true, s.runV2fly)),
		jobs.CancellableStep("iplist", s.step(true, s.runIplist)),
		{Name: "finish", Run: s.step(false, s.runFinish)},
	}}}
}
func (s *Service) Schedules() []jobs.Schedule {
	return []jobs.Schedule{{Name: JobRefresh, At: "04:30", Setting: conf.CatalogAt, Jitter: 5 * time.Minute, Request: func(context.Context) (jobs.Request, error) { return s.request(""), nil }}}
}

func (s *Service) step(save bool, fn func(context.Context, *jobs.Run, *catalogPayload) error) func(context.Context, *jobs.Run) error {
	return func(ctx context.Context, r *jobs.Run) error {
		p, err := store.Payload[catalogPayload](r)
		if err != nil {
			return err
		}
		if p.Wrote == nil {
			p.Wrote = map[string]int{}
		}
		if p.Failed == nil {
			p.Failed = map[string]bool{}
		}
		if err := fn(ctx, r, &p); err != nil || !save {
			return err
		}
		return r.SavePayload(ctx, p)
	}
}

func (s *Service) refreshSource(ctx context.Context, r *jobs.Run, p *catalogPayload, source string, fetch func(sourceRow) (generation, error)) error {
	cur, err := s.getSource(ctx, source)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	g, ferr := fetch(cur)
	return s.settle(ctx, r, p, source, g, ferr)
}
func (s *Service) runV2fly(ctx context.Context, r *jobs.Run, p *catalogPayload) error {
	return s.refreshSource(ctx, r, p, "v2fly", func(cur sourceRow) (generation, error) { return s.fetchV2fly(ctx, cur) })
}
func (s *Service) runIplist(ctx context.Context, r *jobs.Run, p *catalogPayload) error {
	for _, portal := range s.d.Endpoints.Portals {
		if err := s.refreshSource(ctx, r, p, "iplist:"+portal.Name, func(cur sourceRow) (generation, error) { return s.fetchIplist(ctx, portal, cur) }); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) settle(ctx context.Context, r *jobs.Run, p *catalogPayload, source string, g generation, ferr error) error {
	now := db.At(s.d.Now())
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(ferr, errUnchanged):
		r.Log().Info("%s: unchanged", source)
		return store.WriteExec(ctx, s.d.DB, `UPDATE routing_catalog_sources SET refreshed_at = ?, failures = 0, last_error = '', failing_since = NULL, notified = 0 WHERE source = ?`, now, source)
	case ferr != nil:
		text := sources.ErrorText(ferr)
		r.Log().Warn("%s: failed: %s", source, text)
		p.Failed[source] = true
		return store.WriteExec(ctx, s.d.DB, `UPDATE routing_catalog_sources SET failures = failures + 1, last_error = ?, failing_since = coalesce(failing_since, ?) WHERE source = ?`, text, now, source)
	}
	if err := s.write(ctx, g); err != nil {
		return err
	}
	r.Log().Info("%s: %d entries, %d domains", source, len(g.entries), len(g.domains))
	p.Wrote[source] = len(g.entries)
	return nil
}

func (s *Service) runFinish(ctx context.Context, r *jobs.Run, p *catalogPayload) error {
	actor := r.Info().Actor()
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		srcs, err := s.sources(ctx, w.Tx)
		if w.Fail(err) {
			return
		}
		if len(p.Wrote)+len(p.Failed) > 0 {
			payload := make(map[string]any, len(srcs))
			for _, src := range srcs {
				payload[strings.ReplaceAll(src.Source, ":", "_")] = store.Pick(p.Failed[src.Source], -1, src.Entries)
			}
			w.Record(s.d.Events, s.d.Now, "routing.catalog_refreshed", Subject, actor, payload)
		}
		for _, src := range srcs {
			if src.Failures < FailingAfter || src.Notified {
				continue
			}
			w.Exec(`UPDATE routing_catalog_sources SET notified = 1 WHERE source = ?`, src.Source)
			since := store.Pick(src.FailingSince.IsZero(), "", src.FailingSince.UTC().Format(db.TimeLayout))
			w.Record(s.d.Events, s.d.Now, "routing.catalog_refresh_failed", Subject, actor, map[string]any{"source": src.Source, "error": src.LastError, "since": since})
		}
	})
}
