-- +goose Up

-- Optional Mihomo rule-provider token directly on a routing list.
ALTER TABLE routing_lists ADD COLUMN rules_token BLOB;
ALTER TABLE routing_lists ADD COLUMN rules_token_lookup BLOB;
CREATE UNIQUE INDEX routing_lists_rules_token_lookup ON routing_lists(rules_token_lookup) WHERE rules_token_lookup IS NOT NULL;

-- Shared top-level Mihomo config.yaml templates (versioned).
CREATE TABLE routing_mihomo_templates (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id   INTEGER NOT NULL DEFAULT 1 CHECK (owner_id > 0),
    name       TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL
) STRICT;
CREATE INDEX routing_mihomo_templates_owner ON routing_mihomo_templates(owner_id);

CREATE TABLE routing_mihomo_template_versions (
    template_id INTEGER NOT NULL REFERENCES routing_mihomo_templates(id) ON DELETE CASCADE,
    number      INTEGER NOT NULL,
    content     TEXT NOT NULL,
    note        TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    PRIMARY KEY (template_id, number)
) STRICT;

-- Per-host Mihomo configs referencing a shared template, a routing list,
-- and a subscription link (by ID, no cross-module foreign key).
CREATE TABLE routing_mihomo_configs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id      INTEGER NOT NULL DEFAULT 1 CHECK (owner_id > 0),
    name          TEXT NOT NULL UNIQUE,
    template_id   INTEGER NOT NULL REFERENCES routing_mihomo_templates(id),
    list_id       INTEGER NOT NULL REFERENCES routing_lists(id),
    link_id       INTEGER NOT NULL,
    link_name     TEXT NOT NULL DEFAULT '',
    token         BLOB NOT NULL,
    token_lookup  BLOB NOT NULL UNIQUE,
    enabled       INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    created_at    TEXT NOT NULL,
    last_fetch_at TEXT,
    last_fetch_ua TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX routing_mihomo_configs_owner ON routing_mihomo_configs(owner_id);
CREATE INDEX routing_mihomo_configs_template ON routing_mihomo_configs(template_id);
CREATE INDEX routing_mihomo_configs_list ON routing_mihomo_configs(list_id);

-- +goose Down
DROP TABLE routing_mihomo_configs;
DROP TABLE routing_mihomo_template_versions;
DROP TABLE routing_mihomo_templates;
DROP INDEX routing_lists_rules_token_lookup;
ALTER TABLE routing_lists DROP COLUMN rules_token_lookup;
ALTER TABLE routing_lists DROP COLUMN rules_token;
