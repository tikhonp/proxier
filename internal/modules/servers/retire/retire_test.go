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

func stubbed(t *testing.T) (*serverstest.Harness, int64) {
	t.Helper()
	h, id := serverstest.NewActive(t, serverstest.StubProxy())
	h.Mod.Retire.ConnectTimeout, h.Mod.Retire.WaitPoll = time.Second, 5*time.Millisecond
	return h, id
}

func ran(h *serverstest.Harness, op remote.Op) [][]string {
	var out [][]string
	for _, line := range h.VPS.Commands() {
		_, cmd, _ := strings.Cut(line, ": ")
		if c, ok := remote.Parse(cmd); ok && c.Op == op {
			out = append(out, c.Args)
		}
	}
	return out
}

func stackDir(t *testing.T, h *serverstest.Harness, id int64) string {
	t.Helper()
	cs, err := h.Mod.Deploy.CheckSetup(bg, id)
	if err != nil {
		t.Fatal(err)
	}
	return cs.Dir
}

func mustRetire(t *testing.T, h *serverstest.Harness, id int64, removeStack bool) int64 {
	t.Helper()
	job, err := h.Mod.Retire.Retire(bg, id, h.Server(id).Name, removeStack, "admin")
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	return job
}

func strs(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			if s, ok := x.(string); ok {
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
		if vals, _ := h.Generated(id); len(h.VPS.Files(dir)) == 0 || h.PinnedCount(id) == 0 || len(vals) == 0 {
			t.Fatal("missing initial stack/pin/generated")
		}
		h.StopJobs()
		job := mustRetire(t, h, id, true)
		if s := h.Server(id); !s.Retiring() || s.State != "active" {
			t.Fatalf("before run: %s retiring=%v", s.State, s.Retiring())
		}
		h.StartJobs()
		h.Drain()

		s := h.Server(id)
		j := h.MustJobState(job, jobs.Succeeded)
		if s.State != "retired" || s.RetiredAt.IsZero() || s.Health != "" || s.Retiring() ||
			len(ran(h, remote.OpComposeDown)) != 1 || ran(h, remote.OpComposeDown)[0][1] != "true" ||
			len(ran(h, remote.OpRemoveDir)) != 1 || ran(h, remote.OpRemoveDir)[0][0] != dir ||
			len(h.VPS.Files(dir)) != 0 || len(h.CF.Records("proxier.test")) != 0 || h.PinnedCount(id) != 0 ||
			len(h.Events("ssh.host_forgotten")) == 0 {
			t.Fatalf("after retire: state=%s files=%v cf=%v pin=%d", s.State, h.VPS.Files(dir), h.CF.Records("proxier.test"), h.PinnedCount(id))
		}
		if vals, _ := store.GeneratedValues(bg, h.App.DB.R, id); len(vals) != 0 {
			t.Errorf("generated values left: %d", len(vals))
		}
		if eps, _ := store.Endpoints(bg, h.App.DB.R, id); len(eps) != 0 {
			t.Errorf("endpoints left: %d", len(eps))
		}
		if files, _ := store.DeployedFiles(bg, h.App.DB.R, cur.ID); len(files) != len(filesBefore) {
			t.Errorf("deployed files changed: %d vs %d", len(files), len(filesBefore))
		}
		if list, err := h.Mod.EndpointCatalog().Active(bg); err != nil || len(list) != 0 {
			t.Errorf("catalog: %+v %v", list, err)
		}
		ev := h.Events("server.retired")
		if len(ev) != 1 || ev[0].Actor != j.Actor() || ev[0].Payload["stack_removed"] != true ||
			len(strs(ev[0].Payload["dns_removed"])) != 1 || len(ev[0].Payload["dns_kept"].([]any)) != 0 {
			t.Errorf("event: %+v", ev)
		}
	})

	t.Run("unreachable skips stack and deletes DNS", func(t *testing.T) {
		h, id := stubbed(t)
		h.VPS.Close()
		job := mustRetire(t, h, id, true)
		h.Drain()
		pl := h.Events("server.retired")[0].Payload
		if h.Server(id).State != "retired" || !strings.Contains(h.Log(job), "Skipped: unreachable") ||
			len(h.CF.Records("proxier.test")) != 0 || pl["stack_removed"] != false || len(strs(pl["dns_removed"])) != 1 {
			t.Fatalf("unreachable: state=%s pl=%v", h.Server(id).State, pl)
		}
	})

	t.Run("keeps foreign DNS record", func(t *testing.T) {
		h, id := stubbed(t)
		h.CF.Change(h.CF.Records("proxier.test")[0].ID, func(r *cloudflaretest.Record) { r.Content = "198.51.100.9" })
		job := mustRetire(t, h, id, true)
		h.Drain()
		pl := h.Events("server.retired")[0].Payload
		kept := pl["dns_kept"].([]any)
		var reason string
		_ = h.App.DB.R.Get(&reason, `SELECT kept FROM servers_dns_records WHERE server_id = ?`, id)
		if h.Server(id).State != "retired" || len(h.CF.Records("proxier.test")) != 1 || len(strs(pl["dns_removed"])) != 0 ||
			len(kept) != 1 || kept[0].(map[string]any)["reason"] != "points to 198.51.100.9" || reason != "points to 198.51.100.9" ||
			!strings.Contains(h.Log(job), "Kept the DNS record") {
			t.Fatalf("foreign DNS: pl=%v reason=%q", pl, reason)
		}
	})

	t.Run("failed before DNS skips stack and DNS", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		h.VPS.Close()
		id := h.Create(h.Form())
		h.Drain()
		if c, err := h.Mod.Retire.Consequences(bg, id); err != nil || len(c.DNS) != 0 || c.StackPossible {
			t.Fatalf("consequences: %+v %v", c, err)
		}
		job := mustRetire(t, h, id, true)
		h.Drain()
		log := h.Log(job)
		pl := h.Events("server.retired")[0].Payload
		if h.Server(id).State != "retired" || !strings.Contains(log, "No DNS records to delete") ||
			strings.Contains(log, "Skipped: unreachable") || len(strs(pl["dns_removed"])) != 0 || pl["stack_removed"] != false {
			t.Fatalf("failed-before-DNS: log=%s pl=%v", log, pl)
		}
	})

	t.Run("manual DNS record is left alone", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		h.Mod.Retire.ConnectTimeout, h.Mod.Retire.WaitPoll = time.Second, 5*time.Millisecond
		h.SetRecord("vpn.example.org", "127.0.0.1")
		f := h.Form()
		f.Hostname = "vpn.example.org"
		id := h.Create(f)
		h.Drain()
		if c, err := h.Mod.Retire.Consequences(bg, id); err != nil || len(c.DNS) != 0 || !c.Server.ManualDNS {
			t.Fatalf("consequences: %+v %v", c, err)
		}
		job := mustRetire(t, h, id, true)
		h.Drain()
		h.MustJobState(job, jobs.Succeeded)
		if h.Server(id).State != "retired" || !strings.Contains(h.Log(job), "The record of vpn.example.org was made by hand") ||
			len(strs(h.Events("server.retired")[0].Payload["dns_removed"])) != 0 {
			t.Fatalf("manual DNS: log=%s", h.Log(job))
		}
	})

	t.Run("retires without valid endpoints and drops previous IPs", func(t *testing.T) {
		h, id := stubbed(t)
		dir := stackDir(t, h, id)
		if err := h.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.AddPreviousIP(bg, tx, id, "10.77.0.9", db.At(time.Now())) }); err != nil {
			t.Fatal(err)
		}
		v := h.PublishVersion(func(files map[string][]byte) {
			raw := string(files["manifest.yaml"])
			start := strings.Index(raw, "endpoints:")
			end := strings.Index(raw[start:], "checks:")
			files["manifest.yaml"] = []byte(raw[:start] + "endpoints: []\n\n" + raw[start+end:])
		}, false)
		h.Site.Exec(`UPDATE servers_servers SET template_version = ? WHERE id = ?`, v, id)
		if _, err := h.Mod.Deploy.CheckSetup(bg, id); err == nil {
			t.Fatal("expected CheckSetup to reject empty endpoints")
		}
		mustRetire(t, h, id, true)
		h.Drain()
		if h.Server(id).State != "retired" || len(h.VPS.Files(dir)) != 0 {
			t.Fatalf("retire without endpoints failed")
		}
		if p, _ := store.PreviousIPs(bg, h.App.DB.R, id); len(p) != 0 {
			t.Fatalf("previous IPs remained: %+v", p)
		}
		// Previous IP is free and retired name is never reused (nl-1 -> nl-2).
		next := h.AddServer("10.77.0.9")
		if got := h.Server(next).Name; got != "nl-2" {
			t.Fatalf("reused name: %s", got)
		}
	})
}

