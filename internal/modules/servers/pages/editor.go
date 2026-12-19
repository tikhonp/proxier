package pages

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/agent"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type edFile struct {
	Path, Text, B64 string
	Binary          bool
	Size            int
}

type editorView struct {
	T                       templates.Info
	Files                   []edFile
	Rows                    []ui.TreeRow
	Active, Error, Message  string
	Revision, BasedOn, Next int
	UpdatedAt               db.Time
	Source                  templates.Source
	Saved, Stale            bool
	Servers                 []store.ServerRef
	Agent                   *ui.AgentBandView
}

func newEditorFiles(files map[string][]byte) ([]edFile, []ui.TreeRow) {
	paths := sortedPaths(files)
	out := make([]edFile, 0, len(paths))
	for _, p := range paths {
		b := files[p]
		f := edFile{Path: p, Size: len(b), Binary: isBinary(b)}
		if f.Binary {
			f.B64 = base64.StdEncoding.EncodeToString(b)
		} else {
			f.Text = string(b)
		}
		out = append(out, f)
	}
	return out, ui.TreeRows(paths)
}

type posted struct {
	Files    map[string][]byte
	Revision int
	Active   string
}

func readPosted(c *echo.Context) (posted, string) {
	req := c.Request()
	if err := req.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return posted{}, "templates.err.too_large"
	}
	p := posted{Files: map[string][]byte{}, Active: req.PostFormValue("active")}
	p.Revision, _ = strconv.Atoi(req.PostFormValue("revision"))
	for k, vs := range req.PostForm {
		if len(vs) == 0 || !strings.HasSuffix(k, "]") {
			continue
		}
		var name string
		var content []byte
		if n, ok := strings.CutPrefix(k, "file["); ok {
			name, content = n[:len(n)-1], []byte(strings.ReplaceAll(vs[0], "\r\n", "\n"))
		} else if n, ok := strings.CutPrefix(k, "bin["); ok {
			b, err := base64.StdEncoding.DecodeString(vs[0])
			if err != nil {
				return posted{}, "templates.err.bad_file"
			}
			name, content = n[:len(n)-1], b
		} else {
			continue
		}
		if !templates.ValidPath(name) || p.Files[name] != nil {
			return posted{}, "templates.err.bad_path"
		}
		p.Files[name] = content
	}
	if len(p.Files) > templates.MaxImportFiles {
		return posted{}, "templates.err.too_many"
	}
	return p, ""
}

func (h *handler) renderEditor(c *echo.Context, status int, id int64, files map[string][]byte, v editorView) error {
	ctx := c.Request().Context()
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return notFound(err)
	}
	v.T, v.Next = info, info.Latest+1
	if v.Servers, err = store.ActiveServersOf(ctx, h.Store.DB.R, id); err != nil {
		return err
	}
	if v.Agent, err = h.agentBand(c, id); err != nil {
		return err
	}
	v.Files, v.Rows = newEditorFiles(files)
	if _, ok := files[v.Active]; !ok {
		v.Active = manifest.Name
		if _, ok := files[v.Active]; !ok {
			v.Active = firstFile(v.Rows)
		}
	}
	s := h.shell(c, info.Name, "/templates")
	s.Scripts, s.PageKeys, s.Keys = []string{"js/editor.bundle.js"}, "templates.hints.editor", append(s.Keys, ui.CodeKeys)
	return web.Render(c, status, editorPage(s, v))
}

func (h *handler) editor(c *echo.Context, id int64) error {
	d, err := h.Templates.EditDraft(c.Request().Context(), id, web.ActorOf(c))
	if err != nil {
		return notFound(err)
	}
	return h.renderEditor(c, http.StatusOK, id, d.Files, editorView{
		Active: c.QueryParam("file"), Revision: d.Revision, BasedOn: d.BasedOn, UpdatedAt: d.UpdatedAt, Source: d.Source, Saved: c.QueryParam("saved") == "1",
	})
}

func redirectGone(c *echo.Context, id int64, err error) error {
	if errors.Is(err, templates.ErrNoDraft) {
		return web.Redirect(c, tplHref(id))
	}
	return notFound(err)
}

