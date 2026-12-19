package templates_test

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/db"
)

type zipEntry struct {
	name string
	body []byte
	mode fs.FileMode
}

func makeZipEntries(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		_, _ = must(zw.CreateHeader(h))(t).Write(e.body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	list := make([]zipEntry, 0, len(entries))
	for k, v := range entries {
		list = append(list, zipEntry{name: k, body: []byte(v)})
	}
	return makeZipEntries(t, list)
}

func readZip(b []byte) (map[string][]byte, error) {
	return templates.ReadZip(bytes.NewReader(b), int64(len(b)))
}

func TestZipExportAndSafety(t *testing.T) {
	files := seed.Files()
	v := templates.Version{Number: 3, Files: files, PublishedAt: db.At(time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC))}
	zipped := must(templates.Export(v))(t)
	if got := must(readZip(zipped))(t); !reflect.DeepEqual(got, files) {
		t.Errorf("round-trip mismatch: %d in, %d out", len(files), len(got))
	}
	zr, _ := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	modes := map[string]fs.FileMode{}
	var names []string
	for _, f := range zr.File {
		modes[f.Name], names = f.Mode().Perm(), append(names, f.Name)
		if !f.Modified.Equal(v.PublishedAt.Time) {
			t.Errorf("%s modified %v", f.Name, f.Modified)
		}
	}
	if modes["issue-cert.sh"] != 0o755 || modes[".env"] != 0o600 || modes["compose.yaml"] != 0o644 ||
		names[0] != ".env" || names[len(names)-1] != "xray-config.json" {
		t.Errorf("modes=%v names=%v", modes, names)
	}
	if again, _ := templates.Export(v); !bytes.Equal(zipped, again) {
		t.Error("non-deterministic export")
	}

	got := must(readZip(makeZip(t, map[string]string{
		"my-stack/manifest.yaml": "name: x\n", "my-stack/nginx/site.conf": "server {}\n",
		"__MACOSX/my-stack/._x": "junk", "my-stack/.DS_Store": "junk", "my-stack/.git/config": "junk",
	})))(t)
	if !reflect.DeepEqual(got, map[string][]byte{"manifest.yaml": []byte("name: x\n"), "nginx/site.conf": []byte("server {}\n")}) {
		t.Errorf("stripped = %v", got)
	}
	for _, tc := range []struct {
		name    string
		entries map[string]string
		want    error
	}{
		{"too deep", map[string]string{"a/b/manifest.yaml": "name: x\n", "a/b/compose.yaml": "services: {}\n"}, templates.ErrManifestNotFound},
		{"two folders", map[string]string{"a/manifest.yaml": "x", "b/other": "x"}, templates.ErrManifestNotFound},
		{"loose file", map[string]string{"a/manifest.yaml": "x", "README.md": "x"}, templates.ErrManifestNotFound},
		{"no manifest", map[string]string{"compose.yaml": "x"}, templates.ErrManifestNotFound},
		{"empty", map[string]string{}, templates.ErrManifestNotFound},
		{"parent", map[string]string{"manifest.yaml": "x", "../evil": "x"}, templates.ErrUnsafePath},
		{"nested", map[string]string{"manifest.yaml": "x", "a/../../evil": "x"}, templates.ErrUnsafePath},
		{"absolute", map[string]string{"manifest.yaml": "x", "/etc/passwd": "x"}, templates.ErrUnsafePath},
		{"backslash", map[string]string{"manifest.yaml": "x", `a\..\evil`: "x"}, templates.ErrUnsafePath},
		{"drive", map[string]string{"manifest.yaml": "x", `C:/evil`: "x"}, templates.ErrUnsafePath},
	} {
		_, err := readZip(makeZip(t, tc.entries))
		wantErr(t, err, tc.want, tc.name)
	}

	_, err := readZip(makeZipEntries(t, []zipEntry{{name: "manifest.yaml", body: []byte("x")}, {name: "link", body: []byte("/etc/passwd"), mode: fs.ModeSymlink | 0o777}}))
	wantErr(t, err, templates.ErrUnsafePath, "symlink")

	big := bytes.Repeat([]byte{'a'}, 4<<20)
	bomb := makeZipEntries(t, []zipEntry{{name: "manifest.yaml", body: big}, {name: "a", body: big}, {name: "b", body: big}})
	if len(bomb) > 1<<20 {
		t.Fatalf("bomb too large: %d", len(bomb))
	}
	_, err = readZip(bomb)
	wantErr(t, err, templates.ErrTooLarge, "zip bomb")
	lied := bytes.Clone(bomb)
	for i := 0; i+28 < len(lied); i++ {
		if bytes.Equal(lied[i:i+4], []byte{'P', 'K', 1, 2}) {
			lied[i+24], lied[i+25], lied[i+26], lied[i+27] = 1, 0, 0, 0
		}
	}
	if _, err := readZip(lied); err == nil {
		t.Error("lying zip accepted")
	}

	many := map[string]string{"manifest.yaml": "x"}
	for i := range templates.MaxImportFiles {
		many[fmt.Sprintf("f/%03d", i)] = "x"
	}
	_, err = readZip(makeZip(t, many))
	wantErr(t, err, templates.ErrTooManyFiles, "501 entries")
	_, err = readZip([]byte("hello"))
	wantErr(t, err, templates.ErrNotZip, "not zip")
}

