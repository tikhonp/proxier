// Package platform assembles configuration, storage, services, HTTP, and modules.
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

const Name = "platform"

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
	Dispatcher  *events.Dispatcher
	Notify      *notify.Service
	Telegram    *telegram.Channel
	Bot         *bot.Service
	SSH         *sshx.SSH
	Tailnet     *tailnet.Node
	Backup      *backup.Service
	PublicLimit *web.Limiter
	closing     chan struct{}
	Modules     []module.Module
}

func on[T any](m module.Module, fn func(T)) {
	if x, ok := m.(T); ok {
		fn(x)
	}
}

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
	jb, disp := jobs.New(d, v, ev, st, log), events.NewDispatcher(d, log)
	nt, tg, tn := notify.New(d, ev, cat, jb, au, st, cfg.BaseURL, log), telegram.NewChannel(st, nil, cfg.TelegramAPIURL), tailnet.New(cfg, log)
	a := &App{
		Cfg: cfg, Log: log, DB: d, Vault: v, Events: ev, Settings: st, I18n: cat, Auth: au, Jobs: jb, Dispatcher: disp,
		Notify: nt, Telegram: tg, Bot: bot.New(d, st, au, cat, tg, log), Tailnet: tn, SSH: sshx.New(d, v, ev, st, tn.Dial, log),
		Backup: backup.New(d, cfg, st, ev, log), PublicLimit: web.NewLimiter(60, time.Minute), closing: make(chan struct{}), Modules: all,
	}

	var errs []error
	add := func(e ...error) { errs = append(errs, e...) }
	for _, m := range all {
		on(m, func(x module.EventDeclarer) { add(ev.Declare(x.EventTypes()...)) })
		on(m, func(x module.SettingsDeclarer) { add(st.Register(x.SettingsSections()...)) })
		on(m, func(x module.MessagesDeclarer) { add(cat.Add(m.Name(), x.Messages())) })
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	deps := module.Deps{Cfg: cfg, Log: log, DB: d, Vault: v, Events: ev, Settings: st, I18n: cat, Auth: au, Jobs: jb, Dispatcher: disp, Notify: nt, SSH: a.SSH, Tailnet: tn}
	for _, m := range all {
		if in, ok := m.(module.Initializer); ok {
			if err := in.Init(deps); err != nil {
				return nil, fmt.Errorf("init %s: %w", m.Name(), err)
			}
		}
		on(m, func(x module.JobDeclarer) {
			add(jb.Register(m.Name(), x.JobTypes()...), jb.RegisterSchedules(m.Name(), x.Schedules()...))
		})
		on(m, func(x module.SubscriberDeclarer) {
			for _, sub := range x.Subscribers() {
				add(disp.Subscribe(sub))
			}
		})
		on(m, func(x module.NotificationRenderer) { add(nt.AddRenderer(m.Name(), x)) })
		on(m, func(x module.SubjectNamer) { add(nt.AddNamer(x)) })
		on(m, func(x module.SubjectOwner) { nt.AddOwner(x) })
		on(m, func(x module.BotCommandDeclarer) { add(a.Bot.Add(x.BotCommands()...)) })
	}
	types, schedules := jb.PlatformTypes()
	add(nt.AddChannel(tg), jb.Register(Name, nt.JobType(), a.Backup.JobType()), disp.Subscribe(nt.Subscriber()),
		jb.RegisterSchedules(Name, a.Backup.Schedule()), jb.Register(Name, types...), jb.RegisterSchedules(Name, schedules...))
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	ok = true
	return a, nil
}

