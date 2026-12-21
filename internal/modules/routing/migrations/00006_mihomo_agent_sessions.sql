-- +goose Up

-- A Mihomo template handed to a coding agent. Only the
-- keyed hash of the token is stored. Deleting the template deletes its sessions.
CREATE TABLE routing_mihomo_agent_sessions (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    template_id   INTEGER NOT NULL REFERENCES routing_mihomo_templates(id) ON DELETE CASCADE,
    token_lookup  BLOB NOT NULL UNIQUE,                         -- vault.Lookup(token)
    problem       TEXT NOT NULL,
    agent         TEXT NOT NULL CHECK (agent IN ('claude-code','codex','other')),
    opened_at     TEXT NOT NULL,
    expires_at    TEXT NOT NULL,
    closed_at     TEXT,
    close_reason  TEXT CHECK (close_reason IN ('expired','revoked','replaced')),
    saves         INTEGER NOT NULL DEFAULT 0,
    requests      INTEGER NOT NULL DEFAULT 0,
    minute_start  TEXT,
    minute_count  INTEGER NOT NULL DEFAULT 0,
    CHECK ((closed_at IS NULL) = (close_reason IS NULL))
) STRICT;
-- One open session per template.
CREATE UNIQUE INDEX routing_mihomo_agent_sessions_open ON routing_mihomo_agent_sessions(template_id) WHERE closed_at IS NULL;

-- +goose Down
DROP TABLE routing_mihomo_agent_sessions;
