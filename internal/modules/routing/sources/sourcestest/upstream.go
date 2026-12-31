// Package sourcestest is one httptest server playing every routing upstream.
package sourcestest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/sources"
)

const DefaultCommit = "1111111111111111111111111111111111111111"

type Upstream struct {
	srv                    *httptest.Server
	mu                     sync.Mutex
	v2fly, files           map[string]string
	sites, groups          map[string]map[string][]string
	down, hang, exportDown map[string]bool
	fail, waiting          map[string]int
	requests, agents       []string
	commit, auth           string
	githubDown             bool
}

func New(t *testing.T) *Upstream {
	t.Helper()
	u := &Upstream{
		v2fly: map[string]string{}, files: map[string]string{}, sites: map[string]map[string][]string{},
		groups: map[string]map[string][]string{}, down: map[string]bool{}, fail: map[string]int{},
		hang: map[string]bool{}, waiting: map[string]int{}, exportDown: map[string]bool{}, commit: DefaultCommit,
	}
	u.srv = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *Upstream) Endpoints() sources.Endpoints {
	b := u.srv.URL
	return sources.Endpoints{
		V2flyRaw: b + "/v2fly/data/", GitHubAPI: b + "/github/", Codeload: b + "/codeload/",
		Portals: []sources.Portal{{Name: "main", Base: b + "/iplist/main/"}, {Name: "beta", Base: b + "/iplist/beta/"}, {Name: "russia", Base: b + "/iplist/russia/"}},
	}
}

func (u *Upstream) lock(fn func())              { u.mu.Lock(); defer u.mu.Unlock(); fn() }
func (u *Upstream) URL() string                 { return u.srv.URL }
func (u *Upstream) V2fly(name, body string)     { u.lock(func() { u.v2fly[name] = body }) }
func (u *Upstream) PortalDown(p string, d bool) { u.lock(func() { u.down[p] = d }) }
func (u *Upstream) Commit(sha string)           { u.lock(func() { u.commit = sha }) }
func (u *Upstream) GitHubDown(d bool)           { u.lock(func() { u.githubDown = d }) }
func (u *Upstream) ExportDown(p string, d bool) { u.lock(func() { u.exportDown[p] = d }) }
func (u *Upstream) Hang(path string, on bool)   { u.lock(func() { u.hang[path] = on }) }
func (u *Upstream) Auth() (a string)            { u.lock(func() { a = u.auth }); return }
func (u *Upstream) Agents() (out []string)      { u.lock(func() { out = slices.Clone(u.agents) }); return }

func (u *Upstream) Waiting(path string) (waiting bool) {
	u.lock(func() { waiting = u.waiting[path] > 0 })
	return
}

func (u *Upstream) Site(portal, group, site string, names ...string) {
	u.lock(func() {
		if u.sites[portal] == nil {
			u.sites[portal], u.groups[portal] = map[string][]string{}, map[string][]string{}
		}
		u.sites[portal][site], u.groups[portal][group] = names, append(u.groups[portal][group], site)
	})
}

func (u *Upstream) File(path, body string) string {
	path = strings.TrimPrefix(path, "/")
	u.lock(func() { u.files[path] = body })
	return u.srv.URL + "/files/" + path
}

func (u *Upstream) Fail(path string, status int) {
	u.lock(func() {
		if status == 0 {
			delete(u.fail, path)
		} else {
			u.fail[path] = status
		}
	})
}

func (u *Upstream) Requests(prefix string) (n int) {
	u.lock(func() {
		for _, p := range u.requests {
			if strings.HasPrefix(p, prefix) {
				n++
			}
		}
	})
	return n
}

func (u *Upstream) serve(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	p := r.URL.Path
	u.requests, u.agents = append(u.requests, p), append(u.agents, r.UserAgent())
	if u.hang[p] {
		u.waiting[p]++
		u.mu.Unlock()
		<-r.Context().Done()
		u.lock(func() { u.waiting[p]-- })
		return
	}
	defer u.mu.Unlock()
	if st, ok := u.fail[p]; ok {
		http.Error(w, http.StatusText(st), st)
		return
	}
	writeMap := func(m map[string]string, k string) {
		if body, ok := m[k]; ok {
			_, _ = w.Write([]byte(body))
		} else {
			http.NotFound(w, r)
		}
	}
	switch {
	case strings.HasPrefix(p, "/v2fly/data/"):
		writeMap(u.v2fly, strings.TrimPrefix(p, "/v2fly/data/"))
	case strings.HasPrefix(p, "/files/"):
		writeMap(u.files, strings.TrimPrefix(p, "/files/"))
	case strings.HasPrefix(p, "/github/"):
		u.auth = r.Header.Get("Authorization")
		switch {
		case u.githubDown:
			http.Error(w, "bad gateway", http.StatusBadGateway)
		case p != "/github/repos/v2fly/domain-list-community/commits/master" || r.Header.Get("Accept") != "application/vnd.github.sha":
			http.NotFound(w, r)
		case u.commit == "":
			http.Error(w, "server error", http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(u.commit))
		}
	case strings.HasPrefix(p, "/codeload/v2fly/domain-list-community/tar.gz/"):
		if u.githubDown {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/x-gzip")
		_, _ = w.Write(u.archive(strings.TrimPrefix(p, "/codeload/v2fly/domain-list-community/tar.gz/")))
	case strings.HasPrefix(p, "/iplist/"):
		portal, q := strings.Trim(strings.TrimPrefix(p, "/iplist/"), "/"), r.URL.Query()
		if u.down[portal] || (q.Get("format") == "custom" && u.exportDown[portal]) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		if q.Get("format") == "custom" {
			_, _ = w.Write([]byte(u.export(portal, q.Get("template"))))
			return
		}
		names := u.sites[portal][q.Get("site")]
		if g := q.Get("group"); q.Get("site") == "" && g != "" {
			for _, s := range u.groups[portal][g] {
				names = append(names, u.sites[portal][s]...)
			}
			slices.Sort(names)
		}
		_, _ = w.Write([]byte(strings.Join(names, "\n")))
	default:
		http.NotFound(w, r)
	}
}

func (u *Upstream) archive(ref string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw, top := tar.NewWriter(gz), "domain-list-community-"+ref+"/"
	_ = tw.WriteHeader(&tar.Header{Name: top, Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: top + "data/", Typeflag: tar.TypeDir, Mode: 0o755})
	for _, n := range slices.Sorted(maps.Keys(u.v2fly)) {
		body := u.v2fly[n]
		_ = tw.WriteHeader(&tar.Header{Name: top + "data/" + n, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func (u *Upstream) export(portal, template string) string {
	var lines []string
	for _, g := range slices.Sorted(maps.Keys(u.groups[portal])) {
		for _, site := range u.groups[portal][g] {
			for _, d := range u.sites[portal][site] {
				lines = append(lines, strings.NewReplacer("{group}", g, "{site}", site, "{data}", d).Replace(template))
			}
		}
	}
	return strings.Join(lines, "\n")
}
