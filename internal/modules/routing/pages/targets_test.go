package pages_test

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	sragent "github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/crypto/ssh"
)

var formIDR = regexp.MustCompile(`name="form_id" value="([0-9a-f]+)"`)

func connForm(c routers.Connection, name string, list int64) url.Values {
	return vals("name", name, "list", i64s(list), "host", c.Host, "port", strconv.Itoa(c.Port), "user", c.User, "jump_host", c.JumpHost, "jump_port", strconv.Itoa(c.JumpPort), "jump_user", c.JumpUser, "first_hop", "direct", "list_name", c.Names.List, "forwarder", c.Names.Forwarder)
}
func testIDOf(t *testing.T, loc string) int64 {
	t.Helper()
	u, _ := url.Parse(loc)
	return mustID(t)(strconv.ParseInt(u.Query().Get("test"), 10, 64))
}
func entries(names ...string) []routeros.Entry {
	out := make([]routeros.Entry, len(names))
	for i, n := range names {
		out[i] = routeros.Entry{Name: n}
	}
	return out
}
func customDomains(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = prefix + "-" + strconv.Itoa(i) + ".com"
	}
	return out
}

func TestAddRouterPage(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("openai", "openai.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	key, _, _ := h.App.SSH.PublicKey(bg())
	key = strings.TrimSpace(key)
	sitetest.AssertNoInline(t, "add page", p.get("/routing/routers/new", "<h1>Add router</h1>", html.EscapeString(key), html.EscapeString("echo '"+key+"' >> ~/.ssh/authorized_keys"), html.EscapeString(routers.JumpUserCommands("proxier", key)), `data-copy-from="#key-jump-user"`, "/user group add name=proxier policy=read,write,ftp,ssh", html.EscapeString("/user add name=proxier group=proxier password="+routeros.RandomPassword), html.EscapeString(`/user ssh-keys add user=proxier key="`+key+`"`), `data-copy-from="#key-router"`, `formaction="/routing/routers/test"`, "Test connection", "Save and sync", `value="to_vpn_list"`, `value="vpn-doh"`, `value="proxier"`, "to verify on the first real router"))
	k, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(key))
	r, jump := routerostest.New(t, k), routerostest.Jump(t, k)
	c := routingtest.Conn(r, jump)
	loc := p.go_("/routing/routers/test", connForm(c, "Parents", 1), "/routing/routers/new?test=*")
	has(t, loc, "name=Parents")
	id := testIDOf(t, loc)
	p.hx("/routing/routers/tests/"+i64s(id)+"?name=Parents&list=1", `hx-trigger="every 1s"`, "Connecting…")
	h.StartJobs()
	h.Settle()
	lacks(t, p.get(loc, "First contact with the jump host "+c.JumpAddress(), ssh.FingerprintSHA256(jump.HostKey()), "It matches, continue", "Stop", `value="Parents"`, `name="test" value="`+i64s(id)+`"`), `hx-trigger="every 1s"`)
	confirm := func(id int64) int64 {
		return testIDOf(t, p.goS(h, "/routing/routers/tests/"+i64s(id)+"/confirm", vals("decision", "trust", "name", "Parents", "list", "1"), ""))
	}
	id = confirm(id)
	p.get("/routing/routers/new?test="+i64s(id), "First contact with the router "+c.Address(), ssh.FingerprintSHA256(r.Server.HostKey()))
	id = confirm(id)
	p.get("/routing/routers/new?test="+i64s(id)+"&name=Parents&list=1", "passed", "RouterOS version and board", "7.24.5 (stable) · RB5009UG+S+", "DoH forwarder vpn-doh and mtvpn:doh pin", "Entries in to_vpn_list", "File upload (SFTP)", `value="`+c.Host+`"`)
	f := connForm(c, "Parents", 1)
	f.Set("test", i64s(id))
	loc = p.goS(h, "/routing/routers", f, "/routing/routers/*")
	has(t, loc, "?added=1")
	p.get(loc, "<h1>Parents</h1>", "Router added: its initial sync runs now.", "synced")
	assert(t, r.Holds("openai.com"), "initial sync ran")
	loc = p.go_("/routing/routers", connForm(routingtest.Conn(routerostest.New(t, k), nil), "Untested", 1), "/routing/routers/*")
	p.get(loc, "Not connected yet: Test connection to confirm the host keys; the initial sync runs after it passes.", "not connected yet")
	bad := connForm(c, "", 1)
	bad.Set("host", "http://x")
	p.post("/routing/routers", bad, 422, "Enter a name of 1 to 60 characters.", "Enter a hostname or an IP address, without a scheme or a port.")
}

