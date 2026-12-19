package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

type opPayload struct {
	base
	Before  map[string]remote.Image `json:"before,omitempty"`
	Changed []string                `json:"changed_images,omitempty"`
	BootID  string                  `json:"boot_id,omitempty"`
}

// Restart queues a stack restart followed by a self-check.
func (s *Service) Restart(ctx context.Context, serverID int64, actor string) (int64, error) {
	return s.enqueueOp(ctx, serverID, JobRestart, "restart", actor)
}

// UpdateImages pulls the newest images and recreates what changed.
func (s *Service) UpdateImages(ctx context.Context, serverID int64, actor string) (int64, error) {
	return s.enqueueOp(ctx, serverID, JobUpdateImages, "images", actor)
}

// Reboot restarts the machine and waits for it to come back.
func (s *Service) Reboot(ctx context.Context, serverID int64, actor string) (int64, error) {
	return s.enqueueOp(ctx, serverID, JobReboot, "reboot", actor)
}

// ContainerLogs queues a read-only job collecting the last 200 lines per service.
func (s *Service) ContainerLogs(ctx context.Context, serverID int64, actor string) (int64, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return 0, err
	}
	if srv.Retiring() {
		return 0, ErrNotAllowed
	}
	switch srv.State {
	case "active":
	case "failed":
		if ok, err := store.HasUploadedDeployment(ctx, s.DB.R, serverID); err != nil {
			return 0, err
		} else if !ok {
			return 0, ErrNotAllowed
		}
	default:
		return 0, ErrNotAllowed
	}
	e, err := s.Jobs.EnqueueNow(ctx, jobs.Request{
		Type: JobContainerLogs, Payload: base{ServerID: serverID, Kind: "logs"}, ResourceKey: serverKey(serverID), CreatedBy: actor,
	})
	return e.ID, err
}

func (s *Service) enqueueOp(ctx context.Context, serverID int64, typ, kind, actor string) (int64, error) {
	if _, err := s.activeServer(ctx, s.DB.R, serverID); err != nil {
		return 0, err
	}
	e, err := s.Jobs.EnqueueNow(ctx, jobs.Request{
		Type: typ, Payload: opPayload{base: base{ServerID: serverID, Kind: kind}}, ResourceKey: serverKey(serverID), CreatedBy: actor,
	})
	return e.ID, err
}

func (s *Service) loadOp(ctx context.Context, r *jobs.Run) (*computed, opPayload, error) {
	var p opPayload
	if err := r.Payload(&p); err != nil {
		return nil, p, err
	}
	srv, err := s.activeServerForJob(ctx, p.ServerID)
	if err != nil {
		return nil, p, err
	}
	c, err := s.compute(ctx, srv, Target{}, nil)
	if err != nil {
		return nil, p, err
	}
	s.redact(r, c)
	return c, p, nil
}

func (s *Service) opStep(name string, fn func(context.Context, *jobs.Run, *computed, opPayload) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		c, p, err := s.loadOp(ctx, r)
		if err != nil {
			return err
		}
		return fn(ctx, r, c, p)
	})
}

func (s *Service) opSSHStep(name string, open bool, fn func(context.Context, *jobs.Run, *computed, opPayload, *sshx.Client, remote.Env) error) jobs.Step {
	return s.opStep(name, func(ctx context.Context, r *jobs.Run, c *computed, p opPayload) error {
		if open {
			if err := s.openOp(ctx, r, c, p.Kind); err != nil {
				return err
			}
		}
		return s.withSSH(ctx, r, c.Srv, func(conn *sshx.Client, env remote.Env) error { return fn(ctx, r, c, p, conn, env) })
	})
}

func (s *Service) openOp(ctx context.Context, r *jobs.Run, c *computed, kind string) error {
	if _, ok, err := store.RunningDeployment(ctx, s.DB.R, c.Srv.ID, kind); err != nil || ok {
		return err
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := store.InsertDeployment(ctx, tx, store.Deployment{
			ServerID: c.Srv.ID, Kind: kind, TemplateVersion: c.Srv.TemplateVersion, Params: c.Srv.Params, JobID: nullInt(r.Info().ID),
		}, db.At(s.Now()))
		return err
	})
}

