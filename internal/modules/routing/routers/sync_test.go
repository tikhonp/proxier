package routers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
)

var (
	bg         = context.Background()
	openaiHash = routeros.EntriesHash(entries("openai.com", "chatgpt.com"))
)

func entries(names ...string) []routeros.Entry {
	return store.Map(names, func(n string) routeros.Entry {
		return routeros.Entry{Name: strings.TrimPrefix(n, "full:"), Exact: strings.HasPrefix(n, "full:")}
	})
}
func lastSync(t *testing.T, h *routingtest.Harness, id int64) routers.Sync {
	t.Helper()
	s := routingtest.Must(h.Mod.Routers.Syncs(bg, id, 0, 1))(t)
	h.Check(len(s) > 0, "no sync")
	return s[0]
}
func applied(t *testing.T, h *routingtest.Harness, id int64) map[string]routers.Applied {
	t.Helper()
	return routingtest.Must(h.Mod.Routers.Applied(bg, id))(t)
}
func router(t *testing.T, h *routingtest.Harness, id int64) routers.Router {
	t.Helper()
	return routingtest.Must(h.Mod.Routers.Get(bg, id, access.All))(t)
}
func setCustom(t *testing.T, h *routingtest.Harness, id int64, tag string, names ...string) {
	t.Helper()
	rows := store.Map(names, func(n string) services.DomainRow {
		return services.DomainRow{Domain: strings.TrimPrefix(n, "full:"), Exact: strings.HasPrefix(n, "full:")}
	})
	routingtest.Must(h.Mod.Services.SaveCustom(bg, id, access.All, services.Edit{Name: tag, Tag: tag, Rows: rows}, "admin"))(t)
}
func routerOf(t *testing.T, payload []byte) int64 {
	t.Helper()
	var p struct {
		RouterID int64 `json:"router_id"`
	}
	sitetest.Must(t, json.Unmarshal(payload, &p))
	return p.RouterID
}
func knownHosts(t *testing.T, h *routingtest.Harness) map[string]sshx.KnownHost {
	t.Helper()
	out := map[string]sshx.KnownHost{}
	for _, k := range routingtest.Must(h.App.SSH.KnownHosts(bg))(t) {
		out[k.Address] = k
	}
	return out
}
func fakes(t *testing.T, h *routingtest.Harness, jump bool) (*routerostest.Router, *sshxtest.Server, routers.Connection) {
	t.Helper()
	r := routerostest.New(t, h.Key())
	var j *sshxtest.Server
	if jump {
		j = routerostest.Jump(t, h.Key())
	}
	return r, j, routingtest.Conn(r, j)
}
func openaiRouter(t *testing.T, opts ...routingtest.RouterOption) (*routingtest.Harness, *routerostest.Router, int64) {
	t.Helper()
	h := routingtest.New(t)
	h.App.SSH.CloseGrace = 100 * time.Millisecond
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	r, id := h.Router("Telepat", 0, opts...)
	return h, r, id
}

func TestJumpUserCommandsAndHops(t *testing.T) {
	sitetest.MustContain(t, routers.JumpUserCommands("proxier", "ssh-ed25519 AAAA proxier@home\n"),
		"useradd --create-home --shell /usr/sbin/nologin --password '*' proxier",
		"mkdir -p -m 700 ~proxier/.ssh",
		"'restrict,port-forwarding ssh-ed25519 AAAA proxier@home'",
		"chmod 600 ~proxier/.ssh/authorized_keys",
		"chown -R proxier: ~proxier/.ssh")
	behind, direct := routers.Router{Conn: routers.Connection{Host: "10.20.2.1", Tailnet: true, JumpHost: "parents-pi"}}, routers.Router{Conn: routers.Connection{Host: "10.20.1.1"}}
	up, off := tailnet.Status{State: tailnet.Running, Name: "proxier"}, tailnet.Status{State: tailnet.Off}
	for _, c := range []struct {
		r    routers.Router
		s    routers.Sync
		node tailnet.Status
		want string
	}{
		{behind, routers.Sync{Hop: "tailnet", Error: "The tailnet is off."}, off, "[tailnet:off::proxier][jump:not-tried::parents-pi][router:not-tried::10.20.2.1]"},
		{behind, routers.Sync{Hop: "jump", Error: "no route"}, up, "[tailnet:up::proxier][jump:offline::parents-pi][router:not-tried:parents-pi:10.20.2.1]"},
		{behind, routers.Sync{Hop: "router", Error: "refused Proxier's key"}, up, "[tailnet:up::proxier][jump:up::parents-pi][router:refused::10.20.2.1]"},
		{behind, routers.Sync{Hop: "router", Error: "host key changed"}, up, "[tailnet:up::proxier][jump:up::parents-pi][router:key-changed::10.20.2.1]"},
		{direct, routers.Sync{Hop: "router", Error: "connection refused"}, off, "[router:offline::10.20.1.1]"},
	} {
		s := strings.Join(store.Map(routers.Hops(c.r, c.s, c.node), func(h routers.Hop) string {
			return fmt.Sprintf("[%s:%s:%s:%s]", h.Kind, h.Result, h.Via, h.Label)
		}), "")
		routingtest.Check(t, s == c.want, "Hops: got %s, want %s", s, c.want)
	}
}

