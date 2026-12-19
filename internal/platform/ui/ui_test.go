package ui_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

func TestStaticHashIsTwelveHexDigits(t *testing.T) {
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(ui.StaticHash) {
		t.Errorf("hash %q", ui.StaticHash)
	}
	if got := ui.Asset("css/app.css"); got != "/static/"+ui.StaticHash+"/css/app.css" {
		t.Errorf("asset %q", got)
	}
}

func TestActionButtonCarriesDataActionAndCSRF(t *testing.T) {
	cat := i18n.NewCatalog()
	_ = cat.Add("t", i18n.Messages{"t.go": {EN: "Go", RU: "Вперёд"}, "t.drop": {EN: "Drop", RU: "Удалить"}})
	ctx := ui.WithCSRF(i18n.WithLocalizer(t.Context(), cat.Localizer(i18n.EN, nil)), "tok123")

	out := renderComp(t, ctx, ui.ActionButton(ui.Action{ID: "t.go", Label: "t.go", Method: "POST", Href: "/go", Key: "r", Fields: map[string]string{"x": "1"}}))
	mustHave(t, "action", out, `data-action="t.go"`, `data-key="r"`, `name="_csrf" value="tok123"`, `name="x" value="1"`, `action="/go"`)

	out = renderComp(t, ctx, ui.ActionButton(ui.Action{ID: "t.drop", Label: "t.drop", Method: "POST", Href: "/drop", Kind: ui.Danger,
		Confirm: &ui.Confirm{Strength: 3, Title: "Drop it", Body: "Gone for good.", Name: "de-1"}}))
	mustHave(t, "confirm dialog", out,
		`data-dialog-open="dlg-t.drop"`, `data-confirm-name="de-1"`, "data-confirm-submit", "disabled",
		`<span class="hint pc-keys-only"><span class="k">esc</span>`)
}

