package servers_test

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/validate"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func site(t *testing.T) *sitetest.Site {
	t.Helper()
	return sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
}

func TestModuleWiringEventsSettingsAndKeys(t *testing.T) {
	s := site(t)
	ctx, app := context.Background(), s.App
	m, ok := app.Module("servers")
	if !ok {
		t.Fatal("module not registered")
	}
	mod := m.(*servers.Module)

	n, notifying := 0, map[string]bool{}
	for _, e := range app.Events.Types() {
		if e.Module != "servers" {
			continue
		}
		n++
		if !app.I18n.Has("event." + e.Name) {
			t.Errorf("missing event.%s", e.Name)
		}
		if (e.Notify || e.NotifyIf != nil) && !app.I18n.Has("notify."+e.Name) {
			t.Errorf("missing notify.%s", e.Name)
		}
		if e.Notify {
			notifying[e.Name] = true
		}
	}
	if n != len(servers.Events) || n < 30 {
		t.Errorf("%d events declared, module has %d", n, len(servers.Events))
	}
	for _, name := range []string{"template.agent_session_opened", "server.provisioning_failed", "server.activated", "server.redeploy_failed",
		"server.credentials_rotated", "server.health_changed", "server.still_unhealthy", "server.cert_expiring", "server.disk_low",
		"health.foreign_unreachable", "health.home_recovered", "server.retire_failed", "server.ip_change_failed", "server.previous_ip_changed"} {
		if !notifying[name] {
			t.Errorf("%s must notify by default", name)
		}
		delete(notifying, name)
	}
	if len(notifying) != 0 {
		t.Errorf("unexpected default-notify events: %v", notifying)
	}
	for _, e := range servers.Events {
		switch e.Name {
		case "server.health_changed":
			for _, tc := range []struct {
				from, to string
				want     bool
			}{
				{"healthy", "blocked", true}, {"healthy", "down", true}, {"blocked", "healthy", true}, {"down", "healthy", true},
				{"healthy", "degraded", false}, {"degraded", "healthy", false}, {"healthy", "unknown", false}, {"unknown", "healthy", false}, {"down", "degraded", false},
			} {
				if got := e.NotifyIf(map[string]any{"from": tc.from, "to": tc.to}); got != tc.want {
					t.Errorf("health %s->%s notifies=%v, want %v", tc.from, tc.to, got, tc.want)
				}
			}
		case "server.provisioning_failed", "server.redeploy_failed":
			if !e.NotifyIf(map[string]any{"step": "x"}) || e.NotifyIf(map[string]any{"cancelled": true}) {
				t.Errorf("%s cancelled rule broken", e.Name)
			}
		}
	}

	if v, err := app.Settings.Lookup(ctx, "servers.hostname_pattern"); err != nil || v.Value != "" || !v.IsDefault {
		t.Fatalf("setting: %+v %v", v, err)
	}
	for _, bad := range []string{"{country}.hosts.example.com", "x-{number}.example.com", "{country}-{number}", "{country}_{number}.example.com"} {
		if _, ok := app.Settings.Set(ctx, "admin", "servers", map[string]string{"servers.hostname_pattern": bad}).(settings.FieldErrors); !ok {
			t.Errorf("pattern %q should fail", bad)
		}
	}
	for _, good := range []string{"{country}{number}.px.example.org", "{location}-{number}.px.example.org", ""} {
		sitetest.Must(t, app.Settings.Set(ctx, "admin", "servers", map[string]string{"servers.hostname_pattern": good}))
	}
	if !app.I18n.Has("settings.field.servers.hostname_pattern") || !app.I18n.Has("settings.servers") {
		t.Error("settings texts missing")
	}
	l := s.SignIn("")
	sitetest.MustNotContain(t, l.Get("/").Body.String(), `href="/locations"`)
	sitetest.ExpectCode(t, l.Get("/locations"), 404)

	sitetest.AssertJobStepTitles(t, app.I18n, mod.JobTypes())
	skip := func(k string) bool {
		return strings.HasPrefix(k, "servers.hostname") || strings.HasSuffix(k, ".") || strings.HasSuffix(k, "_")
	}
	sitetest.AssertUsedMessageKeys(t, app.I18n, "pages", regexp.MustCompile(`"((?:servers|templates|locations|health|stats|agent)\.[a-z0-9_.]*[a-z0-9_])"`), skip)
	if b, err := os.ReadFile("servers.go"); err == nil {
		for _, m := range regexp.MustCompile(`"((?:servers|templates|locations|health|stats|agent)\.[a-z0-9_.]*[a-z0-9_])"(\s*\+)?`).FindAllStringSubmatch(string(b), -1) {
			if m[2] == "" && !skip(m[1]) && !app.I18n.Has(m[1]) {
				t.Errorf("servers.go uses unknown key %q", m[1])
			}
		}
	}
	for _, k := range []string{"created", "changed", "deleted"} {
		if !app.I18n.Has("event.location." + k) {
			t.Errorf("event.location.%s missing", k)
		}
	}
}

