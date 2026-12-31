package health_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost/checkhosttest"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/testwait"
)

var (
	bg   = context.Background()
	now0 = time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
)

const prevIP = "198.51.100.7"

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
func js(v any) string     { b, _ := json.Marshal(v); return string(b) }
func sid(id int64) string { return strconv.FormatInt(id, 10) }

func passP(fb, kbps int) health.ProxyResult {
	return health.ProxyResult{At: now0, OK: true, FirstByteMS: fb, Kbps: kbps}
}
func failP() health.ProxyResult {
	return health.ProxyResult{At: now0, Class: "stalled", Error: "no data for 5s after 16 KB received"}
}
func eval(in health.CheckState) health.Outcome {
	return health.Evaluate(in, health.DefaultThresholds, now0)
}
func ext(ru, abroad int) *health.ExternalResult {
	e := &health.ExternalResult{At: now0}
	for i := range 3 {
		e.Nodes = append(e.Nodes,
			health.NodeAnswer{Node: fmt.Sprintf("ru%d", i), Country: "ru", OK: i < ru},
			health.NodeAnswer{Node: fmt.Sprintf("de%d", i), Country: []string{"de", "nl", "fi"}[i], Abroad: true, OK: i < abroad},
		)
	}
	return e
}
func selfR(class string, failing ...string) *health.SelfResult {
	s := &health.SelfResult{At: now0, Class: class}
	for _, f := range failing {
		s.Failures = append(s.Failures, health.Failure{Kind: "compose-running", Message: f})
	}
	return s
}
func one(p health.ProxyResult, s *health.SelfResult, e *health.ExternalResult) health.CheckState {
	return health.CheckState{Endpoints: []string{"main"}, Proxy: map[string]health.ProxyResult{"main": p}, Self: s, External: e, Home: health.HomeOnline}
}

func TestEveryInputHasAVerdictAndReasons(t *testing.T) {
	proxies := map[string]map[string]health.ProxyResult{
		"all pass": {"a": passP(200, 8000), "b": passP(300, 5000)}, "slow": {"a": passP(2400, 8000), "b": passP(300, 5000)},
		"some fail": {"a": passP(200, 8000), "b": failP()}, "all fail": {"a": failP(), "b": failP()}, "missing": {"a": passP(200, 8000)},
	}
	selfs := map[string]*health.SelfResult{
		"ok": selfR(health.SelfOK), "stack": selfR(health.SelfStackFailed, "xray: exited"),
		"unreachable": selfR(health.SelfUnreachable), "missing": nil, "hostkey": selfR(health.SelfHostKey),
	}
	exts := map[string]*health.ExternalResult{"none": nil, "zero": ext(0, 0), "abroad": ext(0, 2)}
	want := func(p, s, e string) (string, string) {
		switch {
		case s == "hostkey":
			return "2a", health.Unknown
		case p == "missing":
			return "3", health.Unknown
		case p == "all pass" && (s == "ok" || s == "missing"):
			return "4", health.Healthy
		case p == "all pass" && s == "unreachable":
			return "5a", health.Degraded
		case p != "all fail":
			return "5", health.Degraded
		case s == "stack":
			return "6", health.Down
		case e == "abroad":
			return "7", health.Blocked
		case s == "ok" && e == "none":
			return "8", health.Blocked
		case s == "ok":
			return "8a", health.Down
		case s == "unreachable" && e == "zero":
			return "9", health.Down
		case s == "unreachable":
			return "10", health.Down
		}
		return "11", health.Unknown
	}
	n := 0
	for pn, p := range proxies {
		for sn, s := range selfs {
			for en, e := range exts {
				o := eval(health.CheckState{Endpoints: []string{"a", "b"}, Proxy: p, Self: s, External: e, Home: health.HomeOnline})
				rule, cand := want(pn, sn, en)
				ok(t, o.Rule == rule && o.Candidate == cand && (cand == health.Healthy || o.Reason.Key != "") && !o.Frozen && !o.Wait, "%s/%s/%s: %+v", pn, sn, en, o)
				n++
			}
		}
	}
	ok(t, n == 75 && eval(health.CheckState{Paused: true, Home: health.HomeOffline}).Rule == "1" &&
		eval(health.CheckState{Paused: true}).Immediate && eval(health.CheckState{Paused: true}).Candidate == health.Paused &&
		eval(health.CheckState{Home: health.HomeOffline, Endpoints: []string{"a"}}).Frozen &&
		eval(health.CheckState{Home: health.HomeForeignUnreachable}).Frozen &&
		eval(one(failP(), selfR(health.SelfOK), &health.ExternalResult{At: now0, Nodes: []health.NodeAnswer{{Node: "ru1", OK: true}}})).Rule == "8", "top rules")

	cat := i18n.NewCatalog()
	_ = cat.Add("servers", servers.New().Messages())
	loc := cat.Localizer(i18n.EN, time.UTC)
	for _, tc := range []struct {
		rule, cand, want string
		in               health.CheckState
	}{
		{"5a", health.Degraded, "SSH is unreachable", one(passP(200, 8000), selfR(health.SelfUnreachable), nil)},
		{"8a", health.Down, "3/3 nodes abroad", one(failP(), selfR(health.SelfOK), ext(0, 0))},
		{"11", health.Unknown, "Not enough data", one(failP(), nil, nil)},
		{"5", health.Degraded, "Slow: 2.4 s to first byte", one(passP(2400, 8000), selfR(health.SelfOK), nil)},
		{"5", health.Degraded, "500 kbit/s", one(passP(200, 500), selfR(health.SelfOK), nil)},
		{"5", health.Degraded, "certbot container not running", one(passP(200, 8000), selfR(health.SelfStackFailed, "certbot: exited"), nil)},
		{"5", health.Degraded, "Endpoint backup fails", health.CheckState{Endpoints: []string{"main", "backup"}, Home: health.HomeOnline, Self: selfR(health.SelfOK), Proxy: map[string]health.ProxyResult{"main": passP(200, 8000), "backup": failP()}}},
	} {
		o := eval(tc.in)
		got := health.RenderReason(loc, o.Reason)
		ok(t, o.Rule == tc.rule && o.Candidate == tc.cand && strings.Contains(got, tc.want), "got (%s,%s,%q)", o.Rule, o.Candidate, got)
	}
}

