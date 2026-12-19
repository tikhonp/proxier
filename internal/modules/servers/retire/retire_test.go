package retire_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/retire"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/testwait"
)

var bg = context.Background()

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
func stubbed(t *testing.T) (*serverstest.Harness, int64) {
	t.Helper()
	h, id := serverstest.NewActive(t, serverstest.StubProxy())
	h.Mod.Retire.ConnectTimeout, h.Mod.Retire.WaitPoll = time.Second, 5*time.Millisecond
	return h, id
}
func ran(h *serverstest.Harness, op remote.Op) (out [][]string) {
	for _, line := range h.VPS.Commands() {
		if _, cmd, _ := strings.Cut(line, ": "); cmd != "" {
			if c, valid := remote.Parse(cmd); valid && c.Op == op {
				out = append(out, c.Args)
			}
		}
	}
	return out
}
func stackDir(t *testing.T, h *serverstest.Harness, id int64) string {
	cs, err := h.Mod.Deploy.CheckSetup(bg, id)
	ok(t, err == nil, "CheckSetup: %v", err)
	return cs.Dir
}
func mustRetire(t *testing.T, h *serverstest.Harness, id int64, removeStack bool) int64 {
	job, err := h.Mod.Retire.Retire(bg, id, h.Server(id).Name, removeStack, "admin")
	ok(t, err == nil, "retire: %v", err)
	return job
}
func strs(v any) (out []string) {
	if l, valid := v.([]any); valid {
		for _, x := range l {
			if s, valid := x.(string); valid {
				out = append(out, s)
			}
		}
	}
	return out
}

