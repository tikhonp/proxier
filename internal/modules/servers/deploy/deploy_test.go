package deploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

var bg = context.Background()

const stack = "/opt/proxier/vless-xhttp/"

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
func wantEvent(t *testing.T, h *serverstest.Harness, typ string, count int, fields map[string]any) {
	t.Helper()
	ev := h.Events(typ)
	ok(t, len(ev) == count, "%s events: got %d, want %d (%+v)", typ, len(ev), count, ev)
	if count == 0 {
		return
	}
	for k, want := range fields {
		if w, isInt := want.(int); isInt {
			want = float64(w)
		}
		ok(t, ev[0].Payload[k] == want, "%s[%s]=%#v, want %#v", typ, k, ev[0].Payload[k], want)
	}
}
func addParam(key string, required bool, extra string) func(map[string][]byte) {
	return serverstest.ReplaceFile("manifest.yaml", "generated:",
		fmt.Sprintf("  - key: %s\n    label: %s\n    type: string\n    required: %t\n    sample: sample-value\n%s\ngenerated:", key, key, required, extra))
}
func all(fs ...func(map[string][]byte)) func(map[string][]byte) {
	return func(files map[string][]byte) {
		for _, f := range fs {
			f(files)
		}
	}
}
func pubVer(h *serverstest.Harness, tag string) int {
	return h.PublishVersion(serverstest.ReplaceFile("site/index.html", "</body>", "<!-- "+tag+" --></body>"), true)
}
func runJob(h *serverstest.Harness, id int64, err error, want jobs.State) jobs.Job {
	h.T.Helper()
	if err != nil {
		h.T.Fatal(err)
	}
	h.Drain()
	return h.MustJobState(id, want)
}
func apply(h *serverstest.Harness, id int64, target deploy.Target, want jobs.State) jobs.Job {
	h.T.Helper()
	plan := must(h.Mod.Deploy.Plan(bg, id, target))
	j, err := h.Mod.Deploy.Apply(bg, id, target, plan.Hash, "admin")
	return runJob(h, j, err, want)
}
func retryJob(h *serverstest.Harness, job int64, want jobs.State) jobs.Job {
	j, err := h.App.Jobs.Retry(bg, job, "admin")
	return runJob(h, j, err, want)
}
func deployments(h *serverstest.Harness, id int64) []store.Deployment {
	return must(store.Deployments(bg, h.App.DB.R, id))
}
func latest(t *testing.T, h *serverstest.Harness, id int64) store.Deployment {
	d, found, err := store.LatestDeployment(bg, h.App.DB.R, id)
	ok(t, err == nil && found, "latest: %v %v", found, err)
	return d
}
func vpsFile(h *serverstest.Harness, rel string) (string, bool) {
	b, f := h.VPS.File(stack + rel)
	return string(b), f
}
func creds(t *testing.T, h *serverstest.Harness, id int64) endpoint.Endpoint {
	se, found, err := h.Mod.EndpointCatalog().Server(bg, id)
	ok(t, err == nil && found && len(se.Endpoints) > 0, "catalog")
	return se.Endpoints[0]
}
func watchOverlap(t *testing.T, h *serverstest.Harness, where string, args ...any) func() {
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
			if h.App.DB.R.Get(&n, `SELECT count(*) FROM jobs WHERE state = 'running' AND `+where, args...) == nil && n > 1 {
				overlapped.Store(true)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return func() { close(done); <-finished; ok(t, !overlapped.Load(), "overlap on %q", where) }
}

func TestPlansMaskingAndUpgrades(t *testing.T) {
	h, id := serverstest.NewActive(t)
	plan := must(h.Mod.Deploy.Plan(bg, id, deploy.Target{}))
	_, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{}, plan.Hash, "admin")
	forced := must(h.Mod.Deploy.Plan(bg, id, deploy.Target{Force: true}))
	ok(t, plan.Empty && len(plan.Files) == 0 && errors.Is(err, deploy.ErrNothingToChange) && !forced.Empty && forced.UploadCount == 6, "empty/forced")
	apply(h, id, deploy.Target{Force: true}, jobs.Succeeded)
	ok(t, latest(t, h, id).FilesChanged == 6, "forced dep")
	wantEvent(t, h, "server.redeployed", 1, map[string]any{"kind": "redeploy", "files_changed": 6})

	v2 := h.PublishVersion(addParam("log_level", true, ""), true)
	plan = must(h.Mod.Deploy.Plan(bg, id, deploy.Target{Version: v2}))
	var fe deploy.FieldErrors
	_, err = h.Mod.Deploy.Apply(bg, id, deploy.Target{Version: v2}, plan.Hash, "admin")
	given := deploy.Target{Version: v2, Params: map[string]string{"log_level": "warn"}}
	ok(t, slices.Equal(plan.MissingParams, []string{"log_level"}) && errors.As(err, &fe) && fe["param.log_level"].Key == "servers.err.param_required" && len(must(h.Mod.Deploy.Plan(bg, id, given)).MissingParams) == 0, "missing param")
	apply(h, id, given, jobs.Succeeded)
	ok(t, h.Server(id).TemplateVersion == v2 && h.Server(id).Params == `{"log_level":"warn"}`, "applied param")
	j, err := h.Mod.Deploy.Restart(bg, id, "admin")
	runJob(h, j, err, jobs.Succeeded)
	ok(t, latest(t, h, id).Kind == "restart" && !latest(t, h, id).Uploaded && must(h.Mod.Deploy.Plan(bg, id, deploy.Target{})).Empty, "restart ignored")
	v3 := pubVer(h, "v3")
	h.VPS.ComposeUpFails = "bad image"
	apply(h, id, deploy.Target{Version: v3}, jobs.Failed)
	rb := must(h.Mod.Deploy.RollBack(bg, id))
	ok(t, rb.Version == v2 && rb.Force, "rollback ignores restart")

	s := deploy.Secrets{}
	s.Add("token", "abc")
	s.Add("long", "abcdef-123")
	s.Add("empty", "")
	oldS, curS := deploy.Secrets{"k": {"old-value"}}, deploy.Secrets{"k": {"new-value"}}
	ok(t, string(deploy.Mask(s).Apply([]byte("x=abcdef-123 y=abc z="))) == "x=•••long••• y=•••token••• z=" &&
		string(deploy.NewMasker(oldS, curS, "old").Apply([]byte("old-value"))) == "•••k (old)•••" &&
		string(deploy.NewMasker(curS, oldS, "new").Apply([]byte("new-value"))) == "•••k (new)•••" &&
		string(deploy.NewMasker(curS, curS, "new").Apply([]byte("new-value"))) == "•••k•••", "masker")

	hm, idm := serverstest.NewActive(t)
	const token = "tok-5f2a9c0d-secret-parameter"
	vm2 := hm.PublishVersion(all(
		addParam("api_token", true, "    secret: true\n"),
		serverstest.ReplaceFile("manifest.yaml", "  - { key: container_postfix, kind: hex, length: 4 }\n", "  - { key: container_postfix, kind: hex, length: 4 }\n  - { key: stats_token, kind: hex, length: 16 }\n"),
		serverstest.ReplaceFile(".env", "SERVER_DOMAIN=", "API_TOKEN={{ .Params.api_token }}\nSTATS_TOKEN={{ .Gen.stats_token }}\nSERVER_DOMAIN="),
		serverstest.ReplaceFile("xray-config.json", `"mode": "auto"`, `"mode": "stream-up"`),
	), true)
	values, _ := hm.Generated(idm)
	assertMasked := func(p deploy.Plan, secrets ...string) {
		b, _ := json.Marshal(p)
		txt := string(b)
		for _, f := range p.Files {
			txt += "\n" + f.Diff
		}
		for _, sec := range secrets {
			ok(t, sec == "" || !strings.Contains(txt, sec), "leaked %q", sec)
		}
	}
	target := deploy.Target{Version: vm2, Params: map[string]string{"api_token": token}}
	pm := must(hm.Mod.Deploy.Plan(bg, idm, target))
	assertMasked(pm, token, values["client_uuid"], values["xhttp_path"])
	diffs := map[string]string{}
	for _, f := range pm.Files {
		diffs[f.Path] = f.Diff
	}
	ok(t, strings.Contains(diffs[".env"], "+API_TOKEN=•••api_token•••") && strings.Contains(diffs[".env"], "+STATS_TOKEN=•••stats_token•••") &&
		strings.Contains(diffs["xray-config.json"], `"path": "•••xhttp_path•••"`) && len(values) == 3, "masked diffs")
	apply(hm, idm, target, jobs.Succeeded)
	values, _ = hm.Generated(idm)
	envM, _ := vpsFile(hm, ".env")
	ok(t, len(values) == 4 && len(values["stats_token"]) == 16 && strings.Contains(envM, "STATS_TOKEN="+values["stats_token"]) && !strings.Contains(hm.Log(hm.LastJob(deploy.JobDeploy)), values["stats_token"]), "new gen")
	pm = must(hm.Mod.Deploy.Plan(bg, idm, deploy.Target{Kind: deploy.KindParams, Params: map[string]string{"api_token": "tok-other-0000-secret-parameter"}}))
	assertMasked(pm, token, "tok-other-0000-secret-parameter", values["client_uuid"], values["xhttp_path"], values["stats_token"])
	ok(t, len(pm.Files) == 1 && !pm.Files[0].SecretOnly && strings.Contains(pm.Files[0].Diff, "-API_TOKEN=•••api_token (old)•••") && strings.Contains(pm.Files[0].Diff, "+API_TOKEN=•••api_token (new)•••"), "secret diff")
	oldUUID := values["client_uuid"]
	j, err = hm.Mod.Deploy.Rotate(bg, idm, "admin")
	runJob(hm, j, err, jobs.Succeeded)
	assertMasked(must(hm.Mod.Deploy.Plan(bg, idm, deploy.Target{Force: true})), oldUUID, values["xhttp_path"], token)

	hu, idu := serverstest.NewActive(t)
	beforeEp := creds(t, hu, idu)
	hu.VPS.PutFile(stack+".env", []byte("TAMPERED=1\n"))
	vu2 := pubVer(hu, "v2")
	pu := must(hu.Mod.Deploy.Plan(bg, idu, deploy.Target{Version: vu2}))
	opsBefore := len(hu.VPS.Ops())
	apply(hu, idu, deploy.Target{Version: vu2}, jobs.Succeeded)
	html, _ := vpsFile(hu, "site/index.html")
	envU, _ := vpsFile(hu, ".env")
	ok(t, len(pu.Files) == 1 && pu.UploadCount == 1 && strings.Contains(html, "<!-- v2 -->") && envU == "TAMPERED=1\n" &&
		slices.Contains(hu.VPS.Ops()[opsBefore:], remote.OpComposeUp) && hu.Server(idu).TemplateVersion == vu2 &&
		creds(t, hu, idu).Credential == beforeEp.Credential && creds(t, hu, idu).Params["path"] == beforeEp.Params["path"], "upgrade 1 file")
	wantEvent(t, hu, "server.redeployed", 1, map[string]any{"kind": "upgrade", "from_version": 1, "to_version": vu2})

	vu3 := hu.PublishVersion(all(
		serverstest.ReplaceFile("manifest.yaml", "  - { path: site/index.html }\n", "  - { path: site/index.html }\n  - { path: site/extra.css }\n"),
		func(files map[string][]byte) { files["site/extra.css"] = []byte("body{}\n") },
	), true)
	apply(hu, idu, deploy.Target{Version: vu3}, jobs.Succeeded)
	_, hadExtra := vpsFile(hu, "site/extra.css")
	ok(t, hadExtra, "v3 extra.css")
	hu.VPS.PutFile(stack+"certbot/conf/live/x/fullchain.pem", []byte("cert"))
	vu4 := hu.PublishVersion(all(
		serverstest.ReplaceFile("manifest.yaml", "  - { path: site/extra.css }\n", ""),
		func(files map[string][]byte) { delete(files, "site/extra.css") },
		serverstest.ReplaceFile("manifest.yaml", "key: main ", "key: alt  "),
		serverstest.ReplaceFile("manifest.yaml", `    host: "{{ .Server.ProxyHostname }}"`, "    address: 1\n    host: \"{{ .Address.Hostname }}\""),
		serverstest.ReplaceFile("manifest.yaml", "    - compose-down: { volumes: true }",
			"    - run: \"echo addrs={{ range .Addresses }}{{ .IP }},{{ end }} clients={{ range .Clients }}{{ .Name }},{{ end }}\"\n    - compose-down: { volumes: true }"),
	), true)
	p4 := must(hu.Mod.Deploy.Plan(bg, idu, deploy.Target{Version: vu4}))
	ok(t, len(p4.Files) == 1 && p4.Files[0].Path == "site/extra.css" && p4.Files[0].Change == "removed" && p4.UploadCount == 0 &&
		len(p4.Endpoints) == 2 && slices.Contains(p4.Endpoints, deploy.EndpointChange{Key: "main", Change: "removed"}) && slices.Contains(p4.Endpoints, deploy.EndpointChange{Key: "alt", Change: "added"}) &&
		len(p4.Warnings) == 1 && p4.Warnings[0].Key == "servers.plan.warn.endpoint_removed" && p4.Warnings[0].Args["key"] == "main", "removed plan: %+v", p4)
	apply(hu, idu, deploy.Target{Version: vu4}, jobs.Succeeded)
	_, stillExtra := vpsFile(hu, "site/extra.css")
	cert, hasCert := vpsFile(hu, "certbot/conf/live/x/fullchain.pem")
	ok(t, !stillExtra && hasCert && cert == "cert" && creds(t, hu, idu).Key == "alt" && hu.Mod.Deploy.AddAddress(bg, idu, "203.0.113.77", "alt.example.com", "admin") == nil, "file/ep remove")
	setup := must(hu.Mod.Deploy.RetirementSetup(bg, idu))
	var cmd string
	for _, st := range setup.Uninstall {
		if st.Kind == "run" {
			cmd, _ = st.Args["run"].(string)
		}
	}
	ok(t, strings.Contains(cmd, "addrs="+hu.Server(idu).IP+",203.0.113.77, clients=shared,"), "uninstall %q", cmd)
}

