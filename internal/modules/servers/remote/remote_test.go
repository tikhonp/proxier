package remote_test

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/platform/testwait"
)

const stackDir = "/opt/proxier/vless-xhttp"

func newVPSConn(t *testing.T) (*serverstest.VPS, remote.Conn) {
	t.Helper()
	v := serverstest.NewVPS(t)
	return v, serverstest.NewSSHEnv(t).Access(v)
}

func TestSelfChecks(t *testing.T) {
	th := remote.DefaultThresholds
	v, c := newVPSConn(t)
	check := func(ch manifest.Check, lim remote.Thresholds) remote.CheckResult {
		t.Helper()
		res, err := remote.SelfCheck(context.Background(), remote.Env{}, c, stackDir, []manifest.Check{ch}, lim)
		if err != nil || len(res) != 1 {
			t.Fatalf("SelfCheck: %+v %v", res, err)
		}
		return res[0]
	}
	if r := check(manifest.Check{Kind: "compose-running"}, th); r.Pass || !strings.Contains(r.Message, "no containers") {
		t.Errorf("empty stack: %+v", r)
	}
	for _, array := range []bool{false, true} {
		v.PSArray = array
		v.SetService("xray", "running")
		v.SetService("nginx", "running")
		if r := check(manifest.Check{Kind: "compose-running"}, th); !r.Pass || !strings.Contains(r.Message, "2 containers") {
			t.Errorf("array=%v running: %+v", array, r)
		}
		v.SetService("xray", "exited")
		if r := check(manifest.Check{Kind: "compose-running"}, th); r.Pass || !strings.Contains(r.Message, "xray: exited") {
			t.Errorf("array=%v exited: %+v", array, r)
		}
	}
	v.SetService("xray", "running")
	url := "https://h.example/"
	hc := manifest.Check{Kind: "http-local", Args: map[string]any{"url": url, "status": 200}}
	if r := check(hc, th); !r.Pass {
		t.Errorf("200: %+v", r)
	}
	for status, want := range map[string]string{"502": "answered 502, expected 200", "000": "no answer"} {
		v.HTTPStatus[url] = status
		if r := check(hc, th); r.Pass || !strings.Contains(r.Message, want) {
			t.Errorf("%s: %+v", status, r)
		}
	}
	cc := manifest.Check{Kind: "cert-expiry", Args: map[string]any{"file": "certbot/conf/live/h.example/fullchain.pem"}}
	if r := check(cc, th); r.Pass || !strings.Contains(r.Message, "missing") {
		t.Errorf("missing cert: %+v", r)
	}
	v.PutFile(stackDir+"/certbot/conf/live/h.example/fullchain.pem", []byte("pem"))
	for _, tc := range []struct {
		days, expiring int
		pass           bool
		text           string
	}{{-3, 0, false, "expired"}, {10, 10, true, "expires in 10 days"}, {14, 0, true, "valid for 14"}, {80, 0, true, "valid for 80"}} {
		v.CertDaysLeft = tc.days
		if r := check(cc, th); r.Pass != tc.pass || r.ExpiringDays != tc.expiring || !strings.Contains(r.Message, tc.text) {
			t.Errorf("%d days: %+v", tc.days, r)
		}
	}
	for _, tc := range []struct {
		free      float64
		pass, low bool
		lim       remote.Thresholds
	}{{1, false, false, th}, {5, true, true, th}, {50, true, false, th}, {5, false, false, remote.Thresholds{DiskWarnPct: 20, DiskFailPct: 8}}} {
		v.DiskFreePct = tc.free
		if r := check(manifest.Check{Kind: "disk-free"}, tc.lim); r.Pass != tc.pass || r.Low != tc.low {
			t.Errorf("%.0f%%: %+v", tc.free, r)
		}
	}
	v.RunHooks["./probe.sh"] = func(_ *serverstest.VPS, _ string, out, _ io.Writer) int { _, _ = io.WriteString(out, "ok\n"); return 0 }
	v.RunHooks["./broken.sh"] = func(_ *serverstest.VPS, _ string, _, errOut io.Writer) int {
		_, _ = io.WriteString(errOut, "queue is stuck\n")
		return 2
	}
	if r := check(manifest.Check{Kind: "run", Args: map[string]any{"run": "./probe.sh"}}, th); !r.Pass {
		t.Errorf("exit 0: %+v", r)
	}
	if r := check(manifest.Check{Kind: "run", Args: map[string]any{"run": "./broken.sh"}}, th); r.Pass || !strings.Contains(r.Message, "queue is stuck") {
		t.Errorf("exit 2: %+v", r)
	}
}

