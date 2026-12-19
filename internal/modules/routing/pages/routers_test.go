package pages_test

import (
	"html"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/crypto/ssh"
)

func connForm(c routers.Connection, name string, list int64) url.Values {
	return url.Values{
		"name": {name}, "list": {i64s(list)}, "host": {c.Host}, "port": {strconv.Itoa(c.Port)}, "user": {c.User},
		"jump_host": {c.JumpHost}, "jump_port": {strconv.Itoa(c.JumpPort)}, "jump_user": {c.JumpUser}, "first_hop": {"direct"},
		"list_name": {c.Names.List}, "forwarder": {c.Names.Forwarder},
	}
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
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	key, _, _ := h.App.SSH.PublicKey(bg())
	key = strings.TrimSpace(key)

	page := h.Login.MustGet("/routing/routers/new")
	sitetest.MustContain(t, page, "<h1>Add router</h1>", html.EscapeString(key),
		html.EscapeString("echo '"+key+"' >> ~/.ssh/authorized_keys"), html.EscapeString(routers.JumpUserCommands("proxier", key)), `data-copy-from="#key-jump-user"`,
		"/user group add name=proxier policy=read,write,ftp,ssh", html.EscapeString("/user add name=proxier group=proxier password="+routeros.RandomPassword),
		html.EscapeString(`/user ssh-keys add user=proxier key="`+key+`"`), `data-copy-from="#key-router"`,
		`formaction="/routing/routers/test"`, "Test connection", "Save and sync", `value="to_vpn_list"`, `value="vpn-doh"`, `value="proxier"`, "to verify on the first real router")
	sitetest.AssertNoInline(t, "add page", page)

	k, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(key))
	r, jump := routerostest.New(t, k), routerostest.Jump(t, k)
	c := routingtest.Conn(r, jump)
	loc := h.Login.MustRedirect("/routing/routers/test", connForm(c, "Parents", 1), "/routing/routers/new?test=*")
	sitetest.MustContain(t, loc, "name=Parents")
	id := testIDOf(t, loc)
	sitetest.MustContain(t, h.Login.MustGet("/routing/routers/tests/"+i64s(id)+"?name=Parents&list=1", sitetest.HX), `hx-trigger="every 1s"`, "Connecting…")
	h.StartJobs()
	h.Settle()

	page = h.Login.MustGet(loc)
	sitetest.MustContain(t, page, "First contact with the jump host "+c.JumpAddress(), ssh.FingerprintSHA256(jump.HostKey()),
		"It matches, continue", "Stop", `value="Parents"`, `name="test" value="`+i64s(id)+`"`)
	sitetest.MustNotContain(t, page, `hx-trigger="every 1s"`)
	confirm := func(id int64) int64 {
		l := h.Login.MustRedirect("/routing/routers/tests/"+i64s(id)+"/confirm", url.Values{"decision": {"trust"}, "name": {"Parents"}, "list": {"1"}}, "")
		h.Settle()
		return testIDOf(t, l)
	}
	id = confirm(id)
	sitetest.MustContain(t, h.Login.MustGet("/routing/routers/new?test="+i64s(id)), "First contact with the router "+c.Address(), ssh.FingerprintSHA256(r.Server.HostKey()))
	id = confirm(id)
	sitetest.MustContain(t, h.Login.MustGet("/routing/routers/new?test="+i64s(id)+"&name=Parents&list=1"),
		"passed", "RouterOS version and board", "7.24.5 (stable) · RB5009UG+S+", "DoH forwarder vpn-doh and mtvpn:doh pin",
		"Entries in to_vpn_list", "File upload (SFTP)", `value="`+c.Host+`"`)

	f := connForm(c, "Parents", 1)
	f.Set("test", i64s(id))
	loc = h.Login.MustRedirect("/routing/routers", f, "/routing/routers/*")
	sitetest.MustContain(t, loc, "?added=1")
	h.Settle()
	sitetest.MustContain(t, h.Login.MustGet(loc), "<h1>Parents</h1>", "Router added: its initial sync runs now.", "synced")
	if !r.Holds("openai.com") {
		t.Error("the initial sync ran")
	}

	loc = h.Login.MustRedirect("/routing/routers", connForm(routingtest.Conn(routerostest.New(t, k), nil), "Untested", 1), "/routing/routers/*")
	sitetest.MustContain(t, h.Login.MustGet(loc), "Not connected yet: Test connection to confirm the host keys; the initial sync runs after it passes.", "not connected yet")
	bad := connForm(c, "", 1)
	bad.Set("host", "http://x")
	sitetest.MustContain(t, h.Login.MustPost("/routing/routers", bad, 422), "Enter a name of 1 to 60 characters.", "Enter a hostname or an IP address, without a scheme or a port.")
}

