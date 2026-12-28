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

func ok(t *testing.T, cond bool, what string) {
	t.Helper()
	if !cond {
		t.Error(what)
	}
}

func TestModuleWiringEventsSettingsAndKeys(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	ctx, app := context.Background(), s.App
	m, found := app.Module("servers")
	if !found {
		t.Fatal("module not registered")
	}
	mod := m.(*servers.Module)

	n, notifying := 0, map[string]bool{}
	for _, e := range app.Events.Types() {
		if e.Module != "servers" {
			continue
		}
		n++
		ok(t, app.I18n.Has("event."+e.Name), "missing event."+e.Name)
		ok(t, (!e.Notify && e.NotifyIf == nil) || app.I18n.Has("notify."+e.Name), "missing notify."+e.Name)
		if e.Notify {
			notifying[e.Name] = true
		}
	}
	ok(t, n == len(servers.Events) && n >= 30, "event count")
	for _, name := range []string{"template.agent_session_opened", "server.provisioning_failed", "server.activated", "server.redeploy_failed",
		"server.credentials_rotated", "server.health_changed", "server.still_unhealthy", "server.cert_expiring", "server.disk_low",
		"health.foreign_unreachable", "health.home_recovered", "server.retire_failed", "server.ip_change_failed", "server.previous_ip_changed"} {
		ok(t, notifying[name], name+" must notify")
		delete(notifying, name)
	}
	ok(t, len(notifying) == 0, "unexpected default-notify events")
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
				ok(t, e.NotifyIf(map[string]any{"from": tc.from, "to": tc.to}) == tc.want, tc.from+"->"+tc.to)
			}
		case "server.provisioning_failed", "server.redeploy_failed":
			ok(t, e.NotifyIf(map[string]any{"step": "x"}) && !e.NotifyIf(map[string]any{"cancelled": true}), e.Name+" cancelled rule")
		}
	}

	v, err := app.Settings.Lookup(ctx, "servers.hostname_pattern")
	ok(t, err == nil && v.Value == "" && v.IsDefault, "default pattern")
	for _, bad := range []string{"{country}.hosts.example.com", "x-{number}.example.com", "{country}-{number}", "{country}_{number}.example.com"} {
		_, isFE := app.Settings.Set(ctx, "admin", "servers", map[string]string{"servers.hostname_pattern": bad}).(settings.FieldErrors)
		ok(t, isFE, "bad pattern "+bad)
	}
	for _, good := range []string{"{country}{number}.px.example.org", "{location}-{number}.px.example.org", ""} {
		sitetest.Must(t, app.Settings.Set(ctx, "admin", "servers", map[string]string{"servers.hostname_pattern": good}))
	}
	ok(t, app.I18n.Has("settings.field.servers.hostname_pattern") && app.I18n.Has("settings.servers") &&
		app.I18n.Has("event.location.created") && app.I18n.Has("event.location.changed") && app.I18n.Has("event.location.deleted"), "required i18n keys")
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
			ok(t, m[2] != "" || skip(m[1]) || app.I18n.Has(m[1]) || app.I18n.Has("event."+m[1]), "servers.go unknown key "+m[1])
		}
	}
}