func TestSubjectsSearchAndViewerPermissions(t *testing.T) {
	s := site(t)
	ctx := i18n.WithLocalizer(context.Background(), s.App.I18n.Localizer(i18n.EN, time.UTC))
	m, _ := s.App.Module("servers")
	mod, owner := m.(*servers.Module), access.Who{Member: 1, Grant: access.PresetOwner.Grant()}

	dbtest.MustExec(t, s.App.DB, `INSERT INTO events (time, module, type, subject_type, subject_id, actor, payload) VALUES ('2026-10-01T00:00:00.000Z', 'servers', 'location.created', 'location', '3', 'admin', '{"code":"nl","name":"Netherlands","country":"NL"}')`)
	tpl, _ := mod.Templates.Create(ctx, "My stack", "my-stack", "", "admin")
	tplID := strconv.FormatInt(tpl, 10)
	for _, r := range []struct {
		id, num            int
		cc, name, st, hlth string
	}{
		{7, 1, "NL", "nl-1", "active", "blocked"}, {8, 1, "DE", "de-1", "provisioning", ""},
		{9, 10, "FI", "fi-10", "retired", ""}, {6, 0, "NL", "nl-0", "retired", ""},
	} {
		var h any
		if r.hlth != "" {
			h = r.hlth
		}
		dbtest.MustExec(t, s.App.DB, `INSERT INTO servers_servers (id, country, number, name, ip, management_hostname, proxy_hostname, state, health, template_id, template_version, created_at) VALUES (?, ?, ?, ?, ?, 'h', 'h', ?, ?, ?, 1, '2026-10-07T00:00:00.000Z')`,
			r.id, r.cc, r.num, r.name, "203.0.113."+strconv.Itoa(r.id), r.st, h, tpl)
	}

	if got, _ := mod.NameSubjects(ctx, "location", []string{"3", "999", "x"}); len(got) != 1 || got["3"].Label != "nl · Netherlands" || got["3"].Href != "" {
		t.Errorf("location: %+v", got)
	}
	if got, _ := mod.NameSubjects(ctx, "template", []string{tplID}); got[tplID].Label != "My stack" || got[tplID].Href != "/templates/"+tplID {
		t.Errorf("template: %+v", got)
	}
	if got, _ := mod.NameSubjects(ctx, "home", []string{"1"}); got["1"].Label != "Home internet" || got["1"].Href != "/" {
		t.Errorf("home: %+v", got)
	}
	if got, _ := mod.NameSubjects(ctx, "server", []string{"7"}); got["7"].Label != "🇳🇱 nl-1" || got["7"].Href != "/servers/7" {
		t.Errorf("server: %+v", got)
	}

	for _, q := range []string{"neth", "нидерл"} {
		if hits, err := mod.Search(ctx, owner, q, 5); err != nil || len(hits) != 2 || hits[0].Href != "/servers/7" || !strings.Contains(hits[0].Label, "nl-1") {
			t.Errorf("search %s: %+v %v", q, hits, err)
		}
	}
	hits, _ := mod.Search(ctx, owner, "nl", 5)
	var order []string
	for _, h := range hits {
		order = append(order, h.Href)
	}
	if strings.Join(order, " ") != "/servers/7 /servers/6 /servers/9" {
		t.Errorf("search nl: %v", order)
	}
	if hits, _ := mod.Search(ctx, owner, "zzz", 5); len(hits) != 0 {
		t.Errorf("empty search: %+v", hits)
	}
	if hits, _ := mod.Search(ctx, owner, "my-stack", 5); len(hits) != 1 || hits[0].Href != "/templates/"+tplID || !strings.Contains(hits[0].Label, "My stack") || hits[0].Meta != "Template" {
		t.Errorf("template search: %+v", hits)
	}
	if hits, _ := mod.Search(ctx, owner, "stack", 5); len(hits) != 1 {
		t.Errorf("template name search: %+v", hits)
	}

	viewer := s.Join("viewer", access.Grant{}.With(access.Servers, access.LevelView), "")
	list := viewer.Get("/servers").Body.String()
	sitetest.MustContain(t, list, ">🇳🇱 nl-1<", ">Netherlands<", "Blocked")
	sitetest.MustNotContain(t, list, "203.0.113.7", "de-1", `href="/servers/7"`, `href="/servers/new"`, `href="/templates"`)
	for _, p := range []string{"/servers/7", "/servers/7/health", "/servers/7/stats", "/templates"} {
		sitetest.ExpectCode(t, viewer.Get(p), 403)
	}
	view := access.Who{Member: 2, Grant: access.Grant{}.With(access.Servers, access.LevelView)}
	if hits, _ := mod.Search(ctx, view, "nl", 5); len(hits) != 1 || hits[0].Href != "/servers" || strings.Contains(hits[0].Label, "203.0.113.7") {
		t.Errorf("viewer search nl: %+v", hits)
	}
	for _, q := range []string{"de-1", "my-stack"} {
		if hits, _ := mod.Search(ctx, view, q, 5); len(hits) != 0 {
			t.Errorf("viewer search %s: %+v", q, hits)
		}
	}
}

