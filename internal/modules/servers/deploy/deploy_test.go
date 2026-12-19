package deploy_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

func TestUpgradeOneFile(t *testing.T) {
	h, id := serverstest.NewActive(t)
	before, _, _ := h.Mod.EndpointCatalog().Server(bg, id)
	h.VPS.PutFile(stack+".env", []byte("TAMPERED=1\n"))
	v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)

	plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Version: v2})
	if err != nil || len(plan.Files) != 1 || plan.Files[0].Path != "site/index.html" || plan.Files[0].Change != "changed" ||
		plan.UploadCount != 1 || len(plan.Endpoints) != 0 || plan.Kind != "upgrade" || plan.FromVersion != 1 || plan.ToVersion != v2 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	opsBefore := len(h.VPS.Ops())
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v2}), jobs.Succeeded)

	if b, _ := h.VPS.File(stack + "site/index.html"); !strings.Contains(string(b), "<!-- v2 -->") {
		t.Error("changed file not uploaded")
	}
	if b, _ := h.VPS.File(stack + ".env"); string(b) != "TAMPERED=1\n" {
		t.Errorf("unchanged file overwritten: %q", b)
	}
	if !slices.Contains(h.VPS.Ops()[opsBefore:], remote.OpComposeUp) || h.Server(id).TemplateVersion != v2 {
		t.Fatal("compose up or version update missing")
	}
	after, _, _ := h.Mod.EndpointCatalog().Server(bg, id)
	if len(after.Endpoints) != 1 || after.Endpoints[0].Credential != before.Endpoints[0].Credential || after.Endpoints[0].Params["path"] != before.Endpoints[0].Params["path"] {
		t.Errorf("URI changed: %+v → %+v", before.Endpoints, after.Endpoints)
	}
	if d := latest(t, h, id); d.Kind != "upgrade" || d.TemplateVersion != v2 || d.FilesChanged != 1 || !d.Uploaded || d.State != "succeeded" {
		t.Errorf("deployment: %+v", d)
	}
	if ev := h.Events("server.redeployed"); len(ev) != 1 || ev[0].Payload["from_version"] != float64(1) || ev[0].Payload["to_version"] != float64(v2) || ev[0].Payload["kind"] != "upgrade" {
		t.Errorf("events: %+v", ev)
	}
}

func TestUpgradeCreatesGeneratedValue(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(all(
		serverstest.ReplaceFile("manifest.yaml", "  - { key: container_postfix, kind: hex, length: 4 }\n", "  - { key: container_postfix, kind: hex, length: 4 }\n  - { key: stats_token, kind: hex, length: 16 }\n"),
		serverstest.ReplaceFile(".env", "SERVER_DOMAIN=", "STATS_TOKEN={{ .Gen.stats_token }}\nSERVER_DOMAIN="),
	), true)
	if plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Version: v2}); err != nil || len(plan.NewGenerated) != 1 || plan.NewGenerated[0] != "stats_token" {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if vals, _ := h.Generated(id); len(vals) != 3 {
		t.Fatalf("plan persisted generated values: %v", vals)
	}
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v2}), jobs.Succeeded)
	values, _ := h.Generated(id)
	if len(values) != 4 || len(values["stats_token"]) != 16 {
		t.Fatalf("generated: %v", values)
	}
	if b, _ := h.VPS.File(stack + ".env"); !strings.Contains(string(b), "STATS_TOKEN="+values["stats_token"]) {
		t.Errorf(".env: %q", b)
	}
	if strings.Contains(h.Log(h.LastJob(deploy.JobDeploy)), values["stats_token"]) {
		t.Error("new value leaked into log")
	}
}

