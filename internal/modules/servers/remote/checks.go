package remote

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

type Thresholds struct {
	CertWarnDays             int
	DiskWarnPct, DiskFailPct float64
	Now                      func() time.Time
}

var DefaultThresholds = Thresholds{CertWarnDays: 14, DiskWarnPct: 10, DiskFailPct: 2}

type CheckResult struct {
	Kind, Message string
	Pass, Low     bool
	ExpiringDays  int
	FreePct       float64
	DaysLeft      int
	HasDaysLeft   bool
}

func SelfCheck(ctx context.Context, env Env, c Conn, dir string, checks []manifest.Check, th Thresholds) (out []CheckResult, err error) {
	if th.Now == nil {
		th.Now = time.Now
	}
	for _, ch := range checks {
		r, err := runCheck(ctx, env, c, dir, ch, th)
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

func SelfCheckReport(ctx context.Context, env Env, c Conn, dir string, checks []manifest.Check, th Thresholds) error {
	results, err := SelfCheck(ctx, env, c, dir, checks, th)
	if err != nil {
		return err
	}
	var bad []string
	for _, res := range results {
		if res.Pass {
			env.info("Check %s passed: %s", res.Kind, res.Message)
			continue
		}
		if env.Log != nil {
			env.Log.Error("Check %s failed: %s", res.Kind, res.Message)
		}
		bad = append(bad, res.Kind+": "+res.Message)
	}
	if len(bad) > 0 {
		return fmt.Errorf("the self-check failed: %s", strings.Join(bad, "; "))
	}
	return nil
}

func runCheck(ctx context.Context, env Env, c Conn, dir string, ch manifest.Check, th Thresholds) (r CheckResult, err error) {
	r.Kind = ch.Kind
	run := func(what, cmd string, o RunOpts) (string, bool) {
		out, rerr := env.run(ctx, c, what, cmd, o)
		if rerr == nil {
			return out, true
		}
		if isExit(rerr) {
			r.Message = rerr.Error()
		} else {
			err = rerr
		}
		return "", false
	}
	switch ch.Kind {
	case "compose-running":
		if out, ok := run("docker compose ps", CmdComposePS(dir), RunOpts{}); ok {
			r.Pass, r.Message = composeRunning(out)
		}
	case "http-local":
		url, _ := ch.Args["url"].(string)
		want := statusArg(ch.Args)
		cmd, cerr := CmdHTTP(url, "127.0.0.1")
		if cerr != nil {
			r.Message = cerr.Error()
			return r, nil
		}
		out, rerr := env.run(ctx, c, "request "+url, cmd, RunOpts{})
		if rerr != nil && !isExit(rerr) {
			return r, rerr
		}
		if code := strings.TrimSpace(out); code == strconv.Itoa(want) {
			r.Pass, r.Message = true, url+" answered "+code
		} else {
			if code == "" || code == "000" {
				code = "no answer"
			}
			r.Message = fmt.Sprintf("%s answered %s, expected %d", url, code, want)
		}
	case "cert-expiry":
		file, _ := ch.Args["file"].(string)
		if !strings.HasPrefix(file, "/") {
			file = path.Join(dir, file)
		}
		res, rerr := c.Run(ctx, env.elevated(CmdCertExpiry(file)), sshx.RunOptions{})
		if rerr != nil {
			return r, rerr
		}
		switch {
		case res.ExitCode == 3:
			r.Message = "the certificate " + file + " is missing"
		case res.ExitCode != 0:
			r.Message = "cannot read the certificate: " + TailLines(3, res.Stderr, res.Stdout)
		default:
			if end, perr := parseEndDate(string(res.Stdout)); perr != nil {
				r.Message = perr.Error()
			} else {
				left := end.Sub(th.Now())
				r.DaysLeft, r.HasDaysLeft = int(left.Hours()/24), true
				switch {
				case left <= 0:
					r.Message = "the certificate expired on " + end.Format("2006-01-02")
				case r.DaysLeft < th.CertWarnDays:
					r.Pass, r.ExpiringDays, r.Message = true, r.DaysLeft, fmt.Sprintf("the certificate expires in %d days", r.DaysLeft)
				default:
					r.Pass, r.Message = true, fmt.Sprintf("the certificate is valid for %d more days", r.DaysLeft)
				}
			}
		}
	case "disk-free":
		if out, ok := run("df", CmdDisk(), RunOpts{}); ok {
			if free, perr := ParseDiskFree(out); perr != nil {
				r.Message = perr.Error()
			} else if r.FreePct = free; free < th.DiskFailPct {
				r.Message = fmt.Sprintf("only %.0f%% of the disk is free", free)
			} else {
				r.Pass, r.Low, r.Message = true, free < th.DiskWarnPct, fmt.Sprintf("%.0f%% of the disk is free", free)
			}
		}
	case "run":
		cmd, _ := ch.Args["run"].(string)
		if _, ok := run("run "+firstWord(cmd), CmdRun(dir, cmd), RunOpts{Timeout: durationArg(ch.Args, "timeout", defaultRunTimeout)}); ok {
			r.Pass, r.Message = true, cmd+" exited 0"
		}
	default:
		r.Message = "unknown check " + ch.Kind
	}
	return r, err
}

func composeRunning(out string) (bool, string) {
	items, err := decodeComposeJSON[struct{ Service, Name, State, Health string }](out)
	if err != nil {
		return false, "cannot read docker compose ps: " + err.Error()
	}
	if len(items) == 0 {
		return false, "no containers are running"
	}
	var bad []string
	for _, it := range items {
		name := cmp.Or(it.Service, it.Name)
		if it.State != "running" {
			bad = append(bad, name+": "+it.State)
		} else if it.Health != "" && it.Health != "healthy" {
			bad = append(bad, name+": "+it.Health)
		}
	}
	if len(bad) > 0 {
		return false, strings.Join(bad, ", ")
	}
	return true, fmt.Sprintf("%d containers running", len(items))
}

func parseEndDate(out string) (time.Time, error) {
	_, v, ok := strings.Cut(strings.TrimSpace(out), "notAfter=")
	if !ok {
		return time.Time{}, fmt.Errorf("cannot read the certificate's end date from %q", strings.TrimSpace(out))
	}
	t, err := time.Parse("Jan _2 15:04:05 2006 MST", strings.TrimSpace(v))
	if err != nil {
		return time.Time{}, fmt.Errorf("cannot read the certificate's end date %q", strings.TrimSpace(v))
	}
	return t, nil
}

func ParseDiskFree(out string) (float64, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		return 0, fmt.Errorf("cannot read df output")
	}
	f := strings.Fields(lines[len(lines)-1])
	if len(f) < 4 {
		return 0, fmt.Errorf("cannot read df output")
	}
	used, e1 := strconv.ParseFloat(f[2], 64)
	avail, e2 := strconv.ParseFloat(f[3], 64)
	if e1 != nil || e2 != nil || used+avail <= 0 {
		return 0, fmt.Errorf("cannot read df output")
	}
	return avail / (used + avail) * 100, nil
}

func decodeComposeJSON[T any](out string) (items []T, err error) {
	if out = strings.TrimSpace(out); strings.HasPrefix(out, "[") {
		return items, json.Unmarshal([]byte(out), &items)
	}
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			var it T
			if err := json.Unmarshal([]byte(line), &it); err != nil {
				return nil, err
			}
			items = append(items, it)
		}
	}
	return items, nil
}

