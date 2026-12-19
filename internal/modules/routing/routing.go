// Package routing decides which domains go through the VPN and keeps routers
// and Shadowrocket configs in sync (ADR 0002: talks to servers only via Ports).
package routing

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery/cdp"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/migrations"
	"github.com/tikhonp/proxier/internal/modules/routing/mtvpn"
	"github.com/tikhonp/proxier/internal/modules/routing/pages"
	"github.com/tikhonp/proxier/internal/modules/routing/refresh"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	sragent "github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	modName            = "routing"
	JobPrune           = "routing.prune"
	RegistrarBy        = "routerscripts"
	interactiveRequest = 15 * time.Second
	jobRequest         = 30 * time.Second
)

type FieldErrors = store.FieldErrors

var (
	ErrRouterNotFound  = errors.New("routing: no such router")
	DefaultAddressList = routeros.Defaults.List
	DefaultForwarder   = routeros.Defaults.Forwarder

	Events = events.ForModule(modName,
		events.Type{Name: "routing.service_added", Description: "A service was added."},
		events.Type{Name: "routing.service_updated", Description: "A service's source, name, tag, description or domains changed."},
		events.Type{Name: "routing.service_removed", Description: "A service in no routing list was removed."},
		events.Type{Name: "routing.snapshot_accepted", Description: "A service's new snapshot was accepted (the daily digest carries it)."},
		events.Type{Name: "routing.snapshot_rejected", Notify: true, Emoji: "🟡", Description: "A refresh's snapshot was held back by a safety check.",
			NotifyIf: func(p map[string]any) bool { return !events.Bool(p, "in_round") }},
		events.Type{Name: "routing.snapshot_dismissed", Description: "A held-back snapshot was dismissed."},
		events.Type{Name: "routing.refresh_failing", Notify: true, Emoji: "🔴", Description: "A service's refresh failed three times in a row."},
		events.Type{Name: "routing.refresh_digest", Notify: true, Emoji: "📋", Description: "The daily refresh round's summary, when it has news.",
			NotifyIf: func(p map[string]any) bool {
				return events.Int(p, "changed")+events.Int(p, "rejected")+events.Int(p, "failing") > 0
			}},
		events.Type{Name: "routing.catalog_refreshed", Description: "The catalog was refreshed."},
		events.Type{Name: "routing.catalog_refresh_failed", Notify: true, Emoji: "🔴", Description: "A catalog source has failed to refresh for three days."},
		events.Type{Name: "routing.list_created", Description: "A routing list was created."},
		events.Type{Name: "routing.list_updated", Description: "A routing list's services, order, name, description or default changed.", Variant: lists.Change},
		events.Type{Name: "routing.list_deleted", Description: "A routing list was deleted."},
		events.Type{Name: "routing.list_refused_server_hostname", Description: "A change was refused: it would route a server's own hostname."},
		events.Type{Name: "routing.shadowrocket_created", Description: "A Shadowrocket config was created."},
		events.Type{Name: "routing.shadowrocket_updated", Description: "A Shadowrocket config changed."},
		events.Type{Name: "routing.shadowrocket_deleted", Description: "A Shadowrocket config was deleted."},
		events.Type{Name: "routing.shadowrocket_agent_session_opened", Notify: true, Emoji: "🤖", Description: "A config's base config was handed to an agent: anyone holding the prompt can change it until the session ends."},
		events.Type{Name: "routing.shadowrocket_agent_session_closed", Description: "An agent session on a base config ended (expired, revoked, replaced)."},
		events.Type{Name: "routing.router_added", Description: "A router was added."},
		events.Type{Name: "routing.router_updated", Description: "A router's name, connection, names or list changed."},
		events.Type{Name: "routing.router_connected", Description: "A router connected for the first time."},
		events.Type{Name: "routing.router_synced", Description: "A router was synced."},
		events.Type{Name: "routing.router_sync_failed", Notify: true, Emoji: "🔴", Description: "A router sync gave up.",
			NotifyIf: func(p map[string]any) bool { return events.Bool(p, "final") }},
		events.Type{Name: "routing.router_recovered", Notify: true, Emoji: "🟢", Description: "A router synced again after a notified failure.",
			NotifyIf: func(p map[string]any) bool { return events.Bool(p, "notified") }},
		events.Type{Name: "routing.router_paused", Description: "A router was paused: no syncs."},
		events.Type{Name: "routing.router_resumed", Description: "A paused router was resumed."},
		events.Type{Name: "routing.router_removed", Description: "A router was removed."},
		events.Type{Name: "routing.drift_detected", Notify: true, Emoji: "🟡", Description: "A router's entries differ from what Proxier installed.",
			NotifyIf: func(p map[string]any) bool { return !events.Bool(p, "repair") }},
		events.Type{Name: "routing.unmanaged_tags_found", Notify: true, Emoji: "🟡", Description: "A router has tags Proxier never installed."},
		events.Type{Name: "routing.unmanaged_tag_ignored", Description: "An unmanaged tag was ignored, or no longer ignored."},
		events.Type{Name: "routing.discovery_completed", Description: "A discovery run finished."},
		events.Type{Name: "routing.discovery_failed", Description: "A discovery run failed."},
		events.Type{Name: "routing.handed_over", Description: "A removed member's lists, routers, Shadowrocket configs, custom services, imports and discovery runs went to their heir (subject: the removed member)."},
	)

	ownedTables = []auth.OwnedTable{
		{Table: "routing_lists", Kind: "lists", Subject: "routing_list"},
		{Table: "routing_routers", Kind: "routers", Subject: "router"},
		{Table: "routing_shadowrocket", Kind: "shadowrocket", Subject: "shadowrocket"},
		{Table: "routing_services", Kind: "services", Subject: "service"},
		{Table: "routing_imports", Kind: "imports"},
		{Table: "routing_discovery_runs", Kind: "discovery", Subject: "discovery"},
	}
)

