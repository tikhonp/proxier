// Package store holds SQL statements for the servers module.
package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	AccessPassword         = "password"
	AccessKey              = "key"
	SetupFull              = "full"
	SetupMinimal           = "minimal"
	MaxNotes               = 10000
	PreviousUnknown        = "unknown"
	PreviousWorks          = "works"
	PreviousFails          = "fails"
	HomeOnline             = "online"
	HomeForeignUnreachable = "foreign-unreachable"
	HomeOffline            = "offline"

	serverSelect = `SELECT s.id, s.country, s.number, s.name, s.ip, s.ssh_ip, s.ssh_port, s.access_mode, s.ssh_user, s.setup,
	s.management_hostname, s.proxy_hostname, s.state, s.template_id, s.template_version, s.params, s.params_secret, s.notes,
	s.provision_job_id, s.retire_job_id, COALESCE(s.failed_step, '') AS failed_step, COALESCE(s.failed_error, '') AS failed_error,
	COALESCE(s.health, '') AS health, s.health_since, s.health_reason, s.created_at, s.activated_at, s.retired_at,
	s.ip_changed_at, s.manual_dns, t.name AS template_name FROM servers_servers s JOIN servers_templates t ON t.id = s.template_id`
	addressSelect    = `SELECT id, server_id, position, ip, hostname, created_at FROM servers_addresses`
	previousSelect   = `SELECT id, server_id, ip, since, state, state_since, candidate, candidate_count FROM servers_previous_ips`
	prevResSelect    = `SELECT id, previous_ip_id, at, ok, class, inconclusive, detail FROM servers_previous_ip_results`
	deploymentSelect = `SELECT id, server_id, kind, template_version, params, params_secret, job_id, state, uploaded, files_changed, started_at, finished_at, COALESCE(error, '') AS error FROM servers_deployments`
	rolloutSelect    = `SELECT id, template_id, to_version, state, created_at, created_by, finished_at FROM servers_rollouts`
	itemSelect       = `SELECT rollout_id, position, server_id, from_version, params, params_secret, state, job_id, COALESCE(error, '') AS error FROM servers_rollout_items`
	healthSelect     = `SELECT id, state, COALESCE(health, '') AS health, retire_job_id IS NOT NULL AS retiring, health_since, health_reason, health_detail, candidate, candidate_count, counted_proxy_at, checks_paused_until, reminded_at, cert_warned, disk_warned, ip_changed_at FROM servers_servers`
	resultColumns    = `id, server_id, kind, endpoint_key, vantage, at, ok, class, inconclusive, detail`
	sampleColumns    = `server_id, at, load1, cpu_pct, mem_used, mem_total, disk_used, disk_total, rx_bytes, tx_bytes, cpu_busy, cpu_total, rx_counter, tx_counter, uptime, containers`
	hourlyColumns    = `server_id, hour, samples, load1, cpu_pct, mem_used, mem_total, disk_used, disk_total, rx_bytes, tx_bytes`
)

var (
	ErrNotFound   = db.ErrNotFound
	ErrIPInUse    = errors.New("another server has this IP")
	PausedForever = db.At(time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC))
)