func (h *handler) draftSave(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	p, bad := readPosted(c)
	if bad != "" {
		d, err := h.Templates.Draft(ctx, id)
		if err != nil {
			return redirectGone(c, id, err)
		}
		return h.renderEditor(c, http.StatusUnprocessableEntity, id, d.Files, editorView{
			Revision: d.Revision, BasedOn: d.BasedOn, UpdatedAt: d.UpdatedAt, Source: d.Source, Error: i18n.T(ctx, bad),
		})
	}
	if _, err := h.Templates.SaveDraft(ctx, id, p.Revision, p.Files, templates.ByMember, web.ActorOf(c)); errors.Is(err, templates.ErrDraftChanged) {
		d, derr := h.Templates.Draft(ctx, id)
		if derr != nil {
			return redirectGone(c, id, derr)
		}
		return h.renderEditor(c, http.StatusConflict, id, p.Files, editorView{
			Active: p.Active, Revision: p.Revision, BasedOn: d.BasedOn, UpdatedAt: d.UpdatedAt, Source: d.Source, Stale: true,
		})
	} else if err != nil {
		return redirectGone(c, id, err)
	}
	if c.FormValue("next") == "publish" {
		return web.Redirect(c, actionHref(id, "/publish"))
	}
	return web.Redirect(c, actionHref(id, "/edit?saved=1&file="+url.QueryEscape(p.Active)))
}

// ---- fragments (htmx) -------------------------------------------------------

type reportView struct {
	Findings              []finding.Finding
	Errors, Warnings, Rev int
}

func (h *handler) draftValidate(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	p, bad := readPosted(c)
	if bad != "" {
		return web.Render(c, http.StatusOK, messageFragment(i18n.T(ctx, bad)))
	}
	rev, err := h.Templates.SaveDraft(ctx, id, p.Revision, p.Files, templates.ByMember, web.ActorOf(c))
	if errors.Is(err, templates.ErrDraftChanged) {
		return web.Render(c, http.StatusOK, staleFragment())
	}
	if err != nil {
		return notFound(err)
	}
	report, err := h.Templates.ValidateDraft(ctx, id, templates.ByMember, web.ActorOf(c))
	if err != nil {
		return notFound(err)
	}
	fs := append([]finding.Finding(nil), report.Findings...)
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Severity == finding.Error && fs[j].Severity != finding.Error })
	return web.Render(c, http.StatusOK, reportFragment(reportView{fs, len(report.Errors()), len(report.Warnings()), rev}))
}

type previewFile struct {
	Path, Mode string
	Lines      []ui.CodeLine
}

type previewView struct {
	Server, IP      string
	ForReal, Reveal bool
	TemplateID      int64
	Files           []previewFile
	Findings        []finding.Finding
}

func (h *handler) draftPreview(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	p, bad := readPosted(c)
	if bad != "" {
		return web.Render(c, http.StatusOK, messageFragment(i18n.T(ctx, bad)))
	}
	var pv templates.Preview
	var err error
	v := previewView{TemplateID: id}
	if raw := c.FormValue("server"); raw != "" {
		serverID, perr := strconv.ParseInt(raw, 10, 64)
		srv, serr := store.GetServer(ctx, h.Store.DB.R, serverID)
		if perr != nil || serr != nil || srv.State != "active" || srv.TemplateID != id {
			return web.Render(c, http.StatusOK, messageFragment(i18n.T(ctx, "templates.preview.no_server")))
		}
		v.ForReal, v.Reveal = true, c.FormValue("reveal") == "1"
		build, berr := h.Provision.PreviewContext(ctx, srv.ID, v.Reveal)
		if berr != nil {
			return berr
		}
		if pv, err = h.Templates.PreviewFor(ctx, id, p.Files, build); err != nil {
			return notFound(err)
		}
		web.NoStore(c)
	} else if pv, err = h.Templates.PreviewFiles(ctx, id, p.Files); err != nil {
		return notFound(err)
	}
	v.Server, v.IP, v.Findings = pv.Server.Name, pv.Server.IP, pv.Findings
	for _, f := range pv.Files {
		var lines []ui.CodeLine
		if !isBinary(f.Content) {
			lines = ui.Highlight(f.Path, f.Content)
		}
		v.Files = append(v.Files, previewFile{f.Path, strconv.FormatUint(uint64(f.Mode.Perm()), 8), lines})
	}
	return web.Render(c, http.StatusOK, previewFragment(v))
}

