package store

import (
	"cmp"
	"context"
	"database/sql"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

const (
	HomeOnline             = "online"
	HomeForeignUnreachable = "foreign-unreachable"
	HomeOffline            = "offline"
)

var PausedForever = db.At(mustTime("9999-12-31T00:00:00.000Z"))

type Health struct {
	ServerID       int64          `db:"id"`
	State          string         `db:"state"`
	Health         string         `db:"health"`
	Retiring       bool           `db:"retiring"`
	Since          db.Time        `db:"health_since"`
	Reason         string         `db:"health_reason"`
	Detail         string         `db:"health_detail"`
	Candidate      sql.NullString `db:"candidate"`
	CandidateCount int            `db:"candidate_count"`
	CountedProxyAt db.Time        `db:"counted_proxy_at"`
	PausedUntil    db.Time        `db:"checks_paused_until"`
	RemindedAt     db.Time        `db:"reminded_at"`
	CertWarned     bool           `db:"cert_warned"`
	DiskWarned     bool           `db:"disk_warned"`
	IPChangedAt    db.Time        `db:"ip_changed_at"`
}

const (
	healthSelect  = `SELECT id, state, COALESCE(health, '') AS health, retire_job_id IS NOT NULL AS retiring, health_since, health_reason, health_detail, candidate, candidate_count, counted_proxy_at, checks_paused_until, reminded_at, cert_warned, disk_warned, ip_changed_at FROM servers_servers`
	resultColumns = `id, server_id, kind, endpoint_key, vantage, at, ok, class, inconclusive, detail`
	sampleColumns = `server_id, at, load1, cpu_pct, mem_used, mem_total, disk_used, disk_total, rx_bytes, tx_bytes, cpu_busy, cpu_total, rx_counter, tx_counter, uptime, containers`
	hourlyColumns = `server_id, hour, samples, load1, cpu_pct, mem_used, mem_total, disk_used, disk_total, rx_bytes, tx_bytes`
)

func GetHealth(ctx context.Context, q sqlx.QueryerContext, id int64) (Health, error) {
	return db.Get[Health](ctx, q, healthSelect+` WHERE id = ?`, id)
}
func ListHealth(ctx context.Context, q sqlx.QueryerContext) ([]Health, error) {
	return db.Select[Health](ctx, q, healthSelect+` WHERE state = 'active' ORDER BY id`)
}
func CheckableServerIDs(ctx context.Context, q sqlx.QueryerContext) ([]int64, error) {
	return db.Select[int64](ctx, q, `SELECT id FROM servers_servers WHERE state = 'active' AND retire_job_id IS NULL AND checks_paused_until IS NULL ORDER BY id`)
}
func SetHealthState(ctx context.Context, tx sqlx.ExtContext, id int64, to string, since db.Time, reason string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET health = ?, health_since = ?, health_reason = ?, reminded_at = NULL WHERE id = ? AND state = 'active'`, to, since, reason, id)
}
func SetEvaluation(ctx context.Context, tx sqlx.ExtContext, id int64, candidate string, count int, countedProxyAt db.Time, detail string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET candidate = NULLIF(?, ''), candidate_count = ?, counted_proxy_at = CASE WHEN ? IS NULL THEN counted_proxy_at ELSE ? END, health_detail = ? WHERE id = ?`,
		candidate, count, countedProxyAt, countedProxyAt, detail, id)
}
func SetDetail(ctx context.Context, tx sqlx.ExtContext, id int64, detail string) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET health_detail = ? WHERE id = ?`, detail, id)
}
func ResetCandidates(ctx context.Context, tx sqlx.ExtContext) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET candidate = NULL, candidate_count = 0 WHERE state = 'active'`)
}
func SetPaused(ctx context.Context, tx sqlx.ExtContext, id int64, until db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET checks_paused_until = ?, candidate = NULL, candidate_count = 0 WHERE id = ?`, until, id)
}
func ClearPaused(ctx context.Context, tx sqlx.ExtContext, id int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET checks_paused_until = NULL, candidate = NULL, candidate_count = 0, counted_proxy_at = NULL WHERE id = ?`, id)
}
func SetReminded(ctx context.Context, tx sqlx.ExtContext, id int64, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET reminded_at = ? WHERE id = ?`, at, id)
}
func SetWarned(ctx context.Context, tx sqlx.ExtContext, id int64, cert, disk *bool) error {
	if cert != nil {
		if err := db.Exec(ctx, tx, `UPDATE servers_servers SET cert_warned = ? WHERE id = ?`, *cert, id); err != nil {
			return err
		}
	}
	if disk != nil {
		return db.Exec(ctx, tx, `UPDATE servers_servers SET disk_warned = ? WHERE id = ?`, *disk, id)
	}
	return nil
}

// --- check results, home & check-host

type CheckResult struct {
	ID           int64   `db:"id"`
	ServerID     int64   `db:"server_id"`
	Kind         string  `db:"kind"`
	EndpointKey  string  `db:"endpoint_key"`
	Vantage      string  `db:"vantage"`
	At           db.Time `db:"at"`
	OK           bool    `db:"ok"`
	Class        string  `db:"class"`
	Inconclusive bool    `db:"inconclusive"`
	Detail       string  `db:"detail"`
}

func InsertCheckResult(ctx context.Context, tx sqlx.ExtContext, r CheckResult) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_check_results (server_id, kind, endpoint_key, vantage, at, ok, class, inconclusive, detail) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ServerID, r.Kind, r.EndpointKey, r.Vantage, r.At, r.OK, r.Class, r.Inconclusive, cmp.Or(r.Detail, "{}"))
}
func LatestResults(ctx context.Context, q sqlx.QueryerContext, serverID int64, kind string) ([]CheckResult, error) {
	return db.Select[CheckResult](ctx, q, `SELECT `+resultColumns+` FROM servers_check_results r
		WHERE server_id = ? AND kind = ? AND at = (SELECT max(at) FROM servers_check_results r2 WHERE r2.server_id = r.server_id AND r2.kind = r.kind AND r2.endpoint_key = r.endpoint_key AND r2.vantage = r.vantage)
		ORDER BY endpoint_key, vantage, id`, serverID, kind)
}
func ResultsSince(ctx context.Context, q sqlx.QueryerContext, serverID int64, kind string, since db.Time) ([]CheckResult, error) {
	return db.Select[CheckResult](ctx, q, `SELECT `+resultColumns+` FROM servers_check_results WHERE server_id = ? AND kind = ? AND at >= ? ORDER BY at, id`, serverID, kind, since)
}
func LastExternal(ctx context.Context, q sqlx.QueryerContext, serverID int64) (db.Time, bool, error) {
	return db.GetOpt[db.Time](ctx, q, `SELECT at FROM servers_check_results WHERE server_id = ? AND kind = 'external' AND class <> 'skipped' ORDER BY at DESC LIMIT 1`, serverID)
}
func ExternalChecksSince(ctx context.Context, q sqlx.QueryerContext, since db.Time) (int, error) {
	return db.Count(ctx, q, `SELECT count(*) FROM (SELECT DISTINCT server_id, at FROM servers_check_results WHERE kind = 'external' AND class <> 'skipped' AND at >= ?)`, since)
}
func PruneResults(ctx context.Context, tx sqlx.ExtContext, before db.Time) error {
	for _, table := range []string{"servers_check_results", "servers_previous_ip_results", "servers_reference_results"} {
		if err := db.Exec(ctx, tx, `DELETE FROM `+table+` WHERE at < ?`, before); err != nil {
			return err
		}
	}
	return nil
}

func GetHome(ctx context.Context, q sqlx.QueryerContext) (string, db.Time, error) {
	row, ok, err := db.GetOpt[struct {
		State string  `db:"state"`
		Since db.Time `db:"since"`
	}](ctx, q, `SELECT state, since FROM servers_home WHERE id = 1`)
	if !ok {
		return HomeOnline, db.Time{}, err
	}
	return row.State, row.Since, err
}
func SetHome(ctx context.Context, tx sqlx.ExtContext, state string, since db.Time) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_home (id, state, since) VALUES (1, ?, ?) ON CONFLICT(id) DO UPDATE SET state = excluded.state, since = excluded.since`, state, since)
}
func InsertReference(ctx context.Context, tx sqlx.ExtContext, at db.Time, result, detail string) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_reference_results (at, result, detail) VALUES (?, ?, ?)`, at, result, detail)
}

type Reference struct {
	At     db.Time `db:"at"`
	Result string  `db:"result"`
	Detail string  `db:"detail"`
}

func RecentReferences(ctx context.Context, q sqlx.QueryerContext, limit int) ([]Reference, error) {
	return db.Select[Reference](ctx, q, `SELECT at, result, detail FROM servers_reference_results ORDER BY id DESC LIMIT ?`, limit)
}

type CheckhostNode struct {
	Name        string  `db:"name"`
	Country     string  `db:"country"`
	City        string  `db:"city"`
	RefreshedAt db.Time `db:"refreshed_at"`
}

func CheckhostNodes(ctx context.Context, q sqlx.QueryerContext) ([]CheckhostNode, error) {
	return db.Select[CheckhostNode](ctx, q, `SELECT name, country, city, refreshed_at FROM servers_checkhost_nodes ORDER BY name`)
}
func ReplaceCheckhostNodes(ctx context.Context, tx sqlx.ExtContext, nodes []CheckhostNode, at db.Time) error {
	if err := db.Exec(ctx, tx, `DELETE FROM servers_checkhost_nodes`); err != nil {
		return err
	}
	for _, n := range nodes {
		if err := db.Exec(ctx, tx, `INSERT INTO servers_checkhost_nodes (name, country, city, refreshed_at) VALUES (?, ?, ?, ?)`, n.Name, n.Country, n.City, at); err != nil {
			return err
		}
	}
	return nil
}

// --- metrics & stats

type Sample struct {
	ServerID   int64           `db:"server_id"`
	At         db.Time         `db:"at"`
	Load1      float64         `db:"load1"`
	CPUPct     sql.NullFloat64 `db:"cpu_pct"`
	MemUsed    int64           `db:"mem_used"`
	MemTotal   int64           `db:"mem_total"`
	DiskUsed   int64           `db:"disk_used"`
	DiskTotal  int64           `db:"disk_total"`
	RXBytes    sql.NullInt64   `db:"rx_bytes"`
	TXBytes    sql.NullInt64   `db:"tx_bytes"`
	CPUBusy    int64           `db:"cpu_busy"`
	CPUTotal   int64           `db:"cpu_total"`
	RXCounter  int64           `db:"rx_counter"`
	TXCounter  int64           `db:"tx_counter"`
	Uptime     float64         `db:"uptime"`
	Containers string          `db:"containers"`
}

type Hourly struct {
	ServerID  int64           `db:"server_id"`
	Hour      db.Time         `db:"hour"`
	Samples   int             `db:"samples"`
	Load1     float64         `db:"load1"`
	CPUPct    sql.NullFloat64 `db:"cpu_pct"`
	MemUsed   int64           `db:"mem_used"`
	MemTotal  int64           `db:"mem_total"`
	DiskUsed  int64           `db:"disk_used"`
	DiskTotal int64           `db:"disk_total"`
	RXBytes   int64           `db:"rx_bytes"`
	TXBytes   int64           `db:"tx_bytes"`
}

type Traffic struct{ RX, TX int64 }

func LastSample(ctx context.Context, q sqlx.QueryerContext, serverID int64) (Sample, bool, error) {
	return db.GetOpt[Sample](ctx, q, `SELECT `+sampleColumns+` FROM servers_metric_samples WHERE server_id = ? ORDER BY at DESC LIMIT 1`, serverID)
}
func InsertSample(ctx context.Context, tx sqlx.ExtContext, s Sample) error {
	s.Containers = cmp.Or(s.Containers, "[]")
	_, err := sqlx.NamedExecContext(ctx, tx, `INSERT OR REPLACE INTO servers_metric_samples (`+sampleColumns+`)
		VALUES (:server_id, :at, :load1, :cpu_pct, :mem_used, :mem_total, :disk_used, :disk_total, :rx_bytes, :tx_bytes, :cpu_busy, :cpu_total, :rx_counter, :tx_counter, :uptime, :containers)`, s)
	return err
}
func Samples(ctx context.Context, q sqlx.QueryerContext, serverID int64, from, to db.Time) ([]Sample, error) {
	return db.Select[Sample](ctx, q, `SELECT `+sampleColumns+` FROM servers_metric_samples WHERE server_id = ? AND at >= ? AND at <= ? ORDER BY at`, serverID, from, to)
}
func HourlyRows(ctx context.Context, q sqlx.QueryerContext, serverID int64, from, to db.Time) ([]Hourly, error) {
	return db.Select[Hourly](ctx, q, `SELECT `+hourlyColumns+` FROM servers_metric_hourly WHERE server_id = ? AND hour >= ? AND hour <= ? ORDER BY hour`, serverID, from, to)
}
func GetHourly(ctx context.Context, q sqlx.QueryerContext, serverID int64, hour db.Time) (Hourly, bool, error) {
	return db.GetOpt[Hourly](ctx, q, `SELECT `+hourlyColumns+` FROM servers_metric_hourly WHERE server_id = ? AND hour = ?`, serverID, hour)
}
func PutHourly(ctx context.Context, tx sqlx.ExtContext, h Hourly) error {
	_, err := sqlx.NamedExecContext(ctx, tx, `INSERT OR REPLACE INTO servers_metric_hourly (`+hourlyColumns+`)
		VALUES (:server_id, :hour, :samples, :load1, :cpu_pct, :mem_used, :mem_total, :disk_used, :disk_total, :rx_bytes, :tx_bytes)`, h)
	return err
}
func SamplesBefore(ctx context.Context, tx sqlx.ExtContext, before db.Time, limit int) ([]Sample, error) {
	return db.Select[Sample](ctx, tx, `SELECT `+sampleColumns+` FROM servers_metric_samples WHERE at < ? ORDER BY at, server_id LIMIT ?`, before, limit)
}
func DeleteSamples(ctx context.Context, tx sqlx.ExtContext, keys []Sample) error {
	for _, k := range keys {
		if err := db.Exec(ctx, tx, `DELETE FROM servers_metric_samples WHERE server_id = ? AND at = ?`, k.ServerID, k.At); err != nil {
			return err
		}
	}
	return nil
}
func PruneHourly(ctx context.Context, tx sqlx.ExtContext, before db.Time) error {
	return db.Exec(ctx, tx, `DELETE FROM servers_metric_hourly WHERE hour < ?`, before)
}
func TrafficSince(ctx context.Context, q sqlx.QueryerContext, serverID int64, from db.Time) (Traffic, error) {
	return db.Get[Traffic](ctx, q, `SELECT
		COALESCE((SELECT sum(rx_bytes) FROM servers_metric_samples WHERE server_id = ?1 AND at >= ?2), 0) +
		COALESCE((SELECT sum(rx_bytes) FROM servers_metric_hourly WHERE server_id = ?1 AND hour >= ?2), 0) AS rx,
		COALESCE((SELECT sum(tx_bytes) FROM servers_metric_samples WHERE server_id = ?1 AND at >= ?2), 0) +
		COALESCE((SELECT sum(tx_bytes) FROM servers_metric_hourly WHERE server_id = ?1 AND hour >= ?2), 0) AS tx`, serverID, from)
}
func LatestSamples(ctx context.Context, q sqlx.QueryerContext) ([]Sample, error) {
	return db.Select[Sample](ctx, q, `SELECT `+sampleColumns+` FROM servers_metric_samples s WHERE at = (SELECT max(at) FROM servers_metric_samples s2 WHERE s2.server_id = s.server_id)`)
}

// --- AI reputation checks

type AIResult struct {
	ID          int64    `db:"id"`
	ServerID    int64    `db:"server_id"`
	EndpointKey string   `db:"endpoint_key"`
	Generation  string   `db:"generation"`
	Service     string   `db:"service"`
	AttemptedAt db.Time  `db:"attempted_at"`
	ObservedAt  db.Time  `db:"observed_at"`
	IP          string   `db:"ip"`
	Family      int      `db:"family"`
	Reachable   bool     `db:"reachable"`
	HTTPStatus  int      `db:"http_status"`
	Error       string   `db:"error"`
	LookupAt    db.Time  `db:"lookup_at"`
	RawScore    *float64 `db:"raw_score"`
	Country     string   `db:"country"`
	Flags       string   `db:"flags"`
}

type AICache struct {
	IP         string  `db:"ip"`
	FetchedAt  db.Time `db:"fetched_at"`
	Reputation string  `db:"reputation"`
}

func InsertAIResult(ctx context.Context, tx sqlx.ExtContext, r AIResult) error {
	_, err := sqlx.NamedExecContext(ctx, tx, `INSERT INTO servers_ai_results (server_id, endpoint_key, generation, service, attempted_at, observed_at, ip, family, reachable, http_status, error, lookup_at, raw_score, country, flags)
		VALUES (:server_id, :endpoint_key, :generation, :service, :attempted_at, :observed_at, :ip, :family, :reachable, :http_status, :error, :lookup_at, :raw_score, :country, :flags)`, r)
	return err
}
func AIResults(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]AIResult, error) {
	return db.Select[AIResult](ctx, q, `SELECT * FROM servers_ai_results WHERE id IN (
		SELECT max(id) FROM servers_ai_results WHERE server_id = ? GROUP BY endpoint_key, generation, service
		UNION SELECT max(id) FROM servers_ai_results WHERE server_id = ? AND raw_score IS NOT NULL GROUP BY endpoint_key, generation, service
		UNION SELECT max(id) FROM servers_ai_results WHERE server_id = ? AND ip <> '' GROUP BY endpoint_key, generation, service
		UNION SELECT max(r.id) FROM servers_ai_results r WHERE r.server_id = ? AND r.ip <> '' AND r.ip <> (
			SELECT s.ip FROM servers_ai_results s WHERE s.server_id = r.server_id AND s.endpoint_key = r.endpoint_key AND s.generation = r.generation AND s.service = r.service AND s.raw_score IS NOT NULL ORDER BY s.id DESC LIMIT 1
		) GROUP BY r.endpoint_key, r.generation, r.service
	) ORDER BY id DESC`, serverID, serverID, serverID, serverID)
}
func GetAICache(ctx context.Context, q sqlx.QueryerContext, ip string) (AICache, bool, error) {
	return db.GetOpt[AICache](ctx, q, `SELECT ip, fetched_at, reputation FROM servers_ai_cache WHERE ip = ?`, ip)
}
func PutAICache(ctx context.Context, tx sqlx.ExtContext, c AICache) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_ai_cache (ip, fetched_at, reputation) VALUES (?, ?, ?) ON CONFLICT(ip) DO UPDATE SET fetched_at = excluded.fetched_at, reputation = excluded.reputation`, c.IP, c.FetchedAt, c.Reputation)
}
func AIBackoff(ctx context.Context, q sqlx.QueryerContext) (db.Time, error) {
	at, _, err := db.GetOpt[db.Time](ctx, q, `SELECT until_at FROM servers_ai_backoff WHERE id = 1`)
	return at, err
}
func SetAIBackoff(ctx context.Context, tx sqlx.ExtContext, at db.Time) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_ai_backoff (id, until_at) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET until_at = max(until_at, excluded.until_at)`, at)
}
func PruneAI(ctx context.Context, tx sqlx.ExtContext, before db.Time) (int64, error) {
	n, err := db.ExecAffected(ctx, tx, `DELETE FROM servers_ai_results WHERE attempted_at < ?`, before)
	if err != nil {
		return 0, err
	}
	m, err := db.ExecAffected(ctx, tx, `DELETE FROM servers_ai_cache WHERE fetched_at < ?`, before)
	return n + m, err
}
