package pages_test

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

var hashField = regexp.MustCompile(`name="hash" value="([0-9a-f]*)"`)

func TestPlanScreen(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	v2 := h.PublishVersion(both(
		replace("site/index.html", "</body>", "<!-- v2 --></body>"),
		replace("manifest.yaml", "  - { key: container_postfix, kind: hex, length: 4 }\n", "  - { key: container_postfix, kind: hex, length: 4 }\n  - { key: stats_token, kind: hex, length: 16 }\n"),
		replace(".env", "SERVER_DOMAIN=", "STATS_TOKEN={{ .Gen.stats_token }}\nSERVER_DOMAIN="),
		replace("manifest.yaml", "fp: chrome", "fp: firefox"),
	), true)

	body := page(t, h, base+"/redeploy")
	has(t, body, "Redeploy nl-1", "Nothing to change.", "Force redeploy", "Nothing is applied yet")
	lacks(t, body, "Apply upgrade")

	body = page(t, h, base+"/upgrade?version="+sid(int64(v2)))
	has(t, body, "Upgrade nl-1 from v1 to v2", "site/index.html", ".env", "&lt;!-- v2 --&gt;",
		"New generated values", "stats_token", "new connection URI", "Endpoint main", "Upload 2 files", "Apply upgrade", "secrets masked",
		"•••stats_token•••", "•••container_postfix•••")
	rows, _ := store.GeneratedValues(bg, h.App.DB.R, id)
	for _, r := range rows {
		v, _ := h.App.Vault.OpenString(r.Value, fmt.Sprintf("server:%d:gen:%s", id, r.Key))
		lacks(t, body, v)
	}
	m := hashField.FindStringSubmatch(body)
	if m == nil || m[1] == "" {
		t.Fatal("the Apply form has no plan hash")
	}
	loc := h.Login.MustRedirect(base+"/apply", url.Values{"kind": {"upgrade"}, "version": {sid(int64(v2))}, "hash": {m[1]}}, base+"?job=*")
	has(t, page(t, h, loc), "Change", "Connect", "Upload files", "Redeploy", `data-stream="/jobs/`)
	h.Drain()
	if h.Server(id).TemplateVersion != v2 {
		t.Fatalf("the server is at v%d", h.Server(id).TemplateVersion)
	}
	body = page(t, h, base)
	has(t, body, "Template", "v2")
	lacks(t, body, "is available")
	has(t, page(t, h, base+"/upgrade?version=1"), "Upgrade nl-1 from v2 to v1", "This goes from v2 back to v1.")
	has(t, h.Login.MustPost(base+"/apply", url.Values{"kind": {"redeploy"}}, 200), "Nothing to change.")
}

func TestPlanScreenAsksForMissingParameters(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	v2 := h.PublishVersion(replace("manifest.yaml", "generated:", "  - key: log_level\n    label: Log level\n    type: string\n    required: true\n    sample: warn\n\ngenerated:"), true)
	body := page(t, h, base+"/upgrade?version="+sid(int64(v2)))
	has(t, body, "Log level", "needs values", `name="param.log_level"`, "Show the plan")
	lacks(t, body, "Apply upgrade", "Steps that will run")
	has(t, h.Login.MustPost(base+"/plan", url.Values{"kind": {"upgrade"}, "version": {sid(int64(v2))}, "param.log_level": {"warn"}}, 200), "Apply upgrade", "Steps that will run", `value="warn"`)
	has(t, h.Login.MustPost(base+"/apply", url.Values{"kind": {"upgrade"}, "version": {sid(int64(v2))}}, 422), `name="param.log_level"`)
}