func TestFailuresSerializationRetriesAndStackOps(t *testing.T) {
	for _, c := range []struct {
		name, wantErr, kind string
		breakFn             func(*serverstest.Harness)
		target              func(*serverstest.Harness) deploy.Target
	}{
		{"unreachable", "", "upgrade", func(h *serverstest.Harness) { h.VPS.Close() }, func(h *serverstest.Harness) deploy.Target { return deploy.Target{Version: pubVer(h, "v2")} }},
		{"host key changed", "host key changed", "redeploy", func(h *serverstest.Harness) { h.VPS.RotateHostKey() }, func(*serverstest.Harness) deploy.Target { return deploy.Target{Force: true} }},
	} {
		h, id := serverstest.NewActive(t)
		h.VPS.PutFile(stack+"site/index.html", []byte("untouched"))
		tgt := c.target(h)
		c.breakFn(h)
		j := apply(h, id, tgt, jobs.Failed)
		html, _ := vpsFile(h, "site/index.html")
		_, rbErr := h.Mod.Deploy.RollBack(bg, id)
		ok(t, j.ErrorStep == "connect" && strings.Contains(j.Error, c.wantErr) && html == "untouched" && h.Server(id).TemplateVersion == 1 && rbErr != nil && len(deployments(h, id)) == 1, "%s", c.name)
		wantEvent(t, h, "server.redeploy_failed", 1, map[string]any{"step": "connect", "kind": c.kind})
	}

	hr, idr := serverstest.NewActive(t)
	vr2 := pubVer(hr, "v2")
	hr.VPS.ComposeUpFails = "pull access denied for no-such-image"
	jr := apply(hr, idr, deploy.Target{Version: vr2}, jobs.Failed)
	rb := must(hr.Mod.Deploy.RollBack(bg, idr))
	ok(t, jr.ErrorStep == "redeploy" && latest(t, hr, idr).Uploaded && rb.Version == 1 && rb.Force && must(hr.Mod.Deploy.Plan(bg, idr, rb)).UploadCount == 6, "rollback")
	wantEvent(t, hr, "server.redeploy_failed", 1, map[string]any{"step": "redeploy", "cancelled": nil})
	hr.VPS.ComposeUpFails = ""
	apply(hr, idr, rb, jobs.Succeeded)
	htmlR, _ := vpsFile(hr, "site/index.html")
	_, rbErr := hr.Mod.Deploy.RollBack(bg, idr)
	ok(t, !strings.Contains(htmlR, "<!-- v2 -->") && rbErr != nil, "rollback cleanup")

	// Per-server serialization for restart and rotate.
	for _, kind := range []string{"restart", "rotate"} {
		hs, ids := serverstest.NewActive(t)
		defer watchOverlap(t, hs, "resource_key = ?", "server:"+strconv.FormatInt(ids, 10))()
		reached, release := hs.VPS.Hold(remote.OpComposeUp)
		first := must(hs.Mod.Deploy.Apply(bg, ids, deploy.Target{Force: true}, "", "admin"))
		<-reached
		var second int64
		if kind == "restart" {
			second = must(hs.Mod.Deploy.Restart(bg, ids, "admin"))
		} else {
			second = must(hs.Mod.Deploy.Rotate(bg, ids, "admin"))
		}
		time.Sleep(50 * time.Millisecond)
		j2, _ := hs.App.Jobs.Job(bg, second)
		ok(t, j2.State == jobs.Queued, "%s ran concurrently", kind)
		release()
		hs.Drain()
		hs.MustJobState(first, jobs.Succeeded)
		hs.MustJobState(second, jobs.Succeeded)
		ds := deployments(hs, ids)
		ok(t, ds[0].Kind == kind && ds[1].Kind == "redeploy", "serial %s", kind)
	}

	// Plan recomputed, key-only, params only on success, cancelled deploy.
	he, ide := serverstest.NewActive(t)
	ve2 := pubVer(he, "v2")
	pe := must(he.Mod.Deploy.Plan(bg, ide, deploy.Target{Version: ve2}))
	_, _ = he.App.DB.W.Exec(`UPDATE servers_servers SET params = '{"letsencrypt_email":"ops@example.com"}' WHERE id = ?`, ide)
	je, err := he.Mod.Deploy.Apply(bg, ide, deploy.Target{Version: ve2}, pe.Hash, "admin")
	runJob(he, je, err, jobs.Succeeded)
	certE, _ := vpsFile(he, "issue-cert.sh")
	ok(t, strings.Contains(he.Log(je), "The plan was recomputed") && strings.Contains(certE, "ops@example.com"), "recomputed")
	he.VPS.SetRootPassword("other-pw")
	seenCmds := len(he.VPS.Commands())
	je = apply(he, ide, deploy.Target{Force: true}, jobs.Succeeded).ID
	ok(t, !strings.Contains(he.Log(je), "recomputed") && len(he.JobSecrets(je)) == 0 && !strings.Contains(strings.Join(he.VPS.Commands()[seenCmds:], "\n"), "root:"), "key-only")

	ptgt := deploy.Target{Kind: deploy.KindParams, Params: map[string]string{"letsencrypt_email": "new@example.com"}}
	he.VPS.ComposeUpFails = "port is already allocated"
	apply(he, ide, ptgt, jobs.Failed)
	ok(t, he.Server(ide).Params == `{"letsencrypt_email":"ops@example.com"}`, "failed params stored")
	he.VPS.ComposeUpFails = ""
	apply(he, ide, ptgt, jobs.Succeeded)
	ok(t, he.Server(ide).Params == `{"letsencrypt_email":"new@example.com"}` && latest(t, he, ide).Kind == "params", "params saved")

	hc, idc := serverstest.NewActive(t)
	rc, relc := hc.VPS.Hold(remote.OpComposeUp)
	jc := must(hc.Mod.Deploy.Apply(bg, idc, deploy.Target{Force: true}, "", "admin"))
	<-rc
	ok(t, hc.App.Jobs.Cancel(bg, jc, "admin") == nil, "cancel")
	relc()
	hc.Drain()
	hc.MustJobState(jc, jobs.Cancelled)
	ok(t, latest(t, hc, idc).Error == "cancelled" && hc.Server(idc).State == "active", "cancelled dep")
	wantEvent(t, hc, "server.redeploy_failed", 1, map[string]any{"cancelled": true, "error": "cancelled"})
	for _, typ := range servers.Events {
		ok(t, typ.Name != "server.redeploy_failed" || !typ.NotifyIf(hc.Events("server.redeploy_failed")[0].Payload), "cancelled notifies")
	}

	// Retry uploaded upgrade, stale retry, queued retry cancel, retry-of-cancelled-retry, interrupted order.
	ht, idt := serverstest.NewActive(t)
	vt2 := pubVer(ht, "v2")
	ht.VPS.ComposeUpFails = "image download timed out"
	first := apply(ht, idt, deploy.Target{Version: vt2}, jobs.Failed).ID
	uploaded := latest(t, ht, idt)
	ht.VPS.ComposeUpFails = "another timeout"
	second := retryJob(ht, first, jobs.Failed).ID
	ok(t, latest(t, ht, idt).ID == uploaded.ID && latest(t, ht, idt).JobID.Int64 == second, "failed retry")
	ht.VPS.ComposeUpFails = ""
	last := retryJob(ht, second, jobs.Succeeded).ID
	cur, found, _ := store.CurrentDeployment(bg, ht.App.DB.R, idt)
	ok(t, found && cur.ID == uploaded.ID && cur.JobID.Int64 == last && ht.Server(idt).TemplateVersion == vt2, "reopened")
	vt3 := pubVer(ht, "v3")
	apply(ht, idt, deploy.Target{Version: vt3}, jobs.Succeeded)
	beforeCmds := len(ht.VPS.Commands())
	retryJob(ht, first, jobs.Failed)
	ok(t, len(ht.VPS.Commands()) == beforeCmds && ht.Server(idt).TemplateVersion == vt3, "stale retry")

	ht2, idt2 := serverstest.NewActive(t)
	vt22 := pubVer(ht2, "v2")
	ht2.VPS.ComposeUpFails = "timeout"
	f2 := apply(ht2, idt2, deploy.Target{Version: vt22}, jobs.Failed).ID
	ht2.VPS.ComposeUpFails = ""
	r2, rel2 := ht2.VPS.Hold(remote.OpComposeUp)
	defer rel2()
	run2, _ := ht2.App.Jobs.Retry(bg, f2, "admin")
	<-r2
	q2, _ := ht2.App.Jobs.Retry(bg, f2, "admin")
	_ = ht2.App.Jobs.Cancel(bg, q2, "admin")
	rel2()
	ht2.Drain()
	ht2.MustJobState(q2, jobs.Cancelled)
	ht2.MustJobState(run2, jobs.Succeeded)
	ok(t, ht2.Server(idt2).TemplateVersion == vt22, "queued cancel broke running")

	ht3, idt3 := serverstest.NewActive(t)
	vt32 := pubVer(ht3, "v2")
	ht3.VPS.ComposeUpFails = "timeout"
	f3 := apply(ht3, idt3, deploy.Target{Version: vt32}, jobs.Failed).ID
	ht3.StopJobs()
	q3, _ := ht3.App.Jobs.Retry(bg, f3, "admin")
	_ = ht3.App.Jobs.Cancel(bg, q3, "admin")
	r3, _ := ht3.App.Jobs.Retry(bg, q3, "admin")
	ht3.VPS.ComposeUpFails = ""
	ht3.StartJobs()
	ht3.Drain()
	ht3.MustJobState(r3, jobs.Succeeded)
	ok(t, ht3.Server(idt3).TemplateVersion == vt32 && latest(t, ht3, idt3).JobID.Int64 == r3, "retry cancelled retry")

	hi, idi := serverstest.NewActive(t)
	vi2, vi3 := pubVer(hi, "v2"), pubVer(hi, "v3")
	ri, reli := hi.VPS.Hold(remote.OpComposeUp)
	defer reli()
	fi1, _ := hi.Mod.Deploy.Apply(bg, idi, deploy.Target{Version: vi2}, "", "admin")
	<-ri
	fi2, _ := hi.Mod.Deploy.Apply(bg, idi, deploy.Target{Version: vi3}, "", "admin")
	hi.StopJobs()
	reli()
	hi.MustJobState(fi1, jobs.Interrupted)
	hi.StartJobs()
	hi.Drain()
	hi.MustJobState(fi1, jobs.Succeeded)
	hi.MustJobState(fi2, jobs.Succeeded)
	dsi := deployments(hi, idi)
	ok(t, len(dsi) == 3 && dsi[1].JobID.Int64 == fi1 && dsi[0].JobID.Int64 == fi2 && hi.Server(idi).TemplateVersion == vi3, "interrupt order")

	// Stack ops: restart, update images, reboot (success + timeout), container logs.
	ho, ido := serverstest.NewActive(t)
	ops0 := len(ho.VPS.Ops())
	j, err := ho.Mod.Deploy.Restart(bg, ido, "admin")
	runJob(ho, j, err, jobs.Succeeded)
	ops := ho.VPS.Ops()[ops0:]
	_, missErr := ho.Mod.Deploy.Restart(bg, 9999, "admin")
	ok(t, slices.Index(ops, remote.OpComposeRestart) >= 0 && slices.Contains(ops, remote.OpComposePS) && latest(t, ho, ido).Kind == "restart" && missErr != nil, "restart")

	j, err = ho.Mod.Deploy.UpdateImages(bg, ido, "admin")
	runJob(ho, j, err, jobs.Succeeded)
	imgs, _ := ho.Events("server.redeployed")[0].Payload["changed_images"].([]any)
	ok(t, len(imgs) == 0, "no img change")
	ho.VPS.NewImage("xray")
	j, err = ho.Mod.Deploy.UpdateImages(bg, ido, "admin")
	runJob(ho, j, err, jobs.Succeeded)
	imgs, _ = ho.Events("server.redeployed")[0].Payload["changed_images"].([]any)
	ok(t, len(imgs) == 1 && imgs[0] == "xray:latest", "img change")

	ho.VPS.RebootDowntime = 80 * time.Millisecond
	rbj, err := ho.Mod.Deploy.Reboot(bg, ido, "admin")
	runJob(ho, rbj, err, jobs.Succeeded)
	ok(t, strings.Contains(ho.Log(rbj), "The server is back"), "reboot ok")

	ev0, dep0 := ho.Count(`SELECT count(*) FROM events`), len(deployments(ho, ido))
	lj, err := ho.Mod.Deploy.ContainerLogs(bg, ido, "admin")
	runJob(ho, lj, err, jobs.Succeeded)
	for name := range ho.VPS.Services() {
		ok(t, strings.Count(ho.Log(lj), name+"-1  | log line ") == 200, "logs %s", name)
	}
	ok(t, ho.Count(`SELECT count(*) FROM events`) == ev0 && len(deployments(ho, ido)) == dep0, "logs read-only")

	ho.VPS.RebootNeverReturns = true
	ho.Mod.Deploy.RebootTimeout = 150 * time.Millisecond
	rbFail, err := ho.Mod.Deploy.Reboot(bg, ido, "admin")
	ok(t, runJob(ho, rbFail, err, jobs.Failed).ErrorStep == "wait-ssh" && ho.VPS.Reboots() == 2 && latest(t, ho, ido).State == "failed", "reboot fail")

	hf := serverstest.NewHarness(t, serverstest.StubProxy())
	hf.StallSmoke(true)
	fid := hf.Provisioned()
	ljf, err := hf.Mod.Deploy.ContainerLogs(bg, fid, "admin")
	runJob(hf, ljf, err, jobs.Succeeded)
	_, rErr := hf.Mod.Deploy.Restart(bg, fid, "admin")
	ok(t, errors.Is(rErr, deploy.ErrNotActive), "restart failed srv")

	hns := serverstest.NewHarness(t, serverstest.StubProxy())
	hns.VPS.PortsInUse[443] = "nginx (pid 812)"
	_, lErr := hns.Mod.Deploy.ContainerLogs(bg, hns.Provisioned(), "admin")
	ok(t, errors.Is(lErr, deploy.ErrNotAllowed), "logs no stack")
}