func TestRetireCancelsProvisioningAndQueuedJobs(t *testing.T) {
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
	if j.CancelRequestedBy != "job:"+itoa(job) || h.Server(id).State != "retired" ||
		len(h.Events("server.provisioning_failed")) != 1 || h.Events("server.provisioning_failed")[0].Payload["cancelled"] != true ||
		!strings.Contains(h.Log(job), "Cancelling job #"+itoa(prov.ID)) {
		t.Fatalf("cancel provisioning: by=%q state=%s", j.CancelRequestedBy, h.Server(id).State)
	}

	// Cancels queued restart while waiting for running selfcheck to finish.
	h2, id2 := stubbed(t)
	reached2, release2 := h2.VPS.Hold(remote.OpStats)
	defer release2()
	if res, err := h2.Mod.Health.RunNow(bg, id2, "admin"); err != nil || res.Busy {
		t.Fatalf("run now: %+v %v", res, err)
	}
	<-reached2
	restart, err := h2.Mod.Deploy.Restart(bg, id2, "admin")
	if err != nil {
		t.Fatal(err)
	}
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
	if h2.Server(id2).State == "retired" {
		t.Fatal("retired while selfcheck still running")
	}
	release2()
	h2.Drain()
	h2.MustJobState(check, jobs.Succeeded)
	if h2.Server(id2).State != "retired" || !strings.Contains(h2.Log(job2), "Waiting for job #"+itoa(check)) {
		t.Fatalf("wait selfcheck: state=%s log=%s", h2.Server(id2).State, h2.Log(job2))
	}
}