func TestStackTab(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	rows, _ := store.GeneratedValues(bg, h.App.DB.R, id)
	secret := map[string]string{}
	for _, r := range rows {
		secret[r.Key], _ = h.App.Vault.OpenString(r.Value, fmt.Sprintf("server:%d:gen:%s", id, r.Key))
	}
	body := page(t, h, base+"/stack?file=xray-config.json")
	has(t, body, "Stack", "compose.yaml", "xray-config.json", "nginx/", "default.conf.template", "Deployments", "provision", "secrets masked", "•••xhttp_path•••", "Reveal", "secrets")
	lacks(t, body, secret["xhttp_path"], secret["client_uuid"], secret["container_postfix"])

	cur, ok, err := store.CurrentDeployment(bg, h.App.DB.R, id)
	if err != nil || !ok {
		t.Fatalf("current deployment: %v %v", ok, err)
	}
	rec := h.Login.Get(base + "/stack/files/" + sid(cur.ID) + "/xray-config.json")
	code(t, rec, 200)
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control %q", rec.Header().Get("Cache-Control"))
	}
	has(t, rec.Body.String(), secret["xhttp_path"], secret["client_uuid"])
	code(t, h.Login.Get(base+"/stack/files/"+sid(cur.ID)+"/nope.txt"), 404)

	oldUUID := secret["client_uuid"]
	v2 := h.PublishVersion(replace("site/index.html", "</body>", "<!-- v2 --></body>"), true)
	_, err = h.Mod.Deploy.Rotate(bg, id, "admin")
	must(t, err)
	h.Drain()
	h.Login.MustRedirect(base+"/apply", url.Values{"kind": {"upgrade"}, "version": {sid(int64(v2))}}, "")
	h.Drain()
	body = page(t, h, base+"/stack")
	has(t, body, "rotation", "upgrade", "provision", ">Diff<")
	lacks(t, body, oldUUID)

	deps, _ := store.Deployments(bg, h.App.DB.R, id)
	body = page(t, h, base+"/stack/diff/"+sid(deps[0].ID))
	has(t, body, "site/index.html", "&lt;!-- v2 --&gt;", "against the previous deployment")
	lacks(t, body, oldUUID, secret["xhttp_path"])
	for _, d := range deps {
		if d.Kind == "rotate" {
			rb := page(t, h, base+"/stack/diff/"+sid(d.ID))
			has(t, rb, "xray-config.json", "•••client_uuid (old)•••", "•••client_uuid (new)•••")
			lacks(t, rb, oldUUID)
		}
	}
	code(t, h.Login.Get(base+"/stack/diff/"+sid(deps[len(deps)-1].ID)), 404)
}

func TestRolloutPage(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	ids := []int64{h.Provisioned(), h.AddServer("10.77.0.2"), h.AddServer("10.77.0.3")}
	h.PublishVersion(replace("site/index.html", "</body>", "<!-- v2 --></body>"), true)
	has(t, page(t, h, "/templates/"+sid(h.TemplateID)), "Servers on older versions", "Upgrade all to v2…", "/servers/rollout/plan")

	form := url.Values{}
	for _, id := range ids {
		form.Add("server", sid(id))
	}
	plan := h.Login.MustPost("/servers/rollout/plan", form, 200)
	has(t, plan, "Upgrade 3 servers to v2", "nl-1", "nl-2", "nl-3", "v1 → v2", "1 file changed", "Start rollout")
	lacks(t, plan, "disabled data-action")

	h.ProxyAccepts(func(e endpoint.Endpoint) bool { return !strings.HasPrefix(e.Host, "nl-2.") })
	loc := h.Login.MustRedirect("/servers/rollout", form, "/servers/rollouts/*")
	h.WaitFor("the rollout to end", func() bool {
		ro, err := store.ListRollouts(bg, h.App.DB.R, 1)
		return err == nil && len(ro) == 1 && !ro[0].FinishedAt.IsZero()
	})
	body := page(t, h, loc)
	has(t, body, "Rolling upgrade to v2", "stopped by a failure", "nl-1", "upgraded", "nl-2", "failed", "proxy test", "nl-3", "not started", "1 done · 1 failed · 1 not started")
	lacks(t, body, `hx-trigger="every 2s"`, "Stop rollout")
	code(t, h.Login.Get("/servers/rollouts/9999"), 404)

	h.ProxyAccepts(nil)
	reached, release := h.VPS.Hold(remote.OpComposeUp)
	loc = h.Login.MustRedirect("/servers/rollout", form, "/servers/rollouts/*")
	<-reached
	has(t, page(t, h, loc), `hx-trigger="every 2s"`, "Stop rollout", "upgrading", "skipped", "already at this version")
	h.Login.MustRedirect(loc+"/stop", nil, "")
	release()
	h.Drain()
}

