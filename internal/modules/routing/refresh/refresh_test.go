package refresh_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/refresh"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func set(prefix string, n int) snapshot.Set {
	return snapshot.New(routingtest.Names(prefix, 0, n), nil, nil)
}
func round(t *testing.T, h *routingtest.Harness) events.Event {
	t.Helper()
	id := h.RunSched("routing.refresh_round")
	st, e := h.Job(id)
	h.Check(st == "succeeded", "round %d: %s %s", id, st, e)
	d := h.Events("routing.refresh_digest")
	h.Check(len(d) > 0 && d[len(d)-1].Actor == fmt.Sprintf("job:%d", id), "no digest of job %d", id)
	return d[len(d)-1]
}
func svc(t *testing.T, h *routingtest.Harness, id int64) services.Item {
	t.Helper()
	return routingtest.Must(h.Mod.Services.Get(bg, id, access.All))(t)
}

func TestCheckAndSettings(t *testing.T) {
	for _, c := range []struct {
		old, new snapshot.Set
		min, pct int
		reason   string
		lostPct  int
	}{
		{set("a", 100), set("a", 65), 20, 30, "shrink", 35}, {set("a", 100), set("a", 65), 20, 40, "", 35},
		{set("a", 120), set("a", 50), 20, 50, "shrink", 58}, {set("a", 100), set("a", 50), 20, 50, "", 50},
		{set("a", 12), set("a", 3), 20, 50, "", 75}, {set("a", 10), snapshot.Set{}, 20, 50, "empty", 100},
		{set("a", 30), snapshot.New(nil, set("a", 30).Suffix, nil), 20, 50, "", 0},
	} {
		r, l := refresh.Check(c.old, c.new, c.min, c.pct)
		routingtest.Check(t, r == c.reason && l == c.lostPct, "%d->%d: %q %d", c.old.Count(), c.new.Count(), r, l)
	}
	h := routingtest.New(t)
	h.Up.V2fly("x", routingtest.Lines("x", 0, 100))
	id := h.Upstream("v2fly:x")
	h.Up.V2fly("x", routingtest.Lines("x", 0, 65))
	for _, tc := range []struct{ pct, want string }{{"30", refresh.Rejected}, {"40", refresh.Accepted}} {
		sitetest.Must(t, h.App.Settings.Set(bg, "admin", "routing", map[string]string{"routing.shrink_pct": tc.pct}))
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, id, false, "admin"))(t).Result == tc.want, "shrink_pct=%s", tc.pct)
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
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, id, false, "admin"))(t).Result == refresh.Same && h.Count(`SELECT count(*) FROM events`) == n0, "same")
		it := svc(t, h, id)
		h.Check(it.Failures == 0 && !it.LastChecked.IsZero(), "bookkeeping")
		d := round(t, h)
		h.Check(!h.Notifies(d) && events.Int(d.Payload, "services") == 2, "quiet round: %+v", d.Payload)

		marks := len(h.Marks.Changes())
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nclaude.com\nfull:api.anthropic.com\nanthropic.ai\n")
		h.Up.File("lists/mine.txt", "")
		d = round(t, h)
		acc := routingtest.Must(h.Mod.Services.Accepted(bg, id))(t)
		ch, ev := h.Marks.Changes(), h.Events("routing.snapshot_rejected")
		h.Check(acc.Added == 3 && acc.Count() == 5 && acc.InRound && h.Count(`SELECT count(*) FROM routing_snapshots WHERE service_id = ? AND status = 'superseded'`, id) == 1, "accepted")
		h.Check(len(ch) == marks+1 && slices.Equal(ch[len(ch)-1].Services, []int64{id}) && ch[len(ch)-1].Why == "anthropic changed upstream", "marks")
		h.Check(len(ev) == 1 && ev[0].Payload["reason"] == "empty" && events.Int(ev[0].Payload, "old_count") == 2 && events.Int(ev[0].Payload, "new_count") == 0, "empty rejected")
		h.Check(routingtest.Must(h.Mod.Refresh.State(bg, uid))(t) == "waiting" && events.Int(d.Payload, "changed") == 1 && events.Int(d.Payload, "added") == 3 && events.Int(d.Payload, "rejected") == 1 && h.Notifies(d), "digest")
	})

	t.Run("shrink accept dismiss auto-dismiss floor and notify", func(t *testing.T) {
		h := routingtest.New(t)
		h.Up.V2fly("netflix", routingtest.Lines("nf", 0, 120))
		h.Up.V2fly("small", routingtest.Lines("s", 0, 12))
		id, small := h.Upstream("v2fly:netflix"), h.Upstream("v2fly:small")
		h.List("Main", id)
		h.Up.V2fly("small", routingtest.Lines("s", 0, 3))
		out := routingtest.Must(h.Mod.Refresh.Refresh(bg, small, false, "admin"))(t)
		h.Check(out.Result == refresh.Accepted && out.Removed == 9, "floor: %+v", out)
		marks := len(h.Marks.Changes())

		h.Up.V2fly("netflix", routingtest.Lines("nf", 0, 50))
		h.StartJobs()
		job := routingtest.Must(h.Mod.Refresh.RefreshNow(bg, id, "admin"))(t)
		h.Drain()
		ev := h.Events("routing.snapshot_rejected")
		h.Check(len(ev) == 1 && ev[0].Payload["in_round"] == false && ev[0].Actor == "job:"+strconv.FormatInt(job, 10) && h.Notifies(ev[0]) && len(h.Events("routing.refresh_digest")) == 0, "RefreshNow rejected")
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, id, false, "admin"))(t).Result == refresh.Rejected && len(h.Events("routing.snapshot_rejected")) == 1, "dup reject suppressed")
		h.Up.V2fly("netflix", routingtest.Lines("nf", 0, 120))
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, id, false, "admin"))(t).Result == refresh.Same && len(h.Events("routing.snapshot_dismissed")) == 1 && h.Events("routing.snapshot_dismissed")[0].Payload["automatic"] == true, "auto-dismiss")

		h.Up.V2fly("netflix", routingtest.Lines("nf", 0, 50))
		round(t, h)
		ev = h.Events("routing.snapshot_rejected")
		h.Check(len(ev) == 2 && ev[1].Payload["in_round"] == true && !h.Notifies(ev[1]), "in-round rejected")
		w, ok, err := h.Mod.Refresh.Waiting(bg, id)
		h.Check(err == nil && ok && w.Reason == "shrink" && w.LostPct == 58 && w.InRound && len(h.Marks.Changes()) == marks, "waiting")
		sitetest.Must(t, h.Mod.Refresh.Dismiss(bg, id, w.ID, "admin"))
		h.Check(errors.Is(h.Mod.Refresh.Dismiss(bg, id, w.ID, "admin"), refresh.ErrNotWaiting), "dismiss twice")
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, id, false, "admin"))(t).Result == refresh.Rejected, "re-check after dismiss")
		w, _, _ = h.Mod.Refresh.Waiting(bg, id)
		sitetest.Must(t, h.Mod.Refresh.Accept(bg, id, w.ID, "admin"))
		acc := routingtest.Must(h.Mod.Services.Accepted(bg, id))(t)
		h.Check(acc.ID == w.ID && acc.ForcedBy == "admin" && acc.Removed == 70 && len(h.Marks.Changes()) == marks+1 && errors.Is(h.Mod.Refresh.Accept(bg, id, w.ID, "admin"), refresh.ErrNotWaiting), "accept anyway")
	})
}