func TestUpgradeRemovesOldFile(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(all(
		serverstest.ReplaceFile("manifest.yaml", "  - { path: site/index.html }\n", "  - { path: site/index.html }\n  - { path: site/extra.css }\n"),
		func(files map[string][]byte) { files["site/extra.css"] = []byte("body{}\n") },
	), true)
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v2}), jobs.Succeeded)
	if _, ok := h.VPS.File(stack + "site/extra.css"); !ok {
		t.Fatal("v2 did not deploy extra.css")
	}
	h.VPS.PutFile(stack+"certbot/conf/live/x/fullchain.pem", []byte("cert"))

	v3 := h.PublishVersion(all(
		serverstest.ReplaceFile("manifest.yaml", "  - { path: site/extra.css }\n", ""),
		func(files map[string][]byte) { delete(files, "site/extra.css") },
	), true)
	if plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Version: v3}); err != nil || len(plan.Files) != 1 || plan.Files[0].Path != "site/extra.css" || plan.Files[0].Change != "removed" || plan.UploadCount != 0 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v3}), jobs.Succeeded)
	if _, ok := h.VPS.File(stack + "site/extra.css"); ok {
		t.Error("removed file still on server")
	}
	if b, ok := h.VPS.File(stack + "certbot/conf/live/x/fullchain.pem"); !ok || string(b) != "cert" {
		t.Error("runtime data touched")
	}
}

func TestDroppedEndpointDisappears(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(serverstest.ReplaceFile("manifest.yaml", "key: main ", "key: alt  "), true)
	plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Version: v2})
	if err != nil || len(plan.Warnings) != 1 || plan.Warnings[0].Key != "servers.plan.warn.endpoint_removed" || plan.Warnings[0].Args["key"] != "main" {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v2}), jobs.Succeeded)
	if se, ok, err := h.Mod.EndpointCatalog().Server(bg, id); err != nil || !ok || len(se.Endpoints) != 1 || se.Endpoints[0].Key != "alt" {
		t.Fatalf("catalog: %+v %v %v", se, ok, err)
	}
}

func TestConnectFailureLeavesServerUntouched(t *testing.T) {
	for _, c := range []struct {
		name    string
		breakFn func(*serverstest.Harness)
		target  func(*serverstest.Harness) deploy.Target
		wantErr string
		kind    string
	}{
		{
			name:    "unreachable",
			breakFn: func(h *serverstest.Harness) { h.VPS.Close() },
			target: func(h *serverstest.Harness) deploy.Target {
				return deploy.Target{Version: h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)}
			},
			kind: "upgrade",
		},
		{
			name:    "host key changed",
			breakFn: func(h *serverstest.Harness) { h.VPS.RotateHostKey() },
			target:  func(*serverstest.Harness) deploy.Target { return deploy.Target{Force: true} },
			wantErr: "host key changed",
			kind:    "redeploy",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, id := serverstest.NewActive(t)
			h.VPS.PutFile(stack+"site/index.html", []byte("untouched"))
			target := c.target(h)
			c.breakFn(h)
			j := h.MustJobState(apply(t, h, id, target), jobs.Failed)
			if j.ErrorStep != "connect" || !strings.Contains(j.Error, c.wantErr) {
				t.Fatalf("job: %q at %q", j.Error, j.ErrorStep)
			}
			if b, _ := h.VPS.File(stack + "site/index.html"); string(b) != "untouched" {
				t.Error("files changed")
			}
			if srv := h.Server(id); srv.State != "active" || srv.TemplateVersion != 1 {
				t.Fatalf("server: %s v%d", srv.State, srv.TemplateVersion)
			}
			if ev := h.Events("server.redeploy_failed"); len(ev) != 1 || ev[0].Payload["step"] != "connect" || ev[0].Payload["kind"] != c.kind {
				t.Fatalf("events: %+v", ev)
			}
			if _, err := h.Mod.Deploy.RollBack(bg, id); err == nil {
				t.Error("roll back offered without upload")
			}
			if ds := deployments(t, h, id); len(ds) != 1 || ds[0].Kind != "provision" {
				t.Errorf("deployments: %+v", ds)
			}
		})
	}
}

