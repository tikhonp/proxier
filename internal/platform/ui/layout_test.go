package ui_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

type (
	templFile struct {
		path, src string
		lines     []string
	}
	templLine struct {
		f *templFile
		i int
	}
)

var rx = regexp.MustCompile

func staticFile(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(ui.StaticFS, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func allTemplFiles(t *testing.T) []*templFile {
	t.Helper()
	var out []*templFile
	if err := filepath.WalkDir(filepath.Join("..", ".."), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".templ") {
			return err
		}
		b, err := os.ReadFile(p)
		if err == nil {
			out = append(out, &templFile{p, string(b), strings.Split(string(b), "\n")})
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func renderComp(t *testing.T, ctx context.Context, c templ.Component) string {
	t.Helper()
	var b strings.Builder
	if err := c.Render(ctx, &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func mustCheck(t *testing.T, what, hay string, want, re bool, items ...string) {
	t.Helper()
	for _, s := range items {
		if got := strings.Contains(hay, s); (re && rx(s).MatchString(hay) != want) || (!re && got != want) {
			t.Errorf("%s re=%v want=%v for %q", what, re, want, s)
		}
	}
}
func mustHave(t *testing.T, what, hay string, wants ...string) {
	t.Helper()
	mustCheck(t, what, hay, true, false, wants...)
}
func mustLack(t *testing.T, what, hay string, bads ...string) {
	t.Helper()
	mustCheck(t, what, hay, false, false, bads...)
}
func mustOrder(t *testing.T, what, hay, before, after string, lastAfter bool) {
	t.Helper()
	i, j := strings.Index(hay, before), strings.Index(hay, after)
	if lastAfter {
		j = strings.LastIndex(hay, after)
	}
	if i < 0 || j < 0 || j < i {
		t.Errorf("%s: want %q before %q (%d, %d)", what, before, after, i, j)
	}
}
func indent(s string) int { return len(s) - len(strings.TrimLeft(s, "\t")) }
func checkMin(t *testing.T, what string, n, want int) {
	t.Helper()
	if n < want {
		t.Fatalf("only %d %s found", n, what)
	}
}
func walkLines(files []*templFile, fn func(*templFile, int, string)) {
	for _, f := range files {
		for i, l := range f.lines {
			fn(f, i, l)
		}
	}
}

// TestStaticLayoutInvariants enforces every CSS, JS, bundle and rendered-shell layout invariant.
func TestStaticLayoutInvariants(t *testing.T) {
	css, tok := staticFile(t, "css/app.css"), staticFile(t, "css/tokens.css")
	js, bundle := staticFile(t, "js/proxier.js"), staticFile(t, "js/editor.bundle.js")
	phone := css[strings.Index(css, `:root { --header-h: 56px; }`):]
	touch := css[strings.Index(css, "@media (hover: none) and (pointer: coarse) {"):]
	touch = touch[:strings.Index(touch, "\n}")]
	const stick = `.stick { position: sticky; top: 0; max-height: calc(100vh - var(--keyline-h)); overflow-y: auto; }`

	for _, tc := range []struct {
		what, hay string
		want, re  bool
		items     []string
	}{
		{"app.css", css, true, false, []string{
			`.tbl { overflow-x: auto;`, `.tbl .row, .tbl .colhead { min-width: min-content; }`, `text-overflow: ellipsis; white-space: nowrap; }`, `.tbl .row .wrap { min-width: 0; white-space: normal; overflow-wrap: break-word; }`,
			`.filter-form { display: flex; flex-wrap: wrap;`, `.bulk { display: flex; flex-wrap: wrap;`, `.crumbs { display: flex; flex-wrap: wrap;`, `.tabs { display: flex; gap: 0; border-bottom: 1px solid var(--overlay); padding: 0 16px; overflow-x: auto; }`,
			`.foot { padding: 12px 16px; font-size: var(--fs-sm); line-height: 16px; color: var(--subtle); }`, "@media (max-width: 1270px) {\n  .tgrid { grid-template-columns: minmax(0, 1fr); }\n}",
			`.tbl .row .clamp { display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3;`, `.ed { flex: 1; display: grid; grid-template-columns: 230px minmax(0, 1fr) 330px;`,
			"@media (max-width: 1100px) {\n  .ed { grid-template-columns: 230px minmax(0, 1fr); }\n  .ed-side { grid-column: 1 / -1; border-left: 0; border-top: 1px solid var(--overlay); max-height: 40vh; }",
			`.ed-side:focus-visible { outline-offset: -1px; }`, `.code-host .cm-editor, .ed-host .cm-editor { flex: 1 1 0; min-height: 0; }`, `.app:has(.code-fill) .side { contain: size; overflow-y: auto; }`,
			`.code-fill { flex: 1 0 auto; display: flex; flex-direction: column; min-width: 0; }`, `.code-frame { flex: 1 1 0; min-height: 360px; display: flex; flex-direction: column; min-width: 0; }`,
			`.code-frame > .code-host, .code-frame > textarea { flex: 1 1 0; min-height: 0; }`, `.ed.code-fill { display: grid; flex: 1 1 0; min-height: 480px; grid-template-rows: minmax(0, 1fr); }`,
			`.ed-files { flex: 1; min-height: 0; overflow-y: auto; padding: 6px 0; }`, `.ed-host { flex: 1 1 0; min-height: 0;`, `.code-full .hdr, .code-full .side { display: none !important; }`,
			`.code-full .rs-area ~ :not(dialog) { display: none; }`, `.rs-draft > .code-host { flex: 1 1 auto; min-height: max(480px, 78vh); }`, `.log { flex: 1; max-height: max(240px, 60vh); overflow-y: auto;`,
			`.jobmain { display: flex; flex-direction: column; min-width: 0; background: var(--base); }`, `.jobmain.log-full { height: calc(100vh - var(--keyline-h)); }`, `.jobmain.log-full .log { flex: 1 1 0; min-height: 0; max-height: none; }`,
			stick, `.newsum { border-left: 1px solid var(--overlay); }`, `.preview { border-left: 1px solid var(--overlay); }`, `.rs-panel { min-width: 0; border-left: 1px solid var(--overlay); }`,
			`.hdr-search { flex: 1 1 160px; min-width: 0;`, `.hdr-admin { min-width: 0; }`, `.admin-name, .hdr-ph { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }`, `.admin-name { max-width: 32ch; color: var(--subtle); }`,
			`.hdr-out { flex: none; display: flex; }`, `.hdr-out .hdr-out-btn { width: 48px; display: flex; align-items: center; justify-content: center; padding: 0; border-left: 1px solid var(--overlay);`,
			`.whichkey { position: absolute; left: 0; right: 0; bottom: calc(100% + 1px); display: flex; flex-wrap: wrap;`, `.urlfield code { font-family: inherit; overflow-wrap: anywhere; }`,
			`.subcols.sr-cols { grid-template-columns: minmax(0, 1.3fr) minmax(540px, 1fr); }`, `.sr-preview { background: var(--black); padding: 8px 0; font-size: var(--fs-sm); }`,
			`.sr-line .tx { white-space: pre-wrap; word-break: break-all; padding-left: 4ch; text-indent: -4ch; color: var(--subtle); }`, `.row.srver { grid-template-columns: 110px minmax(0, 1fr) auto;`,
			`.sr-acts { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; }`, `.row.srfetch { grid-template-columns: 120px 130px minmax(0, 1fr); gap: 12px; font-size: var(--fs-sm); }`,
			`.row.act { grid-template-columns: minmax(190px, max-content) minmax(0, 1fr); }`, `.act-rows > .row.act { grid-column: 1 / -1; grid-template-columns: subgrid; }`, `.pc-title > .pc-btn:last-child { margin-left: auto; }`,
			`.settings-nav.more-end { mask-image:`, `.settings-nav.more-start { mask-image:`, "@media (hover: none) and (pointer: coarse) {\n  .pc-keys-only { display: none !important; }",
			`.row.rule { grid-template-columns: 48px minmax(0, 1fr); gap: 2px 8px;`, `.row.rule .pc-sw { grid-row: 1 / span 3;`, `.rules:not([open]) > summary::after { content: "▸"; }`,
			"/* a phone's 15 px type left the time as \"--:-\" */\n@media (max-width: 760px) { .expiry-fields .pc-inp.clock { width: 120px; } }",
		}},
		{"phone css", phone, true, false, []string{
			`.hdr-logo { width: auto; border-right: 0; padding: 0 12px; }`, `.hdr-search { flex: 0 0 48px; margin-left: auto;`, `.hdr-search .slash, .hdr-search .hdr-ph { display: none; }`, `.hdr-search .hdr-glass { display: block; }`,
			`.admin-name { max-width: none; }`, `.titleblock .actions.ed-actions { display: grid; grid-template-columns: 1fr 1fr; }`, `.ed-actions .pc-btn { min-height: 40px; }`, `.filter-form .sel { flex: 1 1 auto; min-width: 0; }`,
			`.filter-form .pc-btn, .search-form .pc-btn { min-height: 48px; }`, `.crumbs a { padding: 10px 0; margin: -10px 0; }`, `.actrow a.text { padding: 10px 0; }`,
		}},
		{"1100px css", css[strings.LastIndex(css, "@media (max-width: 1100px)"):], true, false, []string{`.stick { position: static; max-height: none; overflow: visible; }`}},
		{"touch css", touch, true, false, []string{`input, select, textarea { font-size: 16px !important; }`}},
		{"tokens.css", tok, true, false, []string{`.pc-keys { position: sticky; bottom: 0;`, `.pc-chip, .pc-sb { height: auto; min-height: 40px; }`, `.pc-sw::before { content: ""; position: absolute; inset: -14px -6px; }`}},
		{"app.css", css, false, false, []string{".hdr-out .pc-btn", "admin-pop", "admin-menu", "data-menu-toggle", "closeMenu"}},
		{"app.css", css, true, true, []string{
			`(?s)@media \(max-width: 1100px\) \{[^@]*\.subcols, \.newcols, [^}]*grid-template-columns: minmax\(0, 1fr\)`,
			`(?s)@media \(max-width: 760px\) \{[^@]*\.ed \{ grid-template-columns: minmax\(0, 1fr\); \}[^@]*\.ed-side \{ border: 0; border-top: 1px solid var\(--overlay\); \}`,
			`(?s)@media \(max-width: 760px\) \{[^@]*\.jobcols \{ grid-template-columns: minmax\(0, 1fr\); \}[^@]*\.jobmain\.log-full \{ height: 100vh; \}`,
			`(?s)@media \(max-width: 1100px\) \{\s*\.ed \{ grid-template-columns: 230px minmax\(0, 1fr\); \}[^@]*\.ed\.code-fill \{ grid-template-rows: minmax\(0, 1fr\) auto; min-height: 560px; \}`,
			`(?s)@media \(max-width: 760px\) \{[^@]*\.ed \{ grid-template-columns: minmax\(0, 1fr\); \}[^@]*\.ed\.code-fill \{ flex: none; grid-template-rows: auto; min-height: 0; \}[^@]*\.ed-host \{ flex: none; height: max\(320px, 70vh\); \}`,
			`(?s)@media \(max-width: 1270px\) \{\s*\.subcols\.sr-cols \{ grid-template-columns: minmax\(0, 1fr\); \}.*?\.sr-cols > \.col-r \{ order: -1; \}.*?\n\}`,
			`(?s)@media \(max-width: 760px\) \{\s*\.colhead\.srcfg.*?\.row\.srfetch \{ grid-template-columns: 120px minmax\(0, 1fr\); gap: 4px 12px; \}.*?\.row\.srfetch \.ua \{ grid-column: 1 / -1; \}.*?\n\}`,
			`(?s)@media \(max-width: 760px\) \{[^@]*\.row\.act, \.row\.sublink \{[^}]*\}\s*\.act-rows \{ display: block; \}\s*\.act-rows > \.row\.act \{ grid-template-columns: minmax\(0, 1fr\); \}`,
			`(?s)@media \(max-width: 1100px\) \{\n  \.row\.disc-recent \{ grid-template-columns: minmax\(0, 1fr\) 110px; \}\n  \.row\.disc-recent \.run-line \{ grid-column: 1 / -1; \}`,
		}},
		{"app.css", css, false, true, []string{
			`\.ed-(left|main|side) \{[^}]*flex: [0-9]`, `(?m)^\.log \{[^}]*overscroll-behavior`, `position: sticky; top: var\(--header-h\)`, `\.code-host \{[^}]*border`, `\.rs-draft \{[^}]*padding`,
			`\.urlfield code \{[^}]*break-all`, `\.sr-preview \{[^}]*(max-height|overflow)`, `\.row\.act \{ grid-template-columns: \d+px`, `\.row\.srfetch > span \{[^}]*overflow-wrap`,
			`\.sr-acts \{[^}]*gap: [0-4]px`, `\.whichkey[^{]*\{[^}]*(position: sticky|height: var\(--keyline-h\))`,
		}},
		{"tokens+app.css", tok + css, false, true, []string{`(\.pc-keys|#keyline|\.keyline)[^{]*\{[^}]*position: fixed`}},
		{"proxier.js", js, true, false, []string{
			`document.addEventListener('htmx:afterSettle'`, `cfg.elt.hasAttribute('data-reveal')`, `e.target !== t`, `(prefers-reduced-motion: reduce)`, `t.scrollIntoView({ block: 'start', behavior: still ? 'auto' : 'smooth' })`,
			`t.focus({ preventScroll: true })`, `function logAtEnd(l) { return l.scrollHeight - l.scrollTop - l.clientHeight < 4; }`, `log.addEventListener('scroll'`, `if (follow) log.scrollTop = log.scrollHeight;`,
			`e.target.matches('[data-log-follow]')`, `e.target.closest('[data-log-expand]')`, `sec.classList.toggle('log-full')`, `if (full) sec.scrollIntoView({ block: 'start' });`, `a.classList.toggle('code-full', on);`,
			`if (t.hasAttribute('data-code-full')) { setCodeFull(!codeFull()); return; }`, `if (typing(e.target)) { e.target.blur(); setPending(false); return; }`, `if (e.target.closest && e.target.closest('dialog')) return;`,
			`if (codeFull()) { setCodeFull(false); e.preventDefault(); return; }`, `h.textContent = w.getAttribute('data-pending-hint') || hintBeforeG;`, `if (rows().length) setCursor(0); else window.scrollTo(0, 0);`,
			`h.textContent = hintBeforeG;`, `if (!e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return 0;`, `var k = /^[a-z]$/i.test(e.key) ? e.key.toLowerCase() : ({ KeyN: 'n', KeyP: 'p' })[e.code];`,
			`return k === 'n' ? 1 : k === 'p' ? -1 : 0;`, `else if (k === 'ArrowDown' || ctrlStep(e) > 0) { palIdx = Math.min(palItems.length - 1, palIdx + 1);`,
			`else if (k === 'ArrowUp' || ctrlStep(e) < 0) { palIdx = Math.max(0, palIdx - 1);`, `if (typing(e.target) || (e.target.closest && e.target.closest('dialog')) || !rows().length) return;`,
			`setCursor(step > 0 ? cursor + 1 : cursor < 0 ? 0 : cursor - 1);`, `({ KeyD: 'd', KeyU: 'u' })[e.code]`, `window.scrollBy(0, half * Math.round(window.innerHeight / 2))`,
			`var cur = $('a[aria-current="page"]', nav);`, `nav.scrollLeft += c.left - n.left - (n.width - c.width) / 2;`, `nav.classList.toggle('more-end',`,
			`groups.forEach(function (g) { if (!at || !g.contains(at)) g.open = false; });`, `var s = name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');`,
			`return s.length > 63 ? s.slice(0, 63).replace(/-+$/, '') : s;`, `var out = keep && new RegExp(keep).test(n) ? n : slug(n);`, `if (el.tagName === 'INPUT') el.placeholder = out; else el.textContent = out;`,
		}},
		{"proxier.js", js, false, false, []string{"admin-pop", "admin-menu", "data-menu-toggle", "closeMenu"}},
		{"proxier.js", js, false, true, []string{`(lg|l2|log)\.lastElementChild\.scrollIntoView`}},
		{"editor.bundle.js", bundle, true, false, []string{"proxier.code.wrap", "[data-code-wrap]", "[data-code-tools]", "scrollPaddingLeft"}},
		{"editor.bundle.js", bundle, false, false, []string{`maxHeight:"78vh"`}},
	} {
		mustCheck(t, tc.what, tc.hay, tc.want, tc.re, tc.items...)
	}

	for _, sel := range []string{".newcols", ".search-cols", ".rs-editor"} {
		if m := rx(`(?m)^` + regexp.QuoteMeta(sel) + ` \{[^}]*\}`).FindString(css); m == "" || strings.Contains(m, "align-items: start") {
			t.Errorf("%s missing or has align-items: start: %s", sel, m)
		}
	}
	for _, o := range []struct {
		what, hay, a, b string
		last            bool
	}{
		{"app.css", css, `.subcols {`, `@media (max-width: 1100px)`, true}, {"app.css", css, stick, `@media (max-width: 1100px)`, true},
		{"app.css", css, `.tgrid {`, `@media (max-width: 1270px)`, false}, {"app.css", css, `.subcols.sr-cols { grid-template-columns: minmax(0, 1.3fr)`, "@media (max-width: 1270px) {\n  .subcols.sr-cols", false},
		{"proxier.js", js, `if (closeKeys())`, `setCodeFull(false)`, false}, {"proxier.js", js, `var step = ctrlStep(e);`, `if (e.metaKey || e.ctrlKey || e.altKey) return;`, false},
		{"proxier.js", js, `var half = ctrlHalf(e);`, `if (e.metaKey || e.ctrlKey || e.altKey) return;`, false},
	} {
		mustOrder(t, o.what, o.hay, o.a, o.b, o.last)
	}
	edPhone := rx(`(?s)@media \(max-width: 760px\) \{[^@]*\.row\.ver \.actions \{ grid-column: 1 / -1; \}[^@]*\.ed \{ grid-template-columns: minmax\(0, 1fr\); \}`).FindStringIndex(css)
	if edPhone == nil || edPhone[0] < strings.Index(css, "@media (max-width: 1100px) {\n  .ed {") || edPhone[0] < strings.Index(css, ".row.ver .actions { grid-column: 2 / -1;") {
		t.Error("phone version/editor rules missing or out of order")
	}
	found := rx(`\.colhead\.([a-z-]+)[^{]*\{ grid-template-columns: ([^;]+);`).FindAllStringSubmatch(css, -1)
	checkMin(t, "table grids", len(found), 15)
	for _, m := range found {
		if strings.Contains(m[2], "minmax(0,") {
			t.Errorf("table %s has a column without a minimum: %s", m[1], m[2])
		}
	}

	src, err := os.ReadFile(filepath.Join("..", "..", "..", "web", "editor", "editor.js"))
	if err != nil {
		t.Fatal(err)
	}
	mustHave(t, "editor.js", string(src), `view.scrollDOM.style.scrollPaddingLeft = w + "px";`)
	if strings.Count(string(src), "theme, highlight, gutterPadding, wrapExt(),") != 2 {
		t.Error("an editor lacks the gutter padding")
	}

	html := renderComp(t, i18n.WithLocalizer(t.Context(), i18n.NewCatalog().Localizer(i18n.EN, nil)), ui.Layout(ui.Shell{
		Title: "t", Lang: i18n.EN, Nav: []ui.NavGroup{{Label: "nav.overview", Items: []ui.NavItem{{Label: "nav.dashboard", Href: "/", GoKey: "d"}}}},
	}))
	mustCheck(t, "shell", html, true, true, `(?s)<div class="app" id="app">.*<div class="body">.*<main class="main" id="main">.*</main>\s*</div>\s*<footer class="pc-keys" id="keyline"[^>]*>`)
	strip := rx(`(?s)<footer class="pc-keys" id="keyline"[^>]*>\s*<div class="whichkey hidden" id="whichkey"[^>]*>(.*?)</div>\s*<div class="keyline-in">`).FindStringSubmatch(html)
	if strip == nil || strings.Count(html, `id="whichkey"`) != 1 {
		t.Fatal("whichkey strip missing or duplicated")
	}
	mustLack(t, "shell", html, `class="whichkey pc-keys`)
	mustHave(t, "whichkey strip", strip[1], `data-go-key="d" class="pc-seg"><span class="k">d</span>`, `<span class="wk-top" id="wk-top"><span class="k">g</span>ui.key.top</span>`)
	mustHave(t, "shell", html, `data-pending-hint="ui.key.go_pending"`, `<span class="k">↑ ↓ ⌃N ⌃P</span>`, `<svg class="hdr-glass"`,
		`<div class="pal-foot pc-keys-only">`, `<span id="keyhints" class="pc-keys-only"`, `<div class="keyline-global pc-keys-only">`, `<span class="sm subtle pc-keys-only">`)
}

func TestActivityActorsKeepToTheirColumn(t *testing.T) {
	mustHave(t, "app.css", staticFile(t, "css/app.css"), `.actfeed { display: grid; grid-template-columns: 72px fit-content(260px) minmax(0, 1fr); }`, `.actrow { grid-template-columns: subgrid; }`, `.actrow .actor { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }`)
	b, err := os.ReadFile(filepath.Join("..", "pages", "activity.templ"))
	if err != nil {
		t.Fatal(err)
	}
	mustOrder(t, "activity.templ", string(b), `<div class="actfeed">`, `class="row actrow`, false)
	mustHave(t, "activity.templ", string(b), `<span class={ "actor", templ.KV("subtle", r.Actor == "system") } title={ r.Actor }>`)
}

func TestURLTextBreaksOnlyAfterSlashes(t *testing.T) {
	for in, want := range map[string]string{
		"https://proxier.example/r/tok-en_1/iphone.conf": "https://<wbr>proxier.example/<wbr>r/<wbr>tok-en_1/<wbr>iphone.conf",
		"http://proxier.test/s/••••":                     "http://<wbr>proxier.test/<wbr>s/<wbr>••••", "https://h/a&b<c>/": "https://<wbr>h/<wbr>a&amp;b&lt;c&gt;/", "": "",
	} {
		if got := renderComp(t, t.Context(), ui.URLText(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func hasOpenAncestor(lines []string, i int, re *regexp.Regexp, stop func(string) bool, closeTag string) bool {
	for j := i - 1; j >= 0 && !stop(lines[j]); j-- {
		if re.MatchString(lines[j]) && indent(lines[j]) < indent(lines[i]) {
			for k := j + 1; k < i && closeTag != ""; k++ {
				if indent(lines[k]) == indent(lines[j]) && strings.TrimSpace(lines[k]) == closeTag {
					return false
				}
			}
			return true
		}
	}
	return false
}

func anyClass(classes string, set map[string]bool) bool {
	return slices.ContainsFunc(strings.Fields(classes), func(c string) bool { return set[c] })
}

func TestTemplateInvariants(t *testing.T) {
	files, css := allTemplFiles(t), staticFile(t, "css/app.css")

	t.Run("LogTools", func(t *testing.T) {
		n := 0
		for _, f := range files {
			for _, sec := range strings.Split(f.src, `<section class="jobmain"`)[1:] {
				if sec = sec[:strings.Index(sec, "</section>")]; strings.Contains(sec, "@ui.JobLog(") {
					if n++; !strings.Contains(sec, "@ui.LogTools(") {
						t.Errorf("%s: log without @ui.LogTools", f.path)
					}
				}
			}
		}
		checkMin(t, "logs", n, 2)
	})
	t.Run("TablesInTableBox", func(t *testing.T) {
		tblClass, n := rx(`class="(?:[^"]* )?tbl(?: [^"]*)?"`), 0
		walkLines(files, func(f *templFile, i int, l string) {
			if (strings.Contains(l, `class="colhead `) || strings.HasPrefix(strings.TrimSpace(l), "@ui.ColHead(")) && !strings.HasPrefix(f.lines[max(i-1, 0)], "templ ColHead(") {
				if n++; !hasOpenAncestor(f.lines, i, tblClass, func(s string) bool { return strings.HasPrefix(s, "templ ") }, "</div>") {
					t.Errorf("%s:%d: table outside .tbl", f.path, i+1)
				}
			}
		})
		checkMin(t, "tables", n, 15)
	})
	t.Run("SidePanelsStick", func(t *testing.T) {
		panel, stickRe, n := rx(`<aside class="newsum"|class="rs-panel"|class="area drawer-panel`), rx(`class="(?:[^"]* )?stick(?: [^"]*)?"`), 0
		walkLines(files, func(f *templFile, k int, l string) {
			if !panel.MatchString(l) {
				return
			}
			n++
			for m := k; m < len(f.lines)-1; m++ {
				if stickRe.MatchString(f.lines[m]) || (strings.HasSuffix(strings.TrimSpace(f.lines[m]), ">") && stickRe.MatchString(f.lines[m+1])) {
					return
				}
				if strings.HasSuffix(strings.TrimSpace(f.lines[m]), ">") {
					break
				}
			}
			t.Errorf("%s:%d: side panel without .stick", f.path, k+1)
		})
		checkMin(t, "side panels", n, 4)
	})
	t.Run("PageTextPadded", func(t *testing.T) {
		padded := map[string]bool{}
		for _, m := range rx(`(?m)^\.([a-z][a-z0-9-]*) \{[^}]*\bpadding: (?:0|\d+px) (\d+)px`).FindAllStringSubmatch(css, -1) {
			padded[m[1]] = padded[m[1]] || m[2] != "0"
		}
		text, class, n := rx(`^(<(p|span|a|small|strong|em|code|label)[ >]|\{ )`), rx(`class="([^"]*)"`), 0
		for _, at := range pageColumn(files) {
			if n++; strings.TrimSpace(at.f.lines[at.i]) != "{ children... }" && text.MatchString(strings.TrimSpace(at.f.lines[at.i])) {
				if m := class.FindStringSubmatch(strings.TrimSpace(at.f.lines[at.i])); m == nil || !anyClass(m[1], padded) {
					t.Errorf("%s:%d: unpadded text in page column: %s", at.f.path, at.i+1, strings.TrimSpace(at.f.lines[at.i]))
				}
			}
		}
		checkMin(t, "page-column lines", n, 100)
	})
	t.Run("ListMarkersInsidePadding", func(t *testing.T) {
		inside, leftRe := map[string]bool{}, rx(`\bpadding-left: (\d+)px|\bpadding: \S+ \S+ \S+ (\d+)px`)
		for _, m := range rx(`(?m)^\.([a-z][a-z0-9-]*) \{([^}]*)\}`).FindAllStringSubmatch(css, -1) {
			px := 0
			if left := leftRe.FindStringSubmatch(m[2]); left != nil {
				px, _ = strconv.Atoi(left[1] + left[2])
			}
			inside[m[1]] = px >= 32 || strings.Contains(m[2], "list-style: none")
		}
		list, n := rx(`<(?:ul|ol) class="([^"]*\barea-body\b[^"]*)"`), 0
		walkLines(files, func(f *templFile, i int, l string) {
			if m := list.FindStringSubmatch(l); m != nil {
				if n++; !anyClass(m[1], inside) {
					t.Errorf("%s:%d: list markers hang in gutter: %s", f.path, i+1, strings.TrimSpace(l))
				}
			}
		})
		checkMin(t, "lists", n, 3)
	})
	t.Run("RowGridsHaveCellPerColumn", func(t *testing.T) {
		tracks, placedCaret := map[string]int{}, map[string]bool{}
		cols, rowSel := rx(`grid-template-columns: ([^;]+);`), rx(`(?:^|[\s,])(?:[a-z]+)?(?:\.row)?\.([a-z0-9-]+)(?:[\s,]|$)`)
		for _, m := range rx(`(?m)^([^\s@}][^{]*)\{([^}]*)\}`).FindAllStringSubmatch(css, -1) {
			if c := cols.FindStringSubmatch(m[2]); c != nil {
				for _, s := range rowSel.FindAllStringSubmatch(strings.TrimSpace(m[1]), -1) {
					if _, ok := tracks[s[1]]; !ok {
						tracks[s[1]] = countTracks(c[1])
					}
				}
			}
		}
		if tracks["disc-recent"] != 3 {
			t.Fatalf("disc-recent: %d columns, want 3", tracks["disc-recent"])
		}
		for _, m := range rx(`\.row\.([a-z0-9-]+) \.caret \{ position: static; \}`).FindAllStringSubmatch(css, -1) {
			placedCaret[m[1]] = true
		}
		open, n := rx(`^\t*<(div|a|form|summary|li|label) [^>]*class="row ([a-z0-9-]+)[ "]`), 0
		walkLines(files, func(f *templFile, i int, l string) {
			if m := open.FindStringSubmatch(l); m != nil && tracks[m[2]] > 0 {
				if cells, ok := rowCells(f.lines, i, placedCaret[m[2]]); ok && strings.Contains(strings.Join(f.lines[i:min(i+3, len(f.lines))], "\n"), `<span class="caret"`) {
					if n++; cells < tracks[m[2]] {
						t.Errorf("%s:%d: .row.%s has %d columns for %d cells", f.path, i+1, m[2], tracks[m[2]], cells)
					}
				}
			}
		})
		checkMin(t, "rows with a caret", n, 20)
	})
	t.Run("CodeEditorsHaveTools", func(t *testing.T) {
		n := 0
		for _, f := range files {
			if eds := strings.Count(f.src, `data-code="`) + strings.Count(f.src, `id="ed-host"`); eds > 0 {
				if n += eds; strings.Count(f.src, "@ui.CodeTools()") < eds {
					t.Errorf("%s: code editor without @ui.CodeTools", f.path)
				}
			}
		}
		checkMin(t, "code editors", n, 3)
	})
	t.Run("ActionRowsShareColumn", func(t *testing.T) {
		actRows, n := rx(`class="act-rows"`), 0
		stop := func(l string) bool { return strings.HasPrefix(l, "templ ") || strings.Contains(l, "@ui.Area(") }
		walkLines(files, func(f *templFile, i int, l string) {
			trim, prev := strings.TrimSpace(l), f.lines[max(i-1, 0)]
			if strings.HasPrefix(trim, "@actionRow(") || strings.HasPrefix(trim, "@ui.ActionRow(") || (strings.Contains(l, `<div class="row act">`) && !strings.HasPrefix(prev, "templ actionRow(") && !strings.HasPrefix(prev, "templ ActionRow(")) {
				if n++; !hasOpenAncestor(f.lines, i, actRows, stop, "") {
					t.Errorf("%s:%d: action row outside .act-rows", f.path, i+1)
				}
			}
		})
		checkMin(t, "action rows", n, 10)
	})
	t.Run("TickBoxesInLabels", func(t *testing.T) {
		input := rx(`<input type="(checkbox|radio)"`)
		for _, f := range files {
			if filepath.Base(f.path) == "server_list.templ" {
				continue
			}
			for _, at := range input.FindAllStringIndex(f.src, -1) {
				before := f.src[:at[0]]
				if open, closed := strings.LastIndex(before, "<label"), strings.LastIndex(before, "</label>"); open < 0 || closed > open || strings.Count(before[open:], "\n") > 4 {
					t.Errorf("%s:%d: tick box outside label", f.path, strings.Count(before, "\n")+1)
				}
			}
		}
	})
}

func pageColumn(files []*templFile) []templLine {
	defs, seen, wrappers := map[string]templLine{}, map[templLine]bool{}, map[string]bool{}
	def, call := rx(`^templ ([A-Za-z_][A-Za-z0-9_]*)\(`), rx(`^@([A-Za-z_][A-Za-z0-9_]*)\(`)
	walkLines(files, func(f *templFile, i int, l string) {
		if m := def.FindStringSubmatch(l); m != nil {
			defs[filepath.Dir(f.path)+"."+m[1]] = templLine{f, i}
		}
	})
	var out []templLine
	var follow func(*templFile, int)
	follow = func(f *templFile, i int) {
		for _, j := range directChildren(f.lines, i) {
			out = append(out, templLine{f, j})
			if m := call.FindStringSubmatch(strings.TrimSpace(f.lines[j])); m != nil {
				if d, ok := defs[filepath.Dir(f.path)+"."+m[1]]; ok && !seen[d] {
					seen[d] = true
					follow(d.f, d.i)
				}
			}
		}
	}
	walkLines(files, func(f *templFile, i int, l string) {
		if l = strings.TrimLeft(l, "\t"); strings.HasPrefix(l, "@ui.Layout(") || strings.HasPrefix(l, "@ui.SettingsLayout(") {
			follow(f, i)
			for _, j := range directChildren(f.lines, i) {
				if strings.TrimSpace(f.lines[j]) == "{ children... }" {
					for k := i - 1; k >= 0; k-- {
						if m := def.FindStringSubmatch(f.lines[k]); m != nil {
							wrappers[filepath.Dir(f.path)+"."+m[1]] = true
							break
						}
					}
				}
			}
		}
	})
	walkLines(files, func(f *templFile, i int, l string) {
		if trim := strings.TrimSpace(l); strings.HasSuffix(trim, "{") {
			if m := call.FindStringSubmatch(trim); m != nil && wrappers[filepath.Dir(f.path)+"."+m[1]] {
				follow(f, i)
			}
		}
	})
	return out
}

func directChildren(lines []string, i int) []int {
	ctrl, base := rx(`^(if |for |switch |case |default:|\} else|else)`), indent(lines[i])
	var out, stIn []int
	var stCtrl []bool
	for j := i + 1; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if t == "" {
			continue
		}
		in := indent(lines[j])
		if in <= base {
			break
		}
		for len(stIn) > 0 && stIn[len(stIn)-1] >= in {
			stIn, stCtrl = stIn[:len(stIn)-1], stCtrl[:len(stCtrl)-1]
		}
		if !slices.Contains(stCtrl, false) {
			out = append(out, j)
		}
		if k := slices.IndexFunc(lines[j+1:], func(s string) bool { return strings.TrimSpace(s) != "" }); k >= 0 && indent(lines[j+1+k]) > in {
			stIn, stCtrl = append(stIn, in), append(stCtrl, ctrl.MatchString(t))
		}
	}
	return out
}

func countTracks(v string) int {
	n, depth, in := 0, 0, false
	for _, r := range v {
		if r == '(' {
			depth++
		} else if r == ')' {
			depth--
		} else if r == ' ' && depth == 0 {
			in = false
			continue
		}
		if !in {
			n, in = n+1, true
		}
	}
	return n
}

func rowCells(lines []string, i int, placedCaret bool) (int, bool) {
	base := indent(lines[i])
	for !strings.HasSuffix(strings.TrimSpace(lines[i]), ">") {
		i++
	}
	cell := func(l string) bool {
		if strings.HasPrefix(l, `<span class="caret"`) {
			return placedCaret
		}
		return !strings.HasPrefix(l, "</") && !strings.HasPrefix(l, "//") && l != `{ " " }` && (strings.HasPrefix(l, "<") || strings.HasPrefix(l, "@") || strings.HasPrefix(l, "{ "))
	}
	cells, branch, best, inIf := 0, 0, 0, false
	for j := i + 1; j < len(lines); j++ {
		l, in := strings.TrimSpace(lines[j]), indent(lines[j])
		if l == "" {
			continue
		}
		if in <= base {
			break
		}
		switch {
		case in == base+1 && strings.HasPrefix(l, "for "):
			return 0, false
		case in == base+1 && strings.HasPrefix(l, "if "):
			inIf, branch, best = true, 0, 0
		case in == base+1 && strings.HasPrefix(l, "} else"):
			best, branch = max(best, branch), 0
		case in == base+1 && l == "}" && inIf:
			cells, inIf = cells+max(best, branch), false
		case in == base+1 && cell(l):
			cells++
		case in == base+2 && inIf && cell(l):
			branch++
		}
	}
	return cells, true
}