func (h *handler) draftUpload(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	p, bad := readPosted(c)
	msg := ""
	if bad != "" {
		msg = i18n.T(ctx, bad)
	} else if f, hdr, ferr := c.Request().FormFile("upload"); ferr != nil {
		msg = i18n.T(ctx, "templates.err.no_file")
	} else {
		defer func() { _ = f.Close() }()
		p.Active, msg = addUpload(ctx, p, f, hdr.Filename, hdr.Size, c.Request().FormValue("dir"))
	}
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return notFound(err)
	}
	v := editorView{T: info, Active: p.Active, Revision: p.Revision, Message: msg}
	v.Files, v.Rows = newEditorFiles(p.Files)
	if _, ok := p.Files[v.Active]; !ok {
		v.Active = manifest.Name
	}
	return web.Render(c, http.StatusOK, editorFilesResponse(v))
}

func addUpload(ctx context.Context, p posted, f multipart.File, name string, size int64, dir string) (string, string) {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	if strings.HasSuffix(strings.ToLower(name), ".zip") {
		files, err := templates.ReadZip(f, size)
		if err != nil {
			return p.Active, i18n.T(ctx, importErrKey(err))
		}
		if len(p.Files)+len(files) > templates.MaxImportFiles {
			return p.Active, i18n.T(ctx, "templates.err.too_many")
		}
		for k, v := range files {
			p.Files[k] = v
		}
		return manifest.Name, ""
	}
	body, err := io.ReadAll(f)
	if err != nil {
		return p.Active, i18n.T(ctx, "templates.err.bad_file")
	}
	full := pick(strings.Trim(dir, "/") != "", strings.Trim(dir, "/")+"/"+name, name)
	if !templates.ValidPath(full) {
		return p.Active, i18n.T(ctx, "templates.err.bad_path")
	}
	if _, exists := p.Files[full]; !exists && len(p.Files) >= templates.MaxImportFiles {
		return p.Active, i18n.T(ctx, "templates.err.too_many")
	}
	p.Files[full] = body
	return full, ""
}

func (h *handler) draftDiscard(c *echo.Context, id int64) error {
	if err := h.Templates.DiscardDraft(c.Request().Context(), id, web.ActorOf(c)); err != nil && !errors.Is(err, templates.ErrNoDraft) {
		return notFound(err)
	}
	return web.Redirect(c, actionHref(id, "?saved=discarded"))
}

// ---- publish ----------------------------------------------------------------

type publishView struct {
	T                          templates.Info
	Report                     finding.Report
	Revision, Number, Existing int
	Notes                      string
	Stale                      bool
}

func (h *handler) renderPublish(c *echo.Context, status int, id int64, v publishView) error {
	ctx := c.Request().Context()
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return notFound(err)
	}
	v.T, v.Number, v.Existing = info, info.Latest+1, info.Servers
	return web.Render(c, status, publishPage(h.shell(c, i18n.T(ctx, "templates.publish.title", i18n.Args{"n": v.Number}), "/templates"), v))
}

func (h *handler) publishPage(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	d, err := h.Templates.Draft(ctx, id)
	if err != nil {
		return redirectGone(c, id, err)
	}
	report, err := h.Templates.Report(ctx, id)
	if err != nil {
		return notFound(err)
	}
	return h.renderPublish(c, http.StatusOK, id, publishView{Report: report, Revision: d.Revision})
}

