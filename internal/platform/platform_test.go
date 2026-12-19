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
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

var (
	ctx     = context.Background()
	discard = slog.New(slog.NewTextHandler(io.Discard, nil))
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	tz, _ := time.LoadLocation("Europe/Moscow")
	return &config.Config{
		DataDir: t.TempDir() + "/data", MasterKey: bytes.Repeat([]byte{3}, config.MasterKeySize),
		BaseURL: &url.URL{Scheme: "https", Host: "proxier.example.com"}, TZ: tz,
	}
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
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if err := a.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return a
}

func TestPlatformOpenMigrateSSHSettingsAndHealth(t *testing.T) {
	if _, err := platform.Open(testConfig(t), discard, fake{}, fake{}); err == nil {
		t.Fatal("duplicate module accepted")
	}

	cfg := testConfig(t)
	a := openWith(t, cfg)
	st, err := a.MigrationStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mods := map[string]bool{}
	for _, s := range st {
		if !s.Applied {
			t.Errorf("%s %s not applied", s.Module, s.Path)
		}
		mods[s.Module] = true
	}
	if !mods["platform"] || !mods["fake"] || a.Modules[0].Name() != "platform" {
		t.Fatalf("modules = %v first=%s", mods, a.Modules[0].Name())
	}
	if err := a.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	firstKey, _, err := a.SSH.PublicKey(ctx)
	if err != nil || !strings.HasSuffix(firstKey, " proxier@Proxier") {
		t.Fatalf("first key = %q %v", firstKey, err)
	}
	_ = a.Close()

	// Restart keeps the same SSH key and records no second ssh.key_generated.
	a = openWith(t, cfg)
	if secondKey, _, err := a.SSH.PublicKey(ctx); err != nil || firstKey != secondKey {
		t.Fatalf("restart key changed: %q vs %q (%v)", firstKey, secondKey, err)
	}
	for _, name := range []string{"settings.changed", "auth.locked", "fake.happened"} {
		if _, ok := a.Events.Lookup(name); !ok {
			t.Errorf("%s not declared", name)
		}
	}
	if tz, err := a.Settings.Get(ctx, "general.time_zone"); err != nil || tz != "Europe/Moscow" {
		t.Errorf("general.time_zone = %q, %v", tz, err)
	}
	if err := a.Settings.Set(ctx, events.MemberActor(1), "general", map[string]string{"general.time_zone": "Mars/Base"}); err == nil {
		t.Error("bad time zone accepted")
	} else if _, ok := err.(settings.FieldErrors); !ok {
		t.Errorf("bad time zone: %T %v", err, err)
	}
	if err := a.Settings.Set(ctx, events.MemberActor(1), "general", map[string]string{"general.time_zone": "Asia/Yekaterinburg", "general.language": "ru"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := events.After(ctx, a.DB.R, 0, 10); len(got) != 2 || got[0].Type != "ssh.key_generated" || got[1].Type != "settings.changed" || got[1].Module != "platform" {
		t.Errorf("events = %+v", got)
	}

	e := a.HTTP()
	health := func() int {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		return rec.Code
	}
	if code := health(); code != http.StatusOK {
		t.Fatalf("healthz = %d", code)
	}
	_ = a.Close()
	if code := health(); code != http.StatusServiceUnavailable {
		t.Fatalf("healthz after close = %d", code)
	}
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
	if !inited || !s.App.I18n.Has("fake.hello") {
		t.Fatalf("inited=%v hasMsg=%v", inited, s.App.I18n.Has("fake.hello"))
	}
	l := s.SignIn("")
	if rec := l.Get("/fake"); rec.Code != 200 || !routed {
		t.Errorf("route: %d routed=%v", rec.Code, routed)
	}
	if body := l.Get("/").Body.String(); !strings.Contains(body, `href="/fake"`) || !strings.Contains(body, `data-go-key="f"`) {
		t.Error("nav entry missing")
	}
	if body := l.Get("/search?q=zzz").Body.String(); !searched || !strings.Contains(body, "fake thing zzz") {
		t.Errorf("searcher: %s", body)
	}
	if body := l.Get("/settings/general").Body.String(); !strings.Contains(body, `href="/settings/fake"`) {
		t.Error("settings page not listed")
	}
}
