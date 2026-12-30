// Package health decides whether each active server works from Russia:
// checks, pure verdict evaluation, flap protection, freezing while home has no
// internet, pauses, reminders, external check-host verification, and previous-IP checks.
package health

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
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
	Healthy                = "healthy"
	Degraded               = "degraded"
	Blocked                = "blocked"
	Down                   = "down"
	Unknown                = "unknown"
	Paused                 = "paused"
	SelfOK                 = "ok"
	SelfStackFailed        = "stack-failed"
	SelfUnreachable        = "unreachable"
	SelfHostKey            = "host-key-changed"
	HomeOnline             = "online"
	HomeForeignUnreachable = "foreign-unreachable"
	HomeOffline            = "offline"
	WaitForExternal        = 2 * time.Minute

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

	ExternalScheduled = "scheduled"
	ExternalOnDemand  = "on_demand"
	regionRU          = "ru"
	regionAbroad      = "abroad"
)

var (
	DefaultThresholds = Thresholds{SlowFirstByte: 2 * time.Second, SlowKbps: 1000, Confirmations: 2}
	ErrNotActive      = errors.New("health: the server is not active")
	homeSubject       = events.Subject{Type: "home", ID: "1"}
	preferredAbroad   = []string{"de", "nl", "fi", "se", "pl", "fr", "ch", "at", "gb", "it", "es"}
	extErrClasses     = map[string]string{"connection timed out": "timeout", "connection refused": "refused", "no answer": "no-answer"}
)

type (
	Thresholds struct {
		SlowFirstByte           time.Duration
		SlowKbps, Confirmations int
	}
	Failure struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
	}
	SelfResult struct {
		At           time.Time
		Class, Error string
		Failures     []Failure
	}
	ProxyResult struct {
		At                time.Time
		OK                bool
		Class, Error      string
		FirstByteMS, Kbps int
	}
	NodeAnswer struct {
		Node, Country, Error string
		Abroad, OK           bool
		MS                   int
	}
	ExternalResult struct {
		At    time.Time
		Nodes []NodeAnswer
	}
	CheckState struct {
		Self             *SelfResult
		Proxy            map[string]ProxyResult
		Endpoints        []string
		External         *ExternalResult
		Home             string
		Paused           bool
		PausedUntil      time.Time
		AwaitingExternal time.Time
	}
	Reason struct {
		Key  string         `json:"key"`
		Args map[string]any `json:"args,omitempty"`
	}
	Detail struct {
		At        time.Time      `json:"at"`
		Candidate string         `json:"candidate"`
		Rule      string         `json:"rule"`
		Reason    Reason         `json:"reason"`
		Summary   map[string]any `json:"summary,omitempty"`
		Awaiting  string         `json:"awaiting_external,omitempty"`
	}
	Outcome struct {
		Frozen, Wait, Immediate bool
		Candidate, Rule         string
		Reason                  Reason
		ProxyRound              time.Time
		Summary                 map[string]any
	}
	Setup struct {
		Server            store.Server
		Dir, ProxyTestURL string
		Checks            []manifest.Check
	}
	Seams struct {
		ProxyTest    func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result
		ProxyOptions func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options
		RemoteEnv    func(log *jobs.Logger) remote.Env
	}
	Deps struct {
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
	Service struct {
		Deps
		Now                     func() time.Time
		ProxyDelay, ChangeDelay time.Duration
		CheckHost               func() *checkhost.Client
		Dial                    func(ctx context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error)
		HTTP                    *http.Client
	}
	Config struct {
		Thresholds                                             Thresholds
		Remote                                                 remote.Thresholds
		SelfEvery, ExternalEvery, OnDemandAfter, ReminderEvery time.Duration
		HourlyCap                                              int
		NodesRU, Abroad                                        []string
	}
	RunResult struct{ Busy, OverBudget bool }
	RefProbe  struct {
		URL    string `json:"url"`
		OK     bool   `json:"ok"`
		Status int    `json:"status,omitempty"`
		Error  string `json:"error,omitempty"`
	}
	RefDetail struct {
		Domestic []RefProbe `json:"domestic"`
		Foreign  []RefProbe `json:"foreign"`
	}
	PreviousDetail struct {
		URL       string             `json:"url"`
		Endpoints []previousEndpoint `json:"endpoints"`
	}
	payload struct {
		ServerID int64  `json:"server_id"`
		Kind     string `json:"kind,omitempty"`
		Skipped  string `json:"skipped,omitempty"`
	}
	selfCheckItem struct {
		Kind    string `json:"kind"`
		Pass    bool   `json:"pass"`
		Message string `json:"message"`
	}
	selfDetail struct {
		Checks []selfCheckItem `json:"checks"`
		Error  string          `json:"error,omitempty"`
	}
	nodeDetail struct {
		Region  string `json:"region"`
		Country string `json:"country"`
		MS      int    `json:"ms"`
		Error   string `json:"error"`
	}
	proxyDetail struct {
		URL         string `json:"url"`
		ConnectMS   int    `json:"connect_ms"`
		TLSMS       int    `json:"tls_ms"`
		FirstByteMS int    `json:"first_byte_ms"`
		Kbps        int    `json:"kbps"`
		Bytes       int64  `json:"bytes"`
		Error       string `json:"error,omitempty"`
		Small       bool   `json:"small_object,omitempty"`
	}
	previousEndpoint struct {
		Key         string `json:"key"`
		OK          bool   `json:"ok"`
		Class       string `json:"class,omitempty"`
		Error       string `json:"error,omitempty"`
		FirstByteMS int    `json:"first_byte_ms,omitempty"`
		Kbps        int    `json:"kbps,omitempty"`
	}
)

func New(d Deps) *Service {
	return &Service{Deps: d, Now: time.Now, ProxyDelay: 150 * time.Second}
}

func mustJSON(v any) string                         { b, _ := json.Marshal(v); return string(b) }
func unmarshal[T any](raw string) (v T)             { _ = json.Unmarshal([]byte(raw), &v); return v }
func (r Reason) String() string                     { return mustJSON(r) }
func (d Detail) String() string                     { return mustJSON(d) }
func ParseDetail(raw string) Detail                 { return unmarshal[Detail](raw) }
func ParsePreviousDetail(raw string) PreviousDetail { return unmarshal[PreviousDetail](raw) }
func checkable(h store.Health) bool                 { return h.State == "active" && !h.Retiring }
func unpaused(h store.Health) bool                  { return checkable(h) && h.PausedUntil.IsZero() }

func (d PreviousDetail) FirstError() string {
	for _, e := range d.Endpoints {
		if !e.OK {
			return e.Error
		}
	}
	return ""
}

