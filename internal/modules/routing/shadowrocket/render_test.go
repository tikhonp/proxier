package shadowrocket_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
)

var (
	at     = time.Date(2026, 10, 5, 4, 12, 33, 0, time.UTC)
	blocks = []shadowrocket.Block{
		{Tag: "anthropic", Rules: []shadowrocket.Rule{{Name: "anthropic.com"}, {Name: "claude.ai"}}},
		{Tag: "youtube", Rules: []shadowrocket.Rule{{Name: "youtube.com"}, {Name: "youtubei.googleapis.com", Exact: true}}},
	}
)

const ours = "\n# Services from routing list \"Main\", by Proxier (2026-10-05 04:12 UTC)\n" +
	"\n# anthropic\nDOMAIN-SUFFIX,anthropic.com,PROXY\nDOMAIN-SUFFIX,claude.ai,PROXY\n" +
	"\n# youtube\nDOMAIN-SUFFIX,youtube.com,PROXY\nDOMAIN,youtubei.googleapis.com,PROXY\n"

func TestRenderValidateAndRules(t *testing.T) {
	head := "[General]\nbypass-system = true\ndns-server = system\n\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\nRULE-SET,https://example.com/ru.list,DIRECT\n"
	tail := "FINAL,DIRECT\n\n[Host]\nlocalhost = 127.0.0.1\n"
	for _, tc := range []struct{ name, base, want string }{
		{"before final", head + tail, head + ours + tail},
		{"lower case first final", "[rule]\nDOMAIN,a.example,DIRECT\nfinal,proxy\nFINAL,DIRECT\n", "[rule]\nDOMAIN,a.example,DIRECT\n" + ours + "final,proxy\nFINAL,DIRECT\n"},
		{"no final before next section", "[General]\nloglevel = notify\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\n[Host]\nlocalhost = 127.0.0.1\n",
			"[General]\nloglevel = notify\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\n" + ours + "FINAL,DIRECT\n\n[Host]\nlocalhost = 127.0.0.1\n"},
		{"no final no trailing newline", "[Rule]\nDOMAIN,a.example,DIRECT", "[Rule]\nDOMAIN,a.example,DIRECT\n" + ours + "FINAL,DIRECT\n"},
		{"empty rule section", "[Rule]\n", "[Rule]\n" + ours + "FINAL,DIRECT\n"},
		{"trailing blank lines preserved", "# my config ; v3\n[General]\n  ipv6 = false  \n\n[Rule]\n# ads first\nRULE-SET,https://example.com/ads.list,REJECT\n\n\n[Host]\n",
			"# my config ; v3\n[General]\n  ipv6 = false  \n\n[Rule]\n# ads first\nRULE-SET,https://example.com/ads.list,REJECT\n" + ours + "FINAL,DIRECT\n\n\n[Host]\n"},
		{"crlf preserved", "[General]\r\nx = 1\r\n\r\n[Rule]\r\nRULE-SET,https://example.com/a.list,REJECT\r\nFINAL,DIRECT\r\n",
			"[General]\r\nx = 1\r\n\r\n[Rule]\r\nRULE-SET,https://example.com/a.list,REJECT\r\n" + strings.ReplaceAll(ours, "\n", "\r\n") + "FINAL,DIRECT\r\n"},
	} {
		if out, err := shadowrocket.Render([]byte(tc.base), "Main", blocks, "PROXY", at); err != nil || string(out) != tc.want {
			t.Errorf("%s: err=%v\ngot:\n%q\nwant:\n%q", tc.name, err, string(out), tc.want)
		}
	}
	for _, bad := range []string{"", "[General]\nx = 1\n", "[Rules]\n", "# [Rule]\n", "RULE-SET,x,REJECT\n"} {
		if _, err := shadowrocket.Render([]byte(bad), "Main", blocks, "PROXY", at); !errors.Is(err, shadowrocket.ErrNoRule) {
			t.Errorf("%q render: %v", bad, err)
		}
		if err := shadowrocket.Validate([]byte(bad)); !errors.Is(err, shadowrocket.ErrNoRule) {
			t.Errorf("%q validate: %v", bad, err)
		}
	}
	if err := shadowrocket.Validate([]byte("  [RULE]  \n")); err != nil {
		t.Errorf("[RULE] spaces: %v", err)
	}
	if err := shadowrocket.Validate([]byte("[Rule]\n" + strings.Repeat("#", shadowrocket.MaxBase))); !errors.Is(err, shadowrocket.ErrTooBig) {
		t.Errorf("too big: %v", err)
	}
	if err := shadowrocket.Validate([]byte("[Rule]\n\xff\n")); !errors.Is(err, shadowrocket.ErrNotUTF8) {
		t.Errorf("not utf8: %v", err)
	}
	out, err := shadowrocket.Render([]byte("[Rule]\nFINAL,DIRECT\n"), "Parents", blocks, "Proxy-Group-A", at.In(time.FixedZone("MSK", 3*3600)))
	if err != nil || !strings.Contains(string(out), "# Services from routing list \"Parents\", by Proxier (2026-10-05 04:12 UTC)\n") || strings.Count(string(out), ",Proxy-Group-A") != 4 {
		t.Fatalf("custom policy: %v\n%s", err, out)
	}

	view := func(ms ...own.Member) lists.View { return lists.View{Result: own.Compute(ms, nil, nil)} }
	m := func(id int64, tag string, suffix, exact []string) own.Member {
		return own.Member{ServiceID: id, Tag: tag, Set: snapshot.New(suffix, exact, nil)}
	}
	if got := shadowrocket.Rules(view(m(1, "anthropic", []string{"anthropic.com"}, nil), m(2, "mine", nil, []string{"console.anthropic.com"}))); !reflect.DeepEqual(got, []shadowrocket.Block{{Tag: "anthropic", Rules: []shadowrocket.Rule{{Name: "anthropic.com"}}}}) {
		t.Errorf("cross-service cover: %+v", got)
	}
	got := shadowrocket.Rules(view(
		m(1, "google", []string{"youtube.com", "google.com"}, []string{"z.example.org", "a.example.net"}),
		m(2, "youtube", []string{"youtube.com", "ytimg.com"}, nil),
	))
	want := []shadowrocket.Block{
		{Tag: "google", Rules: []shadowrocket.Rule{{Name: "google.com"}, {Name: "youtube.com"}, {Name: "a.example.net", Exact: true}, {Name: "z.example.org", Exact: true}}},
		{Tag: "youtube", Rules: []shadowrocket.Rule{{Name: "ytimg.com"}}},
	}
	if !reflect.DeepEqual(got, want) || shadowrocket.Count(got) != 5 {
		t.Errorf("shared: %+v count=%d", got, shadowrocket.Count(got))
	}
	if got := shadowrocket.Rules(view(m(1, "google", []string{"google.com", "mail.google.com"}, []string{"google.com", "api.google.com", "other.org"}))); !reflect.DeepEqual(got, []shadowrocket.Block{{Tag: "google", Rules: []shadowrocket.Rule{{Name: "google.com"}, {Name: "other.org", Exact: true}}}}) {
		t.Errorf("within-service cover: %+v", got)
	}
}
