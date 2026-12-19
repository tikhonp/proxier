package mtvpn_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mtvpn"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

const (
	base     = "[General]\ndns-server = system\n\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\nFINAL,DIRECT\n"
	password = "s3cr3t-Pa55-xyzzy"
)

func today(h *routingtest.Harness) string {
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.Up.V2fly("youtube", "youtube.com\nytimg.com\n")
	h.Up.V2fly("google", "google.com\n")
	h.Up.Site("main", "social", "instagram.com", "instagram.com", "cdninstagram.com")
	tunneled := h.Up.File("tunneled-domains.txt", "# my domains\nexample.com\nfull:api.example.org\nwww.example.com\n")
	list := h.Up.File("lists/mtvpn-main.txt", "# main\n- v2fly:youtube\n- google\n- iplist:instagram.com\n- v2fly:anthropic\n")
	b := h.Up.File("base.conf", base)
	return "router: 192.168.88.1\nservices:\n  - anthropic\n  - " + tunneled + "\nservice_lists:\n  - " + list +
		"\nshadowrocket_base: " + b + "\nshadowrocket_upload: https://copyparty.example/up/\nshadowrocket_user: alex\nshadowrocket_password: " + password + "\n"
}

func preview(t *testing.T, h *routingtest.Harness, text string) mtvpn.Import {
	t.Helper()
	return routingtest.Must(h.Mod.Import.Get(bg, routingtest.Must(h.Mod.Import.Preview(bg, 1, text, "admin"))(t), access.All))(t)
}
func allChoices(im mtvpn.Import) mtvpn.Choices {
	c := mtvpn.Choices{Include: map[int]bool{}, Convert: map[int]bool{}, ListID: im.ListID,
		CreateConfig: im.Shadowrocket.Create, ConfigName: im.Shadowrocket.Name, ConfigList: im.Shadowrocket.ListID}
	for i, r := range im.Rows {
		c.Include[i] = r.Include
	}
	return c
}
func runImport(t *testing.T, h *routingtest.Harness, im mtvpn.Import, c mtvpn.Choices) mtvpn.Import {
	t.Helper()
	routingtest.Must(h.Mod.Import.Run(bg, im.ID, access.All, c, "admin"))(t)
	h.StartJobs()
	h.Drain()
	return routingtest.Must(h.Mod.Import.Get(bg, im.ID, access.All))(t)
}
func listTags(t *testing.T, h *routingtest.Harness, listID int64) []string {
	t.Helper()
	return store.Map(routingtest.Must(h.Mod.Lists.View(bg, listID, nil))(t).Members, func(m lists.Member) string { return m.Service.Tag })
}

func everywhere(t *testing.T, h *routingtest.Harness, s string) (hits []string) {
	t.Helper()
	var tables []string
	sitetest.Must(t, h.App.DB.R.Select(&tables, `SELECT name FROM sqlite_master WHERE type = 'table'`))
	for _, tb := range tables {
		rows := routingtest.Must(h.App.DB.R.Query(`SELECT * FROM "` + tb + `"`))(t)
		cols, _ := rows.Columns()
		for rows.Next() {
			vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			sitetest.Must(t, rows.Scan(ptrs...))
			for i, v := range vals {
				if b, ok := v.([]byte); strings.Contains(fmt.Sprint(v), s) || (ok && bytes.Contains(b, []byte(s))) {
					hits = append(hits, tb+"."+cols[i])
				}
			}
		}
		_ = rows.Close()
	}
	return hits
}

func TestParseAndServiceList(t *testing.T) {
	f, err := mtvpn.Parse("# mtvpn config\nrouter: 192.168.88.1\nservices:\n  - anthropic\n  - \"iplist:youtube.com\"\n  - 'mine=https://example.com/list.txt'\n\n" +
		"service_lists:\n  - https://example.com/mtvpn-main.txt\nshadowrocket_base: \"https://files.example.com/base.conf\"\n" +
		"shadowrocket_password: 'hunter2: secret'\nshadowrocket_user: me\nempty_key:\n")
	want := mtvpn.File{
		Services:     []string{"anthropic", "iplist:youtube.com", "mine=https://example.com/list.txt"},
		ServiceLists: []string{"https://example.com/mtvpn-main.txt"},
		Base:         "https://files.example.com/base.conf",
		Ignored:      []string{"router", "shadowrocket_password", "shadowrocket_user", "empty_key"},
	}
	routingtest.Check(t, err == nil && reflect.DeepEqual(f, want), "Parse: %+v %v", f, err)
	f2, err := mtvpn.Parse("routers:\n  - 10.0.0.1 secret\nservices:\n")
	routingtest.Check(t, err == nil && len(f2.Services) == 0 && slices.Equal(f2.Ignored, []string{"routers"}), "ignored list items: %+v %v", f2, err)
	for _, tc := range []struct {
		text, msg string
		line      int
	}{
		{"- anthropic\n", "line 1 is a list item without a key", 1},
		{"services:\n  - a\nshadowrocket_password hunter2\n", "line 3 is not 'key: value'", 3},
	} {
		_, err := mtvpn.Parse(tc.text)
		pe, ok := errors.AsType[*mtvpn.ParseError](err)
		routingtest.Check(t, ok && pe.Line == tc.line && err.Error() == tc.msg && !strings.Contains(err.Error(), "hunter2"), "Parse(%q) = %v", tc.text, err)
	}
	_, err = mtvpn.Parse(strings.Repeat("#", mtvpn.MaxFile+1))
	routingtest.Check(t, errors.Is(err, mtvpn.ErrTooBig), "too big: %v", err)
	got, err := mtvpn.ReadServiceList("# mtvpn-main\nservices:\n- v2fly:youtube\n  - google   # comment\niplist:instagram.com\nhttps://example.com/a#b.txt\n\tlinkedin\t\n#netflix\n")
	routingtest.Check(t, err == nil && slices.Equal(got, []string{"v2fly:youtube", "google", "iplist:instagram.com", "https://example.com/a#b.txt", "linkedin"}), "ReadServiceList: %q %v", got, err)
	_, err = mtvpn.ReadServiceList("youtube\ngoogle maps\n")
	routingtest.Check(t, errors.As(err, new(*mtvpn.ListLineError)), "space inside: %v", err)
	for _, empty := range []string{"", "# comments\n\nservices:\n"} {
		_, err := mtvpn.ReadServiceList(empty)
		routingtest.Check(t, errors.Is(err, mtvpn.ErrEmptyList), "empty %q: %v", empty, err)
	}
}

