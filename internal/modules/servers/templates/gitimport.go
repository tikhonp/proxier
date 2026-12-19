package templates

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
)

var (
	ErrGitURL          = errors.New("use an https:// repository URL without credentials")
	ErrGitRefNotFound  = errors.New("the ref was not found in the repository")
	ErrGitPathNotFound = errors.New("the path was not found in the repository")
	ErrGitTooLarge     = errors.New("the repository is over the 100 MiB transfer limit")
	commitSHA          = regexp.MustCompile(`^[0-9a-f]{40}$`)
	installOnce        sync.Once
)

type GitSource struct{ URL, Ref, Path string }

type GitFetcher struct {
	Client      *http.Client
	AllowHTTP   bool
	MaxTransfer int64
	Timeout     time.Duration
}

const (
	defaultGitTransfer = 100 << 20
	defaultGitTimeout  = 60 * time.Second
	importRef          = plumbing.ReferenceName("refs/proxier/import")
)

func FetchGit(ctx context.Context, src GitSource) (map[string][]byte, string, error) {
	return GitFetcher{}.Fetch(ctx, src)
}

func (g GitFetcher) Fetch(ctx context.Context, src GitSource) (map[string][]byte, string, error) {
	u, err := url.Parse(strings.TrimSpace(src.URL))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && (!g.AllowHTTP || u.Scheme != "http")) {
		return nil, "", ErrGitURL
	}
	sub := strings.TrimPrefix(strings.Trim(strings.TrimSpace(src.Path), "/"), "./")
	if sub == "." {
		sub = ""
	}
	if sub != "" {
		if sub, err = cleanName(sub); err != nil {
			return nil, "", err
		}
	}
	installGitTransport()
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(g.Timeout, defaultGitTimeout))
	defer cancel()
	st := &fetchState{rt: http.DefaultTransport, max: cmp.Or(g.MaxTransfer, int64(defaultGitTransfer)), allowHTTP: g.AllowHTTP}
	if g.Client != nil && g.Client.Transport != nil {
		st.rt = g.Client.Transport
	}
	commit, err := g.fetchCommit(context.WithValue(ctx, stateKey{}, st), u.String(), strings.TrimSpace(src.Ref), st)
	if err != nil {
		if st.exceeded.Load() {
			return nil, "", ErrGitTooLarge
		}
		return nil, "", err
	}
	files, err := treeFiles(commit, sub)
	if err != nil {
		return nil, "", err
	}
	if files, err = StripRoot(files); err != nil {
		return nil, "", err
	}
	return files, commit.Hash.String(), nil
}

func (g GitFetcher) fetchCommit(ctx context.Context, repoURL, ref string, st *fetchState) (*object.Commit, error) {
	if commitSHA.MatchString(ref) {
		if c, err := fetchSHA(ctx, repoURL, ref); err == nil || st.exceeded.Load() || ctx.Err() != nil {
			return c, err
		}
		repo, err := git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{URL: repoURL, Tags: git.NoTags})
		if err != nil {
			return nil, fmt.Errorf("cloning the repository: %w", err)
		}
		c, err := repo.CommitObject(plumbing.NewHash(ref))
		if err != nil {
			return nil, ErrGitRefNotFound
		}
		return c, nil
	}
	name, err := resolveRef(ctx, repoURL, ref)
	if err != nil {
		return nil, err
	}
	repo, err := git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{
		URL: repoURL, ReferenceName: name, SingleBranch: true, Depth: 1, Tags: git.NoTags,
	})
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", name.Short(), err)
	}
	head, err := repo.Reference(name, true)
	if err != nil {
		return nil, ErrGitRefNotFound
	}
	return repo.CommitObject(head.Hash())
}

func resolveRef(ctx context.Context, repoURL, ref string) (plumbing.ReferenceName, error) {
	if ref == "" {
		return plumbing.HEAD, nil
	}
	refs, err := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{repoURL}}).ListContext(ctx, &git.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing the repository: %w", err)
	}
	for _, w := range []plumbing.ReferenceName{plumbing.ReferenceName(ref), plumbing.NewBranchReferenceName(ref), plumbing.NewTagReferenceName(ref)} {
		for _, r := range refs {
			if r.Name() == w && strings.HasPrefix(string(w), "refs/") {
				return w, nil
			}
		}
	}
	return "", ErrGitRefNotFound
}

func fetchSHA(ctx context.Context, repoURL, sha string) (*object.Commit, error) {
	repo, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		return nil, err
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{repoURL}}); err != nil {
		return nil, err
	}
	if err := repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin", Depth: 1, Tags: git.NoTags,
		RefSpecs: []config.RefSpec{config.RefSpec("+" + sha + ":" + string(importRef))},
	}); err != nil {
		return nil, err
	}
	r, err := repo.Reference(importRef, true)
	if err != nil {
		return nil, err
	}
	return repo.CommitObject(r.Hash())
}

func treeFiles(c *object.Commit, dir string) (map[string][]byte, error) {
	tree, err := c.Tree()
	if err != nil {
		return nil, err
	}
	if dir != "" {
		if tree, err = tree.Tree(dir); err != nil {
			return nil, ErrGitPathNotFound
		}
	}
	files, left := map[string][]byte{}, int64(MaxImportBytes)
	it := tree.Files()
	defer it.Close()
	for {
		f, err := it.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if f.Mode == filemode.Symlink {
			return nil, ErrUnsafePath
		}
		if skipped(f.Name) {
			continue
		}
		if len(files) >= MaxImportFiles {
			return nil, ErrTooManyFiles
		}
		if left -= f.Size; left < 0 {
			return nil, ErrTooLarge
		}
		name, err := cleanName(f.Name)
		if err != nil {
			return nil, err
		}
		body, err := f.Contents()
		if err != nil {
			return nil, err
		}
		files[name] = []byte(body)
	}
}

type stateKey struct{}
type stateTransport struct{}
type fetchState struct {
	rt        http.RoundTripper
	max       int64
	allowHTTP bool
	read      atomic.Int64
	exceeded  atomic.Bool
}

func installGitTransport() {
	installOnce.Do(func() {
		c := githttp.NewClient(&http.Client{Transport: stateTransport{}, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			st, _ := req.Context().Value(stateKey{}).(*fetchState)
			if req.URL.Scheme != "https" && (st == nil || !st.allowHTTP) {
				return ErrGitURL
			}
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		}})
		client.InstallProtocol("https", c)
		client.InstallProtocol("http", c)
	})
}

func (stateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	st, _ := req.Context().Value(stateKey{}).(*fetchState)
	rt := http.DefaultTransport
	if st != nil {
		rt = st.rt
	}
	resp, err := rt.RoundTrip(req)
	if err == nil && st != nil {
		resp.Body = &capBody{resp.Body, st}
	}
	return resp, err
}

type capBody struct {
	io.ReadCloser
	st *fetchState
}

func (b *capBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.st.read.Add(int64(n)) > b.st.max {
		b.st.exceeded.Store(true)
		return n, ErrGitTooLarge
	}
	return n, err
}
