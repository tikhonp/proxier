package pages_test

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

func TestServerPageStates(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	reached, release := h.VPS.Hold(remote.OpDockerInstall)
	id := h.Create(h.Form())
	<-reached
	body := page(t, h, "/servers/"+sid(id))
	has(t, body, "Provisioning", "Preflight", "Install access", "Base bootstrap", `data-stream="/jobs/`, `data-reload-on-done`, "Cancel provisioning", "nl-1", "127.0.0.1",
		`id="log" class="log" tabindex="0"`, `data-log-follow checked`, `data-log-expand`, "Operating system debian-12")
	lacks(t, body, ">Retry<", "Activate anyway")
	release()
	h.Drain()

	h2 := serverstest.NewHarness(t, serverstest.StubProxy())
	h2.StallSmoke(true)
	id2 := h2.Create(h2.Form())
	h2.Drain()
	b2 := "/servers/" + sid(id2)
	body = page(t, h2, b2)
	has(t, body, "Failed", "Stopped at Smoke test", "the proxy test through main failed", ">Retry<", "Activate anyway", "Retire", b2+"/retire", b2+"/retry", b2+"/activate",
		`id="log" class="log" tabindex="0"`, `data-log-expand`)
	lacks(t, body, "Cancel provisioning", `data-log-follow`)

	h3 := serverstest.NewHarness(t, serverstest.StubProxy())
	h3.VPS.ComposeUpFails = "port is already allocated"
	id3 := h3.Create(h3.Form())
	h3.Drain()
	body = page(t, h3, "/servers/"+sid(id3))
	has(t, body, "Stopped at Install", "port is already allocated", ">Retry<")
	lacks(t, body, "Activate anyway")
	code(t, h3.Login.Post("/servers/"+sid(id3)+"/activate", nil), 409)
	if h3.Server(id3).State != "failed" {
		t.Error("the refused activation changed the server")
	}
	h2.Login.MustRedirect(b2+"/activate", nil, "")
	body = page(t, h2, b2)
	has(t, body, "Unknown", "Endpoints", "🇳🇱 Netherlands 1")
	lacks(t, body, ">Retry<", "Activate anyway")

	h4, id4 := provisioned(t)
	body = page(t, h4, "/servers/"+sid(id4))
	has(t, body, "Unknown", "nl-1.hosts.proxier.test", "VLESS XHTTP behind nginx", "v1", "Endpoints", "🇳🇱 Netherlands 1", "Reveal", "Notes",
		"/jobs?subject=server:"+sid(id4), "/activity?subject=server:"+sid(id4), "is active", "Recent events")
	lacks(t, body, "Cancel provisioning", ">Retry<")
	eps, _ := store.Endpoints(bg, h4.App.DB.R, id4)
	ep, _ := sealed.OpenEndpoint(h4.App.Vault, eps[0])
	lacks(t, body, serverstest.DefaultRootPassword, ep.Credential, ep.Params["path"])
	code(t, h4.Login.Get("/servers/99999"), 404)
}

func TestRetryPage(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	f := h.Form()
	f.RootPassword = "wrong-password"
	id := h.Create(f)
	h.Drain()
	p := "/servers/" + sid(id) + "/retry"
	body := page(t, h, p)
	has(t, body, `name="root_password"`, "Retry nl-1", "authentication failed", "Keeps template version v1")
	lacks(t, body, "overwrite_dns")
	has(t, h.Login.MustPost(p, nil, 422), "Enter the root password.")
	h.Login.MustRedirect(p, url.Values{"root_password": {serverstest.DefaultRootPassword}}, "")
	h.Drain()
	if h.Server(id).State != "active" {
		t.Fatalf("not active: %s", h.Server(id).FailedError)
	}

	h2 := serverstest.NewHarness(t, serverstest.StubProxy())
	h2.CF.AddRecord("proxier.test", "nl-1.hosts.proxier.test", "203.0.113.9", "")
	id2 := h2.Create(h2.Form())
	h2.Drain()
	p2 := "/servers/" + sid(id2) + "/retry"
	body = page(t, h2, p2)
	has(t, body, "overwrite_dns", "203.0.113.9", "Overwrite the existing DNS record")
	lacks(t, body, `name="root_password"`)
	h2.Login.MustRedirect(p2, url.Values{"overwrite_dns": {"1"}}, "")
	h2.Drain()
	if h2.Server(id2).State != "active" {
		t.Fatalf("not active: %s", h2.Server(id2).FailedError)
	}
	code(t, h2.Login.Get(p2), 303)
}

