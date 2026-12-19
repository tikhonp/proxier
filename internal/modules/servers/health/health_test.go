package health_test

import (
	"context"
	"encoding/json"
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
)

var bg = context.Background()

const prevIP = "198.51.100.7"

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
	f := &fixture{
		Harness: h, ID: id,
		Clock: dbtest.NewClock(time.Now().UTC().Truncate(time.Millisecond)),
		Svc:   h.Mod.Health, refOK: map[string]bool{"/dom": true, "/for": true},
	}
	f.Svc.Now, f.Svc.EvalDelay, f.Svc.ProxyDelay = f.Clock.Now, 2*time.Minute, 0
	ref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.refMu.Lock()
		ok := f.refOK[r.URL.Path]
		f.refMu.Unlock()
		if !ok {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ref.Close)
	if err := h.App.Settings.Set(bg, "admin", "servers", map[string]string{
		"servers.reference_domestic": ref.URL + "/dom", "servers.reference_foreign": ref.URL + "/for",
	}); err != nil {
		t.Fatal(err)
	}
	h.StopJobs()
	h.App.Jobs.Now = f.Clock.Now
	for _, s := range f.Svc.Schedules() {
		_ = h.App.Jobs.SetScheduleEnabled(bg, s.Name, false, "test")
	}
	h.StartJobs()
	return f
}

func js(v any) string     { b, _ := json.Marshal(v); return string(b) }
func sid(id int64) string { return strconv.FormatInt(id, 10) }
func jobsRequest(typ string) jobs.Request {
	return jobs.Request{Type: typ, CreatedBy: "test", Payload: map[string]any{}}
}
func homeOf(f *fixture) (string, db.Time, error) { return store.GetHome(bg, f.App.DB.R) }

func (f *fixture) SetRef(path string, ok bool) { f.refMu.Lock(); f.refOK[path] = ok; f.refMu.Unlock() }
func (f *fixture) at() db.Time                 { return db.At(f.Clock.Now()) }
func (f *fixture) Tick(d time.Duration)        { f.Clock.Advance(d) }
func (f *fixture) countJobs(typ string) int {
	return f.Count(`SELECT count(*) FROM jobs WHERE type = ?`, typ)
}
func (f *fixture) countResults(kind string) int {
	return f.Count(`SELECT count(*) FROM servers_check_results WHERE kind = ? AND server_id = ?`, kind, f.ID)
}
func (f *fixture) externalRows(class string) int {
	return f.Count(`SELECT count(*) FROM servers_check_results WHERE kind = 'external' AND class = ?`, class)
}
func (f *fixture) insert(r store.CheckResult) {
	f.T.Helper()
	r.ServerID, r.At = f.ID, f.at()
	if err := f.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.InsertCheckResult(bg, tx, r) }); err != nil {
		f.T.Fatal(err)
	}
}
func (f *fixture) Proxy(key string, ok bool, class, errText string, firstByteMS, kbps int) {
	f.T.Helper()
	f.insert(store.CheckResult{Kind: "proxy", EndpointKey: key, Vantage: "home", OK: ok, Class: class,
		Detail: js(map[string]any{"error": errText, "first_byte_ms": firstByteMS, "kbps": kbps, "connect_ms": 40})})
}
func (f *fixture) ProxyOK(key string) { f.T.Helper(); f.Proxy(key, true, "", "", 200, 8000) }
func (f *fixture) ProxyFail(key, class, errText string) {
	f.T.Helper()
	f.Proxy(key, false, class, errText, 0, 0)
}
func (f *fixture) Eval() {
	f.T.Helper()
	if err := f.Svc.Evaluate(bg, f.ID, "test"); err != nil {
		f.T.Fatal(err)
	}
}
func (f *fixture) Health() store.Health {
	f.T.Helper()
	h, err := store.GetHealth(bg, f.App.DB.R, f.ID)
	if err != nil {
		f.T.Fatal(err)
	}
	return h
}
func (f *fixture) Changes() []events.Event {
	l := f.Events("server.health_changed")
	slices.Reverse(l)
	return l
}
func (f *fixture) runJob(typ string) {
	f.T.Helper()
	_, _ = f.App.Jobs.EnqueueNow(bg, jobsRequest(typ))
	f.Drain()
}