type Ports struct {
	Hostnames servers.ServerHostnames
	Catalog   servers.EndpointCatalog
	Dialer    servers.ProxyDialer
}

type Module struct {
	Now               func() time.Time
	Endpoints         sources.Endpoints
	Marker            change.Marker
	Services          *services.Service
	Lists             *lists.Service
	Refresh           *refresh.Service
	Catalog           *catalog.Service
	Shadowrocket      *shadowrocket.Service
	ShadowrocketAgent *sragent.Service
	Import            *mtvpn.Service
	Routers           *routers.Service
	Discovery         *discovery.Service
	Browser           discovery.Browser
	ChromiumPeer      string

	ports Ports
	deps  module.Deps
}

func New(p Ports) *Module {
	return &Module{Now: time.Now, Endpoints: sources.Production(), Marker: change.None{}, ports: p}
}

func (*Module) Name() string                         { return modName }
func (*Module) Migrations() fs.FS                    { return migrations.FS }
func (*Module) EventTypes() []events.Type            { return Events }
func (*Module) SettingsSections() []settings.Section { return []settings.Section{conf.Section} }
func (*Module) Messages() i18n.Messages              { return messages }
func (*Module) SubjectTypes() []string {
	return []string{"service", "routing_list", "routing", "shadowrocket", "router", "discovery"}
}
func (*Module) SettingsPages() []ui.SettingsPage {
	return []ui.SettingsPage{{Slug: "routing", Area: access.Settings, Title: "settings.routing", Order: 38}}
}

func (*Module) Nav() []ui.NavItem {
	return []ui.NavItem{
		{Group: "routing", Area: access.Routing, Label: "lists.nav", Href: "/routing/lists", Order: 10, GoKey: "i"},
		{Group: "routing", Area: access.Routing, Label: "services.nav", Href: "/routing/services", Order: 20, GoKey: "v"},
		{Group: "routing", Area: access.Routing, Label: "catalog.nav", Href: "/routing/search", Order: 30, GoKey: "c"},
		{Group: "routing", Area: access.Routing, Label: "discovery.nav", Href: "/routing/discover", Order: 40, GoKey: "o"},
		{Group: "routing", Area: access.Routing, Label: "routers.nav", Href: "/routing/routers", Order: 50, GoKey: "r"},
		{Group: "routing", Area: access.Routing, Label: "shadowrocket.nav", Href: "/routing/shadowrocket", Order: 60, GoKey: "h"},
	}
}

