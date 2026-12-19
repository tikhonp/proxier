// Package routers keeps MikroTik routers equal to their routing list:
// adding and testing them, planning, sync/preview/drift/probe/removal jobs,
// unmanaged tags, pausing, and history.
package routers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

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

type routerRow struct {
	ID                int64   `db:"id"`
	OwnerID           int64   `db:"owner_id"`
	Name              string  `db:"name"`
	ListID            int64   `db:"list_id"`
	List              string  `db:"list"`
	State             string  `db:"state"`
	Host              string  `db:"host"`
	Port              int     `db:"port"`
	User              string  `db:"ssh_user"`
	JumpHost          string  `db:"jump_host"`
	JumpPort          int     `db:"jump_port"`
	JumpUser          string  `db:"jump_user"`
	Tailnet           bool    `db:"tailnet"`
	AddressList       string  `db:"address_list"`
	Forwarder         string  `db:"doh_forwarder"`
	Version           string  `db:"version"`
	Board             string  `db:"board"`
	ConnectedAt       db.Time `db:"connected_at"`
	LastSeenAt        db.Time `db:"last_seen_at"`
	LastSyncAt        db.Time `db:"last_sync_at"`
	LastSyncResult    string  `db:"last_sync_result"`
	LastSyncError     string  `db:"last_sync_error"`
	Failures          int     `db:"failures"`
	FailureNotified   bool    `db:"failure_notified"`
	Untagged          int     `db:"untagged"`
	InfraPins         int     `db:"infra_pins"`
	ReadAt            db.Time `db:"read_at"`
	Drift             db.CSV  `db:"drift"`
	DriftCheckedAt    db.Time `db:"drift_checked_at"`
	UnmanagedNotified db.CSV  `db:"unmanaged_notified"`
	AwaitingUntil     db.Time `db:"awaiting_until"`
	CreatedBy         string  `db:"created_by"`
	CreatedAt         db.Time `db:"created_at"`
}

type Router struct {
	ID, OwnerID, ListID                   int64
	Name, List, State                     string
	Conn                                  Connection
	Version, Board                        string
	ConnectedAt, LastSeenAt, LastSyncAt   time.Time
	LastResult, LastError                 string
	Failures, Untagged, InfraPins         int
	FailureNotified                       bool
	ReadAt, DriftCheckedAt, AwaitingUntil time.Time
	Drift                                 []string
	CreatedBy                             string
	CreatedAt                             time.Time
}

func (r Router) Awaiting() bool  { return r.State == StateAwaiting }
func (r Router) Connected() bool { return !r.ConnectedAt.IsZero() }

type Connection struct {
	Host     string         `json:"host"`
	Port     int            `json:"port"`
	User     string         `json:"user"`
	JumpHost string         `json:"jump_host"`
	JumpPort int            `json:"jump_port"`
	JumpUser string         `json:"jump_user"`
	Tailnet  bool           `json:"tailnet"`
	Names    routeros.Names `json:"names"`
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
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d, ImportTimeout: routeros.ImportTimeout}
}

func Subject(id int64) events.Subject { return events.IntSubject("router", id) }
func resourceKey(id int64) string     { return "router:" + strconv.FormatInt(id, 10) }