func TestEndpointURIReveal(t *testing.T) {
	h, id := provisioned(t)
	eps, _ := store.Endpoints(bg, h.App.DB.R, id)
	ep, err := sealed.OpenEndpoint(h.App.Vault, eps[0])
	must(t, err)
	base := "/servers/" + sid(id)
	body := page(t, h, base)
	has(t, body, "vless://••••", `hx-get="`+base+`/endpoints/main/uri"`)
	lacks(t, body, ep.Credential, ep.Params["path"], "vless://"+ep.Credential)

	rec := h.Login.Get(base + "/endpoints/main/uri")
	code(t, rec, 200)
	has(t, rec.Header().Get("Cache-Control"), "no-store")
	has(t, rec.Body.String(), "vless://"+ep.Credential+"@nl-1.hosts.proxier.test:443", "type=xhttp", "security=tls", "data-copy=", "Copy")
	code(t, h.Login.Get(base+"/endpoints/nope/uri"), 404)
	if n := len(h.Events("server.created")) + len(h.Events("server.activated")); n != 2 {
		t.Errorf("events changed: %d", n)
	}
}

func TestEndpointQR(t *testing.T) {
	h, id := provisioned(t)
	rec := h.Login.Get("/servers/" + sid(id) + "/endpoints/main/qr")
	code(t, rec, 200)
	has(t, rec.Header().Get("Cache-Control"), "no-store")
	body := rec.Body.String()
	has(t, body, "<dialog", `data-autoopen`, "<svg", `class="qr"`, "🇳🇱 Netherlands 1", "QR code of the connection")
	lacks(t, body, "style=", "<script")
	eps, _ := store.Endpoints(bg, h.App.DB.R, id)
	ep, _ := sealed.OpenEndpoint(h.App.Vault, eps[0])
	lacks(t, body, ep.Credential)
}

func TestServerNotes(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	h.Login.MustRedirect(base+"/notes", url.Values{"notes": {"renews on the 5th\r\nplan: 1 vCPU"}}, "")
	if got := h.Server(id).Notes; got != "renews on the 5th\nplan: 1 vCPU" {
		t.Fatalf("notes %q", got)
	}
	if ev := h.Events("server.notes_changed"); len(ev) != 1 || ev[0].Actor != events.MemberActor(1) || ev[0].Subject.String() != "server:"+sid(id) {
		t.Fatalf("events: %+v", ev)
	}
	h.Login.MustRedirect(base+"/notes", url.Values{"notes": {"renews on the 5th\nplan: 1 vCPU"}}, "")
	if len(h.Events("server.notes_changed")) != 1 {
		t.Fatal("unchanged save recorded event")
	}
	has(t, page(t, h, base+"?saved=notes"), "renews on the 5th", "Notes saved.")
	has(t, h.Login.MustPost(base+"/notes", url.Values{"notes": {strings.Repeat("x", 10001)}}, 422), "at most 10 000")
	if h.Server(id).Notes != "renews on the 5th\nplan: 1 vCPU" {
		t.Error("a refused save changed the notes")
	}
	h.Login.MustRedirect(base+"/notes", url.Values{"notes": {""}}, "")
	if len(h.Events("server.notes_changed")) != 2 {
		t.Error("clearing did not record event")
	}
}