type usage struct {
	subs  []string
	links int
}

func (u usage) Usage(context.Context, int64) ([]string, int, error) { return u.subs, u.links, nil }

func TestRotateDialogWithoutLinks(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	for _, u := range []servers.UsageReader{nil, usage{}} {
		h.Mod.SetUsage(u)
		body := page(t, h, base+"/rotate")
		has(t, body, "Rotate the credentials of nl-1", "client_uuid", "xhttp_path", "No link serves this server; no app is affected.", "Apps refresh within their update interval", "Rotate")
		lacks(t, body, "container_postfix", "0 links")
	}
	h.Mod.SetUsage(usage{subs: []string{"Family"}, links: 3})
	has(t, page(t, h, base+"/rotate"), "3 links in 1 subscriptions serve this server.")
	h.Mod.SetUsage(nil)
	h.Login.MustRedirect(base+"/rotate", nil, base+"?job=*")
	h.Drain()
	if n := len(h.Events("server.credentials_rotated")); n != 1 {
		t.Errorf("%d rotations", n)
	}
}

func TestServerActionsOnThePage(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	body := page(t, h, base)
	has(t, body, "Actions", "Redeploy…", "Edit parameters…", "Rotate credentials…", "Restart stack", "Update images", "Reboot", "Container logs",
		base+"/redeploy", base+"/params", base+"/rotate", base+"/restart", base+"/images", base+"/reboot", base+"/logs", `href="`+base+`/stack"`)
	lacks(t, body, "Upgrade…", "Roll back…")
	for _, op := range []string{"restart", "images", "reboot"} {
		h.Login.MustRedirect(base+"/"+op, nil, base+"?job=*")
		h.Drain()
	}
	loc := h.Login.MustRedirect(base+"/logs", nil, "/jobs/*")
	h.Drain()
	has(t, page(t, h, loc), "Container logs")

	v2 := h.PublishVersion(replace("site/index.html", "</body>", "<!-- v2 --></body>"), true)
	h.VPS.ComposeUpFails = "bad image"
	h.Login.MustRedirect(base+"/apply", url.Values{"kind": {"upgrade"}, "version": {sid(int64(v2))}}, "")
	h.Drain()
	has(t, page(t, h, base), "Roll back…", "The last change (upgrade) failed.", "bad image", "Upgrade…")
	has(t, page(t, h, base+"/rollback"), "Roll nl-1 back to v1", "Apply roll back", "uploaded again")
	has(t, page(t, h, base+"/stack"), "Roll back…")

	failed := h.LastJob("servers.deploy")
	h.VPS.ComposeUpFails = ""
	h.Login.MustRedirect("/jobs/"+sid(failed)+"/retry", nil, "")
	h.Drain()
	if retry := h.LastJob("servers.deploy"); retry == failed || h.Server(id).TemplateVersion != v2 {
		t.Errorf("retry #%d left the server at v%d", retry, h.Server(id).TemplateVersion)
	}
	body = page(t, h, base)
	lacks(t, body, "The last change", "Roll back…", "is available")
	has(t, body, "bad image")
	lacks(t, page(t, h, base+"/stack"), "Roll back…")
	code(t, h.Login.Get("/servers/9999/redeploy"), 404)
}

