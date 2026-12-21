package routing_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery/discoverytest"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mihomo"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	anna       = access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}
	keyLiteral = regexp.MustCompile(`"((?:routing|services|lists|catalog|refresh|routers|shadowrocket|mihomo|mtvpn|discovery)\.[a-z0-9_.]*[a-z0-9_])"`)
)

func TestImportsOnlyServersPorts(t *testing.T) {
	sitetest.AssertImportsOnly(t, ".", "github.com/tikhonp/proxier/internal/modules/servers/", nil, []string{"routingtest"}, 30)
	sitetest.AssertImportsOnly(t, ".", "github.com/tikhonp/proxier/internal/modules/subscriptions/", nil, []string{"routingtest"}, 30)
}

func TestModuleWiringKeysAndNotifications(t *testing.T) {
	h, ctx := routingtest.New(t), context.Background()
	app := h.App
	_, ok := app.Module("routing")
	h.Check(ok, "module not registered")
	sitetest.AssertJobStepTitles(t, app.I18n, h.Mod.JobTypes())
	sitetest.AssertUsedMessageKeys(t, app.I18n, ".", keyLiteral, func(k string) bool {
		return strings.HasSuffix(k, "_") || (strings.HasPrefix(k, "routing.") && !strings.HasPrefix(k, "routing.subject."))
	})

	n, notifying, notifyIf := 0, map[string]bool{}, map[string]func(map[string]any) bool{}
	for _, e := range app.Events.Types() {
		if e.Module != "routing" {
			continue
		}
		n++
		h.Check(app.I18n.Has("event."+e.Name), "%s missing event key", e.Name)
		if e.Notify || e.NotifyIf != nil {
			notifying[e.Name], notifyIf[e.Name] = true, e.NotifyIf
			h.Check(app.I18n.Has("notify."+e.Name) && app.I18n.Has("notify."+e.Name+".body") && e.Emoji != "", "%s missing notify texts/emoji", e.Name)
		}
	}
	h.Check(n == len(routing.Events) && n == 42, "events count=%d, want 42", n)
	for _, name := range []string{"routing.snapshot_rejected", "routing.refresh_failing", "routing.refresh_digest", "routing.catalog_refresh_failed",
		"routing.router_sync_failed", "routing.router_recovered", "routing.drift_detected", "routing.unmanaged_tags_found", "routing.shadowrocket_agent_session_opened", "routing.mihomo_agent_session_opened"} {
		h.Check(notifying[name], "%s must notify", name)
		delete(notifying, name)
	}
	h.Check(len(notifying) == 0, "unexpected notifying: %v", notifying)
	for name, cases := range map[string][]struct {
		p    map[string]any
		want bool
	}{
		"routing.snapshot_rejected":  {{map[string]any{"in_round": true}, false}, {map[string]any{"in_round": false}, true}},
		"routing.refresh_digest":     {{map[string]any{"changed": 0.0}, false}, {map[string]any{"failing": 1.0}, true}, {map[string]any{"changed": 2}, true}},
		"routing.router_sync_failed": {{map[string]any{"final": false}, false}, {map[string]any{"final": true}, true}},
		"routing.router_recovered":   {{map[string]any{"notified": false}, false}, {map[string]any{"notified": true}, true}},
		"routing.drift_detected":     {{map[string]any{"repair": true}, false}, {map[string]any{"repair": false}, true}},
	} {
		for _, c := range cases {
			h.Check(notifyIf[name](c.p) == c.want, "%s(%v) wrong", name, c.p)
		}
	}

	for key, want := range map[string]string{
		"routing.refresh_at": "04:00", "routing.catalog_at": "04:30", "routing.shrink_min": "20", "routing.shrink_pct": "50",
		"routing.github_token": "", "routing.sync_delay": "5s", "routing.drift_every": "6h0m0s", "routing.drift_repair": "true",
	} {
		v, err := app.Settings.Lookup(ctx, key)
		name := strings.TrimPrefix(key, "routing.")
		h.Check(err == nil && v.Value == want && v.IsDefault && app.I18n.Has("settings.field.routing."+name) && app.I18n.Has("settings.field.routing."+name+".help"), "%s: %+v %v", key, v, err)
	}
	for key, bad := range map[string]string{"routing.refresh_at": "4:00", "routing.catalog_at": "24:00", "routing.shrink_pct": "100", "routing.shrink_min": "0", "routing.sync_delay": "11m0s", "routing.drift_every": "30m0s"} {
		_, ok := app.Settings.Set(ctx, "admin", "routing", map[string]string{key: bad}).(settings.FieldErrors)
		h.Check(ok, "%s=%s accepted", key, bad)
	}
	sitetest.Must(t, app.Settings.Set(ctx, "admin", "routing", map[string]string{"routing.github_token": "ghp_x", "routing.refresh_at": "23:59"}))
	h.Check(len(h.Mod.Nav()) == 7 && h.Count(`SELECT count(*) FROM routing_lists WHERE name = 'Main' AND is_default = 1`) == 1, "nav or Main default missing")
	sitetest.MustContain(t, h.Login.MustGet("/"), `href="/routing/services"`, `href="/routing/lists"`, `href="/routing/search"`, `href="/routing/mihomo"`)

	// Notification texts (EN + RU).
	h.Up.V2fly("netflix", "netflix.com\n")
	svc := services.Subject(h.Upstream("v2fly:netflix"))
	_, rid := h.Router("Home", 0)
	rtr := events.IntSubject("router", rid)
	en, ru := app.I18n.Localizer(i18n.EN, time.UTC), app.I18n.Localizer(i18n.RU, time.UTC)
	problem := "Proxier can't reach the router 10.20.1.1:22: connection refused. Nothing was changed on the router."
	for _, c := range []struct {
		e                  events.Event
		enT, enB, ruT, ruB string
	}{
		{events.Event{Type: "routing.snapshot_rejected", Subject: svc, Payload: map[string]any{"reason": "shrink", "old_count": 212.0, "new_count": 83.0, "lost_pct": 61.0}},
			"netflix: new snapshot held back", "It has 83 domains instead of 212 (a 61 % drop). Targets keep the old list until you decide.",
			"netflix: новый снимок задержан", "В нём 83 домена вместо 212 (потеря 61 %). Цели сохраняют прежний список, пока вы не решите."},
		{events.Event{Type: "routing.snapshot_rejected", Subject: svc, Payload: map[string]any{"reason": "empty", "old_count": 1.0, "new_count": 0.0, "lost_pct": 100.0}},
			"netflix: new snapshot held back", "It has 0 domains instead of 1 (it came back empty). Targets keep the old list until you decide.",
			"netflix: новый снимок задержан", "В нём 0 доменов вместо 1 (он пришёл пустым). Цели сохраняют прежний список, пока вы не решите."},
		{events.Event{Type: "routing.refresh_failing", Subject: svc, Payload: map[string]any{"failures": 3.0, "error": "HTTP 404"}},
			"netflix: refresh failing", "3 failures in a row: HTTP 404. Targets keep the last good list.",
			"netflix: обновление не удаётся", "3 неудачи подряд: HTTP 404. Цели сохраняют последний удачный список."},
		{events.Event{Type: "routing.refresh_digest", Subject: events.Subject{Type: "routing", ID: "refresh"}, Payload: map[string]any{"changed": 2.0, "added": 1284.0, "removed": 1.0, "rejected": 1.0, "failing": 1.0}},
			"Routing refresh: 2 services changed (+1,284 / −1 domains)", "1 held back · 1 started failing",
			"Обновление маршрутизации: изменено 2 сервиса (+1\u00a0284 / −1 доменов)", "1 задержан · 1 начал падать"},
		{events.Event{Type: "routing.refresh_digest", Subject: events.Subject{Type: "routing", ID: "refresh"}, Payload: map[string]any{"changed": 1.0, "added": 3.0}},
			"Routing refresh: 1 service changed (+3 / −0 domains)", "", "Обновление маршрутизации: изменён 1 сервис (+3 / −0 доменов)", ""},
		{events.Event{Type: "routing.refresh_digest", Subject: events.Subject{Type: "routing", ID: "refresh"}, Payload: map[string]any{"rejected": 5.0, "still_failing": 2.0}},
			"Routing refresh: no changes", "5 held back · 2 still failing", "Обновление маршрутизации: без изменений", "5 задержано · 2 всё ещё падают"},
		{events.Event{Type: "routing.catalog_refresh_failed", Subject: events.Subject{Type: "routing", ID: "catalog"}, Payload: map[string]any{"source": "v2fly", "error": "HTTP 502", "since": "2026-10-06T04:30:00.000Z"}},
			"Catalog: v2fly failing since 6 Oct", "HTTP 502. Search has no catalog of it yet.", "Каталог: v2fly не обновляется с 6 окт", "HTTP 502. В поиске его каталога ещё нет."},
		{events.Event{Type: "routing.router_sync_failed", Subject: rtr, Payload: map[string]any{"step": "connect", "error": problem, "attempt": 4.0, "final": true}},
			"Home: sync gave up at connect", problem + " · after 4 attempts", "Home: синхронизация прекращена на шаге connect", problem + " · после 4 попыток"},
		{events.Event{Type: "routing.router_recovered", Subject: rtr, Payload: map[string]any{"failures": 4.0, "notified": true}},
			"Home is in sync again", "After 4 failed attempts.", "Home снова синхронизирован", "После 4 неудачных попыток."},
		{events.Event{Type: "routing.drift_detected", Subject: rtr, Payload: map[string]any{"tags": "youtube, netflix"}},
			"Home drifted from what Proxier installed", "Tags: youtube, netflix. Auto-repair is off: open the router to repair.",
			"Home разошёлся с тем, что поставил Proxier", "Теги: youtube, netflix. Автоисправление выключено: откройте роутер, чтобы исправить."},
		{events.Event{Type: "routing.unmanaged_tags_found", Subject: rtr, Payload: map[string]any{"tags": "netflix"}},
			"Home has a tag Proxier didn't install", "netflix. It stays; adopt, remove or ignore it on the router page.",
			"На Home тег, который ставил не Proxier", "netflix. Он остаётся; примите, удалите или игнорируйте его на странице роутера."},
	} {
		for _, l := range []struct {
			loc  *i18n.Localizer
			t, b string
		}{{en, c.enT, c.enB}, {ru, c.ruT, c.ruB}} {
			m, ok, err := h.Mod.RenderNotification(ctx, c.e, l.loc)
			h.Check(err == nil && ok && m.Title == l.t && m.Body == l.b, "%s (%s): %q / %q, want %q / %q", c.e.Type, l.loc.Lang, m.Title, m.Body, l.t, l.b)
		}
	}
	h.RefreshCatalog()
	m, ok, err := h.Mod.RenderNotification(ctx, events.Event{Type: "routing.catalog_refresh_failed", Subject: events.Subject{Type: "routing", ID: "catalog"},
		Payload: map[string]any{"source": "v2fly", "error": "HTTP 502", "since": "2026-10-09T04:30:00.000Z"}}, en)
	h.Check(err == nil && ok && m.Body == "HTTP 502. Search shows its catalog of 8 Oct.", "catalog body: %q (%v %v)", m.Body, ok, err)
}

