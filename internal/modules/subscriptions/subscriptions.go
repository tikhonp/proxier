// Package subscriptions gives people and devices access to servers:
// subscriptions (ordered sets of servers) and the links that serve them.
// The module talks to servers only through its ports (ADR 0002).
package subscriptions

import (
	"context"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/alerts"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/fetch"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/migrations"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/pages"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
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

const modName = "subscriptions"

var Events = events.ForModule(modName,
	events.Type{Name: "subscription.created", Description: "A subscription was created."},
	events.Type{Name: "subscription.updated", Description: "A subscription's settings changed (changes)."},
	events.Type{Name: "subscription.deleted", Description: "A subscription with no non-deleted links was deleted."},
	events.Type{Name: "subscription.servers_changed", Description: "Servers were added to a subscription, removed or reordered."},
	events.Type{Name: "subscription.all_unhealthy", Notify: true, Emoji: "🟡", Description: "Hiding unhealthy servers would have left a subscription empty, so every server is served."},
	events.Type{Name: "subscription.handed_over", Description: "A removed member's subscriptions and links went to their heir (subject: the removed member)."},
	events.Type{Name: "link.created", Description: "A link was created."},
	events.Type{Name: "link.disabled", Description: "A link was disabled: it serves its stub entry."},
	events.Type{Name: "link.enabled", Description: "A disabled link was enabled again."},
	events.Type{Name: "link.token_regenerated", Description: "A link got a new URL; the old one answers 404."},
	events.Type{Name: "link.deleted", Description: "A link was deleted; it serves “Link removed” until its tombstone ends."},
	events.Type{Name: "link.subscription_changed", Description: "A link was moved to another subscription."},
	events.Type{Name: "link.expiry_changed", Description: "A link's expiry was set, changed or cleared."},
	events.Type{Name: "link.changed", Description: "A link's name, note, language, format or alert limits changed."},
	events.Type{Name: "link.expiring_soon", Notify: true, Emoji: "⏳", Description: "A link expires soon."},
	events.Type{Name: "link.expired", Notify: true, Emoji: "⏳", Description: "A link expired and serves its stub entry."},
	events.Type{Name: "link.shared_suspected", Notify: true, Emoji: "🟡", Description: "A link was fetched from more networks or apps than one person's devices explain."},
	events.Type{Name: "link.cut_off", Description: "A link was cut off: disabled, and its servers rotated."},
)

type Ports struct {
	Catalog servers.EndpointCatalog
	Rotator servers.Rotator
}

type Module struct {
	Now    func() time.Time
	Subs   *subs.Service
	Links  *links.Service
	Fetch  *fetch.Service
	Alerts *alerts.Service
	ports  Ports
	deps   module.Deps
	own    auth.Ownership
}

func New(p Ports) *Module                            { return &Module{Now: time.Now, ports: p} }
func (*Module) Name() string                         { return modName }
func (*Module) Migrations() fs.FS                    { return migrations.FS }
func (*Module) EventTypes() []events.Type            { return Events }
func (*Module) SettingsSections() []settings.Section { return []settings.Section{conf.Section} }
func (*Module) Messages() i18n.Messages              { return i18n.Merge(messages, output.Messages) }
func (*Module) SubjectTypes() []string               { return []string{"subscription", "link"} }
func (m *Module) JobTypes() []jobs.Type {
	return append([]jobs.Type{m.Links.JobType()}, m.Alerts.JobTypes()...)
}
func (m *Module) Schedules() []jobs.Schedule {
	return append([]jobs.Schedule{m.Links.Schedule()}, m.Alerts.Schedules()...)
}
func (*Module) SettingsPages() []ui.SettingsPage {
	return []ui.SettingsPage{{Slug: "subscriptions", Area: access.Settings, Title: "settings.subscriptions", Order: 36}}
}

func (m *Module) Init(d module.Deps) error {
	m.deps = d
	now := func() time.Time { return m.Now() }
	m.Subs = subs.New(subs.Deps{DB: d.DB, Events: d.Events, Settings: d.Settings, I18n: d.I18n, Catalog: m.ports.Catalog, Now: now, Log: d.Log})
	m.Links = links.NewService(links.Deps{
		DB: d.DB, Vault: d.Vault, Events: d.Events, Settings: d.Settings, I18n: d.I18n, Subs: m.Subs, Now: now,
		BaseURL: d.Cfg.BaseURL, Log: d.Log, Jobs: d.Jobs, Rotator: m.ports.Rotator,
	})
	m.Alerts = alerts.New(alerts.Deps{DB: d.DB, Events: d.Events, Settings: d.Settings, Jobs: d.Jobs, Now: now, Log: d.Log})
	m.Fetch = fetch.New(fetch.Deps{Links: m.Links, DB: d.DB, Events: d.Events, Alerts: m.Alerts, Log: d.Log, Now: now})
	m.own = auth.Ownership{
		DB: d.DB, Events: d.Events, Now: now, Subscriber: "subscriptions.handover", EventType: "subscription.handed_over",
		Tables: []auth.OwnedTable{
			{Table: "subs_subscriptions", Kind: "subscriptions", Subject: "subscription"},
			{Table: "subs_links", Kind: "links", Subject: "link"},
		},
	}
	return nil
}

func (m *Module) Subscribers() []events.Subscriber {
	out := []events.Subscriber{m.Subs.Subscriber(), m.own.HandOverSubscriber()}
	if m.ports.Rotator != nil {
		out = append(out, m.Links.CutOffSubscriber())
	}
	return out
}

func (m *Module) pageDeps() pages.Deps {
	return pages.Deps{Subs: m.Subs, Links: m.Links, Alerts: m.Alerts, DB: m.deps.DB, Settings: m.deps.Settings, Now: func() time.Time { return m.Now() }}
}

func (m *Module) Routes(r web.Routes) {
	m.Fetch.Register(r.Public)
	pages.Register(r, m.pageDeps())
}

func (*Module) Nav() []ui.NavItem {
	return []ui.NavItem{
		{Group: "subscriptions", Area: access.Subscriptions, Label: "subs.nav", Href: "/subscriptions", GoKey: "u", Order: 10},
		{Group: "subscriptions", Area: access.Subscriptions, Label: "links.nav", Href: "/links", GoKey: "l", Order: 20},
	}
}

func (m *Module) Dashboard(ctx context.Context, w access.Who) ([]ui.DashboardArea, error) {
	area, err := pages.Dashboard(ctx, m.pageDeps(), w)
	if err != nil || area == nil {
		return nil, err
	}
	return []ui.DashboardArea{*area}, nil
}

type usage struct{ m *Module }

func (m *Module) Usage() servers.UsageReader { return usage{m} }
func (u usage) Usage(ctx context.Context, serverID int64) ([]string, int, error) {
	return u.m.Subs.Usage(ctx, serverID)
}

func (m *Module) OwnedSubjects(ctx context.Context, member int64) ([]events.Subject, error) {
	return m.own.OwnedSubjects(ctx, member)
}
func (m *Module) Owner(ctx context.Context, s events.Subject) (int64, bool, error) {
	return m.own.Owner(ctx, s)
}

func (m *Module) Search(ctx context.Context, w access.Who, q string, limit int) ([]ui.SearchHit, error) {
	q, scope := strings.ToLower(strings.TrimSpace(q)), w.Scope(access.Subscriptions)
	rows, err := m.Subs.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	var out []ui.SearchHit
	for _, r := range rows {
		if q != "" && !strings.Contains(strings.ToLower(r.Name), q) && !strings.Contains(strings.ToLower(r.Title), q) {
			continue
		}
		out = append(out, ui.SearchHit{Area: access.Subscriptions, Label: r.Name, Meta: i18n.N(ctx, "subs.search", int64(len(r.Members))), Href: "/subscriptions/" + strconv.FormatInt(r.ID, 10)})
		if len(out) == limit {
			return out, nil
		}
	}
	list, err := m.Links.List(ctx, scope, links.Filter{Name: q})
	if err != nil {
		return nil, err
	}
	for _, l := range list {
		out = append(out, ui.SearchHit{
			Area: access.Subscriptions, Label: l.Name, Href: "/links/" + strconv.FormatInt(l.ID, 10),
			Meta: i18n.T(ctx, "links.search", i18n.Args{"subscription": l.Subscription, "status": i18n.T(ctx, "links.status."+l.Status(m.Now()))}),
		})
		if len(out) == limit {
			break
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
		if typ == "subscription" {
			if s, err := m.Subs.Get(ctx, n, access.All); err == nil {
				out[id] = ui.SubjectRef{Label: s.Name, Href: "/subscriptions/" + id}
			}
		} else if typ == "link" {
			if l, err := m.Links.Get(ctx, n, access.All); err == nil {
				out[id] = ui.SubjectRef{Label: l.Name, Href: "/links/" + id}
			}
		}
	}
	return out, nil
}

func (m *Module) RenderNotification(ctx context.Context, e events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	if e.Type != "link.expiring_soon" && e.Type != "link.expired" && e.Type != "link.shared_suspected" {
		return notify.Message{}, false, nil
	}
	id, ok := e.Subject.Int64()
	if !ok {
		return notify.Message{}, false, nil
	}
	l, err := m.Links.Get(ctx, id, access.All)
	if err != nil {
		return notify.Message{}, false, nil
	}
	args := i18n.Args{"subject": l.Name}
	if e.Type == "link.shared_suspected" {
		args["networks"] = loc.N("alerts.n_networks", int64(events.Int(e.Payload, "networks")))
		args["apps"] = loc.N("alerts.n_apps", int64(events.Int(e.Payload, "apps")))
	} else {
		text, _ := e.Payload["expiry"].(string)
		expires, err := time.Parse(db.TimeLayout, text)
		if err != nil {
			return notify.Message{}, false, nil
		}
		args["date"] = loc.ShortDate(expires.Add(-time.Second))
	}
	key := "notify." + e.Type
	return notify.Message{Title: loc.T(key, args), Body: loc.T(key+".body", args)}, true, nil
}

var (
	_ module.Module               = (*Module)(nil)
	_ module.Initializer          = (*Module)(nil)
	_ module.EventDeclarer        = (*Module)(nil)
	_ module.SettingsDeclarer     = (*Module)(nil)
	_ module.MessagesDeclarer     = (*Module)(nil)
	_ module.RouteDeclarer        = (*Module)(nil)
	_ module.NavDeclarer          = (*Module)(nil)
	_ module.SubscriberDeclarer   = (*Module)(nil)
	_ module.SubjectNamer         = (*Module)(nil)
	_ module.SubjectOwner         = (*Module)(nil)
	_ module.Searcher             = (*Module)(nil)
	_ module.JobDeclarer          = (*Module)(nil)
	_ module.DashboardDeclarer    = (*Module)(nil)
	_ module.NotificationRenderer = (*Module)(nil)
	_ module.SettingsPageDeclarer = (*Module)(nil)
)
