package pages_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/crypto/ssh"
)

const srBase = "[General]\ndns-server = system\n\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\nFINAL,DIRECT\n"

func mustUpload(t *testing.T, l *sitetest.Login, p string, fields url.Values, files map[string]sitetest.File, code int, wantLoc string) string {
	t.Helper()
	rec := l.PostMultipart(p, fields, files)
	sitetest.ExpectCode(t, rec, code)
	if wantLoc != "" && rec.Header().Get("Location") != wantLoc {
		t.Fatalf("POST %s Location = %q, want %q", p, rec.Header().Get("Location"), wantLoc)
	}
	return rec.Body.String()
}

func mustNoStore(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	sitetest.ExpectCode(t, rec, 200)
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	return rec.Body.String()
}

func srSetup(t *testing.T) (*routingtest.Harness, int64, string) {
	t.Helper()
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.List("Main", h.Upstream("anthropic"))
	id := mustID(t)(h.Mod.Shadowrocket.Create(bg(), routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: srBase}, "admin"))
	u, _ := h.Mod.Shadowrocket.URL(bg(), id, access.All)
	return h, id, strings.Split(u, "/")[4]
}

func TestShadowrocketPages(t *testing.T) {
	h, _, token := srSetup(t)
	h.Site.Do(sitetest.Req{Path: "/r/" + token + "/iphone.conf", Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {"Shadowrocket/2.2.62 CFNetwork/1568"}}})

	list := h.Login.MustGet("/routing/shadowrocket")
	sitetest.MustContain(t, list, "A hosted config per phone", `href="/routing/shadowrocket/new"`, `data-key="n"`, ">iphone<",
		"base v1 · 2 rules", ">Main<", ">PROXY<", "…/r/••••••/iphone.conf", "Shadowrocket/2.2.62 CFNetwork/1568")
	sitetest.MustNotContain(t, list, token)
	sitetest.AssertNoInline(t, "configs", list)

	const sr = "/routing/shadowrocket/1"
	page := h.Login.MustGet(sr)
	sitetest.MustContain(t, page, "<h1>iphone</h1>", "routing list Main · policy PROXY · base config v1 · fetched", `data-key="e"`,
		"http://<wbr>proxier.test/<wbr>r/<wbr>••••••••••••••••/<wbr>iphone.conf", `hx-get="`+sr+`/url"`, `hx-get="`+sr+`/qr"`,
		"In Shadowrocket: Config → + → paste the URL → Use config", `data-key="y"`, "What the phone gets", `class="sr-line sr-ours"`, `class="sr-line"`,
		"DOMAIN-SUFFIX,anthropic.com,PROXY", "RULE-SET,https://example.com/ads.list,REJECT", `href="`+sr+`/output"`, "Download iphone.conf",
		"Base config versions", `>v1 <span class="pine normal">· current</span>`, `href="`+sr+`/versions/1"`, "Fetches", "kept 90 days", "198.51.100.23",
		"Actions", "Change routing list or policy…", "Regenerate URL…", "The old URL stops working at once. Paste the new one into Shadowrocket.",
		"Disable…", "The URL answers 404 until you enable it; Shadowrocket keeps its last config.", "Delete…",
		"Delete iphone? Its URL answers 404; its versions and fetch log go too.", "Activity", "Created Shadowrocket config iphone")
	sitetest.AssertNoInline(t, "config page", page)

	sitetest.MustContain(t, mustNoStore(t, h.Login.Get(sr+"/url", sitetest.HX)), "http://proxier.test/r/"+token+"/iphone.conf")
	sitetest.MustContain(t, h.Login.MustGet(sr+"/url?hide=1"), "••••")
	sitetest.MustContain(t, mustNoStore(t, h.Login.Get(sr+"/qr")), "<svg")
	rec := h.Login.Get(sr + "/output")
	out, _ := h.Mod.Shadowrocket.Output(bg(), 1, access.All)
	if rec.Code != 200 || rec.Body.String() != string(out) || !strings.Contains(rec.Header().Get("Content-Disposition"), `filename="iphone.conf"`) {
		t.Errorf("download: %d %v", rec.Code, rec.Header())
	}

	h.Login.MustRedirect(sr+"/base", url.Values{"base": {srBase + "# two\n"}, "note": {"second"}}, sr+"?saved=2")
	sitetest.MustContain(t, h.Login.MustGet(sr+"?saved=2"), "Saved as base config v2.", `>v2 <span class="pine normal">· current</span>`, "second",
		`href="`+sr+`/versions/2/diff"`, `action="`+sr+`/versions/1/restore"`)
	sitetest.MustContain(t, h.Login.MustGet(sr+"/versions/1"), "iphone: base config v1", "dns-server")
	sitetest.MustContain(t, h.Login.MustGet(sr+"/versions/2/diff"), "iphone: v1 → v2", "# two")
	h.Login.MustRedirect(sr+"/versions/1/restore", nil, sr+"?saved=3")
	sitetest.ExpectCode(t, h.Login.Get(sr+"/versions/9"), 404)

	h.List("Parents")
	sitetest.MustContain(t, h.Login.MustGet(sr+"/edit"), "Routing list and policy of iphone", `name="policy"`, ">Parents<")
	sitetest.MustContain(t, h.Login.MustPost(sr+"/edit", url.Values{"list": {"2"}, "policy": {"A,B"}}, 422), "without commas")
	h.Login.MustRedirect(sr+"/edit", url.Values{"list": {"2"}, "policy": {"Proxy-Group-A"}}, "")
	sitetest.MustContain(t, h.Login.MustGet(sr), "routing list Parents · policy Proxy-Group-A · base config v3", "Now follows Parents (was Main)")
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/2"), "Targets · 1", `href="`+sr+`"`, "Shadowrocket · fetched", "gets the change on its next fetch")

	h.Login.MustRedirect(sr+"/token", nil, sr+"?regenerated=1")
	h.Login.MustRedirect(sr+"/disable", nil, "")
	sitetest.MustContain(t, h.Login.MustGet(sr), "Disabled: the URL answers 404", `action="`+sr+`/enable"`)
	sitetest.MustContain(t, h.Login.MustGet("/routing/shadowrocket"), "disabled")
	h.Login.MustRedirect(sr+"/enable", nil, "")
	sitetest.MustContain(t, h.Login.MustGet(sr+"/delete"), "Delete iphone?")
	h.Login.MustRedirect(sr+"/delete", nil, "/routing/shadowrocket")
	sitetest.MustContain(t, h.Login.MustGet("/routing/shadowrocket"), "No Shadowrocket configs yet.")
	sitetest.ExpectCode(t, h.Login.Get(sr), 404)
}