func TestRouterPage(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	r, id := h.Router("Home", 0, routingtest.ViaJump())
	r.Seed("netflix", entries("netflix.com")...)
	h.StartJobs()
	rp := path("/routing/routers", id)
	p.goS(h, rp+"/preview", vals(), rp+"#preview")
	page := p.get(rp, "<h1>Home</h1>", "never synced", "active · follows Main (1 service, 2 domains) · RouterOS 7.24.5 · RB5009UG+S+", `data-key="s"`, "Sync now", "Preview sync", "Sync preview", "read from the router at", "nothing applied", "1 update · 0 unchanged · 1 unmanaged, left alone", "order: tags that gain names, other updates, then removals", ">openai<", "v2fly:openai", "new", ">netflix<", "unmanaged", "Proxier never installed it", "# proxier sync · router Home · preview · file 1/1: update openai (+2)", `data-copy-from="#preview-script"`, "/script.rsc", "Run this sync", "Connection", "proxier@"+r.Addr, "pi@", `<span class="sm subtle fp">SHA256:`, "direct", "to_vpn_list", "vpn-doh", "Edit connection…", "Sync history", "preview", "Actions", "Routing list…", "Activity")
	sitetest.AssertNoInline(t, "router page", page)
	mustOrder(t, page, `aria-label="Sync preview"`, `aria-label="Tags"`, `aria-label="Connection"`, `aria-label="Sync history"`, `aria-label="Actions"`, `aria-label="Activity"`)
	script := h.Login.Get(rp + "/syncs/1/script.rsc")
	code(t, script, 200)
	has(t, script.Body.String(), "/ip dns static add name=openai.com")
	has(t, script.Header().Get("Content-Disposition"), "attachment")
	p.goS(h, rp+"/sync", vals(), rp+"?synced=1")
	p.get(rp, "synced", "1 tag installed", "Sync now", "the last plan · sync", `href="/jobs/`, `href="`+rp+`/syncs/2"`, "Synced router Home")
	p.get(rp+"/syncs/2", "sync #2", ">openai<", "update", "1 tag installed")
	r.Offline(true)
	p.goS(h, rp+"/sync", vals(), "")
	page = p.get(rp, "Sync failed · 1 in a row", "Proxier can&#39;t reach the router", "Nothing was changed on the router.", "next retry at", `name="router" value="`+i64s(id)+`"`)
	mustOrder(t, page, `data-action="routers.sync_now"`, "Sync failed · 1 in a row", `class="subcols"`, ">Tags<")
	p.get(rp+"/edit", "Edit Home", `value="Home"`, "leaves the entries under the old names on the router")
	parents := h.List("Parents")
	p.go_(rp+"/list", vals("list", i64s(parents)), rp+"?saved=1")
	p.get(rp, "follows Parents", "Home follows Parents instead of Main")
	p.go_(rp+"/edit", vals("name", "Home 2", "host", "10.20.1.1", "port", "22", "user", "proxier", "first_hop", "direct", "list_name", "to_vpn_list", "forwarder", "vpn-doh"), rp+"?saved=1")
	p.get(rp, "<h1>Home 2</h1>", "Renamed router Home to Home 2")
}

