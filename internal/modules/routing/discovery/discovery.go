// Package discovery finds the domains a website uses via catalog lookup and headless
// Chromium visits (direct or through a server), classifying hosts for custom services.
package discovery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery/socks"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"golang.org/x/net/idna"
)

const (
	JobDiscover = "routing.discover"
	MaxHosts    = 300
	PageTimeout = 90 * time.Second
	Links       = 5
	Retention   = 30 * 24 * time.Hour

	ViaDirect, ViaServer, ViaAuto = "direct", "server", "auto"
	Queued, Running, Done, Failed = "queued", "running", "done", "failed"

	ChromiumConnected     = "connected"
	ChromiumNotConfigured = "not_configured"
	ChromiumUnreachable   = "unreachable"

	runCols = `id, owner_id, input, url, host, registrable, via, server_id, server_name, depth, state, job_id, title, suggestions, visits, capped, error, created_at, finished_at`
)

type Class string

const (
	FirstParty Class = "first-party"
	CDN        Class = "cdn"
	Tracker    Class = "tracker"
	ThirdParty Class = "third-party"
	IP         Class = "ip"
)

var (
	ErrNotFound  = errors.New("discovery: no such run")
	ErrNoPicks   = errors.New("discovery: nothing ticked")
	ErrNotDone   = errors.New("discovery: the run hasn't finished")
	ErrNotCustom = errors.New("discovery: not a custom service")
	ErrWebsite   = errors.New("discovery: not a website")

	direct          = path{name: ViaDirect}
	shotName        = regexp.MustCompile(`^[0-9]{1,2}-[0-9]{1,2}\.jpg$`)
	cdnSuffixes     = strings.Fields("cloudflare.com cloudflare.net cloudfront.net akamai.net akamaihd.net akamaized.net edgekey.net edgesuite.net fastly.net fastly.com fastlylb.net gstatic.com googleapis.com googleusercontent.com ggpht.com jsdelivr.net unpkg.com bootstrapcdn.com azureedge.net azurefd.net msecnd.net b-cdn.net cdn77.org amazonaws.com yastatic.net recaptcha.net hcaptcha.com")
	trackerSuffixes = strings.Fields("google-analytics.com googletagmanager.com googlesyndication.com googleadservices.com doubleclick.net facebook.net hotjar.com segment.io segment.com mixpanel.com amplitude.com sentry.io nr-data.net clarity.ms bat.bing.com cloudflareinsights.com mc.yandex.ru mc.yandex.com top-fwz1.mail.ru counter.yadro.ru scorecardresearch.com criteo.com criteo.net adnxs.com taboola.com outbrain.com")
)

type Visit struct {
	URL, Proxy, Path, Site string
	Links, MaxHosts        int
	PageTimeout            time.Duration
}
type Page struct {
	URL, Error string
	Loaded     bool
	Status     int
	Screenshot []byte
}
type Request struct {
	URL, Host, Type, Failed string
	Status, Page            int
}
type Result struct {
	Title    string
	Pages    []Page
	Requests []Request
	Capped   bool
}
type Browser interface {
	Visit(ctx context.Context, v Visit) (Result, error)
	Version(ctx context.Context) (string, error)
}
type Start struct {
	Owner, ServerID int64
	Website, Via    string
	Depth           int
}
type Target struct{ URL, Host, Registrable string }
type VisitRecord struct {
	Path        string   `json:"path"`
	Loaded      bool     `json:"loaded"`
	Pages       int      `json:"pages"`
	Requests    int      `json:"requests"`
	Hosts       int      `json:"hosts"`
	Failed      int      `json:"failed"`
	Error       string   `json:"error,omitempty"`
	Screenshots []string `json:"screenshots"`
}
type Host struct {
	Host, Registrable, Failed string
	Class                     Class
	Requests, FailedRequests  int
	Seen, CoveredBy           []string
}

func (h Host) Tickable() bool { return h.Class != IP && domain.Valid(h.Host) }
func (h Host) Ticked() bool   { return h.Failed != "" && h.Tickable() }

