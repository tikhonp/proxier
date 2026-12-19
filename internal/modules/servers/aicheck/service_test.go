package aicheck_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/aicheck"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixture struct {
	t                    *testing.T
	site                 *sitetest.Site
	m                    *servers.Module
	sub                  *subscriptions.Module
	id                   int64
	now                  time.Time
	mu                   sync.Mutex
	ips                  map[string]string
	traceFail            bool
	traceCalls, apiCalls int
	response             func(ip string) (int, string)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	m := servers.New()
	sub := subscriptions.New(subscriptions.Ports{Catalog: m.EndpointCatalog()})
	f := &fixture{t: t, m: m, sub: sub, now: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC), ips: map[string]string{"main": "8.8.8.8", "extra": "1.1.1.1"}}
	f.site = sitetest.New(t, sitetest.Options{Modules: []module.Module{m, sub}})
	m.AI.Now, sub.Now = func() time.Time { return f.now }, func() time.Time { return f.now }
	f.setting(conf.AIEnabled, "true")
	f.write(func(tx *sqlx.Tx) error {
		var err error
		f.id, err = store.InsertServer(t.Context(), tx, store.NewServer{
			Country: "NL", Number: 1, Name: "nl-1", IP: "8.8.8.8", SSHPort: 22,
			ManagementHostname: "nl-1.example.test", ProxyHostname: "nl-1.example.test", TemplateID: 1, TemplateVersion: 1, Params: "{}",
		}, db.At(f.now), nil)
		if err != nil {
			return err
		}
		if err := store.MarkActive(t.Context(), tx, f.id, 1, db.At(f.now)); err != nil {
			return err
		}
		return store.ReplaceEndpoints(t.Context(), tx, f.id, sealed.SealEndpoints(f.site.App.Vault, f.id, []endpoint.Endpoint{
			{Key: "main", Type: endpoint.VlessXHTTPTLS, Host: "nl-1.example.test", Port: 443, Credential: "main-credential", Params: map[string]string{"path": "/secret-main"}, DisplayName: "Netherlands 1 · main"},
			{Key: "extra", Type: endpoint.VlessXHTTPTLS, Host: "extra.example.test", Port: 443, Credential: "extra-credential", Params: map[string]string{"path": "/secret-extra"}, DisplayName: "Netherlands 1 · extra"},
		}), db.At(f.now))
	})
	addrs := map[string]string{}
	for _, key := range []string{"main", "extra"} {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.traceCalls++
			ip, fail := f.ips[key], f.traceFail
			f.mu.Unlock()
			switch {
			case fail:
				w.WriteHeader(503)
			case r.Host == "api.test":
				w.WriteHeader(401)
			default:
				_, _ = io.WriteString(w, "ip="+ip+"\n")
			}
		}))
		t.Cleanup(h.Close)
		addrs[key] = strings.TrimPrefix(h.URL, "http://")
	}
	m.AI.TraceURLs = map[string]string{"claude": "http://claude.test/cdn-cgi/trace", "chatgpt": "http://chatgpt.test/cdn-cgi/trace"}
	m.AI.APIURL = "http://api.test/"
	m.AI.Dial = func(ctx context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
		if e.Credential != e.Key+"-credential" {
			t.Errorf("wrong credential for %s", e.Key)
		}
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !strings.HasSuffix(addr, ".test:80") {
				return nil, fmt.Errorf("unexpected destination %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addrs[e.Key])
		}, io.NopCloser(nil), nil
	}
	m.AI.HTTP = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		f.apiCalls++
		if r.URL.Host != "ip.net.coffee" || !strings.HasPrefix(r.URL.Path, "/api/iprisk/") {
			t.Fatalf("unexpected request %s", r.URL)
		}
		ip := strings.TrimPrefix(r.URL.Path, "/api/iprisk/")
		status, body := 200, `{"ip":"`+ip+`","trust_score":85,"countryCode":"nl","is_vpn":null,"is_datacenter":true}`
		if f.response != nil {
			status, body = f.response(ip)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"7200"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	return f
}

func (f *fixture) write(fn func(*sqlx.Tx) error) {
	f.t.Helper()
	if err := f.site.App.DB.Write(f.t.Context(), fn); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) setting(k, v string) {
	f.t.Helper()
	if err := f.site.App.Settings.Set(f.t.Context(), "member:1", "servers", map[string]string{k: v}); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) check() {
	f.t.Helper()
	if err := f.m.AI.Check(f.t.Context(), f.id, "member:1"); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) scores() map[string]map[string]float64 {
	f.t.Helper()
	r, err := f.m.AI.Scores(f.t.Context(), f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}
func (f *fixture) changeIP(key, ip string) { f.mu.Lock(); f.ips[key] = ip; f.mu.Unlock() }

func TestCachePolicyCIDRAndConcurrency(t *testing.T) {
	f := newFixture(t)
	f.changeIP("extra", "8.8.8.8")
	f.response = func(ip string) (int, string) {
		return 200, `{"ip":"` + ip + `","trust_score":85,"countryCode":"ru","is_vpn":null,"is_proxy":false}`
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- f.m.AI.Check(t.Context(), f.id, "member:1") }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if f.apiCalls != 1 {
		t.Fatalf("shared/concurrent lookups = %d", f.apiCalls)
	}
	for key, sc := range f.scores() {
		if sc["ip"] != 85 || sc["claude"] != 0 || sc["chatgpt"] != 0 {
			t.Fatalf("%s: %v", key, sc)
		}
	}
	if rows, err := f.m.AI.Read(t.Context(), f.id); err != nil || len(rows) != 6 || rows[2].Attempt.HTTPStatus != 401 || !rows[2].Attempt.Reachable || rows[2].Success != nil {
		t.Fatalf("rows: %d %+v %v", len(rows), rows, err)
	}
	f.now = f.now.Add(time.Hour)
	f.check()
	if f.apiCalls != 1 {
		t.Fatal("check bypassed cache")
	}
	f.now = f.now.Add(24 * time.Hour)
	f.check()
	if f.apiCalls != 2 || len(f.site.Events("server.ai_check_completed")) != 24 {
		t.Fatalf("expired cache: calls=%d events=%d", f.apiCalls, len(f.site.Events("server.ai_check_completed")))
	}

	// CIDR-cached response keeps observed exit IP as cache key.
	f2 := newFixture(t)
	f2.changeIP("main", "87.121.82.109")
	f2.changeIP("extra", "87.121.82.110")
	f2.response = func(string) (int, string) {
		return 200, `{"ip":"87.121.82.209","cidr":"87.121.82.0/24","trust_score":86,"countryCode":"fi"}`
	}
	f2.check()
	if f2.apiCalls != 2 {
		t.Fatalf("CIDR lookups = %d, want 2", f2.apiCalls)
	}
	rows, _ := f2.m.AI.Read(t.Context(), f2.id)
	for _, row := range rows {
		if row.Service == aicheck.OpenAIAPI {
			continue
		}
		if want := f2.ips[row.EndpointKey]; !row.Fresh || row.CurrentIP != want || row.Success == nil || row.Success.IP != want {
			t.Fatalf("CIDR replaced exit: %+v", row)
		}
		if sc, ok := row.Score(row.Service); !ok || sc != 86 {
			t.Fatalf("%s score %v %v", row.Service, sc, ok)
		}
	}
	f2.check()
	if f2.apiCalls != 2 {
		t.Fatal("CIDR exact-IP cache missed")
	}
}

func TestRefreshFailuresIPChangesAndBackoff(t *testing.T) {
	f := newFixture(t)
	f.check()
	if f.apiCalls != 2 {
		t.Fatalf("distinct exits shared cache: %d", f.apiCalls)
	}
	f.now = f.now.Add(25 * time.Hour)
	f.response = func(string) (int, string) { return 200, `{"trust_score":null}` }
	f.check()
	if sc, ok := f.scores()["main"]["claude"]; !ok || sc != 85 {
		t.Fatal("failed refresh lost fresh success")
	}
	savedHTTP := f.m.AI.HTTP
	f.m.AI.HTTP = &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })}
	f.check()
	if rows, _ := f.m.AI.Read(t.Context(), f.id); rows[0].Attempt.Error != "reputation request failed" || rows[0].Success == nil || !rows[0].Fresh {
		t.Fatalf("timeout lost success: %+v", rows[0])
	}
	f.m.AI.HTTP = savedHTTP

	// Changing IP invalidates; returning to old IP or trace failure never resurrects; expiry clears.
	for _, act := range []func(){
		func() { f.changeIP("main", "9.9.9.9") },
		func() { f.changeIP("main", "8.8.8.8") },
		func() { f.mu.Lock(); f.traceFail = true; f.mu.Unlock() },
	} {
		act()
		f.check()
		if _, ok := f.scores()["main"]["claude"]; ok {
			t.Fatal("score survived or resurrected after IP change")
		}
	}
	f.now = f.now.Add(24 * time.Hour)
	if len(f.scores()) != 0 {
		t.Fatal("stale results served")
	}

	// 429 cooldown persists across checks and expires after Retry-After.
	f2 := newFixture(t)
	f2.response = func(string) (int, string) { return 429, "" }
	f2.check()
	if f2.apiCalls != 1 || len(f2.scores()) != 0 {
		t.Fatalf("429: calls=%d scores=%v", f2.apiCalls, f2.scores())
	}
	f2.now = f2.now.Add(time.Hour)
	f2.check()
	if f2.apiCalls != 1 {
		t.Fatal("cooldown ignored")
	}
	f2.now = f2.now.Add(2 * time.Hour)
	f2.check()
	if f2.apiCalls != 2 {
		t.Fatal("cooldown never expired")
	}
}

