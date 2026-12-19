package health

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/stats"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	JobReference     = "servers.reference"
	JobRound         = "servers.round"
	JobSelfcheck     = "servers.selfcheck"
	JobProxytest     = "servers.proxytest"
	JobExternal      = "servers.external"
	JobExternalRound = "servers.external_round"
	JobEvaluate      = "servers.evaluate"
	JobResume        = "servers.resume"
	JobReminders     = "servers.reminders"
	JobStatsRollup   = "servers.stats_rollup"
	JobNodes         = "servers.checkhost_nodes"
	JobPreviousRound = "servers.previous_round"
	JobPreviousTest  = "servers.previous_test"
	AfterChangeDelay = 90 * time.Second
)

var (
	ErrNotActive = errors.New("health: the server is not active")
	homeSubject  = events.Subject{Type: "home", ID: "1"}
)

type Setup struct {
	Server       store.Server
	Dir          string
	Checks       []manifest.Check
	ProxyTestURL string
}

type Seams struct {
	ProxyTest    func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result
	ProxyOptions func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options
	RemoteEnv    func(log *jobs.Logger) remote.Env
}

type Deps struct {
	DB       *db.DB
	Events   *events.Catalog
	Vault    *vault.Vault
	Jobs     *jobs.System
	SSH      *sshx.SSH
	Settings *settings.Store
	I18n     *i18n.Catalog
	Stats    *stats.Service
	Log      *slog.Logger
	Setup    func(ctx context.Context, serverID int64) (Setup, error)
	Seams    func() Seams
}

type Service struct {
	Deps
	Now         func() time.Time
	ProxyDelay  time.Duration
	EvalDelay   time.Duration
	ChangeDelay time.Duration
	CheckHost   func() *checkhost.Client
	Dial        func(ctx context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error)
	HTTP        *http.Client
}

func New(d Deps) *Service {
	return &Service{Deps: d, Now: time.Now, ProxyDelay: 150 * time.Second, EvalDelay: WaitForExternal}
}

func (s *Service) seams() Seams {
	var sm Seams
	if s.Seams != nil {
		sm = s.Seams()
	}
	if sm.ProxyTest == nil {
		sm.ProxyTest = proxy.Test
	}
	return sm
}

func serverKey(id int64) string     { return "server:" + strconv.FormatInt(id, 10) }
func checkable(h store.Health) bool { return h.State == "active" && !h.Retiring }
func unpaused(h store.Health) bool  { return checkable(h) && h.PausedUntil.IsZero() }

func splitList(v string) (out []string) {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type payload struct {
	ServerID int64  `json:"server_id"`
	Kind     string `json:"kind,omitempty"`
	Skipped  string `json:"skipped,omitempty"`
}

func (s *Service) step(name string, fn func(context.Context, *jobs.Run, payload) error) jobs.Step {
	return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
		var p payload
		if err := r.Payload(&p); err != nil {
			return err
		}
		return fn(ctx, r, p)
	})
}

func (s *Service) JobTypes() []jobs.Type {
	typ := func(name string, q jobs.Queue, steps ...jobs.Step) jobs.Type {
		return jobs.Type{Name: name, Queue: q, MaxAttempts: 1, Quiet: true, Steps: steps}
	}
	cs := jobs.CancellableStep
	return []jobs.Type{
		typ(JobReference, jobs.Checks, cs("check", s.referenceStep)),
		typ(JobRound, jobs.Checks, cs("enqueue", s.roundStep)),
		typ(JobSelfcheck, jobs.Checks, s.step("check", s.selfcheckStep), s.step("evaluate", s.evaluateStep)),
		typ(JobProxytest, jobs.Checks, s.step("test", s.proxytestStep), s.step("evaluate", s.evaluateStep)),
		typ(JobExternal, jobs.Checks, s.step("check", s.externalStep), s.step("evaluate", s.evaluateStep)),
		typ(JobExternalRound, jobs.Checks, cs("enqueue", s.externalRoundStep)),
		typ(JobEvaluate, jobs.Checks, s.step("evaluate", s.evaluateStep)),
		typ(JobResume, jobs.Checks, s.step("resume", s.resumeStep)),
		typ(JobReminders, jobs.Checks, cs("remind", s.remindersStep)),
		typ(JobStatsRollup, jobs.Maintenance, cs("rollup", func(ctx context.Context, r *jobs.Run) error {
			if err := s.Stats.Rollup(ctx); err != nil {
				return err
			}
			r.Log().Info("Rolled up samples and pruned old results")
			return nil
		})),
		typ(JobNodes, jobs.Maintenance, cs("refresh", s.nodesStep)),
		typ(JobPreviousRound, jobs.Checks, cs("enqueue", s.previousRoundStep)),
		typ(JobPreviousTest, jobs.Checks, s.step("test", s.previousTestStep)),
	}
}