type Group struct {
	Registrable      string
	Class            Class
	Hosts            []Host
	Requests, Failed int
	CoveredBy        []string
	Ticked           bool
}
type Run struct {
	ID                                        int64
	OwnerID                                   int64  `db:"owner_id"`
	ServerName                                string `db:"server_name"`
	Input, URL, Host, Registrable, Via, State string
	Title, Error                              string
	Depth                                     int
	Capped                                    bool
	ServerID, JobID                           int64                `db:"-"`
	Suggestions                               []catalog.Suggestion `db:"-"`
	Visits                                    []VisitRecord        `db:"-"`
	Hosts, IPs                                []Host               `db:"-"`
	Groups                                    []Group              `db:"-"`
	CreatedAt, FinishedAt                     time.Time            `db:"-"`
}

func (r Run) Active() bool { return r.State == Queued || r.State == Running }

type Pick struct{ Suffix, Exact []string }
type payload struct {
	RunID int64 `json:"run_id"`
}
type path struct {
	name     string
	serverID int64
}
type runRow struct {
	Run
	ServerID    db.NullInt64                  `db:"server_id"`
	JobID       db.NullInt64                  `db:"job_id"`
	Suggestions db.JSON[[]catalog.Suggestion] `db:"suggestions"`
	Visits      db.JSON[[]VisitRecord]        `db:"visits"`
	CreatedAt   db.Time                       `db:"created_at"`
	FinishedAt  db.Time                       `db:"finished_at"`
}
type hostRow struct {
	RunID                                  int64 `db:"run_id"`
	Host, Registrable, Class, Failed, Seen string
	Requests                               int
}
type Deps struct {
	DB       *db.DB
	Events   *events.Catalog
	Jobs     *jobs.System
	Catalog  *catalog.Service
	Services *services.Service
	Lists    *lists.Service
	Browser  Browser
	Servers  servers.EndpointCatalog
	Dialer   servers.ProxyDialer
	Peer     string
	DataDir  string
	Now      func() time.Time
	Log      *slog.Logger
}
type Service struct{ d Deps }

func New(d Deps) *Service               { store.InitDeps(&d.Now, &d.Log, nil); return &Service{d: d} }
func Subject(id int64) events.Subject   { return events.IntSubject("discovery", id) }
func (s *Service) CanVisit() bool       { return s.d.Browser != nil }
func (s *Service) ThroughServers() bool { return s.d.Servers != nil && s.d.Dialer != nil }

func fromRow(r runRow) Run {
	out := r.Run
	out.ServerID, out.JobID, out.Suggestions, out.Visits, out.CreatedAt, out.FinishedAt = int64(r.ServerID), int64(r.JobID), r.Suggestions.V, r.Visits.V, r.CreatedAt.Time, r.FinishedAt.Time
	return out
}

func (s *Service) Servers(ctx context.Context) ([]servers.ServerEndpoints, error) {
	if !s.ThroughServers() {
		return nil, nil
	}
	list, err := s.d.Servers.Active(ctx)
	slices.SortStableFunc(list, func(a, b servers.ServerEndpoints) int { return strings.Compare(a.Name, b.Name) })
	return list, err
}

func (s *Service) Version(ctx context.Context) (string, error) {
	if s.d.Browser == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return s.d.Browser.Version(ctx)
}

func (s *Service) Chromium(ctx context.Context) (string, string) {
	if s.d.Browser == nil {
		return ChromiumNotConfigured, ""
	}
	if v, err := s.Version(ctx); err != nil {
		return ChromiumUnreachable, err.Error()
	} else {
		return ChromiumConnected, v
	}
}

func Normalise(input string) (Target, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return Target{}, ErrWebsite
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return Target{}, ErrWebsite
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if _, err := netip.ParseAddr(host); err == nil {
		return Target{}, ErrWebsite
	}
	if host, err = idna.Lookup.ToASCII(host); err != nil || !domain.Valid(host) {
		return Target{}, ErrWebsite
	}
	reg, err := domain.Registrable(host)
	if err != nil {
		return Target{}, ErrWebsite
	}
	u.Scheme, u.Fragment, u.Host, u.Path = strings.ToLower(u.Scheme), "", host+store.Pick(u.Port() != "", ":"+u.Port(), ""), cmp.Or(u.Path, "/")
	return Target{URL: u.String(), Host: host, Registrable: reg}, nil
}

