package mihomo_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mihomo"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/httpx"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"go.yaml.in/yaml/v3"
)

var bg = context.Background()

const customTemplate = `mode: rule
proxy-providers:
  proxier:
    type: http
    url: "{{proxy_url}}"
rule-providers:
  txt:
    type: http
    behavior: domain
    format: text
    url: "{{rules_url}}"
  yaml:
    type: http
    behavior: domain
    format: yaml
    url: "{{rules_yaml_url}}"
rules:
  - DOMAIN,{{proxier_host}},DIRECT
  - RULE-SET,txt,PROXY
  - MATCH,DIRECT
`

func fetch(h *routingtest.Harness, method, path string, hdr ...http.Header) *httptest.ResponseRecorder {
	var hh http.Header
	if len(hdr) > 0 {
		hh = hdr[0]
	}
	return h.Do(sitetest.Req{Method: method, Path: path, Addr: "198.51.100.42:5000", Header: hh})
}

func pathOf(u string) string {
	return strings.TrimPrefix(u, "http://proxier.test")
}

func TestValidateAndRender(t *testing.T) {
	if err := mihomo.ValidateTemplate([]byte(mihomo.StarterTemplate)); err != nil {
		t.Fatalf("StarterTemplate invalid: %v", err)
	}
	if strings.Contains(mihomo.StarterTemplate, "external-controller:") || strings.Contains(mihomo.StarterTemplate, "path:") {
		t.Fatalf("StarterTemplate must not enable external-controller or static provider path:\n%s", mihomo.StarterTemplate)
	}
	exactMax := "mode: rule\n# " + strings.Repeat("a", mihomo.MaxTemplate-len("mode: rule\n# "))
	if err := mihomo.ValidateTemplate([]byte(exactMax)); err != nil {
		t.Fatalf("exact MaxTemplate failed: %v", err)
	}
	for _, tc := range []struct {
		name string
		in   []byte
		want error
	}{
		{"empty", nil, mihomo.ErrBadYAML},
		{"spaces", []byte("   \n\t\n"), mihomo.ErrBadYAML},
		{"invalid yaml", []byte("mode: [unclosed\n"), mihomo.ErrBadYAML},
		{"multi doc", []byte("mode: rule\n---\nother: 1\n"), mihomo.ErrBadYAML},
		{"trailing bad doc", []byte("mode: rule\n---\n: bad: [\n"), mihomo.ErrBadYAML},
		{"yaml list", []byte("- a\n- b\n"), mihomo.ErrBadYAML},
		{"yaml scalar", []byte("hello"), mihomo.ErrBadYAML},
		{"empty mapping", []byte("{}\n"), mihomo.ErrBadYAML},
		{"not utf8", []byte("mode: \xff\xfe\n"), mihomo.ErrNotUTF8},
		{"too big", []byte("mode: rule\n# " + strings.Repeat("x", mihomo.MaxTemplate)), mihomo.ErrTooBig},
	} {
		if err := mihomo.ValidateTemplate(tc.in); !errors.Is(err, tc.want) {
			t.Errorf("ValidateTemplate(%s) = %v, want %v", tc.name, err, tc.want)
		}
	}

	// RenderRulesText & RenderRulesYAML on populated and empty results.
	res := own.Prune(own.Compute([]own.Member{
		{ServiceID: 1, Tag: "anthropic", Set: snapshot.New([]string{"anthropic.com", "claude.ai"}, nil, nil)},
		{ServiceID: 2, Tag: "empty", Set: snapshot.New([]string{"api.anthropic.com"}, nil, nil)},
		{ServiceID: 3, Tag: "youtube", Set: snapshot.New([]string{"youtube.com"}, []string{"youtubei.googleapis.com"}, nil)},
	}, nil, nil))
	wantTxt := "# Services from routing list \"Main\", by Proxier\n" +
		"# anthropic\n+.anthropic.com\n+.claude.ai\n" +
		"# youtube\n+.youtube.com\nyoutubei.googleapis.com\n"
	gotTxt := string(mihomo.RenderRulesText("Main", res))
	if gotTxt != wantTxt {
		t.Errorf("RenderRulesText:\ngot:\n%s\nwant:\n%s", gotTxt, wantTxt)
	}

	wantYAML := "# Services from routing list \"Main\", by Proxier\n" +
		"payload:\n  - '+.anthropic.com'\n  - '+.claude.ai'\n  - '+.youtube.com'\n  - 'youtubei.googleapis.com'\n"
	gotYAML := mihomo.RenderRulesYAML("Main", res)
	if string(gotYAML) != wantYAML {
		t.Errorf("RenderRulesYAML:\ngot:\n%s\nwant:\n%s", string(gotYAML), wantYAML)
	}
	var parsed struct {
		Payload []string `yaml:"payload"`
	}
	if err := yaml.Unmarshal(gotYAML, &parsed); err != nil || strings.Join(parsed.Payload, ",") != "+.anthropic.com,+.claude.ai,+.youtube.com,youtubei.googleapis.com" {
		t.Errorf("YAML parse: err=%v payload=%v", err, parsed.Payload)
	}

	emptyTxt := string(mihomo.RenderRulesText("Main", own.Result{}))
	emptyYAML := mihomo.RenderRulesYAML("Main", own.Result{})
	if emptyTxt != "# Services from routing list \"Main\", by Proxier\n" {
		t.Errorf("empty rules.txt = %q", emptyTxt)
	}
	if string(emptyYAML) != "# Services from routing list \"Main\", by Proxier\npayload: []\n" {
		t.Errorf("empty rules.yaml = %q", string(emptyYAML))
	}
	parsed.Payload = nil
	if err := yaml.Unmarshal(emptyYAML, &parsed); err != nil || len(parsed.Payload) != 0 {
		t.Errorf("empty YAML parse: err=%v payload=%v", err, parsed.Payload)
	}

	// Multiline, Unicode line/paragraph separator, and control-character list names are sanitized in header comments.
	dirtyName := "Main\n+.evil.example\r\n\tbad\u2028+.sep1.example\u2029+.sep2.example"
	dirtyTxt := string(mihomo.RenderRulesText(dirtyName, res))
	dirtyYAML := mihomo.RenderRulesYAML(dirtyName, res)
	if strings.Contains(dirtyTxt, "\n+.evil.example") || strings.ContainsAny(dirtyTxt, "\u2028\u2029") || strings.Count(dirtyTxt, "\n") != strings.Count(wantTxt, "\n") {
		t.Errorf("RenderRulesText did not sanitize multiline list name:\n%s", dirtyTxt)
	}
	parsed.Payload = nil
	if err := yaml.Unmarshal(dirtyYAML, &parsed); err != nil || strings.ContainsAny(string(dirtyYAML), "\u2028\u2029") || len(parsed.Payload) != 4 || strings.Count(string(dirtyYAML), "\n") != strings.Count(wantYAML, "\n") {
		t.Errorf("RenderRulesYAML did not sanitize multiline list name: err=%v payload=%v\n%s", err, parsed.Payload, string(dirtyYAML))
	}

	// RenderConfig replaces every placeholder including repeated occurrences.
	rendered := string(mihomo.RenderConfig(
		"a={{proxy_url}} b={{rules_url}} c={{rules_yaml_url}} d={{proxier_host}} d2={{proxier_host}}",
		"https://p.test/s/t?format=mihomo", "https://p.test/r/l/rules.txt", "https://p.test/r/l/rules.yaml", "p.test",
	))
	wantCfg := "a=https://p.test/s/t?format=mihomo b=https://p.test/r/l/rules.txt c=https://p.test/r/l/rules.yaml d=p.test d2=p.test"
	if rendered != wantCfg {
		t.Errorf("RenderConfig = %q, want %q", rendered, wantCfg)
	}

	// ETag is strong quoted SHA-256 prefix, deterministic and sensitive to changes.
	e1, e2, e3 := mihomo.ETag([]byte("abc")), mihomo.ETag([]byte("abc")), mihomo.ETag([]byte("abd"))
	if !regexp.MustCompile(`^"[0-9a-f]{32}"$`).MatchString(e1) || e1 != e2 || e1 == e3 {
		t.Errorf("ETags: %q %q %q", e1, e2, e3)
	}

	for raw, want := range map[string]string{
		"Mac mini": "mac-mini", "  mac-mini  ": "mac-mini", "MBP_14.local": "mbp_14.local", "мамин": "",
	} {
		if got := mihomo.CleanName(raw); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestServeRules(t *testing.T) {
	h := routingtest.New(t)
	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nconsole.anthropic.com\n")
	h.Up.V2fly("youtube", "youtube.com\nfull:youtubei.googleapis.com\nfull:docs.anthropic.com\n")
	anth, yt := h.Upstream("v2fly:anthropic"), h.Upstream("v2fly:youtube")
	h.List("Main", anth, yt)
	// Inject a guarded server hostname into anthropic's accepted snapshot (as if refreshed upstream).
	h.Exec(`UPDATE routing_snapshots SET suffix = 'anthropic.com' || char(10) || 'claude.ai' || char(10) || 'console.anthropic.com' || char(10) || 'proxier.test', suffix_count = 4 WHERE service_id = ? AND status = 'accepted'`, anth)

	sitetest.Must(t, h.Mod.Lists.EnableRulesToken(bg, 1, access.All, "admin"))
	txtURL, yamlURL, ok, err := h.Mod.Lists.RulesURLs(bg, 1, access.All)
	h.Check(err == nil && ok, "RulesURLs: %v %v", ok, err)
	txtPath, yamlPath := pathOf(txtURL), pathOf(yamlURL)

	// GET rules.txt: suffix +., bare exact, pruned covered subdomains, guarded server hostname omitted.
	rec := fetch(h, "GET", txtPath)
	wantTxt := "# Services from routing list \"Main\", by Proxier\n" +
		"# anthropic\n+.anthropic.com\n+.claude.ai\n" +
		"# youtube\n+.youtube.com\nyoutubei.googleapis.com\n"
	etagTxt := rec.Header().Get("ETag")
	h.Check(rec.Code == 200 && rec.Header().Get("Content-Type") == "text/plain; charset=utf-8" &&
		strings.Contains(rec.Header().Get("Cache-Control"), "no-store") && len(rec.Result().Cookies()) == 0 &&
		etagTxt == mihomo.ETag([]byte(wantTxt)) && rec.Body.String() == wantTxt,
		"rules.txt: code=%d ct=%q etag=%q\n%s", rec.Code, rec.Header().Get("Content-Type"), etagTxt, rec.Body.String())

	// No timestamp: advancing clock keeps bytes and ETag identical.
	h.Advance(3 * time.Hour)
	recLater := fetch(h, "GET", txtPath)
	h.Check(recLater.Code == 200 && recLater.Body.String() == wantTxt && recLater.Header().Get("ETag") == etagTxt, "output drifted with clock")

	// GET rules.yaml: valid YAML payload with identical domains.
	recY := fetch(h, "GET", yamlPath)
	var parsed struct {
		Payload []string `yaml:"payload"`
	}
	sitetest.Must(t, yaml.Unmarshal(recY.Body.Bytes(), &parsed))
	etagYAML := recY.Header().Get("ETag")
	h.Check(recY.Code == 200 && recY.Header().Get("Content-Type") == "text/yaml; charset=utf-8" &&
		etagYAML == mihomo.ETag(recY.Body.Bytes()) &&
		strings.Join(parsed.Payload, ",") == "+.anthropic.com,+.claude.ai,+.youtube.com,youtubei.googleapis.com",
		"rules.yaml: code=%d ct=%q payload=%v\n%s", recY.Code, recY.Header().Get("Content-Type"), parsed.Payload, recY.Body.String())

	// If-None-Match: exact, weak, comma-list, wildcard -> 304; mismatch -> 200.
	for _, inm := range []string{etagTxt, "W/" + etagTxt, `"0000", ` + etagTxt + `, "ffff"`, "*"} {
		r304 := fetch(h, "GET", txtPath, http.Header{"If-None-Match": {inm}})
		h.Check(r304.Code == http.StatusNotModified && r304.Body.Len() == 0 && r304.Header().Get("ETag") == etagTxt, "INM %q: code=%d len=%d", inm, r304.Code, r304.Body.Len())
	}
	rMiss := fetch(h, "GET", txtPath, http.Header{"If-None-Match": {`"deadbeef"`}})
	h.Check(rMiss.Code == 200 && rMiss.Body.String() == wantTxt, "INM miss: code=%d", rMiss.Code)

	// HEAD returns 200 with headers and empty body; HEAD with matching ETag returns 304.
	for _, tc := range []struct{ p, ct, etag string }{
		{txtPath, "text/plain; charset=utf-8", etagTxt},
		{yamlPath, "text/yaml; charset=utf-8", etagYAML},
	} {
		hd := fetch(h, "HEAD", tc.p)
		h.Check(hd.Code == 200 && hd.Body.Len() == 0 && hd.Header().Get("Content-Type") == tc.ct && hd.Header().Get("ETag") == tc.etag, "HEAD %s: %d len=%d ct=%q etag=%q", tc.p, hd.Code, hd.Body.Len(), hd.Header().Get("Content-Type"), hd.Header().Get("ETag"))
		hd304 := fetch(h, "HEAD", tc.p, http.Header{"If-None-Match": {tc.etag}})
		h.Check(hd304.Code == http.StatusNotModified && hd304.Body.Len() == 0, "HEAD 304 %s: %d", tc.p, hd304.Code)
	}

	// Zero DB writes on rule-provider fetch: hold the sole DB.W connection open while fetching.
	eventsBefore := len(h.Events(""))
	tx, err := h.App.DB.W.Begin()
	sitetest.Must(t, err)
	recRO := fetch(h, "GET", txtPath)
	recROY := fetch(h, "GET", yamlPath)
	sitetest.Must(t, tx.Rollback())
	h.Check(recRO.Code == 200 && recROY.Code == 200 && len(h.Events("")) == eventsBefore, "ServeRules wrote to DB: txt=%d yaml=%d events=%d/%d", recRO.Code, recROY.Code, len(h.Events("")), eventsBefore)

	// Adding a service changes ETag so the previous If-None-Match returns 200 OK.
	extra := h.Custom("extra", "extra.example")
	sitetest.Must(t, h.Mod.Lists.Add(bg, 1, access.All, []int64{extra}, "admin"))
	recAfterAdd := fetch(h, "GET", txtPath, http.Header{"If-None-Match": {etagTxt}})
	h.Check(recAfterAdd.Code == 200 && recAfterAdd.Header().Get("ETag") != etagTxt && strings.Contains(recAfterAdd.Body.String(), "+.extra.example\n"), "etag did not change on service add")

	// Empty routing list serves valid empty payload: [] and header-only text.
	emptyList := h.List("Empty")
	sitetest.Must(t, h.Mod.Lists.EnableRulesToken(bg, emptyList, access.All, "admin"))
	eTxt, eYAML, _, _ := h.Mod.Lists.RulesURLs(bg, emptyList, access.All)
	reT, reY := fetch(h, "GET", pathOf(eTxt)), fetch(h, "GET", pathOf(eYAML))
	h.Check(reT.Code == 200 && reT.Body.String() == "# Services from routing list \"Empty\", by Proxier\n", "empty txt: %d %q", reT.Code, reT.Body.String())
	h.Check(reY.Code == 200 && reY.Body.String() == "# Services from routing list \"Empty\", by Proxier\npayload: []\n", "empty yaml: %d %q", reY.Code, reY.Body.String())

	// Unknown token, malformed token, wrong filename -> 404.
	tok := strings.Split(txtPath, "/")[2]
	for _, bad := range []string{
		"/r/" + strings.Repeat("a", 43) + "/rules.txt",
		"/r/" + strings.Repeat("a", 43) + "/rules.yaml",
		"/r/short/rules.txt",
		"/r/" + tok[:25] + "!/rules.txt",
		"/r/" + tok + "/other.txt",
		"/r/" + tok + "/rules.json",
		"/r/" + tok + "/rules.conf",
	} {
		h.Check(fetch(h, "GET", bad).Code == 404, "%s did not 404", bad)
	}

	// Regenerating rules_token invalidates old URL immediately and updates a Mihomo config following the list.
	tplID := routingtest.Must(h.Mod.Mihomo.CreateTemplate(bg, routingtest.Owner, "macOS", customTemplate, "", "admin"))(t)
	linkID := h.Links.Add(1, "mac-link", "Family", "active")
	cfgID := routingtest.Must(h.Mod.Mihomo.CreateConfig(bg, routingtest.Owner, mihomo.NewConfig{
		Name: "mac-mini", TemplateID: tplID, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: linkID,
	}, "admin"))(t)
	cfgPath := pathOf(routingtest.Must(h.Mod.Mihomo.ConfigURL(bg, cfgID, access.All))(t))

	sitetest.Must(t, h.Mod.Lists.RegenerateRulesToken(bg, 1, access.All, "admin"))
	newTxt, newYAML, _, _ := h.Mod.Lists.RulesURLs(bg, 1, access.All)
	cfgBody := fetch(h, "GET", cfgPath).Body.String()
	h.Check(fetch(h, "GET", txtPath).Code == 404 && fetch(h, "GET", yamlPath).Code == 404 &&
		fetch(h, "GET", pathOf(newTxt)).Code == 200 && fetch(h, "GET", pathOf(newYAML)).Code == 200 &&
		strings.Contains(cfgBody, newTxt) && strings.Contains(cfgBody, newYAML) && !strings.Contains(cfgBody, txtURL),
		"rules_token regen propagation failed:\n%s", cfgBody)

	// Turning off rules_token while referenced by a Mihomo config is refused; succeeds after deleting config.
	h.Check(errors.Is(h.Mod.Lists.DisableRulesToken(bg, 1, access.All, "admin"), lists.ErrRulesInUse), "allowed disabling rules_token in use")
	h.Check(fetch(h, "GET", pathOf(newTxt)).Code == 200, "URL stopped working after refused disable")
	sitetest.Must(t, h.Mod.Mihomo.DeleteConfig(bg, cfgID, access.All, "admin"))
	sitetest.Must(t, h.Mod.Lists.DisableRulesToken(bg, 1, access.All, "admin"))
	h.Check(fetch(h, "GET", pathOf(newTxt)).Code == 404 && fetch(h, "GET", pathOf(newYAML)).Code == 404, "disabled rules_token still served")
}

func TestTemplatesCRUDAndVersions(t *testing.T) {
	h := routingtest.New(t)
	mh := h.Mod.Mihomo

	id := routingtest.Must(mh.CreateTemplate(bg, routingtest.Owner, " macOS ", mihomo.StarterTemplate, " initial ", "admin"))(t)
	tpl := routingtest.Must(mh.GetTemplate(bg, id, access.All))(t)
	v1 := routingtest.Must(mh.TemplateVersion(bg, id, 1))(t)
	ev := h.Events("routing.mihomo_template_created")
	h.Check(tpl.Name == "macOS" && tpl.OwnerID == 1 && tpl.Version == 1 && tpl.Configs == 0 &&
		v1.Number == 1 && v1.Content == mihomo.StarterTemplate && v1.Note == "initial" &&
		len(ev) == 1 && ev[0].Subject.String() == "mihomo_template:1" && ev[0].Payload["name"] == "macOS",
		"created template: %+v %+v %+v", tpl, v1, ev)

	// Validation errors create nothing and record no event.
	for _, tc := range []struct {
		name, content, note, field, key string
	}{
		{"   ", mihomo.StarterTemplate, "", "name", "mihomo.err.template_name"},
		{strings.Repeat("x", 61), mihomo.StarterTemplate, "", "name", "mihomo.err.template_name"},
		{"macOS", mihomo.StarterTemplate, "", "name", "mihomo.err.template_name_taken"},
		{"ok", "", "", "content", "mihomo.err.yaml"},
		{"ok", "bad: [yaml", "", "content", "mihomo.err.yaml"},
		{"ok", "- list-not-map\n", "", "content", "mihomo.err.yaml"},
		{"ok", "mode: \xff\n", "", "content", "mihomo.err.utf8"},
		{"ok", "mode: rule\n# " + strings.Repeat("a", mihomo.MaxTemplate), "", "content", "mihomo.err.too_big"},
		{"ok", mihomo.StarterTemplate, strings.Repeat("n", 201), "note", "mihomo.err.note"},
	} {
		_, err := mh.CreateTemplate(bg, routingtest.Owner, tc.name, tc.content, tc.note, "admin")
		fe, ok := errors.AsType[store.FieldErrors](err)
		h.Check(ok && fe[tc.field] == tc.key, "CreateTemplate(%q): %v", tc.name, err)
	}
	h.Check(len(h.Events("routing.mihomo_template_created")) == 1, "refused creates recorded event")

	// Save unchanged YAML -> no new version and no event.
	ver, ch, err := mh.SaveTemplate(bg, id, access.All, " macOS ", mihomo.StarterTemplate, "ignored", "admin")
	h.Check(err == nil && !ch && ver == 1 && len(h.Events("routing.mihomo_template_updated")) == 0, "unchanged save: v=%d ch=%v err=%v", ver, ch, err)

	// Rename only -> stays at v1, records name change.
	ver, ch, err = mh.SaveTemplate(bg, id, access.All, "macOS TUN", mihomo.StarterTemplate, "", "admin")
	evs := h.Events("routing.mihomo_template_updated")
	h.Check(err == nil && ch && ver == 1 && len(evs) == 1 && evs[0].Payload["changes"] == "name" && evs[0].Payload["from"] == "macOS" && evs[0].Payload["to"] == "macOS TUN",
		"rename: v=%d ch=%v err=%v evs=%+v", ver, ch, err, evs)

	// Changed YAML -> v2.
	v2Content := customTemplate
	ver, ch, err = mh.SaveTemplate(bg, id, access.All, "macOS TUN", v2Content, "second version", "admin")
	evs = h.Events("routing.mihomo_template_updated")
	h.Check(err == nil && ch && ver == 2 && len(evs) == 2 && evs[1].Payload["changes"] == "content" && evs[1].Payload["version"] == float64(2),
		"save v2: v=%d ch=%v err=%v evs=%+v", ver, ch, err, evs)

	// Restore v1 -> creates v3 with v1's content and restore note.
	ver, err = mh.RestoreTemplate(bg, id, access.All, 1, "admin")
	v3 := routingtest.Must(mh.TemplateVersion(bg, id, 0))(t)
	vs := routingtest.Must(mh.TemplateVersions(bg, id))(t)
	h.Check(err == nil && ver == 3 && v3.Number == 3 && v3.Content == mihomo.StarterTemplate && v3.Note == "restored from v1" &&
		len(vs) == 3 && vs[0].Number == 3 && vs[2].Number == 1,
		"restore: v=%d v3=%+v vs=%+v err=%v", ver, v3, vs, err)

	// Restore when content already matches current -> no-op; missing version -> ErrNoVersion.
	evCount := len(h.Events("routing.mihomo_template_updated"))
	verNoop, errNoop := mh.RestoreTemplate(bg, id, access.All, 1, "admin")
	_, errMissing := mh.RestoreTemplate(bg, id, access.All, 99, "admin")
	_, errGetMissing := mh.TemplateVersion(bg, id, 99)
	h.Check(errNoop == nil && verNoop == 3 && len(h.Events("routing.mihomo_template_updated")) == evCount &&
		errors.Is(errMissing, mihomo.ErrNoVersion) && errors.Is(errGetMissing, mihomo.ErrNoVersion),
		"restore edges: noop=%d/%v missing=%v/%v", verNoop, errNoop, errMissing, errGetMissing)

	// Delete refused while used by a config; succeeds after deleting the config.
	linkID := h.Links.Add(1, "mac-link", "Family", "active")
	cfgID := routingtest.Must(mh.CreateConfig(bg, routingtest.Owner, mihomo.NewConfig{
		Name: "mac-mini", TemplateID: id, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: linkID,
	}, "admin"))(t)
	h.Check(errors.Is(mh.DeleteTemplate(bg, id, access.All, "admin"), mihomo.ErrTemplateInUse), "deleted template in use")
	sitetest.Must(t, mh.DeleteConfig(bg, cfgID, access.All, "admin"))
	sitetest.Must(t, mh.DeleteTemplate(bg, id, access.All, "admin"))
	_, errGone := mh.GetTemplate(bg, id, access.All)
	delEvs := h.Events("routing.mihomo_template_deleted")
	h.Check(errors.Is(errGone, mihomo.ErrTemplateNotFound) &&
		h.Count(`SELECT count(*) FROM routing_mihomo_template_versions WHERE template_id = ?`, id) == 0 &&
		len(delEvs) == 1 && delEvs[0].Payload["name"] == "macOS TUN",
		"delete template: err=%v evs=%+v", errGone, delEvs)
}

func TestConfigsCRUDAndServing(t *testing.T) {
	t.Run("without links port", func(t *testing.T) {
		h := routingtest.New(t, routingtest.WithLinks(nil))
		h.Check(!h.Mod.Mihomo.HasLinks(), "expected HasLinks() == false")
		tplID := routingtest.Must(h.Mod.Mihomo.CreateTemplate(bg, routingtest.Owner, "macOS", mihomo.StarterTemplate, "", "admin"))(t)
		_, err := h.Mod.Mihomo.CreateConfig(bg, routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tplID, ListID: 1, LinkID: 1}, "admin")
		h.Check(errors.Is(err, mihomo.ErrNoLinksPort), "expected ErrNoLinksPort, got %v", err)
		_, ok, err := h.Mod.Mihomo.LinkInfo(bg, 1)
		h.Check(err == nil && !ok, "LinkInfo without port: %v %v", ok, err)
	})

	t.Run("create edit serving and token secrecy", func(t *testing.T) {
		var log bytes.Buffer
		h := routingtest.New(t, routingtest.LogTo(&log))
		mh := h.Mod.Mihomo
		h.Check(mh.HasLinks(), "expected HasLinks() == true")

		subID := h.Links.AddSub(1, "Family", 2)
		plainSub := h.Links.AddSubWithFormats(1, "PlainOnly", 1, "uri-plain")
		b64Sub := h.Links.AddSubWithFormats(1, "B64Only", 1, "uri-base64")
		link1 := h.Links.Add(1, "mac-link", "Family", "active")
		link2 := h.Links.Add(1, "studio-link", "Family", "active")
		plainLink := h.Links.AddWithFormats(1, "plain-link", "PlainOnly", "active", "uri-plain")
		b64Link := h.Links.AddWithFormats(1, "b64-link", "B64Only", "active", "uri-base64")
		deletedLink := h.Links.Add(1, "gone-link", "Family", "active")
		h.Links.Delete(deletedLink)
		tpl1 := routingtest.Must(mh.CreateTemplate(bg, routingtest.Owner, "macOS", customTemplate, "", "admin"))(t)
		tpl2 := routingtest.Must(mh.CreateTemplate(bg, routingtest.Owner, "macOS Alt", "mode: global\nproxy: \"{{proxy_url}}\"\n", "", "admin"))(t)

		// Validation errors (including reserved name "rules", incompatible subscriptions, and no LinkIssuer leak on failure).
		noSubs := access.Who{Member: 1, Grant: access.Grant{}.With(access.Routing, access.LevelManageAll)}
		for _, tc := range []struct {
			who        access.Who
			n          mihomo.NewConfig
			field, key string
		}{
			{routingtest.Owner, mihomo.NewConfig{Name: "rules", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: link1}, "name", "mihomo.err.config_name_reserved"},
			{routingtest.Owner, mihomo.NewConfig{Name: "  RULES  ", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID}, "name", "mihomo.err.config_name_reserved"},
			{routingtest.Owner, mihomo.NewConfig{Name: "мамин", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: link1}, "name", "mihomo.err.config_name"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: 99, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID}, "template", "mihomo.err.template"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 99, LinkMode: mihomo.LinkCreate, SubscriptionID: subID}, "list", "mihomo.err.list"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: 0}, "link", "mihomo.err.link"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: deletedLink}, "link", "mihomo.err.link"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: plainLink}, "link", "mihomo.err.format_disabled"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: b64Link}, "link", "mihomo.err.format_disabled"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: 99}, "subscription", "mihomo.err.subscription"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: plainSub}, "subscription", "mihomo.err.format_disabled"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: b64Sub}, "subscription", "mihomo.err.format_disabled"},
			{routingtest.Owner, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID, LinkName: "mac-link"}, "link_name", "links.err.name_taken"},
			{noSubs, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: link1}, "link", "mihomo.err.no_subs_access"},
			{noSubs, mihomo.NewConfig{Name: "mac", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID}, "subscription", "mihomo.err.no_subs_access"},
		} {
			_, err := mh.CreateConfig(bg, tc.who, tc.n, "admin")
			fe, ok := errors.AsType[store.FieldErrors](err)
			h.Check(ok && fe[tc.field] == tc.key, "CreateConfig(%+v): %v", tc.n, err)
		}
		// None of the refused creates may have issued a link or auto-enabled rules_token on Main.
		_, mainRulesOn, _ := h.Mod.Lists.RulesToken(bg, 1, access.All)
		h.Check(h.Links.Issued() == 0 && !mainRulesOn, "failed creates leaked: issued=%d rulesOn=%v", h.Links.Issued(), mainRulesOn)

		// Create with existing link on Main (which has no rules_token yet) -> auto-enables rules_token in same tx.
		cfgID := routingtest.Must(mh.CreateConfig(bg, routingtest.Owner, mihomo.NewConfig{
			Name: "Mac mini", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: link1,
		}, "admin"))(t)
		cfg := routingtest.Must(mh.GetConfig(bg, cfgID, access.All))(t)
		rulesTxt, rulesYAML, hasRules, _ := h.Mod.Lists.RulesURLs(bg, 1, access.All)
		lnkInfo, okInfo, _ := mh.LinkInfo(bg, link1)
		cfgURL := routingtest.Must(mh.ConfigURL(bg, cfgID, access.All))(t)
		evC := h.Events("routing.mihomo_config_created")
		h.Check(cfg.Name == "mac-mini" && cfg.File() == "mac-mini.yaml" && cfg.Template == "macOS" && cfg.List == "Main" &&
			cfg.LinkID == link1 && cfg.LinkName == "mac-link" && cfg.Enabled && cfg.TemplateVersion == 1 && cfg.LastFetchAt.IsZero() &&
			hasRules && okInfo && regexp.MustCompile(`^http://proxier\.test/r/[A-Za-z0-9_-]{43}/mac-mini\.yaml$`).MatchString(cfgURL) &&
			len(evC) == 1 && evC[0].Payload["name"] == "mac-mini" && evC[0].Payload["list"] == "Main",
			"created config: %+v url=%q hasRules=%v ev=%+v", cfg, cfgURL, hasRules, evC)

		// Duplicate name rejected (even with different casing/spacing).
		_, errDup := mh.CreateConfig(bg, routingtest.Owner, mihomo.NewConfig{
			Name: "mac mini", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: link1,
		}, "admin")
		feDup, okDup := errors.AsType[store.FieldErrors](errDup)
		h.Check(okDup && feDup["name"] == "mihomo.err.config_name_taken", "duplicate name: %v", errDup)

		// Create with LinkCreate issues a new link in one step (both default name and custom link name).
		cfg2ID := routingtest.Must(mh.CreateConfig(bg, routingtest.Owner, mihomo.NewConfig{
			Name: "Mac Studio", TemplateID: tpl1, ListID: 1, LinkMode: mihomo.LinkCreate, SubscriptionID: subID,
		}, "admin"))(t)
		cfg2 := routingtest.Must(mh.GetConfig(bg, cfg2ID, access.All))(t)
		h.Check(h.Links.Issued() == 1 && cfg2.Name == "mac-studio" && cfg2.LinkName == "mac-studio", "LinkCreate: %+v issued=%d", cfg2, h.Links.Issued())

		// OutputConfig masked vs unmasked.
		maskedOut := string(routingtest.Must(mh.OutputConfig(bg, cfgID, access.All, true))(t))
		realOut := string(routingtest.Must(mh.OutputConfig(bg, cfgID, access.All, false))(t))
		h.Check(strings.Contains(maskedOut, "http://proxier.test/s/••••••••••••••••?format=mihomo") &&
			strings.Contains(maskedOut, "http://proxier.test/r/••••••••••••••••/rules.txt") &&
			strings.Contains(maskedOut, "http://proxier.test/r/••••••••••••••••/rules.yaml") &&
			strings.Contains(maskedOut, "DOMAIN,proxier.test,DIRECT") &&
			!strings.Contains(maskedOut, lnkInfo.URL) && !strings.Contains(maskedOut, rulesTxt),
			"masked output:\n%s", maskedOut)
		h.Check(strings.Contains(realOut, lnkInfo.URL+"?format=mihomo") &&
			strings.Contains(realOut, rulesTxt) && strings.Contains(realOut, rulesYAML) &&
			strings.Contains(realOut, "DOMAIN,proxier.test,DIRECT"),
			"real output:\n%s", realOut)

		// HEAD does NOT record last_fetch_at or last_fetch_ua.
		cfgPath := pathOf(cfgURL)
		headRec := fetch(h, "HEAD", cfgPath, http.Header{"User-Agent": {"curl/8.7.1"}})
		afterHead := routingtest.Must(mh.GetConfig(bg, cfgID, access.All))(t)
		h.Check(headRec.Code == 200 && headRec.Body.Len() == 0 && headRec.Header().Get("Content-Type") == "text/yaml; charset=utf-8" &&
			afterHead.LastFetchAt.IsZero() && afterHead.LastFetchUA == "",
			"HEAD: code=%d len=%d ct=%q cfg=%+v", headRec.Code, headRec.Body.Len(), headRec.Header().Get("Content-Type"), afterHead)

		// GET returns rendered valid YAML, updates last_fetch_at and trims last_fetch_ua to 256 runes.
		longUA := strings.Repeat("ш", 300)
		getRec := fetch(h, "GET", cfgPath, http.Header{"User-Agent": {longUA}})
		var doc map[string]any
		sitetest.Must(t, yaml.Unmarshal(getRec.Body.Bytes(), &doc))
		afterGet := routingtest.Must(mh.GetConfig(bg, cfgID, access.All))(t)
		h.Check(getRec.Code == 200 && getRec.Header().Get("Content-Type") == "text/yaml; charset=utf-8" &&
			strings.Contains(getRec.Header().Get("Cache-Control"), "no-store") && len(getRec.Result().Cookies()) == 0 &&
			getRec.Body.String() == realOut && !afterGet.LastFetchAt.IsZero() && len([]rune(afterGet.LastFetchUA)) == mihomo.MaxUA,
			"GET: code=%d ct=%q uaRunes=%d\n%s", getRec.Code, getRec.Header().Get("Content-Type"), len([]rune(afterGet.LastFetchUA)), getRec.Body.String())

		// Updating shared template immediately reflects on next config fetch.
		_, _, err := mh.SaveTemplate(bg, tpl1, access.All, "macOS", customTemplate+"# v2-marker\n", "bump", "admin")
		sitetest.Must(t, err)
		sitetest.MustContain(t, fetch(h, "GET", cfgPath).Body.String(), "# v2-marker\n")

		// EditConfig: switch template, switch to list without rules_token (auto-enables it), switch link; noop records nothing.
		parents := h.List("Parents")
		_, parentsBefore, _ := h.Mod.Lists.RulesToken(bg, parents, access.All)
		ch, err := mh.EditConfig(bg, cfgID, routingtest.Owner, tpl2, parents, link2, "admin")
		chNoop, errNoop := mh.EditConfig(bg, cfgID, routingtest.Owner, tpl2, parents, link2, "admin")
		_, parentsAfter, _ := h.Mod.Lists.RulesToken(bg, parents, access.All)
		edited := routingtest.Must(mh.GetConfig(bg, cfgID, access.All))(t)
		lnk2Info, _, _ := mh.LinkInfo(bg, link2)
		h.Check(err == nil && ch && errNoop == nil && !chNoop && !parentsBefore && parentsAfter &&
			edited.TemplateID == tpl2 && edited.ListID == parents && edited.LinkID == link2 && edited.LinkName == "studio-link" &&
			strings.Contains(fetch(h, "GET", cfgPath).Body.String(), lnk2Info.URL+"?format=mihomo") &&
			len(h.Events("routing.mihomo_config_updated")) == 1,
			"edit: ch=%v/%v noop=%v/%v parents=%v->%v cfg=%+v", ch, err, chNoop, errNoop, parentsBefore, parentsAfter, edited)

		// Regenerate config token: old token returns 404 immediately, new returns 200.
		oldToken := strings.Split(cfgPath, "/")[2]
		sitetest.Must(t, mh.RegenerateConfigToken(bg, cfgID, access.All, "admin"))
		newPath := pathOf(routingtest.Must(mh.ConfigURL(bg, cfgID, access.All))(t))
		h.Check(newPath != cfgPath && fetch(h, "GET", cfgPath).Code == 404 && fetch(h, "GET", newPath).Code == 200, "token regen failed")

		// Disable / Enable toggle.
		sitetest.Must(t, mh.SetConfigEnabled(bg, cfgID, access.All, false, "admin"))
		sitetest.Must(t, mh.SetConfigEnabled(bg, cfgID, access.All, false, "admin")) // noop
		h.Check(fetch(h, "GET", newPath).Code == 404 && fetch(h, "HEAD", newPath).Code == 404, "disabled config still served")
		sitetest.Must(t, mh.SetConfigEnabled(bg, cfgID, access.All, true, "admin"))
		h.Check(fetch(h, "GET", newPath).Code == 200, "re-enabled config failed")

		// Wrong filename, bad tokens, deleted subscription link -> 404.
		curToken := strings.Split(newPath, "/")[2]
		for _, bad := range []string{
			"/r/" + curToken + "/other.yaml",
			"/r/" + curToken + "/mac-mini.txt",
			"/r/" + curToken + "/mac-mini.conf",
			"/r/" + strings.Repeat("a", 43) + "/mac-mini.yaml",
			"/r/short/mac-mini.yaml",
		} {
			h.Check(fetch(h, "GET", bad).Code == 404, "%s did not 404", bad)
		}
		// EditConfig refuses switching to a link whose subscription excludes mihomo.
		_, errFmtEdit := mh.EditConfig(bg, cfgID, routingtest.Owner, tpl2, parents, plainLink, "admin")
		feFmtEdit, okFmtEdit := errors.AsType[store.FieldErrors](errFmtEdit)
		h.Check(okFmtEdit && feFmtEdit["link"] == "mihomo.err.format_disabled", "edit to plain-only link: %v", errFmtEdit)

		// If the current link's subscription later removes mihomo, serving answers 404 and OutputConfig returns ErrMissingUpstream.
		h.Links.SetFormats(link2, "uri-plain")
		h.Check(fetch(h, "GET", newPath).Code == 404 && fetch(h, "HEAD", newPath).Code == 404, "restricted format link still served config")
		_, errOutFmt := mh.OutputConfig(bg, cfgID, access.All, false)
		h.Check(errors.Is(errOutFmt, mihomo.ErrMissingUpstream), "OutputConfig with restricted format: %v", errOutFmt)
		h.Links.SetFormats(link2, "uri-plain,uri-base64,mihomo")
		h.Check(fetch(h, "GET", newPath).Code == 200, "restored format link failed")

		h.Links.Delete(link2)
		h.Check(fetch(h, "GET", newPath).Code == 404 && fetch(h, "HEAD", newPath).Code == 404, "deleted link still served config")
		_, errOut := mh.OutputConfig(bg, cfgID, access.All, false)
		h.Check(errors.Is(errOut, mihomo.ErrMissingUpstream), "OutputConfig with deleted link: %v", errOut)
		// Masked preview still succeeds when upstream link is deleted.
		_, errMasked := mh.OutputConfig(bg, cfgID, access.All, true)
		h.Check(errMasked == nil, "masked OutputConfig with deleted link: %v", errMasked)

		// Token secrecy: neither tokens nor rules tokens appear in events or logs; MaskPath masks all /r/ paths.
		var payloads []string
		sitetest.Must(t, h.App.DB.R.Select(&payloads, `SELECT payload FROM events`))
		rulesTok := strings.Split(pathOf(rulesTxt), "/")[2]
		for _, pl := range payloads {
			h.Check(!strings.Contains(pl, oldToken) && !strings.Contains(pl, curToken) && !strings.Contains(pl, rulesTok), "event leaked token: %s", pl)
		}
		h.Check(!strings.Contains(log.String(), oldToken) && !strings.Contains(log.String(), curToken) &&
			httpx.MaskPath(newPath) == "/r/•••/mac-mini.yaml" && httpx.MaskPath(pathOf(rulesTxt)) == "/r/•••/rules.txt",
			"log/mask leaked token:\n%s", log.String())

		// Delete config -> old URL returns 404 and event recorded.
		sitetest.Must(t, mh.DeleteConfig(bg, cfgID, access.All, "admin"))
		_, errGone := mh.GetConfig(bg, cfgID, access.All)
		delEvs := h.Events("routing.mihomo_config_deleted")
		h.Check(errors.Is(errGone, mihomo.ErrConfigNotFound) && fetch(h, "GET", newPath).Code == 404 &&
			len(delEvs) == 1 && delEvs[0].Payload["name"] == "mac-mini" && delEvs[0].Payload["list"] == "Parents",
			"delete config: err=%v evs=%+v", errGone, delEvs)
	})
}