func TestRouterPage(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	r, id := h.Router("Home", 0, routingtest.ViaJump())
	r.Seed("netflix", entries("netflix.com")...)
	h.StartJobs()
	rp := path("/routing/routers", id)

	h.Login.MustRedirect(rp+"/preview", url.Values{}, rp+"#preview")
	h.Settle()
	page := h.Login.MustGet(rp)
	sitetest.MustContain(t, page, "<h1>Home</h1>", "never synced", "active · follows Main (1 service, 2 domains) · RouterOS 7.24.5 · RB5009UG+S+",
		`data-key="s"`, "Sync now", "Preview sync", "Sync preview", "read from the router at", "nothing applied", "1 update · 0 unchanged · 1 unmanaged, left alone",
		"order: tags that gain names, other updates, then removals", ">openai<", "v2fly:openai", "new", ">netflix<", "unmanaged", "Proxier never installed it",
		"# proxier sync · router Home · preview · file 1/1: update openai (+2)", `data-copy-from="#preview-script"`, "/script.rsc", "Run this sync",
		"Connection", "proxier@"+r.Addr, "pi@", `<span class="sm subtle fp">SHA256:`, "direct", "to_vpn_list", "vpn-doh", "Edit connection…",
		"Sync history", "preview", "Actions", "Routing list…", "Activity")
	sitetest.AssertNoInline(t, "router page", page)
	mustOrder(t, page, `aria-label="Sync preview"`, `aria-label="Tags"`, `aria-label="Connection"`, `aria-label="Sync history"`, `aria-label="Actions"`, `aria-label="Activity"`)

	script := h.Login.Get(rp + "/syncs/1/script.rsc")
	sitetest.ExpectCode(t, script, 200)
	sitetest.MustContain(t, script.Body.String(), "/ip dns static add name=openai.com")
	sitetest.MustContain(t, script.Header().Get("Content-Disposition"), "attachment")

	h.Login.MustRedirect(rp+"/sync", url.Values{}, rp+"?synced=1")
	h.Settle()
	sitetest.MustContain(t, h.Login.MustGet(rp), "synced", "1 tag installed", "Sync now", "the last plan · sync", `href="/jobs/`, `href="`+rp+`/syncs/2"`, "Synced router Home")
	sitetest.MustContain(t, h.Login.MustGet(rp+"/syncs/2"), "sync #2", ">openai<", "update", "1 tag installed")

	r.Offline(true)
	h.Login.MustRedirect(rp+"/sync", url.Values{}, "")
	h.Settle()
	page = h.Login.MustGet(rp)
	sitetest.MustContain(t, page, "Sync failed · 1 in a row", "Proxier can&#39;t reach the router", "Nothing was changed on the router.", "next retry at", `name="router" value="`+i64s(id)+`"`)
	mustOrder(t, page, `data-action="routers.sync_now"`, "Sync failed · 1 in a row", `class="subcols"`, ">Tags<")

	sitetest.MustContain(t, h.Login.MustGet(rp+"/edit"), "Edit Home", `value="Home"`, "leaves the entries under the old names on the router")
	parents := h.List("Parents")
	h.Login.MustRedirect(rp+"/list", url.Values{"list": {i64s(parents)}}, rp+"?saved=1")
	sitetest.MustContain(t, h.Login.MustGet(rp), "follows Parents", "Home follows Parents instead of Main")
	h.Login.MustRedirect(rp+"/edit", url.Values{"name": {"Home 2"}, "host": {"10.20.1.1"}, "port": {"22"}, "user": {"proxier"}, "first_hop": {"direct"}, "list_name": {"to_vpn_list"}, "forwarder": {"vpn-doh"}}, rp+"?saved=1")
	sitetest.MustContain(t, h.Login.MustGet(rp), "<h1>Home 2</h1>", "Renamed router Home to Home 2")
}

