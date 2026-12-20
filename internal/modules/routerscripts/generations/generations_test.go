package generations_test

import (
	"bytes"
	"context"
	"errors"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/crypto/ssh"
)

var (
	bg    = context.Background()
	check = rscriptstest.Check
)

func keyLine(t *testing.T, h *rscriptstest.Harness) string {
	t.Helper()
	line, _, err := h.App.SSH.PublicKey(bg)
	sitetest.Must(t, err)
	return line
}
func form(t *testing.T, h *rscriptstest.Harness, id int64) generations.View {
	t.Helper()
	return rscriptstest.Must(h.Mod.Generations.Form(bg, rscriptstest.Owner, id, 0, 0))(t)
}
func body(t *testing.T, h *rscriptstest.Harness, gid int64) string {
	t.Helper()
	return string(rscriptstest.Must(h.Mod.Generations.Body(bg, gid, access.All))(t))
}
func refused(t *testing.T, h *rscriptstest.Harness, id int64, f generations.Form) db.FieldErrors {
	t.Helper()
	_, err := h.Mod.Generations.Generate(bg, rscriptstest.Owner, id, f, events.MemberActor(1))
	var fe db.FieldErrors
	check(t, errors.As(err, &fe), "want FieldErrors, got %v", err)
	return fe
}
func realForm(t *testing.T, m *rscriptstest.Modules, id, sub int64, host string) generations.Form {
	t.Helper()
	f := form(t, m.Harness, id).Form
	f.RouterName, f.Router.Mode, f.Router.Host = "Parents", generations.RouterNew, host
	f.Link = generations.LinkChoice{Mode: generations.LinkCreate, SubscriptionID: sub}
	return f
}
func createURL(t *testing.T, h *rscriptstest.Harness, gid int64) (generations.FetchURL, string) {
	t.Helper()
	u, link, err := h.Mod.Generations.CreateFetchURL(bg, gid, access.All, events.MemberActor(1))
	sitetest.Must(t, err)
	tok, ok := strings.CutPrefix(link, "http://proxier.test/f/")
	check(t, ok, "URL %s", link)
	return u, tok
}
func fetch(h *rscriptstest.Harness, method, token, ua string) *httptest.ResponseRecorder {
	hdr := http.Header{}
	if ua != "" {
		hdr.Set("User-Agent", ua)
	}
	return h.Site.Do(sitetest.Req{Method: method, Path: "/f/" + token, Header: hdr, Addr: "198.51.100.4:51000"})
}

