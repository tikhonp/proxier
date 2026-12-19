// Package deploy changes a running server: plan/apply (redeploy, upgrade,
// parameter edits, rollback), rolling upgrades, light stack operations,
// additional addresses, and credential rotation/restore.
package deploy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/gen"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	KindRedeploy     = "redeploy"
	KindUpgrade      = "upgrade"
	KindParams       = "params"
	JobDeploy        = "servers.deploy"
	JobRestart       = "servers.restart"
	JobUpdateImages  = "servers.update_images"
	JobReboot        = "servers.reboot"
	JobRotate        = "servers.rotate"
	JobRestore       = "servers.restore"
	JobContainerLogs = "servers.container_logs"
	SubscriberName   = "servers.rollout"

	StepConnect      = "connect"
	StepPlan         = "plan"
	StepGenerated    = "generated-values"
	StepUpload       = "upload-files"
	StepRedeploy     = "redeploy"
	StepEndpoints    = "endpoints"
	StepSelfCheck    = "self-check"
	StepProxyTest    = "proxy-test"
	StepRecord       = "record"
	StepRestart      = "restart"
	StepImagesBefore = "images-before"
	StepPull         = "pull"
	StepUp           = "up"
	StepImagesAfter  = "images-after"
	StepReboot       = "reboot"
	StepWaitSSH      = "wait-ssh"
	StepLogs         = "logs"
	StepGenerate     = "generate"
	StepCommit       = "commit"
	StepClearPending = "clear-pending"

	maxFailedError    = 2000
	selfCheckAttempts = 4
	paramSecretPrefix = "param:"
)

var (
	ErrNotActive       = errors.New("deploy: the server is not active")
	ErrNothingToChange = errors.New("deploy: nothing to change")
	ErrNoRollBack      = errors.New("deploy: there is no failed deployment to roll back")
	ErrNothingToRotate = errors.New("deploy: the template has no rotatable generated value")
	ErrNotAllowed      = errors.New("deploy: not allowed in this state")
	ErrMixedTemplates  = errors.New("deploy: a rollout upgrades the servers of one template")
	ErrNothingToRoll   = errors.New("deploy: no server was chosen")
	ErrRolloutProblem  = errors.New("deploy: a server cannot be upgraded; the plan shows why")
)

type (
	FieldErrors = provision.FieldErrors
	Msg         = provision.Msg
	Target      struct {
		Kind    string
		Version int
		Params  map[string]string
		Force   bool
	}
	FileChange struct {
		Path, Change, Diff string
		ModeFrom, ModeTo   fs.FileMode
		SecretOnly         bool
		OldSize, NewSize   int
	}
	EndpointChange struct {
		Key, Change string
		URIChanged  bool
	}
	Plan struct {
		ServerID                                                 int64
		Kind, Hash                                               string
		FromVersion, ToVersion, UploadCount                      int
		Force, Empty                                             bool
		Files                                                    []FileChange
		Endpoints                                                []EndpointChange
		NewGenerated, Steps                                      []string
		ParamsAdded, ParamsRemoved, ParamsChanged, MissingParams []string
		Warnings                                                 []Msg
		Problems                                                 FieldErrors
	}
	RenderError struct{ Message string }
	CheckSetup  struct {
		Server            store.Server
		Dir, ProxyTestURL string
		Checks            []manifest.Check
		Uninstall         []manifest.Step
	}
	Secrets map[string][]string
	Masker  struct{ r *strings.Replacer }
	Seams   struct {
		ProxyTest    func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result
		ProxyOptions func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options
		RemoteEnv    func(log *jobs.Logger) remote.Env
		Attempts     int
		Gap          time.Duration
	}
	Deps struct {
		DB        *db.DB
		Events    *events.Catalog
		Vault     *vault.Vault
		Jobs      *jobs.System
		SSH       *sshx.SSH
		Settings  *settings.Store
		Store     *store.Store
		Templates *templates.Service
		Seams     func() Seams
		Log       *slog.Logger
	}
	Service struct {
		Deps
		Now                                 func() time.Time
		RebootPoll, RebootTimeout, CheckGap time.Duration
	}
	RolloutItemPlan struct {
		ServerID               int64
		Name, Skip, Problem    string
		From, To, FilesChanged int
		MissingParams          []string
	}
	current struct {
		Dep     store.Deployment
		Files   map[string]remote.File
		Secrets sealed.DeploymentSecrets
	}
	computed struct {
		Srv                                       store.Server
		Slug                                      string
		Target                                    Target
		Addrs                                     []render.Address
		Man, CurMan                               *manifest.Manifest
		Public, Secret, Gen, OldGen, curSecParams map[string]string
		Created, Remove                           []string
		Rendered                                  *render.Rendered
		Eps                                       []endpoint.Endpoint
		Cur                                       *current
		Upload                                    []remote.File
		Plan                                      Plan
		Errs                                      FieldErrors
		hash                                      hash.Hash
		filesChanged                              int
	}
	base struct {
		ServerID int64  `json:"server_id"`
		Kind     string `json:"kind"`
		Rollout  int64  `json:"rollout,omitempty"`
		Restored bool   `json:"restored,omitempty"`
	}
	deployPayload struct {
		base
		ToVersion    int               `json:"to_version"`
		Params       map[string]string `json:"params,omitempty"`
		SecretParams []string          `json:"secret_params,omitempty"`
		Force        bool              `json:"force,omitempty"`
		PlanHash     string            `json:"plan_hash,omitempty"`
		Noop         bool              `json:"noop,omitempty"`
	}
	opPayload struct {
		base
		Before  map[string]remote.Image `json:"before,omitempty"`
		Changed []string                `json:"changed_images,omitempty"`
		BootID  string                  `json:"boot_id,omitempty"`
	}
	deployRun struct {
		r   *jobs.Run
		c   *computed
		p   deployPayload
		dep store.Deployment
	}
	opRun struct {
		r    *jobs.Run
		c    *computed
		p    opPayload
		conn *sshx.Client
		env  remote.Env
	}
	plannedRolloutItem struct {
		plan RolloutItemPlan
		comp *computed
	}
)

func (e *RenderError) Error() string { return "rendering the template: " + e.Message }

func New(d Deps) *Service {
	return &Service{Deps: d, Now: time.Now, RebootPoll: 10 * time.Second, RebootTimeout: 5 * time.Minute, CheckGap: 5 * time.Second}
}

// --- secrets & masking

func (s Secrets) Add(key, value string) {
	if value != "" && !slices.Contains(s[key], value) {
		s[key] = append(s[key], value)
	}
}
func (s Secrets) AddAll(m map[string]string) {
	for k, v := range m {
		s.Add(k, v)
	}
}
func (s Secrets) addMaps(ms ...map[string]string) {
	for _, m := range ms {
		s.AddAll(m)
	}
}
func (s Secrets) union(other Secrets) Secrets {
	out := Secrets{}
	for _, src := range []Secrets{s, other} {
		for k, vals := range src {
			for _, v := range vals {
				out.Add(k, v)
			}
		}
	}
	return out
}

func NewMasker(own, other Secrets, side string) Masker {
	type pair struct{ value, ph string }
	var pairs []pair
	for k, vals := range own {
		for _, v := range vals {
			ph := "•••" + k + "•••"
			if _, ok := other[k]; ok && !slices.Contains(other[k], v) && side != "" {
				ph = "•••" + k + " (" + side + ")•••"
			}
			pairs = append(pairs, pair{v, ph})
		}
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		return cmp.Or(cmp.Compare(len(b.value), len(a.value)), cmp.Compare(a.value, b.value))
	})
	args := make([]string, 0, 2*len(pairs))
	for _, p := range pairs {
		args = append(args, p.value, p.ph)
	}
	return Masker{r: strings.NewReplacer(args...)}
}

func Mask(s Secrets) Masker { return NewMasker(s, nil, "") }
func (m Masker) Apply(b []byte) []byte {
	if m.r == nil {
		return b
	}
	return []byte(m.r.Replace(string(b)))
}

func (s *Service) depSecrets(d store.Deployment) (Secrets, error) {
	ds, err := sealed.OpenDeploymentSecrets(s.Vault, d.ID, d.ParamsSecret)
	if err != nil {
		return nil, err
	}
	out := Secrets{}
	out.addMaps(ds.Gen, ds.Params)
	return out, nil
}

func (s *Service) DiffMaskers(ctx context.Context, srv store.Server, prev, cur store.Deployment) (oldMask, newMask Masker, err error) {
	now, err := s.StoredSecrets(ctx, srv, nil)
	if err != nil {
		return
	}
	a, err := s.depSecrets(prev)
	if err != nil {
		return
	}
	b, err := s.depSecrets(cur)
	if err != nil {
		return
	}
	return NewMasker(a.union(now), b, "old"), NewMasker(b.union(now), a, "new"), nil
}

