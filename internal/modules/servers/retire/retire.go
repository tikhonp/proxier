// Package retire takes a server out of service for good
// (docs/processes/servers/server-retirement.md): stops offering it immediately,
// cancels/waits for active jobs, optionally removes stack, deletes Proxier's
// DNS records, erases generated values, and forgets the SSH host key.
package retire

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

const (
	JobType         = "servers.retire"
	StepCancel      = "cancel-provisioning"
	StepRemoveStack = "remove-stack"
	StepDNS         = "dns"
	StepFinish      = "finish"
	maxFailedError  = 2000
)

var (
	ErrNotAllowed   = errors.New("retire: the server is retired or already retiring")
	ErrNameMismatch = errors.New("retire: the typed name does not match")
	ErrNotRetiring  = errors.New("retire: the server's retirement has not failed")
)

type (
	UsageReader interface {
		Usage(ctx context.Context, serverID int64) (subscriptions []string, links int, err error)
	}
	Setup struct {
		Server    store.Server
		Dir       string
		Uninstall []manifest.Step
	}
	Deps struct {
		DB        *db.DB
		Events    *events.Catalog
		Jobs      *jobs.System
		SSH       *sshx.SSH
		Store     *store.Store
		Setup     func(ctx context.Context, serverID int64) (Setup, error)
		DNS       func() dns.Driver
		Usage     func() UsageReader
		RemoteEnv func(log *jobs.Logger) remote.Env
		Log       *slog.Logger
	}
	Service struct {
		Deps
		Now                                   func() time.Time
		ConnectTimeout, WaitPoll, WaitTimeout time.Duration
	}
	payload struct {
		ServerID     int64    `json:"server_id"`
		RemoveStack  bool     `json:"remove_stack"`
		StackRemoved bool     `json:"stack_removed,omitempty"`
		StackSkipped string   `json:"stack_skipped,omitempty"`
		DNSRemoved   []string `json:"dns_removed,omitempty"`
		DNSKept      []Kept   `json:"dns_kept,omitempty"`
	}
	Kept struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	}
	Consequences struct {
		Server                                  store.Server
		Subscriptions                           []string
		Links                                   int
		UsageKnown, StackPossible, StackDefault bool
		DNS                                     []dns.Record
	}
)

func New(d Deps) *Service {
	return &Service{Deps: d, Now: time.Now, ConnectTimeout: 5 * time.Second, WaitPoll: time.Second, WaitTimeout: 15 * time.Minute}
}

func toRecord(r store.DNSRecord) dns.Record {
	return dns.Record{Provider: r.Provider, ZoneID: r.ZoneID, Zone: r.Zone, Name: r.Name, Type: r.Type, Content: r.Content, RecordID: r.RecordID}
}

func (s *Service) pendingDNS(ctx context.Context, serverID int64) (out []store.DNSRecord, err error) {
	recs, err := store.DNSRecords(ctx, s.DB.R, serverID)
	for _, r := range recs {
		if !r.Kept.Valid {
			out = append(out, r)
		}
	}
	return out, err
}

func (s *Service) Consequences(ctx context.Context, serverID int64) (c Consequences, err error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return c, err
	}
	if srv.State == "retired" || srv.Retiring() {
		return c, ErrNotAllowed
	}
	c.Server = srv
	if s.Usage != nil {
		if u := s.Usage(); u != nil {
			if c.Subscriptions, c.Links, err = u.Usage(ctx, serverID); err != nil {
				return c, err
			}
			c.UsageKnown = true
		}
	}
	recs, err := s.pendingDNS(ctx, serverID)
	if err != nil {
		return c, err
	}
	for _, r := range recs {
		c.DNS = append(c.DNS, toRecord(r))
	}
	if c.StackPossible, err = store.HasUploadedDeployment(ctx, s.DB.R, serverID); err != nil {
		return c, err
	}
	c.StackDefault = c.StackPossible
	if c.StackPossible && srv.State == "active" {
		self, err := store.LatestResults(ctx, s.DB.R, serverID, "self")
		if err != nil {
			return c, err
		}
		for _, r := range self {
			if r.Class == "unreachable" || r.Class == "host-key-changed" {
				c.StackDefault = false
			}
		}
	}
	return c, nil
}

