package remote_test

import (
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"mvdan.cc/sh/v3/syntax"
)

func mustHTTP(t *testing.T, url, resolve string) string {
	t.Helper()
	cmd, err := remote.CmdHTTP(url, resolve)
	if err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestEveryCommandParsesBack(t *testing.T) {
	dir := "/opt/proxier/my stack"
	for _, c := range []struct {
		cmd  string
		op   remote.Op
		sudo bool
		args []string
	}{
		{remote.CmdOSRelease(), remote.OpOSRelease, false, nil},
		{remote.CmdArch(), remote.OpArch, false, nil},
		{remote.CmdListeners(), remote.OpListeners, false, nil},
		{remote.CmdEnsureUser(), remote.OpEnsureUser, false, nil},
		{remote.CmdInstallSudoers(), remote.OpInstallSudoer, false, nil},
		{remote.CmdInstallKeys(), remote.OpInstallKeys, false, nil},
		{remote.CmdSudoCheck(), remote.OpSudoCheck, true, nil},
		{remote.CmdSSHDDropin(), remote.OpSSHDDropin, true, nil},
		{remote.CmdSSHDReload(), remote.OpSSHDReload, true, nil},
		{remote.CmdSSHDRollback(), remote.OpSSHDRollback, true, nil},
		{remote.CmdHushlogin(), remote.OpHushlogin, false, nil},
		{remote.CmdApt(), remote.OpApt, true, nil},
		{remote.CmdBBR(), remote.OpBBR, true, nil},
		{remote.CmdDockerCheck(), remote.OpDockerCheck, true, nil},
		{remote.CmdDockerInstall(), remote.OpDockerInstall, true, nil},
		{remote.CmdFirewall([]string{"22/tcp", "443/tcp"}), remote.OpFirewall, true, []string{"22/tcp", "443/tcp"}},
		{remote.CmdPrepareDirs("proxier", []string{dir, dir + "/nginx"}), remote.OpPrepareDirs, true, []string{dir, dir + "/nginx"}},
		{remote.CmdRemove([]string{dir + "/a.txt", dir + "/it's"}), remote.OpRemove, true, []string{dir + "/a.txt", dir + "/it's"}},
		{remote.CmdRemoveDir(dir), remote.OpRemoveDir, true, []string{dir}},
		{remote.CmdRun(dir, "./issue-cert.sh --now"), remote.OpRun, true, []string{dir, "./issue-cert.sh --now"}},
		{remote.CmdComposePull(dir), remote.OpComposePull, true, []string{dir}},
		{remote.CmdComposeUp(dir), remote.OpComposeUp, true, []string{dir}},
		{remote.CmdComposeDown(dir, true), remote.OpComposeDown, true, []string{dir, "true"}},
		{remote.CmdComposeDown(dir, false), remote.OpComposeDown, true, []string{dir, "false"}},
		{remote.CmdComposePS(dir), remote.OpComposePS, true, []string{dir}},
		{remote.CmdComposeRestart(dir), remote.OpComposeRestart, true, []string{dir}},
		{remote.CmdComposeImages(dir), remote.OpComposeImages, true, []string{dir}},
		{remote.CmdComposeLogs(dir, "xray"), remote.OpComposeLogs, true, []string{dir, "xray"}},
		{remote.CmdReboot(), remote.OpReboot, true, nil},
		{remote.CmdBootID(), remote.OpBootID, false, nil},
		{mustHTTP(t, "https://h.example/x?y=1", "127.0.0.1"), remote.OpHTTP, false, []string{"https://h.example/x?y=1", "127.0.0.1"}},
		{mustHTTP(t, "http://h.example/", ""), remote.OpHTTP, false, []string{"http://h.example/", ""}},
		{remote.CmdCertExpiry(dir + "/c.pem"), remote.OpCertExpiry, true, []string{dir + "/c.pem"}},
		{remote.CmdDisk(), remote.OpDisk, false, nil},
		{remote.CmdStats("/opt/stack"), remote.OpStats, true, []string{"/opt/stack"}},
	} {
		got, ok := remote.Parse(c.cmd)
		if !ok || got.Op != c.op || got.Sudo != c.sudo || !slices.Equal(got.Args, c.args) {
			t.Errorf("Parse(%s) = %+v, %v; want %s sudo=%v args=%q", c.cmd, got, ok, c.op, c.sudo, c.args)
		}
	}
	if _, ok := remote.Parse("rm -rf /"); ok {
		t.Error("unknown command parsed")
	}
}

func TestScriptsAreValidShell(t *testing.T) {
	dir := "/opt/proxier/x"
	for _, cmd := range []string{
		remote.CmdEnsureUser(), remote.CmdInstallSudoers(), remote.CmdInstallKeys(), remote.CmdSSHDDropin(), remote.CmdSSHDReload(),
		remote.CmdSSHDRollback(), remote.CmdApt(), remote.CmdBBR(), remote.CmdDockerInstall(), remote.CmdFirewall([]string{"22/tcp"}),
		remote.CmdCertExpiry(dir + "/c.pem"), remote.CmdStats(dir), remote.CmdRun(dir, "./a.sh && ./b.sh"),
	} {
		words, err := remote.Split(cmd)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.Index(words, "-c")
		if i < 0 || i+1 >= len(words) {
			t.Fatalf("no script in %s", cmd)
		}
		if _, err := syntax.NewParser().Parse(strings.NewReader(words[i+1]), "script"); err != nil {
			t.Errorf("script %v does not parse: %v\n%s", words[i+3:], err, words[i+1])
		}
	}
}

func TestHTTPCommand(t *testing.T) {
	for _, c := range []struct{ url, want string }{
		{"https://h.example:8443/", "h.example:8443:127.0.0.1"},
		{"https://h.example/", "h.example:443:127.0.0.1"},
		{"http://h.example/path", "h.example:80:127.0.0.1"},
		{"http://user@h.example:81/", "h.example:81:127.0.0.1"},
	} {
		if cmd := mustHTTP(t, c.url, "127.0.0.1"); !strings.Contains(cmd, "--resolve "+c.want+" ") {
			t.Errorf("%s: %s", c.url, cmd)
		}
	}
	if _, err := remote.CmdHTTP("ftp://x/", "127.0.0.1"); err == nil {
		t.Error("ftp accepted")
	}
	for _, u := range []string{"-o/etc/cron.d/x", "--config=/root/.ssh/id_ed25519"} {
		cmd := mustHTTP(t, u, "")
		words, err := remote.Split(cmd)
		if err != nil || len(words) < 2 || words[len(words)-2] != "--" || words[len(words)-1] != u {
			t.Fatalf("%q: %q %v", u, words, err)
		}
		if c, ok := remote.Parse(cmd); !ok || c.Op != remote.OpHTTP || c.Args[0] != u {
			t.Fatalf("%q: %+v %v", u, c, ok)
		}
	}
	if _, ok := remote.Parse(`curl -sk -o /dev/null -w '%{http_code}' --max-time 10 https://h.example/`); ok {
		t.Fatal("curl without -- parsed")
	}
}

func TestQuoteAndSplit(t *testing.T) {
	nasty := []string{
		"plain", "with space", "it's", `a"b`, "$HOME", "`id`", `back\slash`, "new\nline", "tab\there", "", "'", "''", "a'b'c",
		"*?[x]", "semi;colon && and", "/opt/dir with space/x", "ünï©ode", "-n", "--", "%{http_code}",
	}
	if got, err := remote.Split(remote.Join(nasty...)); err != nil || !reflect.DeepEqual(got, nasty) {
		t.Fatalf("round trip: %q, %v", got, err)
	}
	if remote.Quote("/opt/proxier/x-1.yaml") != "/opt/proxier/x-1.yaml" || remote.Quote("a b") != "'a b'" {
		t.Error("quoting is not minimal")
	}
	for _, cmd := range []string{`echo "x"`, "a | b", "a && b", "echo $X", "a;b", "'open"} {
		if _, err := remote.Split(cmd); err == nil {
			t.Errorf("Split(%q) should fail", cmd)
		}
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		for _, s := range nasty {
			if out, err := exec.Command(sh, "-c", "printf %s "+remote.Quote(s)).Output(); err != nil || string(out) != s {
				t.Errorf("sh read %q as %q (%v)", s, out, err)
			}
		}
	}
}

func TestOSArchListenersAndStackDir(t *testing.T) {
	for _, c := range []struct {
		found   string
		allowed []string
		ok      bool
	}{
		{"debian-12", []string{"debian-12", "ubuntu-24.04"}, true},
		{"ubuntu-20.04", []string{"ubuntu-22.04+"}, false},
		{"ubuntu-22.04", []string{"ubuntu-22.04+"}, true},
		{"ubuntu-24.04", []string{"ubuntu-22.04+"}, true},
		{"ubuntu-26.04", []string{"debian-12+", "ubuntu-22.04+"}, true},
		{"debian-13", []string{"debian-12+", "ubuntu-22.04+"}, true},
		{"debian-13", []string{"ubuntu-22.04+"}, false},
		{"ubuntu-9.04", []string{"ubuntu-22.04+"}, false},
		{"alpine-3.20", nil, true},
	} {
		if got := remote.OSAllowed(c.found, c.allowed); got != c.ok {
			t.Errorf("OSAllowed(%q, %q) = %v", c.found, c.allowed, got)
		}
	}
	if remote.ParseOS("PRETTY_NAME=\"Debian GNU/Linux 12\"\nID=debian\nVERSION_ID=\"12\"\n") != "debian-12" ||
		remote.ParseArch("x86_64\n") != "amd64" || remote.ParseArch("aarch64") != "arm64" || remote.ParseArch("riscv64") != "riscv64" {
		t.Error("ParseOS/ParseArch")
	}
	ls := remote.ParseListeners("LISTEN 0 511 0.0.0.0:443 0.0.0.0:* users:((\"nginx\",pid=812,fd=6))\nLISTEN 0 4096 [::]:80 [::]:* \n")
	if len(ls) != 2 || ls[0].Port != 443 || ls[0].Describe() != "nginx (pid 812)" || ls[1].Port != 80 || ls[1].Describe() != "an unknown process" {
		t.Errorf("ParseListeners = %+v", ls)
	}
	for dir, want := range map[string]bool{
		"/opt/proxier": true, "/opt/proxier/nl": true, "/": false, "/opt": false, "/opt/": false,
		"opt/proxier": false, "/opt/../etc": false, "/opt//proxier": false, "": false, "/opt/proxier/./a": false,
	} {
		if got := remote.StackDirOK(dir); got != want {
			t.Errorf("StackDirOK(%q) = %v, want %v", dir, got, want)
		}
	}
}

func TestParseStats(t *testing.T) {
	const statsOut = "##loadavg\n0.42 0.30 0.25 1/200 1234\n##stat\ncpu  1000 10 500 8000 100 0 20 0 0 0\n" +
		"##meminfo\nMemTotal: 2000000 kB\nMemAvailable: 1500000 kB\n##df\nFilesystem 1-blocks Used Available Capacity Mounted\n" +
		"/dev/vda1 20000000000 5000000000 15000000000 25% /\n##route\ndefault via 10.0.0.1 dev eth0 proto dhcp\n##netdev\n" +
		"lo: 111111 100 0 0 0 0 0 0 111111 100 0 0 0 0 0 0\neth0: 5000000 4000 0 0 0 0 0 0 7000000 3000 0 0 0 0 0 0\n" +
		"docker0: 900000 500 0 0 0 0 0 0 800000 400 0 0 0 0 0 0\n##uptime\n12345.67 23456.78\n##docker\n" +
		"/stack-nginx-1|running|0|nginx:stable-alpine\n/stack-xray-1|restarting|3|ghcr.io/xtls/xray-core:latest\n"
	r, err := remote.ParseStats(statsOut)
	if err != nil {
		t.Fatal(err)
	}
	if r.Iface != "eth0" || r.RXBytes != 5000000 || r.TXBytes != 7000000 ||
		r.Load1 != 0.42 || r.CPUTotal != 9630 || r.CPUBusy != 1530 ||
		r.MemTotal != 2000000*1024 || r.MemUsed != 500000*1024 ||
		r.DiskTotal != 20000000000 || r.DiskUsed != 5000000000 || r.Uptime != 12345.67 ||
		len(r.Containers) != 2 || r.Containers[1].Name != "stack-xray-1" || r.Containers[1].Restarts != 3 || r.Containers[1].State != "restarting" {
		t.Errorf("stats = %+v", r)
	}
	if r, err := remote.ParseStats(statsOut[:strings.Index(statsOut, "##docker")] + "##docker\n"); err != nil || len(r.Containers) != 0 {
		t.Fatalf("without docker: %v %+v", err, r.Containers)
	}
	if _, err := remote.ParseStats("##loadavg\n0.1 0 0 1/1 1\n"); err == nil {
		t.Error("missing section accepted")
	}
}
