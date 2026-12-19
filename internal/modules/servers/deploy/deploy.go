package deploy

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

const (
	selfCheckAttempts = 4
	paramSecretPrefix = "param:"
)

type deployPayload struct {
	base
	ToVersion    int               `json:"to_version"`
	Params       map[string]string `json:"params,omitempty"`
	SecretParams []string          `json:"secret_params,omitempty"`
	Force        bool              `json:"force,omitempty"`
	PlanHash     string            `json:"plan_hash,omitempty"`
	Noop         bool              `json:"noop,omitempty"`
}

// Apply queues the job that carries out the target.
func (s *Service) Apply(ctx context.Context, serverID int64, t Target, planHash, actor string) (int64, error) {
	c, err := s.computeFor(ctx, serverID, t)
	if err != nil {
		return 0, err
	}
	if len(c.Errs) > 0 {
		return 0, c.Errs
	}
	if c.Plan.Empty {
		return 0, ErrNothingToChange
	}
	var id int64
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, err = s.enqueueDeploy(ctx, tx, c, planHash, 0, actor)
		return err
	})
	if err != nil {
		return 0, err
	}
	s.Jobs.Kick()
	return id, nil
}

func (s *Service) enqueueDeploy(ctx context.Context, tx *sqlx.Tx, c *computed, planHash string, rollout int64, actor string) (int64, error) {
	p := deployPayload{
		base:      base{ServerID: c.Srv.ID, Kind: c.Plan.Kind, Rollout: rollout},
		ToVersion: c.Plan.ToVersion, Force: c.Target.Force, PlanHash: planHash, Params: map[string]string{},
	}
	secrets := map[string]string{}
	for _, par := range c.Man.Parameters {
		v, ok := c.Target.Params[par.Key]
		if !ok {
			continue
		}
		if par.Secret {
			secrets[paramSecretPrefix+par.Key] = v
			p.SecretParams = append(p.SecretParams, par.Key)
		} else {
			p.Params[par.Key] = v
		}
	}
	e, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobDeploy, Payload: p, Secrets: secrets, ResourceKey: serverKey(c.Srv.ID), CreatedBy: actor,
	})
	return e.ID, err
}

func (s *Service) loadDeploy(ctx context.Context, r *jobs.Run) (*computed, deployPayload, error) {
	var p deployPayload
	if err := r.Payload(&p); err != nil {
		return nil, p, err
	}
	srv, err := s.activeServerForJob(ctx, p.ServerID)
	if err != nil {
		return nil, p, err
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
	c, err := s.compute(ctx, srv, t, nil)
	if err != nil {
		return nil, p, err
	}
	s.redact(r, c)
	return c, p, nil
}

func (s *Service) redact(r *jobs.Run, c *computed) {
	for _, v := range c.Gen {
		r.Log().Redact(v)
	}
	for _, v := range c.Secret {
		r.Log().Redact(v)
	}
}

func (s *Service) uploadedStep(name string, fn func(context.Context, *jobs.Run, *computed, deployPayload, store.Deployment) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		c, p, dep, err := s.loadUploaded(ctx, r)
		if err != nil || p.Noop {
			return err
		}
		return fn(ctx, r, c, p, dep)
	})
}

func (s *Service) deployConnect(ctx context.Context, r *jobs.Run) error {
	var p deployPayload
	if err := r.Payload(&p); err != nil {
		return err
	}
	srv, err := s.activeServerForJob(ctx, p.ServerID)
	if err != nil {
		return err
	}
	return s.withSSH(ctx, r, srv, func(c *sshx.Client, env remote.Env) error { return remote.VerifyAccess(ctx, env, c) })
}

func (s *Service) deployPlan(ctx context.Context, r *jobs.Run) error {
	c, p, err := s.loadDeploy(ctx, r)
	if err != nil {
		return err
	}
	if p.PlanHash != "" && c.Plan.Hash != p.PlanHash {
		r.Log().Warn("The plan was recomputed: %s", c.Plan.summarize())
	} else {
		r.Log().Info("Plan: %s", c.Plan.summarize())
	}
	if len(c.Errs) > 0 {
		return jobs.Permanent(c.Errs)
	}
	if c.Plan.Empty {
		r.Log().Info("Nothing to change any more; the job does nothing")
		p.Noop = true
		return r.SavePayload(ctx, p)
	}
	return nil
}

func (s *Service) deployGenerated(ctx context.Context, r *jobs.Run) error {
	c, p, err := s.loadDeploy(ctx, r)
	if err != nil || p.Noop {
		return err
	}
	if len(c.Created) == 0 {
		r.Log().Info("No generated value to create")
		return nil
	}
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, k := range c.Created {
			if err := store.PutGenerated(ctx, tx, c.Srv.ID, k, sealed.SealGen(s.Vault, c.Srv.ID, k, c.Gen[k]), db.At(s.Now())); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	r.Log().Info("Generated %d values: %s", len(c.Created), strings.Join(c.Created, ", "))
	return nil
}

func (s *Service) openDeploymentRecord(ctx context.Context, r *jobs.Run, serverID int64, kind string, version int, params string, secrets sealed.DeploymentSecrets, checkOwner bool) (int64, error) {
	if dep, ok, err := store.RunningDeployment(ctx, s.DB.R, serverID, kind); err != nil {
		return 0, err
	} else if ok {
		if checkOwner && dep.JobID.Int64 != r.Info().ID {
			return 0, jobs.Permanent(errors.New("another job has an unfinished deployment on this server"))
		}
		return dep.ID, nil
	}
	var id int64
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, err = store.InsertDeployment(ctx, tx, store.Deployment{
			ServerID: serverID, Kind: kind, TemplateVersion: version, Params: params, JobID: nullInt(r.Info().ID),
		}, db.At(s.Now()))
		if err != nil {
			return err
		}
		if blob := sealed.SealDeploymentSecrets(s.Vault, id, secrets); blob != nil {
			return store.SetDeploymentParamsSecret(ctx, tx, id, blob)
		}
		return nil
	})
	return id, err
}

