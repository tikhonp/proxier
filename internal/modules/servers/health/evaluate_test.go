package health_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

var now0 = time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)

func passP(fb, kbps int) health.ProxyResult {
	return health.ProxyResult{At: now0, OK: true, FirstByteMS: fb, Kbps: kbps}
}
func failP() health.ProxyResult {
	return health.ProxyResult{At: now0, Class: "stalled", Error: "no data for 5s after 16 KB received"}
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

func self(class string, failing ...string) *health.SelfResult {
	s := &health.SelfResult{At: now0, Class: class}
	for _, f := range failing {
		s.Failures = append(s.Failures, health.Failure{Kind: "compose-running", Message: f})
	}
	return s
}

func eval(in health.CheckState) health.Outcome {
	return health.Evaluate(in, health.DefaultThresholds, now0)
}

func one(p health.ProxyResult, s *health.SelfResult, e *health.ExternalResult) health.CheckState {
	return health.CheckState{Endpoints: []string{"main"}, Proxy: map[string]health.ProxyResult{"main": p}, Self: s, External: e, Home: health.HomeOnline}
}

// TestEveryInputHasAVerdict exhaustively checks all 75 proxy × self × external combinations plus top rules.
func TestEveryInputHasAVerdict(t *testing.T) {
	proxies := []struct {
		name string
		in   map[string]health.ProxyResult
	}{
		{"all pass", map[string]health.ProxyResult{"a": passP(200, 8000), "b": passP(300, 5000)}},
		{"slow", map[string]health.ProxyResult{"a": passP(2400, 8000), "b": passP(300, 5000)}},
		{"some fail", map[string]health.ProxyResult{"a": passP(200, 8000), "b": failP()}},
		{"all fail", map[string]health.ProxyResult{"a": failP(), "b": failP()}},
		{"missing", map[string]health.ProxyResult{"a": passP(200, 8000)}},
	}
	selfs := map[string]*health.SelfResult{
		"ok": self(health.SelfOK), "stack": self(health.SelfStackFailed, "xray: exited"),
		"unreachable": self(health.SelfUnreachable), "missing": nil, "hostkey": self(health.SelfHostKey),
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
	for _, p := range proxies {
		for sn, s := range selfs {
			for en, e := range exts {
				o := eval(health.CheckState{Endpoints: []string{"a", "b"}, Proxy: p.in, Self: s, External: e, Home: health.HomeOnline})
				rule, cand := want(p.name, sn, en)
				if o.Rule != rule || o.Candidate != cand || (cand != health.Healthy && o.Reason.Key == "") || o.Frozen || o.Wait {
					t.Errorf("%s/%s/%s: got (%s,%s,%q,frozen=%v,wait=%v), want (%s,%s)", p.name, sn, en, o.Rule, o.Candidate, o.Reason.Key, o.Frozen, o.Wait, rule, cand)
				}
				n++
			}
		}
	}
	if n != 75 {
		t.Fatalf("%d combinations", n)
	}
	if o := eval(health.CheckState{Paused: true, Home: health.HomeOffline}); o.Rule != "1" || !o.Immediate || o.Candidate != health.Paused {
		t.Errorf("paused: %+v", o)
	}
	if o := eval(health.CheckState{Home: health.HomeOffline, Endpoints: []string{"a"}}); o.Rule != "2" || !o.Frozen {
		t.Errorf("offline: %+v", o)
	}
	if o := eval(health.CheckState{Home: health.HomeForeignUnreachable}); !o.Frozen {
		t.Errorf("foreign unreachable: %+v", o)
	}
	if o := eval(one(failP(), self(health.SelfOK), &health.ExternalResult{At: now0, Nodes: []health.NodeAnswer{{Node: "ru1", OK: true}}})); o.Rule != "8" {
		t.Errorf("RU-only external: rule %s", o.Rule)
	}
}

func TestVerdictReasons(t *testing.T) {
	loc := newCatalogLocalizer(t)
	for _, tc := range []struct {
		name, rule, cand string
		in               health.CheckState
		wants            []string
	}{
		{"ssh unreachable", "5a", health.Degraded, one(passP(200, 8000), self(health.SelfUnreachable), nil), []string{"SSH is unreachable"}},
		{"stack runs unreachable", "8a", health.Down, one(failP(), self(health.SelfOK), ext(0, 0)), []string{"The stack runs, but", "3/3 nodes abroad"}},
		{"not enough data", "11", health.Unknown, one(failP(), nil, nil), []string{"Not enough data"}},
		{"slow first byte", "5", health.Degraded, one(passP(2400, 8000), self(health.SelfOK), nil), []string{"Slow: 2.4 s to first byte"}},
		{"slow throughput", "5", health.Degraded, one(passP(200, 500), self(health.SelfOK), nil), []string{"500 kbit/s"}},
		{"stack part", "5", health.Degraded, one(passP(200, 8000), self(health.SelfStackFailed, "certbot: exited"), nil), []string{"certbot container not running"}},
		{"one endpoint fails", "5", health.Degraded, health.CheckState{
			Endpoints: []string{"main", "backup"}, Home: health.HomeOnline, Self: self(health.SelfOK),
			Proxy: map[string]health.ProxyResult{"main": passP(200, 8000), "backup": failP()},
		}, []string{"Endpoint backup fails"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := eval(tc.in)
			if o.Rule != tc.rule || o.Candidate != tc.cand {
				t.Fatalf("got (%s,%s), want (%s,%s)", o.Rule, o.Candidate, tc.rule, tc.cand)
			}
			got := health.RenderReason(loc, o.Reason)
			for _, w := range tc.wants {
				if !strings.Contains(got, w) {
					t.Errorf("reason %q missing %q", got, w)
				}
			}
		})
	}
}

func TestFlapProtectionAndTransitions(t *testing.T) {
	// First state after unknown is immediate and quiet.
	f := newFixture(t)
	if f.Health().Health != health.Unknown {
		t.Fatalf("initial %s", f.Health().Health)
	}
	f.Healthy()
	if c := f.Changes(); len(c) != 1 || c[0].Payload["from"] != "unknown" || c[0].Payload["to"] != "healthy" || f.Notifying("server.health_changed") != 0 {
		t.Fatalf("first state: %+v notify=%d", c, f.Notifying("server.health_changed"))
	}

	// Single failure + re-evaluation on same proxy round does not flip; recovery resets count.
	f.Tick(5 * time.Minute)
	f.ProxyFail("main", "stalled", "no data for 5s after 16 KB received")
	f.Eval()
	if h := f.Health(); h.Health != health.Healthy || h.CandidateCount != 1 {
		t.Fatalf("after 1 fail: %+v", h)
	}
	f.Tick(150 * time.Second)
	f.Self(health.SelfOK)
	f.Eval()
	if h := f.Health(); h.Health != health.Healthy || h.CandidateCount != 1 {
		t.Fatalf("uncounted self-check changed count: %+v", h)
	}
	f.Tick(5 * time.Minute)
	f.ProxyOK("main")
	f.Eval()
	if h := f.Health(); h.Health != health.Healthy || h.CandidateCount != 0 || len(f.Changes()) != 1 {
		t.Fatalf("after recovery: %+v changes=%d", h, len(f.Changes()))
	}

	// Host key change applies immediately without notifying health_changed or marking down.
	f.Tick(time.Minute)
	f.Self(health.SelfHostKey)
	f.ProxyOK("main")
	f.Eval()
	if f.Health().Health != health.Unknown || !strings.Contains(f.ReasonText(), "Host key changed") || f.Notifying("server.health_changed") != 0 {
		t.Fatalf("host key: %s %q notify=%d", f.Health().Health, f.ReasonText(), f.Notifying("server.health_changed"))
	}

	// Multi-endpoint degraded through service.
	t.Run("multi-endpoint degraded", func(t *testing.T) {
		f2 := newFixture(t)
		f2.AddEndpoint("backup")
		f2.Self(health.SelfOK)
		f2.ProxyOK("main")
		f2.ProxyFail("backup", "stalled", "no data")
		f2.Eval()
		if f2.Health().Health != health.Degraded || !strings.Contains(f2.ReasonText(), "Endpoint backup fails") {
			t.Fatalf("multi-endpoint: %s %q", f2.Health().Health, f2.ReasonText())
		}
	})
}

func TestConfirmedStateTransitions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		round      func(*fixture)
		wantState  string
		wantNotify int
		wants      []string
		checkNotif bool
	}{
		{"degraded slow", func(f *fixture) { f.Proxy("main", true, "", "", 2400, 8000) }, health.Degraded, 0, []string{"2.4 s"}, false},
		{"blocked abroad", func(f *fixture) {
			f.Self(health.SelfOK)
			f.External([]bool{false, false, false}, []bool{true, true, false})
			f.ProxyFail("main", "stalled", "no data for 5s after 16 KB received")
		}, health.Blocked, 1, []string{"stalled", "16 KB", "Germany and Netherlands", "0/3 Russian nodes connect"}, true},
		{"blocked unconfirmed", func(f *fixture) {
			f.Self(health.SelfOK)
			f.ProxyFail("main", "stalled", "no data")
		}, health.Blocked, 1, []string{"unconfirmed from abroad"}, false},
		{"down unreachable", func(f *fixture) {
			f.Self(health.SelfUnreachable)
			f.External([]bool{false, false, false}, []bool{false, false, false})
			f.ProxyFail("main", "tcp-timeout", "dial tcp: i/o timeout")
		}, health.Down, 1, []string{"Unreachable from home and from 3/3 nodes abroad"}, false},
		{"down stack broken", func(f *fixture) {
			f.Self(health.SelfStackFailed, health.Failure{Kind: "compose-running", Message: "xray: exited"})
			f.ProxyFail("main", "http-error", "EOF")
		}, health.Down, 1, []string{"Stack broken: xray container not running"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.Healthy()
			for i := range 2 {
				f.Tick(5 * time.Minute)
				tc.round(f)
				f.Eval()
				if i == 0 && (f.Health().Health != health.Healthy || f.Health().CandidateCount != 1) {
					t.Fatalf("after 1: %+v", f.Health())
				}
			}
			if f.Health().Health != tc.wantState || f.Notifying("server.health_changed") != tc.wantNotify {
				t.Fatalf("got %s notify=%d, want %s notify=%d", f.Health().Health, f.Notifying("server.health_changed"), tc.wantState, tc.wantNotify)
			}
			for _, w := range tc.wants {
				if !strings.Contains(f.ReasonText(), w) {
					t.Errorf("reason %q missing %q", f.ReasonText(), w)
				}
			}
			if tc.checkNotif {
				msg, ok, err := f.Mod.RenderNotification(bg, f.Changes()[1], f.App.I18n.Localizer(i18n.EN, nil))
				if err != nil || !ok || msg.Emoji != "🟣" || !strings.Contains(msg.Title, "is blocked") || !strings.Contains(msg.Body, "16 KB") {
					t.Errorf("notification %+v %v %v", msg, ok, err)
				}
			}
		})
	}
}