func splitList(v string) (out []string) {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func ParseReason(raw string) (r Reason, ok bool) {
	if raw == "" || json.Unmarshal([]byte(raw), &r) != nil || r.Key == "" {
		return Reason{}, false
	}
	return r, true
}

func RenderReason(loc *i18n.Localizer, r Reason) string {
	if r.Key == "" {
		return ""
	}
	args := i18n.Args(maps.Clone(r.Args))
	if args == nil {
		args = i18n.Args{}
	}
	if u, ok := r.Args["until"].(string); ok {
		if t, err := time.Parse(time.RFC3339, u); err == nil {
			args["until"] = loc.Time(t)
		}
	}
	var codes []string
	switch cs := r.Args["countries"].(type) {
	case []string:
		codes = cs
	case []any:
		for _, c := range cs {
			if s, ok := c.(string); ok {
				codes = append(codes, s)
			}
		}
	}
	if n := len(codes); n > 0 {
		names := make([]string, n)
		for i, c := range codes {
			names[i] = country.Name(strings.ToUpper(c), string(loc.Lang))
		}
		if n == 1 {
			args["countries"] = names[0]
		} else {
			args["countries"] = strings.Join(names[:n-1], ", ") + loc.T("health.and") + names[n-1]
		}
	}
	if sec, ok := r.Args["seconds"].(float64); ok {
		args["seconds"] = strconv.FormatFloat(sec, 'f', 1, 64)
	}
	if !loc.Has(r.Key) {
		return r.Key
	}
	return loc.T(r.Key, args)
}

func nextCandidate(curState, cand, prevCand string, prevCount, confirmations int, isUnknown bool) (bool, int) {
	if isUnknown && cand != curState {
		return true, 0
	}
	if cand == curState {
		return false, 0
	}
	count := 1
	if prevCand == cand {
		count = prevCount + 1
	}
	if count >= confirmations {
		return true, 0
	}
	return false, count
}

// --- pure evaluator

func Evaluate(in CheckState, th Thresholds, now time.Time) Outcome {
	o := evaluate(in, th, now)
	o.Summary["rule"] = o.Rule
	return o
}

func evaluate(in CheckState, th Thresholds, now time.Time) Outcome {
	if th.Confirmations == 0 {
		th = DefaultThresholds
	}
	o := Outcome{Summary: map[string]any{}}
	if in.Paused {
		o.Rule, o.Candidate, o.Immediate = "1", Paused, true
		if in.PausedUntil.IsZero() {
			o.Reason = Reason{Key: "health.reason.paused_forever", Args: map[string]any{}}
		} else {
			o.Reason = Reason{Key: "health.reason.paused", Args: map[string]any{"until": in.PausedUntil.UTC().Format(time.RFC3339)}}
		}
		return o
	}
	if in.Home != "" && in.Home != HomeOnline {
		o.Rule, o.Frozen = "2", true
		o.Reason = Reason{Key: "health.reason.frozen_" + map[string]string{HomeOffline: "offline", HomeForeignUnreachable: "foreign"}[in.Home]}
		return o
	}
	if in.Self != nil && in.Self.Class == SelfHostKey {
		o.Rule, o.Candidate, o.Immediate, o.Reason, o.Summary["self"] = "2a", Unknown, true, Reason{Key: "health.reason.host_key"}, SelfHostKey
		return o
	}

	var passed, slow int
	var failing []string
	var firstSlow *ProxyResult
	missing, proxySummary := len(in.Endpoints) == 0, map[string]any{}
	for _, k := range in.Endpoints {
		r, ok := in.Proxy[k]
		if !ok {
			missing = true
			continue
		}
		if r.At.After(o.ProxyRound) {
			o.ProxyRound = r.At
		}
		entry := map[string]any{"ok": r.OK}
		if r.OK {
			passed++
			entry["first_byte_ms"], entry["kbps"] = r.FirstByteMS, r.Kbps
			if time.Duration(r.FirstByteMS)*time.Millisecond > th.SlowFirstByte || r.Kbps < th.SlowKbps {
				slow++
				if firstSlow == nil {
					rr := r
					firstSlow = &rr
				}
			}
		} else {
			failing = append(failing, k)
			entry["class"], entry["error"] = r.Class, r.Error
		}
		proxySummary[k] = entry
	}
	o.Summary["proxy"], o.Summary["self"] = proxySummary, "missing"
	self := ""
	if in.Self != nil {
		self, o.Summary["self"] = in.Self.Class, in.Self.Class
	}
	var abroadOK, abroad, ruOK, ru int
	var abroadCountries []string
	if in.External != nil {
		seen := map[string]bool{}
		for _, n := range in.External.Nodes {
			if !n.Abroad {
				ru++
				if n.OK {
					ruOK++
				}
				continue
			}
			abroad++
			if n.OK {
				abroadOK++
				if n.Country != "" && !seen[n.Country] {
					seen[n.Country] = true
					abroadCountries = append(abroadCountries, n.Country)
				}
			}
		}
	}
	external := in.External
	if abroad == 0 {
		external = nil
	} else {
		o.Summary["external"] = map[string]any{"abroad_ok": abroadOK, "abroad": abroad, "ru_ok": ruOK, "ru": ru}
	}
	if missing {
		o.Rule, o.Candidate, o.ProxyRound, o.Reason = "3", Unknown, time.Time{}, Reason{Key: "health.reason.waiting"}
		return o
	}
	if passed > 0 {
		switch {
		case passed == len(in.Endpoints) && slow == 0 && (self == SelfOK || self == ""):
			o.Rule, o.Candidate = "4", Healthy
		case slow > 0 || passed < len(in.Endpoints) || self == SelfStackFailed:
			o.Rule, o.Candidate, o.Reason = "5", Degraded, degradedReason(slow, firstSlow, failing, in.Proxy, in.Self, th)
		default:
			errMsg := ""
			if in.Self != nil {
				errMsg = in.Self.Error
			}
			o.Rule, o.Candidate, o.Reason = "5a", Degraded, Reason{Key: "health.reason.ssh_unreachable", Args: map[string]any{"error": errMsg}}
		}
		return o
	}
	failure := proxyFailure(in.Proxy[in.Endpoints[0]])
	reason := func(key string, extra map[string]any) Reason {
		args := map[string]any{"failure": failure, "ru_ok": ruOK, "ru": ru, "abroad_ok": abroadOK, "abroad": abroad}
		maps.Copy(args, extra)
		return Reason{Key: key, Args: args}
	}
	switch {
	case self == SelfStackFailed:
		o.Rule, o.Candidate, o.Reason = "6", Down, Reason{Key: "health.reason.stack_broken", Args: map[string]any{"what": stackProblem(in.Self)}}
	case external != nil && abroadOK >= 1:
		o.Rule, o.Candidate, o.Reason = "7", Blocked, reason("health.reason.blocked_abroad", map[string]any{"countries": abroadCountries})
	case self == SelfOK && external == nil:
		o.Rule, o.Candidate, o.Reason = "8", Blocked, reason("health.reason.blocked_unconfirmed", nil)
	case self == SelfOK:
		o.Rule, o.Candidate, o.Reason = "8a", Down, reason("health.reason.down_stack_runs", nil)
	case self == SelfUnreachable && external != nil:
		o.Rule, o.Candidate, o.Reason = "9", Down, reason("health.reason.down_unreachable", nil)
	case self == SelfUnreachable:
		o.Rule, o.Candidate, o.Reason = "10", Down, reason("health.reason.down_unreachable_unconfirmed", nil)
	default:
		key := "health.reason.not_enough_none"
		if external != nil {
			key = "health.reason.not_enough_zero"
		}
		o.Rule, o.Candidate, o.Reason = "11", Unknown, reason(key, nil)
	}
	if o.Rule != "6" && !in.AwaitingExternal.IsZero() && now.Sub(in.AwaitingExternal) < WaitForExternal &&
		(in.External == nil || in.External.At.Before(in.AwaitingExternal)) {
		o.Wait = true
	}
	return o
}

func proxyFailure(r ProxyResult) string {
	if r.Class != "" && r.Error != "" {
		return r.Class + ": " + r.Error
	}
	return cmp.Or(r.Class, r.Error, "failed")
}

func degradedReason(slow int, firstSlow *ProxyResult, failing []string, proxy map[string]ProxyResult, self *SelfResult, th Thresholds) Reason {
	if slow > 0 && firstSlow != nil {
		if time.Duration(firstSlow.FirstByteMS)*time.Millisecond > th.SlowFirstByte {
			return Reason{Key: "health.reason.slow_first_byte", Args: map[string]any{"seconds": float64(firstSlow.FirstByteMS) / 1000}}
		}
		return Reason{Key: "health.reason.slow_throughput", Args: map[string]any{"kbps": firstSlow.Kbps}}
	}
	if len(failing) > 0 {
		return Reason{Key: "health.reason.endpoint_fails", Args: map[string]any{"endpoint": failing[0], "failure": proxyFailure(proxy[failing[0]])}}
	}
	return Reason{Key: "health.reason.stack_part", Args: map[string]any{"what": stackProblem(self)}}
}

func stackProblem(s *SelfResult) string {
	if s == nil || len(s.Failures) == 0 {
		return "a check failed"
	}
	var parts []string
	for _, f := range s.Failures {
		if f.Kind != "compose-running" {
			parts = append(parts, f.Message)
			continue
		}
		for _, item := range strings.Split(f.Message, ", ") {
			name, state, ok := strings.Cut(item, ": ")
			if !ok || name == "" {
				parts = append(parts, f.Message)
				break
			}
			if state == "running" || state == "starting" || strings.HasPrefix(state, "unhealthy") {
				parts = append(parts, fmt.Sprintf("%s container is %s", name, state))
			} else {
				parts = append(parts, name+" container not running")
			}
		}
	}
	return strings.Join(parts, "; ")
}

// --- service plumbing & jobs

func (s *Service) seams() (sm Seams) {
	if s.Seams != nil {
		sm = s.Seams()
	}
	if sm.ProxyTest == nil {
		sm.ProxyTest = proxy.Test
	}
	return sm
}

func (s *Service) recordEvent(ctx context.Context, tx *sqlx.Tx, sub events.Subject, typ, actor string, pl map[string]any) error {
	_, err := s.Events.Record(ctx, tx, events.Event{Type: typ, Subject: sub, Actor: actor, Payload: pl})
	return err
}

func (s *Service) enqueue(ctx context.Context, tx *sqlx.Tx, typ string, id int64, keyPrefix, kind string, delay time.Duration, actor string, skipBusy bool) (bool, error) {
	req := jobs.Request{Type: typ, Delay: delay, Payload: payload{ServerID: id, Kind: kind}, CreatedBy: actor}
	if typ == JobSelfcheck {
		req.ResourceKey, req.SkipIfBusy = provision.ServerKey(id), skipBusy
	} else {
		req.Subject = store.ServerSubject(id)
	}
	if keyPrefix != "" {
		req.CoalescingKey = keyPrefix + ":" + strconv.FormatInt(id, 10)
	}
	_, err := s.Jobs.Enqueue(ctx, tx, req)
	if errors.Is(err, jobs.ErrSkipped) {
		return true, nil
	}
	return false, err
}

func (s *Service) enqueueRound(ctx context.Context, tx *sqlx.Tx, id int64, actor string, proxyDelay time.Duration) (bool, error) {
	if skipped, err := s.enqueue(ctx, tx, JobSelfcheck, id, "selfcheck", "", 0, actor, true); err != nil || skipped {
		return skipped, err
	}
	return s.enqueue(ctx, tx, JobProxytest, id, "proxytest", "", proxyDelay, actor, false)
}

func (s *Service) JobTypes() []jobs.Type {
	typ := func(name string, q jobs.Queue, steps ...jobs.Step) jobs.Type {
		return jobs.Type{Name: name, Queue: q, MaxAttempts: 1, Quiet: true, Steps: steps}
	}
	cs := jobs.CancellableStep
	step := func(name string, fn func(context.Context, *jobs.Run, payload) error) jobs.Step {
		return cs(name, func(ctx context.Context, r *jobs.Run) error {
			var p payload
			if err := r.Payload(&p); err != nil {
				return err
			}
			return fn(ctx, r, p)
		})
	}
	evalStep := step("evaluate", func(ctx context.Context, r *jobs.Run, p payload) error {
		if p.Skipped != "" {
			r.Log().Info("Nothing to evaluate: %s", p.Skipped)
			return nil
		}
		return s.Evaluate(ctx, p.ServerID, r.Info().Actor())
	})
	round := func(list func(context.Context, sqlx.QueryerContext) ([]int64, error), label string, fn func(context.Context, *sqlx.Tx, int, int64, string) (bool, error)) jobs.Step {
		return cs("enqueue", func(ctx context.Context, r *jobs.Run) error {
			ids, err := list(ctx, s.DB.R)
			if err != nil {
				return err
			}
			queued := 0
			for i, id := range ids {
				var skipped bool
				if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error { skipped, err = fn(ctx, tx, i, id, r.Info().Actor()); return err }); err != nil {
					return err
				}
				if skipped {
					r.Log().Info("Server %d is busy with another job: skipped this round", id)
				} else {
					queued++
				}
			}
			s.Jobs.Kick()
			r.Log().Info("Queued %s for %d of %d servers", label, queued, len(ids))
			return nil
		})
	}
	return []jobs.Type{
		typ(JobReference, jobs.Checks, cs("check", s.referenceStep)),
		typ(JobRound, jobs.Checks, round(store.CheckableServerIDs, "checks", func(ctx context.Context, tx *sqlx.Tx, _ int, id int64, actor string) (bool, error) {
			return s.enqueueRound(ctx, tx, id, actor, s.ProxyDelay)
		})),
		typ(JobSelfcheck, jobs.Checks, step("check", s.selfcheckStep), evalStep),
		typ(JobProxytest, jobs.Checks, step("test", s.proxytestStep), evalStep),
		typ(JobExternal, jobs.Checks, step("check", s.externalStep), evalStep),
		typ(JobExternalRound, jobs.Checks, round(store.CheckableServerIDs, "external checks", func(ctx context.Context, tx *sqlx.Tx, i int, id int64, actor string) (bool, error) {
			// Coalescing would replace the on-demand kind and could delay the check.
			if pending, err := s.onDemandPending(ctx, id); err != nil || pending {
				return pending, err
			}
			return s.enqueue(ctx, tx, JobExternal, id, "external", ExternalScheduled, time.Duration(i)*10*time.Second, actor, false)
		})),
		typ(JobEvaluate, jobs.Checks, evalStep),
		typ(JobResume, jobs.Checks, step("resume", s.resumeStep)),
		typ(JobReminders, jobs.Checks, cs("remind", s.remindersStep)),
		typ(JobStatsRollup, jobs.Maintenance, cs("rollup", func(ctx context.Context, r *jobs.Run) error {
			if err := s.Stats.Rollup(ctx); err != nil {
				return err
			}
			r.Log().Info("Rolled up samples and pruned old results")
			return nil
		})),
		typ(JobNodes, jobs.Maintenance, cs("refresh", func(ctx context.Context, r *jobs.Run) error {
			ch := s.checkhostClient(0)
			defer func() { _ = ch.Close() }()
			if err := s.refreshNodes(ctx, ch, r.Info().Actor()); err != nil {
				return err
			}
			r.Log().Info("The node list is refreshed")
			return nil
		})),
		typ(JobPreviousRound, jobs.Checks, round(store.ServersWithPreviousIPs, "previous IP tests", func(ctx context.Context, tx *sqlx.Tx, _ int, id int64, actor string) (bool, error) {
			return s.enqueue(ctx, tx, JobPreviousTest, id, "previous", "", 0, actor, false)
		})),
		typ(JobPreviousTest, jobs.Checks, step("test", s.previousTestStep)),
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

func (s *Service) Config(ctx context.Context) (c Config, err error) {
	dur := func(k string) (v time.Duration) {
		if err == nil {
			v, err = s.Settings.GetDuration(ctx, k)
		}
		return
	}
	num := func(k string) (n int) {
		if err == nil {
			var v int64
			v, err = s.Settings.GetInt(ctx, k)
			n = int(v)
		}
		return
	}
	list := func(k string) (out []string) {
		if err == nil {
			var v string
			v, err = s.Settings.Get(ctx, k)
			out = splitList(v)
		}
		return
	}
	c.Thresholds = Thresholds{SlowFirstByte: dur(conf.SlowFirstByte), SlowKbps: num(conf.SlowKbps), Confirmations: num(conf.FlapConfirmations)}
	c.Remote = remote.Thresholds{CertWarnDays: num(conf.CertWarnDays), DiskWarnPct: float64(num(conf.DiskWarnPct)), DiskFailPct: float64(num(conf.DiskFailPct)), Now: s.Now}
	c.SelfEvery, c.ExternalEvery, c.OnDemandAfter, c.ReminderEvery = dur(conf.SelfcheckEvery), dur(conf.ExternalEvery), dur(conf.ExternalOnDemandAfter), dur(conf.ReminderEvery)
	c.HourlyCap, c.NodesRU, c.Abroad = num(conf.ExternalHourlyCap), list(conf.ExternalNodesRU), list(conf.ExternalNodesAbroad)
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
		if a.ID == checked {
			return 1
		}
		if b.ID == checked {
			return -1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	dial := s.Dial
	if dial == nil {
		dial = func(ctx context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
			return proxy.Dialer(ctx, e, proxy.Options{})
		}
	}
	for _, srv := range all {
		if srv.State != "active" || srv.Retiring() || srv.Health != Healthy {
			continue
		}
		eps, err := provision.OpenEndpoints(ctx, s.DB.R, s.Vault, srv.ID)
		if err != nil {
			return checkhost.Route{}, err
		}
		if len(eps) == 0 {
			continue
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

// --- Load, Evaluate, Apply

func (d Detail) awaitingExternal() time.Time {
	if d.Awaiting == "" {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, d.Awaiting)
	return at
}

func (s *Service) Load(ctx context.Context, id int64, now time.Time) (in CheckState, err error) {
	cfg, err := s.Config(ctx)
	if err != nil {
		return in, err
	}
	h, err := store.GetHealth(ctx, s.DB.R, id)
	if err != nil {
		return in, err
	}
	in = CheckState{Paused: !h.PausedUntil.IsZero(), Proxy: map[string]ProxyResult{}}
	if in.Home, _, err = store.GetHome(ctx, s.DB.R); err != nil {
		return in, err
	}
	if in.Paused && h.PausedUntil.Before(store.PausedForever.Time) {
		in.PausedUntil = h.PausedUntil.Time
	}
	in.AwaitingExternal = ParseDetail(h.Detail).awaitingExternal()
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
		d := unmarshal[selfDetail](r.Detail)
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
		if !r.Inconclusive && fresh(r.At, cfg.SelfEvery) {
			d := unmarshal[proxyDetail](r.Detail)
			in.Proxy[r.EndpointKey] = ProxyResult{At: r.At.Time, OK: r.OK, Class: r.Class, Error: d.Error, FirstByteMS: d.FirstByteMS, Kbps: d.Kbps}
		}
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
			if r.At.Equal(newest.Time) && !r.Inconclusive && r.Class != "skipped" && r.Class != "unavailable" {
				d := unmarshal[nodeDetail](r.Detail)
				er.Nodes = append(er.Nodes, NodeAnswer{Node: r.Vantage, Country: d.Country, Abroad: d.Region == regionAbroad, OK: r.OK, MS: d.MS, Error: d.Error})
			}
		}
		if len(er.Nodes) > 0 {
			in.External = &er
		}
	}
	return in, nil
}

func evaluateKey(id int64) string { return "evaluate:" + strconv.FormatInt(id, 10) }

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
			// The check may have finished or the wait may have expired while
			// we were loading results. In either case evaluate again.
			cur, err := store.GetHealth(ctx, tx, id)
			if err != nil || !unpaused(cur) || !ParseDetail(cur.Detail).awaitingExternal().Equal(in.AwaitingExternal) {
				return err
			}
			deadline := in.AwaitingExternal.Add(WaitForExternal)
			if !s.Now().Before(deadline) {
				return nil
			}
			waiting = true
			_, err = s.Jobs.Enqueue(ctx, tx, jobs.Request{
				Type: JobEvaluate, CoalescingKey: evaluateKey(id), TimerAt: deadline,
				Subject: store.ServerSubject(id), Payload: payload{ServerID: id}, CreatedBy: actor,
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

func (s *Service) Apply(ctx context.Context, tx *sqlx.Tx, id int64, o Outcome, actor string) (bool, error) {
	if o.Frozen || o.Wait {
		return false, nil
	}
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || !checkable(h) || (!h.PausedUntil.IsZero()) != (o.Candidate == Paused) {
		return false, err
	}
	now := db.At(s.Now())
	detail := Detail{At: now.Time, Candidate: o.Candidate, Rule: o.Rule, Reason: o.Reason, Summary: o.Summary, Awaiting: ParseDetail(h.Detail).Awaiting}.String()
	var proxyAt db.Time
	var changed bool
	var count int
	if o.Immediate {
		if h.Health == o.Candidate {
			return false, store.SetDetail(ctx, tx, id, detail)
		}
		changed = true
	} else {
		if o.ProxyRound.IsZero() || !o.ProxyRound.After(h.CountedProxyAt.Time) {
			return false, store.SetDetail(ctx, tx, id, detail)
		}
		cfg, err := s.Config(ctx)
		if err != nil {
			return false, err
		}
		proxyAt = db.At(o.ProxyRound)
		changed, count = nextCandidate(h.Health, o.Candidate, h.Candidate.String, h.CandidateCount, cfg.Thresholds.Confirmations, h.Health == Unknown)
	}
	if changed {
		if err := s.recordChange(ctx, tx, id, h.Health, o, now, actor); err != nil {
			return false, err
		}
	}
	return changed, store.SetEvaluation(ctx, tx, id, o.Candidate, count, proxyAt, detail)
}

func (s *Service) recordChange(ctx context.Context, tx *sqlx.Tx, id int64, from string, o Outcome, now db.Time, actor string) error {
	if err := store.SetHealthState(ctx, tx, id, o.Candidate, now, o.Reason.String()); err != nil {
		return err
	}
	return s.recordEvent(ctx, tx, store.ServerSubject(id), "server.health_changed", actor, map[string]any{
		"from": from, "to": o.Candidate, "reason": RenderReason(s.I18n.Localizer(i18n.EN, time.UTC), o.Reason),
		"reason_key": o.Reason.Key, "reason_args": o.Reason.Args, "summary": o.Summary,
	})
}

// --- pause, resume, RunNow, reminders, reference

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
			if err := s.recordEvent(ctx, tx, store.ServerSubject(h.ServerID), "server.still_unhealthy", r.Info().Actor(),
				map[string]any{"state": h.Health, "since": h.Since.Format(db.TimeLayout)}); err != nil {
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

func (s *Service) Pause(ctx context.Context, ids []int64, d time.Duration, untilResumed bool, actor string) error {
	return provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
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
			if h.Health != Paused {
				err = s.recordChange(ctx, tx, id, h.Health, Outcome{Candidate: Paused, Reason: reason, Summary: map[string]any{"rule": "1"}}, now, actor)
			} else {
				err = store.SetHealthState(ctx, tx, id, Paused, h.Since, reason.String())
			}
			if err != nil {
				return err
			}
			if err := s.recordEvent(ctx, tx, store.ServerSubject(id), "server.checks_paused", actor, ev); err != nil {
				return err
			}
			if !untilResumed {
				if _, err := s.enqueue(ctx, tx, JobResume, id, "", "", d, actor, false); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Service) Resume(ctx context.Context, id int64, actor string) error {
	return provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		if _, err := s.Jobs.CancelQueued(ctx, tx, JobResume, store.ServerSubject(id), actor); err != nil {
			return err
		}
		return s.resumeTx(ctx, tx, id, actor, "member")
	})
}

func (s *Service) resumeTx(ctx context.Context, tx *sqlx.Tx, id int64, actor, by string) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || h.State != "active" || h.PausedUntil.IsZero() {
		return err
	}
	if err := store.ClearPaused(ctx, tx, id); err != nil {
		return err
	}
	if err := s.recordChange(ctx, tx, id, h.Health, Outcome{Candidate: Unknown, Reason: Reason{Key: "health.reason.waiting"}, Summary: map[string]any{"rule": "resume"}}, db.At(s.Now()), actor); err != nil {
		return err
	}
	if err := s.recordEvent(ctx, tx, store.ServerSubject(id), "server.checks_resumed", actor, map[string]any{"by": by}); err != nil {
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

func (s *Service) RunNow(ctx context.Context, id int64, actor string) (res RunResult, err error) {
	cfg, err := s.Config(ctx)
	if err != nil {
		return res, err
	}
	err = provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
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
		if limit, err := s.budget(ctx, tx, id, ExternalOnDemand, cfg, s.Now()); err != nil || limit != nil {
			res.OverBudget = err == nil
			return err
		}
		_, err = s.enqueue(ctx, tx, JobExternal, id, "external", ExternalOnDemand, 0, actor, false)
		return err
	})
	return res, err
}

func (s *Service) probe(ctx context.Context, urls []string) []RefProbe {
	hc := cmp.Or(s.HTTP, &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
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
	if ids, err := store.CheckableServerIDs(ctx, s.DB.R); err != nil || len(ids) == 0 {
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
	now := db.At(s.Now())
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.InsertReference(ctx, tx, now, result, mustJSON(d)); err != nil {
			return err
		}
		prev, since, err := store.GetHome(ctx, tx)
		if err != nil || prev == result {
			return err
		}
		if err := store.SetHome(ctx, tx, result, now); err != nil {
			return err
		}
		if result != store.HomeOnline {
			evType := map[string]string{store.HomeOffline: "health.home_offline", store.HomeForeignUnreachable: "health.foreign_unreachable"}[result]
			return s.recordEvent(ctx, tx, homeSubject, evType, r.Info().Actor(), map[string]any{"domestic": d.Domestic, "foreign": d.Foreign})
		}
		if err := store.ResetCandidates(ctx, tx); err != nil {
			return err
		}
		var dur time.Duration
		if !since.IsZero() {
			dur = now.Sub(since.Time).Round(time.Second)
		}
		return s.recordEvent(ctx, tx, homeSubject, "health.home_recovered", r.Info().Actor(), map[string]any{"duration": dur.String(), "from": prev})
	})
}

// --- selfcheck, proxytest, external, previous IP

func (s *Service) homeOnline(ctx context.Context) (bool, error) {
	state, _, err := store.GetHome(ctx, s.DB.R)
	return state == store.HomeOnline, err
}

func (s *Service) checkBusyAndActive(ctx context.Context, id int64, allowPaused bool) (string, bool, error) {
	if busy, err := s.Jobs.BusyExcept(ctx, provision.ServerKey(id), JobSelfcheck); err != nil || busy {
		if busy {
			return "a job is running on the server", false, nil
		}
		return "", false, err
	}
	h, err := store.GetHealth(ctx, s.DB.R, id)
	if errors.Is(err, store.ErrNotFound) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	if !checkable(h) || (!allowPaused && !h.PausedUntil.IsZero()) {
		return "the server is " + h.State, false, nil
	}
	return "", false, nil
}

func (s *Service) loadProxyEndpoints(ctx context.Context, id int64, excludeAdditional bool) ([]endpoint.Endpoint, proxy.Options, error) {
	setup, err := s.Setup(ctx, id)
	if err != nil {
		return nil, proxy.Options{}, err
	}
	eps, err := provision.OpenEndpoints(ctx, s.DB.R, s.Vault, id)
	if err != nil {
		return nil, proxy.Options{}, err
	}
	if excludeAdditional {
		addrs, err := store.ServerAddresses(ctx, s.DB.R, id)
		if err != nil {
			return nil, proxy.Options{}, err
		}
		eps = slices.DeleteFunc(eps, func(e endpoint.Endpoint) bool {
			return slices.ContainsFunc(addrs, func(a store.Address) bool { return a.Hostname == e.Host })
		})
	}
	url, timeout, stall, err := conf.ProxyTest(ctx, s.Settings, setup.ProxyTestURL)
	return eps, proxy.Options{URL: url, Timeout: timeout, Stall: stall}, err
}

func (s *Service) runProxyTest(ctx context.Context, e endpoint.Endpoint, opts proxy.Options, label string, log *jobs.Logger) (proxy.Result, error) {
	sm := s.seams()
	if sm.ProxyOptions != nil {
		opts = sm.ProxyOptions(ctx, e, opts)
	}
	res := sm.ProxyTest(ctx, e, opts)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if res.OK {
		log.Info("%s passed: first byte after %d ms, %d kbit/s", label, res.FirstByteMS, res.ThroughputKbps)
	} else {
		log.Warn("%s failed (%s): %s", label, res.Class, res.Error)
	}
	return res, nil
}

func (s *Service) selfcheckStep(ctx context.Context, r *jobs.Run, p payload) error {
	setup, err := s.Setup(ctx, p.ServerID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	srv := setup.Server
	if srv.State != "active" || srv.Retiring() {
		r.Log().Info("%s is %s: nothing to check", srv.Name, srv.State)
		return nil
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	env := provision.RemoteEnv(r.Log(), srv, s.seams().RemoteEnv)
	res, detail := store.CheckResult{ServerID: srv.ID, Kind: "self", Vantage: "home"}, selfDetail{}
	var results []remote.CheckResult
	var reading *remote.StatsReading
	conn, cerr := s.SSH.Connect(ctx, provision.SSHTarget(srv, srv.LoginUser(), ""), r.Log())
	var changed *sshx.HostKeyChangedError
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(cerr, &changed):
		res.Class, detail.Error = SelfHostKey, cerr.Error()
	case cerr != nil:
		res.Class, detail.Error = SelfUnreachable, cerr.Error()
	default:
		if rs, rerr := remote.SelfCheck(ctx, env, conn, setup.Dir, setup.Checks, cfg.Remote); rerr != nil {
			res.Class, detail.Error = SelfUnreachable, rerr.Error()
		} else {
			results, res.Class, res.OK = rs, SelfOK, true
			for _, c := range results {
				if !c.Pass {
					res.Class, res.OK = SelfStackFailed, false
				}
			}
			if st, serr := remote.Stats(ctx, env, conn, setup.Dir); serr != nil {
				r.Log().Warn("Could not read the stats: %v", serr)
			} else {
				reading = &st
			}
		}
		_ = conn.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	for _, c := range results {
		detail.Checks = append(detail.Checks, selfCheckItem{Kind: c.Kind, Pass: c.Pass, Message: c.Message})
		if c.Pass {
			r.Log().Info("Check %s passed: %s", c.Kind, c.Message)
		} else {
			r.Log().Warn("Check %s failed: %s", c.Kind, c.Message)
		}
	}
	if detail.Error != "" {
		r.Log().Warn("Self-check %s: %v", res.Class, detail.Error)
	}
	online, err := s.homeOnline(ctx)
	if err != nil {
		return err
	}
	at := s.Now()
	res.Detail, res.Inconclusive, res.At = mustJSON(detail), !online, db.At(at)
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.InsertCheckResult(ctx, tx, res); err != nil {
			return err
		}
		if reading != nil {
			if err := s.Stats.Store(ctx, tx, srv.ID, at, *reading); err != nil {
				return err
			}
		}
		return s.crossings(ctx, tx, srv.ID, results, cfg, r.Info().Actor())
	})
}

func (s *Service) crossings(ctx context.Context, tx *sqlx.Tx, id int64, results []remote.CheckResult, cfg Config, actor string) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil {
		return err
	}
	var cert, disk *bool
	check := func(low, warned bool, typ string, pl map[string]any, dst **bool) error {
		t, f := true, false
		if low && !warned {
			*dst = &t
			return s.recordEvent(ctx, tx, store.ServerSubject(id), typ, actor, pl)
		}
		if !low && warned {
			*dst = &f
		}
		return nil
	}
	for _, c := range results {
		switch {
		case c.Kind == "cert-expiry" && c.HasDaysLeft:
			if err := check(c.DaysLeft < cfg.Remote.CertWarnDays, h.CertWarned, "server.cert_expiring", map[string]any{"days_left": c.DaysLeft}, &cert); err != nil {
				return err
			}
		case c.Kind == "disk-free" && c.FreePct > 0:
			if err := check(c.FreePct < cfg.Remote.DiskWarnPct, h.DiskWarned, "server.disk_low", map[string]any{"free_pct": int(c.FreePct + 0.5)}, &disk); err != nil {
				return err
			}
		}
	}
	return store.SetWarned(ctx, tx, id, cert, disk)
}

func (s *Service) proxytestStep(ctx context.Context, r *jobs.Run, p payload) error {
	if skip, gone, err := s.checkBusyAndActive(ctx, p.ServerID, true); err != nil || gone {
		return err
	} else if skip != "" {
		p.Skipped = skip
		r.Log().Info("Skipped: %s", skip)
		return r.SavePayload(ctx, p)
	}
	eps, base, err := s.loadProxyEndpoints(ctx, p.ServerID, false)
	if err != nil {
		return err
	}
	type item struct {
		key string
		res proxy.Result
	}
	var outs []item
	anyFailed := false
	for _, e := range eps {
		res, err := s.runProxyTest(ctx, e, base, e.Key, r.Log())
		if err != nil {
			return err
		}
		anyFailed = anyFailed || !res.OK
		outs = append(outs, item{e.Key, res})
	}
	online, err := s.homeOnline(ctx)
	if err != nil {
		return err
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	now := s.Now()
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, o := range outs {
			if err := store.InsertCheckResult(ctx, tx, store.CheckResult{
				ServerID: p.ServerID, Kind: "proxy", EndpointKey: o.key, Vantage: "home", At: db.At(now),
				OK: o.res.OK, Class: string(o.res.Class), Inconclusive: !online,
				Detail: mustJSON(proxyDetail{
					URL: o.res.URL, ConnectMS: o.res.ConnectMS, TLSMS: o.res.TLSMS, FirstByteMS: o.res.FirstByteMS,
					Kbps: o.res.ThroughputKbps, Bytes: o.res.Bytes, Error: o.res.Error, Small: o.res.SmallObject,
				}),
			}); err != nil {
				return err
			}
		}
		if !anyFailed || !online {
			return nil
		}
		if last, ok, err := store.LastExternal(ctx, tx, p.ServerID); err != nil || (ok && now.Sub(last.Time) < cfg.OnDemandAfter) {
			return err
		}
		if _, err := s.enqueue(ctx, tx, JobExternal, p.ServerID, "external", ExternalOnDemand, 0, r.Info().Actor(), false); err != nil {
			return err
		}
		return s.MarkAwaiting(ctx, tx, p.ServerID, now)
	})
}

func (s *Service) MarkAwaiting(ctx context.Context, tx *sqlx.Tx, id int64, at time.Time) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil {
		return err
	}
	d := ParseDetail(h.Detail)
	if at.IsZero() {
		if d.Awaiting == "" {
			return nil
		}
		d.Awaiting = ""
	} else {
		// Another failed proxy test can request the same pending check.
		if since := d.awaitingExternal(); !since.IsZero() && at.Before(since.Add(WaitForExternal)) {
			return nil
		}
		d.Awaiting = at.UTC().Format(time.RFC3339Nano)
	}
	return store.SetDetail(ctx, tx, id, d.String())
}

type externalLimit struct {
	reason string
	recent bool
}

func (s *Service) budget(ctx context.Context, q sqlx.QueryerContext, id int64, kind string, cfg Config, now time.Time) (*externalLimit, error) {
	if last, ok, err := store.LastExternal(ctx, q, id); err != nil {
		return nil, err
	} else if ok {
		window := cfg.OnDemandAfter
		if kind == ExternalScheduled {
			window = cfg.ExternalEvery * 8 / 10
		}
		if now.Sub(last.Time) < window {
			return &externalLimit{recent: true, reason: "one was made less than " + window.Round(time.Second).String() + " ago"}, nil
		}
	}
	if n, err := store.ExternalChecksSince(ctx, q, db.At(now.Add(-time.Hour))); err != nil {
		return nil, err
	} else if n >= cfg.HourlyCap {
		return &externalLimit{reason: "the hourly cap of " + strconv.Itoa(cfg.HourlyCap) + " checks is reached"}, nil
	}
	return nil, nil
}

func (s *Service) onDemandPending(ctx context.Context, id int64) (bool, error) {
	active, err := s.Jobs.List(ctx, jobs.Filter{
		Type: JobExternal, Subject: store.ServerSubject(id), States: []jobs.State{jobs.Queued, jobs.Running, jobs.Interrupted},
	})
	return slices.ContainsFunc(active, func(j jobs.Job) bool {
		return unmarshal[payload](string(j.Payload)).Kind == ExternalOnDemand
	}), err
}

func (s *Service) externalStep(ctx context.Context, r *jobs.Run, p payload) (err error) {
	srv, err := store.GetServer(ctx, s.DB.R, p.ServerID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	h, err := store.GetHealth(ctx, s.DB.R, p.ServerID)
	if err != nil {
		return err
	}
	if !unpaused(h) {
		p.Skipped = "the server is not being checked"
		return r.SavePayload(ctx, p)
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	now, actor := s.Now(), r.Info().Actor()
	var notify func()
	defer func() {
		if err == nil && notify != nil {
			notify()
		}
	}()
	answered := func(tx *sqlx.Tx) error {
		// Retirement can clear the wait while this check is in flight.
		var err error
		notify, err = s.Jobs.WithdrawTimer(ctx, tx, JobEvaluate, evaluateKey(srv.ID))
		if err != nil {
			return err
		}
		return s.MarkAwaiting(ctx, tx, srv.ID, time.Time{})
	}
	storeOne := func(class, reason string) error {
		return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			if err := store.InsertCheckResult(ctx, tx, store.CheckResult{
				ServerID: srv.ID, Kind: "external", Vantage: "check-host", At: db.At(now), Class: class,
				Detail: mustJSON(map[string]any{"reason": reason, "kind": p.Kind}),
			}); err != nil {
				return err
			}
			return answered(tx)
		})
	}
	if limit, err := s.budget(ctx, s.DB.R, srv.ID, p.Kind, cfg, now); err != nil {
		return err
	} else if limit != nil {
		r.Log().Info("Skipped: %s", limit.reason)
		if !limit.recent || p.Kind != ExternalScheduled {
			return storeOne("skipped", limit.reason)
		}
		// A newer "skipped" row would hide the recent node answers.
		// Keep the write lock between checking for another job and
		// clearing the wait so a proxy test cannot start a new wait here.
		err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			pending, err := s.onDemandPending(ctx, srv.ID)
			if err != nil {
				return err
			}
			if pending {
				p.Skipped = limit.reason
				return nil
			}
			return answered(tx)
		})
		if err != nil || p.Skipped == "" {
			return err
		}
		return r.SavePayload(ctx, p)
	}
	ch := s.checkhostClient(srv.ID)
	defer func() { _ = ch.Close() }()
	if len(cfg.NodesRU)+len(cfg.Abroad) == 0 {
		if err := s.refreshNodes(ctx, ch, actor); err != nil {
			r.Log().Warn("Could not list the nodes: %v", err)
			return storeOne("unavailable", err.Error())
		}
		if cfg, err = s.Config(ctx); err != nil {
			return err
		}
	}
	nodes := append(slices.Clone(cfg.NodesRU), cfg.Abroad...)
	if len(nodes) == 0 {
		r.Log().Warn("No external nodes are configured")
		return storeOne("unavailable", "no nodes are configured")
	}
	port := 443
	if eps, err := store.Endpoints(ctx, s.DB.R, srv.ID); err == nil && len(eps) > 0 {
		port = eps[0].Port
	}
	target := net.JoinHostPort(srv.IP, strconv.Itoa(port))
	r.Log().Info("Asking %d nodes to connect to %s", len(nodes), target)
	results, err := ch.CheckTCP(ctx, target, nodes)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		r.Log().Warn("check-host: %v", err)
		return storeOne("unavailable", err.Error())
	}
	if via := ch.Through(); via != "" {
		r.Log().Info("check-host.net gave no answer directly; asked through %s", via)
	}
	known, _ := store.CheckhostNodes(ctx, s.DB.R)
	countries := make(map[string]string, len(known))
	for _, n := range known {
		countries[n.Name] = n.Country
	}
	at := db.At(s.Now())
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, n := range results {
			region, class := regionAbroad, ""
			if slices.Contains(cfg.NodesRU, n.Node) {
				region = regionRU
			}
			if !n.OK {
				class = cmp.Or(extErrClasses[strings.ToLower(n.Error)], "error")
				r.Log().Info("%s: %s", n.Node, n.Error)
			} else {
				r.Log().Info("%s connected in %d ms", n.Node, n.ConnectMS)
			}
			if err := store.InsertCheckResult(ctx, tx, store.CheckResult{
				ServerID: srv.ID, Kind: "external", Vantage: n.Node, At: at, OK: n.OK, Class: class,
				Detail: mustJSON(nodeDetail{Region: region, Country: countries[n.Node], MS: n.ConnectMS, Error: n.Error}),
			}); err != nil {
				return err
			}
		}
		return answered(tx)
	})
}

