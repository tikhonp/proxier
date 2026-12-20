// Package routerostest is a fake RouterOS 7 router (and jump host) on sshxtest.Server.
package routerostest

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"golang.org/x/crypto/ssh"
)

type dnsRow struct {
	routeros.DNSEntry
	List string
}
type listRow struct {
	List, Address, Comment string
	Dynamic                bool
}
type failAt struct {
	k   int
	out string
}

type Router struct {
	Server *sshxtest.Server
	Addr   string

	t                        testing.TB
	mu                       sync.Mutex
	version, board, identity string
	forwarders               map[string]bool
	dns                      []dnsRow
	list                     []listRow
	dnsDelay                 time.Duration
	imports, commands        []string
	bodies                   [][]byte
	failAt                   map[int]failAt
	dropAdds                 map[string]int
	holds                    map[int]chan struct{}
	releases                 map[int]func()
	running                  map[int]string
	ended                    []int
	denyEnd                  bool
	forget, lose             map[int]bool
	onImport                 func(n int)
}

func New(t *testing.T, authorized ssh.PublicKey) *Router {
	t.Helper()
	srv := sshxtest.NewServer(t, authorized)
	srv.BreakOnGlobalRequest(true)
	r := &Router{
		Server: srv, Addr: srv.Addr, t: t, version: "7.24.5 (stable)", board: "RB5009UG+S+", identity: "MikroTik",
		forwarders: map[string]bool{routeros.Defaults.Forwarder: true}, failAt: map[int]failAt{}, dropAdds: map[string]int{},
		holds: map[int]chan struct{}{}, releases: map[int]func(){}, running: map[int]string{}, forget: map[int]bool{}, lose: map[int]bool{},
		list: []listRow{
			{List: routeros.Defaults.List, Address: "dns.google", Comment: "mtvpn:doh"},
			{List: routeros.Defaults.List, Address: "core.telegram.org", Comment: "mtvpn:tg-fetch"},
		},
	}
	srv.HandleFunc(func(_, cmd string) bool { _, ok := routeros.Parse(cmd); return ok }, r.handle)
	return r
}

func Jump(t *testing.T, authorized ssh.PublicKey) *sshxtest.Server {
	t.Helper()
	s := sshxtest.NewServer(t, authorized)
	s.AllowForwarding()
	return s
}

func (r *Router) lock(fn func()) { r.mu.Lock(); defer r.mu.Unlock(); fn() }

func (r *Router) handle(s *sshxtest.Session) int {
	call, _ := routeros.Parse(s.Command)
	r.lock(func() { r.commands = append(r.commands, call.Kind) })
	var out string
	switch call.Kind {
	case "check":
		r.lock(func() {
			fwd, pin, entries := store.Pick(r.forwarders[call.Names.Forwarder], 1, 0), 0, 0
			for _, e := range r.list {
				if e.List == call.Names.List && !e.Dynamic {
					entries++
					if e.Comment == "mtvpn:doh" {
						pin++
					}
				}
			}
			out = fmt.Sprintf("version|%s\r\nboard|%s\r\nidentity|%s\r\nforwarder|%d\r\npin|%d\r\nentries|%d\r\n", r.version, r.board, r.identity, fwd, pin, entries)
		})
	case "read-dns":
		var delay time.Duration
		r.lock(func() { delay = r.dnsDelay })
		time.Sleep(delay)
		var b strings.Builder
		r.lock(func() {
			for _, d := range r.dns {
				if d.List == call.Names.List {
					fmt.Fprintf(&b, "%s|%s|%t|%s|%s\r\n", d.Comment, d.Name, d.Subdomain, d.Type, d.ForwardTo)
				}
			}
		})
		out = b.String()
	case "read-list":
		var b strings.Builder
		r.lock(func() {
			for _, e := range r.list {
				if e.List == call.Names.List && !e.Dynamic {
					fmt.Fprintf(&b, "%s|%s\r\n", e.Comment, e.Address)
				}
			}
		})
		out = b.String()
	case "end-jobs":
		out = r.endJobs(call.User)
	case "import":
		_, _ = io.WriteString(s.Stdout, r.runImport(call.File, s.User))
		var hook func(int)
		var n int
		var forget, lose bool
		r.lock(func() {
			hook, n, forget, lose = r.onImport, len(r.imports), r.forget[len(r.imports)], r.lose[len(r.imports)]
		})
		if hook != nil {
			hook(n)
		}
		if forget {
			s.Freeze()
		}
		return store.Pick(lose, sshxtest.NoExitStatus, 0)
	case "remove-file":
		_ = os.Remove(filepath.Join(r.Server.Dir(), call.File))
	case "remove-sync-files":
		for _, f := range r.Files() {
			if strings.HasPrefix(f, "proxier-sync-") {
				_ = os.Remove(filepath.Join(r.Server.Dir(), f))
			}
		}
	}
	_, _ = io.WriteString(s.Stdout, out)
	return 0
}