func (s *Service) StoredSecrets(ctx context.Context, srv store.Server, dep *store.Deployment) (Secrets, error) {
	rows, err := store.GeneratedValues(ctx, s.DB.R, srv.ID)
	if err != nil {
		return nil, err
	}
	gens, err := sealed.OpenGenerated(s.Vault, srv.ID, rows)
	if err != nil {
		return nil, err
	}
	params, err := sealed.OpenParams(s.Vault, srv.ID, srv.ParamsSecret)
	if err != nil {
		return nil, err
	}
	out := Secrets{}
	out.addMaps(gens, params)
	if pend, err := sealed.OpenPending(s.Vault, srv.ID, rows); err == nil {
		out.AddAll(pend)
	}
	if dep != nil {
		ds, err := s.depSecrets(*dep)
		if err != nil {
			return nil, err
		}
		out = out.union(ds)
	}
	return out, nil
}

// --- plan computation

func mix(h hash.Hash, format string, args ...any) { _, _ = fmt.Fprintf(h, format, args...) }

func renderAll(m *manifest.Manifest, files map[string][]byte, rc render.Context) (*render.Rendered, string) {
	r, fs := render.Render(m, files, rc)
	var errs []string
	for _, f := range fs {
		if f.Severity == "error" {
			errs = append(errs, f.String())
		}
	}
	return r, strings.Join(errs, "; ")
}

func effectiveVal(raw string, def *string) string {
	if raw = strings.TrimSpace(raw); raw == "" && def != nil {
		return *def
	}
	return raw
}

func paramMap(m *manifest.Manifest) map[string]manifest.Parameter {
	out := map[string]manifest.Parameter{}
	if m != nil {
		for _, p := range m.Parameters {
			out[p.Key] = p
		}
	}
	return out
}

func splitParams(man *manifest.Manifest, given map[string]string) (pub, sec map[string]string) {
	pub, sec = map[string]string{}, map[string]string{}
	for _, par := range man.Parameters {
		if v, ok := given[par.Key]; ok {
			if par.Secret {
				sec[par.Key] = v
			} else {
				pub[par.Key] = v
			}
		}
	}
	return
}

func (s *Service) loadCurrent(ctx context.Context, serverID int64) (*current, error) {
	dep, ok, err := store.CurrentDeployment(ctx, s.DB.R, serverID)
	if err != nil || !ok {
		return nil, err
	}
	rows, err := store.DeployedFiles(ctx, s.DB.R, dep.ID)
	if err != nil {
		return nil, err
	}
	c := &current{Dep: dep, Files: make(map[string]remote.File, len(rows))}
	for _, r := range rows {
		b, err := sealed.OpenFile(s.Vault, dep.ID, r.Path, r.Content)
		if err != nil {
			return nil, err
		}
		c.Files[r.Path] = remote.File{Path: r.Path, Mode: fs.FileMode(r.Mode), Content: b}
	}
	c.Secrets, err = sealed.OpenDeploymentSecrets(s.Vault, dep.ID, dep.ParamsSecret)
	return c, err
}

func (c *computed) renderContext() render.Context {
	all := maps.Clone(c.Public)
	maps.Copy(all, c.Secret)
	params := map[string]any{}
	for _, p := range c.Man.Parameters {
		if raw, ok := all[p.Key]; ok {
			params[p.Key] = render.ParamValue(p, raw)
		}
	}
	return render.Context{
		Server: provision.RenderServer(c.Srv), Addresses: c.Addrs, Params: params, Gen: c.Gen,
		Template: render.Template{Slug: c.Slug, Version: c.Plan.ToVersion},
	}
}

func (s *Service) prepareComputed(ctx context.Context, srv store.Server, t Target, genOverlay map[string]string, ensureGen bool) (*computed, map[string][]byte, error) {
	t.Version = cmp.Or(t.Version, srv.TemplateVersion)
	if t.Kind == "" {
		t.Kind = KindRedeploy
		if t.Version != srv.TemplateVersion {
			t.Kind = KindUpgrade
		}
	}
	st, err := provision.LoadServerState(ctx, s.DB.R, s.Vault, srv.ID)
	if err != nil {
		return nil, nil, err
	}
	tpl, err := store.GetTemplate(ctx, s.DB.R, srv.TemplateID)
	if err != nil {
		return nil, nil, err
	}
	man, tplFiles, err := provision.ParseTemplateVersion(ctx, s.Templates, srv.TemplateID, t.Version)
	if err != nil {
		return nil, nil, err
	}
	c := &computed{
		Srv: srv, Slug: tpl.Slug, Target: t, Addrs: st.Addrs, Man: man, CurMan: man,
		OldGen: st.Gen, Gen: st.Gen, curSecParams: st.Secret, Errs: FieldErrors{},
		Plan: Plan{ServerID: srv.ID, Kind: t.Kind, FromVersion: srv.TemplateVersion, ToVersion: t.Version, Force: t.Force},
	}
	if t.Version != srv.TemplateVersion {
		c.CurMan, _, _ = provision.ParseTemplateVersion(ctx, s.Templates, srv.TemplateID, srv.TemplateVersion)
	}
	s.computeParams(c, st.Public)
	if ensureGen {
		if c.Gen, c.Created, err = gen.Ensure(man.Generated, c.OldGen); err != nil {
			return nil, nil, err
		}
		maps.Copy(c.Gen, genOverlay)
		c.Plan.NewGenerated = slices.Clone(c.Created)
	}
	return c, tplFiles, nil
}

func (s *Service) computeParams(c *computed, storedPub map[string]string) {
	stored := maps.Clone(storedPub)
	maps.Copy(stored, c.curSecParams)
	declared, oldDeclared := paramMap(c.Man), paramMap(c.CurMan)
	c.Public, c.Secret = map[string]string{}, map[string]string{}
	for k, v := range stored {
		if _, ok := declared[k]; !ok {
			if _, sec := c.curSecParams[k]; sec {
				c.Secret[k] = v
			} else {
				c.Public[k] = v
			}
		}
	}
	for _, p := range c.Man.Parameters {
		raw, given := c.Target.Params[p.Key]
		if !given || p.Secret && strings.TrimSpace(raw) == "" && stored[p.Key] != "" {
			raw = stored[p.Key]
		}
		raw = effectiveVal(raw, p.Default)
		oldP, wasDeclared := oldDeclared[p.Key]
		if _, had := stored[p.Key]; !wasDeclared && !had {
			c.Plan.ParamsAdded = append(c.Plan.ParamsAdded, p.Key)
		}
		if raw == "" {
			if p.Required {
				c.Plan.MissingParams = append(c.Plan.MissingParams, p.Key)
				c.Errs["param."+p.Key] = Msg{Key: "servers.err.param_required", Args: i18n.Args{"label": p.Label}}
			}
			continue
		}
		if key := render.ParamProblem(p, raw); key != "" {
			c.Errs["param."+p.Key] = Msg{Key: key, Args: i18n.Args{"label": p.Label}}
			continue
		}
		if p.Secret {
			c.Secret[p.Key] = raw
		} else {
			c.Public[p.Key] = raw
		}
		if wasDeclared && effectiveVal(stored[p.Key], oldP.Default) != raw {
			c.Plan.ParamsChanged = append(c.Plan.ParamsChanged, p.Key)
		}
	}
	for k := range oldDeclared {
		if _, ok := declared[k]; !ok {
			c.Plan.ParamsRemoved = append(c.Plan.ParamsRemoved, k)
		}
	}
	for _, sl := range [][]string{c.Plan.ParamsAdded, c.Plan.ParamsRemoved, c.Plan.ParamsChanged, c.Plan.MissingParams} {
		slices.Sort(sl)
	}
}

func (s *Service) compute(ctx context.Context, srv store.Server, t Target, genOverlay map[string]string) (*computed, error) {
	c, tplFiles, err := s.prepareComputed(ctx, srv, t, genOverlay, true)
	if err != nil {
		return nil, err
	}
	if c.Cur, err = s.loadCurrent(ctx, srv.ID); err != nil {
		return nil, err
	}
	rendered, msg := renderAll(c.Man, tplFiles, c.renderContext())
	if msg != "" {
		return nil, &RenderError{Message: msg}
	}
	c.Rendered = rendered
	s.diffFiles(c)
	if err := s.diffEndpoints(ctx, c); err != nil {
		return nil, err
	}
	s.finishPlan(c)
	return c, nil
}