func TestRoutersListAndTargets(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("openai", "openai.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	_, home := h.Router("Home", 0)
	h.Router("Parents", 0, routingtest.ViaJump())
	h.StartJobs()
	mustID(t)(h.Mod.Routers.SyncNow(bg(), home, access.All, "admin"))
	h.Settle()
	sitetest.AssertNoInline(t, "routers", p.get("/routing/routers", "<h1>Routers</h1>", `href="/routing/routers/new"`, `data-key="n"`, "Add router", "Router", "State", "List", "Last sync", ">Home<", ">Parents<", "RB5009UG+S+ · 7.24.5", "via jump host 127.0.0.1", "active", ">Main<", "synced", "1 tag installed", "never synced", `action="/routing/routers/`+i64s(home)+`/sync"`, `data-row-only`))
	h.Up.V2fly("anthropic", "anthropic.com\n")
	h.List("Main", h.Upstream("v2fly:anthropic"))
	p.get("/routing/lists/1", `href="/routing/routers/`+i64s(home)+`"`, "router · waits 5 s", ">Parents<")
	p.get("/routing/lists", ">Home<", `<span class="subtle"> router · waits 5 s</span>`)
	mine := h.Custom("mine", "mine.org")
	h.List("Main", mine)
	p.get(path("/routing/services", mine)+"/edit", "Saving re-syncs Home and Parents, the routers of Main.")
}

func TestRouterLifecyclePages(t *testing.T) {
	h, p := newEnv(t)
	h.List("Main", h.Custom("youtube", customDomains("yt", 30)...))
	sitetest.Must(t, h.App.Settings.Set(bg(), "admin", "routing", map[string]string{"routing.drift_repair": "false"}))
	failing, home := h.Router("Home", 0)
	drifty, drift := h.Router("Drifty", 0)
	unm, unmID := h.Router("Unm", 0)
	_, paused := h.Router("Quiet", 0)
	_, _, awaiting := h.Registered("Waiting")
	unm.Seed("old-work", entries("work.example", "old.example")...)
	unm.SeedUntagged("hand.example", false)
	h.StartJobs()
	for _, id := range []int64{home, drift, unmID, paused} {
		mustID(t)(h.Mod.Routers.SyncNow(bg(), id, access.All, "admin"))
	}
	h.Settle()
	drifty.DeleteEntries("youtube", 10)
	h.RunSchedule(routers.JobDriftRound)
	h.Settle()
	failing.Offline(true)
	p.goS(h, path("/routing/routers", home)+"/sync", vals(), "")
	p.go_(path("/routing/routers", paused)+"/pause", vals(), path("/routing/routers", paused))
	list := p.get("/routing/routers", "Watch", "▲ drift: youtube", "▲ 1 unmanaged tag: old-work", ">none<", "paused", "never connected · trying every 10 min until")
	mustOrder(t, list, ">Home<", ">Drifty<", ">Unm<", ">Quiet<", ">Waiting<")
	sitetest.AssertNoInline(t, "routers", list)
	dp, up, pp := path("/routing/routers", drift), path("/routing/routers", unmID), path("/routing/routers", paused)
	p.get(dp, "Drift found at", "youtube has 10 entries fewer than Proxier installed", `action="`+dp+`/repair"`, "Drift check", "auto-repair off", "Pause syncs", `href="`+dp+`/remove"`)
	p.goS(h, dp+"/repair", vals(), dp+"?repairing=1")
	lacks(t, p.get(dp), "Drift found at")
	p.get(up, "Not Proxier&#39;s", "found on the router · never deleted on its own", ">old-work<", "2 entries · seen since", "Adopt…", `href="`+up+`/unmanaged/old-work/adopt"`, "Ignore", "Remove from router…", "Remove old-work (2 entries) from Unm?", "entries without a comment", "commented mtvpn: belong to the router script. Never touched.")
	p.go_(up+"/unmanaged/old-work/ignore", vals(), "")
	p.get(up, "Ignored · 1", "Stop ignoring")
	lacks(t, p.get("/routing/routers"), "unmanaged tag: old-work")
	homePage := p.get(path("/routing/routers", home), "Per hop", "router 127.0.0.1", "offline")
	mustOrder(t, homePage, `data-action="routers.sync_now"`, `data-action="routers.pause"`, "Per hop", `data-action="routers.test_saved"`, `class="subcols"`)
	key, _, _ := h.App.SSH.PublicKey(bg())
	lacks(t, p.get(path("/routing/routers", awaiting), "Awaiting setup: Proxier tries to connect every 10 minutes until", html.EscapeString(strings.TrimSpace(key)), `data-action="routers.test_saved"`), `data-action="routers.sync_now"`)
	p.get(pp, "Paused: changes wait until you resume.", `action="`+pp+`/resume"`, "Resume")
	p.goS(h, pp+"/resume", vals(), pp+"?synced=1")
}

func TestAdoptAndRemovePages(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("netflix", strings.Join(customDomains("nf", 26), "\n")+"\n")
	h.StartJobs()
	mustID(t)(h.Mod.Catalog.RefreshNow(bg(), "admin"))
	h.Drain()
	h.List("Main", h.Custom("mine", "example.org"))
	r, id := h.Router("Home", 0)
	r.Seed("netflix", entries(customDomains("nf", 26)...)...)
	r.Seed("my stuff", entries("stuff.example")...)
	mustID(t)(h.Mod.Routers.SyncNow(bg(), id, access.All, "admin"))
	h.Settle()
	rp := path("/routing/routers", id)
	sitetest.AssertNoInline(t, "adopt", p.get(rp+"/unmanaged/netflix/adopt", "<h1>Adopt netflix</h1>", "netflix has 26 entries on Home that Proxier never installed", "Adopt as v2fly:netflix", `value="v2fly"`, "Make a custom service from the router&#39;s 26 entries", `value="custom"`, "Remove from router…", "Ignore"))
	lacks(t, p.get(rp+"/unmanaged/my%20stuff/adopt", "can&#39;t be a service&#39;s tag", "Remove from router…", "Ignore"), `name="how"`)
	p.postCode(rp+"/unmanaged/my%20stuff/adopt", vals("how", "custom"), 409)
	p.getCode(rp+"/unmanaged/nothing/adopt", 404)
	p.goS(h, rp+"/unmanaged/netflix/adopt", vals("how", "v2fly"), rp+"?adopted=netflix")
	p.get(rp+"?adopted=netflix", "Adopted netflix: a sync runs now and records it.")
	sitetest.AssertNoInline(t, "remove", p.get(rp+"/remove", "<h1>Remove Home</h1>", "Keep everything on the router", `name="clean" value="0" checked`, "Remove every tag Proxier installed", "deletes the 2 tags Proxier installed"))
	_, _, awaiting := h.Registered("Waiting")
	p.get(path("/routing/routers", awaiting)+"/remove", `name="clean" value="1" disabled`)
	p.go_(rp+"/remove", vals("clean", "0"), "/routing/routers?removed=Home")
	p.get("/routing/routers?removed=Home", "Removed Home.")
	p.getCode(rp, 404)
}

func TestPreviewWaitingBehindASyncSaysSo(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	r, id := h.Router("Telepat", 0)
	release := r.Hold(1)
	h.StartJobs()
	rp := path("/routing/routers", id)
	job := mustID(t)(h.Mod.Routers.SyncNow(bg(), id, access.All, "admin"))
	h.WaitFor("the import", func() bool { return len(r.Imports()) == 1 })
	p.go_(rp+"/preview", vals(), "")
	lacks(t, p.hx(rp+"/preview", "Waiting for the router&#39;s running job to finish", `href="/jobs/`+i64s(job)+`"`, "Job #"+i64s(job), `hx-trigger="every 5s"`), "Reading the router", "every 1s")
	p.get(rp, "Waiting for the router&#39;s running job to finish")
	release()
	h.Settle()
	p.hx(rp+"/preview", "read from the router at", "nothing applied")
}

func TestShadowrocketPages(t *testing.T) {
	h, p, _, token := srSetup(t)
	h.Do(sitetest.Req{Path: "/r/" + token + "/iphone.conf", Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {"Shadowrocket/2.2.62 CFNetwork/1568"}}})
	list := p.get("/routing/shadowrocket", "A hosted config per phone", `href="/routing/shadowrocket/new"`, `data-key="n"`, ">iphone<", "base v1 · 2 rules", ">Main<", ">PROXY<", "…/r/••••••/iphone.conf", "Shadowrocket/2.2.62 CFNetwork/1568")
	lacks(t, list, token)
	sitetest.AssertNoInline(t, "configs", list)
	const sr = "/routing/shadowrocket/1"
	sitetest.AssertNoInline(t, "config page", p.get(sr, "<h1>iphone</h1>", "routing list Main · policy PROXY · base config v1 · fetched", `data-key="e"`, "http://<wbr>proxier.test/<wbr>r/<wbr>••••••••••••••••/<wbr>iphone.conf", `hx-get="`+sr+`/url"`, `hx-get="`+sr+`/qr"`, "In Shadowrocket: Config → + → paste the URL → Use config", `data-key="y"`, "What the phone gets", `class="sr-line sr-ours"`, `class="sr-line"`, "DOMAIN-SUFFIX,anthropic.com,PROXY", "RULE-SET,https://example.com/ads.list,REJECT", `href="`+sr+`/output"`, "Download iphone.conf", "Base config versions", `>v1 <span class="pine normal">· current</span>`, `href="`+sr+`/versions/1"`, "Fetches", "kept 90 days", "198.51.100.23", "Actions", "Change routing list or policy…", "Regenerate URL…", "The old URL stops working at once. Paste the new one into Shadowrocket.", "Disable…", "The URL answers 404 until you enable it; Shadowrocket keeps its last config.", "Delete…", "Delete iphone? Its URL answers 404; its versions and fetch log go too.", "Activity", "Created Shadowrocket config iphone"))
	has(t, mustNoStore(t, h.Login.Get(sr+"/url", sitetest.HX)), "http://proxier.test/r/"+token+"/iphone.conf")
	p.get(sr+"/url?hide=1", "••••")
	has(t, mustNoStore(t, h.Login.Get(sr+"/qr")), "<svg")
	rec := h.Login.Get(sr + "/output")
	out, _ := h.Mod.Shadowrocket.Output(bg(), 1, access.All)
	assert(t, rec.Code == 200 && rec.Body.String() == string(out) && strings.Contains(rec.Header().Get("Content-Disposition"), `filename="iphone.conf"`), "download: %d %v", rec.Code, rec.Header())
	p.go_(sr+"/base", vals("base", srBase+"# two\n", "note", "second"), sr+"?saved=2")
	p.get(sr+"?saved=2", "Saved as base config v2.", `>v2 <span class="pine normal">· current</span>`, "second", `href="`+sr+`/versions/2/diff"`, `action="`+sr+`/versions/1/restore"`)
	p.get(sr+"/versions/1", "iphone: base config v1", "dns-server")
	p.get(sr+"/versions/2/diff", "iphone: v1 → v2", "# two")
	p.go_(sr+"/versions/1/restore", nil, sr+"?saved=3")
	p.getCode(sr+"/versions/9", 404)
	h.List("Parents")
	p.get(sr+"/edit", "Routing list and policy of iphone", `name="policy"`, ">Parents<")
	p.post(sr+"/edit", vals("list", "2", "policy", "A,B"), 422, "without commas")
	p.go_(sr+"/edit", vals("list", "2", "policy", "Proxy-Group-A"), "")
	p.get(sr, "routing list Parents · policy Proxy-Group-A · base config v3", "Now follows Parents (was Main)")
	p.get("/routing/lists/2", "Targets · 1", `href="`+sr+`"`, "Shadowrocket · fetched", "gets the change on its next fetch")
	p.go_(sr+"/token", nil, sr+"?regenerated=1")
	p.go_(sr+"/disable", nil, "")
	p.get(sr, "Disabled: the URL answers 404", `action="`+sr+`/enable"`)
	p.get("/routing/shadowrocket", "disabled")
	p.go_(sr+"/enable", nil, "")
	p.get(sr+"/delete", "Delete iphone?")
	p.go_(sr+"/delete", nil, "/routing/shadowrocket")
	p.get("/routing/shadowrocket", "No Shadowrocket configs yet.")
	p.getCode(sr, 404)
}

