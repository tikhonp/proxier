// Package servers wires the VPS proxy servers module: templates, provisioning,
// deployments, health checks, stats, retirement, IP changes, AI checks, and agent sessions.
package servers

import (
	"cmp"
	"context"
	"io/fs"
	"slices"
	"strconv"
	"strings"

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
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	seedMarker         = "seed.vless-xhttp"
	HostnamePatternKey = conf.HostnamePatternKey
)

var Section = conf.Section

type Module struct {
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

	usage   UsageReader
	routing RoutingGuard
}

func New() *Module                { return &Module{} }
func (*Module) Name() string      { return modName }
func (*Module) Migrations() fs.FS { return migrations.FS }

func (m *Module) Init(d module.Deps) error {
	m.deps = d
	m.Store = store.New(d.DB, d.Events)
	m.Templates = templates.New(d.DB, d.Events, d.Log)
	m.CloudflareClient = cloudflare.New
	m.DNS = cloudflare.NewDriver(d.Settings, func(tok string) *cloudflare.Client { return m.CloudflareClient(tok) })
	m.Waiter = dns.NewWaiter()
	dnsFn := func() dns.Driver { return m.DNS }
	waiterFn := func() dns.Waiter { return m.Waiter }

	m.Provision = provision.New(provision.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Jobs: d.Jobs, SSH: d.SSH, Settings: d.Settings,
		Store: m.Store, Templates: m.Templates, Log: d.Log, DNS: dnsFn, Waiter: waiterFn,
		Routing: func() provision.RoutingGuard { return m.routing },
	})
	p := m.Provision
	m.Deploy = deploy.New(deploy.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Jobs: d.Jobs, SSH: d.SSH, Settings: d.Settings,
		Store: m.Store, Templates: m.Templates, Log: d.Log,
		Seams: func() deploy.Seams {
			return deploy.Seams{ProxyTest: p.ProxyTest, ProxyOptions: p.ProxyOptions, RemoteEnv: p.RemoteEnv, Attempts: p.SmokeAttempts, Gap: p.SmokeGap}
		},
	})
	m.Stats = stats.New(d.DB, d.Settings)
	m.AI = aicheck.New(aicheck.Deps{DB: d.DB, Events: d.Events, Jobs: d.Jobs, Settings: d.Settings, Vault: d.Vault})
	m.Health = health.New(health.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Jobs: d.Jobs, SSH: d.SSH, Settings: d.Settings, I18n: d.I18n,
		Stats: m.Stats, Log: d.Log,
		Setup: func(ctx context.Context, id int64) (health.Setup, error) {
			cs, err := m.Deploy.CheckSetup(ctx, id)
			return health.Setup{Server: cs.Server, Dir: cs.Dir, Checks: cs.Checks, ProxyTestURL: cs.ProxyTestURL}, err
		},
		Seams: func() health.Seams {
			return health.Seams{ProxyTest: p.ProxyTest, ProxyOptions: p.ProxyOptions, RemoteEnv: p.RemoteEnv}
		},
	})
	m.Retire = retire.New(retire.Deps{
		DB: d.DB, Events: d.Events, Jobs: d.Jobs, SSH: d.SSH, Store: m.Store, Log: d.Log,
		Setup: func(ctx context.Context, id int64) (retire.Setup, error) {
			cs, err := m.Deploy.RetirementSetup(ctx, id)
			return retire.Setup{Server: cs.Server, Dir: cs.Dir, Uninstall: cs.Uninstall}, err
		},
		DNS: dnsFn, Usage: func() retire.UsageReader { return m.usage },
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

func (*Module) EventTypes() []events.Type          { return Events }
func (m *Module) Subscribers() []events.Subscriber { return []events.Subscriber{m.Deploy.Subscriber()} }
func (m *Module) Schedules() []jobs.Schedule {
	return append(m.Health.Schedules(), m.Agent.Schedule(), m.AI.Schedule())
}
func (*Module) SettingsSections() []settings.Section {
	return []settings.Section{Section, cloudflare.Section}
}
func (*Module) SettingsPages() []ui.SettingsPage {
	return []ui.SettingsPage{{Slug: "servers", Area: access.Settings, Title: "settings.servers", Order: 35}}
}
func (*Module) Messages() i18n.Messages { return i18n.Merge(messages) }
func (*Module) SubjectTypes() []string {
	return []string{"server", "template", "location", "home", "rollout"}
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
		Store: m.Store, Templates: m.Templates, Log: m.deps.Log, Settings: m.deps.Settings, DNS: m.DNS,
		CloudflareClient: func(tok string) *cloudflare.Client { return m.CloudflareClient(tok) },
		Vault:            m.deps.Vault, Jobs: m.deps.Jobs, Provision: m.Provision, Deploy: m.Deploy, Retire: m.Retire,
		Health: m.Health, Stats: m.Stats, Agent: m.Agent, IPChange: m.IPChange, AI: m.AI,
		Usage: func() pages.UsageReader { return m.usage },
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
			out = append(out, ui.SearchHit{Area: access.Servers, Label: t.Name + " · " + t.Slug, Meta: meta, Href: "/templates/" + strconv.FormatInt(t.ID, 10)})
			if len(out) == limit {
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
		out = append(out, hit)
		if len(out) == limit {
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
