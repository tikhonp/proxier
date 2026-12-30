package sources_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/sources/sourcestest"
	"github.com/tikhonp/proxier/internal/platform/obs"
	"golang.org/x/net/http2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeFetcher(timeout time.Duration, send roundTripFunc) *sources.Fetcher {
	return &sources.Fetcher{Timeout: timeout, Client: &http.Client{Transport: send}}
}

func interruptedBody(data string, err error) io.Reader {
	return iotest.DataErrReader(io.MultiReader(strings.NewReader(data), iotest.ErrReader(err)))
}

func TestInterruptedFetchRestartsWithOriginalHeaders(t *testing.T) {
	for _, tt := range []struct {
		name             string
		sendErr, readErr error
	}{
		{"early close and reset", io.EOF, syscall.ECONNRESET},
		{"broken pipe and short body", &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}, io.ErrUnexpectedEOF},
		{"HTTP/2 stream resets", http2.StreamError{Code: http2.ErrCodeInternal}, http2.StreamError{Code: http2.ErrCodeCancel}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				f := fakeFetcher(time.Second, func(r *http.Request) (*http.Response, error) {
					calls++
					if r.Header.Get("Accept") != "application/vnd.github.sha" || r.UserAgent() != "proxier/"+obs.AppVersion {
						t.Fatalf("headers on request %d: %v", calls, r.Header)
					}
					switch calls {
					case 1:
						return nil, tt.sendErr
					case 2:
						partial := interruptedBody("discard", tt.readErr)
						return &http.Response{StatusCode: 200, Body: io.NopCloser(partial)}, nil
					default:
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("complete"))}, nil
					}
				})
				hdr := http.Header{"Accept": {"application/vnd.github.sha"}}
				code, body, err := f.GetWith(t.Context(), "https://example.test/commit", 8, hdr)
				if err != nil || code != 200 || string(body) != "complete" || calls != 3 || len(hdr) != 1 {
					t.Fatalf("requests=%d code=%d body=%q headers=%v err=%v", calls, code, body, hdr, err)
				}
			})
		})
	}
}

func TestFetchRetryLimits(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		timeout, cancelAfter time.Duration
		wantErr              error
		wantCalls            int
		wantElapsed          time.Duration
	}{
		{"persistent reset", time.Second, 0, syscall.ECONNRESET, 3, 750 * time.Millisecond},
		{"deadline across retries", 400 * time.Millisecond, 0, context.DeadlineExceeded, 2, 400 * time.Millisecond},
		{"cancel during backoff", time.Second, 100 * time.Millisecond, context.Canceled, 1, 100 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.cancelAfter != 0 {
					time.AfterFunc(tt.cancelAfter, cancel)
				}
				calls := 0
				f := fakeFetcher(tt.timeout, func(*http.Request) (*http.Response, error) {
					calls++
					return nil, syscall.ECONNRESET
				})
				start := time.Now()
				_, body, err := f.Get(ctx, "https://example.test/list", 8)
				if got := time.Since(start); !errors.Is(err, tt.wantErr) || calls != tt.wantCalls || got != tt.wantElapsed || body != nil {
					t.Fatalf("requests=%d elapsed=%v body=%q error=%v", calls, got, body, err)
				}
			})
		})
	}
}

func TestFetchDoesNotRetryPermanentErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    io.Reader
		wantErr error
	}{
		{"bad transport configuration", 0, nil, errors.New("unknown certificate")},
		{"HTTP/2 protocol error", 0, nil, http2.StreamError{Code: http2.ErrCodeProtocol}},
		{"service unavailable", 503, strings.NewReader("down"), nil},
		{"interrupted error response", 403, interruptedBody("denied", io.ErrUnexpectedEOF), io.ErrUnexpectedEOF},
		{"over the limit and interrupted in the same read", 200, interruptedBody("oversized", io.ErrUnexpectedEOF), sources.ErrTooBig},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			f := fakeFetcher(time.Second, func(*http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					t.Fatal("retried a permanent failure")
				}
				if tt.status == 0 {
					return nil, tt.wantErr
				}
				return &http.Response{StatusCode: tt.status, Body: io.NopCloser(tt.body)}, nil
			})
			status, body, err := f.Get(t.Context(), "https://example.test/list", 8)
			if !errors.Is(err, tt.wantErr) || status != tt.status || (err != nil && body != nil) {
				t.Fatalf("code=%d body=%q error=%v", status, body, err)
			}
		})
	}
}

