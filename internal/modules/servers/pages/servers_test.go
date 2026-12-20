package pages_test

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	stdhtml "html"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"golang.org/x/net/html"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

type (
	H    = serverstest.Harness
	step struct {
		m, p, loc string
		v         url.Values
		f         map[string]sitetest.File
		st        int
		ns        bool
		has, not  []string
	}
	tplEnv struct {
		T    *testing.T
		Site *sitetest.Site
		L    *sitetest.Login
		Svc  *templates.Service
	}
)

var (
	bg        = context.Background()
	must      = sitetest.Must
	code      = sitetest.ExpectCode
	has       = sitetest.MustContain
	lacks     = sitetest.MustNotContain
	v2Mod     = replace("site/index.html", "</body>", "<!-- v2 --></body>")
	formIDRe  = regexp.MustCompile(`name="form_id" value="([0-9a-f]+)"`)
	dataCopy  = regexp.MustCompile(`data-copy="([^"]*)"`)
	revisionR = regexp.MustCompile(`id="ed-revision" value="(\d+)"`)
	tokenRe   = regexp.MustCompile(`pxa_[A-Za-z0-9_-]{43}`)
	hashField = regexp.MustCompile(`name="hash" value="([0-9a-f]*)"`)
	hintRe    = regexp.MustCompile(`data-hint="([^"]+)"`)
)

func s(x ...string) []string       { return x }
func G(p string, w ...string) step { return step{p: p, has: w} }
func P(p string, v url.Values, st int, w ...string) step {
	return step{m: "P", p: p, v: v, st: st, has: w}
}
func R(p string, v url.Values, loc string, w ...string) step {
	return step{m: "R", p: p, v: v, loc: loc, has: w}
}
func RD(p string, v url.Values, loc string, w ...string) step {
	return step{m: "RD", p: p, v: v, loc: loc, has: w}
}
func HX(p string, v url.Values, w ...string) step { return step{m: "HX", p: p, v: v, has: w} }
func M(p string, v url.Values, f map[string]sitetest.File, st int, w ...string) step {
	return step{m: "M", p: p, v: v, f: f, st: st, has: w}
}
func sid(id int64) string                                { return strconv.FormatInt(id, 10) }
func check(t *testing.T, b string, w, n []string)        { has(t, b, w...); lacks(t, b, n...) }
func page(h *H, p string) string                         { return h.Login.MustGet(p) }
func js(v any) string                                    { b, _ := json.Marshal(v); return string(b) }
func newH(t *testing.T) *H                               { return serverstest.NewHarness(t, serverstest.StubProxy()) }
func pubV2(h *H) int                                     { return h.PublishVersion(v2Mod, true) }
func hRun(h *H, steps ...step)                           { run(h.T, h.Login, h, steps...) }
func writeDB(t *testing.T, h *H, f func(*sqlx.Tx) error) { must(t, h.App.DB.Write(bg, f)) }
func fileOf(field, name string, data []byte) map[string]sitetest.File {
	return map[string]sitetest.File{field: {Name: name, Data: data}}
}
func execDB(t *testing.T, st *sitetest.Site, q string, a ...any) {
	t.Helper()
	_, err := st.App.DB.W.Exec(q, a...)
	must(t, err)
}
func eq(t testing.TB, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}
func vals(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v
}
func run(t *testing.T, l *sitetest.Login, h *H, steps ...step) {
	t.Helper()
	for _, st := range steps {
		switch st.m {
		case "", "P", "M":
			var rec *httptest.ResponseRecorder
			switch st.m {
			case "":
				rec = l.Get(st.p)
			case "P":
				rec = l.Post(st.p, st.v)
			case "M":
				rec = l.PostMultipart(st.p, st.v, st.f)
			}
			code(t, rec, cmp.Or(st.st, 200))
			if st.ns {
				has(t, rec.Header().Get("Cache-Control"), "no-store")
			}
			check(t, rec.Body.String(), st.has, st.not)
		case "GHX":
			check(t, l.MustGet(st.p, sitetest.HX), st.has, st.not)
		case "HX":
			check(t, l.MustPost(st.p, st.v, cmp.Or(st.st, 200), sitetest.HX), st.has, st.not)
		case "R", "RD":
			loc := l.MustRedirect(st.p, st.v, st.loc)
			if st.m == "RD" {
				h.Drain()
			}
			if len(st.has)+len(st.not) > 0 {
				check(t, l.MustGet(loc), st.has, st.not)
			}
		}
	}
}
func newSite(t *testing.T) (*sitetest.Site, *sitetest.Login, *servers.Module) {
	st := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	mod, _ := st.App.Module("servers")
	return st, st.SignIn(""), mod.(*servers.Module)
}
func setCfg(t *testing.T, st *sitetest.Site, sec string, kv ...string) {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	must(t, st.App.Settings.Set(bg, "admin", sec, m))
}
func getCfg(t *testing.T, st *sitetest.Site, key string) string {
	v, err := st.App.Settings.Get(bg, key)
	must(t, err)
	return v
}
func provisioned(t *testing.T) (*H, int64, string) {
	h := newH(t)
	id := h.Provisioned()
	eq(t, h.Server(id).State == "active", "not active: %s %s", h.Server(id).FailedStep, h.Server(id).FailedError)
	return h, id, "/servers/" + sid(id)
}
func listSrvs(h *H) []store.Server { srvs, _ := store.ListServers(bg, h.App.DB.R); return srvs }
func genSecrets(h *H, id int64) map[string]string {
	rows, _ := store.GeneratedValues(bg, h.App.DB.R, id)
	out := map[string]string{}
	for _, r := range rows {
		out[r.Key], _ = h.App.Vault.OpenString(r.Value, fmt.Sprintf("server:%d:gen:%s", id, r.Key))
	}
	return out
}
func firstEP(t *testing.T, h *H, id int64) endpoint.Endpoint {
	eps, _ := store.Endpoints(bg, h.App.DB.R, id)
	ep, err := sealed.OpenEndpoint(h.App.Vault, eps[0])
	must(t, err)
	return ep
}
func newServerForm(h *H, kv ...string) url.Values {
	f := h.Form()
	v := vals("ip", f.IP, "ssh_port", strconv.Itoa(f.SSHPort), "root_password", f.RootPassword, "country", h.Country, "template", sid(h.TemplateID), "version", "1", "params_for", sid(h.TemplateID)+":1")
	for i := 0; i < len(kv); {
		if k, del := strings.CutPrefix(kv[i], "-"); del {
			v.Del(k)
			i++
		} else {
			v.Set(kv[i], kv[i+1])
			i += 2
		}
	}
	return v
}
func inRussian(t *testing.T, h *H, path string) string {
	must(t, h.App.Auth.SetLanguage(bg, 1, "ru"))
	defer func() { _ = h.App.Auth.SetLanguage(bg, 1, "en") }()
	return page(h, path)
}
func addSrv(h *H, ip, cc string, stall bool) int64 {
	h.StallSmoke(stall)
	h.VPS.Unharden()
	f := h.Form()
	f.IP, f.Country = ip, cmp.Or(cc, f.Country)
	id := h.Create(f)
	h.Drain()
	h.StallSmoke(false)
	return id
}
func fleet(t *testing.T) (h *H, nl1, nl2, nl3, de1 int64) {
	h = newH(t)
	nl1, nl2, de1, nl3 = h.Provisioned(), h.AddServer("10.77.0.2"), addSrv(h, "10.77.0.4", "DE", false), addSrv(h, "10.77.0.3", "", true)
	for id, st := range map[int64]string{nl1: "active", nl2: "active", nl3: "failed", de1: "active"} {
		eq(t, h.Server(id).State == st, "%s is %s, want %s", h.Server(id).Name, h.Server(id).State, st)
	}
	return
}
func insertSample(t *testing.T, h *H, id int64, sm store.Sample) {
	sm.ServerID, sm.At, sm.Containers = id, db.At(time.Now()), "[]"
	writeDB(t, h, func(tx *sqlx.Tx) error { return store.InsertSample(bg, tx, sm) })
}
func storeStats(t *testing.T, h *H, id int64, at time.Time, r remote.StatsReading) {
	writeDB(t, h, func(tx *sqlx.Tx) error { return h.Mod.Stats.Store(bg, tx, id, at, r) })
}
func insertResult(t *testing.T, h *H, id int64, r store.CheckResult) {
	r.ServerID = id
	if r.At.IsZero() {
		r.At = db.Now()
	}
	writeDB(t, h, func(tx *sqlx.Tx) error { return store.InsertCheckResult(bg, tx, r) })
}
func setHealth(t *testing.T, h *H, id int64, state, reasonKey string, args map[string]any) {
	execDB(t, h.Site, `UPDATE servers_servers SET health = ?, health_since = ?, health_reason = ? WHERE id = ?`, state, db.At(time.Now().Add(-2*time.Hour)), js(map[string]any{"key": reasonKey, "args": args}), id)
}
func replace(path, from, to string) func(map[string][]byte) {
	return func(files map[string][]byte) {
		if !strings.Contains(string(files[path]), from) {
			panic("no " + from + " in " + path)
		}
		files[path] = []byte(strings.Replace(string(files[path]), from, to, 1))
	}
}
func zipOf(entries map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for n, c := range entries {
		w, _ := zw.Create(n)
		_, _ = w.Write([]byte(c))
	}
	_ = zw.Close()
	return buf.Bytes()
}
func hasAttr(t *testing.T, body, tag, key, value, want string) bool {
	for z := html.NewTokenizer(strings.NewReader(body)); ; {
		switch z.Next() {
		case html.ErrorToken:
			t.Fatalf("missing %s with %s=%q", tag, key, value)
		case html.StartTagToken, html.SelfClosingTagToken:
			if tok := z.Token(); tok.Data == tag {
				attrs := map[string]string{}
				for _, a := range tok.Attr {
					attrs[a.Key] = a.Val
				}
				if attrs[key] == value {
					_, ok := attrs[want]
					return ok
				}
			}
		}
	}
}
func newTplEnv(t *testing.T) *tplEnv {
	st, l, mod := newSite(t)
	return &tplEnv{t, st, l, mod.Templates}
}
func (e *tplEnv) run(steps ...step) { run(e.T, e.L, nil, steps...) }
func (e *tplEnv) create(slug string) int64 {
	id, err := e.Svc.Create(bg, "Stack "+slug, slug, "about "+slug, "admin")
	must(e.T, err)
	return id
}
func (e *tplEnv) save(id int64, rev int, files map[string][]byte) {
	_, err := e.Svc.SaveDraft(bg, id, rev, files, templates.ByMember, "admin")
	must(e.T, err)
}
func edForm(rev int, files map[string]string) url.Values {
	v := vals("revision", strconv.Itoa(rev), "active", "manifest.yaml")
	for p, c := range files {
		v.Set("file["+p+"]", c)
	}
	return v
}
func (e *tplEnv) draftForm(id int64, change map[string]string) url.Values {
	d, err := e.Svc.Draft(bg, id)
	must(e.T, err)
	files := map[string]string{}
	for p, c := range d.Files {
		files[p] = string(c)
	}
	maps.Copy(files, change)
	return edForm(d.Revision, files)
}
func (e *tplEnv) publish(id int64, change map[string]string, notes string) int {
	d, _ := e.Svc.EditDraft(bg, id, "admin")
	files := maps.Clone(d.Files)
	for p, c := range change {
		files[p] = []byte(c)
	}
	rev, err := e.Svc.SaveDraft(bg, id, d.Revision, files, templates.ByMember, "admin")
	must(e.T, err)
	n, err := e.Svc.Publish(bg, id, rev, notes, true, "admin")
	must(e.T, err)
	return n
}
func idIn(t *testing.T, loc string) int64 {
	m := regexp.MustCompile(`^/templates/(\d+)`).FindStringSubmatch(loc)
	eq(t, m != nil, "no template id in %q", loc)
	id, _ := strconv.ParseInt(m[1], 10, 64)
	return id
}
func handOffEnv(t *testing.T) (*H, string) {
	h := newH(t)
	base := "/templates/" + sid(h.TemplateID)
	page(h, base+"/edit")
	return h, base
}
func handOffForm(h *H, base string) url.Values {
	m := formIDRe.FindStringSubmatch(page(h, base+"/agent"))
	eq(h.T, m != nil, "no form_id")
	return vals("form_id", m[1], "problem", "nginx will not start", "agent", "claude-code", "for", "120", "report", "1", "diff", "1")
}
func handOff(h *H, base string) (string, string) {
	body := h.Login.MustPost(base+"/agent", handOffForm(h, base), 200)
	m := dataCopy.FindStringSubmatch(body)
	eq(h.T, m != nil, "no copy button")
	tok := tokenRe.FindString(stdhtml.UnescapeString(m[1]))
	eq(h.T, tok != "", "no token in prompt")
	return tok, body
}
func agentSessID(h *H) (id int64) {
	must(h.T, h.App.DB.R.Get(&id, `SELECT id FROM servers_agent_sessions`))
	return id
}
func api(h *H, token, method, path string, hdr map[string]string, body []byte, want int) {
	hh := http.Header{"Authorization": {"Bearer " + token}}
	for k, v := range hdr {
		hh.Set(k, v)
	}
	r := sitetest.Req{Method: method, Path: "/agent/v1" + path, Header: hh}
	if body != nil {
		r.Body, r.ContentType = body, "application/octet-stream"
	}
	code(h.T, h.Do(r), want)
}

