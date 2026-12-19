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

	ViaDirect = "direct"
	ViaServer = "server"
	ViaAuto   = "auto"

	Queued  = "queued"
	Running = "running"
	Done    = "done"
	Failed  = "failed"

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

	direct      = path{name: ViaDirect}
	shotName    = regexp.MustCompile(`^[0-9]{1,2}-[0-9]{1,2}\.jpg$`)
	cdnSuffixes = []string{
		"cloudflare.com", "cloudflare.net", "cloudfront.net", "akamai.net", "akamaihd.net", "akamaized.net",
		"edgekey.net", "edgesuite.net", "fastly.net", "fastly.com", "fastlylb.net", "gstatic.com",
		"googleapis.com", "googleusercontent.com", "ggpht.com", "jsdelivr.net", "unpkg.com", "bootstrapcdn.com",
		"azureedge.net", "azurefd.net", "msecnd.net", "b-cdn.net", "cdn77.org", "amazonaws.com",
		"yastatic.net", "recaptcha.net", "hcaptcha.com",
	}
	trackerSuffixes = []string{
		"google-analytics.com", "googletagmanager.com", "googlesyndication.com", "googleadservices.com",
		"doubleclick.net", "facebook.net", "hotjar.com", "segment.io", "segment.com", "mixpanel.com",
		"amplitude.com", "sentry.io", "nr-data.net", "clarity.ms", "bat.bing.com", "cloudflareinsights.com",
		"mc.yandex.ru", "mc.yandex.com", "top-fwz1.mail.ru", "counter.yadro.ru", "scorecardresearch.com",
		"criteo.com", "criteo.net", "adnxs.com", "taboola.com", "outbrain.com",
	}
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
	ID, OwnerID, ServerID, JobID                   int64
	Input, URL, Host, Registrable, Via, ServerName string
	Depth                                          int
	State, Title, Error                            string
	Suggestions                                    []catalog.Suggestion
	Visits                                         []VisitRecord
	Hosts, IPs                                     []Host
	Groups                                         []Group
	Capped                                         bool
	CreatedAt, FinishedAt                          time.Time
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
	ID          int64                         `db:"id"`
	OwnerID     int64                         `db:"owner_id"`
	Input       string                        `db:"input"`
	URL         string                        `db:"url"`
	Host        string                        `db:"host"`
	Registrable string                        `db:"registrable"`
	Via         string                        `db:"via"`
	ServerID    db.NullInt64                  `db:"server_id"`
	ServerName  string                        `db:"server_name"`
	Depth       int                           `db:"depth"`
	State       string                        `db:"state"`
	JobID       db.NullInt64                  `db:"job_id"`
	Title       string                        `db:"title"`
	Suggestions db.JSON[[]catalog.Suggestion] `db:"suggestions"`
	Visits      db.JSON[[]VisitRecord]        `db:"visits"`
	Capped      bool                          `db:"capped"`
	Error       string                        `db:"error"`
	CreatedAt   db.Time                       `db:"created_at"`
	FinishedAt  db.Time                       `db:"finished_at"`
}

type hostRow struct {
	RunID       int64  `db:"run_id"`
	Host        string `db:"host"`
	Registrable string `db:"registrable"`
	Class       string `db:"class"`
	Requests    int    `db:"requests"`
	Failed      string `db:"failed"`
	Seen        string `db:"seen"`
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

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{d: d}
}

func Subject(id int64) events.Subject   { return events.IntSubject("discovery", id) }
func (s *Service) CanVisit() bool       { return s.d.Browser != nil }
func (s *Service) ThroughServers() bool { return s.d.Servers != nil && s.d.Dialer != nil }