func TestServersListSearchAndDashboard(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	has(t, page(t, h, "/servers"), "No servers yet.", "New server")
	h.StallSmoke(true)
	id := h.Create(h.Form())
	h.Drain()
	href := `href="/servers/` + sid(id) + `"`
	has(t, page(t, h, "/servers"), "nl-1", "Failed", "127.0.0.1", "nl-1.hosts.proxier.test", "VLESS XHTTP behind nginx v1", href)
	for _, q := range []string{"nl-1", "127.0.0", "hosts.prox"} {
		has(t, page(t, h, "/search?q="+url.QueryEscape(q)), href)
	}
	has(t, page(t, h, "/"), "Servers", "nl-1", "Smoke test", href)
	execDB(t, h.Site, `UPDATE servers_servers SET state = 'retired'`)
	lacks(t, page(t, h, "/servers"), href)
	has(t, page(t, h, "/servers?retired=1"), href)
}

func TestCancelProvisioningFromThePage(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	reached, release := h.VPS.Hold(remote.OpDockerInstall)
	id := h.Create(h.Form())
	<-reached
	h.Login.MustRedirect("/servers/"+sid(id)+"/cancel", nil, "")
	release()
	h.Drain()
	if srv := h.Server(id); srv.State != "failed" || srv.FailedError != "cancelled" {
		t.Fatalf("server: %s %q at %q", srv.State, srv.FailedError, srv.FailedStep)
	}
	code(t, h.Login.Post("/servers/"+sid(id)+"/cancel", nil), 409)
}

func TestPreviewForAServer(t *testing.T) {
	h, id := provisioned(t)
	eps, _ := store.Endpoints(bg, h.App.DB.R, id)
	ep, _ := sealed.OpenEndpoint(h.App.Vault, eps[0])
	base := "/templates/" + sid(h.TemplateID)
	has(t, page(t, h, base+"/edit"), `name="server"`, `<option value="`+sid(id)+`">nl-1</option>`, "Sample server")

	d, err := h.Mod.Templates.Draft(bg, h.TemplateID)
	must(t, err)
	form := url.Values{"revision": {strconv.Itoa(d.Revision)}, "server": {sid(id)}}
	for p, b := range d.Files {
		form.Set("file["+p+"]", string(b))
	}
	rec := h.Login.Post(base+"/draft/preview", form)
	code(t, rec, 200)
	has(t, rec.Header().Get("Cache-Control"), "no-store")
	has(t, rec.Body.String(), "Rendered for nl-1 (127.0.0.1)", "Secrets are shown as •••", "Reveal secrets", "nl-1.hosts.proxier.test", "•••")
	lacks(t, rec.Body.String(), ep.Credential, ep.Params["path"], "Sample server")

	form.Set("reveal", "1")
	rec = h.Login.Post(base+"/draft/preview", form)
	has(t, rec.Header().Get("Cache-Control"), "no-store")
	has(t, rec.Body.String(), "with its secrets", ep.Credential)
	lacks(t, rec.Body.String(), "Reveal secrets")
	form.Set("server", "4242")
	has(t, h.Login.MustPost(base+"/draft/preview", form, 200), "not an active server of this template")
}

var hintRe = regexp.MustCompile(`data-hint="([^"]+)"`)