func (s *Service) Schedules() []jobs.Schedule {
	ps := func(name, typ, key, setting string, every, jitter time.Duration) jobs.Schedule {
		sc := jobs.Periodic(typ, every, jitter, key)
		sc.Name, sc.Setting = name, setting
		return sc
	}
	return []jobs.Schedule{
		jobs.Periodic(JobReference, time.Minute, 0, "reference"),
		ps("servers.round", JobRound, "round", conf.SelfcheckEvery, 5*time.Minute, 30*time.Second),
		ps("servers.external_round", JobExternalRound, "external_round", conf.ExternalEvery, 30*time.Minute, 3*time.Minute),
		ps("servers.previous_round", JobPreviousRound, "previous_round", conf.PreviousIPEvery, 30*time.Minute, 3*time.Minute),
		{Name: "servers.checkhost_nodes", At: "04:10", Request: func(context.Context) (jobs.Request, error) {
			return jobs.Request{Type: JobNodes, CoalescingKey: "nodes"}, nil
		}},
		jobs.Periodic(JobReminders, time.Hour, 0, "reminders"),
		jobs.Periodic(JobStatsRollup, time.Hour, 0, "rollup"),
	}
}

// Config is the settings the checks read.
type Config struct {
	Thresholds      Thresholds
	Remote          remote.Thresholds
	SelfEvery       time.Duration
	ExternalEvery   time.Duration
	OnDemandAfter   time.Duration
	HourlyCap       int
	ReminderEvery   time.Duration
	NodesRU, Abroad []string
}

func (s *Service) Config(ctx context.Context) (Config, error) {
	var c Config
	var err error
	d := func(key string) time.Duration {
		if err != nil {
			return 0
		}
		var v time.Duration
		v, err = s.Settings.GetDuration(ctx, key)
		return v
	}
	n := func(key string) int {
		if err != nil {
			return 0
		}
		var v int64
		v, err = s.Settings.GetInt(ctx, key)
		return int(v)
	}
	list := func(key string) []string {
		if err != nil {
			return nil
		}
		var v string
		v, err = s.Settings.Get(ctx, key)
		return splitList(v)
	}
	c.Thresholds = Thresholds{SlowFirstByte: d(conf.SlowFirstByte), SlowKbps: n(conf.SlowKbps), Confirmations: n(conf.FlapConfirmations)}
	c.Remote = remote.Thresholds{CertWarnDays: n(conf.CertWarnDays), DiskWarnPct: float64(n(conf.DiskWarnPct)), DiskFailPct: float64(n(conf.DiskFailPct)), Now: s.Now}
	c.SelfEvery, c.ExternalEvery, c.OnDemandAfter = d(conf.SelfcheckEvery), d(conf.ExternalEvery), d(conf.ExternalOnDemandAfter)
	c.HourlyCap, c.ReminderEvery = n(conf.ExternalHourlyCap), d(conf.ReminderEvery)
	c.NodesRU, c.Abroad = list(conf.ExternalNodesRU), list(conf.ExternalNodesAbroad)
	return c, err
}

func (s *Service) checkhostClient(checked int64) *checkhost.Client {
	c := &checkhost.Client{}
	if s.CheckHost != nil {
		c = s.CheckHost()
	}
	if c.Via == nil {
		c.Via = func(ctx context.Context) (checkhost.Route, error) { return s.routeAround(ctx, checked) }
	}
	return c
}