func Classify(host, registrable string) Class {
	if _, err := netip.ParseAddr(host); err == nil {
		return IP
	}
	under := func(list []string) bool {
		return slices.ContainsFunc(list, func(s string) bool { return domain.Covers(s, host) })
	}
	switch {
	case domain.Covers(registrable, host):
		return FirstParty
	case under(trackerSuffixes):
		return Tracker
	case under(cdnSuffixes):
		return CDN
	}
	return ThirdParty
}

func getRunRow(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (runRow, error) {
	return store.Get[runRow](ctx, q, ErrNotFound, `SELECT `+runCols+` FROM routing_discovery_runs WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
}

func (s *Service) Start(ctx context.Context, st Start, actor string) (id int64, err error) {
	fe := store.FieldErrors{}
	t, terr := Normalise(st.Website)
	if terr != nil {
		fe["website"] = "discovery.err.website"
	}
	var srvID db.NullInt64
	var srvName string
	if st.Via != ViaDirect && (st.Via != ViaAuto && st.Via != ViaServer || !s.ThroughServers()) {
		fe["via"] = "discovery.err.via"
	} else if st.Via == ViaServer {
		if se, ok, serr := s.d.Servers.Server(ctx, st.ServerID); serr != nil {
			err = serr
		} else if !ok {
			fe["server"] = "discovery.err.server"
		} else if se.Health != "healthy" {
			fe["server"] = "discovery.err.server_health"
		} else {
			srvID, srvName = db.NullInt64(se.ServerID), se.Name
		}
	}
	if st.Depth != 0 && st.Depth != Links {
		fe["depth"] = "discovery.err.depth"
	}
	if err = store.FieldErr(fe, err); err != nil {
		return 0, err
	}
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		id = w.Insert(`INSERT INTO routing_discovery_runs (owner_id, input, url, host, registrable, via, server_id, server_name, depth, state, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?)`,
			st.Owner, strings.TrimSpace(st.Website), t.URL, t.Host, t.Registrable, st.Via, srvID, srvName, st.Depth, db.At(s.d.Now()))
		w.SetCol("routing_discovery_runs", "job_id", w.Enq(s.d.Jobs, jobs.Request{Type: JobDiscover, Payload: payload{RunID: id}, Subject: Subject(id), CreatedBy: actor}).ID, id)
	})
	return id, err
}

func (s *Service) Again(ctx context.Context, id int64, w access.Who, via string, serverID int64, actor string) (int64, error) {
	r, err := getRunRow(ctx, s.d.DB.R, id, w.Scope(access.Routing))
	if err != nil {
		return 0, err
	}
	return s.Start(ctx, Start{Owner: w.Member, Website: r.Input, Via: via, ServerID: serverID, Depth: r.Depth}, actor)
}

func (s *Service) Recent(ctx context.Context, scope access.Scope, limit int) ([]Run, error) {
	rows, err := db.Select[runRow](ctx, s.d.DB.R, `SELECT `+runCols+` FROM routing_discovery_runs WHERE ? IN (0, owner_id) ORDER BY id DESC LIMIT ?`, scope, limit)
	return store.Map(rows, fromRow), err
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Run, error) {
	var err error
	r := store.Load(&err, func() (runRow, error) { return getRunRow(ctx, s.d.DB.R, id, scope) })
	rows := store.Load(&err, func() ([]hostRow, error) {
		return db.Select[hostRow](ctx, s.d.DB.R, `SELECT run_id, host, registrable, class, requests, failed, seen FROM routing_discovered_hosts WHERE run_id = ? ORDER BY host`, id)
	})
	if err != nil {
		return Run{}, err
	}
	run := fromRow(r)
	run.Hosts = store.Map(rows, func(h hostRow) Host {
		out := Host{Host: h.Host, Registrable: h.Registrable, Class: Class(h.Class), Requests: h.Requests}
		if n, reason, ok := strings.Cut(h.Failed, " "); ok {
			out.FailedRequests, _ = strconv.Atoi(n)
			out.Failed = reason
		}
		if h.Seen != "" {
			out.Seen = strings.Split(h.Seen, ", ")
		}
		return out
	})
	err = s.groupAndCover(ctx, &run, scope)
	return run, err
}

func (s *Service) groupAndCover(ctx context.Context, run *Run, scope access.Scope) error {
	type listMem struct {
		name    string
		members []own.Member
	}
	var lms []listMem
	if len(run.Hosts) > 0 {
		rows, err := db.Select[struct {
			List, Tag, Suffix, Exact string
			ServiceID                int64 `db:"service_id"`
		}](ctx, s.d.DB.R, `SELECT l.name AS list, s.id AS service_id, s.tag, a.suffix, a.exact
			FROM routing_lists l JOIN routing_list_services m ON m.list_id = l.id
			JOIN routing_services s ON s.id = m.service_id JOIN routing_snapshots a ON a.service_id = s.id AND a.status = 'accepted'
			WHERE ? IN (0, l.owner_id) ORDER BY l.is_default DESC, l.name, m.position`, scope)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if len(lms) == 0 || lms[len(lms)-1].name != r.List {
				lms = append(lms, listMem{name: r.List})
			}
			lms[len(lms)-1].members = append(lms[len(lms)-1].members, own.Member{
				ServiceID: r.ServiceID, Tag: r.Tag, Set: snapshot.Set{Suffix: snapshot.Decode(r.Suffix), Exact: snapshot.Decode(r.Exact)},
			})
		}
	}
	cover := func(name string, exact bool) (out []string) {
		for _, lm := range lms {
			for _, c := range own.CoveredBy(name, exact, lm.members, 0) {
				if w := c.Tag + " in " + lm.name; !slices.Contains(out, w) {
					out = append(out, w)
				}
			}
		}
		return out
	}
	byReg := map[string]int{}
	for i := range run.Hosts {
		h := &run.Hosts[i]
		if h.Class == IP {
			run.IPs = append(run.IPs, *h)
			continue
		}
		h.CoveredBy = cover(h.Host, true)
		if !domain.Valid(h.Registrable) {
			continue
		}
		idx, ok := byReg[h.Registrable]
		if !ok {
			idx, byReg[h.Registrable] = len(run.Groups), len(run.Groups)
			run.Groups = append(run.Groups, Group{Registrable: h.Registrable, Class: h.Class, Ticked: h.Class == FirstParty, CoveredBy: cover(h.Registrable, false)})
		}
		g := &run.Groups[idx]
		g.Hosts, g.Requests = append(g.Hosts, *h), g.Requests+h.Requests
		if h.Failed != "" {
			g.Failed++
		}
	}
	slices.SortStableFunc(run.Groups, func(a, b Group) int {
		return cmp.Or(cmp.Compare(store.Rank(a.Class == FirstParty), store.Rank(b.Class == FirstParty)),
			cmp.Compare(store.Rank(a.Failed > 0), store.Rank(b.Failed > 0)),
			cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Registrable, b.Registrable))
	})
	return nil
}

func (s *Service) JobTypes() []jobs.Type {
	load := func(ctx context.Context, p payload) (Run, error) {
		r, err := getRunRow(ctx, s.d.DB.R, p.RunID, access.All)
		return fromRow(r), err
	}
	step := func(name string, fn func(context.Context, *jobs.Run, Run) error) jobs.Step {
		return jobs.Step{Name: name, Run: store.JobStep(load, ErrNotFound, fn)}
	}
	return []jobs.Type{{
		Name: JobDiscover, Queue: jobs.Discovery, MaxAttempts: 1,
		Steps: []jobs.Step{step("lookup", s.stepLookup), step("visit", s.stepVisit), step("finish", s.stepFinish)},
		OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
			return s.failRun(ctx, tx, j, cause.Error(), true)
		},
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
			return s.failRun(ctx, tx, j, "cancelled", false)
		},
	}}
}

func (s *Service) failRun(ctx context.Context, tx *sqlx.Tx, j jobs.Info, text string, record bool) error {
	r, ok, err := db.GetOpt[runRow](ctx, tx, `SELECT `+runCols+` FROM routing_discovery_runs WHERE job_id = ?`, j.ID)
	if err != nil || !ok {
		return err
	}
	text = text[:min(len(text), 500)]
	if err := db.Exec(ctx, tx, `UPDATE routing_discovery_runs SET state = ?, error = ?, finished_at = ? WHERE id = ?`, Failed, text, db.At(s.d.Now()), r.ID); err != nil || !record {
		return err
	}
	return store.Record(ctx, tx, s.d.Events, s.d.Now, "routing.discovery_failed", Subject(r.ID), j.Actor(), map[string]any{"website": r.Host, "error": text})
}

func (s *Service) stepLookup(ctx context.Context, r *jobs.Run, run Run) error {
	start := s.d.Now()
	list, err := s.d.Catalog.Lookup(ctx, run.Host, run.Registrable)
	if err != nil {
		return err
	}
	r.Log().Info("%d suggestions from the catalog for %s (%s)", len(list), run.Host, s.d.Now().Sub(start))
	return store.WriteExec(ctx, s.d.DB, `UPDATE routing_discovery_runs SET state = 'running', suggestions = ? WHERE id = ?`, store.JSON(list, "[]"), run.ID)
}

func (s *Service) stepFinish(ctx context.Context, r *jobs.Run, run Run) error {
	hosts, err := db.Count(ctx, s.d.DB.R, `SELECT count(*) FROM routing_discovered_hosts WHERE run_id = ?`, run.ID)
	if err != nil {
		return err
	}
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		w.Exec(`UPDATE routing_discovery_runs SET state = ?, error = '', finished_at = ? WHERE id = ?`, Done, db.At(s.d.Now()), run.ID)
		w.Record(s.d.Events, s.d.Now, "routing.discovery_completed", Subject(run.ID), r.Info().Actor(), map[string]any{"website": run.Host, "hosts": hosts, "suggestions": len(run.Suggestions)})
	})
}

func (s *Service) stepVisit(ctx context.Context, r *jobs.Run, run Run) error {
	if s.d.Browser == nil {
		r.Log().Info("Chromium is not configured (PROXIER_CHROMIUM_URL): the catalog lookup only")
		return nil
	}
	if err := os.RemoveAll(s.runDir(run.ID)); err != nil {
		return err
	}
	m := &merge{run: run, hosts: map[string]*Host{}}
	if run.Via == ViaServer {
		_, err := s.visit(ctx, r, m, path{name: run.ServerName, serverID: run.ServerID})
		return err
	}
	res, err := s.visit(ctx, r, m, direct)
	if err != nil || run.Via != ViaAuto || (len(res.Pages) > 0 && res.Pages[0].Loaded && !slices.ContainsFunc(res.Requests, func(q Request) bool { return q.Failed != "" })) {
		return err
	}
	list, err := s.Servers(ctx)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(list, func(se servers.ServerEndpoints) bool { return se.Health == "healthy" }); i < 0 {
		r.Log().Warn("the direct visit failed, and no server is healthy to repeat it through")
		return nil
	} else {
		r.Log().Info("the direct visit failed: repeating it through %s", list[i].Name)
		_, err = s.visit(ctx, r, m, path{name: list[i].Name, serverID: list[i].ServerID})
		return err
	}
}

func (s *Service) visit(ctx context.Context, r *jobs.Run, m *merge, p path) (Result, error) {
	v := Visit{URL: m.run.URL, Path: p.name, Links: m.run.Depth, Site: m.run.Registrable, MaxHosts: max(MaxHosts-len(m.order), 0), PageTimeout: PageTimeout}
	if p.serverID != 0 {
		if !s.ThroughServers() {
			return Result{}, jobs.Permanent(fmt.Errorf("visit through %s: servers aren't available", p.name))
		}
		dial, closer, err := s.d.Dialer.Dial(ctx, p.serverID)
		if err != nil {
			return Result{}, fmt.Errorf("visit through %s: %w", p.name, err)
		}
		defer func() { _ = closer.Close() }()
		ln, err := socks.Listen(ctx, s.d.Peer, dial)
		if err != nil {
			return Result{}, fmt.Errorf("visit through %s: %w", p.name, err)
		}
		defer func() { _ = ln.Close() }()
		v.Proxy = ln.URL()
	}
	r.Log().Info("visiting %s (%s)", v.URL, p.name)
	res, err := s.d.Browser.Visit(ctx, v)
	if err != nil {
		return res, fmt.Errorf("the browser: %w", err)
	}
	rec := VisitRecord{Path: p.name, Pages: len(res.Pages), Requests: len(res.Requests), Screenshots: []string{}}
	if len(res.Pages) > 0 && res.Pages[0].Loaded {
		rec.Loaded = true
	} else if len(res.Pages) > 0 && res.Pages[0].Error != "" {
		rec.Error = res.Pages[0].Error
	} else {
		rec.Error = "no page"
	}
	dir, mkDir := s.runDir(m.run.ID), false
	for i, pg := range res.Pages {
		if len(pg.Screenshot) == 0 {
			continue
		}
		if !mkDir {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return res, err
			}
			mkDir = true
		}
		name := fmt.Sprintf("%d-%d.jpg", len(m.visits)+1, i+1)
		if err := os.WriteFile(filepath.Join(dir, name), pg.Screenshot, 0o600); err != nil {
			return res, err
		}
		rec.Screenshots = append(rec.Screenshots, name)
	}
	rec.Hosts, rec.Failed = m.add(p, res)
	if (m.title == "" || (rec.Loaded && !m.titleLoaded)) && res.Title != "" {
		m.title, m.titleLoaded = res.Title, rec.Loaded
	}
	m.visits, m.capped = append(m.visits, rec), m.capped || res.Capped
	r.Log().Info("%s: %d pages, %d requests, %d hosts, %d failed", p.name, rec.Pages, rec.Requests, rec.Hosts, rec.Failed)
	rows := store.Map(m.order, func(name string) hostRow {
		h := m.hosts[name]
		return hostRow{RunID: m.run.ID, Host: h.Host, Registrable: h.Registrable, Class: string(h.Class), Requests: h.Requests,
			Failed: store.Pick(h.Failed != "", strconv.Itoa(h.FailedRequests)+" "+h.Failed, ""), Seen: strings.Join(h.Seen, ", ")}
	})
	return res, store.Write(ctx, s.d.DB, func(w *store.Tx) {
		w.Exec(`UPDATE routing_discovery_runs SET state = 'running', title = ?, visits = ?, capped = ? WHERE id = ?`, m.title, store.JSON(m.visits, "[]"), m.capped, m.run.ID)
		w.Exec(`DELETE FROM routing_discovered_hosts WHERE run_id = ?`, m.run.ID)
		w.Do(func() error {
			return store.InsertBatch(ctx, w.Tx, `INSERT INTO routing_discovered_hosts (run_id, host, registrable, class, requests, failed, seen) VALUES (:run_id, :host, :registrable, :class, :requests, :failed, :seen)`, rows, 200)
		})
	})
}

func (s *Service) runDir(id int64) string {
	return filepath.Join(s.d.DataDir, "discovery", strconv.FormatInt(id, 10))
}

type merge struct {
	run                 Run
	hosts               map[string]*Host
	order               []string
	visits              []VisitRecord
	title               string
	titleLoaded, capped bool
}

func (m *merge) add(p path, res Result) (int, int) {
	seen, bad := map[string]bool{}, map[string]bool{}
	for _, q := range res.Requests {
		host := hostname(q)
		if host == "" {
			continue
		}
		h := m.hosts[host]
		if h == nil {
			if len(m.order) >= MaxHosts {
				m.capped = true
				continue
			}
			h = &Host{Host: host, Class: Classify(host, m.run.Registrable)}
			if h.Class != IP {
				reg, err := domain.Registrable(host)
				h.Registrable = store.Pick(err == nil, reg, host)
			}
			m.hosts[host], m.order = h, append(m.order, host)
		}
		h.Requests++
		if !slices.Contains(h.Seen, p.name) {
			h.Seen = append(h.Seen, p.name)
		}
		seen[host] = true
		if q.Failed != "" {
			bad[host] = true
			if p.serverID == 0 {
				h.Failed, h.FailedRequests = cmp.Or(h.Failed, q.Failed), h.FailedRequests+1
			}
		}
	}
	return len(seen), len(bad)
}

func hostname(q Request) string {
	h := q.Host
	if h == "" {
		u, err := url.Parse(q.URL)
		if err != nil || !slices.Contains([]string{"http", "https", "ws", "wss"}, u.Scheme) {
			return ""
		}
		h = u.Hostname()
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Unmap().String()
	}
	return h
}

// ---- Saving picks, screenshots & pruning ------------------------------------

func (s *Service) picked(ctx context.Context, id int64, scope access.Scope, p Pick) (Run, snapshot.Set, error) {
	run, err := s.Get(ctx, id, scope)
	if err == nil {
		err = store.CanWrite(scope, run.OwnerID)
	}
	if err != nil {
		return run, snapshot.Set{}, err
	}
	if run.Active() {
		return run, snapshot.Set{}, ErrNotDone
	}
	var suffix, exact []string
	for _, g := range run.Groups {
		if slices.Contains(p.Suffix, g.Registrable) {
			suffix = append(suffix, g.Registrable)
		}
		for _, h := range g.Hosts {
			if h.Tickable() && slices.Contains(p.Exact, h.Host) {
				exact = append(exact, h.Host)
			}
		}
	}
	if len(suffix)+len(exact) == 0 {
		return run, snapshot.Set{}, ErrNoPicks
	}
	return run, snapshot.New(suffix, exact, nil), nil
}

func DefaultName(run Run) string {
	name := cmp.Or(strings.Join(strings.Fields(run.Title), " "), run.Registrable)
	if utf8.RuneCountInString(name) > services.MaxName {
		return strings.TrimSpace(string([]rune(name)[:services.MaxName]))
	}
	return name
}

func (s *Service) Create(ctx context.Context, id int64, scope access.Scope, c services.Custom, p Pick, listIDs []int64, actor string) (int64, error) {
	run, set, err := s.picked(ctx, id, scope, p)
	if err != nil {
		return 0, err
	}
	c.Origin, c.Owner = "discovery", run.OwnerID
	return s.d.Lists.AddCustom(ctx, scope, c, set, listIDs, actor)
}

func (s *Service) AddTo(ctx context.Context, id int64, scope access.Scope, serviceID int64, p Pick, actor string) error {
	_, set, err := s.picked(ctx, id, scope, p)
	it := store.Load(&err, func() (services.Item, error) { return s.d.Services.Get(ctx, serviceID, scope) })
	if err == nil && it.Source != selector.Custom {
		return ErrNotCustom
	}
	rows := store.Load(&err, func() ([]services.DomainRow, error) { return s.d.Services.CustomRows(ctx, serviceID) })
	if err != nil {
		return err
	}
	_, err = s.d.Services.SaveCustom(ctx, serviceID, scope, services.Edit{Name: it.Name, Tag: it.Tag, Description: it.Description, Rows: append(rows, services.DomainRows(set, "discovery")...)}, actor)
	return err
}

func (s *Service) Screenshot(id int64, file string) (string, error) {
	if !shotName.MatchString(file) {
		return "", ErrNotFound
	}
	p := filepath.Join(s.runDir(id), file)
	if _, err := os.Stat(p); err != nil {
		return "", ErrNotFound
	}
	return p, nil
}

func (s *Service) Prune(ctx context.Context) (n int64, err error) {
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		n, err = db.ExecAffected(ctx, tx, `DELETE FROM routing_discovery_runs WHERE created_at < ?`, db.At(s.d.Now().Add(-Retention)))
		return err
	})
	if err != nil {
		return 0, err
	}
	dir := filepath.Join(s.d.DataDir, "discovery")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return n, store.Pick(errors.Is(err, os.ErrNotExist), nil, err)
	}
	live, err := db.SelectMap[int64, bool](ctx, s.d.DB.R, `SELECT id AS k, 1 AS v FROM routing_discovery_runs`)
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		if id, perr := strconv.ParseInt(e.Name(), 10, 64); perr == nil && !live[id] {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}