type (
	qr          = sqlx.QueryerContext
	ex          = sqlx.ExtContext
	FieldErrors = db.FieldErrors
	Store       struct {
		DB     *db.DB
		Events *events.Catalog
	}
	Template struct {
		ID                      int64
		Slug, Name, Description string
		DefaultVersion          int     `db:"default_version"`
		ArchivedAt              db.Time `db:"archived_at"`
		CreatedAt               db.Time `db:"created_at"`
	}
	ServerRef struct {
		ID   int64
		Name string
	}
	Server struct {
		ID                                                     int64
		Number                                                 int
		Country, Name, IP, Setup, State, Params, Notes, Health string
		SSHIP                                                  string        `db:"ssh_ip"`
		SSHPort                                                int           `db:"ssh_port"`
		AccessMode                                             string        `db:"access_mode"`
		SSHUser                                                string        `db:"ssh_user"`
		ManagementHostname                                     string        `db:"management_hostname"`
		ProxyHostname                                          string        `db:"proxy_hostname"`
		TemplateID                                             int64         `db:"template_id"`
		TemplateVersion                                        int           `db:"template_version"`
		ParamsSecret                                           []byte        `db:"params_secret"`
		ProvisionJobID                                         sql.NullInt64 `db:"provision_job_id"`
		RetireJobID                                            sql.NullInt64 `db:"retire_job_id"`
		FailedStep                                             string        `db:"failed_step"`
		FailedError                                            string        `db:"failed_error"`
		HealthSince                                            db.Time       `db:"health_since"`
		HealthReason                                           string        `db:"health_reason"`
		CreatedAt                                              db.Time       `db:"created_at"`
		ActivatedAt                                            db.Time       `db:"activated_at"`
		RetiredAt                                              db.Time       `db:"retired_at"`
		IPChangedAt                                            db.Time       `db:"ip_changed_at"`
		ManualDNS                                              bool          `db:"manual_dns"`
		TemplateName                                           string        `db:"template_name"`
	}
	NewServer struct {
		Country, Name, IP, SSHIP, AccessMode, SSHUser, Setup string
		ManagementHostname, ProxyHostname, Params, Notes     string
		Number, SSHPort, TemplateVersion                     int
		TemplateID                                           int64
		ManualDNS                                            bool
	}
	GeneratedValue struct {
		Key            string
		Value, Pending []byte
		CreatedAt      db.Time `db:"created_at"`
		RotatedAt      db.Time `db:"rotated_at"`
	}
	EndpointRow struct {
		ServerID        int64 `db:"server_id"`
		Key, Type, Host string
		Port            int
		Secret          []byte
		DisplayName     string `db:"display_name"`
		Position        int
		UpdatedAt       db.Time `db:"updated_at"`
	}
	DNSRecord struct {
		ID                                  int64
		ServerID                            int64 `db:"server_id"`
		Provider, Zone, Name, Type, Content string
		ZoneID                              string  `db:"zone_id"`
		RecordID                            string  `db:"record_id"`
		CreatedAt                           db.Time `db:"created_at"`
		DeletedAt                           db.Time `db:"deleted_at"`
		Kept                                sql.NullString
	}
	Address struct {
		ID           int64
		ServerID     int64 `db:"server_id"`
		Position     int
		IP, Hostname string
		CreatedAt    db.Time `db:"created_at"`
	}
	PreviousIP struct {
		ID             int64
		ServerID       int64 `db:"server_id"`
		IP, State      string
		Since          db.Time
		StateSince     db.Time `db:"state_since"`
		Candidate      sql.NullString
		CandidateCount int `db:"candidate_count"`
	}
	IPHolder struct {
		ServerID int64 `db:"id"`
		Name     string
		Previous bool
	}
	PreviousResult struct {
		ID               int64
		PreviousID       int64 `db:"previous_ip_id"`
		At               db.Time
		OK, Inconclusive bool
		Class, Detail    string
	}
	Deployment struct {
		ID                         int64
		ServerID                   int64 `db:"server_id"`
		Kind, Params, State, Error string
		TemplateVersion            int           `db:"template_version"`
		ParamsSecret               []byte        `db:"params_secret"`
		JobID                      sql.NullInt64 `db:"job_id"`
		Uploaded                   bool
		FilesChanged               int     `db:"files_changed"`
		StartedAt                  db.Time `db:"started_at"`
		FinishedAt                 db.Time `db:"finished_at"`
	}
	DeployedFile struct {
		DeploymentID int64 `db:"deployment_id"`
		Path, SHA256 string
		Mode         int
		Content      []byte
	}
	Rollout struct {
		ID         int64
		TemplateID int64 `db:"template_id"`
		ToVersion  int   `db:"to_version"`
		State      string
		CreatedAt  db.Time `db:"created_at"`
		CreatedBy  string  `db:"created_by"`
		FinishedAt db.Time `db:"finished_at"`
	}
	RolloutItem struct {
		RolloutID            int64 `db:"rollout_id"`
		Position             int
		ServerID             int64 `db:"server_id"`
		FromVersion          int   `db:"from_version"`
		Params, State, Error string
		ParamsSecret         []byte        `db:"params_secret"`
		JobID                sql.NullInt64 `db:"job_id"`
	}
	Health struct {
		ServerID       int64 `db:"id"`
		State, Health  string
		Retiring       bool
		Since          db.Time `db:"health_since"`
		Reason         string  `db:"health_reason"`
		Detail         string  `db:"health_detail"`
		Candidate      sql.NullString
		CandidateCount int     `db:"candidate_count"`
		CountedProxyAt db.Time `db:"counted_proxy_at"`
		PausedUntil    db.Time `db:"checks_paused_until"`
		RemindedAt     db.Time `db:"reminded_at"`
		CertWarned     bool    `db:"cert_warned"`
		DiskWarned     bool    `db:"disk_warned"`
		IPChangedAt    db.Time `db:"ip_changed_at"`
	}
	CheckResult struct {
		ID                           int64
		ServerID                     int64  `db:"server_id"`
		EndpointKey                  string `db:"endpoint_key"`
		Kind, Vantage, Class, Detail string
		At                           db.Time
		OK, Inconclusive             bool
	}
	Reference struct {
		At             db.Time
		Result, Detail string
	}
	CheckhostNode struct {
		Name, Country, City string
		RefreshedAt         db.Time `db:"refreshed_at"`
	}
	Sample struct {
		ServerID      int64 `db:"server_id"`
		At            db.Time
		Load1, Uptime float64
		CPUPct        sql.NullFloat64 `db:"cpu_pct"`
		MemUsed       int64           `db:"mem_used"`
		MemTotal      int64           `db:"mem_total"`
		DiskUsed      int64           `db:"disk_used"`
		DiskTotal     int64           `db:"disk_total"`
		RXBytes       sql.NullInt64   `db:"rx_bytes"`
		TXBytes       sql.NullInt64   `db:"tx_bytes"`
		CPUBusy       int64           `db:"cpu_busy"`
		CPUTotal      int64           `db:"cpu_total"`
		RXCounter     int64           `db:"rx_counter"`
		TXCounter     int64           `db:"tx_counter"`
		Containers    string
	}
	Hourly struct {
		ServerID  int64 `db:"server_id"`
		Hour      db.Time
		Samples   int
		Load1     float64
		CPUPct    sql.NullFloat64 `db:"cpu_pct"`
		MemUsed   int64           `db:"mem_used"`
		MemTotal  int64           `db:"mem_total"`
		DiskUsed  int64           `db:"disk_used"`
		DiskTotal int64           `db:"disk_total"`
		RXBytes   int64           `db:"rx_bytes"`
		TXBytes   int64           `db:"tx_bytes"`
	}
	Traffic  struct{ RX, TX int64 }
	AIResult struct {
		ID                                             int64
		ServerID                                       int64  `db:"server_id"`
		EndpointKey                                    string `db:"endpoint_key"`
		Generation, Service, IP, Error, Country, Flags string
		Family                                         int
		Reachable                                      bool
		HTTPStatus                                     int      `db:"http_status"`
		AttemptedAt                                    db.Time  `db:"attempted_at"`
		ObservedAt                                     db.Time  `db:"observed_at"`
		LookupAt                                       db.Time  `db:"lookup_at"`
		RawScore                                       *float64 `db:"raw_score"`
	}
	AICache struct {
		IP, Reputation string
		FetchedAt      db.Time `db:"fetched_at"`
	}
)

func New(d *db.DB, ev *events.Catalog) *Store { return &Store{DB: d, Events: ev} }
func (s Server) Prefix() string               { return strings.TrimSuffix(s.Name, "-"+strconv.Itoa(s.Number)) }
func (s Server) Retiring() bool               { return s.RetireJobID.Valid && s.State != "retired" }
func (s Server) KeyAccess() bool              { return s.AccessMode == AccessKey }
func (s Server) MinimalSetup() bool           { return s.Setup == SetupMinimal }
func (s Server) LoginUser() string            { return cmp.Or(s.SSHUser, "proxier") }
func (s Server) NeedsSudo() bool              { return s.LoginUser() != "root" }
func (s Server) ConnectIP() string            { return cmp.Or(s.SSHIP, s.IP) }
func ServerSubject(id int64) events.Subject   { return events.IntSubject("server", id) }
func ParseParams(raw string) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal([]byte(raw), &m)
	return m
}
func optVal[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}
func replaceRows[T any](ctx context.Context, tx ex, del string, delArgs []any, rows []T, ins func(T) error) error {
	if err := db.Exec(ctx, tx, del, delArgs...); err != nil {
		return err
	}
	for _, r := range rows {
		if err := ins(r); err != nil {
			return err
		}
	}
	return nil
}