func (r *Router) endJobs(user string) string {
	var release []func()
	var denied bool
	r.lock(func() {
		if denied = r.denyEnd; denied {
			return
		}
		for n, u := range r.running {
			if u == user {
				r.ended, release = append(r.ended, n), append(release, r.releases[n])
				delete(r.running, n)
			}
		}
	})
	if denied {
		return "not enough permissions (9) (/system/script/job/remove; line 1)\r\n"
	}
	for _, f := range release {
		f()
	}
	return ""
}

func (r *Router) runImport(file, user string) string {
	body, err := os.ReadFile(filepath.Join(r.Server.Dir(), file))
	var n int
	var hold chan struct{}
	r.lock(func() {
		r.imports, r.bodies = append(r.imports, file), append(r.bodies, body)
		n = len(r.imports)
		if hold = r.holds[n]; hold != nil {
			r.running[n] = user
		}
	})
	if hold != nil {
		<-hold
		var ended bool
		r.lock(func() { ended = slices.Contains(r.ended, n); delete(r.running, n) })
		if ended {
			return ""
		}
	}
	if err != nil {
		return "failure: no such file " + file + "\r\n"
	}
	var out string
	r.lock(func() {
		ops, perr := routeros.ParseScript(body)
		if perr != nil {
			out = "syntax error (line 1 column 1)\r\n"
			return
		}
		limit, tail := len(ops), routeros.Success
		if f, ok := r.failAt[n]; ok {
			limit, tail = min(max(f.k-1, 0), len(ops)), f.out
		}
		for _, op := range ops[:limit] {
			r.apply(op)
		}
		out = tail + "\r\n"
	})
	return out
}

func (r *Router) apply(op routeros.Op) {
	l := op.Names.List
	if op.Kind == "remove" || op.Kind == "update" {
		r.dns = slices.DeleteFunc(r.dns, func(d dnsRow) bool { return d.List == l && d.Comment == op.Tag })
		r.list = slices.DeleteFunc(r.list, func(e listRow) bool { return e.List == l && e.Comment == op.Tag && !e.Dynamic })
		if op.Kind == "remove" {
			return
		}
	}
	ours := make(map[string]bool, len(op.Entries))
	for _, e := range op.Entries {
		ours[e.Name] = true
	}
	r.dns = slices.DeleteFunc(r.dns, func(d dnsRow) bool { return d.List == l && d.Type == "FWD" && ours[d.Name] })
	r.list = slices.DeleteFunc(r.list, func(e listRow) bool {
		return e.List == l && !e.Dynamic && ours[e.Address] && !strings.HasPrefix(e.Comment, routeros.InfraPrefix)
	})
	for _, e := range op.Entries {
		r.dns = append(r.dns, dnsRow{List: l, DNSEntry: routeros.DNSEntry{Comment: op.Tag, Name: e.Name, Type: "FWD", ForwardTo: op.Names.Forwarder, Subdomain: !e.Exact}})
		if r.dropAdds[op.Tag] > 0 {
			r.dropAdds[op.Tag]--
		} else if !slices.ContainsFunc(r.list, func(x listRow) bool { return x.List == l && x.Address == e.Name }) {
			r.list = append(r.list, listRow{List: l, Address: e.Name, Comment: op.Tag})
		}
	}
}

