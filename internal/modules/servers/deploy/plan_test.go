package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

var bg = context.Background()

const stack = "/opt/proxier/vless-xhttp/"

func addParam(key string, required bool, extra string) func(map[string][]byte) {
	req := "false"
	if required {
		req = "true"
	}
	return serverstest.ReplaceFile("manifest.yaml", "generated:",
		"  - key: "+key+"\n    label: "+key+"\n    type: string\n    required: "+req+"\n    sample: sample-value\n"+extra+"\ngenerated:")
}

func all(fs ...func(map[string][]byte)) func(map[string][]byte) {
	return func(files map[string][]byte) {
		for _, f := range fs {
			f(files)
		}
	}
}

func apply(t *testing.T, h *serverstest.Harness, id int64, target deploy.Target) int64 {
	t.Helper()
	plan, err := h.Mod.Deploy.Plan(bg, id, target)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	job, err := h.Mod.Deploy.Apply(bg, id, target, plan.Hash, "admin")
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	h.Drain()
	return job
}

func deployments(t *testing.T, h *serverstest.Harness, id int64) []store.Deployment {
	t.Helper()
	d, err := store.Deployments(bg, h.App.DB.R, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func latest(t *testing.T, h *serverstest.Harness, id int64) store.Deployment {
	t.Helper()
	d, ok, err := store.LatestDeployment(bg, h.App.DB.R, id)
	if err != nil || !ok {
		t.Fatalf("latest deployment: %v %v", ok, err)
	}
	return d
}

func watchOverlap(t *testing.T, h *serverstest.Harness, where string, args ...any) func() {
	t.Helper()
	done, finished := make(chan struct{}), make(chan struct{})
	var overlapped atomic.Bool
	go func() {
		defer close(finished)
		for {
			select {
			case <-done:
				return
			default:
			}
			var n int
			if err := h.App.DB.R.Get(&n, `SELECT count(*) FROM jobs WHERE state = 'running' AND `+where, args...); err == nil && n > 1 {
				overlapped.Store(true)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return func() {
		close(done)
		<-finished
		if overlapped.Load() {
			t.Errorf("two jobs matching %q ran at the same time", where)
		}
	}
}

func TestNothingToChange(t *testing.T) {
	h, id := serverstest.NewActive(t)
	plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{})
	if err != nil || !plan.Empty || len(plan.Files) != 0 || len(plan.Endpoints) != 0 || plan.FromVersion != 1 || plan.ToVersion != 1 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if _, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{}, plan.Hash, "admin"); !errors.Is(err, deploy.ErrNothingToChange) || h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) != 0 {
		t.Fatalf("apply without diff: %v", err)
	}
	if forced, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Force: true}); err != nil || forced.Empty || forced.UploadCount != 6 || len(forced.Files) != 0 {
		t.Fatalf("forced plan: %+v %v", forced, err)
	}
	h.MustJobState(apply(t, h, id, deploy.Target{Force: true}), jobs.Succeeded)
	if d := latest(t, h, id); d.Kind != "redeploy" || d.State != "succeeded" || !d.Uploaded || d.FilesChanged != 6 {
		t.Fatalf("deployment: %+v", d)
	}
	if evs := h.Events("server.redeployed"); len(evs) != 1 || evs[0].Payload["kind"] != "redeploy" || evs[0].Payload["files_changed"] != float64(6) {
		t.Fatalf("events: %+v", evs)
	}
}

func TestMissingParameterAskedFirst(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(addParam("log_level", true, ""), true)
	plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Version: v2})
	if err != nil || len(plan.MissingParams) != 1 || plan.MissingParams[0] != "log_level" || len(plan.ParamsAdded) != 1 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	_, err = h.Mod.Deploy.Apply(bg, id, deploy.Target{Version: v2}, plan.Hash, "admin")
	var fe deploy.FieldErrors
	if !errors.As(err, &fe) || fe["param.log_level"].Key != "servers.err.param_required" || h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) != 0 {
		t.Fatalf("apply: %v", err)
	}
	given := deploy.Target{Version: v2, Params: map[string]string{"log_level": "warn"}}
	if plan, err = h.Mod.Deploy.Plan(bg, id, given); err != nil || len(plan.MissingParams) != 0 {
		t.Fatalf("plan with value: %+v %v", plan, err)
	}
	h.MustJobState(apply(t, h, id, given), jobs.Succeeded)
	if s := h.Server(id); s.TemplateVersion != v2 || s.Params != `{"log_level":"warn"}` {
		t.Fatalf("server: v%d %s", s.TemplateVersion, s.Params)
	}
}

func TestPlanIgnoresDeploymentsWithoutFiles(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- two --></body>"), true)
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v2}), jobs.Succeeded)
	if _, err := h.Mod.Deploy.Restart(bg, id, "admin"); err != nil {
		t.Fatal(err)
	}
	h.Drain()
	if d := latest(t, h, id); d.Kind != "restart" || d.Uploaded || d.State != "succeeded" {
		t.Fatalf("latest: %+v", d)
	}
	if plan, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{}); err != nil || !plan.Empty || plan.FromVersion != v2 {
		t.Fatalf("plan after restart: %+v %v", plan, err)
	}
	v3 := h.PublishVersion(serverstest.ReplaceFile("site/index.html", "<!-- two -->", "<!-- three -->"), true)
	h.VPS.ComposeUpFails = "bad image"
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v3}), jobs.Failed)
	if target, err := h.Mod.Deploy.RollBack(bg, id); err != nil || target.Version != v2 || !target.Force {
		t.Fatalf("roll back target: %+v %v", target, err)
	}
}

