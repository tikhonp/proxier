// Package sources resolves selectors into snapshot.Sets across v2fly, iplist portals, and URLs.
package sources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/platform/obs"
)

const (
	MaxLists        = 300
	MaxTotal        = 16 << 20
	MaxListBytes    = 8 << 20
	maxRedirects    = 5
	SkipUnsupported = "services.skip.unsupported"
	SkipInvalid     = "services.skip.invalid"
)

var (
	ErrNotFound   = errors.New("sources: not found")
	ErrTooBig     = errors.New("sources: too big")
	defaultClient = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("more than %d redirects", maxRedirects)
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return errors.New("a redirect away from http(s)")
		}
		return nil
	}}
)

type Portal struct{ Name, Base string }

type Endpoints struct {
	V2flyRaw, GitHubAPI, Codeload string
	Portals                       []Portal
}

func Production() Endpoints {
	return Endpoints{
		V2flyRaw:  "https://raw.githubusercontent.com/v2fly/domain-list-community/refs/heads/master/data/",
		GitHubAPI: "https://api.github.com/",
		Codeload:  "https://codeload.github.com/",
		Portals: []Portal{
			{Name: "main", Base: "https://iplist.opencck.org/"},
			{Name: "beta", Base: "https://beta.iplist.opencck.org/"},
			{Name: "russia", Base: "https://russia.iplist.opencck.org/"},
		},
	}
}

type HTTPError struct {
	URL    string
	Status int
}

func (e *HTTPError) Error() string { return fmt.Sprintf("%s: HTTP %d", e.URL, e.Status) }

type UnreachableError struct{ Missed, Unreachable []string }

func (e *UnreachableError) Error() string {
	var parts []string
	if len(e.Missed) > 0 {
		parts = append(parts, "not found on "+strings.Join(e.Missed, ", "))
	}
	return strings.Join(append(parts, strings.Join(e.Unreachable, ", ")+" unreachable"), "; ")
}

type IncludeError struct {
	Name string
	Err  error
}

func (e *IncludeError) Error() string {
	if he, ok := errors.AsType[*HTTPError](e.Err); ok {
		return fmt.Sprintf("include:%s: HTTP %d", e.Name, he.Status)
	}
	return fmt.Sprintf("include:%s: %v", e.Name, e.Err)
}
func (e *IncludeError) Unwrap() error { return e.Err }

type Resolved struct {
	Set          snapshot.Set
	Portal, Kind string
}

type Entry struct {
	Name  string
	Exact bool
	Attrs []string
}

type Include struct {
	Name          string
	With, Without []string
}

type List struct {
	Entries  []Entry
	Includes []Include
	Skipped  []snapshot.Skipped
}

type Resolver struct {
	Endpoints Endpoints
	Fetch     *Fetcher
}

type Fetcher struct {
	Client    *http.Client
	UserAgent string
	Timeout   time.Duration
}

type Local struct {
	Files  map[string]List
	done   map[string][]Entry
	active map[string]bool
}

func (r *Resolver) Resolve(ctx context.Context, s selector.Selector) (Resolved, error) {
	switch s.Source {
	case selector.V2fly:
		return r.v2fly(ctx, s.Name)
	case selector.Iplist:
		return r.iplist(ctx, s)
	case selector.URL:
		return r.url(ctx, s.URL)
	}
	return Resolved{}, fmt.Errorf("sources: nothing to resolve for %q", s.Source)
}

func (r *Resolver) iplist(ctx context.Context, s selector.Selector) (Resolved, error) {
	var missed, unreachable []string
	for _, p := range r.Endpoints.Portals {
		if s.Portal != "" && p.Name != s.Portal {
			continue
		}
		down := false
		for _, kind := range []string{"site", "group"} {
			u := p.Base + "?format=text&data=domains&wildcard=1&" + kind + "=" + url.QueryEscape(s.Name)
			status, body, err := r.Fetch.Get(ctx, u, MaxListBytes)
			if err != nil || status != http.StatusOK {
				down = true
				break
			}
			if strings.TrimSpace(string(body)) != "" {
				return Resolved{Set: plainSet(string(body)), Portal: p.Name, Kind: kind}, nil
			}
		}
		if down {
			unreachable = append(unreachable, p.Name)
		} else {
			missed = append(missed, p.Name)
		}
	}
	if len(unreachable) > 0 {
		return Resolved{}, &UnreachableError{Missed: missed, Unreachable: unreachable}
	}
	return Resolved{}, fmt.Errorf("%w: not found on %s", ErrNotFound, strings.Join(missed, ", "))
}

