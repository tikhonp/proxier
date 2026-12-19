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
	if strings.Join(got, " ") != wantInstalls {
		t.Errorf("%s installs %q, want %q", o.Tag, strings.Join(got, " "), wantInstalls)
	}
	if (len(wantDropped) > 0 || len(o.Dropped) > 0) && !reflect.DeepEqual(o.Dropped, wantDropped) {
		t.Errorf("%s dropped %+v, want %+v", o.Tag, o.Dropped, wantDropped)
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
	r = Compute([]Member{m(1, "google", "google.com", "mail.google.com", "full:docs.google.com")}, nil, nil)
	check(t, r.Services[0], "google.com mail.google.com full:docs.google.com")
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
	srv := []Server{{Name: "de-1", Hostnames: []string{"de-1.example.net"}}, {Name: "nl-1", Hostnames: []string{"nl-1.hosts.proxier.test", "proxy.proxier.test"}}}
	for _, c := range []struct {
		name         string
		exact        bool
		server, host string
	}{
		{"proxier.test", false, "nl-1", "nl-1.hosts.proxier.test"},
		{"hosts.proxier.test", false, "nl-1", "nl-1.hosts.proxier.test"},
		{"nl-1.hosts.proxier.test", false, "nl-1", "nl-1.hosts.proxier.test"},
		{"nl-1.hosts.proxier.test", true, "nl-1", "nl-1.hosts.proxier.test"},
		{"proxy.proxier.test", true, "nl-1", "proxy.proxier.test"},
		{"proxier.test", true, "", ""},
		{"x.nl-1.hosts.proxier.test", false, "", ""},
		{"example.net", false, "de-1", "de-1.example.net"},
	} {
		if s, h, ok := Covering(c.name, c.exact, srv); s != c.server || h != c.host || ok != (c.server != "") {
			t.Errorf("Covering(%s, %v) = %s %s %v", c.name, c.exact, s, h, ok)
		}
	}
	if _, _, ok := Covering("proxier.test", false, nil); ok {
		t.Error("nil servers covered")
	}

	ms := []Member{m(1, "openai", "openai.com", "full:chatgpt.com"), m(2, "mine", "api.openai.com", "full:chatgpt.com", "full:sora.com"), m(3, "big", "x.api.openai.com", "chatgpt.com", "full:sora.com")}
	if got := CoveredBy("api.openai.com", false, ms, 2); !reflect.DeepEqual(got, []Cover{{Tag: "openai", Via: "openai.com"}}) {
		t.Errorf("CoveredBy: %+v", got)
	}
	if got := CoveredBy("chatgpt.com", true, ms, 2); !reflect.DeepEqual(got, []Cover{{Tag: "openai", Via: "chatgpt.com", Exact: true}, {Tag: "big", Via: "chatgpt.com"}}) {
		t.Errorf("CoveredBy exact: %+v", got)
	}
	if len(CoveredBy("chatgpt.com", false, ms[:2], 2)) != 0 || len(CoveredBy("example.org", false, ms, 0)) != 0 {
		t.Error("false positive CoveredBy")
	}
	for _, c := range []struct {
		name  string
		exact bool
		self  int64
		want  Cover
		ok    bool
	}{
		{"api.openai.com", false, 2, Cover{}, false},
		{"chatgpt.com", true, 2, Cover{Tag: "big", Via: "chatgpt.com"}, true},
		{"sora.com", true, 2, Cover{}, false},
		{"openai.com", false, 2, Cover{Tag: "openai", Via: "openai.com"}, true},
		{"sora.com", true, 3, Cover{Tag: "mine", Via: "sora.com", Exact: true}, true},
	} {
		if got, ok := Holder(c.name, c.exact, ms, c.self); got != c.want || ok != c.ok {
			t.Errorf("Holder(%s, %v, %d) = %+v %v", c.name, c.exact, c.self, got, ok)
		}
	}
	check(t, Compute(ms, nil, nil).Services[1], "api.openai.com full:sora.com", Drop{Name: "chatgpt.com", Exact: true, Reason: ReasonCovered, By: "big", Via: "chatgpt.com"})

	yt := m(1, "youtube", "youtube.com", "googlevideo.com", "ytimg.com")
	g := m(2, "google", "google.com", "googlevideo.com", "ytimg.com", "full:accounts.google.com")
	if got := Moved(Compute([]Member{yt, g}, nil, nil), Compute([]Member{g, yt}, nil, nil)); !reflect.DeepEqual(got, []Move{{Name: "googlevideo.com", From: "youtube", To: "google"}, {Name: "ytimg.com", From: "youtube", To: "google"}}) {
		t.Errorf("moved: %+v", got)
	}
	a, b := m(3, "a", "a.com"), m(4, "b", "b.com")
	if len(Moved(Compute([]Member{a, b}, nil, nil), Compute([]Member{b, a}, nil, nil))) != 0 {
		t.Error("disjoint moved")
	}
	if got := Moved(Compute([]Member{a}, nil, nil), Compute([]Member{b}, nil, nil)); !reflect.DeepEqual(got, []Move{{Name: "a.com", From: "a"}, {Name: "b.com", To: "b"}}) {
		t.Errorf("arrive/leave: %+v", got)
	}
}