func TestParseV2flyPortalsAndURL(t *testing.T) {
	chk := func(ok bool, f string, a ...any) {
		if t.Helper(); !ok {
			t.Fatalf(f, a...)
		}
	}
	parse := func(s string) selector.Selector {
		t.Helper()
		sel, err := selector.Parse(s)
		chk(err == nil, "parse %q: %v", s, err)
		return sel
	}

	// ParseList.
	l := sources.ParseList("# Netflix\ndomain:Netflix.com   # the main one\nnflxvideo.net @cdn\nfull:api.netflix.com @ads @cn\nregexp:^nflx.*\\.net$\nkeyword:netflix\ninclude:netflix-cdn @cdn @-cn\nbad..name\nexa_mple.com\nalso.ok &affiliated\n")
	want := []sources.Entry{{Name: "netflix.com"}, {Name: "nflxvideo.net", Attrs: []string{"cdn"}}, {Name: "api.netflix.com", Exact: true, Attrs: []string{"ads", "cn"}}, {Name: "also.ok"}}
	chk(slices.EqualFunc(l.Entries, want, func(a, b sources.Entry) bool {
		return a.Name == b.Name && a.Exact == b.Exact && slices.Equal(a.Attrs, b.Attrs)
	}) && len(l.Includes) == 1 && l.Includes[0].Filter() == "@cdn @-cn" &&
		slices.Equal(l.Skipped, []snapshot.Skipped{{Entry: `regexp:^nflx.*\.net$`, Reason: sources.SkipUnsupported}, {Entry: "keyword:netflix", Reason: sources.SkipUnsupported}, {Entry: "bad..name", Reason: sources.SkipInvalid}, {Entry: "exa_mple.com", Reason: sources.SkipInvalid}}), "ParseList: %+v", l)

	// V2fly: includes, cycle, attrs, errors.
	ctx, up := context.Background(), sourcestest.New(t)
	up.V2fly("netflix", "netflix.com\ninclude:netflix-cdn\ninclude:shared\n")
	up.V2fly("netflix-cdn", "nflxvideo.net\nfull:x.nflxvideo.net\ninclude:netflix\ninclude:shared\nregexp:x\n")
	up.V2fly("shared", "shared.com\n")
	r := &sources.Resolver{Endpoints: up.Endpoints(), Fetch: &sources.Fetcher{Timeout: 5 * time.Second}}
	got, err := r.Resolve(ctx, parse("v2fly:netflix"))
	chk(err == nil && slices.Equal(got.Set.Suffix, []string{"netflix.com", "nflxvideo.net", "shared.com"}) && slices.Equal(got.Set.Exact, []string{"x.nflxvideo.net"}) && len(got.Set.Skipped) == 1 && up.Requests("/v2fly/data/") == 3, "v2fly: %+v %v", got, err)

	up.V2fly("cat", "plain.com\nads.com @ads\nadscn.com @ads @cn\ncn.com @cn\n")
	up.V2fly("only-ads", "include:cat @ads\n")
	up.V2fly("not-cn", "include:cat @-cn\n")
	up.V2fly("ads-not-cn", "include:cat @ads @-cn\n")
	for sel, w := range map[string][]string{"only-ads": {"ads.com", "adscn.com"}, "not-cn": {"ads.com", "plain.com"}, "ads-not-cn": {"ads.com"}} {
		got, err := r.Resolve(ctx, parse(sel))
		chk(err == nil && slices.Equal(got.Set.Suffix, w), "%s: %v %v", sel, got.Set.Suffix, err)
	}
	_, err = r.Resolve(ctx, parse("v2fly:nosuchlist"))
	chk(errors.Is(err, sources.ErrNotFound), "missing list: %v", err)
	up.V2fly("geolocation-!cn", "a.com\ninclude:geolocation-cn\n")
	_, err = r.Resolve(ctx, parse("v2fly:geolocation-!cn"))
	chk(!errors.Is(err, sources.ErrNotFound) && err.Error() == "include:geolocation-cn: HTTP 404", "missing include: %v", err)
	up.V2fly("geolocation-cn", "b.com\n")
	up.Fail("/v2fly/data/geolocation-cn", 500)
	_, err = r.Resolve(ctx, parse("v2fly:geolocation-!cn"))
	chk(err != nil && err.Error() == "include:geolocation-cn: HTTP 500", "failing include: %v", err)

	// Portals in order + unreachable portal.
	up.Site("main", "video", "youtube.com", "youtube.com", "ytimg.com", "googlevideo.com", "<junk>")
	up.Site("beta", "apple", "apple.com", "apple.com")
	up.Site("beta", "apple", "icloud.com", "icloud.com")
	got, err = r.Resolve(ctx, parse("iplist:youtube.com"))
	chk(err == nil && got.Portal == "main" && got.Kind == "site" && len(got.Set.Suffix) == 3 && len(got.Set.Skipped) == 1, "site on main: %+v %v", got, err)
	got, err = r.Resolve(ctx, parse("iplist:apple"))
	chk(err == nil && got.Portal == "beta" && got.Kind == "group" && slices.Equal(got.Set.Suffix, []string{"apple.com", "icloud.com"}), "group on beta: %+v %v", got, err)
	before := up.Requests("/iplist/main/") + up.Requests("/iplist/russia/")
	got, err = r.Resolve(ctx, parse("iplist:beta:apple"))
	chk(err == nil && got.Portal == "beta" && up.Requests("/iplist/main/")+up.Requests("/iplist/russia/") == before, "pinned asked other portals")
	_, err = r.Resolve(ctx, parse("iplist:example.org"))
	chk(errors.Is(err, sources.ErrNotFound), "not found: %v", err)
	up.PortalDown("beta", true)
	n := up.Requests("/iplist/beta/")
	_, err = r.Resolve(ctx, parse("iplist:example.org"))
	ue, ok := errors.AsType[*sources.UnreachableError](err)
	chk(ok && ue.Error() == "not found on main, russia; beta unreachable" && up.Requests("/iplist/beta/")-n == 1, "beta down: %v", err)
	_, err = r.Resolve(ctx, parse("iplist:beta:apple"))
	chk(err != nil && err.Error() == "beta unreachable", "pinned down: %v", err)

	// URL lists, User-Agent, size limit, timeout, non-http rejection.
	u := up.File("share/x/tunneled-domains.txt", "# mine\nexample.com\nfull:api.example.org\ninclude:more.txt @ads\n")
	up.File("share/x/more.txt", "more.com @ads\nnot-ads.com\n")
	got, err = r.Resolve(ctx, parse(u))
	chk(err == nil && slices.Equal(got.Set.Suffix, []string{"example.com", "more.com"}) && slices.Equal(got.Set.Exact, []string{"api.example.org"}), "url: %+v %v", got.Set, err)
	got, err = r.Resolve(ctx, parse("mine="+u+"?v=2"))
	chk(err == nil && got.Set.Count() == 3, "named with query: %+v %v", got.Set, err)
	_, err404 := r.Resolve(ctx, parse(up.URL()+"/files/missing.txt"))
	_, errBig := r.Resolve(ctx, parse(up.File("big.txt", strings.Repeat("a.example.com\n", (8<<20)/14+1))))
	chk(errors.As(err404, new(*sources.HTTPError)) && errors.Is(errBig, sources.ErrTooBig), "404=%v big=%v", err404, errBig)
	for _, a := range up.Agents() {
		chk(a == "proxier/"+obs.AppVersion, "user agent %q", a)
	}
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(hang.Close)
	f := &sources.Fetcher{Timeout: 50 * time.Millisecond}
	start := time.Now()
	_, _, errTO := f.Get(ctx, hang.URL, 100)
	took := time.Since(start)
	_, _, errFTP := f.Get(ctx, "ftp://example.com/x", 100)
	chk(errTO != nil && took <= 2*time.Second && errFTP != nil, "timeout=%v (%v) ftp=%v", errTO, took, errFTP)
}