func (m *Module) Init(d module.Deps) error {
	m.deps = d
	now := func() time.Time { return m.Now() }
	iFetch, jFetch := &sources.Fetcher{Timeout: interactiveRequest}, &sources.Fetcher{Timeout: jobRequest}
	iRes, jRes := &sources.Resolver{Endpoints: m.Endpoints, Fetch: iFetch}, &sources.Resolver{Endpoints: m.Endpoints, Fetch: jFetch}

	m.Services = services.New(services.Deps{
		DB: d.DB, Events: d.Events, Resolver: iRes, Marker: m, Now: now, Log: d.Log,
		Check: func(ctx context.Context, tx *sqlx.Tx, id int64, set snapshot.Set) error {
			return m.Lists.CheckService(ctx, tx, id, set)
		},
		Refused: func(ctx context.Context, err error, actor string) { m.Lists.Refused(ctx, err, actor) },
	})
	m.Lists = lists.New(lists.Deps{DB: d.DB, Events: d.Events, Services: m.Services, Hostnames: m.ports.Hostnames, Marker: m, Now: now, Log: d.Log})
	m.Refresh = refresh.New(refresh.Deps{DB: d.DB, Events: d.Events, Settings: d.Settings, Jobs: d.Jobs, Services: m.Services, Lists: m.Lists, Resolver: jRes, Marker: m, Now: now, Log: d.Log})
	m.Catalog = catalog.New(catalog.Deps{DB: d.DB, Events: d.Events, Settings: d.Settings, Jobs: d.Jobs, Services: m.Services, Lists: m.Lists, Fetch: jFetch, Endpoints: m.Endpoints, Now: now, Log: d.Log})
	m.Shadowrocket = shadowrocket.NewService(shadowrocket.Deps{DB: d.DB, Vault: d.Vault, Events: d.Events, Lists: m.Lists, Fetch: iFetch, BaseURL: d.Cfg.BaseURL, Now: now, Log: d.Log})
	m.ShadowrocketAgent = sragent.New(sragent.Deps{DB: d.DB, Events: d.Events, Vault: d.Vault, Shadowrocket: m.Shadowrocket, BaseURL: d.Cfg.BaseURL.String(), Now: now, Log: d.Log})
	m.Import = mtvpn.New(mtvpn.Deps{DB: d.DB, Events: d.Events, Jobs: d.Jobs, Services: m.Services, Lists: m.Lists, Shadowrocket: m.Shadowrocket, Resolver: jRes, Fetch: iFetch, Now: now, Log: d.Log})
	m.Routers = routers.New(routers.Deps{DB: d.DB, Events: d.Events, Settings: d.Settings, Jobs: d.Jobs, SSH: d.SSH, Tailnet: d.Tailnet, Lists: m.Lists, Services: m.Services, Catalog: m.Catalog, Now: now, Log: d.Log})
	m.Marker = m.Routers.Marker()
	if m.Browser == nil && d.Cfg.ChromiumURL != "" {
		b, err := cdp.New(d.Cfg.ChromiumURL)
		if err != nil {
			return err
		}
		m.Browser = b
		if m.ChromiumPeer == "" {
			m.ChromiumPeer = b.Peer()
		}
	}
	m.Discovery = discovery.New(discovery.Deps{
		DB: d.DB, Events: d.Events, Jobs: d.Jobs, Catalog: m.Catalog, Services: m.Services, Lists: m.Lists,
		Browser: m.Browser, Servers: m.ports.Catalog, Dialer: m.ports.Dialer, Peer: m.ChromiumPeer, DataDir: d.Cfg.DataDir, Now: now, Log: d.Log,
	})
	return nil
}

func (m *Module) JobTypes() []jobs.Type {
	out := append(m.Refresh.JobTypes(), m.Catalog.JobTypes()...)
	out = append(out, m.Import.JobTypes()...)
	out = append(out, m.ShadowrocketAgent.JobTypes()...)
	out = append(out, m.Routers.JobTypes()...)
	out = append(out, m.Discovery.JobTypes()...)
	return append(out, jobs.MaintenanceJob(JobPrune, jobs.Step{Name: "prune", Run: func(ctx context.Context, r *jobs.Run) error { return m.Prune(ctx, r.Log()) }}))
}

func (m *Module) Schedules() []jobs.Schedule {
	out := append(m.Refresh.Schedules(), m.Catalog.Schedules()...)
	out = append(out, m.ShadowrocketAgent.Schedule())
	out = append(out, m.Routers.Schedules()...)
	return append(out, jobs.Schedule{Name: JobPrune, At: "05:10", Request: func(context.Context) (jobs.Request, error) {
		return jobs.Request{Type: JobPrune, CoalescingKey: "prune"}, nil
	}})
}