func (s *Service) diffFiles(c *computed) {
	oldS, newS := Secrets{}, Secrets{}
	oldS.addMaps(c.OldGen, c.curSecParams)
	var curFiles map[string]remote.File
	if c.Cur != nil {
		oldS.addMaps(c.Cur.Secrets.Gen, c.Cur.Secrets.Params)
		curFiles = c.Cur.Files
	}
	newS.addMaps(c.Gen, c.Secret)
	oldMask, newMask := NewMasker(oldS, newS, "old"), NewMasker(newS, oldS, "new")
	oldM, newM, rendered := map[string][]byte{}, map[string][]byte{}, make(map[string]render.RenderedFile, len(c.Rendered.Files))
	for p, f := range curFiles {
		oldM[p] = oldMask.Apply(f.Content)
	}
	for _, f := range c.Rendered.Files {
		rendered[f.Path], newM[f.Path] = f, newMask.Apply(f.Content)
	}
	h := sha256.New()
	for _, d := range templates.Diff(oldM, newM) {
		p := d.Path
		f, inNew := rendered[p]
		old, inOld := curFiles[p]
		if !inNew {
			c.Remove = append(c.Remove, p)
			c.Plan.Files = append(c.Plan.Files, FileChange{Path: p, Change: templates.Removed, Diff: d.Unified, ModeFrom: old.Mode.Perm(), OldSize: len(old.Content)})
			mix(h, "removed %s\n", p)
			continue
		}
		changed := !inOld || !bytes.Equal(old.Content, f.Content) || old.Mode.Perm() != f.Mode.Perm()
		if c.Target.Force || changed {
			c.Upload = append(c.Upload, remote.File{Path: p, Mode: f.Mode, Content: f.Content})
		}
		if !changed {
			continue
		}
		change := templates.Changed
		if !inOld {
			change = templates.Added
		}
		c.Plan.Files = append(c.Plan.Files, FileChange{
			Path: p, Change: change, Diff: d.Unified, ModeFrom: old.Mode.Perm(), ModeTo: f.Mode.Perm(),
			SecretOnly: inOld && d.Change == templates.Unchanged && !bytes.Equal(old.Content, f.Content),
			OldSize:    len(old.Content), NewSize: len(f.Content),
		})
		mix(h, "file %s %s %o>%o %x\n", p, change, old.Mode.Perm(), f.Mode.Perm(), sha256.Sum256(newM[p]))
	}
	c.Plan.UploadCount, c.hash, c.filesChanged = len(c.Upload), h, len(c.Plan.Files)
}

func (s *Service) diffEndpoints(ctx context.Context, c *computed) error {
	eps, err := sealed.Endpoints(c.Rendered.Endpoints, country.Flag(c.Srv.Country), country.Name(c.Srv.Country, "en"), c.Srv.Number)
	if err != nil {
		return err
	}
	c.Eps = eps
	stored, err := provision.OpenEndpoints(ctx, s.DB.R, s.Vault, c.Srv.ID)
	if err != nil {
		return err
	}
	old := make(map[string]endpoint.Endpoint, len(stored))
	for _, e := range stored {
		old[e.Key] = e
	}
	seen := map[string]bool{}
	for _, e := range eps {
		seen[e.Key] = true
		o, ok := old[e.Key]
		if !ok {
			c.Plan.Endpoints = append(c.Plan.Endpoints, EndpointChange{Key: e.Key, Change: "added"})
			continue
		}
		if o.Type == e.Type && o.Host == e.Host && o.Port == e.Port && o.Credential == e.Credential && o.DisplayName == e.DisplayName && maps.Equal(o.Params, e.Params) {
			continue
		}
		ch := EndpointChange{Key: e.Key, Change: "changed"}
		if t1, ok := endpoint.Lookup(o.Type); ok {
			if t2, ok := endpoint.Lookup(e.Type); ok {
				ch.URIChanged = t1.URI(o) != t2.URI(e)
			}
		}
		c.Plan.Endpoints = append(c.Plan.Endpoints, ch)
	}
	for _, k := range slices.Sorted(maps.Keys(old)) {
		if !seen[k] {
			c.Plan.Endpoints = append(c.Plan.Endpoints, EndpointChange{Key: k, Change: "removed"})
			c.Plan.Warnings = append(c.Plan.Warnings, Msg{Key: "servers.plan.warn.endpoint_removed", Args: i18n.Args{"key": k}})
		}
	}
	return nil
}

func (s *Service) finishPlan(c *computed) {
	p := &c.Plan
	if p.ToVersion < p.FromVersion {
		p.Warnings = append(p.Warnings, Msg{Key: "servers.plan.warn.downgrade", Args: i18n.Args{"from": p.FromVersion, "to": p.ToVersion}})
	}
	p.Empty = !p.Force && len(p.Files)+len(p.Endpoints)+len(p.ParamsChanged)+len(p.ParamsAdded)+len(p.ParamsRemoved)+len(p.NewGenerated) == 0 && p.FromVersion == p.ToVersion
	p.Steps = []string{StepConnect}
	if len(p.NewGenerated) > 0 {
		p.Steps = append(p.Steps, StepGenerated)
	}
	p.Steps = append(p.Steps, StepUpload, StepRedeploy, StepEndpoints, StepSelfCheck, StepProxyTest, StepRecord)
	mix(c.hash, "server %d %s %d>%d force=%v\nnew %s\n", p.ServerID, p.Kind, p.FromVersion, p.ToVersion, p.Force, strings.Join(p.NewGenerated, ","))
	for _, e := range p.Endpoints {
		mix(c.hash, "endpoint %s %s %v\n", e.Key, e.Change, e.URIChanged)
	}
	mix(c.hash, "params +%s -%s ~%s\n", strings.Join(p.ParamsAdded, ","), strings.Join(p.ParamsRemoved, ","), strings.Join(p.ParamsChanged, ","))
	p.Hash = hex.EncodeToString(c.hash.Sum(nil))
	if len(c.Errs) > 0 {
		p.Problems = c.Errs
	}
}

func (s *Service) Plan(ctx context.Context, serverID int64, t Target) (Plan, error) {
	srv, err := s.activeServer(ctx, s.DB.R, serverID)
	if err != nil {
		return Plan{}, err
	}
	c, err := s.compute(ctx, srv, t, nil)
	if err != nil {
		return Plan{}, err
	}
	return c.Plan, nil
}

func (s *Service) RollBack(ctx context.Context, serverID int64) (Target, error) {
	srv, err := s.activeServer(ctx, s.DB.R, serverID)
	if err != nil {
		return Target{}, err
	}
	latest, ok, err := store.LatestDeployment(ctx, s.DB.R, serverID)
	if err != nil || !ok || latest.State != "failed" || !latest.Uploaded {
		return Target{}, cmp.Or(err, ErrNoRollBack)
	}
	cur, err := s.loadCurrent(ctx, serverID)
	if err != nil || cur == nil {
		return Target{}, cmp.Or(err, ErrNoRollBack)
	}
	params := store.ParseParams(cur.Dep.Params)
	maps.Copy(params, cur.Secrets.Params)
	t := Target{Kind: KindRedeploy, Version: cur.Dep.TemplateVersion, Params: params, Force: true}
	if t.Version != srv.TemplateVersion {
		t.Kind = KindUpgrade
	}
	return t, nil
}

func (s *Service) CanRollBack(ctx context.Context, serverID int64) bool {
	_, err := s.RollBack(ctx, serverID)
	return err == nil
}

func (p Plan) summarize() string {
	counts := map[string]int{}
	for _, f := range p.Files {
		counts[f.Change]++
	}
	return fmt.Sprintf("%d files added, %d changed, %d removed; %d new generated values; %d endpoint changes",
		counts[templates.Added], counts[templates.Changed], counts[templates.Removed], len(p.NewGenerated), len(p.Endpoints))
}

func (s *Service) CheckSetup(ctx context.Context, serverID int64) (CheckSetup, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return CheckSetup{}, err
	}
	c, err := s.compute(ctx, srv, Target{}, nil)
	if err != nil {
		return CheckSetup{Server: srv}, err
	}
	return CheckSetup{Server: srv, Dir: c.Man.Dir, Checks: c.Rendered.Checks, ProxyTestURL: c.Rendered.ProxyTestURL, Uninstall: c.Rendered.Uninstall}, nil
}

func (s *Service) StackNamesIP(ctx context.Context, serverID int64, ip string) (bool, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return false, err
	}
	c, tplFiles, err := s.prepareComputed(ctx, srv, Target{}, nil, true)
	if err != nil {
		return false, err
	}
	now, msg := renderAll(c.Man, tplFiles, c.renderContext())
	if msg != "" {
		return false, &RenderError{Message: msg}
	}
	c.Srv.IP, c.Addrs[0].IP = ip, ip
	then, msg := renderAll(c.Man, tplFiles, c.renderContext())
	if msg != "" {
		return false, &RenderError{Message: msg}
	}
	a, err := json.Marshal(now)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(then)
	return !bytes.Equal(a, b), err
}

func (s *Service) RetirementSetup(ctx context.Context, serverID int64) (CheckSetup, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return CheckSetup{}, err
	}
	c, _, err := s.prepareComputed(ctx, srv, Target{}, nil, false)
	if err != nil {
		return CheckSetup{}, err
	}
	rc := c.renderContext()
	eps, _ := render.Render(&manifest.Manifest{Parameters: c.Man.Parameters, Endpoints: c.Man.Endpoints}, nil, rc)
	rc.Clients = render.ClientsOf(eps.Endpoints)
	rendered, msg := renderAll(&manifest.Manifest{Parameters: c.Man.Parameters, Steps: manifest.Steps{Uninstall: c.Man.Steps.Uninstall}}, nil, rc)
	if msg != "" {
		return CheckSetup{}, fmt.Errorf("render uninstall steps: %s", msg)
	}
	return CheckSetup{Server: srv, Dir: c.Man.Dir, Uninstall: rendered.Uninstall}, nil
}

