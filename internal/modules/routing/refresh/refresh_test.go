package refresh_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/refresh"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func names(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s-%d.com\n", prefix, i)
	}
	return b.String()
}

func set(prefix string, n int) snapshot.Set {
	return snapshot.New(strings.Fields(names(prefix, n)), nil, nil)
}

func round(t *testing.T, h *routingtest.Harness) events.Event {
	t.Helper()
	h.StartJobs()
	id := h.RunSchedule("routing.refresh_round")
	h.Drain()
	if st, e := h.Job(id); st != "succeeded" {
		t.Fatalf("round %d: %s %s", id, st, e)
	}
	d := h.Events("routing.refresh_digest")
	if len(d) == 0 || d[len(d)-1].Actor != fmt.Sprintf("job:%d", id) {
		t.Fatalf("no digest of job %d: %+v", id, d)
	}
	return d[len(d)-1]
}

func notifies(t *testing.T, h *routingtest.Harness, e events.Event) bool {
	t.Helper()
	typ, ok := h.App.Events.Lookup(e.Type)
	if !ok {
		t.Fatalf("no type %s", e.Type)
	}
	return typ.Notify && (typ.NotifyIf == nil || typ.NotifyIf(e.Payload))
}

func failures(t *testing.T, h *routingtest.Harness, id int64) (int, string, bool) {
	t.Helper()
	var r struct {
		Failures int     `db:"failures"`
		LastErr  string  `db:"last_error"`
		Checked  *string `db:"last_checked_at"`
	}
	sitetest.Must(t, h.App.DB.R.Get(&r, `SELECT failures, last_error, last_checked_at FROM routing_services WHERE id = ?`, id))
	return r.Failures, r.LastErr, r.Checked != nil
}

func TestCheckAndSettings(t *testing.T) {
	for _, c := range []struct {
		old, new snapshot.Set
		min, pct int
		reason   string
		lostPct  int
	}{
		{set("a", 100), set("a", 65), 20, 30, "shrink", 35},
		{set("a", 100), set("a", 65), 20, 40, "", 35},
		{set("a", 120), set("a", 50), 20, 50, "shrink", 58},
		{set("a", 100), set("a", 50), 20, 50, "", 50},
		{set("a", 12), set("a", 3), 20, 50, "", 75},
		{set("a", 10), snapshot.Set{}, 20, 50, "empty", 100},
		{set("a", 30), snapshot.New(nil, set("a", 30).Suffix, nil), 20, 50, "", 0},
	} {
		if reason, lost := refresh.Check(c.old, c.new, c.min, c.pct); reason != c.reason || lost != c.lostPct {
			t.Errorf("%d->%d (%d,%d%%): %q %d, want %q %d", c.old.Count(), c.new.Count(), c.min, c.pct, reason, lost, c.reason, c.lostPct)
		}
	}
	h := routingtest.New(t)
	h.Up.V2fly("x", names("x", 100))
	id := h.Upstream("v2fly:x")
	h.Up.V2fly("x", names("x", 65))
	for _, tc := range []struct{ pct, want string }{{"30", refresh.Rejected}, {"40", refresh.Accepted}} {
		sitetest.Must(t, h.App.Settings.Set(bg, "admin", "routing", map[string]string{"routing.shrink_pct": tc.pct}))
		if out, _ := h.Mod.Refresh.Refresh(bg, id, false, "admin"); out.Result != tc.want {
			t.Errorf("shrink_pct=%s: %+v", tc.pct, out)
		}
	}
}

