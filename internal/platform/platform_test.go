package platform_test

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

var (
	ctx        = context.Background()
	discard    = slog.New(slog.NewTextHandler(io.Discard, nil))
	keyLiteral = regexp.MustCompile(`"((?:ui|nav|dash|keys|err|settings|auth|notify|notifications|integrations|telegram)\.[a-z0-9_.]*[a-z0-9_])"(\s*\+)?`)
	actionID   = regexp.MustCompile(`\bID:\s*"[^"]*"`)
)

func check(t *testing.T, ok bool, msg string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(msg, args...)
	}
}
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	tz, _ := time.LoadLocation("Europe/Moscow")
	return &config.Config{DataDir: t.TempDir() + "/data", MasterKey: bytes.Repeat([]byte{3}, config.MasterKeySize), BaseURL: &url.URL{Scheme: "https", Host: "proxier.example.com"}, TZ: tz}
}

type fake struct{}

func (fake) Name() string { return "fake" }
func (fake) Migrations() fs.FS {
	return fstest.MapFS{"00001_init.sql": {Data: []byte("-- +goose Up\nCREATE TABLE fake_things (id INTEGER PRIMARY KEY);\n-- +goose Down\nDROP TABLE fake_things;\n")}}
}
func (fake) EventTypes() []events.Type {
	return []events.Type{{Name: "fake.happened", Module: "fake", Notify: true}}
}

func openWith(t *testing.T, cfg *config.Config) *platform.App {
	t.Helper()
	a, err := platform.Open(cfg, discard, fake{})
	check(t, err == nil && a.Migrate(ctx) == nil, "Open/Migrate: %v", err)
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestPlatformOpenMigrateSSHSettingsAndHealth(t *testing.T) {
	_, err := platform.Open(testConfig(t), discard, fake{}, fake{})
	check(t, err != nil, "duplicate module accepted")
	cfg := testConfig(t)
	a := openWith(t, cfg)
	st, err := a.MigrationStatus(ctx)
	check(t, err == nil, "%v", err)
	mods := map[string]bool{}
	for _, s := range st {
		check(t, s.Applied, "%s %s not applied", s.Module, s.Path)
		mods[s.Module] = true
	}
	firstKey, _, err := a.SSH.PublicKey(ctx)
	check(t, mods["platform"] && mods["fake"] && a.Modules[0].Name() == "platform" && a.Migrate(ctx) == nil && err == nil && strings.HasSuffix(firstKey, " proxier@Proxier"), "init/key")
	_ = a.Close()

	a = openWith(t, cfg)
	secondKey, _, err := a.SSH.PublicKey(ctx)
	check(t, err == nil && firstKey == secondKey, "restart key changed")
	for _, name := range []string{"settings.changed", "auth.locked", "fake.happened"} {
		_, ok := a.Events.Lookup(name)
		check(t, ok, "%s not declared", name)
	}
	tz, err := a.Settings.Get(ctx, "general.time_zone")
	_, isFE := a.Settings.Set(ctx, events.MemberActor(1), "general", map[string]string{"general.time_zone": "Mars/Base"}).(settings.FieldErrors)
	check(t, err == nil && tz == "Europe/Moscow" && isFE &&
		a.Settings.Set(ctx, events.MemberActor(1), "general", map[string]string{"general.time_zone": "Asia/Yekaterinburg", "general.language": "ru"}) == nil, "settings")
	got, _ := events.After(ctx, a.DB.R, 0, 10)
	check(t, len(got) == 2 && got[0].Type == "ssh.key_generated" && got[1].Type == "settings.changed" && got[1].Module == "platform", "events = %+v", got)

	e := a.HTTP()
	health := func() int {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		return rec.Code
	}
	check(t, health() == http.StatusOK, "healthz ok")
	_ = a.Close()
	check(t, health() == http.StatusServiceUnavailable, "healthz closed")
}

type full struct{ fake }

var inited, routed, searched bool

func (full) Init(d module.Deps) error {
	inited = d.Auth != nil && d.I18n != nil && d.Settings != nil
	return nil
}
func (full) Messages() i18n.Messages {
	return i18n.Messages{"fake.hello": {EN: "Hello", RU: "Привет"}}
}
func (full) Routes(r web.Routes) {
	r.Area(access.Servers).View.GET("/fake", func(c *echo.Context) error { routed = true; return c.String(200, "fake page") })
}
func (full) Nav() []ui.NavItem {
	return []ui.NavItem{{Group: "servers", Area: access.Servers, Label: "fake.hello", Href: "/fake", GoKey: "f", Order: 1}}
}
func (full) SettingsPages() []ui.SettingsPage {
	return []ui.SettingsPage{{Slug: "fake", Area: access.Settings, Title: "fake.hello", Order: 60}}
}
func (full) Search(_ context.Context, _ access.Who, q string, _ int) ([]ui.SearchHit, error) {
	searched = true
	return []ui.SearchHit{{Area: access.Servers, Label: "fake thing " + q, Href: "/fake"}}, nil
}

func TestOptionalModuleInterfacesArePickedUp(t *testing.T) {
	inited, routed, searched = false, false, false
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{full{}}})
	l := s.SignIn("")
	check(t, inited && s.App.I18n.Has("fake.hello") && l.Get("/fake").Code == 200 && routed &&
		strings.Contains(l.Get("/").Body.String(), `href="/fake"`) && strings.Contains(l.Get("/").Body.String(), `data-go-key="f"`) &&
		strings.Contains(l.Get("/search?q=zzz").Body.String(), "fake thing zzz") && searched &&
		strings.Contains(l.Get("/settings/general").Body.String(), `href="/settings/fake"`), "module interfaces")
}

