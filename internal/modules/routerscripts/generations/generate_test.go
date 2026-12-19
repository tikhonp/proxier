package generations_test

import (
	"bytes"
	"context"
	"errors"
	"html"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func keyLine(t *testing.T, h *rscriptstest.Harness) string {
	t.Helper()
	line, _, err := h.App.SSH.PublicKey(bg)
	sitetest.Must(t, err)
	return line
}

func form(t *testing.T, h *rscriptstest.Harness, id int64) generations.View {
	t.Helper()
	v, err := h.Mod.Generations.Form(bg, rscriptstest.Owner, id, 0, 0)
	sitetest.Must(t, err)
	return v
}

func refused(t *testing.T, h *rscriptstest.Harness, id int64, f generations.Form) store.FieldErrors {
	t.Helper()
	_, err := h.Mod.Generations.Generate(bg, rscriptstest.Owner, id, f, events.MemberActor(1))
	var fe store.FieldErrors
	if !errors.As(err, &fe) {
		t.Fatalf("want FieldErrors, got %v", err)
	}
	return fe
}

func body(t *testing.T, h *rscriptstest.Harness, gid int64) string {
	t.Helper()
	b, err := h.Mod.Generations.Body(bg, gid, access.All)
	sitetest.Must(t, err)
	return string(b)
}

func realForm(t *testing.T, m *rscriptstest.Modules, id, sub int64, host string) generations.Form {
	t.Helper()
	f := form(t, m.Harness, id).Form
	f.RouterName, f.Router.Mode, f.Router.Host = "Parents", generations.RouterNew, host
	f.Link = generations.LinkChoice{Mode: generations.LinkCreate, SubscriptionID: sub}
	return f
}

func TestFileNameFormAndLanNetHost(t *testing.T) {
	for router, want := range map[string]string{
		"Dacha": "fresh-router-Dacha-v4.rsc", "Дача 2": "fresh-router-2-v4.rsc",
		"!!!": "fresh-router-router-v4.rsc", "": "fresh-router-router-v4.rsc", "a  b--c.d_": "fresh-router-a-b-c.d_-v4.rsc",
	} {
		if got := generations.FileName("fresh-router", router, 4); got != want {
			t.Errorf("FileName(%q) = %q, want %q", router, got, want)
		}
	}

	h := rscriptstest.New(t)
	id := h.Script("fresh-router", paramstest.Annotated())
	v := form(t, h, id)
	if len(v.Parsed.Groups) != 8 || len(v.Parsed.Params) != 19 || v.Parsed.Groups[1].Heading != "interface names" ||
		v.Parsed.Groups[7].Items[0].Name() != "proxierKey" || v.Form.Values["lanNet"] != "10.20.1" ||
		v.Plan.Computed["vpnGateway"] != "192.168.89.2" || v.Plan.Host != "10.20.1.1" || v.Plan.HostAuto != "10.20.1.1" {
		t.Fatalf("form: groups=%d params=%d host=%q", len(v.Parsed.Groups), len(v.Parsed.Params), v.Plan.Host)
	}
	if _, ok := v.Form.Values["subUrl"]; ok {
		t.Error("secret prefilled")
	}
	if len(v.Locked) != 4 || v.Locked["proxierKey"] != "key" || v.Locked["subUrl"] != "link" ||
		v.Locked["vpnList"] != "router" || v.Locked["dohForwarder"] != "router" || v.LockedValues["proxierKey"] != keyLine(t, h) {
		t.Errorf("locks: %+v", v.Locked)
	}

	f := v.Form
	f.Values["lanNet"] = "10.40.1"
	if c, err := h.Mod.Generations.Check(bg, rscriptstest.Owner, id, f); err != nil || c.Plan.Host != "10.40.1.1" {
		t.Fatalf("host follows lanNet: %q %v", c.Plan.Host, err)
	}
	f.Router.Host = "192.168.5.1"
	if c, _ := h.Mod.Generations.Check(bg, rscriptstest.Owner, id, f); c.Plan.Host != "192.168.5.1" || c.Plan.HostAuto != "10.40.1.1" {
		t.Fatalf("typed host wins: %q", c.Plan.Host)
	}
	f.Router.Host, f.Values["lanNet"] = "", "lan"
	if c, _ := h.Mod.Generations.Check(bg, rscriptstest.Owner, id, f); c.Plan.Host != "" || c.Plan.Errors["router.host"] != "generations.err.host" {
		t.Fatalf("bad lanNet: %q %+v", c.Plan.Host, c.Plan.Errors)
	}
	other := h.Script("other", paramstest.Replace(paramstest.WithEnd(paramstest.Today()), `:local lanNet "10.20.1"`, `:local lanBase "10.20.1"`))
	if v := form(t, h, other); v.Plan.Host != "" || v.Plan.Errors["router.host"] != "generations.err.host" {
		t.Fatalf("no lanNet: %+v", v.Plan.Errors)
	}

	np := rscriptstest.New(t, rscriptstest.NoPorts())
	npID := np.Script("fresh-router", paramstest.Annotated())
	v = form(t, np, npID)
	if v.Form.Link.Mode != "" || v.Form.Router.Mode != "" || len(v.Locked) != 1 || v.Locked["proxierKey"] != "key" {
		t.Fatalf("no ports form: %+v", v.Locked)
	}
	gid := np.Generate(npID, "Dacha", func(f *generations.Form) {
		f.Values["vpnList"], f.Values["subUrl"] = "kids_list", "https://example.org/sub"
	})
	sitetest.MustContain(t, body(t, np, gid), `:local vpnList "kids_list"`, `:local subUrl "https://example.org/sub"`)
	sitetest.MustNotContain(t, np.Login.MustGet("/router-scripts/1/generate"), "Register for routing", "Create a link")
}

func TestGenerateLiteralsKeyVersionsAndSecrets(t *testing.T) {
	var log sitetest.SyncBuffer
	h := rscriptstest.New(t, rscriptstest.LogTo(&log))
	base := paramstest.Annotate(paramstest.Annotated(), "image", "@secret")
	id := h.Script("fresh-router", base)

	gid := h.Generate(id, "Dacha", func(f *generations.Form) {
		f.Router.Mode, f.Link.Mode = generations.RouterNone, generations.LinkType
		f.Values["lanNet"], f.Values["image"], f.Values["proxierKey"] = "10.40.1", `a"b$c`, "ssh-ed25519 AAAAtyped"
	})
	ver, _ := h.Mod.Scripts.Version(bg, id, 1)
	al, bl := strings.Split(ver.Body, "\n"), strings.Split(body(t, h, gid), "\n")
	var diff []string
	for i := range al {
		if al[i] != bl[i] {
			diff = append(diff, bl[i])
		}
	}
	if len(diff) != 3 || diff[0] != `:local lanNet "10.40.1"` || diff[1] != `:local image "a\"b\$c"` || diff[2] != `:local proxierKey "`+keyLine(t, h)+`"` {
		t.Fatalf("differing lines: %q", diff)
	}
	f := form(t, h, id).Form
	f.RouterName, f.Router.Mode, f.Link.Mode, f.Values["image"] = "Bad", generations.RouterNone, generations.LinkType, "a\nb"
	if fe := refused(t, h, id, f); fe["param.image"] != "params.err.control" || h.Count(`SELECT count(*) FROM rscripts_generations`) != 1 {
		t.Fatalf("control char: %+v", fe)
	}

	sitetest.Must(t, h.App.SSH.Regenerate(bg, "admin"))
	if g, _ := h.Mod.Generations.Get(bg, gid, access.All); !g.KeyChanged || !g.HasKey {
		t.Fatalf("key changed: %+v", g)
	}
	sitetest.MustContain(t, html.UnescapeString(h.Login.MustGet("/router-scripts/generations/1")), "Proxier's SSH key changed after this generation")

	gid2 := h.Generate(id, "Secret", func(f *generations.Form) {
		f.Values["image"], f.Link = "s3cr3t-image-value", generations.LinkChoice{Mode: generations.LinkCreate, SubscriptionID: 1}
	})
	g2, _ := h.Mod.Generations.Get(bg, gid2, access.All)
	l, _ := h.Links().Link(bg, g2.LinkID, access.All)
	pages := h.Login.MustGet("/router-scripts/generations/2") + h.Login.MustGet("/router-scripts/generations/2/changes")
	h.Login.MustGet("/router-scripts/generations/2/download")
	for _, sec := range []string{"s3cr3t-image-value", l.URL} {
		for _, q := range []string{
			`SELECT count(*) FROM rscripts_generations WHERE instr(vals || changed || router_name || file_name || link_name || key_fingerprint, ?) > 0`,
			`SELECT count(*) FROM events WHERE instr(payload, ?) > 0`,
			`SELECT count(*) FROM jobs WHERE instr(payload, ?) > 0`,
		} {
			if h.Count(q, sec) != 0 {
				t.Errorf("%q found in %s", sec, q)
			}
		}
		sitetest.MustNotContain(t, log.String()+pages, sec)
		sitetest.MustContain(t, body(t, h, gid2), sec)
	}

	for _, tz := range []string{"Europe/Berlin", "Europe/Paris", "Europe/Rome"} {
		h.Publish(id, bytes.Replace(base, []byte("Europe/Moscow"), []byte(tz), 1))
	}
	sitetest.Must(t, h.Mod.Scripts.MakeCurrent(bg, id, 3, "admin"))
	if v := form(t, h, id); v.Form.Version != 3 || v.Form.Values["timeZone"] != "Europe/Paris" {
		t.Fatalf("current default: v%d %s", v.Form.Version, v.Form.Values["timeZone"])
	}
	if v, err := h.Mod.Generations.Form(bg, rscriptstest.Owner, id, 4, 0); err != nil || v.Form.Version != 4 {
		t.Fatalf("explicit v4: %v", err)
	}
	sitetest.Must(t, h.Mod.Scripts.Archive(bg, id, true, "admin"))
	if _, err := h.Mod.Generations.Form(bg, rscriptstest.Owner, id, 0, 0); !errors.Is(err, generations.ErrCantGenerate) || !errors.Is(err, scripts.ErrArchived) {
		t.Fatalf("archived form: %v", err)
	}
	if _, err := h.Mod.Generations.Generate(bg, rscriptstest.Owner, id, f, "admin"); !errors.Is(err, scripts.ErrArchived) {
		t.Fatalf("archived generate: %v", err)
	}
}

func TestGenerateWithRealModulesAndRollback(t *testing.T) {
	m := rscriptstest.WithModules(t)
	b := paramstest.Annotate(paramstest.Annotate(paramstest.Annotated(), "wanIface", "@required"), "image", "@secret")
	b = paramstest.Replace(paramstest.Replace(b, `:local vpnList "to_vpn_list"`, `:local vpnList "my_list"`), `:local dohForwarder "vpn-doh"`, `:local dohForwarder "my-doh"`)
	id, fam := m.Script("fresh-router", b), m.Subscription("Family")
	linkCount := func() int { rows, _ := m.Subs.Links.List(bg, access.All, links.Filter{State: "all"}); return len(rows) }
	routerCount := func() int { rows, _ := m.Routing.Routers.List(bg, access.All); return len(rows) }

	f := realForm(t, m, id, fam, "10.20.3.1")
	f.Values["wanIface"] = "  "
	if fe := refused(t, m.Harness, id, f); fe["param.wanIface"] != "params.err.required" || linkCount() != 0 || routerCount() != 0 || m.Count(`SELECT count(*) FROM rscripts_generations`) != 0 {
		t.Fatalf("required refusal: %+v", fe)
	}

	m.Link("Router — Parents", fam)
	f = realForm(t, m, id, fam, "http://10.20.3.1")
	if fe := refused(t, m.Harness, id, f); fe["link.name"] != "generations.err.link_taken" || fe["router.host"] != "routers.err.host" {
		t.Fatalf("both refusals: %+v", fe)
	}
	f.Link.Name = "Router — Parents 2"
	if fe := refused(t, m.Harness, id, f); len(fe) != 1 || fe["router.host"] != "routers.err.host" || linkCount() != 1 || routerCount() != 0 {
		t.Fatalf("router rollback: %+v links=%d", fe, linkCount())
	}

	f = realForm(t, m, id, fam, "10.20.3.1")
	f.Link.Name, f.Values["vpnList"], f.Values["image"], f.Values["lanNet"] = "Router — Parents 2", "typed_list", "registry.example/mihomo:1", "10.20.3"
	gid, err := m.Mod.Generations.Generate(bg, rscriptstest.Owner, id, f, events.MemberActor(1))
	sitetest.Must(t, err)
	g, err := m.Mod.Generations.Get(bg, gid, access.All)
	sitetest.Must(t, err)
	if !g.LinkCreated || !g.RouterRegistered || g.Router == nil || g.Router.State != "awaiting" || g.Link == nil || g.Link.Name != "Router — Parents 2" {
		t.Fatalf("generated: %+v", g)
	}
	tok, _ := m.Subs.Links.Token(bg, g.LinkID, access.All)
	sitetest.MustContain(t, body(t, m.Harness, gid), `:local subUrl "`+m.Subs.Links.URL(tok)+`"`, `:local vpnList "to_vpn_list"`, `:local dohForwarder "vpn-doh"`)

	again, err := m.Mod.Generations.Form(bg, rscriptstest.Owner, id, 0, gid)
	sitetest.Must(t, err)
	if again.Form.Link.Mode != generations.LinkExisting || again.Form.Router.Mode != generations.RouterExisting || !again.Kept["image"] {
		t.Fatalf("again form: %+v %+v", again.Form, again.Kept)
	}
	gid2, err := m.Mod.Generations.Generate(bg, rscriptstest.Owner, id, again.Form, events.MemberActor(1))
	sitetest.Must(t, err)
	if linkCount() != 2 || routerCount() != 1 || body(t, m.Harness, gid2) != body(t, m.Harness, gid) {
		t.Fatal("generate again created duplicates or changed file")
	}
	again.Form.Values["image"] = "registry.example/mihomo:2"
	gid3, err := m.Mod.Generations.Generate(bg, rscriptstest.Owner, id, again.Form, events.MemberActor(1))
	sitetest.Must(t, err)
	sitetest.MustContain(t, body(t, m.Harness, gid3), `"registry.example/mihomo:2"`)

	sitetest.Must(t, m.Subs.Links.RegenerateToken(bg, g.LinkID, access.All, "admin"))
	if g, _ = m.Mod.Generations.Get(bg, gid, access.All); !g.LinkChanged || g.LinkGone {
		t.Fatalf("after regen: %+v", g)
	}
	sitetest.MustContain(t, html.UnescapeString(m.Login.MustGet("/router-scripts/generations/1")), "Router — Parents 2's URL changed after this generation")
	sitetest.Must(t, m.Subs.Links.Delete(bg, g.LinkID, access.All, "admin"))
	if g, _ = m.Mod.Generations.Get(bg, gid, access.All); !g.LinkChanged || !g.LinkGone || g.Link != nil {
		t.Fatalf("after delete: %+v", g)
	}
}