func (f *fixture) Self(class string, failing ...health.Failure) {
	f.T.Helper()
	checks := []map[string]any{{"kind": "disk-free", "pass": true, "message": "60% free"}}
	for _, x := range failing {
		checks = append(checks, map[string]any{"kind": x.Kind, "pass": false, "message": x.Message})
	}
	f.insert(store.CheckResult{Kind: "self", Vantage: "home", OK: class == health.SelfOK, Class: class,
		Detail: js(map[string]any{"checks": checks, "error": map[string]string{health.SelfUnreachable: "i/o timeout"}[class]})})
}

func (f *fixture) External(ru, abroad []bool) {
	f.T.Helper()
	at := f.at()
	_ = f.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		put := func(node, region, country string, ok bool) error {
			class := ""
			if !ok {
				class = "timeout"
			}
			return store.InsertCheckResult(bg, tx, store.CheckResult{
				ServerID: f.ID, Kind: "external", Vantage: node, At: at, OK: ok, Class: class,
				Detail: js(map[string]any{"region": region, "country": country, "ms": 30}),
			})
		}
		for i, ok := range ru {
			_ = put("ru"+strconv.Itoa(i+1)+".node.check-host.net", "ru", "ru", ok)
		}
		for i, ok := range abroad {
			_ = put([]string{"de1", "nl1", "fi1"}[i]+".node.check-host.net", "abroad", []string{"de", "nl", "fi"}[i], ok)
		}
		return nil
	})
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

func (f *fixture) ReasonText() string {
	if c := f.Changes(); len(c) > 0 {
		s, _ := c[len(c)-1].Payload["reason"].(string)
		return s
	}
	return ""
}

func (f *fixture) Healthy() {
	f.T.Helper()
	f.Self(health.SelfOK)
	f.ProxyOK("main")
	f.Eval()
	if got := f.Health().Health; got != health.Healthy {
		f.T.Fatalf("health %s", got)
	}
}

func (f *fixture) AddEndpoint(key string) {
	f.T.Helper()
	rows, _ := store.Endpoints(bg, f.App.DB.R, f.ID)
	eps, _ := sealed.OpenEndpoints(f.App.Vault, rows)
	e := eps[0]
	e.Key, e.Params, e.DisplayName = key, map[string]string{"path": "/other", "sni": e.Host}, key
	sealedRows := sealed.SealEndpoints(f.App.Vault, f.ID, append(eps, e))
	for i := range sealedRows {
		sealedRows[i].Position = i
	}
	_ = f.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.ReplaceEndpoints(bg, tx, f.ID, sealedRows, f.at()) })
}

func (f *fixture) selfcheck() {
	f.T.Helper()
	f.Tick(time.Second)
	_, _ = f.App.Jobs.EnqueueNow(bg, jobs.Request{Type: health.JobSelfcheck, ResourceKey: "server:" + sid(f.ID), CreatedBy: "test", Payload: map[string]any{"server_id": f.ID}})
	f.Drain()
}

func (f *fixture) latestSelf() store.CheckResult {
	f.T.Helper()
	rs, err := store.LatestResults(bg, f.App.DB.R, f.ID, "self")
	if err != nil || len(rs) != 1 {
		f.T.Fatalf("self results %v %v", rs, err)
	}
	return rs[0]
}

func (f *fixture) waitJob(typ string) jobs.Job {
	f.T.Helper()
	var j jobs.Job
	f.WaitFor(typ, func() bool {
		id := f.LastJob(typ)
		if id == 0 {
			return false
		}
		j, _ = f.App.Jobs.Job(bg, id)
		return j.State == jobs.Succeeded || j.State == jobs.Failed
	})
	return j
}

