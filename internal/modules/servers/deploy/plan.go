package deploy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/gen"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

const (
	KindRedeploy = "redeploy"
	KindUpgrade  = "upgrade"
	KindParams   = "params"
)

// Target is what a plan renders: a version of the server's template with parameter values.
type Target struct {
	Kind    string
	Version int
	Params  map[string]string
	Force   bool
}

// FileChange is one file that differs from the server's current files.
type FileChange struct {
	Path, Change     string
	ModeFrom, ModeTo fs.FileMode
	Diff             string
	SecretOnly       bool
	OldSize, NewSize int
}

// EndpointChange is an endpoint of the target compared with the stored one.
type EndpointChange struct {
	Key, Change string
	URIChanged  bool
}

// Plan is what a redeploy would do, compared with the server's current files.
type Plan struct {
	ServerID               int64
	Kind                   string
	FromVersion, ToVersion int
	Force                  bool
	Files                  []FileChange
	UploadCount            int
	NewGenerated           []string
	Endpoints              []EndpointChange
	ParamsAdded            []string
	ParamsRemoved          []string
	ParamsChanged          []string
	MissingParams          []string
	Steps                  []string
	Warnings               []Msg
	Problems               FieldErrors
	Empty                  bool
	Hash                   string
}

// RenderError is a version that does not render for the server.
type RenderError struct{ Message string }

func (e *RenderError) Error() string { return "rendering the template: " + e.Message }

// CheckSetup is what health checks and retirement need of a server's template version.
type CheckSetup struct {
	Server       store.Server
	Dir          string
	Checks       []manifest.Check
	ProxyTestURL string
	Uninstall    []manifest.Step
}

// --- secret masking

// Secrets are a server's secret values by key.
type Secrets map[string][]string

// Add records value under key; empty or duplicate values are ignored.
func (s Secrets) Add(key, value string) {
	if value != "" && !slices.Contains(s[key], value) {
		s[key] = append(s[key], value)
	}
}

// AddAll records every value of m.
func (s Secrets) AddAll(m map[string]string) {
	for k, v := range m {
		s.Add(k, v)
	}
}

func (s Secrets) merge(other Secrets) {
	for k, vals := range other {
		for _, v := range vals {
			s.Add(k, v)
		}
	}
}

// Masker replaces secret values in file contents by placeholders, longest value first.
type Masker struct{ r *strings.Replacer }

// NewMasker builds a masker; values missing on other are tagged with side ("old" or "new").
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
		if d := cmp.Compare(len(b.value), len(a.value)); d != 0 {
			return d
		}
		return cmp.Compare(a.value, b.value)
	})
	args := make([]string, 0, 2*len(pairs))
	for _, p := range pairs {
		args = append(args, p.value, p.ph)
	}
	return Masker{r: strings.NewReplacer(args...)}
}

// Apply returns b with every secret replaced.
func (m Masker) Apply(b []byte) []byte {
	if m.r == nil {
		return b
	}
	return []byte(m.r.Replace(string(b)))
}

// Mask is the masker of one side with nothing to compare against.
func Mask(s Secrets) Masker { return NewMasker(s, nil, "") }

// --- plan computation

type current struct {
	Dep     store.Deployment
	Files   map[string]curFile
	Secrets sealed.DeploymentSecrets
}

type curFile struct {
	Mode    fs.FileMode
	Content []byte
}

func mix(h hash.Hash, format string, args ...any) { _, _ = fmt.Fprintf(h, format, args...) }

func (s *Service) loadCurrent(ctx context.Context, serverID int64) (*current, error) {
	dep, ok, err := store.CurrentDeployment(ctx, s.DB.R, serverID)
	if err != nil || !ok {
		return nil, err
	}
	rows, err := store.DeployedFiles(ctx, s.DB.R, dep.ID)
	if err != nil {
		return nil, err
	}
	c := &current{Dep: dep, Files: make(map[string]curFile, len(rows))}
	for _, r := range rows {
		b, err := sealed.OpenFile(s.Vault, dep.ID, r.Path, r.Content)
		if err != nil {
			return nil, err
		}
		c.Files[r.Path] = curFile{Mode: fs.FileMode(r.Mode), Content: b}
	}
	if c.Secrets, err = sealed.OpenDeploymentSecrets(s.Vault, dep.ID, dep.ParamsSecret); err != nil {
		return nil, err
	}
	return c, nil
}

