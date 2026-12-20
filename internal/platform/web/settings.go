package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

// SettingsSectionConfig describes a standard module settings page.
type SettingsSectionConfig struct {
	Store    *settings.Store
	Routes   Routes
	Section  string // settings section name, e.g. "subscriptions"
	Slug     string // URL slug under /settings/, e.g. "subscriptions"
	TitleKey string // page & heading i18n key
	NoteKey  string // optional subtitle i18n key
	Groups   func(context.Context) []ui.SettingsGroup
	Alert    func(context.Context, []settings.Value) templ.Component
}

// FindSection returns the registered settings.Section named name.
func FindSection(st *settings.Store, name string) (settings.Section, bool) {
	for _, s := range st.Sections() {
		if s.Name == name {
			return s, true
		}
	}
	return settings.Section{}, false
}

// LoadSectionValues reads every field's current value in sec, overlaying
// submitted values when non-nil (for 422 re-renders).
func LoadSectionValues(ctx context.Context, st *settings.Store, sec settings.Section, submitted map[string]string) ([]settings.Value, error) {
	vals := make([]settings.Value, 0, len(sec.Fields))
	for _, f := range sec.Fields {
		v, err := st.Lookup(ctx, f.Key)
		if err != nil {
			return nil, err
		}
		if submitted != nil && f.Kind != settings.Secret {
			if raw, ok := submitted[f.Key]; ok {
				v.Value = raw
			}
		}
		vals = append(vals, v)
	}
	return vals, nil
}

// ReadSectionForm reads form values for sec, keeping empty secret fields
// unless "clear.<key>" is checked, and keeping omitted non-secret fields
// unchanged so partial form posts work cleanly.
func ReadSectionForm(c *echo.Context, sec settings.Section) map[string]string {
	form, _ := c.FormValues()
	vals := make(map[string]string, len(sec.Fields))
	for _, f := range sec.Fields {
		if f.Kind == settings.Secret {
			if v := c.FormValue(f.Key); v != "" {
				vals[f.Key] = v
			} else if c.FormValue("clear."+f.Key) == "1" {
				vals[f.Key] = ""
			}
			continue
		}
		if vs, ok := form[f.Key]; ok && len(vs) > 0 {
			vals[f.Key] = vs[0]
		}
	}
	return vals
}

// RegisterSettingsSection wires GET and POST /settings/<Slug> on g.
func RegisterSettingsSection(g *echo.Group, cfg SettingsSectionConfig) {
	path := "/settings/" + cfg.Slug
	render := func(c *echo.Context, status int, submitted map[string]string, errs settings.FieldErrors) error {
		ctx := c.Request().Context()
		sec, ok := FindSection(cfg.Store, cfg.Section)
		if !ok {
			return echo.ErrNotFound
		}
		vals, err := LoadSectionValues(ctx, cfg.Store, sec, submitted)
		if err != nil {
			return err
		}
		var groups []ui.SettingsGroup
		if cfg.Groups != nil {
			groups = cfg.Groups(ctx)
		}
		var alert templ.Component
		if cfg.Alert != nil {
			alert = cfg.Alert(ctx, vals)
		}
		s := cfg.Routes.Shell(c, i18n.T(ctx, cfg.TitleKey), path)
		return Render(c, status, ui.SettingsSectionPage(s, cfg.Routes.SettingsPages(), ui.SettingsSectionView{
			Slug: cfg.Slug, TitleKey: cfg.TitleKey, NoteKey: cfg.NoteKey, Action: path,
			Section: sec, Groups: groups, Values: vals, Errors: errs,
			Saved: c.QueryParam("saved") == "1", Alert: alert,
		}))
	}
	g.GET(path, func(c *echo.Context) error { return render(c, http.StatusOK, nil, nil) })
	g.POST(path, func(c *echo.Context) error {
		sec, ok := FindSection(cfg.Store, cfg.Section)
		if !ok {
			return echo.ErrNotFound
		}
		vals := ReadSectionForm(c, sec)
		err := cfg.Store.Set(c.Request().Context(), ActorOf(c), cfg.Section, vals)
		var fe settings.FieldErrors
		if errors.As(err, &fe) {
			return render(c, http.StatusUnprocessableEntity, vals, fe)
		}
		if err != nil {
			return err
		}
		return Redirect(c, path+"?saved=1")
	})
}