func (s *Service) refreshNodes(ctx context.Context, ch *checkhost.Client, actor string) error {
	nodes, err := ch.Nodes(ctx)
	if err != nil {
		return err
	}
	rows := make([]store.CheckhostNode, len(nodes))
	for i, n := range nodes {
		rows[i] = store.CheckhostNode{Name: n.Name, Country: n.Country, City: n.City}
	}
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error { return store.ReplaceCheckhostNodes(ctx, tx, rows, db.At(s.Now())) }); err != nil {
		return err
	}
	ru, abroad := DefaultNodes(nodes)
	vals := map[string]string{}
	for k, list := range map[string][]string{conf.ExternalNodesRU: ru, conf.ExternalNodesAbroad: abroad} {
		if cur, err := s.Settings.Get(ctx, k); err == nil && cur == "" && len(list) > 0 {
			vals[k] = strings.Join(list, ",")
		}
	}
	if len(vals) == 0 {
		return nil
	}
	return s.Settings.Set(ctx, actor, "servers", vals)
}

func DefaultNodes(nodes []checkhost.Node) (ru, abroad []string) {
	sorted := slices.Clone(nodes)
	slices.SortFunc(sorted, func(a, b checkhost.Node) int { return cmp.Compare(a.Name, b.Name) })
	byCountry := map[string]string{}
	for _, n := range sorted {
		if n.Country == "ru" {
			if len(ru) < 3 {
				ru = append(ru, n.Name)
			}
		} else if _, ok := byCountry[n.Country]; !ok {
			byCountry[n.Country] = n.Name
		}
	}
	for _, c := range preferredAbroad {
		if name, ok := byCountry[c]; ok && len(abroad) < 3 {
			abroad = append(abroad, name)
		}
	}
	return ru, abroad
}