func TestSubjectsSearchIntegrationsAndDashboard(t *testing.T) {
	h := routingtest.New(t)
	ctx := i18n.WithLocalizer(context.Background(), h.App.I18n.Localizer(i18n.EN, time.UTC))
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.Up.Site("main", "video", "youtube.com", "youtube.com")
	h.Upstream("anthropic")
	h.Upstream("iplist:youtube.com")
	h.Custom("mine", "example.com")
	h.List("Main", 1, 3)

	runID := routingtest.Must(h.Mod.Discovery.Start(ctx, discovery.Start{Owner: 1, Website: "https://www.example.com/x", Via: discovery.ViaDirect}, "admin"))(t)
	tplID := routingtest.Must(h.Mod.Mihomo.CreateTemplate(ctx, routingtest.Owner, "macOS", mihomo.StarterTemplate, "", "admin"))(t)
	lnkID := h.Links.Add(1, "mac-link", "Family", "active")
	cfgID := routingtest.Must(h.Mod.Mihomo.CreateConfig(ctx, routingtest.Owner, mihomo.NewConfig{Name: "Mac mini", TemplateID: tplID, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: lnkID}, "admin"))(t)
	for _, tc := range []struct {
		typ, key, label string
		ids             []string
		wantLen         int
	}{
		{"service", "1", "anthropic", []string{"1", "3", "99", "x"}, 2},
		{"service", "3", "mine", []string{"1", "3"}, 2},
		{"routing_list", "1", "Main", []string{"1", "2"}, 1},
		{"routing", "refresh", "Upstream refresh", []string{"refresh", "catalog", "x"}, 2},
		{"discovery", strconv.FormatInt(runID, 10), "run #1 · www.example.com", []string{strconv.FormatInt(runID, 10), "99"}, 1},
		{"mihomo_template", strconv.FormatInt(tplID, 10), "macOS", []string{strconv.FormatInt(tplID, 10), "99"}, 1},
		{"mihomo_config", strconv.FormatInt(cfgID, 10), "mac-mini", []string{strconv.FormatInt(cfgID, 10), "99"}, 1},
	} {
		got, _ := h.Mod.NameSubjects(ctx, tc.typ, tc.ids)
		h.Check(len(got) == tc.wantLen && got[tc.key].Label == tc.label, "%s: %+v", tc.typ, got)
	}
	for _, tc := range []struct{ q, label, meta, href string }{
		{"anthro", "anthropic", "service · v2fly · 2 domains", "/routing/services/1"},
		{"iplist:you", "youtube.com", "service · iplist · 1 domain", "/routing/services/2"},
		{"MINE", "mine", "service · custom · 1 domain", "/routing/services/3"},
		{"mai", "Main", "routing list · 2 services", "/routing/lists/1"},
		{"macos", "macOS", "Mihomo template · v1 · 1 config", "/routing/mihomo/templates/" + strconv.FormatInt(tplID, 10)},
		{"mac-mi", "mac-mini", "Mihomo config · macOS · Main", "/routing/mihomo/configs/" + strconv.FormatInt(cfgID, 10)},
	} {
		hits, err := h.Mod.Search(ctx, routingtest.Owner, tc.q, 10)
		h.Check(err == nil && len(hits) == 1 && hits[0].Label == tc.label && hits[0].Meta == tc.meta && hits[0].Href == tc.href, "search %q: %+v %v", tc.q, hits, err)
	}
	hits, _ := h.Mod.Search(ctx, routingtest.Owner, "zzz", 10)
	h.Check(len(hits) == 0, "search zzz: %+v", hits)
	sitetest.MustContain(t, h.Login.MustGet("/activity?subject=service:1"), `href="/routing/services/1"`)

	// Chromium integration row
	rows := h.Mod.Integrations(ctx)
	h.Check(len(rows) == 1 && !rows[0].On && strings.Contains(rows[0].State, "no Chromium container"), "unconfigured: %+v", rows)
	b := discoverytest.New()
	hb := routingtest.New(t, routingtest.WithBrowser(b))
	ctxB := i18n.WithLocalizer(context.Background(), hb.App.I18n.Localizer(i18n.EN, time.UTC))
	rows = hb.Mod.Integrations(ctxB)
	hb.Check(rows[0].On && rows[0].State == "connected · HeadlessChrome/131.0.6778.85", "connected: %+v", rows)
	sitetest.MustContain(t, hb.Login.MustGet("/settings/integrations"), "Chromium (discovery)", "connected · HeadlessChrome/131")
	b.Fail(discoverytest.ErrUnreachable)
	rows = hb.Mod.Integrations(ctxB)
	hb.Check(!rows[0].On && strings.HasPrefix(rows[0].State, "unreachable: cdp: dial tcp"), "unreachable: %+v", rows)

	// Dashboard routing area
	hd := routingtest.New(t)
	sitetest.MustNotContain(t, hd.Login.MustGet("/"), "Routers →")
	hd.Up.V2fly("netflix", routingtest.Lines("nf", 0, 40))
	hd.List("Main", hd.Upstream("v2fly:netflix"), hd.Custom("youtube", routingtest.Names("yt", 0, 30)...))
	_, home := hd.Router("Home", 0)
	_, office := hd.Router("Office", 0)
	hd.SyncNow(home)
	hd.SyncNow(office)
	sitetest.MustContain(t, hd.Login.MustGet("/"), ">Routing<", "Routers →", "2 routers in sync", ">Home<", ">Office<", "None waiting for a decision.")

	hd.RouterFake(home).Offline(true)
	hd.SyncNow(home)
	hd.RouterFake(office).DeleteEntries("youtube", 3)
	hd.RouterFake(office).Seed("old-work", routeros.Entry{Name: "work.example"})
	sitetest.Must(t, hd.App.Settings.Set(context.Background(), "admin", "routing", map[string]string{"routing.drift_repair": "false"}))
	hd.RunSched(routers.JobDriftRound)
	_, third := hd.Router("Third", 0)
	hd.SyncNow(third)
	body := hd.Login.MustGet("/")
	sitetest.MustContain(t, body, ">Home<", "sync failed at connect", ">Office<", "drift: youtube", "1 router in sync")
	sitetest.MustNotContain(t, body, ">Third<")
	hd.Up.V2fly("netflix", routingtest.Lines("nf", 0, 4))
	hd.RunSched("routing.refresh_round")
	sitetest.MustContain(t, hd.Login.MustGet("/"), ">netflix<", "90 % drop", "0 services changed (+0 / −0 domains) · 1 rejected")
}