func TestRoutersListAndTargets(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	_, home := h.Router("Home", 0)
	h.Router("Parents", 0, routingtest.ViaJump())
	h.StartJobs()
	mustID(t)(h.Mod.Routers.SyncNow(bg(), home, access.All, "admin"))
	h.Settle()

	list := h.Login.MustGet("/routing/routers")
	sitetest.MustContain(t, list, "<h1>Routers</h1>", `href="/routing/routers/new"`, `data-key="n"`, "Add router", "Router", "State", "List", "Last sync",
		">Home<", ">Parents<", "RB5009UG+S+ · 7.24.5", "via jump host 127.0.0.1", "active", ">Main<", "synced", "1 tag installed", "never synced",
		`action="/routing/routers/`+i64s(home)+`/sync"`, `data-row-only`)
	sitetest.AssertNoInline(t, "routers", list)

	h.Up.V2fly("anthropic", "anthropic.com\n")
	h.List("Main", h.Upstream("v2fly:anthropic"))
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/1"), `href="/routing/routers/`+i64s(home)+`"`, "router · waits 5 s", ">Parents<")
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists"), ">Home<", `<span class="subtle"> router · waits 5 s</span>`)
	mine := h.Custom("mine", "mine.org")
	h.List("Main", mine)
	sitetest.MustContain(t, h.Login.MustGet(path("/routing/services", mine)+"/edit"), "Saving re-syncs Home and Parents, the routers of Main.")
}

func TestRouterLifecyclePages(t *testing.T) {
	h := routingtest.New(t)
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
	h.Login.MustRedirect(path("/routing/routers", home)+"/sync", url.Values{}, "")
	h.Settle()
	h.Login.MustRedirect(path("/routing/routers", paused)+"/pause", url.Values{}, path("/routing/routers", paused))

	list := h.Login.MustGet("/routing/routers")
	sitetest.MustContain(t, list, "Watch", "▲ drift: youtube", "▲ 1 unmanaged tag: old-work", ">none<", "paused", "never connected · trying every 10 min until")
	mustOrder(t, list, ">Home<", ">Drifty<", ">Unm<", ">Quiet<", ">Waiting<")
	sitetest.AssertNoInline(t, "routers", list)

	dp := path("/routing/routers", drift)
	sitetest.MustContain(t, h.Login.MustGet(dp), "Drift found at", "youtube has 10 entries fewer than Proxier installed", `action="`+dp+`/repair"`, "Drift check", "auto-repair off", "Pause syncs", `href="`+dp+`/remove"`)
	h.Login.MustRedirect(dp+"/repair", url.Values{}, dp+"?repairing=1")
	h.Settle()
	sitetest.MustNotContain(t, h.Login.MustGet(dp), "Drift found at")

	up := path("/routing/routers", unmID)
	sitetest.MustContain(t, h.Login.MustGet(up), "Not Proxier&#39;s", "found on the router · never deleted on its own", ">old-work<", "2 entries · seen since",
		"Adopt…", `href="`+up+`/unmanaged/old-work/adopt"`, "Ignore", "Remove from router…", "Remove old-work (2 entries) from Unm?",
		"entries without a comment", "commented mtvpn: belong to the router script. Never touched.")
	h.Login.MustRedirect(up+"/unmanaged/old-work/ignore", url.Values{}, "")
	sitetest.MustContain(t, h.Login.MustGet(up), "Ignored · 1", "Stop ignoring")
	sitetest.MustNotContain(t, h.Login.MustGet("/routing/routers"), "unmanaged tag: old-work")

	homePage := h.Login.MustGet(path("/routing/routers", home))
	sitetest.MustContain(t, homePage, "Per hop", "router 127.0.0.1", "offline")
	mustOrder(t, homePage, `data-action="routers.sync_now"`, `data-action="routers.pause"`, "Per hop", `data-action="routers.test_saved"`, `class="subcols"`)

	key, _, _ := h.App.SSH.PublicKey(bg())
	awPage := h.Login.MustGet(path("/routing/routers", awaiting))
	sitetest.MustContain(t, awPage, "Awaiting setup: Proxier tries to connect every 10 minutes until", html.EscapeString(strings.TrimSpace(key)), `data-action="routers.test_saved"`)
	sitetest.MustNotContain(t, awPage, `data-action="routers.sync_now"`)
	pp := path("/routing/routers", paused)
	sitetest.MustContain(t, h.Login.MustGet(pp), "Paused: changes wait until you resume.", `action="`+pp+`/resume"`, "Resume")
	h.Login.MustRedirect(pp+"/resume", url.Values{}, pp+"?synced=1")
	h.Settle()
}