type (
	routedGuard struct{ asked []string }
	usage       struct {
		subs  []string
		links int
	}
)

func (u usage) Usage(context.Context, int64) ([]string, int, error) { return u.subs, u.links, nil }
func (g *routedGuard) Covering(_ context.Context, hostnames []string) (out []servers.RoutedName, _ error) {
	g.asked = append(g.asked, hostnames...)
	for _, h := range hostnames {
		if strings.HasSuffix(h, ".proxier.test") {
			out = append(out, servers.RoutedName{Hostname: h, Domain: "proxier.test", Service: "my-sites", List: "Main"})
		}
	}
	return out, nil
}
func sameList(t *testing.T, what, body string, want ...string) {
	var got []string
	for _, m := range hintRe.FindAllStringSubmatch(body, -1) {
		got = append(got, m[1])
	}
	eq(t, strings.Join(got, ",") == strings.Join(want, ","), "%s: %v, want %v", what, got, want)
}

// ---- server overview, list, bulk --------------------------------------------

func TestServerPageStates(t *testing.T) {
	h := newH(t)
	reached, release := h.VPS.Hold(remote.OpDockerInstall)
	id := h.Create(h.Form())
	<-reached
	hRun(h, step{p: "/servers/" + sid(id), has: s("Provisioning", "Preflight", "Install access", "Base bootstrap", `data-stream="/jobs/`, `data-reload-on-done`, "Cancel provisioning", "nl-1", "127.0.0.1", `id="log" class="log" tabindex="0"`, `data-log-follow checked`, `data-log-expand`, "Operating system debian-12"), not: s(">Retry<", "Activate anyway")})
	release()
	h.Drain()
	h2 := newH(t)
	h2.StallSmoke(true)
	id2 := h2.Create(h2.Form())
	h2.Drain()
	b2 := "/servers/" + sid(id2)
	hRun(h2, step{p: b2, has: s("Failed", "Stopped at Smoke test", "the proxy test through main failed", ">Retry<", "Activate anyway", "Retire", b2+"/retire", b2+"/retry", b2+"/activate", `id="log" class="log" tabindex="0"`, `data-log-expand`), not: s("Cancel provisioning", `data-log-follow`)})
	h3 := newH(t)
	h3.VPS.ComposeUpFails = "port is already allocated"
	id3 := h3.Create(h3.Form())
	h3.Drain()
	hRun(h3, step{p: "/servers/" + sid(id3), has: s("Stopped at Install", "port is already allocated", ">Retry<"), not: s("Activate anyway")}, P("/servers/"+sid(id3)+"/activate", nil, 409))
	eq(t, h3.Server(id3).State == "failed", "refused activation changed server")
	hRun(h2, R(b2+"/activate", nil, ""), step{p: b2, has: s("Unknown", "Endpoints", "🇳🇱 Netherlands 1"), not: s(">Retry<", "Activate anyway")})
	h4, id4, b4 := provisioned(t)
	ep := firstEP(t, h4, id4)
	hRun(h4, step{p: b4, has: s("Unknown", "nl-1.hosts.proxier.test", "VLESS XHTTP behind nginx", "v1", "Endpoints", "🇳🇱 Netherlands 1", "Reveal", "Notes", "/jobs?subject=server:"+sid(id4), "/activity?subject=server:"+sid(id4), "is active", "Recent events"), not: s("Cancel provisioning", ">Retry<", serverstest.DefaultRootPassword, ep.Credential, ep.Params["path"])}, step{p: "/servers/99999", st: 404})
}
func TestRetryPage(t *testing.T) {
	h := newH(t)
	f := h.Form()
	f.RootPassword = "wrong-password"
	id := h.Create(f)
	h.Drain()
	p := "/servers/" + sid(id) + "/retry"
	hRun(h, step{p: p, has: s(`name="root_password"`, "Retry nl-1", "authentication failed", "Keeps template version v1"), not: s("overwrite_dns")}, P(p, nil, 422, "Enter the root password."), RD(p, vals("root_password", serverstest.DefaultRootPassword), ""))
	eq(t, h.Server(id).State == "active", "not active: %s", h.Server(id).FailedError)
	h2 := newH(t)
	h2.CF.AddRecord("proxier.test", "nl-1.hosts.proxier.test", "203.0.113.9", "")
	id2 := h2.Create(h2.Form())
	h2.Drain()
	p2 := "/servers/" + sid(id2) + "/retry"
	hRun(h2, step{p: p2, has: s("overwrite_dns", "203.0.113.9", "Overwrite the existing DNS record"), not: s(`name="root_password"`)}, RD(p2, vals("overwrite_dns", "1"), ""), step{p: p2, st: 303})
	eq(t, h2.Server(id2).State == "active", "not active: %s", h2.Server(id2).FailedError)
}
func TestEndpointURIReveal(t *testing.T) {
	h, id, base := provisioned(t)
	ep := firstEP(t, h, id)
	hRun(h,
		step{p: base, has: s("vless://••••", `hx-get="`+base+`/endpoints/main/uri"`), not: s(ep.Credential, ep.Params["path"], "vless://"+ep.Credential)},
		step{p: base + "/endpoints/main/uri", ns: true, has: s("vless://"+ep.Credential+"@nl-1.hosts.proxier.test:443", "type=xhttp", "security=tls", "data-copy=", "Copy")},
		step{p: base + "/endpoints/nope/uri", st: 404},
	)
	eq(t, len(h.Events("server.created"))+len(h.Events("server.activated")) == 2, "events changed")
}
func TestEndpointQR(t *testing.T) {
	h, id, base := provisioned(t)
	hRun(h, step{p: base + "/endpoints/main/qr", ns: true, has: s("<dialog", `data-autoopen`, "<svg", `class="qr"`, "🇳🇱 Netherlands 1", "QR code of the connection"), not: s("style=", "<script", firstEP(t, h, id).Credential)})
}
func TestServerNotes(t *testing.T) {
	h, id, base := provisioned(t)
	hRun(h, R(base+"/notes", vals("notes", "renews on the 5th\r\nplan: 1 vCPU"), ""))
	ev := h.Events("server.notes_changed")
	eq(t, h.Server(id).Notes == "renews on the 5th\nplan: 1 vCPU" && len(ev) == 1 && ev[0].Actor == events.MemberActor(1) && ev[0].Subject.String() == "server:"+sid(id), "notes/events mismatch")
	hRun(h, R(base+"/notes", vals("notes", "renews on the 5th\nplan: 1 vCPU"), ""), G(base+"?saved=notes", "renews on the 5th", "Notes saved."), P(base+"/notes", vals("notes", strings.Repeat("x", 10001)), 422, "at most 10 000"))
	eq(t, len(h.Events("server.notes_changed")) == 1 && h.Server(id).Notes == "renews on the 5th\nplan: 1 vCPU", "unchanged/refused save mutated state")
	hRun(h, R(base+"/notes", vals("notes", ""), ""))
	eq(t, len(h.Events("server.notes_changed")) == 2, "clearing did not record event")
}
func TestServersListSearchAndDashboard(t *testing.T) {
	h := newH(t)
	hRun(h, G("/servers", "No servers yet.", "New server"))
	h.StallSmoke(true)
	id := h.Create(h.Form())
	h.Drain()
	href := `href="/servers/` + sid(id) + `"`
	hRun(h, G("/servers", "nl-1", "Failed", "127.0.0.1", "nl-1.hosts.proxier.test", "VLESS XHTTP behind nginx v1", href), G("/search?q=nl-1", href), G("/search?q=127.0.0", href), G("/search?q=hosts.prox", href), G("/", "Servers", "nl-1", "Smoke test", href))
	execDB(t, h.Site, `UPDATE servers_servers SET state = 'retired'`)
	hRun(h, step{p: "/servers", not: s(href)}, G("/servers?retired=1", href))
}
func TestCancelProvisioningFromThePage(t *testing.T) {
	h := newH(t)
	reached, release := h.VPS.Hold(remote.OpDockerInstall)
	id := h.Create(h.Form())
	<-reached
	hRun(h, R("/servers/"+sid(id)+"/cancel", nil, ""))
	release()
	h.Drain()
	srv := h.Server(id)
	eq(t, srv.State == "failed" && srv.FailedError == "cancelled", "server: %s %q", srv.State, srv.FailedError)
	hRun(h, P("/servers/"+sid(id)+"/cancel", nil, 409))
}
func TestPreviewForAServer(t *testing.T) {
	h, id, _ := provisioned(t)
	ep, base := firstEP(t, h, id), "/templates/"+sid(h.TemplateID)
	hRun(h, G(base+"/edit", `name="server"`, `<option value="`+sid(id)+`">nl-1</option>`, "Sample server"))
	d, err := h.Mod.Templates.Draft(bg, h.TemplateID)
	must(t, err)
	form := vals("revision", strconv.Itoa(d.Revision), "server", sid(id))
	for p, b := range d.Files {
		form.Set("file["+p+"]", string(b))
	}
	hRun(h, step{m: "P", p: base + "/draft/preview", v: form, ns: true, has: s("Rendered for nl-1 (127.0.0.1)", "Secrets are shown as •••", "Reveal secrets", "nl-1.hosts.proxier.test", "•••"), not: s(ep.Credential, ep.Params["path"], "Sample server")})
	form.Set("reveal", "1")
	hRun(h, step{m: "P", p: base + "/draft/preview", v: form, ns: true, has: s("with its secrets", ep.Credential), not: s("Reveal secrets")})
	form.Set("server", "4242")
	hRun(h, P(base+"/draft/preview", form, 200, "not an active server of this template"))
}
func TestServerListFilters(t *testing.T) {
	h, nl1, _, _, _ := fleet(t)
	sameList(t, "default", page(h, "/servers"), "de-1", "nl-1", "nl-2", "nl-3")
	execDB(t, h.Site, `UPDATE servers_servers SET state = 'retired', health = NULL WHERE name = 'nl-2'`)
	all := page(h, "/servers?state=all")
	sameList(t, "show retired", all, "de-1", "nl-1", "nl-2", "nl-3")
	has(t, all, `href="/servers"`, `aria-pressed="true"`)
	for q, want := range map[string][]string{
		"": s("de-1", "nl-1", "nl-3"), "?retired=1": s("de-1", "nl-1", "nl-2", "nl-3"), "?state=retired": s("nl-2"), "?state=failed": s("nl-3"), "?state=active": s("de-1", "nl-1"), "?health=unknown": s("de-1", "nl-1"), "?health=healthy": nil,
		"?country=DE": s("de-1"), "?country=NL": s("nl-1", "nl-3"), "?country=nl": s("nl-1", "nl-3"), "?country=ZZ": s("de-1", "nl-1", "nl-3"), "?location=1": s("de-1", "nl-1", "nl-3"),
		"?template=" + sid(h.TemplateID): s("de-1", "nl-1", "nl-3"), "?template=4242": nil, "?state=active&country=NL&health=unknown": s("nl-1"), "?state=failed&country=DE": nil,
	} {
		sameList(t, q, page(h, "/servers"+q), want...)
	}
	hRun(h, step{p: "/servers?state=active&country=DE", has: s(`<option value="active" selected>`, `<option value="DE" selected>🇩🇪 Germany</option>`, `<option value="NL">🇳🇱 Netherlands</option>`, `>Any country<`, `href="/servers?country=DE&amp;state=all"`, "Clear filters"), not: s(`<option value="SE"`)}, G("/servers?state=failed&country=SE", "No server matches these filters", `<option value="SE" selected>🇸🇪 Sweden</option>`))
	has(t, inRussian(t, h, "/servers"), `<option value="DE">🇩🇪 Германия</option>`, ">Любая страна<")
	execDB(t, h.Site, `UPDATE servers_servers SET health = 'down', health_since = created_at WHERE name = 'nl-1'`)
	sameList(t, "sort health", page(h, "/servers?sort=health"), "nl-1", "de-1", "nl-3")
	sameList(t, "sort name", page(h, "/servers?sort=name"), "de-1", "nl-1", "nl-3")
	insertSample(t, h, h.Server(nl1).ID, store.Sample{RXBytes: sql.NullInt64{Int64: 1 << 20, Valid: true}, TXBytes: sql.NullInt64{Int64: 1 << 20, Valid: true}})
	sameList(t, "sort traffic", page(h, "/servers?sort=traffic"), "nl-1", "de-1", "nl-3")
}
func TestServerListColumns(t *testing.T) {
	h, id, base := provisioned(t)
	hRun(h, step{p: "/servers", has: s("nl-1", "Unknown", "127.0.0.1", "nl-1.hosts.proxier.test", "VLESS XHTTP behind nginx v1", "Run checks now", "Upgrade to default version", "Pause checks", `<span class="subtle">—</span>`, `class="srv-table tbl"`, `title="nl-1"`, `title="nl-1.hosts.proxier.test"`, `title="VLESS XHTTP behind nginx v1"`), not: s(`role="meter"`, "available")}, G(base, `<p class="subtle facts"><span>Netherlands</span> · <span>`, `title="nl-1.hosts.proxier.test">nl-1.hosts.proxier.test</span></p>`))
	insertSample(t, h, id, store.Sample{CPUPct: sql.NullFloat64{Float64: 25, Valid: true}, MemUsed: 512, MemTotal: 1024, DiskUsed: 900, DiskTotal: 1000, RXBytes: sql.NullInt64{Int64: 3 << 20, Valid: true}, TXBytes: sql.NullInt64{Valid: true}})
	insertResult(t, h, id, store.CheckResult{Kind: "proxy", EndpointKey: "main", Vantage: "home", At: db.At(time.Now()), OK: true, Detail: `{"connect_ms":50,"first_byte_ms":321,"kbps":5000}`})
	pubV2(h)
	has(t, page(h, "/servers"), `role="meter"`, `aria-valuenow="25"`, `aria-valuenow="50"`, `aria-valuenow="90"`, "321 ms", "3.0 MiB", "v2 is available")
	addSrv(h, "10.77.0.3", "", true)
	hRun(h, step{p: "/servers?state=failed", has: s("nl-2", "Failed"), not: s(`role="meter"`, "321 ms")})
}
func TestBulkActions(t *testing.T) {
	h, nl1, nl2, nl3, _ := fleet(t)
	jobCount := func(typ string) (n int) {
		must(t, h.App.DB.R.Get(&n, `SELECT count(*) FROM jobs WHERE type = ?`, typ))
		return n
	}
	both, before := vals("server", sid(nl1), "server", sid(nl2)), jobCount("servers.selfcheck")
	hRun(h,
		G("/servers", `data-bulk`, `data-bulk-all`, `formaction="/servers/bulk/checks"`, `formaction="/servers/rollout/plan"`, `formaction="/servers/bulk/pause"`, `name="server" value="`+sid(nl1)+`" form="bulk" data-state="active"`, `name="server" value="`+sid(nl3)+`" form="bulk" data-state="other"`, "not active"),
		RD("/servers/bulk/checks", both, "/servers?bulk=checks&n=2*", "Checks queued for 2 servers"),
		P("/servers/bulk/pause", both, 200, "nl-1", "nl-2", `name="d"`, `name="server" value="`+sid(nl1)+`"`),
	)
	eq(t, jobCount("servers.selfcheck")-before == 2 && h.Server(nl1).Health != "paused", "checks/pause pre-check mismatch")
	hRun(h, R("/servers/bulk/pause", vals("server", sid(nl1), "server", sid(nl2), "d", "6h"), ""), P("/servers/bulk/pause", vals("server", sid(nl1), "d", "nonsense"), 422))
	for _, id := range []int64{nl1, nl2} {
		hl, _ := store.GetHealth(bg, h.App.DB.R, id)
		eq(t, !hl.PausedUntil.IsZero() && hl.Health == "paused", "server %d: %+v", id, hl)
	}
	hl, _ := store.GetHealth(bg, h.App.DB.R, nl3)
	eq(t, hl.PausedUntil.IsZero(), "failed server was paused")
	before = jobCount("servers.selfcheck")
	hRun(h, P("/servers/bulk/checks", vals("server", sid(nl1), "server", sid(nl3), "d", "1h"), 409), P("/servers/bulk/pause", vals("server", sid(nl1), "server", sid(nl3), "d", "1h"), 409), P("/servers/bulk/checks", url.Values{}, 422))
	eq(t, jobCount("servers.selfcheck") == before, "refused selection queued self-checks")
}
func TestServerListPhone(t *testing.T) {
	h, id, _ := provisioned(t)
	execDB(t, h.Site, `UPDATE servers_servers SET health = 'down', health_since = created_at, health_reason = '{"key":"health.reason.waiting"}' WHERE id = ?`, id)
	body := page(h, "/servers")
	has(t, body[strings.Index(body, `class="srv-cards"`):], `class="row srv-card pc-row"`, "nl-1", "Down", "since")
	lacks(t, body, ` style=`)
	m := regexp.MustCompile(`href="(/static/[^"]+/css/app\.css)"`).FindStringSubmatch(body)
	eq(t, m != nil && regexp.MustCompile(`(?s)@media \(max-width: 760px\) \{[^@]*\.srv-table[^}]*display: none[^@]*\.srv-cards \{ display: block`).MatchString(page(h, m[1])), "stylesheet missing or does not show cards under 760px")
}