func TestDialFailureDisabledUnknownCountryAndIPv6(t *testing.T) {
	f := newFixture(t)
	f.m.AI.Dial = func(context.Context, endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
		return nil, nil, fmt.Errorf("failed")
	}
	f.check()
	rows, _ := f.m.AI.Read(t.Context(), f.id)
	if f.apiCalls != 0 || rows[0].Attempt.Error != "proxy dialer failed" || rows[0].Attempt.Reachable {
		t.Fatalf("dial failure: calls=%d row=%+v", f.apiCalls, rows[0])
	}
	f.setting(conf.AIEnabled, "false")
	if err := f.m.AI.Check(t.Context(), f.id, "member:1"); err != aicheck.ErrDisabled {
		t.Fatal(err)
	}
	if _, err := f.m.AI.Queue(t.Context(), f.id, "member:1"); err != aicheck.ErrDisabled || len(f.scores()) != 0 {
		t.Fatalf("disabled: err=%v scores=%v", err, f.scores())
	}

	f2 := newFixture(t)
	f2.changeIP("main", "2606:4700:4700::1111")
	f2.response = func(ip string) (int, string) { return 200, `{"ip":"` + ip + `","trust_score":0,"countryCode":null}` }
	f2.check()
	sc := f2.scores()
	if v, ok := sc["main"]["ip"]; !ok || v != 0 {
		t.Fatal("zero reputation lost")
	}
	if _, ok := sc["main"]["claude"]; ok {
		t.Fatal("unknown country passed eligibility")
	}
	if rows, _ := f2.m.AI.Read(t.Context(), f2.id); rows[0].Attempt.Family != 6 || rows[0].CurrentIP != "2606:4700:4700::1111" || rows[3].Attempt.Family != 4 {
		t.Fatalf("families: %+v / %+v", rows[0], rows[3])
	}
}