func TestHealthTab(t *testing.T) {
	h, id := provisioned(t)
	base, now := "/servers/"+sid(id), db.Now()
	insertResult(t, h, id, store.CheckResult{Kind: "self", Vantage: "home", OK: true, Class: "ok", At: now,
		Detail: js(map[string]any{"checks": []map[string]any{{"kind": "compose-running", "pass": true, "message": "2 containers running"}, {"kind": "disk-free", "pass": true, "message": "60% of the disk is free"}}})})
	insertResult(t, h, id, store.CheckResult{Kind: "proxy", EndpointKey: "main", Vantage: "home", OK: false, Class: "stalled", At: now,
		Detail: js(map[string]any{"error": "no data for 5s after 16 KB received"})})
	insertResult(t, h, id, store.CheckResult{Kind: "proxy", EndpointKey: "main", Vantage: "home", OK: true, At: db.At(now.Add(-time.Hour)),
		Detail: js(map[string]any{"first_byte_ms": 210, "kbps": 4200, "connect_ms": 40})})
	for node, ok := range map[string]bool{"ru1.node.check-host.net": false, "ru2.node.check-host.net": false, "de1.node.check-host.net": true, "fi1.node.check-host.net": true} {
		ru := strings.HasPrefix(node, "ru")
		insertResult(t, h, id, store.CheckResult{Kind: "external", Vantage: node, OK: ok, Class: map[bool]string{false: "timeout"}[ok], At: now,
			Detail: js(map[string]any{"region": map[bool]string{true: "ru", false: "abroad"}[ru], "country": map[bool]string{true: "ru", false: "de"}[ru], "ms": 31, "error": map[bool]string{false: "Connection timed out"}[ok]})})
	}
	setHealth(t, h, id, "blocked", "health.reason.blocked_abroad", map[string]any{"failure": "stalled: no data for 5s after 16 KB received", "ru_ok": 0, "ru": 2, "countries": []string{"de", "fi"}})
	writeDB(t, h, func(tx *sqlx.Tx) error {
		_, err := h.App.Events.Record(bg, tx, events.Event{Type: "server.health_changed", Subject: store.ServerSubject(id), Actor: "system",
			Payload: map[string]any{"from": "healthy", "to": "blocked", "reason": "x", "reason_key": "health.reason.blocked_unconfirmed", "reason_args": map[string]any{"failure": "stalled"}}})
		return err
	})

	body := page(t, h, base+"/health")
	has(t, body, "Blocked", "Reachable from Germany and Finland, but the proxy fails from home", "0/2 Russian nodes connect",
		"Run checks now", "Pause checks", "Health timeline", "Reference check", "Self-check over SSH", "compose-running", "2 containers running",
		"Proxy test from home", "stalled", "no data for 5s after 16 KB received", "Nodes in Russia", "Nodes abroad", "timeout", "connected",
		`class="strip"`, `class="timeline"`, "healthy", "→")
	lacks(t, body, "style=")
	for _, r := range []string{"7d", "30d"} {
		has(t, page(t, h, base+"/health?range="+r), "Health timeline", `aria-pressed="true"`)
	}
	setHealth(t, h, id, "paused", "health.reason.paused_forever", nil)
	execDB(t, h.Site, `UPDATE servers_servers SET checks_paused_until = ? WHERE id = ?`, store.PausedForever, id)
	b := page(t, h, base+"/health")
	has(t, b, "Resume checks", "paused until you resume")
	lacks(t, b, "Run checks now</button>\n")

	has(t, h.Login.MustGet(base+"/pause", sitetest.HX), `<dialog id="pause-dialog"`, "until I resume")
	loc := h.Login.MustRedirect(base+"/checks/run", url.Values{}, "")
	has(t, loc, "/health?msg=over_budget&run=")
	has(t, page(t, h, loc), "the external check is over its limit", `hx-trigger="every 2s"`)
	h.Login.MustRedirect(base+"/pause", url.Values{"d": {"6h"}}, "")
	if h.Server(id).Health != "paused" {
		t.Errorf("health %s", h.Server(id).Health)
	}
	code(t, h.Login.Post(base+"/pause", url.Values{"d": {"nonsense"}}), 422)
	h.Login.MustRedirect(base+"/resume", url.Values{}, "")
	if h.Server(id).Health != "unknown" {
		t.Errorf("health %s after resume", h.Server(id).Health)
	}
	code(t, h.Login.Get("/servers/9999/health"), 404)
}

