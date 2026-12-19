// Package servers wires the VPS proxy servers module: templates, provisioning,
// deployments, health checks, stats, retirement, IP changes, AI checks, and agent sessions.
package servers

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/agent"
	"github.com/tikhonp/proxier/internal/modules/servers/aicheck"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/migrations"
	"github.com/tikhonp/proxier/internal/modules/servers/pages"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/retire"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/stats"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/modules/servers/validate"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	modName            = "servers"
	seedMarker         = "seed.vless-xhttp"
	HostnamePatternKey = conf.HostnamePatternKey
)

var (
	Section            = conf.Section
	ErrNotActive       = deploy.ErrNotActive
	ErrNothingToRotate = deploy.ErrNothingToRotate
)

type (
	Module struct {
		deps             module.Deps
		Store            *store.Store
		Templates        *templates.Service
		Provision        *provision.Service
		Deploy           *deploy.Service
		Stats            *stats.Service
		Health           *health.Service
		AI               *aicheck.Service
		Retire           *retire.Service
		IPChange         *ipchange.Service
		Agent            *agent.Service
		DNS              dns.Driver
		Waiter           dns.Waiter
		CloudflareClient func(token string) *cloudflare.Client
		usage            UsageReader
		routing          RoutingGuard
	}
	ServerEndpoints struct {
		ServerID           int64
		Name, Flag, Health string
		HealthSince        time.Time
		Endpoints          []endpoint.Endpoint
		Scores             map[string]map[string]float64
	}
	ServerHostname struct {
		ServerID  int64
		Name, IP  string
		Hostnames []string
	}
	EndpointCatalog interface {
		Active(ctx context.Context) ([]ServerEndpoints, error)
		Server(ctx context.Context, id int64) (ServerEndpoints, bool, error)
	}
	ServerHostnames interface {
		Servers(ctx context.Context) ([]ServerHostname, error)
	}
	ProxyDialer interface {
		Dial(ctx context.Context, serverID int64) (DialFunc, io.Closer, error)
	}
	Rotator interface {
		RotationRequest(ctx context.Context, serverID int64, actor string) (jobs.Request, error)
	}
	RoutedName   = provision.RoutedName
	RoutingGuard = provision.RoutingGuard
	UsageReader  = pages.UsageReader
	DialFunc     func(ctx context.Context, network, addr string) (net.Conn, error)
	port         struct{ m *Module }
)

func New() *Module                                 { return &Module{} }
func (*Module) Name() string                       { return modName }
func (*Module) Migrations() fs.FS                  { return migrations.FS }
func (*Module) EventTypes() []events.Type          { return Events }
func (m *Module) Subscribers() []events.Subscriber { return []events.Subscriber{m.Deploy.Subscriber()} }
func (m *Module) Schedules() []jobs.Schedule {
	return append(m.Health.Schedules(), m.Agent.Schedule(), m.AI.Schedule())
}
func (*Module) SettingsSections() []settings.Section {
	return []settings.Section{Section, cloudflare.Section}
}
func (*Module) Messages() i18n.Messages { return i18n.Merge(messages) }
func (*Module) SubjectTypes() []string {
	return []string{"server", "template", "location", "home", "rollout"}
}
func (m *Module) EndpointCatalog() EndpointCatalog { return port{m} }
func (m *Module) ServerHostnames() ServerHostnames { return port{m} }
func (m *Module) ProxyDialer() ProxyDialer         { return port{m} }
func (m *Module) Rotator() Rotator                 { return port{m} }
func (m *Module) SetRouting(g RoutingGuard)        { m.routing = g }
func (m *Module) SetUsage(u UsageReader)           { m.usage = u }
func (m *Module) cf(tok string) *cloudflare.Client { return m.CloudflareClient(tok) }

func (*Module) SettingsPages() []ui.SettingsPage {
	return []ui.SettingsPage{{Slug: "servers", Area: access.Settings, Title: "settings.servers", Order: 35}}
}
func (m *Module) JobTypes() []jobs.Type {
	return slices.Concat([]jobs.Type{m.Provision.JobType()}, m.Deploy.JobTypes(), m.Health.JobTypes(), m.AI.JobTypes(), m.Agent.JobTypes(), []jobs.Type{m.Retire.JobType(), m.IPChange.JobType()})
}
func (*Module) Nav() []ui.NavItem {
	return []ui.NavItem{
		{Group: "servers", Area: access.Servers, Label: "servers.nav", Href: "/servers", GoKey: "s", Order: 10},
		{Group: "servers", Area: access.Servers, Level: access.LevelManage, Label: "templates.nav", Href: "/templates", GoKey: "t", Order: 20},
	}
}