func TestInvalidationAndMidFlightRetirement(t *testing.T) {
	for _, change := range []string{"ip", "endpoint", "address", "retiring", "retired"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			f.check()
			f.write(func(tx *sqlx.Tx) error {
				var err error
				switch change {
				case "ip":
					_, err = tx.Exec(`UPDATE servers_servers SET ip='9.9.9.9',ip_changed_at=? WHERE id=?`, db.At(f.now.Add(time.Minute)), f.id)
				case "endpoint":
					_, err = tx.Exec(`UPDATE servers_endpoints SET port=8443 WHERE server_id=?`, f.id)
				case "address":
					_, err = store.InsertAddress(t.Context(), tx, f.id, "9.9.9.9", "extra2.example.test", db.At(f.now))
				case "retiring":
					_, err = tx.Exec(`UPDATE servers_servers SET retire_job_id=123 WHERE id=?`, f.id)
				case "retired":
					_, err = tx.Exec(`UPDATE servers_servers SET state='retired',health=NULL,retired_at=? WHERE id=?`, db.At(f.now), f.id)
				}
				return err
			})
			if len(f.scores()) != 0 {
				t.Fatal("old scores survived change")
			}
		})
	}

	f := newFixture(t)
	changed := false
	f.response = func(ip string) (int, string) {
		if !changed {
			changed = true
			f.site.Exec(`UPDATE servers_endpoints SET port=8443 WHERE server_id=?`, f.id)
		}
		return 200, `{"ip":"` + ip + `","trust_score":85,"countryCode":"nl"}`
	}
	f.check()
	if len(f.scores()) != 0 {
		t.Fatal("late result became current")
	}

	f2 := newFixture(t)
	f2.response = func(ip string) (int, string) {
		f2.site.Exec(`UPDATE servers_servers SET state='retired',health=NULL,retired_at=? WHERE id=?`, db.At(f2.now), f2.id)
		return 200, `{"ip":"` + ip + `","trust_score":85,"countryCode":"nl"}`
	}
	f2.check()
	if f2.site.Count(`SELECT count(*) FROM servers_ai_results`) != 0 {
		t.Fatal("retirement published results")
	}
	if _, err := f2.m.AI.Queue(t.Context(), f2.id, "member:1"); err != aicheck.ErrNotActive {
		t.Fatalf("retired queue: %v", err)
	}
}

