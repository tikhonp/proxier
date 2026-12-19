package pages

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func (h *handler) loadTplVersions(ctx context.Context, id int64) (templates.Info, []templates.VersionInfo, error) {
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return templates.Info{}, nil, notFound(err)
	}
	vs, err := h.Templates.Versions(ctx, id)
	return info, vs, err
}

// ---- list & new -------------------------------------------------------------

type templatesView struct {
	Items         []templates.Summary
	Archived      bool
	ArchivedCount int
	Saved         string
}

func (h *handler) templatesList(c *echo.Context) error {
	ctx, archived := c.Request().Context(), c.QueryParam("archived") == "1"
	all, err := h.Templates.List(ctx, true)
	if err != nil {
		return err
	}
	v := templatesView{Archived: archived, Saved: c.QueryParam("saved")}
	for _, t := range all {
		if t.Archived {
			v.ArchivedCount++
		}
		if t.Archived == archived {
			v.Items = append(v.Items, t)
		}
	}
	s := h.shell(c, i18n.T(ctx, "templates.title"), "/templates")
	s.PageKeys = "templates.hints.list"
	return web.Render(c, http.StatusOK, templatesPage(s, v))
}

type newTemplateView struct {
	Name, Slug, Description string
	Errs                    map[string]string
}

func (h *handler) renderNewTpl(c *echo.Context, status int, v newTemplateView) error {
	return web.Render(c, status, newTemplatePage(h.shell(c, i18n.T(c.Request().Context(), "templates.new"), "/templates"), v))
}

func (h *handler) slugOrFieldErrs(c *echo.Context, err error) (map[string]string, bool) {
	if errors.Is(err, templates.ErrSlugTaken) {
		return map[string]string{"slug": i18n.T(c.Request().Context(), "templates.err.slug_taken")}, true
	}
	return storeFieldErrors(c, err)
}

func (h *handler) templateCreate(c *echo.Context) error {
	ctx := c.Request().Context()
	v := newTemplateView{Name: c.FormValue("name"), Slug: c.FormValue("slug"), Description: c.FormValue("description")}
	id, err := h.Templates.Create(ctx, v.Name, cmp.Or(v.Slug, templates.Slugify(v.Name)), v.Description, web.ActorOf(c))
	if errs, ok := h.slugOrFieldErrs(c, err); ok {
		v.Errs = errs
		return h.renderNewTpl(c, http.StatusUnprocessableEntity, v)
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, actionHref(id, "/edit"))
}

// ---- template page ----------------------------------------------------------

type draftSummary struct {
	templates.Info
	Files, Changed int
}

type detailsForm struct{ Name, Slug, Description string }

type templateView struct {
	T                templates.Info
	Versions         []templates.VersionInfo
	Draft            *draftSummary
	Saved, Error     string
	Version          int
	InUse, Submitted bool
	Errs             map[string]string
	Details          detailsForm
	Outdated         []store.Server
	Agent            *ui.AgentBandView
}

func (h *handler) renderTemplate(c *echo.Context, status int, id int64, v templateView) error {
	ctx := c.Request().Context()
	info, vs, err := h.loadTplVersions(ctx, id)
	if err != nil {
		return err
	}
	v.T, v.Versions = info, vs
	if !v.Submitted {
		v.Details = detailsForm{info.Name, info.Slug, info.Description}
	} else if info.Latest > 0 {
		v.Details.Slug = info.Slug
	}
	if info.HasDraft {
		if d, err := h.Templates.Draft(ctx, id); err == nil {
			ds := &draftSummary{info, len(d.Files), len(d.Files)}
			if d.BasedOn > 0 {
				if base, err := h.Templates.Version(ctx, id, d.BasedOn); err == nil {
					ds.Changed = 0
					for _, f := range templates.Diff(base.Files, d.Files) {
						ds.Changed += pick(f.Change != templates.Unchanged, 1, 0)
					}
				}
			}
			v.Draft = ds
		} else if !errors.Is(err, templates.ErrNoDraft) {
			return err
		}
		if v.Agent, err = h.agentBand(c, id); err != nil {
			return err
		}
	}
	if info.DefaultVersion > 0 {
		all, err := store.ListServers(ctx, h.Store.DB.R)
		if err != nil {
			return err
		}
		for _, srv := range all {
			if srv.TemplateID == id && srv.State == "active" && !srv.Retiring() && srv.TemplateVersion < info.DefaultVersion {
				v.Outdated = append(v.Outdated, srv)
			}
		}
		sort.Slice(v.Outdated, func(i, j int) bool { return v.Outdated[i].Name < v.Outdated[j].Name })
	}
	s := h.shell(c, info.Name, "/templates")
	s.PageKeys = "templates.hints.template"
	return web.Render(c, status, templatePage(s, v))
}

