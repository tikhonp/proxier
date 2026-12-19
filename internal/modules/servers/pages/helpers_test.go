package pages_test

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	stdhtml "html"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"golang.org/x/net/html"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	bg        = context.Background()
	formIDRe  = regexp.MustCompile(`name="form_id" value="([0-9a-f]+)"`)
	dataCopy  = regexp.MustCompile(`data-copy="([^"]*)"`)
	revisionR = regexp.MustCompile(`id="ed-revision" value="(\d+)"`)
	tokenRe   = regexp.MustCompile(`pxa_[A-Za-z0-9_-]{43}`)
)

func sid(id int64) string          { return strconv.FormatInt(id, 10) }
func must(t testing.TB, err error) { t.Helper(); sitetest.Must(t, err) }
func code(t testing.TB, r *httptest.ResponseRecorder, want int) {
	t.Helper()
	sitetest.ExpectCode(t, r, want)
}
func has(t testing.TB, body string, wants ...string) {
	t.Helper()
	sitetest.MustContain(t, body, wants...)
}
func lacks(t testing.TB, body string, nots ...string) {
	t.Helper()
	sitetest.MustNotContain(t, body, nots...)
}
func page(t *testing.T, h *serverstest.Harness, p string) string {
	t.Helper()
	return h.Login.MustGet(p)
}
func js(v any) string                    { b, _ := json.Marshal(v); return string(b) }
func sqlInt(n int64) sql.NullInt64       { return sql.NullInt64{Int64: n, Valid: true} }
func sqlFloat(f float64) sql.NullFloat64 { return sql.NullFloat64{Float64: f, Valid: true} }

func execDB(t *testing.T, s *sitetest.Site, q string, args ...any) {
	t.Helper()
	_, err := s.App.DB.W.Exec(q, args...)
	must(t, err)
}

func writeDB(t *testing.T, h *serverstest.Harness, fn func(*sqlx.Tx) error) {
	t.Helper()
	must(t, h.App.DB.Write(bg, fn))
}

func provisioned(t *testing.T) (*serverstest.Harness, int64) {
	t.Helper()
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	id := h.Provisioned()
	if h.Server(id).State != "active" {
		t.Fatalf("not active: %s %s", h.Server(id).FailedStep, h.Server(id).FailedError)
	}
	return h, id
}

func newServerForm(h *serverstest.Harness, kv ...string) url.Values {
	f := h.Form()
	v := url.Values{
		"ip": {f.IP}, "ssh_port": {strconv.Itoa(f.SSHPort)}, "root_password": {f.RootPassword},
		"country": {h.Country}, "template": {sid(h.TemplateID)}, "version": {"1"}, "params_for": {sid(h.TemplateID) + ":1"},
	}
	for i := 0; i < len(kv); {
		if k, del := strings.CutPrefix(kv[i], "-"); del {
			v.Del(k)
			i++
		} else {
			v.Set(kv[i], kv[i+1])
			i += 2
		}
	}
	return v
}

func suggestIP(t *testing.T, h *serverstest.Harness, answer *string) {
	t.Helper()
	geo := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(*answer + "\n")) }))
	t.Cleanup(geo.Close)
	old := geoip.Client
	geoip.Client = geo.Client()
	t.Cleanup(func() { geoip.Client = old })
	must(t, h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.ip_country_url": geo.URL + "/{ip}"}))
}

func inRussian(t *testing.T, h *serverstest.Harness, path string) string {
	t.Helper()
	must(t, h.App.Auth.SetLanguage(bg, 1, "ru"))
	defer func() { _ = h.App.Auth.SetLanguage(bg, 1, "en") }()
	return page(t, h, path)
}

func fleet(t *testing.T) (h *serverstest.Harness, nl1, nl2, nl3, de1 int64) {
	t.Helper()
	h = serverstest.NewHarness(t, serverstest.StubProxy())
	nl1, nl2 = h.Provisioned(), h.AddServer("10.77.0.2")
	add := func(ip, cc string, stall bool) int64 {
		h.StallSmoke(stall)
		h.VPS.Unharden()
		f := h.Form()
		f.IP = ip
		if cc != "" {
			f.Country = cc
		}
		id := h.Create(f)
		h.Drain()
		h.StallSmoke(false)
		return id
	}
	de1, nl3 = add("10.77.0.4", "DE", false), add("10.77.0.3", "", true)
	for id, st := range map[int64]string{nl1: "active", nl2: "active", nl3: "failed", de1: "active"} {
		if got := h.Server(id).State; got != st {
			t.Fatalf("%s is %s, want %s", h.Server(id).Name, got, st)
		}
	}
	return
}

func insertSample(t *testing.T, h *serverstest.Harness, id int64, change func(*store.Sample)) {
	t.Helper()
	s := store.Sample{ServerID: id, At: db.At(time.Now()), Containers: "[]"}
	change(&s)
	writeDB(t, h, func(tx *sqlx.Tx) error { return store.InsertSample(bg, tx, s) })
}

func insertResult(t *testing.T, h *serverstest.Harness, id int64, r store.CheckResult) {
	t.Helper()
	r.ServerID = id
	if r.At.IsZero() {
		r.At = db.Now()
	}
	writeDB(t, h, func(tx *sqlx.Tx) error { return store.InsertCheckResult(bg, tx, r) })
}

