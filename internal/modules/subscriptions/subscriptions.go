// Package subscriptions gives people and devices access to servers:
// subscriptions (ordered sets of servers) and the links that serve them.
// The module talks to servers only through its ports (ADR 0002).
package subscriptions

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
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/migrations"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/pages"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/bot"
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

type FieldErrors = db.FieldErrors

var (
	ErrLinkNotFound = errors.New("subscriptions: no such link")
	Events          = events.ForModule(modName,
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
)

type (
	Ports struct {
		Catalog servers.EndpointCatalog
		Rotator servers.Rotator
	}
	Module struct {
		Now   func() time.Time
		Subs  *subs.Service
		Links *links.Service
		ports Ports
		deps  module.Deps
		own   auth.Ownership
	}
	usage              struct{ m *Module }
	issuer             struct{ m *Module }
	IssuerSubscription struct {
		ID      int64
		Name    string
		Servers int
		Formats string
	}
	IssuedLink struct {
		ID                                      int64
		Name, Subscription, State, URL, Formats string
	}
	LinkIssuer interface {
		Subscriptions(ctx context.Context, scope access.Scope) ([]IssuerSubscription, error)
		Links(ctx context.Context, scope access.Scope) ([]IssuedLink, error)
		Link(ctx context.Context, id int64, scope access.Scope) (IssuedLink, error)
		Issue(ctx context.Context, tx *sqlx.Tx, w access.Who, name string, subscriptionID int64, actor string) (IssuedLink, error)
	}
)

func New(p Ports) *Module                            { return &Module{Now: time.Now, ports: p} }
func (*Module) Name() string                         { return modName }
func (*Module) Migrations() fs.FS                    { return migrations.FS }
func (*Module) EventTypes() []events.Type            { return Events }
func (*Module) SettingsSections() []settings.Section { return []settings.Section{conf.Section} }
func (*Module) Messages() i18n.Messages              { return i18n.Merge(messages, output.Messages) }
func (*Module) SubjectTypes() []string               { return []string{"subscription", "link"} }
func (m *Module) Usage() servers.UsageReader         { return usage{m} }
func (m *Module) LinkIssuer() LinkIssuer             { return issuer{m} }
func (u usage) Usage(ctx context.Context, sid int64) ([]string, int, error) {
	return u.m.Subs.Usage(ctx, sid)
}
func (m *Module) JobTypes() []jobs.Type      { return m.Links.JobTypes() }
func (m *Module) Schedules() []jobs.Schedule { return m.Links.Schedules() }
func (m *Module) Routes(r web.Routes) {
	m.Links.RegisterPublic(r.Public)
	pages.Register(r, m.pageDeps())
}
func (m *Module) OwnedSubjects(ctx context.Context, mID int64) ([]events.Subject, error) {
	return m.own.OwnedSubjects(ctx, mID)
}
func (m *Module) Owner(ctx context.Context, s events.Subject) (int64, bool, error) {
	return m.own.Owner(ctx, s)
}
func (*Module) SettingsPages() []ui.SettingsPage {
	return []ui.SettingsPage{{Slug: "subscriptions", Area: access.Settings, Title: "settings.subscriptions", Order: 36}}
}
func (*Module) Nav() []ui.NavItem {
	return []ui.NavItem{
		{Group: "subscriptions", Area: access.Subscriptions, Label: "subs.nav", Href: "/subscriptions", GoKey: "u", Order: 10},
		{Group: "subscriptions", Area: access.Subscriptions, Label: "links.nav", Href: "/links", GoKey: "l", Order: 20},
	}
}
func (m *Module) BotCommands() []bot.Command {
	return []bot.Command{{Name: "link", Area: access.Subscriptions, Level: access.LevelOwn, Help: "links.bot.help", Run: m.botLink}}
}
func (m *Module) Init(d module.Deps) error {
	m.deps = d
	now := func() time.Time { return m.Now() }
	m.Subs = subs.New(subs.Deps{DB: d.DB, Events: d.Events, Settings: d.Settings, I18n: d.I18n, Catalog: m.ports.Catalog, Now: now, Log: d.Log})
	m.Links = links.NewService(links.Deps{DB: d.DB, Vault: d.Vault, Events: d.Events, Settings: d.Settings, I18n: d.I18n, Subs: m.Subs, Now: now, BaseURL: d.Cfg.BaseURL, Log: d.Log, Jobs: d.Jobs, Rotator: m.ports.Rotator})
	m.own = auth.Ownership{
		DB: d.DB, Events: d.Events, Now: now, Subscriber: "subscriptions.handover", EventType: "subscription.handed_over",
		Tables: []auth.OwnedTable{{Table: "subs_subscriptions", Kind: "subscriptions", Subject: "subscription"}, {Table: "subs_links", Kind: "links", Subject: "link"}},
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
	return pages.Deps{Subs: m.Subs, Links: m.Links, DB: m.deps.DB, Settings: m.deps.Settings, Now: func() time.Time { return m.Now() }}
}
func (m *Module) Dashboard(ctx context.Context, w access.Who) ([]ui.DashboardArea, error) {
	if area, err := pages.Dashboard(ctx, m.pageDeps(), w); err != nil || area == nil {
		return nil, err
	} else {
		return []ui.DashboardArea{*area}, nil
	}
}
func (m *Module) Search(ctx context.Context, w access.Who, q string, limit int) ([]ui.SearchHit, error) {
	q, scope := strings.ToLower(strings.TrimSpace(q)), w.Scope(access.Subscriptions)
	rows, err := m.Subs.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	var out []ui.SearchHit
	for _, r := range rows {
		if q == "" || strings.Contains(strings.ToLower(r.Name), q) || strings.Contains(strings.ToLower(r.Title), q) {
			if out = append(out, ui.SearchHit{Area: access.Subscriptions, Label: r.Name, Meta: i18n.N(ctx, "subs.search", int64(len(r.Members))), Href: "/subscriptions/" + strconv.FormatInt(r.ID, 10)}); len(out) == limit {
				return out, nil
			}
		}
	}
	list, err := m.Links.List(ctx, scope, links.Filter{Name: q})
	for _, l := range list {
		if out = append(out, ui.SearchHit{Area: access.Subscriptions, Label: l.Name, Href: "/links/" + strconv.FormatInt(l.ID, 10), Meta: i18n.T(ctx, "links.search", i18n.Args{"subscription": l.Subscription, "status": i18n.T(ctx, "links.status."+l.Status(m.Now()))})}); len(out) == limit {
			break
		}
	}
	return out, err
}
func (m *Module) NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error) {
	spec, ok := map[string][2]string{"subscription": {"subs_subscriptions", "/subscriptions/"}, "link": {"subs_links", "/links/"}}[typ]
	raw, out := map[int64][]string{}, map[string]ui.SubjectRef{}
	var parsed []int64
	for _, id := range ids {
		if n, err := strconv.ParseInt(id, 10, 64); ok && err == nil {
			parsed, raw[n] = append(parsed, n), append(raw[n], id)
		}
	}
	if len(parsed) == 0 {
		return out, nil
	}
	rows, err := db.SelectIn[struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
	}](ctx, m.deps.DB.R, `SELECT id, name FROM `+spec[0]+` WHERE id IN (?)`, parsed)
	for _, r := range rows {
		for _, id := range raw[r.ID] {
			out[id] = ui.SubjectRef{Label: r.Name, Href: spec[1] + id}
		}
	}
	return out, err
}
func (m *Module) RenderNotification(ctx context.Context, e events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	id, ok := e.Subject.Int64()
	if !ok || !slices.Contains([]string{"link.expiring_soon", "link.expired", "link.shared_suspected"}, e.Type) {
		return notify.Message{}, false, nil
	}
	l, err := m.Links.Get(ctx, id, access.All)
	if err != nil {
		return notify.Message{}, false, nil
	}
	args := i18n.Args{"subject": l.Name}
	if e.Type == "link.shared_suspected" {
		args["networks"], args["apps"] = loc.N("alerts.n_networks", int64(events.Int(e.Payload, "networks"))), loc.N("alerts.n_apps", int64(events.Int(e.Payload, "apps")))
	} else if text, _ := e.Payload["expiry"].(string); text == "" {
		return notify.Message{}, false, nil
	} else if expires, err := time.Parse(db.TimeLayout, text); err != nil {
		return notify.Message{}, false, nil
	} else {
		args["date"] = loc.ShortDate(expires.Add(-time.Second))
	}
	return notify.Message{Title: loc.T("notify."+e.Type, args), Body: loc.T("notify."+e.Type+".body", args)}, true, nil
}

