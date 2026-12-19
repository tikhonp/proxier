package platform_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	keyLiteral = regexp.MustCompile(`"((?:ui|nav|dash|keys|err|settings|auth|notify|notifications|integrations|telegram)\.[a-z0-9_.]*[a-z0-9_])"(\s*\+)?`)
	actionID   = regexp.MustCompile(`\bID:\s*"[^"]*"`)
)

func TestMessageCatalog(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	cat := s.App.I18n

	t.Run("UsedAndDynamicKeys", func(t *testing.T) {
		files := []string{"platform.go"}
		for _, dir := range []string{"ui", "pages", "web", "notify"} {
			_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".go") || strings.HasSuffix(p, ".templ")) &&
					!strings.HasSuffix(p, "_templ.go") && !strings.HasSuffix(p, "_test.go") {
					files = append(files, p)
				}
				return nil
			})
		}
		if len(files) < 8 {
			t.Fatalf("scanned only %v", files)
		}
		fields := map[string]bool{}
		for _, sec := range s.App.Settings.Sections() {
			for _, f := range sec.Fields {
				fields[f.Key] = true
			}
		}
		// Action IDs passed positionally to template helpers rather than via ID: "...".
		nonKeys := map[string]bool{"telegram.configure": true, "telegram.choose_chat": true}
		used := 0
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				if idx := strings.Index(line, " //"); idx >= 0 {
					line = line[:idx]
				}
				line = actionID.ReplaceAllString(line, "")
				for _, m := range keyLiteral.FindAllStringSubmatch(line, -1) {
					if m[2] != "" || fields[m[1]] || nonKeys[m[1]] {
						continue
					}
					used++
					if !cat.Has(m[1]) {
						t.Errorf("%s:%d: missing key %q", f, i+1, m[1])
					}
				}
			}
		}
		if used < 50 {
			t.Errorf("only %d keys found; scan broken", used)
		}

		check := func(prefix string, suffixes ...string) {
			for _, sf := range suffixes {
				if !cat.Has(prefix + sf) {
					t.Errorf("missing key %q", prefix+sf)
				}
			}
		}
		check("nav.group.", "overview", "servers", "subscriptions", "routing", "routerscripts", "system")
		check("auth.ended.", "idle", "idle.back", "absolute", "absolute.back")
		check("settings.end.", "signed_out", "signed_out_everywhere", "password_changed", "password_reset")
		check("err.", "403", "403.text", "404", "404.text", "500", "500.text")
		check("ssh.saved.", "regenerated", "keys", "accepted", "forgotten")
		check("tailnet.state.", "off", "starting", "running", "needs_login", "error")
		check("ui.language.", "en", "ru")
		check("settings.option.general.language.", "en", "ru")
		for k := range fields {
			if !cat.Has("settings.field." + k) {
				t.Errorf("missing key %q", "settings.field."+k)
			}
		}
	})

	t.Run("EventsAndJobs", func(t *testing.T) {
		for _, e := range s.App.Events.Types() {
			if !cat.Has("event." + e.Name) {
				t.Errorf("event %q missing event.%s", e.Name, e.Name)
			}
			if (e.Notify || e.NotifyIf != nil) && e.Module == platform.Name && !cat.Has("notify."+e.Name) {
				t.Errorf("event %q missing notify.%s", e.Name, e.Name)
			}
		}
		for _, name := range s.App.Jobs.Types() {
			if !cat.Has("job." + name) {
				t.Errorf("job %q missing job.%s", name, name)
			}
		}
	})
}