// ---- new server form --------------------------------------------------------

func TestCountryPickerFollowsTheIPUntilChosen(t *testing.T) {
	h, answer := newH(t), "NL"
	geo := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer + "\n")) }))
	t.Cleanup(geo.Close)
	old := geoip.Client
	geoip.Client = geo.Client()
	t.Cleanup(func() { geoip.Client = old })
	setCfg(t, h.Site, "servers", "servers.ip_country_url", geo.URL+"/{ip}")
	sum := func(ip, text, auto string) string {
		return h.Login.MustPost("/servers/new/summary", newServerForm(h, "ip", ip, "country", text, "country_auto", auto, "-root_password"), 200)
	}
	const nl = "🇳🇱 Netherlands · NL"
	check(t, sum("203.0.113.24", "", ""), s(`<div id="country-pick" class="field" hx-swap-oob="true">`, `value="`+nl+`"`, `name="country_auto" value="NL"`, "Suggested from the IP (NL)", "nl-1.hosts.proxier.test", "🇳🇱 Netherlands 1"), s(`<datalist`))
	check(t, sum("203.0.113.24", nl, "NL"), s(`<p class="help" id="country-hint" hx-swap-oob="true">Suggested from the IP (NL)`), s(`id="country-pick"`))
	answer = "DE"
	has(t, sum("203.0.113.25", nl, "NL"), `id="country-pick"`, `value="🇩🇪 Germany · DE"`, `name="country_auto" value="DE"`, "de-1")
	answer = "SE"
	for _, c := range [][3]string{{"Neth", "DE", ""}, {"Neth", "", ""}, {"", "DE", ""}, {"Germany", "", "de-1"}, {"🇫🇮 Finland · FI", "DE", "fi-1"}} {
		b := sum("203.0.113.26", c[0], c[1])
		check(t, b, s(`<p class="help" id="country-hint" hx-swap-oob="true">Suggested from the IP&#39;s country.`), s(`id="country-pick"`, "Suggested from the IP ("))
		if c[2] != "" {
			has(t, b, c[2]+".hosts.proxier.test")
		} else {
			check(t, b, s("Pick a country to see the server&#39;s name."), s("Pick a country from the list."))
		}
	}
}
func TestNewServerForm(t *testing.T) {
	h := newH(t)
	tid := sid(h.TemplateID)
	hRun(h,
		step{p: "/servers/new", has: s(`hx-post="/servers/new/summary"`, `hx-params="not root_password"`, `name="root_password"`, `type="password"`, "Will be created", "Let&#39;s Encrypt email", "VLESS XHTTP behind nginx", "v1 · default", `name="country"`, `list="countries"`, `<datalist id="countries">`, `<option value="🇳🇱 Netherlands · NL">`, `<option value="🇸🇪 Sweden · SE">`, `name="country_auto" value=""`, "Its code is the first half of the server name.", "Pick a country to see the server&#39;s name."), not: s(`· UK"`, `· DD"`, `· SU"`)},
		step{m: "P", p: "/servers/new/summary", v: newServerForm(h, "ip", "203.0.113.24", "root_password", "must-not-be-read", "country", "🇳🇱 Netherlands · NL", "country_auto", ""), has: s("nl-1", "nl-1.hosts.proxier.test", "A nl-1.hosts.proxier.test → 203.0.113.24", "Netherlands 1"), not: s("must-not-be-read", `id="params"`)},
		P("/servers/new/summary", newServerForm(h, "ip", "203.0.113.24", "country", "NL", "params_for", "0:0"), 200, `id="params"`, `hx-swap-oob="true"`, "Let&#39;s Encrypt email"),
		step{m: "P", p: "/servers", v: vals("ip", "nope", "country", "nl", "template", tid, "root_password", "typed-secret"), st: 422, has: s("Enter an IPv4 address", `value="🇳🇱 Netherlands · NL"`), not: s("typed-secret")},
		P("/servers", vals("ip", "203.0.113.24", "country", "Atlantis", "country_auto", "NL", "template", tid, "root_password", "x"), 422, "Pick a country from the list.", `value="Atlantis"`, `name="country_auto" value="NL"`, `aria-invalid`),
		P("/servers", vals("ip", "203.0.113.24", "template", tid, "root_password", "x"), 422, "Pick a country."),
	)
	has(t, inRussian(t, h, "/servers/new"), `<option value="🇳🇱 Нидерланды · NL">`)
	eq(t, len(listSrvs(h)) == 0, "created anyway")
}
func TestCreateServerFromForm(t *testing.T) {
	h := newH(t)
	hRun(h, RD("/servers", newServerForm(h, "country", "🇳🇱 Netherlands · NL", "notes", "made by a test", "param.letsencrypt_email", "me@example.com"), "/servers/*"))
	srvs := listSrvs(h)
	eq(t, len(srvs) == 1 && srvs[0].State == "active" && srvs[0].Notes == "made by a test" && srvs[0].Country == "NL" && srvs[0].Name == "nl-1" && strings.Contains(srvs[0].Params, "me@example.com"), "servers: %+v", srvs)
	lacks(t, page(h, "/servers/"+sid(srvs[0].ID)), h.Form().RootPassword)
}
func TestNewServerRefusedWhenRouted(t *testing.T) {
	h, g := newH(t), &routedGuard{}
	h.Mod.SetRouting(g)
	const want = "nl-1.hosts.proxier.test is covered by proxier.test (my-sites) in Main: Proxier&#39;s checks would go into the tunnel. Take it out of the list first."
	form := newServerForm(h, "param.letsencrypt_email", "me@example.com")
	hRun(h, P("/servers/new/summary", newServerForm(h, "ip", "203.0.113.24"), 200, want), P("/servers", form, 422, want))
	eq(t, len(listSrvs(h)) == 0 && len(g.asked) > 0 && g.asked[len(g.asked)-1] == "nl-1.hosts.proxier.test", "asked=%v", g.asked)
	h.Mod.SetRouting(nil)
	hRun(h, R("/servers", form, "/servers/*"))
}
func TestNewServerTemplateVersionRefresh(t *testing.T) {
	h := newH(t)
	for range 5 {
		pubV2(h)
	}
	tid := sid(h.TemplateID)
	form := vals("template", tid, "version", "1", "params_for", "0:1", "country", "NL")
	body := h.Login.MustPost("/servers/new/summary", form, 200)
	has(t, body, `id="srv-ver"`, `hx-swap-oob="true"`, `name="params_for" value="`+tid+`:6"`, `<option value="6" selected`)
	for i := 1; i <= 6; i++ {
		has(t, body, `<option value="`+strconv.Itoa(i)+`"`)
	}
	form.Set("params_for", tid+":6")
	has(t, h.Login.MustPost("/servers/new/summary", form, 200), `<option value="1" selected`, `name="params_for" value="`+tid+`:1"`)
	form.Set("params_for", tid+":1")
	lacks(t, h.Login.MustPost("/servers/new/summary", form, 200), `id="srv-ver"`, `id="params"`)
	unpub, err := h.Mod.Templates.Create(bg, "Unpublished", "unpub", "", "admin")
	must(t, err)
	hRun(h, G("/servers/new?template="+sid(unpub), "Will be created"), P("/servers", newServerForm(h, "template", sid(unpub), "version", ""), 422, "has no published version"))
	hRun(h, R("/servers", newServerForm(h, "version", "6", "param.letsencrypt_email", "me@example.com"), "/servers/*"))
	srvs := listSrvs(h)
	eq(t, len(srvs) == 1 && srvs[0].TemplateVersion == 6, "servers: %+v", srvs)
}
func TestNewServerCustomHostname(t *testing.T) {
	h := newH(t)
	h.Mod.SetRouting(&routedGuard{})
	const want = "vpn.proxier.test is covered by proxier.test (my-sites) in Main"
	form := newServerForm(h, "hostname", "vpn.proxier.test")
	hRun(h, P("/servers/new/summary", newServerForm(h, "ip", "203.0.113.24", "hostname", "vpn.proxier.test"), 200, want), P("/servers", form, 422, want, `name="hostname" value="vpn.proxier.test"`))
	h.Mod.SetRouting(nil)
	hRun(h, P("/servers", newServerForm(h, "hostname", "vpn"), 422, "Enter a full DNS name such as vpn.example.com."), RD("/servers", form, "/servers/*"))
	srvs := listSrvs(h)
	eq(t, len(srvs) == 1 && srvs[0].ManagementHostname == "vpn.proxier.test", "servers: %+v", srvs)
}
func TestNewServerHostnameByHand(t *testing.T) {
	h := newH(t)
	sum, form := newServerForm(h, "hostname", "vpn.example.org", "-root_password"), newServerForm(h, "hostname", "vpn.example.org")
	hRun(h, step{m: "P", p: "/servers/new/summary", v: sum, has: s("A vpn.example.org → 127.0.0.1", "Create this record at your DNS provider", `data-action="srv.check_dns"`, `hx-vals='{"check_dns": "1"}'`), not: s("proxier:nl-1", "does not point")})
	sum.Set("check_dns", "1")
	hRun(h, P("/servers/new/summary", sum, 200, "vpn.example.org does not point to 127.0.0.1 yet (ns.fake answered nothing)"))
	h.SetRecord("vpn.example.org", "127.0.0.1")
	hRun(h, P("/servers/new/summary", sum, 200, "The record is in place: ns.fake answered 127.0.0.1."))
	h.SetRecord("vpn.example.org")
	hRun(h, P("/servers", form, 422, "Create the record A vpn.example.org → 127.0.0.1 at your DNS provider and check again."))
	h.SetRecord("vpn.example.org", "127.0.0.1")
	hRun(h, RD("/servers", form, "/servers/*"))
	srvs := listSrvs(h)
	eq(t, len(srvs) == 1 && srvs[0].State == "active", "servers: %+v", srvs)
	base := "/servers/" + sid(srvs[0].ID)
	hRun(h, G(base+"/ip", "Point vpn.example.org at the new IP at your DNS provider", "Checks that vpn.example.org points to the new IP"), G(base+"/retire", "The record of vpn.example.org was made by hand at another DNS provider"))
}
func TestNewServerAccessAndSetup(t *testing.T) {
	h := newH(t)
	hRun(h, step{p: "/servers/new", has: s(`name="access"`, `value="password"`, `value="key"`, `name="ssh_user"`, `name="setup"`, `value="minimal"`), not: s(`name="skip_dns"`)}, step{m: "P", p: "/servers/new/summary", v: newServerForm(h, "-root_password", "access", "key", "ssh_user", "root", "setup", "minimal"), not: s("Enter the root password")}, P("/servers", newServerForm(h, "-root_password", "access", "key", "ssh_user", "not a user", "setup", "minimal", "param.letsencrypt_email", "me@example.com"), 422, "Use an account name"))
	eq(t, len(listSrvs(h)) == 0, "created anyway")
}
func TestNewServerShowsRelevantOptions(t *testing.T) {
	h := newH(t)
	body := page(h, "/servers/new")
	eq(t, !hasAttr(t, body, "details", "class", "srv-options", "open") && hasAttr(t, body, "input", "name", "ssh_user", "disabled") && !hasAttr(t, body, "input", "name", "root_password", "disabled"), "default states wrong")
	setCfg(t, h.Site, "servers", "servers.default_access", "key", "servers.default_setup", "minimal")
	body = page(h, "/servers/new")
	eq(t, hasAttr(t, body, "details", "class", "srv-options", "open") && hasAttr(t, body, "input", "name", "root_password", "disabled") && !hasAttr(t, body, "input", "name", "ssh_user", "disabled"), "key/minimal states wrong")
	eq(t, hasAttr(t, h.Login.MustPost("/servers", newServerForm(h, "-root_password", "access", "key", "ssh_user", "root", "setup", "full", "param.letsencrypt_email", "me@example.com"), 422), "details", "class", "srv-options", "open"), "setup error hidden")
	form := newServerForm(h, "-root_password", "access", "key", "setup", "minimal", "hostname", "vpn.example.org", "skip_dns", "1")
	sum := h.Login.MustPost("/servers/new/summary", form, 200)
	eq(t, hasAttr(t, sum, "input", "name", "skip_dns", "checked") && hasAttr(t, sum, "button", "data-action", "srv.check_dns", "disabled"), "skip_dns/check_dns state wrong")
	lacks(t, body, `<details class="srv-options" open><summary>Additional addresses`)
	has(t, h.Login.MustPost("/servers", newServerForm(h, "-root_password", "access", "key", "ssh_user", "proxier", "setup", "full", "add_ip", "not-an-ip", "add_host", "alt.example.com"), 422), `<details class="srv-options" open><summary>Additional addresses`)
	form.Set("hostname", "vpn.proxier.test")
	lacks(t, h.Login.MustPost("/servers/new/summary", form, 200), `name="skip_dns"`)
}
func TestNewServerSeparateConnectionIP(t *testing.T) {
	h := newH(t)
	f, form := h.Form(), newServerForm(h, "ssh_ip", "192.168.1.10")
	hRun(h, G("/servers/new", `name="ssh_ip"`, "Advanced IP configuration"), P("/servers/new/summary", form, 200, "192.168.1.10", "A nl-1.hosts.proxier.test → "+f.IP), P("/servers", newServerForm(h, "ssh_ip", "192.168.1.10", "country", "invalid"), 422, `name="ssh_ip" value="192.168.1.10"`), P("/servers", newServerForm(h, "ssh_ip", "not-an-ip"), 422, "Enter a valid IPv4 or IPv6 address for SSH"))
	h.Unreachable(f.IP, true)
	hRun(h, RD("/servers", form, "/servers/*"))
	srvs := listSrvs(h)
	eq(t, len(srvs) == 1 && srvs[0].SSHIP == "192.168.1.10" && srvs[0].IP == f.IP && srvs[0].State == "active", "servers: %+v", srvs)
}
func TestNewServerFormHasAddressRows(t *testing.T) {
	has(t, page(newH(t), "/servers/new"), `name="add_ip"`, `name="add_host"`, `data-addr-add`, "Additional addresses")
}