func plainSet(body string) snapshot.Set {
	var names []string
	var skipped []snapshot.Skipped
	for line := range strings.Lines(body) {
		if line = strings.ToLower(strings.TrimSpace(line)); line == "" {
			continue
		}
		if !domain.Valid(line) {
			skipped = append(skipped, snapshot.Skipped{Entry: line, Reason: SkipInvalid})
		} else {
			names = append(names, line)
		}
	}
	return snapshot.New(names, nil, skipped)
}

func ErrorText(err error) string {
	text := err.Error()
	if ie, ok := errors.AsType[*IncludeError](err); ok {
		text = ie.Error()
	} else if he, ok := errors.AsType[*HTTPError](err); ok {
		text = "HTTP " + strconv.Itoa(he.Status)
	} else if errors.Is(err, context.DeadlineExceeded) {
		text = "timed out"
	} else if errors.Is(err, ErrNotFound) {
		text = strings.TrimPrefix(text, ErrNotFound.Error()+": ")
	}
	if len(text) > 300 {
		return text[:300] + "…"
	}
	return text
}

func (f *Fetcher) Get(ctx context.Context, rawURL string, max int64) (int, []byte, error) {
	return f.GetWith(ctx, rawURL, max, nil)
}

func (f *Fetcher) GetWith(ctx context.Context, rawURL string, max int64, header http.Header) (int, []byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return 0, nil, fmt.Errorf("sources: not an http(s) address: %q", rawURL)
	}
	if f.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	ua := f.UserAgent
	if ua == "" {
		ua = "proxier/" + obs.AppVersion
	}
	req.Header.Set("User-Agent", ua)
	client := f.Client
	if client == nil {
		client = defaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if int64(len(body)) > max {
		return resp.StatusCode, nil, fmt.Errorf("%w: %s is over %d bytes", ErrTooBig, rawURL, max)
	}
	return resp.StatusCode, body, nil
}

// ---- List parsing & include resolution --------------------------------------

func ParseList(text string) List {
	var l List
	for line := range strings.Lines(text) {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		rule := fields[0]
		var attrs []string
		for _, f := range fields[1:] {
			if a, ok := strings.CutPrefix(f, "@"); ok && a != "" {
				attrs = append(attrs, strings.ToLower(a))
			}
		}
		kind, value, found := strings.Cut(rule, ":")
		if !found {
			kind, value = "domain", rule
		}
		switch strings.ToLower(kind) {
		case "include":
			inc := Include{Name: strings.ToLower(value)}
			for _, a := range attrs {
				if neg, ok := strings.CutPrefix(a, "-"); ok {
					inc.Without = append(inc.Without, neg)
				} else {
					inc.With = append(inc.With, a)
				}
			}
			l.Includes = append(l.Includes, inc)
		case "regexp", "keyword":
			l.Skipped = append(l.Skipped, snapshot.Skipped{Entry: rule, Reason: SkipUnsupported})
		case "domain", "full":
			if name := strings.ToLower(value); !domain.Valid(name) {
				l.Skipped = append(l.Skipped, snapshot.Skipped{Entry: rule, Reason: SkipInvalid})
			} else {
				l.Entries = append(l.Entries, Entry{Name: name, Exact: strings.EqualFold(kind, "full"), Attrs: attrs})
			}
		default:
			l.Skipped = append(l.Skipped, snapshot.Skipped{Entry: rule, Reason: SkipInvalid})
		}
	}
	return l
}

func (inc Include) takes(e Entry) bool {
	for _, a := range inc.With {
		if !slices.Contains(e.Attrs, a) {
			return false
		}
	}
	for _, a := range inc.Without {
		if slices.Contains(e.Attrs, a) {
			return false
		}
	}
	return true
}