func (m *Module) Prune(ctx context.Context, log *jobs.Logger) error {
	snaps, err := m.Services.Prune(ctx)
	if err != nil {
		return err
	}
	fetches, err := m.Shadowrocket.Prune(ctx)
	if err != nil {
		return err
	}
	imports, err := m.Import.Prune(ctx)
	if err != nil {
		return err
	}
	syncs, tests, err := m.Routers.Prune(ctx)
	if err != nil {
		return err
	}
	runs, err := m.Discovery.Prune(ctx)
	if err != nil {
		return err
	}
	if log != nil {
		log.Info("%d snapshots, %d Shadowrocket fetches, %d imports, %d router syncs, %d connection tests, %d discovery runs deleted",
			snaps, fetches, imports, syncs, tests, runs)
	}
	return m.Catalog.Prune(ctx)
}

func (m *Module) Mark(ctx context.Context, tx *sqlx.Tx, c change.Change) error {
	return m.Marker.Mark(ctx, tx, c)
}

func (m *Module) Routes(r web.Routes) {
	pages.Register(r, m.pageDeps())
	m.Shadowrocket.Register(r.Public)
	m.ShadowrocketAgent.Routes(r.Public)
}

func (m *Module) pageDeps() pages.Deps {
	return pages.Deps{
		Services: m.Services, Lists: m.Lists, Refresh: m.Refresh, Catalog: m.Catalog, Jobs: m.deps.Jobs, Settings: m.deps.Settings,
		Shadowrocket: m.Shadowrocket, ShadowrocketAgent: m.ShadowrocketAgent, Import: m.Import, Routers: m.Routers, SSH: m.deps.SSH,
		Discovery: m.Discovery, DB: m.deps.DB, Now: func() time.Time { return m.Now() },
	}
}

func (m *Module) Dashboard(ctx context.Context, w access.Who) ([]ui.DashboardArea, error) {
	v, err := pages.Dashboard(ctx, m.pageDeps(), w)
	if err != nil || v == nil {
		return nil, err
	}
	return []ui.DashboardArea{{
		Area: access.Routing, Order: 40, Title: i18n.T(ctx, "routers.dash.title"), Note: v.InSync,
		ActionHref: "/routing/routers", ActionLabel: i18n.T(ctx, "routers.dash.all"), Body: pages.DashboardRouting(*v),
	}}, nil
}

func (m *Module) Integrations(ctx context.Context) []ui.IntegrationRow {
	state, detail := m.Discovery.Chromium(ctx)
	return []ui.IntegrationRow{{
		Name: i18n.T(ctx, "discovery.integration"), Href: "/routing/discover", On: state == discovery.ChromiumConnected,
		State: i18n.T(ctx, "discovery.chromium."+state, i18n.Args{"detail": detail}),
	}}
}

func (m *Module) Guard() servers.RoutingGuard { return guard{m} }

type guard struct{ m *Module }

func (g guard) Covering(ctx context.Context, hostnames []string) ([]servers.RoutedName, error) {
	if g.m.Lists == nil {
		return nil, nil
	}
	return g.m.Lists.Covering(ctx, hostnames)
}

func (m *Module) ownership() auth.Ownership {
	return auth.Ownership{DB: m.deps.DB, Events: m.deps.Events, Now: m.Now, Subscriber: "routing.handover", EventType: "routing.handed_over", Tables: ownedTables}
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

func (m *Module) Search(ctx context.Context, w access.Who, q string, limit int) ([]ui.SearchHit, error) {
	q, scope := strings.ToLower(strings.TrimSpace(q)), w.Scope(access.Routing)
	var out []ui.SearchHit
	add := func(label, prefix string, id int64, meta string) bool {
		out = append(out, ui.SearchHit{Area: access.Routing, Label: label, Href: prefix + strconv.FormatInt(id, 10), Meta: meta})
		return len(out) == limit
	}
	matches := func(fields ...string) bool {
		if q == "" {
			return true
		}
		for _, f := range fields {
			if strings.Contains(strings.ToLower(f), q) {
				return true
			}
		}
		return false
	}
	all, err := m.Lists.All(ctx, scope)
	if err != nil {
		return nil, err
	}
	for _, l := range all {
		if matches(l.Name) {
			n, err := m.Lists.Size(ctx, l.ID)
			if err != nil {
				return nil, err
			}
			if add(l.Name, "/routing/lists/", l.ID, i18n.N(ctx, "lists.search", int64(n))) {
				return out, nil
			}
		}
	}
	rows, err := m.Services.List(ctx, scope, services.Filter{})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if matches(r.Tag, r.Selector, r.Name) && add(r.Tag, "/routing/services/", r.ID, i18n.N(ctx, "services.search", int64(r.Count), i18n.Args{"source": string(r.Source)})) {
			return out, nil
		}
	}
	rts, err := m.Routers.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	for _, r := range rts {
		if matches(r.Name, r.Conn.Host) && add(r.Name, "/routing/routers/", r.ID, i18n.T(ctx, "routers.search", i18n.Args{"list": r.List, "status": i18n.T(ctx, "routers.status."+routers.StatusOf(r, false))})) {
			return out, nil
		}
	}
	configs, err := m.Shadowrocket.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	for _, c := range configs {
		if matches(c.Name) && add(c.Name, "/routing/shadowrocket/", c.ID, i18n.T(ctx, "shadowrocket.search", i18n.Args{"list": c.List})) {
			return out, nil
		}
	}
	return out, nil
}

