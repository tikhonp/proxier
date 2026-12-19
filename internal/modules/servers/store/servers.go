package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

var ErrIPInUse = errors.New("another server has this IP")

const (
	AccessPassword  = "password"
	AccessKey       = "key"
	SetupFull       = "full"
	SetupMinimal    = "minimal"
	MaxNotes        = 10000
	PreviousUnknown = "unknown"
	PreviousWorks   = "works"
	PreviousFails   = "fails"
)

type Server struct {
	ID                 int64         `db:"id"`
	Country            string        `db:"country"`
	Number             int           `db:"number"`
	Name               string        `db:"name"`
	IP                 string        `db:"ip"`
	SSHIP              string        `db:"ssh_ip"`
	SSHPort            int           `db:"ssh_port"`
	AccessMode         string        `db:"access_mode"`
	SSHUser            string        `db:"ssh_user"`
	Setup              string        `db:"setup"`
	ManagementHostname string        `db:"management_hostname"`
	ProxyHostname      string        `db:"proxy_hostname"`
	State              string        `db:"state"`
	TemplateID         int64         `db:"template_id"`
	TemplateVersion    int           `db:"template_version"`
	Params             string        `db:"params"`
	ParamsSecret       []byte        `db:"params_secret"`
	Notes              string        `db:"notes"`
	ProvisionJobID     sql.NullInt64 `db:"provision_job_id"`
	RetireJobID        sql.NullInt64 `db:"retire_job_id"`
	FailedStep         string        `db:"failed_step"`
	FailedError        string        `db:"failed_error"`
	Health             string        `db:"health"`
	HealthSince        db.Time       `db:"health_since"`
	HealthReason       string        `db:"health_reason"`
	CreatedAt          db.Time       `db:"created_at"`
	ActivatedAt        db.Time       `db:"activated_at"`
	RetiredAt          db.Time       `db:"retired_at"`
	IPChangedAt        db.Time       `db:"ip_changed_at"`
	ManualDNS          bool          `db:"manual_dns"`
	TemplateName       string        `db:"template_name"`
}

func (s Server) Prefix() string     { return strings.TrimSuffix(s.Name, "-"+strconv.Itoa(s.Number)) }
func (s Server) Retiring() bool     { return s.RetireJobID.Valid && s.State != "retired" }
func (s Server) KeyAccess() bool    { return s.AccessMode == AccessKey }
func (s Server) MinimalSetup() bool { return s.Setup == SetupMinimal }
func (s Server) LoginUser() string  { return cmp.Or(s.SSHUser, "proxier") }
func (s Server) NeedsSudo() bool    { return s.LoginUser() != "root" }
func (s Server) ConnectIP() string  { return cmp.Or(s.SSHIP, s.IP) }

const serverSelect = `SELECT s.id, s.country, s.number, s.name, s.ip, s.ssh_ip, s.ssh_port, s.access_mode, s.ssh_user, s.setup,
	s.management_hostname, s.proxy_hostname, s.state, s.template_id, s.template_version, s.params, s.params_secret, s.notes,
	s.provision_job_id, s.retire_job_id, COALESCE(s.failed_step, '') AS failed_step, COALESCE(s.failed_error, '') AS failed_error,
	COALESCE(s.health, '') AS health, s.health_since, s.health_reason, s.created_at, s.activated_at, s.retired_at,
	s.ip_changed_at, s.manual_dns, t.name AS template_name FROM servers_servers s JOIN servers_templates t ON t.id = s.template_id`

func ServerSubject(id int64) events.Subject { return events.IntSubject("server", id) }
func GetServer(ctx context.Context, q sqlx.QueryerContext, id int64) (Server, error) {
	return db.Get[Server](ctx, q, serverSelect+` WHERE s.id = ?`, id)
}
func ListServers(ctx context.Context, q sqlx.QueryerContext) ([]Server, error) {
	return db.Select[Server](ctx, q, serverSelect+` ORDER BY s.id DESC`)
}

type NewServer struct {
	Country                           string
	Number                            int
	Name, IP, SSHIP                   string
	SSHPort                           int
	AccessMode, SSHUser, Setup        string
	ManagementHostname, ProxyHostname string
	TemplateID                        int64
	TemplateVersion                   int
	Params                            string
	ParamsSecret                      []byte
	Notes                             string
	ManualDNS                         bool
}