func TestFileNameFormAndLanNetHost(t *testing.T) {
	for router, want := range map[string]string{
		"Dacha": "fresh-router-Dacha-v4.rsc", "Дача 2": "fresh-router-2-v4.rsc",
		"!!!": "fresh-router-router-v4.rsc", "": "fresh-router-router-v4.rsc", "a  b--c.d_": "fresh-router-a-b-c.d_-v4.rsc",
	} {
		check(t, generations.FileName("fresh-router", router, 4) == want, "FileName(%q)", router)
	}
	h := rscriptstest.New(t)
	id := h.Script("fresh-router", paramstest.Annotated())
	v := form(t, h, id)
	_, hasSub := v.Form.Values["subUrl"]
	check(t, len(v.Parsed.Groups) == 8 && len(v.Parsed.Params) == 19 && v.Parsed.Groups[1].Heading == "interface names" &&
		v.Parsed.Groups[7].Items[0].Name() == "proxierKey" && v.Form.Values["lanNet"] == "10.20.1" && !hasSub &&
		v.Plan.Computed["vpnGateway"] == "192.168.89.2" && v.Plan.Host == "10.20.1.1" && v.Plan.HostAuto == "10.20.1.1" &&
		len(v.Locked) == 4 && v.Locked["proxierKey"] == "key" && v.Locked["subUrl"] == "link" &&
		v.Locked["vpnList"] == "router" && v.Locked["dohForwarder"] == "router" && v.LockedValues["proxierKey"] == keyLine(t, h), "form")
	f := v.Form
	f.Values["lanNet"] = "10.40.1"
	check(t, rscriptstest.Must(h.Mod.Generations.Check(bg, rscriptstest.Owner, id, f))(t).Plan.Host == "10.40.1.1", "host follows lanNet")
	f.Router.Host = "192.168.5.1"
	c := rscriptstest.Must(h.Mod.Generations.Check(bg, rscriptstest.Owner, id, f))(t)
	check(t, c.Plan.Host == "192.168.5.1" && c.Plan.HostAuto == "10.40.1.1", "typed host")
	f.Router.Host, f.Values["lanNet"] = "", "lan"
	c = rscriptstest.Must(h.Mod.Generations.Check(bg, rscriptstest.Owner, id, f))(t)
	other := h.Script("other", paramstest.Replace(paramstest.WithEnd(paramstest.Today()), `:local lanNet "10.20.1"`, `:local lanBase "10.20.1"`))
	vo := form(t, h, other)
	check(t, c.Plan.Host == "" && c.Plan.Errors["router.host"] == "generations.err.host" && vo.Plan.Host == "" && vo.Plan.Errors["router.host"] == "generations.err.host", "bad/no lanNet")
	np := rscriptstest.New(t, rscriptstest.NoPorts())
	npID := np.Script("fresh-router", paramstest.Annotated())
	v = form(t, np, npID)
	check(t, v.Form.Link.Mode == "" && v.Form.Router.Mode == "" && len(v.Locked) == 1 && v.Locked["proxierKey"] == "key", "no ports")
	gid := np.Generate(npID, "Dacha", func(f *generations.Form) {
		f.Values["vpnList"], f.Values["subUrl"] = "kids_list", "https://example.org/sub"
	})
	sitetest.MustContain(t, body(t, np, gid), `:local vpnList "kids_list"`, `:local subUrl "https://example.org/sub"`)
	sitetest.MustNotContain(t, np.Login.MustGet("/router-scripts/1/generate"), "Register for routing", "Create a link")
}