func (h *handler) templateUpdate(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return notFound(err)
	}
	f := detailsForm{c.FormValue("name"), pick(info.Latest == 0, c.FormValue("slug"), info.Slug), c.FormValue("description")}
	err = h.Templates.Rename(ctx, id, f.Name, f.Slug, f.Description, web.ActorOf(c))
	if err == nil {
		return web.Redirect(c, actionHref(id, "?saved=updated"))
	}
	if errors.Is(err, templates.ErrSlugFrozen) {
		return h.renderTemplate(c, http.StatusConflict, id, templateView{Details: f, Submitted: true, Error: i18n.T(ctx, "templates.err.slug_frozen")})
	}
	if errs, ok := h.slugOrFieldErrs(c, err); ok {
		return h.renderTemplate(c, http.StatusUnprocessableEntity, id, templateView{Details: f, Submitted: true, Errs: errs})
	}
	return notFound(err)
}

func (h *handler) archive(c *echo.Context, id int64, archived bool) error {
	if err := h.Templates.Archive(c.Request().Context(), id, archived, web.ActorOf(c)); err != nil {
		return notFound(err)
	}
	return web.Redirect(c, "/templates?saved="+pick(archived, "archived", "unarchived"))
}

func (h *handler) templateDelete(c *echo.Context, id int64) error {
	if err := h.Templates.Delete(c.Request().Context(), id, web.ActorOf(c)); errors.Is(err, templates.ErrInUse) {
		return h.renderTemplate(c, http.StatusConflict, id, templateView{Error: i18n.T(c.Request().Context(), "templates.err.in_use"), InUse: true})
	} else if err != nil {
		return notFound(err)
	}
	return web.Redirect(c, "/templates?saved=deleted")
}

// ---- versions & diff --------------------------------------------------------

func (h *handler) versionDefault(c *echo.Context, id int64, n int) error {
	if err := h.Templates.MakeDefault(c.Request().Context(), id, n, web.ActorOf(c)); err != nil {
		return notFound(err)
	}
	return web.Redirect(c, actionHref(id, "?saved=default&v="+itoa(n)))
}

func (h *handler) versionDraft(c *echo.Context, id int64, n int) error {
	if _, err := h.Templates.DraftFromVersion(c.Request().Context(), id, n, web.ActorOf(c)); err != nil {
		return notFound(err)
	}
	return web.Redirect(c, actionHref(id, "/edit"))
}

func (h *handler) versionExport(c *echo.Context, id int64, n int) error {
	ctx := c.Request().Context()
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return notFound(err)
	}
	v, err := h.Templates.Version(ctx, id, n)
	if err != nil {
		return notFound(err)
	}
	b, err := templates.Export(v)
	if err != nil {
		return err
	}
	return web.Download(c, fmt.Sprintf("%s-v%d.zip", info.Slug, n), "application/zip", b)
}

type versionView struct {
	T        templates.Info
	V        templates.Version
	Previous int
	File     string
	Paths    []string
	Lines    []ui.CodeLine
	Binary   bool
	Size     int
}