// --- job registration & shared execution helpers

func (s *Service) seams() Seams {
	if s.Seams != nil {
		return s.Seams()
	}
	return Seams{ProxyTest: proxy.Test, Attempts: 3, Gap: 20 * time.Second}
}

func redact(r *jobs.Run, ms ...map[string]string) {
	for _, m := range ms {
		for _, v := range m {
			r.Log().Redact(v)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Service) JobTypes() []jobs.Type {
	typ := func(name string, steps ...jobs.Step) jobs.Type {
		return jobs.Type{
			Name: name, Queue: jobs.Provisioning, MaxAttempts: 1, Steps: steps,
			OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
				return s.stopJob(ctx, tx, j, cause.Error(), false)
			},
			OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
				return s.stopJob(ctx, tx, j, "cancelled", true)
			},
		}
	}
	opDir := func(name string, open bool, fn func(context.Context, remote.Env, remote.Conn, string) error) jobs.Step {
		return s.opStep(name, true, open, func(ctx context.Context, o *opRun) error { return fn(ctx, o.env, o.conn, o.c.Man.Dir) })
	}
	opCheck := s.opStep(StepSelfCheck, false, false, func(ctx context.Context, o *opRun) error {
		n := selfCheckAttempts
		if o.p.Kind == "reboot" {
			n *= 3
		}
		return s.selfCheck(ctx, o.r, o.c, n)
	})
	opProxy := s.opStep(StepProxyTest, false, false, func(ctx context.Context, o *opRun) error { return s.proxyTestStored(ctx, o.r, o.c, "") })
	opRec := s.opStep(StepRecord, false, false, s.opRecord)
	return []jobs.Type{
		typ(JobDeploy,
			jobs.CancellableStep(StepConnect, func(ctx context.Context, r *jobs.Run) error {
				var p deployPayload
				if err := r.Payload(&p); err != nil {
					return err
				}
				srv, err := s.activeServerForJob(ctx, p.ServerID)
				if err != nil {
					return err
				}
				return s.withSSH(ctx, r, srv, func(c *sshx.Client, env remote.Env) error { return remote.VerifyAccess(ctx, env, c) })
			}),
			s.deployStep(StepPlan, false, s.deployPlan),
			s.deployStep(StepGenerated, false, func(ctx context.Context, d *deployRun) error {
				if len(d.c.Created) == 0 {
					d.r.Log().Info("No generated value to create")
					return nil
				}
				if err := provision.StoreGenerated(ctx, s.DB, s.Vault, s.Now(), d.c.Srv.ID, d.c.Created, d.c.Gen); err != nil {
					return err
				}
				d.r.Log().Info("Generated %d values: %s", len(d.c.Created), strings.Join(d.c.Created, ", "))
				return nil
			}),
			s.deployStep(StepUpload, false, func(ctx context.Context, d *deployRun) error {
				changed := d.c.filesChanged
				if d.p.Force {
					changed = max(changed, len(d.c.Upload))
				}
				return s.uploadComputed(ctx, d.r, d.c, d.p.Kind, changed)
			}),
			s.deployStep(StepRedeploy, true, func(ctx context.Context, d *deployRun) error { return s.runSteps(ctx, d.r, d.c) }),
			s.deployStep(StepEndpoints, true, func(ctx context.Context, d *deployRun) error {
				return provision.StoreEndpoints(ctx, s.DB, s.Vault, s.Now(), d.c.Srv.ID, d.c.Eps, d.r.Log())
			}),
			s.deployStep(StepSelfCheck, true, func(ctx context.Context, d *deployRun) error { return s.selfCheck(ctx, d.r, d.c, selfCheckAttempts) }),
			s.deployStep(StepProxyTest, true, func(ctx context.Context, d *deployRun) error {
				return s.proxyTest(ctx, d.r, d.c.Eps, d.c.Rendered.ProxyTestURL)
			}),
			s.deployStep(StepRecord, true, s.deployRecord),
		),
		typ(JobRestart, opDir(StepRestart, true, remote.RestartStack), opCheck, opRec),
		typ(JobUpdateImages,
			s.opStep(StepImagesBefore, true, true, func(ctx context.Context, o *opRun) error {
				var err error
				if o.p.Before, err = remote.ComposeImages(ctx, o.env, o.conn, o.c.Man.Dir); err != nil {
					return err
				}
				for _, im := range o.p.Before {
					o.r.Log().Info("Image of %s: %s %s", im.Container, im.Name(), im.ID)
				}
				return o.r.SavePayload(ctx, o.p)
			}),
			opDir(StepPull, false, remote.PullImages), opDir(StepUp, false, remote.StartStack),
			s.opStep(StepImagesAfter, true, false, func(ctx context.Context, o *opRun) error {
				after, err := remote.ComposeImages(ctx, o.env, o.conn, o.c.Man.Dir)
				if err != nil {
					return err
				}
				if o.p.Changed = remote.ChangedImages(o.p.Before, after); len(o.p.Changed) == 0 {
					o.r.Log().Info("No image changed")
				} else {
					o.r.Log().Info("Changed images: %v", o.p.Changed)
				}
				return o.r.SavePayload(ctx, o.p)
			}),
			opCheck, opProxy, opRec,
		),
		typ(JobReboot,
			s.opStep(StepReboot, true, true, func(ctx context.Context, o *opRun) error {
				var err error
				if o.p.BootID, err = remote.BootID(ctx, o.env, o.conn); err != nil {
					return err
				}
				if err := o.r.SavePayload(ctx, o.p); err != nil {
					return err
				}
				return remote.Reboot(ctx, o.env, o.conn)
			}),
			s.opStep(StepWaitSSH, false, false, s.waitSSH), opCheck, opProxy, opRec,
		),
		typ(JobRotate,
			jobs.CancellableStep(StepGenerate, s.rotateGenerate),
			s.rotStep(StepUpload, true, func(ctx context.Context, r *jobs.Run, c *computed) error {
				return s.uploadComputed(ctx, r, c, "rotate", c.filesChanged)
			}),
			s.rotStep(StepRedeploy, true, s.runSteps),
			s.rotStep(StepProxyTest, true, func(ctx context.Context, r *jobs.Run, c *computed) error {
				r.Log().Info("Testing the new credentials through every endpoint")
				return s.proxyTest(ctx, r, c.Eps, c.Rendered.ProxyTestURL)
			}),
			jobs.CancellableStep(StepCommit, s.rotateCommit),
		),
		typ(JobRestore,
			s.rotStep(StepUpload, false, s.restoreUploadFiles),
			s.rotStep(StepRedeploy, false, s.runSteps),
			s.rotStep(StepProxyTest, false, func(ctx context.Context, r *jobs.Run, c *computed) error {
				return s.proxyTestStored(ctx, r, c, "Testing the old credentials through every endpoint")
			}),
			s.rotStep(StepClearPending, false, func(ctx context.Context, r *jobs.Run, c *computed) error { return s.finishRestore(ctx, r, c, true) }),
		),
		{Name: JobContainerLogs, Queue: jobs.Provisioning, MaxAttempts: 1, Steps: []jobs.Step{jobs.CancellableStep(StepLogs, s.containerLogs)}},
	}
}

func (s *Service) recordEvent(ctx context.Context, tx *sqlx.Tx, serverID int64, typ, actor string, payload map[string]any) error {
	_, err := s.Events.Record(ctx, tx, events.Event{Type: typ, Subject: store.ServerSubject(serverID), Actor: actor, Payload: payload})
	return err
}

func (s *Service) finishDep(ctx context.Context, r *jobs.Run, depID, srvID int64, eventPayload map[string]any, extra func(*sqlx.Tx) error) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) (err error) {
		if extra != nil {
			err = extra(tx)
		}
		if err == nil && depID > 0 {
			err = store.FinishDeployment(ctx, tx, depID, "succeeded", "", db.At(s.Now()))
		}
		if err == nil && eventPayload != nil {
			err = s.recordEvent(ctx, tx, srvID, "server.redeployed", r.Info().Actor(), eventPayload)
		}
		return err
	})
}