func (s *Service) routeAround(ctx context.Context, checked int64) (checkhost.Route, error) {
	all, err := store.ListServers(ctx, s.DB.R)
	if err != nil {
		return checkhost.Route{}, err
	}
	slices.SortStableFunc(all, func(a, b store.Server) int {
		if (a.ID == checked) != (b.ID == checked) {
			if a.ID == checked {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for _, srv := range all {
		if srv.State != "active" || srv.Retiring() || srv.Health != Healthy {
			continue
		}
		rows, err := store.Endpoints(ctx, s.DB.R, srv.ID)
		if err != nil {
			return checkhost.Route{}, err
		}
		eps, err := sealed.OpenEndpoints(s.Vault, rows)
		if err != nil {
			return checkhost.Route{}, err
		}
		if len(eps) == 0 {
			continue
		}
		dial := s.Dial
		if dial == nil {
			dial = func(ctx context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
				return proxy.Dialer(ctx, e, proxy.Options{})
			}
		}
		d, closer, err := dial(ctx, eps[0])
		if err != nil {
			return checkhost.Route{}, fmt.Errorf("through %s: %w", srv.Name, err)
		}
		return checkhost.Route{
			Name: srv.Name, Close: closer.Close,
			HTTP: &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DialContext: d, TLSHandshakeTimeout: 10 * time.Second}},
		}, nil
	}
	return checkhost.Route{}, errors.New("no server is healthy to go through")
}

// Stored JSON detail shapes shared by writers and Load.
type selfCheckItem struct {
	Kind    string `json:"kind"`
	Pass    bool   `json:"pass"`
	Message string `json:"message"`
}
type selfDetail struct {
	Checks []selfCheckItem `json:"checks"`
	Error  string          `json:"error,omitempty"`
}
type nodeDetail struct {
	Region  string `json:"region"`
	Country string `json:"country"`
	MS      int    `json:"ms"`
	Error   string `json:"error"`
}
type proxyDetail struct {
	URL         string `json:"url"`
	ConnectMS   int    `json:"connect_ms"`
	TLSMS       int    `json:"tls_ms"`
	FirstByteMS int    `json:"first_byte_ms"`
	Kbps        int    `json:"kbps"`
	Bytes       int64  `json:"bytes"`
	Error       string `json:"error,omitempty"`
	Small       bool   `json:"small_object,omitempty"`
}

// Load reads a server's fresh, conclusive check state at now.
func (s *Service) Load(ctx context.Context, id int64, now time.Time) (CheckState, error) {
	cfg, err := s.Config(ctx)
	if err != nil {
		return CheckState{}, err
	}
	h, err := store.GetHealth(ctx, s.DB.R, id)
	if err != nil {
		return CheckState{}, err
	}
	in := CheckState{Paused: !h.PausedUntil.IsZero(), Proxy: map[string]ProxyResult{}}
	if in.Home, _, err = store.GetHome(ctx, s.DB.R); err != nil {
		return in, err
	}
	if in.Paused && h.PausedUntil.Before(store.PausedForever.Time) {
		in.PausedUntil = h.PausedUntil.Time
	}
	if aw := ParseDetail(h.Detail).Awaiting; aw != "" {
		in.AwaitingExternal, _ = time.Parse(time.RFC3339Nano, aw)
	}
	rows, err := store.Endpoints(ctx, s.DB.R, id)
	if err != nil {
		return in, err
	}
	for _, r := range rows {
		in.Endpoints = append(in.Endpoints, r.Key)
	}
	fresh := func(at db.Time, interval time.Duration) bool {
		return !at.Before(now.Add(-2*interval)) && !at.Before(h.IPChangedAt.Time)
	}

	self, err := store.LatestResults(ctx, s.DB.R, id, "self")
	if err != nil {
		return in, err
	}
	for _, r := range self {
		if r.Inconclusive || r.Class == "skipped" || !fresh(r.At, cfg.SelfEvery) {
			continue
		}
		var d selfDetail
		_ = json.Unmarshal([]byte(r.Detail), &d)
		sr := SelfResult{At: r.At.Time, Class: r.Class, Error: d.Error}
		for _, c := range d.Checks {
			if !c.Pass {
				sr.Failures = append(sr.Failures, Failure{Kind: c.Kind, Message: c.Message})
			}
		}
		in.Self = &sr
	}
	prox, err := store.LatestResults(ctx, s.DB.R, id, "proxy")
	if err != nil {
		return in, err
	}
	for _, r := range prox {
		if r.Inconclusive || !fresh(r.At, cfg.SelfEvery) {
			continue
		}
		var d proxyDetail
		_ = json.Unmarshal([]byte(r.Detail), &d)
		in.Proxy[r.EndpointKey] = ProxyResult{At: r.At.Time, OK: r.OK, Class: r.Class, Error: d.Error, FirstByteMS: d.FirstByteMS, Kbps: d.Kbps}
	}
	ext, err := store.LatestResults(ctx, s.DB.R, id, "external")
	if err != nil {
		return in, err
	}
	var newest db.Time
	for _, r := range ext {
		if r.At.After(newest.Time) {
			newest = r.At
		}
	}
	if !newest.IsZero() && fresh(newest, cfg.ExternalEvery) {
		er := ExternalResult{At: newest.Time}
		for _, r := range ext {
			if !r.At.Equal(newest.Time) || r.Inconclusive || r.Class == "skipped" || r.Class == "unavailable" {
				continue
			}
			var d nodeDetail
			_ = json.Unmarshal([]byte(r.Detail), &d)
			er.Nodes = append(er.Nodes, NodeAnswer{Node: r.Vantage, Country: d.Country, Abroad: d.Region == regionAbroad, OK: r.OK, MS: d.MS, Error: d.Error})
		}
		if len(er.Nodes) > 0 {
			in.External = &er
		}
	}
	return in, nil
}

// Evaluate looks at a server's latest results and applies the verdict.
func (s *Service) Evaluate(ctx context.Context, id int64, actor string) error {
	h, err := store.GetHealth(ctx, s.DB.R, id)
	if err != nil || !checkable(h) {
		return err
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	now := s.Now()
	in, err := s.Load(ctx, id, now)
	if err != nil {
		return err
	}
	o := Evaluate(in, cfg.Thresholds, now)
	if o.Wait {
		waiting := false
		if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			cur, err := store.GetHealth(ctx, tx, id)
			if err != nil || ParseDetail(cur.Detail).Awaiting == "" {
				return err
			}
			waiting = true
			_, err = s.Jobs.Enqueue(ctx, tx, jobs.Request{
				Type: JobEvaluate, Subject: store.ServerSubject(id), CoalescingKey: "evaluate:" + strconv.FormatInt(id, 10),
				Delay: s.EvalDelay, CreatedBy: actor, Payload: map[string]any{"server_id": id},
			})
			return err
		}); err != nil {
			return err
		}
		if waiting {
			s.Jobs.Kick()
			return nil
		}
		return s.Evaluate(ctx, id, actor)
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error { _, err := s.Apply(ctx, tx, id, o, actor); return err })
}

// Apply writes a verdict in tx, reporting whether the state changed.
func (s *Service) Apply(ctx context.Context, tx *sqlx.Tx, id int64, o Outcome, actor string) (bool, error) {
	if o.Frozen || o.Wait {
		return false, nil
	}
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || !checkable(h) || (!h.PausedUntil.IsZero()) != (o.Candidate == Paused) {
		return false, err
	}
	now := db.At(s.Now())
	detail := Detail{At: now.Time, Candidate: o.Candidate, Rule: o.Rule, Reason: o.Reason, Summary: o.Summary, Awaiting: ParseDetail(h.Detail).Awaiting}
	change := func(proxyAt db.Time) (bool, error) {
		if err := s.recordChange(ctx, tx, id, h.Health, o, now, actor); err != nil {
			return false, err
		}
		return true, store.SetEvaluation(ctx, tx, id, o.Candidate, 0, proxyAt, detail.String())
	}
	if o.Immediate {
		if h.Health != o.Candidate {
			return change(db.Time{})
		}
		return false, store.SetDetail(ctx, tx, id, detail.String())
	}
	if o.ProxyRound.IsZero() || !o.ProxyRound.After(h.CountedProxyAt.Time) {
		return false, store.SetDetail(ctx, tx, id, detail.String())
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return false, err
	}
	proxyAt := db.At(o.ProxyRound)
	if changed, count := nextCandidate(h.Health, o.Candidate, h.Candidate.String, h.CandidateCount, cfg.Thresholds.Confirmations, h.Health == Unknown); changed {
		return change(proxyAt)
	} else {
		return false, store.SetEvaluation(ctx, tx, id, o.Candidate, count, proxyAt, detail.String())
	}
}

func (s *Service) recordChange(ctx context.Context, tx *sqlx.Tx, id int64, from string, o Outcome, now db.Time, actor string) error {
	if err := store.SetHealthState(ctx, tx, id, o.Candidate, now, o.Reason.String()); err != nil {
		return err
	}
	_, err := s.Events.Record(ctx, tx, events.Event{
		Type: "server.health_changed", Subject: store.ServerSubject(id), Actor: actor,
		Payload: map[string]any{
			"from": from, "to": o.Candidate, "reason": RenderReason(s.I18n.Localizer(i18n.EN, time.UTC), o.Reason),
			"reason_key": o.Reason.Key, "reason_args": o.Reason.Args, "summary": o.Summary,
		},
	})
	return err
}

// --- rounds, pause, resume, RunNow, reminders, reference

func (s *Service) enqueueRound(ctx context.Context, tx *sqlx.Tx, id int64, actor string, proxyDelay time.Duration) (skipped bool, err error) {
	sid := strconv.FormatInt(id, 10)
	if _, err = s.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobSelfcheck, ResourceKey: serverKey(id), SkipIfBusy: true, CoalescingKey: "selfcheck:" + sid,
		Payload: payload{ServerID: id}, CreatedBy: actor,
	}); errors.Is(err, jobs.ErrSkipped) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	_, err = s.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobProxytest, Subject: store.ServerSubject(id), CoalescingKey: "proxytest:" + sid,
		Delay: proxyDelay, Payload: payload{ServerID: id}, CreatedBy: actor,
	})
	return false, err
}