func (f *fixture) holdRestart() func() {
	f.T.Helper()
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

func (f *fixture) queueExternal(kind string) {
	_, _ = f.App.Jobs.EnqueueNow(bg, jobs.Request{Type: health.JobExternal, Subject: store.ServerSubject(f.ID), CreatedBy: "test", Payload: map[string]any{"server_id": f.ID, "kind": kind}})
}

func (f *fixture) queueProxytest() error {
	_, err := f.App.Jobs.EnqueueNow(bg, jobs.Request{Type: health.JobProxytest, Subject: store.ServerSubject(f.ID), CreatedBy: "test", Payload: map[string]any{"server_id": f.ID}})
	return err
}

func newCatalogLocalizer(t *testing.T) *i18n.Localizer {
	t.Helper()
	cat := i18n.NewCatalog()
	_ = cat.Add("servers", servers.New().Messages())
	return cat.Localizer(i18n.EN, time.UTC)
}

func TestSelfCheckAndRoundScheduling(t *testing.T) {
	t.Run("selfcheck results and sample", func(t *testing.T) {
		f := newFixture(t)
		f.selfcheck()
		if l := f.latestSelf(); l.Class != health.SelfOK || !l.OK || l.Inconclusive {
			t.Fatalf("ok selfcheck: %+v", l)
		}
		if s, ok, err := store.LastSample(bg, f.App.DB.R, f.ID); err != nil || !ok || s.MemTotal == 0 || s.CPUPct.Valid {
			t.Fatalf("sample: %+v %v %v", s, ok, err)
		}
		f.VPS.SetService("certbot", "exited")
		f.selfcheck()
		if l := f.latestSelf(); l.Class != health.SelfStackFailed || l.OK {
			t.Fatalf("exited service: %+v", l)
		}
		f.VPS.SetService("certbot", "running")
		f.VPS.BlockLogins("proxier", true)
		f.selfcheck()
		if f.latestSelf().Class != health.SelfUnreachable {
			t.Fatal("blocked ssh not unreachable")
		}
	})

	t.Run("busy server skipped by round", func(t *testing.T) {
		fb := newFixture(t)
		fb.Healthy()
		before := fb.Health()
		release := fb.holdRestart()
		_, _ = fb.App.Jobs.EnqueueNow(bg, jobsRequest(health.JobRound))
		if j := fb.waitJob(health.JobRound); j.State != jobs.Succeeded || fb.countJobs(health.JobSelfcheck)+fb.countJobs(health.JobProxytest) != 0 {
			t.Fatalf("busy round: %s", j.State)
		}
		release()
		fb.Drain()
		if after := fb.Health(); after.Health != before.Health || after.CandidateCount != before.CandidateCount || len(fb.Changes()) != 1 {
			t.Fatalf("busy moved state: %+v -> %+v", before, after)
		}
	})

	t.Run("proxy delay and busy skip", func(t *testing.T) {
		fd := newFixture(t)
		fd.Svc.ProxyDelay = 150 * time.Second
		_, _ = fd.App.Jobs.EnqueueNow(bg, jobsRequest(health.JobRound))
		fd.WaitFor("selfcheck", func() bool { return fd.countResults("self") == 1 })
		fd.WaitFor("proxytest queued", func() bool { return fd.countJobs(health.JobProxytest) == 1 })
		time.Sleep(50 * time.Millisecond)
		if fd.countResults("proxy") != 0 {
			t.Fatal("proxytest ran before delay")
		}
		fd.Tick(150 * time.Second)
		fd.WaitFor("proxytest", func() bool { return fd.countResults("proxy") == 1 })
		fd.Drain()
		if fd.Health().Health != health.Healthy {
			t.Fatalf("health = %s", fd.Health().Health)
		}
		release2 := fd.holdRestart()
		fd.Tick(time.Minute)
		beforeProxy := fd.countResults("proxy")
		_ = fd.queueProxytest()
		fd.WaitFor("proxytest done", func() bool {
			j, _ := fd.App.Jobs.Job(bg, fd.LastJob(health.JobProxytest))
			return j.State == jobs.Succeeded
		})
		if fd.countResults("proxy") != beforeProxy {
			t.Error("proxytest stored while busy")
		}
		release2()
		fd.Drain()
	})

	t.Run("non-active servers skipped", func(t *testing.T) {
		fn := newFixture(t)
		var ids []int64
		for i, st := range []string{"provisioning", "failed", "retired"} {
			res, _ := fn.App.DB.W.Exec(`INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state,
				template_id, template_version, created_at) VALUES ('NL', ?, ?, ?, 'h', 'h', ?, ?, 1, '2026-10-07T00:00:00.000Z')`,
				20+i, "x-"+st, "203.0.113.2"+string(rune('0'+i)), st, fn.TemplateID)
			id, _ := res.LastInsertId()
			ids = append(ids, id)
		}
		if got, _ := store.CheckableServerIDs(bg, fn.App.DB.R); len(got) != 1 || got[0] != fn.ID {
			t.Fatalf("checkable: %v", got)
		}
		_, _ = fn.App.Jobs.EnqueueNow(bg, jobsRequest(health.JobRound))
		fn.waitJob(health.JobRound)
		var subjects []string
		_ = fn.App.DB.R.Select(&subjects, `SELECT DISTINCT subject_id FROM jobs WHERE type IN (?, ?)`, health.JobSelfcheck, health.JobProxytest)
		if len(subjects) != 1 || subjects[0] != sid(fn.ID) {
			t.Fatalf("queued subjects: %v", subjects)
		}
		for _, id := range ids {
			_ = fn.Svc.Evaluate(bg, id, "test")
			if h, _ := store.GetHealth(bg, fn.App.DB.R, id); h.Health != "" {
				t.Errorf("non-active %d got health %q", id, h.Health)
			}
		}
	})
}

func TestExternalChecksBudgetAndRouteAround(t *testing.T) {
	t.Run("on-demand cancels delayed eval", func(t *testing.T) {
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
		_ = f.queueProxytest()
		f.WaitFor("proxy test", func() bool { return f.countResults("proxy") == 2 })
		f.Drain()
		if h := f.Health(); len(f.CH.Checks()) != 1 || health.ParseDetail(h.Detail).Awaiting != "" || h.Candidate.String != health.Blocked || h.CandidateCount != 1 ||
			f.Count(`SELECT count(*) FROM jobs WHERE type = ? AND state = 'queued'`, health.JobEvaluate) != 0 {
			t.Fatalf("after on-demand: checks=%d health=%+v", len(f.CH.Checks()), h)
		}
	})

	t.Run("waiting eval decides after expiry", func(t *testing.T) {
		fw := newFixture(t)
		fw.Healthy()
		fw.Tick(5 * time.Minute)
		fw.Self(health.SelfOK)
		fw.ProxyFail("main", "stalled", "x")
		_ = fw.App.DB.Write(bg, func(tx *sqlx.Tx) error { return fw.Svc.MarkAwaiting(bg, tx, fw.ID, fw.Clock.Now()) })
		before := fw.Health()
		fw.Eval()
		if after := fw.Health(); after.CandidateCount != before.CandidateCount || fw.countJobs(health.JobEvaluate) != 1 {
			t.Fatalf("waiting eval: %+v", after)
		}
		fw.Tick(3 * time.Minute)
		fw.Self(health.SelfOK)
		fw.ProxyFail("main", "stalled", "x")
		fw.Eval()
		if fw.Health().Candidate.String != health.Blocked {
			t.Fatalf("after wait expired: %+v", fw.Health())
		}
	})

	t.Run("503 unavailable", func(t *testing.T) {
		f503 := newFixture(t)
		f503.setNodes()
		f503.Healthy()
		f503.CH.Fail(503)
		for range 2 {
			f503.Tick(5 * time.Minute)
			f503.Self(health.SelfOK)
			f503.ProxyFail("main", "stalled", "x")
			f503.queueExternal(health.ExternalOnDemand)
			f503.Drain()
		}
		f503.Eval()
		if f503.externalRows("unavailable") == 0 || f503.Health().Health != health.Blocked || !strings.Contains(f503.ReasonText(), "unconfirmed from abroad") {
			t.Fatalf("503: %s %q", f503.Health().Health, f503.ReasonText())
		}
	})

	t.Run("budget and hourly cap", func(t *testing.T) {
		fb := newFixture(t)
		fb.setNodes()
		fb.Healthy()
		fb.queueExternal(health.ExternalOnDemand)
		fb.Drain()
		fb.Tick(5 * time.Minute)
		fb.queueExternal(health.ExternalOnDemand)
		fb.Drain()
		if fb.externalRows("skipped") != 1 || len(fb.CH.Checks()) != 1 {
			t.Fatalf("within 10m: skipped=%d checks=%d", fb.externalRows("skipped"), len(fb.CH.Checks()))
		}
		fb.Tick(24*time.Minute + 50*time.Second)
		fb.queueExternal(health.ExternalScheduled)
		fb.Drain()
		if len(fb.CH.Checks()) != 2 {
			t.Fatalf("scheduled at 29m50s: checks=%d", len(fb.CH.Checks()))
		}
		_ = fb.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.external_hourly_cap": "2"})
		fb.Tick(30 * time.Minute)
		fb.queueExternal(health.ExternalScheduled)
		fb.Drain()
		if st, err := fb.Svc.Load(bg, fb.ID, fb.Clock.Now()); err != nil || len(fb.CH.Checks()) != 2 || fb.externalRows("skipped") != 2 || st.External != nil {
			t.Fatalf("hourly cap: checks=%d skipped=%d ext=%v", len(fb.CH.Checks()), fb.externalRows("skipped"), st.External)
		}
	})

	dialFake := func(fx *fixture) *[]string {
		var through []string
		var mu sync.Mutex
		fx.Svc.Dial = func(_ context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
			mu.Lock()
			through = append(through, e.Host)
			mu.Unlock()
			return func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, fx.CH.Addr())
			}, io.NopCloser(nil), nil
		}
		return &through
	}
	t.Run("route around through healthy peer", func(t *testing.T) {
		fr := newFixture(t)
		fr.setNodes()
		fr.Healthy()
		other := fr.AddServer("10.77.0.2")
		fr.Site.Exec(`UPDATE servers_servers SET health = 'healthy' WHERE id = ?`, other)
		fr.CH.Block(true)
		through := dialFake(fr)
		fr.queueExternal(health.ExternalScheduled)
		fr.Drain()
		if len(fr.CH.Checks()) != 1 || fr.externalRows("unavailable") != 0 ||
			fr.Count(`SELECT count(*) FROM servers_check_results WHERE kind = 'external' AND server_id = ? AND ok = 1`, fr.ID) != 6 ||
			len(*through) != 1 || (*through)[0] != fr.Server(other).ProxyHostname ||
			!strings.Contains(fr.Log(fr.LastJob(health.JobExternal)), "asked through "+fr.Server(other).Name) {
			t.Fatalf("route around failed: checks=%d through=%v", len(fr.CH.Checks()), *through)
		}
	})

	t.Run("blocked without healthy peer", func(t *testing.T) {
		fr2 := newFixture(t)
		fr2.setNodes()
		fr2.CH.Block(true)
		through2 := dialFake(fr2)
		fr2.queueExternal(health.ExternalScheduled)
		fr2.Drain()
		var detail string
		if err := fr2.App.DB.R.Get(&detail, `SELECT detail FROM servers_check_results WHERE kind = 'external' AND class = 'unavailable'`); err != nil ||
			!strings.Contains(detail, "no server is healthy to go through") || len(*through2) != 0 || len(fr2.CH.Checks()) != 0 {
			t.Fatalf("no healthy peer: detail=%s through=%v", detail, *through2)
		}
	})
}

