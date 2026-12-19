// Package linkpage renders the browser setup page for a subscription link.
package linkpage

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v3"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

type Platform string

const (
	IOS     Platform = "ios"
	Android Platform = "android"
	MacOS   Platform = "macos"
	Windows Platform = "windows"
	Linux   Platform = "linux"
	TV      Platform = "tv"
)

var (
	platformList = []Platform{IOS, Android, MacOS, Windows, Linux, TV}
	platforms    = []struct {
		Platform Platform
		Patterns []string
	}{
		{TV, []string{"smart-tv", "smarttv", "tizen", "web0s", "webos", "googletv", "android tv", "bravia", "appletv", "; aft"}},
		{IOS, []string{"iphone", "ipad", "ipod"}}, {Android, []string{"android", "cros"}},
		{Windows, []string{"windows"}}, {MacOS, []string{"macintosh", "mac os x"}}, {Linux, []string{"linux", "x11"}},
	}
	importFuncs = template.FuncMap{
		"esc": output.Escape,
		"b64": func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
	}
)

// PlatformOf returns the tab matching userAgent, defaulting to the first shelf.
func PlatformOf(userAgent string) Platform {
	ua := strings.ToLower(userAgent)
	for _, p := range platforms {
		for _, pat := range p.Patterns {
			if strings.Contains(ua, pat) {
				return p.Platform
			}
		}
	}
	return Shelves[0].Platform
}

type App struct {
	Name string
	imp  *template.Template
}

type importData struct{ URL, Title string }

func (a *App) HasImport() bool { return a.imp != nil }

func (a *App) Import(url, title string) string {
	if a.imp == nil {
		return ""
	}
	var b strings.Builder
	if err := a.imp.Execute(&b, importData{url, title}); err != nil {
		panic(err)
	}
	return b.String()
}

type Download struct {
	Label i18n.Message
	URL   string
}

type Offer struct {
	App          *App
	Note, Manual i18n.Message
	Downloads    []Download
}

type Shelf struct {
	Platform  Platform
	DeepLinks bool
	Offers    []Offer
}

//go:embed apps.yaml
var appsYAML []byte

var Shelves = mustLoad(appsYAML)

func mustLoad(data []byte) []Shelf {
	s, err := load(data)
	if err != nil {
		panic("linkpage: apps.yaml: " + err.Error())
	}
	return s
}

type appsFile struct {
	Apps            map[string]struct{ Name, Import string }
	Labels, Manuals map[string]i18n.Message
	Platforms       []struct {
		Platform Platform
		Apps     []struct {
			App, Manual string
			Note        i18n.Message
			Downloads   []struct{ Label, URL string }
		}
	}
}

func load(data []byte) ([]Shelf, error) {
	var f appsFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	whole := func(m i18n.Message) bool { return m.EN != "" && m.RU != "" }
	apps := make(map[string]*App, len(f.Apps))
	for id, a := range f.Apps {
		if a.Name == "" {
			bad("app %s: no name", id)
		}
		app := &App{Name: a.Name}
		if a.Import != "" {
			t, err := template.New(id).Funcs(importFuncs).Option("missingkey=error").Parse(a.Import)
			if err == nil {
				err = t.Execute(new(strings.Builder), importData{"https://example.com/s/x", "x"})
			}
			if err != nil {
				bad("app %s: import: %v", id, err)
			}
			app.imp = t
		}
		apps[id] = app
	}
	for _, texts := range []map[string]i18n.Message{f.Labels, f.Manuals} {
		for k, m := range texts {
			if !whole(m) {
				bad("%s: needs both en and ru", k)
			}
		}
	}
	seen := map[Platform]bool{}
	shelves := make([]Shelf, 0, len(f.Platforms))
	for _, p := range f.Platforms {
		switch {
		case !slices.Contains(platformList, p.Platform):
			bad("platform %q: not one of %v", p.Platform, platformList)
		case seen[p.Platform]:
			bad("platform %s: twice", p.Platform)
		case len(p.Apps) == 0:
			bad("platform %s: no apps", p.Platform)
		}
		seen[p.Platform] = true
		sh := Shelf{Platform: p.Platform, DeepLinks: p.Platform != TV}
		for _, o := range p.Apps {
			where := fmt.Sprintf("%s, %s", p.Platform, o.App)
			app, ok := apps[o.App]
			if !ok {
				bad("%s: no such app", where)
			}
			if o.Note != (i18n.Message{}) && !whole(o.Note) {
				bad("%s: the note needs both en and ru", where)
			}
			manual, ok := f.Manuals[o.Manual]
			if !ok {
				bad("%s: manual %q: no such manual", where, o.Manual)
			}
			if len(o.Downloads) == 0 {
				bad("%s: no downloads", where)
			}
			offer := Offer{App: app, Note: o.Note, Manual: manual}
			for _, d := range o.Downloads {
				label, ok := f.Labels[d.Label]
				if !ok {
					bad("%s: label %q: no such label", where, d.Label)
				}
				if !strings.HasPrefix(d.URL, "https://") {
					bad("%s: %q is not an https URL", where, d.URL)
				}
				offer.Downloads = append(offer.Downloads, Download{Label: label, URL: d.URL})
			}
			sh.Offers = append(sh.Offers, offer)
		}
		shelves = append(shelves, sh)
	}
	for _, p := range platformList {
		if !seen[p] {
			bad("platform %s: missing", p)
		}
	}
	return shelves, errors.Join(errs...)
}
