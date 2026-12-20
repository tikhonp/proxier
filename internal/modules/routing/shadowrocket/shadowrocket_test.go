package shadowrocket_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/httpx"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const (
	base    = "[General]\ndns-server = system\n\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\nFINAL,DIRECT\n"
	phoneUA = "Shadowrocket/2.2.62 CFNetwork/1568.100.1 Darwin/24.0.0"
)

var bg = context.Background()

func setup(t *testing.T, opts ...routingtest.Option) (*routingtest.Harness, int64) {
	t.Helper()
	h := routingtest.New(t, opts...)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.List("Main", h.Upstream("anthropic"))
	return h, routingtest.Must(h.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: base}, "admin"))(t)
}

func fetch(h *routingtest.Harness, method, path string) *httptest.ResponseRecorder {
	return h.Do(sitetest.Req{Method: method, Path: path, Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {phoneUA}}})
}

func pathOf(t *testing.T, h *routingtest.Harness, id int64) string {
	t.Helper()
	return strings.TrimPrefix(routingtest.Must(h.Mod.Shadowrocket.URL(bg, id, access.All))(t), "http://proxier.test")
}

func TestConfigCRUDVersionsAndOwnership(t *testing.T) {
	t.Run("create validation edit versions and delete", func(t *testing.T) {
		h, id := setup(t)
		sr := h.Mod.Shadowrocket
		c, err := sr.Get(bg, id, access.All)
		h.Check(err == nil && c.Name == "iphone" && c.List == "Main" && c.Policy == "PROXY" && c.Enabled && c.Version == 1 && c.Rules == 2, "config: %+v %v", c, err)
		u, _ := sr.URL(bg, id, access.All)
		v1, err := sr.Version(bg, id, 1)
		ev := h.Events("routing.shadowrocket_created")
		h.Check(regexp.MustCompile(`^http://proxier\.test/r/[A-Za-z0-9_-]{43}/iphone\.conf$`).MatchString(u) && err == nil && v1.Content == base &&
			len(ev) == 1 && ev[0].Subject.String() == "shadowrocket:1" && ev[0].Payload["name"] == "iphone" && ev[0].Payload["list"] == "Main", "url=%q v1=%+v %v ev=%+v", u, v1, err, ev)
		for _, tc := range []struct{ raw, want string }{{" iPad ", "ipad"}, {"iPhone Mom", "iphone-mom"}} {
			nid, err := sr.Create(bg, routingtest.Owner, shadowrocket.New{Name: tc.raw, ListID: 1, Policy: "PROXY", Base: base}, "admin")
			got, _ := sr.Get(bg, nid, access.All)
			h.Check(err == nil && got.Name == tc.want, "%q -> %+v %v", tc.raw, got, err)
		}
		for _, tc := range []struct {
			n          shadowrocket.New
			field, key string
		}{
			{shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: base}, "name", "shadowrocket.err.name_taken"},
			{shadowrocket.New{Name: "Iphone Mom", ListID: 1, Policy: "PROXY", Base: base}, "name", "shadowrocket.err.name_taken"},
			{shadowrocket.New{Name: "мамин", ListID: 1, Policy: "PROXY", Base: base}, "name", "shadowrocket.err.name"},
			{shadowrocket.New{Name: "x", ListID: 1, Policy: "A,B", Base: base}, "policy", "shadowrocket.err.policy"},
			{shadowrocket.New{Name: "x", ListID: 1, Policy: " ", Base: base}, "policy", "shadowrocket.err.policy"},
			{shadowrocket.New{Name: "x", ListID: 1, Policy: "PROXY", Base: "[General]\n"}, "base", "shadowrocket.err.no_rule"},
			{shadowrocket.New{Name: "x", ListID: 9, Policy: "PROXY", Base: base}, "list", "shadowrocket.err.list"},
		} {
			_, err := sr.Create(bg, routingtest.Owner, tc.n, "admin")
			fe, ok := errors.AsType[store.FieldErrors](err)
			h.Check(ok && fe[tc.field] == tc.key, "%+v: %v", tc.n, err)
		}
		h.Check(len(h.Events("routing.shadowrocket_created")) == 3, "created events: %d", len(h.Events("routing.shadowrocket_created")))

		// Versions, restore, conflict
		for i, extra := range []string{"# two\n", "# three\n", "# four\n"} {
			n, ch, err := sr.SaveBase(bg, id, access.All, 0, base+extra, "", "admin")
			h.Check(err == nil && ch && n == i+2, "save %d: %d %v %v", i+2, n, ch, err)
		}
		n, err := sr.Restore(bg, id, access.All, 2, "admin")
		v5, _ := sr.Version(bg, id, 0)
		vs, _ := sr.Versions(bg, id)
		h.Check(err == nil && n == 5 && v5.Number == 5 && v5.Content == base+"# two\n" && v5.Note == "restored from v2" && len(vs) == 5 && vs[0].Number == 5 && vs[4].Number == 1, "restore/versions: %d %+v %+v %v", n, v5, vs, err)
		n2, ch2, err2 := sr.SaveBase(bg, id, access.All, 0, base+"# two\n", "again", "admin")
		_, _, errStale := sr.SaveBase(bg, id, access.All, 4, base+"# stale\n", "", "admin")
		_, _, errBad := sr.SaveBase(bg, id, access.All, 0, "[General]\n", "", "admin")
		h.Check(err2 == nil && !ch2 && n2 == 5 && errors.Is(errStale, shadowrocket.ErrBaseChanged) && errBad != nil, "save edges: %d/%v/%v stale=%v bad=%v", n2, ch2, err2, errStale, errBad)

		// Token regen, toggle, edit, delete
		old := pathOf(t, h, id)
		sitetest.ExpectCode(t, fetch(h, "GET", old), 200)
		sitetest.Must(t, sr.RegenerateToken(bg, id, access.All, "admin"))
		p := pathOf(t, h, id)
		h.Check(p != old && fetch(h, "GET", old).Code == 404 && fetch(h, "GET", p).Code == 200, "token regeneration failed")
		sitetest.Must(t, sr.SetEnabled(bg, id, access.All, false, "admin"))
		h.Check(fetch(h, "GET", p).Code == 404 && fetch(h, "HEAD", p).Code == 404, "disabled config served")
		_ = sr.SetEnabled(bg, id, access.All, false, "admin")
		sitetest.Must(t, sr.SetEnabled(bg, id, access.All, true, "admin"))
		sitetest.ExpectCode(t, fetch(h, "GET", p), 200)

		parents := h.List("Parents")
		ch, err := sr.Edit(bg, id, access.All, parents, "Proxy-Group-A", "admin")
		chNoop, errNoop := sr.Edit(bg, id, access.All, parents, " Proxy-Group-A ", "admin")
		body := fetch(h, "GET", p).Body.String()
		h.Check(err == nil && ch && errNoop == nil && !chNoop && strings.Contains(body, `routing list "Parents"`) && !strings.Contains(body, "anthropic.com"), "edit: %v/%v noop=%v/%v\n%s", ch, err, chNoop, errNoop, body)
		sitetest.Must(t, sr.Delete(bg, id, access.All, "admin"))
		_, err = sr.Get(bg, id, access.All)
		h.Check(fetch(h, "GET", p).Code == 404 && h.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) == 0 && len(h.Events("routing.shadowrocket_deleted")) == 1 && errors.Is(err, shadowrocket.ErrNotFound), "delete: %v", err)
	})

	t.Run("list delete moves configs and owner scoping", func(t *testing.T) {
		h, _ := setup(t)
		parents := h.List("Parents")
		ipad := routingtest.Must(h.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "ipad", ListID: parents, Policy: "PROXY", Base: base}, "admin"))(t)
		ts, err := h.Mod.Lists.Targets(bg, parents)
		h.Check(err == nil && len(ts) == 1 && ts[0].Kind == "shadowrocket" && ts[0].Name == "ipad", "targets: %+v %v", ts, err)
		sitetest.Must(t, h.Mod.Lists.Delete(bg, parents, 1, access.All, "admin"))
		c, err := h.Mod.Shadowrocket.Get(bg, ipad, access.All)
		h.Check(err == nil && c.ListID == 1 && c.List == "Main", "moved: %+v %v", c, err)

		anna := access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}
		_, err = h.Mod.Shadowrocket.Create(bg, anna, shadowrocket.New{Name: "anna", ListID: 1, Policy: "PROXY", Base: base}, "member:2")
		h.Check(err != nil, "created on another owner's list")
		aid := routingtest.Must(h.Mod.Shadowrocket.Create(bg, anna, shadowrocket.New{Name: "anna", ListID: h.ListOf(anna, "Anna list"), Policy: "PROXY", Base: base}, "member:2"))(t)
		ac, err := h.Mod.Shadowrocket.Get(bg, aid, anna.Scope(access.Routing))
		_, errOther := h.Mod.Shadowrocket.Get(bg, aid, access.Owner(3))
		h.Check(err == nil && ac.OwnerID == 2 && errors.Is(errOther, shadowrocket.ErrNotFound), "owner scoping: %+v %v other=%v", ac, err, errOther)
	})
}