func TestPauseResumeAndStaleResumeJob(t *testing.T) {
	f := newFixture(t)
	f.Healthy()
	_ = f.Svc.Pause(bg, []int64{f.ID}, time.Hour, false, "admin")
	if h := f.Health(); h.Health != health.Paused || h.PausedUntil.IsZero() || len(f.Events("server.checks_paused")) != 1 {
		t.Fatalf("paused: %+v", h)
	}
	_, _ = f.App.Jobs.EnqueueNow(bg, jobsRequest(health.JobRound))
	f.waitJob(health.JobRound)
	f.Self(health.SelfUnreachable)
	f.ProxyFail("main", "tcp-timeout", "x")
	f.Eval()
	if f.countJobs(health.JobSelfcheck) != 0 || f.Health().Health != health.Paused {
		t.Fatal("paused server checked or moved")
	}

	f.Tick(time.Hour + time.Second)
	f.WaitFor("pause timer", func() bool { return len(f.Events("server.checks_resumed")) == 1 })
	f.Drain()
	if h := f.Health(); !h.PausedUntil.IsZero() || h.Health != health.Healthy || f.Events("server.checks_resumed")[0].Payload["by"] != "timer" ||
		f.countJobs(health.JobSelfcheck) != 1 || f.countJobs(health.JobProxytest) != 1 {
		t.Fatalf("after timer: %+v", h)
	}

	_ = f.Svc.Pause(bg, []int64{f.ID}, 24*time.Hour, false, "admin")
	resumes, _ := f.App.Jobs.List(bg, jobs.Filter{Type: health.JobResume, Limit: 50})
	_ = f.Svc.Resume(bg, f.ID, "admin")
	f.MustJobState(resumes[0].ID, jobs.Cancelled)
	f.Drain()
	if f.Events("server.checks_resumed")[0].Payload["by"] != "member" || f.Health().Health != health.Healthy {
		t.Fatalf("manual resume failed")
	}

	_ = f.Svc.Pause(bg, []int64{f.ID}, 6*time.Hour, false, "admin")
	f.Tick(time.Hour)
	_, _ = f.App.Jobs.EnqueueNow(bg, jobs.Request{Type: health.JobResume, CreatedBy: "test", Subject: store.ServerSubject(f.ID), Payload: map[string]any{"server_id": f.ID}})
	if j := f.waitJob(health.JobResume); j.State != jobs.Succeeded || f.Health().Health != health.Paused {
		t.Fatalf("stale resume broke pause: %s %s", j.State, f.Health().Health)
	}
}