func TestMessageCatalog(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	cat, files, fields := s.App.I18n, []string{"platform.go"}, map[string]bool{}
	for _, dir := range []string{"ui", "pages", "web", "notify"} {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".go") || strings.HasSuffix(p, ".templ")) && !strings.HasSuffix(p, "_templ.go") && !strings.HasSuffix(p, "_test.go") {
				files = append(files, p)
			}
			return nil
		})
	}
	check(t, len(files) >= 8, "scanned only %v", files)
	for _, sec := range s.App.Settings.Sections() {
		for _, f := range sec.Fields {
			fields[f.Key] = true
			check(t, cat.Has("settings.field."+f.Key), "missing settings.field.%s", f.Key)
		}
	}
	nonKeys, used := map[string]bool{"telegram.configure": true, "telegram.choose_chat": true}, 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		check(t, err == nil, "%v", err)
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			line, _, _ = strings.Cut(line, " //")
			for _, m := range keyLiteral.FindAllStringSubmatch(actionID.ReplaceAllString(line, ""), -1) {
				if m[2] == "" && !fields[m[1]] && !nonKeys[m[1]] {
					used++
					check(t, cat.Has(m[1]), "%s:%d: missing key %q", f, i+1, m[1])
				}
			}
		}
	}
	check(t, used >= 50, "only %d keys found", used)
	for prefix, suffixes := range map[string][]string{
		"nav.group.":  {"overview", "servers", "subscriptions", "routing", "routerscripts", "system"},
		"auth.ended.": {"idle", "idle.back", "absolute", "absolute.back"}, "settings.end.": {"signed_out", "signed_out_everywhere", "password_changed", "password_reset"},
		"err.": {"403", "403.text", "404", "404.text", "500", "500.text"}, "ssh.saved.": {"regenerated", "keys", "accepted", "forgotten"},
		"tailnet.state.": {"off", "starting", "running", "needs_login", "error"}, "ui.language.": {"en", "ru"}, "settings.option.general.language.": {"en", "ru"},
	} {
		for _, sf := range suffixes {
			check(t, cat.Has(prefix+sf), "missing %q", prefix+sf)
		}
	}
	for _, e := range s.App.Events.Types() {
		check(t, cat.Has("event."+e.Name) && ((!e.Notify && e.NotifyIf == nil) || e.Module != platform.Name || cat.Has("notify."+e.Name)), "event %q", e.Name)
	}
	for _, name := range s.App.Jobs.Types() {
		check(t, cat.Has("job."+name), "missing job.%s", name)
	}
}

type thingsModule struct{}

