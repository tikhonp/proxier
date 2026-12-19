package routers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"golang.org/x/crypto/ssh"
)

const (
	TestRunning = "running"
	TestPassed  = "passed"
	TestWarned  = "warned"
	TestFailed  = "failed"
	TestConfirm = "confirm"

	CheckVersion   = "routers.check.version"
	CheckForwarder = "routers.check.forwarder"
	CheckEntries   = "routers.check.entries"
	CheckUpload    = "routers.check.upload"

	StatusSynced   = "synced"
	StatusSyncing  = "syncing"
	StatusFailed   = "failed"
	StatusNever    = "never"
	StatusUntested = "untested"

	Stopped       = "Stopped: the fingerprint wasn't confirmed. Nothing was pinned."
	syncRetention = 90 * 24 * time.Hour
	syncKeep      = 20
	testRetention = 24 * time.Hour
	testSelect    = `SELECT id, owner_id, coalesce(router_id, 0) AS router_id, form, coalesce(job_id, 0) AS job_id, state, checks, confirm_hop, confirm_address, confirm_key, confirm_fp, version, board, error, created_at, finished_at FROM routing_tests`
)

type testRow struct {
	ID             int64                  `db:"id"`
	OwnerID        int64                  `db:"owner_id"`
	RouterID       int64                  `db:"router_id"`
	Form           db.JSON[Connection]    `db:"form"`
	JobID          int64                  `db:"job_id"`
	State          string                 `db:"state"`
	Checks         db.JSON[[]CheckResult] `db:"checks"`
	ConfirmHop     string                 `db:"confirm_hop"`
	ConfirmAddress string                 `db:"confirm_address"`
	ConfirmKey     string                 `db:"confirm_key"`
	ConfirmFP      string                 `db:"confirm_fp"`
	Version        string                 `db:"version"`
	Board          string                 `db:"board"`
	Error          string                 `db:"error"`
	CreatedAt      db.Time                `db:"created_at"`
	FinishedAt     db.Time                `db:"finished_at"`
}

type Test struct {
	ID, RouterID, JobID                int64
	Conn                               Connection
	State                              string
	Checks                             []CheckResult
	ConfirmHop, ConfirmAddr, ConfirmFP string
	Version, Board, Error              string
	CreatedAt                          time.Time
}

func (t Test) Done() bool { return t.State != TestRunning }

type CheckResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Warn   bool   `json:"warn,omitempty"`
	Detail string `json:"detail"`
}

func testOf(r testRow) Test {
	return Test{
		ID: r.ID, RouterID: r.RouterID, JobID: r.JobID, Conn: r.Form.V, State: r.State, Checks: r.Checks.V, ConfirmHop: r.ConfirmHop,
		ConfirmAddr: r.ConfirmAddress, ConfirmFP: r.ConfirmFP, Version: r.Version, Board: r.Board, Error: r.Error, CreatedAt: r.CreatedAt.Time,
	}
}

type testPayload struct {
	TestID int64 `json:"test_id"`
}

func finishTest(ctx context.Context, tx *sqlx.Tx, t testRow) error {
	return db.Exec(ctx, tx, `UPDATE routing_tests SET state = ?, checks = ?, version = ?, board = ?, error = ?, finished_at = ?, confirm_hop = '', confirm_address = '', confirm_key = '', confirm_fp = '' WHERE id = ?`,
		t.State, store.JSON(t.Checks.V, "[]"), t.Version, t.Board, t.Error, t.FinishedAt, t.ID)
}