func TestSubjectsSearchAndViewerPermissions(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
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
		dbtest.MustExec(t, s.App.DB, `INSERT INTO servers_servers (id, country, number, name, ip, management_hostname, proxy_hostname, state, health, template_id, template_version, created_at) VALUES (?, ?, ?, ?, ?, 'h', 'h', ?, NULLIF(?, ''), ?, 1, '2026-10-07T00:00:00.000Z')`,
			r.id, r.cc, r.num, r.name, "203.0.113."+strconv.Itoa(r.id), r.st, r.hlth, tpl)
	}
	for _, tc := range []struct {
		typ        string
		ids        []string
		k, l, href string
	}{
		{"location", []string{"3", "999", "x"}, "3", "nl · Netherlands", ""},
		{"template", []string{tplID}, tplID, "My stack", "/templates/" + tplID},
		{"home", []string{"1"}, "1", "Home internet", "/"},
		{"server", []string{"7"}, "7", "🇳🇱 nl-1", "/servers/7"},
	} {
		got, _ := mod.NameSubjects(ctx, tc.typ, tc.ids)
		ok(t, len(got) == 1 && got[tc.k].Label == tc.l && got[tc.k].Href == tc.href, "subject "+tc.typ)
	}
	for _, q := range []string{"neth", "нидерл"} {
		hits, err := mod.Search(ctx, owner, q, 5)
		ok(t, err == nil && len(hits) == 2 && hits[0].Href == "/servers/7" && strings.Contains(hits[0].Label, "nl-1"), "search "+q)
	}
	hits, _ := mod.Search(ctx, owner, "nl", 5)
	ok(t, len(hits) == 3 && hits[0].Href == "/servers/7" && hits[1].Href == "/servers/6" && hits[2].Href == "/servers/9", "search nl")
	h, _ := mod.Search(ctx, owner, "zzz", 5)
	ok(t, len(h) == 0, "empty search")
	h, _ = mod.Search(ctx, owner, "my-stack", 5)
	ok(t, len(h) == 1 && h[0].Href == "/templates/"+tplID && strings.Contains(h[0].Label, "My stack") && h[0].Meta == "Template", "template slug search")
	h, _ = mod.Search(ctx, owner, "stack", 5)
	ok(t, len(h) == 1, "template name search")

	viewer := s.Join("viewer", access.Grant{}.With(access.Servers, access.LevelView), "")
	list := viewer.Get("/servers").Body.String()
	sitetest.MustContain(t, list, ">🇳🇱 nl-1<", ">Netherlands<", "Blocked")
	sitetest.MustNotContain(t, list, "203.0.113.7", "de-1", `href="/servers/7"`, `href="/servers/new"`, `href="/templates"`)
	for _, p := range []string{"/servers/7", "/servers/7/health", "/servers/7/stats", "/templates"} {
		sitetest.ExpectCode(t, viewer.Get(p), 403)
	}
	view := access.Who{Member: 2, Grant: access.Grant{}.With(access.Servers, access.LevelView)}
	h, _ = mod.Search(ctx, view, "nl", 5)
	ok(t, len(h) == 1 && h[0].Href == "/servers" && !strings.Contains(h[0].Label, "203.0.113.7"), "viewer search nl")
	for _, q := range []string{"de-1", "my-stack"} {
		h, _ = mod.Search(ctx, view, q, 5)
		ok(t, len(h) == 0, "viewer search "+q)
	}
}