func TestDefaultOffDailyQueueAndRetention(t *testing.T) {
	plain := servers.New()
	sitetest.New(t, sitetest.Options{Modules: []module.Module{plain}})
	if on, err := plain.AI.Enabled(t.Context()); err != nil || on {
		t.Fatal("integration defaults on")
	}
	f := newFixture(t)
	if err := f.m.AI.Round(t.Context(), "system"); err != nil || f.site.Count(`SELECT count(*) FROM jobs WHERE type=?`, aicheck.JobCheck) != 0 {
		t.Fatal("daily checks default on")
	}
	f.setting(conf.AIDaily, "true")
	_ = f.m.AI.Round(t.Context(), "system")
	_ = f.m.AI.Round(t.Context(), "system")
	if _, err := f.m.AI.Queue(t.Context(), f.id, "member:1"); err != nil || f.site.Count(`SELECT count(*) FROM jobs WHERE type=?`, aicheck.JobCheck) != 1 {
		t.Fatalf("coalescing failed: %v", err)
	}
	f.check()
	f.now = f.now.Add(31 * 24 * time.Hour)
	f.setting(conf.AIEnabled, "false")
	if err := f.m.AI.Round(t.Context(), "system"); err != nil || f.site.Count(`SELECT count(*) FROM servers_ai_results`) != 0 ||
		f.site.Count(`SELECT count(*) FROM servers_ai_cache`) != 0 || len(f.site.Events("server.ai_history_pruned")) != 1 {
		t.Fatal("retention prune failed")
	}
	if err := f.m.AI.Round(t.Context(), "system"); err != nil || len(f.site.Events("server.ai_history_pruned")) != 1 {
		t.Fatal("empty cleanup emitted event")
	}
}