func (r *Router) Seed(tag string, entries ...routeros.Entry) {
	r.lock(func() { r.apply(routeros.Op{Kind: "update", Tag: tag, Names: routeros.Defaults, Entries: entries}) })
}
func (r *Router) SeedUntagged(name string, exact bool) {
	r.lock(func() {
		r.dns = append(r.dns, dnsRow{List: routeros.Defaults.List, DNSEntry: routeros.DNSEntry{Name: name, Type: "FWD", ForwardTo: routeros.Defaults.Forwarder, Subdomain: !exact}})
		r.list = append(r.list, listRow{List: routeros.Defaults.List, Address: name})
	})
}
func (r *Router) DeleteEntries(tag string, n int) {
	r.lock(func() {
		gone := map[string]bool{}
		r.dns = slices.DeleteFunc(r.dns, func(d dnsRow) bool {
			if d.Comment == tag && len(gone) < n {
				gone[d.Name] = true
				return true
			}
			return false
		})
		r.list = slices.DeleteFunc(r.list, func(e listRow) bool { return e.Comment == tag && gone[e.Address] })
	})
}
func (r *Router) DuplicateEntries(tag string) {
	r.lock(func() {
		for _, d := range r.dns {
			if d.Comment == tag {
				r.dns = append(r.dns, d)
			}
		}
	})
}
func (r *Router) EditForwardTo(tag, name, to string) {
	r.lock(func() {
		for i := range r.dns {
			if r.dns[i].Comment == tag && r.dns[i].Name == name {
				r.dns[i].ForwardTo = to
			}
		}
	})
}
func (r *Router) Tag(tag string) (dns []routeros.DNSEntry, list []routeros.ListEntry) {
	r.lock(func() {
		for _, d := range r.dns {
			if d.List == routeros.Defaults.List && d.Comment == tag {
				dns = append(dns, d.DNSEntry)
			}
		}
		for _, e := range r.list {
			if e.List == routeros.Defaults.List && e.Comment == tag && !e.Dynamic {
				list = append(list, routeros.ListEntry{Comment: e.Comment, Address: e.Address})
			}
		}
	})
	return dns, list
}
func (r *Router) Names(tag string) []string {
	dns, _ := r.Tag(tag)
	out := store.Map(dns, func(d routeros.DNSEntry) string { return d.Name })
	slices.Sort(out)
	return out
}
func (r *Router) Tags() []string {
	seen := map[string]bool{}
	r.lock(func() {
		for _, d := range r.dns {
			if d.List == routeros.Defaults.List && d.Comment != "" {
				seen[d.Comment] = true
			}
		}
	})
	return slices.Sorted(maps.Keys(seen))
}
func (r *Router) Untagged() int { dns, list := r.Tag(""); return len(dns) + len(list) }
func (r *Router) Holds(name string) (ok bool) {
	r.lock(func() { ok = slices.ContainsFunc(r.dns, func(d dnsRow) bool { return d.Name == name }) })
	return ok
}
func (r *Router) Files() []string {
	entries, err := os.ReadDir(r.Server.Dir())
	if err != nil {
		r.t.Fatal(err)
	}
	out := store.Map(entries, func(e os.DirEntry) string { return e.Name() })
	slices.Sort(out)
	return out
}
func (r *Router) Imports() (out []string)  { r.lock(func() { out = slices.Clone(r.imports) }); return }
func (r *Router) Commands() (out []string) { r.lock(func() { out = slices.Clone(r.commands) }); return }
func (r *Router) Ended() (out []int)       { r.lock(func() { out = slices.Clone(r.ended) }); return }
func (r *Router) Import(n int) (b []byte) {
	r.lock(func() {
		if n < 1 || n > len(r.bodies) {
			r.t.Fatalf("routerostest: no import %d (%d so far)", n, len(r.bodies))
		}
		b = r.bodies[n-1]
	})
	return b
}
func (r *Router) OnImport(fn func(n int)) { r.lock(func() { r.onImport = fn }) }
func (r *Router) FailAtBlock(n, k int, out string) {
	r.lock(func() { r.failAt[n] = failAt{k: k, out: out} })
}
func (r *Router) NoFTP()                         { r.Server.RefuseUploads(true) }
func (r *Router) DropListAdds(tag string, n int) { r.lock(func() { r.dropAdds[tag] += n }) }
func (r *Router) DenyEndJobs()                   { r.lock(func() { r.denyEnd = true }) }
func (r *Router) ForgetImport(n int)             { r.lock(func() { r.forget[n] = true }) }
func (r *Router) LoseImport(n int)               { r.lock(func() { r.lose[n] = true }) }
func (r *Router) SlowDNSRead(d time.Duration)    { r.lock(func() { r.dnsDelay = d }) }
func (r *Router) NoForwarder()                   { r.lock(func() { r.forwarders = map[string]bool{} }) }
func (r *Router) Offline(off bool)               { r.Server.Refuse(off) }
func (r *Router) Hold(n int) (release func()) {
	ch := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(ch) }) }
	r.lock(func() { r.holds[n], r.releases[n] = ch, release })
	r.t.Cleanup(release)
	return release
}
