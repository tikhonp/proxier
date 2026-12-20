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
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/crypto/ssh"
)

func runTest(t *testing.T, h *routingtest.Harness, routerID int64, c routers.Connection) routers.Test {
	t.Helper()
	h.StartJobs()
	id := routingtest.Must(h.Mod.Routers.StartTest(bg, routerID, routingtest.Owner, c, "admin"))(t)
	h.Settle()
	return routingtest.Must(h.Mod.Routers.Test(bg, id, access.All))(t)
}
func confirm(t *testing.T, h *routingtest.Harness, id int64) routers.Test {
	t.Helper()
	next := routingtest.Must(h.Mod.Routers.Confirm(bg, id, routingtest.Owner, true, "admin"))(t)
	h.Settle()
	return routingtest.Must(h.Mod.Routers.Test(bg, next, access.All))(t)
}
func unmanagedMap(t *testing.T, h *routingtest.Harness, id int64) map[string]routers.UnmanagedTag {
	t.Helper()
	out := map[string]routers.UnmanagedTag{}
	for _, u := range routingtest.Must(h.Mod.Routers.Unmanaged(bg, id, access.All))(t) {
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
	h.Check(first.State == routers.TestConfirm && first.ConfirmHop == "jump" && first.ConfirmFP == ssh.FingerprintSHA256(jump.HostKey()) && len(knownHosts(t, h)) == 0, "jump confirm")
	second := confirm(t, h, first.ID)
	h.Check(second.State == routers.TestConfirm && second.ConfirmHop == "router" && second.ConfirmFP == ssh.FingerprintSHA256(r.Server.HostKey()), "router confirm")
	third := confirm(t, h, second.ID)
	h.Check(third.State == routers.TestPassed && len(third.Checks) == 4 && third.Checks[2].Detail == "2", "passed")
	id := routingtest.Must(h.Mod.Routers.Create(bg, routingtest.Owner, "Parents", 1, c, third.ID, "admin"))(t)
	h.Settle()
	h.Check(knownHosts(t, h)[c.Address()].Subject == routers.RouterSubject(id) && lastSync(t, h, id).Trigger == "initial" && r.Holds("openai.com"), "create/initial sync failed")
	_, _, c2 := fakes(t, h, true)
	hostsBefore, pinsBefore := len(knownHosts(t, h)), len(h.Events("ssh.host_key_pinned"))
	dec := runTest(t, h, 0, c2)
	h.Check(dec.State == routers.TestConfirm && routingtest.Must(h.Mod.Routers.Confirm(bg, dec.ID, routingtest.Owner, false, "admin"))(t) == 0, "decline")
	stopped := routingtest.Must(h.Mod.Routers.Test(bg, dec.ID, access.All))(t)
	h.Check(stopped.State == routers.TestFailed && stopped.Error == routers.Stopped && len(knownHosts(t, h)) == hostsBefore && len(h.Events("ssh.host_key_pinned")) == pinsBefore, "decline pinned: %+v", stopped)
	_, err := h.Mod.Routers.Confirm(bg, dec.ID, routingtest.Owner, true, "admin")
	h.Check(err != nil, "confirmed stopped test")
	rWarn, _, cWarn := fakes(t, h, false)
	rWarn.NoForwarder()
	w := confirm(t, h, runTest(t, h, 0, cWarn).ID)
	h.Check(w.State == routers.TestWarned && w.Checks[1].Warn, "warned")
	rNoFTP, _, cNoFTP := fakes(t, h, false)
	rNoFTP.NoFTP()
	f := confirm(t, h, runTest(t, h, 0, cNoFTP).ID)
	h.Check(f.State == routers.TestFailed && strings.Contains(f.Checks[3].Detail, "ftp policy"), "no ftp")

	h2 := routingtest.New(t)
	_, _, cu := fakes(t, h2, false)
	uid, _ := h2.Mod.Routers.Create(bg, routingtest.Owner, "Home", 1, cu, 0, "admin")
	other := cu
	other.Names.List = "other_list"
	uid2, _ := h2.Mod.Routers.Create(bg, routingtest.Owner, "Home 2", 1, cu, runTest(t, h2, 0, other).ID, "admin")
	h2.Check(!router(t, h2, uid).Connected() && !router(t, h2, uid2).Connected(), "untested marked connected")
	h2.Up.V2fly("openai", "openai.com\n")
	h2.List("Main", h2.Upstream("v2fly:openai"))
	h2.Check(len(h2.JobsOf(routers.JobSync)) == 0, "change queued sync for untested router")
	passed := confirm(t, h2, runTest(t, h2, uid, cu).ID)
	h2.Check(passed.State == routers.TestPassed && router(t, h2, uid).Connected() && lastSync(t, h2, uid).Trigger == "initial", "first test connect")
	h2.Exec(`DELETE FROM known_hosts`)
	h2.SyncNow(uid2)
	s2 := lastSync(t, h2, uid2)
	h2.Check(s2.State == "failed" && strings.HasPrefix(s2.Error, "First contact with "+cu.Address()), "untested sync")

	// Awaiting + probe + jump host + 7-day expiry + test activation.
	h3 := routingtest.New(t)
	h3.Up.V2fly("openai", "openai.com\n")
	ra, _, aid := h3.Registered("Office")
	ra.Offline(true)
	h3.List("Main", h3.Upstream("v2fly:openai"))
	h3.RunSched(routers.JobProbeRound)
	st, _ := h3.Job(h3.JobsOf(routers.JobProbe)[0].ID)
	h3.Check(st == "failed" && router(t, h3, aid).Failures == 0, "offline probe: %s", st)
	h3.Advance(24 * time.Hour)
	ra.Offline(false)
	h3.RunSched(routers.JobProbeRound)
	rt := router(t, h3, aid)
	h3.Check(rt.State == routers.StateActive && rt.Connected() && len(ra.Names("openai")) == 1, "activated")
	for _, e := range h3.Events("") {
		h3.Check(e.Module != "routing" || !h3.Notifies(e), "awaiting notified: %+v", e)
	}
	rJump, jJump, jid := h3.Registered("Parents", routingtest.ViaJump())
	h3.RunSched(routers.JobProbeRound)
	_, pinned := knownHosts(t, h3)[jJump.Addr]
	h3.Check(!pinned && router(t, h3, jid).Awaiting(), "probe pinned jump host")
	h3.Advance(routers.AwaitingFor + time.Minute)
	beforeProbes := len(h3.JobsOf(routers.JobProbe))
	h3.RunSched(routers.JobProbeRound)
	h3.Check(len(h3.JobsOf(routers.JobProbe)) == beforeProbes, "probed past AwaitingFor")
	act := confirm(t, h3, confirm(t, h3, runTest(t, h3, jid, routingtest.Conn(rJump, jJump)).ID).ID)
	h3.Check(act.State == routers.TestPassed && router(t, h3, jid).State == routers.StateActive, "test activate")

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
	st, _ = h4.Job(queued)
	h4.Check(st == "cancelled" && len(h4.Events("routing.router_paused")) == 1, "pause: %s", st)
	h4.List("Main", h4.Upstream("v2fly:b"))
	_, errS := h4.Mod.Routers.SyncNow(bg, pid, access.All, "admin")
	_, errP := h4.Mod.Routers.Preview(bg, pid, access.All, "admin")
	h4.Check(errors.Is(errS, routers.ErrNotActive) && errors.Is(errP, routers.ErrNotActive), "paused ops: %v %v", errS, errP)
	sitetest.Must(t, h4.Mod.Routers.Resume(bg, pid, access.All, "admin"))
	h4.Settle()
	h4.Check(router(t, h4, pid).State == routers.StateActive && len(h4.Events("routing.router_resumed")) == 1 && lastSync(t, h4, pid).Trigger == routers.TriggerResume && len(rp.Names("a")) == 1 && len(rp.Names("b")) == 1, "resume sync failed")

	rc, rcid := h4.Router("Clean", 0)
	rc.Seed("netflix", entries("netflix.com")...)
	rc.SeedUntagged("old.example", false)
	h4.SyncNow(rcid)
	rjob := routingtest.Must(h4.Mod.Routers.Remove(bg, rcid, access.All, true, "admin"))(t)
	h4.Settle()
	st, _ = h4.Job(rjob)
	_, err = h4.Mod.Routers.Get(bg, rcid, access.All)
	h4.Check(st == "succeeded" && len(rc.Names("a")) == 0 && len(rc.Names("netflix")) == 1 && rc.Untagged() == 2 && errors.Is(err, routers.ErrNotFound), "clean remove: %s %v", st, err)
	rk, rkid := h4.Router("Keep", 0)
	h4.SyncNow(rkid)
	h4.Check(routingtest.Must(h4.Mod.Routers.Remove(bg, rkid, access.All, false, "admin"))(t) == 0 && len(rk.Names("a")) == 1, "keep remove")
	for _, retry := range []bool{true, false} {
		rf, rfid := h4.Router("Fail", 0)
		h4.SyncNow(rfid)
		rf.Offline(true)
		rj, _ := h4.Mod.Routers.Remove(bg, rfid, access.All, true, "admin")
		h4.Settle()
		for _, d := range []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour} {
			h4.Step(d + time.Second)
		}
		gotJob, _ := h4.Mod.Routers.RemovalJob(bg, rfid)
		h4.Check(router(t, h4, rfid).State == routers.StateRemoving && gotJob == rj, "failed remove state")
		if retry {
			rf.Offline(false)
			routingtest.Must(h4.App.Jobs.Retry(bg, rj, "admin"))(t)
			h4.Settle()
			h4.Check(len(rf.Names("a")) == 0, "retry didn't clean")
		} else {
			routingtest.Must(h4.Mod.Routers.Remove(bg, rfid, access.All, false, "admin"))(t)
		}
		ev := h4.Events("routing.router_removed")
		h4.Check(events.Bool(ev[len(ev)-1].Payload, "cleaned") == retry, "cleaned=%v mismatch", retry)
	}
}