func InsertServer(ctx context.Context, tx sqlx.ExtContext, n NewServer, at db.Time, sealParams func(id int64) []byte) (int64, error) {
	id, err := db.Insert(ctx, tx, `INSERT INTO servers_servers (country, number, name, ip, ssh_ip, ssh_port, access_mode, ssh_user, setup,
		management_hostname, proxy_hostname, state, template_id, template_version, params, notes, manual_dns, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'provisioning', ?, ?, ?, ?, ?, ?)`,
		n.Country, n.Number, n.Name, n.IP, n.SSHIP, n.SSHPort, cmp.Or(n.AccessMode, AccessPassword), cmp.Or(n.SSHUser, "proxier"), cmp.Or(n.Setup, SetupFull),
		n.ManagementHostname, n.ProxyHostname, n.TemplateID, n.TemplateVersion, n.Params, n.Notes, n.ManualDNS, at)
	if db.Unique(err, "servers_servers.ip") {
		return 0, ErrIPInUse
	}
	if err != nil {
		return 0, err
	}
	if sealParams != nil {
		if blob := sealParams(id); blob != nil {
			if err := db.Exec(ctx, tx, `UPDATE servers_servers SET params_secret = ? WHERE id = ?`, blob, id); err != nil {
				return 0, err
			}
		}
	}
	return id, nil
}

func SetProvisionJob(ctx context.Context, tx sqlx.ExtContext, id, jobID int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET provision_job_id = ? WHERE id = ?`, jobID, id)
}
func MarkFailed(ctx context.Context, tx sqlx.ExtContext, id int64, step, errText string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET state = 'failed', failed_step = ?, failed_error = ? WHERE id = ? AND state = 'provisioning'`, step, errText, id)
}
func MarkProvisioning(ctx context.Context, tx sqlx.ExtContext, id, jobID int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET state = 'provisioning', failed_step = NULL, failed_error = NULL, provision_job_id = ? WHERE id = ? AND state = 'failed'`, jobID, id)
}
func MarkActive(ctx context.Context, tx sqlx.ExtContext, id int64, version int, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET state = 'active', health = 'unknown', health_since = ?, health_reason = '', activated_at = ?, template_version = ?, failed_step = NULL, failed_error = NULL WHERE id = ? AND state IN ('provisioning', 'failed')`, at, at, version, id)
}
func SetNotes(ctx context.Context, tx sqlx.ExtContext, id int64, notes string) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_servers SET notes = ? WHERE id = ? AND notes <> ?`, notes, id, notes)
}
func NextNumber(ctx context.Context, q sqlx.QueryerContext, prefix string) (int, error) {
	return db.Count(ctx, q, `SELECT COALESCE(max(number), 0) + 1 FROM servers_servers WHERE name = ? || '-' || number`, prefix)
}
func ParseParams(raw string) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func (s *Store) SetServerNotes(ctx context.Context, id int64, notes, actor string) error {
	if utf8.RuneCountInString(notes) > MaxNotes {
		return FieldErrors{"notes": "servers.err.notes_long"}
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := GetServer(ctx, tx, id); err != nil {
			return err
		}
		if changed, err := SetNotes(ctx, tx, id, notes); err != nil || !changed {
			return err
		}
		_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.notes_changed", Subject: ServerSubject(id), Actor: actor})
		return err
	})
}

func SetRetireJob(ctx context.Context, tx sqlx.ExtContext, id, jobID int64) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_servers SET retire_job_id = ? WHERE id = ? AND state <> 'retired' AND retire_job_id IS NULL`, jobID, id)
}
func RetryRetireJob(ctx context.Context, tx sqlx.ExtContext, id, oldJobID, jobID int64) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_servers SET retire_job_id = ? WHERE id = ? AND state <> 'retired' AND retire_job_id = ?`, jobID, id, oldJobID)
}

func MarkRetired(ctx context.Context, tx sqlx.ExtContext, id int64, at db.Time) (bool, error) {
	changed, err := db.ExecChanged(ctx, tx, `UPDATE servers_servers SET state = 'retired', retired_at = ?, health = NULL, health_since = NULL, health_reason = '', health_detail = '{}',
		candidate = NULL, candidate_count = 0, counted_proxy_at = NULL, checks_paused_until = NULL, reminded_at = NULL, cert_warned = 0, disk_warned = 0
		WHERE id = ? AND state <> 'retired'`, at, id)
	if err != nil || !changed {
		return changed, err
	}
	for _, table := range []string{"servers_generated_values", "servers_endpoints", "servers_previous_ips"} {
		if err := db.Exec(ctx, tx, `DELETE FROM `+table+` WHERE server_id = ?`, id); err != nil {
			return false, err
		}
	}
	return true, nil
}

// --- generated values, endpoints & DNS

type GeneratedValue struct {
	Key       string  `db:"key"`
	Value     []byte  `db:"value"`
	Pending   []byte  `db:"pending"`
	CreatedAt db.Time `db:"created_at"`
	RotatedAt db.Time `db:"rotated_at"`
}

func GeneratedValues(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]GeneratedValue, error) {
	return db.Select[GeneratedValue](ctx, q, `SELECT key, value, pending, created_at, rotated_at FROM servers_generated_values WHERE server_id = ? ORDER BY key`, serverID)
}
func PutGenerated(ctx context.Context, tx sqlx.ExtContext, serverID int64, key string, sealed []byte, at db.Time) error {
	return db.Exec(ctx, tx, `INSERT OR IGNORE INTO servers_generated_values (server_id, key, value, created_at) VALUES (?, ?, ?, ?)`, serverID, key, sealed, at)
}

type EndpointRow struct {
	ServerID    int64   `db:"server_id"`
	Key         string  `db:"key"`
	Type        string  `db:"type"`
	Host        string  `db:"host"`
	Port        int     `db:"port"`
	Secret      []byte  `db:"secret"`
	DisplayName string  `db:"display_name"`
	Position    int     `db:"position"`
	UpdatedAt   db.Time `db:"updated_at"`
}

func Endpoints(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]EndpointRow, error) {
	return db.Select[EndpointRow](ctx, q, `SELECT server_id, key, type, host, port, secret, display_name, position, updated_at FROM servers_endpoints WHERE server_id = ? ORDER BY position`, serverID)
}

func ReplaceEndpoints(ctx context.Context, tx sqlx.ExtContext, serverID int64, rows []EndpointRow, at db.Time) error {
	if err := db.Exec(ctx, tx, `DELETE FROM servers_endpoints WHERE server_id = ?`, serverID); err != nil {
		return err
	}
	for _, r := range rows {
		if err := db.Exec(ctx, tx, `INSERT INTO servers_endpoints (server_id, key, type, host, port, secret, display_name, position, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			serverID, r.Key, r.Type, r.Host, r.Port, r.Secret, r.DisplayName, r.Position, at); err != nil {
			return err
		}
	}
	return nil
}