func TestSubscriptionsPagesPermissionsAndRanking(t *testing.T) {
	f := newFixture(t)
	f.response = func(ip string) (int, string) {
		score := 30
		if ip == "1.1.1.1" {
			score = 90
		}
		return 200, fmt.Sprintf(`{"ip":%q,"trust_score":%d,"countryCode":"nl"}`, ip, score)
	}
	f.check()

	subID, _ := f.sub.Subs.Create(t.Context(), 1, "Family", "", "", "member:1")
	_ = f.sub.Subs.AddServers(t.Context(), subID, access.All, []int64{f.id}, "member:1")
	_, _ = f.sub.Subs.Update(t.Context(), subID, access.All, subs.Settings{Name: "Family", Formats: []string{"uri-plain"}, DefaultFormat: "uri-plain", UpdateHours: 12, ScoreNames: "claude"}, "member:1")
	beforeAPI := f.apiCalls
	f.mu.Lock()
	beforeTrace := f.traceCalls
	f.mu.Unlock()
	l := links.Link{State: "active", SubscriptionID: subID, Lang: "en"}
	if resp, err := f.sub.Links.Serve(t.Context(), l, "uri-plain", false); err != nil || !strings.Contains(string(resp.Body), "Claude%2090") || !strings.Contains(string(resp.Body), "Claude%2030") {
		t.Fatalf("serve: %s %v", resp.Body, err)
	}
	if preview, _, err := f.sub.Subs.Preview(t.Context(), subID, access.All, "uri-plain", true); err != nil || len(preview.Lines) != 2 || strings.Contains(strings.Join(preview.Lines, "\n"), "credential") {
		t.Fatalf("preview: %+v %v", preview.Lines, err)
	}
	f.mu.Lock()
	afterTrace := f.traceCalls
	f.mu.Unlock()
	if f.apiCalls != beforeAPI || afterTrace != beforeTrace {
		t.Fatal("subscription did remote work")
	}

	login := f.site.SignIn("")
	sid := strconv.FormatInt(f.id, 10)
	if !strings.Contains(login.MustGet("/servers/"+sid+"/health"), "AI services") {
		t.Fatal("health page missing AI services")
	}
	assertOrder := func(first, second string) {
		t.Helper()
		body := login.MustGet("/servers/ai?score=ip")
		if a, b := strings.Index(body, ">"+first+" · Claude<"), strings.Index(body, ">"+second+" · Claude<"); a < 0 || b < 0 || a >= b {
			t.Fatalf("order %s/%s: %d, %d", first, second, a, b)
		}
	}
	assertOrder("extra", "main")
	f.now = f.now.Add(25 * time.Hour)
	f.response = func(ip string) (int, string) {
		country, score := "nl", 30
		if ip == "1.1.1.1" {
			country, score = "", 90
		}
		return 200, fmt.Sprintf(`{"ip":%q,"trust_score":%d,"countryCode":%q}`, ip, score, country)
	}
	f.check()
	assertOrder("main", "extra")
	if body := login.MustGet("/servers/ai"); strings.Contains(body, "main-credential") || strings.Contains(body, "secret-main") {
		t.Fatal("ranking revealed secrets")
	}
	viewer := f.site.Join("viewer", access.PresetViewer.Grant(), "")
	for _, path := range []string{"/servers/ai", "/servers/" + sid + "/health"} {
		if viewer.Get(path).Code != 403 {
			t.Fatalf("viewer GET %s allowed", path)
		}
	}
	if viewer.Post("/servers/"+sid+"/ai/run", nil).Code != 403 {
		t.Fatal("viewer POST run allowed")
	}
	f.setting(conf.AIEnabled, "false")
	if resp, err := f.sub.Links.Serve(t.Context(), l, "uri-plain", false); err != nil || strings.Contains(string(resp.Body), "Claude") {
		t.Fatalf("disabled retained suffix: %s %v", resp.Body, err)
	}
}