func getRouterRow(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (routerRow, error) {
	r, err := db.Get[routerRow](ctx, q, routerSelect+` WHERE r.id = ? AND ? IN (0, r.owner_id)`, id, scope)
	return store.NotFound(r, err, ErrNotFound)
}

func routerOf(r routerRow) Router {
	return Router{
		ID: r.ID, OwnerID: r.OwnerID, Name: r.Name, ListID: r.ListID, List: r.List, State: r.State, Conn: connOf(r),
		Version: r.Version, Board: r.Board, ConnectedAt: r.ConnectedAt.Time, LastSeenAt: r.LastSeenAt.Time,
		LastSyncAt: r.LastSyncAt.Time, LastResult: r.LastSyncResult, LastError: r.LastSyncError, Failures: r.Failures,
		FailureNotified: r.FailureNotified, Untagged: r.Untagged, InfraPins: r.InfraPins, ReadAt: r.ReadAt.Time,
		Drift: r.Drift, DriftCheckedAt: r.DriftCheckedAt.Time, AwaitingUntil: r.AwaitingUntil.Time,
		CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt.Time,
	}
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

func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, id int64, actor string, p map[string]any) error {
	return store.Record(ctx, tx, s.d.Events, s.d.Now, typ, Subject(id), actor, p)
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

func (s *Service) ByList(ctx context.Context, listID int64) ([]Router, error) {
	rows, err := db.Select[routerRow](ctx, s.d.DB.R, routerSelect+` WHERE r.list_id = ? ORDER BY r.name`, listID)
	return store.Map(rows, routerOf), err
}

func (s *Service) toChange(ctx context.Context, id int64, scope access.Scope) (Router, error) {
	r, err := s.Get(ctx, id, scope)
	if err == nil && !scope.Writes(r.OwnerID) {
		return r, access.Forbidden(access.Routing)
	}
	return r, err
}

func (s *Service) writeRouter(ctx context.Context, id int64, scope access.Scope, fn func(tx *sqlx.Tx, rt routerRow) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		rt, err := getRouterRow(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		if !scope.Writes(rt.OwnerID) {
			return access.Forbidden(access.Routing)
		}
		return fn(tx, rt)
	})
}

func validateRouter(ctx context.Context, q sqlx.QueryerContext, name string, except int64, c Connection) (string, Connection, store.FieldErrors, error) {
	name, c = strings.TrimSpace(name), c.Normalize()
	fe := c.Validate()
	if fe == nil {
		fe = store.FieldErrors{}
	}
	if name == "" || utf8.RuneCountInString(name) > MaxName {
		fe["name"] = "routers.err.name_length"
	} else if taken, err := store.Taken(ctx, q, "routing_routers", "name", name, except); err != nil {
		return name, c, nil, err
	} else if taken {
		fe["name"] = "routers.err.name_taken"
	}
	return name, c, fe, nil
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
		fe["list"] = "routers.err.list"
	} else if err != nil {
		return 0, c, err
	}
	if len(fe) > 0 {
		return 0, c, fe
	}
	id, err := db.Insert(ctx, tx, `INSERT INTO routing_routers (owner_id, name, list_id, state, host, port, ssh_user, jump_host, jump_port, jump_user, tailnet, address_list, doh_forwarder, version, board, connected_at, last_seen_at, awaiting_until, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.Member, name, l.ID, row.State, c.Host, c.Port, c.User, c.JumpHost, c.JumpPort, c.JumpUser, c.Tailnet,
		c.Names.List, c.Names.Forwarder, row.Version, row.Board, row.ConnectedAt, row.LastSeenAt, row.AwaitingUntil, by, s.now())
	if err != nil {
		return 0, c, err
	}
	return id, c, s.record(ctx, tx, "routing.router_added", id, actor, map[string]any{"list": l.Name, "host": c.Host, "by": by})
}

func (s *Service) Create(ctx context.Context, w access.Who, name string, listID int64, c Connection, testID int64, actor string) (int64, error) {
	norm := c.Normalize()
	var tested *Test
	if testID != 0 {
		if t, err := s.Test(ctx, testID, access.Owner(w.Member)); err == nil && t.RouterID == 0 && t.Conn == norm && (t.State == TestPassed || t.State == TestWarned) {
			tested = &t
		}
	}
	var id int64
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		row := routerRow{State: StateActive}
		if tested != nil {
			now := s.now()
			row.Version, row.Board, row.ConnectedAt, row.LastSeenAt = tested.Version, tested.Board, now, now
		}
		var err error
		if id, norm, err = s.insertRouterTx(ctx, tx, w, name, listID, false, c, row, actor, actor); err != nil || tested == nil {
			return err
		}
		if err := s.record(ctx, tx, "routing.router_connected", id, actor, map[string]any{"version": tested.Version, "board": tested.Board}); err != nil {
			return err
		}
		_, err = s.enqueueSync(ctx, tx, id, syncPayload{Trigger: TriggerInitial}, 0, actor)
		return err
	}); err != nil {
		return 0, err
	}
	if err := s.d.SSH.SetSubject(ctx, norm.Address(), RouterSubject(id)); err != nil && !errors.Is(err, sshx.ErrNotFound) {
		s.d.Log.Warn("routers: known host subject", "router", id, "error", err)
	}
	s.d.Jobs.Kick()
	return id, nil
}

func (s *Service) Register(ctx context.Context, w access.Who, r Registration, by string) (Registered, error) {
	var out Registered
	return out, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		out, err = s.RegisterTx(ctx, tx, w, r, by, by)
		return err
	})
}

func (s *Service) RegisterTx(ctx context.Context, tx *sqlx.Tx, w access.Who, r Registration, by, actor string) (Registered, error) {
	if !w.Grant.Can(access.Routing, access.LevelOwn) {
		return Registered{}, access.Forbidden(access.Routing)
	}
	id, c, err := s.insertRouterTx(ctx, tx, w, r.Name, r.ListID, true, r.Conn, routerRow{State: StateAwaiting, AwaitingUntil: db.At(s.d.Now().Add(AwaitingFor))}, by, actor)
	return Registered{ID: id, Names: c.Names}, err
}

func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, name string, c Connection, actor string) (bool, error) {
	changed := false
	return changed, s.writeRouter(ctx, id, scope, func(tx *sqlx.Tx, cur routerRow) error {
		name, c, fe, err := validateRouter(ctx, tx, name, id, c)
		if err != nil {
			return err
		}
		if len(fe) > 0 {
			return fe
		}
		old := connOf(cur)
		oldConn := old
		oldConn.Names = c.Names
		var changes []string
		if name != cur.Name {
			changes = append(changes, "name")
		}
		if oldConn != c {
			changes = append(changes, "connection")
		}
		if old.Names != c.Names {
			changes = append(changes, "names")
		}
		if len(changes) == 0 {
			return nil
		}
		changed = true
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET name = ?, host = ?, port = ?, ssh_user = ?, jump_host = ?, jump_port = ?, jump_user = ?, tailnet = ?, address_list = ?, doh_forwarder = ? WHERE id = ?`,
			name, c.Host, c.Port, c.User, c.JumpHost, c.JumpPort, c.JumpUser, c.Tailnet, c.Names.List, c.Names.Forwarder, cur.ID); err != nil {
			return err
		}
		p := map[string]any{"changes": strings.Join(changes, ", ")}
		if name != cur.Name {
			p["from"], p["to"] = cur.Name, name
		}
		if err := s.record(ctx, tx, "routing.router_updated", id, actor, p); err != nil || old.Names == c.Names {
			return err
		}
		return s.Marker().Mark(ctx, tx, markChange([]int64{id}, actor, name+" names changed"))
	})
}