func TestRetireGuardsNameAndReadOnlyPages(t *testing.T) {
	// While retiring: checks/catalog/mutating actions refuse, hostnames remain until retired.
	h, id := stubbed(t)
	h.StopJobs()
	mustRetire(t, h, id, false)
	if ids, _ := store.CheckableServerIDs(bg, h.App.DB.R); len(ids) != 0 {
		t.Errorf("checkable while retiring: %v", ids)
	}
	if list, _ := h.Mod.EndpointCatalog().Active(bg); len(list) != 0 {
		t.Errorf("catalog active while retiring: %+v", list)
	}
	if _, ok, _ := h.Mod.EndpointCatalog().Server(bg, id); ok {
		t.Error("catalog server by id while retiring")
	}
	if _, err := h.Mod.Health.RunNow(bg, id, "admin"); err == nil {
		t.Error("RunNow allowed while retiring")
	}
	if _, err := h.Mod.Deploy.Restart(bg, id, "admin"); err == nil {
		t.Error("Restart allowed while retiring")
	}
	if _, err := h.Mod.Retire.Retire(bg, id, "nl-1", false, "admin"); !errors.Is(err, retire.ErrNotAllowed) {
		t.Errorf("double retire: %v", err)
	}
	if list, _ := h.Mod.ServerHostnames().Servers(bg); len(list) != 1 {
		t.Errorf("hostnames while retiring: %+v", list)
	}
	h.StartJobs()
	h.Drain()
	if list, _ := h.Mod.ServerHostnames().Servers(bg); len(list) != 0 {
		t.Errorf("hostnames after retire: %+v", list)
	}

	// Name confirmation + read-only retired server pages + zero leaked secrets.
	h2, id2 := stubbed(t)
	gen, _ := h2.Generated(id2)
	for _, typed := range []string{"", "nl-2", "NL-1", "nl-1 x"} {
		if _, err := h2.Mod.Retire.Retire(bg, id2, typed, true, "admin"); !errors.Is(err, retire.ErrNameMismatch) {
			t.Errorf("typed %q: %v", typed, err)
		}
	}
	sid := itoa(id2)
	if rec := h2.Login.Post("/servers/"+sid+"/retire", map[string][]string{"name": {"nl-9"}, "remove_stack": {"1"}}); rec.Code != 422 || !strings.Contains(rec.Body.String(), "does not match") || !strings.Contains(rec.Body.String(), "disabled") {
		t.Fatalf("wrong name POST: %d", rec.Code)
	}
	if body := h2.Login.MustGet("/servers/" + sid + "/retire"); !strings.Contains(body, `data-confirm-name="nl-1"`) || !strings.Contains(body, "disabled") {
		t.Fatal("retire dialog missing confirm guard")
	}
	if rec := h2.Login.Post("/servers/"+sid+"/retire", map[string][]string{"name": {"nl-1"}}); rec.Code != 200 && rec.Code != 303 && rec.Code != 302 {
		t.Fatalf("right name POST: %d", rec.Code)
	}
	h2.Drain()

	dep, _, _ := store.CurrentDeployment(bg, h2.App.DB.R, id2)
	over := h2.Login.MustGet("/servers/" + sid)
	stack := h2.Login.MustGet("/servers/" + sid + "/stack")
	allBodies := over + stack + h2.Login.MustGet("/servers") + h2.Login.MustGet("/servers?state=all")
	for _, want := range []string{"Retired on", "nl-1"} {
		if !strings.Contains(over, want) {
			t.Errorf("overview missing %q", want)
		}
	}
	for _, not := range []string{"/redeploy", "/rotate", "/retire", "/checks/run", "/retry", "/activate", `name="notes"`, "/upgrade", "/params"} {
		if strings.Contains(over, not) {
			t.Errorf("overview offers %q", not)
		}
	}
	for _, not := range []string{"/stack/files/", "/stack/diff/", "stack-code", "/rollback"} {
		if strings.Contains(stack, not) {
			t.Errorf("stack offers %q", not)
		}
	}
	for _, p := range []string{"/redeploy", "/upgrade", "/params", "/rollback", "/rotate", "/pause", "/retry", "/stack/files/" + itoa(dep.ID) + "/docker-compose.yaml", "/stack/diff/" + itoa(dep.ID)} {
		if rec := h2.Login.Get("/servers/" + sid + p); rec.Code != 409 {
			t.Errorf("GET %s = %d, want 409", p, rec.Code)
		}
	}
	for _, p := range []string{"/plan", "/apply", "/restart", "/images", "/reboot", "/logs", "/rotate", "/checks/run", "/pause", "/resume", "/retry", "/activate", "/cancel", "/notes", "/retire", "/retire/retry"} {
		if rec := h2.Login.Post("/servers/"+sid+p, map[string][]string{"name": {"nl-1"}}); rec.Code != 409 {
			t.Errorf("POST %s = %d, want 409", p, rec.Code)
		}
	}
	if rec := h2.Login.Get("/servers/" + sid + "/retire"); rec.Code != 303 && rec.Code != 302 {
		t.Errorf("GET retired dialog = %d", rec.Code)
	}
	for k, v := range gen {
		if strings.Contains(allBodies, v) {
			t.Errorf("leaked erased secret %s", k)
		}
	}
}

