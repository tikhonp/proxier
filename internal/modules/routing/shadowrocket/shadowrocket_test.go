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
	id, err := h.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: base}, "admin")
	sitetest.Must(t, err)
	return h, id
}

func fetch(h *routingtest.Harness, method, path string) *httptest.ResponseRecorder {
	return h.Site.Do(sitetest.Req{Method: method, Path: path, Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {phoneUA}}})
}

func pathOf(t *testing.T, h *routingtest.Harness, id int64) string {
	t.Helper()
	u, err := h.Mod.Shadowrocket.URL(bg, id, access.All)
	sitetest.Must(t, err)
	return strings.TrimPrefix(u, "http://proxier.test")
}

func TestConfigCRUDVersionsAndOwnership(t *testing.T) {
	t.Run("create validation edit versions and delete", func(t *testing.T) {
		h, id := setup(t)
		sr := h.Mod.Shadowrocket
		if c, err := sr.Get(bg, id, access.All); err != nil || c.Name != "iphone" || c.List != "Main" || c.Policy != "PROXY" || !c.Enabled || c.Version != 1 || c.Rules != 2 {
			t.Fatalf("config: %+v %v", c, err)
		}
		if u, _ := sr.URL(bg, id, access.All); !regexp.MustCompile(`^http://proxier\.test/r/[A-Za-z0-9_-]{43}/iphone\.conf$`).MatchString(u) {
			t.Errorf("url %q", u)
		}
		if v, err := sr.Version(bg, id, 1); err != nil || v.Content != base {
			t.Errorf("v1: %+v %v", v, err)
		}
		for _, tc := range []struct{ raw, want string }{{" iPad ", "ipad"}, {"iPhone Mom", "iphone-mom"}} {
			nid, err := sr.Create(bg, routingtest.Owner, shadowrocket.New{Name: tc.raw, ListID: 1, Policy: "PROXY", Base: base}, "admin")
			if c, _ := sr.Get(bg, nid, access.All); err != nil || c.Name != tc.want {
				t.Errorf("%q -> %+v %v", tc.raw, c, err)
			}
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
			if fe, ok := errors.AsType[store.FieldErrors](func() error { _, err := sr.Create(bg, routingtest.Owner, tc.n, "admin"); return err }()); !ok || fe[tc.field] != tc.key {
				t.Errorf("%+v: %v", tc.n, fe)
			}
		}

		// Versions, restore, conflict
		for i, extra := range []string{"# two\n", "# three\n", "# four\n"} {
			if n, ch, err := sr.SaveBase(bg, id, access.All, 0, base+extra, "", "admin"); err != nil || !ch || n != i+2 {
				t.Fatalf("save %d: %d %v %v", i+2, n, ch, err)
			}
		}
		if n, err := sr.Restore(bg, id, access.All, 2, "admin"); err != nil || n != 5 {
			t.Fatalf("restore: %d %v", n, err)
		}
		if v, _ := sr.Version(bg, id, 0); v.Number != 5 || v.Content != base+"# two\n" || v.Note != "restored from v2" {
			t.Errorf("v5: %+v", v)
		}
		if vs, _ := sr.Versions(bg, id); len(vs) != 5 || vs[0].Number != 5 || vs[4].Number != 1 {
			t.Errorf("versions: %+v", vs)
		}
		if n, ch, err := sr.SaveBase(bg, id, access.All, 0, base+"# two\n", "again", "admin"); err != nil || ch || n != 5 {
			t.Errorf("unchanged: %d %v %v", n, ch, err)
		}
		if _, _, err := sr.SaveBase(bg, id, access.All, 4, base+"# stale\n", "", "admin"); !errors.Is(err, shadowrocket.ErrBaseChanged) {
			t.Errorf("stale save: %v", err)
		}
		if _, _, err := sr.SaveBase(bg, id, access.All, 0, "[General]\n", "", "admin"); err == nil {
			t.Error("invalid base accepted")
		}

		// Token regen, toggle, edit, delete
		old := pathOf(t, h, id)
		sitetest.ExpectCode(t, fetch(h, "GET", old), 200)
		sitetest.Must(t, sr.RegenerateToken(bg, id, access.All, "admin"))
		p := pathOf(t, h, id)
		if p == old || fetch(h, "GET", old).Code != 404 || fetch(h, "GET", p).Code != 200 {
			t.Fatal("token regeneration failed")
		}
		sitetest.Must(t, sr.SetEnabled(bg, id, access.All, false, "admin"))
		if fetch(h, "GET", p).Code != 404 || fetch(h, "HEAD", p).Code != 404 {
			t.Error("disabled config served")
		}
		_ = sr.SetEnabled(bg, id, access.All, false, "admin")
		sitetest.Must(t, sr.SetEnabled(bg, id, access.All, true, "admin"))
		sitetest.ExpectCode(t, fetch(h, "GET", p), 200)
		parents := h.List("Parents")
		if ch, err := sr.Edit(bg, id, access.All, parents, "Proxy-Group-A", "admin"); err != nil || !ch {
			t.Fatalf("edit: %v %v", ch, err)
		}
		if ch, err := sr.Edit(bg, id, access.All, parents, " Proxy-Group-A ", "admin"); err != nil || ch {
			t.Errorf("no-op edit: %v %v", ch, err)
		}
		if body := fetch(h, "GET", p).Body.String(); !strings.Contains(body, `routing list "Parents"`) || strings.Contains(body, "anthropic.com") {
			t.Errorf("after edit:\n%s", body)
		}
		sitetest.Must(t, sr.Delete(bg, id, access.All, "admin"))
		if fetch(h, "GET", p).Code != 404 || h.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) != 0 || len(h.Events("routing.shadowrocket_deleted")) != 1 {
			t.Error("delete incomplete")
		}
		if _, err := sr.Get(bg, id, access.All); !errors.Is(err, shadowrocket.ErrNotFound) {
			t.Errorf("get deleted: %v", err)
		}
	})

	t.Run("list delete moves configs and owner scoping", func(t *testing.T) {
		h, _ := setup(t)
		parents := h.List("Parents")
		ipad, err := h.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "ipad", ListID: parents, Policy: "PROXY", Base: base}, "admin")
		sitetest.Must(t, err)
		if ts, err := h.Mod.Lists.Targets(bg, parents); err != nil || len(ts) != 1 || ts[0].Kind != "shadowrocket" || ts[0].Name != "ipad" {
			t.Fatalf("targets: %+v %v", ts, err)
		}
		sitetest.Must(t, h.Mod.Lists.Delete(bg, parents, 1, access.All, "admin"))
		if c, err := h.Mod.Shadowrocket.Get(bg, ipad, access.All); err != nil || c.ListID != 1 || c.List != "Main" {
			t.Errorf("moved: %+v %v", c, err)
		}
		anna := access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}
		if _, err := h.Mod.Shadowrocket.Create(bg, anna, shadowrocket.New{Name: "anna", ListID: 1, Policy: "PROXY", Base: base}, "member:2"); err == nil {
			t.Fatal("created on another owner's list")
		}
		aid, err := h.Mod.Shadowrocket.Create(bg, anna, shadowrocket.New{Name: "anna", ListID: h.ListOf(anna, "Anna list"), Policy: "PROXY", Base: base}, "member:2")
		sitetest.Must(t, err)
		if c, err := h.Mod.Shadowrocket.Get(bg, aid, anna.Scope(access.Routing)); err != nil || c.OwnerID != 2 {
			t.Fatalf("anna config: %+v %v", c, err)
		}
		if _, err := h.Mod.Shadowrocket.Get(bg, aid, access.Owner(3)); !errors.Is(err, shadowrocket.ErrNotFound) {
			t.Fatalf("other member: %v", err)
		}
	})
}

