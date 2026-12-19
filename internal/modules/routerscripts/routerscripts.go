// Package routerscripts hosts RouterOS setup scripts in versions and fills
// them in for new routers (docs/modules/router-scripts.md). Wiring only;
// cross-module access goes through subscriptions and routing ports (ADR 0002).
package routerscripts

import (
	"context"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/agent"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/migrations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/pages"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type Ports struct {
	Links   subscriptions.LinkIssuer
	Routers routing.RouterRegistrar
}

type Module struct {
	Now         func() time.Time
	Scripts     *scripts.Service
	Generations *generations.Service
	Agent       *agent.Service
	ports       Ports
	deps        module.Deps
}

func New(p Ports) *Module { return &Module{Now: time.Now, ports: p} }

const modName = "routerscripts"

func (*Module) Name() string              { return modName }
func (*Module) Migrations() fs.FS         { return migrations.FS }
func (*Module) EventTypes() []events.Type { return Events }
func (*Module) Messages() i18n.Messages   { return i18n.Merge(messages, params.Messages()) }
func (*Module) SubjectTypes() []string    { return []string{"router_script", "generation"} }
func (m *Module) clock() time.Time        { return m.Now() }

func (m *Module) ownership() auth.Ownership {
	return auth.Ownership{
		DB: m.deps.DB, Events: m.deps.Events, Now: m.clock,
		Subscriber: "routerscripts.handover", EventType: "routerscript.handed_over",
		Tables: []auth.OwnedTable{{Table: "rscripts_generations", Kind: "generations", Subject: "generation"}},
	}
}

func (m *Module) Init(d module.Deps) error {
	m.deps = d
	m.Scripts = scripts.NewService(scripts.Deps{DB: d.DB, Events: d.Events, Now: m.clock, Log: d.Log})
	m.Generations = generations.NewService(generations.Deps{
		DB: d.DB, Vault: d.Vault, Events: d.Events, SSH: d.SSH, Tailnet: d.Tailnet, Scripts: m.Scripts,
		Links: m.ports.Links, Routers: m.ports.Routers, I18n: d.I18n, BaseURL: d.Cfg.BaseURL, Now: m.clock, Log: d.Log,
	})
	m.Agent = agent.New(agent.Deps{
		DB: d.DB, Events: d.Events, Vault: d.Vault, Scripts: m.Scripts, I18n: d.I18n, Log: d.Log, BaseURL: d.Cfg.BaseURL.String(), Now: m.clock,
	})
	m.Scripts.DraftEnded = m.Agent.CloseForTarget
	return nil
}

func (m *Module) Routes(r web.Routes) {
	m.Generations.Register(r.Public)
	m.Agent.Routes(r.Public)
	pages.Register(r, pages.Deps{Scripts: m.Scripts, Generations: m.Generations, Agent: m.Agent, DB: m.deps.DB, Now: m.clock})
}

func (m *Module) JobTypes() []jobs.Type {
	return append(m.Generations.JobTypes(), m.Agent.JobTypes()...)
}
func (m *Module) Schedules() []jobs.Schedule {
	return append(m.Generations.Schedules(), m.Agent.Schedule())
}
func (m *Module) Subscribers() []events.Subscriber {
	return []events.Subscriber{m.ownership().HandOverSubscriber()}
}
func (m *Module) OwnedSubjects(ctx context.Context, member int64) ([]events.Subject, error) {
	return m.ownership().OwnedSubjects(ctx, member)
}
func (m *Module) Owner(ctx context.Context, s events.Subject) (int64, bool, error) {
	return m.ownership().Owner(ctx, s)
}
func (*Module) Nav() []ui.NavItem {
	return []ui.NavItem{{Group: "routerscripts", Area: access.RouterScripts, Label: "rscripts.nav", Href: pages.ListPath, Order: 10, GoKey: "p"}}
}

func (m *Module) Search(ctx context.Context, w access.Who, q string, limit int) ([]ui.SearchHit, error) {
	q, scope := strings.ToLower(strings.TrimSpace(q)), w.Scope(access.RouterScripts)
	rows, err := m.Scripts.List(ctx, scope, false)
	if err != nil {
		return nil, err
	}
	var out []ui.SearchHit
	for _, r := range rows {
		if q != "" && !strings.Contains(strings.ToLower(r.Name), q) && !strings.Contains(r.Slug, q) {
			continue
		}
		meta := i18n.N(ctx, "rscripts.search", int64(r.Generations), i18n.Args{"version": r.Current})
		if r.Current == 0 {
			meta = i18n.N(ctx, "rscripts.search.none", int64(r.Generations))
		}
		out = append(out, ui.SearchHit{Area: access.RouterScripts, Label: r.Name, Href: pages.ScriptHref(r.ID), Meta: meta})
		if r.Current > 0 {
			out = append(out, ui.SearchHit{Area: access.RouterScripts, Label: i18n.T(ctx, "rscripts.search.generate", i18n.Args{"name": r.Name}),
				Href: pages.GenerateHref(r.ID), Meta: i18n.T(ctx, "rscripts.search.action")})
		}
		if len(out) >= limit {
			return out[:limit], nil
		}
	}
	gens, err := m.Generations.Search(ctx, scope, q, limit-len(out))
	if err != nil {
		return nil, err
	}
	for _, g := range gens {
		out = append(out, ui.SearchHit{Area: access.RouterScripts, Label: g.RouterName, Href: pages.GenerationHref(g.ID),
			Meta: i18n.T(ctx, "rscripts.search.generation", i18n.Args{"script": g.Script, "version": g.Version})})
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
		if typ == "router_script" {
			if s, err := store.GetScript(ctx, m.deps.DB.R, n); err == nil {
				out[id] = ui.SubjectRef{Label: s.Name, Href: pages.ScriptHref(n)}
			}
		} else if typ == "generation" {
			if g, err := store.GetGeneration(ctx, m.deps.DB.R, n, access.All); err == nil {
				label := g.RouterName
				if s, err := store.GetScript(ctx, m.deps.DB.R, g.ScriptID); err == nil {
					label += " · " + s.Name + " v" + strconv.Itoa(g.Version)
				}
				out[id] = ui.SubjectRef{Label: label, Href: pages.GenerationHref(n)}
			}
		}
	}
	return out, nil
}

var (
	_ module.Module             = (*Module)(nil)
	_ module.Initializer        = (*Module)(nil)
	_ module.EventDeclarer      = (*Module)(nil)
	_ module.MessagesDeclarer   = (*Module)(nil)
	_ module.RouteDeclarer      = (*Module)(nil)
	_ module.NavDeclarer        = (*Module)(nil)
	_ module.Searcher           = (*Module)(nil)
	_ module.SubjectNamer       = (*Module)(nil)
	_ module.SubjectOwner       = (*Module)(nil)
	_ module.SubscriberDeclarer = (*Module)(nil)
	_ module.JobDeclarer        = (*Module)(nil)
)