func allowsCSV(csv, format string) bool {
	if csv == "" {
		return false
	}
	return slices.Contains(strings.Split(csv, ","), format)
}
func (s IssuerSubscription) AllowsFormat(format string) bool { return allowsCSV(s.Formats, format) }
func (l IssuedLink) AllowsFormat(format string) bool         { return allowsCSV(l.Formats, format) }

func (i issuer) Subscriptions(ctx context.Context, scope access.Scope) ([]IssuerSubscription, error) {
	return db.Select[IssuerSubscription](ctx, i.m.deps.DB.R, `SELECT s.id, s.name, count(m.server_id) AS servers, s.formats FROM subs_subscriptions s LEFT JOIN subs_subscription_servers m ON m.subscription_id = s.id WHERE ? IN (0, s.owner_id) GROUP BY s.id ORDER BY s.name, s.id`, scope)
}
func (i issuer) Links(ctx context.Context, scope access.Scope) ([]IssuedLink, error) {
	rows, err := db.Select[struct {
		ID                                 int64
		Name, Subscription, State, Formats string
		ExpiresAt                          db.Time
	}](ctx, i.m.deps.DB.R, `SELECT l.id, l.name, coalesce(s.name, '') AS subscription, l.state, coalesce(s.formats, '') AS formats, l.expires_at AS expiresat FROM subs_links l LEFT JOIN subs_subscriptions s ON s.id = l.subscription_id WHERE l.state <> 'deleted' AND ? IN (0, l.owner_id) ORDER BY l.name, l.id`, scope)
	now, out := i.m.Now(), make([]IssuedLink, len(rows))
	for j, r := range rows {
		out[j] = IssuedLink{r.ID, r.Name, r.Subscription, links.Link{State: r.State, Expires: r.ExpiresAt}.Status(now), "", r.Formats}
	}
	return out, err
}
func (i issuer) Link(ctx context.Context, id int64, scope access.Scope) (IssuedLink, error) {
	l, err := i.m.Links.Get(ctx, id, scope)
	if errors.Is(err, links.ErrNotFound) {
		return IssuedLink{}, ErrLinkNotFound
	}
	out := IssuedLink{ID: l.ID, Name: l.Name, State: l.Status(i.m.Now())}
	if err == nil && l.SubscriptionID != 0 {
		var sub struct {
			Name    string `db:"name"`
			Formats string `db:"formats"`
		}
		if sub, _, err = db.GetOpt[struct {
			Name    string `db:"name"`
			Formats string `db:"formats"`
		}](ctx, i.m.deps.DB.R, `SELECT name, formats FROM subs_subscriptions WHERE id = ?`, l.SubscriptionID); err == nil {
			out.Subscription, out.Formats = sub.Name, sub.Formats
		}
	}
	if err == nil && l.State != "deleted" {
		if token, e := i.m.Links.Token(ctx, id, scope); e != nil {
			err = e
		} else {
			out.URL = i.m.Links.URL(token)
		}
	}
	return out, err
}
func (i issuer) Issue(ctx context.Context, tx *sqlx.Tx, w access.Who, name string, subscriptionID int64, actor string) (IssuedLink, error) {
	id, token, err := i.m.Links.CreateTx(ctx, tx, w, links.New{Name: name, SubscriptionID: subscriptionID, Lang: i.m.Links.DefaultLang(ctx)}, actor)
	if err != nil {
		return IssuedLink{}, err
	}
	sub, err := db.Get[struct {
		Name    string `db:"name"`
		Formats string `db:"formats"`
	}](ctx, tx, `SELECT name, formats FROM subs_subscriptions WHERE id = ?`, subscriptionID)
	return IssuedLink{id, strings.TrimSpace(name), sub.Name, "active", i.m.Links.URL(token), sub.Formats}, err
}

