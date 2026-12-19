package pages_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func ownGrant() access.Grant         { return access.Grant{}.With(access.Routing, access.LevelOwn) }
func path(p string, id int64) string { return p + "/" + i64s(id) }
func mustID(t *testing.T) func(int64, error) int64 {
	return func(id int64, err error) int64 { t.Helper(); sitetest.Must(t, err); return id }
}

func mustOrder(t *testing.T, body string, subs ...string) {
	t.Helper()
	last := -1
	for _, s := range subs {
		i := strings.Index(body, s)
		if i < 0 || i < last {
			t.Errorf("%q missing or out of order", s)
		} else {
			last = i
		}
	}
}

func TestRoutingOwnershipAndAccess(t *testing.T) {
	h := routingtest.New(t)
	anna, boris, vera := h.Site.Join("anna", ownGrant(), ""), h.Site.Join("boris", ownGrant(), ""), h.Site.Join("vera", access.PresetViewer.Grant(), "")
	who := func(name string) access.Who {
		m, err := h.App.Auth.MemberByUsername(bg(), name)
		sitetest.Must(t, err)
		return access.Who{Member: m.ID, Grant: ownGrant()}
	}
	annaW, borisW := who("anna"), who("boris")
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	shared, private := h.Upstream("v2fly:anthropic"), h.CustomOf(annaW, "annasite", "anna.example")
	list, borisList := h.ListOf(annaW, "Anna list", private, shared), h.ListOf(borisW, "Boris list")
	_, router := h.Router("anna-router", list, routingtest.OwnedBy(annaW))
	config := mustID(t)(h.Mod.Shadowrocket.Create(bg(), annaW, shadowrocket.New{Name: "anna-phone", ListID: list, Policy: "PROXY", Base: "[Rule]\n"}, "member:2"))
	run := mustID(t)(h.Mod.Discovery.Start(bg(), discovery.Start{Owner: annaW.Member, Website: "anna.example", Via: discovery.ViaDirect}, "member:2"))
	listP, rtP, cfgP, privP, sharedP, blP := path("/routing/lists", list), path("/routing/routers", router), path("/routing/shadowrocket", config), path("/routing/services", private), path("/routing/services", shared), path("/routing/lists", borisList)

	t.Run("own_member_isolation_404", func(t *testing.T) {
		for _, p := range []string{listP, rtP, cfgP, privP, path("/routing/discover", run), listP + "/edit", rtP + "/edit"} {
			sitetest.ExpectCode(t, boris.Get(p), 404)
			sitetest.ExpectCode(t, anna.Get(p), 200)
		}
		for _, p := range []string{listP + "/edit", rtP + "/sync", cfgP + "/disable"} {
			sitetest.ExpectCode(t, boris.Post(p, url.Values{"name": {"mine"}}), 404)
		}
		for p, hidden := range map[string]string{
			"/routing/lists": ">Anna list<", "/routing/routers": ">anna-router<", "/routing/shadowrocket": ">anna-phone<",
			"/routing/services": ">annasite<", "/routing/discover": "anna.example", "/routing/routers/new": "Anna list", "/routing/shadowrocket/new": "Anna list",
		} {
			sitetest.MustNotContain(t, boris.MustGet(p), hidden)
		}
		sitetest.MustContain(t, boris.MustGet("/routing/services"), ">anthropic<")
		if hits, _ := h.Mod.Search(bg(), borisW, "anna", 10); len(hits) != 0 {
			t.Errorf("boris finds %+v", hits)
		}
	})

	t.Run("private_service_and_tag_collision", func(t *testing.T) {
		sitetest.ExpectCode(t, boris.Post(blP+"/services", url.Values{"service": {i64s(private)}}), 404)
		boris.MustRedirect(blP+"/services", url.Values{"service": {i64s(shared)}}, "")
		sitetest.ExpectCode(t, boris.Post("/routing/routers", url.Values{"name": {"boris-router"}, "list": {i64s(list)}, "host": {"10.0.0.1"}, "user": {"proxier"}}), 422)
		body := boris.MustPost("/routing/services/custom", url.Values{"name": {"My sites"}, "tag": {"annasite"}}, 422)
		sitetest.MustContain(t, body, "Another service has this tag.")
		sitetest.MustNotContain(t, body, ">anna<", "anna.example")
	})

	t.Run("viewer_reads_changes_nothing", func(t *testing.T) {
		changes := func() int {
			return len(h.Events("routing.list_updated")) + len(h.Events("routing.router_paused")) + len(h.Events("routing.shadowrocket_updated"))
		}
		before, annas, veras := changes(), anna.MustGet(listP), vera.MustGet(listP)
		sitetest.MustContain(t, veras, "annasite", "owner anna")
		sitetest.MustContain(t, annas, listP+`/add"`, listP+`/edit"`, `href="`+privP+`"`)
		sitetest.MustNotContain(t, veras, listP+`/add"`, listP+`/edit"`, `href="`+privP+`"`)
		sitetest.MustContain(t, anna.MustGet(rtP), rtP+`/sync"`)
		sitetest.MustNotContain(t, vera.MustGet(rtP), rtP+`/sync"`)
		sitetest.ExpectCode(t, vera.Get(privP), 404)
		sitetest.ExpectCode(t, vera.Get(listP+"/edit"), 403)
		for _, p := range []string{listP + "/edit", rtP + "/sync", rtP + "/pause", cfgP + "/disable", cfgP + "/edit"} {
			sitetest.ExpectCode(t, vera.Post(p, url.Values{"name": {"x"}}), 403)
		}
		if n := changes() - before; n != 0 {
			t.Errorf("%d changes recorded", n)
		}
	})

	t.Run("shared_things_need_manage_all", func(t *testing.T) {
		for _, p := range []string{sharedP + "/remove", sharedP + "/refresh", sharedP + "/switch", blP + "/default", blP + "/refresh", "/routing/import"} {
			sitetest.ExpectCode(t, boris.Post(p, url.Values{"selector": {"v2fly:anthropic"}}), 403)
		}
		sitetest.MustContain(t, h.Login.MustGet(sharedP), sharedP+`/refresh"`, sharedP+`/remove"`)
		sitetest.MustNotContain(t, boris.MustGet(sharedP), sharedP+`/refresh"`, sharedP+`/remove"`)
		sitetest.MustNotContain(t, boris.MustGet("/routing/services"), `href="/routing/services/add"`)
		h.Login.MustRedirect(sharedP+"/refresh", nil, "")
	})

	t.Run("connection_test_privacy", func(t *testing.T) {
		id := mustID(t)(h.Mod.Routers.StartTest(bg(), 0, annaW, routers.Connection{Host: "10.20.9.1", Port: 22, User: "proxier"}, "member:2"))
		p := "/routing/routers/tests/" + i64s(id)
		sitetest.ExpectCode(t, anna.Get(p, sitetest.HX), 200)
		sitetest.ExpectCode(t, boris.Get(p, sitetest.HX), 404)
		sitetest.ExpectCode(t, boris.Post(p+"/confirm", url.Values{"decision": {"trust"}}), 404)
	})
}
