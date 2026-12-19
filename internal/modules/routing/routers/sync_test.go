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

	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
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

func lines(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s-%d.com\n", prefix, i)
	}
	return b.String()
}

func entries(names ...string) []routeros.Entry {
	out := make([]routeros.Entry, len(names))
	for i, n := range names {
		out[i] = routeros.Entry{Name: strings.TrimPrefix(n, "full:"), Exact: strings.HasPrefix(n, "full:")}
	}
	return out
}

func customNames(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%d.com", prefix, i)
	}
	return out
}

func syncNow(t *testing.T, h *routingtest.Harness, id int64) int64 {
	t.Helper()
	h.StartJobs()
	job, err := h.Mod.Routers.SyncNow(bg, id, access.All, "admin")
	sitetest.Must(t, err)
	h.Settle()
	return job
}

func lastSync(t *testing.T, h *routingtest.Harness, id int64) routers.Sync {
	t.Helper()
	s, err := h.Mod.Routers.Syncs(bg, id, 0, 1)
	if err != nil || len(s) == 0 {
		t.Fatalf("no sync: %v", err)
	}
	return s[0]
}

func applied(t *testing.T, h *routingtest.Harness, id int64) map[string]routers.Applied {
	t.Helper()
	a, err := h.Mod.Routers.Applied(bg, id)
	sitetest.Must(t, err)
	return a
}

func router(t *testing.T, h *routingtest.Harness, id int64) routers.Router {
	t.Helper()
	r, err := h.Mod.Routers.Get(bg, id, access.All)
	sitetest.Must(t, err)
	return r
}

func setCustom(t *testing.T, h *routingtest.Harness, id int64, tag string, names ...string) {
	t.Helper()
	rows := make([]services.DomainRow, len(names))
	for i, n := range names {
		rows[i] = services.DomainRow{Domain: strings.TrimPrefix(n, "full:"), Exact: strings.HasPrefix(n, "full:")}
	}
	_, err := h.Mod.Services.SaveCustom(bg, id, access.All, services.Edit{Name: tag, Tag: tag, Rows: rows}, "admin")
	sitetest.Must(t, err)
}

func notifies(t *testing.T, e events.Event) bool {
	t.Helper()
	for _, typ := range routing.Events {
		if typ.Name == e.Type {
			return typ.Notify && (typ.NotifyIf == nil || typ.NotifyIf(e.Payload))
		}
	}
	t.Fatalf("no type %s", e.Type)
	return false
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
	hosts, err := h.App.SSH.KnownHosts(bg)
	sitetest.Must(t, err)
	out := make(map[string]sshx.KnownHost, len(hosts))
	for _, k := range hosts {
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
	if got := routers.JumpUserCommands("proxier", "ssh-ed25519 AAAA proxier@home\n"); !strings.Contains(got, "restrict,port-forwarding ssh-ed25519 AAAA proxier@home") || !strings.Contains(got, "useradd") {
		t.Fatalf("JumpUserCommands:\n%s", got)
	}
	behind := routers.Router{Conn: routers.Connection{Host: "10.20.2.1", Tailnet: true, JumpHost: "parents-pi"}}
	direct := routers.Router{Conn: routers.Connection{Host: "10.20.1.1"}}
	up, off := tailnet.Status{State: tailnet.Running, Name: "proxier"}, tailnet.Status{State: tailnet.Off}
	show := func(hs []routers.Hop) string {
		var s string
		for _, h := range hs {
			s += fmt.Sprintf("[%s:%s:%s:%s]", h.Kind, h.Result, h.Via, h.Label)
		}
		return s
	}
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
		if got := show(routers.Hops(c.r, c.s, c.node)); got != c.want {
			t.Errorf("Hops: got %s, want %s", got, c.want)
		}
	}
}