func TestAdoptAndRemovePages(t *testing.T) {
	h := routingtest.New(t)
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

	adopt := h.Login.MustGet(rp + "/unmanaged/netflix/adopt")
	sitetest.MustContain(t, adopt, "<h1>Adopt netflix</h1>", "netflix has 26 entries on Home that Proxier never installed", "Adopt as v2fly:netflix",
		`value="v2fly"`, "Make a custom service from the router&#39;s 26 entries", `value="custom"`, "Remove from router…", "Ignore")
	sitetest.AssertNoInline(t, "adopt", adopt)

	bad := h.Login.MustGet(rp + "/unmanaged/my%20stuff/adopt")
	sitetest.MustContain(t, bad, "can&#39;t be a service&#39;s tag", "Remove from router…", "Ignore")
	sitetest.MustNotContain(t, bad, `name="how"`)
	sitetest.ExpectCode(t, h.Login.Post(rp+"/unmanaged/my%20stuff/adopt", url.Values{"how": {"custom"}}), 409)
	sitetest.ExpectCode(t, h.Login.Get(rp+"/unmanaged/nothing/adopt"), 404)

	h.Login.MustRedirect(rp+"/unmanaged/netflix/adopt", url.Values{"how": {"v2fly"}}, rp+"?adopted=netflix")
	h.Settle()
	sitetest.MustContain(t, h.Login.MustGet(rp+"?adopted=netflix"), "Adopted netflix: a sync runs now and records it.")

	rm := h.Login.MustGet(rp + "/remove")
	sitetest.MustContain(t, rm, "<h1>Remove Home</h1>", "Keep everything on the router", `name="clean" value="0" checked`, "Remove every tag Proxier installed", "deletes the 2 tags Proxier installed")
	sitetest.AssertNoInline(t, "remove", rm)
	_, _, awaiting := h.Registered("Waiting")
	sitetest.MustContain(t, h.Login.MustGet(path("/routing/routers", awaiting)+"/remove"), `name="clean" value="1" disabled`)

	h.Login.MustRedirect(rp+"/remove", url.Values{"clean": {"0"}}, "/routing/routers?removed=Home")
	sitetest.MustContain(t, h.Login.MustGet("/routing/routers?removed=Home"), "Removed Home.")
	sitetest.ExpectCode(t, h.Login.Get(rp), 404)
}

func TestPreviewWaitingBehindASyncSaysSo(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	r, id := h.Router("Telepat", 0)
	release := r.Hold(1)
	h.StartJobs()
	rp := path("/routing/routers", id)
	job := mustID(t)(h.Mod.Routers.SyncNow(bg(), id, access.All, "admin"))
	h.WaitFor("the import", func() bool { return len(r.Imports()) == 1 })
	h.Login.MustRedirect(rp+"/preview", url.Values{}, "")

	waiting := h.Login.MustGet(rp+"/preview", sitetest.HX)
	sitetest.MustContain(t, waiting, "Waiting for the router&#39;s running job to finish", `href="/jobs/`+i64s(job)+`"`, "Job #"+i64s(job), `hx-trigger="every 5s"`)
	sitetest.MustNotContain(t, waiting, "Reading the router", "every 1s")
	sitetest.MustContain(t, h.Login.MustGet(rp), "Waiting for the router&#39;s running job to finish")

	release()
	h.Settle()
	sitetest.MustContain(t, h.Login.MustGet(rp+"/preview", sitetest.HX), "read from the router at", "nothing applied")
}