func TestPreviousIPMonitoring(t *testing.T) {
	keep := func(f *fixture) {
		_ = f.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.AddPreviousIP(bg, tx, f.ID, prevIP, f.at()) })
	}
	runPrev := func(f *fixture) {
		_, _ = f.App.Jobs.EnqueueNow(bg, jobs.Request{Type: health.JobPreviousTest, CreatedBy: "test", Payload: map[string]any{"server_id": f.ID}})
		f.Drain()
		f.Tick(time.Minute)
	}
	prevOf := func(f *fixture) store.PreviousIP {
		p, _ := store.PreviousIPs(bg, f.App.DB.R, f.ID)
		return p[0]
	}

	t.Run("states confirmation and flap", func(t *testing.T) {
		f := newFixture(t)
		keep(f)
		f.BlockIP(prevIP, true)
		runPrev(f)
		ev := f.Events("server.previous_ip_changed")
		r, ok, _ := store.LatestPreviousResult(bg, f.App.DB.R, prevOf(f).ID)
		if prevOf(f).State != store.PreviousFails || len(ev) != 1 || ev[0].Payload["from"] != "unknown" || ev[0].Payload["to"] != "fails" ||
			ev[0].Payload["error"] == "" || f.Notifying("server.previous_ip_changed") != 0 || !ok || r.OK || r.Class != "stalled" || health.ParsePreviousDetail(r.Detail).FirstError() == "" {
			t.Fatalf("first fail: prev=%+v r=%+v", prevOf(f), r)
		}
		f.BlockIP(prevIP, false)
		runPrev(f)
		if p := prevOf(f); p.State != store.PreviousFails || p.CandidateCount != 1 {
			t.Fatalf("after 1 pass: %+v", p)
		}
		runPrev(f)
		if prevOf(f).State != store.PreviousWorks || f.Notifying("server.previous_ip_changed") != 1 {
			t.Fatalf("after 2 passes: %+v", prevOf(f))
		}
		f.BlockIP(prevIP, true)
		runPrev(f)
		f.BlockIP(prevIP, false)
		runPrev(f)
		if p := prevOf(f); p.State != store.PreviousWorks || p.CandidateCount != 0 || len(f.Events("server.previous_ip_changed")) != 2 {
			t.Fatalf("flap: %+v", p)
		}
	})

	t.Run("offline", func(t *testing.T) {
		fo := newFixture(t)
		keep(fo)
		fo.BlockIP(prevIP, true)
		fo.SetRef("/dom", false)
		fo.runJob(health.JobReference)
		runPrev(fo)
		if r, ok, _ := store.LatestPreviousResult(bg, fo.App.DB.R, prevOf(fo).ID); prevOf(fo).State != store.PreviousUnknown || !ok || !r.Inconclusive {
			t.Fatalf("offline: %+v %+v", prevOf(fo), r)
		}
	})

	t.Run("paused", func(t *testing.T) {
		fp := newFixture(t)
		keep(fp)
		_ = fp.Svc.Pause(bg, []int64{fp.ID}, 0, true, "member:1")
		runPrev(fp)
		if _, ok, _ := store.LatestPreviousResult(bg, fp.App.DB.R, prevOf(fp).ID); ok {
			t.Fatal("paused tested")
		}
		if ids, _ := store.ServersWithPreviousIPs(bg, fp.App.DB.R); len(ids) != 0 {
			t.Fatalf("paused in round: %v", ids)
		}
	})

	t.Run("additional address skipped", func(t *testing.T) {
		fa := newFixture(t)
		const host = "alt.example.org"
		_ = fa.Mod.Deploy.AddAddress(bg, fa.ID, "10.77.0.9", host, "member:1")
		fa.AddEndpoint("alt")
		fa.Site.Exec(`UPDATE servers_endpoints SET host = ? WHERE server_id = ? AND key = 'alt'`, host, fa.ID)
		fa.ProxyAccepts(func(e endpoint.Endpoint) bool { return e.Host != host })
		keep(fa)
		runPrev(fa)
		if r, ok, _ := store.LatestPreviousResult(bg, fa.App.DB.R, prevOf(fa).ID); !ok || !r.OK || len(health.ParsePreviousDetail(r.Detail).Endpoints) != 1 {
			t.Fatalf("additional addr: %+v", r)
		}
	})

	t.Run("reset after IP change", func(t *testing.T) {
		fi := newFixture(t)
		fi.Healthy()
		fi.Tick(time.Second)
		_ = fi.App.DB.Write(bg, func(tx *sqlx.Tx) error {
			_ = store.SetServerIP(bg, tx, fi.ID, "10.77.0.5", fi.at())
			return fi.Svc.ResetForIPChange(bg, tx, fi.ID, "job:9")
		})
		fi.Tick(time.Second)
		fi.Eval()
		if fi.Health().Health != health.Unknown {
			t.Fatalf("old results counted: %s", fi.Health().Health)
		}
		fi.Self(health.SelfOK)
		fi.ProxyOK("main")
		fi.Eval()
		if fi.Health().Health != health.Healthy {
			t.Fatalf("new IP results failed: %s", fi.Health().Health)
		}
	})
}
