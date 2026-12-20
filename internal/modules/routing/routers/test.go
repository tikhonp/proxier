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

type Test struct {
	ID                           int64
	RouterID                     int64 `db:"router_id"`
	JobID                        int64 `db:"job_id"`
	State, Version, Board, Error string
	ConfirmHop                   string        `db:"confirm_hop"`
	ConfirmAddr                  string        `db:"confirm_address"`
	ConfirmFP                    string        `db:"confirm_fp"`
	Conn                         Connection    `db:"-"`
	Checks                       []CheckResult `db:"-"`
	CreatedAt                    time.Time     `db:"-"`
}

func (t Test) Done() bool { return t.State != TestRunning }

type CheckResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Warn   bool   `json:"warn,omitempty"`
	Detail string `json:"detail"`
}

type testRow struct {
	Test
	OwnerID    int64 `db:"owner_id"`
	Form       db.JSON[Connection]
	Checks     db.JSON[[]CheckResult]
	ConfirmKey string  `db:"confirm_key"`
	CreatedAt  db.Time `db:"created_at"`
	FinishedAt db.Time `db:"finished_at"`
}

func testOf(r testRow) Test {
	out := r.Test
	out.Conn, out.Checks, out.CreatedAt = r.Form.V, r.Checks.V, r.CreatedAt.Time
	return out
}

type testPayload struct {
	TestID int64 `json:"test_id"`
}

func finishTest(w *store.Tx, t testRow) {
	w.Exec(`UPDATE routing_tests SET state = ?, checks = ?, version = ?, board = ?, error = ?, finished_at = ?, confirm_hop = '', confirm_address = '', confirm_key = '', confirm_fp = '' WHERE id = ?`,
		t.State, store.JSON(t.Checks.V, "[]"), t.Version, t.Board, t.Error, t.FinishedAt, t.ID)
}

func (s *Service) StartTest(ctx context.Context, routerID int64, w access.Who, c Connection, actor string) (id int64, err error) {
	c = c.Normalize()
	if fe := c.Validate(); fe != nil {
		return 0, fe
	}
	err = store.Write(ctx, s.d.DB, func(tx *store.Tx) {
		req := jobs.Request{Type: JobTest, CreatedBy: actor}
		if routerID != 0 {
			scope := w.Scope(access.Routing)
			rt, err := getRouterRow(ctx, tx.Tx, routerID, scope)
			if err == nil {
				err = store.CanWrite(scope, rt.OwnerID)
			}
			if tx.Fail(err) {
				return
			}
			req.ResourceKey, req.Subject = resourceKey(routerID), Subject(routerID)
		}
		id = tx.Insert(`INSERT INTO routing_tests (owner_id, router_id, form, state, created_at) VALUES (?, ?, ?, 'running', ?)`, w.Member, db.Nullable(routerID), store.JSON(c, "{}"), s.now())
		req.Payload = testPayload{TestID: id}
		tx.SetCol("routing_tests", "job_id", tx.Enq(s.d.Jobs, req).ID, id)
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
			return testRow{}, ErrTestNotFound
		}
		return r, nil
	}
	if _, err = getRouterRow(ctx, s.d.DB.R, r.RouterID, scope); err != nil {
		return testRow{}, store.Pick(errors.Is(err, ErrNotFound), ErrTestNotFound, err)
	}
	return r, nil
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
		_, err = s.toChange(ctx, t.RouterID, scope)
	} else {
		err = store.CanWrite(scope, row.OwnerID)
	}
	if err != nil {
		return 0, err
	}
	if t.State != TestConfirm {
		return 0, ErrNotConfirming
	}
	end := func(text string) error {
		return store.Write(ctx, s.d.DB, func(tx *store.Tx) {
			finishTest(tx, testRow{Test: Test{ID: testID, State: TestFailed, Error: text}, FinishedAt: s.now()})
		})
	}
	if !trust {
		return 0, end(Stopped)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(row.ConfirmKey))
	if err != nil {
		return 0, fmt.Errorf("routers: the key to confirm: %w", err)
	}
	subject := store.Pick(t.ConfirmHop == "jump", JumpSubject(t.ConfirmAddr), RouterSubject(t.RouterID))
	if err := s.d.SSH.Pin(ctx, t.ConfirmAddr, subject, key, actor); err != nil && !errors.Is(err, sshx.ErrHostKnown) {
		return 0, err
	}
	if err := end("Fingerprint of " + t.ConfirmAddr + " confirmed: tested again."); err != nil {
		return 0, err
	}
	return s.StartTest(ctx, t.RouterID, w, t.Conn, actor)
}