func TestNewConfigPage(t *testing.T) {
	h := routingtest.New(t)
	body := h.Login.MustGet("/routing/shadowrocket/new")
	sitetest.MustContain(t, body, "New Shadowrocket config", `name="name"`,
		`File name: <span class="text" data-slug-of="sr-name" data-slug-keep="^[a-z0-9][a-z0-9._-]{0,62}$" data-slug-empty="iphone">iphone</span>.conf`,
		`name="list"`, `value="PROXY"`, `data-code="shadowrocket"`, `name="base_file"`, `name="import_url"`, `formaction="/routing/shadowrocket/import-base"`,
		"js/editor.bundle.js", `enctype="multipart/form-data"`, `form="sr-form" class="pc-btn pc-pri" data-action="shadowrocket.create" data-code-save`,
		`class="sr-form code-fill"`, `<div class="sr-strip top">`, `<section class="code-frame"`, `data-code-full`)
	sitetest.AssertNoInline(t, "new", body)

	mustUpload(t, h.Login, "/routing/shadowrocket", url.Values{"name": {"iphone"}, "list": {"1"}, "policy": {"PROXY"}, "base": {srBase}}, nil, 303, "/routing/shadowrocket/1?created=1")
	if v, _ := h.Mod.Shadowrocket.Version(bg(), 1, 0); v.Content != srBase {
		t.Errorf("saved %q", v.Content)
	}
	sitetest.MustContain(t, h.Login.MustGet("/routing/shadowrocket/1?created=1"), "Created. Paste the URL into Shadowrocket.")

	mustUpload(t, h.Login, "/routing/shadowrocket", url.Values{"name": {"ipad"}, "list": {"1"}, "policy": {"PROXY"}, "base": {"ignored"}},
		map[string]sitetest.File{"base_file": {Name: "base.conf", Data: []byte(srBase + "# uploaded\n")}}, 303, "")
	if v, _ := h.Mod.Shadowrocket.Version(bg(), 2, 0); v.Content != srBase+"# uploaded\n" {
		t.Errorf("uploaded %q", v.Content)
	}
	sitetest.MustContain(t, mustUpload(t, h.Login, "/routing/shadowrocket", url.Values{"name": {"x"}, "list": {"1"}, "policy": {"PROXY"}, "base": {"[General]\nkeep-me = 1\n"}}, nil, 422, ""),
		"No [Rule] section to add the services to.", "keep-me = 1", `value="x"`)

	u := h.Up.File("base.conf", srBase+"# from the URL\n")
	sitetest.MustContain(t, h.Login.MustPost("/routing/shadowrocket/import-base", url.Values{"config": {"0"}, "name": {"phone"}, "list": {"1"}, "policy": {"PROXY"}, "import_url": {u}}, 200),
		"# from the URL", `value="phone"`, `data-code="shadowrocket"`)
	if cs, _ := h.Mod.Shadowrocket.List(bg(), access.All); len(cs) != 2 {
		t.Errorf("import saved something: %d configs", len(cs))
	}
	h.Up.Fail("/files/base.conf", 404)
	sitetest.MustContain(t, h.Login.MustPost("/routing/shadowrocket/import-base", url.Values{"config": {"0"}, "import_url": {u}}, 422), "Couldn&#39;t read it: HTTP 404")
	sitetest.ExpectCode(t, h.Login.Post("/routing/shadowrocket/import-base", url.Values{"config": {"0"}, "import_url": {"file:///etc/passwd"}}), 422)

	body = h.Login.MustGet("/routing/shadowrocket/1/base")
	sitetest.MustContain(t, body, "Edit base config of iphone", `data-code="shadowrocket"`, "js/editor.bundle.js", "RULE-SET,https://example.com/ads.list",
		`id="sr-form"`, `class="sr-form code-fill"`, `<section class="code-frame"`, `data-code-wrap`, `data-code-full`,
		`data-action="code.full"`, ">Wrap lines<", ">Full screen<", "In a code editor", "Leave the code, then full screen")
	if !regexp.MustCompile(`(?s)<div class="actions"><button type="submit" form="sr-form" class="pc-btn pc-pri" data-action="shadowrocket.save" data-code-save>Save</button>`).MatchString(body) {
		t.Error("Save is not in the title block")
	}
	sitetest.MustNotContain(t, body, `class="form sr-form`)
	sitetest.AssertNoInline(t, "edit base", body)

	sitetest.MustContain(t, mustUpload(t, h.Login, "/routing/shadowrocket/1/base", url.Values{"base": {"[General]\n"}}, nil, 422, ""), `<p class="code-err" role="alert">No [Rule] section`)
	mustUpload(t, h.Login, "/routing/shadowrocket/1/base", url.Values{"base": {srBase + "# edited\r\n"}}, nil, 303, "")
	if v, _ := h.Mod.Shadowrocket.Version(bg(), 1, 0); v.Number != 2 || v.Content != srBase+"# edited\r\n" {
		t.Errorf("edited: %+v", v)
	}
	mustUpload(t, h.Login, "/routing/shadowrocket/1/base", url.Values{"base": {srBase + "# edited\r\n"}}, nil, 303, "/routing/shadowrocket/1?unchanged=1")
}