func TestAccessScoping(t *testing.T) {
	h := routingtest.New(t)
	mh := h.Mod.Mihomo
	anna := access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn).With(access.Subscriptions, access.LevelOwn)}
	boris := access.Who{Member: 3, Grant: access.Grant{}.With(access.Routing, access.LevelOwn).With(access.Subscriptions, access.LevelOwn)}
	vera := access.Who{Member: 4, Grant: access.PresetViewer.Grant()}

	annaList := h.ListOf(anna, "Anna list")
	borisList := h.ListOf(boris, "Boris list")
	annaLink := h.Links.Add(2, "anna-link", "Anna sub", "active")
	borisLink := h.Links.Add(3, "boris-link", "Boris sub", "active")

	tplID := routingtest.Must(mh.CreateTemplate(bg, anna, "Anna macOS", mihomo.StarterTemplate, "", "member:2"))(t)
	cfgID := routingtest.Must(mh.CreateConfig(bg, anna, mihomo.NewConfig{
		Name: "anna-mac", TemplateID: tplID, ListID: annaList, LinkMode: mihomo.LinkExisting, LinkID: annaLink,
	}, "member:2"))(t)

	borisScope := boris.Scope(access.Routing)
	veraScope := vera.Scope(access.Routing)

	// Boris (own) cannot see, edit, or delete Anna's template or config (all return NotFound).
	_, err := mh.GetTemplate(bg, tplID, borisScope)
	h.Check(errors.Is(err, mihomo.ErrTemplateNotFound), "boris GetTemplate: %v", err)
	h.Check(len(routingtest.Must(mh.ListTemplates(bg, borisScope))(t)) == 0, "boris ListTemplates non-empty")
	_, _, err = mh.SaveTemplate(bg, tplID, borisScope, "hack", mihomo.StarterTemplate, "", "member:3")
	h.Check(errors.Is(err, mihomo.ErrTemplateNotFound), "boris SaveTemplate: %v", err)
	_, err = mh.RestoreTemplate(bg, tplID, borisScope, 1, "member:3")
	h.Check(errors.Is(err, mihomo.ErrTemplateNotFound), "boris RestoreTemplate: %v", err)
	_, err = mh.RestoreTemplate(bg, tplID, borisScope, 99, "member:3")
	h.Check(errors.Is(err, mihomo.ErrTemplateNotFound), "boris RestoreTemplate nonexistent version leaked: %v", err)
	h.Check(errors.Is(mh.DeleteTemplate(bg, tplID, borisScope, "member:3"), mihomo.ErrTemplateNotFound), "boris DeleteTemplate")

	_, err = mh.GetConfig(bg, cfgID, borisScope)
	h.Check(errors.Is(err, mihomo.ErrConfigNotFound), "boris GetConfig: %v", err)
	h.Check(len(routingtest.Must(mh.ListConfigs(bg, borisScope))(t)) == 0, "boris ListConfigs non-empty")
	_, err = mh.ConfigURL(bg, cfgID, borisScope)
	h.Check(errors.Is(err, mihomo.ErrConfigNotFound), "boris ConfigURL: %v", err)
	_, err = mh.OutputConfig(bg, cfgID, borisScope, false)
	h.Check(errors.Is(err, mihomo.ErrConfigNotFound), "boris OutputConfig: %v", err)
	_, err = mh.EditConfig(bg, cfgID, boris, tplID, borisList, borisLink, "member:3")
	h.Check(errors.Is(err, mihomo.ErrConfigNotFound), "boris EditConfig: %v", err)
	h.Check(errors.Is(mh.RegenerateConfigToken(bg, cfgID, borisScope, "member:3"), mihomo.ErrConfigNotFound), "boris Regen")
	h.Check(errors.Is(mh.SetConfigEnabled(bg, cfgID, borisScope, false, "member:3"), mihomo.ErrConfigNotFound), "boris Disable")
	h.Check(errors.Is(mh.DeleteConfig(bg, cfgID, borisScope, "member:3"), mihomo.ErrConfigNotFound), "boris Delete")

	// Boris cannot create a config referencing Anna's template or Anna's list.
	_, err = mh.CreateConfig(bg, boris, mihomo.NewConfig{Name: "b1", TemplateID: tplID, ListID: borisList, LinkMode: mihomo.LinkExisting, LinkID: borisLink}, "member:3")
	fe, ok := errors.AsType[store.FieldErrors](err)
	h.Check(ok && fe["template"] == "mihomo.err.template", "boris used anna template: %v", err)
	borisTpl := routingtest.Must(mh.CreateTemplate(bg, boris, "Boris macOS", mihomo.StarterTemplate, "", "member:3"))(t)
	_, err = mh.CreateConfig(bg, boris, mihomo.NewConfig{Name: "b2", TemplateID: borisTpl, ListID: annaList, LinkMode: mihomo.LinkExisting, LinkID: borisLink}, "member:3")
	fe, ok = errors.AsType[store.FieldErrors](err)
	h.Check(ok && fe["list"] == "mihomo.err.list", "boris used anna list: %v", err)

	// Vera (view_all) can read Anna's template and config, but gets ForbiddenError on every mutation.
	h.Check(routingtest.Must(mh.GetTemplate(bg, tplID, veraScope))(t).ID == tplID, "vera GetTemplate")
	h.Check(len(routingtest.Must(mh.ListTemplates(bg, veraScope))(t)) == 2, "vera ListTemplates")
	h.Check(routingtest.Must(mh.GetConfig(bg, cfgID, veraScope))(t).ID == cfgID, "vera GetConfig")
	h.Check(len(routingtest.Must(mh.ListConfigs(bg, veraScope))(t)) == 1, "vera ListConfigs")
	_, err = mh.OutputConfig(bg, cfgID, veraScope, true)
	sitetest.Must(t, err)

	for name, err := range map[string]error{
		"SaveTemplate": func() error {
			_, _, e := mh.SaveTemplate(bg, tplID, veraScope, "x", mihomo.StarterTemplate, "", "member:4")
			return e
		}(),
		"RestoreTemplate": func() error { _, e := mh.RestoreTemplate(bg, tplID, veraScope, 1, "member:4"); return e }(),
		"DeleteTemplate":  mh.DeleteTemplate(bg, tplID, veraScope, "member:4"),
		"EditConfig":      func() error { _, e := mh.EditConfig(bg, cfgID, vera, tplID, annaList, annaLink, "member:4"); return e }(),
		"RegenToken":      mh.RegenerateConfigToken(bg, cfgID, veraScope, "member:4"),
		"DisableConfig":   mh.SetConfigEnabled(bg, cfgID, veraScope, false, "member:4"),
		"DeleteConfig":    mh.DeleteConfig(bg, cfgID, veraScope, "member:4"),
	} {
		h.Check(errors.As(err, new(*access.ForbiddenError)), "vera %s: %v, want ForbiddenError", name, err)
	}

	// Vera (view_all) cannot bind her own config to Anna's link or Anna's template (writable choices only).
	veraList := h.ListOf(vera, "Vera list")
	veraTpl := routingtest.Must(mh.CreateTemplate(bg, vera, "Vera macOS", mihomo.StarterTemplate, "", "member:4"))(t)
	veraLink := h.Links.Add(4, "vera-link", "Vera sub", "active")
	_, err = mh.CreateConfig(bg, vera, mihomo.NewConfig{Name: "vera-steal-link", TemplateID: veraTpl, ListID: veraList, LinkMode: mihomo.LinkExisting, LinkID: annaLink}, "member:4")
	fe, ok = errors.AsType[store.FieldErrors](err)
	h.Check(ok && fe["link"] == "mihomo.err.link", "vera bound anna link on create: %v", err)
	_, err = mh.CreateConfig(bg, vera, mihomo.NewConfig{Name: "vera-steal-tpl", TemplateID: tplID, ListID: veraList, LinkMode: mihomo.LinkExisting, LinkID: veraLink}, "member:4")
	fe, ok = errors.AsType[store.FieldErrors](err)
	h.Check(ok && fe["template"] == "mihomo.err.template", "vera bound anna template on create: %v", err)
	veraCfg := routingtest.Must(mh.CreateConfig(bg, vera, mihomo.NewConfig{Name: "vera-own", TemplateID: veraTpl, ListID: veraList, LinkMode: mihomo.LinkExisting, LinkID: veraLink}, "member:4"))(t)
	_, err = mh.EditConfig(bg, veraCfg, vera, veraTpl, veraList, annaLink, "member:4")
	fe, ok = errors.AsType[store.FieldErrors](err)
	h.Check(ok && fe["link"] == "mihomo.err.link", "vera bound anna link on edit: %v", err)
	_, err = mh.EditConfig(bg, veraCfg, vera, tplID, veraList, veraLink, "member:4")
	fe, ok = errors.AsType[store.FieldErrors](err)
	h.Check(ok && fe["template"] == "mihomo.err.template", "vera bound anna template on edit: %v", err)
	sitetest.Must(t, mh.DeleteConfig(bg, veraCfg, veraScope, "member:4"))
	sitetest.Must(t, mh.DeleteTemplate(bg, veraTpl, veraScope, "member:4"))

	// Admin (manage_all) can edit and delete Anna's config and template.
	sitetest.Must(t, mh.SetConfigEnabled(bg, cfgID, access.All, false, "admin"))
	sitetest.Must(t, mh.DeleteConfig(bg, cfgID, access.All, "admin"))
	sitetest.Must(t, mh.DeleteTemplate(bg, tplID, access.All, "admin"))
}
