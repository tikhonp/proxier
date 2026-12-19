// Package deploy changes a running server: redeploy, upgrade, parameter edits,
// roll back, rolling upgrades, the light stack operations and credential
// rotation (docs/processes/servers/server-redeploy.md and
// credential-rotation.md).
package deploy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	JobDeploy        = "servers.deploy"
	JobRestart       = "servers.restart"
	JobUpdateImages  = "servers.update_images"
	JobReboot        = "servers.reboot"
	JobRotate        = "servers.rotate"
	JobRestore       = "servers.restore"
	JobContainerLogs = "servers.container_logs"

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

	maxFailedError = 2000
)

var (
	ErrNotActive       = errors.New("deploy: the server is not active")
	ErrNothingToChange = errors.New("deploy: nothing to change")
	ErrNoRollBack      = errors.New("deploy: there is no failed deployment to roll back")
	ErrNothingToRotate = errors.New("deploy: the template has no rotatable generated value")
	ErrNotAllowed      = errors.New("deploy: not allowed in this state")
)

type (
	FieldErrors = provision.FieldErrors
	Msg         = provision.Msg
)

// Seams are what tests replace, shared with provisioning.
type Seams struct {
	ProxyTest    func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result
	ProxyOptions func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options
	RemoteEnv    func(log *jobs.Logger) remote.Env
	Attempts     int
	Gap          time.Duration
}