func TestHealthNotificationRule(t *testing.T) {
	f := newFixture(t)
	typ, ok := f.App.Events.Lookup("server.health_changed")
	if !ok {
		t.Fatal("not declared")
	}
	for _, c := range []struct {
		from, to string
		want     bool
	}{
		{"healthy", "blocked", true}, {"degraded", "down", true}, {"blocked", "healthy", true}, {"down", "healthy", true},
		{"unknown", "healthy", false}, {"degraded", "healthy", false}, {"healthy", "degraded", false}, {"healthy", "unknown", false},
		{"healthy", "paused", false}, {"paused", "unknown", false},
	} {
		if got := typ.NotifyIf(map[string]any{"from": c.from, "to": c.to}); got != c.want {
			t.Errorf("%s -> %s: got %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestHomeOutageRecoveryAndReminders(t *testing.T) {
	// Home offline freezes and resets pre-outage candidates on recovery.
	f := newFixture(t)
	f.Healthy()
	f.Tick(5 * time.Minute)
	f.Self(health.SelfOK)
	f.ProxyFail("main", "stalled", "x")
	f.Eval()
	if f.Health().CandidateCount != 1 {
		t.Fatal("no candidate before outage")
	}
	f.SetRef("/dom", false)
	f.Tick(time.Minute)
	f.runJob(health.JobReference)
	if h, _, _ := homeOf(f); h != "offline" || len(f.Events("health.home_offline")) != 1 || f.Notifying("health.home_offline") != 0 {
		t.Fatalf("offline: %s", h)
	}
	for range 3 {
		f.Tick(5 * time.Minute)
		f.Self(health.SelfUnreachable)
		f.ProxyFail("main", "tcp-timeout", "outage")
		f.Eval()
	}
	if f.Health().Health != health.Healthy || f.Notifying("server.health_changed") != 0 {
		t.Fatalf("moved during outage: %+v", f.Health())
	}
	f.SetRef("/dom", true)
	f.Tick(time.Minute)
	f.runJob(health.JobReference)
	if f.Health().CandidateCount != 0 {
		t.Fatalf("candidate survived outage: %d", f.Health().CandidateCount)
	}
	// Needs two fresh evaluations after recovery to transition.
	for i := range 2 {
		f.Tick(5 * time.Minute)
		f.Self(health.SelfOK)
		f.ProxyFail("main", "stalled", "x")
		f.Eval()
		if i == 0 && (f.Health().Health != health.Healthy || f.Health().CandidateCount != 1) {
			t.Fatalf("first after recovery: %+v", f.Health())
		}
	}
	if f.Health().Health != health.Blocked {
		t.Fatalf("second after recovery: %s", f.Health().Health)
	}

	// Still-unhealthy reminder fires once after 24h.
	f.Tick(23 * time.Hour)
	f.runJob(health.JobReminders)
	if len(f.Events("server.still_unhealthy")) != 0 {
		t.Fatal("reminded before 24h")
	}
	f.Tick(2 * time.Hour)
	f.runJob(health.JobReminders)
	f.runJob(health.JobReminders)
	if r := f.Events("server.still_unhealthy"); len(r) != 1 || r[0].Payload["state"] != "blocked" || f.Notifying("server.still_unhealthy") != 1 {
		t.Fatalf("reminders: %+v", r)
	}

	t.Run("foreign unreachable and recovery", func(t *testing.T) {
		f2 := newFixture(t)
		f2.Healthy()
		f2.SetRef("/for", false)
		f2.runJob(health.JobReference)
		f2.runJob(health.JobReference)
		if h, _, _ := homeOf(f2); h != "foreign-unreachable" || len(f2.Events("health.foreign_unreachable")) != 1 || f2.Notifying("health.foreign_unreachable") != 1 {
			t.Fatalf("foreign: %s", h)
		}
		f2.Tick(12 * time.Minute)
		f2.SetRef("/for", true)
		f2.runJob(health.JobReference)
		if rec := f2.Events("health.home_recovered"); len(rec) != 1 || rec[0].Payload["duration"] != "12m0s" || f2.Notifying("health.home_recovered") != 1 {
			t.Fatalf("recovered: %+v", rec)
		}
	})
}

func TestThresholdCrossingsOncePerDrop(t *testing.T) {
	f := newFixture(t)
	// Cert expiry (<14d) fires once per crossing, self-check still OK.
	f.VPS.CertDaysLeft = 10
	f.selfcheck()
	f.selfcheck()
	if evs := f.Events("server.cert_expiring"); len(evs) != 1 || evs[0].Payload["days_left"] != float64(10) || f.latestSelf().Class != health.SelfOK {
		t.Fatalf("cert first: %+v", evs)
	}
	f.VPS.CertDaysLeft = 89
	f.selfcheck()
	if f.Health().CertWarned {
		t.Fatal("CertWarned not cleared")
	}
	f.VPS.CertDaysLeft = 9
	f.selfcheck()
	if len(f.Events("server.cert_expiring")) != 2 || f.Notifying("server.cert_expiring") != 2 {
		t.Fatal("cert second crossing failed")
	}

	// Disk low (<10%) fires once per crossing.
	f.VPS.DiskFreePct = 8
	f.selfcheck()
	f.selfcheck()
	if evs := f.Events("server.disk_low"); len(evs) != 1 || evs[0].Payload["free_pct"] != float64(8) {
		t.Fatalf("disk first: %+v", evs)
	}
	f.VPS.DiskFreePct = 60
	f.selfcheck()
	f.VPS.DiskFreePct = 7
	f.selfcheck()
	if len(f.Events("server.disk_low")) != 2 {
		t.Fatal("disk second crossing failed")
	}
}