func TestAreaPartsAreSpaced(t *testing.T) {
	h, _, _ := srSetup(t)
	check := func(what, body, pat string) {
		t.Helper()
		if !regexp.MustCompile(pat).MatchString(sitetest.TightHTML(body)) {
			t.Errorf("%s mismatch", what)
		}
	}
	check("url area", h.Login.MustGet("/routing/shadowrocket/1"), `<section class="area" aria-label="URL">.*?<div class="area-body stacked"><div id="sr-url" class="urlfield"><code>(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Reveal</button><button [^>]*>Copy</button></div></div><div id="sr-qr" class="qrslot"><button [^>]*>Show QR</button></div><p class="sm subtle">In Shadowrocket:`)
	check("qr", h.Login.MustGet("/routing/shadowrocket/1/qr"), `^<div id="sr-qr" class="qrslot"><button [^>]*>Hide QR</button><svg class="qr"`)
	check("revealed", h.Login.MustGet("/routing/shadowrocket/1/url"), `^<div id="sr-url" class="urlfield"><code>(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Hide</button><button [^>]*>Copy</button></div></div>$`)

	key, _, _ := h.App.SSH.PublicKey(bg())
	k, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(key)))
	loc := h.Login.MustRedirect("/routing/routers/test", connForm(routingtest.Conn(routerostest.New(t, k), routerostest.Jump(t, k)), "Parents", 1), "")
	h.StartJobs()
	h.Settle()
	check("test area", h.Login.MustGet(loc), `id="test-area".*?<div class="area-body stacked"><p>First contact with the jump host .*?</p><p><code class="fp">.*?<button [^>]*>It matches, continue</button>`)

	h.Up.Site("main", "ai", "anthropic", "anthropic.com")
	check("taken area", h.Login.MustPost("/routing/services", url.Values{"selector": {"iplist:anthropic"}}, 200), `<section class="area" aria-label="anthropic already exists">.*?<div class="area-body stacked"><dl class="kv">.*?</dl><p>.*?</p><form [^>]*class="form-actions">`)
}