func TestValidatorsPortsAndNotifications(t *testing.T) {
	ctx := context.Background()
	validate.XrayConfig, validate.EndpointFields = nil, nil
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	ok(t, validate.XrayConfig != nil && validate.EndpointFields != nil, "validators wired")
	files := seed.Files()
	files["xray-config.json"] = bytes.Replace(files["xray-config.json"], []byte(`"network": "xhttp"`), []byte(`"network": "nope"`), 1)
	rep := validate.Validate(ctx, validate.Input{Slug: seed.Slug, Files: files})
	ok(t, !rep.OK() && slices.ContainsFunc(rep.Findings, func(f finding.Finding) bool { return f.Check == "xray" }), "invalid xray fails")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			ok(t, validate.Validate(ctx, validate.Input{Slug: seed.Slug, Files: seed.Files()}).OK(), "concurrent seed")
		})
	}
	wg.Wait()

	active := h.Provisioned()
	ev := h.Events("server.activated")[0]
	msg, got, err := h.Mod.RenderNotification(ctx, ev, h.App.I18n.Localizer(i18n.EN, nil))
	ok(t, err == nil && got && msg.Title == "🇳🇱 nl-1 is ready (Netherlands 1)", "ready EN")
	ru, _, _ := h.Mod.RenderNotification(ctx, ev, h.App.I18n.Localizer(i18n.RU, nil))
	ok(t, ru.Title == "🇳🇱 nl-1 готов (Netherlands 1)", "ready RU")
	_, got, _ = h.Mod.RenderNotification(ctx, h.Events("server.created")[0], h.App.I18n.Localizer(i18n.EN, nil))
	ok(t, !got, "server.created no custom notify")

	dial, closer, err := h.Mod.ProxyDialer().Dial(ctx, active)
	sitetest.Must(t, err)
	if dial == nil || closer == nil || reflect.TypeOf(dial) != reflect.TypeFor[servers.DialFunc]() {
		t.Fatal("expected a dial function and a closer")
	}
	sitetest.Must(t, closer.Close())
	_, _, err = h.Mod.ProxyDialer().Dial(ctx, 4242)
	ok(t, err != nil, "missing server dial")

	sitetest.Must(t, h.Mod.Deploy.AddAddress(ctx, active, "10.77.0.9", "alt.proxier.test", "member:1"))
	h.StopJobs()
	f := h.Form()
	f.IP = "127.0.0.2"
	pending := h.Create(f)

	cat := h.Mod.EndpointCatalog()
	list, err := cat.Active(ctx)
	ok(t, err == nil && len(list) == 1 && list[0].ServerID == active && list[0].Name == "nl-1" && list[0].Flag == "🇳🇱" && list[0].Health == "unknown" && !list[0].HealthSince.IsZero() &&
		len(list[0].Endpoints) == 1 && list[0].Endpoints[0].Key == "main" && list[0].Endpoints[0].Host == "nl-1.hosts.proxier.test" && list[0].Endpoints[0].Port == 443 &&
		list[0].Endpoints[0].Credential != "" && list[0].Endpoints[0].Params["path"] != "" && list[0].Endpoints[0].DisplayName == "🇳🇱 Netherlands 1", "Active")
	one, got, err := cat.Server(ctx, active)
	ok(t, err == nil && got && one.Name == "nl-1" && len(one.Endpoints) == 1, "Server active")
	for _, id := range []int64{pending, 4242} {
		_, got, err = cat.Server(ctx, id)
		ok(t, !got && err == nil, "Server inactive")
	}

	hosts, err := h.Mod.ServerHostnames().Servers(ctx)
	ok(t, err == nil && len(hosts) == 2 && hosts[0].ServerID == active && hosts[0].IP == "127.0.0.1" &&
		strings.Join(hosts[0].Hostnames, " ") == "nl-1.hosts.proxier.test alt.proxier.test" &&
		hosts[1].ServerID == pending && strings.Join(hosts[1].Hostnames, " ") == "nl-2.hosts.proxier.test", "hostnames")
	dbtest.MustExec(t, h.App.DB, `UPDATE servers_servers SET state = 'retired' WHERE id = ?`, pending)
	hosts, _ = h.Mod.ServerHostnames().Servers(ctx)
	ok(t, len(hosts) == 1 && hosts[0].Name == "nl-1", "retire pending")
	dbtest.MustExec(t, h.App.DB, `UPDATE servers_servers SET state = 'retired', health = NULL WHERE id = ?`, active)
	hosts, _ = h.Mod.ServerHostnames().Servers(ctx)
	ok(t, len(hosts) == 0, "retire all")

	h2 := serverstest.NewHarness(t, serverstest.StubProxy())
	h2.StallSmoke(true)
	id := h2.Create(h2.Form())
	h2.Drain()
	sitetest.Must(t, h2.Mod.Provision.ActivateAnyway(ctx, id, "admin"))
	msg, got, err = h2.Mod.RenderNotification(ctx, h2.Events("server.activated")[0], h2.App.I18n.Localizer(i18n.EN, nil))
	ok(t, err == nil && got && msg.Title == "🇳🇱 nl-1 is active without a passing proxy test", "forced notify")
}
