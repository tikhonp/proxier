package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/gen"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

// RotatableKeys lists the generated values a rotation replaces.
func (s *Service) RotatableKeys(ctx context.Context, serverID int64) ([]string, error) {
	srv, err := s.activeServer(ctx, s.DB.R, serverID)
	if err != nil {
		return nil, err
	}
	man, _, err := s.parseVersion(ctx, srv.TemplateID, srv.TemplateVersion)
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

// Rotate queues a credential rotation.
func (s *Service) Rotate(ctx context.Context, serverID int64, actor string) (int64, error) {
	req, err := s.RotationRequest(ctx, serverID, actor)
	if err != nil {
		return 0, err
	}
	e, err := s.Jobs.EnqueueNow(ctx, req)
	return e.ID, err
}

// RotationRequest builds the rotation job request without enqueuing it.
func (s *Service) RotationRequest(ctx context.Context, serverID int64, actor string) (jobs.Request, error) {
	keys, err := s.RotatableKeys(ctx, serverID)
	if err != nil {
		return jobs.Request{}, err
	}
	if len(keys) == 0 {
		return jobs.Request{}, ErrNothingToRotate
	}
	return jobs.Request{
		Type: JobRotate, Payload: base{ServerID: serverID, Kind: "rotate"}, ResourceKey: serverKey(serverID), CreatedBy: actor,
	}, nil
}

func (s *Service) loadRotation(ctx context.Context, r *jobs.Run, withPending bool) (*computed, map[string]string, error) {
	var b base
	if err := r.Payload(&b); err != nil {
		return nil, nil, err
	}
	srv, err := s.activeServerForJob(ctx, b.ServerID)
	if err != nil {
		return nil, nil, err
	}
	rows, err := store.GeneratedValues(ctx, s.DB.R, srv.ID)
	if err != nil {
		return nil, nil, err
	}
	pending, err := sealed.OpenPending(s.Vault, srv.ID, rows)
	if err != nil {
		return nil, nil, err
	}
	for _, v := range pending {
		r.Log().Redact(v)
	}
	var overlay map[string]string
	if withPending {
		overlay = pending
	}
	c, err := s.compute(ctx, srv, Target{}, overlay)
	if err != nil {
		return nil, nil, err
	}
	s.redact(r, c)
	for _, v := range c.OldGen {
		r.Log().Redact(v)
	}
	return c, pending, nil
}

func (s *Service) rotateStep(name string, fn func(context.Context, *jobs.Run, *computed) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		return s.restoreOnError(ctx, r, func() error {
			c, _, err := s.loadRotation(ctx, r, true)
			if err != nil {
				return err
			}
			return fn(ctx, r, c)
		}())
	})
}

func (s *Service) rotateGenerate(ctx context.Context, r *jobs.Run) error {
	c, _, err := s.loadRotation(ctx, r, false)
	if err != nil {
		return err
	}
	fresh := map[string]string{}
	for _, g := range c.Man.Generated {
		if !g.Rotate {
			continue
		}
		v, err := gen.New(g)
		if err != nil {
			return err
		}
		r.Log().Redact(v)
		fresh[g.Key] = v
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

func (s *Service) rotateUpload(ctx context.Context, r *jobs.Run, c *computed) error {
	dep, err := s.openDeployment(ctx, r, c, "rotate")
	if err != nil {
		return err
	}
	if err := s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error {
		_, err := remote.UploadFiles(ctx, env, conn, c.Man.Dir, c.Upload, c.Remove)
		return err
	}); err != nil {
		return err
	}
	return s.storeFiles(ctx, dep, c, c.filesChanged)
}

func (s *Service) rotateCommit(ctx context.Context, r *jobs.Run) error {
	c, pending, err := s.loadRotation(ctx, r, true)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		r.Log().Info("The new values are in force already")
		return nil
	}
	dep, hasDep, err := store.RunningDeployment(ctx, s.DB.R, c.Srv.ID, "rotate")
	if err != nil {
		return err
	}
	epRows := sealed.SealEndpoints(s.Vault, c.Srv.ID, c.Eps)
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := db.At(s.Now())
		keys, err := store.CommitPending(ctx, tx, c.Srv.ID, now)
		if err != nil {
			return err
		}
		if err := store.ReplaceEndpoints(ctx, tx, c.Srv.ID, epRows, now); err != nil {
			return err
		}
		if hasDep {
			if err := store.FinishDeployment(ctx, tx, dep.ID, "succeeded", "", now); err != nil {
				return err
			}
		}
		_, err = s.Events.Record(ctx, tx, events.Event{Type: "server.credentials_rotated", Subject: store.ServerSubject(c.Srv.ID), Actor: r.Info().Actor(), Payload: map[string]any{"keys": keys}})
		return err
	})
}

