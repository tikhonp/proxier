package pages_test

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func moveHX(h *routingtest.Harness, id int64, dir string) string {
	return h.Login.MustPost(fmt.Sprintf("/routing/lists/1/services/%d/move", id), url.Values{"dir": {dir}}, 200, sitetest.HX)
}

func orderHX(h *routingtest.Harness, f url.Values) string {
	return h.Login.MustPost("/routing/lists/1/services/order", f, 200, sitetest.HX)
}
func expectOrder(t *testing.T, h *routingtest.Harness, id int64, want string) {
	t.Helper()
	v, err := h.Mod.Lists.View(bg(), id, nil)
	sitetest.Must(t, err)
	tags := make([]string, len(v.Members))
	for i, m := range v.Members {
		tags[i] = m.Service.Tag
	}
	if got := strings.Join(tags, ","); got != want {
		t.Fatalf("list %d order = %q, want %q", id, got, want)
	}
}

func TestListPages(t *testing.T) {
	h := routingtest.New(t)
	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	anthropic, mine := h.Upstream("anthropic"), h.Custom("mine", "claude.ai", "example.com")
	main := h.List("Main", anthropic, mine)
	h.List("Parents")
	h.Exec(`UPDATE routing_snapshots SET suffix = 'anthropic.com' || char(10) || 'claude.ai' || char(10) || 'proxier.test', suffix_count = 3 WHERE service_id = ? AND status = 'accepted'`, anthropic)

	sitetest.MustContain(t, h.Login.MustGet("/routing/lists"), "Routing lists", "A list is an ordered set of services.", `href="/routing/lists/new"`, `data-key="n"`,
		">Main<", "default for new targets", ">Parents<", `href="/routing/lists/1"`, "▲ 1 warning", ">none<", "2 lists",
		">List<", ">Services<", ">Domains<", ">Targets<", ">Warnings<", fmt.Sprintf(`data-href="/routing/lists/%d" data-page-keys="e x"`, main))

	body := h.Login.MustGet(path("/routing/lists", main))
	sitetest.MustContain(t, body, "<h1>Main</h1>", "2 services · 3 domains · default for new targets", `href="/routing/lists/1/add"`,
		"Services, in order", "a domain belongs to the first service that has it", "data-sortable", fmt.Sprintf(`data-sort-id="%d"`, anthropic),
		fmt.Sprintf(`data-sort-id="%d"`, mine), "data-sort-handle", `data-key="J"`, `data-key="K"`, "data-row-only", "data-sortable-form",
		fmt.Sprintf(`name="order" value="%d,%d"`, anthropic, mine), "v2fly:anthropic", "Targets · 0", "No routers or Shadowrocket configs follow Main yet.",
		"Warnings · 1", "v2fly:anthropic has proxier.test, which covers nl-1.hosts.proxier.test (nl-1): left out of what targets get.",
		"Actions", "Rename…", "Delete…", "The default list can&#39;t be deleted.", "Activity", "Added anthropic", "Added mine",
		`data-action="lists.delete" data-key="x">`, `data-action="lists.rename" data-key="e">`,
		fmt.Sprintf(`data-action="lists.remove.%d" data-key="x" data-row-only data-dialog-open=`, anthropic),
		`2 <span class="subtle">/ 3</span>`, `1 <span class="subtle">/ 2</span>`)
	sitetest.MustNotContain(t, body, `action="/routing/lists/1/default"`)
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/2"), "No services yet. Targets following Parents get nothing from Proxier.", `action="/routing/lists/2/default"`)

	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/new"), "New routing list", `name="name"`, `name="description"`)
	sitetest.MustContain(t, h.Login.MustPost("/routing/lists", url.Values{"name": {"Main"}}, 422), "Another list has this name.")
	h.Login.MustRedirect("/routing/lists", url.Values{"name": {"Office"}, "description": {"the office router"}}, "/routing/lists/3")
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/3/edit"), "Rename Office", `value="Office"`, "the office router")
	h.Login.MustRedirect("/routing/lists/3/edit", url.Values{"name": {"Work"}, "description": {""}}, "")
	h.Login.MustRedirect("/routing/lists/3/default", nil, "")
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/3"), "<h1>Work</h1>", "default for new targets", "Made Work the default")
	sitetest.ExpectCode(t, h.Login.Get("/routing/lists/99"), 404)
	sitetest.MustContain(t, h.Login.MustGet("/activity?subject=routing_list:3"), `href="/routing/lists/3"`)
}