func TestComposeFailureOffersRollBack(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)
	h.VPS.ComposeUpFails = "pull access denied for no-such-image"
	j := h.MustJobState(apply(t, h, id, deploy.Target{Version: v2}), jobs.Failed)
	if j.ErrorStep != "redeploy" || !strings.Contains(j.Error, "pull access denied") {
		t.Fatalf("job: %s at %s", j.Error, j.ErrorStep)
	}
	if srv := h.Server(id); srv.State != "active" || srv.TemplateVersion != 1 {
		t.Fatalf("server: %s v%d", srv.State, srv.TemplateVersion)
	}
	if d := latest(t, h, id); d.State != "failed" || !d.Uploaded || d.TemplateVersion != v2 {
		t.Fatalf("deployment: %+v", d)
	}
	if ev := h.Events("server.redeploy_failed"); len(ev) != 1 || ev[0].Payload["step"] != "redeploy" || ev[0].Payload["cancelled"] != nil {
		t.Fatalf("events: %+v", ev)
	}
	target, err := h.Mod.Deploy.RollBack(bg, id)
	if err != nil || target.Version != 1 || !target.Force || target.Kind != "redeploy" {
		t.Fatalf("roll back target: %+v %v", target, err)
	}
	if plan, err := h.Mod.Deploy.Plan(bg, id, target); err != nil || plan.ToVersion != 1 || plan.Empty || plan.UploadCount != 6 {
		t.Fatalf("roll back plan: %+v %v", plan, err)
	}
	h.VPS.ComposeUpFails = ""
	h.MustJobState(apply(t, h, id, target), jobs.Succeeded)
	if b, _ := h.VPS.File(stack + "site/index.html"); strings.Contains(string(b), "<!-- v2 -->") {
		t.Error("failed version still on server")
	}
	if _, err := h.Mod.Deploy.RollBack(bg, id); err == nil {
		t.Error("roll back offered after good deployment")
	}
}

func TestPerServerSerialization(t *testing.T) {
	for _, c := range []struct {
		name     string
		enqueue  func(*serverstest.Harness, int64) (int64, error)
		wantKind string
	}{
		{"restart", func(h *serverstest.Harness, id int64) (int64, error) { return h.Mod.Deploy.Restart(bg, id, "admin") }, "restart"},
		{"rotate", func(h *serverstest.Harness, id int64) (int64, error) { return h.Mod.Deploy.Rotate(bg, id, "admin") }, "rotate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, id := serverstest.NewActive(t)
			defer watchOverlap(t, h, "resource_key = ?", "server:"+strconv.FormatInt(id, 10))()
			reached, release := h.VPS.Hold(remote.OpComposeUp)
			first, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{Force: true}, "", "admin")
			if err != nil {
				t.Fatal(err)
			}
			<-reached
			second, err := c.enqueue(h, id)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
			if j, _ := h.App.Jobs.Job(bg, second); j.State != jobs.Queued {
				t.Fatalf("second job is %s while first runs", j.State)
			}
			release()
			h.Drain()
			h.MustJobState(first, jobs.Succeeded)
			h.MustJobState(second, jobs.Succeeded)
			if ds := deployments(t, h, id); ds[0].Kind != c.wantKind || ds[1].Kind != "redeploy" {
				t.Errorf("deployments: %+v", ds)
			}
		})
	}
}

func TestPlanIsRecomputed(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)
	plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Version: v2})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.App.DB.W.Exec(`UPDATE servers_servers SET params = '{"letsencrypt_email":"ops@example.com"}' WHERE id = ?`, id)
	job, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{Version: v2}, plan.Hash, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.Drain()
	h.MustJobState(job, jobs.Succeeded)
	if !strings.Contains(h.Log(job), "The plan was recomputed") {
		t.Errorf("log missing recomputed warning:\n%s", h.Log(job))
	}
	if b, _ := h.VPS.File(stack + "issue-cert.sh"); !strings.Contains(string(b), "ops@example.com") {
		t.Error("new difference not applied")
	}
	plan, _ = h.Mod.Deploy.Plan(bg, id, deploy.Target{Force: true})
	job, _ = h.Mod.Deploy.Apply(bg, id, deploy.Target{Force: true}, plan.Hash, "admin")
	h.Drain()
	if strings.Contains(h.Log(job), "recomputed") {
		t.Errorf("false alarm:\n%s", h.Log(job))
	}
}