func TestHealthTabHasNoEmptyBlocks(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	verdictOf := func(body string) string {
		v := sitetest.Between(body, `<section class="verdict`, "</section>")
		if v == "" {
			t.Fatalf("no verdict in %s", sitetest.Excerpt(body))
		}
		return v
	}
	setHealth(t, h, id, "healthy", "", nil)
	body := page(t, h, base+"/health")
	has(t, body, "Run checks now", "Nodes in Russia and abroad (check-host.net)", ">check-host.net", "no result yet")
	has(t, verdictOf(body), "Healthy", "Pause checks")
	lacks(t, body, `class="verdict-body"`, ">Nodes in Russia (check-host.net)<", ">Nodes abroad (check-host.net)<")

	run := page(t, h, base+"/health?msg=queued&run="+strconv.FormatInt(time.Now().Unix(), 10))
	has(t, run, "Checks are queued", `hx-trigger="every 2s"`)
	lacks(t, run, `class="verdict-body"`)

	css, err := fs.ReadFile(ui.StaticFS, "css/app.css")
	must(t, err)
	has(t, string(css), `.verdict-head:last-child { border-bottom: 0; }`)

	insertResult(t, h, id, store.CheckResult{Kind: "external", Vantage: "de1.node.check-host.net", OK: true, Detail: js(map[string]any{"region": "abroad", "country": "de", "ms": 31})})
	body = page(t, h, base+"/health")
	has(t, body, ">Nodes in Russia (check-host.net)<", "no node in the latest check", ">Nodes abroad (check-host.net)<", "connected")
	lacks(t, body, "Nodes in Russia and abroad")

	setHealth(t, h, id, "degraded", "health.reason.slow_first_byte", map[string]any{"seconds": "2.4"})
	has(t, verdictOf(page(t, h, base+"/health")), `class="verdict-body"`, "Slow: 2.4 s to first byte")

	setHealth(t, h, id, "paused", "health.reason.paused_forever", nil)
	execDB(t, h.Site, `UPDATE servers_servers SET checks_paused_until = ? WHERE id = ?`, store.PausedForever, id)
	v := verdictOf(page(t, h, base+"/health"))
	has(t, v, `class="verdict-body"`, "Checks are paused until you resume them; no notifications are sent.")
	lacks(t, v, "Checks paused until you resume them")
	lacks(t, page(t, h, base), `class="band pine"`)
}

