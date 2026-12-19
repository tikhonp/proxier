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
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	anna       = access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}
	keyLiteral = regexp.MustCompile(`"((?:routing|services|lists|catalog|refresh|routers|shadowrocket|mtvpn|discovery)\.[a-z0-9_.]*[a-z0-9_])"`)
)

func lines(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s-%d.com\n", prefix, i)
	}
	return b.String()
}

func TestImportsOnlyServersPorts(t *testing.T) {
	sitetest.AssertImportsOnly(t, ".", "github.com/tikhonp/proxier/internal/modules/servers/", nil, []string{"routingtest"}, 30)
}

func TestModuleWiringKeysAndNotifications(t *testing.T) {
	h, ctx := routingtest.New(t), context.Background()
	app := h.App
	if _, ok := app.Module("routing"); !ok {
		t.Fatal("module not registered")
	}
	sitetest.AssertJobStepTitles(t, app.I18n, h.Mod.JobTypes())
	sitetest.AssertUsedMessageKeys(t, app.I18n, ".", keyLiteral, func(k string) bool {
		return strings.HasSuffix(k, "_") || (strings.HasPrefix(k, "routing.") && !strings.HasPrefix(k, "routing.subject."))
	})

	n, notifying := 0, map[string]bool{}
	notifyIf := map[string]func(map[string]any) bool{}
	for _, e := range app.Events.Types() {
		if e.Module != "routing" {
			continue
		}
		n++
		if !app.I18n.Has("event." + e.Name) {
			t.Errorf("%s missing event key", e.Name)
		}
		if e.Notify || e.NotifyIf != nil {
			notifying[e.Name], notifyIf[e.Name] = true, e.NotifyIf
			if !app.I18n.Has("notify."+e.Name) || !app.I18n.Has("notify."+e.Name+".body") || e.Emoji == "" {
				t.Errorf("%s missing notify texts/emoji", e.Name)
			}
		}
	}
	if n != len(routing.Events) || n != 34 {
		t.Errorf("events count=%d, want 34", n)
	}
	for _, name := range []string{"routing.snapshot_rejected", "routing.refresh_failing", "routing.refresh_digest", "routing.catalog_refresh_failed",
		"routing.router_sync_failed", "routing.router_recovered", "routing.drift_detected", "routing.unmanaged_tags_found", "routing.shadowrocket_agent_session_opened"} {
		if !notifying[name] {
			t.Errorf("%s must notify", name)
		}
		delete(notifying, name)
	}
	if len(notifying) != 0 {
		t.Errorf("unexpected notifying: %v", notifying)
	}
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
			if notifyIf[name](c.p) != c.want {
				t.Errorf("%s(%v) wrong", name, c.p)
			}
		}
	}

	for key, want := range map[string]string{
		"routing.refresh_at": "04:00", "routing.catalog_at": "04:30", "routing.shrink_min": "20", "routing.shrink_pct": "50",
		"routing.github_token": "", "routing.sync_delay": "5s", "routing.drift_every": "6h0m0s", "routing.drift_repair": "true",
	} {
		if v, err := app.Settings.Lookup(ctx, key); err != nil || v.Value != want || !v.IsDefault {
			t.Errorf("%s: %+v %v", key, v, err)
		}
		name := strings.TrimPrefix(key, "routing.")
		if !app.I18n.Has("settings.field.routing."+name) || !app.I18n.Has("settings.field.routing."+name+".help") {
			t.Errorf("%s missing texts", key)
		}
	}
	for key, bad := range map[string]string{"routing.refresh_at": "4:00", "routing.catalog_at": "24:00", "routing.shrink_pct": "100", "routing.shrink_min": "0", "routing.sync_delay": "11m0s", "routing.drift_every": "30m0s"} {
		if _, ok := app.Settings.Set(ctx, "admin", "routing", map[string]string{key: bad}).(settings.FieldErrors); !ok {
			t.Errorf("%s=%s accepted", key, bad)
		}
	}
	sitetest.Must(t, app.Settings.Set(ctx, "admin", "routing", map[string]string{"routing.github_token": "ghp_x", "routing.refresh_at": "23:59"}))
	if len(h.Mod.Nav()) != 6 || h.Count(`SELECT count(*) FROM routing_lists WHERE name = 'Main' AND is_default = 1`) != 1 {
		t.Fatal("nav or Main default missing")
	}
	sitetest.MustContain(t, h.Login.MustGet("/"), `href="/routing/services"`, `href="/routing/lists"`, `href="/routing/search"`)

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
			if m, ok, err := h.Mod.RenderNotification(ctx, c.e, l.loc); err != nil || !ok || m.Title != l.t || m.Body != l.b {
				t.Errorf("%s (%s): %q / %q, want %q / %q", c.e.Type, l.loc.Lang, m.Title, m.Body, l.t, l.b)
			}
		}
	}
	h.StartJobs()
	_, _ = h.Mod.Catalog.RefreshNow(ctx, "admin")
	h.Drain()
	if m, ok, err := h.Mod.RenderNotification(ctx, events.Event{Type: "routing.catalog_refresh_failed", Subject: events.Subject{Type: "routing", ID: "catalog"},
		Payload: map[string]any{"source": "v2fly", "error": "HTTP 502", "since": "2026-10-09T04:30:00.000Z"}}, en); err != nil || !ok || m.Body != "HTTP 502. Search shows its catalog of 8 Oct." {
		t.Errorf("catalog body: %q (%v %v)", m.Body, ok, err)
	}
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

	if got, _ := h.Mod.NameSubjects(ctx, "service", []string{"1", "3", "99", "x"}); len(got) != 2 || got["1"].Label != "anthropic" || got["3"].Label != "mine" {
		t.Errorf("services: %+v", got)
	}
	if got, _ := h.Mod.NameSubjects(ctx, "routing_list", []string{"1", "2"}); len(got) != 1 || got["1"].Label != "Main" {
		t.Errorf("lists: %+v", got)
	}
	if got, _ := h.Mod.NameSubjects(ctx, "routing", []string{"refresh", "catalog", "x"}); len(got) != 2 || got["refresh"].Label != "Upstream refresh" {
		t.Errorf("routing: %+v", got)
	}
	runID, err := h.Mod.Discovery.Start(ctx, discovery.Start{Owner: 1, Website: "https://www.example.com/x", Via: discovery.ViaDirect}, "admin")
	sitetest.Must(t, err)
	if got, _ := h.Mod.NameSubjects(ctx, "discovery", []string{strconv.FormatInt(runID, 10), "99"}); len(got) != 1 || got["1"].Label != "run #1 · www.example.com" {
		t.Errorf("discovery: %+v", got)
	}
	for _, tc := range []struct{ q, label, meta, href string }{
		{"anthro", "anthropic", "service · v2fly · 2 domains", "/routing/services/1"},
		{"iplist:you", "youtube.com", "service · iplist · 1 domain", "/routing/services/2"},
		{"MINE", "mine", "service · custom · 1 domain", "/routing/services/3"},
		{"mai", "Main", "routing list · 2 services", "/routing/lists/1"},
	} {
		if hits, err := h.Mod.Search(ctx, routingtest.Owner, tc.q, 10); err != nil || len(hits) != 1 || hits[0].Label != tc.label || hits[0].Meta != tc.meta || hits[0].Href != tc.href {
			t.Errorf("search %q: %+v %v", tc.q, hits, err)
		}
	}
	if hits, _ := h.Mod.Search(ctx, routingtest.Owner, "zzz", 10); len(hits) != 0 {
		t.Errorf("search zzz: %+v", hits)
	}
	sitetest.MustContain(t, h.Login.MustGet("/activity?subject=service:1"), `href="/routing/services/1"`)

	// Chromium integration row
	if rows := h.Mod.Integrations(ctx); len(rows) != 1 || rows[0].On || !strings.Contains(rows[0].State, "no Chromium container") {
		t.Fatalf("unconfigured: %+v", rows)
	}
	b := discoverytest.New()
	hb := routingtest.New(t, routingtest.WithBrowser(b))
	ctxB := i18n.WithLocalizer(context.Background(), hb.App.I18n.Localizer(i18n.EN, time.UTC))
	if rows := hb.Mod.Integrations(ctxB); !rows[0].On || rows[0].State != "connected · HeadlessChrome/131.0.6778.85" {
		t.Fatalf("connected: %+v", rows)
	}
	sitetest.MustContain(t, hb.Login.MustGet("/settings/integrations"), "Chromium (discovery)", "connected · HeadlessChrome/131")
	b.Fail(discoverytest.ErrUnreachable)
	if rows := hb.Mod.Integrations(ctxB); rows[0].On || !strings.HasPrefix(rows[0].State, "unreachable: cdp: dial tcp") {
		t.Fatalf("unreachable: %+v", rows)
	}

	// Dashboard routing area
	hd := routingtest.New(t)
	sitetest.MustNotContain(t, hd.Login.MustGet("/"), "Routers →")
	hd.Up.V2fly("netflix", lines("nf", 40))
	hd.List("Main", hd.Upstream("v2fly:netflix"), hd.Custom("youtube", strings.Fields(lines("yt", 30))...))
	_, home := hd.Router("Home", 0)
	_, office := hd.Router("Office", 0)
	hd.StartJobs()
	for _, id := range []int64{home, office} {
		_, err := hd.Mod.Routers.SyncNow(context.Background(), id, access.All, "admin")
		sitetest.Must(t, err)
	}
	hd.Settle()
	sitetest.MustContain(t, hd.Login.MustGet("/"), ">Routing<", "Routers →", "2 routers in sync", ">Home<", ">Office<", "None waiting for a decision.")

	hd.RouterFake(home).Offline(true)
	_, _ = hd.Mod.Routers.SyncNow(context.Background(), home, access.All, "admin")
	hd.Settle()
	hd.RouterFake(office).DeleteEntries("youtube", 3)
	hd.RouterFake(office).Seed("old-work", routeros.Entry{Name: "work.example"})
	sitetest.Must(t, hd.App.Settings.Set(context.Background(), "admin", "routing", map[string]string{"routing.drift_repair": "false"}))
	hd.RunSchedule(routers.JobDriftRound)
	hd.Settle()
	_, third := hd.Router("Third", 0)
	_, _ = hd.Mod.Routers.SyncNow(context.Background(), third, access.All, "admin")
	hd.Settle()
	body := hd.Login.MustGet("/")
	sitetest.MustContain(t, body, ">Home<", "sync failed at connect", ">Office<", "drift: youtube", "1 router in sync")
	sitetest.MustNotContain(t, body, ">Third<")
	hd.Up.V2fly("netflix", lines("nf", 4))
	hd.RunSchedule("routing.refresh_round")
	hd.Settle()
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
	if len(h.Events("routing.handed_over")) != 0 {
		t.Fatal("empty handover recorded event")
	}
	h.Up.V2fly("anthropic", "anthropic.com\n")
	shared, svc := h.Upstream("v2fly:anthropic"), h.CustomOf(anna, "annasite", "anna.example")
	list := h.ListOf(anna, "Anna list", svc, shared)
	_, rtID := h.Router("anna-router", list, routingtest.OwnedBy(anna))
	if got, err := h.Mod.OwnedSubjects(ctx, 2); err != nil || len(got) != 3 {
		t.Fatalf("owned: %v %v", got, err)
	}
	for _, c := range []struct {
		s     events.Subject
		owner int64
		ok    bool
	}{
		{events.IntSubject("routing_list", list), 2, true}, {events.IntSubject("service", svc), 2, true},
		{events.IntSubject("service", shared), 0, false}, {events.IntSubject("server", list), 0, false},
	} {
		if owner, ok, err := h.Mod.Owner(ctx, c.s); err != nil || owner != c.owner || ok != c.ok {
			t.Errorf("Owner(%s) = (%d, %v, %v)", c.s, owner, ok, err)
		}
	}
	handOver()
	handOver()
	if h.Count(`SELECT (SELECT count(*) FROM routing_lists WHERE owner_id=2)+(SELECT count(*) FROM routing_routers WHERE owner_id=2)+(SELECT count(*) FROM routing_services WHERE owner_id=2)`) != 0 ||
		len(h.Events("routing.handed_over")) != 1 {
		t.Fatal("handover failed")
	}
	if r, err := h.Mod.Routers.Get(ctx, rtID, access.Owner(1)); err != nil || r.ListID != list {
		t.Fatalf("heir router: %+v %v", r, err)
	}

	h2 := routingtest.New(t)
	port := h2.Mod.RouterRegistrar()
	errRB := errors.New("rollback")
	reg := routing.RouterRegistration{Name: "Parents", Host: "10.20.3.1"}
	if err := h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := port.Register(ctx, tx, routingtest.Owner, reg, "admin")
		sitetest.Must(t, err)
		return errRB
	}); !errors.Is(err, errRB) {
		t.Fatal(err)
	}
	if rs, _ := port.Routers(ctx, access.All); len(rs) != 0 {
		t.Fatalf("rolled back persisted")
	}
	var parents routing.RegisteredRouter
	sitetest.Must(t, h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		parents, err = port.Register(ctx, tx, routingtest.Owner, reg, "admin")
		return err
	}))
	if parents.List != "Main" || parents.State != "awaiting" || parents.Host != "10.20.3.1:22" {
		t.Fatalf("registered: %+v", parents)
	}
	if err := h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := port.Register(ctx, tx, routingtest.Owner, routing.RouterRegistration{Name: "Parents", Host: "http://x", Port: 70000, ListID: 999}, "admin")
		return err
	}); !errors.As(err, new(routing.FieldErrors)) {
		t.Fatalf("validation: %v", err)
	}
	annaList := h2.ListOf(anna, "Anna list")
	scope := anna.Scope(access.Routing).Writable()
	if ls, _ := port.Lists(ctx, scope); len(ls) != 1 || ls[0].ID != annaList {
		t.Fatalf("anna lists: %+v", ls)
	}
	if _, err := port.Router(ctx, parents.ID, scope); !errors.Is(err, routing.ErrRouterNotFound) {
		t.Fatalf("cross-member read: %v", err)
	}
	if err := h2.Mod.Lists.MakeDefault(ctx, annaList, anna.Scope(access.Routing), "member:2"); !errors.As(err, new(*access.ForbiddenError)) {
		t.Errorf("anna MakeDefault: %v", err)
	}
	sitetest.Must(t, h2.Mod.Lists.MakeDefault(ctx, annaList, access.All, "member:1"))
	if l, _ := store.DefaultList(ctx, h2.App.DB.R); l.ID != annaList {
		t.Fatalf("default: %+v", l)
	}
	_, viaJump := h2.Router("Office", 0, routingtest.ViaJump())
	fake := routerostest.New(t, h2.Key())
	c := routingtest.Conn(fake, nil)
	var dachaID int64
	sitetest.Must(t, h2.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		out, err := port.Register(ctx, tx, routingtest.Owner, routing.RouterRegistration{Name: "Dacha", Host: c.Host, Port: c.Port, JumpHost: "jump-host", JumpPort: 2222, JumpUser: "admin", Tailnet: true}, "admin")
		dachaID = out.ID
		return err
	}))
	if jumps, err := port.JumpHosts(ctx, access.All); err != nil || len(jumps) != 2 || !jumps[0].Pinned || jumps[1].Pinned {
		t.Fatalf("jumps: %+v %v", jumps, err)
	}
	line, _, _ := h2.App.SSH.PublicKey(ctx)
	if r, _ := port.Router(ctx, viaJump, access.All); r.KeyCommands != routeros.KeyCommands("proxier", line) || !strings.Contains(html.UnescapeString(h2.Login.MustGet("/routing/routers/new")), r.KeyCommands) {
		t.Fatal("key commands mismatch")
	}
	h2.Exec(`UPDATE routing_routers SET jump_host='', jump_port=22, jump_user='', tailnet=0 WHERE id=?`, dachaID)
	h2.StartJobs()
	h2.RunSchedule(routers.JobProbeRound)
	h2.Settle()
	if r, _ := port.Router(ctx, dachaID, access.All); r.State != "active" || r.ConnectedAt.IsZero() {
		t.Fatalf("probed: %+v", r)
	}
	h2.Exec(`UPDATE routing_routers SET state='removing', awaiting_until=NULL WHERE id IN (?, ?)`, viaJump, parents.ID)
	if all, _ := port.Routers(ctx, access.All); len(all) != 1 || all[0].Name != "Dacha" {
		t.Fatalf("removing filter: %+v", all)
	}
	_, _ = h2.Mod.Routers.Remove(ctx, dachaID, access.All, false, "admin")
	if _, err := port.Router(ctx, dachaID, access.All); !errors.Is(err, routing.ErrRouterNotFound) {
		t.Fatal("removed router found")
	}

	// Prune across all tables.
	hp := routingtest.New(t)
	refresh := func(id int64) { _, err := hp.Mod.Refresh.Refresh(ctx, id, false, "admin"); sitetest.Must(t, err) }
	hp.Up.V2fly("a", lines("a", 100))
	hp.Up.V2fly("b", lines("b", 100))
	hp.Up.V2fly("c", "c.com\n")
	a, b := hp.Upstream("v2fly:a"), hp.Upstream("v2fly:b")
	hp.Up.V2fly("a", lines("a", 110))
	refresh(a)
	hp.Up.V2fly("a", lines("a", 10))
	refresh(a)
	w, _, _ := hp.Mod.Refresh.Waiting(ctx, a)
	sitetest.Must(t, hp.Mod.Refresh.Dismiss(ctx, a, w.ID, "admin"))
	hp.Up.V2fly("a", lines("a", 20))
	refresh(a)
	hp.Up.V2fly("b", lines("b", 5))
	refresh(b)
	hp.Advance(91 * 24 * time.Hour)
	hp.Up.V2fly("a", lines("a", 111))
	refresh(a)
	hp.Up.V2fly("a", lines("a", 112))
	refresh(a)
	hp.StartJobs()
	_, _ = hp.Mod.Catalog.RefreshNow(ctx, "admin")
	hp.Drain()
	hp.Exec(`INSERT INTO routing_catalog_entries (source, generation, kind, name) VALUES ('v2fly', 0, 'list', 'old')`)
	hp.Exec(`INSERT INTO routing_catalog_domains (source, generation, name, domain, exact) VALUES ('v2fly', 0, 'old', 'old.com', 0)`)
	srID, _ := hp.Mod.Shadowrocket.Create(ctx, routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: "[Rule]\n"}, "admin")
	at := func(d time.Duration) string { return hp.Clock().Add(d).UTC().Format(db.TimeLayout) }
	for _, ts := range []string{at(-91 * 24 * time.Hour), at(-89 * 24 * time.Hour)} {
		hp.Exec(`INSERT INTO routing_shadowrocket_fetches (config_id, at, ip) VALUES (?, ?, '192.0.2.9')`, srID, ts)
	}
	for _, st := range []struct {
		state string
		age   time.Duration
	}{{"done", -31 * 24 * time.Hour}, {"preview", -31 * 24 * time.Hour}, {"running", -31 * 24 * time.Hour}, {"done", -29 * 24 * time.Hour}} {
		hp.Exec(`INSERT INTO routing_imports (state, created_at) VALUES (?, ?)`, st.state, at(st.age))
	}
	_, ra := hp.Router("A", 0)
	_, rb := hp.Router("B", 0)
	oldSync, newSync := at(-100*24*time.Hour), at(-time.Hour)
	for range 25 {
		hp.Exec(`INSERT INTO routing_syncs (router_id, kind, state, started_at) VALUES (?, 'sync', 'done', ?)`, ra, oldSync)
	}
	for _, ts := range []string{oldSync, oldSync, newSync} {
		hp.Exec(`INSERT INTO routing_syncs (router_id, kind, state, started_at) VALUES (?, 'sync', 'done', ?)`, rb, ts)
	}
	hp.Exec(`INSERT INTO routing_tests (form, state, created_at) VALUES ('{}', 'failed', ?), ('{}', 'failed', ?)`, newSync, at(-25*time.Hour))
	job := hp.RunSchedule("routing.prune")
	hp.Drain()
	if st, e := hp.Job(job); st != "succeeded" {
		t.Fatalf("prune: %s %s", st, e)
	}
	var kept []string
	sitetest.Must(t, hp.App.DB.R.Select(&kept, `SELECT service_id||':'||status||':'||suffix_count FROM routing_snapshots ORDER BY id`))
	if want := fmt.Sprintf("%d:accepted:100 %d:rejected:5 %d:superseded:111 %d:accepted:112", b, b, a, a); strings.Join(kept, " ") != want {
		t.Errorf("snapshots: %v, want %s", kept, want)
	}
	if hp.Count(`SELECT count(*) FROM routing_catalog_domains WHERE name='old'`) != 0 || hp.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) != 1 ||
		hp.Count(`SELECT count(*) FROM routing_imports`) != 2 || hp.Count(`SELECT count(*) FROM routing_syncs WHERE router_id=?`, ra) != 20 ||
		hp.Count(`SELECT count(*) FROM routing_syncs WHERE router_id=?`, rb) != 3 || hp.Count(`SELECT count(*) FROM routing_tests`) != 1 {
		t.Error("prune counts wrong")
	}

	// Servers guard integration (provisioning refused & guard names active server).
	custom := func(rt *routing.Module, tag string, names ...string) int64 {
		id, err := rt.Services.CreateCustom(ctx, services.Custom{Owner: 1, Name: tag, Tag: tag}, "admin")
		sitetest.Must(t, err)
		_, err = rt.Services.SaveCustom(ctx, id, access.All, services.Edit{Name: tag, Tag: tag, Rows: store.Map(names, func(n string) services.DomainRow { return services.DomainRow{Domain: n} })}, "admin")
		sitetest.Must(t, err)
		return id
	}
	hs, rt := routingtest.WithServers(t)
	sites := custom(rt, "my-sites", "proxier.test")
	sitetest.Must(t, rt.Lists.Add(ctx, 1, access.All, []int64{sites}, "admin"))
	f := hs.Form()
	if fe, ok := errors.AsType[provision.FieldErrors](func() error { _, err := hs.Mod.Provision.Create(ctx, f, "admin"); return err }()); !ok || fe["routing"].Key != "servers.err.routed" {
		t.Fatalf("create guard: %v", fe)
	}
	if rec := hs.Login.Post("/servers", url.Values{"ip": {f.IP}, "ssh_port": {strconv.Itoa(f.SSHPort)}, "root_password": {f.RootPassword}, "country": {hs.Country},
		"template": {strconv.FormatInt(hs.TemplateID, 10)}, "version": {"1"}, "param.letsencrypt_email": {"me@example.com"}}); rec.Code != 422 || !strings.Contains(rec.Body.String(), "is covered by proxier.test") {
		t.Fatalf("form guard: %d", rec.Code)
	}
	sitetest.Must(t, rt.Lists.Remove(ctx, 1, access.All, sites, "admin"))
	id := hs.Create(f)
	hs.Drain()
	if s := hs.Server(id); s.State != "active" {
		t.Fatalf("server: %s %s", s.State, s.FailedError)
	}
	mine := custom(rt, "mine", "example.com")
	sitetest.Must(t, rt.Lists.Add(ctx, 1, access.All, []int64{mine}, "admin"))
	if _, err := rt.Services.SaveCustom(ctx, mine, access.All, services.Edit{Name: "mine", Tag: "mine", Rows: []services.DomainRow{{Domain: "example.com"}, {Domain: "proxier.test"}}}, "admin"); !errors.As(err, new(*lists.GuardError)) {
		t.Fatalf("save guard: %v", err)
	}
	if rec := hs.Login.Post("/routing/services/"+strconv.FormatInt(mine, 10)+"/edit", url.Values{"name": {"mine"}, "tag": {"mine"}, "rows": {"1"}, "domain.1": {"hosts.proxier.test"}, "match.1": {"suffix"}, "note.1": {""}}); rec.Code != 422 || !strings.Contains(rec.Body.String(), "the hostname of nl-1") {
		t.Errorf("editor guard: %d", rec.Code)
	}
}