func (s *Service) StartTest(ctx context.Context, routerID int64, w access.Who, c Connection, actor string) (int64, error) {
	c = c.Normalize()
	if fe := c.Validate(); fe != nil {
		return 0, fe
	}
	var id int64
	err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		req := jobs.Request{Type: JobTest, CreatedBy: actor}
		if routerID != 0 {
			rt, err := getRouterRow(ctx, tx, routerID, w.Scope(access.Routing))
			if err != nil {
				return err
			}
			if !w.Scope(access.Routing).Writes(rt.OwnerID) {
				return access.Forbidden(access.Routing)
			}
			req.ResourceKey, req.Subject = resourceKey(routerID), Subject(routerID)
		}
		var err error
		if id, err = db.Insert(ctx, tx, `INSERT INTO routing_tests (owner_id, router_id, form, state, created_at) VALUES (?, ?, ?, 'running', ?)`, w.Member, db.Nullable(routerID), store.JSON(c, "{}"), s.now()); err != nil {
			return err
		}
		req.Payload = testPayload{TestID: id}
		e, err := s.d.Jobs.Enqueue(ctx, tx, req)
		if err != nil {
			return err
		}
		return store.SetCol(ctx, tx, "routing_tests", "job_id", e.ID, id)
	})
	if err == nil {
		s.d.Jobs.Kick()
	}
	return id, err
}

func (s *Service) Test(ctx context.Context, id int64, scope access.Scope) (Test, error) {
	r, err := s.testRow(ctx, id, scope)
	return testOf(r), err
}

func (s *Service) testRow(ctx context.Context, id int64, scope access.Scope) (testRow, error) {
	r, err := db.Get[testRow](ctx, s.d.DB.R, testSelect+` WHERE id = ?`, id)
	if r, err = store.NotFound(r, err, ErrTestNotFound); err != nil {
		return r, err
	}
	if r.RouterID == 0 {
		if !scope.Reads(r.OwnerID) {
			return r, ErrTestNotFound
		}
		return r, nil
	}
	if _, err = getRouterRow(ctx, s.d.DB.R, r.RouterID, scope); errors.Is(err, ErrNotFound) {
		return r, ErrTestNotFound
	}
	return r, err
}

func (s *Service) LatestTest(ctx context.Context, routerID int64) (Test, bool, error) {
	r, ok, err := db.GetOpt[testRow](ctx, s.d.DB.R, testSelect+` WHERE router_id = ? ORDER BY id DESC LIMIT 1`, routerID)
	return testOf(r), ok, err
}

func (s *Service) Confirm(ctx context.Context, testID int64, w access.Who, trust bool, actor string) (int64, error) {
	scope := w.Scope(access.Routing)
	row, err := s.testRow(ctx, testID, scope)
	if err != nil {
		return 0, err
	}
	t := testOf(row)
	if t.RouterID != 0 {
		if _, err := s.toChange(ctx, t.RouterID, scope); err != nil {
			return 0, err
		}
	} else if !scope.Writes(row.OwnerID) {
		return 0, access.Forbidden(access.Routing)
	}
	if t.State != TestConfirm {
		return 0, ErrNotConfirming
	}
	end := func(text string) error {
		return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
			return finishTest(ctx, tx, testRow{ID: testID, State: TestFailed, Error: text, FinishedAt: s.now()})
		})
	}
	if !trust {
		return 0, end(Stopped)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(row.ConfirmKey))
	if err != nil {
		return 0, fmt.Errorf("routers: the key to confirm: %w", err)
	}
	subject := RouterSubject(t.RouterID)
	if t.ConfirmHop == "jump" {
		subject = JumpSubject(t.ConfirmAddr)
	}
	if err := s.d.SSH.Pin(ctx, t.ConfirmAddr, subject, key, actor); err != nil && !errors.Is(err, sshx.ErrHostKnown) {
		return 0, err
	}
	if err := end("Fingerprint of " + t.ConfirmAddr + " confirmed: tested again."); err != nil {
		return 0, err
	}
	return s.StartTest(ctx, t.RouterID, w, t.Conn, actor)
}