func (s *Service) stepTest(ctx context.Context, r *jobs.Run) error {
	return store.JobStep(func(ctx context.Context, p testPayload) (Test, error) {
		return s.Test(ctx, p.TestID, access.All)
	}, ErrTestNotFound, func(ctx context.Context, r *jobs.Run, t Test) error {
		log, c := r.Log(), t.Conn
		finish := func(res testRow) error {
			res.ID, res.FinishedAt = t.ID, s.now()
			return store.Write(ctx, s.d.DB, func(w *store.Tx) {
				if res.State == TestConfirm {
					w.Exec(`UPDATE routing_tests SET state = 'confirm', confirm_hop = ?, confirm_address = ?, confirm_key = ?, confirm_fp = ?, finished_at = ? WHERE id = ?`,
						res.ConfirmHop, res.ConfirmAddr, res.ConfirmKey, res.ConfirmFP, res.FinishedAt, res.ID)
					return
				}
				finishTest(w, res)
				if t.RouterID != 0 && res.Version != "" {
					s.testedRouter(w, t.RouterID, res, r.Info().Actor())
				}
			})
		}
		fail := func(msg string) error { return finish(testRow{Test: Test{State: TestFailed, Error: msg}}) }
		cl, err := s.d.SSH.Connect(ctx, c.Target(t.RouterID), log)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if u, ok := errors.AsType[*sshx.UnknownHostError](err); ok {
				hop := store.Pick(c.JumpHost != "" && u.Address == c.JumpAddress(), "jump", "router")
				log.Info("First contact with %s (%s): waiting for the admin to confirm the fingerprint.", u.Address, u.Fingerprint)
				return finish(testRow{Test: Test{State: TestConfirm, ConfirmHop: hop, ConfirmAddr: u.Address, ConfirmFP: u.Fingerprint}, ConfirmKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(u.Key)))})
			}
			pr := ProblemOf(c, err)
			log.Warn("%s", pr.Text)
			return fail(pr.Text)
		}
		defer func() { _ = cl.Close() }()
		chk, ran, err := runCheck(ctx, cl, c.Names)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fail(store.Pick(ran, "The router's check printed something unexpected: ", "The router's check failed: ") + err.Error() + ".")
		}
		warnMsg := store.Pick(chk.Forwarder == 0, "no DoH forwarder "+c.Names.Forwarder, store.Pick(chk.Pin == 0, "no mtvpn:doh pin in "+c.Names.List, ""))
		state := store.Pick(warnMsg != "", TestWarned, TestPassed)
		checks := []CheckResult{
			{Name: CheckVersion, OK: true, Detail: chk.Version + " · " + chk.Board},
			{Name: CheckForwarder, OK: warnMsg == "", Warn: warnMsg != "", Detail: store.Pick(warnMsg != "", "This router doesn't look set up by the router script: "+warnMsg+".", "ok")},
			{Name: CheckEntries, OK: true, Detail: strconv.Itoa(chk.Entries)},
		}
		file := "proxier-test-" + strconv.FormatInt(t.ID, 10) + ".rsc"
		if err := cl.Put(ctx, file, []byte("# proxier test connection\n"), sshx.TransferOptions{Timeout: time.Minute}); err != nil {
			state, checks = TestFailed, append(checks, CheckResult{Name: CheckUpload, Detail: "The router refused the upload (" + err.Error() + "): Proxier's group needs the ftp policy."})
		} else {
			if _, err := cl.Run(ctx, routeros.CmdRemoveFile(file), sshx.RunOptions{Timeout: time.Minute}); err != nil {
				log.Warn("Removing %s: %v", file, err)
			}
			checks = append(checks, CheckResult{Name: CheckUpload, OK: true, Detail: "ok"})
		}
		log.Info("RouterOS %s on %s: %s", chk.Version, chk.Board, state)
		return finish(testRow{Test: Test{State: state, Version: chk.Version, Board: chk.Board, Error: store.Pick(state == TestFailed, "The file upload (SFTP) failed.", "")}, Checks: db.JSON[[]CheckResult]{V: checks}})
	})(ctx, r)
}