func (a *App) Module(name string) (module.Module, bool) {
	if i := slices.IndexFunc(a.Modules, func(m module.Module) bool { return m.Name() == name }); i >= 0 {
		return a.Modules[i], true
	}
	return nil, false
}
func (a *App) Migrate(ctx context.Context) error {
	if err := db.MigrateUp(ctx, a.DB, a.Log, a.migrationSources()...); err != nil {
		return err
	}
	name, err := a.Settings.Get(ctx, "general.instance_name")
	if err == nil {
		err = a.SSH.EnsureIdentity(ctx, name)
	}
	if err != nil {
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
func (a *App) MigrationStatus(ctx context.Context) ([]db.MigrationStatus, error) {
	return db.Status(ctx, a.DB, a.migrationSources()...)
}
func (a *App) Health(ctx context.Context) error {
	return errors.Join(a.DB.Ping(ctx), a.Jobs.Health(), a.Dispatcher.Health())
}
func (a *App) Close() error { return a.DB.Close() }

func (a *App) HTTP() *echo.Echo {
	e := httpx.New(httpx.Options{Log: a.Log, TrustedProxies: a.Cfg.TrustedProxies, Health: a.Health})
	r := web.Mount(e, web.Deps{Log: a.Log, Auth: a.Auth, I18n: a.I18n, Settings: a.Settings, BaseURL: a.Cfg.BaseURL, PublicLimit: a.PublicLimit}, ui.StaticFS, ui.StaticHash)
	pd := pages.Deps{
		Log: a.Log, Cfg: a.Cfg, Auth: a.Auth, Settings: a.Settings, I18n: a.I18n, Jobs: a.Jobs, Events: a.Events,
		Notify: a.Notify, Telegram: a.Telegram, Bot: a.Bot, Query: a.DB.R, Closing: a.closing, SSH: a.SSH, Tailnet: a.Tailnet, Backup: a.Backup,
	}
	for _, m := range a.Modules {
		on(m, func(x module.NavDeclarer) { pd.Nav = append(pd.Nav, x.Nav()...) })
		on(m, func(x module.SettingsPageDeclarer) { pd.SettingsPages = append(pd.SettingsPages, x.SettingsPages()...) })
		on(m, func(x module.IntegrationDeclarer) { pd.Integrators = append(pd.Integrators, x) })
		on(m, func(x module.DashboardDeclarer) { pd.Dashboards = append(pd.Dashboards, x) })
		on(m, func(x module.Searcher) { pd.Searchers = append(pd.Searchers, x) })
		on(m, func(x module.SubjectNamer) { pd.Namers = append(pd.Namers, x) })
		on(m, func(x module.SubjectOwner) { pd.Owners = append(pd.Owners, x) })
	}
	checkArea := func(area access.Area, kind, id string) {
		if area != access.EveryMember && !area.Valid() {
			panic(fmt.Sprintf("platform: %s %s declares no area", kind, id))
		}
	}
	for _, it := range pd.Nav {
		checkArea(it.Area, "nav entry", it.Href)
	}
	for _, p := range pd.SettingsPages {
		checkArea(p.Area, "settings page", p.Slug)
	}
	r.Shell = pages.Register(r, pd)
	r.SettingsPages = func() []ui.SettingsPage { return pd.SettingsPages }
	for _, m := range a.Modules {
		on(m, func(x module.RouteDeclarer) { x.Routes(r) })
	}
	return e
}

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
	return errors.Join(httpErr, jobsErr, <-dispDone, a.Tailnet.Close())
}

type core struct{ cfg *config.Config }

func (core) Name() string              { return Name }
func (core) Migrations() fs.FS         { return migrations.FS }
func (core) EventTypes() []events.Type { return Events }
func (core) Messages() i18n.Messages   { return messages }
func (core) SubjectTypes() []string    { return sshx.SubjectTypes }

var Events = slices.Concat(auth.Events, sshx.Events, backup.Events, []events.Type{
	settings.ChangedEvent, jobs.ScheduleEnabledChanged, notify.FailedEvent,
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
			{Key: "general.time_zone", Kind: settings.String, Default: c.cfg.TZ.String(), MaxLen: 64, Validate: func(s string) error {
				if s == "" {
					return errors.New("required")
				}
				if _, err := time.LoadLocation(s); err != nil {
					return errors.New("unknown time zone")
				}
				return nil
			}},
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
	return notify.Message{Title: loc.T("notify.auth.signed_in", i18n.Args{"ip": ip}), Body: loc.T("notify.auth.signed_in.body", i18n.Args{"browser": auth.BrowserName(ua)})}, true, nil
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
