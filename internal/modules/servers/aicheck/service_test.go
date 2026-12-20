package aicheck_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
		if f.id, err = store.InsertServer(t.Context(), tx, store.NewServer{
			Country: "NL", Number: 1, Name: "nl-1", IP: "8.8.8.8", SSHPort: 22,
			ManagementHostname: "nl-1.example.test", ProxyHostname: "nl-1.example.test", TemplateID: 1, TemplateVersion: 1, Params: "{}",
		}, db.At(f.now), nil); err != nil {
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
		f.ok(e.Credential == e.Key+"-credential", "wrong credential for %s", e.Key)
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !strings.HasSuffix(addr, ".test:80") {
				return nil, fmt.Errorf("unexpected destination %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addrs[e.Key])
		}, io.NopCloser(nil), nil
	}
	m.AI.HTTP = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		f.apiCalls++
		f.ok(r.URL.Host == "ip.net.coffee" && strings.HasPrefix(r.URL.Path, "/api/iprisk/"), "unexpected %s", r.URL)
		ip := strings.TrimPrefix(r.URL.Path, "/api/iprisk/")
		status, body := 200, `{"ip":"`+ip+`","trust_score":85,"countryCode":"nl","is_vpn":null,"is_datacenter":true}`
		if f.response != nil {
			status, body = f.response(ip)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"7200"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	return f
}

func (f *fixture) ok(cond bool, msg string, args ...any) {
	f.t.Helper()
	if !cond {
		f.t.Fatalf(msg, args...)
	}
}
func (f *fixture) write(fn func(*sqlx.Tx) error) {
	f.t.Helper()
	f.ok(f.site.App.DB.Write(f.t.Context(), fn) == nil, "write")
}
func (f *fixture) setting(k, v string) {
	f.t.Helper()
	f.ok(f.site.App.Settings.Set(f.t.Context(), "member:1", "servers", map[string]string{k: v}) == nil, "set %s", k)
}
func (f *fixture) check() {
	f.t.Helper()
	f.ok(f.m.AI.Check(f.t.Context(), f.id, "member:1") == nil, "check")
}
func (f *fixture) scores() map[string]map[string]float64 {
	r, err := f.m.AI.Scores(f.t.Context(), f.id)
	f.ok(err == nil, "%v", err)
	return r
}
func (f *fixture) read() []aicheck.Snapshot {
	r, err := f.m.AI.Read(f.t.Context(), f.id)
	f.ok(err == nil, "%v", err)
	return r
}
func (f *fixture) changeIP(key, ip string) { f.mu.Lock(); f.ips[key] = ip; f.mu.Unlock() }
func (f *fixture) reset() {
	for _, q := range []string{`DELETE FROM servers_ai_results`, `DELETE FROM servers_ai_cache`, `DELETE FROM servers_ai_backoff`, `DELETE FROM events WHERE type LIKE 'server.ai_%'`} {
		f.site.Exec(q)
	}
	f.mu.Lock()
	f.ips, f.traceFail, f.apiCalls, f.response = map[string]string{"main": "8.8.8.8", "extra": "1.1.1.1"}, false, 0, nil
	f.mu.Unlock()
}

func TestCacheCIDRRefreshBackoffAndErrors(t *testing.T) {
	// Shared cache + concurrent checks + expiry.
	f := newFixture(t)
	f.changeIP("extra", "8.8.8.8")
	f.response = func(ip string) (int, string) {
		return 200, `{"ip":"` + ip + `","trust_score":85,"countryCode":"ru","is_vpn":null,"is_proxy":false}`
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- f.m.AI.Check(t.Context(), f.id, "member:1") }()
	}
	err1, err2 := <-errs, <-errs
	f.ok(err1 == nil && err2 == nil && f.apiCalls == 1, "concurrent calls=%d", f.apiCalls)
	for key, sc := range f.scores() {
		f.ok(sc["ip"] == 85 && sc["claude"] == 0 && sc["chatgpt"] == 0, "%s: %v", key, sc)
	}
	rows := f.read()
	f.now = f.now.Add(time.Hour)
	f.check()
	f.ok(len(rows) == 6 && rows[2].Attempt.HTTPStatus == 401 && rows[2].Attempt.Reachable && rows[2].Success == nil && f.apiCalls == 1, "cache")
	f.now = f.now.Add(24 * time.Hour)
	f.check()
	f.ok(f.apiCalls == 2 && len(f.site.Events("server.ai_check_completed")) == 24, "expired cache")

	// CIDR-cached response keeps observed exit IP as cache key.
	f.reset()
	f.changeIP("main", "87.121.82.109")
	f.changeIP("extra", "87.121.82.110")
	f.response = func(string) (int, string) {
		return 200, `{"ip":"87.121.82.209","cidr":"87.121.82.0/24","trust_score":86,"countryCode":"fi"}`
	}
	f.check()
	for _, row := range f.read() {
		if row.Service != aicheck.OpenAIAPI {
			want := f.ips[row.EndpointKey]
			sc, ok := row.Score(row.Service)
			f.ok(row.Fresh && row.CurrentIP == want && row.Success != nil && row.Success.IP == want && ok && sc == 86, "CIDR %+v", row)
		}
	}
	f.check()
	f.ok(f.apiCalls == 2, "CIDR calls=%d", f.apiCalls)

	// Failed refresh preserves fresh success; IP change invalidates permanently; expiry clears.
	f.reset()
	f.check()
	f.ok(f.apiCalls == 2, "distinct exits: %d", f.apiCalls)
	f.now = f.now.Add(25 * time.Hour)
	f.response = func(string) (int, string) { return 200, `{"trust_score":null}` }
	f.check()
	f.ok(f.scores()["main"]["claude"] == 85, "failed refresh lost score")
	savedHTTP := f.m.AI.HTTP
	f.m.AI.HTTP = &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })}
	f.check()
	f.ok(f.read()[0].Attempt.Error == "reputation request failed" && f.read()[0].Fresh, "timeout lost success")
	f.m.AI.HTTP = savedHTTP
	for _, act := range []func(){func() { f.changeIP("main", "9.9.9.9") }, func() { f.changeIP("main", "8.8.8.8") }, func() { f.mu.Lock(); f.traceFail = true; f.mu.Unlock() }} {
		act()
		f.check()
		_, has := f.scores()["main"]["claude"]
		f.ok(!has, "score survived")
	}
	f.now = f.now.Add(24 * time.Hour)
	f.ok(len(f.scores()) == 0, "stale served")

	// 429 cooldown persists across checks and expires after Retry-After.
	f.reset()
	f.response = func(string) (int, string) { return 429, "" }
	f.check()
	f.now = f.now.Add(time.Hour)
	f.check()
	f.ok(f.apiCalls == 1 && len(f.scores()) == 0, "cooldown")
	f.now = f.now.Add(2 * time.Hour)
	f.check()
	f.ok(f.apiCalls == 2, "cooldown expired")

	// Unknown country, zero score, IPv6, dial failure, disabled.
	f.reset()
	f.changeIP("main", "2606:4700:4700::1111")
	f.response = func(ip string) (int, string) { return 200, `{"ip":"` + ip + `","trust_score":0,"countryCode":null}` }
	f.check()
	sc, r6 := f.scores(), f.read()
	v, okIP := sc["main"]["ip"]
	_, okClaude := sc["main"]["claude"]
	f.ok(okIP && v == 0 && !okClaude && r6[0].Attempt.Family == 6 && r6[0].CurrentIP == "2606:4700:4700::1111" && r6[3].Attempt.Family == 4, "zero/ipv6")

	f.reset()
	f.m.AI.Dial = func(context.Context, endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
		return nil, nil, fmt.Errorf("failed")
	}
	f.check()
	f.ok(f.apiCalls == 0 && f.read()[0].Attempt.Error == "proxy dialer failed" && !f.read()[0].Attempt.Reachable, "dial failure")
	f.setting(conf.AIEnabled, "false")
	_, qerr := f.m.AI.Queue(t.Context(), f.id, "member:1")
	f.ok(f.m.AI.Check(t.Context(), f.id, "member:1") == aicheck.ErrDisabled && qerr == aicheck.ErrDisabled && len(f.scores()) == 0, "disabled")
}