func (h *handler) publishDo(c *echo.Context, id int64) error {
	rev, notes := int(web.FormID(c, "revision")), strings.TrimSpace(c.FormValue("notes"))
	n, err := h.Templates.Publish(c.Request().Context(), id, rev, notes, c.FormValue("confirm_warnings") == "1", web.ActorOf(c))
	var ve *templates.ValidationError
	var we *templates.WarningsError
	if err == nil {
		return web.Redirect(c, actionHref(id, "?saved=published&v="+itoa(n)))
	}
	if errors.As(err, &ve) {
		return h.renderPublish(c, http.StatusUnprocessableEntity, id, publishView{Report: ve.Report, Revision: rev, Notes: notes})
	}
	if errors.As(err, &we) {
		return h.renderPublish(c, http.StatusUnprocessableEntity, id, publishView{Report: we.Report, Revision: rev, Notes: notes})
	}
	if errors.Is(err, templates.ErrDraftChanged) {
		return h.renderPublish(c, http.StatusConflict, id, publishView{Revision: rev, Notes: notes, Stale: true})
	}
	return redirectGone(c, id, err)
}

// ---- agent hand-off ---------------------------------------------------------

type agentCtxView struct {
	Servers      []store.ServerRef
	Failed       []agent.FailedJob
	Report, Diff bool
	Job          int64
	Picked       map[int64]bool
}

func (h *handler) agentBand(c *echo.Context, templateID int64) (*ui.AgentBandView, error) {
	sess, err := h.Agent.Current(c.Request().Context(), templateID)
	if err != nil {
		return nil, pick(errors.Is(err, store.ErrNotFound), error(nil), err)
	}
	ctx := c.Request().Context()
	return &ui.AgentBandView{
		ID: sess.ID, Agent: sess.Agent, Problem: agentapi.FirstLine(sess.Problem, 120),
		CountsText:    i18n.T(ctx, "agent.band.counts", i18n.Args{"saves": sess.Saves, "validations": sess.Validations}),
		ActivityHref:  "/activity?module=servers&actor=agent:" + i64(sess.ID),
		ChangesAction: "tpl.agent_changes", RevokeAction: "tpl.agent_revoke",
		RevokeHref: actionHref(templateID, "/agent/"+i64(sess.ID)+"/revoke"),
		RevokeBody: i18n.T(ctx, "agent.revoke.body"), ExpiresAt: sess.ExpiresAt.Time, CanRevoke: true,
	}, nil
}

func (h *handler) renderAgentForm(c *echo.Context, status int, id int64, form ui.AgentFormView, ac agentCtxView) error {
	ctx := c.Request().Context()
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return notFound(err)
	}
	d, err := h.Templates.Draft(ctx, id)
	if err != nil {
		return redirectGone(c, id, err)
	}
	if ac.Servers, err = store.ActiveServersOf(ctx, h.Store.DB.R, id); err != nil {
		return err
	}
	if ac.Failed, err = h.Agent.FailedJobs(ctx, id); err != nil {
		return err
	}
	t := func(k string) string { return i18n.T(ctx, k) }
	based := pick(d.BasedOn > 0, i18n.T(ctx, "agent.based_on", i18n.Args{"v": d.BasedOn}), t("agent.no_base"))
	form.Crumbs, form.Title = tplCrumbs(ctx, id, info.Name, t("agent.handoff.short")), t("agent.title")
	form.Subtitle = info.Name + " · " + based + " · " + t("agent.for_whom")
	form.Action, form.FormID, form.ProblemHelp = actionHref(id, "/agent"), agentapi.NewFormID(), t("agent.problem.help")
	form.Can = []string{t("agent.can.1"), t("agent.can.2"), t("agent.can.3"), t("agent.can.4")}
	form.Cant = []string{t("agent.cant.1"), t("agent.cant.2"), t("agent.cant.3"), t("agent.cant.4")}
	form.SubmitAction, form.CancelHref = "tpl.agent_create", tplHref(id)
	return web.Render(c, status, tplAgentFormPage(h.shell(c, form.Title, "/templates"), form, ac))
}

func (h *handler) agentForm(c *echo.Context, id int64) error {
	return h.renderAgentForm(c, http.StatusOK, id, ui.AgentFormView{Agent: "claude-code", For: "120"}, agentCtxView{Report: true, Diff: true})
}

var agentErrs = []struct {
	err error
	key string
}{
	{agent.ErrNoProblem, "agent.err.problem"}, {agent.ErrBadAgent, "agent.err.agent"},
	{agent.ErrBadJob, "agent.err.job"}, {agent.ErrBadServer, "agent.err.server"},
}

