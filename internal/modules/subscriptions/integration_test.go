package subscriptions_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func memberNames(t *testing.T, s *subs.Service, id int64) string {
	t.Helper()
	ms, err := s.Members(context.Background(), id, access.All)
	sitetest.Must(t, err)
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Name
	}
	return strings.Join(out, ",")
}

func cutOffSetup(t *testing.T) (*serverstest.Harness, *subscriptions.Module, []int64, int64, string) {
	t.Helper()
	h, mod := substest.WithServers(t)
	substest.CutOffRotates(t, h.App, true)
	ctx := context.Background()
	ids := []int64{h.Provisioned(), h.AddServer("10.77.0.2"), h.AddServer("10.77.0.3")}
	sub, _ := mod.Subs.Create(ctx, 1, "Family", "", "", "admin")
	for _, id := range ids {
		sitetest.Must(t, mod.Subs.AddServers(ctx, sub, access.All, []int64{id}, "admin"))
	}
	alex, err := mod.Links.Create(ctx, substest.Owner, links.New{Name: "Alex", SubscriptionID: sub, Lang: "en"}, "admin")
	sitetest.Must(t, err)
	mom, err := mod.Links.Create(ctx, substest.Owner, links.New{Name: "Mom", SubscriptionID: sub, Lang: "en"}, "admin")
	sitetest.Must(t, err)
	momTok, _ := mod.Links.Token(ctx, mom, access.All)
	return h, mod, ids, alex, momTok
}

func cutOffStates(t *testing.T, mod *subscriptions.Module, link int64) string {
	t.Helper()
	c, ok, err := mod.Links.LatestCutOff(context.Background(), link)
	substest.MustCheck(t, err == nil && ok, "cut-off: %v %v", ok, err)
	out := make([]string, len(c.Items))
	for i, it := range c.Items {
		out[i] = it.State
	}
	return strings.Join(out, ",")
}