func (s *Service) Retire(ctx context.Context, serverID int64, typedName string, removeStack bool, actor string) (jobID int64, err error) {
	err = provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		srv, err := store.GetServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		if srv.State == "retired" || srv.Retiring() {
			return ErrNotAllowed
		}
		if strings.TrimSpace(typedName) != srv.Name {
			return ErrNameMismatch
		}
		if removeStack {
			if ok, err := store.HasUploadedDeployment(ctx, tx, serverID); err != nil {
				return err
			} else if !ok {
				removeStack = false
			}
		}
		e, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{Type: JobType, Payload: payload{ServerID: serverID, RemoveStack: removeStack}, Subject: store.ServerSubject(serverID), CreatedBy: actor})
		if err != nil {
			return err
		}
		jobID = e.ID
		if ok, err := store.SetRetireJob(ctx, tx, serverID, jobID); err != nil || !ok {
			return cmp.Or(err, ErrNotAllowed)
		}
		return nil
	})
	return jobID, err
}

func (s *Service) RetryFailed(ctx context.Context, serverID int64, actor string, skipStack bool) (id int64, err error) {
	err = provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		srv, err := store.GetServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		if !srv.Retiring() {
			return ErrNotRetiring
		}
		var opts jobs.RetryOptions
		if skipStack {
			opts.Payload = map[string]any{"remove_stack": false}
		}
		if id, err = s.Jobs.RetryWithTx(ctx, tx, srv.RetireJobID.Int64, actor, opts); errors.Is(err, jobs.ErrNotRetryable) {
			return ErrNotRetiring
		} else if err != nil {
			return err
		}
		if ok, err := store.RetryRetireJob(ctx, tx, serverID, srv.RetireJobID.Int64, id); err != nil || !ok {
			return cmp.Or(err, ErrNotRetiring)
		}
		return nil
	})
	return id, err
}

func (s *Service) JobType() jobs.Type {
	step := func(name string, fn func(context.Context, *jobs.Run, *payload) error) jobs.Step {
		return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
			var p payload
			if err := r.Payload(&p); err != nil {
				return err
			}
			return fn(ctx, r, &p)
		})
	}
	return jobs.Type{
		Name: JobType, Queue: jobs.Provisioning, MaxAttempts: 3, Backoff: []time.Duration{time.Minute, 5 * time.Minute},
		Steps: []jobs.Step{step(StepCancel, s.cancelProvisioning), step(StepRemoveStack, s.removeStack), step(StepDNS, s.deleteDNS), step(StepFinish, s.finish)},
		OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
			return s.failed(ctx, tx, j, cause.Error(), false)
		},
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
			return s.failed(ctx, tx, j, "cancelled", true)
		},
	}
}

func (s *Service) cancelProvisioning(ctx context.Context, r *jobs.Run, p *payload) error {
	key, by, told := provision.ServerKey(p.ServerID), r.Info().Actor(), map[int64]bool{}
	deadline := time.NewTimer(s.WaitTimeout)
	defer deadline.Stop()
	for {
		held, err := s.Jobs.Holding(ctx, key)
		if err != nil {
			return err
		}
		var running []jobs.Held
		for _, h := range held {
			if h.State == jobs.Running {
				running = append(running, h)
			}
			if told[h.ID] {
				continue
			}
			told[h.ID] = true
			if h.State != jobs.Running || h.Type == provision.JobType {
				r.Log().Info("Cancelling job #%d (%s)", h.ID, h.Type)
				if err := s.Jobs.Cancel(ctx, h.ID, by); err != nil && !errors.Is(err, jobs.ErrNotActive) {
					return err
				}
			} else {
				r.Log().Info("Waiting for job #%d (%s) to finish", h.ID, h.Type)
			}
		}
		if len(running) == 0 {
			r.Log().Info("No other job works on the server")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%s is still busy with job #%d", key, running[0].ID)
		case <-time.After(s.WaitPoll):
		}
	}
}