func setHealth(t *testing.T, h *serverstest.Harness, id int64, state, reasonKey string, args map[string]any) {
	t.Helper()
	execDB(t, h.Site, `UPDATE servers_servers SET health = ?, health_since = ?, health_reason = ? WHERE id = ?`,
		state, db.At(time.Now().Add(-2*time.Hour)), js(map[string]any{"key": reasonKey, "args": args}), id)
}

func replace(path, from, to string) func(map[string][]byte) {
	return func(files map[string][]byte) {
		if !strings.Contains(string(files[path]), from) {
			panic("no " + from + " in " + path)
		}
		files[path] = []byte(strings.Replace(string(files[path]), from, to, 1))
	}
}

func both(fs ...func(map[string][]byte)) func(map[string][]byte) {
	return func(files map[string][]byte) {
		for _, f := range fs {
			f(files)
		}
	}
}

func zipOf(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for n, c := range entries {
		w, _ := zw.Create(n)
		_, _ = w.Write([]byte(c))
	}
	_ = zw.Close()
	return buf.Bytes()
}

func hasAttr(t *testing.T, body, tag, key, value, want string) bool {
	t.Helper()
	for z := html.NewTokenizer(strings.NewReader(body)); ; {
		switch z.Next() {
		case html.ErrorToken:
			t.Fatalf("missing %s with %s=%q", tag, key, value)
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			if tok.Data != tag {
				continue
			}
			attrs := map[string]string{}
			for _, a := range tok.Attr {
				attrs[a.Key] = a.Val
			}
			if attrs[key] == value {
				_, ok := attrs[want]
				return ok
			}
		}
	}
}

type tplEnv struct {
	T    *testing.T
	Site *sitetest.Site
	L    *sitetest.Login
	Svc  *templates.Service
}

func newTplEnv(t *testing.T) *tplEnv {
	t.Helper()
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	mod, _ := s.App.Module("servers")
	return &tplEnv{t, s, s.SignIn(""), mod.(*servers.Module).Templates}
}

func (e *tplEnv) create(slug string) int64 {
	e.T.Helper()
	id, err := e.Svc.Create(bg, "Stack "+slug, slug, "about "+slug, "admin")
	must(e.T, err)
	return id
}

func edForm(rev int, files map[string]string) url.Values {
	v := url.Values{"revision": {strconv.Itoa(rev)}, "active": {"manifest.yaml"}}
	for p, c := range files {
		v.Set("file["+p+"]", c)
	}
	return v
}

func (e *tplEnv) draftForm(id int64, change map[string]string) url.Values {
	e.T.Helper()
	d, err := e.Svc.Draft(bg, id)
	must(e.T, err)
	files := map[string]string{}
	for p, c := range d.Files {
		files[p] = string(c)
	}
	maps.Copy(files, change)
	return edForm(d.Revision, files)
}

func (e *tplEnv) publish(id int64, change map[string]string, notes string) int {
	e.T.Helper()
	d, _ := e.Svc.EditDraft(bg, id, "admin")
	files := maps.Clone(d.Files)
	for p, c := range change {
		files[p] = []byte(c)
	}
	rev, err := e.Svc.SaveDraft(bg, id, d.Revision, files, templates.ByMember, "admin")
	must(e.T, err)
	n, err := e.Svc.Publish(bg, id, rev, notes, true, "admin")
	must(e.T, err)
	return n
}

func idIn(t *testing.T, loc string) int64 {
	t.Helper()
	m := regexp.MustCompile(`^/templates/(\d+)`).FindStringSubmatch(loc)
	if m == nil {
		t.Fatalf("no template id in %q", loc)
	}
	var id int64
	_, _ = fmt.Sscan(m[1], &id)
	return id
}

func handOffEnv(t *testing.T) (*serverstest.Harness, string) {
	t.Helper()
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	tid := sid(h.TemplateID)
	page(t, h, "/templates/"+tid+"/edit")
	return h, tid
}

func handOffForm(h *serverstest.Harness, tid string) url.Values {
	h.T.Helper()
	m := formIDRe.FindStringSubmatch(page(h.T, h, "/templates/"+tid+"/agent"))
	if m == nil {
		h.T.Fatal("the form has no form_id")
	}
	return url.Values{"form_id": {m[1]}, "problem": {"nginx will not start"}, "agent": {"claude-code"}, "for": {"120"}, "report": {"1"}, "diff": {"1"}}
}

func handOff(h *serverstest.Harness, tid string) (string, string) {
	h.T.Helper()
	body := h.Login.MustPost("/templates/"+tid+"/agent", handOffForm(h, tid), 200)
	m := dataCopy.FindStringSubmatch(body)
	if m == nil {
		h.T.Fatal("no copy button")
	}
	token := tokenRe.FindString(stdhtml.UnescapeString(m[1]))
	if token == "" {
		h.T.Fatal("the copied prompt holds no token")
	}
	return token, body
}

func apiCall(h *serverstest.Harness, token, method, path string, hdr map[string]string, body []byte) *httptest.ResponseRecorder {
	h.T.Helper()
	hh := http.Header{"Authorization": {"Bearer " + token}}
	for k, v := range hdr {
		hh.Set(k, v)
	}
	r := sitetest.Req{Method: method, Path: "/agent/v1" + path, Header: hh}
	if body != nil {
		r.Body, r.ContentType = body, "application/octet-stream"
	}
	return h.Site.Do(r)
}