type fixture struct {
	*serverstest.Harness
	ID    int64
	Clock *dbtest.Clock
	Svc   *health.Service
	refMu sync.Mutex
	refOK map[string]bool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h, id := serverstest.NewActive(t)
	f := &fixture{Harness: h, ID: id, Clock: dbtest.NewClock(time.Now().UTC().Truncate(time.Millisecond)), Svc: h.Mod.Health, refOK: map[string]bool{"/dom": true, "/for": true}}
	f.Svc.Now, f.Svc.ProxyDelay = f.Clock.Now, 0
	ref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.refMu.Lock()
		good := f.refOK[r.URL.Path]
		f.refMu.Unlock()
		if !good {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(ref.Close)
	ok(t, h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.reference_domestic": ref.URL + "/dom", "servers.reference_foreign": ref.URL + "/for"}) == nil, "settings")
	h.StopJobs()
	h.App.Jobs.Now = f.Clock.Now
	for _, s := range f.Svc.Schedules() {
		_ = h.App.Jobs.SetScheduleEnabled(bg, s.Name, false, "test")
	}
	h.StartJobs()
	return f
}

func (f *fixture) SetRef(p string, g bool) { f.refMu.Lock(); f.refOK[p] = g; f.refMu.Unlock() }
func (f *fixture) at() db.Time             { return db.At(f.Clock.Now()) }
func (f *fixture) Tick(d time.Duration)    { f.Clock.Advance(d) }
func (f *fixture) jobs(typ string) int {
	return f.Count(`SELECT count(*) FROM jobs WHERE type = ?`, typ)
}
func (f *fixture) resN(k string) int {
	return f.Count(`SELECT count(*) FROM servers_check_results WHERE kind = ? AND server_id = ?`, k, f.ID)
}
func (f *fixture) extN(c string) int {
	return f.Count(`SELECT count(*) FROM servers_check_results WHERE kind = 'external' AND class = ?`, c)
}
func (f *fixture) home() string { h, _, _ := store.GetHome(bg, f.App.DB.R); return h }
func (f *fixture) Eval()        { f.T.Helper(); ok(f.T, f.Svc.Evaluate(bg, f.ID, "test") == nil, "eval") }
func (f *fixture) Health() store.Health {
	h, err := store.GetHealth(bg, f.App.DB.R, f.ID)
	ok(f.T, err == nil, "%v", err)
	return h
}
func (f *fixture) Changes() []events.Event {
	l := f.Events("server.health_changed")
	slices.Reverse(l)
	return l
}
func (f *fixture) Reason() string {
	if c := f.Changes(); len(c) > 0 {
		s, _ := c[len(c)-1].Payload["reason"].(string)
		return s
	}
	return ""
}
func (f *fixture) Notifying(typ string) (n int) {
	t, _ := f.App.Events.Lookup(typ)
	for _, e := range f.Events(typ) {
		if t.Notify && (t.NotifyIf == nil || t.NotifyIf(e.Payload)) {
			n++
		}
	}
	return n
}
func (f *fixture) enqueue(typ string, pl map[string]any) {
	req := jobs.Request{Type: typ, CreatedBy: "test", Payload: pl}
	if typ == health.JobSelfcheck {
		req.ResourceKey = "server:" + sid(f.ID)
	} else if _, has := pl["server_id"]; has {
		req.Subject = store.ServerSubject(f.ID)
	}
	_, _ = f.App.Jobs.EnqueueNow(bg, req)
}
func (f *fixture) run(typ string, pl map[string]any) { f.enqueue(typ, pl); f.Drain() }
func (f *fixture) runSrv(typ string)                 { f.run(typ, map[string]any{"server_id": f.ID}) }
func (f *fixture) runExt(kind string) {
	f.run(health.JobExternal, map[string]any{"server_id": f.ID, "kind": kind})
}
func (f *fixture) insert(r store.CheckResult) {
	r.ServerID, r.At = f.ID, f.at()
	ok(f.T, f.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.InsertCheckResult(bg, tx, r) }) == nil, "insert")
}
func (f *fixture) Proxy(key string, good bool, class, errText string, fb, kbps int) {
	f.insert(store.CheckResult{Kind: "proxy", EndpointKey: key, Vantage: "home", OK: good, Class: class, Detail: js(map[string]any{"error": errText, "first_byte_ms": fb, "kbps": kbps, "connect_ms": 40})})
}
func (f *fixture) Self(class string, failing ...health.Failure) {
	checks := []map[string]any{{"kind": "disk-free", "pass": true, "message": "60% free"}}
	for _, x := range failing {
		checks = append(checks, map[string]any{"kind": x.Kind, "pass": false, "message": x.Message})
	}
	f.insert(store.CheckResult{Kind: "self", Vantage: "home", OK: class == health.SelfOK, Class: class, Detail: js(map[string]any{"checks": checks, "error": map[string]string{health.SelfUnreachable: "i/o timeout"}[class]})})
}
func (f *fixture) External(ru, abroad []bool) {
	at := f.at()
	_ = f.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		put := func(node, region, country string, good bool) {
			class := ""
			if !good {
				class = "timeout"
			}
			_ = store.InsertCheckResult(bg, tx, store.CheckResult{ServerID: f.ID, Kind: "external", Vantage: node, At: at, OK: good, Class: class, Detail: js(map[string]any{"region": region, "country": country, "ms": 30})})
		}
		for i, g := range ru {
			put("ru"+strconv.Itoa(i+1)+".node.check-host.net", "ru", "ru", g)
		}
		for i, g := range abroad {
			put([]string{"de1", "nl1", "fi1"}[i]+".node.check-host.net", "abroad", []string{"de", "nl", "fi"}[i], g)
		}
		return nil
	})
}
func (f *fixture) Healthy() {
	f.Self(health.SelfOK)
	f.Proxy("main", true, "", "", 200, 8000)
	f.Eval()
	ok(f.T, f.Health().Health == health.Healthy, "health %s", f.Health().Health)
}
func (f *fixture) reset() {
	f.App.Jobs.Kick()
	f.Drain()
	for _, q := range []string{
		`DELETE FROM servers_check_results`, `DELETE FROM events WHERE type = 'server.health_changed'`,
		`UPDATE servers_servers SET health = 'unknown', candidate = NULL, candidate_count = 0, counted_proxy_at = NULL, health_detail = '', health_reason = ''`,
	} {
		f.Exec(q)
	}
	f.Tick(time.Minute)
}
func (f *fixture) round(d time.Duration, fn func()) { f.Tick(d); fn(); f.Eval() }
func (f *fixture) AddEndpoint(key string) {
	rows, _ := store.Endpoints(bg, f.App.DB.R, f.ID)
	eps, _ := sealed.OpenEndpoints(f.App.Vault, rows)
	e := eps[0]
	e.Key, e.Params, e.DisplayName = key, map[string]string{"path": "/other", "sni": e.Host}, key
	sr := sealed.SealEndpoints(f.App.Vault, f.ID, append(eps, e))
	for i := range sr {
		sr[i].Position = i
	}
	_ = f.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.ReplaceEndpoints(bg, tx, f.ID, sr, f.at()) })
}
func (f *fixture) selfcheck() store.CheckResult {
	f.Tick(time.Second)
	f.runSrv(health.JobSelfcheck)
	rs, err := store.LatestResults(bg, f.App.DB.R, f.ID, "self")
	ok(f.T, err == nil && len(rs) == 1, "self %v %v", rs, err)
	return rs[0]
}
func (f *fixture) waitJob(typ string) (j jobs.Job) {
	f.WaitFor(typ, func() bool {
		if id := f.LastJob(typ); id != 0 {
			j, _ = f.App.Jobs.Job(bg, id)
		}
		return j.State == jobs.Succeeded || j.State == jobs.Failed
	})
	return j
}
func (f *fixture) holdRestart() func() {
	reached, release := f.VPS.Hold(remote.OpComposeRestart)
	_, _ = f.Mod.Deploy.Restart(bg, f.ID, "admin")
	<-reached
	return release
}
func (f *fixture) setNodes() {
	_ = f.App.Settings.Set(bg, "admin", "servers", map[string]string{
		"servers.external_nodes_ru":     "ru1.node.check-host.net,ru2.node.check-host.net,ru3.node.check-host.net",
		"servers.external_nodes_abroad": "de1.node.check-host.net,nl1.node.check-host.net,se1.node.check-host.net",
	})
}