func (m *Module) Init(d module.Deps) error {
	m.deps, m.Store, m.Templates = d, store.New(d.DB, d.Events), templates.New(d.DB, d.Events, d.Log)
	m.CloudflareClient = cloudflare.New
	m.DNS, m.Waiter = cloudflare.NewDriver(d.Settings, m.cf), dns.NewWaiter()
	dnsFn, waiterFn := func() dns.Driver { return m.DNS }, func() dns.Waiter { return m.Waiter }

	p := provision.New(provision.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Jobs: d.Jobs, SSH: d.SSH, Settings: d.Settings,
		Store: m.Store, Templates: m.Templates, Log: d.Log, DNS: dnsFn, Waiter: waiterFn,
		Routing: func() provision.RoutingGuard { return m.routing },
	})
	m.Provision, m.Stats = p, stats.New(d.DB, d.Settings)
	m.Deploy = deploy.New(deploy.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Jobs: d.Jobs, SSH: d.SSH, Settings: d.Settings,
		Store: m.Store, Templates: m.Templates, Log: d.Log,
		Seams: func() deploy.Seams {
			return deploy.Seams{ProxyTest: p.ProxyTest, ProxyOptions: p.ProxyOptions, RemoteEnv: p.RemoteEnv, Attempts: p.SmokeAttempts, Gap: p.SmokeGap}
		},
	})
	m.AI = aicheck.New(aicheck.Deps{DB: d.DB, Events: d.Events, Jobs: d.Jobs, Settings: d.Settings, Vault: d.Vault})
	m.Health = health.New(health.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Jobs: d.Jobs, SSH: d.SSH, Settings: d.Settings, I18n: d.I18n, Stats: m.Stats, Log: d.Log,
		Setup: func(ctx context.Context, id int64) (health.Setup, error) {
			cs, err := m.Deploy.CheckSetup(ctx, id)
			return health.Setup{Server: cs.Server, Dir: cs.Dir, Checks: cs.Checks, ProxyTestURL: cs.ProxyTestURL}, err
		},
		Seams: func() health.Seams {
			return health.Seams{ProxyTest: p.ProxyTest, ProxyOptions: p.ProxyOptions, RemoteEnv: p.RemoteEnv}
		},
	})
	m.Retire = retire.New(retire.Deps{
		DB: d.DB, Events: d.Events, Jobs: d.Jobs, SSH: d.SSH, Store: m.Store, Log: d.Log, DNS: dnsFn,
		Setup: func(ctx context.Context, id int64) (retire.Setup, error) {
			cs, err := m.Deploy.RetirementSetup(ctx, id)
			return retire.Setup{Server: cs.Server, Dir: cs.Dir, Uninstall: cs.Uninstall}, err
		},
		Usage: func() retire.UsageReader { return m.usage },
		RemoteEnv: func(log *jobs.Logger) remote.Env {
			if p.RemoteEnv != nil {
				return p.RemoteEnv(log)
			}
			return remote.Env{Log: log}
		},
	})
	m.IPChange = ipchange.New(ipchange.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Jobs: d.Jobs, SSH: d.SSH, Settings: d.Settings, Log: d.Log, Health: m.Health,
		ProxyTestURL: func(ctx context.Context, id int64) (string, error) {
			cs, err := m.Deploy.CheckSetup(ctx, id)
			return cs.ProxyTestURL, err
		},
		StackNamesIP: m.Deploy.StackNamesIP, DNS: dnsFn, Waiter: waiterFn,
		Seams: func() ipchange.Seams {
			return ipchange.Seams{ProxyTest: p.ProxyTest, ProxyOptions: p.ProxyOptions, Attempts: p.SmokeAttempts, Gap: p.SmokeGap}
		},
	})
	m.Agent = agent.New(agent.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Templates: m.Templates, Jobs: d.Jobs, Log: d.Log,
		BaseURL: strings.TrimRight(d.Cfg.BaseURL.String(), "/"),
		Preview: func(ctx context.Context, id int64) (func(*manifest.Manifest, string) (render.Context, error), error) {
			return p.PreviewContext(ctx, id, false)
		},
	})
	m.Templates.DraftEnded = m.Agent.CloseForDraft
	validate.XrayConfig, validate.EndpointFields = proxy.ValidateConfig, endpoint.Check
	return nil
}