// ---- deploy, rollout, health, stats, dashboard ------------------------------

func TestPlanScreen(t *testing.T) {
	h, id, base := provisioned(t)
	v2 := h.PublishVersion(func(fs map[string][]byte) {
		for _, fn := range []func(map[string][]byte){v2Mod, replace("manifest.yaml", "  - { key: container_postfix, kind: hex, length: 4 }\n", "  - { key: container_postfix, kind: hex, length: 4 }\n  - { key: stats_token, kind: hex, length: 16 }\n"), replace(".env", "SERVER_DOMAIN=", "STATS_TOKEN={{ .Gen.stats_token }}\nSERVER_DOMAIN="), replace("manifest.yaml", "fp: chrome", "fp: firefox")} {
			fn(fs)
		}
	}, true)
	v2s := strconv.Itoa(v2)
	hRun(h, step{p: base + "/redeploy", has: s("Redeploy nl-1", "Nothing to change.", "Force redeploy", "Nothing is applied yet"), not: s("Apply upgrade")})
	body := page(h, base+"/upgrade?version="+v2s)
	has(t, body, "Upgrade nl-1 from v1 to v2", "site/index.html", ".env", "&lt;!-- v2 --&gt;", "New generated values", "stats_token", "new connection URI", "Endpoint main", "Upload 2 files", "Apply upgrade", "secrets masked", "•••stats_token•••", "•••container_postfix•••")
	for _, v := range genSecrets(h, id) {
		lacks(t, body, v)
	}
	m := hashField.FindStringSubmatch(body)
	eq(t, m != nil && m[1] != "", "the Apply form has no plan hash")
	hRun(h, R(base+"/apply", vals("kind", "upgrade", "version", v2s, "hash", m[1]), base+"?job=*", "Change", "Connect", "Upload files", "Redeploy", `data-stream="/jobs/`))
	h.Drain()
	eq(t, h.Server(id).TemplateVersion == v2, "server at v%d", h.Server(id).TemplateVersion)
	hRun(h, step{p: base, has: s("Template", "v2"), not: s("is available")}, G(base+"/upgrade?version=1", "Upgrade nl-1 from v2 to v1", "This goes from v2 back to v1."), P(base+"/apply", vals("kind", "redeploy"), 200, "Nothing to change."))
}
func TestPlanScreenAsksForMissingParameters(t *testing.T) {
	h, _, base := provisioned(t)
	v2 := strconv.Itoa(h.PublishVersion(replace("manifest.yaml", "generated:", "  - key: log_level\n    label: Log level\n    type: string\n    required: true\n    sample: warn\n\ngenerated:"), true))
	hRun(h, step{p: base + "/upgrade?version=" + v2, has: s("Log level", "needs values", `name="param.log_level"`, "Show the plan"), not: s("Apply upgrade", "Steps that will run")}, P(base+"/plan", vals("kind", "upgrade", "version", v2, "param.log_level", "warn"), 200, "Apply upgrade", "Steps that will run", `value="warn"`), P(base+"/apply", vals("kind", "upgrade", "version", v2), 422, `name="param.log_level"`))
}
func TestStackTab(t *testing.T) {
	h, id, base := provisioned(t)
	secret := genSecrets(h, id)
	cur, ok, err := store.CurrentDeployment(bg, h.App.DB.R, id)
	eq(t, err == nil && ok, "current deployment: %v %v", ok, err)
	hRun(h,
		step{p: base + "/stack?file=xray-config.json", has: s("Stack", "compose.yaml", "xray-config.json", "nginx/", "default.conf.template", "Deployments", "provision", "secrets masked", "•••xhttp_path•••", "Reveal", "secrets"), not: s(secret["xhttp_path"], secret["client_uuid"], secret["container_postfix"])},
		step{p: base + "/stack/files/" + sid(cur.ID) + "/xray-config.json", ns: true, has: s(secret["xhttp_path"], secret["client_uuid"])},
		step{p: base + "/stack/files/" + sid(cur.ID) + "/nope.txt", st: 404},
	)
	oldUUID, v2 := secret["client_uuid"], pubV2(h)
	_, err = h.Mod.Deploy.Rotate(bg, id, "admin")
	must(t, err)
	h.Drain()
	hRun(h, RD(base+"/apply", vals("kind", "upgrade", "version", strconv.Itoa(v2)), ""), step{p: base + "/stack", has: s("rotation", "upgrade", "provision", ">Diff<"), not: s(oldUUID)})
	deps, _ := store.Deployments(bg, h.App.DB.R, id)
	hRun(h, step{p: base + "/stack/diff/" + sid(deps[0].ID), has: s("site/index.html", "&lt;!-- v2 --&gt;", "against the previous deployment"), not: s(oldUUID, secret["xhttp_path"])}, step{p: base + "/stack/diff/" + sid(deps[len(deps)-1].ID), st: 404})
	for _, d := range deps {
		if d.Kind == "rotate" {
			check(t, page(h, base+"/stack/diff/"+sid(d.ID)), s("xray-config.json", "•••client_uuid (old)•••", "•••client_uuid (new)•••"), s(oldUUID))
		}
	}
	res, err := h.App.DB.W.Exec(`UPDATE servers_deployed_files SET content = ? WHERE deployment_id = ? AND path = 'site/index.html'`, []byte("corrupt"), cur.ID)
	must(t, err)
	n, err := res.RowsAffected()
	eq(t, err == nil && n == 1, "corrupt sibling rows: %d %v", n, err)
	hRun(h, step{p: base + "/stack/files/" + sid(cur.ID) + "/xray-config.json", ns: true, has: s(secret["xhttp_path"], secret["client_uuid"])})
}
func TestRolloutPage(t *testing.T) {
	h := newH(t)
	form := vals("server", sid(h.Provisioned()), "server", sid(h.AddServer("10.77.0.2")), "server", sid(h.AddServer("10.77.0.3")))
	pubV2(h)
	hRun(h, G("/templates/"+sid(h.TemplateID), "Servers on older versions", "Upgrade all to v2…", "/servers/rollout/plan"), step{m: "P", p: "/servers/rollout/plan", v: form, has: s("Upgrade 3 servers to v2", "nl-1", "nl-2", "nl-3", "v1 → v2", "1 file changed", "Start rollout"), not: s("disabled data-action")}, step{p: "/servers/rollouts/9999", st: 404})
	h.ProxyAccepts(func(e endpoint.Endpoint) bool { return !strings.HasPrefix(e.Host, "nl-2.") })
	loc := h.Login.MustRedirect("/servers/rollout", form, "/servers/rollouts/*")
	h.WaitFor("the rollout to end", func() bool {
		ro, err := store.ListRollouts(bg, h.App.DB.R, 1)
		return err == nil && len(ro) == 1 && !ro[0].FinishedAt.IsZero()
	})
	check(t, page(h, loc), s("Rolling upgrade to v2", "stopped by a failure", "nl-1", "upgraded", "nl-2", "failed", "proxy test", "nl-3", "not started", "1 done · 1 failed · 1 not started"), s(`hx-trigger="every 2s"`, "Stop rollout"))
	h.ProxyAccepts(nil)
	reached, release := h.VPS.Hold(remote.OpComposeUp)
	loc = h.Login.MustRedirect("/servers/rollout", form, "/servers/rollouts/*")
	<-reached
	hRun(h, G(loc, `hx-trigger="every 2s"`, "Stop rollout", "upgrading", "skipped", "already at this version"), R(loc+"/stop", nil, ""))
	release()
	h.Drain()
}
func TestRotateDialogWithoutLinks(t *testing.T) {
	h, _, base := provisioned(t)
	for _, u := range []servers.UsageReader{nil, usage{}} {
		h.Mod.SetUsage(u)
		check(t, page(h, base+"/rotate"), s("Rotate the credentials of nl-1", "client_uuid", "xhttp_path", "No link serves this server; no app is affected.", "Apps refresh within their update interval", "Rotate"), s("container_postfix", "0 links"))
	}
	h.Mod.SetUsage(usage{subs: []string{"Family"}, links: 3})
	has(t, page(h, base+"/rotate"), "3 links in 1 subscriptions serve this server.")
	h.Mod.SetUsage(nil)
	hRun(h, RD(base+"/rotate", nil, base+"?job=*"))
	eq(t, len(h.Events("server.credentials_rotated")) == 1, "%d rotations", len(h.Events("server.credentials_rotated")))
}
func TestServerActionsOnThePage(t *testing.T) {
	h, id, base := provisioned(t)
	hRun(h,
		step{p: base, has: s("Actions", "Redeploy…", "Edit parameters…", "Rotate credentials…", "Restart stack", "Update images", "Reboot", "Container logs", base+"/redeploy", base+"/params", base+"/rotate", base+"/restart", base+"/images", base+"/reboot", base+"/logs", `href="`+base+`/stack"`), not: s("Upgrade…", "Roll back…")},
		RD(base+"/restart", nil, base+"?job=*"), RD(base+"/images", nil, base+"?job=*"), RD(base+"/reboot", nil, base+"?job=*"), RD(base+"/logs", nil, "/jobs/*", "Container logs"), step{p: "/servers/9999/redeploy", st: 404},
	)
	v2 := pubV2(h)
	h.VPS.ComposeUpFails = "bad image"
	hRun(h, RD(base+"/apply", vals("kind", "upgrade", "version", strconv.Itoa(v2)), ""), G(base, "Roll back…", "The last change (upgrade) failed.", "bad image", "Upgrade…"), G(base+"/rollback", "Roll nl-1 back to v1", "Apply roll back", "uploaded again"), G(base+"/stack", "Roll back…"))
	failed := h.LastJob("servers.deploy")
	h.VPS.ComposeUpFails = ""
	hRun(h, RD("/jobs/"+sid(failed)+"/retry", nil, ""), step{p: base, has: s("bad image"), not: s("The last change", "Roll back…", "is available")}, step{p: base + "/stack", not: s("Roll back…")})
	eq(t, h.LastJob("servers.deploy") != failed && h.Server(id).TemplateVersion == v2, "retry left server at v%d", h.Server(id).TemplateVersion)
}
func TestHealthTab(t *testing.T) {
	h, id, base := provisioned(t)
	now := db.Now()
	insertResult(t, h, id, store.CheckResult{Kind: "self", Vantage: "home", OK: true, Class: "ok", At: now, Detail: js(map[string]any{"checks": []map[string]any{{"kind": "compose-running", "pass": true, "message": "2 containers running"}, {"kind": "disk-free", "pass": true, "message": "60% of the disk is free"}}})})
	insertResult(t, h, id, store.CheckResult{Kind: "proxy", EndpointKey: "main", Vantage: "home", OK: false, Class: "stalled", At: now, Detail: js(map[string]any{"error": "no data for 5s after 16 KB received"})})
	insertResult(t, h, id, store.CheckResult{Kind: "proxy", EndpointKey: "main", Vantage: "home", OK: true, At: db.At(now.Add(-time.Hour)), Detail: js(map[string]any{"first_byte_ms": 210, "kbps": 4200, "connect_ms": 40})})
	for node, ok := range map[string]bool{"ru1.node.check-host.net": false, "ru2.node.check-host.net": false, "de1.node.check-host.net": true, "fi1.node.check-host.net": true} {
		ru := strings.HasPrefix(node, "ru")
		insertResult(t, h, id, store.CheckResult{Kind: "external", Vantage: node, OK: ok, Class: map[bool]string{false: "timeout"}[ok], At: now, Detail: js(map[string]any{"region": map[bool]string{true: "ru", false: "abroad"}[ru], "country": map[bool]string{true: "ru", false: "de"}[ru], "ms": 31, "error": map[bool]string{false: "Connection timed out"}[ok]})})
	}
	setHealth(t, h, id, "blocked", "health.reason.blocked_abroad", map[string]any{"failure": "stalled: no data for 5s after 16 KB received", "ru_ok": 0, "ru": 2, "countries": []string{"de", "fi"}})
	writeDB(t, h, func(tx *sqlx.Tx) error {
		_, err := h.App.Events.Record(bg, tx, events.Event{Type: "server.health_changed", Subject: store.ServerSubject(id), Actor: "system", Payload: map[string]any{"from": "healthy", "to": "blocked", "reason": "x", "reason_key": "health.reason.blocked_unconfirmed", "reason_args": map[string]any{"failure": "stalled"}}})
		return err
	})
	hRun(h,
		step{p: base + "/health", has: s("Blocked", "Reachable from Germany and Finland, but the proxy fails from home", "0/2 Russian nodes connect", "Run checks now", "Pause checks", "Health timeline", "Reference check", "Self-check over SSH", "compose-running", "2 containers running", "Proxy test from home", "stalled", "no data for 5s after 16 KB received", "Nodes in Russia", "Nodes abroad", "timeout", "connected", `class="strip"`, `class="timeline"`, "healthy", "→"), not: s("style=")},
		G(base+"/health?range=7d", "Health timeline", `aria-pressed="true"`), G(base+"/health?range=30d", "Health timeline", `aria-pressed="true"`),
		step{m: "GHX", p: base + "/pause", has: s(`<dialog id="pause-dialog"`, "until I resume")},
		R(base+"/checks/run", url.Values{}, base+"/health?msg=over_budget&run=*", "the external check is over its limit", `hx-trigger="every 2s"`),
		P(base+"/pause", vals("d", "nonsense"), 422), step{p: "/servers/9999/health", st: 404},
	)
	setHealth(t, h, id, "paused", "health.reason.paused_forever", nil)
	execDB(t, h.Site, `UPDATE servers_servers SET checks_paused_until = ? WHERE id = ?`, store.PausedForever, id)
	hRun(h, step{p: base + "/health", has: s("Resume checks", "paused until you resume"), not: s("Run checks now</button>\n")}, R(base+"/pause", vals("d", "6h"), ""))
	eq(t, h.Server(id).Health == "paused", "health %s", h.Server(id).Health)
	hRun(h, R(base+"/resume", url.Values{}, ""))
	eq(t, h.Server(id).Health == "unknown", "health %s after resume", h.Server(id).Health)
}
func TestHealthTabHasNoEmptyBlocks(t *testing.T) {
	h, id, base := provisioned(t)
	verdictOf := func(body string) string {
		v := sitetest.Between(body, `<section class="verdict`, "</section>")
		eq(t, v != "", "no verdict")
		return v
	}
	setHealth(t, h, id, "healthy", "", nil)
	body := page(h, base+"/health")
	check(t, body, s("Run checks now", "Nodes in Russia and abroad (check-host.net)", ">check-host.net", "no result yet"), s(`class="verdict-body"`, ">Nodes in Russia (check-host.net)<", ">Nodes abroad (check-host.net)<"))
	has(t, verdictOf(body), "Healthy", "Pause checks")
	check(t, page(h, base+"/health?msg=queued&run="+strconv.FormatInt(time.Now().Unix(), 10)), s("Checks are queued", `hx-trigger="every 2s"`), s(`class="verdict-body"`))
	css, err := fs.ReadFile(ui.StaticFS, "css/app.css")
	must(t, err)
	has(t, string(css), `.verdict-head:last-child { border-bottom: 0; }`)
	insertResult(t, h, id, store.CheckResult{Kind: "external", Vantage: "de1.node.check-host.net", OK: true, Detail: js(map[string]any{"region": "abroad", "country": "de", "ms": 31})})
	check(t, page(h, base+"/health"), s(">Nodes in Russia (check-host.net)<", "no node in the latest check", ">Nodes abroad (check-host.net)<", "connected"), s("Nodes in Russia and abroad"))
	setHealth(t, h, id, "degraded", "health.reason.slow_first_byte", map[string]any{"seconds": "2.4"})
	has(t, verdictOf(page(h, base+"/health")), `class="verdict-body"`, "Slow: 2.4 s to first byte")
	setHealth(t, h, id, "paused", "health.reason.paused_forever", nil)
	execDB(t, h.Site, `UPDATE servers_servers SET checks_paused_until = ? WHERE id = ?`, store.PausedForever, id)
	check(t, verdictOf(page(h, base+"/health")), s(`class="verdict-body"`, "Checks are paused until you resume them; no notifications are sent."), s("Checks paused until you resume them"))
	lacks(t, page(h, base), `class="band pine"`)
}
func TestOperatorWithoutSettingsSeesNoSettingsLinks(t *testing.T) {
	h, _, base := provisioned(t)
	op := h.Join("op", access.PresetOperator.Grant(), "")
	for _, p := range s("/servers/ai", base+"/health") {
		has(t, page(h, p), "Enable them in Settings &gt; Servers.", `href="/settings/servers"`)
		check(t, op.MustGet(p), s("IP reputation checks are off."), s("Enable them in Settings", `href="/settings/servers"`))
	}
	setCfg(t, h.Site, "servers", "servers.hostname_pattern", "")
	check(t, op.MustGet("/"), s(`href="/servers?state=active"`), s(`href="/settings/servers"`, `href="/settings/integrations/cloudflare"`))
}
func TestDashboardHealthLinkExcludesRetiringServers(t *testing.T) {
	h, id1, _ := provisioned(t)
	setHealth(t, h, id1, "healthy", "", nil)
	id2 := h.AddServer("10.77.0.2")
	setHealth(t, h, id2, "healthy", "", nil)
	execDB(t, h.Site, `UPDATE servers_servers SET retire_job_id = 999 WHERE id = ?`, id2)
	hRun(h, G("/", `href="/servers?state=active&amp;health=healthy"`, `href="/servers?state=retiring"`), step{p: "/servers?state=active&health=healthy", has: s(h.Server(id1).Name), not: s(h.Server(id2).Name)})
}
func TestStatsTab(t *testing.T) {
	h, id, base := provisioned(t)
	has(t, page(h, base+"/stats"), "No samples yet")
	start, n := time.Now().UTC().Add(-3*time.Hour), 0
	for i := 0; i <= 30; i++ {
		if i > 10 && i < 17 {
			continue
		}
		storeStats(t, h, id, start.Add(time.Duration(i)*5*time.Minute), remote.StatsReading{Load1: 0.4, CPUBusy: uint64(1000 + 100*n), CPUTotal: uint64(10000 + 1000*n), MemUsed: 1 << 29, MemTotal: 2 << 30, DiskUsed: 5 << 30, DiskTotal: 20 << 30, Iface: "eth0", RXBytes: uint64(1e6 + 5e5*float64(n)), TXBytes: uint64(2e6 + 1e5*float64(n)), Uptime: float64(100000 + 300*n), Containers: []remote.Container{{Name: "stack-nginx-1", State: "running", Image: "nginx:stable-alpine"}, {Name: "stack-xray-1", State: "restarting", Restarts: 3, Image: "xray:latest"}}})
		n++
	}
	body := page(h, base+"/stats")
	check(t, body, s("CPU", "Load (1 min)", "Memory", "Disk", "Traffic", "Traffic today", "Traffic this month", "Uptime", "Containers", "stack-xray-1", "restarting", "xray:latest", "Breaks in a line are missing samples", `id="chart-cpu"`, `id="chart-traffic"`, `class="chart"`, "25 %"), s("style="))
	seg := sitetest.Between(body, `id="chart-cpu"`, "</section>")
	d := sitetest.Between(seg[strings.Index(seg, `class="chart-line`):], ` d="`, `"`)
	eq(t, strings.Count(d, "M") >= 2, "CPU line has %d subpaths; 30m gap should break it", strings.Count(d, "M"))
	hRun(h, G(base+"/stats?range=7d", "Containers", `id="chart-cpu"`), G(base+"/stats?range=30d", "Containers", `id="chart-cpu"`))
}
func TestServersDashboard(t *testing.T) {
	h, id, _ := provisioned(t)
	setHealth(t, h, id, "healthy", "", nil)
	hRun(h, step{p: "/", has: s("Servers", "Healthy"), not: s("Home is offline", ">Provisioning<", ">Failed<", ">Degraded<", ">Blocked<", ">Down<", ">Unknown<", ">Paused<")})
	setHealth(t, h, id, "blocked", "health.reason.blocked_unconfirmed", map[string]any{"failure": "stalled"})
	execDB(t, h.Site, `INSERT INTO servers_home (id, state, since) VALUES (1, 'offline', ?)`, db.At(time.Now().Add(-12*time.Minute)))
	has(t, page(h, "/"), "Home is offline", "Server verdicts are on hold", "nl-1", "Blocked", "the proxy fails from home", "since")
	execDB(t, h.Site, `UPDATE servers_home SET state = 'foreign-unreachable'`)
	has(t, page(h, "/"), "Foreign internet is unreachable from home")
	pubV2(h)
	storeStats(t, h, id, time.Now(), remote.StatsReading{Load1: 1, MemUsed: 1, MemTotal: 2, DiskUsed: 9, DiskTotal: 10, Uptime: 10, CPUTotal: 10, CPUBusy: 1})
	has(t, page(h, "/"), "Update available", "v2 is available", "Most disk used", "90 %")
}