func TestScheduledCheckKeepsRecentNodeAnswersUntilTheyExpire(t *testing.T) {
	f := newFixture(t)
	f.setNodes()
	f.StallSmoke(true)
	failRound := func() {
		f.Self(health.SelfUnreachable)
		f.runSrv(health.JobProxytest)
	}
	first := f.Clock.Now()
	failRound()
	ok(t, f.Health().Health == health.Blocked && len(f.CH.Checks()) == 1, "initial on-demand check")

	f.Tick(time.Minute)
	f.run(health.JobExternalRound, nil)
	job := f.waitJob(health.JobExternal)
	ok(t, job.State == jobs.Succeeded && strings.Contains(f.Log(job.ID), "Skipped:"), "expected a scheduled skip")
	for range 2 {
		f.Tick(4 * time.Minute)
		failRound()
	}
	ok(t, f.Health().Health == health.Blocked && len(f.Changes()) == 1, "after duplicate: %s (%s)", f.Health().Health, f.Reason())
	ok(t, len(f.CH.Checks()) == 1 && f.extN("skipped") == 0, "scheduled job requested or stored another check")

	expiry := first.Add(time.Hour)
	state, err := f.Svc.Load(bg, f.ID, expiry)
	ok(t, err == nil && state.External != nil && state.External.At.Equal(first), "lost or refreshed the original answer")
	state, err = f.Svc.Load(bg, f.ID, expiry.Add(time.Millisecond))
	ok(t, err == nil && state.External == nil, "answer outlived its original expiry")
}

func TestScheduledRoundLeavesTheNewIPCheckQueued(t *testing.T) {
	f := newFixture(t)
	f.setNodes()
	f.External(nil, []bool{true})
	f.Tick(15 * time.Minute)
	f.Svc.ChangeDelay = health.AfterChangeDelay
	const newIP = "192.0.2.10"
	err := f.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		if err := store.SetServerIP(bg, tx, f.ID, newIP, f.at()); err != nil {
			return err
		}
		return f.Svc.QueueAfterIPChange(bg, tx, f.ID, "test")
	})
	ok(t, err == nil, "change IP: %v", err)
	f.run(health.JobExternalRound, nil)
	state, err := f.Svc.Load(bg, f.ID, f.Clock.Now())
	ok(t, err == nil && state.External == nil && len(f.CH.Checks()) == 0, "reused an old IP answer or checked too early")

	f.Tick(health.AfterChangeDelay)
	f.App.Jobs.Kick()
	f.Drain()
	checks := f.CH.Checks()
	ok(t, f.jobs(health.JobExternal) == 1 && len(checks) == 1 && checks[0].HostPort == newIP+":443", "lost or duplicated the new IP check")
}

