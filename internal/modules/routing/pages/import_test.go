package pages_test

import (
	"net/url"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestImportPages(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.Up.V2fly("youtube", "youtube.com\n")
	list := h.Up.File("mtvpn-main.txt", "v2fly:youtube\nx=ftp://example.com/a\n")
	text := "services:\n  - anthropic\nservice_lists:\n  - " + list + "\nshadowrocket_base: " + h.Up.File("base.conf", srBase) + "\nshadowrocket_password: hunter2\n"

	sitetest.MustContain(t, h.Login.MustGet("/routing/lists"), `href="/routing/import"`, "Import from mtvpn…")
	body := h.Login.MustGet("/routing/import")
	sitetest.MustContain(t, body, "Import from mtvpn", "Moves your mtvpn.yaml setup in once.", "1 · Paste", "2 · Preview", "3 · Result", `name="text"`, `name="file"`, `aria-current="step"`)
	sitetest.AssertNoInline(t, "paste", body)
	sitetest.MustContain(t, mustUpload(t, h.Login, "/routing/import", url.Values{"text": {"services\n"}}, nil, 422, ""), "Line 1 is not &#39;key: value&#39;.")

	mustUpload(t, h.Login, "/routing/import", url.Values{}, map[string]sitetest.File{"file": {Name: "mtvpn.yaml", Data: []byte(text)}}, 303, "/routing/import/1")
	body = h.Login.MustGet("/routing/import/1")
	sitetest.MustContain(t, body, "3 selectors · 2 new · 0 already exist, reused · 1 can&#39;t be read",
		"ignored keys: shadowrocket_password · never stored", "v2fly:anthropic", "tag anthropic", "mtvpn-main.txt", "can&#39;t be read",
		`name="include" value="0" checked`, `name="list"`, "shadowrocket_base found · 6 lines, has a [Rule] section",
		`name="config_create" value="1" checked`, `value="iphone"`, "Import 2 services and 1 config", "Main&#39;s targets re-sync after the import.")
	sitetest.MustNotContain(t, body, "hunter2")
	sitetest.AssertNoInline(t, "preview", body)

	form := url.Values{"include": {"0", "1"}, "list": {"1"}, "config_create": {"1"}, "config_name": {"iphone"}, "config_list": {"1"}}
	h.Login.MustRedirect("/routing/import/1", form, "")
	sitetest.MustContain(t, h.Login.MustGet("/routing/import/1"), "Importing…", `hx-get="/routing/import/1/status"`, `hx-trigger="every 2s"`, "Resolve and create services")
	if rec := h.Login.Get("/routing/import/1/status", sitetest.HX); rec.Code != 200 || rec.Header().Get("Hx-Refresh") != "" {
		t.Errorf("running status: %d %v", rec.Code, rec.Header())
	}
	h.StartJobs()
	h.Drain()
	if rec := h.Login.Get("/routing/import/1/status", sitetest.HX); rec.Header().Get("Hx-Refresh") != "true" {
		t.Error("the poll doesn't reload after the end")
	}
	sitetest.MustContain(t, h.Login.MustGet("/routing/import/1"), "Created 2 · reused 0 · converted 0 · skipped 0", `href="/routing/services/1"`, "anthropic", "youtube",
		"Created iphone.", `href="/routing/shadowrocket/1"`, "Point Shadowrocket at the new URL:", "Add your routers")
	h.Login.MustRedirect("/routing/import/1", form, "")
	sitetest.MustContain(t, h.Login.MustGet("/routing/lists/1"), "Targets · 1", ">iphone<", "never fetched")
	sitetest.ExpectCode(t, h.Login.Get("/routing/import/99"), 404)
}
