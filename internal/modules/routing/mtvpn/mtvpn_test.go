package mtvpn_test

import (
	"bytes"
	"context"
	"database/sql"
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
	id, err := h.Mod.Import.Preview(bg, 1, text, "admin")
	sitetest.Must(t, err)
	im, err := h.Mod.Import.Get(bg, id, access.All)
	sitetest.Must(t, err)
	return im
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
	_, err := h.Mod.Import.Run(bg, im.ID, access.All, c, "admin")
	sitetest.Must(t, err)
	h.StartJobs()
	h.Drain()
	out, err := h.Mod.Import.Get(bg, im.ID, access.All)
	sitetest.Must(t, err)
	return out
}

func listTags(t *testing.T, h *routingtest.Harness, listID int64) []string {
	t.Helper()
	v, err := h.Mod.Lists.View(bg, listID, nil)
	sitetest.Must(t, err)
	return store.Map(v.Members, func(m lists.Member) string { return m.Service.Tag })
}

func everywhere(t *testing.T, h *routingtest.Harness, s string) []string {
	t.Helper()
	var tables, hits []string
	sitetest.Must(t, h.App.DB.R.Select(&tables, `SELECT name FROM sqlite_master WHERE type = 'table'`))
	for _, tb := range tables {
		rows, err := h.App.DB.R.Query(`SELECT * FROM "` + tb + `"`)
		sitetest.Must(t, err)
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
	if err != nil || !reflect.DeepEqual(f, want) {
		t.Fatalf("Parse: %+v %v", f, err)
	}
	if f, err := mtvpn.Parse("routers:\n  - 10.0.0.1 secret\nservices:\n"); err != nil || len(f.Services) != 0 || !slices.Equal(f.Ignored, []string{"routers"}) {
		t.Errorf("ignored list items: %+v %v", f, err)
	}
	for _, tc := range []struct {
		text, msg string
		line      int
	}{
		{"- anthropic\n", "line 1 is a list item without a key", 1},
		{"services:\n  - a\nshadowrocket_password hunter2\n", "line 3 is not 'key: value'", 3},
	} {
		_, err := mtvpn.Parse(tc.text)
		if pe, ok := errors.AsType[*mtvpn.ParseError](err); !ok || pe.Line != tc.line || err.Error() != tc.msg || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Parse(%q) = %v", tc.text, err)
		}
	}
	if _, err := mtvpn.Parse(strings.Repeat("#", mtvpn.MaxFile+1)); !errors.Is(err, mtvpn.ErrTooBig) {
		t.Errorf("too big: %v", err)
	}
	got, err := mtvpn.ReadServiceList("# mtvpn-main\nservices:\n- v2fly:youtube\n  - google   # comment\niplist:instagram.com\nhttps://example.com/a#b.txt\n\tlinkedin\t\n#netflix\n")
	if err != nil || !slices.Equal(got, []string{"v2fly:youtube", "google", "iplist:instagram.com", "https://example.com/a#b.txt", "linkedin"}) {
		t.Errorf("ReadServiceList: %q %v", got, err)
	}
	if _, err := mtvpn.ReadServiceList("youtube\ngoogle maps\n"); !errors.As(err, new(*mtvpn.ListLineError)) {
		t.Errorf("space inside: %v", err)
	}
	for _, empty := range []string{"", "# comments\n\nservices:\n"} {
		if _, err := mtvpn.ReadServiceList(empty); !errors.Is(err, mtvpn.ErrEmptyList) {
			t.Errorf("empty %q: %v", empty, err)
		}
	}
}