func TestScheduledSkipCompletesAPendingEvaluation(t *testing.T) {
	f := newFixture(t)
	f.External(nil, []bool{true})
	f.Tick(15 * time.Minute)
	f.Self(health.SelfUnreachable)
	f.Proxy("main", false, "stalled", "timeout", 0, 0)
	err := f.App.DB.Write(bg, func(tx *sqlx.Tx) error { return f.Svc.MarkAwaiting(bg, tx, f.ID, f.Clock.Now()) })
	ok(t, err == nil, "mark awaiting: %v", err)
	f.runSrv(health.JobEvaluate)
	timer := f.LastJob(health.JobEvaluate)
	f.MustJobState(timer, jobs.Queued)
	ok(t, f.Health().Health == health.Unknown, "expected a delayed evaluation")

	f.runExt(health.ExternalScheduled)
	h := f.Health()
	ok(t, h.Health == health.Blocked && health.ParseDetail(h.Detail).Awaiting == "", "did not evaluate the last answer")
	ok(t, f.Count(`SELECT count(*) FROM jobs WHERE id = ?`, timer) == 0, "unused evaluation timer still present")
}

func TestScheduledSkipWaitsForAnOverlappingOnDemandCheck(t *testing.T) {
	f := newFixture(t)
	f.setNodes()
	f.External(nil, []bool{false})
	f.Tick(15 * time.Minute)
	f.Self(health.SelfUnreachable)
	f.StallSmoke(true)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	f.Svc.CheckHost = func() *checkhost.Client {
		<-gate
		return f.CH.Client()
	}
	f.enqueue(health.JobProxytest, map[string]any{"server_id": f.ID})
	ok(t, f.waitJob(health.JobProxytest).State == jobs.Succeeded, "proxy test failed")
	f.WaitFor("running on-demand check", func() bool {
		return f.Count(`SELECT count(*) FROM jobs WHERE type = ? AND state = 'running'`, health.JobExternal) == 1
	})
	deadline := db.At(f.Clock.Now().Add(health.WaitForExternal))

	f.Tick(time.Minute)
	// A scheduled job already claimed by a worker cannot coalesce with the new check.
	f.enqueue(health.JobExternal, map[string]any{"server_id": f.ID, "kind": health.ExternalScheduled})
	ok(t, f.waitJob(health.JobExternal).State == jobs.Succeeded, "scheduled job failed")
	ok(t, f.Health().Health == health.Unknown && health.ParseDetail(f.Health().Detail).Awaiting != "", "scheduled job decided before the on-demand answer")
	ok(t, f.Count(`SELECT count(*) FROM jobs WHERE type = ? AND state = 'queued' AND run_after = ?`, health.JobEvaluate, deadline) == 1, "scheduled job changed the deadline")
	release()
	f.Drain()
	ok(t, f.Health().Health == health.Blocked && len(f.CH.Checks()) == 1, "on-demand answer did not decide the verdict")
}