func TestRealServersIntegration(t *testing.T) {
	t.Run("activation auto-add and retirement", func(t *testing.T) {
		h, mod := substest.WithServers(t)
		ctx := context.Background()
		me, _ := mod.Subs.Create(ctx, 1, "Me", "", "", "admin")
		fam, _ := mod.Subs.Create(ctx, 1, "Family", "", "", "admin")
		s, _ := mod.Subs.Get(ctx, me, access.All)
		_, err := mod.Subs.Update(ctx, me, access.All, subs.Settings{Name: s.Name, Title: s.Title, Formats: s.Formats, DefaultFormat: s.DefaultFormat, UpdateHours: s.UpdateHours, HideStates: s.Hide.States, GraceMinutes: 30, AutoAdd: true}, "admin")
		sitetest.Must(t, err)
		id := h.Provisioned()
		substest.MustCheck(t, h.Server(id).State == "active", "state=%s", h.Server(id).State)
		h.WaitFor("nl-1 in Me", func() bool { return memberNames(t, mod.Subs, me) == "nl-1" })
		substest.Check(t, memberNames(t, mod.Subs, fam) == "", "Family got server")
		en := i18n.WithLocalizer(ctx, h.App.I18n.Localizer(i18n.EN, nil))
		resp, _, err := mod.Subs.Preview(en, me, access.All, "", false)
		substest.Check(t, err == nil && resp.Outcome == output.OK && len(resp.Lines) == 1 && strings.Contains(resp.Lines[0], "@nl-1.hosts.proxier.test:443") && strings.HasSuffix(resp.Lines[0], "#%F0%9F%87%B3%F0%9F%87%B1%20Netherlands%201"), "preview: %+v %v", resp.Lines, err)

		sitetest.Must(t, mod.Subs.AddServers(ctx, fam, access.All, []int64{id}, "admin"))
		sitetest.MustContain(t, h.Login.MustGet("/servers/"+itoa(id)), "Family, Me · links: 0")
		_, err = h.Mod.Retire.Retire(ctx, id, "nl-1", true, "admin")
		sitetest.Must(t, err)
		h.Drain()
		h.WaitFor("nl-1 removed", func() bool { return memberNames(t, mod.Subs, fam) == "" && memberNames(t, mod.Subs, me) == "" })
		resp, _, err = mod.Subs.Preview(en, me, access.All, "", false)
		substest.Check(t, err == nil && resp.Outcome == output.StubEmpty && resp.Lines[0] == output.StubURI("⚠️ No servers yet"), "empty preview")
		retired := 0
		for _, e := range h.Events("subscription.servers_changed") {
			if e.Payload["reason"] == "retired" {
				retired++
			}
		}
		substest.Check(t, h.Server(id).State == "retired" && retired == 2, "retired=%d", retired)
	})

	t.Run("fetch during and after rotation", func(t *testing.T) {
		h, mod := substest.WithServers(t)
		ctx, id := context.Background(), h.Provisioned()
		sub, _ := mod.Subs.Create(ctx, 1, "Family", "", "", "admin")
		sitetest.Must(t, mod.Subs.AddServers(ctx, sub, access.All, []int64{id}, "admin"))
		link, err := mod.Links.Create(ctx, substest.Owner, links.New{Name: "Mom", SubscriptionID: sub, Lang: "en"}, "admin")
		sitetest.Must(t, err)
		tok, _ := mod.Links.Token(ctx, link, access.All)
		fetch := func() string {
			rec := h.Site.Do(sitetest.Req{Path: "/s/" + tok, Addr: "198.51.100.23:5000"})
			sitetest.ExpectCode(t, rec, 200)
			return rec.Body.String()
		}
		before := fetch()
		reached, release := h.VPS.Hold(remote.OpComposeUp)
		job, err := h.Mod.Deploy.Rotate(ctx, id, "admin")
		sitetest.Must(t, err)
		<-reached
		substest.Check(t, fetch() == before, "served new values mid-flight")
		release()
		h.Drain()
		j, err := h.App.Jobs.Job(ctx, job)
		substest.MustCheck(t, err == nil && j.State == jobs.Succeeded, "rotation: %+v %v", j, err)
		after := fetch()
		substest.Check(t, after != before && strings.Split(after, "@")[0] != strings.Split(before, "@")[0], "credential unchanged")
	})

	t.Run("real cut-off rotates sequentially", func(t *testing.T) {
		h, mod, _, alex, mom := cutOffSetup(t)
		ctx := context.Background()
		creds := func() []string {
			rec := h.Site.Do(sitetest.Req{Path: "/s/" + mom, Addr: "198.51.100.23:5000"})
			sitetest.ExpectCode(t, rec, 200)
			ls := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
			for i, l := range ls {
				ls[i], _, _ = strings.Cut(l, "@")
			}
			return ls
		}
		before := creds()
		_, err := mod.Links.CutOff(ctx, alex, access.All, "admin")
		sitetest.Must(t, err)
		l, _ := mod.Links.Get(ctx, alex, access.All)
		substest.Check(t, l.State == "disabled", "Alex=%s", l.State)
		h.WaitFor("three rotations", func() bool { return cutOffStates(t, mod, alex) == "done,done,done" })
		h.Drain()
		substest.Check(t, len(h.Events("server.credentials_rotated")) == 3, "want 3 rotations")
		var rows []struct {
			ID        int64  `db:"id"`
			CreatedBy string `db:"created_by"`
		}
		sitetest.Must(t, h.App.DB.R.Select(&rows, `SELECT id, created_by FROM jobs WHERE type = 'servers.rotate' ORDER BY id`))
		ended := map[string]string{}
		for _, typ := range []string{"server.credentials_rotated", "server.redeploy_failed"} {
			for _, e := range h.Events(typ) {
				ended["event:"+itoa(e.ID)] = e.Actor
			}
		}
		for i := 1; i < len(rows); i++ {
			substest.Check(t, ended[rows[i].CreatedBy] == "job:"+itoa(rows[i-1].ID), "rotation #%d not chained", rows[i].ID)
		}
		after := creds()
		for i := range after {
			substest.Check(t, after[i] != before[i], "server %d kept credential", i+1)
		}
	})

	t.Run("real cut-off with unreachable server and retry", func(t *testing.T) {
		h, mod, ids, alex, _ := cutOffSetup(t)
		ctx := context.Background()
		h.Unreachable(h.Server(ids[1]).IP, true)
		_, err := mod.Links.CutOff(ctx, alex, access.All, "admin")
		sitetest.Must(t, err)
		h.WaitFor("chain ends", func() bool { return cutOffStates(t, mod, alex) == "done,failed,done" })
		h.Drain()
		c, _, _ := mod.Links.LatestCutOff(ctx, alex)
		substest.Check(t, c.Items[1].ServerID == ids[1] && c.Items[1].Error != "", "failed item: %+v", c.Items[1])
		rotated := map[string]bool{}
		for _, e := range h.Events("server.credentials_rotated") {
			rotated[e.Subject.ID] = true
		}
		substest.Check(t, rotated[itoa(ids[0])] && !rotated[itoa(ids[1])] && rotated[itoa(ids[2])], "rotated: %v", rotated)
		sitetest.MustContain(t, h.Login.MustGet("/links/"+itoa(alex)), "/links/"+itoa(alex)+"/cutoff/2/retry")
		h.Unreachable(h.Server(ids[1]).IP, false)
		sitetest.Must(t, mod.Links.RetryCutOff(ctx, alex, access.All, 2, "admin"))
		h.WaitFor("retry", func() bool { return cutOffStates(t, mod, alex) == "done,done,done" })
	})
}
