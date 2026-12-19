package sources_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/sources/sourcestest"
	"github.com/tikhonp/proxier/internal/platform/obs"
)

func resolver(up *sourcestest.Upstream) *sources.Resolver {
	return &sources.Resolver{Endpoints: up.Endpoints(), Fetch: &sources.Fetcher{Timeout: 5 * time.Second}}
}

func parse(t *testing.T, s string) selector.Selector {
	t.Helper()
	sel, err := selector.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return sel
}

func TestParseV2flyPortalsAndURL(t *testing.T) {
	// ParseList.
	l := sources.ParseList("# Netflix\ndomain:Netflix.com   # the main one\nnflxvideo.net @cdn\nfull:api.netflix.com @ads @cn\nregexp:^nflx.*\\.net$\nkeyword:netflix\ninclude:netflix-cdn @cdn @-cn\nbad..name\nexa_mple.com\nalso.ok &affiliated\n")
	want := []sources.Entry{{Name: "netflix.com"}, {Name: "nflxvideo.net", Attrs: []string{"cdn"}}, {Name: "api.netflix.com", Exact: true, Attrs: []string{"ads", "cn"}}, {Name: "also.ok"}}
	if !slices.EqualFunc(l.Entries, want, func(a, b sources.Entry) bool {
		return a.Name == b.Name && a.Exact == b.Exact && slices.Equal(a.Attrs, b.Attrs)
	}) ||
		len(l.Includes) != 1 || l.Includes[0].Filter() != "@cdn @-cn" ||
		!slices.Equal(l.Skipped, []snapshot.Skipped{{Entry: `regexp:^nflx.*\.net$`, Reason: sources.SkipUnsupported}, {Entry: "keyword:netflix", Reason: sources.SkipUnsupported}, {Entry: "bad..name", Reason: sources.SkipInvalid}, {Entry: "exa_mple.com", Reason: sources.SkipInvalid}}) {
		t.Fatalf("ParseList: %+v", l)
	}

	// V2fly: includes, cycle, attrs, errors.
	ctx, up := context.Background(), sourcestest.New(t)
	up.V2fly("netflix", "netflix.com\ninclude:netflix-cdn\ninclude:shared\n")
	up.V2fly("netflix-cdn", "nflxvideo.net\nfull:x.nflxvideo.net\ninclude:netflix\ninclude:shared\nregexp:x\n")
	up.V2fly("shared", "shared.com\n")
	r := resolver(up)
	if got, err := r.Resolve(ctx, parse(t, "v2fly:netflix")); err != nil || !slices.Equal(got.Set.Suffix, []string{"netflix.com", "nflxvideo.net", "shared.com"}) || !slices.Equal(got.Set.Exact, []string{"x.nflxvideo.net"}) || len(got.Set.Skipped) != 1 || up.Requests("/v2fly/data/") != 3 {
		t.Fatalf("v2fly: %+v %v", got, err)
	}
	up.V2fly("cat", "plain.com\nads.com @ads\nadscn.com @ads @cn\ncn.com @cn\n")
	up.V2fly("only-ads", "include:cat @ads\n")
	up.V2fly("not-cn", "include:cat @-cn\n")
	up.V2fly("ads-not-cn", "include:cat @ads @-cn\n")
	for sel, w := range map[string][]string{"only-ads": {"ads.com", "adscn.com"}, "not-cn": {"ads.com", "plain.com"}, "ads-not-cn": {"ads.com"}} {
		if got, err := r.Resolve(ctx, parse(t, sel)); err != nil || !slices.Equal(got.Set.Suffix, w) {
			t.Errorf("%s: %v %v", sel, got.Set.Suffix, err)
		}
	}
	if _, err := r.Resolve(ctx, parse(t, "v2fly:nosuchlist")); !errors.Is(err, sources.ErrNotFound) {
		t.Errorf("missing list: %v", err)
	}
	up.V2fly("geolocation-!cn", "a.com\ninclude:geolocation-cn\n")
	if _, err := r.Resolve(ctx, parse(t, "v2fly:geolocation-!cn")); errors.Is(err, sources.ErrNotFound) || err.Error() != "include:geolocation-cn: HTTP 404" {
		t.Errorf("missing include: %v", err)
	}
	up.V2fly("geolocation-cn", "b.com\n")
	up.Fail("/v2fly/data/geolocation-cn", 500)
	if _, err := r.Resolve(ctx, parse(t, "v2fly:geolocation-!cn")); err == nil || err.Error() != "include:geolocation-cn: HTTP 500" {
		t.Errorf("failing include: %v", err)
	}

	// Portals in order + unreachable portal.
	up.Site("main", "video", "youtube.com", "youtube.com", "ytimg.com", "googlevideo.com", "<junk>")
	up.Site("beta", "apple", "apple.com", "apple.com")
	up.Site("beta", "apple", "icloud.com", "icloud.com")
	if got, err := r.Resolve(ctx, parse(t, "iplist:youtube.com")); err != nil || got.Portal != "main" || got.Kind != "site" || len(got.Set.Suffix) != 3 || len(got.Set.Skipped) != 1 {
		t.Errorf("site on main: %+v %v", got, err)
	}
	if got, err := r.Resolve(ctx, parse(t, "iplist:apple")); err != nil || got.Portal != "beta" || got.Kind != "group" || !slices.Equal(got.Set.Suffix, []string{"apple.com", "icloud.com"}) {
		t.Errorf("group on beta: %+v %v", got, err)
	}
	before := up.Requests("/iplist/main/") + up.Requests("/iplist/russia/")
	if got, err := r.Resolve(ctx, parse(t, "iplist:beta:apple")); err != nil || got.Portal != "beta" || up.Requests("/iplist/main/")+up.Requests("/iplist/russia/") != before {
		t.Errorf("pinned asked other portals")
	}
	if _, err := r.Resolve(ctx, parse(t, "iplist:example.org")); !errors.Is(err, sources.ErrNotFound) {
		t.Errorf("not found: %v", err)
	}
	up.PortalDown("beta", true)
	n := up.Requests("/iplist/beta/")
	if ue, ok := errors.AsType[*sources.UnreachableError](func() error { _, err := r.Resolve(ctx, parse(t, "iplist:example.org")); return err }()); !ok || ue.Error() != "not found on main, russia; beta unreachable" || up.Requests("/iplist/beta/")-n != 1 {
		t.Errorf("beta down: %v", ue)
	}
	if _, err := r.Resolve(ctx, parse(t, "iplist:beta:apple")); err == nil || err.Error() != "beta unreachable" {
		t.Errorf("pinned down: %v", err)
	}

	// URL lists, User-Agent, size limit, timeout, non-http rejection.
	u := up.File("share/x/tunneled-domains.txt", "# mine\nexample.com\nfull:api.example.org\ninclude:more.txt @ads\n")
	up.File("share/x/more.txt", "more.com @ads\nnot-ads.com\n")
	if got, err := r.Resolve(ctx, parse(t, u)); err != nil || !slices.Equal(got.Set.Suffix, []string{"example.com", "more.com"}) || !slices.Equal(got.Set.Exact, []string{"api.example.org"}) {
		t.Fatalf("url: %+v %v", got.Set, err)
	}
	if got, err := r.Resolve(ctx, parse(t, "mine="+u+"?v=2")); err != nil || got.Set.Count() != 3 {
		t.Errorf("named with query: %+v %v", got.Set, err)
	}
	if _, err := r.Resolve(ctx, parse(t, up.URL()+"/files/missing.txt")); !errors.As(err, new(*sources.HTTPError)) {
		t.Errorf("404: %v", err)
	}
	if _, err := r.Resolve(ctx, parse(t, up.File("big.txt", strings.Repeat("a.example.com\n", (8<<20)/14+1)))); !errors.Is(err, sources.ErrTooBig) {
		t.Errorf("over 8 MiB: %v", err)
	}
	for _, a := range up.Agents() {
		if a != "proxier/"+obs.AppVersion {
			t.Errorf("user agent %q", a)
		}
	}
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(hang.Close)
	f := &sources.Fetcher{Timeout: 50 * time.Millisecond}
	if _, _, err := f.Get(ctx, hang.URL, 100); err == nil {
		t.Error("timeout didn't fail")
	}
	if _, _, err := f.Get(ctx, "ftp://example.com/x", 100); err == nil {
		t.Error("ftp fetched")
	}
}