func (s *Service) SetList(ctx context.Context, id int64, scope access.Scope, listID int64, actor string) error {
	return s.writeRouter(ctx, id, scope, func(tx *sqlx.Tx, cur routerRow) error {
		l, err := store.GetList(ctx, tx, listID, scope.Writable())
		if errors.Is(err, store.ErrNotFound) {
			return store.FieldErrors{"list": "routers.err.list"}
		}
		if err != nil || cur.ListID == listID {
			return err
		}
		if err := store.SetCol(ctx, tx, "routing_routers", "list_id", listID, id); err != nil {
			return err
		}
		if err := s.record(ctx, tx, "routing.router_updated", id, actor, map[string]any{"changes": "list", "from": cur.List, "to": l.Name}); err != nil {
			return err
		}
		return s.Marker().Mark(ctx, tx, markChange([]int64{id}, actor, cur.Name+" switched to "+l.Name))
	})
}

func (s *Service) cancelQueued(ctx context.Context, tx *sqlx.Tx, id int64, actor string, types ...string) error {
	for _, t := range types {
		if _, err := s.d.Jobs.CancelQueued(ctx, tx, t, Subject(id), actor); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) setPaused(ctx context.Context, id int64, scope access.Scope, pause bool, actor string) error {
	from, to, ev := StateActive, StatePaused, "routing.router_paused"
	if !pause {
		from, to, ev = StatePaused, StateActive, "routing.router_resumed"
	}
	kick := false
	err := s.writeRouter(ctx, id, scope, func(tx *sqlx.Tx, rt routerRow) error {
		if rt.State == to {
			return nil
		}
		if rt.State != from {
			return ErrState
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET state = ?, awaiting_until = NULL WHERE id = ?`, to, id); err != nil {
			return err
		}
		if pause {
			if err := s.cancelQueued(ctx, tx, id, actor, JobSync, JobPreview, JobDrift); err != nil {
				return err
			}
		}
		if err := s.record(ctx, tx, ev, id, actor, nil); err != nil || pause || rt.ConnectedAt.IsZero() {
			return err
		}
		kick = true
		_, err := s.enqueueSync(ctx, tx, id, syncPayload{Trigger: TriggerResume}, 0, actor)
		return err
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

func (s *Service) Remove(ctx context.Context, id int64, scope access.Scope, clean bool, actor string) (int64, error) {
	var jobID int64
	err := s.writeRouter(ctx, id, scope, func(tx *sqlx.Tx, rt routerRow) error {
		if err := s.cancelQueued(ctx, tx, id, actor, JobSync, JobPreview, JobDrift, JobProbe, JobTest, JobRemove); err != nil {
			return err
		}
		if !clean {
			if err := s.record(ctx, tx, "routing.router_removed", id, actor, map[string]any{"name": rt.Name, "cleaned": false}); err != nil {
				return err
			}
			return store.DeleteByID(ctx, tx, "routing_routers", id)
		}
		if rt.State == StateRemoving {
			return ErrState
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET state = ?, awaiting_until = NULL WHERE id = ?`, StateRemoving, id); err != nil {
			return err
		}
		e, err := s.d.Jobs.Enqueue(ctx, tx, jobs.Request{
			Type: JobRemove, Payload: syncPayload{RouterID: id, Manual: true}, ResourceKey: resourceKey(id), Subject: Subject(id), CreatedBy: actor,
		})
		jobID = e.ID
		return err
	})
	if err == nil && clean {
		s.d.Jobs.Kick()
	}
	return jobID, err
}

func (s *Service) stepDelete(ctx context.Context, r *jobs.Run) error {
	p, err := decodePayload[syncPayload](r)
	if err != nil {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		rt, err := getRouterRow(ctx, tx, p.RouterID, access.All)
		if errors.Is(err, ErrNotFound) || (err == nil && rt.State != StateRemoving) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.record(ctx, tx, "routing.router_removed", rt.ID, r.Info().Actor(), map[string]any{"name": rt.Name, "cleaned": true}); err != nil {
			return err
		}
		return store.DeleteByID(ctx, tx, "routing_routers", rt.ID)
	})
}

