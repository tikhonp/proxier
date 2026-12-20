// Package routers keeps MikroTik routers equal to their routing list:
// adding and testing them, planning, sync/preview/drift/probe/removal jobs,
// unmanaged tags, pausing, and history.
package routers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
)

var (
	ErrNotFound      = errors.New("routers: no such router")
	ErrNotActive     = errors.New("routers: the router is not active")
	ErrState         = errors.New("routers: not in this state")
	ErrTestNotFound  = errors.New("routers: no such test")
	ErrNotConfirming = errors.New("routers: the test isn't waiting for a confirmation")

	userRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	labelRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

const (
	JobSync       = "routing.sync"
	JobPreview    = "routing.preview"
	JobTest       = "routing.test"
	JobDrift      = "routing.drift"
	JobDriftRound = "routing.drift_round"
	JobProbe      = "routing.probe"
	JobProbeRound = "routing.probe_round"
	JobRemove     = "routing.remove"

	StateAwaiting = "awaiting"
	StateActive   = "active"
	StatePaused   = "paused"
	StateRemoving = "removing"

	MaxName     = 60
	AwaitingFor = 7 * 24 * time.Hour
	DefaultUser = "proxier"
	Untouched   = " Nothing was changed on the router."

	HopUp         = "up"
	HopOff        = "off"
	HopOffline    = "offline"
	HopRefused    = "refused"
	HopKeyChanged = "key-changed"
	HopUnknown    = "unknown"
	HopNotTried   = "not-tried"

	routerSelect = `SELECT r.id, r.owner_id, r.name, r.list_id, l.name AS list, r.state, r.host, r.port, r.ssh_user, r.jump_host, r.jump_port, r.jump_user, r.tailnet, r.address_list, r.doh_forwarder, r.version, r.board, r.connected_at, r.last_seen_at, r.last_sync_at, r.last_sync_result, r.last_sync_error, r.failures, r.failure_notified, r.untagged, r.infra_pins, r.read_at, r.drift, r.drift_checked_at, r.unmanaged_notified, r.awaiting_until, r.created_by, r.created_at FROM routing_routers r JOIN routing_lists l ON l.id = r.list_id`
)

type Router struct {
	ID                                                          int64
	OwnerID                                                     int64 `db:"owner_id"`
	ListID                                                      int64 `db:"list_id"`
	Name, List, State, Version, Board                           string
	LastResult                                                  string `db:"last_sync_result"`
	LastError                                                   string `db:"last_sync_error"`
	CreatedBy                                                   string `db:"created_by"`
	Failures, Untagged                                          int
	InfraPins                                                   int        `db:"infra_pins"`
	FailureNotified                                             bool       `db:"failure_notified"`
	Conn                                                        Connection `db:"-"`
	ConnectedAt, LastSeenAt, LastSyncAt, ReadAt, DriftCheckedAt time.Time  `db:"-"`
	AwaitingUntil, CreatedAt                                    time.Time  `db:"-"`
	Drift                                                       []string   `db:"-"`
}

func (r Router) Awaiting() bool  { return r.State == StateAwaiting }
func (r Router) Connected() bool { return !r.ConnectedAt.IsZero() }

type Connection struct {
	Host     string         `json:"host"`
	Port     int            `json:"port"`
	User     string         `json:"user" db:"ssh_user"`
	JumpHost string         `json:"jump_host" db:"jump_host"`
	JumpPort int            `json:"jump_port" db:"jump_port"`
	JumpUser string         `json:"jump_user" db:"jump_user"`
	Tailnet  bool           `json:"tailnet"`
	Names    routeros.Names `json:"names" db:"-"`
}

type routerRow struct {
	Router
	Connection
	AddressList       string  `db:"address_list"`
	Forwarder         string  `db:"doh_forwarder"`
	ConnectedAt       db.Time `db:"connected_at"`
	LastSeenAt        db.Time `db:"last_seen_at"`
	LastSyncAt        db.Time `db:"last_sync_at"`
	ReadAt            db.Time `db:"read_at"`
	DriftCheckedAt    db.Time `db:"drift_checked_at"`
	AwaitingUntil     db.Time `db:"awaiting_until"`
	CreatedAt         db.Time `db:"created_at"`
	Drift             db.CSV
	UnmanagedNotified db.CSV `db:"unmanaged_notified"`
}

func (r routerRow) conn() Connection {
	c := r.Connection
	c.Names = routeros.Names{List: r.AddressList, Forwarder: r.Forwarder}
	return c
}
func routerOf(r routerRow) Router {
	out := r.Router
	out.Conn, out.ConnectedAt, out.LastSeenAt, out.LastSyncAt = r.conn(), r.ConnectedAt.Time, r.LastSeenAt.Time, r.LastSyncAt.Time
	out.ReadAt, out.DriftCheckedAt, out.AwaitingUntil, out.CreatedAt, out.Drift = r.ReadAt.Time, r.DriftCheckedAt.Time, r.AwaitingUntil.Time, r.CreatedAt.Time, r.Drift
	return out
}

type Problem struct{ Hop, Text string }
type Hop struct{ Kind, Label, Result, Detail, Via string }
type Registration struct {
	Name   string
	ListID int64
	Conn   Connection
}
type Registered struct {
	ID    int64
	Names routeros.Names
}
type Deps struct {
	DB       *db.DB
	Events   *events.Catalog
	Settings *settings.Store
	Jobs     *jobs.System
	SSH      *sshx.SSH
	Tailnet  *tailnet.Node
	Lists    *lists.Service
	Services *services.Service
	Catalog  *catalog.Service
	Now      func() time.Time
	Log      *slog.Logger
}
type Service struct {
	d             Deps
	ImportTimeout func(names int) time.Duration
}

func New(d Deps) *Service {
	store.InitDeps(&d.Now, nil, nil)
	return &Service{d: d, ImportTimeout: routeros.ImportTimeout}
}
func Subject(id int64) events.Subject { return events.IntSubject("router", id) }
func resourceKey(id int64) string     { return "router:" + strconv.FormatInt(id, 10) }

func getRouterRow(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (routerRow, error) {
	return store.Get[routerRow](ctx, q, ErrNotFound, routerSelect+` WHERE r.id = ? AND ? IN (0, r.owner_id)`, id, scope)
}

func (s *Service) now() db.Time { return db.At(s.d.Now()) }
func (s *Service) TailnetRunning(ctx context.Context) bool {
	return s.TailnetStatus(ctx).State == tailnet.Running
}
func (s *Service) TailnetStatus(ctx context.Context) tailnet.Status {
	if s.d.Tailnet == nil {
		return tailnet.Status{State: tailnet.Off}
	}
	return s.d.Tailnet.Status(ctx)
}
func (s *Service) rec(w *store.Tx, typ string, id int64, actor string, p map[string]any) {
	w.Record(s.d.Events, s.d.Now, typ, Subject(id), actor, p)
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Router, error) {
	r, err := getRouterRow(ctx, s.d.DB.R, id, scope)
	return routerOf(r), err
}
func (s *Service) GetIn(ctx context.Context, q sqlx.QueryerContext, id int64) (Router, error) {
	r, err := getRouterRow(ctx, q, id, access.All)
	return routerOf(r), err
}
func (s *Service) List(ctx context.Context, scope access.Scope) ([]Router, error) {
	rows, err := db.Select[routerRow](ctx, s.d.DB.R, routerSelect+` WHERE ? IN (0, r.owner_id) ORDER BY r.name`, scope)
	return store.Map(rows, routerOf), err
}

func (s *Service) toChange(ctx context.Context, id int64, scope access.Scope) (Router, error) {
	r, err := s.Get(ctx, id, scope)
	if err == nil {
		err = store.CanWrite(scope, r.OwnerID)
	}
	return r, err
}

func (s *Service) writeRouter(ctx context.Context, id int64, scope access.Scope, fn func(w *store.Tx, rt routerRow)) error {
	return store.WriteOwned(ctx, s.d.DB, scope, func(q sqlx.QueryerContext) (routerRow, int64, error) {
		rt, err := getRouterRow(ctx, q, id, scope)
		return rt, rt.OwnerID, err
	}, fn)
}

func validateRouter(ctx context.Context, q sqlx.QueryerContext, name string, except int64, c Connection) (string, Connection, store.FieldErrors, error) {
	name, c = strings.TrimSpace(name), c.Normalize()
	fe := c.Validate()
	if fe == nil {
		fe = store.FieldErrors{}
	}
	return name, c, fe, store.CheckName(ctx, q, "routing_routers", "name", name, except, MaxName, fe, "name", "routers.err.name_length", "routers.err.name_taken")
}

func (s *Service) insertRouterTx(ctx context.Context, tx *sqlx.Tx, w access.Who, name string, listID int64, defaultIfZero bool, c Connection, row routerRow, by, actor string) (int64, Connection, error) {
	name, c, fe, err := validateRouter(ctx, tx, name, 0, c)
	if err != nil {
		return 0, c, err
	}
	wscope := w.Scope(access.Routing).Writable()
	var l store.List
	if listID == 0 && defaultIfZero {
		if l, err = store.DefaultList(ctx, tx); err == nil && !wscope.Writes(l.OwnerID) {
			err = store.ErrNotFound
		}
	} else {
		l, err = store.GetList(ctx, tx, listID, wscope)
	}
	if errors.Is(err, store.ErrNotFound) {
		fe["list"], err = "routers.err.list", nil
	}
	if err = store.FieldErr(fe, err); err != nil {
		return 0, c, err
	}
	id, err := db.Insert(ctx, tx, `INSERT INTO routing_routers (owner_id, name, list_id, state, host, port, ssh_user, jump_host, jump_port, jump_user, tailnet, address_list, doh_forwarder, version, board, connected_at, last_seen_at, awaiting_until, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.Member, name, l.ID, row.State, c.Host, c.Port, c.User, c.JumpHost, c.JumpPort, c.JumpUser, c.Tailnet,
		c.Names.List, c.Names.Forwarder, row.Version, row.Board, row.ConnectedAt, row.LastSeenAt, row.AwaitingUntil, by, s.now())
	if err != nil {
		return 0, c, err
	}
	return id, c, store.Record(ctx, tx, s.d.Events, s.d.Now, "routing.router_added", Subject(id), actor, map[string]any{"list": l.Name, "host": c.Host, "by": by})
}

func (s *Service) Create(ctx context.Context, w access.Who, name string, listID int64, c Connection, testID int64, actor string) (id int64, err error) {
	norm := c.Normalize()
	var tested *Test
	if testID != 0 {
		if t, err := s.Test(ctx, testID, access.Owner(w.Member)); err == nil && t.RouterID == 0 && t.Conn == norm && (t.State == TestPassed || t.State == TestWarned) {
			tested = &t
		}
	}
	if err = store.Write(ctx, s.d.DB, func(tx *store.Tx) {
		row := routerRow{Router: Router{State: StateActive}}
		if tested != nil {
			now := s.now()
			row.Version, row.Board, row.ConnectedAt, row.LastSeenAt = tested.Version, tested.Board, now, now
		}
		if id, norm, tx.Err = s.insertRouterTx(ctx, tx.Tx, w, name, listID, false, c, row, actor, actor); tx.Err != nil || tested == nil {
			return
		}
		s.rec(tx, "routing.router_connected", id, actor, map[string]any{"version": tested.Version, "board": tested.Board})
		s.enqSync(tx, id, syncPayload{Trigger: TriggerInitial}, 0, actor)
	}); err != nil {
		return 0, err
	}
	if err := s.d.SSH.SetSubject(ctx, norm.Address(), RouterSubject(id)); err != nil && !errors.Is(err, sshx.ErrNotFound) {
		s.d.Log.Warn("routers: known host subject", "router", id, "error", err)
	}
	s.d.Jobs.Kick()
	return id, nil
}

func (s *Service) Register(ctx context.Context, w access.Who, r Registration, by string) (out Registered, err error) {
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		out, err = s.RegisterTx(ctx, tx, w, r, by, by)
		return err
	})
	return out, err
}

func (s *Service) RegisterTx(ctx context.Context, tx *sqlx.Tx, w access.Who, r Registration, by, actor string) (Registered, error) {
	if !w.Grant.Can(access.Routing, access.LevelOwn) {
		return Registered{}, access.Forbidden(access.Routing)
	}
	id, c, err := s.insertRouterTx(ctx, tx, w, r.Name, r.ListID, true, r.Conn, routerRow{Router: Router{State: StateAwaiting}, AwaitingUntil: db.At(s.d.Now().Add(AwaitingFor))}, by, actor)
	return Registered{ID: id, Names: c.Names}, err
}

func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, name string, c Connection, actor string) (changed bool, err error) {
	err = s.writeRouter(ctx, id, scope, func(w *store.Tx, cur routerRow) {
		name, c, fe, err := validateRouter(ctx, w.Tx, name, id, c)
		if w.Fail(store.FieldErr(fe, err)) {
			return
		}
		old, cOnly := cur.conn(), c
		cOnly.Names = old.Names
		var changes []string
		if name != cur.Name {
			changes = append(changes, "name")
		}
		if old != cOnly {
			changes = append(changes, "connection")
		}
		if old.Names != c.Names {
			changes = append(changes, "names")
		}
		if len(changes) == 0 {
			return
		}
		changed = true
		w.Exec(`UPDATE routing_routers SET name = ?, host = ?, port = ?, ssh_user = ?, jump_host = ?, jump_port = ?, jump_user = ?, tailnet = ?, address_list = ?, doh_forwarder = ? WHERE id = ?`,
			name, c.Host, c.Port, c.User, c.JumpHost, c.JumpPort, c.JumpUser, c.Tailnet, c.Names.List, c.Names.Forwarder, cur.ID)
		p := map[string]any{"changes": strings.Join(changes, ", ")}
		if name != cur.Name {
			p["from"], p["to"] = cur.Name, name
		}
		s.rec(w, "routing.router_updated", id, actor, p)
		if old.Names != c.Names {
			w.Mark(s.Marker(), markChange([]int64{id}, actor, name+" names changed"))
		}
	})
	return changed, err
}

func (s *Service) SetList(ctx context.Context, id int64, scope access.Scope, listID int64, actor string) error {
	return s.writeRouter(ctx, id, scope, func(w *store.Tx, cur routerRow) {
		fe := store.FieldErrors{}
		l, err := store.CheckList(ctx, w.Tx, listID, scope, fe, "list", "routers.err.list")
		if w.Fail(store.FieldErr(fe, err)) || cur.ListID == listID {
			return
		}
		w.SetCol("routing_routers", "list_id", listID, id)
		s.rec(w, "routing.router_updated", id, actor, map[string]any{"changes": "list", "from": cur.List, "to": l.Name})
		w.Mark(s.Marker(), markChange([]int64{id}, actor, cur.Name+" switched to "+l.Name))
	})
}

func (s *Service) cancelQueued(w *store.Tx, id int64, actor string, types ...string) {
	for _, t := range types {
		w.Do(func() error { _, err := s.d.Jobs.CancelQueued(w.Ctx, w.Tx, t, Subject(id), actor); return err })
	}
}

func (s *Service) deleteRouter(w *store.Tx, rt routerRow, cleaned bool, actor string) {
	s.rec(w, "routing.router_removed", rt.ID, actor, map[string]any{"name": rt.Name, "cleaned": cleaned})
	w.DeleteByID("routing_routers", rt.ID)
}

func (s *Service) setPaused(ctx context.Context, id int64, scope access.Scope, pause bool, actor string) error {
	from, to, kick := store.Pick(pause, StateActive, StatePaused), store.Pick(pause, StatePaused, StateActive), false
	err := s.writeRouter(ctx, id, scope, func(w *store.Tx, rt routerRow) {
		if rt.State == to || (rt.State != from && w.Fail(ErrState)) {
			return
		}
		w.Exec(`UPDATE routing_routers SET state = ?, awaiting_until = NULL WHERE id = ?`, to, id)
		if pause {
			s.cancelQueued(w, id, actor, JobSync, JobPreview, JobDrift)
		}
		s.rec(w, store.Pick(pause, "routing.router_paused", "routing.router_resumed"), id, actor, nil)
		if !pause && !rt.ConnectedAt.IsZero() {
			kick = true
			s.enqSync(w, id, syncPayload{Trigger: TriggerResume}, 0, actor)
		}
	})
	if err == nil && kick {
		s.d.Jobs.Kick()
	}
	return err
}

func (s *Service) Pause(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.setPaused(ctx, id, scope, true, actor)
}
func (s *Service) Resume(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.setPaused(ctx, id, scope, false, actor)
}

func (s *Service) Remove(ctx context.Context, id int64, scope access.Scope, clean bool, actor string) (jobID int64, err error) {
	err = s.writeRouter(ctx, id, scope, func(w *store.Tx, rt routerRow) {
		s.cancelQueued(w, id, actor, JobSync, JobPreview, JobDrift, JobProbe, JobTest, JobRemove)
		if !clean {
			s.deleteRouter(w, rt, false, actor)
			return
		}
		if rt.State == StateRemoving && w.Fail(ErrState) {
			return
		}
		w.Exec(`UPDATE routing_routers SET state = ?, awaiting_until = NULL WHERE id = ?`, StateRemoving, id)
		jobID = w.Enq(s.d.Jobs, jobs.Request{Type: JobRemove, Payload: syncPayload{RouterID: id, Manual: true}, ResourceKey: resourceKey(id), Subject: Subject(id), CreatedBy: actor}).ID
	})
	if err == nil && clean {
		s.d.Jobs.Kick()
	}
	return jobID, err
}

func (s *Service) stepDelete(ctx context.Context, r *jobs.Run) error {
	p, err := store.Payload[syncPayload](r)
	if err != nil {
		return err
	}
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		if rt, err := getRouterRow(ctx, w.Tx, p.RouterID, access.All); errors.Is(err, ErrNotFound) || (err == nil && rt.State != StateRemoving) {
			return
		} else if !w.Fail(err) {
			s.deleteRouter(w, rt, true, r.Info().Actor())
		}
	})
}

// ---- Connection, validation & diagnostics -----------------------------------

func JumpUserCommands(user, key string) string {
	return fmt.Sprintf("sudo useradd --create-home --shell /usr/sbin/nologin --password '*' %[1]s\n"+
		"sudo mkdir -p -m 700 ~%[1]s/.ssh\n"+
		"echo 'restrict,port-forwarding %[2]s' | sudo tee -a ~%[1]s/.ssh/authorized_keys >/dev/null\n"+
		"sudo chmod 600 ~%[1]s/.ssh/authorized_keys\n"+
		"sudo chown -R %[1]s: ~%[1]s/.ssh", user, strings.TrimSpace(key))
}

func validHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	return net.ParseIP(h) != nil || !slices.ContainsFunc(strings.Split(strings.TrimSuffix(h, "."), "."), func(l string) bool { return !labelRe.MatchString(l) })
}

func (c Connection) Normalize() Connection {
	c.Host, c.Port, c.User = strings.TrimSpace(c.Host), cmp.Or(c.Port, 22), cmp.Or(strings.TrimSpace(c.User), DefaultUser)
	c.JumpHost, c.JumpPort, c.JumpUser = strings.TrimSpace(c.JumpHost), cmp.Or(c.JumpPort, 22), strings.TrimSpace(c.JumpUser)
	if c.JumpHost == "" {
		c.JumpPort, c.JumpUser = 22, ""
	}
	c.Names.List, c.Names.Forwarder = cmp.Or(strings.TrimSpace(c.Names.List), routeros.Defaults.List), cmp.Or(strings.TrimSpace(c.Names.Forwarder), routeros.Defaults.Forwarder)
	return c
}

func (c Connection) Validate() store.FieldErrors {
	fe := store.FieldErrors{}
	checkHop := func(pfx, host string, port int, user, userErr string) {
		if !validHost(host) {
			fe[pfx+"host"] = "routers.err.host"
		}
		if port < 1 || port > 65535 {
			fe[pfx+"port"] = "routers.err.port"
		}
		if !userRe.MatchString(user) {
			fe[pfx+"user"] = userErr
		}
	}
	checkHop("", c.Host, c.Port, c.User, "routers.err.user")
	if c.JumpHost != "" {
		checkHop("jump_", c.JumpHost, c.JumpPort, c.JumpUser, "routers.err.jump_user")
	}
	if !routeros.ValidName(c.Names.List) {
		fe["list_name"] = "routers.err.name"
	}
	if !routeros.ValidName(c.Names.Forwarder) {
		fe["forwarder"] = "routers.err.name"
	}
	return store.Pick[store.FieldErrors](len(fe) > 0, fe, nil)
}

func (c Connection) Address() string {
	return sshx.NormalizeAddress(net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
}
func (c Connection) JumpAddress() string {
	return store.Pick(c.JumpHost != "", sshx.NormalizeAddress(net.JoinHostPort(c.JumpHost, strconv.Itoa(c.JumpPort))), "")
}
func RouterSubject(id int64) string     { return store.Pick(id == 0, "router:new", resourceKey(id)) }
func JumpSubject(address string) string { return "jump:" + address }

func (c Connection) Target(routerID int64) sshx.Target {
	t := sshx.Target{
		Hop:     sshx.Hop{Address: c.Address(), User: c.User, Subject: RouterSubject(routerID)},
		Network: store.Pick(c.Tailnet, sshx.Tailnet, sshx.Direct), FirstContact: sshx.ConfirmFirstContact, JumpFirstContact: sshx.ConfirmFirstContact,
		NoGlobalRequests: true, // ADR 0010: RouterOS breaks on SSH global keepalives
	}
	if c.JumpHost != "" {
		t.Jump = &sshx.Hop{Address: c.JumpAddress(), User: c.JumpUser, Subject: JumpSubject(c.JumpAddress())}
	}
	return t
}

func (c Connection) ProbeTarget(routerID int64) sshx.Target {
	t := c.Target(routerID)
	t.FirstContact = sshx.PinOnFirstContact
	return t
}

func ProblemOf(c Connection, err error) Problem {
	jump, addr := false, c.Address()
	if he, ok := errors.AsType[*sshx.HopError](err); ok {
		jump, addr = he.Jump, he.Address
	}
	hop := store.Pick(jump, "jump", "router")
	if u, ok := errors.AsType[*sshx.UnknownHostError](err); ok {
		return Problem{Hop: hop, Text: fmt.Sprintf("First contact with %s: confirm its fingerprint with Test connection.", u.Address)}
	}
	switch {
	case errors.As(err, new(*sshx.HostKeyChangedError)):
		return Problem{Hop: hop, Text: store.Pick(jump, "The jump host's", "The router's") + " host key changed: accept the new key in Settings → SSH."}
	case errors.Is(err, tailnet.ErrOff):
		return Problem{Hop: "tailnet", Text: "The tailnet is off (no PROXIER_TS_AUTHKEY)."}
	case errors.Is(err, sshx.ErrAuth):
		host, _, _ := net.SplitHostPort(addr)
		return Problem{Hop: hop, Text: fmt.Sprintf(store.Pick(jump, "The jump host %s refused Proxier's key: add it to authorized_keys there.", "The router %s refused Proxier's key: install it on the router."), host)}
	case errors.Is(err, sshx.ErrNoIdentity):
		return Problem{Hop: hop, Text: "Proxier has no SSH key yet."}
	}
	return Problem{Hop: hop, Text: fmt.Sprintf("Proxier can't reach %s%s: %s.", store.Pick(jump, "the jump host ", "the router "), addr, reason(err))}
}

func reason(err error) string {
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno.Error()
	}
	if ne, ok := errors.AsType[net.Error](err); errors.Is(err, os.ErrDeadlineExceeded) || (ok && ne.Timeout()) {
		return "i/o timeout"
	}
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 && strings.HasPrefix(s, "ssh: handshake failed") {
		s = s[i+2:]
	}
	return strings.TrimSuffix(s, ".")
}

func Hops(r Router, s Sync, node tailnet.Status) (out []Hop) {
	if r.Conn.Tailnet {
		out = append(out, Hop{Kind: "tailnet", Label: cmp.Or(node.Name, "proxier"), Result: store.Pick(node.State == tailnet.Running, HopUp, HopOff)})
	}
	if r.Conn.JumpHost != "" {
		out = append(out, Hop{Kind: "jump", Label: r.Conn.JumpHost, Result: HopUp})
	}
	out = append(out, Hop{Kind: "router", Label: r.Conn.Host, Result: HopUp})
	failed := slices.IndexFunc(out, func(h Hop) bool { return h.Kind == cmp.Or(s.Hop, "router") })
	if failed < 0 {
		failed = len(out) - 1
	}
	res := HopOffline
	switch {
	case s.Hop == "tailnet":
		res = HopOff
	case strings.Contains(s.Error, "refused Proxier's key"):
		res = HopRefused
	case strings.Contains(s.Error, "host key changed"):
		res = HopKeyChanged
	case strings.HasPrefix(s.Error, "First contact"):
		res = HopUnknown
	}
	out[failed].Result, out[failed].Detail = res, s.Error
	for i := failed + 1; i < len(out); i++ {
		out[i].Result, out[i].Via = HopNotTried, store.Pick(out[failed].Kind == "jump", out[failed].Label, "")
	}
	return out
}