func TestPreviewEndToEndAndResume(t *testing.T) {
	t.Run("preview edge cases", func(t *testing.T) {
		h := routingtest.New(t)
		list := h.Up.File("l.txt", "v2fly:anthropic\niplist:anthropic\nopenai\n")
		im := preview(t, h, "foo: bar\nservices:\n  - anthropic\nservice_lists:\n  - "+list+"\n")
		if len(im.Rows) != 2 || im.Rows[0].Selector != "v2fly:anthropic" || im.Rows[1].From != "l.txt" || !slices.Equal(im.Ignored, []string{"foo"}) || len(everywhere(t, h, "bar")) != 0 {
			t.Fatalf("dedup/ignored: %+v", im)
		}
		h.Up.Site("main", "ai", "anthropic.com", "anthropic.com")
		h.Upstream("iplist:anthropic.com")
		if im := preview(t, h, "services:\n  - anthropic.com\n"); im.Rows[0].Status != mtvpn.StatusExists || im.Rows[0].ExistingAs != "iplist:anthropic.com" {
			t.Errorf("exists: %+v", im.Rows[0])
		}
		u := h.Up.File("list.txt", "example.com\n")
		if im := preview(t, h, "services:\n  - mine="+u+"\n  - not a selector\n"); len(im.Rows) != 2 || !im.Rows[0].URL || im.Rows[1].Status != mtvpn.StatusInvalid || im.Importable() != 1 {
			t.Errorf("named/invalid: %+v", im.Rows)
		}
		bad := h.Up.File("gone.txt", "x\n")
		h.Up.Fail("/files/gone.txt", 404)
		empty := h.Up.File("empty.txt", "# nothing\n")
		im = preview(t, h, "services:\n  - anthropic\nservice_lists:\n  - "+bad+"\n  - ~/lists/local.txt\n  - "+empty+"\n")
		wantFail := []mtvpn.ListFailure{{URL: bad, Error: "HTTP 404"}, {URL: "~/lists/local.txt", Error: "mtvpn.err.list_path"}, {URL: empty, Error: "mtvpn.err.list_empty"}}
		if len(im.Rows) != 1 || !slices.Equal(im.ListFailures, wantFail) {
			t.Errorf("list failures: %+v", im.ListFailures)
		}
		if im := preview(t, h, "shadowrocket_base: ~/base.conf\n"); im.Shadowrocket.Offered || im.Shadowrocket.Problem != "mtvpn.base.path" {
			t.Errorf("path base: %+v", im.Shadowrocket)
		}
		norule := h.Up.File("norule.conf", "[General]\n")
		if im := preview(t, h, "shadowrocket_base: "+norule+"\n"); im.Shadowrocket.Offered || im.Shadowrocket.Problem != "mtvpn.base.no_rule" {
			t.Errorf("no rule: %+v", im.Shadowrocket)
		}
		if _, err := h.Mod.Import.Preview(bg, 1, " \n", "admin"); !errors.As(err, new(store.FieldErrors)) {
			t.Errorf("empty: %v", err)
		}
		if _, err := h.Mod.Import.Preview(bg, 1, "services\n", "admin"); !errors.As(err, new(*mtvpn.ParseError)) {
			t.Errorf("broken: %v", err)
		}
	})

	t.Run("end to end idempotent and no secret stored", func(t *testing.T) {
		var log bytes.Buffer
		h := routingtest.New(t, routingtest.LogTo(&log))
		text := today(h)
		im := preview(t, h, text)
		if sr := im.Shadowrocket; !sr.Offered || !sr.Create || sr.Name != "iphone" || sr.Lines != 6 || sr.ListID != 1 {
			t.Fatalf("base: %+v", sr)
		}
		im = runImport(t, h, im, allChoices(im))
		if im.State != "done" || !slices.Equal(listTags(t, h, 1), []string{"anthropic", "tunneled-domains", "youtube", "google", "instagram.com"}) || im.Shadowrocket.Outcome != mtvpn.Created {
			t.Fatalf("after run: %+v", im)
		}
		if it, _ := h.Mod.Services.ByTag(bg, "tunneled-domains", access.All); it.Source != selector.URL {
			t.Errorf("source: %+v", it)
		}
		if c, err := h.Mod.Shadowrocket.Get(bg, im.Shadowrocket.ID, access.All); err != nil || c.Name != "iphone" || c.Rules == 0 {
			t.Errorf("config: %+v %v", c, err)
		}
		if len(everywhere(t, h, password)) != 0 || len(everywhere(t, h, "copyparty.example")) != 0 || strings.Contains(log.String(), password) {
			t.Error("secret or ignored value leaked")
		}
		updatedBefore := len(h.Events("routing.list_updated"))
		im2 := preview(t, h, text)
		if im2.Shadowrocket.Create || im2.Shadowrocket.Name != "iphone-2" {
			t.Errorf("second base: %+v", im2.Shadowrocket)
		}
		im2 = runImport(t, h, im2, allChoices(im2))
		for _, r := range im2.Rows {
			if r.Outcome != mtvpn.Reused {
				t.Errorf("row %s: %s", r.Tag, r.Outcome)
			}
		}
		if len(h.Events("routing.list_updated")) != updatedBefore {
			t.Error("second import updated list")
		}
		if _, err := h.Mod.Import.Run(bg, im2.ID, access.All, allChoices(im2), "admin"); err != mtvpn.ErrNotPreview {
			t.Errorf("re-run: %v", err)
		}
	})

	t.Run("convert guard failure owner and resume", func(t *testing.T) {
		h := routingtest.New(t)
		text := today(h)
		id, err := h.Mod.Import.Preview(bg, 2, text, "member:2")
		sitetest.Must(t, err)
		if _, err := h.Mod.Import.Get(bg, id, access.Owner(3)); !errors.Is(err, mtvpn.ErrNotFound) {
			t.Fatalf("other member saw import: %v", err)
		}
		im, _ := h.Mod.Import.Get(bg, id, access.All)
		c := allChoices(im)
		c.Convert[1] = true
		im = runImport(t, h, im, c)
		if it, err := h.Mod.Services.Get(bg, im.Rows[1].ServiceID, access.Owner(2)); err != nil || it.Source != selector.Custom || it.Origin != "import" || it.OwnerID != 2 {
			t.Fatalf("converted: %+v %v", it, err)
		}
		if snap, _ := h.Mod.Services.Accepted(bg, im.Rows[1].ServiceID); !slices.Equal(snap.Set.Suffix, []string{"example.com", "www.example.com"}) || !slices.Equal(snap.Set.Exact, []string{"api.example.org"}) {
			t.Errorf("converted names: %+v", snap.Set)
		}
		before := h.Up.Requests("/files/tunneled-domains.txt")
		h.RunSchedule("routing.refresh_round")
		h.Drain()
		if h.Up.Requests("/files/tunneled-domains.txt") != before {
			t.Error("converted custom service re-fetched URL")
		}
		h.Servers.Put(1, "nl-1", "nl-1.hosts.example.net")
		h.Up.V2fly("hosts", "example.net\n")
		im3 := preview(t, h, "services:\n  - iplist:nosuchsite\n  - hosts\n")
		im = runImport(t, h, im3, allChoices(im3))
		if im.Rows[0].Outcome != mtvpn.Failed || im.Rows[0].Error != "not found on main, beta, russia" || im.Rows[1].Outcome != mtvpn.Skipped || im.Rows[1].Guard == nil || im.Rows[1].Guard.Server != "nl-1" {
			t.Errorf("fail/guard rows: %+v", im.Rows)
		}

		// Resume across interruption.
		h2 := routingtest.New(t)
		for _, n := range []string{"a", "b", "c", "d"} {
			h2.Up.V2fly(n, n+".example.com\n")
		}
		im4 := preview(t, h2, "services:\n  - a\n  - b\n  - c\n  - d\n")
		h2.Up.Hang("/v2fly/data/c", true)
		_, err = h2.Mod.Import.Run(bg, im4.ID, access.All, allChoices(im4), "admin")
		sitetest.Must(t, err)
		h2.StartJobs()
		h2.WaitFor("two rows", func() bool {
			cur, _ := h2.Mod.Import.Get(bg, im4.ID, access.All)
			return cur.Rows[1].Outcome == mtvpn.Created
		})
		h2.StopJobs()
		if cur, _ := h2.Mod.Import.Get(bg, im4.ID, access.All); cur.State != "running" || cur.Rows[2].Outcome != "" {
			t.Fatalf("mid-stop: %s %+v", cur.State, cur.Rows[2])
		}
		h2.Up.Hang("/v2fly/data/c", false)
		h2.StartJobs()
		h2.Drain()
		cur, _ := h2.Mod.Import.Get(bg, im4.ID, access.All)
		var job sql.NullInt64
		_ = h2.App.DB.R.Get(&job, `SELECT job_id FROM routing_imports WHERE id = ?`, im4.ID)
		if st, _ := h2.Job(job.Int64); cur.State != "done" || st != "succeeded" || !slices.Equal(listTags(t, h2, 1), []string{"a", "b", "c", "d"}) {
			t.Fatalf("after resume: state=%s job=%s tags=%v", cur.State, st, listTags(t, h2, 1))
		}
	})
}