func TestConfigPageHoldsTogether(t *testing.T) {
	h, _, token := srSetup(t)
	ua := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/27.0.1 Safari/605.1.15"
	h.Site.Do(sitetest.Req{Path: "/r/" + token + "/iphone.conf", Addr: "[2001:db8:85a3::8a2e:370:7334]:5000", Header: http.Header{"User-Agent": {ua}}})
	h.Site.Do(sitetest.Req{Path: "/r/" + token + "/iphone.conf", Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {""}}})
	_, _, err := h.Mod.Shadowrocket.SaveBase(bg(), 1, access.All, 0, srBase+"\n", "imported from mtvpn", "admin")
	sitetest.Must(t, err)
	page := sitetest.TightHTML(h.Login.MustGet("/routing/shadowrocket/1"))

	for _, pat := range []string{
		`</div></div><section class="area" aria-label="URL"><div class="pc-title">.*?</section><div class="subcols sr-cols"><div class="col-l"><section class="area" aria-label="What the phone gets">`,
		`<section class="area" aria-label="What the phone gets"><div class="pc-title"><h2>What the phone gets</h2><span class="note">[^<]*</span><span class="flex1"></span><a class="pc-btn pc-sm" href="/routing/shadowrocket/1/output" download data-action="shadowrocket.download">Download iphone.conf</a></div><div class="sr-preview">(<div class="sr-line[^"]*"><span class="ln">\d+</span><span class="tx">[^<]*</span></div>)+</div></section></div>`,
		`<div class="row srver"><span class="bold">v2 <span class="pine normal">· current</span></span><span class="col"><span class="sm subtle">[^<]+</span><span class="sm cut" title="imported from mtvpn">imported from mtvpn</span></span><span class="sr-acts"><a class="pc-btn pc-sm" [^>]*>View</a>`,
		`<div class="row srfetch"><span class="subtle cut">[^<]+</span><span class="cut" title="2001:db8:85a3::8a2e:370:7334">2001:db8:85a3::8a2e:370:7334</span><span class="ua subtle cut" title="` + regexp.QuoteMeta(ua) + `">`,
		`<div class="row srfetch"><span class="subtle cut">[^<]+</span><span class="cut" title="198\.51\.100\.23">198\.51\.100\.23</span></div>`,
		`<section class="area" aria-label="Actions"><div class="pc-title">.*?</div><div class="act-rows">(<div class="row act">.*?</div>){4}</div></section>`,
	} {
		if !regexp.MustCompile(pat).MatchString(page) {
			t.Errorf("config page layout mismatch: %s", pat)
		}
	}
	if regexp.MustCompile(`<span class="sr-acts">[^/]*current`).MatchString(page) {
		t.Error("current sits against the version's buttons")
	}
	sitetest.MustContain(t, page, `<code>http://<wbr>proxier.test/<wbr>r/<wbr>••••••••••••••••/<wbr>iphone.conf</code>`)
	sitetest.MustContain(t, h.Login.MustGet("/routing/shadowrocket/1/url"),
		"<code>http://<wbr>proxier.test/<wbr>r/<wbr>"+token+"/<wbr>iphone.conf</code>", `data-copy="http://proxier.test/r/`+token+`/iphone.conf"`)
}