func (s *Service) storedEndpoints(ctx context.Context, serverID int64) ([]endpoint.Endpoint, error) {
	rows, err := store.Endpoints(ctx, s.DB.R, serverID)
	if err != nil {
		return nil, err
	}
	return sealed.OpenEndpoints(s.Vault, rows)
}

func (s *Service) opSelfCheck(ctx context.Context, r *jobs.Run, c *computed, p opPayload) error {
	attempts := selfCheckAttempts
	if p.Kind == "reboot" {
		attempts *= 3
	}
	return s.selfCheck(ctx, r, c, attempts)
}

func (s *Service) opProxyTest(ctx context.Context, r *jobs.Run, c *computed, _ opPayload) error {
	eps, err := s.storedEndpoints(ctx, c.Srv.ID)
	if err != nil {
		return err
	}
	return s.proxyTest(ctx, r, eps, c.Rendered.ProxyTestURL)
}

func (s *Service) opRecord(ctx context.Context, r *jobs.Run, c *computed, p opPayload) error {
	dep, ok, err := store.RunningDeployment(ctx, s.DB.R, c.Srv.ID, p.Kind)
	if err != nil {
		return err
	}
	if !ok {
		r.Log().Info("The deployment is recorded already")
		return nil
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.FinishDeployment(ctx, tx, dep.ID, "succeeded", "", db.At(s.Now())); err != nil {
			return err
		}
		payload := map[string]any{"kind": p.Kind, "from_version": c.Srv.TemplateVersion, "to_version": c.Srv.TemplateVersion, "files_changed": 0}
		if p.Kind == "images" {
			changed := p.Changed
			if changed == nil {
				changed = []string{}
			}
			payload["changed_images"] = changed
		}
		_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.redeployed", Subject: store.ServerSubject(c.Srv.ID), Actor: r.Info().Actor(), Payload: payload})
		return err
	})
}

func (s *Service) imagesBefore(ctx context.Context, r *jobs.Run, c *computed, p opPayload, conn *sshx.Client, env remote.Env) error {
	var err error
	if p.Before, err = remote.ComposeImages(ctx, env, conn, c.Man.Dir); err != nil {
		return err
	}
	for _, im := range p.Before {
		r.Log().Info("Image of %s: %s %s", im.Container, im.Name(), im.ID)
	}
	return r.SavePayload(ctx, p)
}

func (s *Service) imagesAfter(ctx context.Context, r *jobs.Run, c *computed, p opPayload, conn *sshx.Client, env remote.Env) error {
	after, err := remote.ComposeImages(ctx, env, conn, c.Man.Dir)
	if err != nil {
		return err
	}
	p.Changed = remote.ChangedImages(p.Before, after)
	if len(p.Changed) == 0 {
		r.Log().Info("No image changed")
	} else {
		r.Log().Info("Changed images: %v", p.Changed)
	}
	return r.SavePayload(ctx, p)
}

func (s *Service) reboot(ctx context.Context, r *jobs.Run, _ *computed, p opPayload, conn *sshx.Client, env remote.Env) error {
	var err error
	if p.BootID, err = remote.BootID(ctx, env, conn); err != nil {
		return err
	}
	if err := r.SavePayload(ctx, p); err != nil {
		return err
	}
	return remote.Reboot(ctx, env, conn)
}

func (s *Service) waitSSH(ctx context.Context, r *jobs.Run, c *computed, p opPayload) error {
	timeout, poll := cmp.Or(s.RebootTimeout, 5*time.Minute), cmp.Or(s.RebootPoll, 10*time.Second)
	env, deadline, last := s.env(r.Log(), c.Srv), time.Now().Add(timeout), ""
	r.Log().Info("Waiting for %s to come back (up to %s)", c.Srv.Name, timeout)
	for {
		var note string
		if conn, err := s.connect(ctx, r, c.Srv); err == nil {
			id, berr := remote.BootID(ctx, env, conn)
			_ = conn.Close()
			switch {
			case berr != nil:
				note = "connected, but the boot id could not be read: " + berr.Error()
			case id == p.BootID && p.BootID != "":
				note = "still the same boot"
			default:
				r.Log().Info("The server is back")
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
			r.Log().Info("%s", note)
			last = note
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the server did not come back within %s (%s)", timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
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
	for _, vals := range secrets {
		r.Log().Redact(vals...)
	}
	man, _, err := s.parseVersion(ctx, srv.TemplateID, srv.TemplateVersion)
	if err != nil {
		return err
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