type Container struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Restarts int    `json:"restarts"`
	Image    string `json:"image"`
}
type StatsReading struct {
	Load1, Uptime       float64
	CPUBusy, CPUTotal   uint64
	MemUsed, MemTotal   int64
	DiskUsed, DiskTotal int64
	Iface               string
	RXBytes, TXBytes    uint64
	Containers          []Container
}

func Stats(ctx context.Context, env Env, c Conn, dir string) (StatsReading, error) {
	out, err := env.run(ctx, c, "read stats", CmdStats(dir), RunOpts{})
	if err != nil {
		return StatsReading{}, err
	}
	return ParseStats(out)
}

func ParseStats(out string) (r StatsReading, err error) {
	sec, cur := map[string][]string{}, ""
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimRight(line, "\r"); strings.HasPrefix(line, "##") {
			cur, sec[line[2:]] = line[2:], nil
		} else if cur != "" && strings.TrimSpace(line) != "" {
			sec[cur] = append(sec[cur], line)
		}
	}
	for _, req := range []string{"loadavg", "stat", "meminfo", "df", "netdev", "uptime"} {
		if len(sec[req]) == 0 {
			return r, fmt.Errorf("stats: no %s section", req)
		}
	}
	for _, fp := range []struct {
		name string
		dst  *float64
	}{{"loadavg", &r.Load1}, {"uptime", &r.Uptime}} {
		if f := strings.Fields(sec[fp.name][0]); len(f) > 0 {
			if *fp.dst, err = strconv.ParseFloat(f[0], 64); err != nil {
				return r, fmt.Errorf("stats: %s: %w", fp.name, err)
			}
		}
	}
	f := strings.Fields(sec["stat"][0])
	if len(f) < 5 || f[0] != "cpu" {
		return r, fmt.Errorf("stats: cannot read /proc/stat")
	}
	var total, idle uint64
	for i, w := range f[1:min(len(f), 9)] {
		n, err := strconv.ParseUint(w, 10, 64)
		if err != nil {
			return r, fmt.Errorf("stats: /proc/stat: %w", err)
		}
		total += n
		if i == 3 || i == 4 {
			idle += n
		}
	}
	r.CPUTotal, r.CPUBusy = total, total-idle

	var avail int64
	for _, line := range sec["meminfo"] {
		if f := strings.Fields(line); len(f) >= 2 {
			if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				if f[0] == "MemTotal:" {
					r.MemTotal = kb * 1024
				} else if f[0] == "MemAvailable:" {
					avail = kb * 1024
				}
			}
		}
	}
	if r.MemTotal == 0 {
		return r, fmt.Errorf("stats: cannot read /proc/meminfo")
	}
	r.MemUsed = r.MemTotal - avail

	df := strings.Fields(sec["df"][len(sec["df"])-1])
	if len(df) < 4 {
		return r, fmt.Errorf("stats: cannot read df")
	}
	t, e1 := strconv.ParseInt(df[1], 10, 64)
	u, e2 := strconv.ParseInt(df[2], 10, 64)
	if e1 != nil || e2 != nil {
		return r, fmt.Errorf("stats: cannot read df")
	}
	r.DiskTotal, r.DiskUsed = t, u

	if rt := sec["route"]; len(rt) > 0 {
		if rf := strings.Fields(rt[0]); len(rf) > 0 {
			if i := slices.Index(rf, "dev"); i >= 0 && i+1 < len(rf) {
				r.Iface = rf[i+1]
			}
		}
	}
	for _, line := range sec["netdev"] {
		if name, rest, ok := strings.Cut(line, ":"); ok && r.Iface != "" && strings.TrimSpace(name) == r.Iface {
			if nf := strings.Fields(rest); len(nf) < 9 {
				return r, fmt.Errorf("stats: cannot read /proc/net/dev")
			} else {
				r.RXBytes, _ = strconv.ParseUint(nf[0], 10, 64)
				r.TXBytes, _ = strconv.ParseUint(nf[8], 10, 64)
			}
		}
	}
	for _, line := range sec["docker"] {
		if p := strings.SplitN(line, "|", 4); len(p) == 4 {
			n, _ := strconv.Atoi(p[2])
			r.Containers = append(r.Containers, Container{strings.TrimPrefix(p[0], "/"), p[1], n, p[3]})
		}
	}
	return r, nil
}