func TestTransitionsOutageAndCrossings(t *testing.T) {
	f := newFixture(t)
	ok(t, f.Health().Health == health.Unknown, "initial")
	f.Healthy()
	ok(t, len(f.Changes()) == 1 && f.Changes()[0].Payload["from"] == "unknown" && f.Notifying("server.health_changed") == 0, "first")
	f.round(5*time.Minute, func() { f.Proxy("main", false, "stalled", "no data for 5s after 16 KB received", 0, 0) })
	ok(t, f.Health().Health == health.Healthy && f.Health().CandidateCount == 1, "1 fail")
	f.round(150*time.Second, func() { f.Self(health.SelfOK) })
	ok(t, f.Health().CandidateCount == 1, "uncounted self")
	f.round(5*time.Minute, func() { f.Proxy("main", true, "", "", 200, 8000) })
	ok(t, f.Health().Health == health.Healthy && f.Health().CandidateCount == 0 && len(f.Changes()) == 1, "recovery")
	f.round(time.Minute, func() { f.Self(health.SelfHostKey); f.Proxy("main", true, "", "", 200, 8000) })
	ok(t, f.Health().Health == health.Unknown && strings.Contains(f.Reason(), "Host key changed") && f.Notifying("server.health_changed") == 0, "host key")

	typ, found := f.App.Events.Lookup("server.health_changed")
	ok(t, found, "event")
	for _, c := range []struct {
		from, to string
		want     bool
	}{
		{"healthy", "blocked", true}, {"degraded", "down", true}, {"blocked", "healthy", true}, {"down", "healthy", true},
		{"unknown", "healthy", false}, {"degraded", "healthy", false}, {"healthy", "degraded", false}, {"healthy", "unknown", false}, {"healthy", "paused", false}, {"paused", "unknown", false},
	} {
		ok(t, typ.NotifyIf(map[string]any{"from": c.from, "to": c.to}) == c.want, "%s->%s", c.from, c.to)
	}

	for _, tc := range []struct {
		name, wantState string
		wantNotify      int
		wants           []string
		checkNotif      bool
		round           func(*fixture)
	}{
		{"degraded slow", health.Degraded, 0, []string{"2.4 s"}, false, func(f *fixture) { f.Proxy("main", true, "", "", 2400, 8000) }},
		{"blocked abroad", health.Blocked, 1, []string{"stalled", "16 KB", "Germany and Netherlands", "0/3 Russian nodes connect"}, true, func(f *fixture) {
			f.Self(health.SelfOK)
			f.External([]bool{false, false, false}, []bool{true, true, false})
			f.Proxy("main", false, "stalled", "no data for 5s after 16 KB received", 0, 0)
		}},
		{"blocked unconfirmed", health.Blocked, 1, []string{"unconfirmed from abroad"}, false, func(f *fixture) { f.Self(health.SelfOK); f.Proxy("main", false, "stalled", "no data", 0, 0) }},
		{"down unreachable", health.Down, 1, []string{"Unreachable from home and from 3/3 nodes abroad"}, false, func(f *fixture) {
			f.Self(health.SelfUnreachable)
			f.External([]bool{false, false, false}, []bool{false, false, false})
			f.Proxy("main", false, "tcp-timeout", "dial tcp: i/o timeout", 0, 0)
		}},
		{"down stack broken", health.Down, 1, []string{"Stack broken: xray container not running"}, false, func(f *fixture) {
			f.Self(health.SelfStackFailed, health.Failure{Kind: "compose-running", Message: "xray: exited"})
			f.Proxy("main", false, "http-error", "EOF", 0, 0)
		}},
	} {
		f.reset()
		f.Healthy()
		for i := range 2 {
			f.round(5*time.Minute, func() { tc.round(f) })
			ok(t, i != 0 || (f.Health().Health == health.Healthy && f.Health().CandidateCount == 1), "%s round 1", tc.name)
		}
		ok(t, f.Health().Health == tc.wantState && f.Notifying("server.health_changed") == tc.wantNotify, "%s got %s", tc.name, f.Health().Health)
		for _, w := range tc.wants {
			ok(t, strings.Contains(f.Reason(), w), "%s reason %q missing %q", tc.name, f.Reason(), w)
		}
		if tc.checkNotif {
			msg, has, err := f.Mod.RenderNotification(bg, f.Changes()[1], f.App.I18n.Localizer(i18n.EN, nil))
			ok(t, err == nil && has && msg.Emoji == "🟣" && strings.Contains(msg.Title, "is blocked") && strings.Contains(msg.Body, "16 KB"), "notif")
		}
	}

	f.reset()
	f.AddEndpoint("backup")
	f.round(0, func() {
		f.Self(health.SelfOK)
		f.Proxy("main", true, "", "", 200, 8000)
		f.Proxy("backup", false, "stalled", "no data", 0, 0)
	})
	ok(t, f.Health().Health == health.Degraded && strings.Contains(f.Reason(), "Endpoint backup fails"), "multi-endpoint")

	// Home outage, recovery, foreign unreachable, reminders, cert/disk crossings.
	fo := newFixture(t)
	fo.Healthy()
	fo.round(5*time.Minute, func() { fo.Self(health.SelfOK); fo.Proxy("main", false, "stalled", "x", 0, 0) })
	ok(t, fo.Health().CandidateCount == 1, "candidate")
	fo.SetRef("/dom", false)
	fo.Tick(time.Minute)
	fo.run(health.JobReference, map[string]any{})
	ok(t, fo.home() == "offline" && len(fo.Events("health.home_offline")) == 1 && fo.Notifying("health.home_offline") == 0, "offline")
	for range 3 {
		fo.round(5*time.Minute, func() { fo.Self(health.SelfUnreachable); fo.Proxy("main", false, "tcp-timeout", "outage", 0, 0) })
	}
	ok(t, fo.Health().Health == health.Healthy && fo.Notifying("server.health_changed") == 0, "moved during outage")
	fo.SetRef("/dom", true)
	fo.Tick(time.Minute)
	fo.run(health.JobReference, map[string]any{})
	ok(t, fo.Health().CandidateCount == 0, "candidate survived")
	for i := range 2 {
		fo.round(5*time.Minute, func() { fo.Self(health.SelfOK); fo.Proxy("main", false, "stalled", "x", 0, 0) })
		ok(t, i != 0 || (fo.Health().Health == health.Healthy && fo.Health().CandidateCount == 1), "after recovery 1")
	}
	ok(t, fo.Health().Health == health.Blocked, "blocked")
	fo.Tick(23 * time.Hour)
	fo.run(health.JobReminders, map[string]any{})
	ok(t, len(fo.Events("server.still_unhealthy")) == 0, "early remind")
	fo.Tick(2 * time.Hour)
	fo.run(health.JobReminders, map[string]any{})
	fo.run(health.JobReminders, map[string]any{})
	ok(t, len(fo.Events("server.still_unhealthy")) == 1 && fo.Events("server.still_unhealthy")[0].Payload["state"] == "blocked" && fo.Notifying("server.still_unhealthy") == 1, "reminded")

	fo.SetRef("/for", false)
	fo.run(health.JobReference, map[string]any{})
	fo.run(health.JobReference, map[string]any{})
	ok(t, fo.home() == "foreign-unreachable" && len(fo.Events("health.foreign_unreachable")) == 1 && fo.Notifying("health.foreign_unreachable") == 1, "foreign")
	fo.Tick(12 * time.Minute)
	fo.SetRef("/for", true)
	fo.run(health.JobReference, map[string]any{})
	ok(t, len(fo.Events("health.home_recovered")) == 2 && fo.Events("health.home_recovered")[0].Payload["duration"] == "12m0s" && fo.Notifying("health.home_recovered") == 2, "recovered")

	fc := newFixture(t)
	fc.VPS.CertDaysLeft = 10
	l := fc.selfcheck()
	fc.selfcheck()
	ok(t, len(fc.Events("server.cert_expiring")) == 1 && fc.Events("server.cert_expiring")[0].Payload["days_left"] == float64(10) && l.Class == health.SelfOK, "cert 1")
	fc.VPS.CertDaysLeft = 89
	fc.selfcheck()
	fc.VPS.CertDaysLeft = 9
	fc.selfcheck()
	ok(t, len(fc.Events("server.cert_expiring")) == 2 && fc.Notifying("server.cert_expiring") == 2, "cert 2")
	fc.VPS.DiskFreePct = 8
	fc.selfcheck()
	fc.selfcheck()
	ok(t, len(fc.Events("server.disk_low")) == 1 && fc.Events("server.disk_low")[0].Payload["free_pct"] == float64(8), "disk 1")
	fc.VPS.DiskFreePct = 60
	fc.selfcheck()
	fc.VPS.DiskFreePct = 7
	fc.selfcheck()
	ok(t, len(fc.Events("server.disk_low")) == 2, "disk 2")
}