var subjectTables = map[string][3]string{
	"service":      {"tag", "routing_services", "/routing/services/"},
	"shadowrocket": {"name", "routing_shadowrocket", "/routing/shadowrocket/"},
	"router":       {"name", "routing_routers", "/routing/routers/"},
	"routing_list": {"name", "routing_lists", "/routing/lists/"},
	"discovery":    {"host", "routing_discovery_runs", "/routing/discover/"},
}

func (m *Module) NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error) {
	out := map[string]ui.SubjectRef{}
	if typ == "routing" {
		for _, id := range ids {
			switch id {
			case "refresh":
				out[id] = ui.SubjectRef{Label: i18n.T(ctx, "routing.subject.refresh"), Href: "/routing/services"}
			case "catalog":
				out[id] = ui.SubjectRef{Label: i18n.T(ctx, "routing.subject.catalog"), Href: "/routing/search"}
			}
		}
		return out, nil
	}
	spec, ok := subjectTables[typ]
	if !ok {
		return out, nil
	}
	for _, id := range ids {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			continue
		}
		label, err := db.Get[string](ctx, m.deps.DB.R, `SELECT `+spec[0]+` FROM `+spec[1]+` WHERE id = ?`, n)
		if err != nil {
			continue
		}
		if typ == "discovery" {
			label = i18n.T(ctx, "discovery.subject", i18n.Args{"id": n, "host": label})
		}
		out[id] = ui.SubjectRef{Label: label, Href: spec[2] + id}
	}
	return out, nil
}

// ---- Notifications ----------------------------------------------------------

