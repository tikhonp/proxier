package store

import (
	"context"
	"database/sql"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

type Deployment struct {
	ID              int64         `db:"id"`
	ServerID        int64         `db:"server_id"`
	Kind            string        `db:"kind"`
	TemplateVersion int           `db:"template_version"`
	Params          string        `db:"params"`
	ParamsSecret    []byte        `db:"params_secret"`
	JobID           sql.NullInt64 `db:"job_id"`
	State           string        `db:"state"`
	Uploaded        bool          `db:"uploaded"`
	FilesChanged    int           `db:"files_changed"`
	StartedAt       db.Time       `db:"started_at"`
	FinishedAt      db.Time       `db:"finished_at"`
	Error           string        `db:"error"`
}

type DeployedFile struct {
	DeploymentID int64  `db:"deployment_id"`
	Path         string `db:"path"`
	Mode         int    `db:"mode"`
	SHA256       string `db:"sha256"`
	Content      []byte `db:"content"`
}

const deploymentSelect = `SELECT id, server_id, kind, template_version, params, params_secret, job_id, state, uploaded, files_changed, started_at, finished_at, COALESCE(error, '') AS error FROM servers_deployments`

func InsertDeployment(ctx context.Context, tx sqlx.ExtContext, d Deployment, at db.Time) (int64, error) {
	return db.Insert(ctx, tx, `INSERT INTO servers_deployments (server_id, kind, template_version, params, job_id, state, uploaded, files_changed, started_at) VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?)`,
		d.ServerID, d.Kind, d.TemplateVersion, d.Params, d.JobID, d.Uploaded, d.FilesChanged, at)
}
func GetDeployment(ctx context.Context, q sqlx.QueryerContext, id int64) (Deployment, error) {
	return db.Get[Deployment](ctx, q, deploymentSelect+` WHERE id = ?`, id)
}
func Deployments(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]Deployment, error) {
	return db.Select[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? ORDER BY id DESC`, serverID)
}
func LatestDeployment(ctx context.Context, q sqlx.QueryerContext, serverID int64) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? ORDER BY id DESC LIMIT 1`, serverID)
}
func RunningDeployment(ctx context.Context, q sqlx.QueryerContext, serverID int64, kind string) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND kind = ? AND state = 'running' ORDER BY id DESC LIMIT 1`, serverID, kind)
}
func FailedDeployment(ctx context.Context, q sqlx.QueryerContext, serverID int64, kind string) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND kind = ? AND state = 'failed' ORDER BY id DESC LIMIT 1`, serverID, kind)
}
func CurrentDeployment(ctx context.Context, q sqlx.QueryerContext, serverID int64) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND state = 'succeeded' AND uploaded = 1 ORDER BY id DESC LIMIT 1`, serverID)
}
func PreviousUploading(ctx context.Context, q sqlx.QueryerContext, serverID, id int64) (Deployment, bool, error) {
	return db.GetOpt[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND id < ? AND state = 'succeeded' AND uploaded = 1 ORDER BY id DESC LIMIT 1`, serverID, id)
}
func UploadedAfter(ctx context.Context, q sqlx.QueryerContext, serverID, id int64) ([]Deployment, error) {
	return db.Select[Deployment](ctx, q, deploymentSelect+` WHERE server_id = ? AND id > ? AND uploaded = 1 AND kind <> 'restore' ORDER BY id`, serverID, id)
}
func HasUploadedDeployment(ctx context.Context, q sqlx.QueryerContext, serverID int64) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM servers_deployments WHERE server_id = ? AND uploaded = 1`, serverID)
}
func SetDeploymentUploaded(ctx context.Context, tx sqlx.ExtContext, id int64, filesChanged int) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET uploaded = 1, files_changed = ? WHERE id = ?`, filesChanged, id)
}
func SetDeploymentParamsSecret(ctx context.Context, tx sqlx.ExtContext, id int64, blob []byte) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET params_secret = ? WHERE id = ?`, blob, id)
}
func FinishDeployment(ctx context.Context, tx sqlx.ExtContext, id int64, state, errText string, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = ?, finished_at = ?, error = NULLIF(?, '') WHERE id = ? AND state = 'running'`, state, at, errText, id)
}
func FailRunningDeployments(ctx context.Context, tx sqlx.ExtContext, jobID int64, errText string, at db.Time) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = 'failed', finished_at = ?, error = ? WHERE job_id = ? AND state = 'running'`, at, errText, jobID)
}
func ReopenDeployment(ctx context.Context, tx sqlx.ExtContext, serverID, jobID int64, kind string) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = 'running', job_id = ?, error = NULL, finished_at = NULL WHERE id = (SELECT id FROM servers_deployments WHERE server_id = ? AND kind = ? AND state = 'failed' ORDER BY id DESC LIMIT 1)`, jobID, serverID, kind)
}
func ReopenDeploymentByID(ctx context.Context, tx sqlx.ExtContext, id, jobID int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_deployments SET state = 'running', job_id = ?, error = NULL, finished_at = NULL WHERE id = ? AND state = 'failed'`, jobID, id)
}
func SetServerParams(ctx context.Context, tx sqlx.ExtContext, id int64, version int, params string, paramsSecret []byte) error {
	return db.Exec(ctx, tx, `UPDATE servers_servers SET template_version = ?, params = ?, params_secret = ? WHERE id = ? AND state = 'active'`, version, params, paramsSecret, id)
}
func DeployedFiles(ctx context.Context, q sqlx.QueryerContext, deploymentID int64) ([]DeployedFile, error) {
	return db.Select[DeployedFile](ctx, q, `SELECT deployment_id, path, mode, sha256, content FROM servers_deployed_files WHERE deployment_id = ? ORDER BY path`, deploymentID)
}
func ReplaceDeployedFiles(ctx context.Context, tx sqlx.ExtContext, deploymentID int64, files []DeployedFile) error {
	if err := db.Exec(ctx, tx, `DELETE FROM servers_deployed_files WHERE deployment_id = ?`, deploymentID); err != nil {
		return err
	}
	for _, f := range files {
		if err := db.Exec(ctx, tx, `INSERT INTO servers_deployed_files (deployment_id, path, mode, sha256, content) VALUES (?, ?, ?, ?, ?)`, deploymentID, f.Path, f.Mode, f.SHA256, f.Content); err != nil {
			return err
		}
	}
	return nil
}

// --- generated values rotation

func SetPending(ctx context.Context, tx sqlx.ExtContext, serverID int64, key string, sealed []byte) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_generated_values SET pending = ? WHERE server_id = ? AND key = ? AND pending IS NULL`, sealed, serverID, key)
}
func CommitPending(ctx context.Context, tx sqlx.ExtContext, serverID int64, at db.Time) ([]string, error) {
	keys, err := db.Select[string](ctx, tx, `SELECT key FROM servers_generated_values WHERE server_id = ? AND pending IS NOT NULL ORDER BY key`, serverID)
	if err != nil {
		return nil, err
	}
	return keys, db.Exec(ctx, tx, `UPDATE servers_generated_values SET value = pending, pending = NULL, rotated_at = ? WHERE server_id = ? AND pending IS NOT NULL`, at, serverID)
}
func ClearPending(ctx context.Context, tx sqlx.ExtContext, serverID int64) error {
	return db.Exec(ctx, tx, `UPDATE servers_generated_values SET pending = NULL WHERE server_id = ? AND pending IS NOT NULL`, serverID)
}