func TestRetireFailureRetrySkipStackAndIdempotentFinish(t *testing.T) {
	// Failure after 3 attempts leaves server retiring; retry resumes without re-running finished steps.
	h, id := stubbed(t)
	h.StopJobs()
	clk := dbtest.NewClock(time.Now().UTC())
	h.App.Jobs.Now = clk.Now
	h.StartJobs()
	h.CF.Fail("GET /zones/{zone}/dns_records/{id}", 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 500)

	await := func(done func() bool) {
		for deadline := testwait.Deadline(60 * time.Second); !done() && time.Now().Before(deadline); {
			var next db.Time
			if err := h.App.DB.R.Get(&next, `SELECT run_after FROM jobs WHERE state = 'queued' ORDER BY run_after LIMIT 1`); err == nil && next.After(clk.Now()) {
				clk.Set(next.Time)
			}
			h.App.Jobs.Kick()
			time.Sleep(5 * time.Millisecond)
		}
	}
	first := mustRetire(t, h, id, true)
	await(func() bool { j, _ := h.App.Jobs.Job(bg, first); return j.State == jobs.Failed })
	h.Drain()
	j := h.MustJobState(first, jobs.Failed)
	if j.Attempt != 3 || j.ErrorStep != retire.StepDNS || !h.Server(id).Retiring() || h.Server(id).State != "active" ||
		len(h.Events("server.retire_failed")) != 1 || h.Events("server.retire_failed")[0].Payload["step"] != retire.StepDNS {
		t.Fatalf("failed retire: %+v events=%+v", j, h.Events("server.retire_failed"))
	}
	second, err := h.Mod.Retire.RetryFailed(bg, id, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	await(func() bool { return h.Server(id).State == "retired" })
	h.Drain()
	if h.Server(id).RetireJobID.Int64 != second || len(ran(h, remote.OpComposeDown)) != 1 {
		t.Fatalf("retry: job=%d down=%d", h.Server(id).RetireJobID.Int64, len(ran(h, remote.OpComposeDown)))
	}
	if _, err := h.Mod.Retire.RetryFailed(bg, id, "admin", false); !errors.Is(err, retire.ErrNotRetiring) {
		t.Errorf("retry retired: %v", err)
	}

	// Retry with ?skip_stack=1 succeeds leaving stack untouched.
	h2, id2 := stubbed(t)
	dir := stackDir(t, h2, id2)
	h2.Mod.Retire.Setup = func(context.Context, int64) (retire.Setup, error) {
		return retire.Setup{}, jobs.Permanent(errors.New("broken"))
	}
	first2 := mustRetire(t, h2, id2, true)
	h2.Drain()
	h2.MustJobState(first2, jobs.Failed)
	h2.StopJobs()
	if rec := h2.Login.Post("/servers/"+itoa(id2)+"/retire/retry?skip_stack=1", nil); rec.Code != 303 && rec.Code != 200 {
		t.Fatalf("skip_stack retry: %d", rec.Code)
	}
	h2.StartJobs()
	h2.Drain()
	if j2 := h2.MustJobState(h2.Server(id2).RetireJobID.Int64, jobs.Succeeded); j2.RetryOf != first2 || h2.Server(id2).State != "retired" || len(h2.VPS.Files(dir)) == 0 {
		t.Fatalf("skip_stack: %+v", j2)
	}

	// Finish step is idempotent when MarkRetired already committed before crash.
	h3, id3 := stubbed(t)
	if err := h3.App.DB.Write(bg, func(tx *sqlx.Tx) error { _, err := store.MarkRetired(bg, tx, id3, db.At(time.Now())); return err }); err != nil {
		t.Fatal(err)
	}
	pinned := h3.PinnedCount(id3)
	if pinned == 0 {
		t.Fatal("no pinned host")
	}
	for range 2 {
		if _, err := h3.App.Jobs.EnqueueNow(bg, jobs.Request{
			Type: retire.JobType, Subject: store.ServerSubject(id3), CreatedBy: "test",
			Payload: map[string]any{"server_id": id3, "remove_stack": false},
		}); err != nil {
			t.Fatal(err)
		}
		h3.Drain()
	}
	if h3.PinnedCount(id3) != 0 || len(h3.Events("ssh.host_forgotten")) != pinned || len(h3.Events("server.retired")) != 0 {
		t.Fatalf("idempotent finish: pin=%d forgotten=%d retired=%d", h3.PinnedCount(id3), len(h3.Events("ssh.host_forgotten")), len(h3.Events("server.retired")))
	}
}