func TestGenerateLiteralsKeyVersionsAndSecrets(t *testing.T) {
	var log sitetest.SyncBuffer
	h, base := rscriptstest.New(t, rscriptstest.LogTo(&log)), paramstest.Annotate(paramstest.Annotated(), "image", "@secret")
	id := h.Script("fresh-router", base)
	gid := h.Generate(id, "Dacha", func(f *generations.Form) {
		f.Router.Mode, f.Link.Mode = generations.RouterNone, generations.LinkType
		f.Values["lanNet"], f.Values["image"], f.Values["proxierKey"] = "10.40.1", `a"b$c`, "ssh-ed25519 AAAAtyped"
	})
	al, bl := strings.Split(rscriptstest.Must(h.Mod.Scripts.Version(bg, id, 1))(t).Body, "\n"), strings.Split(body(t, h, gid), "\n")
	var diff []string
	for i := range al {
		if al[i] != bl[i] {
			diff = append(diff, bl[i])
		}
	}
	f := form(t, h, id).Form
	f.RouterName, f.Router.Mode, f.Link.Mode, f.Values["image"] = "Bad", generations.RouterNone, generations.LinkType, "a\nb"
	check(t, len(diff) == 3 && diff[0] == `:local lanNet "10.40.1"` && diff[1] == `:local image "a\"b\$c"` && diff[2] == `:local proxierKey "`+keyLine(t, h)+`"` &&
		refused(t, h, id, f)["param.image"] == "params.err.control" && h.Count(`SELECT count(*) FROM rscripts_generations`) == 1, "literals/control")
	sitetest.Must(t, h.App.SSH.Regenerate(bg, "admin"))
	g := rscriptstest.Must(h.Mod.Generations.Get(bg, gid, access.All))(t)
	check(t, g.KeyChanged && g.HasKey, "key changed")
	sitetest.MustContain(t, html.UnescapeString(h.Login.MustGet("/router-scripts/generations/1")), "Proxier's SSH key changed after this generation")
	gid2 := h.Generate(id, "Secret", func(f *generations.Form) {
		f.Values["image"], f.Link = "s3cr3t-image-value", generations.LinkChoice{Mode: generations.LinkCreate, SubscriptionID: 1}
	})
	l := rscriptstest.Must(h.Links().Link(bg, rscriptstest.Must(h.Mod.Generations.Get(bg, gid2, access.All))(t).LinkID, access.All))(t)
	pages := h.Login.MustGet("/router-scripts/generations/2") + h.Login.MustGet("/router-scripts/generations/2/changes")
	h.Login.MustGet("/router-scripts/generations/2/download")
	for _, sec := range []string{"s3cr3t-image-value", l.URL} {
		for _, q := range []string{
			`SELECT count(*) FROM rscripts_generations WHERE instr(vals || changed || router_name || file_name || link_name || key_fingerprint, ?) > 0`,
			`SELECT count(*) FROM events WHERE instr(payload, ?) > 0`, `SELECT count(*) FROM jobs WHERE instr(payload, ?) > 0`,
		} {
			check(t, h.Count(q, sec) == 0, "leaked in %s", q)
		}
		sitetest.MustNotContain(t, log.String()+pages, sec)
		sitetest.MustContain(t, body(t, h, gid2), sec)
	}
	for _, tz := range []string{"Europe/Berlin", "Europe/Paris", "Europe/Rome"} {
		h.Publish(id, bytes.Replace(base, []byte("Europe/Moscow"), []byte(tz), 1))
	}
	sitetest.Must(t, h.Mod.Scripts.MakeCurrent(bg, id, 3, "admin"))
	v := form(t, h, id)
	check(t, v.Form.Version == 3 && v.Form.Values["timeZone"] == "Europe/Paris" && rscriptstest.Must(h.Mod.Generations.Form(bg, rscriptstest.Owner, id, 4, 0))(t).Form.Version == 4, "versions")
	sitetest.Must(t, h.Mod.Scripts.Archive(bg, id, true, "admin"))
	_, e1 := h.Mod.Generations.Form(bg, rscriptstest.Owner, id, 0, 0)
	_, e2 := h.Mod.Generations.Generate(bg, rscriptstest.Owner, id, f, "admin")
	check(t, errors.Is(e1, generations.ErrCantGenerate) && errors.Is(e1, scripts.ErrArchived) && errors.Is(e2, scripts.ErrArchived), "archived")
}

