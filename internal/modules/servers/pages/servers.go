package pages

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// ---- new server -------------------------------------------------------------

type paramField struct {
	Name, Label, Type, Help string
	Required, Secret        bool
	Options                 []string
	Value, Err              string
}

func (p paramField) inputType() string {
	return pick(p.Secret, "password", pick(p.Type == "email", "email", "text"))
}
func (p paramField) inputMode() string { return pick(p.Type == "int", "numeric", "text") }

type newView struct {
	IP, Port, Notes, SSHIP, Hostname string
	Access, SSHUser, Setup           string
	SkipDNS, NoTemplates             bool
	Addresses                        []provision.FormAddress
	Errs                             map[string]string
	Country, Auto, Hint, CreateLabel string
	Countries                        []string
	TemplateID                       int64
	Version                          int
	Templates, Versions              []ui.FilterOption
	Params                           []paramField
	ParamsFor                        string
	Sum                              provision.Summary
	SumErrors                        []string
}

func (v newView) hasAddresses() bool {
	for _, a := range v.Addresses {
		if strings.TrimSpace(a.IP) != "" || strings.TrimSpace(a.Hostname) != "" {
			return true
		}
	}
	for k := range v.Errs {
		if strings.HasPrefix(k, "addr_") {
			return true
		}
	}
	return false
}

func formOf(c *echo.Context) provision.Form {
	f := provision.Form{
		IP: c.FormValue("ip"), SSHIP: c.FormValue("ssh_ip"), RootPassword: c.FormValue("root_password"),
		SSHPort: int(web.FormID(c, "ssh_port")), AccessMode: c.FormValue("access"), SSHUser: c.FormValue("ssh_user"),
		Setup: c.FormValue("setup"), Country: cmp.Or(country.Parse(c.FormValue("country")), strings.TrimSpace(c.FormValue("country"))),
		TemplateID: web.FormID(c, "template"), Version: int(web.FormID(c, "version")),
		Notes: c.FormValue("notes"), Hostname: c.FormValue("hostname"), Params: web.FormPrefixed(c, "param."),
		CheckDNS: c.FormValue("check_dns") == "1", SkipDNS: c.FormValue("skip_dns") == "1",
	}
	if vals, err := c.FormValues(); err == nil {
		ips, hosts := vals["add_ip"], vals["add_host"]
		for i := range max(len(ips), len(hosts)) {
			var row provision.FormAddress
			if i < len(ips) {
				row.IP = ips[i]
			}
			if i < len(hosts) {
				row.Hostname = hosts[i]
			}
			f.Addresses = append(f.Addresses, row)
		}
	}
	return f
}