// --- templates & servers

func GetTemplate(ctx context.Context, q qr, id int64) (Template, error) {
	return db.Get[Template](ctx, q, `SELECT id, slug, name, description, COALESCE(default_version, 0) AS default_version, archived_at, created_at FROM servers_templates WHERE id = ?`, id)
}
func ActiveServersOf(ctx context.Context, q qr, templateID int64) ([]ServerRef, error) {
	return db.Select[ServerRef](ctx, q, `SELECT id, name FROM servers_servers WHERE state = 'active' AND template_id = ? ORDER BY name`, templateID)
}
func ServerOfTemplateByName(ctx context.Context, q qr, templateID int64, name string) (ServerRef, error) {
	return db.Get[ServerRef](ctx, q, `SELECT id, name FROM servers_servers WHERE template_id = ? AND name = ? AND state = 'active' AND retire_job_id IS NULL`, templateID, name)
}
func GetServer(ctx context.Context, q qr, id int64) (Server, error) {
	return db.Get[Server](ctx, q, serverSelect+` WHERE s.id = ?`, id)
}
func ListServers(ctx context.Context, q qr) ([]Server, error) {
	return db.Select[Server](ctx, q, serverSelect+` ORDER BY s.id DESC`)
}
func NextNumber(ctx context.Context, q qr, prefix string) (int, error) {
	return db.Count(ctx, q, `SELECT COALESCE(max(number), 0) + 1 FROM servers_servers WHERE name = ? || '-' || number`, prefix)
}
func InsertServer(ctx context.Context, tx ex, n NewServer, at db.Time, sealParams func(id int64) []byte) (int64, error) {
	id, err := db.Insert(ctx, tx, `INSERT INTO servers_servers (country, number, name, ip, ssh_ip, ssh_port, access_mode, ssh_user, setup,
		management_hostname, proxy_hostname, state, template_id, template_version, params, notes, manual_dns, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'provisioning', ?, ?, ?, ?, ?, ?)`,
		n.Country, n.Number, n.Name, n.IP, n.SSHIP, n.SSHPort, cmp.Or(n.AccessMode, AccessPassword), cmp.Or(n.SSHUser, "proxier"), cmp.Or(n.Setup, SetupFull),
		n.ManagementHostname, n.ProxyHostname, n.TemplateID, n.TemplateVersion, n.Params, n.Notes, n.ManualDNS, at)
	if db.Unique(err, "servers_servers.ip") {
		return 0, ErrIPInUse
	}
	if err == nil && sealParams != nil {
		if blob := sealParams(id); blob != nil {
			err = db.Exec(ctx, tx, `UPDATE servers_servers SET params_secret = ? WHERE id = ?`, blob, id)
		}
	}
	return id, err
}
func SetProvisionJob(ctx context.Context, tx ex, id, jobID int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET provision_job_id = ? WHERE id = ?`, jobID, id)
}
func MarkFailed(ctx context.Context, tx ex, id int64, step, errText string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET state = 'failed', failed_step = ?, failed_error = ? WHERE id = ? AND state = 'provisioning'`, step, errText, id)
}
func MarkProvisioning(ctx context.Context, tx ex, id, jobID int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET state = 'provisioning', failed_step = NULL, failed_error = NULL, provision_job_id = ? WHERE id = ? AND state = 'failed'`, jobID, id)
}
func MarkActive(ctx context.Context, tx ex, id int64, version int, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET state = 'active', health = 'unknown', health_since = ?, health_reason = '', activated_at = ?, template_version = ?, failed_step = NULL, failed_error = NULL WHERE id = ? AND state IN ('provisioning', 'failed')`, at, at, version, id)
}
func SetRetireJob(ctx context.Context, tx ex, id, jobID int64) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_servers SET retire_job_id = ? WHERE id = ? AND state <> 'retired' AND retire_job_id IS NULL`, jobID, id)
}
func RetryRetireJob(ctx context.Context, tx ex, id, oldJobID, jobID int64) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_servers SET retire_job_id = ? WHERE id = ? AND state <> 'retired' AND retire_job_id = ?`, jobID, id, oldJobID)
}
func (s *Store) SetServerNotes(ctx context.Context, id int64, notes, actor string) error {
	if utf8.RuneCountInString(notes) > MaxNotes {
		return FieldErrors{"notes": "servers.err.notes_long"}
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := GetServer(ctx, tx, id); err != nil {
			return err
		}
		if changed, err := db.ExecChanged(ctx, tx, `UPDATE servers_servers SET notes = ? WHERE id = ? AND notes <> ?`, notes, id, notes); err != nil || !changed {
			return err
		}
		_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.notes_changed", Subject: ServerSubject(id), Actor: actor})
		return err
	})
}
func MarkRetired(ctx context.Context, tx ex, id int64, at db.Time) (bool, error) {
	changed, err := db.ExecChanged(ctx, tx, `UPDATE servers_servers SET state = 'retired', retired_at = ?, health = NULL, health_since = NULL, health_reason = '', health_detail = '{}',
		candidate = NULL, candidate_count = 0, counted_proxy_at = NULL, checks_paused_until = NULL, reminded_at = NULL, cert_warned = 0, disk_warned = 0
		WHERE id = ? AND state <> 'retired'`, at, id)
	if err != nil || !changed {
		return changed, err
	}
	for _, tbl := range []string{"servers_generated_values", "servers_endpoints", "servers_previous_ips"} {
		if err := db.Exec(ctx, tx, `DELETE FROM `+tbl+` WHERE server_id = ?`, id); err != nil {
			return false, err
		}
	}
	return true, nil
}

// --- generated values, endpoints & DNS

