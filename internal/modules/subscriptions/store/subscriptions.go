package store

import (
	"context"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
)

type Subscription struct {
	ID             int64   `db:"id"`
	OwnerID        int64   `db:"owner_id"`
	Name           string  `db:"name"`
	Title          string  `db:"title"`
	Description    string  `db:"description"`
	Formats        db.CSV  `db:"formats"`
	DefaultFormat  string  `db:"default_format"`
	ScoreNames     string  `db:"score_names"`
	UpdateHours    int     `db:"update_hours"`
	HideUnhealthy  bool    `db:"hide_unhealthy"`
	HideStates     db.CSV  `db:"hide_states"`
	HideGraceMin   int     `db:"hide_grace_min"`
	AutoAdd        bool    `db:"auto_add"`
	AutoAddSince   db.Time `db:"auto_add_since"`
	AllUnhealthyAt db.Time `db:"all_unhealthy_at"`
	CreatedAt      db.Time `db:"created_at"`
}

const subCols = `id, owner_id, name, title, description, formats, default_format, score_names, update_hours, hide_unhealthy, hide_states, hide_grace_min, auto_add, auto_add_since, all_unhealthy_at, created_at`

func InsertSubscription(ctx context.Context, x sqlx.ExtContext, owner int64, name, title, description string, at db.Time) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO subs_subscriptions (owner_id, name, title, description, created_at) VALUES (?, ?, ?, ?, ?)`, owner, name, title, description, at)
}
func GetSubscription(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (Subscription, error) {
	return db.Get[Subscription](ctx, q, `SELECT `+subCols+` FROM subs_subscriptions WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
}
func ListSubscriptions(ctx context.Context, q sqlx.QueryerContext, scope access.Scope) ([]Subscription, error) {
	return db.Select[Subscription](ctx, q, `SELECT `+subCols+` FROM subs_subscriptions WHERE ? IN (0, owner_id) ORDER BY name, id`, scope)
}
func NameTaken(ctx context.Context, q sqlx.QueryerContext, name string, except int64) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM subs_subscriptions WHERE name = ? AND id <> ?`, name, except)
}
func UpdateSubscription(ctx context.Context, x sqlx.ExtContext, s Subscription) error {
	return db.Exec(ctx, x, `UPDATE subs_subscriptions SET name = ?, title = ?, description = ?, formats = ?, default_format = ?, update_hours = ?, hide_unhealthy = ?, hide_states = ?, hide_grace_min = ?, auto_add = ?, auto_add_since = ?, score_names = ? WHERE id = ?`,
		s.Name, s.Title, s.Description, s.Formats, s.DefaultFormat, s.UpdateHours, s.HideUnhealthy, s.HideStates, s.HideGraceMin, s.AutoAdd, s.AutoAddSince, s.ScoreNames, s.ID)
}
func DeleteSubscription(ctx context.Context, x sqlx.ExtContext, id int64) error {
	return db.Exec(ctx, x, `DELETE FROM subs_subscriptions WHERE id = ?`, id)
}
func AutoAddSubscriptions(ctx context.Context, q sqlx.QueryerContext) ([]Subscription, error) {
	return db.Select[Subscription](ctx, q, `SELECT `+subCols+` FROM subs_subscriptions WHERE auto_add = 1 ORDER BY id`)
}

type Member struct {
	SubscriptionID int64   `db:"subscription_id"`
	ServerID       int64   `db:"server_id"`
	ServerName     string  `db:"server_name"`
	Position       int     `db:"position"`
	AddedAt        db.Time `db:"added_at"`
}

func Members(ctx context.Context, q sqlx.QueryerContext, subID int64) ([]Member, error) {
	return db.Select[Member](ctx, q, `SELECT subscription_id, server_id, server_name, position, added_at FROM subs_subscription_servers WHERE subscription_id = ? ORDER BY position`, subID)
}
func AllMembers(ctx context.Context, q sqlx.QueryerContext) ([]Member, error) {
	return db.Select[Member](ctx, q, `SELECT subscription_id, server_id, server_name, position, added_at FROM subs_subscription_servers ORDER BY subscription_id, position`)
}
func SubscriptionsOfServer(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]int64, error) {
	return db.Select[int64](ctx, q, `SELECT subscription_id FROM subs_subscription_servers WHERE server_id = ? ORDER BY subscription_id`, serverID)
}
func ServerSubscriptionNames(ctx context.Context, q sqlx.QueryerContext, serverID int64) ([]string, error) {
	return db.Select[string](ctx, q, `SELECT s.name FROM subs_subscriptions s JOIN subs_subscription_servers m ON m.subscription_id = s.id WHERE m.server_id = ? ORDER BY s.name, s.id`, serverID)
}
func AddMember(ctx context.Context, x sqlx.ExtContext, subID, serverID int64, name string, position int, at db.Time) error {
	return db.Exec(ctx, x, `INSERT INTO subs_subscription_servers (subscription_id, server_id, server_name, position, added_at) VALUES (?, ?, ?, ?, ?)`, subID, serverID, name, position, at)
}
func RemoveMember(ctx context.Context, x sqlx.ExtContext, subID, serverID int64) (bool, error) {
	return db.ExecChanged(ctx, x, `DELETE FROM subs_subscription_servers WHERE subscription_id = ? AND server_id = ?`, subID, serverID)
}
func SetPositions(ctx context.Context, x sqlx.ExtContext, subID int64, serverIDs []int64) error {
	for i, id := range serverIDs {
		if err := db.Exec(ctx, x, `UPDATE subs_subscription_servers SET position = ? WHERE subscription_id = ? AND server_id = ?`, i+1, subID, id); err != nil {
			return err
		}
	}
	return nil
}
func LinkCounts(ctx context.Context, q sqlx.QueryerContext) (map[int64]int, error) {
	return db.SelectMap[int64, int](ctx, q, `SELECT subscription_id AS k, count(*) AS v FROM subs_links WHERE state <> 'deleted' GROUP BY subscription_id`)
}
func SubNames(ctx context.Context, q sqlx.QueryerContext) (map[int64]string, error) {
	return db.SelectMap[int64, string](ctx, q, `SELECT id AS k, name AS v FROM subs_subscriptions`)
}

type LinkRef struct {
	ID        int64   `db:"id"`
	Name      string  `db:"name"`
	State     string  `db:"state"`
	DeletedAt db.Time `db:"deleted_at"`
}

func LinksOf(ctx context.Context, q sqlx.QueryerContext, subID int64) ([]LinkRef, error) {
	return db.Select[LinkRef](ctx, q, `SELECT id, name, state, deleted_at FROM subs_links WHERE subscription_id = ? ORDER BY name, id`, subID)
}
func ActiveLinksOfServer(ctx context.Context, q sqlx.QueryerContext, serverID int64, now db.Time) (int, error) {
	return db.Count(ctx, q, `SELECT count(*) FROM subs_links WHERE subscription_id IN (SELECT subscription_id FROM subs_subscription_servers WHERE server_id = ?) AND state = 'active' AND (expires_at IS NULL OR expires_at > ?)`, serverID, now)
}

type SubSummary struct {
	ID      int64  `db:"id"`
	Name    string `db:"name"`
	Servers int    `db:"servers"`
}

func ListSubSummaries(ctx context.Context, q sqlx.QueryerContext, scope access.Scope) ([]SubSummary, error) {
	return db.Select[SubSummary](ctx, q, `SELECT s.id, s.name, count(m.server_id) AS servers FROM subs_subscriptions s LEFT JOIN subs_subscription_servers m ON m.subscription_id = s.id WHERE ? IN (0, s.owner_id) GROUP BY s.id ORDER BY s.name, s.id`, scope)
}