type DNSRecord struct {
	ID        int64          `db:"id"`
	ServerID  int64          `db:"server_id"`
	Provider  string         `db:"provider"`
	ZoneID    string         `db:"zone_id"`
	Zone      string         `db:"zone"`
	Name      string         `db:"name"`
	Type      string         `db:"type"`
	Content   string         `db:"content"`
	RecordID  string         `db:"record_id"`
	CreatedAt db.Time        `db:"created_at"`
	DeletedAt db.Time        `db:"deleted_at"`
	Kept      sql.NullString `db:"kept"`
}

func DNSRecords(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]DNSRecord, error) {
	return db.Select[DNSRecord](ctx, q, `SELECT id, server_id, provider, zone_id, zone, name, type, content, record_id, created_at, deleted_at, kept FROM servers_dns_records WHERE server_id = ? AND deleted_at IS NULL ORDER BY id`, serverID)
}

func UpsertDNSRecord(ctx context.Context, tx sqlx.ExtContext, r DNSRecord, at db.Time) error {
	if changed, err := db.ExecChanged(ctx, tx, `UPDATE servers_dns_records SET provider = ?, zone_id = ?, zone = ?, content = ?, record_id = ? WHERE server_id = ? AND name = ? AND type = ? AND deleted_at IS NULL`,
		r.Provider, r.ZoneID, r.Zone, r.Content, r.RecordID, r.ServerID, r.Name, r.Type); err != nil || changed {
		return err
	}
	return db.Exec(ctx, tx, `INSERT INTO servers_dns_records (server_id, provider, zone_id, zone, name, type, content, record_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ServerID, r.Provider, r.ZoneID, r.Zone, r.Name, r.Type, r.Content, r.RecordID, at)
}

func MarkDNSDeleted(ctx context.Context, tx sqlx.ExtContext, id int64, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_dns_records SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL`, at, id)
}
func MarkDNSKept(ctx context.Context, tx sqlx.ExtContext, id int64, reason string) error {
	return db.Exec(ctx, tx, `UPDATE servers_dns_records SET kept = ? WHERE id = ? AND deleted_at IS NULL`, reason, id)
}

