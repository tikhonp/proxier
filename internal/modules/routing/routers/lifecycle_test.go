package routers_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/crypto/ssh"
)

func runTest(t *testing.T, h *routingtest.Harness, routerID int64, c routers.Connection) routers.Test {
	t.Helper()
	h.StartJobs()
	id, err := h.Mod.Routers.StartTest(bg, routerID, routingtest.Owner, c, "admin")
	sitetest.Must(t, err)
	h.Settle()
	tt, err := h.Mod.Routers.Test(bg, id, access.All)
	sitetest.Must(t, err)
	return tt
}

func confirm(t *testing.T, h *routingtest.Harness, id int64) routers.Test {
	t.Helper()
	next, err := h.Mod.Routers.Confirm(bg, id, routingtest.Owner, true, "admin")
	sitetest.Must(t, err)
	h.Settle()
	tt, err := h.Mod.Routers.Test(bg, next, access.All)
	sitetest.Must(t, err)
	return tt
}

func driftRound(t *testing.T, h *routingtest.Harness) {
	t.Helper()
	h.StartJobs()
	h.RunSchedule(routers.JobDriftRound)
	h.Settle()
}

func unmanagedMap(t *testing.T, h *routingtest.Harness, id int64) map[string]routers.UnmanagedTag {
	t.Helper()
	us, err := h.Mod.Routers.Unmanaged(bg, id, access.All)
	sitetest.Must(t, err)
	out := make(map[string]routers.UnmanagedTag, len(us))
	for _, u := range us {
		out[u.Tag] = u
	}
	return out
}