func TestOperatorWithoutSettingsSeesNoSettingsLinks(t *testing.T) {
	h, id := provisioned(t)
	op := h.Site.Join("op", access.PresetOperator.Grant(), "")
	for _, p := range []string{"/servers/ai", "/servers/" + sid(id) + "/health"} {
		has(t, h.Login.MustGet(p), "Enable them in Settings &gt; Servers.", `href="/settings/servers"`)
		opBody := op.MustGet(p)
		has(t, opBody, "IP reputation checks are off.")
		lacks(t, opBody, "Enable them in Settings", `href="/settings/servers"`)
	}
	must(t, h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.hostname_pattern": ""}))
	opDash := op.MustGet("/")
	has(t, opDash, `href="/servers?state=active"`)
	lacks(t, opDash, `href="/settings/servers"`, `href="/settings/integrations/cloudflare"`)
}

func TestDashboardHealthLinkExcludesRetiringServers(t *testing.T) {
	h, id1 := provisioned(t)
	setHealth(t, h, id1, "healthy", "", nil)
	id2 := h.AddServer("10.77.0.2")
	setHealth(t, h, id2, "healthy", "", nil)
	execDB(t, h.Site, `UPDATE servers_servers SET retire_job_id = 999 WHERE id = ?`, id2)
	has(t, page(t, h, "/"), `href="/servers?state=active&amp;health=healthy"`, `href="/servers?state=retiring"`)
	filtered := page(t, h, "/servers?state=active&health=healthy")
	has(t, filtered, h.Server(id1).Name)
	lacks(t, filtered, h.Server(id2).Name)
}

func TestStatsTab(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	has(t, page(t, h, base+"/stats"), "No samples yet")
	start, n := time.Now().UTC().Add(-3*time.Hour), 0
	for i := 0; i <= 30; i++ {
		if i > 10 && i < 17 {
			continue
		}
		r := remote.StatsReading{
			Load1: 0.4, CPUBusy: uint64(1000 + 100*n), CPUTotal: uint64(10000 + 1000*n), MemUsed: 1 << 29, MemTotal: 2 << 30,
			DiskUsed: 5 << 30, DiskTotal: 20 << 30, Iface: "eth0", RXBytes: uint64(1e6 + 5e5*float64(n)), TXBytes: uint64(2e6 + 1e5*float64(n)),
			Uptime: float64(100000 + 300*n), Containers: []remote.Container{{Name: "stack-nginx-1", State: "running", Image: "nginx:stable-alpine"}, {Name: "stack-xray-1", State: "restarting", Restarts: 3, Image: "xray:latest"}},
		}
		writeDB(t, h, func(tx *sqlx.Tx) error {
			return h.Mod.Stats.Store(bg, tx, id, start.Add(time.Duration(i)*5*time.Minute), r)
		})
		n++
	}
	body := page(t, h, base+"/stats")
	has(t, body, "CPU", "Load (1 min)", "Memory", "Disk", "Traffic", "Traffic today", "Traffic this month", "Uptime",
		"Containers", "stack-xray-1", "restarting", "xray:latest", "Breaks in a line are missing samples",
		`id="chart-cpu"`, `id="chart-traffic"`, `class="chart"`, "25 %")
	lacks(t, body, "style=")
	seg := sitetest.Between(body, `id="chart-cpu"`, "</section>")
	if d := sitetest.Between(seg[strings.Index(seg, `class="chart-line`):], ` d="`, `"`); strings.Count(d, "M") < 2 {
		t.Errorf("the CPU line has %d subpaths; the 30 minute gap should break it: %s", strings.Count(d, "M"), d)
	}
	for _, r := range []string{"7d", "30d"} {
		has(t, page(t, h, base+"/stats?range="+r), "Containers", `id="chart-cpu"`)
	}
}

func TestServersDashboard(t *testing.T) {
	h, id := provisioned(t)
	setHealth(t, h, id, "healthy", "", nil)
	body := page(t, h, "/")
	has(t, body, "Servers", "Healthy")
	lacks(t, body, "Home is offline", ">Provisioning<", ">Failed<", ">Degraded<", ">Blocked<", ">Down<", ">Unknown<", ">Paused<")

	setHealth(t, h, id, "blocked", "health.reason.blocked_unconfirmed", map[string]any{"failure": "stalled"})
	execDB(t, h.Site, `INSERT INTO servers_home (id, state, since) VALUES (1, 'offline', ?)`, db.At(time.Now().Add(-12*time.Minute)))
	has(t, page(t, h, "/"), "Home is offline", "Server verdicts are on hold", "nl-1", "Blocked", "the proxy fails from home", "since")
	execDB(t, h.Site, `UPDATE servers_home SET state = 'foreign-unreachable'`)
	has(t, page(t, h, "/"), "Foreign internet is unreachable from home")

	h.PublishVersion(func(files map[string][]byte) {
		files["site/index.html"] = append(files["site/index.html"], []byte("<!-- v2 -->")...)
	}, true)
	writeDB(t, h, func(tx *sqlx.Tx) error {
		return h.Mod.Stats.Store(bg, tx, id, time.Now(), remote.StatsReading{Load1: 1, MemUsed: 1, MemTotal: 2, DiskUsed: 9, DiskTotal: 10, Uptime: 10, CPUTotal: 10, CPUBusy: 1})
	})
	has(t, page(t, h, "/"), "Update available", "v2 is available", "Most disk used", "90 %")
}