func (m *Module) AfterMigrate(ctx context.Context) error {
	created, err := m.Templates.Seed(ctx, templates.SeedSpec{
		Slug: seed.Slug, Name: seed.Name, Description: seed.Description, Notes: seed.Notes, Files: seed.Files(), MarkerKey: seedMarker,
	}, events.ActorSystem)
	if err == nil && created {
		m.deps.Log.Info("servers: created the seed template", "slug", seed.Slug)
	}
	return err
}

func (m *Module) Integrations(ctx context.Context) []ui.IntegrationRow {
	row := ui.IntegrationRow{Name: "Cloudflare", Href: "/settings/integrations/cloudflare", State: i18n.T(ctx, "integrations.not_configured"), SetUp: true}
	if token, err := m.deps.Settings.Get(ctx, cloudflare.TokenKey); err != nil {
		m.deps.Log.Error("servers: cloudflare settings", "error", err)
	} else if token != "" {
		zones, _ := m.deps.Settings.Get(ctx, cloudflare.ZonesKey)
		row.On, row.State = true, i18n.T(ctx, "servers.cloudflare.state", i18n.Args{"n": len(dns.SplitZones(zones))})
	}
	return []ui.IntegrationRow{row}
}

func (m *Module) Routes(r web.Routes) {
	m.Agent.Routes(r.Public)
	pages.Register(r, pages.Deps{
		Store: m.Store, Templates: m.Templates, Log: m.deps.Log, Settings: m.deps.Settings, DNS: m.DNS, CloudflareClient: m.cf,
		Vault: m.deps.Vault, Jobs: m.deps.Jobs, Provision: m.Provision, Deploy: m.Deploy, Retire: m.Retire,
		Health: m.Health, Stats: m.Stats, Agent: m.Agent, IPChange: m.IPChange, AI: m.AI, Usage: func() pages.UsageReader { return m.usage },
	})
}

func hasFold(q string, fields ...string) bool {
	return q == "" || slices.ContainsFunc(fields, func(s string) bool { return strings.Contains(strings.ToLower(s), q) })
}

func (m *Module) Search(ctx context.Context, w access.Who, q string, limit int) (out []ui.SearchHit, err error) {
	q, manage := strings.ToLower(strings.TrimSpace(q)), w.Grant.Can(access.Servers, access.LevelManage)
	if manage {
		tpls, err := m.Templates.List(ctx, true)
		if err != nil {
			return nil, err
		}
		for _, t := range tpls {
			if !hasFold(q, t.Slug, t.Name) {
				continue
			}
			meta := i18n.T(ctx, "templates.search")
			if t.Archived {
				meta += " · " + i18n.T(ctx, "templates.archived")
			}
			if out = append(out, ui.SearchHit{Area: access.Servers, Label: t.Name + " · " + t.Slug, Meta: meta, Href: "/templates/" + strconv.FormatInt(t.ID, 10)}); len(out) == limit {
				return out, nil
			}
		}
	}
	all, err := store.ListServers(ctx, m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	rank := func(sv store.Server) int {
		n, r := strings.ToLower(sv.Name), 4
		if strings.HasPrefix(n, q) {
			r = 0
		} else if strings.Contains(n, q) {
			r = 2
		}
		if sv.State == "retired" {
			r++
		}
		return r
	}
	slices.SortStableFunc(all, func(a, b store.Server) int { return cmp.Compare(rank(a), rank(b)) })
	for _, sv := range all {
		if !manage && (sv.State != "active" || sv.Retiring()) {
			continue
		}
		fields := []string{sv.Name, country.Name(sv.Country, "en"), country.Name(sv.Country, "ru")}
		if manage {
			fields = append(fields, sv.IP, sv.ProxyHostname, sv.ManagementHostname)
		}
		if !hasFold(q, fields...) {
			continue
		}
		hit := ui.SearchHit{Area: access.Servers, Label: country.Flag(sv.Country) + " " + sv.Name, Meta: i18n.T(ctx, "servers.search"), Href: "/servers"}
		if manage {
			hit.Label += " · " + sv.IP
			hit.Href = "/servers/" + strconv.FormatInt(sv.ID, 10)
			if sv.State != "active" {
				hit.Meta += " · " + i18n.T(ctx, "servers.state."+sv.State)
			}
		}
		if out = append(out, hit); len(out) == limit {
			return out, nil
		}
	}
	return out, nil
}

func (m *Module) NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error) {
	out := map[string]ui.SubjectRef{}
	for _, id := range ids {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			continue
		}
		switch typ {
		case "home":
			out[id] = ui.SubjectRef{Label: i18n.T(ctx, "subject.home"), Href: "/"}
		case "location":
			list, err := events.List(ctx, m.deps.DB.R, events.Filter{Type: "location.created", Subject: events.Subject{Type: "location", ID: id}, Limit: 1})
			if err != nil {
				return nil, err
			}
			if len(list) == 1 {
				code, _ := list[0].Payload["code"].(string)
				name, _ := list[0].Payload["name"].(string)
				out[id] = ui.SubjectRef{Label: code + " · " + name}
			}
		case "rollout":
			out[id] = ui.SubjectRef{Label: i18n.T(ctx, "servers.rollout.subject", i18n.Args{"id": id}), Href: "/servers/rollouts/" + id}
		case "template":
			if name, err := db.Get[string](ctx, m.deps.DB.R, `SELECT name FROM servers_templates WHERE id = ?`, n); err == nil {
				out[id] = ui.SubjectRef{Label: name, Href: "/templates/" + id}
			}
		case "server":
			if s, err := db.Get[struct{ Name, Country string }](ctx, m.deps.DB.R, `SELECT name, country FROM servers_servers WHERE id = ?`, n); err == nil {
				out[id] = ui.SubjectRef{Label: country.Flag(s.Country) + " " + s.Name, Href: "/servers/" + id}
			}
		}
	}
	return out, nil
}