func TestNewConfigPage(t *testing.T) {
	h, p := newEnv(t)
	sitetest.AssertNoInline(t, "new", p.get("/routing/shadowrocket/new", "New Shadowrocket config", `name="name"`, `File name: <span class="text" data-slug-of="sr-name" data-slug-keep="^[a-z0-9][a-z0-9._-]{0,62}$" data-slug-empty="iphone">iphone</span>.conf`, `name="list"`, `value="PROXY"`, `data-code="shadowrocket"`, `name="base_file"`, `name="import_url"`, `formaction="/routing/shadowrocket/import-base"`, "js/editor.bundle.js", `enctype="multipart/form-data"`, `form="sr-form" class="pc-btn pc-pri" data-action="shadowrocket.create" data-code-save`, `class="sr-form code-fill"`, `<div class="sr-strip top">`, `<section class="code-frame"`, `data-code-full`))
	mustUpload(t, h.Login, "/routing/shadowrocket", vals("name", "iphone", "list", "1", "policy", "PROXY", "base", srBase), nil, 303, "/routing/shadowrocket/1?created=1")
	v, _ := h.Mod.Shadowrocket.Version(bg(), 1, 0)
	assert(t, v.Content == srBase, "saved %q", v.Content)
	p.get("/routing/shadowrocket/1?created=1", "Created. Paste the URL into Shadowrocket.")
	mustUpload(t, h.Login, "/routing/shadowrocket", vals("name", "ipad", "list", "1", "policy", "PROXY", "base", "ignored"), map[string]sitetest.File{"base_file": {Name: "base.conf", Data: []byte(srBase + "# uploaded\n")}}, 303, "")
	v, _ = h.Mod.Shadowrocket.Version(bg(), 2, 0)
	assert(t, v.Content == srBase+"# uploaded\n", "uploaded %q", v.Content)
	has(t, mustUpload(t, h.Login, "/routing/shadowrocket", vals("name", "x", "list", "1", "policy", "PROXY", "base", "[General]\nkeep-me = 1\n"), nil, 422, ""), "No [Rule] section to add the services to.", "keep-me = 1", `value="x"`)
	u := h.Up.File("base.conf", srBase+"# from the URL\n")
	p.post("/routing/shadowrocket/import-base", vals("config", "0", "name", "phone", "list", "1", "policy", "PROXY", "import_url", u), 200, "# from the URL", `value="phone"`, `data-code="shadowrocket"`)
	cs, _ := h.Mod.Shadowrocket.List(bg(), access.All)
	assert(t, len(cs) == 2, "import saved: %d", len(cs))
	h.Up.Fail("/files/base.conf", 404)
	p.post("/routing/shadowrocket/import-base", vals("config", "0", "base", "# keep-draft\n", "import_url", u), 422, "Couldn&#39;t read it: HTTP 404", "# keep-draft")
	p.postCode("/routing/shadowrocket/import-base", vals("config", "0", "import_url", "file:///etc/passwd"), 422)
	body := p.get("/routing/shadowrocket/1/base", "Edit base config of iphone", `data-code="shadowrocket"`, "js/editor.bundle.js", "RULE-SET,https://example.com/ads.list", `id="sr-form"`, `class="sr-form code-fill"`, `<section class="code-frame"`, `data-code-wrap`, `data-code-full`, `data-action="code.full"`, ">Wrap lines<", ">Full screen<", "In a code editor", "Leave the code, then full screen")
	assert(t, regexp.MustCompile(`(?s)<div class="actions"><button type="submit" form="sr-form" class="pc-btn pc-pri" data-action="shadowrocket.save" data-code-save>Save</button>`).MatchString(body), "Save not in title block")
	lacks(t, body, `class="form sr-form`)
	sitetest.AssertNoInline(t, "edit base", body)
	has(t, mustUpload(t, h.Login, "/routing/shadowrocket/1/base", vals("base", "[General]\n"), nil, 422, ""), `<p class="code-err" role="alert">No [Rule] section`)
	mustUpload(t, h.Login, "/routing/shadowrocket/1/base", vals("base", srBase+"# edited\r\n"), nil, 303, "")
	v, _ = h.Mod.Shadowrocket.Version(bg(), 1, 0)
	assert(t, v.Number == 2 && v.Content == srBase+"# edited\r\n", "edited: %+v", v)
	mustUpload(t, h.Login, "/routing/shadowrocket/1/base", vals("base", srBase+"# edited\r\n"), nil, 303, "/routing/shadowrocket/1?unchanged=1")
}