func (thingsModule) Name() string      { return "subscriptions" }
func (thingsModule) Migrations() fs.FS { return nil }
func (thingsModule) EventTypes() []events.Type {
	return []events.Type{{Name: "thing.flagged", Module: "subscriptions", Notify: true, Emoji: "🔗", Description: "A thing looks shared."}}
}
func (thingsModule) Messages() i18n.Messages {
	return i18n.Messages{"event.thing.flagged": {EN: "Flagged {subject}", RU: "Отмечено: {subject}"}, "notify.thing.flagged": {EN: "{subject} looks shared", RU: "{subject}: похоже, этим делятся"}}
}
func (thingsModule) OwnedSubjects(context.Context, int64) ([]events.Subject, error) { return nil, nil }
func (thingsModule) Owner(_ context.Context, s events.Subject) (int64, bool, error) {
	return 2, s.String() == "thing:5", nil
}

func TestNotifyE2E(t *testing.T) {
	boot := func(t *testing.T, mods ...module.Module) (*sitetest.Site, *telegram.Fake) {
		s, f := sitetest.New(t, sitetest.Options{Modules: mods}), telegram.NewFake(t, "777:E2E-token")
		s.App.Telegram.BaseURL = f.URL()
		check(t, s.App.Settings.Set(ctx, "admin", "telegram", map[string]string{"telegram.bot_token": "777:E2E-token"}) == nil, "tg set")
		s.App.Dispatcher.Poll = func() time.Duration { return 5 * time.Millisecond }
		return s, f
	}
	start := func(s *sitetest.Site) {
		s.StartJobs()
		s.StartDispatcher()
		s.WaitFor("notifier cursor", func() bool {
			return s.Count(`SELECT count(*) FROM event_cursors WHERE subscriber = 'platform.notifier'`) == 1
		})
	}

	t.Run("failed demo job reaches Telegram", func(t *testing.T) {
		s, f := boot(t)
		check(t, s.App.Auth.SetTelegramChat(ctx, 1, "42", "Alex") == nil, "chat")
		start(s)
		e, err := s.App.Jobs.EnqueueNow(ctx, jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 1, IntervalMS: 1, Fail: true}, CreatedBy: "admin"})
		check(t, err == nil, "%v", err)
		s.WaitFor("telegram message", func() bool { return len(f.Sent()) > 0 })
		got := f.Sent()[0]
		time.Sleep(50 * time.Millisecond)
		check(t, len(f.Sent()) == 1 && got.ChatID == "42" && strings.HasPrefix(got.Text, "🔴 <b>Job #") &&
			strings.Contains(got.Text, "failed") && strings.Contains(got.Text, "demo failure, as asked") &&
			got.ButtonText == "Open in Proxier" && got.ButtonURL == "http://proxier.test/jobs/"+strconv.FormatInt(e.ID, 10), "%+v", got)
	})

	t.Run("owner and ManageAll recipients", func(t *testing.T) {
		s, f := boot(t, thingsModule{})
		anna := s.Join("anna", access.Grant{}.With(access.Subscriptions, access.LevelOwn), "")
		bob := s.Join("bob", access.Grant{}.With(access.Subscriptions, access.LevelViewAll), "")
		for id, chat := range map[int64]string{1: "41", anna.Member: "42", bob.Member: "43"} {
			check(t, s.App.Auth.SetTelegramChat(ctx, id, chat, "") == nil, "chat %d", id)
		}
		check(t, s.App.Auth.SetLanguage(ctx, anna.Member, i18n.RU) == nil, "lang")
		start(s)
		check(t, s.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
			_, err := s.App.Events.Record(ctx, tx, events.Event{Type: "thing.flagged", Subject: events.Subject{Type: "thing", ID: "5"}, Actor: events.ActorSystem})
			return err
		}) == nil, "record")
		s.WaitFor("2 telegram messages", func() bool { return len(f.Sent()) >= 2 })
		time.Sleep(50 * time.Millisecond)
		got := map[string]string{}
		for _, m := range f.Sent() {
			got[m.ChatID] = m.Text
		}
		check(t, len(got) == 2 && got["41"] == "🔗 <b>thing:5 looks shared</b>" && got["42"] == "🔗 <b>thing:5: похоже, этим делятся</b>", "sent %v", got)
	})
}