func TestListActions(t *testing.T) {
	h := routingtest.New(t)
	a, b, c := h.Custom("a", "a.com"), h.Custom("b", "b.com"), h.Custom("c", "c.com")
	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	bad := h.Custom("bad", "proxier.test")

	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/1/add"), "Add services to Main", `name="service"`, ">a<", ">b<", ">c<", ">bad<", "Or add a new one", `name="lists" value="1"`)
	filtered := h.Login.MustGet("/routing/lists/1/add?q=ba")
	sitetest.MustContain(t, filtered, ">bad<")
	sitetest.MustNotContain(t, filtered, `title="a">a<`, `title="c">c<`)

	h.Login.MustRedirect("/routing/lists/1/services", url.Values{"service": {i64s(c), i64s(a), i64s(b)}}, "/routing/lists/1?added=3")
	expectOrder(t, h, 1, "a,b,c")
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/1?added=3"), "Added 3 services.")
	sitetest.MustContain(t, h.Login.MustPost("/routing/lists/1/services", url.Values{"service": {i64s(bad)}}, 422),
		"Adding proxier.test would cover nl-1.hosts.proxier.test, the hostname of nl-1. It wasn&#39;t saved.", fmt.Sprintf(`value="%d" checked`, bad))

	sitetest.MustContain(t, moveHX(h, c, "up"), `id="members-area"`, fmt.Sprintf(`data-sort-id="%d" data-hint="J K move c down · up" data-href="/routing/services/%d" data-cursor`, c, c))
	expectOrder(t, h, 1, "a,c,b")
	h.Login.MustRedirect(fmt.Sprintf("/routing/lists/1/services/%d/move", c), url.Values{"dir": {"down"}}, "")
	orderHX(h, url.Values{"order": {fmt.Sprintf("%d,%d,%d", c, b, a)}})
	expectOrder(t, h, 1, "c,b,a")
	sitetest.MustContain(t, orderHX(h, url.Values{"order": {fmt.Sprintf("%d,%d", a, b)}}), "The services changed meanwhile")
	expectOrder(t, h, 1, "c,b,a")
	sitetest.ExpectCode(t, h.Login.Post("/routing/lists/1/services/order", url.Values{"order": {"x"}}), http.StatusConflict)
	h.Login.MustRedirect(fmt.Sprintf("/routing/lists/1/services/%d/remove", b), nil, "")
	expectOrder(t, h, 1, "c,a")
	sitetest.MustContain(t, h.Login.MustPost(fmt.Sprintf("/routing/lists/1/services/%d/remove", b), url.Values{}, 200, sitetest.HX), "The services changed meanwhile")

	h.List("Parents")
	sitetest.MustContain(t, h.Login.MustGet(path("/routing/services", b)+"/lists"), "Add b to lists", ">Main<", ">Parents<", "in no list")
	h.Login.MustRedirect(path("/routing/services", b)+"/lists", url.Values{"list": {"2"}}, "")
	expectOrder(t, h, 2, "b")
	sitetest.ExpectCode(t, h.Login.Post(path("/routing/services", bad)+"/lists", url.Values{"list": {"2"}}), 422)
}

