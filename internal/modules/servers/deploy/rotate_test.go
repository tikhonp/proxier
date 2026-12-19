package deploy_test

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

func credentials(t *testing.T, h *serverstest.Harness, id int64) endpoint.Endpoint {
	t.Helper()
	se, ok, err := h.Mod.EndpointCatalog().Server(bg, id)
	if err != nil || !ok || len(se.Endpoints) == 0 {
		t.Fatalf("catalog: %v %v", ok, err)
	}
	return se.Endpoints[0]
}

func rotate(t *testing.T, h *serverstest.Harness, id int64) int64 {
	t.Helper()
	job, err := h.Mod.Deploy.Rotate(bg, id, "admin")
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	return job
}

func TestRotateChangesCredentials(t *testing.T) {
	// Real XHTTP traffic: in-process server accepts one UUID and path at a time.
	h := serverstest.NewHarness(t)
	id := h.Provisioned()
	old := credentials(t, h, id)

	job := rotate(t, h, id)
	h.Drain()
	h.MustJobState(job, jobs.Succeeded)
	fresh := credentials(t, h, id)
	if fresh.Credential == old.Credential || fresh.Params["path"] == old.Params["path"] {
		t.Fatalf("credentials unchanged: %+v → %+v", old, fresh)
	}
	opts := proxy.Options{
		URL: h.Proxy.ObjectURL(), Stall: 400 * time.Millisecond, Timeout: 4 * time.Second, PinCert: h.Proxy.CertSHA256,
		Resolve: map[string]string{net.JoinHostPort(old.Host, strconv.Itoa(old.Port)): net.JoinHostPort("127.0.0.1", strconv.Itoa(h.Proxy.Port))},
	}
	if proxy.Test(bg, old, opts).OK {
		t.Error("old URI still passes")
	}
	if res := proxy.Test(bg, fresh, opts); !res.OK {
		t.Errorf("new URI failed: %s %s", res.Class, res.Error)
	}
	if len(h.Events("server.credentials_rotated")) != 1 {
		t.Fatal("missing credentials_rotated event")
	}
	if b, _ := h.VPS.File(stack + "xray-config.json"); !strings.Contains(string(b), fresh.Credential) || strings.Contains(string(b), old.Credential) {
		t.Error("xray config does not hold new UUID only")
	}
	if d := latest(t, h, id); d.Kind != "rotate" || d.State != "succeeded" || !d.Uploaded {
		t.Errorf("deployment: %+v", d)
	}
	if log := h.Log(job); strings.Contains(log, fresh.Credential) || strings.Contains(log, old.Credential) {
		t.Error("credential leaked into log")
	}
}

func TestRotationVisibleOnlyAfterCommit(t *testing.T) {
	h, id := serverstest.NewActive(t)
	old := credentials(t, h, id)
	reached, release := h.VPS.Hold(remote.OpComposeUp)
	job := rotate(t, h, id)
	<-reached
	_, pending := h.Generated(id)
	during := credentials(t, h, id)
	if len(pending) != 2 || during.Credential != old.Credential || during.Params["path"] != old.Params["path"] {
		t.Fatalf("pending=%v during=%+v old=%+v", pending, during, old)
	}
	release()
	h.Drain()
	h.MustJobState(job, jobs.Succeeded)
	after := credentials(t, h, id)
	if _, left := h.Generated(id); after.Credential != pending["client_uuid"] || after.Params["path"] != pending["xhttp_path"] || len(left) != 0 {
		t.Fatalf("after=%+v pending=%v left=%v", after, pending, left)
	}
}