func TestInvalidationRetentionDailyAndRanking(t *testing.T) {
	// Generation changes & retirement invalidate; mid-flight changes don't publish.
	for _, mut := range []func(*fixture, *sqlx.Tx) error{
		func(f *fixture, tx *sqlx.Tx) error {
			_, err := tx.Exec(`UPDATE servers_servers SET ip='9.9.9.9',ip_changed_at=? WHERE id=?`, db.At(f.now.Add(time.Minute)), f.id)
			return err
		},
		func(f *fixture, tx *sqlx.Tx) error {
			_, err := tx.Exec(`UPDATE servers_endpoints SET port=8443 WHERE server_id=?`, f.id)
			return err
		},
		func(f *fixture, tx *sqlx.Tx) error {
			_, err := store.InsertAddress(t.Context(), tx, f.id, "9.9.9.9", "extra2.example.test", db.At(f.now))
			return err
		},
		func(f *fixture, tx *sqlx.Tx) error {
			_, err := tx.Exec(`UPDATE servers_servers SET retire_job_id=123 WHERE id=?`, f.id)
			return err
		},
		func(f *fixture, tx *sqlx.Tx) error {
			_, err := tx.Exec(`UPDATE servers_servers SET state='retired',health=NULL,retired_at=? WHERE id=?`, db.At(f.now), f.id)
			return err
		},
	} {
		f := newFixture(t)
		f.check()
		f.write(func(tx *sqlx.Tx) error { return mut(f, tx) })
		f.ok(len(f.scores()) == 0, "old scores survived")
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
	f.ok(len(f.scores()) == 0, "late result became current")

	f2 := newFixture(t)
	f2.response = func(ip string) (int, string) {
		f2.site.Exec(`UPDATE servers_servers SET state='retired',health=NULL,retired_at=? WHERE id=?`, db.At(f2.now), f2.id)
		return 200, `{"ip":"` + ip + `","trust_score":85,"countryCode":"nl"}`
	}
	f2.check()
	_, qerr := f2.m.AI.Queue(t.Context(), f2.id, "member:1")
	f2.ok(f2.site.Count(`SELECT count(*) FROM servers_ai_results`) == 0 && qerr == aicheck.ErrNotActive, "mid-flight retirement")

	// Default off, daily coalescing, 30d retention prune.
	plain := servers.New()
	sitetest.New(t, sitetest.Options{Modules: []module.Module{plain}})
	on, err := plain.AI.Enabled(t.Context())
	f3 := newFixture(t)
	f3.ok(err == nil && !on && f3.m.AI.Round(t.Context(), "system") == nil && f3.site.Count(`SELECT count(*) FROM jobs WHERE type=?`, aicheck.JobCheck) == 0, "defaults off")
	f3.setting(conf.AIDaily, "true")
	_ = f3.m.AI.Round(t.Context(), "system")
	_ = f3.m.AI.Round(t.Context(), "system")
	_, qerr = f3.m.AI.Queue(t.Context(), f3.id, "member:1")
	f3.ok(qerr == nil && f3.site.Count(`SELECT count(*) FROM jobs WHERE type=?`, aicheck.JobCheck) == 1, "coalescing")
	f3.check()
	f3.now = f3.now.Add(31 * 24 * time.Hour)
	f3.setting(conf.AIEnabled, "false")
	f3.ok(f3.m.AI.Round(t.Context(), "system") == nil && f3.site.Count(`SELECT count(*) FROM servers_ai_results`) == 0 &&
		f3.site.Count(`SELECT count(*) FROM servers_ai_cache`) == 0 && len(f3.site.Events("server.ai_history_pruned")) == 1 &&
		f3.m.AI.Round(t.Context(), "system") == nil && len(f3.site.Events("server.ai_history_pruned")) == 1, "prune")

	// Subscriptions, pages, permissions, ranking.
	f4 := newFixture(t)
	f4.response = func(ip string) (int, string) {
		score := 30
		if ip == "1.1.1.1" {
			score = 90
		}
		return 200, fmt.Sprintf(`{"ip":%q,"trust_score":%d,"countryCode":"nl"}`, ip, score)
	}
	f4.check()
	subID, _ := f4.sub.Subs.Create(t.Context(), 1, "Family", "", "", "member:1")
	_ = f4.sub.Subs.AddServers(t.Context(), subID, access.All, []int64{f4.id}, "member:1")
	formats := []string{"uri-plain", "uri-base64"}
	_, _ = f4.sub.Subs.Update(t.Context(), subID, access.All, subs.Settings{Name: "Family", Formats: formats, DefaultFormat: "uri-plain", UpdateHours: 12, ScoreNames: "claude"}, "member:1")
	beforeAPI, beforeTrace := f4.apiCalls, f4.traceCalls
	l := links.Link{State: "active", SubscriptionID: subID, Lang: "en"}
	for _, format := range formats {
		resp, err := f4.sub.Links.Serve(t.Context(), l, format, false)
		body := resp.Body
		if format == "uri-base64" {
			body, err = base64.StdEncoding.DecodeString(string(body))
		}
		f4.ok(err == nil && strings.Contains(string(body), "Claude%2090") && strings.Contains(string(body), "Claude%2030"), "serve %s: %v", format, err)
		for _, line := range strings.Fields(string(body)) {
			u, uerr := url.Parse(line)
			f4.ok(uerr == nil && (strings.HasSuffix(u.Fragment, " · Claude 90") || strings.HasSuffix(u.Fragment, " · Claude 30")), "serve frag %q", line)
		}
		pv, _, err2 := f4.sub.Subs.Preview(t.Context(), subID, access.All, format, true)
		f4.ok(err2 == nil && len(pv.Lines) == 2, "preview %s: %v", format, err2)
		for _, line := range pv.Lines {
			_, frag, _ := strings.Cut(line, "#")
			name, uerr := url.PathUnescape(frag)
			f4.ok(uerr == nil && (strings.HasSuffix(name, " · Claude 90") || strings.HasSuffix(name, " · Claude 30")) && !strings.Contains(line, "credential"), "preview %q", line)
		}
	}
	f4.ok(f4.apiCalls == beforeAPI && f4.traceCalls == beforeTrace, "remote calls")

	login, sid := f4.site.SignIn(""), strconv.FormatInt(f4.id, 10)
	f4.ok(strings.Contains(login.MustGet("/servers/"+sid+"/health"), "AI services") && strings.Contains(login.MustGet("/servers/ai?score=claude"), "90 / 100"), "health/claude page")
	assertOrder := func(first, second string) {
		body := login.MustGet("/servers/ai?score=ip")
		a, b := strings.Index(body, ">"+first+" · Claude<"), strings.Index(body, ">"+second+" · Claude<")
		f4.ok(a >= 0 && b >= 0 && a < b, "order %s/%s", first, second)
	}
	assertOrder("extra", "main")
	f4.now = f4.now.Add(25 * time.Hour)
	f4.response = func(ip string) (int, string) {
		cc, score := "nl", 30
		if ip == "1.1.1.1" {
			cc, score = "", 90
		}
		return 200, fmt.Sprintf(`{"ip":%q,"trust_score":%d,"countryCode":%q}`, ip, score, cc)
	}
	f4.check()
	assertOrder("main", "extra")
	body := login.MustGet("/servers/ai")
	viewer := f4.site.Join("viewer", access.PresetViewer.Grant(), "")
	f4.setting(conf.AIEnabled, "false")
	resp, err := f4.sub.Links.Serve(t.Context(), l, "uri-plain", false)
	f4.ok(!strings.Contains(body, "main-credential") && !strings.Contains(body, "secret-main") &&
		viewer.Get("/servers/ai").Code == 403 && viewer.Get("/servers/"+sid+"/health").Code == 403 && viewer.Post("/servers/"+sid+"/ai/run", nil).Code == 403 &&
		err == nil && !strings.Contains(string(resp.Body), "Claude"), "perms/disable")
}