func TestGenerateWithRealModulesAndRollback(t *testing.T) {
	m := rscriptstest.WithModules(t)
	b := paramstest.Replace(paramstest.Replace(paramstest.Annotate(paramstest.Annotate(paramstest.Annotated(), "wanIface", "@required"), "image", "@secret"),
		`:local vpnList "to_vpn_list"`, `:local vpnList "my_list"`), `:local dohForwarder "vpn-doh"`, `:local dohForwarder "my-doh"`)
	id, fam := m.Script("fresh-router", b), m.Subscription("Family")
	linkCount := func() int { rows, _ := m.Subs.Links.List(bg, access.All, links.Filter{State: "all"}); return len(rows) }
	routerCount := func() int { rows, _ := m.Routing.Routers.List(bg, access.All); return len(rows) }
	f := realForm(t, m, id, fam, "10.20.3.1")
	f.Values["wanIface"] = "  "
	check(t, refused(t, m.Harness, id, f)["param.wanIface"] == "params.err.required" && linkCount() == 0 && routerCount() == 0 && m.Count(`SELECT count(*) FROM rscripts_generations`) == 0 &&
		len(m.Events("link.created"))+len(m.Events("routing.router_added"))+len(m.Events("routerscript.generated")) == 0, "required")
	m.Link("Router — Parents", fam)
	f = realForm(t, m, id, fam, "http://10.20.3.1")
	fe := refused(t, m.Harness, id, f)
	check(t, fe["link.name"] == "generations.err.link_taken" && fe["router.host"] == "routers.err.host" &&
		len(m.Events("link.created")) == 1 && len(m.Events("routing.router_added"))+len(m.Events("routerscript.generated")) == 0, "both refusals")
	f.Link.Name = "Router — Parents 2"
	fe = refused(t, m.Harness, id, f)
	check(t, len(fe) == 1 && fe["router.host"] == "routers.err.host" && linkCount() == 1 && routerCount() == 0 &&
		len(m.Events("link.created")) == 1 && len(m.Events("routing.router_added"))+len(m.Events("routerscript.generated")) == 0, "rollback")
	f = realForm(t, m, id, fam, "10.20.3.1")
	f.Link.Name, f.Values["vpnList"], f.Values["image"], f.Values["lanNet"] = "Router — Parents 2", "typed_list", "registry.example/mihomo:1", "10.20.3"
	gid := rscriptstest.Must(m.Mod.Generations.Generate(bg, rscriptstest.Owner, id, f, events.MemberActor(1)))(t)
	g := rscriptstest.Must(m.Mod.Generations.Get(bg, gid, access.All))(t)
	lc, ra, ge := m.Events("link.created"), m.Events("routing.router_added"), m.Events("routerscript.generated")
	check(t, g.LinkCreated && g.RouterRegistered && g.Router != nil && g.Router.State == "awaiting" && g.Link != nil && g.Link.Name == "Router — Parents 2" &&
		len(lc) == 2 && lc[1].Actor == events.MemberActor(1) && len(ra) == 1 && ra[0].Actor == events.MemberActor(1) && ra[0].Payload["by"] == "routerscripts" &&
		len(ge) == 1 && ge[0].Actor == events.MemberActor(1) && ge[0].Subject == generations.Subject(gid) &&
		ge[0].Payload["script"] == "fresh-router" && ge[0].Payload["router"] == "Parents" && ge[0].Payload["link"] == "Router — Parents 2" &&
		ge[0].Payload["link_created"] == true && ge[0].Payload["registered"] == true, "generated")
	sitetest.MustContain(t, body(t, m.Harness, gid), `:local subUrl "`+m.Subs.Links.URL(rscriptstest.Must(m.Subs.Links.Token(bg, g.LinkID, access.All))(t))+`"`, `:local vpnList "to_vpn_list"`, `:local dohForwarder "vpn-doh"`)
	again := rscriptstest.Must(m.Mod.Generations.Form(bg, rscriptstest.Owner, id, 0, gid))(t)
	_, hasSecret := again.Form.Values["image"]
	gid2 := rscriptstest.Must(m.Mod.Generations.Generate(bg, rscriptstest.Owner, id, again.Form, events.MemberActor(1)))(t)
	g2, b2 := rscriptstest.Must(m.Mod.Generations.Get(bg, gid2, access.All))(t), body(t, m.Harness, gid2)
	check(t, !hasSecret && again.Kept["image"] && again.Form.RouterName == "Parents" && again.Form.Values["lanNet"] == "10.20.3" &&
		again.Form.Link.Mode == generations.LinkExisting && again.Form.Link.LinkID == g.LinkID &&
		again.Form.Router.Mode == generations.RouterExisting && again.Form.Router.RouterID == g.RouterID &&
		g2.LinkID == g.LinkID && g2.RouterID == g.RouterID && !g2.LinkCreated && !g2.RouterRegistered && g2.RouterName == "Parents" &&
		linkCount() == 2 && routerCount() == 1 && strings.Contains(b2, `:local image "registry.example/mihomo:1"`) && b2 == body(t, m.Harness, gid), "again")
	again.Form.Values["image"] = "registry.example/mihomo:2"
	sitetest.MustContain(t, body(t, m.Harness, rscriptstest.Must(m.Mod.Generations.Generate(bg, rscriptstest.Owner, id, again.Form, events.MemberActor(1)))(t)), `"registry.example/mihomo:2"`)
	sitetest.Must(t, m.Subs.Links.RegenerateToken(bg, g.LinkID, access.All, "admin"))
	g = rscriptstest.Must(m.Mod.Generations.Get(bg, gid, access.All))(t)
	check(t, g.LinkChanged && !g.LinkGone, "regen")
	sitetest.MustContain(t, html.UnescapeString(m.Login.MustGet("/router-scripts/generations/1")), "Router — Parents 2's URL changed after this generation")
	sitetest.Must(t, m.Subs.Links.Delete(bg, g.LinkID, access.All, "admin"))
	g = rscriptstest.Must(m.Mod.Generations.Get(bg, gid, access.All))(t)
	check(t, g.LinkChanged && g.LinkGone && g.Link == nil, "delete")
}