func TestRedeployUsesOnlyProxiersKey(t *testing.T) {
	h, id := serverstest.NewActive(t)
	h.VPS.SetRootPassword("a-different-password")
	seen := len(h.VPS.Commands())
	job := apply(t, h, id, deploy.Target{Force: true})
	h.MustJobState(job, jobs.Succeeded)
	for _, c := range h.VPS.Commands()[seen:] {
		if strings.HasPrefix(c, "root:") {
			t.Errorf("ran as root: %s", c)
		}
	}
	if len(h.JobSecrets(job)) != 0 {
		t.Errorf("job holds secrets: %v", h.JobSecrets(job))
	}
}

func TestParamsChangeOnlyOnSuccess(t *testing.T) {
	h, id := serverstest.NewActive(t)
	target := deploy.Target{Kind: deploy.KindParams, Params: map[string]string{"letsencrypt_email": "ops@example.com"}}
	if plan, err := h.Mod.Deploy.Plan(bg, id, target); err != nil || len(plan.ParamsAdded) != 0 || len(plan.ParamsChanged) != 1 || plan.ParamsChanged[0] != "letsencrypt_email" || plan.Empty {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	h.VPS.ComposeUpFails = "port is already allocated"
	h.MustJobState(apply(t, h, id, target), jobs.Failed)
	if h.Server(id).Params != "{}" {
		t.Fatalf("failed change stored %s", h.Server(id).Params)
	}
	h.VPS.ComposeUpFails = ""
	h.MustJobState(apply(t, h, id, target), jobs.Succeeded)
	if srv := h.Server(id); srv.Params != `{"letsencrypt_email":"ops@example.com"}` || latest(t, h, id).Kind != "params" {
		t.Fatalf("after success: %s", srv.Params)
	}
}

func TestCancelledDeployFailsDeployment(t *testing.T) {
	h, id := serverstest.NewActive(t)
	reached, release := h.VPS.Hold(remote.OpComposeUp)
	job, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{Force: true}, "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	<-reached
	if err := h.App.Jobs.Cancel(bg, job, "admin"); err != nil {
		t.Fatal(err)
	}
	release()
	h.Drain()
	h.MustJobState(job, jobs.Cancelled)
	if d := latest(t, h, id); d.State != "failed" || d.Error != "cancelled" || h.Server(id).State != "active" {
		t.Fatalf("deployment=%+v state=%s", d, h.Server(id).State)
	}
	ev := h.Events("server.redeploy_failed")
	if len(ev) != 1 || ev[0].Payload["cancelled"] != true || ev[0].Payload["error"] != "cancelled" {
		t.Fatalf("events: %+v", ev)
	}
	for _, typ := range servers.Events {
		if typ.Name == "server.redeploy_failed" && typ.NotifyIf(ev[0].Payload) {
			t.Error("cancelled deploy would notify")
		}
	}
}

func TestRetryUploadedUpgrade(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)
	h.VPS.ComposeUpFails = "image download timed out"
	first := apply(t, h, id, deploy.Target{Version: v2})
	h.MustJobState(first, jobs.Failed)
	uploaded := latest(t, h, id)

	retry := func(job int64, want jobs.State) int64 {
		t.Helper()
		next, err := h.App.Jobs.Retry(bg, job, "admin")
		if err != nil {
			t.Fatal(err)
		}
		h.Drain()
		h.MustJobState(next, want)
		return next
	}
	h.VPS.ComposeUpFails = "another timeout"
	second := retry(first, jobs.Failed)
	if d := latest(t, h, id); d.ID != uploaded.ID || d.JobID.Int64 != second || d.State != "failed" || !strings.Contains(d.Error, "another timeout") {
		t.Fatalf("failed retry: %+v", d)
	}
	h.VPS.ComposeUpFails = ""
	last := retry(second, jobs.Succeeded)
	if d, ok, err := store.CurrentDeployment(bg, h.App.DB.R, id); err != nil || !ok || d.ID != uploaded.ID || d.JobID.Int64 != last || d.Error != "" || h.Server(id).TemplateVersion != v2 {
		t.Fatalf("current: %+v %v", d, err)
	}
	if ev := h.Events("server.redeployed"); len(ev) != 1 || ev[0].Payload["files_changed"] != float64(1) {
		t.Fatalf("events: %+v", ev)
	}
	// Stale retry after v3 must not touch the newer stack.
	v3 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v3 --></body>"), true)
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v3}), jobs.Succeeded)
	before := len(h.VPS.Commands())
	retry(first, jobs.Failed)
	if len(h.VPS.Commands()) != before || h.Server(id).TemplateVersion != v3 || latest(t, h, id).State != "succeeded" {
		t.Fatal("stale retry touched newer stack")
	}
}