func TestCancelServiceRefreshDuringDownload(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("first", "first.example.org\n")
	h.Up.V2fly("second", "second.example.org\n")
	first, second := h.Upstream("v2fly:first"), h.Upstream("v2fly:second")
	h.List("Main", first, second)
	const path = "/v2fly/data/second"
	h.Up.Fail(path, http.StatusNotFound)
	routingtest.Must(h.Mod.Refresh.Refresh(bg, second, false, "admin"))(t)
	h.Up.Fail(path, 0)
	before := svc(t, h, second)
	previous := routingtest.Must(h.Mod.Services.Accepted(bg, second))(t)
	h.Up.Hang(path, true)
	h.StartJobs()

	cancel := func(job int64) {
		t.Helper()
		h.CancelDownload(job, path)
		current := routingtest.Must(h.Mod.Services.Accepted(bg, second))(t)
		h.Check(current.ID == previous.ID, "snapshot changed from %d to %d", previous.ID, current.ID)
		after := svc(t, h, second)
		h.Check(after.Failures == 1 && after.LastError == before.LastError, "failures: %d, last error: %q", after.Failures, after.LastError)
	}
	cancel(routingtest.Must(h.Mod.Refresh.RefreshNow(bg, second, "admin"))(t))

	h.Up.V2fly("first", "first.example.org\nnew.example.org\n")
	cancel(h.RunSchedule(refresh.JobRound))
	accepted := routingtest.Must(h.Mod.Services.Accepted(bg, first))(t)
	h.Check(accepted.Set.Has("new.example.org", false), "lost the first service's update")
	h.Check(len(h.Events("routing.refresh_digest")) == 0, "cancelled round sent a digest")
}