func TestAreaPartsAreSpaced(t *testing.T) {
	h, p, _, _ := srSetup(t)
	check := func(what, body, pat string) {
		t.Helper()
		assert(t, regexp.MustCompile(pat).MatchString(sitetest.TightHTML(body)), "%s mismatch", what)
	}
	check("url area", p.get("/routing/shadowrocket/1"), `<section class="area" aria-label="URL">.*?<div class="area-body stacked"><div id="sr-url" class="urlfield"><code class="masked">(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Reveal</button><button [^>]*>Copy</button></div></div><div id="sr-qr" class="qrslot"><button [^>]*>Show QR</button></div><p class="sm subtle">In Shadowrocket:`)
	check("qr", p.get("/routing/shadowrocket/1/qr"), `^<div id="sr-qr" class="qrslot"><button [^>]*>Hide QR</button><svg class="qr"`)
	check("revealed", p.get("/routing/shadowrocket/1/url"), `^<div id="sr-url" class="urlfield"><code>(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Hide</button><button [^>]*>Copy</button></div></div>$`)
	key, _, _ := h.App.SSH.PublicKey(bg())
	k, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(key)))
	loc := p.go_("/routing/routers/test", connForm(routingtest.Conn(routerostest.New(t, k), routerostest.Jump(t, k)), "Parents", 1), "")
	h.StartJobs()
	h.Settle()
	check("test area", p.get(loc), `id="test-area".*?<div class="area-body stacked"><p>First contact with the jump host .*?</p><p><code class="fp">.*?<button [^>]*>It matches, continue</button>`)
	h.Up.Site("main", "ai", "anthropic", "anthropic.com")
	check("taken area", p.post("/routing/services", vals("selector", "iplist:anthropic"), 200), `<section class="area" aria-label="anthropic already exists">.*?<div class="area-body stacked"><dl class="kv">.*?</dl><p>.*?</p><form [^>]*class="form-actions">`)
}