func TestFetchURLLifecycleServeAndConcurrency(t *testing.T) {
	type urlRow struct {
		State  string `db:"state"`
		Token  []byte `db:"token"`
		Lookup []byte `db:"token_lookup"`
	}
	var log sitetest.SyncBuffer
	h := rscriptstest.New(t, rscriptstest.LogTo(&log))
	urlRows := func() (out []urlRow) {
		sitetest.Must(t, h.App.DB.R.Select(&out, `SELECT state, token, token_lookup FROM rscripts_fetch_urls ORDER BY id`))
		return out
	}
	gid := h.Generate(h.Script("fresh-router", paramstest.Annotated()), "Parents", func(f *generations.Form) { f.Router.Mode, f.Link.SubscriptionID = generations.RouterNone, 1 })
	u, tok1 := createURL(t, h, gid)
	rows := urlRows()
	cmd, imp := generations.Commands("http://proxier.test/f/"+tok1, "fresh-router")
	_, _, nfErr := h.Mod.Generations.CreateFetchURL(bg, 99, access.All, "admin")
	check(t, len(tok1) == 43 && u.State == generations.FetchWaiting && u.ExpiresAt.Equal(h.Now.Add(time.Hour)) && len(rows) == 1 &&
		!bytes.Contains(rows[0].Token, []byte(tok1)) && bytes.Equal(rows[0].Lookup, h.App.Vault.Lookup(tok1)) &&
		rscriptstest.Must(h.App.Vault.OpenString(rows[0].Token, "fetch_url:1:token"))(t) == tok1 &&
		cmd == `/tool fetch url="http://proxier.test/f/`+tok1+`" dst-path=fresh-router.rsc` && imp == "/import fresh-router.rsc" && nfErr == generations.ErrNotFound, "created/sealed/cmds")
	for _, bad := range []string{"short", tok1[:42], tok1[:42] + "!", tok1 + "A", strings.Repeat("ы", 43), strings.Repeat("A", 43)} {
		sitetest.ExpectCode(t, fetch(h, "GET", bad, ""), 404)
	}
	for _, m := range []string{"HEAD", "POST", "PUT", "DELETE"} {
		sitetest.ExpectCode(t, fetch(h, m, tok1, ""), 404)
	}
	page, reveal := h.Login.Get("/router-scripts/generations/1"), h.Login.Get("/router-scripts/generations/1/fetch-url/reveal")
	pb := page.Body.String()
	copies := strings.Count(pb, `data-copy="http://proxier.test/f/`+tok1) + strings.Count(pb, `data-copy="/tool fetch url=&#34;http://proxier.test/f/`+tok1)
	check(t, urlRows()[0].State == "waiting" && len(h.Events("routerscript.fetched")) == 0 && page.Header().Get("Cache-Control") == "no-store" &&
		strings.Count(pb, tok1) == 3 && copies == 3 && reveal.Header().Get("Cache-Control") == "no-store" &&
		strings.Contains(reveal.Body.String(), "<code>http://<wbr>proxier.test/<wbr>f/<wbr>"+tok1+"</code>"), "page/reveal")
	sitetest.MustNotContain(t, h.Login.MustGet("/router-scripts/generations/1/fetch-url/reveal?hide=1"), "<code>http://<wbr>proxier.test/<wbr>f/<wbr>"+tok1)
	res := fetch(h, "GET", tok1, "Mikrotik/7.24.5 Fetch")
	sitetest.ExpectCode(t, fetch(h, "GET", tok1, ""), 404)
	u1, fev := urlRows()[0], h.Events("routerscript.fetched")
	_, _, live1, _ := h.Mod.Generations.Live(bg, gid)
	sitetest.Must(t, h.App.Notify.AddChannel(rscriptstest.StubChannel{}))
	allEv := h.Events("")
	sitetest.Must(t, h.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		for _, e := range allEv {
			if err := h.App.Notify.Subscriber().Handle(bg, tx, e); err != nil {
				return err
			}
		}
		return nil
	}))
	check(t, res.Code == 200 && res.Body.String() == h.Login.MustGet("/router-scripts/generations/1/download") &&
		res.Header().Get("Content-Disposition") == `attachment; filename="fresh-router-Parents-v1.rsc"` && res.Header().Get("Cache-Control") == "no-store" && res.Header().Get("Set-Cookie") == "" &&
		u1.State == "used" && u1.Token == nil && u1.Lookup == nil && !live1 && len(fev) == 1 && fev[0].Actor == "system" && fev[0].Subject == generations.Subject(gid) &&
		strings.Contains(log.String(), "/f/•••") && !strings.Contains(log.String(), tok1) &&
		h.Count(`SELECT count(*) FROM notifications WHERE event_id = ?`, fev[0].ID) == 1 && h.Count(`SELECT count(*) FROM notifications WHERE instr(message, ?) > 0`, tok1) == 0 &&
		h.Count(`SELECT count(*) FROM events WHERE instr(payload, ?) > 0`, tok1)+h.Count(`SELECT count(*) FROM jobs WHERE instr(coalesce(payload,''), ?) > 0`, tok1) == 0, "serve/log")
	_, tokLong := createURL(t, h, gid)
	sitetest.ExpectCode(t, fetch(h, "GET", tokLong, strings.Repeat("ж", 300)), 200)
	check(t, len([]rune(h.Events("routerscript.fetched")[1].Payload["user_agent"].(string))) == 256, "ua truncate")
	_, tokRace := createURL(t, h, gid)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i] = fetch(h, "GET", tokRace, "").Code }()
	}
	wg.Wait()
	check(t, codes[0]+codes[1] == 200+404 && len(h.Events("routerscript.fetched")) == 3, "race")
	_, tokA := createURL(t, h, gid)
	h.Advance(10 * time.Minute)
	_, tokB := createURL(t, h, gid)
	rows = urlRows()
	r, ev := rows[len(rows)-2], h.Events("routerscript.fetch_url_created")
	sitetest.ExpectCode(t, fetch(h, "GET", tokA, ""), 404)
	h.Advance(59 * time.Minute)
	check(t, r.State == "replaced" && r.Token == nil && r.Lookup == nil && ev[len(ev)-1].Payload["replaced"] == true && rscriptstest.Must(h.Mod.Generations.Expire(bg, "job:1"))(t) == 0, "replace/within-hour")
	h.Advance(time.Minute)
	sitetest.ExpectCode(t, fetch(h, "GET", tokB, ""), 404)
	preScan := urlRows()
	check(t, preScan[len(preScan)-1].State == "waiting" && len(h.Events("routerscript.fetched")) == 3, "pre-scan expired")
	check(t, rscriptstest.Must(h.Mod.Generations.Expire(bg, "job:2"))(t) == 1 && len(h.Events("routerscript.fetch_url_expired")) == 1 &&
		h.Events("routerscript.fetch_url_expired")[0].Actor == "job:2" && rscriptstest.Must(h.Mod.Generations.Expire(bg, "job:3"))(t) == 0, "expire")
	postScan := urlRows()
	expRow := postScan[len(postScan)-1]
	check(t, expRow.State == "expired" && expRow.Token == nil && expRow.Lookup == nil, "expired token erased")
	sitetest.Must(t, h.Mod.Scripts.Archive(bg, 1, true, "admin"))
	uOld, _ := createURL(t, h, gid)
	h.Advance(time.Hour + time.Minute)
	_, _, live, _ := h.Mod.Generations.Live(bg, gid)
	createURL(t, h, gid)
	rows, exp, ev, types, sch := urlRows(), h.Events("routerscript.fetch_url_expired"), h.Events("routerscript.fetch_url_created"), h.Mod.JobTypes(), h.Mod.Schedules()
	oldR, newR := rows[len(rows)-2], rows[len(rows)-1]
	check(t, !live && oldR.State == "expired" && oldR.Token == nil && oldR.Lookup == nil && newR.State == "waiting" &&
		len(exp) == 2 && exp[1].Subject == generations.Subject(gid) && exp[1].Payload["expired"] == uOld.ExpiresAt.UTC().Format(db.TimeLayout) &&
		ev[len(ev)-1].Payload["replaced"] == false && len(types) == 2 && types[0].Name == generations.JobFetchURLs && types[0].Quiet && len(sch) == 2 && sch[0].Every == 5*time.Minute, "post-expire/jobs")
}