func (s *Service) stopJob(ctx context.Context, tx *sqlx.Tx, j jobs.Info, errText string, cancelled bool) error {
	var b base
	if err := j.DecodePayload(&b); err != nil {
		return err
	}
	errText = errText[:min(len(errText), maxFailedError)]
	pl := map[string]any{"kind": b.Kind, "step": j.Step, "error": errText}
	if b.Rollout > 0 {
		pl["rollout"] = b.Rollout
	}
	if b.Kind == "rotate" {
		pl["restored"] = b.Restored
	}
	if cancelled {
		pl["cancelled"] = true
	}
	if err := store.FailRunningDeployments(ctx, tx, j.ID, errText, db.At(s.Now())); err != nil {
		return err
	}
	if err := s.recordEvent(ctx, tx, b.ServerID, "server.redeploy_failed", j.Actor(), pl); err != nil || !cancelled || j.Type != JobRotate {
		return err
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(j.ResourceKey, "server:"), 10, 64)
	if err != nil {
		return fmt.Errorf("job %d has no server: %w", j.ID, err)
	}
	rows, err := store.GeneratedValues(ctx, tx, id)
	if err != nil || !slices.ContainsFunc(rows, func(r store.GeneratedValue) bool { return len(r.Pending) > 0 }) {
		return err
	}
	e, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{Type: JobRestore, ResourceKey: provision.ServerKey(id), CreatedBy: j.Actor(), Payload: base{ServerID: id, Kind: "restore", Rollout: b.Rollout}})
	if err != nil {
		return err
	}
	return s.Jobs.LogLine(ctx, tx, j.ID, "info", fmt.Sprintf("The rotation was cancelled: restore queued as job #%d", e.ID))
}

func (s *Service) withSSH(ctx context.Context, r *jobs.Run, srv store.Server, fn func(*sshx.Client, remote.Env) error) error {
	conn, err := s.SSH.Connect(ctx, provision.SSHTarget(srv, srv.LoginUser(), ""), r.Log())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return fn(conn, provision.RemoteEnv(r.Log(), srv, s.seams().RemoteEnv))
}

func (s *Service) activeServer(ctx context.Context, q sqlx.QueryerContext, id int64) (store.Server, error) {
	srv, err := store.GetServer(ctx, q, id)
	if err == nil && (srv.State != "active" || srv.Retiring()) {
		return srv, ErrNotActive
	}
	return srv, err
}

func (s *Service) activeServerForJob(ctx context.Context, id int64) (store.Server, error) {
	srv, err := s.activeServer(ctx, s.DB.R, id)
	if errors.Is(err, ErrNotActive) {
		return srv, jobs.Permanent(errors.New("the server is not active any more"))
	}
	return srv, err
}

func (s *Service) computeForJob(ctx context.Context, r *jobs.Run, serverID int64, t Target, overlay map[string]string) (*computed, error) {
	srv, err := s.activeServerForJob(ctx, serverID)
	if err != nil {
		return nil, err
	}
	c, err := s.compute(ctx, srv, t, overlay)
	if err == nil {
		redact(r, c.Gen, c.Secret, c.OldGen)
	}
	return c, err
}

func (s *Service) uploadAndStore(ctx context.Context, r *jobs.Run, c *computed, dep int64, upload []remote.File, remove []string, all []remote.File, changed int) error {
	if err := s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error {
		_, err := remote.UploadFiles(ctx, env, conn, c.Man.Dir, upload, remove)
		return err
	}); err != nil {
		return err
	}
	return provision.SaveDeployedFiles(ctx, s.DB, s.Vault, dep, all, changed)
}

func (s *Service) uploadComputed(ctx context.Context, r *jobs.Run, c *computed, kind string, changed int) error {
	dep, err := provision.OpenDeployment(ctx, s.DB, s.Vault, s.Now(), c.Srv.ID, kind, c.Plan.ToVersion, provision.MarshalParams(c.Public), r.Info().ID, sealed.DeploymentSecrets{Params: c.Secret, Gen: c.Gen}, true)
	if err != nil {
		return err
	}
	return s.uploadAndStore(ctx, r, c, dep, c.Upload, c.Remove, provision.ToRemoteFiles(c.Rendered.Files), changed)
}

func (s *Service) runSteps(ctx context.Context, r *jobs.Run, c *computed) error {
	return s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error {
		return provision.RunManifestSteps(ctx, env, conn, c.Man.Dir, r.Log(), c.Rendered.Redeploy)
	})
}

func (s *Service) selfCheck(ctx context.Context, r *jobs.Run, c *computed, attempts int) error {
	return s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error {
		for attempt := 1; ; attempt++ {
			err := remote.SelfCheckReport(ctx, env, conn, c.Man.Dir, c.Rendered.Checks, remote.DefaultThresholds)
			var exit *remote.ExitError
			if err == nil || attempt >= attempts || ctx.Err() != nil || errors.As(err, &exit) {
				return err
			}
			r.Log().Warn("Self-check attempt %d of %d failed; trying again in %s", attempt, attempts, s.CheckGap)
			if err := sleepCtx(ctx, s.CheckGap); err != nil {
				return err
			}
		}
	})
}

func (s *Service) proxyTest(ctx context.Context, r *jobs.Run, eps []endpoint.Endpoint, templateURL string) error {
	sm := s.seams()
	_, err := provision.RunProxyTests(ctx, s.Settings, templateURL, eps, sm.Attempts, sm.Gap, r.Log(), sm.ProxyTest, sm.ProxyOptions)
	return err
}

func (s *Service) proxyTestStored(ctx context.Context, r *jobs.Run, c *computed, msg string) error {
	eps, err := provision.OpenEndpoints(ctx, s.DB.R, s.Vault, c.Srv.ID)
	if err != nil {
		return err
	}
	if msg != "" {
		r.Log().Info("%s", msg)
	}
	return s.proxyTest(ctx, r, eps, c.Rendered.ProxyTestURL)
}

// --- deploy / upgrade / params

func (s *Service) Apply(ctx context.Context, serverID int64, t Target, planHash, actor string) (id int64, err error) {
	srv, err := s.activeServer(ctx, s.DB.R, serverID)
	if err != nil {
		return 0, err
	}
	c, err := s.compute(ctx, srv, t, nil)
	if err != nil {
		return 0, err
	}
	if len(c.Errs) > 0 {
		return 0, c.Errs
	}
	if c.Plan.Empty {
		return 0, ErrNothingToChange
	}
	pub, sec := splitParams(c.Man, c.Target.Params)
	err = provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		id, err = s.enqueueDeployJob(ctx, tx, c.Srv.ID, c.Plan.Kind, 0, c.Plan.ToVersion, c.Target.Force, planHash, pub, sec, actor)
		return err
	})
	return id, err
}

func (s *Service) enqueueDeployJob(ctx context.Context, tx *sqlx.Tx, serverID int64, kind string, rollout int64, toVersion int, force bool, planHash string, pub, sec map[string]string, actor string) (int64, error) {
	secrets := make(map[string]string, len(sec))
	for k, v := range sec {
		secrets[paramSecretPrefix+k] = v
	}
	e, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobDeploy, ResourceKey: provision.ServerKey(serverID), CreatedBy: actor, Secrets: secrets,
		Payload: deployPayload{
			base: base{ServerID: serverID, Kind: kind, Rollout: rollout}, ToVersion: toVersion,
			Force: force, PlanHash: planHash, Params: pub, SecretParams: slices.Sorted(maps.Keys(sec)),
		},
	})
	return e.ID, err
}

func (s *Service) deployStep(name string, uploaded bool, fn func(context.Context, *deployRun) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		var p deployPayload
		if err := r.Payload(&p); err != nil {
			return err
		}
		if p.Noop {
			return nil
		}
		t := Target{Kind: p.Kind, Version: p.ToVersion, Params: maps.Clone(p.Params), Force: p.Force}
		if t.Params == nil {
			t.Params = map[string]string{}
		}
		for _, k := range p.SecretParams {
			if v, ok, _ := r.Secret(paramSecretPrefix + k); ok {
				t.Params[k] = v
				r.Log().Redact(v)
			}
		}
		c, err := s.computeForJob(ctx, r, p.ServerID, t, nil)
		if err != nil {
			return err
		}
		var dep store.Deployment
		if uploaded {
			if dep, err = s.reopenUploaded(ctx, r, p); err != nil {
				return err
			}
		}
		return fn(ctx, &deployRun{r: r, c: c, p: p, dep: dep})
	})
}

func (s *Service) reopenUploaded(ctx context.Context, r *jobs.Run, p deployPayload) (store.Deployment, error) {
	d, ok, err := store.LatestDeployment(ctx, s.DB.R, p.ServerID)
	if err != nil {
		return d, err
	}
	stale := jobs.Permanent(errors.New("the uploaded deployment is no longer current. Start a new deployment"))
	if !ok || !d.Uploaded || d.Kind != p.Kind || d.TemplateVersion != p.ToVersion || !d.JobID.Valid {
		return d, stale
	}
	j := r.Info()
	if d.JobID.Int64 == j.ID && (d.State == "running" || d.State == "succeeded") {
		return d, nil
	}
	if d.State != "failed" {
		return d, stale
	}
	parent := j.RetryOf
	for parent > d.JobID.Int64 {
		prev, err := s.Jobs.Job(ctx, parent)
		if err != nil {
			return d, err
		}
		parent = prev.RetryOf
	}
	if parent != d.JobID.Int64 {
		return d, stale
	}
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.ReopenDeploymentByID(ctx, tx, d.ID, j.ID) })
	d.State = "running"
	return d, err
}