func (h *handler) versionView(c *echo.Context, id int64, n int) error {
	ctx := c.Request().Context()
	info, vs, err := h.loadTplVersions(ctx, id)
	if err != nil {
		return err
	}
	ver, err := h.Templates.Version(ctx, id, n)
	if err != nil {
		return notFound(err)
	}
	v := versionView{T: info, V: ver, Paths: sortedPaths(ver.Files), File: c.QueryParam("file")}
	for _, x := range vs {
		if x.Number < n && x.Number > v.Previous {
			v.Previous = x.Number
		}
	}
	if _, ok := ver.Files[v.File]; !ok {
		v.File = manifest.Name
		if _, ok := ver.Files[v.File]; !ok && len(v.Paths) > 0 {
			v.File = v.Paths[0]
		}
	}
	if body, ok := ver.Files[v.File]; ok {
		v.Size, v.Binary = len(body), isBinary(body)
		if !v.Binary {
			v.Lines = withMarks(ui.Highlight(v.File, body), ver.Warnings, v.File)
		}
	}
	s := h.shell(c, fmt.Sprintf("%s v%d", info.Name, n), "/templates")
	s.PageKeys = "templates.hints.version_page"
	return web.Render(c, http.StatusOK, versionPage(s, v))
}

func withMarks(lines []ui.CodeLine, fs []finding.Finding, p string) []ui.CodeLine {
	for _, f := range fs {
		if f.Path == p && f.Line >= 1 && f.Line <= len(lines) {
			lines[f.Line-1].Marks = append(lines[f.Line-1].Marks, ui.CodeMark{Severity: string(f.Severity), Text: f.Message})
		}
	}
	return lines
}

func versionFileHref(id int64, version int, p string, line int) string {
	return actionHref(id, "/versions/"+itoa(version)+"?file="+url.QueryEscape(p)) + pick(line > 0, "#code-L"+itoa(line), "")
}

type diffPageView struct {
	T               templates.Info
	Versions        []templates.VersionInfo
	A, B, Unchanged int
	Split, Same     bool
	Diff            ui.DiffView
}

func diffHref(v diffPageView, split bool) string {
	return actionHref(v.T.ID, "/diff?a="+itoa(v.A)+"&b="+itoa(v.B)) + pick(split, "&view=split", "")
}

func (h *handler) diffPage(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	info, vs, err := h.loadTplVersions(ctx, id)
	if err != nil {
		return err
	}
	v := diffPageView{T: info, Versions: vs, Split: c.QueryParam("view") == "split"}
	if len(vs) > 0 {
		v.B = vs[0].Number
		if len(vs) > 1 {
			v.A = vs[1].Number
		}
	}
	v.B, v.A = cmp.Or(web.QueryInt(c, "b"), v.B), cmp.Or(web.QueryInt(c, "a"), v.A)
	if v.A > 0 && v.B > 0 {
		a, err := h.Templates.Version(ctx, id, v.A)
		if err != nil {
			return notFound(err)
		}
		b, err := h.Templates.Version(ctx, id, v.B)
		if err != nil {
			return notFound(err)
		}
		v.Same = v.A == v.B
		v.Diff, v.Unchanged = buildDiffView(ctx, a.Files, b.Files, v.Split)
	}
	s := h.shell(c, i18n.T(ctx, "templates.diff.title", i18n.Args{"name": info.Name}), "/templates")
	s.PageKeys = "templates.hints.template"
	return web.Render(c, http.StatusOK, diffTemplatePage(s, v))
}

// ---- import -----------------------------------------------------------------

type importView struct {
	Targets                                         []templates.Summary
	Source, Into, Name, Slug, URL, Ref, Path, Error string
	Confirm                                         bool
	Errs                                            map[string]string
}

func (h *handler) renderImport(c *echo.Context, status int, v importView) error {
	ctx := c.Request().Context()
	all, err := h.Templates.List(ctx, false)
	if err != nil {
		return err
	}
	v.Targets, v.Source, v.Into = all, cmp.Or(v.Source, "zip"), cmp.Or(v.Into, "new")
	return web.Render(c, status, importPage(h.shell(c, i18n.T(ctx, "templates.import.title"), "/templates"), v))
}

var importErrs = []struct {
	err error
	key string
}{
	{templates.ErrNotZip, "templates.err.not_zip"}, {templates.ErrManifestNotFound, "templates.err.no_manifest"},
	{templates.ErrUnsafePath, "templates.err.unsafe"}, {templates.ErrTooLarge, "templates.err.zip_large"},
	{templates.ErrTooManyFiles, "templates.err.too_many"}, {templates.ErrGitURL, "templates.err.git_url"},
	{templates.ErrGitRefNotFound, "templates.err.git_ref"}, {templates.ErrGitPathNotFound, "templates.err.git_path"},
	{templates.ErrGitTooLarge, "templates.err.git_large"},
}