func TestGitImport(t *testing.T) {
	const gm = "name: From git\nfiles:\n  - { path: compose.yaml }\n"
	fetcher := func(max int64) templates.GitFetcher {
		return templates.GitFetcher{Client: http.DefaultClient, AllowHTTP: true, MaxTransfer: max, Timeout: 20 * time.Second}
	}
	e, ctx := newEnv(t), context.Background()
	g := newGitHost(t)
	c1 := g.commit("first", map[string][]byte{
		"stacks/web/manifest.yaml": []byte(gm), "stacks/web/compose.yaml": []byte("services: {web: {image: 'nginx:1'}}\n"),
		"docs/notes.md": []byte("hi\n"), "README.md": []byte("not part\n"),
	})
	c2 := g.commit("second", map[string][]byte{"stacks/web/compose.yaml": []byte("services: {web: {image: 'nginx:2'}}\n")})
	g.setRef(plumbing.NewBranchReferenceName("main"), c2)
	g.setRef(plumbing.NewTagReferenceName("v1"), c1)
	f, src := fetcher(0), templates.GitSource{URL: g.URL(), Path: "stacks/web"}

	src.Ref = c1
	files, commit, err := f.Fetch(ctx, src)
	if err != nil || commit != c1 || string(files["compose.yaml"]) != "services: {web: {image: 'nginx:1'}}\n" || len(files) != 2 || g.posts.Load() != 1 {
		t.Fatalf("SHA: commit=%s posts=%d err=%v", commit, g.posts.Load(), err)
	}
	id := must(e.Svc.Import(ctx, templates.ImportTarget{Name: "From git", Slug: "from-git"}, files,
		templates.Source{Kind: "git", URL: src.URL, Ref: src.Ref, Commit: commit, Path: src.Path}, "admin"))(t)
	if d, _ := e.Svc.Draft(ctx, id); d.Source.Kind != "git" || d.Source.Commit != c1 || d.Source.Path != "stacks/web" || d.Revision != 1 {
		t.Errorf("draft source: %+v rev=%d", d.Source, d.Revision)
	}
	for _, tc := range []struct{ ref, wantCommit, wantCompose string }{
		{"v1", c1, ""}, {"main", c2, "services: {web: {image: 'nginx:2'}}\n"}, {"", c2, ""},
	} {
		src.Ref = tc.ref
		fs, c, err := f.Fetch(ctx, src)
		if err != nil || c != tc.wantCommit || (tc.wantCompose != "" && string(fs["compose.yaml"]) != tc.wantCompose) {
			t.Fatalf("ref %q: commit=%s err=%v", tc.ref, c, err)
		}
		if tc.ref == "main" {
			must(e.Svc.Import(ctx, templates.ImportTarget{TemplateID: id}, fs, templates.Source{Kind: "git", URL: src.URL, Ref: src.Ref, Commit: c, Path: src.Path}, "admin"))(t)
			if d, _ := e.Svc.Draft(ctx, id); d.Source.Commit != c2 || d.Source.Ref != "main" || d.Revision != 2 {
				t.Errorf("re-import: %+v rev=%d", d.Source, d.Revision)
			}
		}
	}
	for _, tc := range []struct {
		f    templates.GitFetcher
		src  templates.GitSource
		want error
	}{
		{f, templates.GitSource{URL: g.URL(), Ref: "nope", Path: "stacks/web"}, templates.ErrGitRefNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master", Path: "docs"}, templates.ErrManifestNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master", Path: "nothing/here"}, templates.ErrGitPathNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master"}, templates.ErrManifestNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master", Path: "../x"}, templates.ErrUnsafePath},
		{templates.GitFetcher{}, templates.GitSource{URL: "http://example.com/r.git"}, templates.ErrGitURL},
		{templates.GitFetcher{}, templates.GitSource{URL: "https://user:pw@example.com/r.git"}, templates.ErrGitURL},
		{templates.GitFetcher{}, templates.GitSource{URL: "git@github.com:a/b.git"}, templates.ErrGitURL},
		{templates.GitFetcher{}, templates.GitSource{URL: "file:///tmp/r"}, templates.ErrGitURL},
	} {
		_, _, err := tc.f.Fetch(ctx, tc.src)
		wantErr(t, err, tc.want, tc.src.URL+" "+tc.src.Ref+" "+tc.src.Path)
	}

	// Commit fallback when upload-pack refuses SHA, and transfer size cap.
	g2 := newGitHost(t)
	g2.refuseSHA = true
	a1 := g2.commit("first", map[string][]byte{"manifest.yaml": []byte(gm), "compose.yaml": []byte("services: {}\n")})
	a2 := g2.commit("second", map[string][]byte{"compose.yaml": []byte("services: {web: {image: 'nginx:2'}}\n")})
	g2.setRef(plumbing.NewBranchReferenceName("main"), a2)
	if files, commit, err := f.Fetch(ctx, templates.GitSource{URL: g2.URL(), Ref: a1}); err != nil || commit != a1 || string(files["compose.yaml"]) != "services: {}\n" || g2.refused.Load() != 1 || g2.posts.Load() != 2 {
		t.Fatalf("fallback: commit=%s refused=%d posts=%d err=%v", commit, g2.refused.Load(), g2.posts.Load(), err)
	}
	g2.hideSHA = true
	g2.refused.Store(0)
	if _, commit, err := f.Fetch(ctx, templates.GitSource{URL: g2.URL(), Ref: a1}); err != nil || commit != a1 || g2.refused.Load() != 0 {
		t.Errorf("hideSHA: %s refused=%d err=%v", commit, g2.refused.Load(), err)
	}
	g2.hideSHA = false
	_, _, err = f.Fetch(ctx, templates.GitSource{URL: g2.URL(), Ref: "0123456789abcdef0123456789abcdef01234567"})
	wantErr(t, err, templates.ErrGitRefNotFound, "unknown commit")

	big := make([]byte, 256<<10)
	_, _ = rand.Read(big)
	a3 := g2.commit("big", map[string][]byte{"blob.bin": big})
	g2.setRef(plumbing.NewBranchReferenceName("main"), a3)
	small := fetcher(32 << 10)
	for name, ref := range map[string]string{"branch": "main", "commit": a3, "old commit": a1} {
		_, _, err := small.Fetch(ctx, templates.GitSource{URL: g2.URL(), Ref: ref})
		wantErr(t, err, templates.ErrGitTooLarge, name)
	}
	if _, commit, err := fetcher(8<<20).Fetch(ctx, templates.GitSource{URL: g2.URL(), Ref: "main"}); err != nil || commit != a3 {
		t.Errorf("within cap: %s %v", commit, err)
	}
}