func TestRetireOutcomes(t *testing.T) {
	t.Run("reachable removes stack DNS secrets and pin", func(t *testing.T) {
		h, id := stubbed(t)
		dir := stackDir(t, h, id)
		cur, _, _ := store.CurrentDeployment(bg, h.App.DB.R, id)
		filesBefore, _ := store.DeployedFiles(bg, h.App.DB.R, cur.ID)
		vals0, _ := h.Generated(id)
		ok(t, len(h.VPS.Files(dir)) > 0 && h.PinnedCount(id) > 0 && len(vals0) > 0, "initial")
		h.StopJobs()
		job := mustRetire(t, h, id, true)
		ok(t, h.Server(id).Retiring() && h.Server(id).State == "active", "before run")
		h.StartJobs()
		h.Drain()
		s, j := h.Server(id), h.MustJobState(job, jobs.Succeeded)
		vals, _ := store.GeneratedValues(bg, h.App.DB.R, id)
		eps, _ := store.Endpoints(bg, h.App.DB.R, id)
		files, _ := store.DeployedFiles(bg, h.App.DB.R, cur.ID)
		cat, err := h.Mod.EndpointCatalog().Active(bg)
		ev := h.Events("server.retired")
		ok(t, s.State == "retired" && !s.RetiredAt.IsZero() && s.Health == "" && !s.Retiring() &&
			len(ran(h, remote.OpComposeDown)) == 1 && ran(h, remote.OpComposeDown)[0][1] == "true" &&
			len(ran(h, remote.OpRemoveDir)) == 1 && ran(h, remote.OpRemoveDir)[0][0] == dir &&
			len(h.VPS.Files(dir)) == 0 && len(h.CF.Records("proxier.test")) == 0 && h.PinnedCount(id) == 0 &&
			len(h.Events("ssh.host_forgotten")) > 0 && len(vals) == 0 && len(eps) == 0 &&
			len(files) == len(filesBefore) && err == nil && len(cat) == 0 &&
			len(ev) == 1 && ev[0].Actor == j.Actor() && ev[0].Payload["stack_removed"] == true &&
			len(strs(ev[0].Payload["dns_removed"])) == 1 && len(ev[0].Payload["dns_kept"].([]any)) == 0, "after retire")
	})

	for _, tc := range []struct {
		name  string
		setup func(*testing.T) (*serverstest.Harness, int64)
		check func(*testing.T, *serverstest.Harness, int64, int64)
	}{
		{"unreachable", func(t *testing.T) (*serverstest.Harness, int64) { h, id := stubbed(t); h.VPS.Close(); return h, id },
			func(t *testing.T, h *serverstest.Harness, id, job int64) {
				pl := h.Events("server.retired")[0].Payload
				ok(t, h.Server(id).State == "retired" && strings.Contains(h.Log(job), "Skipped: unreachable") &&
					len(h.CF.Records("proxier.test")) == 0 && pl["stack_removed"] == false && len(strs(pl["dns_removed"])) == 1, "unreachable")
			}},
		{"foreign DNS", func(t *testing.T) (*serverstest.Harness, int64) {
			h, id := stubbed(t)
			h.CF.Change(h.CF.Records("proxier.test")[0].ID, func(r *cloudflaretest.Record) { r.Content = "198.51.100.9" })
			return h, id
		}, func(t *testing.T, h *serverstest.Harness, id, job int64) {
			pl := h.Events("server.retired")[0].Payload
			kept := pl["dns_kept"].([]any)
			var reason string
			_ = h.App.DB.R.Get(&reason, `SELECT kept FROM servers_dns_records WHERE server_id = ?`, id)
			ok(t, h.Server(id).State == "retired" && len(h.CF.Records("proxier.test")) == 1 && len(strs(pl["dns_removed"])) == 0 &&
				len(kept) == 1 && kept[0].(map[string]any)["reason"] == "points to 198.51.100.9" && reason == "points to 198.51.100.9" &&
				strings.Contains(h.Log(job), "Kept the DNS record"), "foreign DNS")
		}},
		{"failed before DNS", func(t *testing.T) (*serverstest.Harness, int64) {
			h := serverstest.NewHarness(t, serverstest.StubProxy())
			h.VPS.Close()
			id := h.Create(h.Form())
			h.Drain()
			c, err := h.Mod.Retire.Consequences(bg, id)
			ok(t, err == nil && len(c.DNS) == 0 && !c.StackPossible, "consequences")
			return h, id
		}, func(t *testing.T, h *serverstest.Harness, id, job int64) {
			log, pl := h.Log(job), h.Events("server.retired")[0].Payload
			ok(t, h.Server(id).State == "retired" && strings.Contains(log, "No DNS records to delete") &&
				!strings.Contains(log, "Skipped: unreachable") && len(strs(pl["dns_removed"])) == 0 && pl["stack_removed"] == false, "failed")
		}},
		{"manual DNS", func(t *testing.T) (*serverstest.Harness, int64) {
			h := serverstest.NewHarness(t, serverstest.StubProxy())
			h.Mod.Retire.ConnectTimeout, h.Mod.Retire.WaitPoll = time.Second, 5*time.Millisecond
			h.SetRecord("vpn.example.org", "127.0.0.1")
			f := h.Form()
			f.Hostname = "vpn.example.org"
			id := h.Create(f)
			h.Drain()
			c, err := h.Mod.Retire.Consequences(bg, id)
			ok(t, err == nil && len(c.DNS) == 0 && c.Server.ManualDNS, "consequences")
			return h, id
		}, func(t *testing.T, h *serverstest.Harness, id, job int64) {
			h.MustJobState(job, jobs.Succeeded)
			ok(t, h.Server(id).State == "retired" && strings.Contains(h.Log(job), "The record of vpn.example.org was made by hand") &&
				len(strs(h.Events("server.retired")[0].Payload["dns_removed"])) == 0, "manual")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, id := tc.setup(t)
			job := mustRetire(t, h, id, true)
			h.Drain()
			tc.check(t, h, id, job)
		})
	}

	t.Run("no endpoints and previous IPs", func(t *testing.T) {
		h, id := stubbed(t)
		dir := stackDir(t, h, id)
		ok(t, h.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.AddPreviousIP(bg, tx, id, "10.77.0.9", db.At(time.Now())) }) == nil, "prev")
		v := h.PublishVersion(func(files map[string][]byte) {
			raw := string(files["manifest.yaml"])
			s := strings.Index(raw, "endpoints:")
			files["manifest.yaml"] = []byte(raw[:s] + "endpoints: []\n\n" + raw[s+strings.Index(raw[s:], "checks:"):])
		}, false)
		h.Exec(`UPDATE servers_servers SET template_version = ? WHERE id = ?`, v, id)
		_, err := h.Mod.Deploy.CheckSetup(bg, id)
		ok(t, err != nil, "CheckSetup")
		mustRetire(t, h, id, true)
		h.Drain()
		prev, _ := store.PreviousIPs(bg, h.App.DB.R, id)
		ok(t, h.Server(id).State == "retired" && len(h.VPS.Files(dir)) == 0 && len(prev) == 0 && h.Server(h.AddServer("10.77.0.9")).Name == "nl-2", "no endpoints")
	})
}

