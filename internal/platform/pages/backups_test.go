package pages_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestDownloadLatest(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")

	sitetest.ExpectCode(t, l.Get("/settings/backups/latest"), 404)
	if rec := s.Do(sitetest.Req{Path: "/settings/backups/latest"}); rec.Code != 303 && rec.Code != 401 && rec.Code != 302 {
		t.Fatalf("signed out: %d", rec.Code)
	}

	dir := s.App.Backup.Dir()
	sitetest.Must(t, os.MkdirAll(dir, 0o700))
	for name, content := range map[string]string{
		"proxier-2026-10-05.db":      "older",
		"proxier-2026-10-06.db":      "the newest snapshot",
		".proxier-2026-10-07.db.tmp": "half written",
		"proxier-2026-10-07.db.tmp":  "half written too",
	} {
		sitetest.Must(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	rec := l.Get("/settings/backups/latest")
	sitetest.ExpectCode(t, rec, 200)
	if rec.Body.String() != "the newest snapshot" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="proxier-2026-10-06.db"` {
		t.Errorf("Content-Disposition %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Errorf("Cache-Control %q", got)
	}
}

func TestBackupsPageAndBackUpNow(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	empty := l.MustGet("/settings/backups")
	sitetest.MustContain(t, empty, "No backups yet.", "Back up now")
	sitetest.MustNotContain(t, empty, "Download latest")

	loc := l.MustRedirect("/settings/backups/run", nil, "/jobs/*")
	if again := l.MustRedirect("/settings/backups/run", nil, "/jobs/*"); again != loc {
		t.Fatalf("second press made %s, not %s", again, loc)
	}
	sitetest.MustContain(t, l.MustGet(loc), "Database backup")

	l.MustPost("/settings/backups", map[string][]string{"backups.time": {"25:99"}, "backups.keep": {"14"}}, 422)
	l.MustRedirect("/settings/backups", map[string][]string{"backups.time": {"02:15"}, "backups.keep": {"7"}}, "/settings/backups?saved=1")
	sitetest.MustContain(t, l.MustGet("/settings/backups?saved=1"), `value="02:15"`)
}

func TestTailnetPageWhileOff(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	sitetest.MustContain(t, l.MustGet("/settings/integrations/tailnet"), "Tailnet", "off", "Pre-auth key", "Re-authenticate")
	sitetest.MustContain(t, l.MustGet("/settings/integrations"), "/settings/integrations/tailnet")
	sitetest.MustContain(t, l.MustPost("/settings/integrations/tailnet/reauth", map[string][]string{"authkey": {"  "}}, 422), "Paste a pre-auth key.")
}