// ---- Connection, validation & diagnostics -----------------------------------

func JumpUserCommands(user, key string) string {
	return "sudo useradd --create-home --shell /usr/sbin/nologin --password '*' " + user + "\n" +
		"sudo mkdir -p -m 700 ~" + user + "/.ssh\n" +
		"echo 'restrict,port-forwarding " + strings.TrimSpace(key) + "' | sudo tee -a ~" + user + "/.ssh/authorized_keys >/dev/null\n" +
		"sudo chmod 600 ~" + user + "/.ssh/authorized_keys\n" +
		"sudo chown -R " + user + ": ~" + user + "/.ssh"
}

func validHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	if net.ParseIP(h) != nil {
		return true
	}
	for l := range strings.SplitSeq(strings.TrimSuffix(h, "."), ".") {
		if !labelRe.MatchString(l) {
			return false
		}
	}
	return true
}

func (c Connection) Normalize() Connection {
	c.Host, c.User = strings.TrimSpace(c.Host), strings.TrimSpace(c.User)
	c.JumpHost, c.JumpUser = strings.TrimSpace(c.JumpHost), strings.TrimSpace(c.JumpUser)
	c.Names.List, c.Names.Forwarder = strings.TrimSpace(c.Names.List), strings.TrimSpace(c.Names.Forwarder)
	if c.Port == 0 {
		c.Port = 22
	}
	if c.User == "" {
		c.User = DefaultUser
	}
	if c.JumpPort == 0 || c.JumpHost == "" {
		c.JumpPort = 22
	}
	if c.JumpHost == "" {
		c.JumpUser = ""
	}
	if c.Names.List == "" {
		c.Names.List = routeros.Defaults.List
	}
	if c.Names.Forwarder == "" {
		c.Names.Forwarder = routeros.Defaults.Forwarder
	}
	return c
}

func (c Connection) Validate() store.FieldErrors {
	fe := store.FieldErrors{}
	if !validHost(c.Host) {
		fe["host"] = "routers.err.host"
	}
	if c.Port < 1 || c.Port > 65535 {
		fe["port"] = "routers.err.port"
	}
	if !userRe.MatchString(c.User) {
		fe["user"] = "routers.err.user"
	}
	if c.JumpHost != "" {
		if !validHost(c.JumpHost) {
			fe["jump_host"] = "routers.err.host"
		}
		if c.JumpPort < 1 || c.JumpPort > 65535 {
			fe["jump_port"] = "routers.err.port"
		}
		if !userRe.MatchString(c.JumpUser) {
			fe["jump_user"] = "routers.err.jump_user"
		}
	}
	if !routeros.ValidName(c.Names.List) {
		fe["list_name"] = "routers.err.name"
	}
	if !routeros.ValidName(c.Names.Forwarder) {
		fe["forwarder"] = "routers.err.name"
	}
	if len(fe) == 0 {
		return nil
	}
	return fe
}

