package own

import (
	"reflect"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
)

func m(id int64, tag string, names ...string) Member {
	var suffix, exact []string
	for _, n := range names {
		if e, ok := strings.CutPrefix(n, "full:"); ok {
			exact = append(exact, e)
		} else {
			suffix = append(suffix, n)
		}
	}
	return Member{ServiceID: id, Tag: tag, Set: snapshot.New(suffix, exact, nil)}
}

func check(t *testing.T, o Owned, wantInstalls string, wantDropped ...Drop) {
	t.Helper()
	got := append([]string(nil), o.Suffix...)
	for _, e := range o.Exact {
		got = append(got, "full:"+e)
	}
	if strings.Join(got, " ") != wantInstalls || ((len(wantDropped) > 0 || len(o.Dropped) > 0) && !reflect.DeepEqual(o.Dropped, wantDropped)) {
		t.Errorf("%s: installs=%q (want %q) dropped=%+v (want %+v)", o.Tag, strings.Join(got, " "), wantInstalls, o.Dropped, wantDropped)
	}
}

func TestComputeOwnership(t *testing.T) {
	// First service owns shared name; reorder moves it; removing owner hands over.
	r := Compute([]Member{m(1, "anthropic", "claude.ai", "anthropic.com"), m(2, "mine", "claude.ai", "example.com")}, nil, nil)
	check(t, r.Services[0], "anthropic.com claude.ai")
	check(t, r.Services[1], "example.com", Drop{Name: "claude.ai", Reason: ReasonOwned, By: "anthropic"})
	if r.Count() != 3 || r.Services[1].Total != 2 || r.Services[1].Count() != 1 {
		t.Errorf("counts: %d, %d/%d", r.Count(), r.Services[1].Count(), r.Services[1].Total)
	}
	check(t, Compute([]Member{m(2, "mine", "claude.ai", "example.com")}, nil, nil).Services[0], "claude.ai example.com")
	r = Compute([]Member{m(2, "mine", "claude.ai"), m(1, "anthropic", "claude.ai", "anthropic.com")}, nil, nil)
	check(t, r.Services[0], "claude.ai")
	check(t, r.Services[1], "anthropic.com", Drop{Name: "claude.ai", Reason: ReasonOwned, By: "mine"})

	// Subdomain/narrower suffix under another service is still installed; suffix beats exact of same name.
	r = Compute([]Member{m(1, "anthropic", "anthropic.com"), m(2, "mine", "full:console.anthropic.com", "full:example.com")}, nil, nil)
	check(t, r.Services[1], "full:console.anthropic.com full:example.com")
	for _, ord := range [][]Member{
		{m(1, "mine", "api.example.com"), m(2, "other", "example.com")},
		{m(2, "other", "example.com"), m(1, "mine", "api.example.com")},
	} {
		for _, o := range Compute(ord, nil, nil).Services {
			want := "example.com"
			if o.Tag == "mine" {
				want = "api.example.com"
			}
			check(t, o, want)
		}
	}
	r = Compute([]Member{m(1, "anthropic", "full:claude.ai"), m(2, "mine", "claude.ai")}, nil, nil)
	check(t, r.Services[0], "", Drop{Name: "claude.ai", Exact: true, Reason: ReasonCovered, By: "mine", Via: "claude.ai"})
	check(t, r.Services[1], "claude.ai")

	// Redundancy inside a service is kept.
	check(t, Compute([]Member{m(1, "google", "google.com", "mail.google.com", "full:docs.google.com")}, nil, nil).Services[0], "google.com mail.google.com full:docs.google.com")
	r = Compute([]Member{m(1, "mail", "mail.google.com"), m(2, "google", "google.com", "mail.google.com")}, nil, nil)
	check(t, r.Services[0], "mail.google.com")
	check(t, r.Services[1], "google.com", Drop{Name: "mail.google.com", Reason: ReasonOwned, By: "mail"})

	// Guarded and excluded names cover nothing.
	srv := []Server{{Name: "nl-1", Hostnames: []string{"nl-1.hosts.proxier.test"}}}
	r = Compute([]Member{m(1, "mine", "proxier.test", "example.com"), m(2, "api", "full:api.proxier.test")}, srv, nil)
	check(t, r.Services[0], "example.com", Drop{Name: "proxier.test", Reason: ReasonGuarded, By: "nl-1", Via: "nl-1.hosts.proxier.test"})
	check(t, r.Services[1], "full:api.proxier.test")
	r = Compute([]Member{m(1, "google", "google.com", "dns.google"), m(2, "other", "full:dns.google")}, nil, map[string]string{"dns.google": "mtvpn:doh"})
	check(t, r.Services[0], "google.com", Drop{Name: "dns.google", Reason: ReasonPinned, Via: "mtvpn:doh"})
	check(t, r.Services[1], "", Drop{Name: "dns.google", Exact: true, Reason: ReasonPinned, Via: "mtvpn:doh"})
}