// --- additional addresses & previous IPs

type Address struct {
	ID        int64   `db:"id"`
	ServerID  int64   `db:"server_id"`
	Position  int     `db:"position"`
	IP        string  `db:"ip"`
	Hostname  string  `db:"hostname"`
	CreatedAt db.Time `db:"created_at"`
}

const addressSelect = `SELECT id, server_id, position, ip, hostname, created_at FROM servers_addresses`

func ServerAddresses(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]Address, error) {
	return db.Select[Address](ctx, q, addressSelect+` WHERE server_id = ? ORDER BY position`, serverID)
}
func GetAddress(ctx context.Context, q sqlx.QueryerContext, serverID, id int64) (Address, error) {
	return db.Get[Address](ctx, q, addressSelect+` WHERE server_id = ? AND id = ?`, serverID, id)
}
func InsertAddress(ctx context.Context, tx sqlx.ExtContext, serverID int64, ip, hostname string, at db.Time) (int64, error) {
	return db.Insert(ctx, tx, `INSERT INTO servers_addresses (server_id, position, ip, hostname, created_at) VALUES (?, (SELECT COALESCE(MAX(position), 1) + 1 FROM servers_addresses WHERE server_id = ?), ?, ?, ?)`,
		serverID, serverID, ip, hostname, at)
}
func DeleteAddress(ctx context.Context, tx sqlx.ExtContext, serverID, id int64) (bool, error) {
	return db.ExecChanged(ctx, tx, `DELETE FROM servers_addresses WHERE server_id = ? AND id = ?`, serverID, id)
}
func addressHolderBy(ctx context.Context, q sqlx.QueryerContext, col, val string) (string, bool, error) {
	return db.GetOpt[string](ctx, q, `SELECT s.name FROM servers_addresses a JOIN servers_servers s ON s.id = a.server_id WHERE a.`+col+` = ? AND s.state <> 'retired' LIMIT 1`, val)
}
func AddressHolder(ctx context.Context, q sqlx.QueryerContext, ip string) (string, bool, error) {
	return addressHolderBy(ctx, q, "ip", ip)
}
func AddressHostnameHolder(ctx context.Context, q sqlx.QueryerContext, host string) (string, bool, error) {
	return addressHolderBy(ctx, q, "hostname", host)
}

type PreviousIP struct {
	ID             int64          `db:"id"`
	ServerID       int64          `db:"server_id"`
	IP             string         `db:"ip"`
	Since          db.Time        `db:"since"`
	State          string         `db:"state"`
	StateSince     db.Time        `db:"state_since"`
	Candidate      sql.NullString `db:"candidate"`
	CandidateCount int            `db:"candidate_count"`
}

type IPHolder struct {
	ServerID int64  `db:"id"`
	Name     string `db:"name"`
	Previous bool   `db:"previous"`
}

type PreviousResult struct {
	ID           int64   `db:"id"`
	PreviousID   int64   `db:"previous_ip_id"`
	At           db.Time `db:"at"`
	OK           bool    `db:"ok"`
	Class        string  `db:"class"`
	Inconclusive bool    `db:"inconclusive"`
	Detail       string  `db:"detail"`
}

const (
	previousSelect        = `SELECT id, server_id, ip, since, state, state_since, candidate, candidate_count FROM servers_previous_ips`
	previousResultColumns = `id, previous_ip_id, at, ok, class, inconclusive, detail`
)