func TestConfigPageHoldsTogether(t *testing.T) {
	h, p, _, token := srSetup(t)
	ua := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/27.0.1 Safari/605.1.15"
	h.Do(sitetest.Req{Path: "/r/" + token + "/iphone.conf", Addr: "[2001:db8:85a3::8a2e:370:7334]:5000", Header: http.Header{"User-Agent": {ua}}})
	h.Do(sitetest.Req{Path: "/r/" + token + "/iphone.conf", Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {""}}})
	_, _, err := h.Mod.Shadowrocket.SaveBase(bg(), 1, access.All, 0, srBase+"\n", "imported from mtvpn", "admin")
	sitetest.Must(t, err)
	page := sitetest.TightHTML(p.get("/routing/shadowrocket/1"))
	for _, pat := range []string{
		`</div></div><section class="area" aria-label="URL"><div class="pc-title">.*?</section><div class="subcols sr-cols"><div class="col-l"><section class="area" aria-label="What the phone gets">`,
		`<section class="area" aria-label="What the phone gets"><div class="pc-title"><h2>What the phone gets</h2><span class="note">[^<]*</span><span class="flex1"></span><a class="pc-btn pc-sm" href="/routing/shadowrocket/1/output" download data-action="shadowrocket.download">Download iphone.conf</a></div><div class="sr-preview">(<div class="sr-line[^"]*"><span class="ln">\d+</span><span class="tx">[^<]*</span></div>)+</div></section></div>`,
		`<div class="row srver"><span class="bold">v2 <span class="pine normal">· current</span></span><span class="col"><span class="sm subtle">[^<]+</span><span class="sm cut" title="imported from mtvpn">imported from mtvpn</span></span><span class="sr-acts"><a class="pc-btn pc-sm" [^>]*>View</a>`,
		`<div class="row srfetch"><span class="subtle cut">[^<]+</span><span class="cut" title="2001:db8:85a3::8a2e:370:7334">2001:db8:85a3::8a2e:370:7334</span><span class="ua subtle cut" title="` + regexp.QuoteMeta(ua) + `">`,
		`<div class="row srfetch"><span class="subtle cut">[^<]+</span><span class="cut" title="198\.51\.100\.23">198\.51\.100\.23</span></div>`,
		`<section class="area" aria-label="Actions"><div class="pc-title">.*?</div><div class="act-rows">(<div class="row act">.*?</div>){4}</div></section>`,
	} {
		assert(t, regexp.MustCompile(pat).MatchString(page), "config page layout mismatch: %s", pat)
	}
	assert(t, !regexp.MustCompile(`<span class="sr-acts">[^/]*current`).MatchString(page), "current sits against version buttons")
	has(t, page, `<code class="masked">http://<wbr>proxier.test/<wbr>r/<wbr>••••••••••••••••/<wbr>iphone.conf</code>`)
	p.get("/routing/shadowrocket/1/url", "<code>http://<wbr>proxier.test/<wbr>r/<wbr>"+token+"/<wbr>iphone.conf</code>", `data-copy="http://proxier.test/r/`+token+`/iphone.conf"`)
}