func TestStepsAndUpload(t *testing.T) {
	ctx, env := context.Background(), remote.Env{}
	v, c := newVPSConn(t)
	first := []remote.File{
		{Path: "compose.yaml", Mode: 0o644, Content: []byte("services:\n  xray: {image: x}\n  nginx: {image: n}\n")},
		{Path: "nginx/default.conf", Mode: 0o644, Content: []byte("server {}\n")},
		{Path: "old.txt", Mode: 0o644, Content: []byte("gone soon\n")},
		{Path: ".env", Mode: 0o600, Content: []byte("A=1\n")},
	}
	if removed, err := remote.UploadFiles(ctx, env, c, stackDir, first, nil); err != nil || len(removed) != 0 {
		t.Fatalf("first upload: %v %v", removed, err)
	}
	v.PutFile(stackDir+"/certbot/conf/live/h/fullchain.pem", []byte("cert"))
	v.PutFile(stackDir+"/certbot/www/x", []byte("x"))
	second := []remote.File{first[0], {Path: "nginx/default.conf", Mode: 0o644, Content: []byte("server {listen 443;}\n")}, {Path: ".env", Mode: 0o600, Content: []byte("A=2\n")}}
	if removed, err := remote.UploadFiles(ctx, env, c, stackDir, second, []string{"compose.yaml", "nginx/default.conf", "old.txt", ".env"}); err != nil || !reflect.DeepEqual(removed, []string{"old.txt"}) {
		t.Fatalf("second upload: %v %v", removed, err)
	}
	if got := v.Files(stackDir); !reflect.DeepEqual(got, []string{".env", "certbot/conf/live/h/fullchain.pem", "certbot/www/x", "compose.yaml", "nginx/default.conf"}) ||
		slices.ContainsFunc(got, func(f string) bool { return strings.HasSuffix(f, ".proxier-tmp") }) {
		t.Fatalf("files: %v", got)
	}
	for p, want := range map[string]string{"nginx/default.conf": "server {listen 443;}\n", ".env": "A=2\n"} {
		if b, _ := v.File(stackDir + "/" + p); string(b) != want {
			t.Errorf("%s = %q, want %q", p, b, want)
		}
	}
	for _, p := range []string{"../etc/passwd", "/etc/passwd", "a/../../b", "a//b", "./a", "a\\b", ""} {
		if _, err := remote.UploadFiles(ctx, env, c, stackDir, []remote.File{{Path: p, Mode: 0o644, Content: []byte("x")}}, nil); err == nil {
			t.Errorf("uploaded unsafe path %q", p)
		}
	}
	if _, err := remote.UploadFiles(ctx, env, c, stackDir, nil, []string{"../../etc/passwd"}); err == nil {
		t.Error("removed outside directory")
	}
	if _, err := remote.UploadFiles(ctx, env, c, "/opt/../etc", nil, nil); err == nil {
		t.Error("accepted unclean directory")
	}
	up := manifest.Step{Kind: "compose-up", Args: map[string]any{"pull": true}}
	var ee *remote.ExitError
	v.Fail(remote.OpComposePull, "registry denied the pull", 1)
	if err := remote.RunStep(ctx, env, c, stackDir, up); !errors.As(err, &ee) || ee.Code != 1 || ee.Tail != "registry denied the pull" || v.HasOp(remote.OpComposeUp) {
		t.Fatalf("failed pull: %v, commands: %v", err, v.Commands())
	}
	before := len(v.Commands())
	if err := remote.RunStep(ctx, env, c, stackDir, up); err != nil {
		t.Fatal(err)
	}
	if cmds := v.Commands()[before:]; len(cmds) != 2 || !strings.HasSuffix(cmds[0], " pull --quiet") || !strings.HasSuffix(cmds[1], " up -d --remove-orphans --quiet-pull") {
		t.Fatalf("expected quiet image pulls: %v", cmds)
	}
	if svcs := v.Services(); svcs["xray"] != "running" || svcs["nginx"] != "running" {
		t.Fatalf("compose-up: %v", svcs)
	}
	step := manifest.Step{Kind: "wait-http", Args: map[string]any{"url": "https://h.example:8443/", "resolve": "127.0.0.1", "status": 200}}
	for _, tc := range [][2]string{{"https://h.example:8443/", "h.example:8443:127.0.0.1"}, {"https://h.example/", "h.example:443:127.0.0.1"}} {
		step.Args["url"] = tc[0]
		if err := remote.RunStep(ctx, env, c, stackDir, step); err != nil {
			t.Fatal(err)
		}
		if cmds := v.Commands(); !strings.Contains(cmds[len(cmds)-1], "--resolve "+tc[1]) {
			t.Fatalf("got %q", cmds[len(cmds)-1])
		}
	}
	v.HTTPStatus["https://h.example/"] = "502"
	slept, timeout := 0, testwait.For(50*time.Millisecond).String()
	step.Args["timeout"] = timeout
	e := remote.Env{Poll: time.Millisecond, Sleep: func(context.Context, time.Duration) error { slept++; time.Sleep(3 * time.Millisecond); return nil }}
	if err := remote.RunStep(ctx, e, c, stackDir, step); err == nil || !strings.Contains(err.Error(), "did not answer 200 within "+timeout+" (last: 502)") || slept == 0 {
		t.Fatalf("err=%v slept=%d", err, slept)
	}
	if err := remote.RunStep(ctx, env, c, stackDir, manifest.Step{Kind: "compose-down", Args: map[string]any{"volumes": true}}); err != nil || len(v.Services()) != 0 {
		t.Fatalf("down: %v %v", err, v.Services())
	}
	v.ComposeUpFails = "Error response from daemon: port is already allocated"
	if err := remote.RunStep(ctx, env, c, stackDir, manifest.Step{Kind: "compose-up"}); err == nil || !strings.Contains(err.Error(), "port is already allocated") || !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("up: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	step.Args["timeout"] = "1h"
	if err := remote.RunStep(cctx, env, c, stackDir, step); err == nil {
		t.Fatal("cancelled wait did not stop")
	}
}
