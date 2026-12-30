package remote

import (
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"
)

func mustHTTP(t *testing.T, url, resolve string) string {
	t.Helper()
	cmd, err := cmdHTTP(url, resolve)
	if err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestEveryCommandParsesAndScriptsValid(t *testing.T) {
	dir := "/opt/proxier/my stack"
	check := func(cmd string, op Op, sudo bool, args []string) {
		t.Helper()
		if got, ok := Parse(cmd); !ok || got.Op != op || got.Sudo != sudo || !slices.Equal(got.Args, args) {
			t.Errorf("Parse(%s) = %+v, %v; want %s sudo=%v args=%q", cmd, got, ok, op, sudo, args)
		}
	}
	for op, fc := range plainCmds {
		check(cmdPlain(op), op, fc.sudo, nil)
	}
	scriptArgs := map[Op][]string{OpFirewall: {"22/tcp", "443/tcp"}, OpCertExpiry: {dir + "/c.pem"}, OpStats: {"/opt/stack"}}
	for op, sp := range scriptCmds {
		check(cmdScript(op, scriptArgs[op]...), op, sp.sudo, scriptArgs[op])
		if _, err := syntax.NewParser().Parse(strings.NewReader(sp.body), string(op)); err != nil {
			t.Errorf("script %s invalid: %v", op, err)
		}
	}
	for _, c := range []struct {
		cmd  string
		op   Op
		sudo bool
		args []string
	}{
		{plain(true, "install", "-d", "-o", DeployUser, "-m", "755", "--", dir, dir+"/nginx"), OpPrepareDirs, true, []string{dir, dir + "/nginx"}},
		{plain(true, "rm", "-f", "--", dir+"/a.txt", dir+"/it's"), OpRemove, true, []string{dir + "/a.txt", dir + "/it's"}},
		{plain(true, "rm", "-rf", "--", dir), OpRemoveDir, true, []string{dir}},
		{cmdRun(dir, "./issue-cert.sh --now"), OpRun, true, []string{dir, "./issue-cert.sh --now"}},
		{cmdCompose(dir, "pull", "--quiet"), OpComposePull, true, []string{dir}},
		{cmdCompose(dir, "up", "-d", "--remove-orphans", "--quiet-pull"), OpComposeUp, true, []string{dir}},
		{cmdCompose(dir, "down", "-v"), OpComposeDown, true, []string{dir, "true"}},
		{cmdCompose(dir, "down"), OpComposeDown, true, []string{dir, "false"}},
		{cmdCompose(dir, "ps", "--all", "--format", "json"), OpComposePS, true, []string{dir}},
		{cmdCompose(dir, "restart"), OpComposeRestart, true, []string{dir}},
		{cmdCompose(dir, "images", "--format", "json"), OpComposeImages, true, []string{dir}},
		{cmdCompose(dir, "logs", "--no-color", "--tail", "200", "xray"), OpComposeLogs, true, []string{dir, "xray"}},
		{mustHTTP(t, "https://h.example/x?y=1", "127.0.0.1"), OpHTTP, false, []string{"https://h.example/x?y=1", "127.0.0.1"}},
		{mustHTTP(t, "http://h.example/", ""), OpHTTP, false, []string{"http://h.example/", ""}},
	} {
		check(c.cmd, c.op, c.sudo, c.args)
	}
	if _, err := syntax.NewParser().Parse(strings.NewReader("cd "+quote(dir)+" && ./a.sh && ./b.sh"), "run"); err != nil {
		t.Errorf("run script invalid: %v", err)
	}
	if _, ok := Parse("rm -rf /"); ok {
		t.Error("unknown command parsed")
	}

	for _, c := range [][2]string{
		{"https://h.example:8443/", "h.example:8443:127.0.0.1"}, {"https://h.example/", "h.example:443:127.0.0.1"},
		{"http://h.example/path", "h.example:80:127.0.0.1"}, {"http://user@h.example:81/", "h.example:81:127.0.0.1"},
	} {
		if cmd := mustHTTP(t, c[0], "127.0.0.1"); !strings.Contains(cmd, "--resolve "+c[1]+" ") {
			t.Errorf("%s: %s", c[0], cmd)
		}
	}
	if _, err := cmdHTTP("ftp://x/", "127.0.0.1"); err == nil {
		t.Error("ftp accepted")
	}
	for _, u := range []string{"-o/etc/cron.d/x", "--config=/root/.ssh/id_ed25519"} {
		cmd := mustHTTP(t, u, "")
		if words, err := splitCmd(cmd); err != nil || words[len(words)-2] != "--" || words[len(words)-1] != u {
			t.Fatalf("%q: %q %v", u, words, err)
		}
		check(cmd, OpHTTP, false, []string{u, ""})
	}
	if _, ok := Parse(`curl -sk -o /dev/null -w '%{http_code}' --max-time 10 https://h.example/`); ok {
		t.Fatal("curl without -- parsed")
	}
}

func TestQuoteSplitParsersAndStats(t *testing.T) {
	nasty := []string{
		"plain", "with space", "it's", `a"b`, "$HOME", "`id`", `back\slash`, "new\nline", "tab\there", "", "'", "''", "a'b'c",
		"*?[x]", "semi;colon && and", "/opt/dir with space/x", "ünï©ode", "-n", "--", "%{http_code}",
	}
	if got, err := splitCmd(joinCmd(nasty...)); err != nil || !reflect.DeepEqual(got, nasty) || quote("/opt/proxier/x-1.yaml") != "/opt/proxier/x-1.yaml" || quote("a b") != "'a b'" {
		t.Fatalf("quote/split mismatch: %q %v", got, err)
	}
	for _, cmd := range []string{`echo "x"`, "a | b", "a && b", "echo $X", "a;b", "'open"} {
		if _, err := splitCmd(cmd); err == nil {
			t.Errorf("splitCmd(%q) should fail", cmd)
		}
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		for _, s := range nasty {
			if out, err := exec.Command(sh, "-c", "printf %s "+quote(s)).Output(); err != nil || string(out) != s {
				t.Errorf("sh read %q as %q (%v)", s, out, err)
			}
		}
	}
	for _, c := range []struct {
		found   string
		allowed []string
		ok      bool
	}{
		{"debian-12", []string{"debian-12", "ubuntu-24.04"}, true}, {"ubuntu-20.04", []string{"ubuntu-22.04+"}, false},
		{"ubuntu-22.04", []string{"ubuntu-22.04+"}, true}, {"ubuntu-24.04", []string{"ubuntu-22.04+"}, true},
		{"ubuntu-26.04", []string{"debian-12+", "ubuntu-22.04+"}, true}, {"debian-13", []string{"debian-12+", "ubuntu-22.04+"}, true},
		{"debian-13", []string{"ubuntu-22.04+"}, false}, {"ubuntu-9.04", []string{"ubuntu-22.04+"}, false}, {"alpine-3.20", nil, true},
	} {
		if osAllowed(c.found, c.allowed) != c.ok {
			t.Errorf("osAllowed(%q, %q) != %v", c.found, c.allowed, c.ok)
		}
	}
	if parseOS("PRETTY_NAME=\"Debian GNU/Linux 12\"\nID=debian\nVERSION_ID=\"12\"\n") != "debian-12" ||
		parseArch("x86_64\n") != "amd64" || parseArch("aarch64") != "arm64" || parseArch("riscv64") != "riscv64" {
		t.Error("parseOS/parseArch")
	}
	if ls := parseListeners("LISTEN 0 511 0.0.0.0:443 0.0.0.0:* users:((\"nginx\",pid=812,fd=6))\nLISTEN 0 4096 [::]:80 [::]:* \n"); len(ls) != 2 || ls[0].Port != 443 || ls[0].Describe() != "nginx (pid 812)" || ls[1].Port != 80 || ls[1].Describe() != "an unknown process" {
		t.Errorf("parseListeners = %+v", ls)
	}
	for dir, want := range map[string]bool{
		"/opt/proxier": true, "/opt/proxier/nl": true, "/": false, "/opt": false, "/opt/": false,
		"opt/proxier": false, "/opt/../etc": false, "/opt//proxier": false, "": false, "/opt/proxier/./a": false,
	} {
		if stackDirOK(dir) != want {
			t.Errorf("stackDirOK(%q) != %v", dir, want)
		}
	}

	const statsOut = "##loadavg\n0.42 0.30 0.25 1/200 1234\n##stat\ncpu  1000 10 500 8000 100 0 20 0 0 0\n" +
		"##meminfo\nMemTotal: 2000000 kB\nMemAvailable: 1500000 kB\n##df\nFilesystem 1-blocks Used Available Capacity Mounted\n" +
		"/dev/vda1 20000000000 5000000000 15000000000 25% /\n##route\ndefault via 10.0.0.1 dev eth0 proto dhcp\n##netdev\n" +
		"lo: 111111 100 0 0 0 0 0 0 111111 100 0 0 0 0 0 0\neth0: 5000000 4000 0 0 0 0 0 0 7000000 3000 0 0 0 0 0 0\n" +
		"docker0: 900000 500 0 0 0 0 0 0 800000 400 0 0 0 0 0 0\n##uptime\n12345.67 23456.78\n##docker\n" +
		"/stack-nginx-1|running|0|nginx:stable-alpine\n/stack-xray-1|restarting|3|ghcr.io/xtls/xray-core:latest\n"
	if r, err := parseStats(statsOut); err != nil || r.Iface != "eth0" || r.RXBytes != 5000000 || r.TXBytes != 7000000 ||
		r.Load1 != 0.42 || r.CPUTotal != 9630 || r.CPUBusy != 1530 || r.MemTotal != 2000000*1024 || r.MemUsed != 500000*1024 ||
		r.DiskTotal != 20000000000 || r.DiskUsed != 5000000000 || r.Uptime != 12345.67 ||
		len(r.Containers) != 2 || r.Containers[1].Name != "stack-xray-1" || r.Containers[1].Restarts != 3 || r.Containers[1].State != "restarting" {
		t.Errorf("stats = %+v %v", r, err)
	}
	if r, err := parseStats(statsOut[:strings.Index(statsOut, "##docker")] + "##docker\n"); err != nil || len(r.Containers) != 0 {
		t.Fatalf("without docker: %v %+v", err, r.Containers)
	}
	if _, err := parseStats("##loadavg\n0.1 0 0 1/1 1\n"); err == nil {
		t.Error("missing section accepted")
	}
}