func (s *Service) enqueueForEach(ctx context.Context, ids []int64, fn func(*sqlx.Tx, int, int64) error) error {
	for i, id := range ids {
		if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error { return fn(tx, i, id) }); err != nil {
			return err
		}
	}
	s.Jobs.Kick()
	return nil
}

func (s *Service) roundStep(ctx context.Context, r *jobs.Run) error {
	ids, err := store.CheckableServerIDs(ctx, s.DB.R)
	if err != nil {
		return err
	}
	queued := 0
	if err := s.enqueueForEach(ctx, ids, func(tx *sqlx.Tx, _ int, id int64) error {
		skipped, err := s.enqueueRound(ctx, tx, id, r.Info().Actor(), s.ProxyDelay)
		if err == nil {
			if skipped {
				r.Log().Info("Server %d is busy with another job: skipped this round", id)
			} else {
				queued++
			}
		}
		return err
	}); err != nil {
		return err
	}
	r.Log().Info("Queued checks for %d of %d servers", queued, len(ids))
	return nil
}

func (s *Service) evaluateStep(ctx context.Context, r *jobs.Run, p payload) error {
	if p.Skipped != "" {
		r.Log().Info("Nothing to evaluate: %s", p.Skipped)
		return nil
	}
	return s.Evaluate(ctx, p.ServerID, r.Info().Actor())
}