func TestOwnershipRegistrarPruneAndServersGuard(t *testing.T) {
	// Ownership handover + registrar port.
	h, ctx := routingtest.New(t), context.Background()
	handOver := func() {
		ev := events.Event{Type: "member.removed", Subject: events.IntSubject("member", 2),
			Payload: map[string]any{"username": "anna", "heir": float64(1), "heir_username": "admin", "sessions": float64(0)}}
		sitetest.Must(t, h.App.DB.Write(ctx, func(tx *sqlx.Tx) error { return h.Mod.Subscribers()[0].Handle(ctx, tx, ev) }))
	}
	handOver()
	h.Check(len(h.Events("routing.handed_over")) == 0, "empty handover recorded event")
	h.Up.V2fly("anthropic", "anthropic.com\n")
	shared, svc := h.Upstream("v2fly:anthropic"), h.CustomOf(anna, "annasite", "anna.example")
	list := h.ListOf(anna, "Anna list", svc, shared)
	_, rtID := h.Router("anna-router", list, routingtest.OwnedBy(anna))
	annaSubs := access.Who{Member: 2, Grant: anna.Grant.With(access.Subscriptions, access.LevelOwn)}
	annaLink := h.Links.Add(2, "anna-link", "Family", "active")
	mtplID := routingtest.Must(h.Mod.Mihomo.CreateTemplate(ctx, annaSubs, "Anna macOS", mihomo.StarterTemplate, "", "member:2"))(t)
	mcfgID := routingtest.Must(h.Mod.Mihomo.CreateConfig(ctx, annaSubs, mihomo.NewConfig{Name: "anna-mac", TemplateID: mtplID, ListID: list, LinkMode: mihomo.LinkExisting, LinkID: annaLink}, "member:2"))(t)
	owned, err := h.Mod.OwnedSubjects(ctx, 2)
	wantOwned := map[events.Subject]bool{
		events.IntSubject("routing_list", list): true, events.IntSubject("router", rtID): true, events.IntSubject("service", svc): true,
		events.IntSubject("mihomo_template", mtplID): true, events.IntSubject("mihomo_config", mcfgID): true,
	}
	for _, s := range owned {
		h.Check(wantOwned[s], "unexpected owned subject %s", s)
		delete(wantOwned, s)
	}
	h.Check(err == nil && len(wantOwned) == 0, "owned: %v missing %v err=%v", owned, wantOwned, err)
	for _, c := range []struct {
		s     events.Subject
		owner int64
		ok    bool
	}{
		{events.IntSubject("routing_list", list), 2, true}, {events.IntSubject("router", rtID), 2, true}, {events.IntSubject("service", svc), 2, true},
		{events.IntSubject("mihomo_template", mtplID), 2, true}, {events.IntSubject("mihomo_config", mcfgID), 2, true},
		{events.IntSubject("service", shared), 0, false}, {events.IntSubject("routing_list", 9999), 0, false}, {events.IntSubject("server", list), 0, false},
	} {
		owner, ok, err := h.Mod.Owner(ctx, c.s)
		h.Check(err == nil && owner == c.owner && ok == c.ok, "Owner(%s) = (%d, %v, %v)", c.s, owner, ok, err)
	}
	handOver()
	handOver()
	r, err := h.Mod.Routers.Get(ctx, rtID, access.Owner(1))
	mt, errMT := h.Mod.Mihomo.GetTemplate(ctx, mtplID, access.Owner(1))
	mc, errMC := h.Mod.Mihomo.GetConfig(ctx, mcfgID, access.Owner(1))
	ev := h.Events("routing.handed_over")
	h.Check(h.Count(`SELECT (SELECT count(*) FROM routing_lists WHERE owner_id=2)+(SELECT count(*) FROM routing_routers WHERE owner_id=2)+(SELECT count(*) FROM routing_services WHERE owner_id=2)+(SELECT count(*) FROM routing_mihomo_templates WHERE owner_id=2)+(SELECT count(*) FROM routing_mihomo_configs WHERE owner_id=2)`) == 0 &&
		err == nil && r.ListID == list && errMT == nil && mt.OwnerID == 1 && errMC == nil && mc.OwnerID == 1 &&
		len(ev) == 1 && ev[0].Subject.String() == "member:2" && ev[0].Actor == events.ActorSystem &&
		ev[0].Payload["from"] == "anna" && ev[0].Payload["to"] == "admin" && ev[0].Payload["lists"] == float64(1) &&
		ev[0].Payload["routers"] == float64(1) && ev[0].Payload["services"] == float64(1) &&
		ev[0].Payload["mihomo_templates"] == float64(1) && ev[0].Payload["mihomo_configs"] == float64(1), "handover: %+v %v %+v %v %+v %v %+v", r, err, mt, errMT, mc, errMC, ev)

	h2 := routingtest.New(t)
	port, errRB, reg := h2.Mod.RouterRegistrar(), errors.New("rollback"), routing.RouterRegistration{Name: "Parents", Host: "10.20.3.1"}
	regTx := func(rr routing.RouterRegistration) (out routing.RegisteredRouter, err error) {
		err = h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error { out, err = port.Register(ctx, tx, routingtest.Owner, rr, "admin"); return err })
		return out, err
	}
	err = h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		routingtest.Must(port.Register(ctx, tx, routingtest.Owner, reg, "admin"))(t)
		return errRB
	})
	rs, _ := port.Routers(ctx, access.All)
	h2.Check(errors.Is(err, errRB) && len(rs) == 0, "rollback: %v %v", err, rs)
	parents := routingtest.Must(regTx(reg))(t)
	_, errVal := regTx(routing.RouterRegistration{Name: "Parents", Host: "http://x", Port: 70000, ListID: 999})
	h2.Check(parents.List == "Main" && parents.State == "awaiting" && parents.Host == "10.20.3.1:22" && errors.As(errVal, new(routing.FieldErrors)), "register: %+v val=%v", parents, errVal)

	annaList, scope := h2.ListOf(anna, "Anna list"), anna.Scope(access.Routing).Writable()
	ls, _ := port.Lists(ctx, scope)
	rsAnna, errAnna := port.Routers(ctx, scope)
	_, errCross := port.Router(ctx, parents.ID, scope)
	errDef := h2.Mod.Lists.MakeDefault(ctx, annaList, anna.Scope(access.Routing), "member:2")
	h2.Check(len(ls) == 1 && ls[0].ID == annaList && errAnna == nil && len(rsAnna) == 0 && errors.Is(errCross, routing.ErrRouterNotFound) && errors.As(errDef, new(*access.ForbiddenError)), "scope: %+v %+v %v %v %v", ls, rsAnna, errAnna, errCross, errDef)

	ac := routingtest.Conn(routerostest.New(t, h2.Key()), nil)
	annaReg := routing.RouterRegistration{Name: "anna-dacha", Host: ac.Host, Port: ac.Port}
	err = h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := port.Register(ctx, tx, anna, annaReg, "member:2")
		return err
	})
	var regFE routing.FieldErrors
	h2.Check(errors.As(err, &regFE) && regFE["list"] != "", "anna registers on member 1's default list: %v", err)
	annaReg.ListID = annaList
	var annaGot routing.RegisteredRouter
	sitetest.Must(t, h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		annaGot, err = port.Register(ctx, tx, anna, annaReg, "member:2")
		return err
	}))
	rsAnna, errAnna = port.Routers(ctx, scope)
	h2.Check(errAnna == nil && len(rsAnna) == 1 && rsAnna[0].ID == annaGot.ID, "anna's routers after: %+v %v", rsAnna, errAnna)
	none := access.Who{Member: 3}
	err = h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := port.Register(ctx, tx, none, routing.RouterRegistration{Name: "x", Host: "10.0.0.9"}, "member:3")
		return err
	})
	h2.Check(errors.As(err, new(*access.ForbiddenError)), "member without routing registers: %v", err)
	_, err = h2.Mod.Routers.Remove(ctx, annaGot.ID, access.All, false, "admin")
	sitetest.Must(t, err)

	sitetest.Must(t, h2.Mod.Lists.MakeDefault(ctx, annaList, access.All, "member:1"))
	def, _ := store.DefaultList(ctx, h2.App.DB.R)
	h2.Check(def.ID == annaList, "default: %+v", def)

	_, viaJump := h2.Router("Office", 0, routingtest.ViaJump())
	c := routingtest.Conn(routerostest.New(t, h2.Key()), nil)
	dacha := routingtest.Must(regTx(routing.RouterRegistration{Name: "Dacha", Host: c.Host, Port: c.Port, JumpHost: "jump-host", JumpPort: 2222, JumpUser: "admin", Tailnet: true}))(t)
	jumps, err := port.JumpHosts(ctx, access.All)
	line, _, _ := h2.App.SSH.PublicKey(ctx)
	vj, _ := port.Router(ctx, viaJump, access.All)
	h2.Check(err == nil && len(jumps) == 2 && jumps[0].Pinned && !jumps[1].Pinned &&
		vj.KeyCommands == routeros.KeyCommands("proxier", line) && strings.Contains(html.UnescapeString(h2.Login.MustGet("/routing/routers/new")), vj.KeyCommands), "jumps/keys: %+v %v", jumps, err)

	h2.Exec(`UPDATE routing_routers SET jump_host='', jump_port=22, jump_user='', tailnet=0 WHERE id=?`, dacha.ID)
	h2.RunSched(routers.JobProbeRound)
	dr, _ := port.Router(ctx, dacha.ID, access.All)
	h2.Exec(`UPDATE routing_routers SET state='removing', awaiting_until=NULL WHERE id IN (?, ?)`, viaJump, parents.ID)
	all, _ := port.Routers(ctx, access.All)
	_, _ = h2.Mod.Routers.Remove(ctx, dacha.ID, access.All, false, "admin")
	_, errGone := port.Router(ctx, dacha.ID, access.All)
	h2.Check(dr.State == "active" && !dr.ConnectedAt.IsZero() && len(all) == 1 && all[0].Name == "Dacha" && errors.Is(errGone, routing.ErrRouterNotFound), "probed/removing/gone")

	// Prune across all tables.
	hp := routingtest.New(t)
	refresh := func(id int64) { routingtest.Must(hp.Mod.Refresh.Refresh(ctx, id, false, "admin"))(t) }
	hp.Up.V2fly("a", routingtest.Lines("a", 0, 100))
	hp.Up.V2fly("b", routingtest.Lines("b", 0, 100))
	hp.Up.V2fly("c", "c.com\n")
	a, b := hp.Upstream("v2fly:a"), hp.Upstream("v2fly:b")
	for _, n := range []int{110, 10} {
		hp.Up.V2fly("a", routingtest.Lines("a", 0, n))
		refresh(a)
	}
	w, _, _ := hp.Mod.Refresh.Waiting(ctx, a)
	sitetest.Must(t, hp.Mod.Refresh.Dismiss(ctx, a, w.ID, "admin"))
	hp.Up.V2fly("a", routingtest.Lines("a", 0, 20))
	refresh(a)
	hp.Up.V2fly("b", routingtest.Lines("b", 0, 5))
	refresh(b)
	hp.Advance(91 * 24 * time.Hour)
	for _, n := range []int{111, 112} {
		hp.Up.V2fly("a", routingtest.Lines("a", 0, n))
		refresh(a)
	}
	hp.RefreshCatalog()
	hp.Exec(`INSERT INTO routing_catalog_entries (source, generation, kind, name) VALUES ('v2fly', 0, 'list', 'old'), ('iplist:main', 7, 'site', 'cut')`)
	hp.Exec(`INSERT INTO routing_catalog_domains (source, generation, name, domain, exact) VALUES ('v2fly', 0, 'old', 'old.com', 0)`)
	hp.Exec(`INSERT INTO routing_catalog_includes (generation, list, included) VALUES (0, 'old', 'c')`)
	srID, _ := hp.Mod.Shadowrocket.Create(ctx, routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: "[Rule]\n"}, "admin")
	at := func(d time.Duration) string { return hp.Clock().Add(d).UTC().Format(db.TimeLayout) }
	hp.Exec(`INSERT INTO routing_shadowrocket_fetches (config_id, at, ip) VALUES (?, ?, '192.0.2.9'), (?, ?, '192.0.2.9')`, srID, at(-91*24*time.Hour), srID, at(-89*24*time.Hour))
	hp.Exec(`INSERT INTO routing_imports (state, created_at) VALUES ('done', ?), ('preview', ?), ('running', ?), ('done', ?)`, at(-31*24*time.Hour), at(-31*24*time.Hour), at(-31*24*time.Hour), at(-29*24*time.Hour))
	_, ra := hp.Router("A", 0)
	_, rb := hp.Router("B", 0)
	oldSync, newSync := at(-100*24*time.Hour), at(-time.Hour)
	for range 25 {
		hp.Exec(`INSERT INTO routing_syncs (router_id, kind, state, started_at) VALUES (?, 'sync', 'done', ?)`, ra, oldSync)
	}
	hp.Exec(`INSERT INTO routing_syncs (router_id, kind, state, started_at) VALUES (?, 'sync', 'done', ?), (?, 'sync', 'done', ?), (?, 'sync', 'done', ?)`, rb, oldSync, rb, oldSync, rb, newSync)
	hp.Exec(`INSERT INTO routing_tests (form, state, created_at) VALUES ('{}', 'failed', ?), ('{}', 'failed', ?)`, newSync, at(-25*time.Hour))
	st, e := hp.Job(hp.RunSched("routing.prune"))
	var kept []string
	sitetest.Must(t, hp.App.DB.R.Select(&kept, `SELECT service_id||':'||status||':'||suffix_count FROM routing_snapshots ORDER BY id`))
	wb, wbOK, _ := hp.Mod.Refresh.Waiting(ctx, b)
	hp.Check(st == "succeeded" && strings.Join(kept, " ") == fmt.Sprintf("%d:accepted:100 %d:rejected:5 %d:superseded:111 %d:accepted:112", b, b, a, a) &&
		wbOK && wb.Count() == 5 &&
		hp.Count(`SELECT count(*) FROM routing_catalog_entries e JOIN routing_catalog_sources s ON s.source=e.source WHERE e.generation<>s.generation`) == 0 &&
		hp.Count(`SELECT count(*) FROM routing_catalog_domains WHERE name='old'`) == 0 &&
		hp.Count(`SELECT count(*) FROM routing_catalog_includes WHERE generation=0`) == 0 &&
		hp.Count(`SELECT count(*) FROM routing_catalog_entries WHERE name='c'`) == 1 &&
		hp.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) == 1 &&
		hp.Count(`SELECT count(*) FROM routing_imports`) == 2 && hp.Count(`SELECT count(*) FROM routing_syncs WHERE router_id=?`, ra) == 20 &&
		hp.Count(`SELECT count(*) FROM routing_syncs WHERE router_id=?`, rb) == 3 && hp.Count(`SELECT count(*) FROM routing_tests`) == 1, "prune: st=%s %s kept=%v", st, e, kept)

	// Servers guard integration (provisioning refused & guard names active server).
	custom := func(rt *routing.Module, tag string, names ...string) int64 {
		id := routingtest.Must(rt.Services.CreateCustom(ctx, services.Custom{Owner: 1, Name: tag, Tag: tag}, "admin"))(t)
		routingtest.Must(rt.Services.SaveCustom(ctx, id, access.All, services.Edit{Name: tag, Tag: tag, Rows: store.Map(names, func(n string) services.DomainRow { return services.DomainRow{Domain: n} })}, "admin"))(t)
		return id
	}
	hs, rt := routingtest.WithServers(t)
	sites := custom(rt, "my-sites", "proxier.test")
	sitetest.Must(t, rt.Lists.Add(ctx, 1, access.All, []int64{sites}, "admin"))
	f := hs.Form()
	_, err = hs.Mod.Provision.Create(ctx, f, "admin")
	fe, ok := errors.AsType[provision.FieldErrors](err)
	routingtest.Check(t, ok && fe["routing"].Key == "servers.err.routed", "create guard: %v", err)
	rec := hs.Login.Post("/servers", url.Values{"ip": {f.IP}, "ssh_port": {strconv.Itoa(f.SSHPort)}, "root_password": {f.RootPassword}, "country": {hs.Country},
		"template": {strconv.FormatInt(hs.TemplateID, 10)}, "version": {"1"}, "param.letsencrypt_email": {"me@example.com"}})
	routingtest.Check(t, rec.Code == 422 && strings.Contains(rec.Body.String(), "is covered by proxier.test"), "form guard: %d", rec.Code)

	sitetest.Must(t, rt.Lists.Remove(ctx, 1, access.All, sites, "admin"))
	id := hs.Create(f)
	hs.Drain()
	routingtest.Check(t, hs.Server(id).State == "active", "server: %s %s", hs.Server(id).State, hs.Server(id).FailedError)
	mine := custom(rt, "mine", "example.com")
	sitetest.Must(t, rt.Lists.Add(ctx, 1, access.All, []int64{mine}, "admin"))
	_, err = rt.Services.SaveCustom(ctx, mine, access.All, services.Edit{Name: "mine", Tag: "mine", Rows: []services.DomainRow{{Domain: "example.com"}, {Domain: "proxier.test"}}}, "admin")
	routingtest.Check(t, errors.As(err, new(*lists.GuardError)), "save guard: %v", err)
	rec = hs.Login.Post("/routing/services/"+strconv.FormatInt(mine, 10)+"/edit", url.Values{"name": {"mine"}, "tag": {"mine"}, "rows": {"1"}, "domain.1": {"hosts.proxier.test"}, "match.1": {"suffix"}, "note.1": {""}})
	routingtest.Check(t, rec.Code == 422 && strings.Contains(rec.Body.String(), "the hostname of nl-1"), "editor guard: %d", rec.Code)

	// Full subscriptions + routing LinkIssuer transaction integration.
	routingtest.Check(t, rt.Mihomo.HasLinks(), "WithServers did not wire Links port")
	subsModI, ok := hs.App.Module("subscriptions")
	routingtest.Check(t, ok, "subscriptions module missing")
	subsMod := subsModI.(*subscriptions.Module)
	subID := routingtest.Must(subsMod.Subs.Create(ctx, 1, "Family", "", "", "admin"))(t)
	sitetest.Must(t, subsMod.Subs.AddServers(ctx, subID, access.All, []int64{id}, "admin"))
	tplID := routingtest.Must(rt.Mihomo.CreateTemplate(ctx, routingtest.Owner, "macOS", mihomo.StarterTemplate, "", "admin"))(t)

	// Validation failure creates neither subscription link nor Mihomo config.
	_, err = rt.Mihomo.CreateConfig(ctx, routingtest.Owner, mihomo.NewConfig{
		Name: "rules", TemplateID: tplID, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID, LinkName: "leaked-link",
	}, "admin")
	routingtest.Check(t, errors.As(err, new(routing.FieldErrors)) && hs.Count(`SELECT count(*) FROM subs_links`) == 0 && hs.Count(`SELECT count(*) FROM routing_mihomo_configs`) == 0, "validation leaked: %v", err)

	// Transaction failure AFTER LinkIssuer.Issue rolls back both the link and config atomically.
	hs.Exec(`CREATE TRIGGER abort_mihomo_insert BEFORE INSERT ON routing_mihomo_configs BEGIN SELECT RAISE(ABORT, 'simulated failure'); END`)
	_, err = rt.Mihomo.CreateConfig(ctx, routingtest.Owner, mihomo.NewConfig{
		Name: "mac-rollback", TemplateID: tplID, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID, LinkName: "rollback-link",
	}, "admin")
	hs.Exec(`DROP TRIGGER abort_mihomo_insert`)
	routingtest.Check(t, err != nil && hs.Count(`SELECT count(*) FROM subs_links`) == 0 && hs.Count(`SELECT count(*) FROM routing_mihomo_configs`) == 0, "tx rollback leaked link: err=%v links=%d", err, hs.Count(`SELECT count(*) FROM subs_links`))

	// Successful LinkCreate commits link + config + list rules_token in one transaction, and serves live Mihomo YAML.
	cfgID := routingtest.Must(rt.Mihomo.CreateConfig(ctx, routingtest.Owner, mihomo.NewConfig{
		Name: "Mac mini", TemplateID: tplID, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID,
	}, "admin"))(t)
	routingtest.Check(t, hs.Count(`SELECT count(*) FROM subs_links WHERE name = 'mac-mini'`) == 1 && hs.Count(`SELECT count(*) FROM routing_mihomo_configs WHERE id = ?`, cfgID) == 1, "atomic commit failed")
	cfgURL := routingtest.Must(rt.Mihomo.ConfigURL(ctx, cfgID, access.All))(t)
	cfgRec := hs.Do(sitetest.Req{Method: "GET", Path: strings.TrimPrefix(cfgURL, "http://proxier.test")})
	routingtest.Check(t, cfgRec.Code == 200 && strings.Contains(cfgRec.Body.String(), "?format=mihomo") && strings.Contains(cfgRec.Body.String(), "/rules.txt"), "served config: %d\n%s", cfgRec.Code, cfgRec.Body.String())
	// Also verify the linked subscription URL serves valid Mihomo proxy-provider YAML.
	linkInfo, okLink, errLink := rt.Mihomo.LinkInfo(ctx, routingtest.Must(rt.Mihomo.GetConfig(ctx, cfgID, access.All))(t).LinkID)
	routingtest.Check(t, errLink == nil && okLink && linkInfo.URL != "", "link info: %+v %v %v", linkInfo, okLink, errLink)
	subRec := hs.Do(sitetest.Req{Method: "GET", Path: strings.TrimPrefix(linkInfo.URL, "http://proxier.test") + "?format=mihomo"})
	routingtest.Check(t, subRec.Code == 200 && strings.Contains(subRec.Body.String(), "proxies:") && strings.Contains(subRec.Body.String(), "type: vless"), "proxy provider: %d\n%s", subRec.Code, subRec.Body.String())
}