func (s *Service) stepTest(ctx context.Context, r *jobs.Run) error {
	p, err := decodePayload[testPayload](r)
	if err != nil {
		return err
	}
	t, err := s.Test(ctx, p.TestID, access.All)
	if err != nil {
		return jobs.Permanent(err)
	}
	log, c := r.Log(), t.Conn
	finish := func(res testRow) error {
		res.ID, res.FinishedAt = t.ID, s.now()
		return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
			if res.State == TestConfirm {
				return db.Exec(ctx, tx, `UPDATE routing_tests SET state = 'confirm', confirm_hop = ?, confirm_address = ?, confirm_key = ?, confirm_fp = ?, finished_at = ? WHERE id = ?`,
					res.ConfirmHop, res.ConfirmAddress, res.ConfirmKey, res.ConfirmFP, res.FinishedAt, res.ID)
			}
			if err := finishTest(ctx, tx, res); err != nil || t.RouterID == 0 || res.Version == "" {
				return err
			}
			return s.testedRouter(ctx, tx, t.RouterID, res, r.Info().Actor())
		})
	}
	cl, err := s.d.SSH.Connect(ctx, c.Target(t.RouterID), log)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if unknown, ok := errors.AsType[*sshx.UnknownHostError](err); ok {
			hop := "router"
			if c.JumpHost != "" && unknown.Address == c.JumpAddress() {
				hop = "jump"
			}
			log.Info("First contact with %s (%s): waiting for the admin to confirm the fingerprint.", unknown.Address, unknown.Fingerprint)
			return finish(testRow{
				State: TestConfirm, ConfirmHop: hop, ConfirmAddress: unknown.Address, ConfirmFP: unknown.Fingerprint,
				ConfirmKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(unknown.Key))),
			})
		}
		pr := ProblemOf(c, err)
		log.Warn("%s", pr.Text)
		return finish(testRow{State: TestFailed, Error: pr.Text})
	}
	defer func() { _ = cl.Close() }()

	chk, ran, err := runCheck(ctx, cl, c.Names)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := "The router's check failed: " + err.Error() + "."
		if ran {
			msg = "The router's check printed something unexpected: " + err.Error() + "."
		}
		return finish(testRow{State: TestFailed, Error: msg})
	}
	state := TestPassed
	checks := []CheckResult{{Name: CheckVersion, OK: true, Detail: chk.Version + " · " + chk.Board}}
	switch {
	case chk.Forwarder == 0:
		state = TestWarned
		checks = append(checks, CheckResult{Name: CheckForwarder, Warn: true, Detail: "This router doesn't look set up by the router script: no DoH forwarder " + c.Names.Forwarder + "."})
	case chk.Pin == 0:
		state = TestWarned
		checks = append(checks, CheckResult{Name: CheckForwarder, Warn: true, Detail: "This router doesn't look set up by the router script: no mtvpn:doh pin in " + c.Names.List + "."})
	default:
		checks = append(checks, CheckResult{Name: CheckForwarder, OK: true, Detail: "ok"})
	}
	checks = append(checks, CheckResult{Name: CheckEntries, OK: true, Detail: strconv.Itoa(chk.Entries)})
	file := "proxier-test-" + strconv.FormatInt(t.ID, 10) + ".rsc"
	if err := cl.Put(ctx, file, []byte("# proxier test connection\n"), sshx.TransferOptions{Timeout: time.Minute}); err != nil {
		state = TestFailed
		checks = append(checks, CheckResult{Name: CheckUpload, Detail: "The router refused the upload (" + err.Error() + "): Proxier's group needs the ftp policy."})
	} else {
		if _, err := cl.Run(ctx, routeros.CmdRemoveFile(file), sshx.RunOptions{Timeout: time.Minute}); err != nil {
			log.Warn("Removing %s: %v", file, err)
		}
		checks = append(checks, CheckResult{Name: CheckUpload, OK: true, Detail: "ok"})
	}
	log.Info("RouterOS %s on %s: %s", chk.Version, chk.Board, state)
	out := testRow{State: state, Checks: db.JSON[[]CheckResult]{V: checks}, Version: chk.Version, Board: chk.Board}
	if state == TestFailed {
		out.Error = "The file upload (SFTP) failed."
	}
	return finish(out)
}