func (s *Service) deployPlan(ctx context.Context, d *deployRun) error {
	if d.p.PlanHash != "" && d.c.Plan.Hash != d.p.PlanHash {
		d.r.Log().Warn("The plan was recomputed: %s", d.c.Plan.summarize())
	} else {
		d.r.Log().Info("Plan: %s", d.c.Plan.summarize())
	}
	if len(d.c.Errs) > 0 {
		return jobs.Permanent(d.c.Errs)
	}
	if d.c.Plan.Empty {
		d.r.Log().Info("Nothing to change any more; the job does nothing")
		d.p.Noop = true
		return d.r.SavePayload(ctx, d.p)
	}
	return nil
}

func (s *Service) deployRecord(ctx context.Context, d *deployRun) error {
	if d.dep.State == "succeeded" {
		d.r.Log().Info("The deployment is recorded already")
		return nil
	}
	pl := map[string]any{"kind": d.p.Kind, "from_version": d.c.Plan.FromVersion, "to_version": d.c.Plan.ToVersion, "files_changed": d.dep.FilesChanged}
	if d.p.Rollout > 0 {
		pl["rollout"] = d.p.Rollout
	}
	return s.finishDep(ctx, d.r, d.dep.ID, d.c.Srv.ID, pl, func(tx *sqlx.Tx) error {
		return store.SetServerParams(ctx, tx, d.c.Srv.ID, d.c.Plan.ToVersion, provision.MarshalParams(d.c.Public), sealed.SealParams(s.Vault, d.c.Srv.ID, d.c.Secret))
	})
}

// --- light stack operations

func (s *Service) enqueueOp(ctx context.Context, serverID int64, typ, kind, actor string) (int64, error) {
	if _, err := s.activeServer(ctx, s.DB.R, serverID); err != nil {
		return 0, err
	}
	e, err := s.Jobs.EnqueueNow(ctx, jobs.Request{Type: typ, Payload: opPayload{base: base{ServerID: serverID, Kind: kind}}, ResourceKey: provision.ServerKey(serverID), CreatedBy: actor})
	return e.ID, err
}

func (s *Service) Restart(ctx context.Context, serverID int64, actor string) (int64, error) {
	return s.enqueueOp(ctx, serverID, JobRestart, "restart", actor)
}
func (s *Service) UpdateImages(ctx context.Context, serverID int64, actor string) (int64, error) {
	return s.enqueueOp(ctx, serverID, JobUpdateImages, "images", actor)
}
func (s *Service) Reboot(ctx context.Context, serverID int64, actor string) (int64, error) {
	return s.enqueueOp(ctx, serverID, JobReboot, "reboot", actor)
}

func (s *Service) ContainerLogs(ctx context.Context, serverID int64, actor string) (int64, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return 0, err
	}
	if srv.Retiring() || (srv.State != "active" && srv.State != "failed") {
		return 0, ErrNotAllowed
	}
	if srv.State == "failed" {
		if ok, err := store.HasUploadedDeployment(ctx, s.DB.R, serverID); err != nil || !ok {
			return 0, cmp.Or(err, ErrNotAllowed)
		}
	}
	e, err := s.Jobs.EnqueueNow(ctx, jobs.Request{Type: JobContainerLogs, Payload: base{ServerID: serverID, Kind: "logs"}, ResourceKey: provision.ServerKey(serverID), CreatedBy: actor})
	return e.ID, err
}

func (s *Service) opStep(name string, ssh, open bool, fn func(context.Context, *opRun) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		var p opPayload
		if err := r.Payload(&p); err != nil {
			return err
		}
		c, err := s.computeForJob(ctx, r, p.ServerID, Target{}, nil)
		if err != nil {
			return err
		}
		if open {
			if _, err := provision.OpenDeployment(ctx, s.DB, s.Vault, s.Now(), c.Srv.ID, p.Kind, c.Srv.TemplateVersion, c.Srv.Params, r.Info().ID, sealed.DeploymentSecrets{}, false); err != nil {
				return err
			}
		}
		o := &opRun{r: r, c: c, p: p}
		if !ssh {
			return fn(ctx, o)
		}
		return s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error { o.conn, o.env = conn, env; return fn(ctx, o) })
	})
}

func (s *Service) opRecord(ctx context.Context, o *opRun) error {
	dep, ok, err := store.RunningDeployment(ctx, s.DB.R, o.c.Srv.ID, o.p.Kind)
	if err != nil || !ok {
		if err == nil {
			o.r.Log().Info("The deployment is recorded already")
		}
		return err
	}
	pl := map[string]any{"kind": o.p.Kind, "from_version": o.c.Srv.TemplateVersion, "to_version": o.c.Srv.TemplateVersion, "files_changed": 0}
	if o.p.Kind == "images" {
		if o.p.Changed == nil {
			o.p.Changed = []string{}
		}
		pl["changed_images"] = o.p.Changed
	}
	return s.finishDep(ctx, o.r, dep.ID, o.c.Srv.ID, pl, nil)
}

func (s *Service) waitSSH(ctx context.Context, o *opRun) error {
	timeout, poll := cmp.Or(s.RebootTimeout, 5*time.Minute), cmp.Or(s.RebootPoll, 10*time.Second)
	env, deadline, last := provision.RemoteEnv(o.r.Log(), o.c.Srv, s.seams().RemoteEnv), time.Now().Add(timeout), ""
	o.r.Log().Info("Waiting for %s to come back (up to %s)", o.c.Srv.Name, timeout)
	for {
		var note string
		if conn, err := s.SSH.Connect(ctx, provision.SSHTarget(o.c.Srv, o.c.Srv.LoginUser(), ""), o.r.Log()); err == nil {
			id, berr := remote.BootID(ctx, env, conn)
			_ = conn.Close()
			if berr != nil {
				note = "connected, but the boot id could not be read: " + berr.Error()
			} else if id == o.p.BootID && o.p.BootID != "" {
				note = "still the same boot"
			} else {
				o.r.Log().Info("The server is back")
				return nil
			}
		} else {
			var changed *sshx.HostKeyChangedError
			if errors.As(err, &changed) {
				return err
			}
			note = "not reachable: " + err.Error()
		}
		if note != last {
			o.r.Log().Info("%s", note)
			last = note
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the server did not come back within %s (%s)", timeout, last)
		}
		if err := sleepCtx(ctx, poll); err != nil {
			return err
		}
	}
}