func importErrKey(err error) string {
	for _, m := range importErrs {
		if errors.Is(err, m.err) {
			return m.key
		}
	}
	return ""
}

func (h *handler) importDo(c *echo.Context) error {
	ctx, req := c.Request().Context(), c.Request()
	if err := req.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return h.renderImport(c, http.StatusRequestEntityTooLarge, importView{Error: i18n.T(ctx, "templates.err.too_large")})
	}
	v := importView{
		Source: req.PostFormValue("source"), Into: req.PostFormValue("into"),
		Name: strings.TrimSpace(req.PostFormValue("name")), Slug: strings.TrimSpace(req.PostFormValue("slug")),
		URL: strings.TrimSpace(req.PostFormValue("url")), Ref: strings.TrimSpace(req.PostFormValue("ref")),
		Path: strings.TrimSpace(req.PostFormValue("path")), Confirm: req.PostFormValue("confirm") == "1",
	}
	failMsg := func(status int, field, msg string) error {
		if field != "" {
			v.Errs = map[string]string{field: msg}
		} else {
			v.Error = msg
		}
		return h.renderImport(c, status, v)
	}
	var intoID int64
	if v.Into != "" && v.Into != "new" {
		id, err := strconv.ParseInt(v.Into, 10, 64)
		if err != nil {
			return echo.ErrBadRequest
		}
		info, err := h.Templates.Get(ctx, id)
		if err != nil {
			return notFound(err)
		}
		if intoID = id; info.HasDraft && !v.Confirm {
			return failMsg(http.StatusConflict, "", i18n.T(ctx, "templates.import.confirm_needed", i18n.Args{"name": info.Name}))
		}
	}
	var files map[string][]byte
	var src templates.Source
	if v.Source == "git" {
		if v.URL == "" {
			return failMsg(http.StatusUnprocessableEntity, "url", i18n.T(ctx, "templates.err.git_url"))
		}
		f, commit, err := h.Templates.FetchGit(ctx, templates.GitSource{URL: v.URL, Ref: v.Ref, Path: v.Path})
		if err != nil {
			if k := importErrKey(err); k != "" {
				return failMsg(http.StatusUnprocessableEntity, "url", i18n.T(ctx, k))
			}
			return failMsg(http.StatusBadGateway, "url", i18n.T(ctx, "templates.err.git_fetch")+" "+err.Error())
		}
		files, src = f, templates.Source{Kind: "git", URL: v.URL, Ref: v.Ref, Commit: commit, Path: strings.Trim(v.Path, "/")}
	} else {
		v.Source = "zip"
		f, hdr, err := req.FormFile("zip")
		if err != nil {
			return failMsg(http.StatusUnprocessableEntity, "zip", i18n.T(ctx, "templates.err.no_file"))
		}
		defer func() { _ = f.Close() }()
		if files, err = templates.ReadZip(f, hdr.Size); err != nil {
			return failMsg(http.StatusUnprocessableEntity, "zip", i18n.T(ctx, importErrKey(err)))
		}
		src = templates.Source{Kind: "zip", Name: hdr.Filename}
	}
	target := templates.ImportTarget{TemplateID: intoID}
	if intoID == 0 {
		target.Name = cmp.Or(v.Name, templates.ManifestName(files))
		target.Slug = cmp.Or(v.Slug, templates.Slugify(target.Name))
		v.Name, v.Slug = target.Name, target.Slug
	}
	id, err := h.Templates.Import(ctx, target, files, src, web.ActorOf(c))
	if err == nil {
		return web.Redirect(c, actionHref(id, "/edit"))
	}
	if errs, ok := h.slugOrFieldErrs(c, err); ok {
		v.Errs = errs
		return h.renderImport(c, http.StatusUnprocessableEntity, v)
	}
	if k := importErrKey(err); k != "" {
		return failMsg(http.StatusUnprocessableEntity, "", i18n.T(ctx, k))
	}
	return notFound(err)
}