func TestPreviewEndToEndAndResume(t *testing.T) {
	t.Run("preview edge cases", func(t *testing.T) {
		h := routingtest.New(t)
		list := h.Up.File("l.txt", "v2fly:anthropic\niplist:anthropic\nopenai\n")
		im := preview(t, h, "foo: bar\nservices:\n  - anthropic\nservice_lists:\n  - "+list+"\n")
		h.Check(len(im.Rows) == 2 && im.Rows[0].Selector == "v2fly:anthropic" && im.Rows[1].From == "l.txt" && slices.Equal(im.Ignored, []string{"foo"}) && len(everywhere(t, h, "bar")) == 0, "dedup/ignored: %+v", im)
		h.Up.Site("main", "ai", "anthropic.com", "anthropic.com")
		h.Upstream("iplist:anthropic.com")
		im = preview(t, h, "services:\n  - anthropic.com\n")
		h.Check(im.Rows[0].Status == mtvpn.StatusExists && im.Rows[0].ExistingAs == "iplist:anthropic.com", "exists: %+v", im.Rows[0])
		u := h.Up.File("list.txt", "example.com\n")
		im = preview(t, h, "services:\n  - mine="+u+"\n  - not a selector\n")
		h.Check(len(im.Rows) == 2 && im.Rows[0].URL && im.Rows[1].Status == mtvpn.StatusInvalid && im.Importable() == 1, "named/invalid: %+v", im.Rows)

		bad, empty := h.Up.File("gone.txt", "x\n"), h.Up.File("empty.txt", "# nothing\n")
		h.Up.Fail("/files/gone.txt", 404)
		im = preview(t, h, "services:\n  - anthropic\nservice_lists:\n  - "+bad+"\n  - ~/lists/local.txt\n  - "+empty+"\n")
		wantFail := []mtvpn.ListFailure{{URL: bad, Error: "HTTP 404"}, {URL: "~/lists/local.txt", Error: "mtvpn.err.list_path"}, {URL: empty, Error: "mtvpn.err.list_empty"}}
		h.Check(len(im.Rows) == 1 && slices.Equal(im.ListFailures, wantFail), "list failures: %+v", im.ListFailures)
		norule := h.Up.File("norule.conf", "[General]\n")
		for _, tc := range []struct{ val, problem string }{{"~/base.conf", "mtvpn.base.path"}, {norule, "mtvpn.base.no_rule"}} {
			im = preview(t, h, "shadowrocket_base: "+tc.val+"\n")
			h.Check(!im.Shadowrocket.Offered && im.Shadowrocket.Problem == tc.problem, "base %s: %+v", tc.val, im.Shadowrocket)
		}
		_, err := h.Mod.Import.Preview(bg, 1, " \n", "admin")
		h.Check(errors.As(err, new(store.FieldErrors)), "empty: %v", err)
		_, err = h.Mod.Import.Preview(bg, 1, "services\n", "admin")
		h.Check(errors.As(err, new(*mtvpn.ParseError)), "broken: %v", err)
	})

	t.Run("end to end idempotent and no secret stored", func(t *testing.T) {
		var log bytes.Buffer
		h := routingtest.New(t, routingtest.LogTo(&log))
		text := today(h)
		im := preview(t, h, text)
		h.Check(im.Shadowrocket.Offered && im.Shadowrocket.Create && im.Shadowrocket.Name == "iphone" && im.Shadowrocket.Lines == 6 && im.Shadowrocket.ListID == 1, "base: %+v", im.Shadowrocket)
		im = runImport(t, h, im, allChoices(im))
		h.Check(im.State == "done" && slices.Equal(listTags(t, h, 1), []string{"anthropic", "tunneled-domains", "youtube", "google", "instagram.com"}) && im.Shadowrocket.Outcome == mtvpn.Created, "after run: %+v", im)
		it, _ := h.Mod.Services.ByTag(bg, "tunneled-domains", access.All)
		c, err := h.Mod.Shadowrocket.Get(bg, im.Shadowrocket.ID, access.All)
		h.Check(it.Source == selector.URL && err == nil && c.Name == "iphone" && c.Rules > 0, "created: %+v %+v %v", it, c, err)
		h.Check(len(everywhere(t, h, password)) == 0 && len(everywhere(t, h, "copyparty.example")) == 0 && !strings.Contains(log.String(), password), "secret or ignored value leaked")

		updatedBefore := len(h.Events("routing.list_updated"))
		im2 := preview(t, h, text)
		h.Check(!im2.Shadowrocket.Create && im2.Shadowrocket.Name == "iphone-2", "second base: %+v", im2.Shadowrocket)
		im2 = runImport(t, h, im2, allChoices(im2))
		for _, r := range im2.Rows {
			h.Check(r.Outcome == mtvpn.Reused, "row %s: %s", r.Tag, r.Outcome)
		}
		_, err = h.Mod.Import.Run(bg, im2.ID, access.All, allChoices(im2), "admin")
		h.Check(len(h.Events("routing.list_updated")) == updatedBefore && err == mtvpn.ErrNotPreview, "second run: events=%d err=%v", len(h.Events("routing.list_updated")), err)
	})

	t.Run("convert guard failure owner and resume", func(t *testing.T) {
		h := routingtest.New(t)
		id := routingtest.Must(h.Mod.Import.Preview(bg, 2, today(h), "member:2"))(t)
		_, err := h.Mod.Import.Get(bg, id, access.Owner(3))
		h.Check(errors.Is(err, mtvpn.ErrNotFound), "other member saw import: %v", err)
		im := routingtest.Must(h.Mod.Import.Get(bg, id, access.All))(t)
		c := allChoices(im)
		c.Convert[1] = true
		im = runImport(t, h, im, c)
		it, err := h.Mod.Services.Get(bg, im.Rows[1].ServiceID, access.Owner(2))
		snap, _ := h.Mod.Services.Accepted(bg, im.Rows[1].ServiceID)
		h.Check(err == nil && it.Source == selector.Custom && it.Origin == "import" && it.OwnerID == 2 &&
			slices.Equal(snap.Set.Suffix, []string{"example.com", "www.example.com"}) && slices.Equal(snap.Set.Exact, []string{"api.example.org"}), "converted: %+v %+v %v", it, snap.Set, err)
		before := h.Up.Requests("/files/tunneled-domains.txt")
		h.RunSched("routing.refresh_round")
		h.Check(h.Up.Requests("/files/tunneled-domains.txt") == before, "converted custom service re-fetched URL")

		h.Servers.Put(1, "nl-1", "nl-1.hosts.example.net")
		h.Up.V2fly("hosts", "example.net\n")
		im3 := preview(t, h, "services:\n  - iplist:nosuchsite\n  - hosts\n")
		im = runImport(t, h, im3, allChoices(im3))
		h.Check(im.Rows[0].Outcome == mtvpn.Failed && im.Rows[0].Error == "not found on main, beta, russia" &&
			im.Rows[1].Outcome == mtvpn.Skipped && im.Rows[1].Guard != nil && im.Rows[1].Guard.Server == "nl-1", "fail/guard rows: %+v", im.Rows)

		// Resume across interruption.
		h2 := routingtest.New(t)
		for _, n := range []string{"a", "b", "c", "d"} {
			h2.Up.V2fly(n, n+".example.com\n")
		}
		im4 := preview(t, h2, "services:\n  - a\n  - b\n  - c\n  - d\n")
		h2.Up.Hang("/v2fly/data/c", true)
		routingtest.Must(h2.Mod.Import.Run(bg, im4.ID, access.All, allChoices(im4), "admin"))(t)
		h2.StartJobs()
		h2.WaitFor("two rows", func() bool {
			cur, _ := h2.Mod.Import.Get(bg, im4.ID, access.All)
			return cur.Rows[1].Outcome == mtvpn.Created
		})
		h2.StopJobs()
		cur, _ := h2.Mod.Import.Get(bg, im4.ID, access.All)
		h2.Check(cur.State == "running" && cur.Rows[2].Outcome == "", "mid-stop: %s %+v", cur.State, cur.Rows[2])
		h2.Up.Hang("/v2fly/data/c", false)
		h2.StartJobs()
		h2.Drain()
		cur, _ = h2.Mod.Import.Get(bg, im4.ID, access.All)
		st, _ := h2.Job(cur.JobID)
		h2.Check(cur.State == "done" && st == "succeeded" && slices.Equal(listTags(t, h2, 1), []string{"a", "b", "c", "d"}), "after resume: state=%s job=%s tags=%v", cur.State, st, listTags(t, h2, 1))
	})
}