func TestSyncCoalesceOwnershipAndSubdomains(t *testing.T) {
	t.Run("coalesce and remove", func(t *testing.T) {
		// First sync records mtvpn tags without pushing; coalesces changes & refreshes; removes cleanly.
		h := routingtest.New(t)
		h.Up.V2fly("openai", "openai.com\nchatgpt.com\nfull:api.openai.com\n")
		h.List("Main", h.Upstream("v2fly:openai"), h.Custom("mine", "example.org", "full:x.example.net"))
		r, id := h.Router("Home", 0)
		r.Seed("openai", entries("openai.com", "chatgpt.com", "full:api.openai.com")...)
		r.Seed("mine", entries("example.org", "full:x.example.net")...)
		h.SyncNow(id)
		h.Check(len(r.Imports()) == 0 && lastSync(t, h, id).Recorded == 2 && applied(t, h, id)["openai"].Suffix == 2 && router(t, h, id).InfraPins == 2, "first sync")
		h.SyncNow(id)
		h.Check(lastSync(t, h, id).Unchanged == 2 && len(h.Events("routing.router_synced")) == 1, "second sync wasn't quiet no-op")
		for i, name := range []string{"a", "b", "c", "d", "e"} {
			h.Up.V2fly(name, name+".com\n")
			h.List("Main", h.Upstream("v2fly:"+name))
			if i < 4 {
				h.Step(2 * time.Second)
			}
		}
		jobs := h.JobsOf(routers.JobSync)
		last := jobs[len(jobs)-1]
		h.Check(last.Merged == 4 && last.RunAfter.Equal(h.Clock().Add(5*time.Second)) && len(r.Imports()) == 0, "coalesce: %+v", last)
		h.Step(6 * time.Second)
		ops, err := routeros.ParseScript(r.Import(1))
		h.Check(err == nil && len(ops) == 5 && len(r.Files()) == 0, "coalesced blocks: %d %v %v", len(ops), err, r.Files())
		h.Up.V2fly("a", "a.com\na2.com\n")
		h.Up.V2fly("b", "b.com\nb2.com\n")
		sa, _ := h.Mod.Services.ByTag(bg, "a", access.All)
		sb, _ := h.Mod.Services.ByTag(bg, "b", access.All)
		beforeJobs := len(h.JobsOf(routers.JobSync))
		for _, sid := range []int64{sa.ID, sb.ID} {
			routingtest.Must(h.Mod.Refresh.Refresh(bg, sid, false, "admin"))(t)
		}
		h.Check(len(h.JobsOf(routers.JobSync)) == beforeJobs+1, "two refreshes didn't coalesce")
		h.Step(31 * time.Second)
		h.Check(slices.Equal(r.Names("a"), []string{"a.com", "a2.com"}) && slices.Equal(r.Names("b"), []string{"b.com", "b2.com"}), "refreshed")
		sitetest.Must(t, h.Mod.Lists.Remove(bg, 1, access.All, sa.ID, "admin"))
		h.Step(31 * time.Second)
		_, still := applied(t, h, id)["a"]
		h.Check(!still && !r.Holds("a.com") && lastSync(t, h, id).Plan[0].Why == routers.WhyLeftList, "removed service remained")
	})

	// Gaining tag pushed before losing/leaving tag; shared domain never dropped mid-sync.
	for _, leave := range []bool{false, true} {
		t.Run(fmt.Sprintf("ownership_leave_%v", leave), func(t *testing.T) {
			h2 := routingtest.New(t)
			h2.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
			anth, mine := h2.Upstream("v2fly:anthropic"), h2.Custom("mine", "claude.ai", "mine.org")
			main := h2.List("Main", anth, mine)
			r2, id2 := h2.Router("Home", 0)
			h2.SyncNow(id2)
			r2.OnImport(func(int) { h2.Check(r2.Holds("claude.ai"), "claude.ai lost mid-sync") })
			if leave {
				sitetest.Must(t, h2.Mod.Lists.Remove(bg, main, access.All, anth, "admin"))
			} else {
				_, _, err := h2.Mod.Lists.Move(bg, main, access.All, mine, false, "admin")
				sitetest.Must(t, err)
			}
			h2.Step(31 * time.Second)
			body, want2 := string(r2.Import(2)), store.Pick(leave, "# remove anthropic", "# update anthropic")
			i1, i2 := strings.Index(body, "# update mine"), strings.Index(body, want2)
			h2.Check(i1 >= 0 && i1 < i2, "leave=%v push order", leave)
		})
	}

	t.Run("subdomains pins duplicates rename", func(t *testing.T) {
		// ADR 0016 subdomains, infra pins, untagged adoption, duplicate healing, rename push order.
		h3 := routingtest.New(t)
		h3.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
		h3.Up.V2fly("google", "google.com\ndns.google\n")
		mine := h3.Custom("mine", "full:console.anthropic.com", "api.claude.ai")
		main := h3.List("Main", h3.Upstream("v2fly:anthropic"), mine, h3.Upstream("v2fly:google"))
		r3, id3 := h3.Router("Home", 0)
		r3.SeedUntagged("google.com", false)
		r3.SeedUntagged("example.org", false)
		job := h3.SyncNow(id3)
		h3.Check(slices.Equal(r3.Names("mine"), []string{"api.claude.ai", "console.anthropic.com"}) && slices.Equal(r3.Names("google"), []string{"google.com"}) && r3.Untagged() == 2 && r3.Holds("example.org"), "initial")
		sitetest.MustContain(t, h3.JobLog(job), "dns.google: skipped, it is an infra pin (mtvpn:doh) on Home.")
		imports := len(r3.Imports())
		_, _, err := h3.Mod.Lists.Move(bg, main, access.All, mine, false, "admin")
		sitetest.Must(t, err)
		h3.Step(31 * time.Second)
		h3.Check(len(r3.Imports()) == imports, "subdomain reorder pushed")
		r3.DuplicateEntries("google")
		h3.SyncNow(id3)
		dns, list := r3.Tag("google")
		h3.Check(len(dns) == 1 && len(list) == 1, "duplicates not healed")
		setCustom(t, h3, mine, "personal", "api.claude.ai")
		h3.Step(31 * time.Second)
		body := string(r3.Import(len(r3.Imports())))
		p1, p2 := strings.Index(body, "# update personal"), strings.Index(body, "# remove mine")
		h3.Check(p1 >= 0 && p1 < p2, "rename order")
	})
}