func TestSyncCoalesceOwnershipAndSubdomains(t *testing.T) {
	// First sync records matching mtvpn tags without pushing, coalesces rapid changes & refreshes, removes tags cleanly.
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\nfull:api.openai.com\n")
	h.List("Main", h.Upstream("v2fly:openai"), h.Custom("mine", "example.org", "full:x.example.net"))
	r, id := h.Router("Home", 0)
	r.Seed("openai", entries("openai.com", "chatgpt.com", "full:api.openai.com")...)
	r.Seed("mine", entries("example.org", "full:x.example.net")...)
	syncNow(t, h, id)
	if len(r.Imports()) != 0 || lastSync(t, h, id).Recorded != 2 || applied(t, h, id)["openai"].Suffix != 2 || router(t, h, id).InfraPins != 2 {
		t.Fatalf("first sync: %+v %+v", lastSync(t, h, id), applied(t, h, id))
	}
	syncNow(t, h, id)
	if lastSync(t, h, id).Unchanged != 2 || len(h.Events("routing.router_synced")) != 1 {
		t.Fatal("second sync wasn't quiet no-op")
	}
	for i, name := range []string{"a", "b", "c", "d", "e"} {
		h.Up.V2fly(name, name+".com\n")
		h.List("Main", h.Upstream("v2fly:"+name))
		if i < 4 {
			h.Advance(2 * time.Second)
			h.Settle()
		}
	}
	jobs := h.JobsOf(routers.JobSync)
	if last := jobs[len(jobs)-1]; last.Merged != 4 || !last.RunAfter.Equal(h.Clock().Add(5*time.Second)) || len(r.Imports()) != 0 {
		t.Fatalf("coalesce: %+v", last)
	}
	h.Advance(6 * time.Second)
	h.Settle()
	if ops, err := routeros.ParseScript(r.Import(1)); err != nil || len(ops) != 5 || len(r.Files()) != 0 {
		t.Fatalf("coalesced blocks: %d %v %v", len(ops), err, r.Files())
	}
	h.Up.V2fly("a", "a.com\na2.com\n")
	h.Up.V2fly("b", "b.com\nb2.com\n")
	sa, _ := h.Mod.Services.ByTag(bg, "a", access.All)
	sb, _ := h.Mod.Services.ByTag(bg, "b", access.All)
	beforeJobs := len(h.JobsOf(routers.JobSync))
	for _, sid := range []int64{sa.ID, sb.ID} {
		_, err := h.Mod.Refresh.Refresh(bg, sid, false, "admin")
		sitetest.Must(t, err)
	}
	if len(h.JobsOf(routers.JobSync)) != beforeJobs+1 {
		t.Fatal("two refreshes didn't coalesce")
	}
	h.Advance(31 * time.Second)
	h.Settle()
	if !slices.Equal(r.Names("a"), []string{"a.com", "a2.com"}) || !slices.Equal(r.Names("b"), []string{"b.com", "b2.com"}) {
		t.Fatalf("refreshed: %v %v", r.Names("a"), r.Names("b"))
	}
	sitetest.Must(t, h.Mod.Lists.Remove(bg, 1, access.All, sa.ID, "admin"))
	h.Advance(31 * time.Second)
	h.Settle()
	if _, ok := applied(t, h, id)["a"]; ok || r.Holds("a.com") || lastSync(t, h, id).Plan[0].Why != routers.WhyLeftList {
		t.Fatalf("removed service remained")
	}

	// Gaining tag pushed before losing/leaving tag; shared domain never dropped mid-sync.
	for _, leave := range []bool{false, true} {
		h2 := routingtest.New(t)
		h2.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
		anth, mine := h2.Upstream("v2fly:anthropic"), h2.Custom("mine", "claude.ai", "mine.org")
		main := h2.List("Main", anth, mine)
		r2, id2 := h2.Router("Home", 0)
		syncNow(t, h2, id2)
		r2.OnImport(func(int) {
			if !r2.Holds("claude.ai") {
				t.Error("claude.ai lost mid-sync")
			}
		})
		if leave {
			sitetest.Must(t, h2.Mod.Lists.Remove(bg, main, access.All, anth, "admin"))
		} else {
			_, _, err := h2.Mod.Lists.Move(bg, main, access.All, mine, false, "admin")
			sitetest.Must(t, err)
		}
		h2.Advance(31 * time.Second)
		h2.Settle()
		want2 := "# update anthropic"
		if leave {
			want2 = "# remove anthropic"
		}
		if body := string(r2.Import(2)); strings.Index(body, "# update mine") < 0 || strings.Index(body, "# update mine") > strings.Index(body, want2) {
			t.Fatalf("leave=%v push order:\n%s", leave, body)
		}
	}

	// ADR 0016 subdomains, infra pins, untagged adoption, duplicate healing, rename push order.
	h3 := routingtest.New(t)
	h3.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h3.Up.V2fly("google", "google.com\ndns.google\n")
	mine := h3.Custom("mine", "full:console.anthropic.com", "api.claude.ai")
	main := h3.List("Main", h3.Upstream("v2fly:anthropic"), mine, h3.Upstream("v2fly:google"))
	r3, id3 := h3.Router("Home", 0)
	r3.SeedUntagged("google.com", false)
	r3.SeedUntagged("example.org", false)
	job := syncNow(t, h3, id3)
	if !slices.Equal(r3.Names("mine"), []string{"api.claude.ai", "console.anthropic.com"}) || !slices.Equal(r3.Names("google"), []string{"google.com"}) || r3.Untagged() != 2 || !r3.Holds("example.org") {
		t.Fatalf("initial: mine=%v google=%v untagged=%d", r3.Names("mine"), r3.Names("google"), r3.Untagged())
	}
	sitetest.MustContain(t, h3.Site.JobLog(job), "dns.google: skipped, it is an infra pin (mtvpn:doh) on Home.")
	imports := len(r3.Imports())
	_, _, err := h3.Mod.Lists.Move(bg, main, access.All, mine, false, "admin")
	sitetest.Must(t, err)
	h3.Advance(31 * time.Second)
	h3.Settle()
	if len(r3.Imports()) != imports {
		t.Fatal("subdomain reorder pushed")
	}
	r3.DuplicateEntries("google")
	syncNow(t, h3, id3)
	if dns, list := r3.Tag("google"); len(dns) != 1 || len(list) != 1 {
		t.Fatalf("duplicates not healed")
	}
	setCustom(t, h3, mine, "personal", "api.claude.ai")
	h3.Advance(31 * time.Second)
	h3.Settle()
	if body := string(r3.Import(len(r3.Imports()))); strings.Index(body, "# update personal") < 0 || strings.Index(body, "# update personal") > strings.Index(body, "# remove mine") {
		t.Fatalf("rename order:\n%s", body)
	}
}