func (m *Module) RenderNotification(ctx context.Context, e events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	p := e.Payload
	switch e.Type {
	case "routing.snapshot_rejected":
		reason := loc.T("refresh.notify.reason.empty")
		if s, _ := p["reason"].(string); s == "shrink" {
			reason = loc.T("refresh.notify.reason.shrink", i18n.Args{"pct": int64(events.Int(p, "lost_pct"))})
		}
		args := i18n.Args{"subject": m.subjectName(ctx, e.Subject), "old": loc.Number(int64(events.Int(p, "old_count"))), "reason": reason}
		return notify.Message{Title: loc.T("notify.routing.snapshot_rejected", args), Body: loc.N("notify.routing.snapshot_rejected.body", int64(events.Int(p, "new_count")), args)}, true, nil
	case "routing.refresh_failing":
		args := i18n.Args{"subject": m.subjectName(ctx, e.Subject), "error": p["error"]}
		return notify.Message{Title: loc.T("notify.routing.refresh_failing", args), Body: loc.N("notify.routing.refresh_failing.body", int64(events.Int(p, "failures")), args)}, true, nil
	case "routing.refresh_digest":
		msg := notify.Message{Title: loc.T("notify.routing.refresh_digest.none")}
		if changed := int64(events.Int(p, "changed")); changed > 0 {
			msg.Title = loc.N("notify.routing.refresh_digest", changed, i18n.Args{"added": loc.Number(int64(events.Int(p, "added"))), "removed": loc.Number(int64(events.Int(p, "removed")))})
		}
		var parts []string
		for _, k := range []string{"rejected", "failing", "still_failing"} {
			if n := int64(events.Int(p, k)); n > 0 {
				parts = append(parts, loc.N("notify.routing.refresh_digest."+k, n))
			}
		}
		msg.Body = strings.Join(parts, " · ")
		return msg, true, nil
	case "routing.catalog_refresh_failed":
		source, _ := p["source"].(string)
		since := "—"
		if s, _ := p["since"].(string); s != "" {
			if t, err := time.Parse(db.TimeLayout, s); err == nil {
				since = loc.ShortDate(t)
			}
		}
		args := i18n.Args{"source": source, "error": p["error"], "since": since, "date": "—"}
		if st, err := m.Catalog.Status(ctx); err == nil {
			for _, s := range st {
				if s.Source == source && !s.RefreshedAt.IsZero() {
					args["date"] = loc.ShortDate(s.RefreshedAt)
				}
			}
		}
		bodyKey := "notify.routing.catalog_refresh_failed.body"
		if args["date"] == "—" {
			bodyKey = "notify.routing.catalog_refresh_failed.never"
		}
		return notify.Message{Title: loc.T("notify.routing.catalog_refresh_failed", args), Body: loc.T(bodyKey, args)}, true, nil
	case "routing.router_sync_failed":
		args := i18n.Args{"subject": m.subjectName(ctx, e.Subject), "step": p["step"], "error": p["error"]}
		body := loc.T("notify.routing.router_sync_failed.body", args)
		if a := int64(events.Int(p, "attempt")); a > 1 {
			body += " · " + loc.N("notify.routing.router_sync_failed.attempts", a)
		}
		return notify.Message{Title: loc.T("notify.routing.router_sync_failed", args), Body: body}, true, nil
	case "routing.router_recovered":
		args := i18n.Args{"subject": m.subjectName(ctx, e.Subject)}
		return notify.Message{Title: loc.T("notify.routing.router_recovered", args), Body: loc.N("notify.routing.router_recovered.body", int64(events.Int(p, "failures")), args)}, true, nil
	case "routing.drift_detected", "routing.unmanaged_tags_found":
		tags, _ := p["tags"].(string)
		n, k := int64(len(strings.Split(tags, ", "))), "notify."+e.Type
		args := i18n.Args{"subject": m.subjectName(ctx, e.Subject), "tags": tags}
		title := loc.T(k, args)
		if e.Type == "routing.unmanaged_tags_found" {
			title = loc.N(k, n, args)
		}
		return notify.Message{Title: title, Body: loc.N(k+".body", n, args)}, true, nil
	}
	return notify.Message{}, false, nil
}

func (m *Module) subjectName(ctx context.Context, s events.Subject) string {
	if refs, err := m.NameSubjects(ctx, s.Type, []string{s.ID}); err == nil {
		if r, ok := refs[s.ID]; ok {
			return r.Label
		}
	}
	return s.String()
}

// ---- RouterRegistrar port for routerscripts ---------------------------------

type RegistrarList struct {
	ID      int64
	Name    string
	Default bool
}
type RegisteredRouter struct {
	ID                                              int64
	Name, List, State, LastResult, LastError        string
	AwaitingUntil, ConnectedAt, LastSyncAt          time.Time
	Host, Jump, AddressList, Forwarder, KeyCommands string
}
type JumpHost struct {
	Host, User      string
	Port            int
	Tailnet, Pinned bool
}
type RouterRegistration struct {
	Name, Host, User, JumpHost, JumpUser string
	ListID                               int64
	Port, JumpPort                       int
	Tailnet                              bool
}
type RouterRegistrar interface {
	Lists(ctx context.Context, scope access.Scope) ([]RegistrarList, error)
	Routers(ctx context.Context, scope access.Scope) ([]RegisteredRouter, error)
	Router(ctx context.Context, id int64, scope access.Scope) (RegisteredRouter, error)
	JumpHosts(ctx context.Context, scope access.Scope) ([]JumpHost, error)
	Register(ctx context.Context, tx *sqlx.Tx, w access.Who, r RouterRegistration, actor string) (RegisteredRouter, error)
}

func (m *Module) RouterRegistrar() RouterRegistrar { return registrar{m} }

type registrar struct{ m *Module }

func (g registrar) Lists(ctx context.Context, scope access.Scope) ([]RegistrarList, error) {
	rows, err := store.Lists(ctx, g.m.deps.DB.R, scope)
	return store.Map(rows, func(l store.List) RegistrarList { return RegistrarList{ID: l.ID, Name: l.Name, Default: l.IsDefault} }), err
}