// ---- lifecycle & settings ---------------------------------------------------

func TestChangeIPPages(t *testing.T) {
	h, id, base := provisioned(t)
	hRun(h, G(base, `href="`+base+`/ip"`), step{p: base + "/ip", has: s("Change the IP of nl-1", "Add the IP to the VPS at the hosting provider", "nl-1.hosts.proxier.test → 127.0.0.1", `name="keep" value="1" checked`), not: s("This template&#39;s files use the IP")}, P(base+"/ip", vals("ip", "127.0.0.1", "keep", "1"), 422, "nl-1 has this IP already."), RD(base+"/ip", vals("ip", "10.77.0.5", "keep", "1"), base+"?job=*"))
	prev, err := store.PreviousIPs(bg, h.App.DB.R, id)
	eq(t, h.Server(id).IP == "10.77.0.5" && err == nil && len(prev) == 1, "ip/prev: %s %+v %v", h.Server(id).IP, prev, err)
	forget := base + "/previous/" + sid(prev[0].ID) + "/forget"
	hRun(h, G(base, ">Previous IPs<", ">127.0.0.1<"), G(base+"/health", ">Previous IPs<", ">Switch back<", ">Forget<", `href="`+base+`/ip?ip=127.0.0.1"`), G(base+"/ip?ip=127.0.0.1", `value="127.0.0.1"`), R(forget, nil, ""), step{p: base + "/health", not: s(">Previous IPs<")}, P(forget, nil, 404))
}
func TestServerAddressesPageAddsAndRemoves(t *testing.T) {
	h, id, sbase := provisioned(t)
	base := sbase + "/addresses"
	hRun(h, G(base, "Additional addresses", "Proxier does not write"), R(base, vals("ip", "127.0.0.2", "hostname", "alt.example.org"), ""), P(base, vals("ip", "127.0.0.1", "hostname", "second.example.org"), 422, "Each additional address needs its own IP"), P(base, vals("ip", "127.0.0.3", "hostname", "alt.example.org"), 422, "needs its own hostname"), P(base, vals("ip", "127.0.0.4", "hostname", "not a host"), 422, "full DNS name"))
	addrs, err := store.ServerAddresses(bg, h.App.DB.R, id)
	eq(t, err == nil && len(addrs) == 1 && addrs[0].IP == "127.0.0.2" && addrs[0].Hostname == "alt.example.org", "addresses %+v %v", addrs, err)
	hRun(h, R(base+"/"+sid(addrs[0].ID)+"/delete", nil, ""))
	got, _ := store.ServerAddresses(bg, h.App.DB.R, id)
	eq(t, len(got) == 0 && len(h.Events("server.address_added")) == 1 && len(h.Events("server.address_removed")) == 1, "after remove: %+v", got)
}
func TestAddressPageNamesTheServerThatHoldsTheIP(t *testing.T) {
	h, _, base := provisioned(t)
	other := h.AddServer("10.77.0.2")
	hRun(h, step{m: "P", p: base + "/addresses", v: vals("ip", "10.77.0.2", "hostname", "x.example.org"), st: 422, has: s("This IP already belongs to " + h.Server(other).Name + "."), not: s("belongs to {")})
}
func TestAddressDeleteOfAnEarlierAddressIsRefused(t *testing.T) {
	h, id, base := provisioned(t)
	must(t, h.Mod.Deploy.AddAddress(bg, id, "127.0.0.2", "a.example.org", "admin"))
	must(t, h.Mod.Deploy.AddAddress(bg, id, "127.0.0.3", "b.example.org", "admin"))
	addrs, _ := store.ServerAddresses(bg, h.App.DB.R, id)
	hRun(h, P(base+"/addresses/"+sid(addrs[0].ID)+"/delete", nil, 409))
	got, _ := store.ServerAddresses(bg, h.App.DB.R, id)
	eq(t, len(got) == 2, "refused remove changed addresses")
}
func TestAddressSavedButRedeployFailed(t *testing.T) {
	h, id, sbase := provisioned(t)
	execDB(t, h.Site, `UPDATE servers_servers SET template_version = 99 WHERE id = ?`, id)
	base := sbase + "/addresses"
	hRun(h, P(base, vals("ip", "127.0.0.2", "hostname", "alt.example.org"), 200, "the redeploy did not start", "/redeploy"))
	addrs, err := store.ServerAddresses(bg, h.App.DB.R, id)
	eq(t, err == nil && len(addrs) == 1, "addresses %+v %v", addrs, err)
	hRun(h, P(base+"/"+sid(addrs[0].ID)+"/delete", nil, 200))
	got, _ := store.ServerAddresses(bg, h.App.DB.R, id)
	eq(t, len(got) == 0, "remove not kept")
}
func TestServersSettingsZoneWarning(t *testing.T) {
	st, l, _ := newSite(t)
	const w, unset = "is in no zone allowed for Cloudflare", "No hostname pattern yet, so no server can be built."
	check(t, l.MustGet("/settings/servers"), s(unset), s(w, `<a href="/settings/integrations/cloudflare">`))
	setCfg(t, st, "servers", "servers.hostname_pattern", "{country}-{number}.hosts.proxier.test")
	body := l.MustGet("/settings/servers")
	check(t, body, s("xx-1.hosts.proxier.test", w, `href="/settings/integrations/cloudflare"`, `href="/settings/servers"`), s(unset))
	eq(t, regexp.MustCompile(`<div class="alert gold" role="alert"><span>[^<]*`+w+`[^<]*<a href="/settings/integrations/cloudflare">`).MatchString(body), "warning and link aren't one span")
	for _, c := range []struct {
		sec, k, v string
		has, not  []string
	}{{"cloudflare", "cloudflare.zones", "proxier.test", nil, s(w)}, {"servers", "servers.hostname_pattern", "{country}-{number}.px.example.org", s("xx-1.px.example.org", w), nil}, {"cloudflare", "cloudflare.zones", "proxier.test,example.org", nil, s(w)}} {
		setCfg(t, st, c.sec, c.k, c.v)
		check(t, l.MustGet("/settings/servers"), c.has, c.not)
	}
}
func TestServersSettingsSave(t *testing.T) {
	st, l, _ := newSite(t)
	run(t, l, nil,
		G("/settings/servers", "https://ipinfo.io/{ip}/country", "https://speed.cloudflare.com/__down?bytes=262144", `value="15s"`, `value="5s"`),
		P("/settings/servers", vals("servers.hostname_pattern", "{country}-{number}.hosts.proxier.test", "servers.ip_country_url", "http://ipinfo.io/{ip}/country", "servers.proxy_test_url", "ftp://files.example.com/x", "servers.proxy_test_timeout", "1s", "servers.proxy_test_stall", "2m"), 422, "must be an https:// address", "must be an http:// or https:// address", "must be from 5s to 2m0s", "must be from 1s to 1m0s", `value="http://ipinfo.io/{ip}/country"`),
		P("/settings/servers", vals("servers.ip_country_url", "https://geo.example.com/country"), 422, "must contain {ip}"),
	)
	eq(t, getCfg(t, st, "servers.proxy_test_timeout") == "15s", "refused save changed value")
	run(t, l, nil, R("/settings/servers", vals("servers.ip_country_url", "", "servers.proxy_test_url", "https://files.example.com/100k.bin", "servers.proxy_test_timeout", "20s", "servers.proxy_test_stall", "3s"), "/settings/servers?saved=1", "Saved"))
	eq(t, getCfg(t, st, "servers.ip_country_url") == "" && getCfg(t, st, "servers.proxy_test_url") == "https://files.example.com/100k.bin" && getCfg(t, st, "servers.proxy_test_timeout") == "20s" && getCfg(t, st, "servers.proxy_test_stall") == "3s", "values not saved")
}
func TestDashboardFirstRun(t *testing.T) {
	st, l, _ := newSite(t)
	const cf, pat, first = "Connect Cloudflare", "Set the hostname pattern", "Add the first server"
	has(t, l.MustGet("/"), cf, pat, first, `href="/settings/servers"`)
	setCfg(t, st, "servers", "servers.hostname_pattern", "{country}-{number}.hosts.proxier.test")
	check(t, l.MustGet("/"), s(cf, first), s(pat))
}
func TestCloudflareSettingsPage(t *testing.T) {
	const cfToken, base = "cf-page-TOKEN-0123456789", "/settings/integrations/cloudflare"
	st, l, mod := newSite(t)
	f := cloudflaretest.New(t, cfToken, "proxier.test", "example.org")
	mod.CloudflareClient = f.ClientFor
	run(t, l, nil, G("/settings/integrations", "Cloudflare", "not configured"), step{p: base, has: s(`name="token"`), not: s(`name="zone"`)}, step{m: "P", p: base + "/token", v: vals("token", "cf-WRONG-token"), st: 422, has: s("Cloudflare refused this token."), not: s("WRONG-token")}, P(base+"/token", vals("token", " "), 422, "Paste an API token."))
	f2 := cloudflaretest.New(t, cfToken, "proxier.test")
	f2.Fail("GET /user/tokens/verify", 500, 500, 500, 500)
	mod.CloudflareClient = f2.ClientFor
	run(t, l, nil, P(base+"/token", vals("token", cfToken), 502, "Cloudflare could not be reached."))
	eq(t, getCfg(t, st, "cloudflare.api_token") == "", "refused/unreachable saved token")
	mod.CloudflareClient = f.ClientFor
	run(t, l, nil, step{m: "R", p: base + "/token", v: vals("token", cfToken), loc: base + "?saved=token", has: s("Token saved.", `value="proxier.test"`, `value="example.org"`), not: s("checked", cfToken)}, step{m: "R", p: base + "/zones", v: vals("zone", "proxier.test", "zone", "not-mine.net"), has: s(`value="proxier.test" checked`, "Zones saved."), not: s(`value="example.org" checked`)}, G("/settings/integrations", "Token saved · allowed zones: 1"), P(base+"/test", nil, 200, "The token works. Zones it sees: 2."))
	eq(t, getCfg(t, st, "cloudflare.api_token") == cfToken && getCfg(t, st, "cloudflare.zones") == "proxier.test", "saved settings mismatch")
	f.RejectToken()
	run(t, l, nil, G(base, "Cloudflare refused this token."), P(base+"/test", nil, 200, "Cloudflare refused this token."))
	z, ok, _ := mod.DNS.Covers(bg, "nl-1.hosts.proxier.test")
	eq(t, l.Post(base+"/zones", vals("zone", "example.org")).Code != 303 && getCfg(t, st, "cloudflare.zones") == "proxier.test" && st.Do(sitetest.Req{Path: base}).Code != 200 && ok && z == "proxier.test", "final cf checks failed")
}