// Deps is what the service needs of the platform and the module.
type Deps struct {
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

// Service plans and runs changes to active servers.
type Service struct {
	Deps
	Now                       func() time.Time
	RebootPoll, RebootTimeout time.Duration
	CheckGap                  time.Duration
}

// New returns the service.
func New(d Deps) *Service {
	return &Service{Deps: d, Now: time.Now, RebootPoll: 10 * time.Second, RebootTimeout: 5 * time.Minute, CheckGap: 5 * time.Second}
}

func (s *Service) seams() Seams {
	if s.Seams != nil {
		return s.Seams()
	}
	return Seams{ProxyTest: proxy.Test, Attempts: 3, Gap: 20 * time.Second}
}

func (s *Service) env(log *jobs.Logger, srv store.Server) remote.Env {
	e := remote.Env{Log: log}
	if f := s.seams().RemoteEnv; f != nil {
		e = f(log)
	}
	e.User, e.NoSudo = srv.LoginUser(), !srv.NeedsSudo()
	return e
}

type base struct {
	ServerID int64  `json:"server_id"`
	Kind     string `json:"kind"`
	Rollout  int64  `json:"rollout,omitempty"`
	Restored bool   `json:"restored,omitempty"`
}

func serverKey(id int64) string { return "server:" + strconv.FormatInt(id, 10) }

func serverIDOf(j jobs.Info) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(j.ResourceKey, "server:"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("job %d has no server: %w", j.ID, err)
	}
	return id, nil
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func nullInt(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }

// JobTypes returns the job types to register.
func (s *Service) JobTypes() []jobs.Type {
	typ := func(name string, steps ...jobs.Step) jobs.Type {
		return jobs.Type{
			Name: name, Queue: jobs.Provisioning, MaxAttempts: 1,
			Steps: steps, OnFailed: s.onFailed, OnCancelled: s.onCancelled,
		}
	}
	logs := typ(JobContainerLogs, jobs.CancellableStep(StepLogs, s.containerLogs))
	logs.OnFailed, logs.OnCancelled = nil, nil
	return []jobs.Type{
		typ(JobDeploy,
			jobs.CancellableStep(StepConnect, s.deployConnect),
			jobs.CancellableStep(StepPlan, s.deployPlan),
			jobs.CancellableStep(StepGenerated, s.deployGenerated),
			jobs.CancellableStep(StepUpload, s.deployUpload),
			s.uploadedStep(StepRedeploy, func(ctx context.Context, r *jobs.Run, c *computed, _ deployPayload, _ store.Deployment) error {
				return s.runSteps(ctx, r, c)
			}),
			s.uploadedStep(StepEndpoints, s.deployEndpoints),
			s.uploadedStep(StepSelfCheck, func(ctx context.Context, r *jobs.Run, c *computed, _ deployPayload, _ store.Deployment) error {
				return s.selfCheck(ctx, r, c, selfCheckAttempts)
			}),
			s.uploadedStep(StepProxyTest, func(ctx context.Context, r *jobs.Run, c *computed, _ deployPayload, _ store.Deployment) error {
				return s.proxyTest(ctx, r, c.Eps, c.Rendered.ProxyTestURL)
			}),
			s.uploadedStep(StepRecord, s.deployRecord),
		),
		typ(JobRestart,
			s.opSSHStep(StepRestart, true, func(ctx context.Context, _ *jobs.Run, c *computed, _ opPayload, conn *sshx.Client, env remote.Env) error {
				return remote.RestartStack(ctx, env, conn, c.Man.Dir)
			}),
			s.opStep(StepSelfCheck, s.opSelfCheck),
			s.opStep(StepRecord, s.opRecord),
		),
		typ(JobUpdateImages,
			s.opSSHStep(StepImagesBefore, true, s.imagesBefore),
			s.opSSHStep(StepPull, false, func(ctx context.Context, _ *jobs.Run, c *computed, _ opPayload, conn *sshx.Client, env remote.Env) error {
				return remote.PullImages(ctx, env, conn, c.Man.Dir)
			}),
			s.opSSHStep(StepUp, false, func(ctx context.Context, _ *jobs.Run, c *computed, _ opPayload, conn *sshx.Client, env remote.Env) error {
				return remote.StartStack(ctx, env, conn, c.Man.Dir)
			}),
			s.opSSHStep(StepImagesAfter, false, s.imagesAfter),
			s.opStep(StepSelfCheck, s.opSelfCheck),
			s.opStep(StepProxyTest, s.opProxyTest),
			s.opStep(StepRecord, s.opRecord),
		),
		typ(JobReboot,
			s.opSSHStep(StepReboot, true, s.reboot),
			s.opStep(StepWaitSSH, s.waitSSH),
			s.opStep(StepSelfCheck, s.opSelfCheck),
			s.opStep(StepProxyTest, s.opProxyTest),
			s.opStep(StepRecord, s.opRecord),
		),
		typ(JobRotate,
			jobs.CancellableStep(StepGenerate, s.rotateGenerate),
			s.rotateStep(StepUpload, s.rotateUpload),
			s.rotateStep(StepRedeploy, s.runSteps),
			s.rotateStep(StepProxyTest, func(ctx context.Context, r *jobs.Run, c *computed) error {
				r.Log().Info("Testing the new credentials through every endpoint")
				return s.proxyTest(ctx, r, c.Eps, c.Rendered.ProxyTestURL)
			}),
			jobs.CancellableStep(StepCommit, s.rotateCommit),
		),
		typ(JobRestore,
			s.restoreStep(StepUpload, s.restoreUploadFiles),
			s.restoreStep(StepRedeploy, func(ctx context.Context, r *jobs.Run, rc *restoreCtx) error { return s.runSteps(ctx, r, rc.c) }),
			s.restoreStep(StepProxyTest, s.restoreTest),
			s.restoreStep(StepClearPending, func(ctx context.Context, r *jobs.Run, rc *restoreCtx) error { return s.finishRestore(ctx, r, rc, true) }),
		),
		logs,
	}
}

// --- failure and cancellation

func (s *Service) onFailed(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
	var b base
	if err := j.DecodePayload(&b); err != nil {
		return err
	}
	return s.stopped(ctx, tx, j, b, j.Step, cause.Error(), false)
}

func (s *Service) onCancelled(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
	var b base
	if err := j.DecodePayload(&b); err != nil {
		return err
	}
	if err := s.stopped(ctx, tx, j, b, j.Step, "cancelled", true); err != nil {
		return err
	}
	if j.Type != JobRotate {
		return nil
	}
	id, err := serverIDOf(j)
	if err != nil {
		return err
	}
	rows, err := store.GeneratedValues(ctx, tx, id)
	if err != nil || !slices.ContainsFunc(rows, func(r store.GeneratedValue) bool { return len(r.Pending) > 0 }) {
		return err
	}
	e, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobRestore, ResourceKey: serverKey(id), CreatedBy: j.Actor(),
		Payload: base{ServerID: id, Kind: "restore", Rollout: b.Rollout},
	})
	if err != nil {
		return err
	}
	return s.Jobs.LogLine(ctx, tx, j.ID, "info", fmt.Sprintf("The rotation was cancelled: restore queued as job #%d", e.ID))
}

func (s *Service) stopped(ctx context.Context, tx *sqlx.Tx, j jobs.Info, b base, step, errText string, cancelled bool) error {
	if len(errText) > maxFailedError {
		errText = errText[:maxFailedError]
	}
	if err := store.FailRunningDeployments(ctx, tx, j.ID, errText, db.At(s.Now())); err != nil {
		return err
	}
	payload := map[string]any{"kind": b.Kind, "step": step, "error": errText}
	if b.Rollout > 0 {
		payload["rollout"] = b.Rollout
	}
	if b.Kind == "rotate" {
		payload["restored"] = b.Restored
	}
	if cancelled {
		payload["cancelled"] = true
	}
	_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.redeploy_failed", Subject: store.ServerSubject(b.ServerID), Actor: j.Actor(), Payload: payload})
	return err
}