type computed struct {
	Srv                 store.Server
	Slug                string
	Target              Target
	Addrs               []render.Address
	Man, CurMan         *manifest.Manifest
	Public, Secret      map[string]string
	Gen, OldGen         map[string]string
	Created             []string
	Rendered            *render.Rendered
	Eps                 []endpoint.Endpoint
	Cur                 *current
	Upload              []remote.File
	Remove              []string
	Plan                Plan
	Errs                FieldErrors
	currentSecretParams map[string]string
	hash                hash.Hash
	filesChanged        int
}

func (c *computed) renderContext() render.Context {
	all := make(map[string]string, len(c.Public)+len(c.Secret))
	maps.Copy(all, c.Public)
	maps.Copy(all, c.Secret)
	params := map[string]any{}
	for _, p := range c.Man.Parameters {
		if raw, ok := all[p.Key]; ok {
			params[p.Key] = render.ParamValue(p, raw)
		}
	}
	ctry, loc := render.Where(c.Srv.Country, c.Srv.Prefix())
	return render.Context{
		Server: render.Server{
			Name: c.Srv.Name, Number: c.Srv.Number, IP: c.Srv.IP, SSHIP: c.Srv.ConnectIP(), SSHPort: c.Srv.SSHPort,
			Country: ctry, Location: loc, ManagementHostname: c.Srv.ManagementHostname, ProxyHostname: c.Srv.ProxyHostname,
		},
		Addresses: c.Addrs, Params: params, Gen: c.Gen,
		Template: render.Template{Slug: c.Slug, Version: c.Plan.ToVersion},
	}
}

func (s *Service) parseVersion(ctx context.Context, templateID int64, n int) (*manifest.Manifest, map[string][]byte, error) {
	v, err := s.Templates.Version(ctx, templateID, n)
	if err != nil {
		return nil, nil, fmt.Errorf("load template version %d: %w", n, err)
	}
	m, fs := manifest.Parse(v.Files[manifest.Name])
	if m == nil {
		return nil, nil, fmt.Errorf("the manifest of version %d does not parse: %v", n, fs)
	}
	return m, v.Files, nil
}

func (s *Service) prepareComputed(ctx context.Context, srv store.Server, t Target, genOverlay map[string]string, ensureGen bool) (*computed, map[string][]byte, error) {
	tpl, err := store.GetTemplate(ctx, s.DB.R, srv.TemplateID)
	if err != nil {
		return nil, nil, err
	}
	t.Version = cmp.Or(t.Version, srv.TemplateVersion)
	if t.Kind == "" {
		t.Kind = KindRedeploy
		if t.Version != srv.TemplateVersion {
			t.Kind = KindUpgrade
		}
	}
	c := &computed{
		Srv: srv, Slug: tpl.Slug, Target: t, Errs: FieldErrors{},
		Plan: Plan{ServerID: srv.ID, Kind: t.Kind, FromVersion: srv.TemplateVersion, ToVersion: t.Version, Force: t.Force},
	}
	extra, err := store.ServerAddresses(ctx, s.DB.R, srv.ID)
	if err != nil {
		return nil, nil, err
	}
	c.Addrs = provision.RenderAddresses(srv, extra)
	var tplFiles map[string][]byte
	if c.Man, tplFiles, err = s.parseVersion(ctx, srv.TemplateID, t.Version); err != nil {
		return nil, nil, err
	}
	if t.Version == srv.TemplateVersion {
		c.CurMan = c.Man
	} else if m, _, err := s.parseVersion(ctx, srv.TemplateID, srv.TemplateVersion); err == nil {
		c.CurMan = m
	}
	if err := s.computeParams(ctx, c); err != nil {
		return nil, nil, err
	}
	rows, err := store.GeneratedValues(ctx, s.DB.R, srv.ID)
	if err != nil {
		return nil, nil, err
	}
	if c.OldGen, err = sealed.OpenGenerated(s.Vault, srv.ID, rows); err != nil {
		return nil, nil, err
	}
	if ensureGen {
		if c.Gen, c.Created, err = gen.Ensure(c.Man.Generated, c.OldGen); err != nil {
			return nil, nil, err
		}
		maps.Copy(c.Gen, genOverlay)
		c.Plan.NewGenerated = slices.Clone(c.Created)
	} else {
		c.Gen = c.OldGen
	}
	return c, tplFiles, nil
}

func (s *Service) compute(ctx context.Context, srv store.Server, t Target, genOverlay map[string]string) (*computed, error) {
	c, tplFiles, err := s.prepareComputed(ctx, srv, t, genOverlay, true)
	if err != nil {
		return nil, err
	}
	if c.Cur, err = s.loadCurrent(ctx, srv.ID); err != nil {
		return nil, err
	}
	rendered, fs := render.Render(c.Man, tplFiles, c.renderContext())
	var findings []string
	for _, f := range fs {
		if f.Severity == "error" {
			findings = append(findings, f.String())
		}
	}
	if len(findings) > 0 {
		return nil, &RenderError{Message: strings.Join(findings, "; ")}
	}
	c.Rendered = rendered
	s.diffFiles(c)
	if err := s.diffEndpoints(ctx, c); err != nil {
		return nil, err
	}
	s.finishPlan(c)
	return c, nil
}