func TestRetriesVerifySplitPreviewAndHangs(t *testing.T) {
	t.Run("offline backoff recovery auth hostkey", func(t *testing.T) {
		// Offline 4 attempts + backoff + recovery, quiet single-failure recovery, refused key, rotated host key.
		h := routingtest.New(t)
		r, id := h.Router("Home", 0)
		r.Offline(true)
		h.StartJobs()
		h.Up.V2fly("openai", "openai.com\n")
		h.List("Main", h.Upstream("v2fly:openai"))
		h.Step(31 * time.Second)
		for i, wait := range []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour} {
			ev := h.Events("routing.router_sync_failed")
			h.Check(len(ev) == i+1 && !events.Bool(ev[i].Payload, "final") && !h.Notifies(ev[i]), "attempt %d", i+1)
			h.Step(wait - time.Second)
			h.Check(len(h.Events("routing.router_sync_failed")) == i+1, "attempt %d early", i+2)
			h.Step(time.Second)
		}
		ev := h.Events("routing.router_sync_failed")
		h.Check(len(ev) == 4 && events.Bool(ev[3].Payload, "final") && h.Notifies(ev[3]) && len(h.Events("job.failed")) == 0, "4th attempt")
		r.Offline(false)
		h.SyncNow(id)
		rec := h.Events("routing.router_recovered")
		h.Check(len(rec) == 1 && h.Notifies(rec[0]) && events.Int(rec[0].Payload, "failures") == 4, "recovered")
		r.Offline(true)
		h.SyncNow(id)
		r.Offline(false)
		h.Step(5 * time.Minute)
		rec = h.Events("routing.router_recovered")
		h.Check(len(rec) == 2 && !h.Notifies(rec[1]), "quiet recovery")
		r2, id2 := h.Router("Refused", 0)
		r2.Server.BlockLogins("*", true)
		h.SyncNow(id2)
		h.Check(lastSync(t, h, id2).Hop == "router" && strings.Contains(lastSync(t, h, id2).Error, "refused Proxier's key"), "refused key")
		r3, id3 := h.Router("Rotated", 0)
		r3.Server.RotateHostKey()
		st, _ := h.Job(h.SyncNow(id3))
		h.Check(st == "failed" && len(r3.Imports()) == 0 && len(h.Events("ssh.host_key_changed")) == 1, "host key changed: %s", st)
	})

	t.Run("partial push keeps landed tags", func(t *testing.T) {
		h2 := routingtest.New(t)
		a, b, c := h2.Custom("a", routingtest.Names("a", 0, 1990)...), h2.Custom("b", "b-old.com"), h2.Custom("c", "c-old.com")
		h2.List("Main", a, b, c)
		rf, rid := h2.Router("Home", 0)
		h2.SyncNow(rid)
		oldC := applied(t, h2, rid)["c"]
		setCustom(t, h2, a, "a", routingtest.Names("a", 0, 1999)...)
		setCustom(t, h2, b, "b", "b-old.com", "b-new.com")
		setCustom(t, h2, c, "c", "c-old.com", "c-new.com")
		n := len(rf.Imports())
		rf.FailAtBlock(n+2, 2, "syntax error (line 9 column 12)")
		h2.Step(31 * time.Second)
		got := applied(t, h2, rid)
		h2.Check(len(rf.Files()) == 0 && got["c"] == oldC && got["b"].Hash == routeros.EntriesHash(entries("b-old.com", "b-new.com")), "partial push")
		h2.Step(5 * time.Minute)
		ops, _ := routeros.ParseScript(rf.Import(n + 3))
		h2.Check(len(ops) == 1 && ops[0].Tag == "c" && lastSync(t, h2, rid).State == "done", "retry c only")
	})

	t.Run("verify mismatch and 6000-domain split", func(t *testing.T) {
		h3 := routingtest.New(t)
		h3.Up.V2fly("openai", routingtest.Lines("o", 0, 5))
		h3.Up.V2fly("big", routingtest.Lines("big", 0, 6000))
		h3.List("Main", h3.Upstream("v2fly:openai"))
		rv, rvid := h3.Router("Verify", 0)
		rv.DropListAdds("openai", 2)
		h3.SyncNow(rvid)
		sv := lastSync(t, h3, rvid)
		h3.Check(sv.State == "failed" && sv.Step == "verify" && sv.Error == "openai: 3 names on the router, 5 expected.", "verify: %+v", sv)
		h3.Step(5 * time.Minute)
		h3.List("Main", h3.Upstream("v2fly:big"))
		h3.Step(31 * time.Second)
		h3.Check(len(rv.Names("big")) == 6000 && applied(t, h3, rvid)["big"].Suffix == 6000, "big split: %d", len(rv.Names("big")))
	})

	t.Run("marker and preview", func(t *testing.T) {
		// Marker skips paused/untested; Preview read-only + switch-list + offline preview.
		h4 := routingtest.New(t)
		_, active := h4.Router("Active", 0)
		_, paused := h4.Router("Paused", 0)
		h4.Exec(`UPDATE routing_routers SET state = 'paused' WHERE id = ?`, paused)
		untested := routingtest.Must(h4.Mod.Routers.Create(bg, routingtest.Owner, "Untested", 1, routers.Connection{Host: "10.20.9.1"}, 0, "admin"))(t)
		other := h4.List("Other")
		_, elsewhere := h4.Router("Elsewhere", other)
		synced := func() (ids []int64) {
			for _, j := range h4.JobsOf(routers.JobSync) {
				ids = append(ids, routerOf(t, j.Payload))
			}
			slices.Sort(ids)
			return slices.Compact(ids)
		}
		h4.Up.V2fly("openai", "openai.com\n")
		oa, mine := h4.Upstream("v2fly:openai"), h4.Custom("mine", "mine.org")
		h4.List("Main", oa, mine)
		h4.Check(slices.Equal(synced(), []int64{active}), "Main change: %v", synced())
		h4.List("Other", oa)
		h4.Check(slices.Equal(synced(), []int64{active, elsewhere}), "Other change: %v", synced())
		h4.Exec(`UPDATE routing_routers SET state = 'paused' WHERE id = ?`, elsewhere)
		h4.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
		routingtest.Must(h4.Mod.Refresh.Refresh(bg, oa, false, "admin"))(t)
		js := h4.JobsOf(routers.JobSync)
		h4.Check(len(js) == 2 && js[1].Merged == 0, "refresh merged: %+v", js)
		sitetest.Must(t, h4.Mod.Routers.SetList(bg, untested, access.All, other, "admin"))
		h4.Check(slices.Equal(synced(), []int64{active, elsewhere}), "inactive/untested: %v", synced())
		rf4 := h4.RouterFake(active)
		rf4.SeedUntagged("x.org", false)
		before := router(t, h4, active)
		preview := func() routers.Sync {
			h4.StartJobs()
			pid := routingtest.Must(h4.Mod.Routers.Preview(bg, active, access.All, "admin"))(t)
			h4.Settle()
			return routingtest.Must(h4.Mod.Routers.SyncRecord(bg, active, pid))(t)
		}
		p1 := preview()
		after := router(t, h4, active)
		h4.Check(p1.Added == 2 && strings.Contains(p1.Script, "# update openai (+2)") &&
			!slices.ContainsFunc(rf4.Commands(), func(c string) bool { return c == "import" || c == "remove-file" || c == "remove-sync-files" }) &&
			len(rf4.Imports()) == 0 && len(rf4.Files()) == 0 && len(rf4.Tags()) == 0 && len(applied(t, h4, active)) == 0 &&
			len(h4.Events("routing.router_synced")) == 0 && len(h4.Events("routing.router_sync_failed")) == 0 && len(h4.Events("routing.router_connected")) == 0 &&
			after.Untagged == before.Untagged && after.ReadAt.Equal(before.ReadAt) && after.LastResult == "", "preview mutated: %+v %+v", p1, after)
		rf4.Offline(true)
		pf := preview()
		rt := router(t, h4, active)
		h4.Check(pf.State == "failed" && pf.Step == "connect" && strings.Contains(pf.Error, "can't reach the router") &&
			rt.Failures == 0 && rt.LastResult == "" && len(h4.Events("routing.router_sync_failed")) == 0 && len(h4.Events("job.failed")) == 0, "failed preview: %+v %+v", pf, rt)
		rf4.Offline(false)
		h4.SyncNow(active)
		sitetest.Must(t, h4.Mod.Routers.SetList(bg, active, access.All, other, "admin"))
		p2 := preview()
		h4.Check(p2.Removed == 1 && p2.Unchanged == 1 && strings.Contains(p2.Script, `remove [find comment="mine"`), "switch preview")
	})

	// Keepalive regression (ADR 0010): direct & behind jump.
	for _, tc := range []struct {
		name string
		opts []routingtest.RouterOption
	}{{"direct", nil}, {"jump", []routingtest.RouterOption{routingtest.ViaJump()}}} {
		t.Run("keepalive/"+tc.name, func(t *testing.T) {
			hk, rk, rkID := openaiRouter(t, tc.opts...)
			hk.App.SSH.KeepAlive = 50 * time.Millisecond
			rel := rk.Hold(1)
			done := make(chan struct{})
			defer close(done)
			go func() {
				defer rel()
				for len(rk.Imports()) == 0 {
					select {
					case <-done:
						return
					case <-time.After(5 * time.Millisecond):
					}
				}
				select {
				case <-done:
				case <-time.After(200 * time.Millisecond):
				}
			}()
			st, e := hk.Job(hk.SyncNow(rkID))
			hk.Check(st == "succeeded" && len(hk.Events("routing.router_sync_failed")) == 0 && len(rk.Imports()) == 1 && applied(t, hk, rkID)["openai"].Hash == openaiHash, "keepalive %s: %s %s", tc.name, st, e)
		})
	}

	// Forgotten import, stalled jump link, lost session: reconnect, cleanup, record landed, retry no-op.
	for _, tc := range []struct {
		name, wantErr string
		setup         func(*routingtest.Harness, *routerostest.Router, int64)
	}{
		{"forgotten import", "the import did not end within 300ms", func(h *routingtest.Harness, r *routerostest.Router, _ int64) {
			r.ForgetImport(1)
			h.Mod.Routers.ImportTimeout = func(int) time.Duration { return 300 * time.Millisecond }
		}},
		{"jump link stalls", "", func(h *routingtest.Harness, r *routerostest.Router, id int64) {
			h.App.SSH.KeepAlive = 50 * time.Millisecond
			links := sshxtest.NewLinks()
			h.App.SSH.Dial = links.Dial
			jump := h.JumpFake(id)
			r.OnImport(func(n int) {
				if n == 1 {
					links.Stall(jump.Addr)
				}
			})
		}},
		{"session lost", "without exit status", func(_ *routingtest.Harness, r *routerostest.Router, _ int64) { r.LoseImport(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hh, rr, rid := openaiRouter(t, routingtest.ViaJump())
			tc.setup(hh, rr, rid)
			job := hh.SyncNow(rid)
			ev := hh.Events("routing.router_sync_failed")
			st, _ := hh.Job(job)
			hh.Check(st == "queued" && len(ev) == 1 && ev[0].Payload["step"] == "push" && !events.Bool(ev[0].Payload, "final"), "attempt 1: %s", st)
			if tc.wantErr != "" {
				sitetest.MustContain(t, ev[0].Payload["error"].(string), tc.wantErr)
			}
			hh.Check(len(rr.Files()) == 0 && applied(t, hh, rid)["openai"].Hash == openaiHash, "cleanup/landed")
			hh.Step(5 * time.Minute)
			st, e := hh.Job(job)
			hh.Check(st == "succeeded" && len(rr.Imports()) == 1, "retry: %s %s", st, e)
		})
	}

	// Cancel & restart during forgotten import; upload stall; slow DNS padding; end-jobs & permission warning.
	for _, cancel := range []bool{true, false} {
		t.Run(fmt.Sprintf("forgotten_cancel_%v", cancel), func(t *testing.T) {
			hh, rr, rid := openaiRouter(t, routingtest.ViaJump())
			rr.ForgetImport(1)
			hh.StartJobs()
			job, _ := hh.Mod.Routers.SyncNow(bg, rid, access.All, "admin")
			hh.WaitFor("import", func() bool { return len(rr.Imports()) == 1 })
			file := routeros.FileName(strconv.FormatInt(job, 10), 1)
			if cancel {
				sitetest.Must(t, hh.App.Jobs.Cancel(bg, job, "admin"))
				hh.Settle()
			} else {
				hh.StopJobs()
			}
			st, _ := hh.Job(job)
			hh.Check(st == store.Pick(cancel, "cancelled", "interrupted") && slices.Contains(rr.Files(), file), "cancel=%v: %s", cancel, st)
			if cancel {
				job = hh.SyncNow(rid)
			} else {
				hh.StartJobs()
				hh.Settle()
			}
			st, _ = hh.Job(job)
			hh.Check(st == "succeeded" && len(rr.Files()) == 0 && len(rr.Imports()) == 1, "after cancel=%v: %s", cancel, st)
		})
	}

	t.Run("upload stall", func(t *testing.T) {
		hu, ru, idu := openaiRouter(t, routingtest.ViaJump())
		hu.App.SSH.KeepAlive = 50 * time.Millisecond
		links := sshxtest.NewLinks()
		hu.App.SSH.Dial = links.Dial
		var once sync.Once
		ru.Server.OnUpload(func(string) { once.Do(func() { links.Stall(hu.JumpFake(idu).Addr) }) })
		jobU := hu.SyncNow(idu)
		evU := hu.Events("routing.router_sync_failed")
		hu.Check(len(evU) == 1 && strings.Contains(evU[0].Payload["error"].(string), "the connection to the router was lost"), "upload stall")
		hu.Step(5 * time.Minute)
		st, _ := hu.Job(jobU)
		hu.Check(st == "succeeded" && len(ru.Imports()) == 1, "upload retry: %s", st)
	})

	t.Run("slow DNS padding", func(t *testing.T) {
		hs, rs, ids := openaiRouter(t)
		rs.SlowDNSRead(300 * time.Millisecond)
		rel := rs.Hold(1)
		done := make(chan struct{})
		defer close(done)
		go func() {
			defer rel()
			for len(rs.Imports()) == 0 {
				select {
				case <-done:
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
			select {
			case <-done:
			case <-time.After(450 * time.Millisecond):
			}
		}()
		hs.Mod.Routers.ImportTimeout = func(int) time.Duration { return 100 * time.Millisecond }
		st, e := hs.Job(hs.SyncNow(ids))
		hs.Check(st == "succeeded" && len(hs.Events("routing.router_sync_failed")) == 0 && applied(t, hs, ids)["openai"].Hash == openaiHash, "slow read padding: %s %s", st, e)
	})

	t.Run("end-jobs and permission warning", func(t *testing.T) {
		he, re, ide := openaiRouter(t)
		re.Hold(1)
		he.Mod.Routers.ImportTimeout = func(int) time.Duration { return 300 * time.Millisecond }
		jobE := he.SyncNow(ide)
		he.Check(slices.Equal(re.Ended(), []int{1}) && len(re.Tags()) == 0, "ended held import: %v", re.Ended())
		he.Step(5 * time.Minute)
		st, _ := he.Job(jobE)
		he.Check(st == "succeeded" && len(re.Names("openai")) == 2, "retry after end-jobs: %s", st)
		re.DenyEndJobs()
		sitetest.MustContain(t, he.JobLog(he.SyncNow(ide)), "Ending leftover commands failed: not enough permissions")
	})
}

func TestRestartDuringImport(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("big1", routingtest.Lines("one", 0, 1500))
	h.Up.V2fly("big2", routingtest.Lines("two", 0, 1000))
	h.List("Main", h.Upstream("v2fly:big1"), h.Upstream("v2fly:big2"))
	r, id := h.Router("Home", 0)
	release := r.Hold(2)
	h.StartJobs()
	job, err := h.Mod.Routers.SyncNow(bg, id, access.All, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.WaitFor("the second import", func() bool { return len(r.Imports()) == 2 })
	h.StopJobs()
	if st, _ := h.Job(job); st != "interrupted" {
		t.Fatalf("job: %s", st)
	}
	if len(r.Names("big1")) != 1500 || len(r.Names("big2")) != 0 {
		t.Fatal("the first file landed, the second didn't")
	}
	h.StartJobs()
	h.Settle()
	if st, e := h.Job(job); st != "succeeded" {
		t.Fatalf("resumed job: %s %s", st, e)
	}
	imp := r.Imports()
	if len(imp) != 3 || imp[2] != routeros.FileName(strconv.FormatInt(job, 10), 1) {
		t.Fatalf("imports: %v", imp)
	}
	ops, _ := routeros.ParseScript(r.Import(3))
	if len(ops) != 1 || ops[0].Tag != "big2" {
		t.Fatalf("re-planned: only big2 again: %+v", ops)
	}
	if len(r.Files()) != 0 {
		t.Fatalf("the leftover file is removed: %v", r.Files())
	}
	if len(r.Names("big2")) != 1000 || len(r.Names("big1")) != 1500 {
		t.Fatal("both tags end correct")
	}
	release()
	syncs, _ := h.Mod.Routers.Syncs(bg, id, 0, 10)
	if len(syncs) != 1 || syncs[0].State != "done" {
		t.Fatalf("one row, reused: %+v", syncs)
	}
}

func TestNextSyncEndsTheImportOfACancelledSync(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	r, id := h.Router("Telepat", 0, routingtest.ViaJump())
	r.Hold(1)
	h.StartJobs()
	job, err := h.Mod.Routers.SyncNow(bg, id, access.All, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.WaitFor("the import", func() bool { return len(r.Imports()) == 1 })
	if err := h.App.Jobs.Cancel(bg, job, "admin"); err != nil {
		t.Fatal(err)
	}
	h.Settle()
	if len(r.Ended()) != 0 {
		t.Fatal("a cancel leaves the import running")
	}

	before := len(r.Commands())
	next := h.SyncNow(id)
	if st, e := h.Job(next); st != "succeeded" {
		t.Fatalf("next sync: %s %s", st, e)
	}
	if e := r.Ended(); !slices.Equal(e, []int{1}) {
		t.Fatalf("the next sync ends it: %v", e)
	}
	cmds := r.Commands()[before:]
	if i, j := slices.Index(cmds, "end-jobs"), slices.Index(cmds, "read-dns"); i < 0 || i > j {
		t.Fatalf("ended before the read: %v", cmds)
	}
	if dns, _ := r.Tag("openai"); len(r.Imports()) != 2 || len(dns) != 2 {
		t.Fatalf("the next sync installs openai once: imports %v, dns %+v", r.Imports(), dns)
	}
}