type gitHost struct {
	t                  *testing.T
	repo               *git.Repository
	wt                 *git.Worktree
	srv                *httptest.Server
	refuseSHA, hideSHA bool
	refused, posts     atomic.Int32
}

type oneRepo struct{ s storer.Storer }

func (o oneRepo) Load(*transport.Endpoint) (storer.Storer, error) { return o.s, nil }

func newGitHost(t *testing.T) *gitHost {
	t.Helper()
	repo := must(git.Init(memory.NewStorage(), memfs.New()))(t)
	wt, _ := repo.Worktree()
	g := &gitHost{t: t, repo: repo, wt: wt}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *gitHost) URL() string { return g.srv.URL + "/repo.git" }

func (g *gitHost) commit(msg string, files map[string][]byte) string {
	g.t.Helper()
	for p, c := range files {
		if c == nil {
			_, _ = g.wt.Remove(p)
			continue
		}
		f := must(g.wt.Filesystem.Create(p))(g.t)
		_, _ = f.Write(c)
		_ = f.Close()
		must(g.wt.Add(p))(g.t)
	}
	return must(g.wt.Commit(msg, &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)},
	}))(g.t).String()
}

func (g *gitHost) setRef(ref plumbing.ReferenceName, sha string) {
	g.t.Helper()
	if err := g.repo.Storer.SetReference(plumbing.NewHashReference(ref, plumbing.NewHash(sha))); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gitHost) serve(w http.ResponseWriter, r *http.Request) {
	ep, _ := transport.NewEndpoint(g.URL())
	sess, err := server.NewServer(oneRepo{g.repo.Storer}).NewUploadPackSession(ep, nil)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs"):
		ar, err := sess.AdvertisedReferencesContext(r.Context())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if !g.hideSHA {
			_ = ar.Capabilities.Set(capability.AllowReachableSHA1InWant)
		}
		ar.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_ = ar.Encode(w)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
		g.posts.Add(1)
		body := r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			var err error
			if body, err = gzip.NewReader(r.Body); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		req := packp.NewUploadPackRequest()
		if err := req.Decode(body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		shallow := req.Depth != nil && !req.Depth.IsZero()
		req.Depth = packp.DepthCommits(0)
		req.Capabilities.Delete(capability.Shallow)
		if g.refuseSHA && !g.allTips(req.Wants) {
			g.refused.Add(1)
			http.Error(w, "upload-pack: not our ref", http.StatusForbidden)
			return
		}
		resp, err := sess.UploadPack(r.Context(), req)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		if shallow {
			_, _ = w.Write([]byte("0000"))
		}
		_ = resp.Encode(w)
	default:
		http.NotFound(w, r)
	}
}

func (g *gitHost) allTips(wants []plumbing.Hash) bool {
	refs, _ := g.repo.References()
	tips := map[plumbing.Hash]bool{}
	_ = refs.ForEach(func(r *plumbing.Reference) error { tips[r.Hash()] = true; return nil })
	for _, w := range wants {
		if !tips[w] {
			return false
		}
	}
	return true
}