func TestRefreshOutcomesAndDecisions(t *testing.T) {
	t.Run("accepted unchanged empty", func(t *testing.T) {
		h := routingtest.New(t)
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
		u := h.Up.File("lists/mine.txt", "example.com\nexample.org\n")
		id, uid := h.Upstream("v2fly:anthropic"), h.Upstream(u)
		h.List("Main", id, uid)

		n0 := h.Count(`SELECT count(*) FROM events`)
		if out, err := h.Mod.Refresh.Refresh(bg, id, false, "admin"); err != nil || out.Result != refresh.Same || h.Count(`SELECT count(*) FROM events`) != n0 {
			t.Fatalf("same: %+v %v", out, err)
		}
		if f, _, checked := failures(t, h, id); f != 0 || !checked {
			t.Fatalf("bookkeeping: %d %v", f, checked)
		}
		if d := round(t, h); notifies(t, h, d) || events.Int(d.Payload, "services") != 2 {
			t.Fatalf("quiet round: %+v", d.Payload)
		}

		marks := len(h.Marks.Changes())
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nclaude.com\nfull:api.anthropic.com\nanthropic.ai\n")
		h.Up.File("lists/mine.txt", "")
		d := round(t, h)
		if acc, err := h.Mod.Services.Accepted(bg, id); err != nil || acc.Added != 3 || acc.Count() != 5 || !acc.InRound {
			t.Fatalf("accepted: %+v %v", acc, err)
		}
		if h.Count(`SELECT count(*) FROM routing_snapshots WHERE service_id = ? AND status = 'superseded'`, id) != 1 {
			t.Error("old snapshot not superseded")
		}
		if ch := h.Marks.Changes(); len(ch) != marks+1 || !slices.Equal(ch[len(ch)-1].Services, []int64{id}) || ch[len(ch)-1].Why != "anthropic changed upstream" {
			t.Errorf("marks: %+v", ch[marks:])
		}
		if ev := h.Events("routing.snapshot_rejected"); len(ev) != 1 || ev[0].Payload["reason"] != "empty" || events.Int(ev[0].Payload, "old_count") != 2 || events.Int(ev[0].Payload, "new_count") != 0 {
			t.Errorf("empty rejected: %+v", ev)
		}
		if st, _ := h.Mod.Refresh.State(bg, uid); st != "waiting" || events.Int(d.Payload, "changed") != 1 || events.Int(d.Payload, "added") != 3 || events.Int(d.Payload, "rejected") != 1 || !notifies(t, h, d) {
			t.Errorf("state=%q digest=%+v", st, d.Payload)
		}
	})

	t.Run("shrink accept dismiss auto-dismiss floor and notify", func(t *testing.T) {
		h := routingtest.New(t)
		h.Up.V2fly("netflix", names("nf", 120))
		h.Up.V2fly("small", names("s", 12))
		id, small := h.Upstream("v2fly:netflix"), h.Upstream("v2fly:small")
		h.List("Main", id)
		h.Up.V2fly("small", names("s", 3))
		if out, err := h.Mod.Refresh.Refresh(bg, small, false, "admin"); err != nil || out.Result != refresh.Accepted || out.Removed != 9 {
			t.Fatalf("floor: %+v %v", out, err)
		}
		marks := len(h.Marks.Changes())

		h.Up.V2fly("netflix", names("nf", 50))
		h.StartJobs()
		job, err := h.Mod.Refresh.RefreshNow(bg, id, "admin")
		sitetest.Must(t, err)
		h.Drain()
		if ev := h.Events("routing.snapshot_rejected"); len(ev) != 1 || ev[0].Payload["in_round"] != false || ev[0].Actor != "job:"+strconv.FormatInt(job, 10) || !notifies(t, h, ev[0]) || len(h.Events("routing.refresh_digest")) != 0 {
			t.Fatalf("RefreshNow rejected: %+v", ev)
		}
		if out, _ := h.Mod.Refresh.Refresh(bg, id, false, "admin"); out.Result != refresh.Rejected || len(h.Events("routing.snapshot_rejected")) != 1 {
			t.Fatal("duplicate rejection not suppressed")
		}
		h.Up.V2fly("netflix", names("nf", 120))
		if out, _ := h.Mod.Refresh.Refresh(bg, id, false, "admin"); out.Result != refresh.Same || len(h.Events("routing.snapshot_dismissed")) != 1 || h.Events("routing.snapshot_dismissed")[0].Payload["automatic"] != true {
			t.Fatalf("auto-dismiss: %+v", out)
		}

		h.Up.V2fly("netflix", names("nf", 50))
		round(t, h)
		if ev := h.Events("routing.snapshot_rejected"); len(ev) != 2 || ev[1].Payload["in_round"] != true || notifies(t, h, ev[1]) {
			t.Errorf("in-round rejected: %+v", ev)
		}
		w, ok, err := h.Mod.Refresh.Waiting(bg, id)
		if err != nil || !ok || w.Reason != "shrink" || w.LostPct != 58 || !w.InRound || len(h.Marks.Changes()) != marks {
			t.Fatalf("waiting: %+v %v %v", w, ok, err)
		}
		sitetest.Must(t, h.Mod.Refresh.Dismiss(bg, id, w.ID, "admin"))
		if err := h.Mod.Refresh.Dismiss(bg, id, w.ID, "admin"); !errors.Is(err, refresh.ErrNotWaiting) {
			t.Errorf("dismiss twice: %v", err)
		}
		if out, _ := h.Mod.Refresh.Refresh(bg, id, false, "admin"); out.Result != refresh.Rejected {
			t.Fatal("re-check after dismiss failed")
		}
		w, _, _ = h.Mod.Refresh.Waiting(bg, id)
		sitetest.Must(t, h.Mod.Refresh.Accept(bg, id, w.ID, "admin"))
		if acc, _ := h.Mod.Services.Accepted(bg, id); acc.ID != w.ID || acc.ForcedBy != "admin" || acc.Removed != 70 || len(h.Marks.Changes()) != marks+1 {
			t.Errorf("accept anyway: %+v", acc)
		}
		if err := h.Mod.Refresh.Accept(bg, id, w.ID, "admin"); !errors.Is(err, refresh.ErrNotWaiting) {
			t.Errorf("accept twice: %v", err)
		}
	})
}