func PreviousIPs(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]PreviousIP, error) {
	return db.Select[PreviousIP](ctx, q, previousSelect+` WHERE server_id = ? ORDER BY since DESC, id DESC`, serverID)
}
func GetPreviousIP(ctx context.Context, q sqlx.QueryerContext, serverID, id int64) (PreviousIP, error) {
	return db.Get[PreviousIP](ctx, q, previousSelect+` WHERE server_id = ? AND id = ?`, serverID, id)
}
func ServersWithPreviousIPs(ctx context.Context, q sqlx.QueryerContext) ([]int64, error) {
	return db.Select[int64](ctx, q, `SELECT id FROM servers_servers s WHERE state = 'active' AND retire_job_id IS NULL AND checks_paused_until IS NULL AND EXISTS (SELECT 1 FROM servers_previous_ips p WHERE p.server_id = s.id) ORDER BY id`)
}
func HolderOfIP(ctx context.Context, q sqlx.QueryerContext, ip string) (IPHolder, bool, error) {
	return db.GetOpt[IPHolder](ctx, q, `SELECT id, name, 0 AS previous FROM servers_servers WHERE ip = ? AND state <> 'retired'
		UNION ALL SELECT s.id, s.name, 1 FROM servers_previous_ips p JOIN servers_servers s ON s.id = p.server_id WHERE p.ip = ? AND s.state <> 'retired'
		UNION ALL SELECT s.id, s.name, 0 FROM servers_addresses a JOIN servers_servers s ON s.id = a.server_id WHERE a.ip = ? AND s.state <> 'retired' LIMIT 1`, ip, ip, ip)
}
func HolderOfHostname(ctx context.Context, q sqlx.QueryerContext, host string) (string, bool, error) {
	return db.GetOpt[string](ctx, q, `SELECT name FROM servers_servers WHERE (management_hostname = ? OR proxy_hostname = ?) AND state <> 'retired'
		OR EXISTS (SELECT 1 FROM servers_addresses a WHERE a.server_id = servers_servers.id AND a.hostname = ? AND servers_servers.state <> 'retired') LIMIT 1`, host, host, host)
}
func SetServerIP(ctx context.Context, tx sqlx.ExtContext, id int64, ip string, at db.Time) error {
	changed, err := db.ExecChanged(ctx, tx, `UPDATE servers_servers SET ip = ?, ip_changed_at = ?, candidate = NULL, candidate_count = 0, counted_proxy_at = NULL WHERE id = ? AND state = 'active'`, ip, at, id)
	if db.Unique(err, "servers_servers.ip") {
		return ErrIPInUse
	}
	if err != nil {
		return err
	}
	if !changed {
		return ErrNotFound
	}
	return nil
}
func AddPreviousIP(ctx context.Context, tx sqlx.ExtContext, serverID int64, ip string, at db.Time) error {
	err := db.Exec(ctx, tx, `INSERT INTO servers_previous_ips (server_id, ip, since, state, state_since) VALUES (?, ?, ?, 'unknown', ?)`, serverID, ip, at, at)
	if db.Unique(err, "servers_previous_ips.ip") {
		return ErrIPInUse
	}
	return err
}
func DeletePreviousIP(ctx context.Context, tx sqlx.ExtContext, serverID int64, ip string) (bool, error) {
	return db.ExecChanged(ctx, tx, `DELETE FROM servers_previous_ips WHERE server_id = ? AND ip = ?`, serverID, ip)
}
func SetPreviousState(ctx context.Context, tx sqlx.ExtContext, id int64, state string, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_previous_ips SET state = ?, state_since = ?, candidate = NULL, candidate_count = 0 WHERE id = ?`, state, at, id)
}
func SetPreviousCandidate(ctx context.Context, tx sqlx.ExtContext, id int64, candidate string, count int) error {
	return db.Exec(ctx, tx, `UPDATE servers_previous_ips SET candidate = NULLIF(?, ''), candidate_count = ? WHERE id = ?`, candidate, count, id)
}
func InsertPreviousResult(ctx context.Context, tx sqlx.ExtContext, r PreviousResult) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_previous_ip_results (previous_ip_id, at, ok, class, inconclusive, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		r.PreviousID, r.At, r.OK, r.Class, r.Inconclusive, cmp.Or(r.Detail, "{}"))
}
func PreviousResultsSince(ctx context.Context, q sqlx.QueryerContext, id int64, since db.Time) ([]PreviousResult, error) {
	return db.Select[PreviousResult](ctx, q, `SELECT `+previousResultColumns+` FROM servers_previous_ip_results WHERE previous_ip_id = ? AND at >= ? ORDER BY at, id`, id, since)
}
func LatestPreviousResult(ctx context.Context, q sqlx.QueryerContext, id int64) (PreviousResult, bool, error) {
	return db.GetOpt[PreviousResult](ctx, q, `SELECT `+previousResultColumns+` FROM servers_previous_ip_results WHERE previous_ip_id = ? ORDER BY at DESC, id DESC LIMIT 1`, id)
}

func ServerOfTemplateByName(ctx context.Context, q sqlx.QueryerContext, templateID int64, name string) (ServerRef, error) {
	return db.Get[ServerRef](ctx, q, `SELECT id, name FROM servers_servers WHERE template_id = ? AND name = ? AND state = 'active' AND retire_job_id IS NULL`, templateID, name)
}