func TestSelfCheckRoundsPauseExternalAndPrevious(t *testing.T) {
	t.Run("selfcheck, busy skip, delay, non-active, pause", func(t *testing.T) {
		f := newFixture(t)
		l := f.selfcheck()
		s, has, err := store.LastSample(bg, f.App.DB.R, f.ID)
		ok(t, l.Class == health.SelfOK && l.OK && !l.Inconclusive && err == nil && has && s.MemTotal != 0 && !s.CPUPct.Valid, "ok selfcheck")
		f.VPS.SetService("certbot", "exited")
		ok(t, f.selfcheck().Class == health.SelfStackFailed, "exited")
		f.VPS.SetService("certbot", "running")
		f.VPS.BlockLogins("proxier", true)
		ok(t, f.selfcheck().Class == health.SelfUnreachable, "blocked ssh")

		fb := newFixture(t)
		fb.Healthy()
		before := fb.Health()
		rel := fb.holdRestart()
		fb.enqueue(health.JobRound, map[string]any{})
		ok(t, fb.waitJob(health.JobRound).State == jobs.Succeeded && fb.jobs(health.JobSelfcheck)+fb.jobs(health.JobProxytest) == 0, "busy round")
		rel()
		fb.Drain()
		ok(t, fb.Health().Health == before.Health && fb.Health().CandidateCount == before.CandidateCount && len(fb.Changes()) == 1, "busy moved")

		fd := newFixture(t)
		fd.Svc.ProxyDelay = 150 * time.Second
		fd.enqueue(health.JobRound, map[string]any{})
		fd.WaitFor("selfcheck", func() bool { return fd.resN("self") == 1 && fd.jobs(health.JobProxytest) == 1 })
		time.Sleep(50 * time.Millisecond)
		ok(t, fd.resN("proxy") == 0, "proxytest early")
		fd.Tick(150 * time.Second)
		fd.WaitFor("proxytest", func() bool { return fd.resN("proxy") == 1 })
		fd.Drain()
		ok(t, fd.Health().Health == health.Healthy, "delayed healthy")
		rel2 := fd.holdRestart()
		fd.Tick(time.Minute)
		beforeProxy := fd.resN("proxy")
		fd.enqueue(health.JobProxytest, map[string]any{"server_id": fd.ID})
		ok(t, fd.waitJob(health.JobProxytest).State == jobs.Succeeded && fd.resN("proxy") == beforeProxy, "proxytest while busy")
		rel2()
		fd.Drain()

		var ids []int64
		for i, st := range []string{"provisioning", "failed", "retired"} {
			res, _ := fd.App.DB.W.Exec(`INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at) VALUES ('NL', ?, ?, ?, 'h', 'h', ?, ?, 1, '2026-10-07T00:00:00.000Z')`, 20+i, "x-"+st, "203.0.113.2"+string(rune('0'+i)), st, fd.TemplateID)
			id, _ := res.LastInsertId()
			ids = append(ids, id)
		}
		got, _ := store.CheckableServerIDs(bg, fd.App.DB.R)
		fd.Svc.ProxyDelay = 0
		fd.enqueue(health.JobRound, map[string]any{})
		fd.waitJob(health.JobRound)
		var subjects []string
		_ = fd.App.DB.R.Select(&subjects, `SELECT DISTINCT subject_id FROM jobs WHERE type IN (?, ?)`, health.JobSelfcheck, health.JobProxytest)
		ok(t, len(got) == 1 && got[0] == fd.ID && len(subjects) == 1 && subjects[0] == sid(fd.ID), "non-active")
		for _, id := range ids {
			_ = fd.Svc.Evaluate(bg, id, "test")
			h, _ := store.GetHealth(bg, fd.App.DB.R, id)
			ok(t, h.Health == "", "non-active %d", id)
		}

		fp := newFixture(t)
		fp.Healthy()
		_ = fp.Svc.Pause(bg, []int64{fp.ID}, time.Hour, false, "admin")
		ok(t, fp.Health().Health == health.Paused && !fp.Health().PausedUntil.IsZero() && len(fp.Events("server.checks_paused")) == 1, "paused")
		fp.enqueue(health.JobRound, map[string]any{})
		fp.waitJob(health.JobRound)
		fp.round(0, func() { fp.Self(health.SelfUnreachable); fp.Proxy("main", false, "tcp-timeout", "x", 0, 0) })
		ok(t, fp.jobs(health.JobSelfcheck) == 0 && fp.Health().Health == health.Paused, "paused moved")
		fp.Tick(time.Hour + time.Second)
		fp.WaitFor("timer", func() bool { return len(fp.Events("server.checks_resumed")) == 1 })
		fp.Drain()
		ok(t, fp.Health().PausedUntil.IsZero() && fp.Health().Health == health.Healthy && fp.Events("server.checks_resumed")[0].Payload["by"] == "timer" && fp.jobs(health.JobSelfcheck) == 1 && fp.jobs(health.JobProxytest) == 1, "timer resume")
		_ = fp.Svc.Pause(bg, []int64{fp.ID}, 24*time.Hour, false, "admin")
		resumes, _ := fp.App.Jobs.List(bg, jobs.Filter{Type: health.JobResume, Limit: 50})
		_ = fp.Svc.Resume(bg, fp.ID, "admin")
		fp.MustJobState(resumes[0].ID, jobs.Cancelled)
		fp.Drain()
		ok(t, fp.Events("server.checks_resumed")[0].Payload["by"] == "member" && fp.Health().Health == health.Healthy, "manual resume")
		_ = fp.Svc.Pause(bg, []int64{fp.ID}, 6*time.Hour, false, "admin")
		fp.Tick(time.Hour)
		fp.enqueue(health.JobResume, map[string]any{"server_id": fp.ID})
		ok(t, fp.waitJob(health.JobResume).State == jobs.Succeeded && fp.Health().Health == health.Paused, "stale resume")
	})

	t.Run("external answer withdraws the fallback", func(t *testing.T) {
		f := newFixture(t)
		f.setNodes()
		f.Healthy()
		host := f.Server(f.ID).IP + ":443"
		for _, n := range []string{"de1.node.check-host.net", "nl1.node.check-host.net"} {
			f.CH.Set(host, n, checkhosttest.Answer{MS: 30})
		}
		for _, n := range []string{"ru1.node.check-host.net", "ru2.node.check-host.net", "ru3.node.check-host.net"} {
			f.CH.Set(host, n, checkhosttest.Answer{Error: "Connection timed out"})
		}
		f.Tick(25 * time.Minute)
		f.External([]bool{true, true, true}, []bool{true, true, true})
		f.Tick(25 * time.Minute)
		f.Self(health.SelfOK)
		f.StallSmoke(true)
		// Hold the answer until the proxy test has queued its fallback.
		answer := make(chan struct{})
		release := sync.OnceFunc(func() { close(answer) })
		t.Cleanup(release)
		f.Svc.CheckHost = func() *checkhost.Client { <-answer; return f.CH.Client() }
		f.enqueue(health.JobProxytest, map[string]any{"server_id": f.ID})
		f.WaitFor("fallback timer", func() bool { return f.jobs(health.JobEvaluate) == 1 })

		// Subscribe before the check answers. The job page must stop showing
		// the timer as queued even though there is no final job row.
		srv := httptest.NewServer(f.Handler)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), testwait.For(30*time.Second))
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/jobs/"+sid(f.LastJob(health.JobEvaluate))+"/stream", nil)
		ok(t, err == nil, "stream request: %v", err)
		req.AddCookie(f.Login.Cookie)
		resp, err := srv.Client().Do(req)
		ok(t, err == nil, "open stream: %v", err)
		release()
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ok(t, err == nil && strings.Contains(string(body), "event: done\ndata: removed\n"), "timer stream did not finish: %v", err)
		f.Drain()
		h := f.Health()
		ok(t, len(f.CH.Checks()) == 1 && health.ParseDetail(h.Detail).Awaiting == "" && h.Candidate.String == health.Blocked && h.CandidateCount == 1, "on-demand")
		ok(t, f.jobs(health.JobEvaluate) == 0, "answered check left a fallback job in history")
	})

	t.Run("external fallback deadline", func(t *testing.T) {
		fw := newFixture(t)
		fw.Healthy()
		fw.Tick(5 * time.Minute)
		mark := func() {
			t.Helper()
			if err := fw.App.DB.Write(bg, func(tx *sqlx.Tx) error { return fw.Svc.MarkAwaiting(bg, tx, fw.ID, fw.Clock.Now()) }); err != nil {
				t.Fatal(err)
			}
		}
		mark()
		before := fw.Health()
		fw.round(30*time.Second, func() { fw.Self(health.SelfOK); fw.Proxy("main", false, "stalled", "x", 0, 0) })
		after := fw.Health()
		ok(t, after.CandidateCount == before.CandidateCount && after.Candidate == before.Candidate && fw.jobs(health.JobEvaluate) == 1, "waiting")
		fw.Tick(time.Minute)
		mark()
		fw.Eval()
		fw.Drain()
		ok(t, fw.Health().Candidate == before.Candidate && fw.jobs(health.JobEvaluate) == 1, "fallback ran early")
		fw.Tick(30 * time.Second)
		fw.App.Jobs.Kick()
		fw.Drain()
		ok(t, fw.Health().Candidate.String == health.Blocked && fw.jobs(health.JobEvaluate) == 1, "fallback missed its deadline")
	})

	t.Run("external, budget, route around, previous IPs", func(t *testing.T) {
		fw := newFixture(t)
		fw.setNodes()
		fw.Healthy()
		fw.CH.Fail(503)
		for range 2 {
			fw.Tick(5 * time.Minute)
			fw.Self(health.SelfOK)
			fw.Proxy("main", false, "stalled", "x", 0, 0)
			fw.runExt(health.ExternalOnDemand)
		}
		fw.Eval()
		ok(t, fw.extN("unavailable") > 0 && fw.Health().Health == health.Blocked && strings.Contains(fw.Reason(), "unconfirmed from abroad"), "503")

		fb := newFixture(t)
		fb.setNodes()
		fb.Healthy()
		fb.runExt(health.ExternalOnDemand)
		fb.Tick(5 * time.Minute)
		fb.runExt(health.ExternalOnDemand)
		ok(t, fb.extN("skipped") == 1 && len(fb.CH.Checks()) == 1, "10m")
		fb.Tick(19*time.Minute - time.Millisecond)
		fb.runExt(health.ExternalScheduled)
		st, err := fb.Svc.Load(bg, fb.ID, fb.Clock.Now())
		ok(t, err == nil && st.External == nil && fb.extN("skipped") == 1 && len(fb.CH.Checks()) == 1, "scheduled skip after an on-demand refusal")
		fb.Tick(time.Millisecond)
		fb.runExt(health.ExternalScheduled)
		ok(t, len(fb.CH.Checks()) == 2, "scheduled check at 24m")
		_ = fb.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.external_hourly_cap": "2"})
		fb.Tick(30 * time.Minute)
		fb.runExt(health.ExternalScheduled)
		st, err = fb.Svc.Load(bg, fb.ID, fb.Clock.Now())
		ok(t, err == nil && len(fb.CH.Checks()) == 2 && fb.extN("skipped") == 2 && st.External == nil, "cap")

		fr := newFixture(t)
		fr.setNodes()
		fr.External(nil, []bool{true})
		fr.Tick(25 * time.Minute)
		fr.CH.Block(true)
		var through []string
		var mu sync.Mutex
		fr.Svc.Dial = func(_ context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
			mu.Lock()
			through = append(through, e.Host)
			mu.Unlock()
			return func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, fr.CH.Addr())
			}, io.NopCloser(nil), nil
		}
		fr.runExt(health.ExternalScheduled)
		var detail string
		ok(t, fr.App.DB.R.Get(&detail, `SELECT detail FROM servers_check_results WHERE kind = 'external' AND class = 'unavailable'`) == nil &&
			strings.Contains(detail, "no server is healthy to go through") && len(through) == 0 && len(fr.CH.Checks()) == 0, "no peer")
		fr.Tick(time.Minute)
		fr.runExt(health.ExternalScheduled)
		st, err = fr.Svc.Load(bg, fr.ID, fr.Clock.Now())
		ok(t, err == nil && st.External == nil && fr.resN("external") == 2, "scheduled skip revived answers before an unavailable check")
		fr.Healthy()
		other := fr.AddServer("10.77.0.2")
		fr.Exec(`UPDATE servers_servers SET health = 'healthy' WHERE id = ?`, other)
		fr.Tick(30 * time.Minute)
		fr.runExt(health.ExternalScheduled)
		ok(t, len(fr.CH.Checks()) == 1 && fr.Count(`SELECT count(*) FROM servers_check_results WHERE kind = 'external' AND server_id = ? AND at = ? AND ok = 1`, fr.ID, fr.at()) == 6 &&
			len(through) == 1 && through[0] == fr.Server(other).ProxyHostname && strings.Contains(fr.Log(fr.LastJob(health.JobExternal)), "asked through "+fr.Server(other).Name), "route around")

		keep := func(fx *fixture) {
			_ = fx.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.AddPreviousIP(bg, tx, fx.ID, prevIP, fx.at()) })
		}
		runPrev := func(fx *fixture) { fx.runSrv(health.JobPreviousTest); fx.Tick(time.Minute) }
		prevOf := func(fx *fixture) store.PreviousIP { p, _ := store.PreviousIPs(bg, fx.App.DB.R, fx.ID); return p[0] }

		fp := newFixture(t)
		keep(fp)
		fp.BlockIP(prevIP, true)
		runPrev(fp)
		ev := fp.Events("server.previous_ip_changed")
		r, has, _ := store.LatestPreviousResult(bg, fp.App.DB.R, prevOf(fp).ID)
		ok(t, prevOf(fp).State == store.PreviousFails && len(ev) == 1 && ev[0].Payload["from"] == "unknown" && ev[0].Payload["to"] == "fails" &&
			ev[0].Payload["error"] != "" && fp.Notifying("server.previous_ip_changed") == 0 && has && !r.OK && r.Class == "stalled" && health.ParsePreviousDetail(r.Detail).FirstError() != "", "first fail")
		fp.BlockIP(prevIP, false)
		runPrev(fp)
		ok(t, prevOf(fp).State == store.PreviousFails && prevOf(fp).CandidateCount == 1, "1 pass")
		runPrev(fp)
		ok(t, prevOf(fp).State == store.PreviousWorks && fp.Notifying("server.previous_ip_changed") == 1, "2 passes")
		fp.BlockIP(prevIP, true)
		runPrev(fp)
		fp.BlockIP(prevIP, false)
		runPrev(fp)
		ok(t, prevOf(fp).State == store.PreviousWorks && prevOf(fp).CandidateCount == 0 && len(fp.Events("server.previous_ip_changed")) == 2, "flap")

		fo := newFixture(t)
		keep(fo)
		fo.BlockIP(prevIP, true)
		fo.SetRef("/dom", false)
		fo.run(health.JobReference, map[string]any{})
		runPrev(fo)
		ro, hasO, _ := store.LatestPreviousResult(bg, fo.App.DB.R, prevOf(fo).ID)
		ok(t, prevOf(fo).State == store.PreviousUnknown && hasO && ro.Inconclusive, "offline")
		fo.SetRef("/dom", true)
		fo.run(health.JobReference, map[string]any{})
		fo.Exec(`DELETE FROM servers_previous_ip_results`)
		_ = fo.Svc.Pause(bg, []int64{fo.ID}, 0, true, "member:1")
		runPrev(fo)
		_, hasP, _ := store.LatestPreviousResult(bg, fo.App.DB.R, prevOf(fo).ID)
		idsP, _ := store.ServersWithPreviousIPs(bg, fo.App.DB.R)
		ok(t, !hasP && len(idsP) == 0, "paused prev")

		fa := newFixture(t)
		const altHost = "alt.example.org"
		_ = fa.Mod.Deploy.AddAddress(bg, fa.ID, "10.77.0.9", altHost, "member:1")
		fa.AddEndpoint("alt")
		fa.Exec(`UPDATE servers_endpoints SET host = ? WHERE server_id = ? AND key = 'alt'`, altHost, fa.ID)
		fa.ProxyAccepts(func(e endpoint.Endpoint) bool { return e.Host != altHost })
		keep(fa)
		runPrev(fa)
		ra, hasA, _ := store.LatestPreviousResult(bg, fa.App.DB.R, prevOf(fa).ID)
		ok(t, hasA && ra.OK && len(health.ParsePreviousDetail(ra.Detail).Endpoints) == 1, "alt addr")

		fa.Exec(`DELETE FROM servers_endpoints WHERE key = 'alt'`)
		fa.Healthy()
		fa.Tick(time.Second)
		_ = fa.App.DB.Write(bg, func(tx *sqlx.Tx) error {
			_ = store.SetServerIP(bg, tx, fa.ID, "10.77.0.5", fa.at())
			return fa.Svc.ResetForIPChange(bg, tx, fa.ID, "job:9")
		})
		fa.Tick(time.Second)
		fa.Eval()
		ok(t, fa.Health().Health == health.Unknown, "old results counted")
		fa.round(0, func() { fa.Self(health.SelfOK); fa.Proxy("main", true, "", "", 200, 8000) })
		ok(t, fa.Health().Health == health.Healthy, "new IP failed")
	})
}