func (s *Service) Servers(ctx context.Context) ([]servers.ServerEndpoints, error) {
	if !s.ThroughServers() {
		return nil, nil
	}
	list, err := s.d.Servers.Active(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(list, func(a, b servers.ServerEndpoints) int { return strings.Compare(a.Name, b.Name) })
	return list, nil
}

func (s *Service) Version(ctx context.Context) (string, error) {
	if s.d.Browser == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return s.d.Browser.Version(ctx)
}

func (s *Service) Chromium(ctx context.Context) (state, detail string) {
	if s.d.Browser == nil {
		return ChromiumNotConfigured, ""
	}
	v, err := s.Version(ctx)
	if err != nil {
		return ChromiumUnreachable, err.Error()
	}
	return ChromiumConnected, v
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
	port := u.Port()
	u.Scheme, u.Fragment, u.Host = strings.ToLower(u.Scheme), "", host
	if port != "" {
		u.Host = host + ":" + port
	}
	if u.Path == "" {
		u.Path = "/"
	}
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
	r, err := db.Get[runRow](ctx, q, `SELECT `+runCols+` FROM routing_discovery_runs WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
	return store.NotFound(r, err, ErrNotFound)
}

func (s *Service) Start(ctx context.Context, st Start, actor string) (int64, error) {
	fe := store.FieldErrors{}
	t, err := Normalise(st.Website)
	if err != nil {
		fe["website"] = "discovery.err.website"
	}
	var srvID db.NullInt64
	var srvName string
	if st.Via != ViaDirect && !((st.Via == ViaAuto || st.Via == ViaServer) && s.ThroughServers()) {
		fe["via"] = "discovery.err.via"
	}
	if st.Via == ViaServer && fe["via"] == "" {
		se, ok, err := s.d.Servers.Server(ctx, st.ServerID)
		switch {
		case err != nil:
			return 0, err
		case !ok:
			fe["server"] = "discovery.err.server"
		case se.Health != "healthy":
			fe["server"] = "discovery.err.server_health"
		default:
			srvID, srvName = db.NullInt64(se.ServerID), se.Name
		}
	}
	if st.Depth != 0 && st.Depth != Links {
		fe["depth"] = "discovery.err.depth"
	}
	if len(fe) > 0 {
		return 0, fe
	}
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if id, err = db.Insert(ctx, tx, `INSERT INTO routing_discovery_runs (owner_id, input, url, host, registrable, via, server_id, server_name, depth, state, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?)`,
			st.Owner, strings.TrimSpace(st.Website), t.URL, t.Host, t.Registrable, st.Via, srvID, srvName, st.Depth, db.At(s.d.Now())); err != nil {
			return err
		}
		e, err := s.d.Jobs.Enqueue(ctx, tx, jobs.Request{Type: JobDiscover, Payload: payload{RunID: id}, Subject: Subject(id), CreatedBy: actor})
		if err != nil {
			return err
		}
		return store.SetCol(ctx, tx, "routing_discovery_runs", "job_id", e.ID, id)
	})
}

func (s *Service) Again(ctx context.Context, id int64, w access.Who, via string, serverID int64, actor string) (int64, error) {
	r, err := getRunRow(ctx, s.d.DB.R, id, w.Scope(access.Routing))
	if err != nil {
		return 0, err
	}
	return s.Start(ctx, Start{Owner: w.Member, Website: r.Input, Via: via, ServerID: serverID, Depth: r.Depth}, actor)
}

func fromRow(r runRow) Run {
	return Run{
		ID: r.ID, OwnerID: r.OwnerID, Input: r.Input, URL: r.URL, Host: r.Host, Registrable: r.Registrable, Via: r.Via,
		ServerID: int64(r.ServerID), ServerName: r.ServerName, Depth: r.Depth, State: r.State, JobID: int64(r.JobID),
		Title: r.Title, Suggestions: r.Suggestions.V, Visits: r.Visits.V, Capped: r.Capped, Error: r.Error,
		CreatedAt: r.CreatedAt.Time, FinishedAt: r.FinishedAt.Time,
	}
}

func (s *Service) Recent(ctx context.Context, scope access.Scope, limit int) ([]Run, error) {
	rows, err := db.Select[runRow](ctx, s.d.DB.R, `SELECT `+runCols+` FROM routing_discovery_runs WHERE ? IN (0, owner_id) ORDER BY id DESC LIMIT ?`, scope, limit)
	return store.Map(rows, fromRow), err
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Run, error) {
	r, err := getRunRow(ctx, s.d.DB.R, id, scope)
	if err != nil {
		return Run{}, err
	}
	run := fromRow(r)
	rows, err := db.Select[hostRow](ctx, s.d.DB.R, `SELECT run_id, host, registrable, class, requests, failed, seen FROM routing_discovered_hosts WHERE run_id = ? ORDER BY host`, id)
	if err != nil {
		return run, err
	}
	run.Hosts = store.Map(rows, hostOf)
	group(&run)
	return run, s.covered(ctx, &run, scope)
}

func hostOf(h hostRow) Host {
	out := Host{Host: h.Host, Registrable: h.Registrable, Class: Class(h.Class), Requests: h.Requests}
	if n, reason, ok := strings.Cut(h.Failed, " "); ok {
		out.FailedRequests, _ = strconv.Atoi(n)
		out.Failed = reason
	}
	if h.Seen != "" {
		out.Seen = strings.Split(h.Seen, ", ")
	}
	return out
}

func storedHost(runID int64, h Host) hostRow {
	out := hostRow{RunID: runID, Host: h.Host, Registrable: h.Registrable, Class: string(h.Class), Requests: h.Requests, Seen: strings.Join(h.Seen, ", ")}
	if h.Failed != "" {
		out.Failed = strconv.Itoa(h.FailedRequests) + " " + h.Failed
	}
	return out
}

func (s *Service) covered(ctx context.Context, run *Run, scope access.Scope) error {
	if len(run.Hosts) == 0 {
		return nil
	}
	all, err := s.d.Lists.All(ctx, scope)
	if err != nil {
		return err
	}
	add := func(to *[]string, name string, exact bool, members []own.Member, list string) {
		for _, c := range own.CoveredBy(name, exact, members, 0) {
			if w := c.Tag + " in " + list; !slices.Contains(*to, w) {
				*to = append(*to, w)
			}
		}
	}
	for _, l := range all {
		view, err := s.d.Lists.View(ctx, l.ID, nil)
		if err != nil {
			return err
		}
		ms := store.Map(view.Members, func(m lists.Member) own.Member {
			return own.Member{ServiceID: m.Service.ID, Tag: m.Service.Tag, Set: m.Snapshot.Set}
		})
		for i := range run.Hosts {
			if h := &run.Hosts[i]; h.Class != IP {
				add(&h.CoveredBy, h.Host, true, ms, l.Name)
			}
		}
		for i := range run.Groups {
			add(&run.Groups[i].CoveredBy, run.Groups[i].Registrable, false, ms, l.Name)
		}
	}
	byHost := make(map[string][]string, len(run.Hosts))
	for _, h := range run.Hosts {
		byHost[h.Host] = h.CoveredBy
	}
	for i := range run.Groups {
		for j := range run.Groups[i].Hosts {
			run.Groups[i].Hosts[j].CoveredBy = byHost[run.Groups[i].Hosts[j].Host]
		}
	}
	return nil
}

func group(run *Run) {
	byReg := map[string]*Group{}
	var order []string
	for _, h := range run.Hosts {
		if h.Class == IP || !domain.Valid(h.Registrable) {
			if h.Class == IP {
				run.IPs = append(run.IPs, h)
			}
			continue
		}
		g := byReg[h.Registrable]
		if g == nil {
			g = &Group{Registrable: h.Registrable, Class: h.Class}
			byReg[h.Registrable], order = g, append(order, h.Registrable)
		}
		g.Hosts, g.Requests = append(g.Hosts, h), g.Requests+h.Requests
		if h.Failed != "" {
			g.Failed++
		}
	}
	for _, reg := range order {
		g := byReg[reg]
		g.Ticked = g.Class == FirstParty
		run.Groups = append(run.Groups, *g)
	}
	slices.SortStableFunc(run.Groups, func(a, b Group) int {
		rank := func(v bool) int {
			if v {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(rank(a.Class == FirstParty), rank(b.Class == FirstParty)), cmp.Compare(rank(a.Failed > 0), rank(b.Failed > 0)), cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Registrable, b.Registrable))
	})
}

func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{{
		Name: JobDiscover, Queue: jobs.Discovery, MaxAttempts: 1,
		Steps: []jobs.Step{
			{Name: "lookup", Run: s.stepLookup},
			{Name: "visit", Run: s.stepVisit},
			{Name: "finish", Run: s.stepFinish},
		},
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
	if len(text) > 500 {
		text = text[:500]
	}
	if err := db.Exec(ctx, tx, `UPDATE routing_discovery_runs SET state = ?, error = ?, finished_at = ? WHERE id = ?`, Failed, text, db.At(s.d.Now()), r.ID); err != nil || !record {
		return err
	}
	return store.Record(ctx, tx, s.d.Events, s.d.Now, "routing.discovery_failed", Subject(r.ID), j.Actor(), map[string]any{"website": r.Host, "error": text})
}

func (s *Service) load(ctx context.Context, r *jobs.Run) (Run, error) {
	var p payload
	if err := r.Payload(&p); err != nil {
		return Run{}, jobs.Permanent(err)
	}
	row, err := getRunRow(ctx, s.d.DB.R, p.RunID, access.All)
	if errors.Is(err, ErrNotFound) {
		return Run{}, jobs.Permanent(err)
	}
	return fromRow(row), err
}

func (s *Service) stepLookup(ctx context.Context, r *jobs.Run) error {
	run, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	start := s.d.Now()
	list, err := s.d.Catalog.Lookup(ctx, run.Host, run.Registrable)
	if err != nil {
		return err
	}
	r.Log().Info("%d suggestions from the catalog for %s (%s)", len(list), run.Host, s.d.Now().Sub(start))
	return store.WriteExec(ctx, s.d.DB, `UPDATE routing_discovery_runs SET state = 'running', suggestions = ? WHERE id = ?`, store.JSON(list, "[]"), run.ID)
}

func (s *Service) stepFinish(ctx context.Context, r *jobs.Run) error {
	run, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	hosts, err := db.Count(ctx, s.d.DB.R, `SELECT count(*) FROM routing_discovered_hosts WHERE run_id = ?`, run.ID)
	if err != nil {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := db.Exec(ctx, tx, `UPDATE routing_discovery_runs SET state = ?, error = '', finished_at = ? WHERE id = ?`, Done, db.At(s.d.Now()), run.ID); err != nil {
			return err
		}
		return store.Record(ctx, tx, s.d.Events, s.d.Now, "routing.discovery_completed", Subject(run.ID), r.Info().Actor(), map[string]any{
			"website": run.Host, "hosts": hosts, "suggestions": len(run.Suggestions),
		})
	})
}

func (s *Service) stepVisit(ctx context.Context, r *jobs.Run) error {
	run, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	if s.d.Browser == nil {
		r.Log().Info("Chromium is not configured (PROXIER_CHROMIUM_URL): the catalog lookup only")
		return nil
	}
	if err := os.RemoveAll(s.runDir(run.ID)); err != nil {
		return err
	}
	m := &merge{run: run, hosts: map[string]*Host{}}
	switch run.Via {
	case ViaServer:
		_, err = s.visit(ctx, r, m, path{name: run.ServerName, serverID: run.ServerID})
	case ViaAuto:
		var res Result
		if res, err = s.visit(ctx, r, m, direct); err == nil && (len(res.Pages) == 0 || !res.Pages[0].Loaded || slices.ContainsFunc(res.Requests, func(q Request) bool { return q.Failed != "" })) {
			p, ok, perr := s.firstHealthy(ctx)
			switch {
			case perr != nil:
				err = perr
			case !ok:
				r.Log().Warn("the direct visit failed, and no server is healthy to repeat it through")
			default:
				r.Log().Info("the direct visit failed: repeating it through %s", p.name)
				_, err = s.visit(ctx, r, m, p)
			}
		}
	default:
		_, err = s.visit(ctx, r, m, direct)
	}
	return err
}

func (s *Service) firstHealthy(ctx context.Context) (path, bool, error) {
	list, err := s.Servers(ctx)
	if err != nil {
		return path{}, false, err
	}
	for _, se := range list {
		if se.Health == "healthy" {
			return path{name: se.Name, serverID: se.ServerID}, true, nil
		}
	}
	return path{}, false, nil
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
	n := len(m.visits) + 1
	for i, pg := range res.Pages {
		if len(pg.Screenshot) == 0 {
			continue
		}
		name := fmt.Sprintf("%d-%d.jpg", n, i+1)
		if err := os.MkdirAll(s.runDir(m.run.ID), 0o700); err != nil {
			return res, err
		}
		if err := os.WriteFile(filepath.Join(s.runDir(m.run.ID), name), pg.Screenshot, 0o600); err != nil {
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
	rows := store.Map(m.order, func(h string) hostRow { return storedHost(m.run.ID, *m.hosts[h]) })
	return res, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := db.Exec(ctx, tx, `UPDATE routing_discovery_runs SET state = 'running', title = ?, visits = ?, capped = ? WHERE id = ?`, m.title, store.JSON(m.visits, "[]"), m.capped, m.run.ID); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `DELETE FROM routing_discovered_hosts WHERE run_id = ?`, m.run.ID); err != nil {
			return err
		}
		for i := 0; i < len(rows); i += 200 {
			if _, err := sqlx.NamedExecContext(ctx, tx, `INSERT INTO routing_discovered_hosts (run_id, host, registrable, class, requests, failed, seen) VALUES (:run_id, :host, :registrable, :class, :requests, :failed, :seen)`, rows[i:min(i+200, len(rows))]); err != nil {
				return err
			}
		}
		return nil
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

func (m *merge) add(p path, res Result) (hosts, failed int) {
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
				if reg, err := domain.Registrable(host); err == nil {
					h.Registrable = reg
				} else {
					h.Registrable = host
				}
			}
			m.hosts[host], m.order = h, append(m.order, host)
		}
		h.Requests++
		if !slices.Contains(h.Seen, p.name) {
			h.Seen = append(h.Seen, p.name)
		}
		seen[host] = true
		if q.Failed == "" {
			continue
		}
		bad[host] = true
		if p.serverID == 0 {
			if h.Failed == "" {
				h.Failed = q.Failed
			}
			h.FailedRequests++
		}
	}
	return len(seen), len(bad)
}

func hostname(q Request) string {
	h := q.Host
	if h == "" {
		u, err := url.Parse(q.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ws" && u.Scheme != "wss") {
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
	if err != nil {
		return run, snapshot.Set{}, err
	}
	if !scope.Writes(run.OwnerID) {
		return run, snapshot.Set{}, access.Forbidden(access.Routing)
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
	name := strings.Join(strings.Fields(run.Title), " ")
	if name == "" {
		return run.Registrable
	}
	if utf8.RuneCountInString(name) > services.MaxName {
		name = strings.TrimSpace(string([]rune(name)[:services.MaxName]))
	}
	return name
}

func (s *Service) Create(ctx context.Context, id int64, scope access.Scope, c services.Custom, p Pick, listIDs []int64, actor string) (int64, error) {
	run, set, err := s.picked(ctx, id, scope, p)
	if err != nil {
		return 0, err
	}
	c.Origin, c.Owner = "discovery", run.OwnerID
	tag := strings.ToLower(strings.TrimSpace(c.Tag))
	if tag == "" {
		tag = selector.Slug(c.Name)
	}
	if err := s.d.Lists.CheckSet(ctx, tag, set, listIDs); err != nil {
		s.d.Lists.Refused(ctx, err, actor)
		return 0, err
	}
	var sid int64
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if sid, err = s.d.Services.CreateCustomTx(ctx, tx, c, set, actor); err != nil {
			return err
		}
		for _, l := range listIDs {
			if err := s.d.Lists.AddTx(ctx, tx, l, scope, []int64{sid}, actor); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.d.Lists.Refused(ctx, err, actor)
		return 0, err
	}
	return sid, nil
}

func (s *Service) AddTo(ctx context.Context, id int64, scope access.Scope, serviceID int64, p Pick, actor string) error {
	_, set, err := s.picked(ctx, id, scope, p)
	if err != nil {
		return err
	}
	it, err := s.d.Services.Get(ctx, serviceID, scope)
	if err != nil {
		return err
	}
	if it.Source != selector.Custom {
		return ErrNotCustom
	}
	rows, err := s.d.Services.CustomRows(ctx, serviceID)
	if err != nil {
		return err
	}
	for _, n := range set.Suffix {
		rows = append(rows, services.DomainRow{Domain: n, Note: "discovery"})
	}
	for _, n := range set.Exact {
		rows = append(rows, services.DomainRow{Domain: n, Exact: true, Note: "discovery"})
	}
	_, err = s.d.Services.SaveCustom(ctx, serviceID, scope, services.Edit{Name: it.Name, Tag: it.Tag, Description: it.Description, Rows: rows}, actor)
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

func (s *Service) Prune(ctx context.Context) (int64, error) {
	ids, err := db.Select[int64](ctx, s.d.DB.R, `SELECT id FROM routing_discovery_runs WHERE created_at < ? ORDER BY id`, db.At(s.d.Now().Add(-Retention)))
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := os.RemoveAll(s.runDir(id)); err != nil {
			return 0, err
		}
		if err := store.WriteExec(ctx, s.d.DB, `DELETE FROM routing_discovery_runs WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	entries, err := os.ReadDir(filepath.Join(s.d.DataDir, "discovery"))
	if errors.Is(err, os.ErrNotExist) {
		return int64(len(ids)), nil
	}
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		id, perr := strconv.ParseInt(e.Name(), 10, 64)
		if perr != nil {
			continue
		}
		if ok, err := db.Exists(ctx, s.d.DB.R, `SELECT count(*) FROM routing_discovery_runs WHERE id = ?`, id); err != nil {
			return 0, err
		} else if !ok {
			if err := os.RemoveAll(filepath.Join(s.d.DataDir, "discovery", e.Name())); err != nil {
				return 0, err
			}
		}
	}
	return int64(len(ids)), nil
}
