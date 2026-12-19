// Package platform assembles everything the modules stand on
// (docs/modules/platform.md): configuration, the database, the vault, the
// event catalog, settings and the HTTP listener. The platform is itself a
// module named "platform": it owns the unprefixed tables and the platform
// events.
package platform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"slices"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/backup"
	"github.com/tikhonp/proxier/internal/platform/bot"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/httpx"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/migrations"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/pages"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// Name is the platform's module name.
const Name = "platform"

// App is the assembled platform with its modules.
type App struct {
	Cfg         *config.Config
	Log         *slog.Logger
	DB          *db.DB
	Vault       *vault.Vault
	Events      *events.Catalog
	Settings    *settings.Store
	I18n        *i18n.Catalog
	Auth        *auth.Service
	Jobs        *jobs.System
	Dispatcher  *events.Dispatcher // delivers committed events to subscribers
	Notify      *notify.Service    // renders and queues notifications
	Telegram    *telegram.Channel
	Bot         *bot.Service // answers members' commands in their Telegram chat
	SSH         *sshx.SSH
	Tailnet     *tailnet.Node
	Backup      *backup.Service
	PublicLimit *web.Limiter // /s/, /r/ and /f/: 60 requests/min per client IP
	closing     chan struct{}
	Modules     []module.Module // platform followed by registered modules
}