func (s *Service) containerLogs(ctx context.Context, r *jobs.Run) error {
	var p base
	if err := r.Payload(&p); err != nil {
		return err
	}
	srv, err := store.GetServer(ctx, s.DB.R, p.ServerID)
	if err != nil {
		return err
	}
	if srv.State != "active" && srv.State != "failed" || srv.Retiring() {
		return jobs.Permanent(errors.New("the server has no stack"))
	}
	secrets, err := s.StoredSecrets(ctx, srv, nil)
	if err != nil {
		return err
	}
	man, _, err := provision.ParseTemplateVersion(ctx, s.Templates, srv.TemplateID, srv.TemplateVersion)
	if err != nil {
		return err
	}
	for _, vals := range secrets {
		r.Log().Redact(vals...)
	}
	return s.withSSH(ctx, r, srv, func(conn *sshx.Client, env remote.Env) error {
		services, err := remote.ComposeServices(ctx, env, conn, man.Dir)
		if err != nil {
			return err
		}
		if len(services) == 0 {
			r.Log().Info("The stack has no service")
		}
		for _, name := range services {
			if err := remote.ServiceLogs(ctx, env, conn, man.Dir, name); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- credential rotation and restore

func (s *Service) RotatableKeys(ctx context.Context, serverID int64) ([]string, error) {
	srv, err := s.activeServer(ctx, s.DB.R, serverID)
	if err != nil {
		return nil, err
	}
	man, _, err := provision.ParseTemplateVersion(ctx, s.Templates, srv.TemplateID, srv.TemplateVersion)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, g := range man.Generated {
		if g.Rotate {
			keys = append(keys, g.Key)
		}
	}
	return keys, nil
}

func (s *Service) Rotate(ctx context.Context, serverID int64, actor string) (int64, error) {
	req, err := s.RotationRequest(ctx, serverID, actor)
	if err != nil {
		return 0, err
	}
	e, err := s.Jobs.EnqueueNow(ctx, req)
	return e.ID, err
}

func (s *Service) RotationRequest(ctx context.Context, serverID int64, actor string) (jobs.Request, error) {
	keys, err := s.RotatableKeys(ctx, serverID)
	if err != nil || len(keys) == 0 {
		return jobs.Request{}, cmp.Or(err, ErrNothingToRotate)
	}
	return jobs.Request{Type: JobRotate, Payload: base{ServerID: serverID, Kind: "rotate"}, ResourceKey: provision.ServerKey(serverID), CreatedBy: actor}, nil
}

func (s *Service) loadRotation(ctx context.Context, r *jobs.Run, withPending bool) (*computed, map[string]string, error) {
	var b base
	if err := r.Payload(&b); err != nil {
		return nil, nil, err
	}
	rows, err := store.GeneratedValues(ctx, s.DB.R, b.ServerID)
	if err != nil {
		return nil, nil, err
	}
	pending, err := sealed.OpenPending(s.Vault, b.ServerID, rows)
	if err != nil {
		return nil, nil, err
	}
	redact(r, pending)
	var overlay map[string]string
	if withPending {
		overlay = pending
	}
	c, err := s.computeForJob(ctx, r, b.ServerID, Target{}, overlay)
	return c, pending, err
}

func (s *Service) rotStep(name string, rotate bool, fn func(context.Context, *jobs.Run, *computed) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		c, _, err := s.loadRotation(ctx, r, rotate)
		if err == nil && !rotate && c.Cur == nil {
			return jobs.Permanent(errors.New("the server has no current files to restore"))
		}
		if err == nil {
			err = fn(ctx, r, c)
		}
		if rotate {
			return s.restoreOnError(ctx, r, err)
		}
		return err
	})
}

func (s *Service) rotateGenerate(ctx context.Context, r *jobs.Run) error {
	c, _, err := s.loadRotation(ctx, r, false)
	if err != nil {
		return err
	}
	fresh := map[string]string{}
	for _, g := range c.Man.Generated {
		if g.Rotate {
			v, err := gen.New(g)
			if err != nil {
				return err
			}
			r.Log().Redact(v)
			fresh[g.Key] = v
		}
	}
	if len(fresh) == 0 {
		return jobs.Permanent(ErrNothingToRotate)
	}
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.ClearPending(ctx, tx, c.Srv.ID); err != nil {
			return err
		}
		for k, v := range fresh {
			if ok, err := store.SetPending(ctx, tx, c.Srv.ID, k, sealed.SealGen(s.Vault, c.Srv.ID, k, v)); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("the server has no generated value %q to rotate", k)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	r.Log().Info("Generated new values for %s; the old ones stay in force until the new ones pass the proxy test", strings.Join(slices.Sorted(maps.Keys(fresh)), ", "))
	return nil
}

func (s *Service) restoreOnError(ctx context.Context, r *jobs.Run, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	select {
	case <-r.Cancelling():
		return err
	default:
	}
	var b base
	if r.Payload(&b) != nil {
		return err
	}
	r.Log().Error("The rotation failed: %v", err)
	r.Log().Info("Restoring the old files")
	rerr := s.restoreInline(ctx, r)
	b.Restored = rerr == nil
	if rerr != nil {
		r.Log().Error("The restore failed too: %v. The server may hold new files; its old credentials are still the ones Proxier serves. Use Redeploy to put the current files back.", rerr)
	} else {
		r.Log().Info("The old files are back and the old values work")
	}
	if serr := r.SavePayload(context.WithoutCancel(ctx), b); serr != nil {
		r.Log().Warn("Could not note the restore in the job: %v", serr)
	}
	return err
}

func (s *Service) rotateCommit(ctx context.Context, r *jobs.Run) error {
	c, pending, err := s.loadRotation(ctx, r, true)
	if err != nil || len(pending) == 0 {
		if err == nil {
			r.Log().Info("The new values are in force already")
		}
		return err
	}
	dep, hasDep, err := store.RunningDeployment(ctx, s.DB.R, c.Srv.ID, "rotate")
	if err != nil {
		return err
	}
	epRows := sealed.SealEndpoints(s.Vault, c.Srv.ID, c.Eps)
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := db.At(s.Now())
		keys, err := store.CommitPending(ctx, tx, c.Srv.ID, now)
		if err == nil {
			err = store.ReplaceEndpoints(ctx, tx, c.Srv.ID, epRows, now)
		}
		if err == nil && hasDep {
			err = store.FinishDeployment(ctx, tx, dep.ID, "succeeded", "", now)
		}
		if err == nil {
			err = s.recordEvent(ctx, tx, c.Srv.ID, "server.credentials_rotated", r.Info().Actor(), map[string]any{"keys": keys})
		}
		return err
	})
}

func (s *Service) restoreInline(ctx context.Context, r *jobs.Run) (err error) {
	c, _, err := s.loadRotation(ctx, r, false)
	if err != nil || c.Cur == nil {
		return cmp.Or(err, jobs.Permanent(errors.New("the server has no current files to restore")))
	}
	defer func() {
		if cerr := s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.ClearPending(ctx, tx, c.Srv.ID) }); cerr != nil && err == nil {
			err = cerr
		}
	}()
	for _, fn := range []func(context.Context, *jobs.Run, *computed) error{
		s.restoreUploadFiles, s.runSteps,
		func(ctx context.Context, r *jobs.Run, c *computed) error {
			return s.proxyTestStored(ctx, r, c, "Testing the old credentials through every endpoint")
		},
		func(ctx context.Context, r *jobs.Run, c *computed) error { return s.finishRestore(ctx, r, c, false) },
	} {
		if err = fn(ctx, r, c); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) restoreUploadFiles(ctx context.Context, r *jobs.Run, c *computed) error {
	cur := c.Cur
	depID, err := provision.OpenDeployment(ctx, s.DB, s.Vault, s.Now(), c.Srv.ID, "restore", cur.Dep.TemplateVersion, cur.Dep.Params, r.Info().ID, cur.Secrets, false)
	if err != nil {
		return err
	}
	files := make([]remote.File, 0, len(cur.Files))
	for _, p := range slices.Sorted(maps.Keys(cur.Files)) {
		files = append(files, cur.Files[p])
	}
	later, err := store.UploadedAfter(ctx, s.DB.R, c.Srv.ID, cur.Dep.ID)
	if err != nil {
		return err
	}
	var extra []string
	seen := map[string]bool{}
	for _, d := range later {
		rows, err := store.DeployedFiles(ctx, s.DB.R, d.ID)
		if err != nil {
			return err
		}
		for _, f := range rows {
			if _, ok := cur.Files[f.Path]; !ok && !seen[f.Path] {
				seen[f.Path] = true
				extra = append(extra, f.Path)
			}
		}
	}
	r.Log().Info("Uploading the %d files of the current deployment again", len(files))
	return s.uploadAndStore(ctx, r, c, depID, files, extra, files, len(files))
}

func (s *Service) finishRestore(ctx context.Context, r *jobs.Run, c *computed, record bool) error {
	dep, ok, err := store.RunningDeployment(ctx, s.DB.R, c.Srv.ID, "restore")
	if err != nil {
		return err
	}
	var depID int64
	var pl map[string]any
	if ok {
		depID = dep.ID
		if record {
			pl = map[string]any{"kind": "restore", "from_version": c.Srv.TemplateVersion, "to_version": c.Srv.TemplateVersion, "files_changed": dep.FilesChanged}
		}
	}
	return s.finishDep(ctx, r, depID, c.Srv.ID, pl, func(tx *sqlx.Tx) error { return store.ClearPending(ctx, tx, c.Srv.ID) })
}

// --- additional addresses

func (s *Service) Addresses(ctx context.Context, serverID int64) ([]store.Address, error) {
	return store.ServerAddresses(ctx, s.DB.R, serverID)
}

func (s *Service) AddAddress(ctx context.Context, serverID int64, ip, hostname, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		srv, err := s.activeServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		have, err := store.ServerAddresses(ctx, tx, serverID)
		if err != nil {
			return err
		}
		used := provision.NewAddressSet(srv.IP, srv.ManagementHostname, srv.ProxyHostname)
		for _, a := range have {
			used.IPs[a.IP], used.Hosts[a.Hostname] = true, true
		}
		ip, hostname, errs := provision.CheckAddress(ctx, tx, srv.ID, used, strings.TrimSpace(ip), hostname)
		if len(errs) > 0 {
			return errs
		}
		if _, err := store.InsertAddress(ctx, tx, srv.ID, ip, hostname, db.At(s.Now())); err != nil {
			return err
		}
		return s.recordEvent(ctx, tx, srv.ID, "server.address_added", actor, map[string]any{"ip": ip, "hostname": hostname})
	})
}

func (s *Service) RemoveAddress(ctx context.Context, serverID, addressID int64, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		srv, err := s.activeServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		addrs, err := store.ServerAddresses(ctx, tx, serverID)
		if err != nil {
			return err
		}
		addr, err := store.GetAddress(ctx, tx, serverID, addressID)
		if err != nil {
			return err
		}
		if len(addrs) > 0 && addr.Position != addrs[len(addrs)-1].Position {
			return FieldErrors{"address": {Key: "servers.err.addr_remove_last"}}
		}
		if ok, err := store.DeleteAddress(ctx, tx, serverID, addressID); err != nil || !ok {
			return cmp.Or(err, store.ErrNotFound)
		}
		return s.recordEvent(ctx, tx, srv.ID, "server.address_removed", actor, map[string]any{"ip": addr.IP, "hostname": addr.Hostname})
	})
}

// --- rolling upgrades

func rolloutSkip(srv store.Server, toVersion int) string {
	if srv.State != "active" || srv.Retiring() {
		return "servers.rollout.skip.not_active"
	}
	if srv.TemplateVersion == toVersion {
		return "servers.rollout.skip.current"
	}
	return ""
}