func TestDriftAndUnmanaged(t *testing.T) {
	// Drift: auto-repair on/off + notify once + manual Repair, round skips & offline check.
	h := routingtest.New(t)
	yt := h.Custom("youtube", routingtest.Names("yt", 0, 30)...)
	h.List("Main", yt)
	r, id := h.Router("Home", 0)
	h.SyncNow(id)
	r.DeleteEntries("youtube", 10)
	h.RunSched(routers.JobDriftRound)
	ev := h.Events("routing.drift_detected")
	h.Check(len(ev) == 1 && events.Bool(ev[0].Payload, "repair") && !h.Notifies(ev[0]) && len(r.Names("youtube")) == 30, "auto-repair")
	sitetest.Must(t, h.App.Settings.Set(bg, "admin", "routing", map[string]string{"routing.drift_repair": "false"}))
	h.StopJobs()
	setCustom(t, h, yt, "youtube", routingtest.Names("yt", 0, 31)...)
	for _, j := range h.JobsOf(routers.JobSync) {
		if j.State == "queued" {
			sitetest.Must(t, h.App.Jobs.Cancel(bg, j.ID, "admin"))
		}
	}
	h.RunSched(routers.JobDriftRound)
	h.Check(len(h.Events("routing.drift_detected")) == 1, "pending change flagged as drift")
	r.EditForwardTo("youtube", "yt-3.com", "elsewhere")
	h.RunSched(routers.JobDriftRound)
	ev = h.Events("routing.drift_detected")
	h.Check(len(ev) == 2 && !events.Bool(ev[1].Payload, "repair") && h.Notifies(ev[1]) && slices.Equal(router(t, h, id).Drift, []string{"youtube"}), "drift notify")
	h.Advance(6 * time.Hour)
	h.RunSched(routers.JobDriftRound)
	h.Check(len(h.Events("routing.drift_detected")) == 2, "duplicate drift notified twice")
	routingtest.Must(h.Mod.Routers.Repair(bg, id, access.All, "admin"))(t)
	h.Settle()
	h.Check(len(r.Names("youtube")) == 31 && len(router(t, h, id).Drift) == 0, "manual Repair failed")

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
	h2.RunSched(routers.JobDriftRound)
	gotIDs := store.Map(h2.JobsOf(routers.JobDrift), func(j jobs.Job) int64 { return routerOf(t, j.Payload) })
	slices.Sort(gotIDs)
	h2.Check(slices.Equal(gotIDs, []int64{okID, offID}) && router(t, h2, offID).Failures == 0 && lastSync(t, h2, offID).Step == routers.StepConnect, "drift skips: %v", gotIDs)

	// Unmanaged: detect, notify once, ignore/unignore, remove, re-appear, adopt v2fly & custom, member-own scoping.
	h3 := routingtest.New(t)
	h3.Up.V2fly("netflix", routingtest.Lines("nf", 0, 26))
	h3.RefreshCatalog()
	h3.List("Main", h3.Custom("mine", "example.org"))
	ru, uid := h3.Router("Home", 0)
	ru.Seed("netflix", entries(routingtest.Names("nf", 0, 25)...)...)
	ru.Seed("old-work", entries("work.example", "full:vpn.other.example")...)
	ru.Seed("my stuff", entries("stuff.example")...)
	h3.SyncNow(uid)
	h3.Check(slices.Contains(unmanagedMap(t, h3, uid)["netflix"].Catalog, "v2fly:netflix") && !routers.Adoptable("my stuff") && len(h3.Events("routing.unmanaged_tags_found")) == 1, "unmanaged offers")
	h3.SyncNow(uid)
	for _, ig := range []bool{true, true, false} {
		sitetest.Must(t, h3.Mod.Routers.Ignore(bg, uid, access.All, "my stuff", ig, "admin"))
	}
	h3.SyncNow(uid)
	h3.Check(!unmanagedMap(t, h3, uid)["my stuff"].Ignored && len(h3.Events("routing.unmanaged_tags_found")) == 1 && len(h3.Events("routing.unmanaged_tag_ignored")) == 2, "ignore/unignore wrong")
	_, err := h3.Mod.Routers.Adopt(bg, uid, access.All, "my stuff", routers.AdoptCustom, "admin")
	h3.Check(errors.Is(err, routers.ErrInvalidTag), "adopt invalid: %v", err)
	routingtest.Must(h3.Mod.Routers.RemoveUnmanaged(bg, uid, access.All, "my stuff", "admin"))(t)
	h3.Settle()
	_, err = h3.Mod.Routers.RemoveUnmanaged(bg, uid, access.All, "my stuff", "admin")
	h3.Check(len(ru.Names("my stuff")) == 0 && errors.Is(err, routers.ErrNoSuchTag), "RemoveUnmanaged")
	h3.SyncNow(uid)
	ru.Seed("my stuff", entries("stuff.example")...)
	h3.SyncNow(uid)
	h3.Check(len(h3.Events("routing.unmanaged_tags_found")) == 2, "re-appeared tag didn't notify")
	sid := routingtest.Must(h3.Mod.Routers.Adopt(bg, uid, access.All, "netflix", routers.AdoptV2fly, "admin"))(t)
	h3.Settle()
	it, _ := h3.Mod.Services.Get(bg, sid, access.All)
	h3.Check(it.Selector == "v2fly:netflix" && len(ru.Names("netflix")) == 26, "adopt v2fly")
	cid := routingtest.Must(h3.Mod.Routers.Adopt(bg, uid, access.All, "old-work", routers.AdoptCustom, "admin"))(t)
	h3.Settle()
	c, _ := h3.Mod.Services.Get(bg, cid, access.All)
	h3.Check(c.Source == selector.Custom && c.Origin == "router" && lastSync(t, h3, uid).Recorded == 1, "adopt custom")

	anna := access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}
	scope := anna.Scope(access.Routing)
	h3.Custom("theirs", "theirs.example")
	ra, aid := h3.Router("Dacha", h3.ListOf(anna, "Anna list"), routingtest.OwnedBy(anna))
	ra.Seed("netflix", entries(routingtest.Names("nf", 0, 25)...)...)
	ra.Seed("own-work", entries("work.example")...)
	ra.Seed("theirs", entries("theirs.example")...)
	h3.SyncNow(aid)
	_, err = h3.Mod.Routers.Adopt(bg, aid, scope, "netflix", routers.AdoptV2fly, "member:2")
	h3.Check(errors.As(err, new(*access.ForbiddenError)), "own adopted shared v2fly: %v", err)
	ownID := routingtest.Must(h3.Mod.Routers.Adopt(bg, aid, scope, "own-work", routers.AdoptCustom, "member:2"))(t)
	h3.Check(routingtest.Must(h3.Mod.Services.Get(bg, ownID, scope))(t).OwnerID == 2 && routingtest.Must(h3.Mod.Routers.UnmanagedOne(bg, aid, scope, "theirs"))(t).Existing == nil, "own custom / private leak")
	_, err = h3.Mod.Routers.Adopt(bg, aid, scope, "theirs", routers.AdoptCustom, "member:2")
	h3.Check(errors.As(err, new(store.FieldErrors)) && err.(store.FieldErrors)["tag"] == "services.err.tag_taken", "taken tag: %v", err)
}
