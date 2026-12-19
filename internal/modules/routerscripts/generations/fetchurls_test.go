package generations_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func generated(t *testing.T, h *rscriptstest.Harness) int64 {
	t.Helper()
	return h.Generate(h.Script("fresh-router", paramstest.Annotated()), "Parents", func(f *generations.Form) {
		f.Router.Mode, f.Link.SubscriptionID = generations.RouterNone, 1
	})
}

func createURL(t *testing.T, h *rscriptstest.Harness, gid int64) (generations.FetchURL, string) {
	t.Helper()
	u, link, err := h.Mod.Generations.CreateFetchURL(bg, gid, access.All, events.MemberActor(1))
	sitetest.Must(t, err)
	tok, ok := strings.CutPrefix(link, "http://proxier.test/f/")
	if !ok {
		t.Fatalf("URL %s", link)
	}
	return u, tok
}

func fetch(h *rscriptstest.Harness, method, token, ua string) *httptest.ResponseRecorder {
	hdr := http.Header{}
	if ua != "" {
		hdr.Set("User-Agent", ua)
	}
	return h.Site.Do(sitetest.Req{Method: method, Path: "/f/" + token, Header: hdr, Addr: "198.51.100.4:51000"})
}

type urlRow struct {
	State  string `db:"state"`
	Token  []byte `db:"token"`
	Lookup []byte `db:"token_lookup"`
}

func urlRows(t *testing.T, h *rscriptstest.Harness) []urlRow {
	t.Helper()
	var out []urlRow
	sitetest.Must(t, h.App.DB.R.Select(&out, `SELECT state, token, token_lookup FROM rscripts_fetch_urls ORDER BY id`))
	return out
}

func TestFetchURLLifecycleAndScan(t *testing.T) {
	h := rscriptstest.New(t)
	gid := generated(t, h)
	u, tok1 := createURL(t, h, gid)
	if len(tok1) != 43 || u.State != generations.FetchWaiting || !u.ExpiresAt.Equal(h.Now.Add(time.Hour)) {
		t.Fatalf("created: %+v", u)
	}
	rows := urlRows(t, h)
	if len(rows) != 1 || bytes.Contains(rows[0].Token, []byte(tok1)) || !bytes.Equal(rows[0].Lookup, h.App.Vault.Lookup(tok1)) {
		t.Fatalf("stored: %+v", rows)
	}
	if opened, err := h.App.Vault.OpenString(rows[0].Token, "fetch_url:1:token"); err != nil || opened != tok1 {
		t.Fatalf("sealed: %v", err)
	}
	if cmd, imp := generations.Commands("http://proxier.test/f/"+tok1, "fresh-router"); cmd != `/tool fetch url="http://proxier.test/f/`+tok1+`" dst-path=fresh-router.rsc` || imp != "/import fresh-router.rsc" {
		t.Errorf("commands: %s / %s", cmd, imp)
	}
	if _, _, err := h.Mod.Generations.CreateFetchURL(bg, 99, access.All, "admin"); err != generations.ErrNotFound {
		t.Errorf("unknown generation: %v", err)
	}

	h.Advance(10 * time.Minute)
	_, tok2 := createURL(t, h, gid)
	rows = urlRows(t, h)
	if len(rows) != 2 || rows[0].State != "replaced" || rows[0].Token != nil || rows[0].Lookup != nil {
		t.Fatalf("replaced: %+v", rows)
	}
	sitetest.ExpectCode(t, fetch(h, "GET", tok1, ""), http.StatusNotFound)
	if ev := h.Events("routerscript.fetch_url_created"); len(ev) != 2 || ev[1].Payload["replaced"] != true {
		t.Fatalf("created events: %+v", ev)
	}

	h.Advance(59 * time.Minute)
	if n, err := h.Mod.Generations.Expire(bg, "job:1"); err != nil || n != 0 {
		t.Fatalf("within hour: %d %v", n, err)
	}
	h.Advance(time.Minute)
	sitetest.ExpectCode(t, fetch(h, "GET", tok2, ""), http.StatusNotFound)
	if n, err := h.Mod.Generations.Expire(bg, "job:2"); err != nil || n != 1 {
		t.Fatalf("expire scan: %d %v", n, err)
	}
	if ev := h.Events("routerscript.fetch_url_expired"); len(ev) != 1 || ev[0].Actor != "job:2" {
		t.Fatalf("expired event: %+v", ev)
	}
	if n, err := h.Mod.Generations.Expire(bg, "job:3"); err != nil || n != 0 {
		t.Fatalf("repeat scan: %d %v", n, err)
	}

	sitetest.Must(t, h.Mod.Scripts.Archive(bg, 1, true, "admin"))
	createURL(t, h, gid)
	h.Advance(time.Hour + time.Minute)
	if _, _, ok, _ := h.Mod.Generations.Live(bg, gid); ok {
		t.Fatal("expired URL still live")
	}
	createURL(t, h, gid)
	if ev := h.Events("routerscript.fetch_url_created"); ev[len(ev)-1].Payload["replaced"] != false {
		t.Errorf("expired-while-creating flagged replaced: %+v", ev[len(ev)-1])
	}
	if types, sch := h.Mod.JobTypes(), h.Mod.Schedules(); len(types) != 2 || types[0].Name != generations.JobFetchURLs || !types[0].Quiet || len(sch) != 2 || sch[0].Every != 5*time.Minute {
		t.Errorf("jobs/schedules: %+v %+v", types, sch)
	}
}