// --- dashboard & notifications

func (m *Module) Dashboard(ctx context.Context, w access.Who) ([]ui.DashboardArea, error) {
	loc := i18n.From(ctx)
	all, err := store.ListServers(ctx, m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	v := pages.DashboardView{Counts: map[string]int{}, Health: map[string]int{}, Total: len(all)}
	for _, s := range all {
		if s.Retiring() {
			v.Counts["retiring"]++
		} else {
			v.Counts[s.State]++
		}
	}
	if w.Grant.Can(access.Settings, access.LevelManage) {
		for _, c := range [][3]string{
			{cloudflare.TokenKey, "health.dash.setup_cloudflare", "/settings/integrations/cloudflare"},
			{conf.HostnamePatternKey, "health.dash.setup_pattern", "/settings/servers"},
		} {
			if val, err := m.deps.Settings.Get(ctx, c[0]); err != nil {
				return nil, err
			} else if val == "" {
				v.Checklist = append(v.Checklist, pages.DashCheck{Label: i18n.T(ctx, c[1]), Href: c[2]})
			}
		}
	}
	if len(v.Checklist) > 0 || v.Total == 0 {
		v.Checklist = append(v.Checklist, pages.DashCheck{Label: i18n.T(ctx, "health.dash.setup_server"), Href: "/servers/new", Done: v.Total > 0})
	}
	home, since, err := store.GetHome(ctx, m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	if v.Total > 0 {
		v.Home = home
		if !since.IsZero() {
			v.HomeSince = loc.Ago(since.Time)
		}
	}
	defaults, _ := db.SelectMap[int64, int](ctx, m.deps.DB.R, `SELECT id AS k, COALESCE(default_version, 0) AS v FROM servers_templates`)
	slices.SortFunc(all, func(a, b store.Server) int { return strings.Compare(a.Name, b.Name) })
	var active []store.Server
	healthKind := map[string]string{"degraded": "look", "blocked": "blocked", "down": "broken", "unknown": "unknown", "paused": "paused"}
	for _, s := range all {
		if s.Retiring() {
			continue
		}
		flag := country.Flag(s.Country)
		switch s.State {
		case "failed":
			step := s.FailedStep
			if k := "job.servers.provision.step." + step; loc.Has(k) {
				step = i18n.T(ctx, k)
			}
			reason := cmp.Or(s.FailedError, step)
			if step != "" && s.FailedError != "" {
				reason = step + " · " + s.FailedError
			}
			v.Failed = append(v.Failed, pages.DashRow{ID: s.ID, Name: s.Name, Flag: flag, Kind: "broken", Word: i18n.T(ctx, "servers.state.failed"), Reason: reason})
		case "active":
			active = append(active, s)
			v.Health[s.Health]++
			if s.Health != "healthy" {
				reason, note := "", ""
				if r, ok := health.ParseReason(s.HealthReason); ok {
					reason = health.RenderReason(loc, r)
				}
				if !s.HealthSince.IsZero() {
					note = i18n.T(ctx, "servers.since", i18n.Args{"ago": loc.Ago(s.HealthSince.Time)})
				}
				v.NotHealthy = append(v.NotHealthy, pages.DashRow{ID: s.ID, Name: s.Name, Flag: flag, Kind: healthKind[s.Health], Word: i18n.T(ctx, "servers.health."+s.Health), Reason: reason, Note: note})
			}
			if d := defaults[s.TemplateID]; d > s.TemplateVersion {
				v.Updates = append(v.Updates, pages.DashRow{ID: s.ID, Name: s.Name, Flag: flag, Note: i18n.T(ctx, "health.dash.update_row", i18n.Args{"version": "v" + strconv.Itoa(d)})})
			}
		}
	}
	if err := m.dashTops(ctx, active, &v); err != nil || (v.Total == 0 && len(v.Checklist) == 0) {
		return nil, err
	}
	area := ui.DashboardArea{Area: access.Servers, Level: access.LevelManage, Order: 20, Title: i18n.T(ctx, "servers.dash.title"), Body: pages.DashboardServers(v)}
	if v.Total > 0 {
		area.ActionHref, area.ActionLabel = "/servers", i18n.T(ctx, "servers.dash.all")+" →"
	}
	return []ui.DashboardArea{area}, nil
}

func (m *Module) dashTops(ctx context.Context, active []store.Server, v *pages.DashboardView) error {
	samples, err := store.LatestSamples(ctx, m.deps.DB.R)
	if err != nil {
		return err
	}
	type item struct {
		s   store.Server
		val float64
	}
	top3 := func(items []item, fmtVal func(float64) string) (out []pages.DashRank) {
		slices.SortStableFunc(items, func(a, b item) int { return cmp.Compare(b.val, a.val) })
		for _, r := range items[:min(len(items), 3)] {
			out = append(out, pages.DashRank{ID: r.s.ID, Name: r.s.Name, Value: fmtVal(r.val)})
		}
		return
	}
	byID := make(map[int64]store.Server, len(active))
	var disk, traffic []item
	for _, s := range active {
		byID[s.ID] = s
		if rx, tx, err := m.Stats.TrafficToday(ctx, s.ID); err != nil {
			return err
		} else if rx+tx > 0 {
			traffic = append(traffic, item{s, float64(rx + tx)})
		}
	}
	for _, sm := range samples {
		if s, ok := byID[sm.ServerID]; ok && sm.DiskTotal > 0 {
			disk = append(disk, item{s, float64(sm.DiskUsed) / float64(sm.DiskTotal) * 100})
		}
	}
	v.TopDisk = top3(disk, func(x float64) string { return strconv.Itoa(int(x+0.5)) + " %" })
	v.TopTraffic = top3(traffic, func(x float64) string { return pages.HumanBytes(int64(x)) })
	return nil
}

func (m *Module) RenderNotification(ctx context.Context, e events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	id, ok := e.Subject.Int64()
	if !ok || (e.Type != "server.activated" && e.Type != "server.health_changed") {
		return notify.Message{}, false, nil
	}
	s, err := store.GetServer(ctx, m.deps.DB.R, id)
	if err != nil {
		return notify.Message{}, false, nil
	}
	name := country.Flag(s.Country) + " " + s.Name
	if e.Type == "server.health_changed" {
		to := payloadTo(e.Payload)
		emoji := map[string]string{"down": "🔴", "blocked": "🟣", "healthy": "🟢"}[to]
		if emoji == "" || !loc.Has("notify.server.health_changed."+to) {
			return notify.Message{}, false, nil
		}
		msg := notify.Message{Emoji: emoji, Title: loc.T("notify.server.health_changed."+to, i18n.Args{"subject": name})}
		if key, _ := e.Payload["reason_key"].(string); key != "" && to != "healthy" {
			args, _ := e.Payload["reason_args"].(map[string]any)
			msg.Body = health.RenderReason(loc, health.Reason{Key: key, Args: args})
		}
		return msg, true, nil
	}
	if events.Bool(e.Payload, "forced") {
		return notify.Message{Title: loc.T("notify.server.activated.forced", i18n.Args{"subject": name})}, true, nil
	}
	return notify.Message{Title: loc.T("notify.server.activated", i18n.Args{"subject": name}) + " (" + country.Name(s.Country, "en") + " " + strconv.Itoa(s.Number) + ")"}, true, nil
}

// --- cross-module ports

func (p port) Active(ctx context.Context) (out []ServerEndpoints, err error) {
	all, err := store.ListServers(ctx, p.m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	slices.Reverse(all)
	for _, s := range all {
		if s.State != "active" || s.Retiring() {
			continue
		}
		se, err := p.build(ctx, s)
		if err != nil {
			return nil, err
		}
		if len(se.Endpoints) > 0 {
			out = append(out, se)
		}
	}
	return out, nil
}
func (p port) Server(ctx context.Context, id int64) (ServerEndpoints, bool, error) {
	s, err := store.GetServer(ctx, p.m.deps.DB.R, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (s.State != "active" || s.Retiring())) {
		return ServerEndpoints{}, false, nil
	}
	if err != nil {
		return ServerEndpoints{}, false, err
	}
	se, err := p.build(ctx, s)
	return se, err == nil, err
}
func (p port) build(ctx context.Context, s store.Server) (ServerEndpoints, error) {
	rows, err := store.Endpoints(ctx, p.m.deps.DB.R, s.ID)
	if err != nil {
		return ServerEndpoints{}, err
	}
	eps, err := sealed.OpenEndpoints(p.m.deps.Vault, rows)
	if err != nil {
		return ServerEndpoints{}, err
	}
	scores, err := p.m.AI.ScoresFor(ctx, s, rows)
	return ServerEndpoints{s.ID, s.Name, country.Flag(s.Country), s.Health, s.HealthSince.Time, eps, scores}, err
}
func (p port) RotationRequest(ctx context.Context, serverID int64, actor string) (jobs.Request, error) {
	req, err := p.m.Deploy.RotationRequest(ctx, serverID, actor)
	if errors.Is(err, store.ErrNotFound) {
		return req, ErrNotActive
	}
	return req, err
}
func (p port) Servers(ctx context.Context) (out []ServerHostname, err error) {
	all, err := store.ListServers(ctx, p.m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	slices.Reverse(all)
	extra, err := db.Select[struct {
		ServerID int64 `db:"server_id"`
		Hostname string
	}](ctx, p.m.deps.DB.R, `SELECT server_id, hostname FROM servers_addresses ORDER BY server_id, position`)
	if err != nil {
		return nil, err
	}
	byServer := map[int64][]string{}
	for _, a := range extra {
		byServer[a.ServerID] = append(byServer[a.ServerID], a.Hostname)
	}
	for _, s := range all {
		if s.State == "retired" {
			continue
		}
		sh := ServerHostname{ServerID: s.ID, Name: s.Name, IP: s.IP}
		for _, n := range append([]string{s.ManagementHostname, s.ProxyHostname}, byServer[s.ID]...) {
			if n != "" && !slices.Contains(sh.Hostnames, n) {
				sh.Hostnames = append(sh.Hostnames, n)
			}
		}
		out = append(out, sh)
	}
	return out, nil
}
func (p port) Dial(ctx context.Context, serverID int64) (DialFunc, io.Closer, error) {
	se, ok, err := p.Server(ctx, serverID)
	if err != nil || !ok || len(se.Endpoints) == 0 {
		return nil, nil, cmp.Or(err, store.ErrNotFound)
	}
	dial, closer, err := proxy.Dialer(ctx, se.Endpoints[0], proxy.Options{})
	return DialFunc(dial), closer, err
}

// --- event catalog

func payloadTo(p map[string]any) string { to, _ := p["to"].(string); return to }
func healthNotifies(p map[string]any) bool {
	to, from := payloadTo(p), ""
	from, _ = p["from"].(string)
	return to == "blocked" || to == "down" || (to == "healthy" && (from == "blocked" || from == "down"))
}
func previousNotifies(p map[string]any) bool {
	from, _ := p["from"].(string)
	return payloadTo(p) == "works" && from == "fails"
}

var Events = events.ForModule(modName,
	events.Type{Name: "server.ai_check_completed", Description: "An endpoint's AI service check completed."},
	events.Type{Name: "server.ai_history_pruned", Description: "Expired AI check history and reputation cache were removed."},
	events.Type{Name: "template.created", Description: "A template was created."},
	events.Type{Name: "template.version_published", Description: "A template version was published (version, warnings)."},
	events.Type{Name: "template.default_version_changed", Description: "The default version of a template changed."},
	events.Type{Name: "template.archived", Description: "A template was archived."},
	events.Type{Name: "template.unarchived", Description: "A template was brought back from the archive."},
	events.Type{Name: "template.deleted", Description: "A template that never built a server was deleted."},
	events.Type{Name: "template.agent_session_opened", Notify: true, Emoji: "🤖", Description: "A draft was handed to an agent: anyone holding the prompt can edit it until the session ends."},
	events.Type{Name: "template.draft_saved", Description: "A template draft was saved."},
	events.Type{Name: "template.draft_discarded", Description: "A template draft was discarded."},
	events.Type{Name: "template.changed", Description: "A template's name, slug or description changed."},
	events.Type{Name: "template.draft_validated", Description: "A template draft was validated."},
	events.Type{Name: "template.agent_session_closed", Description: "An agent session ended (expired, revoked, published, discarded, replaced)."},
	events.Type{Name: "server.created", Description: "A server was added and provisioning queued."},
	events.Type{Name: "server.provisioning_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "Provisioning stopped at a step."},
	events.Type{Name: "server.activated", Notify: true, Emoji: "🟢", Description: "A server passed its smoke test and is active."},
	events.Type{Name: "server.redeployed", Description: "A server was redeployed, upgraded, restored or restarted."},
	events.Type{Name: "server.redeploy_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "A redeploy, upgrade or rotation failed."},
	events.Type{Name: "server.credentials_rotated", Notify: true, Emoji: "🔑", Description: "A server's credentials were rotated."},
	events.Type{Name: "server.health_changed", Notify: true, NotifyIf: healthNotifies, Emoji: "🔴", Group: payloadTo, GroupHref: "/servers", Description: "A server's health changed: blocked, down, or back to healthy."},
	events.Type{Name: "server.still_unhealthy", Notify: true, Emoji: "🔴", Description: "Reminder every 24 h while a server is blocked or down."},
	events.Type{Name: "server.cert_expiring", Notify: true, Emoji: "🟡", Description: "A server's certificate has fewer than 14 days left (once per crossing, not daily)."},
	events.Type{Name: "server.disk_low", Notify: true, Emoji: "🟡", Description: "A server has less than 10 % disk free (once per crossing)."},
	events.Type{Name: "server.checks_paused", Description: "Checks of a server were paused."},
	events.Type{Name: "server.checks_resumed", Description: "Checks of a server were resumed."},
	events.Type{Name: "server.address_added", Description: "An additional address was added to a server."},
	events.Type{Name: "server.address_removed", Description: "An additional address was removed from a server."},
	events.Type{Name: "server.retired", Description: "A server was retired."},
	events.Type{Name: "server.retire_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "Retirement stopped at a step; the server stays out of service until retried."},
	events.Type{Name: "server.notes_changed", Description: "The notes of a server changed."},
	events.Type{Name: "server.ip_changed", Description: "A server moved to another IP of its VPS; DNS points there."},
	events.Type{Name: "server.ip_change_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "Moving a server to another IP stopped at a step."},
	events.Type{Name: "server.previous_ip_changed", Notify: true, NotifyIf: previousNotifies, Emoji: "🟢", Variant: payloadTo, Description: "A previous IP of a server started or stopped working from home; notifies when one that failed works again."},
	events.Type{Name: "server.previous_ip_forgotten", Description: "A previous IP of a server is no longer tested."},
	events.Type{Name: "server.rollout_started", Description: "A rolling upgrade started."},
	events.Type{Name: "server.rollout_finished", Description: "A rolling upgrade finished, stopped or was cancelled."},
	events.Type{Name: "health.home_offline", Description: "Home has no internet: server verdicts are on hold."},
	events.Type{Name: "health.foreign_unreachable", Notify: true, Emoji: "🟡", Description: "Foreign internet is unreachable from home: server verdicts are on hold."},
	events.Type{Name: "health.home_recovered", Notify: true, Emoji: "🟢", Description: "Home's connectivity is back."},
)