func TestRotationFailureRestore(t *testing.T) {
	for _, c := range []struct {
		name      string
		setup     func(*serverstest.Harness, endpoint.Endpoint)
		wantStep  string
		restored  bool
		wantLog   string
		checkMore func(*testing.T, *serverstest.Harness, int64, string)
	}{
		{
			name: "upload failure restores",
			setup: func(h *serverstest.Harness, _ endpoint.Endpoint) {
				h.VPS.Fail(remote.OpPrepareDirs, "mkdir: No space left on device", 1)
			},
			wantStep: "upload-files", restored: true, wantLog: "The old files are back",
			checkMore: func(t *testing.T, h *serverstest.Harness, id int64, before string) {
				if after, _ := h.VPS.File(stack + "xray-config.json"); string(after) != before {
					t.Error("old files not restored")
				}
				if ds := deployments(t, h, id); ds[0].Kind != "restore" || ds[0].State != "succeeded" || !ds[0].Uploaded || ds[1].Kind != "rotate" || ds[1].State != "failed" {
					t.Errorf("deployments: %+v", ds)
				}
			},
		},
		{
			name: "proxy failure restores",
			setup: func(h *serverstest.Harness, old endpoint.Endpoint) {
				h.ProxyAccepts(func(e endpoint.Endpoint) bool { return e.Credential == old.Credential })
			},
			wantStep: "proxy-test", restored: true, wantLog: "The old files are back",
			checkMore: func(t *testing.T, h *serverstest.Harness, id int64, before string) {
				if after, _ := h.VPS.File(stack + "xray-config.json"); string(after) != before {
					t.Error("old files not restored")
				}
				ups := 0
				for _, op := range h.VPS.Ops() {
					if op == remote.OpComposeUp {
						ups++
					}
				}
				if ups < 3 || !h.Mod.Provision.ProxyTest(bg, credentials(t, h, id), proxy.Options{}).OK {
					t.Fatalf("restore compose-up=%d or old proxy failed", ups)
				}
			},
		},
		{
			name: "unrestorable says so",
			setup: func(h *serverstest.Harness, _ endpoint.Endpoint) {
				h.VPS.Fail(remote.OpPrepareDirs, "mkdir: Read-only file system", -1)
			},
			wantStep: "upload-files", restored: false, wantLog: "The restore failed too",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, id := serverstest.NewActive(t)
			old := credentials(t, h, id)
			before, _ := h.VPS.File(stack + "xray-config.json")
			c.setup(h, old)
			job := rotate(t, h, id)
			h.Drain()
			j := h.MustJobState(job, jobs.Failed)
			if j.ErrorStep != c.wantStep {
				t.Fatalf("failed at %q, want %q", j.ErrorStep, c.wantStep)
			}
			if now := credentials(t, h, id); now.Credential != old.Credential || now.Params["path"] != old.Params["path"] || h.Server(id).State != "active" {
				t.Fatalf("served=%+v state=%s", now, h.Server(id).State)
			}
			if v, pending := h.Generated(id); len(pending) != 0 || v["client_uuid"] != old.Credential {
				t.Errorf("values=%v pending=%v", v, pending)
			}
			if ev := h.Events("server.redeploy_failed"); len(ev) != 1 || ev[0].Payload["kind"] != "rotate" || ev[0].Payload["step"] != c.wantStep || ev[0].Payload["restored"] != c.restored {
				t.Fatalf("events: %+v", ev)
			}
			if len(h.Events("server.credentials_rotated")) != 0 || !strings.Contains(h.Log(job), c.wantLog) {
				t.Fatalf("log:\n%s", h.Log(job))
			}
			if c.checkMore != nil {
				c.checkMore(t, h, id, string(before))
			}
		})
	}
}

func TestOnlyRotatableValuesChange(t *testing.T) {
	h, id := serverstest.NewActive(t)
	before, _ := h.Generated(id)
	envBefore, _ := h.VPS.File(stack + ".env")
	rotate(t, h, id)
	h.Drain()
	after, _ := h.Generated(id)
	if after["client_uuid"] == before["client_uuid"] || after["xhttp_path"] == before["xhttp_path"] || after["container_postfix"] != before["container_postfix"] {
		t.Fatalf("before=%v after=%v", before, after)
	}
	rows, _ := store.GeneratedValues(bg, h.App.DB.R, id)
	for _, r := range rows {
		if (!r.RotatedAt.IsZero()) != (r.Key != "container_postfix") {
			t.Errorf("%s: rotated_at=%v", r.Key, r.RotatedAt)
		}
	}
	if envAfter, _ := h.VPS.File(stack + ".env"); !strings.Contains(string(envAfter), "CONTAINER_POSTFIX="+before["container_postfix"]) || string(envAfter) == string(envBefore) {
		t.Errorf(".env: %q", envAfter)
	}
	if keys, _ := h.Events("server.credentials_rotated")[0].Payload["keys"].([]any); len(keys) != 2 || keys[0] != "client_uuid" || keys[1] != "xhttp_path" {
		t.Errorf("keys: %v", keys)
	}
}

func TestRotationResumesWithSamePending(t *testing.T) {
	h, id := serverstest.NewActive(t)
	orig := h.Mod.Provision.ProxyTest
	var calls atomic.Int32
	reached := make(chan struct{})
	h.Mod.Provision.ProxyTest = func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result {
		if calls.Add(1) == 1 {
			close(reached)
			<-ctx.Done()
			return proxy.Result{Class: proxy.Timeout, Error: "cancelled"}
		}
		return orig(ctx, e, o)
	}
	job := rotate(t, h, id)
	<-reached
	queued := rotate(t, h, id)
	h.StopJobs()
	h.MustJobState(job, jobs.Interrupted)
	_, pending := h.Generated(id)
	if len(pending) != 2 {
		t.Fatalf("pending: %v", pending)
	}
	uploading, release := h.VPS.Hold(remote.OpComposeUp)
	defer release()
	h.StartJobs()
	h.WaitFor("queued rotation", func() bool {
		select {
		case <-uploading:
			return true
		default:
			j, _ := h.App.Jobs.Job(bg, queued)
			return j.State == jobs.Failed
		}
	})
	h.MustJobState(job, jobs.Succeeded)
	if values, _ := h.Generated(id); values["client_uuid"] != pending["client_uuid"] || values["xhttp_path"] != pending["xhttp_path"] {
		t.Fatal("queued rotation replaced interrupted rotation's pending values")
	}
	release()
	h.Drain()
	h.MustJobState(queued, jobs.Succeeded)
	if _, left := h.Generated(id); len(left) != 0 || len(h.Events("server.credentials_rotated")) != 2 {
		t.Fatalf("left=%v events=%d", left, len(h.Events("server.credentials_rotated")))
	}
}