func GeneratedValues(ctx context.Context, q qr, id int64) ([]GeneratedValue, error) {
	return db.Select[GeneratedValue](ctx, q, `SELECT key, value, pending, created_at, rotated_at FROM servers_generated_values WHERE server_id = ? ORDER BY key`, id)
}
func PutGenerated(ctx context.Context, tx ex, id int64, key string, sealed []byte, at db.Time) error {
	return db.Exec(ctx, tx, `INSERT OR IGNORE INTO servers_generated_values (server_id, key, value, created_at) VALUES (?, ?, ?, ?)`, id, key, sealed, at)
}
func SetPending(ctx context.Context, tx ex, id int64, key string, sealed []byte) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_generated_values SET pending = ? WHERE server_id = ? AND key = ? AND pending IS NULL`, sealed, id, key)
}
func ClearPending(ctx context.Context, tx ex, id int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_generated_values SET pending = NULL WHERE server_id = ? AND pending IS NOT NULL`, id)
}
func CommitPending(ctx context.Context, tx ex, id int64, at db.Time) ([]string, error) {
	keys, err := db.Select[string](ctx, tx, `SELECT key FROM servers_generated_values WHERE server_id = ? AND pending IS NOT NULL ORDER BY key`, id)
	if err != nil {
		return nil, err
	}
	return keys, db.Exec(ctx, tx, `UPDATE servers_generated_values SET value = pending, pending = NULL, rotated_at = ? WHERE server_id = ? AND pending IS NOT NULL`, at, id)
}
func Endpoints(ctx context.Context, q qr, id int64) ([]EndpointRow, error) {
	return db.Select[EndpointRow](ctx, q, `SELECT server_id, key, type, host, port, secret, display_name, position, updated_at FROM servers_endpoints WHERE server_id = ? ORDER BY position`, id)
}
func ReplaceEndpoints(ctx context.Context, tx ex, id int64, rows []EndpointRow, at db.Time) error {
	return replaceRows(ctx, tx, `DELETE FROM servers_endpoints WHERE server_id = ?`, []any{id}, rows, func(r EndpointRow) error {
		return db.Exec(ctx, tx, `INSERT INTO servers_endpoints (server_id, key, type, host, port, secret, display_name, position, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, r.Key, r.Type, r.Host, r.Port, r.Secret, r.DisplayName, r.Position, at)
	})
}
func DNSRecords(ctx context.Context, q qr, id int64) ([]DNSRecord, error) {
	return db.Select[DNSRecord](ctx, q, `SELECT id, server_id, provider, zone_id, zone, name, type, content, record_id, created_at, deleted_at, kept FROM servers_dns_records WHERE server_id = ? AND deleted_at IS NULL ORDER BY id`, id)
}
func UpsertDNSRecord(ctx context.Context, tx ex, r DNSRecord, at db.Time) error {
	if changed, err := db.ExecChanged(ctx, tx, `UPDATE servers_dns_records SET provider = ?, zone_id = ?, zone = ?, content = ?, record_id = ? WHERE server_id = ? AND name = ? AND type = ? AND deleted_at IS NULL`,
		r.Provider, r.ZoneID, r.Zone, r.Content, r.RecordID, r.ServerID, r.Name, r.Type); err != nil || changed {
		return err
	}
	return db.Exec(ctx, tx, `INSERT INTO servers_dns_records (server_id, provider, zone_id, zone, name, type, content, record_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ServerID, r.Provider, r.ZoneID, r.Zone, r.Name, r.Type, r.Content, r.RecordID, at)
}
func MarkDNSDeleted(ctx context.Context, tx ex, id int64, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_dns_records SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`, at, id)
}
func MarkDNSKept(ctx context.Context, tx ex, id int64, reason string) error {
	return db.Exec(ctx, tx, `UPDATE servers_dns_records SET kept = ? WHERE id = ? AND deleted_at IS NULL`, reason, id)
}

// --- addresses & previous IPs

func ServerAddresses(ctx context.Context, q qr, id int64) ([]Address, error) {
	return db.Select[Address](ctx, q, addressSelect+` WHERE server_id = ? ORDER BY position`, id)
}
func GetAddress(ctx context.Context, q qr, serverID, id int64) (Address, error) {
	return db.Get[Address](ctx, q, addressSelect+` WHERE server_id = ? AND id = ?`, serverID, id)
}
func InsertAddress(ctx context.Context, tx ex, id int64, ip, host string, at db.Time) (int64, error) {
	return db.Insert(ctx, tx, `INSERT INTO servers_addresses (server_id, position, ip, hostname, created_at) VALUES (?, (SELECT COALESCE(MAX(position), 1) + 1 FROM servers_addresses WHERE server_id = ?), ?, ?, ?)`, id, id, ip, host, at)
}
func DeleteAddress(ctx context.Context, tx ex, serverID, id int64) (bool, error) {
	return db.ExecChanged(ctx, tx, `DELETE FROM servers_addresses WHERE server_id = ? AND id = ?`, serverID, id)
}
func addressHolderBy(ctx context.Context, q qr, col, val string) (string, bool, error) {
	return db.GetOpt[string](ctx, q, `SELECT s.name FROM servers_addresses a JOIN servers_servers s ON s.id = a.server_id WHERE a.`+col+` = ? AND s.state <> 'retired' LIMIT 1`, val)
}
func AddressHolder(ctx context.Context, q qr, ip string) (string, bool, error) {
	return addressHolderBy(ctx, q, "ip", ip)
}
func AddressHostnameHolder(ctx context.Context, q qr, host string) (string, bool, error) {
	return addressHolderBy(ctx, q, "hostname", host)
}
func PreviousIPs(ctx context.Context, q qr, id int64) ([]PreviousIP, error) {
	return db.Select[PreviousIP](ctx, q, previousSelect+` WHERE server_id = ? ORDER BY since DESC, id DESC`, id)
}
func GetPreviousIP(ctx context.Context, q qr, serverID, id int64) (PreviousIP, error) {
	return db.Get[PreviousIP](ctx, q, previousSelect+` WHERE server_id = ? AND id = ?`, serverID, id)
}
func ServersWithPreviousIPs(ctx context.Context, q qr) ([]int64, error) {
	return db.Select[int64](ctx, q, `SELECT id FROM servers_servers s WHERE state = 'active' AND retire_job_id IS NULL AND checks_paused_until IS NULL AND EXISTS (SELECT 1 FROM servers_previous_ips p WHERE p.server_id = s.id) ORDER BY id`)
}
func HolderOfIP(ctx context.Context, q qr, ip string) (IPHolder, bool, error) {
	return db.GetOpt[IPHolder](ctx, q, `SELECT id, name, 0 AS previous FROM servers_servers WHERE ip = ?1 AND state <> 'retired' UNION ALL SELECT s.id, s.name, 1 FROM servers_previous_ips p JOIN servers_servers s ON s.id = p.server_id WHERE p.ip = ?1 AND s.state <> 'retired' UNION ALL SELECT s.id, s.name, 0 FROM servers_addresses a JOIN servers_servers s ON s.id = a.server_id WHERE a.ip = ?1 AND s.state <> 'retired' LIMIT 1`, ip)
}
func HolderOfHostname(ctx context.Context, q qr, host string) (string, bool, error) {
	return db.GetOpt[string](ctx, q, `SELECT name FROM servers_servers WHERE (management_hostname = ?1 OR proxy_hostname = ?1) AND state <> 'retired' OR EXISTS (SELECT 1 FROM servers_addresses a WHERE a.server_id = servers_servers.id AND a.hostname = ?1 AND servers_servers.state <> 'retired') LIMIT 1`, host)
}
func SetServerIP(ctx context.Context, tx ex, id int64, ip string, at db.Time) error {
	changed, err := db.ExecChanged(ctx, tx, `UPDATE servers_servers SET ip = ?, ip_changed_at = ?, candidate = NULL, candidate_count = 0, counted_proxy_at = NULL WHERE id = ? AND state = 'active'`, ip, at, id)
	if db.Unique(err, "servers_servers.ip") {
		return ErrIPInUse
	}
	if err == nil && !changed {
		return ErrNotFound
	}
	return err
}
func AddPreviousIP(ctx context.Context, tx ex, id int64, ip string, at db.Time) error {
	err := db.Exec(ctx, tx, `INSERT INTO servers_previous_ips (server_id, ip, since, state, state_since) VALUES (?, ?, ?, 'unknown', ?)`, id, ip, at, at)
	if db.Unique(err, "servers_previous_ips.ip") {
		return ErrIPInUse
	}
	return err
}
func DeletePreviousIP(ctx context.Context, tx ex, id int64, ip string) (bool, error) {
	return db.ExecChanged(ctx, tx, `DELETE FROM servers_previous_ips WHERE server_id = ? AND ip = ?`, id, ip)
}
func SetPreviousState(ctx context.Context, tx ex, id int64, state string, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_previous_ips SET state = ?, state_since = ?, candidate = NULL, candidate_count = 0 WHERE id = ?`, state, at, id)
}
func SetPreviousCandidate(ctx context.Context, tx ex, id int64, cand string, count int) error {
	return db.Exec(ctx, tx, `UPDATE servers_previous_ips SET candidate = NULLIF(?, ''), candidate_count = ? WHERE id = ?`, cand, count, id)
}
func InsertPreviousResult(ctx context.Context, tx ex, r PreviousResult) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_previous_ip_results (previous_ip_id, at, ok, class, inconclusive, detail) VALUES (?, ?, ?, ?, ?, ?)`, r.PreviousID, r.At, r.OK, r.Class, r.Inconclusive, cmp.Or(r.Detail, "{}"))
}
func PreviousResultsSince(ctx context.Context, q qr, id int64, since db.Time) ([]PreviousResult, error) {
	return db.Select[PreviousResult](ctx, q, prevResSelect+` WHERE previous_ip_id = ? AND at >= ? ORDER BY at, id`, id, since)
}
func LatestPreviousResult(ctx context.Context, q qr, id int64) (PreviousResult, bool, error) {
	return db.GetOpt[PreviousResult](ctx, q, prevResSelect+` WHERE previous_ip_id = ? ORDER BY at DESC, id DESC LIMIT 1`, id)
}

// --- deployments & rollouts

func InsertDeployment(ctx context.Context, tx ex, d Deployment, at db.Time) (int64, error) {
	return db.Insert(ctx, tx, `INSERT INTO servers_deployments (server_id, kind, template_version, params, job_id, state, uploaded, files_changed, started_at) VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?)`,
		d.ServerID, d.Kind, d.TemplateVersion, d.Params, d.JobID, d.Uploaded, d.FilesChanged, at)
}
func GetDeployment(ctx context.Context, q qr, id int64) (Deployment, error) {
	return db.Get[Deployment](ctx, q, deploymentSelect+` WHERE id = ?`, id)
}
func Deployments(ctx context.Context, q qr, id int64) ([]Deployment, error) {
	return db.Select[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? ORDER BY id DESC`, id)
}
func LatestDeployment(ctx context.Context, q qr, id int64) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? ORDER BY id DESC LIMIT 1`, id)
}
func RunningDeployment(ctx context.Context, q qr, id int64, kind string) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND kind = ? AND state = 'running' ORDER BY id DESC LIMIT 1`, id, kind)
}
func FailedDeployment(ctx context.Context, q qr, id int64, kind string) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND kind = ? AND state = 'failed' ORDER BY id DESC LIMIT 1`, id, kind)
}
func CurrentDeployment(ctx context.Context, q qr, id int64) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND state = 'succeeded' AND uploaded = 1 ORDER BY id DESC LIMIT 1`, id)
}
func PreviousUploading(ctx context.Context, q qr, serverID, id int64) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND id < ? AND state = 'succeeded' AND uploaded = 1 ORDER BY id DESC LIMIT 1`, serverID, id)
}
func UploadedAfter(ctx context.Context, q qr, serverID, id int64) ([]Deployment, error) {
	return db.Select[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND id > ? AND uploaded = 1 AND kind <> 'restore' ORDER BY id`, serverID, id)
}
func HasUploadedDeployment(ctx context.Context, q qr, id int64) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM servers_deployments WHERE server_id = ? AND uploaded = 1`, id)
}
func SetDeploymentUploaded(ctx context.Context, tx ex, id int64, n int) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET uploaded = 1, files_changed = ? WHERE id = ?`, n, id)
}
func SetDeploymentParamsSecret(ctx context.Context, tx ex, id int64, blob []byte) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET params_secret = ? WHERE id = ?`, blob, id)
}
func FinishDeployment(ctx context.Context, tx ex, id int64, state, errText string, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = ?, finished_at = ?, error = NULLIF(?, '') WHERE id = ? AND state = 'running'`, state, at, errText, id)
}
func FailRunningDeployments(ctx context.Context, tx ex, jobID int64, errText string, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = 'failed', finished_at = ?, error = ? WHERE job_id = ? AND state = 'running'`, at, errText, jobID)
}
func ReopenDeployment(ctx context.Context, tx ex, serverID, jobID int64, kind string) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = 'running', job_id = ?, error = NULL, finished_at = NULL WHERE id = (SELECT id FROM servers_deployments WHERE server_id = ? AND kind = ? AND state = 'failed' ORDER BY id DESC LIMIT 1)`, jobID, serverID, kind)
}
func ReopenDeploymentByID(ctx context.Context, tx ex, id, jobID int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = 'running', job_id = ?, error = NULL, finished_at = NULL WHERE id = ? AND state = 'failed'`, jobID, id)
}
func SetServerParams(ctx context.Context, tx ex, id int64, ver int, params string, secret []byte) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET template_version = ?, params = ?, params_secret = ? WHERE id = ? AND state = 'active'`, ver, params, secret, id)
}
func DeployedFiles(ctx context.Context, q qr, id int64) ([]DeployedFile, error) {
	return db.Select[DeployedFile](ctx, q, `SELECT deployment_id, path, mode, sha256, content FROM servers_deployed_files WHERE deployment_id = ? ORDER BY path`, id)
}
func ReplaceDeployedFiles(ctx context.Context, tx ex, id int64, files []DeployedFile) error {
	return replaceRows(ctx, tx, `DELETE FROM servers_deployed_files WHERE deployment_id = ?`, []any{id}, files, func(f DeployedFile) error {
		return db.Exec(ctx, tx, `INSERT INTO servers_deployed_files (deployment_id, path, mode, sha256, content) VALUES (?, ?, ?, ?, ?)`, id, f.Path, f.Mode, f.SHA256, f.Content)
	})
}
func InsertRollout(ctx context.Context, tx ex, tplID int64, toVer int, by string, at db.Time) (int64, error) {
	return db.Insert(ctx, tx, `INSERT INTO servers_rollouts (template_id, to_version, state, created_at, created_by) VALUES (?, ?, 'running', ?, ?)`, tplID, toVer, at, by)
}
func InsertRolloutItem(ctx context.Context, tx ex, it RolloutItem) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_rollout_items (rollout_id, position, server_id, from_version, params, params_secret, state, error) VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		it.RolloutID, it.Position, it.ServerID, it.FromVersion, it.Params, it.ParamsSecret, it.State, it.Error)
}
func GetRollout(ctx context.Context, q qr, id int64) (Rollout, error) {
	return db.Get[Rollout](ctx, q, rolloutSelect+` WHERE id = ?`, id)
}
func RolloutItems(ctx context.Context, q qr, id int64) ([]RolloutItem, error) {
	return db.Select[RolloutItem](ctx, q, itemSelect+` WHERE rollout_id = ? ORDER BY position`, id)
}
func RolloutItemForJob(ctx context.Context, q qr, rID, jID int64) (RolloutItem, bool, error) {
	return db.GetOpt[RolloutItem](ctx, q, itemSelect+` WHERE rollout_id = ? AND job_id = ?`, rID, jID)
}
func SetRolloutItem(ctx context.Context, tx ex, rID int64, pos int, state string, jID int64, errText string) error {
	return db.Exec(ctx, tx, `UPDATE servers_rollout_items SET state = ?, job_id = CASE WHEN ? = 0 THEN job_id ELSE ? END, error = NULLIF(?, '') WHERE rollout_id = ? AND position = ?`,
		state, jID, jID, errText, rID, pos)
}
func SetRolloutState(ctx context.Context, tx ex, id int64, state string) error {
	return db.Exec(ctx, tx, `UPDATE servers_rollouts SET state = ? WHERE id = ?`, state, id)
}
func FinishRollout(ctx context.Context, tx ex, id int64, at db.Time) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_rollouts SET finished_at = ? WHERE id = ? AND finished_at IS NULL`, at, id)
}
func ListRollouts(ctx context.Context, q qr, limit int) ([]Rollout, error) {
	return db.Select[Rollout](ctx, q, rolloutSelect+` ORDER BY id DESC LIMIT ?`, limit)
}

// --- health, check results, home & check-host

func GetHealth(ctx context.Context, q qr, id int64) (Health, error) {
	return db.Get[Health](ctx, q, healthSelect+` WHERE id = ?`, id)
}
func ListHealth(ctx context.Context, q qr) ([]Health, error) {
	return db.Select[Health](ctx, q, healthSelect+` WHERE state = 'active' ORDER BY id`)
}
func CheckableServerIDs(ctx context.Context, q qr) ([]int64, error) {
	return db.Select[int64](ctx, q, `SELECT id FROM servers_servers WHERE state = 'active' AND retire_job_id IS NULL AND checks_paused_until IS NULL ORDER BY id`)
}
func SetHealthState(ctx context.Context, tx ex, id int64, to string, since db.Time, reason string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET health = ?, health_since = ?, health_reason = ?, reminded_at = NULL WHERE id = ? AND state = 'active'`, to, since, reason, id)
}
func SetEvaluation(ctx context.Context, tx ex, id int64, cand string, count int, countedProxyAt db.Time, detail string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET candidate = NULLIF(?, ''), candidate_count = ?, counted_proxy_at = CASE WHEN ? IS NULL THEN counted_proxy_at ELSE ? END, health_detail = ? WHERE id = ?`,
		cand, count, countedProxyAt, countedProxyAt, detail, id)
}
func SetDetail(ctx context.Context, tx ex, id int64, detail string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET health_detail = ? WHERE id = ?`, detail, id)
}
func ResetCandidates(ctx context.Context, tx ex) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET candidate = NULL, candidate_count = 0 WHERE state = 'active'`)
}
func SetPaused(ctx context.Context, tx ex, id int64, until db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET checks_paused_until = ?, candidate = NULL, candidate_count = 0 WHERE id = ?`, until, id)
}
func ClearPaused(ctx context.Context, tx ex, id int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET checks_paused_until = NULL, candidate = NULL, candidate_count = 0, counted_proxy_at = NULL WHERE id = ?`, id)
}
func SetReminded(ctx context.Context, tx ex, id int64, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET reminded_at = ? WHERE id = ?`, at, id)
}
func SetWarned(ctx context.Context, tx ex, id int64, cert, disk *bool) error {
	if cert == nil && disk == nil {
		return nil
	}
	return db.Exec(ctx, tx, `UPDATE servers_servers SET cert_warned = COALESCE(?, cert_warned), disk_warned = COALESCE(?, disk_warned) WHERE id = ?`, optVal(cert), optVal(disk), id)
}
func InsertCheckResult(ctx context.Context, tx ex, r CheckResult) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_check_results (server_id, kind, endpoint_key, vantage, at, ok, class, inconclusive, detail) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ServerID, r.Kind, r.EndpointKey, r.Vantage, r.At, r.OK, r.Class, r.Inconclusive, cmp.Or(r.Detail, "{}"))
}
func LatestResults(ctx context.Context, q qr, id int64, kind string) ([]CheckResult, error) {
	// Walk servers_check_results_latest backwards. SQLite only seeks by
	// endpoint for a tuple comparison here, so try the previous vantage
	// separately. Fetch by time to keep all ties.
	return db.Select[CheckResult](ctx, q, `WITH RECURSIVE latest AS (
			SELECT * FROM (
				SELECT endpoint_key, vantage, at FROM servers_check_results
				WHERE server_id = ?1 AND kind = ?2
				ORDER BY endpoint_key DESC, vantage DESC, at DESC LIMIT 1
			)
			UNION ALL
			SELECT r.endpoint_key, r.vantage, r.at
			FROM latest l JOIN servers_check_results r ON r.id = coalesce(
				(SELECT id FROM servers_check_results
				 WHERE server_id = ?1 AND kind = ?2 AND endpoint_key = l.endpoint_key AND vantage < l.vantage
				 ORDER BY vantage DESC, at DESC LIMIT 1),
				(SELECT id FROM servers_check_results
				 WHERE server_id = ?1 AND kind = ?2 AND endpoint_key < l.endpoint_key
				 ORDER BY endpoint_key DESC, vantage DESC, at DESC LIMIT 1)
			)
		)
		SELECT `+resultColumns+` FROM servers_check_results
		WHERE (server_id, kind, endpoint_key, vantage, at) IN (SELECT ?1, ?2, endpoint_key, vantage, at FROM latest)
		ORDER BY endpoint_key, vantage, id`, id, kind)
}
func ResultsSince(ctx context.Context, q qr, id int64, kind string, since db.Time) ([]CheckResult, error) {
	return db.Select[CheckResult](ctx, q, `SELECT `+resultColumns+` FROM servers_check_results WHERE server_id = ? AND kind = ? AND at >= ? ORDER BY at, id`, id, kind, since)
}
func LastExternal(ctx context.Context, q qr, id int64) (db.Time, bool, error) {
	return db.GetOpt[db.Time](ctx, q, `SELECT at FROM servers_check_results WHERE server_id = ? AND kind = 'external' AND class <> 'skipped' ORDER BY at DESC LIMIT 1`, id)
}
func ExternalChecksSince(ctx context.Context, q qr, since db.Time) (int, error) {
	// Put time first so SQLite can start at the hourly cutoff in servers_check_results_at.
	return db.Count(ctx, q, `SELECT count(*) FROM (SELECT DISTINCT at, server_id FROM servers_check_results WHERE kind = 'external' AND class <> 'skipped' AND at >= ?)`, since)
}
func PruneResults(ctx context.Context, tx ex, before db.Time) error {
	for _, tbl := range []string{"servers_check_results", "servers_previous_ip_results", "servers_reference_results"} {
		if err := db.Exec(ctx, tx, `DELETE FROM `+tbl+` WHERE at < ?`, before); err != nil {
			return err
		}
	}
	return nil
}
func GetHome(ctx context.Context, q qr) (string, db.Time, error) {
	row, _, err := db.GetOpt[struct {
		State string
		Since db.Time
	}](ctx, q, `SELECT state, since FROM servers_home WHERE id = 1`)
	return cmp.Or(row.State, HomeOnline), row.Since, err
}
func SetHome(ctx context.Context, tx ex, state string, since db.Time) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_home (id, state, since) VALUES (1, ?, ?) ON CONFLICT(id) DO UPDATE SET state = excluded.state, since = excluded.since`, state, since)
}
func InsertReference(ctx context.Context, tx ex, at db.Time, res, detail string) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_reference_results (at, result, detail) VALUES (?, ?, ?)`, at, res, detail)
}
func RecentReferences(ctx context.Context, q qr, limit int) ([]Reference, error) {
	return db.Select[Reference](ctx, q, `SELECT at, result, detail FROM servers_reference_results ORDER BY id DESC LIMIT ?`, limit)
}
func CheckhostNodes(ctx context.Context, q qr) ([]CheckhostNode, error) {
	return db.Select[CheckhostNode](ctx, q, `SELECT name, country, city, refreshed_at FROM servers_checkhost_nodes ORDER BY name`)
}
func ReplaceCheckhostNodes(ctx context.Context, tx ex, nodes []CheckhostNode, at db.Time) error {
	return replaceRows(ctx, tx, `DELETE FROM servers_checkhost_nodes`, nil, nodes, func(n CheckhostNode) error {
		return db.Exec(ctx, tx, `INSERT INTO servers_checkhost_nodes (name, country, city, refreshed_at) VALUES (?, ?, ?, ?)`, n.Name, n.Country, n.City, at)
	})
}