func TestRetriesVerifySplitPreviewAndHangs(t *testing.T) {
	// Offline 4 attempts + backoff + recovery, then quiet single-failure recovery, refused key, rotated host key.
	h := routingtest.New(t)
	r, id := h.Router("Home", 0)
	r.Offline(true)
	h.StartJobs()
	h.Up.V2fly("openai", "openai.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	h.Advance(31 * time.Second)
	h.Settle()
	for i, wait := range []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour} {
		if ev := h.Events("routing.router_sync_failed"); len(ev) != i+1 || events.Bool(ev[i].Payload, "final") || notifies(t, ev[i]) {
			t.Fatalf("attempt %d: %+v", i+1, ev)
		}
		h.Advance(wait - time.Second)
		h.Settle()
		if len(h.Events("routing.router_sync_failed")) != i+1 {
			t.Fatalf("attempt %d fired early", i+2)
		}
		h.Advance(time.Second)
		h.Settle()
	}
	if ev := h.Events("routing.router_sync_failed"); len(ev) != 4 || !events.Bool(ev[3].Payload, "final") || !notifies(t, ev[3]) || len(h.Events("job.failed")) != 0 {
		t.Fatalf("4th attempt: %+v", ev)
	}
	r.Offline(false)
	syncNow(t, h, id)
	if rec := h.Events("routing.router_recovered"); len(rec) != 1 || !notifies(t, rec[0]) || events.Int(rec[0].Payload, "failures") != 4 {
		t.Fatalf("recovered: %+v", rec)
	}
	r.Offline(true)
	syncNow(t, h, id)
	r.Offline(false)
	h.Advance(5 * time.Minute)
	h.Settle()
	if rec := h.Events("routing.router_recovered"); len(rec) != 2 || notifies(t, rec[1]) {
		t.Fatalf("quiet recovery: %+v", rec)
	}
	r2, id2 := h.Router("Refused", 0)
	r2.Server.BlockLogins("*", true)
	syncNow(t, h, id2)
	if s := lastSync(t, h, id2); s.Hop != "router" || !strings.Contains(s.Error, "refused Proxier's key") {
		t.Fatalf("refused key: %+v", s)
	}
	r3, id3 := h.Router("Rotated", 0)
	r3.Server.RotateHostKey()
	if st, _ := h.Job(syncNow(t, h, id3)); st != "failed" || len(r3.Imports()) != 0 || len(h.Events("ssh.host_key_changed")) != 1 {
		t.Fatalf("host key changed: %s", st)
	}

	// Partial file error keeps landed tags; verify catches mismatch; 6000-domain split; restart mid-sync; Preview + Marker; KeepAlive.
	h2 := routingtest.New(t)
	a, b, c := h2.Custom("a", customNames("a", 1990)...), h2.Custom("b", "b-old.com"), h2.Custom("c", "c-old.com")
	h2.List("Main", a, b, c)
	rf, rid := h2.Router("Home", 0)
	syncNow(t, h2, rid)
	oldC := applied(t, h2, rid)["c"]
	setCustom(t, h2, a, "a", customNames("a", 1999)...)
	setCustom(t, h2, b, "b", "b-old.com", "b-new.com")
	setCustom(t, h2, c, "c", "c-old.com", "c-new.com")
	n := len(rf.Imports())
	rf.FailAtBlock(n+2, 2, "syntax error (line 9 column 12)")
	h2.Advance(31 * time.Second)
	h2.Settle()
	if got := applied(t, h2, rid); len(rf.Files()) != 0 || got["c"] != oldC || got["b"].Hash != routeros.EntriesHash(entries("b-old.com", "b-new.com")) {
		t.Fatalf("partial push: files=%v applied=%+v", rf.Files(), got)
	}
	h2.Advance(5 * time.Minute)
	h2.Settle()
	if ops, _ := routeros.ParseScript(rf.Import(n + 3)); len(ops) != 1 || ops[0].Tag != "c" || lastSync(t, h2, rid).State != "done" {
		t.Fatalf("retry c only: %+v", ops)
	}

	h3 := routingtest.New(t)
	h3.Up.V2fly("openai", lines("o", 5))
	h3.Up.V2fly("big", lines("big", 6000))
	h3.List("Main", h3.Upstream("v2fly:openai"))
	rv, rvid := h3.Router("Verify", 0)
	rv.DropListAdds("openai", 2)
	syncNow(t, h3, rvid)
	if s := lastSync(t, h3, rvid); s.State != "failed" || s.Step != "verify" || s.Error != "openai: 3 names on the router, 5 expected." {
		t.Fatalf("verify: %+v", s)
	}
	h3.Advance(5 * time.Minute)
	h3.Settle()
	h3.List("Main", h3.Upstream("v2fly:big"))
	h3.Advance(31 * time.Second)
	h3.Settle()
	if len(rv.Names("big")) != 6000 || applied(t, h3, rvid)["big"].Suffix != 6000 {
		t.Fatalf("big split: %d", len(rv.Names("big")))
	}

	// Marker skips paused/untested; Preview read-only + switch-list preview + offline preview.
	h4 := routingtest.New(t)
	_, active := h4.Router("Active", 0)
	_, paused := h4.Router("Paused", 0)
	h4.Exec(`UPDATE routing_routers SET state = 'paused' WHERE id = ?`, paused)
	untested, err := h4.Mod.Routers.Create(bg, routingtest.Owner, "Untested", 1, routers.Connection{Host: "10.20.9.1"}, 0, "admin")
	sitetest.Must(t, err)
	h4.Up.V2fly("openai", "openai.com\n")
	oa, mine := h4.Upstream("v2fly:openai"), h4.Custom("mine", "mine.org")
	h4.List("Main", oa, mine)
	other := h4.List("Other", oa)
	sitetest.Must(t, h4.Mod.Routers.SetList(bg, untested, access.All, other, "admin"))
	for _, j := range h4.JobsOf(routers.JobSync) {
		if routerOf(t, j.Payload) != active {
			t.Fatal("marked inactive router")
		}
	}
	rf4 := h4.RouterFake(active)
	h4.StartJobs()
	pid, err := h4.Mod.Routers.Preview(bg, active, access.All, "admin")
	sitetest.Must(t, err)
	h4.Settle()
	if p, _ := h4.Mod.Routers.SyncRecord(bg, active, pid); p.Added != 2 || len(rf4.Imports()) != 0 {
		t.Fatalf("preview mutated: %+v", p)
	}
	syncNow(t, h4, active)
	sitetest.Must(t, h4.Mod.Routers.SetList(bg, active, access.All, other, "admin"))
	pid2, _ := h4.Mod.Routers.Preview(bg, active, access.All, "admin")
	h4.Settle()
	if p2, _ := h4.Mod.Routers.SyncRecord(bg, active, pid2); p2.Removed != 1 || p2.Unchanged != 1 || !strings.Contains(p2.Script, `remove [find comment="mine"`) {
		t.Fatalf("switch preview: %+v", p2)
	}
	rf4.Offline(true)
	pid3, _ := h4.Mod.Routers.Preview(bg, active, access.All, "admin")
	h4.Settle()
	if p3, _ := h4.Mod.Routers.SyncRecord(bg, active, pid3); p3.State != "failed" || router(t, h4, active).Failures != 0 {
		t.Fatalf("failed preview counted failure")
	}

	// Keepalive regression (ADR 0010): direct & behind jump.
	for name, opts := range map[string][]routingtest.RouterOption{"direct": nil, "jump": {routingtest.ViaJump()}} {
		hk, rk, rkID := openaiRouter(t, opts...)
		hk.App.SSH.KeepAlive = 20 * time.Millisecond
		time.AfterFunc(100*time.Millisecond, rk.Hold(1))
		if st, e := hk.Job(syncNow(t, hk, rkID)); st != "succeeded" || applied(t, hk, rkID)["openai"].Hash != openaiHash {
			t.Fatalf("keepalive %s: %s %s", name, st, e)
		}
	}

	// Forgotten import, stalled jump link, lost session: reconnect, cleanup, record landed, retry no-op.
	for _, tc := range []struct {
		name    string
		setup   func(*routingtest.Harness, *routerostest.Router, int64)
		wantErr string
	}{
		{"forgotten import", func(h *routingtest.Harness, r *routerostest.Router, _ int64) {
			r.ForgetImport(1)
			h.Mod.Routers.ImportTimeout = func(int) time.Duration { return 300 * time.Millisecond }
		}, "the import did not end within 300ms"},
		{"jump link stalls", func(h *routingtest.Harness, r *routerostest.Router, id int64) {
			h.App.SSH.KeepAlive = 20 * time.Millisecond
			links := sshxtest.NewLinks()
			h.App.SSH.Dial = links.Dial
			jump := h.JumpFake(id)
			r.OnImport(func(n int) {
				if n == 1 {
					links.Stall(jump.Addr)
				}
			})
		}, ""},
		{"session lost", func(_ *routingtest.Harness, r *routerostest.Router, _ int64) { r.LoseImport(1) }, "without exit status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hh, rr, rid := openaiRouter(t, routingtest.ViaJump())
			tc.setup(hh, rr, rid)
			job := syncNow(t, hh, rid)
			ev := hh.Events("routing.router_sync_failed")
			if st, _ := hh.Job(job); st != "queued" || len(ev) != 1 || ev[0].Payload["step"] != "push" || events.Bool(ev[0].Payload, "final") {
				t.Fatalf("attempt 1: st=%s ev=%+v", st, ev)
			}
			if tc.wantErr != "" {
				sitetest.MustContain(t, ev[0].Payload["error"].(string), tc.wantErr)
			}
			if len(rr.Files()) != 0 || applied(t, hh, rid)["openai"].Hash != openaiHash {
				t.Fatalf("cleanup/landed: files=%v", rr.Files())
			}
			hh.Advance(5 * time.Minute)
			hh.Settle()
			if st, e := hh.Job(job); st != "succeeded" || len(rr.Imports()) != 1 {
				t.Fatalf("retry: %s %s", st, e)
			}
		})
	}

	// Cancel & restart during forgotten import; upload stall; slow DNS read padding; end-jobs cleanup & permission warning.
	for _, cancel := range []bool{true, false} {
		hh, rr, rid := openaiRouter(t, routingtest.ViaJump())
		rr.ForgetImport(1)
		hh.StartJobs()
		job, _ := hh.Mod.Routers.SyncNow(bg, rid, access.All, "admin")
		hh.WaitFor("import", func() bool { return len(rr.Imports()) == 1 })
		file := routeros.FileName(strconv.FormatInt(job, 10), 1)
		if cancel {
			sitetest.Must(t, hh.App.Jobs.Cancel(bg, job, "admin"))
			hh.Settle()
			if st, _ := hh.Job(job); st != "cancelled" || !slices.Contains(rr.Files(), file) {
				t.Fatalf("cancelled: %s files=%v", st, rr.Files())
			}
			if st, _ := hh.Job(syncNow(t, hh, rid)); st != "succeeded" || len(rr.Files()) != 0 || len(rr.Imports()) != 1 {
				t.Fatalf("after cancel: %s", st)
			}
		} else {
			hh.StopJobs()
			if st, _ := hh.Job(job); st != "interrupted" || !slices.Contains(rr.Files(), file) {
				t.Fatalf("interrupted: %s", st)
			}
			hh.StartJobs()
			hh.Settle()
			if st, _ := hh.Job(job); st != "succeeded" || len(rr.Files()) != 0 || len(rr.Imports()) != 1 {
				t.Fatalf("resumed: %s", st)
			}
		}
	}

	hu, ru, idu := openaiRouter(t, routingtest.ViaJump())
	hu.App.SSH.KeepAlive = 20 * time.Millisecond
	links := sshxtest.NewLinks()
	hu.App.SSH.Dial = links.Dial
	var once sync.Once
	ru.Server.OnUpload(func(string) { once.Do(func() { links.Stall(hu.JumpFake(idu).Addr) }) })
	jobU := syncNow(t, hu, idu)
	if ev := hu.Events("routing.router_sync_failed"); len(ev) != 1 || !strings.Contains(ev[0].Payload["error"].(string), "the connection to the router was lost") {
		t.Fatalf("upload stall: %+v", ev)
	}
	hu.Advance(5 * time.Minute)
	hu.Settle()
	if st, _ := hu.Job(jobU); st != "succeeded" || len(ru.Imports()) != 1 {
		t.Fatalf("upload retry: %s", st)
	}

	hs, rs, ids := openaiRouter(t)
	rs.SlowDNSRead(200 * time.Millisecond)
	rel := rs.Hold(1)
	go func() {
		for len(rs.Imports()) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		rel()
	}()
	hs.Mod.Routers.ImportTimeout = func(int) time.Duration { return 100 * time.Millisecond }
	if st, e := hs.Job(syncNow(t, hs, ids)); st != "succeeded" {
		t.Fatalf("slow read padding: %s %s", st, e)
	}

	he, re, ide := openaiRouter(t)
	re.Hold(1)
	he.Mod.Routers.ImportTimeout = func(int) time.Duration { return 300 * time.Millisecond }
	jobE := syncNow(t, he, ide)
	if !slices.Equal(re.Ended(), []int{1}) || len(re.Tags()) != 0 {
		t.Fatalf("ended held import: %v", re.Ended())
	}
	he.Advance(5 * time.Minute)
	he.Settle()
	if st, _ := he.Job(jobE); st != "succeeded" || len(re.Names("openai")) != 2 {
		t.Fatalf("retry after end-jobs: %s", st)
	}
	re.DenyEndJobs()
	sitetest.MustContain(t, he.Site.JobLog(syncNow(t, he, ide)), "Ending leftover commands failed: not enough permissions")
}