func TestPublicServeAndTokenSecrecy(t *testing.T) {
	t.Run("public fetch HEAD UA truncation refresh and 404s", func(t *testing.T) {
		h, id := setup(t)
		p := pathOf(t, h, id)
		rec := fetch(h, "GET", p)
		want := "[General]\ndns-server = system\n\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\n\n" +
			"# Services from routing list \"Main\", by Proxier (2026-10-08 12:00 UTC)\n\n# anthropic\nDOMAIN-SUFFIX,anthropic.com,PROXY\nDOMAIN-SUFFIX,claude.ai,PROXY\nFINAL,DIRECT\n"
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
			!strings.Contains(rec.Header().Get("Cache-Control"), "no-store") || len(rec.Result().Cookies()) != 0 || rec.Body.String() != want {
			t.Fatalf("GET: %d %v\n%s", rec.Code, rec.Header(), rec.Body.String())
		}
		if out, _ := h.Mod.Shadowrocket.Output(bg, id, access.All); string(out) != want {
			t.Error("Output differs")
		}
		if fs, _ := h.Mod.Shadowrocket.Fetches(bg, id, 0, 50); len(fs) != 1 || fs[0].IP != "198.51.100.23" {
			t.Errorf("fetches: %+v", fs)
		}
		if rec := fetch(h, "HEAD", p); rec.Code != 200 || rec.Body.Len() != 0 || h.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) != 1 {
			t.Errorf("HEAD: %d len=%d", rec.Code, rec.Body.Len())
		}
		h.Site.Do(sitetest.Req{Method: "GET", Path: p, Addr: "198.51.100.23:5000", Header: http.Header{"User-Agent": {strings.Repeat("ш", 300)}}})
		var ua string
		_ = h.App.DB.R.Get(&ua, `SELECT user_agent FROM routing_shadowrocket_fetches ORDER BY id DESC LIMIT 1`)
		if len([]rune(ua)) != 256 || h.Login.Get("/routing/shadowrocket/1").Code != 200 || h.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`) != 2 {
			t.Errorf("ua runes=%d fetches=%d", len([]rune(ua)), h.Count(`SELECT count(*) FROM routing_shadowrocket_fetches`))
		}
		h.Advance(16*time.Hour + 5*time.Minute)
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nclaude.com\n")
		_, err := h.Mod.Refresh.Refresh(bg, 1, false, "admin")
		sitetest.Must(t, err)
		h.Advance(time.Minute)
		sitetest.MustContain(t, fetch(h, "GET", p).Body.String(), "DOMAIN-SUFFIX,claude.com,PROXY\n", "(2026-10-09 04:06 UTC)")

		token := strings.Split(p, "/")[2]
		plain := fetch(h, "GET", "/r/"+strings.Repeat("a", 43)+"/nothing.conf").Body.String()
		for _, path := range []string{"/r/" + strings.Repeat("A", 43) + "/iphone.conf", "/r/" + token + "/ipad.conf", "/r/" + token + "/iphone", "/r/short/iphone.conf", "/r/" + token[:30] + "!/iphone.conf", "/r/" + token} {
			if rec := fetch(h, "GET", path); rec.Code != 404 || rec.Body.String() != plain {
				t.Errorf("%s: %d", path, rec.Code)
			}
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
			if strings.Contains(pl, token) {
				t.Errorf("event holds token: %s", pl)
			}
		}
		if strings.Contains(log.String(), token) || !strings.Contains(log.String(), "/r/•••/iphone.conf") || httpx.MaskPath(p) != "/r/•••/iphone.conf" {
			t.Errorf("log masking wrong:\n%s", log.String())
		}
		cur := strings.Split(pathOf(t, h, id), "/")[2]
		for _, page := range []string{"/routing/shadowrocket", "/routing/lists/1", "/routing/lists", "/activity"} {
			if b := h.Login.MustGet(page); strings.Contains(b, token) || strings.Contains(b, cur) {
				t.Errorf("%s leaks token", page)
			}
		}
		if hits, _ := h.Mod.Search(bg, routingtest.Owner, "iph", 10); len(hits) != 1 || hits[0].Href != "/routing/shadowrocket/1" || strings.Contains(hits[0].Href+hits[0].Meta, cur) {
			t.Errorf("search: %+v", hits)
		}
		sitetest.MustContain(t, h.Login.MustGet("/routing/shadowrocket/1"), cur, "r/<wbr>••••••••••••••••/<wbr>iphone.conf")
	})
}