func TestCancelledRotationIsRestored(t *testing.T) {
	h, id := serverstest.NewActive(t)
	old := credentials(t, h, id)
	before, _ := h.VPS.File(stack + "xray-config.json")
	reached, release := h.VPS.Hold(remote.OpComposeUp)
	job := rotate(t, h, id)
	<-reached
	if b, _ := h.VPS.File(stack + "xray-config.json"); string(b) == string(before) {
		t.Fatal("rotation did not upload yet")
	}
	_ = h.App.Jobs.Cancel(bg, job, "admin")
	release()
	h.Drain()
	h.MustJobState(job, jobs.Cancelled)

	restore := h.LastJob(deploy.JobRestore)
	if restore == 0 {
		t.Fatal("no restore job")
	}
	h.MustJobState(restore, jobs.Succeeded)
	if !strings.Contains(h.Log(job), "restore queued as job #"+strconv.FormatInt(restore, 10)) {
		t.Errorf("log:\n%s", h.Log(job))
	}
	if after, _ := h.VPS.File(stack + "xray-config.json"); string(after) != string(before) {
		t.Error("old files not restored")
	}
	if _, pending := h.Generated(id); len(pending) != 0 || credentials(t, h, id).Credential != old.Credential {
		t.Fatal("pending or served credentials wrong")
	}
	if ev := h.Events("server.redeploy_failed"); len(ev) != 1 || ev[0].Payload["cancelled"] != true || ev[0].Payload["kind"] != "rotate" {
		t.Fatalf("failed events: %+v", ev)
	}
	if rd := h.Events("server.redeployed"); len(rd) != 1 || rd[0].Payload["kind"] != "restore" {
		t.Errorf("restore events: %+v", rd)
	}
	if ds := deployments(t, h, id); ds[0].Kind != "restore" || ds[0].State != "succeeded" || ds[1].Kind != "rotate" || ds[1].State != "failed" || ds[1].Error != "cancelled" {
		t.Errorf("deployments: %+v", ds)
	}
}

func TestRotationRequest(t *testing.T) {
	h, id := serverstest.NewActive(t)
	before := h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobRotate)
	req, err := h.Mod.Deploy.RotationRequest(bg, id, "event:7")
	if err != nil || req.Type != deploy.JobRotate || req.ResourceKey != "server:"+strconv.FormatInt(id, 10) || req.CreatedBy != "event:7" {
		t.Fatalf("request: %+v %v", req, err)
	}
	if h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobRotate) != before {
		t.Error("RotationRequest enqueued a job")
	}
	if _, err := h.Mod.Rotator().RotationRequest(bg, id, "admin"); err != nil {
		t.Errorf("port: %v", err)
	}
	if _, err := h.Mod.Rotator().RotationRequest(bg, 9999, "admin"); err != servers.ErrNotActive {
		t.Errorf("missing server: %v", err)
	}
	_, _ = h.App.DB.W.Exec(`UPDATE servers_servers SET retire_job_id = 1 WHERE id = ?`, id)
	if _, err := h.Mod.Deploy.RotationRequest(bg, id, "admin"); err != deploy.ErrNotActive {
		t.Errorf("retiring: %v", err)
	}
	_, _ = h.App.DB.W.Exec(`UPDATE servers_servers SET retire_job_id = NULL, state = 'failed', health = NULL WHERE id = ?`, id)
	if _, err := h.Mod.Deploy.RotationRequest(bg, id, "admin"); err != deploy.ErrNotActive {
		t.Errorf("failed: %v", err)
	}

	h2 := serverstest.NewHarness(t, serverstest.StubProxy())
	h2.PublishVersion(func(files map[string][]byte) {
		files["manifest.yaml"] = []byte(strings.ReplaceAll(string(files["manifest.yaml"]), "rotate: true", "rotate: false"))
	}, true)
	id2 := h2.Provisioned()
	if _, err := h2.Mod.Deploy.RotationRequest(bg, id2, "admin"); err != deploy.ErrNothingToRotate {
		t.Errorf("RotationRequest without rotatable values: %v", err)
	}
	if _, err := h2.Mod.Deploy.Rotate(bg, id2, "admin"); err != deploy.ErrNothingToRotate {
		t.Errorf("Rotate without rotatable values: %v", err)
	}
}