func TestConnectionTestProbePauseAndRemove(t *testing.T) {
	// Jump + router confirmation, pin transfer on Create, decline, warnings, NoFTP, untested router.
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\n")
	h.List("Main", h.Upstream("v2fly:openai"))
	r, jump, c := fakes(t, h, true)

	first := runTest(t, h, 0, c)
	if first.State != routers.TestConfirm || first.ConfirmHop != "jump" || first.ConfirmFP != ssh.FingerprintSHA256(jump.HostKey()) || len(knownHosts(t, h)) != 0 {
		t.Fatalf("jump confirm: %+v", first)
	}
	second := confirm(t, h, first.ID)
	if second.State != routers.TestConfirm || second.ConfirmHop != "router" || second.ConfirmFP != ssh.FingerprintSHA256(r.Server.HostKey()) {
		t.Fatalf("router confirm: %+v", second)
	}
	third := confirm(t, h, second.ID)
	if third.State != routers.TestPassed || len(third.Checks) != 4 || third.Checks[2].Detail != "2" {
		t.Fatalf("passed: %+v", third)
	}
	id, err := h.Mod.Routers.Create(bg, routingtest.Owner, "Parents", 1, c, third.ID, "admin")
	sitetest.Must(t, err)
	h.Settle()
	if knownHosts(t, h)[c.Address()].Subject != routers.RouterSubject(id) || lastSync(t, h, id).Trigger != "initial" || !r.Holds("openai.com") {
		t.Fatal("create/initial sync failed")
	}
	_, _, c2 := fakes(t, h, true)
	dec := runTest(t, h, 0, c2)
	if n, err := h.Mod.Routers.Confirm(bg, dec.ID, routingtest.Owner, false, "admin"); err != nil || n != 0 {
		t.Fatalf("decline: %d %v", n, err)
	}
	if _, err := h.Mod.Routers.Confirm(bg, dec.ID, routingtest.Owner, true, "admin"); err == nil {
		t.Error("confirmed stopped test")
	}
	rWarn, _, cWarn := fakes(t, h, false)
	rWarn.NoForwarder()
	if w := confirm(t, h, runTest(t, h, 0, cWarn).ID); w.State != routers.TestWarned || !w.Checks[1].Warn {
		t.Fatalf("warned: %+v", w)
	}
	rNoFTP, _, cNoFTP := fakes(t, h, false)
	rNoFTP.NoFTP()
	if f := confirm(t, h, runTest(t, h, 0, cNoFTP).ID); f.State != routers.TestFailed || !strings.Contains(f.Checks[3].Detail, "ftp policy") {
		t.Fatalf("no ftp: %+v", f)
	}

	h2 := routingtest.New(t)
	_, _, cu := fakes(t, h2, false)
	uid, _ := h2.Mod.Routers.Create(bg, routingtest.Owner, "Home", 1, cu, 0, "admin")
	other := cu
	other.Names.List = "other_list"
	uid2, _ := h2.Mod.Routers.Create(bg, routingtest.Owner, "Home 2", 1, cu, runTest(t, h2, 0, other).ID, "admin")
	if router(t, h2, uid).Connected() || router(t, h2, uid2).Connected() {
		t.Fatal("untested router marked connected")
	}
	h2.Up.V2fly("openai", "openai.com\n")
	h2.List("Main", h2.Upstream("v2fly:openai"))
	if len(h2.JobsOf(routers.JobSync)) != 0 {
		t.Fatal("change queued sync for untested router")
	}
	if passed := confirm(t, h2, runTest(t, h2, uid, cu).ID); passed.State != routers.TestPassed || !router(t, h2, uid).Connected() || lastSync(t, h2, uid).Trigger != "initial" {
		t.Fatalf("first test connect: %+v", passed)
	}
	h2.Exec(`DELETE FROM known_hosts`)
	syncNow(t, h2, uid2)
	if s := lastSync(t, h2, uid2); s.State != "failed" || !strings.HasPrefix(s.Error, "First contact with "+cu.Address()) {
		t.Fatalf("untested sync: %+v", s)
	}

	// Awaiting + probe + jump host + 7-day expiry + test activation.
	h3 := routingtest.New(t)
	h3.Up.V2fly("openai", "openai.com\n")
	ra, _, aid := h3.Registered("Office")
	ra.Offline(true)
	h3.List("Main", h3.Upstream("v2fly:openai"))
	probe := func() { h3.StartJobs(); h3.RunSchedule(routers.JobProbeRound); h3.Settle() }
	probe()
	if st, _ := h3.Job(h3.JobsOf(routers.JobProbe)[0].ID); st != "failed" || router(t, h3, aid).Failures != 0 {
		t.Fatalf("offline probe: %s", st)
	}
	h3.Advance(24 * time.Hour)
	ra.Offline(false)
	probe()
	if rt := router(t, h3, aid); rt.State != routers.StateActive || !rt.Connected() || len(ra.Names("openai")) != 1 {
		t.Fatalf("activated: %+v", rt)
	}
	for _, e := range h3.Events("") {
		if e.Module == "routing" && notifies(t, e) {
			t.Fatalf("awaiting notified: %+v", e)
		}
	}
	rJump, jJump, jid := h3.Registered("Parents", routingtest.ViaJump())
	probe()
	if _, ok := knownHosts(t, h3)[jJump.Addr]; ok || !router(t, h3, jid).Awaiting() {
		t.Fatal("probe pinned jump host")
	}
	h3.Advance(routers.AwaitingFor + time.Minute)
	beforeProbes := len(h3.JobsOf(routers.JobProbe))
	probe()
	if len(h3.JobsOf(routers.JobProbe)) != beforeProbes {
		t.Fatal("probed past AwaitingFor")
	}
	if third := confirm(t, h3, confirm(t, h3, runTest(t, h3, jid, routingtest.Conn(rJump, jJump)).ID).ID); third.State != routers.TestPassed || router(t, h3, jid).State != routers.StateActive {
		t.Fatalf("test activate: %+v", third)
	}

	// Pause/Resume + Remove (clean, keep, failed clean retry & keep fallback).
	h4 := routingtest.New(t)
	h4.Up.V2fly("a", "a.com\n")
	h4.Up.V2fly("b", "b.com\n")
	rp, pid := h4.Router("Home", 0)
	h4.StartJobs()
	h4.List("Main", h4.Upstream("v2fly:a"))
	queued := h4.JobsOf(routers.JobSync)[0].ID
	sitetest.Must(t, h4.Mod.Routers.Pause(bg, pid, access.All, "admin"))
	sitetest.Must(t, h4.Mod.Routers.Pause(bg, pid, access.All, "admin"))
	if st, _ := h4.Job(queued); st != "cancelled" || len(h4.Events("routing.router_paused")) != 1 {
		t.Fatalf("pause: %s", st)
	}
	h4.List("Main", h4.Upstream("v2fly:b"))
	if _, err := h4.Mod.Routers.SyncNow(bg, pid, access.All, "admin"); !errors.Is(err, routers.ErrNotActive) {
		t.Fatalf("SyncNow while paused: %v", err)
	}
	if _, err := h4.Mod.Routers.Preview(bg, pid, access.All, "admin"); !errors.Is(err, routers.ErrNotActive) {
		t.Fatalf("Preview while paused: %v", err)
	}
	sitetest.Must(t, h4.Mod.Routers.Resume(bg, pid, access.All, "admin"))
	h4.Settle()
	if lastSync(t, h4, pid).Trigger != routers.TriggerResume || len(rp.Names("a")) != 1 || len(rp.Names("b")) != 1 {
		t.Fatal("resume sync failed")
	}

	rc, rcid := h4.Router("Clean", 0)
	rc.Seed("netflix", entries("netflix.com")...)
	rc.SeedUntagged("old.example", false)
	syncNow(t, h4, rcid)
	rjob, err := h4.Mod.Routers.Remove(bg, rcid, access.All, true, "admin")
	sitetest.Must(t, err)
	h4.Settle()
	if st, _ := h4.Job(rjob); st != "succeeded" || len(rc.Names("a")) != 0 || len(rc.Names("netflix")) != 1 || rc.Untagged() != 2 {
		t.Fatalf("clean remove: %s tags=%v", st, rc.Tags())
	}
	if _, err := h4.Mod.Routers.Get(bg, rcid, access.All); !errors.Is(err, routers.ErrNotFound) {
		t.Fatal("cleaned router survived")
	}
	rk, rkid := h4.Router("Keep", 0)
	syncNow(t, h4, rkid)
	if job, err := h4.Mod.Routers.Remove(bg, rkid, access.All, false, "admin"); err != nil || job != 0 || len(rk.Names("a")) != 1 {
		t.Fatalf("keep remove: %d %v", job, err)
	}
	for _, retry := range []bool{true, false} {
		rf, rfid := h4.Router("Fail", 0)
		syncNow(t, h4, rfid)
		rf.Offline(true)
		rj, _ := h4.Mod.Routers.Remove(bg, rfid, access.All, true, "admin")
		h4.Settle()
		for _, d := range []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour} {
			h4.Advance(d + time.Second)
			h4.Settle()
		}
		if gotJob, _ := h4.Mod.Routers.RemovalJob(bg, rfid); router(t, h4, rfid).State != routers.StateRemoving || gotJob != rj {
			t.Fatal("failed remove state")
		}
		if retry {
			rf.Offline(false)
			_, err = h4.App.Jobs.Retry(bg, rj, "admin")
			sitetest.Must(t, err)
			h4.Settle()
			if len(rf.Names("a")) != 0 {
				t.Fatal("retry didn't clean")
			}
		} else {
			_, err = h4.Mod.Routers.Remove(bg, rfid, access.All, false, "admin")
			sitetest.Must(t, err)
		}
		ev := h4.Events("routing.router_removed")
		if events.Bool(ev[len(ev)-1].Payload, "cleaned") != retry {
			t.Fatalf("cleaned=%v mismatch", retry)
		}
	}
}

