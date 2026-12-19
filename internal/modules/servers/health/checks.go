package health

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

const (
	ExternalScheduled = "scheduled"
	ExternalOnDemand  = "on_demand"
	regionRU          = "ru"
	regionAbroad      = "abroad"
)

func (s *Service) target(srv store.Server) sshx.Target {
	return sshx.Target{
		Hop:          sshx.Hop{Address: net.JoinHostPort(srv.ConnectIP(), strconv.Itoa(srv.SSHPort)), User: srv.LoginUser(), Subject: serverKey(srv.ID)},
		FirstContact: sshx.PinOnFirstContact,
	}
}

func (s *Service) env(log *jobs.Logger, srv store.Server) remote.Env {
	e := remote.Env{Log: log}
	if f := s.seams().RemoteEnv; f != nil {
		e = f(log)
	}
	e.User, e.NoSudo = srv.LoginUser(), !srv.NeedsSudo()
	return e
}

func (s *Service) homeOnline(ctx context.Context) (bool, error) {
	state, _, err := store.GetHome(ctx, s.DB.R)
	return state == store.HomeOnline, err
}

func (s *Service) checkBusyAndActive(ctx context.Context, id int64, allowPaused bool) (skip string, gone bool, err error) {
	if busy, err := s.Jobs.BusyExcept(ctx, serverKey(id), JobSelfcheck); err != nil || busy {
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
	rows, err := store.Endpoints(ctx, s.DB.R, id)
	if err != nil {
		return nil, proxy.Options{}, err
	}
	eps, err := sealed.OpenEndpoints(s.Vault, rows)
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
	if err != nil {
		return nil, proxy.Options{}, err
	}
	return eps, proxy.Options{URL: url, Timeout: timeout, Stall: stall}, nil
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

// --- selfcheck & proxytest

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
	env := s.env(r.Log(), srv)
	res, detail := store.CheckResult{ServerID: srv.ID, Kind: "self", Vantage: "home"}, selfDetail{}
	var results []remote.CheckResult
	var reading *remote.StatsReading

	conn, cerr := s.SSH.Connect(ctx, s.target(srv), r.Log())
	var changed *sshx.HostKeyChangedError
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(cerr, &changed):
		res.Class, detail.Error = SelfHostKey, cerr.Error()
	case cerr != nil:
		res.Class, detail.Error = SelfUnreachable, cerr.Error()
	default:
		func() {
			defer func() { _ = conn.Close() }()
			var rerr error
			if results, rerr = remote.SelfCheck(ctx, env, conn, setup.Dir, setup.Checks, cfg.Remote); rerr != nil {
				res.Class, detail.Error, results = SelfUnreachable, rerr.Error(), nil
				return
			}
			res.Class, res.OK = SelfOK, true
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
		}()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	detail.Checks = make([]selfCheckItem, 0, len(results))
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
	b, _ := json.Marshal(detail)
	res.Detail = string(b)

	online, err := s.homeOnline(ctx)
	if err != nil {
		return err
	}
	at := s.Now()
	res.Inconclusive, res.At = !online, db.At(at)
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
	ptr := func(v bool) *bool { return &v }
	for _, c := range results {
		switch {
		case c.Kind == "cert-expiry" && c.HasDaysLeft:
			if c.DaysLeft < cfg.Remote.CertWarnDays && !h.CertWarned {
				cert = ptr(true)
				if _, err := s.Events.Record(ctx, tx, events.Event{Type: "server.cert_expiring", Subject: store.ServerSubject(id), Actor: actor, Payload: map[string]any{"days_left": c.DaysLeft}}); err != nil {
					return err
				}
			} else if c.DaysLeft >= cfg.Remote.CertWarnDays && h.CertWarned {
				cert = ptr(false)
			}
		case c.Kind == "disk-free" && c.FreePct > 0:
			if c.FreePct < cfg.Remote.DiskWarnPct && !h.DiskWarned {
				disk = ptr(true)
				if _, err := s.Events.Record(ctx, tx, events.Event{Type: "server.disk_low", Subject: store.ServerSubject(id), Actor: actor, Payload: map[string]any{"free_pct": int(c.FreePct + 0.5)}}); err != nil {
					return err
				}
			} else if c.FreePct >= cfg.Remote.DiskWarnPct && h.DiskWarned {
				disk = ptr(false)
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
	type outcome struct {
		key string
		res proxy.Result
	}
	outs, anyFailed := make([]outcome, 0, len(eps)), false
	for _, e := range eps {
		res, err := s.runProxyTest(ctx, e, base, e.Key, r.Log())
		if err != nil {
			return err
		}
		anyFailed = anyFailed || !res.OK
		outs = append(outs, outcome{e.Key, res})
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
			b, _ := json.Marshal(proxyDetail{
				URL: o.res.URL, ConnectMS: o.res.ConnectMS, TLSMS: o.res.TLSMS, FirstByteMS: o.res.FirstByteMS,
				Kbps: o.res.ThroughputKbps, Bytes: o.res.Bytes, Error: o.res.Error, Small: o.res.SmallObject,
			})
			if err := store.InsertCheckResult(ctx, tx, store.CheckResult{
				ServerID: p.ServerID, Kind: "proxy", EndpointKey: o.key, Vantage: "home", At: db.At(now),
				OK: o.res.OK, Class: string(o.res.Class), Inconclusive: !online, Detail: string(b),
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
		if _, err := s.enqueueExternal(ctx, tx, p.ServerID, ExternalOnDemand, 0, r.Info().Actor()); err != nil {
			return err
		}
		return s.MarkAwaiting(ctx, tx, p.ServerID, now)
	})
}

func (s *Service) enqueueExternal(ctx context.Context, tx *sqlx.Tx, id int64, kind string, delay time.Duration, actor string) (jobs.Enqueued, error) {
	return s.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobExternal, Subject: store.ServerSubject(id), CoalescingKey: "external:" + strconv.FormatInt(id, 10),
		Delay: delay, Payload: payload{ServerID: id, Kind: kind}, CreatedBy: actor,
	})
}

// MarkAwaiting sets (or clears when zero) the awaiting_external marker on id.
func (s *Service) MarkAwaiting(ctx context.Context, tx *sqlx.Tx, id int64, at time.Time) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil {
		return err
	}
	d := ParseDetail(h.Detail)
	d.Awaiting = ""
	if !at.IsZero() {
		d.Awaiting = at.UTC().Format(time.RFC3339Nano)
	}
	return store.SetDetail(ctx, tx, id, d.String())
}

// --- external (check-host) checks

func (s *Service) budget(ctx context.Context, q sqlx.QueryerContext, id int64, kind string, cfg Config, now time.Time) (bool, string, error) {
	if last, ok, err := store.LastExternal(ctx, q, id); err != nil {
		return false, "", err
	} else if ok {
		window := cfg.OnDemandAfter
		if kind == ExternalScheduled {
			window = cfg.ExternalEvery * 8 / 10
		}
		if now.Sub(last.Time) < window {
			return false, "one was made less than " + window.Round(time.Second).String() + " ago", nil
		}
	}
	if n, err := store.ExternalChecksSince(ctx, q, db.At(now.Add(-time.Hour))); err != nil {
		return false, "", err
	} else if n >= cfg.HourlyCap {
		return false, "the hourly cap of " + strconv.Itoa(cfg.HourlyCap) + " checks is reached", nil
	}
	return true, "", nil
}

func errorClass(msg string) string {
	switch strings.ToLower(msg) {
	case "connection timed out":
		return "timeout"
	case "connection refused":
		return "refused"
	case "no answer":
		return "no-answer"
	}
	return "error"
}

func (s *Service) externalStep(ctx context.Context, r *jobs.Run, p payload) error {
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
	answered := func(tx *sqlx.Tx) error {
		if err := s.MarkAwaiting(ctx, tx, srv.ID, time.Time{}); err != nil {
			return err
		}
		_, err := s.Jobs.CancelQueued(ctx, tx, JobEvaluate, store.ServerSubject(srv.ID), actor)
		return err
	}
	storeOne := func(class, reason string) error {
		b, _ := json.Marshal(map[string]any{"reason": reason, "kind": p.Kind})
		return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			if err := store.InsertCheckResult(ctx, tx, store.CheckResult{
				ServerID: srv.ID, Kind: "external", Vantage: "check-host", At: db.At(now), Class: class, Detail: string(b),
			}); err != nil {
				return err
			}
			return answered(tx)
		})
	}
	if ok, why, err := s.budget(ctx, s.DB.R, srv.ID, p.Kind, cfg, now); err != nil {
		return err
	} else if !ok {
		r.Log().Info("Skipped: %s", why)
		return storeOne("skipped", why)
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
				class = errorClass(n.Error)
				r.Log().Info("%s: %s", n.Node, n.Error)
			} else {
				r.Log().Info("%s connected in %d ms", n.Node, n.ConnectMS)
			}
			b, _ := json.Marshal(nodeDetail{Region: region, Country: countries[n.Node], MS: n.ConnectMS, Error: n.Error})
			if err := store.InsertCheckResult(ctx, tx, store.CheckResult{
				ServerID: srv.ID, Kind: "external", Vantage: n.Node, At: at, OK: n.OK, Class: class, Detail: string(b),
			}); err != nil {
				return err
			}
		}
		return answered(tx)
	})
}