// --- metrics & AI checks

func LastSample(ctx context.Context, q qr, id int64) (Sample, bool, error) {
	return db.GetOpt[Sample](ctx, q, `SELECT `+sampleColumns+` FROM servers_metric_samples WHERE server_id = ? ORDER BY at DESC LIMIT 1`, id)
}
func InsertSample(ctx context.Context, tx ex, s Sample) error {
	s.Containers = cmp.Or(s.Containers, "[]")
	_, err := sqlx.NamedExecContext(ctx, tx, `INSERT OR REPLACE INTO servers_metric_samples (`+sampleColumns+`)
		VALUES (:server_id, :at, :load1, :cpu_pct, :mem_used, :mem_total, :disk_used, :disk_total, :rx_bytes, :tx_bytes, :cpu_busy, :cpu_total, :rx_counter, :tx_counter, :uptime, :containers)`, s)
	return err
}
func Samples(ctx context.Context, q qr, id int64, from, to db.Time) ([]Sample, error) {
	return db.Select[Sample](ctx, q, `SELECT `+sampleColumns+` FROM servers_metric_samples WHERE server_id = ? AND at >= ? AND at <= ? ORDER BY at`, id, from, to)
}
func HourlyRows(ctx context.Context, q qr, id int64, from, to db.Time) ([]Hourly, error) {
	return db.Select[Hourly](ctx, q, `SELECT `+hourlyColumns+` FROM servers_metric_hourly WHERE server_id = ? AND hour >= ? AND hour <= ? ORDER BY hour`, id, from, to)
}
func GetHourly(ctx context.Context, q qr, id int64, hour db.Time) (Hourly, bool, error) {
	return db.GetOpt[Hourly](ctx, q, `SELECT `+hourlyColumns+` FROM servers_metric_hourly WHERE server_id = ? AND hour = ?`, id, hour)
}
func PutHourly(ctx context.Context, tx ex, h Hourly) error {
	_, err := sqlx.NamedExecContext(ctx, tx, `INSERT OR REPLACE INTO servers_metric_hourly (`+hourlyColumns+`) VALUES (:server_id, :hour, :samples, :load1, :cpu_pct, :mem_used, :mem_total, :disk_used, :disk_total, :rx_bytes, :tx_bytes)`, h)
	return err
}
func SamplesBefore(ctx context.Context, tx ex, before db.Time, limit int) ([]Sample, error) {
	return db.Select[Sample](ctx, tx, `SELECT `+sampleColumns+` FROM servers_metric_samples WHERE at < ? ORDER BY at, server_id LIMIT ?`, before, limit)
}
func DeleteSamples(ctx context.Context, tx ex, keys []Sample) error {
	for _, k := range keys {
		if err := db.Exec(ctx, tx, `DELETE FROM servers_metric_samples WHERE server_id = ? AND at = ?`, k.ServerID, k.At); err != nil {
			return err
		}
	}
	return nil
}
func PruneHourly(ctx context.Context, tx ex, before db.Time) error {
	return db.Exec(ctx, tx, `DELETE FROM servers_metric_hourly WHERE hour < ?`, before)
}
func LatestSamples(ctx context.Context, q qr) ([]Sample, error) {
	// The dashboard keeps the order of samples with equal disk use.
	return db.Select[Sample](ctx, q, `SELECT `+sampleColumns+` FROM servers_metric_samples
		WHERE rowid IN (
			SELECT (SELECT rowid FROM servers_metric_samples WHERE server_id = s.id ORDER BY at DESC LIMIT 1)
			FROM servers_servers s
		) ORDER BY rowid`)
}
func TrafficSince(ctx context.Context, q qr, id int64, from db.Time) (Traffic, error) {
	return db.Get[Traffic](ctx, q, `SELECT
		COALESCE((SELECT sum(rx_bytes) FROM servers_metric_samples WHERE server_id = ?1 AND at >= ?2), 0) + COALESCE((SELECT sum(rx_bytes) FROM servers_metric_hourly WHERE server_id = ?1 AND hour >= ?2), 0) AS rx,
		COALESCE((SELECT sum(tx_bytes) FROM servers_metric_samples WHERE server_id = ?1 AND at >= ?2), 0) + COALESCE((SELECT sum(tx_bytes) FROM servers_metric_hourly WHERE server_id = ?1 AND hour >= ?2), 0) AS tx`, id, from)
}
func InsertAIResult(ctx context.Context, tx ex, r AIResult) error {
	_, err := sqlx.NamedExecContext(ctx, tx, `INSERT INTO servers_ai_results (server_id, endpoint_key, generation, service, attempted_at, observed_at, ip, family, reachable, http_status, error, lookup_at, raw_score, country, flags)
		VALUES (:server_id, :endpoint_key, :generation, :service, :attempted_at, :observed_at, :ip, :family, :reachable, :http_status, :error, :lookup_at, :raw_score, :country, :flags)`, r)
	return err
}
func AIResults(ctx context.Context, q qr, id int64) ([]AIResult, error) {
	return db.Select[AIResult](ctx, q, `SELECT * FROM servers_ai_results WHERE id IN (
		SELECT max(id) FROM servers_ai_results WHERE server_id = ?1 GROUP BY endpoint_key, generation, service
		UNION SELECT max(id) FROM servers_ai_results WHERE server_id = ?1 AND raw_score IS NOT NULL GROUP BY endpoint_key, generation, service
		UNION SELECT max(id) FROM servers_ai_results WHERE server_id = ?1 AND ip <> '' GROUP BY endpoint_key, generation, service
		UNION SELECT max(r.id) FROM servers_ai_results r WHERE r.server_id = ?1 AND r.ip <> '' AND r.ip <> (
			SELECT s.ip FROM servers_ai_results s WHERE s.server_id = r.server_id AND s.endpoint_key = r.endpoint_key AND s.generation = r.generation AND s.service = r.service AND s.raw_score IS NOT NULL ORDER BY s.id DESC LIMIT 1
		) GROUP BY r.endpoint_key, r.generation, r.service
	) ORDER BY id DESC`, id)
}
func GetAICache(ctx context.Context, q qr, ip string) (AICache, bool, error) {
	return db.GetOpt[AICache](ctx, q, `SELECT ip, fetched_at, reputation FROM servers_ai_cache WHERE ip = ?`, ip)
}
func PutAICache(ctx context.Context, tx ex, c AICache) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_ai_cache (ip, fetched_at, reputation) VALUES (?, ?, ?) ON CONFLICT(ip) DO UPDATE SET fetched_at = excluded.fetched_at, reputation = excluded.reputation`, c.IP, c.FetchedAt, c.Reputation)
}
func AIBackoff(ctx context.Context, q qr) (db.Time, error) {
	at, _, err := db.GetOpt[db.Time](ctx, q, `SELECT until_at FROM servers_ai_backoff WHERE id = 1`)
	return at, err
}
func SetAIBackoff(ctx context.Context, tx ex, at db.Time) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_ai_backoff (id, until_at) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET until_at = max(until_at, excluded.until_at)`, at)
}
func PruneAI(ctx context.Context, tx ex, before db.Time) (int64, error) {
	n, err := db.ExecAffected(ctx, tx, `DELETE FROM servers_ai_results WHERE attempted_at < ?`, before)
	if err != nil {
		return 0, err
	}
	m, err := db.ExecAffected(ctx, tx, `DELETE FROM servers_ai_cache WHERE fetched_at < ?`, before)
	return n + m, err
}