func (s *Service) testedRouter(ctx context.Context, tx *sqlx.Tx, id int64, res testRow, actor string) error {
	cur, err := getRouterRow(ctx, tx, id, access.All)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.now()
	if err := db.Exec(ctx, tx, `UPDATE routing_routers SET version = ?, board = ?, last_seen_at = ? WHERE id = ?`, res.Version, res.Board, now, id); err != nil || (res.State != TestPassed && res.State != TestWarned) {
		return err
	}
	if cur.State == StateAwaiting {
		return s.activate(ctx, tx, id, res.Version, res.Board, actor)
	}
	if !cur.ConnectedAt.IsZero() || cur.State != StateActive {
		return nil
	}
	return s.connected(ctx, tx, id, res.Version, res.Board, now, actor, true)
}

func (s *Service) connected(ctx context.Context, tx *sqlx.Tx, id int64, version, board string, at db.Time, actor string, initial bool) error {
	if err := db.Exec(ctx, tx, `UPDATE routing_routers SET connected_at = ? WHERE id = ? AND connected_at IS NULL`, at, id); err != nil {
		return err
	}
	if err := s.record(ctx, tx, "routing.router_connected", id, actor, map[string]any{"version": version, "board": board}); err != nil || !initial {
		return err
	}
	_, err := s.enqueueSync(ctx, tx, id, syncPayload{Trigger: TriggerInitial}, 0, actor)
	return err
}

func (s *Service) testFailed(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
	return db.Exec(ctx, tx, `UPDATE routing_tests SET state = 'failed', error = ?, finished_at = ? WHERE job_id = ? AND state = 'running'`, "The test failed: "+err.Error(), s.now(), j.ID)
}
func (s *Service) testCancelled(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
	return s.testFailed(ctx, tx, j, errors.New("cancelled"))
}

// ---- Status & history -------------------------------------------------------

type Now struct {
	Syncing, Queued, Retry, Testing, Preview bool
	StartAt                                  time.Time
	Attempt                                  int
	JobID, PreviewWaits                      int64
}

func (s *Service) Busy(ctx context.Context, id int64) (Now, error) {
	held, err := s.d.Jobs.Holding(ctx, resourceKey(id))
	if err != nil {
		return Now{}, err
	}
	var n Now
	var running int64
	var previewQueued bool
	for _, h := range held {
		if h.State == jobs.Running {
			running = h.ID
		}
		switch h.Type {
		case JobTest:
			n.Testing = true
		case JobPreview:
			n.Preview, previewQueued = true, previewQueued || h.State != jobs.Running
		case JobSync:
			if h.State == jobs.Running {
				n.Syncing, n.JobID = true, h.ID
			} else if !n.Queued {
				j, err := s.d.Jobs.Job(ctx, h.ID)
				if errors.Is(err, jobs.ErrNotFound) {
					continue
				}
				if err != nil {
					return Now{}, err
				}
				n.Queued, n.StartAt, n.JobID = true, j.RunAfter.Time, h.ID
				if j.Attempt > 0 {
					n.Retry, n.Attempt = true, j.Attempt+1
				}
			}
		}
	}
	if previewQueued {
		n.PreviewWaits = running
	}
	return n, nil
}

func StatusOf(r Router, syncing bool) string {
	switch {
	case syncing:
		return StatusSyncing
	case r.LastResult == "failed":
		return StatusFailed
	case r.LastResult == "synced":
		return StatusSynced
	case !r.Connected():
		return StatusUntested
	}
	return StatusNever
}

type Sync struct {
	ID, RouterID, JobID                          int64
	Kind, Trigger, State, Step, Hop, Error       string
	ReadAt                                       time.Time
	Plan                                         []TagPlan
	Script                                       string
	Added, Updated, Removed, Unchanged, Recorded int
	StartedAt, FinishedAt                        time.Time
}

func (s Sync) Pushed() int { return s.Added + s.Updated + s.Removed }

func syncOf(r syncRow) Sync {
	return Sync{
		ID: r.ID, RouterID: r.RouterID, JobID: r.JobID, Kind: r.Kind, Trigger: r.Trigger, State: r.State,
		Step: r.Step, Hop: r.Hop, Error: r.Error, ReadAt: r.ReadAt.Time, Plan: r.Plan.V, Script: r.Script, Added: r.Added,
		Updated: r.Updated, Removed: r.Removed, Unchanged: r.Unchanged, Recorded: r.Recorded,
		StartedAt: r.StartedAt.Time, FinishedAt: r.FinishedAt.Time,
	}
}