func TestRotateChangesCredentialsAndLifecycle(t *testing.T) {
	// Real XHTTP traffic: in-process server accepts one UUID and path at a time.
	h := serverstest.NewHarness(t)
	id := h.Provisioned()
	old := creds(t, h, id)
	job, err := h.Mod.Deploy.Rotate(bg, id, "admin")
	runJob(h, job, err, jobs.Succeeded)
	fresh := creds(t, h, id)
	opts := proxy.Options{
		URL: h.Proxy.ObjectURL(), Stall: 400 * time.Millisecond, Timeout: 4 * time.Second, PinCert: h.Proxy.CertSHA256,
		Resolve: map[string]string{net.JoinHostPort(old.Host, strconv.Itoa(old.Port)): net.JoinHostPort("127.0.0.1", strconv.Itoa(h.Proxy.Port))},
	}
	xray, _ := vpsFile(h, "xray-config.json")
	log := h.Log(job)
	ok(t, fresh.Credential != old.Credential && fresh.Params["path"] != old.Params["path"] &&
		!proxy.Test(bg, old, opts).OK && proxy.Test(bg, fresh, opts).OK &&
		strings.Contains(xray, fresh.Credential) && !strings.Contains(xray, old.Credential) &&
		latest(t, h, id).Kind == "rotate" && !strings.Contains(log, fresh.Credential) && !strings.Contains(log, old.Credential), "real XHTTP rotate")
	wantEvent(t, h, "server.credentials_rotated", 1, nil)

	// Visibility only after commit, non-rotatable preserved, guards.
	hv, idv := serverstest.NewActive(t)
	oldV := creds(t, hv, idv)
	beforeG, _ := hv.Generated(idv)
	reached, release := hv.VPS.Hold(remote.OpComposeUp)
	jv := must(hv.Mod.Deploy.Rotate(bg, idv, "admin"))
	<-reached
	_, pending := hv.Generated(idv)
	duringV := creds(t, hv, idv)
	ok(t, len(pending) == 2 && duringV.Credential == oldV.Credential && duringV.Params["path"] == oldV.Params["path"], "premature visibility")
	release()
	hv.Drain()
	hv.MustJobState(jv, jobs.Succeeded)
	afterG, leftG := hv.Generated(idv)
	envAfter, _ := vpsFile(hv, ".env")
	keys, _ := hv.Events("server.credentials_rotated")[0].Payload["keys"].([]any)
	afterV := creds(t, hv, idv)
	ok(t, afterV.Credential == pending["client_uuid"] && afterV.Params["path"] == pending["xhttp_path"] && len(leftG) == 0 && afterG["container_postfix"] == beforeG["container_postfix"] &&
		strings.Contains(envAfter, "CONTAINER_POSTFIX="+beforeG["container_postfix"]) && len(keys) == 2, "commit")
	rows, _ := store.GeneratedValues(bg, hv.App.DB.R, idv)
	for _, r := range rows {
		ok(t, (!r.RotatedAt.IsZero()) == (r.Key != "container_postfix"), "rotated_at %s", r.Key)
	}
	req := must(hv.Mod.Deploy.RotationRequest(bg, idv, "event:7"))
	must(hv.Mod.Rotator().RotationRequest(bg, idv, "admin"))
	_, missE := hv.Mod.Rotator().RotationRequest(bg, 9999, "admin")
	ok(t, req.Type == deploy.JobRotate && req.CreatedBy == "event:7" && missE == servers.ErrNotActive, "req")
	for _, q := range []string{`UPDATE servers_servers SET retire_job_id = 1 WHERE id = ?`, `UPDATE servers_servers SET retire_job_id = NULL, state = 'failed', health = NULL WHERE id = ?`} {
		_, _ = hv.App.DB.W.Exec(q, idv)
		_, err := hv.Mod.Deploy.RotationRequest(bg, idv, "admin")
		ok(t, err == deploy.ErrNotActive, "guard")
	}
	hnr := serverstest.NewHarness(t, serverstest.StubProxy())
	hnr.PublishVersion(func(files map[string][]byte) {
		files["manifest.yaml"] = []byte(strings.ReplaceAll(string(files["manifest.yaml"]), "rotate: true", "rotate: false"))
	}, true)
	idnr := hnr.Provisioned()
	_, e1 := hnr.Mod.Deploy.RotationRequest(bg, idnr, "admin")
	_, e2 := hnr.Mod.Deploy.Rotate(bg, idnr, "admin")
	ok(t, e1 == deploy.ErrNothingToRotate && e2 == deploy.ErrNothingToRotate, "not rotatable")

	for _, c := range []struct {
		name, step, wantLog string
		restored            bool
		setup               func(*serverstest.Harness, endpoint.Endpoint)
	}{
		{"upload fail", "upload-files", "The old files are back", true, func(h *serverstest.Harness, _ endpoint.Endpoint) { h.VPS.Fail(remote.OpPrepareDirs, "ENOSPC", 1) }},
		{"proxy fail", "proxy-test", "The old files are back", true, func(h *serverstest.Harness, old endpoint.Endpoint) {
			h.ProxyAccepts(func(e endpoint.Endpoint) bool { return e.Credential == old.Credential })
		}},
		{"unrestorable", "upload-files", "The restore failed too", false, func(h *serverstest.Harness, _ endpoint.Endpoint) { h.VPS.Fail(remote.OpPrepareDirs, "EROFS", -1) }},
	} {
		h, id := serverstest.NewActive(t)
		old := creds(t, h, id)
		beforeX, _ := vpsFile(h, "xray-config.json")
		c.setup(h, old)
		j, err := h.Mod.Deploy.Rotate(bg, id, "admin")
		jr := runJob(h, j, err, jobs.Failed)
		afterX, _ := vpsFile(h, "xray-config.json")
		v, pend := h.Generated(id)
		nowC := creds(t, h, id)
		ok(t, jr.ErrorStep == c.step && nowC.Credential == old.Credential && nowC.Params["path"] == old.Params["path"] && len(pend) == 0 && v["client_uuid"] == old.Credential &&
			strings.Contains(h.Log(j), c.wantLog) && (!c.restored || afterX == beforeX), "%s", c.name)
		wantEvent(t, h, "server.redeploy_failed", 1, map[string]any{"kind": "rotate", "step": c.step, "restored": c.restored})
		wantEvent(t, h, "server.credentials_rotated", 0, nil)
	}

	// Resumes interrupted rotation with same pending; cancelled rotation triggers JobRestore.
	hi, idi := serverstest.NewActive(t)
	orig := hi.Mod.Provision.ProxyTest
	var calls atomic.Int32
	ch := make(chan struct{})
	hi.Mod.Provision.ProxyTest = func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result {
		if calls.Add(1) == 1 {
			close(ch)
			<-ctx.Done()
			return proxy.Result{Class: proxy.Timeout, Error: "cancelled"}
		}
		return orig(ctx, e, o)
	}
	j1 := must(hi.Mod.Deploy.Rotate(bg, idi, "admin"))
	<-ch
	j2 := must(hi.Mod.Deploy.Rotate(bg, idi, "admin"))
	hi.StopJobs()
	hi.MustJobState(j1, jobs.Interrupted)
	_, pend1 := hi.Generated(idi)
	ok(t, len(pend1) == 2, "pending count")
	up, relUp := hi.VPS.Hold(remote.OpComposeUp)
	defer relUp()
	hi.StartJobs()
	hi.WaitFor("queued rotation", func() bool {
		select {
		case <-up:
			return true
		default:
			j, _ := hi.App.Jobs.Job(bg, j2)
			return j.State == jobs.Failed
		}
	})
	hi.MustJobState(j1, jobs.Succeeded)
	vals1, _ := hi.Generated(idi)
	ok(t, vals1["client_uuid"] == pend1["client_uuid"] && vals1["xhttp_path"] == pend1["xhttp_path"], "pending replaced")
	relUp()
	hi.Drain()
	hi.MustJobState(j2, jobs.Succeeded)
	_, leftI := hi.Generated(idi)
	ok(t, len(leftI) == 0 && len(hi.Events("server.credentials_rotated")) == 2, "2nd rotate")

	hc, idc := serverstest.NewActive(t)
	oldC := creds(t, hc, idc)
	beforeC, _ := vpsFile(hc, "xray-config.json")
	rc, relc := hc.VPS.Hold(remote.OpComposeUp)
	jc := must(hc.Mod.Deploy.Rotate(bg, idc, "admin"))
	<-rc
	_ = hc.App.Jobs.Cancel(bg, jc, "admin")
	relc()
	hc.Drain()
	hc.MustJobState(jc, jobs.Cancelled)
	rest := hc.LastJob(deploy.JobRestore)
	hc.MustJobState(rest, jobs.Succeeded)
	afterC, _ := vpsFile(hc, "xray-config.json")
	_, pendC := hc.Generated(idc)
	nowC := creds(t, hc, idc)
	ok(t, rest != 0 && strings.Contains(hc.Log(jc), fmt.Sprintf("restore queued as job #%d", rest)) && afterC == beforeC && len(pendC) == 0 && nowC.Credential == oldC.Credential && nowC.Params["path"] == oldC.Params["path"], "cancel restore")
	wantEvent(t, hc, "server.redeployed", 1, map[string]any{"kind": "restore"})
}

