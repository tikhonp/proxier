package generations_test

import (
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/crypto/ssh"
)

func TestOwnershipAndHandover(t *testing.T) {
	ownAll := access.Grant{}.With(access.RouterScripts, access.LevelOwn).With(access.Subscriptions, access.LevelOwn).With(access.Routing, access.LevelOwn)
	m := rscriptstest.WithModules(t)
	id := m.Script("fresh-router", paramstest.Annotated())
	anna, bob := m.Site.Join("anna", ownAll, ""), m.Site.Join("bob", ownAll, "")
	annaW, bobW := access.Who{Member: 2, Grant: ownAll}, access.Who{Member: 3, Grant: ownAll}
	annaSub, bobSub := m.SubscriptionOf(2, "Anna home"), m.SubscriptionOf(3, "Bob home")

	genAs := func(w access.Who, sub int64) (int64, error) {
		v, err := m.Mod.Generations.Form(bg, w, id, 0, 0)
		sitetest.Must(t, err)
		f := v.Form
		f.RouterName, f.Router.Mode = "Parents "+strconv.FormatInt(w.Member, 10), generations.RouterNone
		f.Link = generations.LinkChoice{Mode: generations.LinkCreate, SubscriptionID: sub}
		return m.Mod.Generations.Generate(bg, w, id, f, events.MemberActor(w.Member))
	}

	page := anna.MustGet("/router-scripts/1/generate")
	sitetest.MustContain(t, page, "Anna home")
	sitetest.MustNotContain(t, page, "Bob home")
	if _, err := genAs(annaW, bobSub); !errors.As(err, new(store.FieldErrors)) || len(m.Events("link.created")) != 0 {
		t.Fatalf("anna used bob's sub: %v", err)
	}
	gid, err := genAs(annaW, annaSub)
	sitetest.Must(t, err)
	bobGen, err := genAs(bobW, bobSub)
	sitetest.Must(t, err)

	g, err := m.Mod.Generations.Get(bg, gid, access.Owner(2))
	if err != nil || g.OwnerID != 2 {
		t.Fatalf("anna gen: %+v %v", g, err)
	}
	if l, err := m.Subs.Links.Get(bg, g.LinkID, access.Owner(2)); err != nil || l.OwnerID != 2 {
		t.Errorf("link owner: %+v %v", l, err)
	}
	gp := "/router-scripts/generations/" + strconv.FormatInt(gid, 10)
	for _, p := range []string{gp, gp + "/download", gp + "/changes"} {
		sitetest.ExpectCode(t, bob.Get(p), http.StatusNotFound)
	}
	sitetest.ExpectCode(t, bob.Post(gp+"/fetch-url", nil), http.StatusNotFound)
	sitetest.ExpectCode(t, anna.Get("/router-scripts/1/generate?from="+strconv.FormatInt(bobGen, 10)), http.StatusNotFound)
	sp := anna.MustGet("/router-scripts/1")
	sitetest.MustContain(t, sp, "Parents 2")
	sitetest.MustNotContain(t, sp, "Parents 3")

	viewer := m.Site.Join("vera", access.PresetViewer.Grant(), "")
	sitetest.MustNotContain(t, viewer.MustGet(gp), `data-action="rs.fetch_create"`, `data-action="rs.gen_again"`)
	sitetest.ExpectCode(t, viewer.Post(gp+"/fetch-url", nil), http.StatusForbidden)
	sitetest.MustContain(t, anna.MustGet(gp), `data-action="rs.fetch_create"`)

	if owner, ok, err := m.Mod.Owner(bg, generations.Subject(gid)); err != nil || !ok || owner != 2 {
		t.Fatalf("owner before removal: %d %v %v", owner, ok, err)
	}
	if _, ok, _ := m.Mod.Owner(bg, events.IntSubject("router_script", id)); ok {
		t.Error("script should not have an owner")
	}
	_, err = m.App.Auth.RemoveMember(bg, 1, 2)
	sitetest.Must(t, err)
	removed, err := events.List(bg, m.App.DB.R, events.Filter{Type: "member.removed"})
	sitetest.Must(t, err)
	handover := m.Mod.Subscribers()[0]
	for range 2 {
		sitetest.Must(t, m.App.DB.Write(bg, func(tx *sqlx.Tx) error { return handover.Handle(bg, tx, removed[0]) }))
	}
	if ev := m.Events("routerscript.handed_over"); len(ev) != 1 || ev[0].Payload["generations"] != float64(1) || ev[0].Payload["from"] != "anna" {
		t.Fatalf("handed_over: %+v", ev)
	}
	if owner, ok, _ := m.Mod.Owner(bg, generations.Subject(gid)); !ok || owner != 1 {
		t.Fatalf("owner after handover: %d %v", owner, ok)
	}
}

