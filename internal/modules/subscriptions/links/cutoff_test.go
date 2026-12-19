package links_test

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func threeServers(t *testing.T) (*substest.Harness, int64) {
	t.Helper()
	h := substest.New(t)
	substest.CutOffRotates(t, h.App, true)
	h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
	id, _ := h.Link(h.Subscription("Family", 1, 2, 3), "Alex")
	return h, id
}

func wantStates(t *testing.T, h *substest.Harness, linkID int64, want ...string) links.CutOff {
	t.Helper()
	c, ok, err := h.Mod.Links.LatestCutOff(bg, linkID)
	substest.MustCheck(t, err == nil && ok, "latest cut-off: %v %v", ok, err)
	got := make([]string, len(c.Items))
	for i, it := range c.Items {
		if got[i] = it.State; it.Error != "" {
			got[i] += ":" + it.Error
		}
	}
	substest.MustCheck(t, slices.Equal(got, want), "items %v, want %v", got, want)
	return c
}

func queued(h *substest.Harness) int {
	return h.Count(`SELECT count(*) FROM jobs WHERE type = ? AND state = 'queued'`, substest.FakeRotate)
}

func finishRunning(t *testing.T, h *substest.Harness, c links.CutOff, failure string) links.CutOffItem {
	t.Helper()
	for _, it := range c.Items {
		if it.State == "running" {
			h.Exec(`UPDATE jobs SET state = 'succeeded' WHERE id = ?`, it.JobID)
			if failure == "" {
				h.Rotated(it.JobID, it.ServerID)
			} else {
				h.RotationFailed(it.JobID, it.ServerID, failure)
			}
			return it
		}
	}
	t.Fatalf("nothing running: %+v", c.Items)
	return links.CutOffItem{}
}