func (h *handler) newViewOf(ctx context.Context, f *provision.Form, auto string) (newView, error) {
	lang := string(i18n.From(ctx).Lang)
	if f.AccessMode == "" || f.Setup == "" {
		acc, set := h.Provision.Defaults(ctx)
		f.AccessMode, f.Setup = cmp.Or(f.AccessMode, acc), cmp.Or(f.Setup, set)
	}
	f.SSHUser = cmp.Or(f.SSHUser, "root")
	v := newView{
		IP: f.IP, Notes: f.Notes, Hostname: f.Hostname, Auto: auto, Version: f.Version,
		TemplateID: f.TemplateID, SkipDNS: f.SkipDNS, Access: f.AccessMode, Setup: f.Setup,
		SSHUser: f.SSHUser, SSHIP: f.SSHIP, Addresses: f.Addresses,
		Country: pick(country.Valid(f.Country), country.Label(f.Country, lang), f.Country),
		Port:    pick(f.SSHPort != 0, itoa(f.SSHPort), ""),
	}
	if len(v.Addresses) == 0 {
		v.Addresses = []provision.FormAddress{{}}
	}
	for _, e := range country.List(lang) {
		v.Countries = append(v.Countries, country.Label(e.Code, lang))
	}
	tpls, err := h.Templates.List(ctx, false)
	if err != nil {
		return v, err
	}
	for _, t := range tpls {
		if t.DefaultVersion == 0 {
			continue
		}
		if v.TemplateID == 0 {
			v.TemplateID = t.ID
		}
		v.Templates = append(v.Templates, ui.FilterOption{Value: i64(t.ID), Label: t.Name})
	}
	if len(v.Templates) == 0 {
		v.NoTemplates = true
		return v, nil
	}
	vers, err := h.Templates.Versions(ctx, v.TemplateID)
	if err != nil {
		return v, err
	}
	known, defVer := false, 0
	for _, ver := range vers {
		if ver.Number == v.Version {
			known = true
		}
		if ver.Default {
			defVer = ver.Number
		}
	}
	if !known {
		v.Version = defVer
	}
	f.TemplateID, f.Version = v.TemplateID, v.Version
	v.Versions, v.ParamsFor = versionOptions(ctx, vers, 0), i64(v.TemplateID)+":"+itoa(v.Version)
	if m, err := h.loadManifest(ctx, v.TemplateID, v.Version); err == nil && m != nil {
		for _, p := range m.Parameters {
			pf := paramFieldFrom("param."+p.Key, p)
			if !p.Secret {
				pf.Value = f.Params[p.Key]
				if pf.Value == "" && p.Default != nil && len(f.Params) == 0 {
					pf.Value = *p.Default
				}
			}
			v.Params = append(v.Params, pf)
		}
	}
	return v, nil
}