func TestFetchServeRefusalsConcurrencyAndTokenSafety(t *testing.T) {
	var log sitetest.SyncBuffer
	h := rscriptstest.New(t, rscriptstest.LogTo(&log))
	gid := generated(t, h)
	_, tok := createURL(t, h, gid)

	for _, bad := range []string{"short", tok[:42], tok[:42] + "!", tok + "A", strings.Repeat("ы", 43), strings.Repeat("A", 43)} {
		sitetest.ExpectCode(t, fetch(h, "GET", bad, ""), http.StatusNotFound)
	}
	for _, m := range []string{"HEAD", "POST", "PUT", "DELETE"} {
		sitetest.ExpectCode(t, fetch(h, m, tok, ""), http.StatusNotFound)
	}
	if rows := urlRows(t, h); rows[0].State != "waiting" || len(h.Events("routerscript.fetched")) != 0 {
		t.Fatalf("refused request spent URL: %+v", rows)
	}

	page := h.Login.Get("/router-scripts/generations/1")
	pb := page.Body.String()
	copies := strings.Count(pb, `data-copy="http://proxier.test/f/`+tok) + strings.Count(pb, `data-copy="/tool fetch url=&#34;http://proxier.test/f/`+tok)
	if page.Header().Get("Cache-Control") != "no-store" || strings.Count(pb, tok) != 3 || copies != 3 {
		t.Errorf("page cache/copies: %q %d/%d", page.Header().Get("Cache-Control"), strings.Count(pb, tok), copies)
	}
	reveal := h.Login.Get("/router-scripts/generations/1/fetch-url/reveal")
	if reveal.Header().Get("Cache-Control") != "no-store" || !strings.Contains(reveal.Body.String(), "<code>http://<wbr>proxier.test/<wbr>f/<wbr>"+tok+"</code>") {
		t.Fatalf("reveal: %q", reveal.Header().Get("Cache-Control"))
	}
	sitetest.MustNotContain(t, h.Login.MustGet("/router-scripts/generations/1/fetch-url/reveal?hide=1"), "<code>http://<wbr>proxier.test/<wbr>f/<wbr>"+tok)

	res := fetch(h, "GET", tok, "Mikrotik/7.24.5 Fetch")
	if res.Code != http.StatusOK || res.Body.String() != h.Login.MustGet("/router-scripts/generations/1/download") ||
		res.Header().Get("Content-Disposition") != `attachment; filename="fresh-router-Parents-v1.rsc"` || res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("Set-Cookie") != "" {
		t.Fatalf("serve: %d %v", res.Code, res.Header())
	}
	sitetest.ExpectCode(t, fetch(h, "GET", tok, ""), http.StatusNotFound)
	if l := log.String(); !strings.Contains(l, "/f/•••") || strings.Contains(l, tok) {
		t.Errorf("request log leaked token: %s", l)
	}
	if h.Count(`SELECT count(*) FROM events WHERE instr(payload, ?) > 0`, tok)+h.Count(`SELECT count(*) FROM jobs WHERE instr(coalesce(payload,''), ?) > 0`, tok) != 0 {
		t.Error("token stored in events/jobs")
	}

	_, tokLong := createURL(t, h, gid)
	sitetest.ExpectCode(t, fetch(h, "GET", tokLong, strings.Repeat("ж", 300)), http.StatusOK)
	if ev := h.Events("routerscript.fetched"); len([]rune(ev[1].Payload["user_agent"].(string))) != 256 {
		t.Error("user agent not truncated to 256 runes")
	}
	_, tokRace := createURL(t, h, gid)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i] = fetch(h, "GET", tokRace, "").Code }()
	}
	wg.Wait()
	if codes[0]+codes[1] != http.StatusOK+http.StatusNotFound || len(h.Events("routerscript.fetched")) != 3 {
		t.Fatalf("concurrent fetch codes=%v", codes)
	}
}
