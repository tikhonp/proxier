package sitetest

import (
	"bytes"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/html"

	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

// Excerpt trims long HTML bodies for readable test failure output.
func Excerpt(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// Must fails the test if err != nil.
func Must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// ExpectCode asserts rec.Code == want.
func ExpectCode(t testing.TB, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d: %s", rec.Code, want, Excerpt(rec.Body.String()))
	}
}

// MustContain asserts body contains every substring in wants.
func MustContain(t testing.TB, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("missing %q in:\n%s", w, Excerpt(body))
		}
	}
}

// MustNotContain asserts body contains none of the substrings in nots.
func MustNotContain(t testing.TB, body string, nots ...string) {
	t.Helper()
	for _, w := range nots {
		if strings.Contains(body, w) {
			t.Errorf("unexpected %q in:\n%s", w, Excerpt(body))
		}
	}
}

// Between returns the slice of s between from and to (or "" if not found).
func Between(s, from, to string) string {
	_, rest, ok := strings.Cut(s, from)
	if !ok {
		return ""
	}
	part, _, ok := strings.Cut(rest, to)
	if !ok {
		return ""
	}
	return part
}

var spaceRe = regexp.MustCompile(`\s+`)

// TightHTML collapses runs of whitespace to single spaces and removes spaces
// between adjacent tags.
func TightHTML(s string) string {
	return strings.ReplaceAll(spaceRe.ReplaceAllString(s, " "), "> <", "><")
}

// AssertNoInline parses page as HTML and fails if it contains any <style> tag,
// inline <script> (without src), style= attribute, on*/hx-on* attribute, or
// javascript: URL.
func AssertNoInline(t testing.TB, name, page string) {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatalf("%s: parse html: %v", name, err)
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "style":
				t.Errorf("%s: inline <style>", name)
			case "script":
				if Attr(n, "src") == "" {
					t.Errorf("%s: inline <script>", name)
				}
			}
			for _, a := range n.Attr {
				k := strings.ToLower(a.Key)
				switch {
				case k == "style":
					t.Errorf("%s: <%s style=%q>", name, n.Data, a.Val)
				case strings.HasPrefix(k, "on") || strings.HasPrefix(k, "hx-on"):
					t.Errorf("%s: <%s %s=...>", name, n.Data, a.Key)
				case strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.Val)), "javascript:"):
					t.Errorf("%s: <%s %s=%q>", name, n.Data, a.Key, a.Val)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
}

// Attr returns the value of attribute key on n.
func Attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// Textarea returns the text content of <textarea id=id> in page.
func Textarea(t testing.TB, page, id string) string {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatalf("parse html: %v", err)
	}
	var got string
	var found bool
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "textarea" && Attr(n, "id") == id {
			found = true
			if n.FirstChild != nil {
				got = n.FirstChild.Data
			}
			return
		}
		for c := n.FirstChild; c != nil && !found; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if !found {
		t.Fatalf("textarea #%s not found", id)
	}
	return got
}

// AssertUsedMessageKeys walks dir for .go and .templ files (skipping tests,
// *_templ.go, and messages*.go) and fails if any key matching re is missing
// from cat. skip filters out dynamic prefixes or non-key tokens.
func AssertUsedMessageKeys(t testing.TB, cat *i18n.Catalog, dir string, re *regexp.Regexp, skip func(string) bool) {
	t.Helper()
	seen := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		base := filepath.Base(p)
		if (!strings.HasSuffix(base, ".go") && !strings.HasSuffix(base, ".templ")) ||
			strings.HasSuffix(base, "_test.go") || strings.HasSuffix(base, "_templ.go") ||
			strings.HasPrefix(base, "messages") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			key := m[1]
			if skip != nil && skip(key) {
				continue
			}
			seen++
			if !cat.Has(key) {
				t.Errorf("%s uses unknown message key %q", p, key)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatalf("found no message keys in %s", dir)
	}
}

// AssertImportsOnly walks non-test Go files in dir and fails if any import
// starts with forbiddenPrefix unless it is listed in allowed.
func AssertImportsOnly(t testing.TB, dir, forbiddenPrefix string, allowed []string, skipDirs []string, minFiles int) {
	t.Helper()
	allow := map[string]bool{}
	for _, a := range allowed {
		allow[a] = true
	}
	skip := map[string]bool{}
	for _, s := range skipDirs {
		skip[s] = true
	}
	fset := token.NewFileSet()
	checked := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		checked++
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.HasPrefix(path, forbiddenPrefix) && !allow[path] {
				t.Errorf("%s imports %s; allowed: %v", p, path, allowed)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < minFiles {
		t.Fatalf("only checked %d files in %s, want >= %d", checked, dir, minFiles)
	}
}

// AssertJobStepTitles verifies every job type and every step has an i18n title.
func AssertJobStepTitles(t testing.TB, cat *i18n.Catalog, types []jobs.Type) {
	t.Helper()
	for _, jt := range types {
		if !cat.Has("job." + jt.Name) {
			t.Errorf("missing job title %q", "job."+jt.Name)
		}
		for _, st := range jt.Steps {
			if !cat.Has("job." + jt.Name + ".step." + st.Name) {
				t.Errorf("missing step title %q", "job."+jt.Name+".step."+st.Name)
			}
		}
	}
}

// SyncBuffer is a goroutine-safe bytes.Buffer for capturing app logs in tests.
type SyncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *SyncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *SyncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