func (h *handler) setSummary(ctx context.Context, v *newView, sum provision.Summary) {
	v.Sum, v.CreateLabel = sum, pick(sum.Name != "", i18n.T(ctx, "servers.new.create_named", i18n.Args{"name": sum.Name}), i18n.T(ctx, "servers.new.create"))
	keys := make([]string, 0, len(sum.Errors))
	for k := range sum.Errors {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	v.SumErrors = nil
	for _, k := range keys {
		m := sum.Errors[k]
		if !strings.HasSuffix(m.Key, "_required") && m.Key != "servers.err.no_version" && m.Key != "servers.err.country_unknown" {
			v.SumErrors = append(v.SumErrors, i18n.T(ctx, m.Key, m.Args))
		}
	}
}

func (h *handler) renderNewServer(c *echo.Context, status int, f *provision.Form, auto string, errs map[string]string) error {
	ctx := c.Request().Context()
	v, err := h.newViewOf(ctx, f, auto)
	if err != nil {
		return err
	}
	v.Errs = errs
	if !v.NoTemplates {
		h.setSummary(ctx, &v, h.Provision.Summarize(ctx, *f, false))
	} else {
		v.CreateLabel = i18n.T(ctx, "servers.new.create")
	}
	return web.Render(c, status, newServerPage(h.shell(c, i18n.T(ctx, "servers.new.title"), "/servers"), v))
}

func (h *handler) newServer(c *echo.Context) error {
	f := provision.Form{TemplateID: web.QueryID(c, "template"), Params: map[string]string{}}
	return h.renderNewServer(c, http.StatusOK, &f, "", nil)
}

func (h *handler) newSummary(c *echo.Context) error {
	ctx, f := c.Request().Context(), formOf(c)
	f.RootPassword = ""
	text, auto := strings.TrimSpace(c.FormValue("country")), country.Parse(c.FormValue("country_auto"))
	untouched := text == "" && auto == "" || text != "" && auto != "" && f.Country == auto
	if prev, _, ok := strings.Cut(c.FormValue("params_for"), ":"); ok && prev != i64(f.TemplateID) {
		f.Version, f.Params = 0, map[string]string{}
	}
	v, err := h.newViewOf(ctx, &f, auto)
	if err != nil {
		return err
	}
	sum, swap := h.Provision.Summarize(ctx, f, untouched), false
	if untouched && sum.Suggested != "" && sum.Suggested != auto {
		f.Country, auto, swap = sum.Suggested, sum.Suggested, true
		v.Auto, v.Country = auto, country.Label(auto, string(i18n.From(ctx).Lang))
		sum = h.Provision.Summarize(ctx, f, false)
	}
	if !country.Valid(f.Country) {
		v.Country = c.FormValue("country")
	}
	if untouched && auto != "" {
		v.Hint = i18n.T(ctx, "servers.new.suggested", i18n.Args{"country": auto})
	}
	h.setSummary(ctx, &v, sum)
	return web.Render(c, http.StatusOK, summaryFragment(v, c.FormValue("params_for") != v.ParamsFor, swap))
}

func (h *handler) createServer(c *echo.Context) error {
	ctx, f := c.Request().Context(), formOf(c)
	id, err := h.Provision.Create(ctx, f, web.ActorOf(c))
	var fe provision.FieldErrors
	if errors.As(err, &fe) {
		return h.renderNewServer(c, http.StatusUnprocessableEntity, &f, country.Parse(c.FormValue("country_auto")), translateMsgs(ctx, fe))
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, serverHref(id))
}

// ---- server overview --------------------------------------------------------

type endpointView struct {
	Key, Display, Type, Address, URIHref, QRHref string
}

type jobSide struct {
	ID          int64
	State, Href string
	Steps       []ui.JobStep
	Lines       []ui.LogLine
	Stream      string
	Reload      bool
}

type rollbackBand struct{ Kind, Error, JobHref string }

type serverView struct {
	S                                             store.Server
	Flag, Kind, Word, Reason, Usage, Err          string
	Created, Active, RetiredOn                    string
	Job, Change, RetireJob                        *jobSide
	Endpoints                                     []endpointView
	Events                                        []ui.EventLine
	CanRetry, CanActivateAnyway, CanCancel, Saved bool
	Retiring, Retired, RetireFailed               bool
	RetireStep, RetireErr                         string
	Actions                                       []ui.Action
	Rollback                                      *rollbackBand
	UpdateTo                                      int
	Previous                                      []store.PreviousIP
	Addresses                                     []store.Address
}

func (h *handler) serverPage(c *echo.Context, s store.Server) error {
	v, err := h.buildServer(c.Request().Context(), s, web.QueryID(c, "job"))
	if err != nil {
		return err
	}
	v.Saved = c.QueryParam("saved") == "notes"
	return h.renderServer(c, http.StatusOK, v)
}

func (h *handler) renderServer(c *echo.Context, status int, v serverView) error {
	return web.Render(c, status, serverOverviewPage(h.shell(c, v.S.Name+" · "+i18n.T(c.Request().Context(), "servers.title"), "/servers"), v))
}

func (h *handler) headView(ctx context.Context, s store.Server) serverView {
	loc := i18n.From(ctx)
	v := serverView{S: s, Flag: country.Flag(s.Country), Usage: "—", Created: loc.Time(s.CreatedAt.Time), Reason: reasonText(ctx, s.HealthReason), Retiring: s.Retiring(), Retired: s.State == "retired"}
	v.Kind, v.Word = stateKind(ctx, s)
	if !s.ActivatedAt.IsZero() {
		v.Active = loc.Time(s.ActivatedAt.Time)
	}
	if v.Retired && !s.RetiredAt.IsZero() {
		v.RetiredOn = loc.Time(s.RetiredAt.Time)
	}
	live := !v.Retiring && !v.Retired
	v.CanRetry, v.CanActivateAnyway, v.CanCancel = s.State == "failed" && live, s.State == "failed" && s.FailedStep == provision.StepSmokeTest && live, s.State == "provisioning" && s.ProvisionJobID.Valid && live
	return v
}

func (h *handler) buildServer(ctx context.Context, s store.Server, jobParam int64) (serverView, error) {
	v := h.headView(ctx, s)
	if subs, links, ok, err := h.usage(ctx, s.ID); ok && err == nil {
		v.Usage = pick(len(subs) == 0, i18n.T(ctx, "servers.usage.none"), i18n.T(ctx, "servers.usage", i18n.Args{"subs": strings.Join(subs, ", "), "links": links}))
	}
	if v.Retiring && h.Jobs != nil {
		job, j, err := h.jobSide(ctx, s.RetireJobID.Int64)
		if err != nil {
			return v, err
		}
		v.RetireJob = job
		if j.State == jobs.Failed || j.State == jobs.Cancelled {
			v.RetireFailed, v.RetireErr = true, pick(j.State == jobs.Cancelled, i18n.T(ctx, "servers.retire.cancelled"), j.Error)
			if j.ErrorStep != "" {
				v.RetireStep = i18n.T(ctx, "job.servers.retire.step."+j.ErrorStep)
			}
		}
	} else if (s.State == "provisioning" || s.State == "failed") && s.ProvisionJobID.Valid && h.Jobs != nil && !v.Retired {
		var err error
		if v.Job, _, err = h.jobSide(ctx, s.ProvisionJobID.Int64); err != nil {
			return v, err
		}
	}
	if err := h.changeView(ctx, s, jobParam, &v); err != nil {
		return v, err
	}
	var err error
	if v.Addresses, err = h.Deploy.Addresses(ctx, s.ID); err != nil {
		return v, err
	}
	rows, err := store.Endpoints(ctx, h.Store.DB.R, s.ID)
	if err != nil {
		return v, err
	}
	for _, r := range rows {
		base := serverHref(s.ID) + "/endpoints/" + r.Key
		v.Endpoints = append(v.Endpoints, endpointView{r.Key, r.DisplayName, r.Type, fmt.Sprintf("%s:%d", r.Host, r.Port), base + "/uri", base + "/qr"})
	}
	if v.Previous, err = store.PreviousIPs(ctx, h.Store.DB.R, s.ID); err != nil {
		return v, err
	}
	v.Events, err = web.RecentActivity(ctx, h.Store.DB.R, store.ServerSubject(s.ID), s.Name, 8, nil)
	return v, err
}

func (h *handler) jobSide(ctx context.Context, id int64) (*jobSide, jobs.Job, error) {
	j, err := h.Jobs.Job(ctx, id)
	if err != nil {
		return nil, j, err
	}
	steps, err := h.Jobs.Steps(ctx, id)
	if err != nil {
		return nil, j, err
	}
	lines, err := h.Jobs.LogTail(ctx, id, 200)
	if err != nil {
		return nil, j, err
	}
	loc, out := i18n.From(ctx), &jobSide{ID: id, State: string(j.State), Href: "/jobs/" + i64(id)}
	for _, st := range steps {
		sv := ui.JobStep{Name: i18n.T(ctx, "job."+j.Type+".step."+st.Name), State: string(st.State), Kind: ui.JobStepKind(string(st.State))}
		if !st.FinishedAt.IsZero() && !st.StartedAt.IsZero() {
			sv.Time = loc.Duration(st.FinishedAt.Sub(st.StartedAt.Time))
		}
		out.Steps = append(out.Steps, sv)
	}
	var last int64
	for _, l := range lines {
		out.Lines, last = append(out.Lines, ui.LogLine{ID: l.ID, Time: loc.Clock(l.Time.Time), Level: l.Level, Text: l.Text}), l.ID
	}
	if j.State == jobs.Queued || j.State == jobs.Running || j.State == jobs.Interrupted {
		out.Stream, out.Reload = "/jobs/"+i64(id)+"/stream?after="+i64(last), true
	}
	return out, j, nil
}

// ---- endpoints & actions ----------------------------------------------------

func (h *handler) endpointAndURI(c *echo.Context, s store.Server) (endpoint.Endpoint, string, error) {
	rows, err := store.Endpoints(c.Request().Context(), h.Store.DB.R, s.ID)
	if err != nil {
		return endpoint.Endpoint{}, "", err
	}
	for _, r := range rows {
		if r.Key == c.Param("key") {
			e, err := sealed.OpenEndpoint(h.Vault, r)
			if err != nil {
				return e, "", err
			}
			t, ok := endpoint.Lookup(e.Type)
			if !ok {
				return e, "", fmt.Errorf("unknown endpoint type %q", e.Type)
			}
			return e, t.URI(e), nil
		}
	}
	return endpoint.Endpoint{}, "", echo.ErrNotFound
}

func (h *handler) endpointURI(c *echo.Context, s store.Server) error {
	e, uri, err := h.endpointAndURI(c, s)
	if err != nil {
		return err
	}
	web.NoStore(c)
	return web.Render(c, http.StatusOK, uriRevealed(e.Key, uri, serverHref(s.ID)+"/endpoints/"+e.Key+"/qr"))
}

func (h *handler) endpointQR(c *echo.Context, s store.Server) error {
	e, uri, err := h.endpointAndURI(c, s)
	if err != nil {
		return err
	}
	web.NoStore(c)
	return web.Render(c, http.StatusOK, qrDialog(e.DisplayName, uri))
}

func (h *handler) saveNotes(c *echo.Context, s store.Server) error {
	ctx := c.Request().Context()
	err := h.Store.SetServerNotes(ctx, s.ID, strings.ReplaceAll(c.FormValue("notes"), "\r\n", "\n"), web.ActorOf(c))
	if errs, ok := storeFieldErrors(c, err); ok {
		v, berr := h.buildServer(ctx, s, 0)
		if berr != nil {
			return berr
		}
		v.S.Notes, v.Err = c.FormValue("notes"), errs["notes"]
		return h.renderServer(c, http.StatusUnprocessableEntity, v)
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, serverHref(s.ID)+"?saved=notes")
}

func (h *handler) activate(c *echo.Context, s store.Server) error {
	if err := h.Provision.ActivateAnyway(c.Request().Context(), s.ID, web.ActorOf(c)); err != nil {
		return web.StatusError(err, http.StatusConflict, provision.ErrNotAllowed)
	}
	return web.Redirect(c, serverHref(s.ID))
}

func (h *handler) cancelProvisioning(c *echo.Context, s store.Server) error {
	if s.State != "provisioning" || !s.ProvisionJobID.Valid {
		return echo.NewHTTPError(http.StatusConflict, "nothing is being provisioned")
	}
	if err := h.Jobs.Cancel(c.Request().Context(), s.ProvisionJobID.Int64, web.ActorOf(c)); err != nil && !errors.Is(err, jobs.ErrNotActive) {
		return err
	}
	return web.Redirect(c, serverHref(s.ID))
}

type retryView struct {
	S                       store.Server
	NeedsPassword, Conflict bool
	Errs                    map[string]string
}

func (h *handler) renderRetry(c *echo.Context, status int, s store.Server, errs map[string]string) error {
	v := retryView{s, provision.NeedsPassword(s), s.FailedStep == provision.StepDNS && strings.Contains(s.FailedError, "already points to"), errs}
	return web.Render(c, status, retryPage(h.shell(c, i18n.T(c.Request().Context(), "servers.retry.title", i18n.Args{"name": s.Name}), "/servers"), v))
}

func (h *handler) retryForm(c *echo.Context, s store.Server) error {
	if s.State != "failed" {
		return web.Redirect(c, serverHref(s.ID))
	}
	return h.renderRetry(c, http.StatusOK, s, nil)
}

func (h *handler) retry(c *echo.Context, s store.Server) error {
	ctx := c.Request().Context()
	_, err := h.Provision.Retry(ctx, s.ID, c.FormValue("root_password"), c.FormValue("overwrite_dns") == "1", web.ActorOf(c))
	var fe provision.FieldErrors
	if errors.As(err, &fe) {
		return h.renderRetry(c, http.StatusUnprocessableEntity, s, translateMsgs(ctx, fe))
	}
	if err != nil && !errors.Is(err, provision.ErrNotAllowed) {
		return err
	}
	return web.Redirect(c, serverHref(s.ID))
}