func (inc Include) Filter() string {
	parts := make([]string, 0, len(inc.With)+len(inc.Without))
	for _, a := range inc.With {
		parts = append(parts, "@"+a)
	}
	for _, a := range inc.Without {
		parts = append(parts, "@-"+a)
	}
	return strings.Join(parts, " ")
}

func set(entries []Entry, skipped []snapshot.Skipped) snapshot.Set {
	var suffix, exact []string
	for _, e := range entries {
		if e.Exact {
			exact = append(exact, e.Name)
		} else {
			suffix = append(suffix, e.Name)
		}
	}
	return snapshot.New(suffix, exact, skipped)
}

func Count(entries []Entry) int { return set(entries, nil).Count() }

func resolveIncludes(name string, done map[string][]Entry, active map[string]bool, load func(string) (List, error)) ([]Entry, error) {
	if e, ok := done[name]; ok {
		return e, nil
	}
	l, err := load(name)
	if err != nil {
		return nil, err
	}
	active[name] = true
	defer delete(active, name)
	out := slices.Clone(l.Entries)
	for _, inc := range l.Includes {
		if active[inc.Name] {
			continue
		}
		sub, err := resolveIncludes(inc.Name, done, active, load)
		if err != nil {
			if _, ok := errors.AsType[*IncludeError](err); ok {
				return nil, err
			}
			return nil, &IncludeError{Name: inc.Name, Err: err}
		}
		for _, e := range sub {
			if inc.takes(e) {
				out = append(out, e)
			}
		}
	}
	done[name] = out
	return out, nil
}

func (r *Resolver) resolveRemote(ctx context.Context, root string, urlFor func(string) string) ([]Entry, []snapshot.Skipped, error) {
	var skipped []snapshot.Skipped
	var fetched int
	var total int64
	entries, err := resolveIncludes(root, map[string][]Entry{}, map[string]bool{}, func(name string) (List, error) {
		if fetched++; fetched > MaxLists {
			return List{}, fmt.Errorf("%w: more than %d lists", ErrTooBig, MaxLists)
		}
		u := urlFor(name)
		status, body, err := r.Fetch.Get(ctx, u, MaxListBytes)
		if err != nil {
			return List{}, err
		}
		if status != http.StatusOK {
			return List{}, &HTTPError{URL: u, Status: status}
		}
		if total += int64(len(body)); total > MaxTotal {
			return List{}, fmt.Errorf("%w: more than %d MiB in one resolve", ErrTooBig, MaxTotal>>20)
		}
		l := ParseList(string(body))
		skipped = append(skipped, l.Skipped...)
		return l, nil
	})
	return entries, skipped, err
}

func (r *Resolver) v2fly(ctx context.Context, name string) (Resolved, error) {
	entries, skipped, err := r.resolveRemote(ctx, name, func(n string) string { return r.Endpoints.V2flyRaw + n })
	if he, ok := errors.AsType[*HTTPError](err); ok && he.Status == http.StatusNotFound && !errors.As(err, new(*IncludeError)) {
		return Resolved{}, fmt.Errorf("%w: v2fly has no list '%s'", ErrNotFound, name)
	}
	if err != nil {
		return Resolved{}, err
	}
	return Resolved{Set: set(entries, skipped)}, nil
}

func (r *Resolver) url(ctx context.Context, raw string) (Resolved, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return Resolved{}, err
	}
	dir := *u
	dir.RawQuery, dir.Fragment, dir.RawPath = "", "", ""
	if i := strings.LastIndexByte(dir.Path, '/'); i >= 0 {
		dir.Path = dir.Path[:i+1]
	}
	base := dir.String()
	entries, skipped, err := r.resolveRemote(ctx, "\x00root", func(name string) string {
		if name == "\x00root" {
			return raw
		}
		return base + url.PathEscape(name)
	})
	if err != nil {
		return Resolved{}, err
	}
	return Resolved{Set: set(entries, skipped)}, nil
}

func (l *Local) Resolve(name string) ([]Entry, error) {
	if l.done == nil {
		l.done, l.active = map[string][]Entry{}, map[string]bool{}
	}
	return resolveIncludes(name, l.done, l.active, func(n string) (List, error) {
		f, ok := l.Files[n]
		if !ok {
			return List{}, fmt.Errorf("%w: v2fly has no list '%s'", ErrNotFound, n)
		}
		return f, nil
	})
}