func TestCoveringCoveredByHolderMoved(t *testing.T) {
	chk := func(ok bool, f string, a ...any) {
		if t.Helper(); !ok {
			t.Errorf(f, a...)
		}
	}
	srv := []Server{{Name: "de-1", Hostnames: []string{"de-1.example.net"}}, {Name: "nl-1", Hostnames: []string{"nl-1.hosts.proxier.test", "proxy.proxier.test"}}}
	for _, c := range []struct {
		name, server, host string
		exact              bool
	}{
		{"proxier.test", "nl-1", "nl-1.hosts.proxier.test", false}, {"hosts.proxier.test", "nl-1", "nl-1.hosts.proxier.test", false},
		{"nl-1.hosts.proxier.test", "nl-1", "nl-1.hosts.proxier.test", false}, {"nl-1.hosts.proxier.test", "nl-1", "nl-1.hosts.proxier.test", true},
		{"proxy.proxier.test", "nl-1", "proxy.proxier.test", true}, {"proxier.test", "", "", true},
		{"x.nl-1.hosts.proxier.test", "", "", false}, {"example.net", "de-1", "de-1.example.net", false},
	} {
		s, h, ok := Covering(c.name, c.exact, srv)
		chk(s == c.server && h == c.host && ok == (c.server != ""), "Covering(%s, %v) = %s %s %v", c.name, c.exact, s, h, ok)
	}
	_, _, ok := Covering("proxier.test", false, nil)
	chk(!ok, "nil servers covered")

	ms := []Member{m(1, "openai", "openai.com", "full:chatgpt.com"), m(2, "mine", "api.openai.com", "full:chatgpt.com", "full:sora.com"), m(3, "big", "x.api.openai.com", "chatgpt.com", "full:sora.com")}
	chk(reflect.DeepEqual(CoveredBy("api.openai.com", false, ms, 2), []Cover{{Tag: "openai", Via: "openai.com"}}), "CoveredBy suffix")
	chk(reflect.DeepEqual(CoveredBy("chatgpt.com", true, ms, 2), []Cover{{Tag: "openai", Via: "chatgpt.com", Exact: true}, {Tag: "big", Via: "chatgpt.com"}}), "CoveredBy exact")
	chk(len(CoveredBy("chatgpt.com", false, ms[:2], 2)) == 0 && len(CoveredBy("example.org", false, ms, 0)) == 0, "false positive CoveredBy")
	for _, c := range []struct {
		name  string
		exact bool
		self  int64
		want  Cover
		ok    bool
	}{
		{"api.openai.com", false, 2, Cover{}, false}, {"chatgpt.com", true, 2, Cover{Tag: "big", Via: "chatgpt.com"}, true},
		{"sora.com", true, 2, Cover{}, false}, {"openai.com", false, 2, Cover{Tag: "openai", Via: "openai.com"}, true},
		{"sora.com", true, 3, Cover{Tag: "mine", Via: "sora.com", Exact: true}, true},
	} {
		got, ok := Holder(c.name, c.exact, ms, c.self)
		chk(got == c.want && ok == c.ok, "Holder(%s, %v, %d) = %+v %v", c.name, c.exact, c.self, got, ok)
	}
	check(t, Compute(ms, nil, nil).Services[1], "api.openai.com full:sora.com", Drop{Name: "chatgpt.com", Exact: true, Reason: ReasonCovered, By: "big", Via: "chatgpt.com"})

	yt, g := m(1, "youtube", "youtube.com", "googlevideo.com", "ytimg.com"), m(2, "google", "google.com", "googlevideo.com", "ytimg.com", "full:accounts.google.com")
	a, b := m(3, "a", "a.com"), m(4, "b", "b.com")
	chk(reflect.DeepEqual(Moved(Compute([]Member{yt, g}, nil, nil), Compute([]Member{g, yt}, nil, nil)), []Move{{Name: "googlevideo.com", From: "youtube", To: "google"}, {Name: "ytimg.com", From: "youtube", To: "google"}}), "moved")
	chk(len(Moved(Compute([]Member{a, b}, nil, nil), Compute([]Member{b, a}, nil, nil))) == 0, "disjoint moved")
	chk(reflect.DeepEqual(Moved(Compute([]Member{a}, nil, nil), Compute([]Member{b}, nil, nil)), []Move{{Name: "a.com", From: "a"}, {Name: "b.com", To: "b"}}), "arrive/leave")
}