func TestPublicServeAndTokenSecrecy(t *testing.T) {
	t.Run("public fetch HEAD UA truncation refresh and 404s", func(t *testing.T) {
		h, id := setup(t)
		p := pathOf(t, h, id)
		rec := fetch(h, "GET", p)
		want := "[General]\ndns-server = system\n\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\n\n" +
			"# Services from routing list \"Main\", by Proxier (2026-10-08 12:00 UTC)\n\n# anthropic\nDOMAIN-SUFFIX,anthropic.com,PROXY\nDOMAIN-SUFFIX,claude.ai,PROXY\nFINAL,DIRECT\n"
		out, _ := h.Mod.Shadowrocket.Output(bg, id, access.All)
		fs, _ := h.Mod.Shadowrocket.Fetches(bg, id, 0, 50)
		h.Check(rec.Code == 200 && rec.Header().Get("Content-Type") == "text/plain; charset=utf-8" &&
			strings.Contains(rec.Header().Get("Cache-Control"), "no-store") && len(rec.Result().Cookies()) == 0 &&
			rec.Body.String() == want && string(out) == want && len(fs) == 1 && fs[0].IP == "198.51.100.23", "GET/Output/Fetches: %d %v\n%s", rec.Code, fs, rec.Body.String())

		head := fetch(h, "HEAD", p)
		h.Check(head.Code == 200 && head.Body.Len() == 0 && h.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) == 1, "HEAD: %d len=%d", head.Code, head.Body.Len())
		h.Do(sitetest.Req{Method: "GET", Path: p, Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {strings.Repeat("ш", 300)}}})
		var ua string
		_ = h.App.DB.R.Get(&ua, `SELECT user_agent FROM routing_shadowrocket_fetches ORDER BY id DESC LIMIT 1`)
		h.Check(len([]rune(ua)) == 256 && h.Login.Get("/routing/shadowrocket/1").Code == 200 && h.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) == 2, "ua runes=%d", len([]rune(ua)))

		h.Advance(16*time.Hour + 5*time.Minute)
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nclaude.com\n")
		routingtest.Must(h.Mod.Refresh.Refresh(bg, 1, false, "admin"))(t)
		h.Advance(time.Minute)
		sitetest.MustContain(t, fetch(h, "GET", p).Body.String(), "DOMAIN-SUFFIX,claude.com,PROXY\n", "(2026-10-09 04:06 UTC)")

		token := strings.Split(p, "/")[2]
		plain := fetch(h, "GET", "/r/"+strings.Repeat("a", 43)+"/nothing.conf").Body.String()
		for _, path := range []string{"/r/" + strings.Repeat("A", 43) + "/iphone.conf", "/r/" + token + "/ipad.conf", "/r/" + token + "/iphone", "/r/short/iphone.conf", "/r/" + token[:30] + "!/iphone.conf", "/r/" + token} {
			r := fetch(h, "GET", path)
			h.Check(r.Code == 404 && r.Body.String() == plain, "%s: %d", path, r.Code)
		}
	})

	t.Run("token stays on its page", func(t *testing.T) {
		var log bytes.Buffer
		h, id := setup(t, routingtest.LogTo(&log))
		p := pathOf(t, h, id)
		token := strings.Split(p, "/")[2]
		fetch(h, "GET", p)
		fetch(h, "GET", "/r/"+token+"/wrong.conf")
		_ = h.Mod.Shadowrocket.RegenerateToken(bg, id, access.All, "admin")
		_ = h.Mod.Shadowrocket.SetEnabled(bg, id, access.All, false, "admin")
		var payloads []string
		_ = h.App.DB.R.Select(&payloads, `SELECT payload FROM events`)
		for _, pl := range payloads {
			h.Check(!strings.Contains(pl, token), "event holds token: %s", pl)
		}
		h.Check(!strings.Contains(log.String(), token) && strings.Contains(log.String(), "/r/•••/iphone.conf") && httpx.MaskPath(p) == "/r/•••/iphone.conf", "log masking wrong:\n%s", log.String())
		cur := strings.Split(pathOf(t, h, id), "/")[2]
		for _, page := range []string{"/routing/shadowrocket", "/routing/lists/1", "/routing/lists", "/activity"} {
			b := h.Login.MustGet(page)
			h.Check(!strings.Contains(b, token) && !strings.Contains(b, cur), "%s leaks token", page)
		}
		hits, _ := h.Mod.Search(bg, routingtest.Owner, "iph", 10)
		h.Check(len(hits) == 1 && hits[0].Href == "/routing/shadowrocket/1" && !strings.Contains(hits[0].Href+hits[0].Meta, cur), "search: %+v", hits)
		sitetest.MustContain(t, h.Login.MustGet("/routing/shadowrocket/1"), cur, "r/<wbr>••••••••••••••••/<wbr>iphone.conf")
	})
}