func (s *Service) ResetForIPChange(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || !unpaused(h) || h.Health == Unknown {
		return err
	}
	return s.recordChange(ctx, tx, id, h.Health, Outcome{Candidate: Unknown, Reason: Reason{Key: "health.reason.ip_changed"}, Summary: map[string]any{"rule": "ip_changed"}}, db.At(s.Now()), actor)
}

func (s *Service) QueueAfterIPChange(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || !unpaused(h) {
		return err
	}
	delay := cmp.Or(s.ChangeDelay, AfterChangeDelay)
	for _, j := range []struct {
		typ, key string
		d        time.Duration
	}{{JobSelfcheck, "selfcheck", 0}, {JobProxytest, "proxytest", delay}, {JobPreviousTest, "previous", delay}} {
		if _, err := s.enqueue(ctx, tx, j.typ, id, j.key, "", j.d, actor, false); err != nil {
			return err
		}
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	if limit, err := s.budget(ctx, tx, id, ExternalOnDemand, cfg, s.Now()); err != nil || limit != nil {
		return err
	}
	_, err = s.enqueue(ctx, tx, JobExternal, id, "external", ExternalOnDemand, delay, actor, false)
	return err
}

func (s *Service) previousTestStep(ctx context.Context, r *jobs.Run, p payload) error {
	if skip, gone, err := s.checkBusyAndActive(ctx, p.ServerID, false); err != nil || gone || skip != "" {
		if skip != "" {
			r.Log().Info("Skipped: %s", skip)
		}
		return err
	}
	prevs, err := store.PreviousIPs(ctx, s.DB.R, p.ServerID)
	if err != nil || len(prevs) == 0 {
		return err
	}
	eps, base, err := s.loadProxyEndpoints(ctx, p.ServerID, true)
	if err != nil {
		return err
	}
	type outcome struct {
		prev   store.PreviousIP
		ok     bool
		class  string
		detail PreviousDetail
	}
	outs := make([]outcome, 0, len(prevs))
	for _, prev := range prevs {
		o := outcome{prev: prev, ok: len(eps) > 0, detail: PreviousDetail{URL: base.URL}}
		for _, e := range eps {
			opts := base
			opts.Resolve = map[string]string{net.JoinHostPort(e.Host, strconv.Itoa(e.Port)): net.JoinHostPort(prev.IP, strconv.Itoa(e.Port))}
			res, err := s.runProxyTest(ctx, e, opts, prev.IP+" through "+e.Key, r.Log())
			if err != nil {
				return err
			}
			o.detail.Endpoints = append(o.detail.Endpoints, previousEndpoint{
				Key: e.Key, OK: res.OK, Class: string(res.Class), Error: res.Error, FirstByteMS: res.FirstByteMS, Kbps: res.ThroughputKbps,
			})
			if !res.OK && o.ok {
				o.ok, o.class = false, string(res.Class)
			}
		}
		outs = append(outs, o)
	}
	online, err := s.homeOnline(ctx)
	if err != nil {
		return err
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	at := db.At(s.Now())
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, o := range outs {
			cur, err := store.GetPreviousIP(ctx, tx, p.ServerID, o.prev.ID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if err := store.InsertPreviousResult(ctx, tx, store.PreviousResult{
				PreviousID: cur.ID, At: at, OK: o.ok, Class: o.class, Inconclusive: !online, Detail: mustJSON(o.detail),
			}); err != nil {
				return err
			}
			if !online {
				continue
			}
			cand := store.PreviousFails
			if o.ok {
				cand = store.PreviousWorks
			}
			changed, count := nextCandidate(cur.State, cand, cur.Candidate.String, cur.CandidateCount, cfg.Thresholds.Confirmations, cur.State == store.PreviousUnknown)
			if !changed {
				if count == 0 && !cur.Candidate.Valid {
					continue
				}
				if count == 0 {
					cand = ""
				}
				if err := store.SetPreviousCandidate(ctx, tx, cur.ID, cand, count); err != nil {
					return err
				}
				continue
			}
			if err := store.SetPreviousState(ctx, tx, cur.ID, cand, at); err != nil {
				return err
			}
			pl := map[string]any{"ip": cur.IP, "from": cur.State, "to": cand}
			if !o.ok {
				pl["error"] = o.detail.FirstError()
			}
			if err := s.recordEvent(ctx, tx, store.ServerSubject(cur.ServerID), "server.previous_ip_changed", r.Info().Actor(), pl); err != nil {
				return err
			}
		}
		return nil
	})
}