func TestValidatorsPortsAndNotifications(t *testing.T) {
	ctx := context.Background()
	validate.XrayConfig, validate.EndpointFields = nil, nil
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	if validate.XrayConfig == nil || validate.EndpointFields == nil {
		t.Fatal("validators not wired")
	}
	files := seed.Files()
	files["xray-config.json"] = bytes.Replace(files["xray-config.json"], []byte(`"network": "xhttp"`), []byte(`"network": "nope"`), 1)
	if rep := validate.Validate(ctx, validate.Input{Slug: seed.Slug, Files: files}); rep.OK() || !slices.ContainsFunc(rep.Findings, func(f finding.Finding) bool { return f.Check == "xray" }) {
		t.Errorf("invalid xray config must fail: %v", rep.Findings)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if rep := validate.Validate(ctx, validate.Input{Slug: seed.Slug, Files: seed.Files()}); !rep.OK() {
				t.Errorf("seed validation failed: %v", rep.Findings)
			}
		})
	}
	wg.Wait()

	active := h.Provisioned()
	ev := h.Events("server.activated")[0]
	if msg, ok, err := h.Mod.RenderNotification(ctx, ev, h.App.I18n.Localizer(i18n.EN, nil)); err != nil || !ok || msg.Title != "🇳🇱 nl-1 is ready (Netherlands 1)" {
		t.Fatalf("ready EN: %+v %v %v", msg, ok, err)
	}
	if ru, _, _ := h.Mod.RenderNotification(ctx, ev, h.App.I18n.Localizer(i18n.RU, nil)); ru.Title != "🇳🇱 nl-1 готов (Netherlands 1)" {
		t.Errorf("ready RU: %q", ru.Title)
	}
	if _, ok, _ := h.Mod.RenderNotification(ctx, h.Events("server.created")[0], h.App.I18n.Localizer(i18n.EN, nil)); ok {
		t.Error("server.created should have no custom notification text")
	}

	dial, closer, err := h.Mod.ProxyDialer().Dial(ctx, active)
	if err != nil || dial == nil || closer == nil || reflect.TypeOf(dial) != reflect.TypeFor[servers.DialFunc]() {
		t.Fatalf("dial: %T %v", dial, err)
	}
	sitetest.Must(t, closer.Close())
	if _, _, err := h.Mod.ProxyDialer().Dial(ctx, 4242); err == nil {
		t.Error("missing server dialed")
	}

	sitetest.Must(t, h.Mod.Deploy.AddAddress(ctx, active, "10.77.0.9", "alt.proxier.test", "member:1"))
	h.StopJobs()
	f := h.Form()
	f.IP = "127.0.0.2"
	pending := h.Create(f)

	cat := h.Mod.EndpointCatalog()
	list, err := cat.Active(ctx)
	if err != nil || len(list) != 1 || list[0].ServerID != active || list[0].Name != "nl-1" || list[0].Flag != "🇳🇱" || list[0].Health != "unknown" || list[0].HealthSince.IsZero() {
		t.Fatalf("Active: %+v %v", list, err)
	}
	if eps := list[0].Endpoints; len(eps) != 1 || eps[0].Key != "main" || eps[0].Host != "nl-1.hosts.proxier.test" || eps[0].Port != 443 ||
		eps[0].Credential == "" || eps[0].Params["path"] == "" || eps[0].DisplayName != "🇳🇱 Netherlands 1" {
		t.Fatalf("endpoints: %+v", eps)
	}
	if one, ok, err := cat.Server(ctx, active); err != nil || !ok || one.Name != "nl-1" || len(one.Endpoints) != 1 {
		t.Fatalf("Server: %+v %v %v", one, ok, err)
	}
	for _, id := range []int64{pending, 4242} {
		if _, ok, err := cat.Server(ctx, id); ok || err != nil {
			t.Errorf("Server(%d) = %v, %v", id, ok, err)
		}
	}

	hosts, err := h.Mod.ServerHostnames().Servers(ctx)
	if err != nil || len(hosts) != 2 || hosts[0].ServerID != active || hosts[0].IP != "127.0.0.1" ||
		strings.Join(hosts[0].Hostnames, " ") != "nl-1.hosts.proxier.test alt.proxier.test" ||
		hosts[1].ServerID != pending || strings.Join(hosts[1].Hostnames, " ") != "nl-2.hosts.proxier.test" {
		t.Fatalf("hostnames: %+v %v", hosts, err)
	}
	dbtest.MustExec(t, h.App.DB, `UPDATE servers_servers SET state = 'retired' WHERE id = ?`, pending)
	if hosts, _ = h.Mod.ServerHostnames().Servers(ctx); len(hosts) != 1 || hosts[0].Name != "nl-1" {
		t.Fatalf("after retiring pending: %+v", hosts)
	}
	dbtest.MustExec(t, h.App.DB, `UPDATE servers_servers SET state = 'retired', health = NULL WHERE id = ?`, active)
	if hosts, _ = h.Mod.ServerHostnames().Servers(ctx); len(hosts) != 0 {
		t.Fatalf("after retiring all: %+v", hosts)
	}

	// Forced activation notification.
	h2 := serverstest.NewHarness(t, serverstest.StubProxy())
	h2.StallSmoke(true)
	id := h2.Create(h2.Form())
	h2.Drain()
	sitetest.Must(t, h2.Mod.Provision.ActivateAnyway(ctx, id, "admin"))
	if msg, ok, err := h2.Mod.RenderNotification(ctx, h2.Events("server.activated")[0], h2.App.I18n.Localizer(i18n.EN, nil)); err != nil || !ok || msg.Title != "🇳🇱 nl-1 is active without a passing proxy test" {
		t.Fatalf("forced: %+v %v %v", msg, ok, err)
	}
}