func (g registrar) key(ctx context.Context) string {
	line, _, _ := g.m.deps.SSH.PublicKey(ctx)
	return line
}

func (g registrar) router(r routers.Router, key string) RegisteredRouter {
	return RegisteredRouter{
		ID: r.ID, Name: r.Name, List: r.List, State: r.State, AwaitingUntil: r.AwaitingUntil, ConnectedAt: r.ConnectedAt,
		LastSyncAt: r.LastSyncAt, LastResult: r.LastResult, LastError: r.LastError,
		Host: r.Conn.Address(), Jump: r.Conn.JumpAddress(), AddressList: r.Conn.Names.List, Forwarder: r.Conn.Names.Forwarder,
		KeyCommands: routeros.KeyCommands(r.Conn.User, key),
	}
}

func (g registrar) Routers(ctx context.Context, scope access.Scope) ([]RegisteredRouter, error) {
	rows, err := g.m.Routers.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	key, out := g.key(ctx), make([]RegisteredRouter, 0, len(rows))
	for _, r := range rows {
		if r.State != routers.StateRemoving {
			out = append(out, g.router(r, key))
		}
	}
	return out, nil
}

func (g registrar) Router(ctx context.Context, id int64, scope access.Scope) (RegisteredRouter, error) {
	r, err := g.m.Routers.Get(ctx, id, scope)
	if errors.Is(err, routers.ErrNotFound) {
		return RegisteredRouter{}, ErrRouterNotFound
	}
	if err != nil {
		return RegisteredRouter{}, err
	}
	return g.router(r, g.key(ctx)), nil
}

func (g registrar) JumpHosts(ctx context.Context, scope access.Scope) ([]JumpHost, error) {
	rows, err := g.m.Routers.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	seen := map[JumpHost]bool{}
	var out []JumpHost
	for _, r := range rows {
		c := r.Conn
		if c.JumpHost == "" {
			continue
		}
		j := JumpHost{Host: c.JumpHost, Port: c.JumpPort, User: c.JumpUser, Tailnet: c.Tailnet}
		if seen[j] {
			continue
		}
		seen[j] = true
		if _, err := g.m.deps.SSH.KnownHost(ctx, c.JumpAddress()); err == nil {
			j.Pinned = true
		} else if !errors.Is(err, sshx.ErrNotFound) {
			return nil, err
		}
		out = append(out, j)
	}
	slices.SortStableFunc(out, func(a, b JumpHost) int { return cmp.Or(strings.Compare(a.Host, b.Host), cmp.Compare(a.Port, b.Port)) })
	return out, nil
}

func (g registrar) Register(ctx context.Context, tx *sqlx.Tx, w access.Who, r RouterRegistration, actor string) (RegisteredRouter, error) {
	reg, err := g.m.Routers.RegisterTx(ctx, tx, w, routers.Registration{Name: r.Name, ListID: r.ListID, Conn: routers.Connection{
		Host: r.Host, Port: r.Port, User: r.User, JumpHost: r.JumpHost, JumpPort: r.JumpPort, JumpUser: r.JumpUser, Tailnet: r.Tailnet,
	}}, RegistrarBy, actor)
	if err != nil {
		return RegisteredRouter{}, err
	}
	rt, err := g.m.Routers.GetIn(ctx, tx, reg.ID)
	if err != nil {
		return RegisteredRouter{}, err
	}
	return g.router(rt, g.key(ctx)), nil
}

var (
	_ module.Module               = (*Module)(nil)
	_ module.Initializer          = (*Module)(nil)
	_ module.EventDeclarer        = (*Module)(nil)
	_ module.SettingsDeclarer     = (*Module)(nil)
	_ module.MessagesDeclarer     = (*Module)(nil)
	_ module.RouteDeclarer        = (*Module)(nil)
	_ module.NavDeclarer          = (*Module)(nil)
	_ module.Searcher             = (*Module)(nil)
	_ module.SubjectNamer         = (*Module)(nil)
	_ module.SubjectOwner         = (*Module)(nil)
	_ module.SubscriberDeclarer   = (*Module)(nil)
	_ module.JobDeclarer          = (*Module)(nil)
	_ module.SettingsPageDeclarer = (*Module)(nil)
	_ module.NotificationRenderer = (*Module)(nil)
	_ module.IntegrationDeclarer  = (*Module)(nil)
	_ change.Marker               = (*Module)(nil)
)