// Open builds the platform for modules: it opens the database (creating the
// data directory), declares every module's event types and registers every
// settings section. It does not migrate; call Migrate before serving.
func Open(cfg *config.Config, log *slog.Logger, modules ...module.Module) (*App, error) {
	all := append([]module.Module{core{cfg}}, modules...)
	if err := module.Validate(all); err != nil {
		return nil, err
	}
	v, err := vault.New(cfg.MasterKey)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	d, err := db.Open(cfg.DatabasePath())
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = d.Close()
		}
	}()

	ev, cat := events.NewCatalog(), i18n.NewCatalog()
	st := settings.New(d, v, ev)
	au := auth.New(d, v, ev, st)
	au.Log = log
	if cfg.BaseURL != nil {
		if err := au.EnablePasskeys(cfg.BaseURL); err != nil {
			return nil, err
		}
	}
	jb := jobs.New(d, v, ev, st, log)
	disp := events.NewDispatcher(d, log)
	nt := notify.New(d, ev, cat, jb, au, st, cfg.BaseURL, log)
	tg := telegram.NewChannel(st, nil, cfg.TelegramAPIURL)
	tn := tailnet.New(cfg, log)
	a := &App{
		Cfg: cfg, Log: log, DB: d, Vault: v, Events: ev, Settings: st, I18n: cat, Auth: au,
		Jobs: jb, Dispatcher: disp, Notify: nt, Telegram: tg,
		Bot:         bot.New(d, st, au, cat, tg, log),
		Tailnet:     tn,
		SSH:         sshx.New(d, v, ev, st, tn.Dial, log),
		Backup:      backup.New(d, cfg, st, ev, log),
		PublicLimit: web.NewLimiter(60, time.Minute),
		closing:     make(chan struct{}),
		Modules:     all,
	}

	var errs []error
	for _, m := range all {
		if ed, ok := m.(module.EventDeclarer); ok {
			errs = append(errs, ev.Declare(ed.EventTypes()...))
		}
		if sd, ok := m.(module.SettingsDeclarer); ok {
			errs = append(errs, st.Register(sd.SettingsSections()...))
		}
		if md, ok := m.(module.MessagesDeclarer); ok {
			errs = append(errs, cat.Add(m.Name(), md.Messages()))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	deps := module.Deps{
		Cfg: cfg, Log: log, DB: d, Vault: v, Events: ev, Settings: st, I18n: cat,
		Auth: au, Jobs: jb, Dispatcher: disp, Notify: nt, SSH: a.SSH, Tailnet: tn,
	}
	for _, m := range all {
		if in, ok := m.(module.Initializer); ok {
			if err := in.Init(deps); err != nil {
				return nil, fmt.Errorf("init %s: %w", m.Name(), err)
			}
		}
	}
	// Job types, subscribers and renderers are registered after Init so they can
	// reference services constructed there.
	for _, m := range all {
		if jd, ok := m.(module.JobDeclarer); ok {
			errs = append(errs, jb.Register(m.Name(), jd.JobTypes()...), jb.RegisterSchedules(m.Name(), jd.Schedules()...))
		}
		if sd, ok := m.(module.SubscriberDeclarer); ok {
			for _, sub := range sd.Subscribers() {
				errs = append(errs, disp.Subscribe(sub))
			}
		}
		if nr, ok := m.(module.NotificationRenderer); ok {
			errs = append(errs, nt.AddRenderer(m.Name(), nr))
		}
		if n, ok := m.(module.SubjectNamer); ok {
			errs = append(errs, nt.AddNamer(n))
		}
		if o, ok := m.(module.SubjectOwner); ok {
			nt.AddOwner(o)
		}
		if bd, ok := m.(module.BotCommandDeclarer); ok {
			errs = append(errs, a.Bot.Add(bd.BotCommands()...))
		}
	}
	types, schedules := jb.PlatformTypes()
	errs = append(errs,
		nt.AddChannel(tg),
		jb.Register(Name, nt.JobType()),
		disp.Subscribe(nt.Subscriber()),
		jb.Register(Name, a.Backup.JobType()),
		jb.RegisterSchedules(Name, a.Backup.Schedule()),
		jb.Register(Name, types...),
		jb.RegisterSchedules(Name, schedules...),
	)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	ok = true
	return a, nil
}

// Module returns a registered module by name.
func (a *App) Module(name string) (module.Module, bool) {
	for _, m := range a.Modules {
		if m.Name() == name {
			return m, true
		}
	}
	return nil, false
}

// Migrate applies every module's pending migrations, the platform's first,
// then ensures Proxier's SSH key exists and runs AfterMigrate hooks.
func (a *App) Migrate(ctx context.Context) error {
	if err := db.MigrateUp(ctx, a.DB, a.Log, a.migrationSources()...); err != nil {
		return err
	}
	name, err := a.Settings.Get(ctx, "general.instance_name")
	if err != nil {
		return err
	}
	if err := a.SSH.EnsureIdentity(ctx, name); err != nil {
		return err
	}
	for _, m := range a.Modules {
		if mg, ok := m.(module.Migrated); ok {
			if err := mg.AfterMigrate(ctx); err != nil {
				return fmt.Errorf("after migrate %s: %w", m.Name(), err)
			}
		}
	}
	return nil
}

func (a *App) migrationSources() []db.MigrationSource {
	out := make([]db.MigrationSource, len(a.Modules))
	for i, m := range a.Modules {
		out[i] = m
	}
	return out
}

// MigrationStatus lists every module's migrations.
func (a *App) MigrationStatus(ctx context.Context) ([]db.MigrationStatus, error) {
	return db.Status(ctx, a.DB, a.migrationSources()...)
}

// Health is /healthz: database, worker pools, scheduler, subscribers and leases.
func (a *App) Health(ctx context.Context) error {
	return errors.Join(a.DB.Ping(ctx), a.Jobs.Health(), a.Dispatcher.Health())
}

// HTTP builds the HTTP app: the platform's pages, then every module's routes.
func (a *App) HTTP() *echo.Echo {
	e := httpx.New(httpx.Options{Log: a.Log, TrustedProxies: a.Cfg.TrustedProxies, Health: a.Health})
	r := web.Mount(e, web.Deps{
		Log: a.Log, Auth: a.Auth, I18n: a.I18n, Settings: a.Settings,
		BaseURL: a.Cfg.BaseURL, PublicLimit: a.PublicLimit,
	}, ui.StaticFS, ui.StaticHash)

	pd := pages.Deps{
		Log: a.Log, Cfg: a.Cfg, Auth: a.Auth, Settings: a.Settings, I18n: a.I18n,
		Jobs: a.Jobs, Events: a.Events, Notify: a.Notify, Telegram: a.Telegram, Bot: a.Bot,
		Query: a.DB.R, Closing: a.closing, SSH: a.SSH, Tailnet: a.Tailnet, Backup: a.Backup,
	}
	for _, m := range a.Modules {
		if nd, ok := m.(module.NavDeclarer); ok {
			pd.Nav = append(pd.Nav, nd.Nav()...)
		}
		if sp, ok := m.(module.SettingsPageDeclarer); ok {
			pd.SettingsPages = append(pd.SettingsPages, sp.SettingsPages()...)
		}
		if ig, ok := m.(module.IntegrationDeclarer); ok {
			pd.Integrators = append(pd.Integrators, ig)
		}
		if dd, ok := m.(module.DashboardDeclarer); ok {
			pd.Dashboards = append(pd.Dashboards, dd)
		}
		if s, ok := m.(module.Searcher); ok {
			pd.Searchers = append(pd.Searchers, s)
		}
		if n, ok := m.(module.SubjectNamer); ok {
			pd.Namers = append(pd.Namers, n)
		}
		if o, ok := m.(module.SubjectOwner); ok {
			pd.Owners = append(pd.Owners, o)
		}
	}
	mustDeclareAreas(pd)
	r.Shell = pages.Register(r, pd)
	r.SettingsPages = func() []ui.SettingsPage { return pd.SettingsPages }
	for _, m := range a.Modules {
		if rd, ok := m.(module.RouteDeclarer); ok {
			rd.Routes(r)
		}
	}
	return e
}

func mustDeclareAreas(pd pages.Deps) {
	check := func(area access.Area, kind, id string) {
		if area != access.EveryMember && !area.Valid() {
			panic(fmt.Sprintf("platform: %s %s declares no area", kind, id))
		}
	}
	for _, it := range pd.Nav {
		check(it.Area, "nav entry", it.Href)
	}
	for _, p := range pd.SettingsPages {
		check(p.Area, "settings page", p.Slug)
	}
}

// Serve runs HTTP, jobs, dispatcher and the Telegram bot until ctx ends, then
// shuts down in order: HTTP and bot, jobs, dispatcher, tailnet.
func (a *App) Serve(ctx context.Context, onListen func(net.Addr)) error {
	jobsCtx, stopJobs := context.WithCancel(context.WithoutCancel(ctx))
	dispCtx, stopDisp := context.WithCancel(context.WithoutCancel(ctx))
	defer stopJobs()
	defer stopDisp()
	jobsDone, dispDone, botDone := make(chan error, 1), make(chan error, 1), make(chan struct{})
	a.Tailnet.Start(ctx)
	go func() { jobsDone <- a.Jobs.Start(jobsCtx) }()
	go func() { dispDone <- a.Dispatcher.Start(dispCtx) }()
	go func() { a.Bot.Run(ctx); close(botDone) }()
	go func() { <-ctx.Done(); close(a.closing) }()

	httpErr := httpx.Run(ctx, a.HTTP(), a.Cfg.Listen, onListen)
	<-botDone
	stopJobs()
	jobsErr := <-jobsDone
	stopDisp()
	dispErr := <-dispDone
	return errors.Join(httpErr, jobsErr, dispErr, a.Tailnet.Close())
}

// Close closes the database.
func (a *App) Close() error { return a.DB.Close() }

// core is the platform as a module.
type core struct{ cfg *config.Config }

func (core) Name() string              { return Name }
func (core) Migrations() fs.FS         { return migrations.FS }
func (core) EventTypes() []events.Type { return Events }
func (core) Messages() i18n.Messages   { return messages }
func (core) SubjectTypes() []string    { return sshx.SubjectTypes }

// Events is the platform's event catalog (docs/events.md#platform).
var Events = slices.Concat(auth.Events, sshx.Events, backup.Events, []events.Type{
	settings.ChangedEvent,
	jobs.ScheduleEnabledChanged,
	notify.FailedEvent,
	{Name: "job.failed", Module: Name, Notify: true, Emoji: "🔴", Description: "A job failed (job types without their own failure event)."},
})

func (core) Nav() []ui.NavItem {
	return []ui.NavItem{
		{Group: "overview", Area: access.EveryMember, Label: "nav.dashboard", Href: "/", GoKey: "d", Order: 10},
		{Group: "system", Area: access.Activity, Label: "nav.jobs", Href: "/jobs", GoKey: "j", Order: 100},
		{Group: "system", Area: access.Activity, Label: "nav.activity", Href: "/activity", GoKey: "a", Order: 110},
		{Group: "system", Area: access.EveryMember, Label: "nav.settings", Href: "/settings", GoKey: ",", Order: 900},
	}
}

func (core) SettingsPages() []ui.SettingsPage {
	return []ui.SettingsPage{
		{Slug: "general", Area: access.EveryMember, Title: "settings.general", Order: 10},
		{Slug: "security", Area: access.EveryMember, Title: "settings.security", Order: 20},
		{Slug: "notifications", Area: access.EveryMember, Title: "settings.notifications", Order: 22},
		{Slug: "members", Area: access.Settings, Title: "settings.members", Order: 25},
		{Slug: "ssh", Area: access.Settings, Title: "settings.ssh", Order: 30},
		{Slug: "integrations", Area: access.Settings, Title: "settings.integrations", Order: 40},
	}
}

func (c core) SettingsSections() []settings.Section {
	return []settings.Section{auth.SecuritySection, telegram.Section, sshx.Section, backup.Section, {
		Name: "general", Module: Name,
		Fields: []settings.Field{
			{Key: "general.instance_name", Kind: settings.String, Default: "Proxier", MaxLen: 64},
			{Key: "general.time_zone", Kind: settings.String, Default: c.cfg.TZ.String(), MaxLen: 64, Validate: validTimeZone},
			{Key: "general.language", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
			{Key: "general.admin_contact", Kind: settings.String, MaxLen: 64},
		},
	}}
}

func (core) RenderNotification(_ context.Context, e events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	if e.Type != auth.SignedInEvent {
		return notify.Message{}, false, nil
	}
	ip, _ := e.Payload["ip"].(string)
	ua, _ := e.Payload["user_agent"].(string)
	return notify.Message{
		Title: loc.T("notify.auth.signed_in", i18n.Args{"ip": ip}),
		Body:  loc.T("notify.auth.signed_in.body", i18n.Args{"browser": auth.BrowserName(ua)}),
	}, true, nil
}

func (core) NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error) {
	out := make(map[string]ui.SubjectRef, len(ids))
	for _, id := range ids {
		switch typ {
		case "ssh":
			out[id] = ui.SubjectRef{Label: i18n.T(ctx, "subject.ssh"), Href: "/settings/ssh"}
		case "ssh_host":
			out[id] = ui.SubjectRef{Label: id, Href: "/settings/ssh#hosts"}
		}
	}
	return out, nil
}

func validTimeZone(s string) error {
	if s == "" {
		return errors.New("required")
	}
	if _, err := time.LoadLocation(s); err != nil {
		return errors.New("unknown time zone")
	}
	return nil
}
