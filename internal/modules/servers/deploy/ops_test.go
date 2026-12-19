package deploy_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

func TestRestartStack(t *testing.T) {
	h, id := serverstest.NewActive(t)
	opsBefore := len(h.VPS.Ops())
	job, err := h.Mod.Deploy.Restart(bg, id, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.Drain()
	h.MustJobState(job, jobs.Succeeded)
	ops := h.VPS.Ops()[opsBefore:]
	restart := slices.Index(ops, remote.OpComposeRestart)
	ps := slices.Index(ops[max(restart, 0):], remote.OpComposePS)
	if restart < 0 || ps < 0 {
		t.Fatalf("expected restart then self-check, ran %v", ops)
	}
	if d := latest(t, h, id); d.Kind != "restart" || d.State != "succeeded" || d.Uploaded || d.FilesChanged != 0 {
		t.Fatalf("deployment: %+v", d)
	}
	if ev := h.Events("server.redeployed"); len(ev) != 1 || ev[0].Payload["kind"] != "restart" {
		t.Fatalf("events: %+v", ev)
	}
	if _, err := h.Mod.Deploy.Restart(bg, 9999, "admin"); err == nil {
		t.Error("restarted missing server")
	}
}

func TestUpdateImages(t *testing.T) {
	h, id := serverstest.NewActive(t)
	opsBefore := len(h.VPS.Ops())
	job, err := h.Mod.Deploy.UpdateImages(bg, id, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.Drain()
	h.MustJobState(job, jobs.Succeeded)
	ops := h.VPS.Ops()[opsBefore:]
	for _, want := range []remote.Op{remote.OpComposePull, remote.OpComposeUp, remote.OpComposeImages} {
		if !slices.Contains(ops, want) {
			t.Errorf("%s did not run: %v", want, ops)
		}
	}
	ev := h.Events("server.redeployed")
	if imgs, ok := ev[0].Payload["changed_images"].([]any); len(ev) != 1 || ev[0].Payload["kind"] != "images" || !ok || len(imgs) != 0 {
		t.Fatalf("events: %+v", ev)
	}
	if d := latest(t, h, id); d.Kind != "images" || d.State != "succeeded" {
		t.Fatalf("deployment: %+v", d)
	}

	h.VPS.NewImage("xray")
	job, err = h.Mod.Deploy.UpdateImages(bg, id, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.Drain()
	h.MustJobState(job, jobs.Succeeded)
	if imgs, _ := h.Events("server.redeployed")[0].Payload["changed_images"].([]any); len(imgs) != 1 || imgs[0] != "xray:latest" {
		t.Fatalf("changed images: %+v", h.Events("server.redeployed")[0].Payload)
	}
}

func TestReboot(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		h, id := serverstest.NewActive(t)
		h.VPS.RebootNeverReturns = true
		h.Mod.Deploy.RebootTimeout = 150 * time.Millisecond
		job, err := h.Mod.Deploy.Reboot(bg, id, "admin")
		if err != nil {
			t.Fatal(err)
		}
		h.Drain()
		j := h.MustJobState(job, jobs.Failed)
		if j.ErrorStep != "wait-ssh" || !strings.Contains(j.Error, "did not come back") || h.VPS.Reboots() != 1 || h.Server(id).State != "active" {
			t.Fatalf("job=%q/%q reboots=%d state=%s", j.Error, j.ErrorStep, h.VPS.Reboots(), h.Server(id).State)
		}
		if ev := h.Events("server.redeploy_failed"); len(ev) != 1 || ev[0].Payload["kind"] != "reboot" || ev[0].Payload["step"] != "wait-ssh" {
			t.Fatalf("events: %+v", ev)
		}
		if d := latest(t, h, id); d.Kind != "reboot" || d.State != "failed" {
			t.Fatalf("deployment: %+v", d)
		}
	})

	t.Run("waits for machine", func(t *testing.T) {
		h, id := serverstest.NewActive(t)
		h.VPS.RebootDowntime = 120 * time.Millisecond
		job, err := h.Mod.Deploy.Reboot(bg, id, "admin")
		if err != nil {
			t.Fatal(err)
		}
		h.Drain()
		h.MustJobState(job, jobs.Succeeded)
		if ev := h.Events("server.redeployed"); len(ev) != 1 || ev[0].Payload["kind"] != "reboot" || !strings.Contains(h.Log(job), "The server is back") {
			t.Fatalf("events=%+v log=%s", ev, h.Log(job))
		}
	})
}

func TestContainerLogs(t *testing.T) {
	h, id := serverstest.NewActive(t)
	services := h.VPS.Services()
	if len(services) < 2 {
		t.Fatalf("services: %v", services)
	}
	evBefore, depsBefore := h.Count(`SELECT count(*) FROM events`), len(deployments(t, h, id))
	job, err := h.Mod.Deploy.ContainerLogs(bg, id, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.Drain()
	h.MustJobState(job, jobs.Succeeded)
	log := h.Log(job)
	for name := range services {
		if n := strings.Count(log, name+"-1  | log line "); n != 200 {
			t.Errorf("%d lines of %s, want 200", n, name)
		}
	}
	if h.Count(`SELECT count(*) FROM events`) != evBefore || len(deployments(t, h, id)) != depsBefore {
		t.Error("container logs mutated events or deployments")
	}

	// Failed server with uploaded stack allows logs (but not Restart); without a stack refuses logs.
	hFail := serverstest.NewHarness(t, serverstest.StubProxy())
	hFail.StallSmoke(true)
	fID := hFail.Create(hFail.Form())
	hFail.Drain()
	job, err = hFail.Mod.Deploy.ContainerLogs(bg, fID, "admin")
	if err != nil {
		t.Fatalf("logs of failed server with stack: %v", err)
	}
	hFail.Drain()
	hFail.MustJobState(job, jobs.Succeeded)
	if _, err := hFail.Mod.Deploy.Restart(bg, fID, "admin"); !errors.Is(err, deploy.ErrNotActive) {
		t.Errorf("restart of failed server: %v", err)
	}

	hNoStack := serverstest.NewHarness(t, serverstest.StubProxy())
	hNoStack.VPS.PortsInUse[443] = "nginx (pid 812)"
	nID := hNoStack.Create(hNoStack.Form())
	hNoStack.Drain()
	if _, err := hNoStack.Mod.Deploy.ContainerLogs(bg, nID, "admin"); !errors.Is(err, deploy.ErrNotAllowed) {
		t.Errorf("logs without stack: %v", err)
	}
}