func TestShadowrocketHandOff(t *testing.T) {
	h, p, id, _ := srSetup(t)
	const cfg = "/routing/shadowrocket/1"
	_, _, err := h.Mod.Shadowrocket.SaveBase(bg(), id, access.All, 0, srBase+"[Proxy]\nHome = vless, 203.0.113.9, 443, password=pw-1\n", "", "admin")
	sitetest.Must(t, err)
	lacks(t, p.get(cfg, `href="`+cfg+`/agent"`, "Hand off to an agent…"), "Handed to")
	form := p.get(cfg+"/agent", "Hand off the base config to an agent", "iphone.conf · base config v2", `name="problem"`, `value="claude-code" checked`, `value="120" checked`, "The agent reads these values as MASKED-BY-PROXIER and never sees them: [Proxy] Home.", "Every save the agent makes is a new base version, and the phone gets it on its next refresh.", "change the routing list, the policy or the URL")
	sitetest.AssertNoInline(t, "form", form)
	fid := formIDR.FindStringSubmatch(form)
	if fid == nil {
		t.Fatal("no form id")
	}
	p.post(cfg+"/agent", vals("problem", " ", "agent", "codex", "for", "30"), 422, "Say what the agent should do")
	assert(t, len(h.Events("routing.shadowrocket_agent_session_opened")) == 0, "refused form opened session")
	post := vals("form_id", fid[1], "problem", "Shadowrocket shows an error at line 3\nsecond line", "agent", "codex", "for", "30")
	out := mustNoStore(t, h.Login.Post(cfg+"/agent", post))
	has(t, out, "You are Codex.", "pxa_••••••••••••", "Copy prompt", `data-copy="You are Codex.`, "revoke access on the config page")
	assert(t, regexp.MustCompile(`data-copy="[^"]*pxa_[A-Za-z0-9_-]{20,}`).MatchString(out), "copy button has no real token")
	lacks(t, out, "pw-1")
	p.post(cfg+"/agent", post, 200, "Already copied")
	assert(t, len(h.Events("routing.shadowrocket_agent_session_opened")) == 1, "wrong session count")
	sess, err := h.Mod.ShadowrocketAgent.Current(bg(), id)
	sitetest.Must(t, err)
	sid := i64s(sess.ID)
	lacks(t, p.get(cfg, "Handed to Codex", "Shadowrocket shows an error at line 3", "0 saves · expires ", "/activity?subject=shadowrocket:1&amp;actor=agent:"+sid, `action="`+cfg+`/agent/`+sid+`/revoke"`, "Handed the base config of iphone to an agent"), "second line")
	p.get(cfg+"/base", "Handed to Codex", `id="ed-poll"`, `hx-get="`+cfg+`/base/version"`, `hx-include="#ed-revision"`, `id="ed-revision" name="version" value="2"`)
	lacks(t, p.hx(cfg+"/base/version?version=2", `id="ed-poll"`), "data-ed-stale")
	_, _, err = h.Mod.Shadowrocket.SaveBase(bg(), id, access.All, 2, srBase+"# by the agent\n", "", events.AgentActor(sess.ID))
	sitetest.Must(t, err)
	lacks(t, p.hx(cfg+"/base/version?version=2", "data-ed-stale", "an agent or another tab saved it"), "hx-get")
	p.post(cfg+"/base", vals("base", srBase+"# by the member\n", "version", "2"), http.StatusConflict, "The base config changed since you opened it", "# by the member", `data-code-save disabled`, `href="`+cfg+`/base"`)
	v, _ := h.Mod.Shadowrocket.Version(bg(), id, 0)
	assert(t, v.Number == 3 && strings.Contains(v.Content, "# by the agent"), "after stale save: v%d", v.Number)
	p.go_(cfg+"/base", vals("base", srBase+"# by the member\n", "version", "3"), "")
	other := mustID(t)(h.Mod.Shadowrocket.Create(bg(), routingtest.Owner, shadowrocket.New{Name: "ipad", ListID: 1, Policy: "PROXY", Base: srBase}, "admin"))
	p.postCode(path("/routing/shadowrocket", other)+"/agent/"+sid+"/revoke", nil, 404)
	p.go_(cfg+"/agent/"+sid+"/revoke", nil, cfg+"?revoked=1")
	lacks(t, p.get(cfg+"?revoked=1", "The agent&#39;s access was revoked."), "Handed to")
	lacks(t, p.hx(cfg+"/base/version?version=4"), "ed-poll")
	lacks(t, p.get(cfg+"/base"), `id="ed-poll"`)
}