func TestFailuresPortalsDigestAndRound(t *testing.T) {
	t.Run("include failure and portal pinning", func(t *testing.T) {
		h := routingtest.New(t)
		h.Up.V2fly("cn", "include:geolocation-cn\nexample.cn\n")
		h.Up.V2fly("geolocation-cn", "baidu.com\nqq.com\n")
		cn := h.Upstream("v2fly:cn")
		h.Up.Fail("/v2fly/data/geolocation-cn", http.StatusNotFound)
		out := routingtest.Must(h.Mod.Refresh.Refresh(bg, cn, false, "admin"))(t)
		it := svc(t, h, cn)
		h.Check(out.Result == refresh.Failed && errors.As(out.Err, new(*sources.IncludeError)) && it.Failures == 1 && it.LastError == "include:geolocation-cn: HTTP 404" && it.LastChecked.IsZero() && routingtest.Must(h.Mod.Refresh.State(bg, cn))(t) == "failing", "include fail")

		h.Up.Site("beta", "apple", "apple.com", "apple.com", "icloud.com")
		apple := h.Upstream("iplist:beta:apple")
		h.Up.PortalDown("beta", true)
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, apple, false, "admin"))(t).Result == refresh.Failed, "pinned down")
		h.Up.Site("main", "video", "youtube.com", "youtube.com")
		yt := h.Upstream("iplist:youtube.com")
		h.Up.Site("beta", "video", "youtube.com", "youtube.com", "ytimg.com")
		h.Up.PortalDown("main", true)
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, yt, false, "admin"))(t).Result == refresh.Failed, "unpinned switched portals")
	})

	t.Run("third failure notifies once and digest notifies only with news", func(t *testing.T) {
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
			{nil, true, 0, "failing", 1}, {nil, false, 0, "still_failing", 1}, {nil, false, 1, "still_failing", 1},
			{func() { h.Up.V2fly("b", "b.com\nb.net\n") }, true, 1, "changed", 1}, {func() { h.Up.V2fly("b", "") }, true, 1, "rejected", 1},
		} {
			if i > 0 {
				h.Advance(24 * time.Hour)
			}
			if tc.setup != nil {
				tc.setup()
			}
			last = round(t, h)
			h.Check(h.Notifies(last) == tc.notify && len(h.Events("routing.refresh_failing")) == tc.failEv && events.Int(last.Payload, tc.key) == tc.val, "day %d: %+v", i+1, last.Payload)
		}
		d, ok, err := h.Mod.Refresh.LastDigest(bg)
		h.Check(err == nil && ok && d.ID == last.ID, "LastDigest")
		h.Up.Fail("/v2fly/data/a", 0)
		h.Check(routingtest.Must(h.Mod.Refresh.Refresh(bg, a, false, "admin"))(t).Result == refresh.Same, "recovery")
		h.Up.Fail("/v2fly/data/a", http.StatusBadGateway)
		for range 3 {
			routingtest.Must(h.Mod.Refresh.Refresh(bg, a, false, "admin"))(t)
		}
		h.Check(len(h.Events("routing.refresh_failing")) == 2, "re-notified")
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
		st, _ := h.Job(job)
		h.Check(st == "interrupted" && svc(t, h, ids[2]).Failures == 0, "interrupted: %s", st)
		h.Up.Hang("/v2fly/data/c", false)
		h.StartJobs()
		h.Drain()
		st, e := h.Job(job)
		ch, d := h.Marks.Changes()[marks:], h.Events("routing.refresh_digest")
		h.Check(st == "succeeded" && svc(t, h, loose).LastChecked.IsZero() && h.Up.Requests("/v2fly/data/loose") == beforeLoose && len(ch) == 3 && ch[0].Actor[:4] == "job:" &&
			len(d) == 1 && events.Int(d[0].Payload, "changed") == 3 && events.Int(d[0].Payload, "added") == 3, "resumed: %s %s", st, e)
		rj := routingtest.Must(h.Mod.Refresh.RefreshNow(bg, loose, "admin"))(t)
		h.Drain()
		st, _ = h.Job(rj)
		h.Check(st == "succeeded" && !svc(t, h, loose).LastChecked.IsZero(), "RefreshNow loose: %s", st)
	})
}