func (s *Service) openDeployment(ctx context.Context, r *jobs.Run, c *computed, kind string) (int64, error) {
	return s.openDeploymentRecord(ctx, r, c.Srv.ID, kind, c.Plan.ToVersion, marshalParams(c.Public), sealed.DeploymentSecrets{Params: c.Secret, Gen: c.Gen}, true)
}

func (s *Service) writeDeployedFiles(ctx context.Context, dep int64, files []remote.File, changed int) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		rows := make([]store.DeployedFile, len(files))
		for i, f := range files {
			rows[i] = store.DeployedFile{DeploymentID: dep, Path: f.Path, Mode: int(f.Mode.Perm()), SHA256: sum(f.Content),
				Content: sealed.SealFile(s.Vault, dep, f.Path, f.Content)}
		}
		if err := store.ReplaceDeployedFiles(ctx, tx, dep, rows); err != nil {
			return err
		}
		return store.SetDeploymentUploaded(ctx, tx, dep, changed)
	})
}

func (s *Service) storeFiles(ctx context.Context, dep int64, c *computed, changed int) error {
	files := make([]remote.File, len(c.Rendered.Files))
	for i, f := range c.Rendered.Files {
		files[i] = remote.File{Path: f.Path, Mode: f.Mode, Content: f.Content}
	}
	return s.writeDeployedFiles(ctx, dep, files, changed)
}

func (s *Service) deployUpload(ctx context.Context, r *jobs.Run) error {
	c, p, err := s.loadDeploy(ctx, r)
	if err != nil || p.Noop {
		return err
	}
	dep, err := s.openDeployment(ctx, r, c, p.Kind)
	if err != nil {
		return err
	}
	if err := s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error {
		_, err := remote.UploadFiles(ctx, env, conn, c.Man.Dir, c.Upload, c.Remove)
		return err
	}); err != nil {
		return err
	}
	changed := c.filesChanged
	if p.Force {
		changed = max(changed, len(c.Upload))
	}
	return s.storeFiles(ctx, dep, c, changed)
}

func (s *Service) runSteps(ctx context.Context, r *jobs.Run, c *computed) error {
	var steps []manifest.Step
	for _, st := range c.Rendered.Redeploy {
		if st.Kind != "base-bootstrap" && st.Kind != "upload-files" {
			steps = append(steps, st)
		}
	}
	return s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error {
		for i, st := range steps {
			r.Log().Info("Template step %d of %d: %s", i+1, len(steps), st.Kind)
			if err := remote.RunStep(ctx, env, conn, c.Man.Dir, st); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) loadUploaded(ctx context.Context, r *jobs.Run) (*computed, deployPayload, store.Deployment, error) {
	c, p, err := s.loadDeploy(ctx, r)
	if err != nil || p.Noop {
		return c, p, store.Deployment{}, err
	}
	d, ok, err := store.LatestDeployment(ctx, s.DB.R, p.ServerID)
	if err != nil {
		return nil, p, d, err
	}
	stale := jobs.Permanent(errors.New("the uploaded deployment is no longer current. Start a new deployment"))
	if !ok || !d.Uploaded || d.Kind != p.Kind || d.TemplateVersion != p.ToVersion || !d.JobID.Valid {
		return nil, p, d, stale
	}
	j := r.Info()
	if d.JobID.Int64 == j.ID && (d.State == "running" || d.State == "succeeded") {
		return c, p, d, nil
	}
	if d.State != "failed" {
		return nil, p, d, stale
	}
	parent := j.RetryOf
	for parent > d.JobID.Int64 {
		prev, err := s.Jobs.Job(ctx, parent)
		if err != nil {
			return nil, p, d, err
		}
		parent = prev.RetryOf
	}
	if parent != d.JobID.Int64 {
		return nil, p, d, stale
	}
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.ReopenDeploymentByID(ctx, tx, d.ID, j.ID) })
	d.State = "running"
	return c, p, d, err
}

func (s *Service) deployEndpoints(ctx context.Context, r *jobs.Run, c *computed, _ deployPayload, _ store.Deployment) error {
	rows := sealed.SealEndpoints(s.Vault, c.Srv.ID, c.Eps)
	for _, row := range rows {
		r.Log().Info("Endpoint %s: %s:%d (%s)", row.Key, row.Host, row.Port, row.DisplayName)
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.ReplaceEndpoints(ctx, tx, c.Srv.ID, rows, db.At(s.Now())) })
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
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(s.CheckGap):
			}
		}
	})
}

func (s *Service) deployRecord(ctx context.Context, r *jobs.Run, c *computed, p deployPayload, dep store.Deployment) error {
	if dep.State == "succeeded" {
		r.Log().Info("The deployment is recorded already")
		return nil
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.FinishDeployment(ctx, tx, dep.ID, "succeeded", "", db.At(s.Now())); err != nil {
			return err
		}
		if err := store.SetServerParams(ctx, tx, c.Srv.ID, c.Plan.ToVersion, marshalParams(c.Public), sealed.SealParams(s.Vault, c.Srv.ID, c.Secret)); err != nil {
			return err
		}
		payload := map[string]any{"kind": p.Kind, "from_version": c.Plan.FromVersion, "to_version": c.Plan.ToVersion, "files_changed": dep.FilesChanged}
		if p.Rollout > 0 {
			payload["rollout"] = p.Rollout
		}
		_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.redeployed", Subject: store.ServerSubject(c.Srv.ID), Actor: r.Info().Actor(), Payload: payload})
		return err
	})
}