func TestRetryQueueAndInterruptEdgeCases(t *testing.T) {
	t.Run("cancel queued retry during running retry", func(t *testing.T) {
		h, id := serverstest.NewActive(t)
		v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)
		h.VPS.ComposeUpFails = "timeout"
		first := apply(t, h, id, deploy.Target{Version: v2})
		h.MustJobState(first, jobs.Failed)
		h.VPS.ComposeUpFails = ""
		reached, release := h.VPS.Hold(remote.OpComposeUp)
		defer release()
		running, _ := h.App.Jobs.Retry(bg, first, "admin")
		<-reached
		queued, _ := h.App.Jobs.Retry(bg, first, "admin")
		_ = h.App.Jobs.Cancel(bg, queued, "admin")
		release()
		h.Drain()
		h.MustJobState(queued, jobs.Cancelled)
		h.MustJobState(running, jobs.Succeeded)
		if h.Server(id).TemplateVersion != v2 {
			t.Fatal("cancelling queued retry closed running deployment")
		}
	})

	t.Run("retry after queued retry cancelled", func(t *testing.T) {
		h, id := serverstest.NewActive(t)
		v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)
		h.VPS.ComposeUpFails = "timeout"
		first := apply(t, h, id, deploy.Target{Version: v2})
		h.MustJobState(first, jobs.Failed)
		h.StopJobs()
		queued, _ := h.App.Jobs.Retry(bg, first, "admin")
		_ = h.App.Jobs.Cancel(bg, queued, "admin")
		retried, _ := h.App.Jobs.Retry(bg, queued, "admin")
		h.VPS.ComposeUpFails = ""
		h.StartJobs()
		h.Drain()
		h.MustJobState(retried, jobs.Succeeded)
		if h.Server(id).TemplateVersion != v2 || latest(t, h, id).JobID.Int64 != retried {
			t.Fatal("retry did not record uploaded version")
		}
	})

	t.Run("interrupted upgrade resumes before queued upgrade", func(t *testing.T) {
		h, id := serverstest.NewActive(t)
		v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>"), true)
		v3 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v3 --></body>"), true)
		reached, release := h.VPS.Hold(remote.OpComposeUp)
		defer release()
		first, _ := h.Mod.Deploy.Apply(bg, id, deploy.Target{Version: v2}, "", "admin")
		<-reached
		second, _ := h.Mod.Deploy.Apply(bg, id, deploy.Target{Version: v3}, "", "admin")
		h.StopJobs()
		release()
		h.MustJobState(first, jobs.Interrupted)
		h.StartJobs()
		h.Drain()
		h.MustJobState(first, jobs.Succeeded)
		h.MustJobState(second, jobs.Succeeded)
		if ds := deployments(t, h, id); len(ds) != 3 || ds[1].JobID.Int64 != first || ds[1].TemplateVersion != v2 ||
			ds[0].JobID.Int64 != second || ds[0].TemplateVersion != v3 || h.Server(id).TemplateVersion != v3 {
			t.Fatal("jobs did not record separate upgrades in order")
		}
	})
}