func (h *handler) agentOpen(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	info, err := h.Templates.Get(ctx, id)
	if err != nil {
		return notFound(err)
	}
	res := ui.AgentResultView{
		Crumbs: tplCrumbs(ctx, id, info.Name, i18n.T(ctx, "agent.handoff.short")),
		Title:  i18n.T(ctx, "agent.title"), AgainHref: actionHref(id, "/agent"), AgainAction: "tpl.agent_again",
	}
	if fid := c.FormValue("form_id"); fid != "" && !h.forms.Take(fid) {
		res.Repeated = true
		return web.Render(c, http.StatusOK, ui.AgentResultPage(h.shell(c, res.Title, "/templates"), res))
	}
	form, sids := ui.AgentFormView{Problem: c.FormValue("problem"), Agent: c.FormValue("agent"), For: c.FormValue("for")}, web.FormIDs(c, "server")
	ac := agentCtxView{Report: c.FormValue("report") == "1", Diff: c.FormValue("diff") == "1", Job: web.FormID(c, "job"), Picked: make(map[int64]bool, len(sids))}
	for _, sid := range sids {
		ac.Picked[sid] = true
	}
	opened, err := h.Agent.OpenSession(ctx, agent.Open{
		TemplateID: id, Problem: form.Problem, Agent: form.Agent, For: agentapi.FormDuration(form.For),
		IncludeReport: ac.Report, IncludeDiff: ac.Diff, JobID: ac.Job, ServerIDs: sids,
	}, web.ActorOf(c))
	if err != nil {
		if errors.Is(err, agent.ErrNoDraft) {
			return redirectGone(c, id, err)
		}
		key := agentapi.FormErrorKey(err)
		for _, m := range agentErrs {
			if key == "" && errors.Is(err, m.err) {
				key = m.key
			}
		}
		if key == "" {
			return notFound(err)
		}
		form.Error = i18n.T(ctx, key)
		return h.renderAgentForm(c, http.StatusUnprocessableEntity, id, form, ac)
	}
	web.NoStore(c)
	res.Masked, res.Prompt, res.Size = agentapi.Mask(opened.Prompt, opened.Token), opened.Prompt, agentapi.PromptSize(opened.Prompt)
	res.ExpiresKey, res.RevokeKey, res.CopyAction, res.ExpiresAt = "agent.secret.expires", "agent.secret.revoke", "tpl.agent_copy", opened.ExpiresAt
	res.Links = []ui.AgentResultLink{
		{Href: actionHref(id, "/edit"), Label: i18n.T(ctx, "agent.to_editor"), Action: "tpl.agent_to_editor"},
		{Href: tplHref(id), Label: i18n.T(ctx, "agent.to_template")},
	}
	return web.Render(c, http.StatusOK, ui.AgentResultPage(h.shell(c, res.Title, "/templates"), res))
}

func (h *handler) agentRevoke(c *echo.Context, id int64) error {
	sid, err := web.ParamID(c, "sid")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if sess, err := h.Agent.ByID(ctx, h.Store.DB.R, sid); err != nil || sess.TargetID != id {
		return echo.ErrNotFound
	}
	if err := h.Agent.Revoke(ctx, sid, web.ActorOf(c)); err != nil && !errors.Is(err, agent.ErrNotOpen) {
		return notFound(err)
	}
	return web.Redirect(c, actionHref(id, "?saved=revoked"))
}

func (h *handler) draftRevision(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	d, err := h.Templates.Draft(ctx, id)
	if err != nil {
		return web.Render(c, http.StatusOK, templ.NopComponent)
	}
	_, serr := h.Agent.Current(ctx, id)
	if serr != nil && !errors.Is(serr, store.ErrNotFound) {
		return serr
	}
	stale := ui.DraftStaleBand(i18n.T(ctx, "templates.stale.title"), i18n.T(ctx, "templates.stale.body"),
		actionHref(id, "/edit"), "", i18n.T(ctx, "templates.stale.reload"), i18n.T(ctx, "templates.stale.copy"), true)
	return web.Render(c, http.StatusOK, agentapi.PollResponse(d.Revision, web.QueryInt(c, "revision"), serr == nil, ui.DraftPoller(actionHref(id, "/draft/revision")), stale))
}