func (s *Service) latestSync(ctx context.Context, id int64, kind string) (Sync, bool, error) {
	r, ok, err := db.GetOpt[syncRow](ctx, s.d.DB.R, syncSelect+` WHERE router_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`, id, kind)
	return syncOf(r), ok, err
}

func (s *Service) Syncs(ctx context.Context, id, before int64, limit int) ([]Sync, error) {
	if before <= 0 {
		before = 1 << 62
	}
	rows, err := db.Select[syncRow](ctx, s.d.DB.R, syncSelect+` WHERE router_id = ? AND id < ? ORDER BY id DESC LIMIT ?`, id, before, limit)
	return store.Map(rows, syncOf), err
}

func (s *Service) SyncRecord(ctx context.Context, id, syncID int64) (Sync, error) {
	r, err := db.Get[syncRow](ctx, s.d.DB.R, syncSelect+` WHERE id = ?`, syncID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && r.RouterID != id) {
		return Sync{}, ErrNotFound
	}
	return syncOf(r), err
}

func (s *Service) LastFailure(ctx context.Context, id int64) (Sync, bool, error) {
	syn, ok, err := s.latestSync(ctx, id, "sync")
	return syn, ok && syn.State == "failed", err
}
func (s *Service) LatestDrift(ctx context.Context, id int64) (Sync, bool, error) {
	return s.latestSync(ctx, id, "drift")
}
func (s *Service) LatestPreview(ctx context.Context, id int64) (Sync, bool, error) {
	syn, ok, err := s.latestSync(ctx, id, "preview")
	return syn, ok && s.d.Now().Sub(syn.StartedAt) <= PreviewShown, err
}
func (s *Service) RemovalJob(ctx context.Context, id int64) (int64, error) {
	syn, _, err := s.latestSync(ctx, id, "removal")
	return syn.JobID, err
}
func (s *Service) LatestPlan(ctx context.Context, id int64) (Sync, bool, error) {
	r, ok, err := db.GetOpt[syncRow](ctx, s.d.DB.R, syncSelect+` WHERE router_id = ? AND kind IN ('sync','preview') AND read_at IS NOT NULL ORDER BY read_at DESC, id DESC LIMIT 1`, id)
	return syncOf(r), ok, err
}

func (s *Service) Applied(ctx context.Context, id int64) (map[string]Applied, error) {
	rows, err := db.Select[struct {
		Tag       string  `db:"tag"`
		Hash      string  `db:"hash"`
		Suffix    int     `db:"suffix"`
		Exact     int     `db:"exact"`
		AppliedAt db.Time `db:"applied_at"`
	}](ctx, s.d.DB.R, `SELECT tag, hash, suffix, exact, applied_at FROM routing_router_tags WHERE router_id = ? ORDER BY tag`, id)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Applied, len(rows))
	for _, r := range rows {
		out[r.Tag] = Applied{Hash: r.Hash, Suffix: r.Suffix, Exact: r.Exact, At: r.AppliedAt.Time}
	}
	return out, nil
}

func (s *Service) Prune(ctx context.Context) (syncs, tests int64, err error) {
	now := s.d.Now()
	return syncs, tests, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		syncs, err = db.ExecAffected(ctx, tx, `DELETE FROM routing_syncs WHERE state <> 'running' AND started_at < ? AND id NOT IN (
			SELECT id FROM (SELECT id, row_number() OVER (PARTITION BY router_id ORDER BY id DESC) AS n FROM routing_syncs) WHERE n <= ?)`, db.At(now.Add(-syncRetention)), syncKeep)
		if err != nil {
			return err
		}
		tests, err = db.ExecAffected(ctx, tx, `DELETE FROM routing_tests WHERE state <> 'running' AND created_at < ?`, db.At(now.Add(-testRetention)))
		return err
	})
}