func rolloutSubject(id int64) events.Subject {
	return events.Subject{Type: "rollout", ID: strconv.FormatInt(id, 10)}
}

func (s *Service) PlanRollout(ctx context.Context, serverIDs []int64) ([]RolloutItemPlan, error) {
	return s.PlanRolloutWith(ctx, serverIDs, nil)
}

func (s *Service) PlanRolloutWith(ctx context.Context, serverIDs []int64, params map[int64]map[string]string) ([]RolloutItemPlan, error) {
	items, _, _, err := s.planRollout(ctx, serverIDs, params)
	if err != nil {
		return nil, err
	}
	out := make([]RolloutItemPlan, len(items))
	for i, it := range items {
		out[i] = it.plan
	}
	return out, nil
}

func (s *Service) planRollout(ctx context.Context, serverIDs []int64, params map[int64]map[string]string) ([]plannedRolloutItem, int64, int, error) {
	if len(serverIDs) == 0 {
		return nil, 0, 0, ErrNothingToRoll
	}
	var srvs []store.Server
	seen := map[int64]bool{}
	for _, id := range serverIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		srv, err := store.GetServer(ctx, s.DB.R, id)
		if err != nil {
			return nil, 0, 0, err
		}
		if len(srvs) > 0 && srv.TemplateID != srvs[0].TemplateID {
			return nil, 0, 0, ErrMixedTemplates
		}
		srvs = append(srvs, srv)
	}
	info, err := s.Templates.Get(ctx, srvs[0].TemplateID)
	if err != nil || info.DefaultVersion == 0 {
		return nil, 0, 0, cmp.Or(err, errors.New("the template has no default version"))
	}
	ver := info.DefaultVersion
	slices.SortFunc(srvs, func(a, b store.Server) int { return cmp.Compare(a.Name, b.Name) })
	out := make([]plannedRolloutItem, 0, len(srvs))
	for _, srv := range srvs {
		it := plannedRolloutItem{plan: RolloutItemPlan{ServerID: srv.ID, Name: srv.Name, From: srv.TemplateVersion, To: ver, Skip: rolloutSkip(srv, ver)}}
		if it.plan.Skip == "" {
			c, err := s.compute(ctx, srv, Target{Kind: KindUpgrade, Version: ver, Params: params[srv.ID]}, nil)
			var re *RenderError
			if errors.As(err, &re) {
				it.plan.Problem = re.Message
			} else if err != nil {
				return nil, 0, 0, err
			} else {
				it.comp, it.plan.FilesChanged, it.plan.MissingParams = c, len(c.Plan.Files), c.Plan.MissingParams
			}
		}
		out = append(out, it)
	}
	return out, srvs[0].TemplateID, ver, nil
}

func (s *Service) StartRollout(ctx context.Context, serverIDs []int64, params map[int64]map[string]string, actor string) (id int64, err error) {
	items, tpl, ver, err := s.planRollout(ctx, serverIDs, params)
	if err != nil {
		return 0, err
	}
	errs, pubs, secs := FieldErrors{}, make([]map[string]string, len(items)), make([]map[string]string, len(items))
	for i, it := range items {
		if it.plan.Skip != "" {
			continue
		}
		if it.plan.Problem != "" {
			return 0, ErrRolloutProblem
		}
		for k, m := range it.comp.Errs {
			errs["server."+strconv.FormatInt(it.plan.ServerID, 10)+"."+k] = m
		}
		pubs[i], secs[i] = splitParams(it.comp.Man, params[it.plan.ServerID])
	}
	if len(errs) > 0 {
		return 0, errs
	}
	err = provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		if id, err = store.InsertRollout(ctx, tx, tpl, ver, actor, db.At(s.Now())); err != nil {
			return err
		}
		var names []string
		for i, it := range items {
			row := store.RolloutItem{
				RolloutID: id, Position: i, ServerID: it.plan.ServerID, FromVersion: it.plan.From,
				Params: provision.MarshalParams(pubs[i]), ParamsSecret: sealed.SealRolloutParams(s.Vault, id, i, secs[i]), State: "waiting",
			}
			if it.plan.Skip != "" {
				row.State, row.Error = "skipped", it.plan.Skip
			} else {
				names = append(names, it.plan.Name)
			}
			if err := store.InsertRolloutItem(ctx, tx, row); err != nil {
				return err
			}
		}
		if _, err := s.Events.Record(ctx, tx, events.Event{Type: "server.rollout_started", Subject: rolloutSubject(id), Actor: actor, Payload: map[string]any{"servers": names, "to_version": ver}}); err != nil {
			return err
		}
		ro, err := store.GetRollout(ctx, tx, id)
		if err != nil {
			return err
		}
		return s.advance(ctx, tx, ro, actor)
	})
	return id, err
}

func (s *Service) advance(ctx context.Context, tx *sqlx.Tx, ro store.Rollout, actor string) error {
	if ro.State != "running" {
		return nil
	}
	items, err := store.RolloutItems(ctx, tx, ro.ID)
	if err != nil || slices.ContainsFunc(items, func(it store.RolloutItem) bool { return it.State == "running" }) {
		return err
	}
	for _, it := range items {
		if it.State != "waiting" {
			continue
		}
		srv, err := store.GetServer(ctx, tx, it.ServerID)
		if err != nil {
			return err
		}
		if skip := rolloutSkip(srv, ro.ToVersion); skip != "" {
			if err := store.SetRolloutItem(ctx, tx, ro.ID, it.Position, "skipped", 0, skip); err != nil {
				return err
			}
			continue
		}
		secret, err := sealed.OpenRolloutParams(s.Vault, ro.ID, it.Position, it.ParamsSecret)
		if err != nil {
			return err
		}
		jobID, err := s.enqueueDeployJob(ctx, tx, srv.ID, KindUpgrade, ro.ID, ro.ToVersion, false, "", store.ParseParams(it.Params), secret, actor)
		if err != nil {
			return err
		}
		return store.SetRolloutItem(ctx, tx, ro.ID, it.Position, "running", jobID, "")
	}
	if err := store.SetRolloutState(ctx, tx, ro.ID, "done"); err != nil {
		return err
	}
	return s.finishRollout(ctx, tx, ro.ID, actor)
}

func (s *Service) finishRollout(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error {
	ro, err := store.GetRollout(ctx, tx, id)
	if err != nil || ro.State == "running" {
		return err
	}
	items, err := store.RolloutItems(ctx, tx, id)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, it := range items {
		if it.State == "running" {
			return nil
		}
		counts[it.State]++
	}
	if first, err := store.FinishRollout(ctx, tx, id, db.At(s.Now())); err != nil || !first {
		return err
	}
	_, err = s.Events.Record(ctx, tx, events.Event{Type: "server.rollout_finished", Subject: rolloutSubject(id), Actor: actor,
		Payload: map[string]any{"state": ro.State, "done": counts["done"], "failed": counts["failed"], "not_started": counts["waiting"], "skipped": counts["skipped"]}})
	return err
}

func (s *Service) StopRollout(ctx context.Context, id int64, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		ro, err := store.GetRollout(ctx, tx, id)
		if err != nil {
			return err
		}
		if ro.State != "running" {
			return ErrNotAllowed
		}
		if err := store.SetRolloutState(ctx, tx, id, "cancelled"); err != nil {
			return err
		}
		return s.finishRollout(ctx, tx, id, actor)
	})
}

func (s *Service) Subscriber() events.Subscriber {
	return events.Subscriber{Name: SubscriberName, Types: []string{"server.redeployed", "server.redeploy_failed"}, Handle: s.onRolloutEvent}
}

func (s *Service) onRolloutEvent(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
	rid := payloadInt(e.Payload["rollout"])
	rest, ok := strings.CutPrefix(e.Actor, "job:")
	jobID, err := strconv.ParseInt(rest, 10, 64)
	if rid == 0 || !ok || err != nil {
		return nil
	}
	ro, err := store.GetRollout(ctx, tx, rid)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	it, found, err := store.RolloutItemForJob(ctx, tx, rid, jobID)
	if err != nil || !found || it.State != "running" {
		return err
	}
	if e.Type == "server.redeployed" {
		if err := store.SetRolloutItem(ctx, tx, rid, it.Position, "done", 0, ""); err != nil {
			return err
		}
		if err := s.advance(ctx, tx, ro, events.ActorSystem); err != nil {
			return err
		}
		return s.finishRollout(ctx, tx, rid, events.ActorSystem)
	}
	msg, _ := e.Payload["error"].(string)
	if cancelled, _ := e.Payload["cancelled"].(bool); cancelled {
		msg = "cancelled"
	}
	if err := store.SetRolloutItem(ctx, tx, rid, it.Position, "failed", 0, msg); err != nil {
		return err
	}
	if ro.State == "running" {
		if err := store.SetRolloutState(ctx, tx, rid, "stopped"); err != nil {
			return err
		}
	}
	return s.finishRollout(ctx, tx, rid, events.ActorSystem)
}

func payloadInt(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	}
	return 0
}