func TestUndoReorder(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("youtube", "youtube.com\ngooglevideo.com\nytimg.com\n")
	h.Up.V2fly("google", "google.com\ngooglevideo.com\nytimg.com\n")
	yt, g := h.Upstream("youtube"), h.Upstream("google")
	h.List("Main", g, yt)
	h.Exec(`INSERT INTO routing_routers (name, list_id, state, host, ssh_user, created_by, created_at) VALUES ('Home', 1, 'active', '192.168.88.1', 'proxier', 'admin', '2026-10-08T12:00:00.000Z')`)
	updated := func() int { return len(h.Events("routing.list_updated")) }
	n := updated()

	sitetest.MustContain(t, moveHX(h, yt, "up"), "Moved youtube above google", "2 domains change owner (googlevideo.com, ytimg.com).", "Home re-sync.",
		`data-key="u"`, ">Undo", fmt.Sprintf(`name="order" value="%d,%d"`, g, yt), fmt.Sprintf(`name="expect" value="%d,%d"`, yt, g))
	expectOrder(t, h, 1, "youtube,google")
	if updated() != n+1 {
		t.Fatalf("events = %d, want %d", updated(), n+1)
	}

	undoForm := url.Values{"order": {fmt.Sprintf("%d,%d", g, yt)}, "expect": {fmt.Sprintf("%d,%d", yt, g)}}
	sitetest.MustContain(t, orderHX(h, undoForm), "Moved google above youtube", "2 domains change owner", ">Undo")
	expectOrder(t, h, 1, "google,youtube")
	if updated() != n+2 {
		t.Fatalf("events = %d, want %d", updated(), n+2)
	}
	moveHX(h, g, "down")
	moveHX(h, g, "up")
	stale := orderHX(h, undoForm)
	sitetest.MustContain(t, stale, "The services changed meanwhile")
	sitetest.MustNotContain(t, stale, ">Undo")

	a := h.Custom("a", "a.com")
	h.List("Main", a)
	sitetest.MustContain(t, moveHX(h, a, "up"), "Moved a above youtube", "No domain changes owner.")
}

func TestDeleteListPage(t *testing.T) {
	h := routingtest.New(t)
	body := h.Login.MustGet("/routing/lists/1/delete")
	sitetest.MustContain(t, body, "Delete Main", "The default list can&#39;t be deleted. Make another list the default first.")
	sitetest.MustNotContain(t, body, `action="/routing/lists/1/delete"`)
	sitetest.ExpectCode(t, h.Login.Post("/routing/lists/1/delete", nil), http.StatusConflict)

	mine := h.Custom("mine", "example.com")
	parents := h.List("Parents", mine)
	h.Exec(`INSERT INTO routing_routers (name, list_id, state, host, ssh_user, created_by, created_at) VALUES ('Home', ?, 'active', '192.168.88.1', 'proxier', 'admin', '2026-10-08T12:00:00.000Z')`, parents)
	dp := path("/routing/lists", parents) + "/delete"
	sitetest.MustContain(t, h.Login.MustGet(dp), "1 target follows Parents. Move it to another list in the same step.", ">Home<", `name="move_to"`, `<option value="1" selected>Main</option>`, "Move and delete Parents")
	sitetest.ExpectCode(t, h.Login.Post(dp, nil), http.StatusConflict)
	h.Login.MustRedirect(dp, url.Values{"move_to": {"1"}}, "/routing/lists")
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/1"), "Targets · 1", ">Home<")

	other := h.List("Other", mine)
	dp = path("/routing/lists", other) + "/delete"
	sitetest.MustContain(t, h.Login.MustGet(dp), "Delete Other? Its 1 service stays; only the list goes.", "Delete Other")
	h.Login.MustRedirect(dp, nil, "")
	sitetest.ExpectCode(t, h.Login.Get(path("/routing/lists", other)), 404)
}