func TestFailuresPortalsDigestAndRound(t *testing.T) {
	t.Run("include failure and portal pinning", func(t *testing.T) {
		h := routingtest.New(t)
		h.Up.V2fly("cn", "include:geolocation-cn\nexample.cn\n")
		h.Up.V2fly("geolocation-cn", "baidu.com\nqq.com\n")
		cn := h.Upstream("v2fly:cn")
		h.Up.Fail("/v2fly/data/geolocation-cn", http.StatusNotFound)
		out, err := h.Mod.Refresh.Refresh(bg, cn, false, "admin")
		if _, ok := errors.AsType[*sources.IncludeError](out.Err); err != nil || out.Result != refresh.Failed || !ok {
			t.Fatalf("include fail: %+v %v", out, err)
		}
		if f, e, checked := failures(t, h, cn); f != 1 || e != "include:geolocation-cn: HTTP 404" || checked {
			t.Errorf("failures: %d %q %v", f, e, checked)
		}
		if st, _ := h.Mod.Refresh.State(bg, cn); st != "failing" {
			t.Errorf("state %q", st)
		}

		h.Up.Site("beta", "apple", "apple.com", "apple.com", "icloud.com")
		apple := h.Upstream("iplist:beta:apple")
		h.Up.PortalDown("beta", true)
		if out, err := h.Mod.Refresh.Refresh(bg, apple, false, "admin"); err != nil || out.Result != refresh.Failed {
			t.Fatalf("pinned down: %+v %v", out, err)
		}
		h.Up.Site("main", "video", "youtube.com", "youtube.com")
		yt := h.Upstream("iplist:youtube.com")
		h.Up.Site("beta", "video", "youtube.com", "youtube.com", "ytimg.com")
		h.Up.PortalDown("main", true)
		if out, _ := h.Mod.Refresh.Refresh(bg, yt, false, "admin"); out.Result != refresh.Failed {
			t.Errorf("unpinned switched portals: %+v", out)
		}
	})

	t.Run("third failure notifies once resets and digest notifies only with news", func(t *testing.T) {
		h := routingtest.New(t)
		h.Up.V2fly("a", "a.com\n")
		h.Up.V2fly("b", "b.com\n")
		a, b := h.Upstream("v2fly:a"), h.Upstream("v2fly:b")
		h.List("Main", a, b)
		h.Up.Fail("/v2fly/data/a", http.StatusBadGateway)
		var last events.Event
		for i, tc := range []struct {
			setup  func()
			notify bool
			failEv int
			key    string
			val    int
		}{
			{nil, true, 0, "failing", 1},
			{nil, false, 0, "still_failing", 1},
			{nil, false, 1, "still_failing", 1},
			{func() { h.Up.V2fly("b", "b.com\nb.net\n") }, true, 1, "changed", 1},
			{func() { h.Up.V2fly("b", "") }, true, 1, "rejected", 1},
		} {
			if i > 0 {
				h.Advance(24 * time.Hour)
			}
			if tc.setup != nil {
				tc.setup()
			}
			last = round(t, h)
			if notifies(t, h, last) != tc.notify || len(h.Events("routing.refresh_failing")) != tc.failEv || events.Int(last.Payload, tc.key) != tc.val {
				t.Errorf("day %d: notify=%v failEv=%d payload=%+v", i+1, notifies(t, h, last), len(h.Events("routing.refresh_failing")), last.Payload)
			}
		}
		if d, ok, err := h.Mod.Refresh.LastDigest(bg); err != nil || !ok || d.ID != last.ID {
			t.Errorf("LastDigest: %+v %v %v", d, ok, err)
		}
		h.Up.Fail("/v2fly/data/a", 0)
		if out, err := h.Mod.Refresh.Refresh(bg, a, false, "admin"); err != nil || out.Result != refresh.Same {
			t.Fatalf("recovery: %+v %v", out, err)
		}
		h.Up.Fail("/v2fly/data/a", http.StatusBadGateway)
		for range 3 {
			_, err := h.Mod.Refresh.Refresh(bg, a, false, "admin")
			sitetest.Must(t, err)
		}
		if len(h.Events("routing.refresh_failing")) != 2 {
			t.Errorf("re-notified count=%d", len(h.Events("routing.refresh_failing")))
		}
	})

	t.Run("round skips loose services marks changes and resumes", func(t *testing.T) {
		h := routingtest.New(t)
		var ids []int64
		for _, n := range []string{"a", "b", "c"} {
			h.Up.V2fly(n, n+".com\n")
			ids = append(ids, h.Upstream("v2fly:"+n))
		}
		h.Up.V2fly("loose", "loose.com\n")
		loose := h.Upstream("v2fly:loose")
		h.Custom("mine", "mine.com")
		h.List("Main", ids...)
		beforeLoose, marks := h.Up.Requests("/v2fly/data/loose"), len(h.Marks.Changes())
		for _, n := range []string{"a", "b", "c"} {
			h.Up.V2fly(n, n+".com\n"+n+".net\n")
		}
		h.Up.Hang("/v2fly/data/c", true)

		h.StartJobs()
		job := h.RunSchedule("routing.refresh_round")
		h.WaitFor("two accepted", func() bool { return len(h.Events("routing.snapshot_accepted")) >= 2 })
		h.StopJobs()
		if st, _ := h.Job(job); st != "interrupted" {
			t.Fatalf("after stop: %s", st)
		}
		if f, _, _ := failures(t, h, ids[2]); f != 0 {
			t.Error("interrupted refresh counted as failure")
		}
		h.Up.Hang("/v2fly/data/c", false)
		h.StartJobs()
		h.Drain()
		if st, e := h.Job(job); st != "succeeded" {
			t.Fatalf("resumed: %s %s", st, e)
		}
		if _, _, checked := failures(t, h, loose); checked || h.Up.Requests("/v2fly/data/loose") != beforeLoose {
			t.Error("loose service refreshed")
		}
		if ch := h.Marks.Changes()[marks:]; len(ch) != 3 || ch[0].Actor[:4] != "job:" {
			t.Errorf("marks: %+v", ch)
		}
		if d := h.Events("routing.refresh_digest"); len(d) != 1 || events.Int(d[0].Payload, "changed") != 3 || events.Int(d[0].Payload, "added") != 3 {
			t.Errorf("digest: %+v", d)
		}
		rj, err := h.Mod.Refresh.RefreshNow(bg, loose, "admin")
		sitetest.Must(t, err)
		h.Drain()
		if st, _ := h.Job(rj); st != "succeeded" {
			t.Errorf("RefreshNow loose: %s", st)
		}
		if _, _, checked := failures(t, h, loose); !checked {
			t.Error("RefreshNow didn't check loose")
		}
	})
}