func (s *Service) removeStack(ctx context.Context, r *jobs.Run, p *payload) error {
	if !p.RemoveStack {
		r.Log().Info("Not asked to remove the stack")
		return nil
	}
	if p.StackRemoved || p.StackSkipped != "" {
		return nil
	}
	setup, err := s.Setup(ctx, p.ServerID)
	if err != nil {
		return fmt.Errorf("render the template version in force (retire without removing the stack to skip this): %w", err)
	}
	srv := setup.Server
	cctx, cancel := context.WithTimeout(ctx, s.ConnectTimeout)
	c, err := s.SSH.Connect(cctx, provision.SSHTarget(srv, srv.LoginUser(), ""), r.Log())
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.Log().Warn("Skipped: unreachable (%s)", err.Error())
		p.StackSkipped = err.Error()
		return r.SavePayload(ctx, *p)
	}
	defer func() { _ = c.Close() }()
	env := provision.RemoteEnv(r.Log(), srv, s.RemoteEnv)
	for i, st := range setup.Uninstall {
		r.Log().Info("Uninstall step %d of %d: %s", i+1, len(setup.Uninstall), st.Kind)
		if err := remote.RunStep(ctx, env, c, setup.Dir, st); err != nil {
			return err
		}
	}
	if err := remote.RemoveStack(ctx, env, c, setup.Dir); err != nil {
		return err
	}
	p.StackRemoved = true
	return r.SavePayload(ctx, *p)
}

func (s *Service) deleteDNS(ctx context.Context, r *jobs.Run, p *payload) error {
	srv, err := store.GetServer(ctx, s.DB.R, p.ServerID)
	if err != nil {
		return err
	}
	todo, err := s.pendingDNS(ctx, srv.ID)
	if err != nil {
		return err
	}
	if srv.ManualDNS {
		r.Log().Warn("The record of %s was made by hand at another DNS provider; Proxier leaves it, so delete it there", srv.ManagementHostname)
	}
	if len(todo) == 0 {
		r.Log().Info("No DNS records to delete")
		return nil
	}
	drv := s.DNS()
	for _, rec := range todo {
		removed, kept, err := drv.Remove(ctx, toRecord(rec), srv.Name, srv.IP)
		if err != nil {
			return fmt.Errorf("delete the DNS record %s: %w", rec.Name, err)
		}
		if removed {
			err = s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.MarkDNSDeleted(ctx, tx, rec.ID, db.At(s.Now())) })
			p.DNSRemoved = append(p.DNSRemoved, rec.Name)
			r.Log().Info("Deleted the DNS record %s", rec.Name)
		} else {
			err = s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.MarkDNSKept(ctx, tx, rec.ID, kept.Reason) })
			p.DNSKept = append(p.DNSKept, Kept{Name: rec.Name, Reason: kept.Reason})
			r.Log().Warn("Kept the DNS record %s: %s", rec.Name, kept.Reason)
		}
		if err != nil {
			return err
		}
		if err := r.SavePayload(ctx, *p); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) finish(ctx context.Context, r *jobs.Run, p *payload) error {
	actor := r.Info().Actor()
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if changed, err := store.MarkRetired(ctx, tx, p.ServerID, db.At(s.Now())); err != nil || !changed {
			return err
		}
		removed, kept := p.DNSRemoved, p.DNSKept
		if removed == nil {
			removed = []string{}
		}
		if kept == nil {
			kept = []Kept{}
		}
		_, err := s.Events.Record(ctx, tx, events.Event{
			Type: "server.retired", Subject: store.ServerSubject(p.ServerID), Actor: actor,
			Payload: map[string]any{"dns_removed": removed, "dns_kept": kept, "stack_removed": p.StackRemoved},
		})
		return err
	}); err != nil {
		return err
	}
	return s.SSH.ForgetSubject(ctx, provision.ServerKey(p.ServerID), actor)
}

func (s *Service) failed(ctx context.Context, tx *sqlx.Tx, j jobs.Info, errText string, cancelled bool) error {
	if j.Subject.Type != "server" {
		return fmt.Errorf("job %d has no server", j.ID)
	}
	id, err := strconv.ParseInt(j.Subject.ID, 10, 64)
	if err != nil {
		return err
	}
	pl := map[string]any{"step": j.Step, "error": errText[:min(len(errText), maxFailedError)]}
	if cancelled {
		pl["cancelled"] = true
	}
	_, err = s.Events.Record(ctx, tx, events.Event{Type: "server.retire_failed", Subject: store.ServerSubject(id), Actor: j.Actor(), Payload: pl})
	return err
}