func TestRouterSetUpEndToEnd(t *testing.T) {
	m := rscriptstest.WithModules(t)
	m.StartJobs()
	m.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	sid, err := m.Routing.Services.Add(bg, "v2fly:openai", "admin")
	sitetest.Must(t, err)
	main, err := m.Routing.Lists.Default(bg)
	sitetest.Must(t, err)
	sitetest.Must(t, m.Routing.Lists.Add(bg, main.ID, access.All, []int64{sid}, "admin"))

	line := keyLine(t, m.Harness)
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	sitetest.Must(t, err)
	r := routerostest.New(t, key)
	host, portStr, err := net.SplitHostPort(r.Addr)
	sitetest.Must(t, err)

	id := m.Script("fresh-router", paramstest.Annotated())
	f := realForm(t, m, id, m.Subscription("Family"), host)
	f.Router.Port, _ = strconv.Atoi(portStr)
	gid, err := m.Mod.Generations.Generate(bg, rscriptstest.Owner, id, f, events.MemberActor(1))
	sitetest.Must(t, err)
	g, err := m.Mod.Generations.Get(bg, gid, access.All)
	sitetest.Must(t, err)
	if g.Router == nil || g.Router.State != "awaiting" || g.Link == nil {
		t.Fatalf("generated: %+v", g)
	}

	_, link, err := m.Mod.Generations.CreateFetchURL(bg, gid, access.All, events.MemberActor(1))
	sitetest.Must(t, err)
	req := sitetest.Req{Path: strings.TrimPrefix(link, "http://proxier.test"), Header: http.Header{"User-Agent": {"Mikrotik/7.24.5 Fetch"}}, Addr: "198.51.100.4:51000"}
	res := m.Site.Do(req)
	sitetest.ExpectCode(t, res, http.StatusOK)
	tok, _ := m.Subs.Links.Token(bg, g.LinkID, access.All)
	sitetest.MustContain(t, res.Body.String(), `:local subUrl "`+m.Subs.Links.URL(tok)+`"`, `:local vpnList "to_vpn_list"`, `:local dohForwarder "vpn-doh"`, `:local proxierKey "`+line+`"`)
	sitetest.ExpectCode(t, m.Site.Do(req), http.StatusNotFound)

	m.RunSchedule(routers.JobProbeRound)
	m.Drain()
	if rt, err := m.Routing.Routers.Get(bg, g.RouterID, access.All); err != nil || rt.State != routers.StateActive || !rt.Connected() {
		t.Fatalf("router: %+v %v", rt, err)
	}
	if k, err := m.App.SSH.KnownHost(bg, r.Addr); err != nil || k.Subject != routers.RouterSubject(g.RouterID) {
		t.Fatalf("known host: %+v %v", k, err)
	}
	if len(r.Names("openai")) != 2 {
		t.Fatalf("synced openai: %v", r.Names("openai"))
	}
	page := m.Login.MustGet("/router-scripts/generations/1")
	sitetest.MustContain(t, page, "fetched at 15:00 from 198.51.100.4 · Mikrotik/7.24.5 Fetch", "connected at 15:00 · synced at 15:00", "used at 15:00")
	sitetest.MustNotContain(t, page, `hx-trigger="every 10s"`)
}