func (m *Module) botLink(ctx context.Context, r bot.Request) (bot.Reply, error) {
	rows, err := m.Subs.List(ctx, r.Who.Scope(access.Subscriptions).Writable())
	if err != nil || len(rows) == 0 {
		return bot.Reply{Text: r.Loc.T("links.bot.no_subs")}, err
	}
	if r.Text == "" {
		return bot.Reply{Text: r.Loc.T("links.bot.ask_name"), Ask: m.botLink}, nil
	}
	slices.SortStableFunc(rows, func(a, b subs.Row) int { return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	reply := bot.Reply{Text: r.Loc.T("links.bot.pick", i18n.Args{"name": r.Text})}
	for _, s := range rows {
		reply.Choices = append(reply.Choices, bot.Choice{Label: s.Name + " · " + r.Loc.N("subs.n_servers", int64(len(s.Members))), Then: m.botCreate(r.Text, s.ID, s.Name)})
	}
	return reply, nil
}
func (m *Module) botCreate(name string, subID int64, subName string) bot.Handler {
	return func(ctx context.Context, r bot.Request) (bot.Reply, error) {
		var id int64
		var token string
		err := m.deps.DB.Write(ctx, func(tx *sqlx.Tx) (err error) {
			id, token, err = m.Links.CreateTx(ctx, tx, r.Who, links.New{Name: name, SubscriptionID: subID, Lang: m.Links.DefaultLang(ctx)}, r.Actor)
			return
		})
		var fe db.FieldErrors
		if errors.As(err, &fe) {
			if key, ok := fe["name"]; ok {
				return bot.Reply{Text: r.Loc.T(key) + " " + r.Loc.T("links.bot.ask_again"), Ask: func(ctx context.Context, r bot.Request) (bot.Reply, error) {
					return m.botCreate(r.Text, subID, subName)(ctx, r)
				}}, nil
			}
			r.Text = name
			reply, err := m.botLink(ctx, r)
			reply.Text = r.Loc.T("links.bot.sub_gone") + " " + reply.Text
			return reply, err
		}
		if err != nil {
			return bot.Reply{}, err
		}
		return bot.Reply{
			Text: r.Loc.T("links.bot.created", i18n.Args{"name": strings.TrimSpace(name), "subscription": subName}), Code: m.Links.URL(token),
			Link: &bot.Link{Text: r.Loc.T("links.bot.open"), URL: strings.TrimSuffix(m.deps.Cfg.BaseURL.String(), "/") + "/links/" + strconv.FormatInt(id, 10)},
		}, nil
	}
}