func (s *Service) testedRouter(w *store.Tx, id int64, res testRow, actor string) {
	if w.Err != nil {
		return
	}
	cur, err := getRouterRow(w.Ctx, w.Tx, id, access.All)
	if errors.Is(err, ErrNotFound) || w.Fail(err) {
		return
	}
	now := s.now()
	w.Exec(`UPDATE routing_routers SET version = ?, board = ?, last_seen_at = ? WHERE id = ?`, res.Version, res.Board, now, id)
	if res.State != TestPassed && res.State != TestWarned {
		return
	}
	if cur.State == StateAwaiting {
		s.activate(w, id, res.Version, res.Board, actor)
	} else if cur.ConnectedAt.IsZero() && cur.State == StateActive {
		s.connected(w, id, res.Version, res.Board, now, actor, true)
	}
}

func (s *Service) connected(w *store.Tx, id int64, version, board string, at db.Time, actor string, initial bool) {
	w.Exec(`UPDATE routing_routers SET connected_at = ? WHERE id = ? AND connected_at IS NULL`, at, id)
	s.rec(w, "routing.router_connected", id, actor, map[string]any{"version": version, "board": board})
	if initial {
		s.enqSync(w, id, syncPayload{Trigger: TriggerInitial}, 0, actor)
	}
}

func (s *Service) testFailed(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
	return db.Exec(ctx, tx, `UPDATE routing_tests SET state = 'failed', error = ?, finished_at = ? WHERE job_id = ? AND state = 'running'`, "The test failed: "+err.Error(), s.now(), j.ID)
}

// ---- Status & history -------------------------------------------------------

type Now struct {
	Syncing, Queued, Retry, Testing, Preview bool
	StartAt                                  time.Time
	Attempt                                  int
	JobID, PreviewWaits                      int64
}

func (s *Service) Busy(ctx context.Context, id int64) (n Now, err error) {
	held, err := s.d.Jobs.Holding(ctx, resourceKey(id))
	if err != nil {
		return n, err
	}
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

func (s *Service) latestSync(ctx context.Context, id int64, kind string) (Sync, bool, error) {
	r, ok, err := db.GetOpt[syncRow](ctx, s.d.DB.R, syncSelect+` WHERE router_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`, id, kind)
	return syncOf(r), ok, err
}
func (s *Service) Syncs(ctx context.Context, id, before int64, limit int) ([]Sync, error) {
	rows, err := db.Select[syncRow](ctx, s.d.DB.R, syncSelect+` WHERE router_id = ? AND id < ? ORDER BY id DESC LIMIT ?`, id, store.Pick(before <= 0, int64(1<<62), before), limit)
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
		Tag, Hash     string
		Suffix, Exact int
		AppliedAt     db.Time `db:"applied_at"`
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
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		syncs, w.Err = db.ExecAffected(ctx, w.Tx, `DELETE FROM routing_syncs WHERE state <> 'running' AND started_at < ? AND id NOT IN (
			SELECT id FROM (SELECT id, row_number() OVER (PARTITION BY router_id ORDER BY id DESC) AS n FROM routing_syncs) WHERE n <= ?)`, db.At(now.Add(-syncRetention)), syncKeep)
		tests = store.Load(&w.Err, func() (int64, error) {
			return db.ExecAffected(ctx, w.Tx, `DELETE FROM routing_tests WHERE state <> 'running' AND created_at < ?`, db.At(now.Add(-testRetention)))
		})
	})
	return syncs, tests, err
}