func TestOwnershipOnServicePages(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.Up.V2fly("openai", "openai.com\nfull:chatgpt.com\n")
	h.List("Parents")

	sitetest.MustContain(t, h.Login.MustGet("/routing/services/add"), "Add to routing lists", `name="lists" value="1" checked`, `name="lists" value="2">`)
	h.Login.MustRedirect("/routing/services", url.Values{"selector": {"anthropic"}, "lists": {"1"}}, "/routing/services/1?added=1")
	expectOrder(t, h, 1, "anthropic")
	h.Login.MustRedirect("/routing/services", url.Values{"selector": {"openai"}, "lists": {"2"}, "from_list": {"1"}}, "/routing/lists/2?added=1")

	mine := h.Custom("mine", "claude.ai", "full:console.anthropic.com", "full:anthropic.com", "example.com", "full:api.openai.com", "openai.com")
	h.List("Main", mine)
	h.List("Parents", mine)
	mp := path("/routing/services", mine)
	sitetest.MustContain(t, h.Login.MustGet(mp), "in Main and Parents", "Main #2 · Parents #2", "Not installed in Main: 2 names", "Not installed in Parents: 1 name",
		"owned by anthropic (first in Main)", "anthropic has it as a suffix", `href="`+mp+`/lists"`, "Add to lists…")

	ebody := h.Login.MustGet(mp + "/edit")
	sitetest.MustContain(t, ebody, "Saving changes what the targets of Main and Parents get.")
	for dom, want := range map[string]string{
		"claude.ai": "cover-hint: not installed in Main: anthropic has it", "anthropic.com": "cover-hint: not installed in Main: anthropic has it",
		"openai.com": "cover-hint: not installed in Parents: openai has it", "console.anthropic.com": "subtle: installed; also covered by anthropic in Main",
		"api.openai.com": "subtle: installed; also covered by openai in Parents", "example.com": "",
	} {
		cell := sitetest.Between(ebody, `value="`+dom+`"`, `<span class="inline-fields"`)
		got := ""
		if span := sitetest.Between(cell, `<span class="sm wrap `, "</span>"); span != "" {
			cls, text, _ := strings.Cut(span, `">`)
			got = cls + ": " + text
		}
		if got != want {
			t.Errorf("%s: hint %q, want %q", dom, got, want)
		}
	}

	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	sitetest.MustContain(t, h.Login.MustPost(mp+"/edit", editForm("save", "example.com", "proxier.test"), 422),
		"Adding proxier.test would cover nl-1.hosts.proxier.test, the hostname of nl-1.", `value="proxier.test"`)
	sitetest.MustContain(t, h.Login.MustGet(mp+"/remove"), `href="/routing/lists/1"`, `href="/routing/lists/2"`)
	sitetest.MustContain(t, h.Login.MustGet("/routing/services"), "Main, Parents", "in Main", "in Parents", "Not in any list · 0")
	h.Custom("free")
	none := h.Login.MustGet("/routing/services?list=none")
	sitetest.MustContain(t, none, ">free<", "Not in any list · 1")
	sitetest.MustNotContain(t, none, ">mine<")
	l2 := h.Login.MustGet("/routing/services?list=2")
	sitetest.MustContain(t, l2, ">openai<")
	sitetest.MustNotContain(t, l2, ">anthropic<")
}

func TestListEventsInActivity(t *testing.T) {
	h := routingtest.New(t)
	yt := h.Custom("youtube", "youtube.com")
	id := mustID(t)(h.Mod.Lists.Create(bg(), 1, "Spare", "", "admin"))
	sitetest.Must(t, h.Mod.Lists.Add(bg(), id, access.All, []int64{yt}, "admin"))
	sitetest.Must(t, h.Mod.Lists.Remove(bg(), id, access.All, yt, "admin"))
	_, err := h.Mod.Lists.Edit(bg(), id, access.All, "Spare", "for trips", "admin")
	sitetest.Must(t, err)
	sitetest.Must(t, h.Mod.Lists.MakeDefault(bg(), id, access.All, "admin"))

	body := strings.Join(strings.Fields(h.Login.MustGet("/activity?module=routing")), " ")
	link := fmt.Sprintf(`<a href="/routing/lists/%d" class="text">Spare</a>`, id)
	sitetest.MustContain(t, body, "Created routing list "+link+" </span>", "Added youtube to routing list "+link+" </span>",
		"Took youtube out of routing list "+link+" </span>", "Changed the description of routing list "+link+" </span>", "Made routing list "+link+" the default</span>")
	sitetest.MustNotContain(t, body, "Changed routing list", "Spare "+link, link+" "+link)
}

func TestListPagesSayThingsOnce(t *testing.T) {
	h := routingtest.New(t)
	h.Custom("mine", "example.com")
	body := strings.Join(strings.Fields(h.Login.MustGet("/routing/lists/1/add")), " ")
	if row := regexp.MustCompile(`<label class="row pick">.*?</label>`).FindString(body); row == "" || strings.Count(row, ">custom<") != 1 || !strings.Contains(row, ">1 domain<") {
		t.Errorf("the custom row: %s", row)
	}
	sitetest.MustContain(t, body, `placeholder="Tag or selector"`)
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists"), `<span class="pc-hide-s">0</span><span class="pc-show-s">0 services</span>`, `<span class="pc-show-s">0 domains</span>`)
}