func (s *Service) computeParams(ctx context.Context, c *computed) error {
	srv, t := c.Srv, c.Target
	secretStored, err := sealed.OpenParams(s.Vault, srv.ID, srv.ParamsSecret)
	if err != nil {
		return err
	}
	c.currentSecretParams = secretStored
	stored := store.ParseParams(srv.Params)
	maps.Copy(stored, secretStored)

	declared := make(map[string]manifest.Parameter, len(c.Man.Parameters))
	for _, p := range c.Man.Parameters {
		declared[p.Key] = p
	}
	oldDeclared := map[string]manifest.Parameter{}
	if c.CurMan != nil {
		for _, p := range c.CurMan.Parameters {
			oldDeclared[p.Key] = p
		}
	}

	c.Public, c.Secret = map[string]string{}, map[string]string{}
	for k, v := range stored {
		if _, ok := declared[k]; ok {
			continue
		}
		if _, sec := secretStored[k]; sec {
			c.Secret[k] = v
		} else {
			c.Public[k] = v
		}
	}
	for _, p := range c.Man.Parameters {
		raw, given := t.Params[p.Key]
		if !given || p.Secret && strings.TrimSpace(raw) == "" && stored[p.Key] != "" {
			raw = stored[p.Key]
		}
		raw = strings.TrimSpace(raw)
		if raw == "" && p.Default != nil {
			raw = *p.Default
		}
		oldP, wasDeclared := oldDeclared[p.Key]
		if _, hadBefore := stored[p.Key]; !wasDeclared && !hadBefore {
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
		if wasDeclared {
			oldVal := strings.TrimSpace(stored[p.Key])
			if oldVal == "" && oldP.Default != nil {
				oldVal = *oldP.Default
			}
			if oldVal != raw {
				c.Plan.ParamsChanged = append(c.Plan.ParamsChanged, p.Key)
			}
		}
	}
	for k := range oldDeclared {
		if _, ok := declared[k]; !ok {
			c.Plan.ParamsRemoved = append(c.Plan.ParamsRemoved, k)
		}
	}
	slices.Sort(c.Plan.ParamsAdded)
	slices.Sort(c.Plan.ParamsRemoved)
	slices.Sort(c.Plan.ParamsChanged)
	slices.Sort(c.Plan.MissingParams)
	return nil
}

func (c *computed) secrets() (old, new Secrets) {
	old, new = Secrets{}, Secrets{}
	old.AddAll(c.OldGen)
	old.AddAll(c.currentSecretParams)
	if c.Cur != nil {
		old.AddAll(c.Cur.Secrets.Gen)
		old.AddAll(c.Cur.Secrets.Params)
	}
	new.AddAll(c.Gen)
	new.AddAll(c.Secret)
	return old, new
}

// DiffMaskers returns maskers for comparing two deployments of a server.
func (s *Service) DiffMaskers(ctx context.Context, srv store.Server, prev, cur store.Deployment) (oldMask, newMask Masker, err error) {
	now, err := s.StoredSecrets(ctx, srv, nil)
	if err != nil {
		return oldMask, newMask, err
	}
	own := func(d store.Deployment) (Secrets, error) {
		ds, err := sealed.OpenDeploymentSecrets(s.Vault, d.ID, d.ParamsSecret)
		if err != nil {
			return nil, err
		}
		out := Secrets{}
		out.AddAll(ds.Gen)
		out.AddAll(ds.Params)
		return out, nil
	}
	a, err := own(prev)
	if err != nil {
		return oldMask, newMask, err
	}
	b, err := own(cur)
	if err != nil {
		return oldMask, newMask, err
	}
	withNow := func(x Secrets) Secrets {
		out := Secrets{}
		out.merge(x)
		out.merge(now)
		return out
	}
	return NewMasker(withNow(a), b, "old"), NewMasker(withNow(b), a, "new"), nil
}

// StoredSecrets returns every secret value that may appear in a deployment's files.
func (s *Service) StoredSecrets(ctx context.Context, srv store.Server, dep *store.Deployment) (Secrets, error) {
	out := Secrets{}
	rows, err := store.GeneratedValues(ctx, s.DB.R, srv.ID)
	if err != nil {
		return nil, err
	}
	gens, err := sealed.OpenGenerated(s.Vault, srv.ID, rows)
	if err != nil {
		return nil, err
	}
	out.AddAll(gens)
	if pend, err := sealed.OpenPending(s.Vault, srv.ID, rows); err == nil {
		out.AddAll(pend)
	}
	params, err := sealed.OpenParams(s.Vault, srv.ID, srv.ParamsSecret)
	if err != nil {
		return nil, err
	}
	out.AddAll(params)
	if dep != nil {
		ds, err := sealed.OpenDeploymentSecrets(s.Vault, dep.ID, dep.ParamsSecret)
		if err != nil {
			return nil, err
		}
		out.AddAll(ds.Gen)
		out.AddAll(ds.Params)
	}
	return out, nil
}

func (s *Service) diffFiles(c *computed) {
	oldSecrets, newSecrets := c.secrets()
	oldMask := NewMasker(oldSecrets, newSecrets, "old")
	newMask := NewMasker(newSecrets, oldSecrets, "new")

	var curFiles map[string]curFile
	if c.Cur != nil {
		curFiles = c.Cur.Files
	}
	rendered := make(map[string]render.RenderedFile, len(c.Rendered.Files))
	for _, f := range c.Rendered.Files {
		rendered[f.Path] = f
	}
	hash := sha256.New()
	var changed int
	for _, p := range slices.Sorted(maps.Keys(rendered)) {
		f := rendered[p]
		old, had := curFiles[p]
		change := ""
		switch {
		case !had:
			change = templates.Added
		case !bytes.Equal(old.Content, f.Content) || old.Mode.Perm() != f.Mode.Perm():
			change = templates.Changed
		}
		if c.Target.Force || change != "" {
			c.Upload = append(c.Upload, remote.File{Path: p, Mode: f.Mode, Content: f.Content})
		}
		if change == "" {
			continue
		}
		changed++
		fc := FileChange{Path: p, Change: change, ModeFrom: old.Mode.Perm(), ModeTo: f.Mode.Perm(), OldSize: len(old.Content), NewSize: len(f.Content)}
		oldMasked, newMasked := oldMask.Apply(old.Content), newMask.Apply(f.Content)
		if !had {
			oldMasked = nil
		}
		for _, d := range templates.Diff(map[string][]byte{p: oldMasked}, map[string][]byte{p: newMasked}) {
			fc.Diff = d.Unified
			if had && d.Change == templates.Unchanged && !bytes.Equal(old.Content, f.Content) {
				fc.SecretOnly = true
			}
		}
		c.Plan.Files = append(c.Plan.Files, fc)
		mix(hash, "file %s %s %o>%o %x\n", p, change, old.Mode.Perm(), f.Mode.Perm(), sha256.Sum256(newMasked))
	}
	for _, p := range slices.Sorted(maps.Keys(curFiles)) {
		if _, ok := rendered[p]; ok {
			continue
		}
		old := curFiles[p]
		c.Remove = append(c.Remove, p)
		changed++
		fc := FileChange{Path: p, Change: templates.Removed, ModeFrom: old.Mode.Perm(), OldSize: len(old.Content)}
		for _, d := range templates.Diff(map[string][]byte{p: oldMask.Apply(old.Content)}, nil) {
			fc.Diff = d.Unified
		}
		c.Plan.Files = append(c.Plan.Files, fc)
		mix(hash, "removed %s\n", p)
	}
	slices.SortFunc(c.Plan.Files, func(a, b FileChange) int { return cmp.Compare(a.Path, b.Path) })
	c.Plan.UploadCount, c.hash, c.filesChanged = len(c.Upload), hash, changed
}

func (s *Service) diffEndpoints(ctx context.Context, c *computed) error {
	eps, err := sealed.Endpoints(c.Rendered.Endpoints, country.Flag(c.Srv.Country), country.Name(c.Srv.Country, "en"), c.Srv.Number)
	if err != nil {
		return err
	}
	c.Eps = eps
	rows, err := store.Endpoints(ctx, s.DB.R, c.Srv.ID)
	if err != nil {
		return err
	}
	stored, err := sealed.OpenEndpoints(s.Vault, rows)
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
	p.Empty = !p.Force && len(p.Files) == 0 && len(p.Endpoints) == 0 && p.FromVersion == p.ToVersion &&
		len(p.ParamsChanged) == 0 && len(p.ParamsAdded) == 0 && len(p.ParamsRemoved) == 0 && len(p.NewGenerated) == 0
	p.Steps = []string{StepConnect}
	if len(p.NewGenerated) > 0 {
		p.Steps = append(p.Steps, StepGenerated)
	}
	p.Steps = append(p.Steps, StepUpload, StepRedeploy, StepEndpoints, StepSelfCheck, StepProxyTest, StepRecord)

	h := c.hash
	mix(h, "server %d %s %d>%d force=%v\n", p.ServerID, p.Kind, p.FromVersion, p.ToVersion, p.Force)
	mix(h, "new %s\n", strings.Join(p.NewGenerated, ","))
	for _, e := range p.Endpoints {
		mix(h, "endpoint %s %s %v\n", e.Key, e.Change, e.URIChanged)
	}
	mix(h, "params +%s -%s ~%s\n", strings.Join(p.ParamsAdded, ","), strings.Join(p.ParamsRemoved, ","), strings.Join(p.ParamsChanged, ","))
	p.Hash = hex.EncodeToString(h.Sum(nil))
	if len(c.Errs) > 0 {
		p.Problems = c.Errs
	}
}

// Plan renders the target for the server and compares it with its current files.
func (s *Service) Plan(ctx context.Context, serverID int64, t Target) (Plan, error) {
	c, err := s.computeFor(ctx, serverID, t)
	if err != nil {
		return Plan{}, err
	}
	return c.Plan, nil
}

func (s *Service) computeFor(ctx context.Context, serverID int64, t Target) (*computed, error) {
	srv, err := s.activeServer(ctx, s.DB.R, serverID)
	if err != nil {
		return nil, err
	}
	return s.compute(ctx, srv, t, nil)
}

// RollBack returns the target that undoes the server's latest failed deployment.
func (s *Service) RollBack(ctx context.Context, serverID int64) (Target, error) {
	srv, err := s.activeServer(ctx, s.DB.R, serverID)
	if err != nil {
		return Target{}, err
	}
	latest, ok, err := store.LatestDeployment(ctx, s.DB.R, serverID)
	if err != nil {
		return Target{}, err
	}
	if !ok || latest.State != "failed" || !latest.Uploaded {
		return Target{}, ErrNoRollBack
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

// CanRollBack reports whether RollBack would answer.
func (s *Service) CanRollBack(ctx context.Context, serverID int64) bool {
	_, err := s.RollBack(ctx, serverID)
	return err == nil
}

func (p Plan) summarize() string {
	var added, changed, removed int
	for _, f := range p.Files {
		switch f.Change {
		case templates.Added:
			added++
		case templates.Changed:
			changed++
		case templates.Removed:
			removed++
		}
	}
	return fmt.Sprintf("%d files added, %d changed, %d removed; %d new generated values; %d endpoint changes", added, changed, removed, len(p.NewGenerated), len(p.Endpoints))
}

func marshalParams(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// --- check and retirement setups

// CheckSetup renders the version in force for the server with its stored parameters.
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

// StackNamesIP reports whether the version in force renders differently at ip than at srv.IP.
func (s *Service) StackNamesIP(ctx context.Context, serverID int64, ip string) (bool, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return false, err
	}
	now, err := s.compute(ctx, srv, Target{}, nil)
	if err != nil {
		return false, err
	}
	moved := srv
	moved.IP = ip
	then, err := s.compute(ctx, moved, Target{}, nil)
	if err != nil {
		return false, err
	}
	a, err := json.Marshal(now.Rendered)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(then.Rendered)
	return !bytes.Equal(a, b), err
}

// RetirementSetup renders only the uninstall steps so a broken file or endpoint never blocks cleanup.
func (s *Service) RetirementSetup(ctx context.Context, serverID int64) (CheckSetup, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return CheckSetup{}, err
	}
	c, _, err := s.prepareComputed(ctx, srv, Target{}, nil, false)
	if err != nil {
		return CheckSetup{}, err
	}
	renderCtx := c.renderContext()
	endpoints, _ := render.Render(&manifest.Manifest{Parameters: c.Man.Parameters, Endpoints: c.Man.Endpoints}, nil, renderCtx)
	renderCtx.Clients = render.ClientsOf(endpoints.Endpoints)
	rendered, findings := render.Render(&manifest.Manifest{Parameters: c.Man.Parameters, Steps: manifest.Steps{Uninstall: c.Man.Steps.Uninstall}}, nil, renderCtx)
	var problems []string
	for _, f := range findings {
		if f.Severity == "error" {
			problems = append(problems, f.String())
		}
	}
	if len(problems) > 0 {
		return CheckSetup{}, fmt.Errorf("render uninstall steps: %s", strings.Join(problems, "; "))
	}
	return CheckSetup{Server: srv, Dir: c.Man.Dir, Uninstall: rendered.Uninstall}, nil
}