func TestCutOffChainFailureRetrySkipsAndPlan(t *testing.T) {
	t.Run("sequential chain and idempotency", func(t *testing.T) {
		h, id := threeServers(t)
		_, err := h.Mod.Links.CutOff(bg, id, access.All, "admin")
		sitetest.Must(t, err)
		l, _ := h.Mod.Links.Get(bg, id, access.All)
		substest.MustCheck(t, l.State == "disabled" && len(h.Events("link.disabled")) == 1, "not disabled")
		p := h.Events("link.cut_off")[0].Payload
		substest.Check(t, p["servers"] == "nl-1, de-1, fi-1" && p["skipped"] == "", "payload: %+v", p)
		c := wantStates(t, h, id, "running", "waiting", "waiting")
		j, err := h.App.Jobs.Job(bg, c.Items[0].JobID)
		substest.MustCheck(t, err == nil && queued(h) == 1 && j.ResourceKey == "server:1" && j.CreatedBy == "admin", "first job: %+v %v", j, err)
		first := finishRunning(t, h, c, "")
		c = wantStates(t, h, id, "done", "running", "waiting")
		j2, _ := h.App.Jobs.Job(bg, c.Items[1].JobID)
		substest.Check(t, j2.ResourceKey == "server:2" && j2.CreatedBy[:6] == "event:", "second job: %+v", j2)
		h.Rotated(first.JobID, first.ServerID)
		h.RotationFailed(first.JobID, first.ServerID, "late")
		h.Rotated(9999, 2)
		h.Feed(events.Event{Type: "server.redeploy_failed", Actor: events.JobActor(c.Items[1].JobID), Payload: map[string]any{"kind": "redeploy", "error": "x"}})
		h.Feed(events.Event{Type: "server.credentials_rotated", Actor: "admin"})
		finishRunning(t, h, wantStates(t, h, id, "done", "running", "waiting"), "")
		finishRunning(t, h, wantStates(t, h, id, "done", "done", "running"), "")
		wantStates(t, h, id, "done", "done", "done")
		substest.Check(t, queued(h) == 0, "queued=%d", queued(h))
	})

	t.Run("failure, cancellation, and retry", func(t *testing.T) {
		h, id := threeServers(t)
		_, err := h.Mod.Links.CutOff(bg, id, access.All, "admin")
		sitetest.Must(t, err)
		finishRunning(t, h, wantStates(t, h, id, "running", "waiting", "waiting"), "")
		finishRunning(t, h, wantStates(t, h, id, "done", "running", "waiting"), "ssh: connection refused")
		wantStates(t, h, id, "done", "failed:ssh: connection refused", "running")
		substest.Check(t, errors.Is(h.Mod.Links.RetryCutOff(bg, id, access.All, 1, "admin"), links.ErrNotRetryable), "retried done")
		sitetest.Must(t, h.Mod.Links.RetryCutOff(bg, id, access.All, 2, "admin"))
		c := wantStates(t, h, id, "done", "waiting", "running")
		substest.Check(t, queued(h) == 1, "queued=%d", queued(h))
		h.Exec(`UPDATE jobs SET state = 'cancelled' WHERE id = ?`, c.Items[2].JobID)
		h.Feed(events.Event{Type: "server.redeploy_failed", Actor: "job:" + strconv.FormatInt(c.Items[2].JobID, 10), Payload: map[string]any{"kind": "rotate", "error": "context canceled", "cancelled": true}})
		finishRunning(t, h, wantStates(t, h, id, "done", "running", "failed:cancelled"), "")
		wantStates(t, h, id, "done", "done", "failed:cancelled")
	})

	t.Run("skips, disabled/deleted, rotation off", func(t *testing.T) {
		h, id := threeServers(t)
		h.Rotator.Refuse(1, servers.ErrNotActive)
		h.Rotator.Refuse(3, servers.ErrNothingToRotate)
		_, err := h.Mod.Links.CutOff(bg, id, access.All, "admin")
		sitetest.Must(t, err)
		c := wantStates(t, h, id, "skipped:"+links.ReasonNotInService, "running", "skipped:"+links.ReasonNothing)
		p := h.Events("link.cut_off")[0].Payload
		substest.Check(t, p["servers"] == "de-1" && p["skipped"] == "nl-1, fi-1", "payload: %+v", p)
		finishRunning(t, h, c, "")
		wantStates(t, h, id, "skipped:"+links.ReasonNotInService, "done", "skipped:"+links.ReasonNothing)

		h2, id2 := threeServers(t)
		sitetest.Must(t, h2.Mod.Links.Disable(bg, id2, access.All, "admin"))
		_, err = h2.Mod.Links.CutOff(bg, id2, access.All, "admin")
		sitetest.Must(t, err)
		substest.Check(t, len(h2.Events("link.disabled")) == 1, "double disabled")
		h2.Rotator.Refuse(2, servers.ErrNotActive)
		finishRunning(t, h2, wantStates(t, h2, id2, "running", "waiting", "waiting"), "")
		wantStates(t, h2, id2, "done", "skipped:"+links.ReasonNotInService, "running")
		sitetest.Must(t, h2.Mod.Links.Delete(bg, id2, access.All, "admin"))
		_, err = h2.Mod.Links.CutOff(bg, id2, access.All, "admin")
		substest.Check(t, errors.Is(err, links.ErrDeleted), "deleted cutoff: %v", err)
		_, err = h2.Mod.Links.PlanCutOff(bg, id2, access.All)
		substest.Check(t, errors.Is(err, links.ErrDeleted), "deleted plan: %v", err)

		off := "skipped:" + links.ReasonRotationOff
		h3, id3 := threeServers(t)
		substest.CutOffRotates(t, h3.App, false)
		pl, err := h3.Mod.Links.PlanCutOff(bg, id3, access.All)
		substest.MustCheck(t, err == nil && pl.RotationOff && len(pl.Rotate) == 0 && len(pl.Skip) == 3 && pl.OtherLinks == 0, "plan off: %+v %v", pl, err)
		_, err = h3.Mod.Links.CutOff(bg, id3, access.All, "admin")
		sitetest.Must(t, err)
		wantStates(t, h3, id3, off, off, off)
		substest.Check(t, queued(h3) == 0, "rotation off queued jobs")

		h4, id4 := threeServers(t)
		_, err = h4.Mod.Links.CutOff(bg, id4, access.All, "admin")
		sitetest.Must(t, err)
		c4 := wantStates(t, h4, id4, "running", "waiting", "waiting")
		substest.CutOffRotates(t, h4.App, false)
		finishRunning(t, h4, c4, "")
		wantStates(t, h4, id4, "done", off, off)
	})

	t.Run("plan counts and no rotator", func(t *testing.T) {
		h, id := threeServers(t)
		h.Catalog.SetHealth(2, "blocked", substest.HealthySince)
		h.Rotator.Refuse(3, servers.ErrNothingToRotate)
		h.Link(h.Subscription("Mine", 2), "Me")
		fam := h.Subscription("Family 2", 1)
		h.Link(fam, "Dad")
		dis, _ := h.Link(fam, "Old")
		exp, _ := h.Link(fam, "Expired")
		sitetest.Must(t, h.Mod.Links.Disable(bg, dis, access.All, "admin"))
		sitetest.Must(t, h.Mod.Links.SetExpiry(bg, exp, access.All, h.Now.Add(1), "admin"))
		h.Link(h.Subscription("Other", 3), "Nobody")
		l, _ := h.Mod.Links.Get(bg, id, access.All)
		h.Link(l.SubscriptionID, "Mom")
		h.Advance(2)
		p, err := h.Mod.Links.PlanCutOff(bg, id, access.All)
		sitetest.Must(t, err)
		substest.MustCheck(t, len(p.Rotate) == 2 && p.Rotate[0].Health == "healthy" && p.Rotate[1].Health == "blocked" && len(p.Skip) == 1 && p.Skip[0].Reason == links.ReasonNothing && p.OtherLinks == 3 && p.OtherSubs == 3 && queued(h) == 0, "plan: %+v", p)
		h.Catalog.Drop(1)
		h.Rotator.Refuse(1, servers.ErrNotActive)
		p, _ = h.Mod.Links.PlanCutOff(bg, id, access.All)
		substest.Check(t, len(p.Skip) == 2 && p.Skip[0].Reason == links.ReasonNotInService && p.Skip[0].Health == "", "dropped: %+v", p.Skip)
		hNo := substest.New(t, substest.NoRotator())
		noID, _ := hNo.Link(hNo.Subscription("Family", 1), "Alex")
		_, err = hNo.Mod.Links.PlanCutOff(bg, noID, access.All)
		substest.Check(t, errors.Is(err, links.ErrNoRotator) && !hNo.Mod.Links.CanCutOff(), "no rotator: %v", err)
	})
}