func TestRetireCancelsGuardsAndRetries(t *testing.T) {
	// Cancels running provisioning.
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.Mod.Retire.WaitPoll = 5 * time.Millisecond
	reached, release := h.VPS.Hold(remote.OpComposeUp)
	defer release()
	id := h.Create(h.Form())
	<-reached
	prov := h.Job(id)
	job := mustRetire(t, h, id, true)
	h.WaitFor("provisioning cancelled", func() bool { j, err := h.App.Jobs.Job(bg, prov.ID); return err == nil && j.State == jobs.Cancelled })
	release()
	h.Drain()
	j, _ := h.App.Jobs.Job(bg, prov.ID)
	h.MustJobState(job, jobs.Succeeded)
	ok(t, j.CancelRequestedBy == "job:"+itoa(job) && h.Server(id).State == "retired" &&
		len(h.Events("server.provisioning_failed")) == 1 && h.Events("server.provisioning_failed")[0].Payload["cancelled"] == true &&
		strings.Contains(h.Log(job), "Cancelling job #"+itoa(prov.ID)), "cancel provisioning")

	// Cancels queued restart while waiting for running selfcheck.
	h2, id2 := stubbed(t)
	r2, rel2 := h2.VPS.Hold(remote.OpStats)
	defer rel2()
	res, err := h2.Mod.Health.RunNow(bg, id2, "admin")
	ok(t, err == nil && !res.Busy, "run now")
	<-r2
	restart, err := h2.Mod.Deploy.Restart(bg, id2, "admin")
	ok(t, err == nil, "restart")
	held, _ := h2.App.Jobs.Holding(bg, "server:"+itoa(id2))
	var check int64
	for _, hj := range held {
		if hj.State == jobs.Running {
			check = hj.ID
		}
	}
	job2 := mustRetire(t, h2, id2, false)
	h2.WaitFor("queued restart cancelled", func() bool { j, _ := h2.App.Jobs.Job(bg, restart); return j.State == jobs.Cancelled })
	time.Sleep(50 * time.Millisecond)
	ok(t, h2.Server(id2).State != "retired", "retired early")
	rel2()
	h2.Drain()
	h2.MustJobState(check, jobs.Succeeded)
	ok(t, h2.Server(id2).State == "retired" && strings.Contains(h2.Log(job2), "Waiting for job #"+itoa(check)), "wait selfcheck")

	// Guards while retiring, name confirmation, read-only retired pages, zero leaked secrets.
	hg, idg := stubbed(t)
	gen, _ := hg.Generated(idg)
	for _, typed := range []string{"", "nl-2", "NL-1", "nl-1 x"} {
		_, err := hg.Mod.Retire.Retire(bg, idg, typed, true, "admin")
		ok(t, errors.Is(err, retire.ErrNameMismatch), "typed %q", typed)
	}
	sid := itoa(idg)
	rec := hg.Login.Post("/servers/"+sid+"/retire", map[string][]string{"name": {"nl-9"}, "remove_stack": {"1"}})
	body := hg.Login.MustGet("/servers/" + sid + "/retire")
	ok(t, rec.Code == 422 && strings.Contains(rec.Body.String(), "does not match") && strings.Contains(rec.Body.String(), "disabled") &&
		strings.Contains(body, `data-confirm-name="nl-1"`) && strings.Contains(body, "disabled"), "confirm dialog")
	hg.StopJobs()
	rec = hg.Login.Post("/servers/"+sid+"/retire", map[string][]string{"name": {"nl-1"}})
	ids, _ := store.CheckableServerIDs(bg, hg.App.DB.R)
	activeCat, _ := hg.Mod.EndpointCatalog().Active(bg)
	_, hasSrv, _ := hg.Mod.EndpointCatalog().Server(bg, idg)
	_, runErr := hg.Mod.Health.RunNow(bg, idg, "admin")
	_, rstErr := hg.Mod.Deploy.Restart(bg, idg, "admin")
	_, dblErr := hg.Mod.Retire.Retire(bg, idg, "nl-1", false, "admin")
	hosts, _ := hg.Mod.ServerHostnames().Servers(bg)
	ok(t, (rec.Code == 200 || rec.Code/100 == 3) && len(ids) == 0 && len(activeCat) == 0 && !hasSrv &&
		runErr != nil && rstErr != nil && errors.Is(dblErr, retire.ErrNotAllowed) && len(hosts) == 1, "retiring guards")
	hg.StartJobs()
	hg.Drain()
	hosts, _ = hg.Mod.ServerHostnames().Servers(bg)
	dep, _, _ := store.CurrentDeployment(bg, hg.App.DB.R, idg)
	over, stack := hg.Login.MustGet("/servers/"+sid), hg.Login.MustGet("/servers/"+sid+"/stack")
	allBodies := over + stack + hg.Login.MustGet("/servers") + hg.Login.MustGet("/servers?state=all")
	ok(t, len(hosts) == 0 && strings.Contains(over, "Retired on") && strings.Contains(over, "nl-1") && hg.Login.Get("/servers/"+sid+"/retire").Code/100 == 3, "retired overview")
	for _, not := range []string{"/redeploy", "/rotate", "/retire", "/checks/run", "/retry", "/activate", `name="notes"`, "/upgrade", "/params"} {
		ok(t, !strings.Contains(over, not), "overview %q", not)
	}
	for _, not := range []string{"/stack/files/", "/stack/diff/", "stack-code", "/rollback"} {
		ok(t, !strings.Contains(stack, not), "stack %q", not)
	}
	for _, p := range []string{"/redeploy", "/upgrade", "/params", "/rollback", "/rotate", "/pause", "/retry", "/stack/files/" + itoa(dep.ID) + "/docker-compose.yaml", "/stack/diff/" + itoa(dep.ID)} {
		ok(t, hg.Login.Get("/servers/"+sid+p).Code == 409, "GET %s", p)
	}
	for _, p := range []string{"/plan", "/apply", "/restart", "/images", "/reboot", "/logs", "/rotate", "/checks/run", "/pause", "/resume", "/retry", "/activate", "/cancel", "/notes", "/retire", "/retire/retry"} {
		ok(t, hg.Login.Post("/servers/"+sid+p, map[string][]string{"name": {"nl-1"}}).Code == 409, "POST %s", p)
	}
	for k, v := range gen {
		ok(t, !strings.Contains(allBodies, v), "leaked %s", k)
	}

	// Failure -> retry; retry ?skip_stack=1; idempotent finish.
	hf, idf := stubbed(t)
	hf.StopJobs()
	clk := dbtest.NewClock(time.Now().UTC())
	hf.App.Jobs.Now = clk.Now
	hf.StartJobs()
	hf.CF.Fail("GET /zones/{zone}/dns_records/{id}", 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500)
	await := func(done func() bool) {
		for deadline := testwait.Deadline(60 * time.Second); !done() && time.Now().Before(deadline); {
			var next db.Time
			if err := hf.App.DB.R.Get(&next, `SELECT run_after FROM jobs WHERE state = 'queued' ORDER BY run_after LIMIT 1`); err == nil && next.After(clk.Now()) {
				clk.Set(next.Time)
			}
			hf.App.Jobs.Kick()
			time.Sleep(5 * time.Millisecond)
		}
	}
	first := mustRetire(t, hf, idf, true)
	await(func() bool { j, _ := hf.App.Jobs.Job(bg, first); return j.State == jobs.Failed })
	hf.Drain()
	jf := hf.MustJobState(first, jobs.Failed)
	ok(t, jf.Attempt == 3 && jf.ErrorStep == retire.StepDNS && hf.Server(idf).Retiring() && hf.Server(idf).State == "active" &&
		len(hf.Events("server.retire_failed")) == 1 && hf.Events("server.retire_failed")[0].Payload["step"] == retire.StepDNS, "failed retire")
	second, err := hf.Mod.Retire.RetryFailed(bg, idf, "admin", false)
	ok(t, err == nil, "retry")
	await(func() bool { return hf.Server(idf).State == "retired" })
	hf.Drain()
	_, rerr := hf.Mod.Retire.RetryFailed(bg, idf, "admin", false)
	ok(t, hf.Server(idf).RetireJobID.Int64 == second && len(ran(hf, remote.OpComposeDown)) == 1 && errors.Is(rerr, retire.ErrNotRetiring), "retried")

	hs, idS := stubbed(t)
	dirS := stackDir(t, hs, idS)
	hs.Mod.Retire.Setup = func(context.Context, int64) (retire.Setup, error) {
		return retire.Setup{}, jobs.Permanent(errors.New("broken"))
	}
	fS := mustRetire(t, hs, idS, true)
	hs.Drain()
	hs.MustJobState(fS, jobs.Failed)
	hs.StopJobs()
	ok(t, hs.Login.Post("/servers/"+itoa(idS)+"/retire/retry?skip_stack=1", nil).Code != 500, "skip_stack")
	hs.StartJobs()
	hs.Drain()
	jS := hs.MustJobState(hs.Server(idS).RetireJobID.Int64, jobs.Succeeded)
	ok(t, jS.RetryOf == fS && hs.Server(idS).State == "retired" && len(hs.VPS.Files(dirS)) > 0, "skip_stack state")

	hi, idi := stubbed(t)
	ok(t, hi.App.DB.Write(bg, func(tx *sqlx.Tx) error { _, err := store.MarkRetired(bg, tx, idi, db.At(time.Now())); return err }) == nil, "mark retired")
	pinned := hi.PinnedCount(idi)
	ok(t, pinned > 0, "pinned")
	for range 2 {
		_, err := hi.App.Jobs.EnqueueNow(bg, jobs.Request{Type: retire.JobType, Subject: store.ServerSubject(idi), CreatedBy: "test", Payload: map[string]any{"server_id": idi, "remove_stack": false}})
		ok(t, err == nil, "enqueue")
		hi.Drain()
	}
	ok(t, hi.PinnedCount(idi) == 0 && len(hi.Events("ssh.host_forgotten")) == pinned && len(hi.Events("server.retired")) == 0, "idempotent")
}