func TestOwnershipHandoverAndRouterSetUpEndToEnd(t *testing.T) {
	ownAll := access.Grant{}.With(access.RouterScripts, access.LevelOwn).With(access.Subscriptions, access.LevelOwn).With(access.Routing, access.LevelOwn)
	m := rscriptstest.WithModules(t)
	id := m.Script("fresh-router", paramstest.Annotated())
	anna, bob := m.Site.Join("anna", ownAll, ""), m.Site.Join("bob", ownAll, "")
	annaW, bobW := access.Who{Member: 2, Grant: ownAll}, access.Who{Member: 3, Grant: ownAll}
	annaSub, bobSub := m.SubscriptionOf(2, "Anna home"), m.SubscriptionOf(3, "Bob home")
	genAs := func(w access.Who, sub int64) (int64, error) {
		f := rscriptstest.Must(m.Mod.Generations.Form(bg, w, id, 0, 0))(t).Form
		f.RouterName, f.Router.Mode, f.Link = "Parents "+strconv.FormatInt(w.Member, 10), generations.RouterNone, generations.LinkChoice{Mode: generations.LinkCreate, SubscriptionID: sub}
		return m.Mod.Generations.Generate(bg, w, id, f, events.MemberActor(w.Member))
	}
	page := anna.MustGet("/router-scripts/1/generate")
	sitetest.MustContain(t, page, "Anna home")
	sitetest.MustNotContain(t, page, "Bob home")
	_, err := genAs(annaW, bobSub)
	check(t, errors.As(err, new(db.FieldErrors)) && len(m.Events("link.created")) == 0, "cross-member sub")
	gid, bobGen := rscriptstest.Must(genAs(annaW, annaSub))(t), rscriptstest.Must(genAs(bobW, bobSub))(t)
	g := rscriptstest.Must(m.Mod.Generations.Get(bg, gid, access.Owner(2)))(t)
	check(t, g.OwnerID == 2 && rscriptstest.Must(m.Subs.Links.Get(bg, g.LinkID, access.Owner(2)))(t).OwnerID == 2, "owners")
	gp := "/router-scripts/generations/" + strconv.FormatInt(gid, 10)
	for _, p := range []string{gp, gp + "/download", gp + "/changes"} {
		sitetest.ExpectCode(t, bob.Get(p), 404)
	}
	sitetest.ExpectCode(t, bob.Post(gp+"/fetch-url", nil), 404)
	sitetest.ExpectCode(t, anna.Get("/router-scripts/1/generate?from="+strconv.FormatInt(bobGen, 10)), 404)
	sp := anna.MustGet("/router-scripts/1")
	sitetest.MustContain(t, sp, "Parents 2")
	sitetest.MustNotContain(t, sp, "Parents 3")
	viewer := m.Site.Join("vera", access.PresetViewer.Grant(), "")
	sitetest.MustNotContain(t, viewer.MustGet(gp), `data-action="rs.fetch_create"`, `data-action="rs.gen_again"`)
	sitetest.ExpectCode(t, viewer.Post(gp+"/fetch-url", nil), 403)
	check(t, len(m.Events("routerscript.fetch_url_created")) == 0 && m.Count(`SELECT count(*) FROM rscripts_fetch_urls`) == 0, "403 fetch url")
	sitetest.MustContain(t, anna.MustGet(gp), `data-action="rs.fetch_create"`)
	owner, ok, err := m.Mod.Owner(bg, generations.Subject(gid))
	_, scOk, _ := m.Mod.Owner(bg, events.IntSubject("router_script", id))
	check(t, err == nil && ok && owner == 2 && !scOk, "owner before")
	rscriptstest.Must(m.App.Auth.RemoveMember(bg, 1, 2))(t)
	removed, handover := rscriptstest.Must(events.List(bg, m.App.DB.R, events.Filter{Type: "member.removed"}))(t), m.Mod.Subscribers()[0]
	for range 2 {
		sitetest.Must(t, m.App.DB.Write(bg, func(tx *sqlx.Tx) error { return handover.Handle(bg, tx, removed[0]) }))
	}
	ev := m.Events("routerscript.handed_over")
	owner, ok, _ = m.Mod.Owner(bg, generations.Subject(gid))
	check(t, len(ev) == 1 && ev[0].Payload["generations"] == float64(1) && ev[0].Payload["from"] == "anna" && ok && owner == 1, "handover")
	m2 := rscriptstest.WithModules(t)
	m2.StartJobs()
	m2.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	sitetest.Must(t, m2.Routing.Lists.Add(bg, rscriptstest.Must(m2.Routing.Lists.Default(bg))(t).ID, access.All, []int64{rscriptstest.Must(m2.Routing.Services.Add(bg, "v2fly:openai", "admin"))(t)}, "admin"))
	line := keyLine(t, m2.Harness)
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	sitetest.Must(t, err)
	r := routerostest.New(t, key)
	host, portStr, err := net.SplitHostPort(r.Addr)
	sitetest.Must(t, err)
	scID := m2.Script("fresh-router", paramstest.Annotated())
	f := realForm(t, m2, scID, m2.Subscription("Family"), host)
	f.Router.Port, _ = strconv.Atoi(portStr)
	egid := rscriptstest.Must(m2.Mod.Generations.Generate(bg, rscriptstest.Owner, scID, f, events.MemberActor(1)))(t)
	eg := rscriptstest.Must(m2.Mod.Generations.Get(bg, egid, access.All))(t)
	check(t, eg.Router != nil && eg.Router.State == "awaiting" && eg.Link != nil, "e2e generated")
	_, link, err := m2.Mod.Generations.CreateFetchURL(bg, egid, access.All, events.MemberActor(1))
	sitetest.Must(t, err)
	req := sitetest.Req{Path: strings.TrimPrefix(link, "http://proxier.test"), Header: http.Header{"User-Agent": {"Mikrotik/7.24.5 Fetch"}}, Addr: "198.51.100.4:51000"}
	res := m2.Site.Do(req)
	sitetest.ExpectCode(t, res, 200)
	sitetest.MustContain(t, res.Body.String(), `:local subUrl "`+m2.Subs.Links.URL(rscriptstest.Must(m2.Subs.Links.Token(bg, eg.LinkID, access.All))(t))+`"`, `:local vpnList "to_vpn_list"`, `:local dohForwarder "vpn-doh"`, `:local proxierKey "`+line+`"`)
	sitetest.ExpectCode(t, m2.Site.Do(req), 404)
	m2.RunSchedule(routers.JobProbeRound)
	m2.Drain()
	rt, k := rscriptstest.Must(m2.Routing.Routers.Get(bg, eg.RouterID, access.All))(t), rscriptstest.Must(m2.App.SSH.KnownHost(bg, r.Addr))(t)
	check(t, rt.State == routers.StateActive && rt.Connected() && k.Subject == routers.RouterSubject(eg.RouterID) && len(m2.Events("routing.router_connected")) == 1 && len(r.Names("openai")) == 2, "e2e synced")
	gp2 := m2.Login.MustGet("/router-scripts/generations/1")
	sitetest.MustContain(t, gp2, "fetched at 15:00 from 198.51.100.4 · Mikrotik/7.24.5 Fetch", "connected at 15:00 · synced at 15:00", "used at 15:00")
	sitetest.MustNotContain(t, gp2, `hx-trigger="every 10s"`)
}