func (s *Service) remindersStep(ctx context.Context, r *jobs.Run) error {
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		list, err := store.ListHealth(ctx, tx)
		if err != nil {
			return err
		}
		now := db.At(s.Now())
		for _, h := range list {
			if (h.Health != Blocked && h.Health != Down) || h.Since.IsZero() || h.Retiring {
				continue
			}
			ref := h.Since
			if !h.RemindedAt.IsZero() {
				ref = h.RemindedAt
			}
			if now.Sub(ref.Time) < cfg.ReminderEvery {
				continue
			}
			if _, err := s.Events.Record(ctx, tx, events.Event{
				Type: "server.still_unhealthy", Subject: store.ServerSubject(h.ServerID), Actor: r.Info().Actor(),
				Payload: map[string]any{"state": h.Health, "since": h.Since.Format(db.TimeLayout)},
			}); err != nil {
				return err
			}
			if err := store.SetReminded(ctx, tx, h.ServerID, now); err != nil {
				return err
			}
			r.Log().Info("Reminder: server %d is still %s", h.ServerID, h.Health)
		}
		return nil
	})
}

// Pause stops checks of servers for d, or until resumed.
func (s *Service) Pause(ctx context.Context, ids []int64, d time.Duration, untilResumed bool, actor string) error {
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := db.At(s.Now())
		for _, id := range ids {
			h, err := store.GetHealth(ctx, tx, id)
			if errors.Is(err, store.ErrNotFound) || (err == nil && !checkable(h)) {
				continue
			}
			if err != nil {
				return err
			}
			if _, err := s.Jobs.CancelQueued(ctx, tx, JobResume, store.ServerSubject(id), actor); err != nil {
				return err
			}
			until, reason, ev := store.PausedForever, Reason{Key: "health.reason.paused_forever"}, map[string]any{"until_resumed": untilResumed}
			if !untilResumed {
				until = db.At(now.Add(d))
				reason = Reason{Key: "health.reason.paused", Args: map[string]any{"until": until.UTC().Format(time.RFC3339)}}
				ev["until"] = until.Format(db.TimeLayout)
			}
			if err := store.SetPaused(ctx, tx, id, until); err != nil {
				return err
			}
			o := Outcome{Candidate: Paused, Reason: reason, Summary: map[string]any{"rule": "1"}}
			if h.Health != Paused {
				if err := s.recordChange(ctx, tx, id, h.Health, o, now, actor); err != nil {
					return err
				}
			} else if err := store.SetHealthState(ctx, tx, id, Paused, h.Since, reason.String()); err != nil {
				return err
			}
			if _, err := s.Events.Record(ctx, tx, events.Event{Type: "server.checks_paused", Subject: store.ServerSubject(id), Actor: actor, Payload: ev}); err != nil {
				return err
			}
			if !untilResumed {
				if _, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
					Type: JobResume, Subject: store.ServerSubject(id), Delay: d, Payload: payload{ServerID: id}, CreatedBy: actor,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil {
		s.Jobs.Kick()
	}
	return err
}

func (s *Service) Resume(ctx context.Context, id int64, actor string) error {
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := s.Jobs.CancelQueued(ctx, tx, JobResume, store.ServerSubject(id), actor); err != nil {
			return err
		}
		return s.resumeTx(ctx, tx, id, actor, "member")
	})
	if err == nil {
		s.Jobs.Kick()
	}
	return err
}