func TestPrune(t *testing.T) {
	// Empty input and all-empty services.
	for _, in := range []Result{{}, {Services: []Owned{{ServiceID: 1, Tag: "empty"}}}} {
		got := Prune(in)
		if len(got.Services) != 0 || got.Count() != 0 {
			t.Errorf("Prune(%+v) = %+v, want empty", in, got)
		}
	}

	// Suffix covers child suffixes and exact domains both within and across services;
	// exact parent does NOT cover subdomains; sibling domains stay; fully pruned service drops.
	computed := Compute([]Member{
		m(1, "google", "google.com", "mail.google.com", "full:google.com", "full:docs.google.com", "full:youtubei.googleapis.com", "notgoogle.com"),
		m(2, "covered-only", "sub.mail.google.com", "full:api.google.com"),
		m(3, "siblings", "full:example.org", "a.example.org", "b.example.org", "full:c.example.org", "z.net", "a.net"),
	}, nil, nil)
	before := Compute([]Member{
		m(1, "google", "google.com", "mail.google.com", "full:google.com", "full:docs.google.com", "full:youtubei.googleapis.com", "notgoogle.com"),
		m(2, "covered-only", "sub.mail.google.com", "full:api.google.com"),
		m(3, "siblings", "full:example.org", "a.example.org", "b.example.org", "full:c.example.org", "z.net", "a.net"),
	}, nil, nil)

	got := Prune(computed)
	if !reflect.DeepEqual(computed, before) {
		t.Fatalf("Prune mutated input: %+v", computed)
	}
	if len(got.Services) != 2 || got.Count() != 9 {
		t.Fatalf("Prune services=%d count=%d: %+v", len(got.Services), got.Count(), got.Services)
	}
	check(t, got.Services[0], "google.com notgoogle.com full:youtubei.googleapis.com")
	if got.Services[0].ServiceID != 1 || got.Services[0].Tag != "google" || got.Services[0].Total != 5 {
		t.Errorf("service 0 metadata = %+v", got.Services[0])
	}
	check(t, got.Services[1], "a.example.org a.net b.example.org z.net full:c.example.org full:example.org")
	if got.Services[1].ServiceID != 3 || got.Services[1].Tag != "siblings" || got.Services[1].Total != 6 {
		t.Errorf("service 1 metadata = %+v", got.Services[1])
	}

	// Direct un-deduplicated Result: exact domain matching same-name suffix is also pruned.
	direct := Prune(Result{Services: []Owned{
		{ServiceID: 1, Tag: "a", Suffix: []string{"example.com"}, Exact: []string{"example.com", "sub.example.com", "keep.org"}, Total: 4},
	}})
	if len(direct.Services) != 1 {
		t.Fatalf("direct len=%d: %+v", len(direct.Services), direct.Services)
	}
	check(t, direct.Services[0], "example.com full:keep.org")

	// Deterministic across repeated calls, and cross-service cover when parent comes later in list order.
	cross := Compute([]Member{
		m(1, "narrow", "api.anthropic.com", "full:console.anthropic.com", "other.io"),
		m(2, "broad", "anthropic.com"),
	}, nil, nil)
	p1, p2 := Prune(cross), Prune(cross)
	if !reflect.DeepEqual(p1, p2) {
		t.Fatalf("Prune not deterministic: %+v vs %+v", p1, p2)
	}
	if len(p1.Services) != 2 {
		t.Fatalf("cross len=%d: %+v", len(p1.Services), p1.Services)
	}
	check(t, p1.Services[0], "other.io")
	check(t, p1.Services[1], "anthropic.com")
}