// --- rollouts

type Rollout struct {
	ID         int64   `db:"id"`
	TemplateID int64   `db:"template_id"`
	ToVersion  int     `db:"to_version"`
	State      string  `db:"state"`
	CreatedAt  db.Time `db:"created_at"`
	CreatedBy  string  `db:"created_by"`
	FinishedAt db.Time `db:"finished_at"`
}

type RolloutItem struct {
	RolloutID    int64         `db:"rollout_id"`
	Position     int           `db:"position"`
	ServerID     int64         `db:"server_id"`
	FromVersion  int           `db:"from_version"`
	Params       string        `db:"params"`
	ParamsSecret []byte        `db:"params_secret"`
	State        string        `db:"state"`
	JobID        sql.NullInt64 `db:"job_id"`
	Error        string        `db:"error"`
}

const (
	rolloutSelect = `SELECT id, template_id, to_version, state, created_at, created_by, finished_at FROM servers_rollouts`
	itemSelect    = `SELECT rollout_id, position, server_id, from_version, params, params_secret, state, job_id, COALESCE(error, '') AS error FROM servers_rollout_items`
)

func InsertRollout(ctx context.Context, tx sqlx.ExtContext, templateID int64, toVersion int, by string, at db.Time) (int64, error) {
	return db.Insert(ctx, tx, `INSERT INTO servers_rollouts (template_id, to_version, state, created_at, created_by) VALUES (?, ?, 'running', ?, ?)`, templateID, toVersion, at, by)
}
func InsertRolloutItem(ctx context.Context, tx sqlx.ExtContext, it RolloutItem) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_rollout_items (rollout_id, position, server_id, from_version, params, params_secret, state, error) VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		it.RolloutID, it.Position, it.ServerID, it.FromVersion, it.Params, it.ParamsSecret, it.State, it.Error)
}
func GetRollout(ctx context.Context, q sqlx.QueryerContext, id int64) (Rollout, error) {
	return db.Get[Rollout](ctx, q, rolloutSelect+` WHERE id = ?`, id)
}
func RolloutItems(ctx context.Context, q sqlx.QueryerContext, id int64) ([]RolloutItem, error) {
	return db.Select[RolloutItem](ctx, q, itemSelect+` WHERE rollout_id = ? ORDER BY position`, id)
}
func RolloutItemForJob(ctx context.Context, q sqlx.QueryerContext, rolloutID, jobID int64) (RolloutItem, bool, error) {
	return db.GetOpt[RolloutItem](ctx, q, itemSelect+` WHERE rollout_id = ? AND job_id = ?`, rolloutID, jobID)
}
func SetRolloutItem(ctx context.Context, tx sqlx.ExtContext, rolloutID int64, position int, state string, jobID int64, errText string) error {
	return db.Exec(ctx, tx, `UPDATE servers_rollout_items SET state = ?, job_id = CASE WHEN ? = 0 THEN job_id ELSE ? END, error = NULLIF(?, '') WHERE rollout_id = ? AND position = ?`,
		state, jobID, jobID, errText, rolloutID, position)
}
func SetRolloutState(ctx context.Context, tx sqlx.ExtContext, id int64, state string) error {
	return db.Exec(ctx, tx, `UPDATE servers_rollouts SET state = ? WHERE id = ?`, state, id)
}
func FinishRollout(ctx context.Context, tx sqlx.ExtContext, id int64, at db.Time) (bool, error) {
	return db.ExecChanged(ctx, tx, `UPDATE servers_rollouts SET finished_at = ? WHERE id = ? AND finished_at IS NULL`, at, id)
}
func ListRollouts(ctx context.Context, q sqlx.QueryerContext, limit int) ([]Rollout, error) {
	return db.Select[Rollout](ctx, q, rolloutSelect+` ORDER BY id DESC LIMIT ?`, limit)
}