// --- shared step helpers

func (s *Service) connect(ctx context.Context, r *jobs.Run, srv store.Server) (*sshx.Client, error) {
	return s.SSH.Connect(ctx, sshx.Target{
		Hop: sshx.Hop{
			Address: net.JoinHostPort(srv.ConnectIP(), strconv.Itoa(srv.SSHPort)), User: srv.LoginUser(),
			Subject: serverKey(srv.ID),
		},
		FirstContact: sshx.PinOnFirstContact,
	}, r.Log())
}

func (s *Service) withSSH(ctx context.Context, r *jobs.Run, srv store.Server, fn func(*sshx.Client, remote.Env) error) error {
	conn, err := s.connect(ctx, r, srv)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return fn(conn, s.env(r.Log(), srv))
}

func (s *Service) activeServer(ctx context.Context, q sqlx.QueryerContext, id int64) (store.Server, error) {
	srv, err := store.GetServer(ctx, q, id)
	if err != nil {
		return srv, err
	}
	if srv.State != "active" || srv.Retiring() {
		return srv, ErrNotActive
	}
	return srv, nil
}

func (s *Service) activeServerForJob(ctx context.Context, id int64) (store.Server, error) {
	srv, err := s.activeServer(ctx, s.DB.R, id)
	if errors.Is(err, ErrNotActive) {
		return srv, jobs.Permanent(errors.New("the server is not active any more"))
	}
	return srv, err
}

func (s *Service) proxyTest(ctx context.Context, r *jobs.Run, eps []endpoint.Endpoint, templateURL string) error {
	sm := s.seams()
	if sm.ProxyTest == nil {
		sm.ProxyTest = proxy.Test
	}
	attempts := cmp.Or(sm.Attempts, 3)
	if attempts < 1 {
		attempts = 3
	}
	url, timeout, stall, err := conf.ProxyTest(ctx, s.Settings, templateURL)
	if err != nil {
		return err
	}
	base := proxy.Options{URL: url, Timeout: timeout, Stall: stall}
	for _, e := range eps {
		opts := base
		if sm.ProxyOptions != nil {
			opts = sm.ProxyOptions(ctx, e, opts)
		}
		var last proxy.Result
		for attempt := 1; attempt <= attempts; attempt++ {
			r.Log().Info("Proxy test through %s, attempt %d of %d", e.Key, attempt, attempts)
			if last = sm.ProxyTest(ctx, e, opts); last.OK {
				r.Log().Info("Proxy test passed: first byte after %d ms, %d kbit/s", last.FirstByteMS, last.ThroughputKbps)
				break
			}
			r.Log().Warn("Proxy test failed (%s): %s", last.Class, last.Error)
			if attempt < attempts {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(sm.Gap):
				}
			}
		}
		if !last.OK {
			return fmt.Errorf("the proxy test through %s failed: %s: %s", e.Key, last.Class, last.Error)
		}
	}
	return nil
}

// --- additional addresses

// Addresses lists a server's additional addresses in the order templates see them.
func (s *Service) Addresses(ctx context.Context, serverID int64) ([]store.Address, error) {
	return store.ServerAddresses(ctx, s.DB.R, serverID)
}

// AddAddress appends an additional address to an active server.
func (s *Service) AddAddress(ctx context.Context, serverID int64, ip, hostname, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		srv, err := s.activeServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		have, err := store.ServerAddresses(ctx, tx, srv.ID)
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
		_, err = s.Events.Record(ctx, tx, events.Event{
			Type: "server.address_added", Subject: store.ServerSubject(srv.ID), Actor: actor,
			Payload: map[string]any{"ip": ip, "hostname": hostname},
		})
		return err
	})
}

// RemoveAddress deletes the last additional address of an active server.
func (s *Service) RemoveAddress(ctx context.Context, serverID, addressID int64, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		srv, err := s.activeServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		addr, err := store.GetAddress(ctx, tx, serverID, addressID)
		if err != nil {
			return err
		}
		addrs, err := store.ServerAddresses(ctx, tx, serverID)
		if err != nil {
			return err
		}
		if len(addrs) > 0 && addr.Position != addrs[len(addrs)-1].Position {
			return FieldErrors{"address": {Key: "servers.err.addr_remove_last"}}
		}
		if ok, err := store.DeleteAddress(ctx, tx, serverID, addressID); err != nil {
			return err
		} else if !ok {
			return store.ErrNotFound
		}
		_, err = s.Events.Record(ctx, tx, events.Event{
			Type: "server.address_removed", Subject: store.ServerSubject(srv.ID), Actor: actor,
			Payload: map[string]any{"ip": addr.IP, "hostname": addr.Hostname},
		})
		return err
	})
}