func TestHighlightEscapesAndNumbersLines(t *testing.T) {
	lines := ui.Highlight("x.yaml", []byte("name: \"<b>&\"\nlist:\n  - 1\n"))
	if len(lines) != 3 || lines[0].N != 1 || lines[2].N != 3 {
		t.Fatalf("lines: %+v", lines)
	}
	mustHave(t, "line 1", lines[0].HTML, "&lt;b&gt;&amp;", `<span class="`)
	mustLack(t, "line 1", lines[0].HTML, "<b>")

	plain := ui.Highlight("notes.txt", []byte("<script>alert(1)</script>\r\nsecond"))
	if len(plain) != 2 || plain[0].HTML != "&lt;script&gt;alert(1)&lt;/script&gt;" || plain[1].HTML != "second" {
		t.Errorf("plain: %+v", plain)
	}
	if got := ui.Highlight("empty.json", nil); got != nil {
		t.Errorf("empty file: %+v", got)
	}
	for name, want := range map[string]string{
		"compose.yaml": "yaml", "a.YML": "yaml", "x.json": "json", "issue-cert.sh": "bash", "nginx/default.conf.template": "nginx",
		"nginx.conf": "nginx", ".env": "", "index.html": "", "manifest.yaml": "yaml",
	} {
		if got := ui.LangFor(name); got != want {
			t.Errorf("LangFor(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestParseUnifiedAndSplitRows(t *testing.T) {
	diff := "--- a/f\n+++ b/f\n@@ -3,5 +3,6 @@\n keep\n-old one\n-old two\n+new one\n+new two\n+new three\n tail\n\\ No newline at end of file\n"
	hunks := ui.ParseUnified(diff)
	if len(hunks) != 1 || len(hunks[0].Lines) != 8 {
		t.Fatalf("hunks: %+v", hunks)
	}
	l := hunks[0].Lines
	if l[0].Kind != ' ' || l[0].Old != 3 || l[0].New != 3 ||
		l[1].Kind != '-' || l[1].Old != 4 || l[1].Text != "old one" ||
		l[3].Kind != '+' || l[3].New != 4 || l[5].New != 6 ||
		l[6].Kind != ' ' || l[6].Old != 6 || l[6].New != 7 || l[7].Kind != '\\' {
		t.Errorf("lines: %+v", l)
	}
	rows := hunks[0].Rows()
	if len(rows) != 6 || rows[1].Left.Text != "old one" || rows[1].Right.Text != "new one" || rows[3].Left.Kind != 0 || rows[3].Right.Text != "new three" {
		t.Fatalf("rows: %+v", rows)
	}
	cat := i18n.NewCatalog()
	_ = cat.Add("t", i18n.Messages{"ui.diff.changed": {EN: "changed", RU: "изменён"}})
	ctx := i18n.WithLocalizer(t.Context(), cat.Localizer(i18n.EN, nil))
	for _, split := range []bool{false, true} {
		out := renderComp(t, ctx, ui.Diff(ui.DiffView{Split: split, Files: []ui.DiffFile{{Path: "f", Change: "changed", Hunks: hunks}}}))
		mustHave(t, "diff", out, "old one", "new three", "−", "+", "@@ -3,5 +3,6 @@")
		if split != strings.Contains(out, `class="drow"`) {
			t.Errorf("split=%v drow mismatch", split)
		}
	}
}

func TestQRIsAnSVGWithAQuietZone(t *testing.T) {
	out := renderComp(t, t.Context(), ui.QR("vless://uuid@host:443?type=xhttp#🇳🇱 Netherlands 1", "Connection QR code"))
	mustHave(t, "qr", out, "<svg", `class="qr"`, `aria-label="Connection QR code"`, `class="qr-fg"`, `class="qr-bg"`, "shape-rendering")
	mustLack(t, "qr", out, "style=", "<script")
	m := regexp.MustCompile(`viewBox="0 0 (\d+) (\d+)"`).FindStringSubmatch(out)
	if m == nil || m[1] != m[2] {
		t.Fatalf("viewBox: %v", m)
	}
	cells := regexp.MustCompile(`M(\d+) (\d+)h`).FindAllStringSubmatch(out, -1)
	if len(cells) == 0 {
		t.Fatal("no modules drawn")
	}
	for _, cell := range cells {
		x, _ := strconv.Atoi(cell[1])
		y, _ := strconv.Atoi(cell[2])
		if x < 4 || y < 4 {
			t.Fatalf("a module inside the quiet zone: %v", cell)
		}
	}
}

func TestRouterOSHighlight(t *testing.T) {
	if ui.LangFor("fresh-router.rsc") != "routeros" || ui.LangFor("X.RSC") != "routeros" {
		t.Fatal(".rsc is not routeros")
	}
	src := "# PARAMETERS\n# @fill subscription-link\n:local subUrl \"a\\\"b\\41\"\n:local n 3\n/ip address add address=($lanNet . \".1/24\") interface=$\"lan-if\"\n:local v [/system resource get version]\n"
	lines := ui.Highlight("fresh-router.rsc", []byte(src))
	if len(lines) != 6 {
		t.Fatalf("%d lines", len(lines))
	}
	var joined strings.Builder
	for _, l := range lines {
		joined.WriteString(l.HTML + "\n")
	}
	mustHave(t, "routeros", joined.String(),
		`<span class="c1"># PARAMETERS</span>`, `<span class="cs"># @fill subscription-link</span>`,
		`<span class="na">:local</span>`, `<span class="se">\&#34;</span>`, `<span class="se">\41</span>`,
		`<span class="m">3</span>`, `<span class="nb">/ip</span>`, `<span class="nv">$lanNet</span>`,
		`<span class="nv">$&#34;lan-if&#34;</span>`, `<span class="nb">/system</span>`)
	mustHave(t, "string line", lines[2].HTML, `<span class="s">`)
	mustHave(t, "punct line", lines[4].HTML, `<span class="p">=</span>`)
}