func TestRollouts(t *testing.T) {
	fleet := func(n int, v2 func(map[string][]byte)) (*serverstest.Harness, []int64, int) {
		h, first := serverstest.NewActive(t)
		ids := []int64{first}
		for i := 1; i < n; i++ {
			ids = append(ids, h.AddServer(fmt.Sprintf("10.77.0.%d", i+1)))
		}
		if v2 == nil {
			return h, ids, pubVer(h, "v2")
		}
		return h, ids, h.PublishVersion(v2, true)
	}
	waitRO := func(h *serverstest.Harness, id int64, want string) {
		var ro store.Rollout
		h.WaitFor("rollout", func() bool {
			var err error
			ro, err = store.GetRollout(bg, h.App.DB.R, id)
			return err == nil && !ro.FinishedAt.IsZero()
		})
		ok(t, ro.State == want, "state %s != %s", ro.State, want)
	}
	states := func(h *serverstest.Harness, id int64) ([]store.RolloutItem, string) {
		its := must(store.RolloutItems(bg, h.App.DB.R, id))
		s := make([]string, len(its))
		for i, it := range its {
			s[i] = it.State
		}
		return its, strings.Join(s, " ")
	}

	h, ids, _ := fleet(5, nil)
	h.ProxyAccepts(func(e endpoint.Endpoint) bool { return !strings.HasPrefix(e.Host, "nl-3.") })
	rid := must(h.Mod.Deploy.StartRollout(bg, ids, nil, "admin"))
	waitRO(h, rid, "stopped")
	its, st := states(h, rid)
	ok(t, st == "done done failed waiting waiting" && strings.Contains(its[2].Error, "proxy test") && h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) == 3, "stop on fail")
	for i, w := range []int{2, 2, 1, 1, 1} {
		ok(t, h.Server(ids[i]).TemplateVersion == w, "nl-%d", i+1)
	}
	wantEvent(t, h, "server.rollout_finished", 1, map[string]any{"state": "stopped", "done": 2, "failed": 1, "not_started": 2})

	h2, ids2, _ := fleet(3, nil)
	rid2 := must(h2.Mod.Deploy.StartRollout(bg, []int64{ids2[2], ids2[0], ids2[1]}, nil, "admin"))
	waitRO(h2, rid2, "done")
	recorded := map[string]time.Time{}
	for _, e := range h2.Events("server.redeployed") {
		recorded[e.Actor] = e.Time.Time
	}
	its2, _ := states(h2, rid2)
	for i, it := range its2 {
		ok(t, it.ServerID == ids2[i] && it.State == "done" && (i == 0 || !must(h2.App.Jobs.Job(bg, it.JobID.Int64)).CreatedAt.Before(recorded[fmt.Sprintf("job:%d", its2[i-1].JobID.Int64)])), "order %d", i)
	}
	wantEvent(t, h2, "server.rollout_started", 1, map[string]any{"to_version": 2})

	const secret = "tok-0123456789-secret"
	h3, ids3, v3 := fleet(2, all(addParam("api_token", true, "    secret: true\n"), serverstest.ReplaceFile(".env", "SERVER_DOMAIN=", "API_TOKEN={{ .Params.api_token }}\nSERVER_DOMAIN=")))
	p3 := must(h3.Mod.Deploy.PlanRollout(bg, ids3))
	var fe deploy.FieldErrors
	_, err := h3.Mod.Deploy.StartRollout(bg, ids3, map[int64]map[string]string{ids3[0]: {"api_token": secret}}, "admin")
	ok(t, len(p3) == 2 && p3[0].To == v3 && len(p3[0].MissingParams) == 1 && errors.As(err, &fe) && fe[fmt.Sprintf("server.%d.param.api_token", ids3[1])].Key == "servers.err.param_required" && len(must(store.ListRollouts(bg, h3.App.DB.R, 10))) == 0, "param guard")
	rid3 := must(h3.Mod.Deploy.StartRollout(bg, ids3, map[int64]map[string]string{ids3[0]: {"api_token": secret}, ids3[1]: {"api_token": secret + "-2"}}, "admin"))
	waitRO(h3, rid3, "done")
	its3, _ := states(h3, rid3)
	for _, it := range its3 {
		got, err := sealed.OpenRolloutParams(h3.App.Vault, rid3, it.Position, it.ParamsSecret)
		ok(t, err == nil && got["api_token"] != "" && !bytes.Contains(it.ParamsSecret, []byte(secret)) && !strings.Contains(it.Params, secret) && !strings.Contains(h3.Log(it.JobID.Int64), secret), "sealed")
	}
	gotP, _ := sealed.OpenParams(h3.App.Vault, ids3[0], h3.Server(ids3[0]).ParamsSecret)
	ok(t, gotP["api_token"] == secret && !strings.Contains(h3.Server(ids3[0]).Params, secret), "srv params")

	h4, ids4, _ := fleet(3, nil)
	r4, rel4 := h4.VPS.Hold(remote.OpComposeUp)
	rid4 := must(h4.Mod.Deploy.StartRollout(bg, ids4, nil, "admin"))
	<-r4
	ok(t, h4.Mod.Deploy.StopRollout(bg, rid4, "admin") == nil && errors.Is(h4.Mod.Deploy.StopRollout(bg, rid4, "admin"), deploy.ErrNotAllowed), "stop")
	ro4, _ := store.GetRollout(bg, h4.App.DB.R, rid4)
	ok(t, ro4.State == "cancelled" && ro4.FinishedAt.IsZero(), "stopping")
	rel4()
	waitRO(h4, rid4, "cancelled")
	_, st4 := states(h4, rid4)
	ok(t, st4 == "done waiting waiting" && h4.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) == 1, "stopped")
	var other int64
	_ = h4.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		other, _ = store.InsertRollout(bg, tx, h4.TemplateID, 2, "admin", db.Now())
		return store.InsertRolloutItem(bg, tx, store.RolloutItem{RolloutID: other, Position: 0, ServerID: ids4[0], FromVersion: 1, Params: "{}", State: "waiting"})
	})
	ok(t, h4.Mod.Deploy.StopRollout(bg, other, "admin") == nil && len(h4.Events("server.rollout_finished")) == 2, "idle stop")

	h5, ids5, _ := fleet(3, nil)
	r5, rel5 := h5.VPS.Hold(remote.OpComposeUp)
	rid5 := must(h5.Mod.Deploy.StartRollout(bg, ids5, nil, "admin"))
	<-r5
	its5, _ := states(h5, rid5)
	_ = h5.App.Jobs.Cancel(bg, its5[0].JobID.Int64, "admin")
	rel5()
	waitRO(h5, rid5, "stopped")
	its5, st5 := states(h5, rid5)
	ok(t, st5 == "failed waiting waiting" && its5[0].Error == "cancelled", "cancel item")

	h6, ids6, _ := fleet(3, nil)
	h6.StopDispatcher()
	rid6 := must(h6.Mod.Deploy.StartRollout(bg, ids6, nil, "admin"))
	its6, _ := states(h6, rid6)
	first6 := its6[0].JobID.Int64
	h6.WaitFor("item 0", func() bool { j, err := h6.App.Jobs.Job(bg, first6); return err == nil && j.State == jobs.Succeeded })
	var done events.Event
	for _, e := range h6.Events("server.redeployed") {
		if e.Actor == fmt.Sprintf("job:%d", first6) {
			done = e
		}
	}
	deliver := func() {
		ok(t, h6.App.DB.Write(bg, func(tx *sqlx.Tx) error { return h6.Mod.Deploy.Subscriber().Handle(bg, tx, done) }) == nil, "handle")
	}
	deliver()
	h6.Drain()
	its6, _ = states(h6, rid6)
	second6, jobsBefore := its6[1].JobID.Int64, h6.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy)
	deliver()
	deliver()
	its6, _ = states(h6, rid6)
	ok(t, second6 != 0 && second6 != first6 && its6[1].JobID.Int64 == second6 && h6.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) == jobsBefore && its6[2].State == "waiting", "idempotent")

	h7, ids7, v7 := fleet(3, nil)
	apply(h7, ids7[1], deploy.Target{Version: v7}, jobs.Succeeded)
	p7 := must(h7.Mod.Deploy.PlanRollout(bg, ids7))
	rid7 := must(h7.Mod.Deploy.StartRollout(bg, ids7, nil, "admin"))
	waitRO(h7, rid7, "done")
	its7, st7 := states(h7, rid7)
	ok(t, p7[1].Skip == "servers.rollout.skip.current" && st7 == "done skipped done" && its7[1].Error == "servers.rollout.skip.current", "skip current")
	wantEvent(t, h7, "server.rollout_finished", 1, map[string]any{"skipped": 1, "done": 2})
}