func (s *Service) resumeTx(ctx context.Context, tx *sqlx.Tx, id int64, actor, by string) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || h.State != "active" || h.PausedUntil.IsZero() {
		return err
	}
	if err := store.ClearPaused(ctx, tx, id); err != nil {
		return err
	}
	o := Outcome{Candidate: Unknown, Reason: Reason{Key: "health.reason.waiting"}, Summary: map[string]any{"rule": "resume"}}
	if err := s.recordChange(ctx, tx, id, h.Health, o, db.At(s.Now()), actor); err != nil {
		return err
	}
	if _, err := s.Events.Record(ctx, tx, events.Event{Type: "server.checks_resumed", Subject: store.ServerSubject(id), Actor: actor, Payload: map[string]any{"by": by}}); err != nil {
		return err
	}
	_, err = s.enqueueRound(ctx, tx, id, actor, s.ProxyDelay)
	return err
}

func (s *Service) resumeStep(ctx context.Context, r *jobs.Run, p payload) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		h, err := store.GetHealth(ctx, tx, p.ServerID)
		if err != nil {
			return err
		}
		if h.PausedUntil.IsZero() || h.PausedUntil.After(s.Now()) {
			r.Log().Info("Nothing to resume: the pause was changed")
			return nil
		}
		r.Log().Info("The pause is over")
		return s.resumeTx(ctx, tx, p.ServerID, r.Info().Actor(), "timer")
	})
}