func TestShadowrocketHandOffNeedsTheConfig(t *testing.T) {
	h, _, _, _ := srSetup(t)
	anna, vera := pr(t, h.Join("anna", ownGrant(), "")), pr(t, h.Join("vera", access.PresetViewer.Grant(), ""))
	anna.getCode("/routing/shadowrocket/1/agent", 404)
	vera.getCode("/routing/shadowrocket/1/agent", 403)
	vera.postCode("/routing/shadowrocket/1/agent", vals("problem", "x", "agent", "codex"), 403)
	lacks(t, vera.get("/routing/shadowrocket/1"), "Hand off to an agent")
	_, err := h.Mod.ShadowrocketAgent.OpenSession(bg(), sragent.Open{ConfigID: 1, Problem: "fix it", Agent: "other"}, "admin")
	sitetest.Must(t, err)
	lacks(t, vera.get("/routing/shadowrocket/1", "Handed to Other"), "/revoke")
	annaW := whoOf(t, h, "anna")
	cid := mustID(t)(h.Mod.Shadowrocket.Create(bg(), annaW, shadowrocket.New{Name: "anna-phone", ListID: h.ListOf(annaW, "Anna's"), Policy: "PROXY", Base: srBase}, events.MemberActor(annaW.Member)))
	anna.getCode("/routing/shadowrocket/"+i64s(cid)+"/agent", 200)
}