func (s *Service) externalRoundStep(ctx context.Context, r *jobs.Run) error {
	ids, err := store.CheckableServerIDs(ctx, s.DB.R)
	if err != nil {
		return err
	}
	if err := s.enqueueForEach(ctx, ids, func(tx *sqlx.Tx, i int, id int64) error {
		_, err := s.enqueueExternal(ctx, tx, id, ExternalScheduled, time.Duration(i)*10*time.Second, r.Info().Actor())
		return err
	}); err != nil {
		return err
	}
	r.Log().Info("Queued external checks for %d servers", len(ids))
	return nil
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
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		return store.ReplaceCheckhostNodes(ctx, tx, rows, db.At(s.Now()))
	}); err != nil {
		return err
	}
	ru, abroad := DefaultNodes(nodes)
	vals := map[string]string{}
	if cur, err := s.Settings.Get(ctx, conf.ExternalNodesRU); err == nil && cur == "" && len(ru) > 0 {
		vals[conf.ExternalNodesRU] = strings.Join(ru, ",")
	}
	if cur, err := s.Settings.Get(ctx, conf.ExternalNodesAbroad); err == nil && cur == "" && len(abroad) > 0 {
		vals[conf.ExternalNodesAbroad] = strings.Join(abroad, ",")
	}
	if len(vals) == 0 {
		return nil
	}
	return s.Settings.Set(ctx, actor, "servers", vals)
}