func TestDriftAndUnmanaged(t *testing.T) {
	// Drift: auto-repair on, auto-repair off + notify once + manual Repair, round skips & offline check.
	h := routingtest.New(t)
	yt := h.Custom("youtube", customNames("yt", 30)...)
	h.List("Main", yt)
	r, id := h.Router("Home", 0)
	syncNow(t, h, id)
	r.DeleteEntries("youtube", 10)
	driftRound(t, h)
	if ev := h.Events("routing.drift_detected"); len(ev) != 1 || !events.Bool(ev[0].Payload, "repair") || notifies(t, ev[0]) || len(r.Names("youtube")) != 30 {
		t.Fatalf("auto-repair: %+v", ev)
	}
	sitetest.Must(t, h.App.Settings.Set(bg, "admin", "routing", map[string]string{"routing.drift_repair": "false"}))
	h.StopJobs()
	setCustom(t, h, yt, "youtube", customNames("yt", 31)...)
	for _, j := range h.JobsOf(routers.JobSync) {
		if j.State == "queued" {
			sitetest.Must(t, h.App.Jobs.Cancel(bg, j.ID, "admin"))
		}
	}
	driftRound(t, h)
	if len(h.Events("routing.drift_detected")) != 1 {
		t.Fatal("pending change flagged as drift")
	}
	r.EditForwardTo("youtube", "yt-3.com", "elsewhere")
	driftRound(t, h)
	if ev := h.Events("routing.drift_detected"); len(ev) != 2 || events.Bool(ev[1].Payload, "repair") || !notifies(t, ev[1]) || !slices.Equal(router(t, h, id).Drift, []string{"youtube"}) {
		t.Fatalf("drift notify: %+v", ev)
	}
	h.Advance(6 * time.Hour)
	driftRound(t, h)
	if len(h.Events("routing.drift_detected")) != 2 {
		t.Fatal("duplicate drift notified twice")
	}
	_, err := h.Mod.Routers.Repair(bg, id, access.All, "admin")
	sitetest.Must(t, err)
	h.Settle()
	if len(r.Names("youtube")) != 31 || len(router(t, h, id).Drift) != 0 {
		t.Fatal("manual Repair failed")
	}

	h2 := routingtest.New(t)
	h2.Up.V2fly("a", "a.com\n")
	other := h2.List("Other")
	_, _ = h2.Router("Queued", other)
	_, paused := h2.Router("Paused", 0)
	_, _, _ = h2.Registered("Awaiting")
	_, okID := h2.Router("Ok", 0)
	off, offID := h2.Router("Offline", 0)
	off.Offline(true)
	sitetest.Must(t, h2.Mod.Routers.Pause(bg, paused, access.All, "admin"))
	h2.List("Other", h2.Upstream("v2fly:a"))
	driftRound(t, h2)
	var checked []int64
	for _, j := range h2.JobsOf(routers.JobDrift) {
		checked = append(checked, routerOf(t, j.Payload))
	}
	slices.Sort(checked)
	if !slices.Equal(checked, []int64{okID, offID}) || router(t, h2, offID).Failures != 0 || lastSync(t, h2, offID).Step != routers.StepConnect {
		t.Fatalf("drift skips: checked=%v", checked)
	}

	// Unmanaged: detect, notify once, ignore/unignore, remove, re-appear, adopt v2fly & custom, member-own scoping.
	h3 := routingtest.New(t)
	h3.Up.V2fly("netflix", lines("nf", 26))
	h3.StartJobs()
	_, _ = h3.Mod.Catalog.RefreshNow(bg, "admin")
	h3.Drain()
	h3.List("Main", h3.Custom("mine", "example.org"))
	ru, uid := h3.Router("Home", 0)
	ru.Seed("netflix", entries(customNames("nf", 25)...)...)
	ru.Seed("old-work", entries("work.example", "full:vpn.other.example")...)
	ru.Seed("my stuff", entries("stuff.example")...)
	syncNow(t, h3, uid)
	if u := unmanagedMap(t, h3, uid); !slices.Contains(u["netflix"].Catalog, "v2fly:netflix") || routers.Adoptable("my stuff") || len(h3.Events("routing.unmanaged_tags_found")) != 1 {
		t.Fatalf("unmanaged offers: %+v", u)
	}
	syncNow(t, h3, uid)
	sitetest.Must(t, h3.Mod.Routers.Ignore(bg, uid, access.All, "my stuff", true, "admin"))
	sitetest.Must(t, h3.Mod.Routers.Ignore(bg, uid, access.All, "my stuff", true, "admin"))
	sitetest.Must(t, h3.Mod.Routers.Ignore(bg, uid, access.All, "my stuff", false, "admin"))
	syncNow(t, h3, uid)
	if unmanagedMap(t, h3, uid)["my stuff"].Ignored || len(h3.Events("routing.unmanaged_tags_found")) != 1 || len(h3.Events("routing.unmanaged_tag_ignored")) != 2 {
		t.Fatal("ignore/unignore wrong")
	}
	if _, err := h3.Mod.Routers.Adopt(bg, uid, access.All, "my stuff", routers.AdoptCustom, "admin"); !errors.Is(err, routers.ErrInvalidTag) {
		t.Fatalf("adopt invalid: %v", err)
	}
	_, err = h3.Mod.Routers.RemoveUnmanaged(bg, uid, access.All, "my stuff", "admin")
	sitetest.Must(t, err)
	h3.Settle()
	if len(ru.Names("my stuff")) != 0 {
		t.Fatal("RemoveUnmanaged failed")
	}
	if _, err := h3.Mod.Routers.RemoveUnmanaged(bg, uid, access.All, "my stuff", "admin"); !errors.Is(err, routers.ErrNoSuchTag) {
		t.Fatalf("remove gone tag: %v", err)
	}
	syncNow(t, h3, uid)
	ru.Seed("my stuff", entries("stuff.example")...)
	syncNow(t, h3, uid)
	if len(h3.Events("routing.unmanaged_tags_found")) != 2 {
		t.Fatal("re-appeared tag didn't notify")
	}
	sid, err := h3.Mod.Routers.Adopt(bg, uid, access.All, "netflix", routers.AdoptV2fly, "admin")
	sitetest.Must(t, err)
	h3.Settle()
	if it, _ := h3.Mod.Services.Get(bg, sid, access.All); it.Selector != "v2fly:netflix" || len(ru.Names("netflix")) != 26 {
		t.Fatalf("adopt v2fly: %+v", it)
	}
	cid, err := h3.Mod.Routers.Adopt(bg, uid, access.All, "old-work", routers.AdoptCustom, "admin")
	sitetest.Must(t, err)
	h3.Settle()
	if c, _ := h3.Mod.Services.Get(bg, cid, access.All); c.Source != selector.Custom || c.Origin != "router" || lastSync(t, h3, uid).Recorded != 1 {
		t.Fatalf("adopt custom: %+v", c)
	}

	anna := access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}
	scope := anna.Scope(access.Routing)
	h3.Custom("theirs", "theirs.example")
	ra, aid := h3.Router("Dacha", h3.ListOf(anna, "Anna list"), routingtest.OwnedBy(anna))
	ra.Seed("netflix", entries(customNames("nf", 25)...)...)
	ra.Seed("own-work", entries("work.example")...)
	ra.Seed("theirs", entries("theirs.example")...)
	syncNow(t, h3, aid)
	if _, err := h3.Mod.Routers.Adopt(bg, aid, scope, "netflix", routers.AdoptV2fly, "member:2"); !errors.As(err, new(*access.ForbiddenError)) {
		t.Fatalf("own adopted shared v2fly: %v", err)
	}
	ownID, err := h3.Mod.Routers.Adopt(bg, aid, scope, "own-work", routers.AdoptCustom, "member:2")
	sitetest.Must(t, err)
	if c, err := h3.Mod.Services.Get(bg, ownID, scope); err != nil || c.OwnerID != 2 {
		t.Fatalf("own custom: %+v %v", c, err)
	}
	if u, err := h3.Mod.Routers.UnmanagedOne(bg, aid, scope, "theirs"); err != nil || u.Existing != nil {
		t.Fatalf("private service leaked: %+v %v", u, err)
	}
	if fe, ok := errors.AsType[store.FieldErrors](func() error {
		_, err := h3.Mod.Routers.Adopt(bg, aid, scope, "theirs", routers.AdoptCustom, "member:2")
		return err
	}()); !ok || fe["tag"] != "services.err.tag_taken" {
		t.Fatalf("taken tag: %v", fe)
	}
}