func sameList(t *testing.T, what, body string, want ...string) {
	t.Helper()
	var got []string
	for _, m := range hintRe.FindAllStringSubmatch(body, -1) {
		got = append(got, m[1])
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

func TestServerListFilters(t *testing.T) {
	h, nl1, _, _, _ := fleet(t)
	sameList(t, "default", page(t, h, "/servers"), "de-1", "nl-1", "nl-2", "nl-3")
	execDB(t, h.Site, `UPDATE servers_servers SET state = 'retired', health = NULL WHERE name = 'nl-2'`)
	all := page(t, h, "/servers?state=all")
	sameList(t, "show retired", all, "de-1", "nl-1", "nl-2", "nl-3")
	has(t, all, `href="/servers"`, `aria-pressed="true"`)

	for _, c := range []struct {
		q    string
		want []string
	}{
		{"", []string{"de-1", "nl-1", "nl-3"}}, {"?retired=1", []string{"de-1", "nl-1", "nl-2", "nl-3"}},
		{"?state=retired", []string{"nl-2"}}, {"?state=failed", []string{"nl-3"}},
		{"?state=active", []string{"de-1", "nl-1"}}, {"?health=unknown", []string{"de-1", "nl-1"}},
		{"?health=healthy", nil}, {"?country=DE", []string{"de-1"}},
		{"?country=NL", []string{"nl-1", "nl-3"}}, {"?country=nl", []string{"nl-1", "nl-3"}},
		{"?country=ZZ", []string{"de-1", "nl-1", "nl-3"}}, {"?location=1", []string{"de-1", "nl-1", "nl-3"}},
		{"?template=" + sid(h.TemplateID), []string{"de-1", "nl-1", "nl-3"}}, {"?template=4242", nil},
		{"?state=active&country=NL&health=unknown", []string{"nl-1"}}, {"?state=failed&country=DE", nil},
	} {
		sameList(t, c.q, page(t, h, "/servers"+c.q), c.want...)
	}

	body := page(t, h, "/servers?state=active&country=DE")
	has(t, body, `<option value="active" selected>`, `<option value="DE" selected>🇩🇪 Germany</option>`, `<option value="NL">🇳🇱 Netherlands</option>`,
		`>Any country<`, `href="/servers?country=DE&amp;state=all"`, "Clear filters")
	lacks(t, body, `<option value="SE"`)
	has(t, page(t, h, "/servers?state=failed&country=SE"), "No server matches these filters", `<option value="SE" selected>🇸🇪 Sweden</option>`)
	has(t, inRussian(t, h, "/servers"), `<option value="DE">🇩🇪 Германия</option>`, ">Любая страна<")

	execDB(t, h.Site, `UPDATE servers_servers SET health = 'down', health_since = created_at WHERE name = 'nl-1'`)
	sameList(t, "sort health", page(t, h, "/servers?sort=health"), "nl-1", "de-1", "nl-3")
	sameList(t, "sort name", page(t, h, "/servers?sort=name"), "de-1", "nl-1", "nl-3")
	insertSample(t, h, h.Server(nl1).ID, func(s *store.Sample) { s.RXBytes, s.TXBytes = sqlInt(1<<20), sqlInt(1<<20) })
	sameList(t, "sort traffic", page(t, h, "/servers?sort=traffic"), "nl-1", "de-1", "nl-3")
}

func TestServerListColumns(t *testing.T) {
	h, id := provisioned(t)
	body := page(t, h, "/servers")
	has(t, body, "nl-1", "Unknown", "127.0.0.1", "nl-1.hosts.proxier.test", "VLESS XHTTP behind nginx v1", "Run checks now", "Upgrade to default version", "Pause checks",
		`<span class="subtle">—</span>`, `class="srv-table tbl"`, `title="nl-1"`, `title="nl-1.hosts.proxier.test"`, `title="VLESS XHTTP behind nginx v1"`)
	lacks(t, body, `role="meter"`, "available")
	has(t, page(t, h, "/servers/"+sid(id)), `<p class="subtle facts"><span>Netherlands</span> · <span>`, `title="nl-1.hosts.proxier.test">nl-1.hosts.proxier.test</span></p>`)

	insertSample(t, h, id, func(s *store.Sample) {
		s.CPUPct, s.MemUsed, s.MemTotal, s.DiskUsed, s.DiskTotal, s.RXBytes, s.TXBytes = sqlFloat(25), 512, 1024, 900, 1000, sqlInt(3<<20), sqlInt(0)
	})
	insertResult(t, h, id, store.CheckResult{Kind: "proxy", EndpointKey: "main", Vantage: "home", At: db.At(time.Now()), OK: true, Detail: `{"connect_ms":50,"first_byte_ms":321,"kbps":5000}`})
	h.PublishVersion(func(files map[string][]byte) {
		files["site/index.html"] = append(files["site/index.html"], []byte("<!-- v2 -->")...)
	}, true)
	has(t, page(t, h, "/servers"), `role="meter"`, `aria-valuenow="25"`, `aria-valuenow="50"`, `aria-valuenow="90"`, "321 ms", "3.0 MiB", "v2 is available")

	h.StallSmoke(true)
	h.VPS.Unharden()
	f := h.Form()
	f.IP = "10.77.0.3"
	h.Create(f)
	h.Drain()
	body = page(t, h, "/servers?state=failed")
	has(t, body, "nl-2", "Failed")
	lacks(t, body, `role="meter"`, "321 ms")
}

func TestBulkActions(t *testing.T) {
	h, nl1, nl2, nl3, _ := fleet(t)
	jobCount := func(typ string) (n int) {
		must(t, h.App.DB.R.Get(&n, `SELECT count(*) FROM jobs WHERE type = ?`, typ))
		return n
	}
	has(t, page(t, h, "/servers"), `data-bulk`, `data-bulk-all`, `formaction="/servers/bulk/checks"`, `formaction="/servers/rollout/plan"`, `formaction="/servers/bulk/pause"`,
		`name="server" value="`+sid(nl1)+`" form="bulk" data-state="active"`, `name="server" value="`+sid(nl3)+`" form="bulk" data-state="other"`, "not active")

	before := jobCount("servers.selfcheck")
	loc := h.Login.MustRedirect("/servers/bulk/checks", url.Values{"server": {sid(nl1), sid(nl2)}}, "")
	has(t, loc, "bulk=checks&n=2")
	h.Drain()
	if got := jobCount("servers.selfcheck") - before; got != 2 {
		t.Errorf("self-checks queued: %d, want 2", got)
	}
	has(t, page(t, h, loc), "Checks queued for 2 servers")

	has(t, h.Login.MustPost("/servers/bulk/pause", url.Values{"server": {sid(nl1), sid(nl2)}}, 200), "nl-1", "nl-2", `name="d"`, `name="server" value="`+sid(nl1)+`"`)
	if h.Server(nl1).Health == "paused" {
		t.Fatal("asking how long paused the server")
	}
	h.Login.MustRedirect("/servers/bulk/pause", url.Values{"server": {sid(nl1), sid(nl2)}, "d": {"6h"}}, "")
	for _, id := range []int64{nl1, nl2} {
		if hl, _ := store.GetHealth(bg, h.App.DB.R, id); hl.PausedUntil.IsZero() || hl.Health != "paused" {
			t.Errorf("server %d: %+v", id, hl)
		}
	}
	if hl, _ := store.GetHealth(bg, h.App.DB.R, nl3); !hl.PausedUntil.IsZero() {
		t.Error("the failed server was paused")
	}
	code(t, h.Login.Post("/servers/bulk/pause", url.Values{"server": {sid(nl1)}, "d": {"nonsense"}}), 422)

	before = jobCount("servers.selfcheck")
	for _, p := range []string{"/servers/bulk/checks", "/servers/bulk/pause"} {
		code(t, h.Login.Post(p, url.Values{"server": {sid(nl1), sid(nl3)}, "d": {"1h"}}), 409)
	}
	if jobCount("servers.selfcheck") != before {
		t.Error("a refused selection queued self-checks")
	}
	code(t, h.Login.Post("/servers/bulk/checks", url.Values{}), 422)
}

func TestServerListPhone(t *testing.T) {
	h, id := provisioned(t)
	execDB(t, h.Site, `UPDATE servers_servers SET health = 'down', health_since = created_at, health_reason = '{"key":"health.reason.waiting"}' WHERE id = ?`, id)
	body := page(t, h, "/servers")
	has(t, body[strings.Index(body, `class="srv-cards"`):], `class="row srv-card pc-row"`, "nl-1", "Down", "since")
	lacks(t, body, ` style=`)
	m := regexp.MustCompile(`href="(/static/[^"]+/css/app\.css)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no stylesheet link")
	}
	if !regexp.MustCompile(`(?s)@media \(max-width: 760px\) \{[^@]*\.srv-table[^}]*display: none[^@]*\.srv-cards \{ display: block`).MatchString(page(t, h, m[1])) {
		t.Error("the stylesheet does not show the cards under 760px")
	}
}