func (s *Service) nodesStep(ctx context.Context, r *jobs.Run) error {
	ch := s.checkhostClient(0)
	defer func() { _ = ch.Close() }()
	if err := s.refreshNodes(ctx, ch, r.Info().Actor()); err != nil {
		return err
	}
	r.Log().Info("The node list is refreshed")
	return nil
}

var preferredAbroad = []string{"de", "nl", "fi", "se", "pl", "fr", "ch", "at", "gb", "it", "es"}

// DefaultNodes picks up to 3 Russian nodes and 3 abroad (one per preferred country).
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

// --- previous IP monitoring & IP change hooks

func (s *Service) ResetForIPChange(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || !unpaused(h) || h.Health == Unknown {
		return err
	}
	o := Outcome{Candidate: Unknown, Reason: Reason{Key: "health.reason.ip_changed"}, Summary: map[string]any{"rule": "ip_changed"}}
	return s.recordChange(ctx, tx, id, h.Health, o, db.At(s.Now()), actor)
}

func (s *Service) QueueAfterIPChange(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error {
	h, err := store.GetHealth(ctx, tx, id)
	if err != nil || !unpaused(h) {
		return err
	}
	sid, delay := strconv.FormatInt(id, 10), cmp.Or(s.ChangeDelay, AfterChangeDelay)
	for _, req := range []jobs.Request{
		{Type: JobSelfcheck, ResourceKey: serverKey(id), CoalescingKey: "selfcheck:" + sid, Payload: payload{ServerID: id}, CreatedBy: actor},
		{Type: JobProxytest, Subject: store.ServerSubject(id), CoalescingKey: "proxytest:" + sid, Delay: delay, Payload: payload{ServerID: id}, CreatedBy: actor},
		{Type: JobPreviousTest, Subject: store.ServerSubject(id), CoalescingKey: "previous:" + sid, Delay: delay, Payload: payload{ServerID: id}, CreatedBy: actor},
	} {
		if _, err := s.Jobs.Enqueue(ctx, tx, req); err != nil {
			return err
		}
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return err
	}
	if ok, _, err := s.budget(ctx, tx, id, ExternalOnDemand, cfg, s.Now()); err != nil || !ok {
		return err
	}
	_, err = s.enqueueExternal(ctx, tx, id, ExternalOnDemand, delay, actor)
	return err
}

func (s *Service) previousRoundStep(ctx context.Context, r *jobs.Run) error {
	ids, err := store.ServersWithPreviousIPs(ctx, s.DB.R)
	if err != nil {
		return err
	}
	if err := s.enqueueForEach(ctx, ids, func(tx *sqlx.Tx, _ int, id int64) error {
		_, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
			Type: JobPreviousTest, Subject: store.ServerSubject(id), CoalescingKey: "previous:" + strconv.FormatInt(id, 10),
			Payload: payload{ServerID: id}, CreatedBy: r.Info().Actor(),
		})
		return err
	}); err != nil {
		return err
	}
	r.Log().Info("Queued previous IP tests for %d servers", len(ids))
	return nil
}