type RunResult struct{ Busy, OverBudget bool }

func (s *Service) RunNow(ctx context.Context, id int64, actor string) (RunResult, error) {
	var res RunResult
	cfg, err := s.Config(ctx)
	if err != nil {
		return res, err
	}
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		h, err := store.GetHealth(ctx, tx, id)
		if err != nil {
			return err
		}
		if !checkable(h) {
			return ErrNotActive
		}
		if res.Busy, err = s.enqueueRound(ctx, tx, id, actor, 0); err != nil || res.Busy {
			return err
		}
		if ok, _, err := s.budget(ctx, tx, id, ExternalOnDemand, cfg, s.Now()); err != nil {
			return err
		} else if !ok {
			res.OverBudget = true
			return nil
		}
		_, err = s.enqueueExternal(ctx, tx, id, ExternalOnDemand, 0, actor)
		return err
	})
	if err == nil {
		s.Jobs.Kick()
	}
	return res, err
}

// --- reference check

type RefProbe struct {
	URL    string `json:"url"`
	OK     bool   `json:"ok"`
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

type RefDetail struct {
	Domestic []RefProbe `json:"domestic"`
	Foreign  []RefProbe `json:"foreign"`
}

func (s *Service) probe(ctx context.Context, urls []string) []RefProbe {
	hc := s.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	out := make([]RefProbe, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = RefProbe{URL: u}
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(rctx, http.MethodGet, u, nil)
			if err != nil {
				out[i].Error = err.Error()
				return
			}
			resp, err := hc.Do(req)
			if err != nil {
				out[i].Error = err.Error()
				return
			}
			_ = resp.Body.Close()
			out[i].Status, out[i].OK = resp.StatusCode, resp.StatusCode >= 200 && resp.StatusCode < 400
		}()
	}
	wg.Wait()
	return out
}

func (s *Service) referenceStep(ctx context.Context, r *jobs.Run) error {
	ids, err := store.CheckableServerIDs(ctx, s.DB.R)
	if err != nil || len(ids) == 0 {
		if err == nil {
			r.Log().Info("No server is being checked: nothing to do")
		}
		return err
	}
	dom, err := s.Settings.Get(ctx, conf.ReferenceDomestic)
	if err != nil {
		return err
	}
	foreign, err := s.Settings.Get(ctx, conf.ReferenceForeign)
	if err != nil {
		return err
	}
	var d RefDetail
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); d.Domestic = s.probe(ctx, splitList(dom)) }()
	go func() { defer wg.Done(); d.Foreign = s.probe(ctx, splitList(foreign)) }()
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	anyOK := func(ps []RefProbe) bool { return slices.ContainsFunc(ps, func(p RefProbe) bool { return p.OK }) }
	result := store.HomeOnline
	if !anyOK(d.Domestic) {
		result = store.HomeOffline
	} else if !anyOK(d.Foreign) {
		result = store.HomeForeignUnreachable
	}
	r.Log().Info("Reference check: %s", result)
	b, _ := json.Marshal(d)
	now := db.At(s.Now())
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.InsertReference(ctx, tx, now, result, string(b)); err != nil {
			return err
		}
		prev, since, err := store.GetHome(ctx, tx)
		if err != nil || prev == result {
			return err
		}
		if err := store.SetHome(ctx, tx, result, now); err != nil {
			return err
		}
		rec := func(typ string, pl map[string]any) error {
			_, err := s.Events.Record(ctx, tx, events.Event{Type: typ, Subject: homeSubject, Actor: r.Info().Actor(), Payload: pl})
			return err
		}
		summary := map[string]any{"domestic": d.Domestic, "foreign": d.Foreign}
		switch result {
		case store.HomeOffline:
			return rec("health.home_offline", summary)
		case store.HomeForeignUnreachable:
			return rec("health.foreign_unreachable", summary)
		}
		if err := store.ResetCandidates(ctx, tx); err != nil {
			return err
		}
		var dur time.Duration
		if !since.IsZero() {
			dur = now.Sub(since.Time).Round(time.Second)
		}
		return rec("health.home_recovered", map[string]any{"duration": dur.String(), "from": prev})
	})
}