// --- restore

type restoreCtx struct {
	c   *computed
	cur *current
}

func (s *Service) loadRestore(ctx context.Context, r *jobs.Run) (*restoreCtx, error) {
	c, _, err := s.loadRotation(ctx, r, false)
	if err != nil {
		return nil, err
	}
	if c.Cur == nil {
		return nil, jobs.Permanent(errors.New("the server has no current files to restore"))
	}
	return &restoreCtx{c: c, cur: c.Cur}, nil
}

func (s *Service) restoreStep(name string, fn func(context.Context, *jobs.Run, *restoreCtx) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		rc, err := s.loadRestore(ctx, r)
		if err != nil {
			return err
		}
		return fn(ctx, r, rc)
	})
}

func (s *Service) restoreInline(ctx context.Context, r *jobs.Run) (err error) {
	rc, err := s.loadRestore(ctx, r)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.ClearPending(ctx, tx, rc.c.Srv.ID) }); cerr != nil && err == nil {
			err = cerr
		}
	}()
	if err = s.restoreUploadFiles(ctx, r, rc); err != nil {
		return err
	}
	if err = s.runSteps(ctx, r, rc.c); err != nil {
		return err
	}
	if err = s.restoreTest(ctx, r, rc); err != nil {
		return err
	}
	return s.finishRestore(ctx, r, rc, false)
}

func (s *Service) restoreUploadFiles(ctx context.Context, r *jobs.Run, rc *restoreCtx) error {
	c, cur := rc.c, rc.cur
	depID, err := s.openDeploymentRecord(ctx, r, c.Srv.ID, "restore", cur.Dep.TemplateVersion, cur.Dep.Params, cur.Secrets, false)
	if err != nil {
		return err
	}
	paths := slices.Sorted(maps.Keys(cur.Files))
	files := make([]remote.File, len(paths))
	for i, p := range paths {
		files[i] = remote.File{Path: p, Mode: cur.Files[p].Mode, Content: cur.Files[p].Content}
	}
	var extra []string
	later, err := store.UploadedAfter(ctx, s.DB.R, c.Srv.ID, cur.Dep.ID)
	if err != nil {
		return err
	}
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
	if err := s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error {
		_, err := remote.UploadFiles(ctx, env, conn, c.Man.Dir, files, extra)
		return err
	}); err != nil {
		return err
	}
	return s.writeDeployedFiles(ctx, depID, files, len(files))
}

func (s *Service) restoreTest(ctx context.Context, r *jobs.Run, rc *restoreCtx) error {
	eps, err := s.storedEndpoints(ctx, rc.c.Srv.ID)
	if err != nil {
		return err
	}
	r.Log().Info("Testing the old credentials through every endpoint")
	return s.proxyTest(ctx, r, eps, rc.c.Rendered.ProxyTestURL)
}

func (s *Service) finishRestore(ctx context.Context, r *jobs.Run, rc *restoreCtx, record bool) error {
	c := rc.c
	dep, ok, err := store.RunningDeployment(ctx, s.DB.R, c.Srv.ID, "restore")
	if err != nil {
		return err
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.ClearPending(ctx, tx, c.Srv.ID); err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := store.FinishDeployment(ctx, tx, dep.ID, "succeeded", "", db.At(s.Now())); err != nil {
			return err
		}
		if !record {
			return nil
		}
		_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.redeployed", Subject: store.ServerSubject(c.Srv.ID), Actor: r.Info().Actor(),
			Payload: map[string]any{"kind": "restore", "from_version": c.Srv.TemplateVersion, "to_version": c.Srv.TemplateVersion, "files_changed": dep.FilesChanged}})
		return err
	})
}