type previousEndpoint struct {
	Key         string `json:"key"`
	OK          bool   `json:"ok"`
	Class       string `json:"class,omitempty"`
	Error       string `json:"error,omitempty"`
	FirstByteMS int    `json:"first_byte_ms,omitempty"`
	Kbps        int    `json:"kbps,omitempty"`
}

type PreviousDetail struct {
	URL       string             `json:"url"`
	Endpoints []previousEndpoint `json:"endpoints"`
}

func (d PreviousDetail) FirstError() string {
	for _, e := range d.Endpoints {
		if !e.OK {
			return e.Error
		}
	}
	return ""
}

func ParsePreviousDetail(raw string) (d PreviousDetail) {
	_ = json.Unmarshal([]byte(raw), &d)
	return d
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
			b, _ := json.Marshal(o.detail)
			if err := store.InsertPreviousResult(ctx, tx, store.PreviousResult{
				PreviousID: cur.ID, At: at, OK: o.ok, Class: o.class, Inconclusive: !online, Detail: string(b),
			}); err != nil {
				return err
			}
			if !online {
				continue
			}
			if err := s.applyPrevious(ctx, tx, cur, o.ok, o.detail.FirstError(), cfg.Thresholds.Confirmations, at, r.Info().Actor()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) applyPrevious(ctx context.Context, tx *sqlx.Tx, p store.PreviousIP, ok bool, errText string, confirmations int, at db.Time, actor string) error {
	cand := store.PreviousFails
	if ok {
		cand = store.PreviousWorks
	}
	changed, count := nextCandidate(p.State, cand, p.Candidate.String, p.CandidateCount, confirmations, p.State == store.PreviousUnknown)
	if !changed {
		if count == 0 {
			if p.Candidate.Valid {
				return store.SetPreviousCandidate(ctx, tx, p.ID, "", 0)
			}
			return nil
		}
		return store.SetPreviousCandidate(ctx, tx, p.ID, cand, count)
	}
	if err := store.SetPreviousState(ctx, tx, p.ID, cand, at); err != nil {
		return err
	}
	pl := map[string]any{"ip": p.IP, "from": p.State, "to": cand}
	if !ok {
		pl["error"] = errText
	}
	_, err := s.Events.Record(ctx, tx, events.Event{
		Type: "server.previous_ip_changed", Subject: store.ServerSubject(p.ServerID), Actor: actor, Payload: pl,
	})
	return err
}