func TestPlansAreMasked(t *testing.T) {
	h, id := serverstest.NewActive(t)
	const token = "tok-5f2a9c0d-secret-parameter"
	v2 := h.PublishVersion(all(
		addParam("api_token", true, "    secret: true\n"),
		serverstest.ReplaceFile("manifest.yaml", "  - { key: container_postfix, kind: hex, length: 4 }\n", "  - { key: container_postfix, kind: hex, length: 4 }\n  - { key: stats_token, kind: hex, length: 16 }\n"),
		serverstest.ReplaceFile(".env", "SERVER_DOMAIN=", "API_TOKEN={{ .Params.api_token }}\nSTATS_TOKEN={{ .Gen.stats_token }}\nSERVER_DOMAIN="),
		serverstest.ReplaceFile("xray-config.json", `"mode": "auto"`, `"mode": "stream-up"`),
	), true)
	values, _ := h.Generated(id)
	assertMasked := func(plan deploy.Plan, secrets ...string) {
		t.Helper()
		b, _ := json.Marshal(plan)
		text := string(b)
		for _, f := range plan.Files {
			text += "\n" + f.Diff
		}
		for _, s := range secrets {
			if s != "" && strings.Contains(text, s) {
				t.Errorf("plan leaked %q", s)
			}
		}
	}

	target := deploy.Target{Version: v2, Params: map[string]string{"api_token": token}}
	plan, err := h.Mod.Deploy.Plan(bg, id, target)
	if err != nil {
		t.Fatal(err)
	}
	assertMasked(plan, token, values["client_uuid"], values["xhttp_path"])
	var envDiff, xrayDiff string
	for _, f := range plan.Files {
		switch f.Path {
		case ".env":
			envDiff = f.Diff
		case "xray-config.json":
			xrayDiff = f.Diff
		}
	}
	if !strings.Contains(envDiff, "+API_TOKEN=•••api_token•••") || !strings.Contains(envDiff, "+STATS_TOKEN=•••stats_token•••") || !strings.Contains(xrayDiff, `"path": "•••xhttp_path•••"`) {
		t.Errorf("diffs: env=%s xray=%s", envDiff, xrayDiff)
	}

	h.MustJobState(apply(t, h, id, target), jobs.Succeeded)
	values, _ = h.Generated(id)
	plan, err = h.Mod.Deploy.Plan(bg, id, deploy.Target{Kind: deploy.KindParams, Params: map[string]string{"api_token": "tok-other-0000-secret-parameter"}})
	if err != nil {
		t.Fatal(err)
	}
	assertMasked(plan, token, "tok-other-0000-secret-parameter", values["client_uuid"], values["xhttp_path"], values["stats_token"])
	if len(plan.Files) != 1 || plan.Files[0].Path != ".env" || plan.Files[0].SecretOnly || len(plan.ParamsChanged) != 1 || plan.ParamsChanged[0] != "api_token" {
		t.Fatalf("plan: %+v", plan)
	}
	if d := plan.Files[0].Diff; !strings.Contains(d, "-API_TOKEN=•••api_token (old)•••") || !strings.Contains(d, "+API_TOKEN=•••api_token (new)•••") {
		t.Errorf("diff:\n%s", d)
	}

	oldUUID := values["client_uuid"]
	rotate(t, h, id)
	h.Drain()
	again, err := h.Mod.Deploy.Plan(bg, id, deploy.Target{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	assertMasked(again, oldUUID, values["xhttp_path"], token)
}

func TestMaskerUnit(t *testing.T) {
	s := deploy.Secrets{}
	s.Add("token", "abc")
	s.Add("long", "abcdef-123")
	s.Add("empty", "")
	if got := string(deploy.Mask(s).Apply([]byte("x=abcdef-123 y=abc z="))); got != "x=•••long••• y=•••token••• z=" {
		t.Errorf("masked: %q", got)
	}
	old, cur := deploy.Secrets{}, deploy.Secrets{}
	old.Add("k", "old-value")
	cur.Add("k", "new-value")
	if string(deploy.NewMasker(old, cur, "old").Apply([]byte("old-value"))) != "•••k (old)•••" ||
		string(deploy.NewMasker(cur, old, "new").Apply([]byte("new-value"))) != "•••k (new)•••" ||
		string(deploy.NewMasker(cur, cur, "new").Apply([]byte("new-value"))) != "•••k•••" {
		t.Error("side tagging mismatch")
	}
}

func TestRetirementSetupSeesAddressesAndClients(t *testing.T) {
	h, id := serverstest.NewActive(t)
	v2 := h.PublishVersion(all(
		serverstest.ReplaceFile("manifest.yaml", `    host: "{{ .Server.ProxyHostname }}"`, "    address: 1\n    host: \"{{ .Address.Hostname }}\""),
		serverstest.ReplaceFile("manifest.yaml", "    - compose-down: { volumes: true }",
			"    - run: \"echo addrs={{ range .Addresses }}{{ .IP }},{{ end }} clients={{ range .Clients }}{{ .Name }},{{ end }}\"\n    - compose-down: { volumes: true }"),
	), true)
	h.MustJobState(apply(t, h, id, deploy.Target{Version: v2}), jobs.Succeeded)
	if err := h.Mod.Deploy.AddAddress(bg, id, "203.0.113.77", "alt.example.com", "admin"); err != nil {
		t.Fatal(err)
	}
	setup, err := h.Mod.Deploy.RetirementSetup(bg, id)
	if err != nil {
		t.Fatal(err)
	}
	var cmd string
	for _, s := range setup.Uninstall {
		if s.Kind == "run" {
			cmd, _ = s.Args["run"].(string)
		}
	}
	if want := "addrs=" + h.Server(id).IP + ",203.0.113.77, clients=shared,"; !strings.Contains(cmd, want) {
		t.Errorf("uninstall %q, want %q", cmd, want)
	}
}