func (c Connection) Address() string {
	return sshx.NormalizeAddress(net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
}
func (c Connection) JumpAddress() string {
	if c.JumpHost == "" {
		return ""
	}
	return sshx.NormalizeAddress(net.JoinHostPort(c.JumpHost, strconv.Itoa(c.JumpPort)))
}
func RouterSubject(id int64) string {
	if id == 0 {
		return "router:new"
	}
	return resourceKey(id)
}
func JumpSubject(address string) string { return "jump:" + address }

func (c Connection) Target(routerID int64) sshx.Target {
	t := sshx.Target{
		Hop:     sshx.Hop{Address: c.Address(), User: c.User, Subject: RouterSubject(routerID)},
		Network: sshx.Direct, FirstContact: sshx.ConfirmFirstContact, JumpFirstContact: sshx.ConfirmFirstContact,
		NoGlobalRequests: true, // ADR 0010: RouterOS breaks on SSH global keepalives
	}
	if c.Tailnet {
		t.Network = sshx.Tailnet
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

func connOf(r routerRow) Connection {
	return Connection{
		Host: r.Host, Port: r.Port, User: r.User, JumpHost: r.JumpHost, JumpPort: r.JumpPort, JumpUser: r.JumpUser,
		Tailnet: r.Tailnet, Names: routeros.Names{List: r.AddressList, Forwarder: r.Forwarder},
	}
}

func ProblemOf(c Connection, err error) Problem {
	jump, addr := false, c.Address()
	if he, ok := errors.AsType[*sshx.HopError](err); ok {
		jump, addr = he.Jump, he.Address
	}
	hop, who, whose := "router", "the router "+addr, "The router's"
	if jump {
		hop, who, whose = "jump", "the jump host "+addr, "The jump host's"
	}
	if unknown, ok := errors.AsType[*sshx.UnknownHostError](err); ok {
		return Problem{Hop: hop, Text: fmt.Sprintf("First contact with %s: confirm its fingerprint with Test connection.", unknown.Address)}
	}
	if _, ok := errors.AsType[*sshx.HostKeyChangedError](err); ok {
		return Problem{Hop: hop, Text: whose + " host key changed: accept the new key in Settings → SSH."}
	}
	switch {
	case errors.Is(err, tailnet.ErrOff):
		return Problem{Hop: "tailnet", Text: "The tailnet is off (no PROXIER_TS_AUTHKEY)."}
	case errors.Is(err, sshx.ErrAuth):
		host, _, _ := net.SplitHostPort(addr)
		if jump {
			return Problem{Hop: hop, Text: fmt.Sprintf("The jump host %s refused Proxier's key: add it to authorized_keys there.", host)}
		}
		return Problem{Hop: hop, Text: fmt.Sprintf("The router %s refused Proxier's key: install it on the router.", host)}
	case errors.Is(err, sshx.ErrNoIdentity):
		return Problem{Hop: hop, Text: "Proxier has no SSH key yet."}
	}
	return Problem{Hop: hop, Text: fmt.Sprintf("Proxier can't reach %s: %s.", who, reason(err))}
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

func Hops(r Router, s Sync, node tailnet.Status) []Hop {
	var out []Hop
	if r.Conn.Tailnet {
		name, res := node.Name, HopUp
		if name == "" {
			name = "proxier"
		}
		if node.State != tailnet.Running {
			res = HopOff
		}
		out = append(out, Hop{Kind: "tailnet", Label: name, Result: res})
	}
	if r.Conn.JumpHost != "" {
		out = append(out, Hop{Kind: "jump", Label: r.Conn.JumpHost, Result: HopUp})
	}
	out = append(out, Hop{Kind: "router", Label: r.Conn.Host, Result: HopUp})
	failed := len(out) - 1
	for i := range out {
		if out[i].Kind == s.Hop || (s.Hop == "" && out[i].Kind == "router") {
			failed = i
			break
		}
	}
	out[failed].Result, out[failed].Detail = hopResult(s), s.Error
	for i := failed + 1; i < len(out); i++ {
		out[i].Result = HopNotTried
		if out[failed].Kind == "jump" {
			out[i].Via = out[failed].Label
		}
	}
	return out
}

func hopResult(s Sync) string {
	switch {
	case s.Hop == "tailnet":
		return HopOff
	case strings.Contains(s.Error, "refused Proxier's key"):
		return HopRefused
	case strings.Contains(s.Error, "host key changed"):
		return HopKeyChanged
	case strings.HasPrefix(s.Error, "First contact"):
		return HopUnknown
	}
	return HopOffline
}
