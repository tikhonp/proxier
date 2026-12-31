# Data model

The logical model: entities, their important fields and relations. The exact columns are in each module's migrations. Each module owns its tables. References across modules are plain IDs without foreign keys, cleaned up by events ([ADR 0002](./adr/0002-modules-talk-through-ports-and-events.md)). Fields marked 🔒 are encrypted at rest ([ADR 0012](./adr/0012-secrets-encrypted-root-password-never-stored.md)).

## Platform

| Entity | Important fields | Notes |
|---|---|---|
| **Member** | id, username (unique ignoring case among the members not removed), password hash (none until setup), language, WebAuthn user handle (32 random bytes), jobs seen at, Telegram chat ID and title (empty for none), created, created by (an actor), password changed, removed, removed by | Every account. Things in the owned areas name their owner by member ID (`owner_id`, no foreign key across modules: [ownership](./processes/platform/members.md#ownership)); rows from before members belong to member 1, and a removed member's go to the heir. IDs are never reused: actors in history name members as `member:<id>`. The admin from before members is member 1. A removed member keeps the row (so history names them) and nothing else: no sessions, passkeys, app, levels or setup link. |
| **Member access** | member, area, level | One row per area; no row is `none`. A CHECK lists each area's levels ([members](./processes/platform/members.md)). |
| **Setup link** | member, token lookup (HMAC, unique), token 🔒 (erased when the link ends), created, created by, expires (24 h), ended, end reason (used / replaced / removed) | At most one open per member. Works only while its member is in and has no password. |
| **Authenticator app** (`totp`) | member, secret 🔒, created, last used step | One row per member while it is on. The last used 30 s step makes every code single-use. |
| **Passkey** | member, credential id (unique across members), name, credential (public key, signature counter, flags, as go-webauthn's JSON), created, last used | Any number per member. |
| **Session** | id (stored hashed), member, created, last seen, idle expiry, absolute expiry, IP, user agent | Ended by sign-out, password change or reset, "sign out everywhere", `reset-2fa`, the member's removal. |
| **Sign-in attempt** | IP, time, success, member (none for an unknown username) | Feeds the lockout (per IP) and the "new IP" notification (per member). Kept 30 days. |
| **Setting** | key, value (🔒 when secret), updated | Typed, grouped by module. |
| **Known host** | address (`host:port`), key type, public key, fingerprint, first seen, accepted, subject (`server:12`, `router:3`, `jump:…`) | Pinned SSH host keys. |
| **Job** | id, queue, type, resource key, coalescing key, state, payload (secret parts 🔒), attempt / max attempts, run after, lease until, created by (`member:<id>` / schedule / event), retry of, quiet, merged (count of merged requests), boot id, subject, started, finished, error | Coalescing key is unique per type. A clean quiet job (check rounds) is deleted after 24 h. |
| **Job step** | job, index, name, state, started, finished, error | Progress and resume. |
| **Job log line** | job, sequence, time, level, step, text (already redacted) | |
| **Event** | id, time, module, type, subject type + id, actor, payload | Append-only. |
| **Subscriber cursor** | subscriber name, last delivered event id | At-least-once delivery. |
| **Notification rule** | member, event type, enabled | Each member's own. Defaults come from [events.md](./events.md). A row exists only where the member's choice differs from the default; setting it back deletes the row. The rules from before members are member 1's. |
| **Telegram chat** | chat ID, type (private / group / supergroup / channel), title, @name, heard at | The chats the bot heard from, the newest 100, for **Detect chat**: the bot confirms every update it reads, so Telegram no longer holds them. Bookkeeping, no events. |
| **Notification** | event, channel, member (the recipient), language, message (JSON: emoji, title, body, link, button), state (queued / sent / failed), attempts, last error, job, created at, sent at | Proxier queues one message per event, channel and recipient in the recipient's language. Neither the event nor the member has a foreign key. The notification keeps its text if Proxier deletes the event. See [retention](#retention). |
| **Schedule** | name, enabled, next run, last run, last job, skips | Run-time state only. The interval or time of day is declared in code (a setting may override it), so it isn't stored. |

## Servers

```mermaid
erDiagram
    TEMPLATE ||--o{ TEMPLATE_VERSION : publishes
    TEMPLATE ||--o| TEMPLATE_DRAFT : edits
    TEMPLATE_VERSION ||--o{ TEMPLATE_FILE : contains
    TEMPLATE_VERSION ||--o{ SERVER : builds
    SERVER ||--o{ GENERATED_VALUE : holds
    SERVER ||--o{ ENDPOINT : exposes
    SERVER ||--o{ DEPLOYMENT : "is deployed by"
    DEPLOYMENT ||--o{ DEPLOYED_FILE : rendered
    SERVER ||--o{ DNS_RECORD : owns
    SERVER ||--o{ CHECK_RESULT : "is checked by"
    SERVER ||--o{ PREVIOUS_IP : keeps
    PREVIOUS_IP ||--o{ PREVIOUS_IP_RESULT : "is tested by"
    SERVER ||--o{ METRIC_SAMPLE : reports
```

| Entity | Important fields | Notes |
|---|---|---|
| **Template** | slug (unique), name, description, default version, archived | |
| **Template draft** | template, manifest, files, based on version, updated | At most one per template. |
| **Template version** | template, number (1, 2, …), manifest, notes, published at | Immutable. |
| **Template file** | version, path, content, mode, validator | Paths relative, no `..`. |
| **Server** | country, number, name (unique forever), IP, IP changed at, SSH port, `access_mode` with values `password` or `key`, `ssh_user`, `setup` with values `full` or `minimal`, management hostname, proxy hostname, record made by hand, lifecycle state, template version, parameters, health state, health since, health detail, checks paused until, notes, created / activated / retired | The country is an ISO 3166-1 alpha-2 code (`NL`); its name and flag are derived, never stored. The name is `<prefix>-<number>`, the prefix the country's code in lower case (a server created when servers had locations keeps its location's code, `ams-1`); the next number is one more than the highest its prefix has used ([ADR 0015](./adr/0015-servers-have-a-country-not-a-location.md)). The old locations are kept as JSON in `servers_meta` (`locations.archive`) only so the migration can be rolled back. No two non-retired servers share an IP, as their IP or a previous one. Nor do they share a hostname, whether it came from the hostname pattern or a member typed it in the new-server form. **Record made by hand** (`manual_dns`) marks a typed hostname in none of the Cloudflare zones: the member manages its A record. Proxier checks the record unless provisioning's `skip_dns` option is set. That option belongs to the job payload, not the server row. IP changes still check the record. Checks older than **IP changed at** don't count in the verdict ([IP change](./processes/servers/ip-change.md)). |
| **Additional address** | server, position (2, 3…; 1 is the primary address), IP (unique per server), hostname (unique per server), created | Another IP on the same machine with its own client-facing hostname. Templates see the primary address and the additional ones as `.Addresses`; an endpoint binds by position with `address`. Proxier writes, checks and deletes no DNS record for it: the member does. Only the last one can be removed, so positions never shift. |
| **Generated value** | server, key, value 🔒, pending 🔒, created, rotated | Kept for the server's life. Rotation puts the new value in `pending`; it replaces `value` only when the new ones passed the proxy test. Everything that serves a credential reads `value`. |
| **Endpoint** | server, key (stable across versions), endpoint type, host, port, params 🔒, display name, position | Refreshed on every deployment from the manifest's `endpoints`. |
| **Deployment** | server, kind (provision / redeploy / upgrade / params / rotate / restore / restart / images / reboot), template version, job, state, `uploaded`, started, finished | `uploaded` is 1 when the deployment uploaded files (it has deployed files). A server's **current files** are those of its latest succeeded deployment with `uploaded = 1`: a restart, an image update or a reboot uploads nothing and leaves them as they are. |
| **Deployed file** | deployment, path, sha256, content 🔒 | Used to diff the next deployment. A deployment also keeps, sealed, the secret parameters and generated values its files were rendered with, so the Stack tab can mask an old deployment after a rotation. |
| **Rollout** | template, target version, state (running / done / stopped / cancelled), created / finished; items: server, position, version before, state (waiting / running / done / failed / skipped), job, parameters asked before the start (secret ones 🔒) | A rolling upgrade. One item runs at a time; an event subscriber starts the next. |
| **DNS record** | server, provider, zone, name, type, content, provider record id | Only records Proxier created. |
| **Check result** | server, endpoint (proxy tests), kind (self / proxy / external / reference), vantage point, time, ok, timings, detail | Retention 30 days. |
| **Previous IP** | server, IP (unique), since (when it stopped being the server's IP), state (unknown / works / fails), state since, candidate and its count | An IP a server left and still answers on, proxy-tested from home. Deleted by **Forget**, by switching back to it and by retirement. |
| **Previous IP result** | previous IP, time, ok, class (the first failing endpoint's), inconclusive, detail (per endpoint: timings or the error) | Retention 30 days; deleted with its previous IP. |
| **Metric sample** | server, time, load, CPU %, memory used/total, disk used/total, rx/tx bytes since the previous sample, uptime | Raw 7 days, hourly rollups 90 days. |
| **AI check attempt** | server, endpoint key, configuration generation, service, attempt and observation times, public exit IP and address family, HTTP status, reachability, error, reputation lookup time, nullable raw score, country, nullable reputation flags | Retention 30 days. Current reads separate the latest attempt, latest observation and latest successful lookup. Configuration changes invalidate historical scores. |
| **AI reputation cache** | exact IP, lookup time, parsed reputation | Shared across endpoints and services for 24 hours; rows expire after 30 days. |
| **AI API cooldown** | next permitted lookup time | Shared durable `Retry-After` deadline. Cache hits remain usable. |

## Subscriptions

```mermaid
erDiagram
    SUBSCRIPTION ||--o{ SUBSCRIPTION_SERVER : includes
    SUBSCRIPTION ||--o{ LINK : "is served by"
    LINK ||--o{ FETCH : records
    LINK ||--o{ CUTOFF : "is cut off by"
    CUTOFF ||--o{ CUTOFF_ITEM : rotates
```

| Entity | Important fields | Notes |
|---|---|---|
| **Subscription** | owner (a member), name (unique, exact match, whoever owns it), title (shown in apps), description, default format, allowed formats (defaults to `uri-plain`, `uri-base64`, `mihomo`; `uri-plain` default), score name mode, update interval (hours), hide unhealthy (on/off, which states, grace minutes), add new servers automatically + since when it is on, when `all_unhealthy` was last raised, created | |
| **Subscription server** | subscription, server (ID from servers), server name (a copy made when it was added: names never change or get reused), position (dense 1…n), added | Order is the order apps show. A member the catalog no longer serves stays, "not in service", until its retirement removes it. |
| **Link** | owner (a member), subscription, name (unique among links that aren't deleted), note, token 🔒 + token HMAC (unique), state (active / disabled / deleted), expiry (the first moment it is expired), language, format override, alert thresholds (override), alerts muted, when it was last alerted / warned of expiry / told it expired, created, disabled at, deleted at, last fetch (time, app, network) | Deleted links keep their token for the tombstone period ([link lifecycle](./processes/subscriptions/link-lifecycle.md)) even if their subscription is deleted; after the period ends the token is erased. |
| **Fetch** | link, time, IP, network (IPv4 /24 or IPv6 /48), user agent, app, format (one of the subscription formats, or `page` for the link's page in a browser), outcome (ok / stub-disabled / stub-expired / stub-deleted / stub-empty) | Retention: the `subscriptions.fetch_retention` setting (90 days). |
| **Network country** | network, country (empty when unknown), looked up | Looked up by the network's first address, once a month. |
| **Cut-off** / **cut-off item** | link, created, by / position, server (ID + name), state (waiting / running / done / failed / skipped), rotation job, error | One rotation at a time per cut-off. |

## Routing

```mermaid
erDiagram
    SERVICE ||--o{ SNAPSHOT : fetches
    SERVICE ||--o{ CUSTOM_DOMAIN : "has (custom only)"
    ROUTING_LIST ||--o{ LIST_SERVICE : contains
    SERVICE ||--o{ LIST_SERVICE : "belongs to"
    ROUTING_LIST ||--o{ ROUTER : "is followed by"
    ROUTING_LIST ||--o{ SHADOWROCKET_CONFIG : "is followed by"
    ROUTING_LIST ||--o{ MIHOMO_CONFIG : "is followed by"
    ROUTER ||--o{ APPLIED_TAG : holds
    ROUTER ||--o{ ROUTER_SYNC : "is synced by"
    SHADOWROCKET_CONFIG ||--o{ BASE_CONFIG_VERSION : has
    MIHOMO_TEMPLATE ||--o{ MIHOMO_TEMPLATE_VERSION : has
    MIHOMO_TEMPLATE ||--o{ MIHOMO_AGENT_SESSION : has
    MIHOMO_TEMPLATE ||--o{ MIHOMO_CONFIG : renders
    DISCOVERY_RUN ||--o{ DISCOVERED_HOST : finds
```

Tables `routing_*`. The module's first migration inserts "Main" as the default list.

Lists, routers, Shadowrocket configs, Mihomo templates, Mihomo configs, imports and discovery runs have an **owner**, `owner_id`: a member (no foreign key, the members are the platform's; migration 00003 gave every existing row member 1, the column's default only for those rows). A service's `owner_id` is a member for a custom service and 0 for the shared ones (`v2fly`, `iplist`, `url`); two triggers hold custom ⇔ owner > 0, which `ALTER TABLE` can't add as a check. Every query a member's request makes takes an `access.Scope` and keeps a row with `? IN (0, owner_id)` ([members](./processes/platform/members.md)).

| Entity | Important fields | Notes |
|---|---|---|
| **Catalog source** | source (`v2fly`, `iplist:main`, `iplist:beta`, `iplist:russia`), generation in force, refreshed, revision (v2fly commit), entries, consecutive failures, failing since, last error, notified | Each source writes its rows as a new **generation** and then switches to it in one short transaction; only the generation in force is read. |
| **Catalog entry** | source, generation, kind (v2fly list / iplist site / iplist group), name (the tag), group (of a site), sites (of a group), domains (includes resolved) | Search. |
| **Catalog domain** | source, generation, name (list or site), domain, suffix or exact, attributes (v2fly) | Reverse index for discovery's catalog lookup. |
| **Catalog include** | generation, list, included list, filter (`@ads`, `@-cn`) | Names the lists that hold a domain through an include. |
| **Service** | owner (custom; 0 shared), tag (unique across every member), source (`v2fly` / `iplist` / `url` / `custom`), selector (the stored spelling; empty for custom), name (custom), description, origin (custom: '' / discovery / import / router), last checked, last error, consecutive failures, failing notified | The accepted snapshot is found by its status, not stored here. |
| **Snapshot** | service, status (accepted / superseded / rejected), selector, portal and kind (iplist: site or group), suffix and exact names (sorted text, newline-joined), skipped entries (JSON), counts, hash, added / removed (against the accepted one before), rejection reason and percent lost, forced by, made by the daily round, dismissed, fetched, accepted | Exactly one accepted snapshot per service (a partial unique index). Snapshots are text, never one row per name. |
| **Custom domain** | service, domain (punycode), exact, note (≤ 200) | Custom services only. Each save that changes the names also writes a snapshot. |
| **Routing list** | owner, name, description, default, optional `rules_token` 🔒 + `rules_token_lookup` (HMAC, unique when set) | Exactly one default, every member's start. When `rules_token` is set, the list serves `/r/{token}/rules.txt` and `/r/{token}/rules.yaml`. |
| **List service** | list, service, position (dense, 1..n), added | Position breaks ties in domain ownership ([ADR 0013](./adr/0013-one-owner-service-per-domain.md)). A service in a list can't be deleted. |
| **Router** | owner, name, routing list, state (awaiting / active / paused / removing), host, port, user, jump host (host, port, user), first hop through the tailnet, address-list name, DoH-forwarder name, RouterOS version, board, connected, last seen, last sync (time, result, error), consecutive failures, failure notified, drift (tags, checked), unmanaged tags notified, untagged and infra-pin counts at the last read, awaiting until, created by | |
| **Applied tag** | router, tag, entries hash, suffix and exact counts, applied at | What Proxier last installed. |
| **Unmanaged tag** | router, tag, entries, names (JSON, ≤ 5 000), first and last seen, ignored | Tags on a router Proxier never installed. |
| **Router sync** | router, job, kind (sync / preview / drift / removal), trigger, state, failed step and hop, error, read at, plan (JSON), script (preview), added / updated / removed / unchanged / recorded counts, drift, times | |
| **Router test** | owner (the member who started it), router (none for the add form), the connection tested, job, state (running / passed / warned / failed / confirm), checks (JSON), the key to confirm (hop, address, key, fingerprint), version, board, error, times | Test connection runs. A saved router's test is read by whoever reads the router; one of the add form only within its starter's scope, since it shows a host and its fingerprints. |
| **Shadowrocket config** | owner, name (also the file name), routing list, rule policy (default `PROXY`), token 🔒 + HMAC, enabled, created, last fetch (time, user agent) | |
| **Base config version** | config, number, content, note, created | |
| **Shadowrocket fetch** | config, time, IP, user agent | Retention 90 days. |
| **Agent session** (Shadowrocket) | config, token lookup (HMAC; the token itself is never stored), problem, agent, opened, expires, closed and why (expired / revoked / replaced), saves, request counters | At most one open per config. Deleted with its config. |
| **Mihomo template** (`routing_mihomo_templates`) | owner, name (unique), created | Shared versioned `config.yaml` template. Deleted only while no Mihomo config uses it. |
| **Mihomo template version** (`routing_mihomo_template_versions`) | template, number (1, 2, ...), content, note, created | Immutable YAML snapshot, deleted on cascade with its template. |
| **Mihomo agent session** (`routing_mihomo_agent_sessions`) | template, token lookup HMAC, problem, agent, opened, expires, closed, reason, saves, request counters | One open session per template. Deleting the template deletes its sessions. |
| **Mihomo config** (`routing_mihomo_configs`) | owner, name (unique file stem without `.yaml`), template, routing list, link (ID from subscriptions and cached `link_name`, no cross-module foreign key), token 🔒 + token lookup (HMAC, unique), enabled, created, last fetch (time, user agent) | Per-host `config.yaml` served at `/r/{token}/{name}.yaml`. Stores only the latest fetch time and user agent, with no fetch log table. |
| **Import** | owner, state (preview / running / done / failed), routing list, rows (JSON), ignored keys, fetched base config and its URL, Shadowrocket choice and outcome (JSON), service lists that failed (JSON), job, times | Never the imported file's text. |
| **Discovery run** | owner, input, URL visited, host, registrable domain, via (direct / server / auto), server (ID from servers, and its name), depth, state, job, title, suggestions (JSON), visits (JSON), capped, error, created, finished | Retention 30 days; screenshots are files under the data directory. |
| **Discovered host** | run, hostname, registrable domain, class (first-party / CDN / tracker / third-party / IP literal), requests, failure on the direct visit, the visits that saw it | |

## Router scripts

| Entity | Important fields | Notes |
|---|---|---|
| **Router script** | name (unique), slug (unique, fixed once a version exists), description, current version (none before the first publish), archived, created | Deleted only while no generation was made from it. |
| **Router script draft** | script (at most one), body, based on version (none for a new script), revision (from 1, +1 per changing save), updated at and by | A save with an old revision is refused (another tab saved). |
| **Agent session** (router scripts) | script, token lookup (HMAC; the token itself is never stored), problem, context (whether the diff was included), agent, opened, expires, closed and why (expired / revoked / published / discarded / replaced), saves, request counters | At most one open per script. Deleted with its script. |
| **Router script version** | script, number (from 1, no gaps), body byte for byte, its SHA-256, the warnings confirmed at publish (JSON), notes, published at and by | Immutable. Nothing else derived from the body is stored: parameters are parsed from it on demand. |
| **Generation** | owner (a member; its fetch URLs follow it), script and version, router name, file name, values (JSON of the non-secret ones), secrets (🔒 one sealed JSON of the `@secret` values and the link's URL), changed parameters, link (ID and name from subscriptions, created or not), router (ID from routing, registered or not), the key fingerprint a `@fill proxier-ssh-key` got, created at and by | Immutable. The file is never stored: it is the version filled with the values whenever it is downloaded or fetched. Its version reference keeps the script from being deleted. |
| **Fetch URL** | generation, token (🔒 sealed, erased when the URL ends) and its lookup, state (waiting / used / expired / replaced), created, expires, ended, the IP and user agent of the fetch that used it | Single use; at most one waiting per generation. |

## Retention

| Data | Kept |
|---|---|
| Events | forever (they are small; a prune setting exists) |
| Jobs and logs | 24 hours for quiet jobs that succeeded on their first attempt, 90 days for failed jobs, 30 days for other finished jobs |
| Check results and previous IP results | 30 days |
| Metric samples | raw 7 days, hourly 90 days |
| Notifications | 90 days after creation. Pending deliveries keep their messages. A failed group expires 90 days after its newest notification. |
| Link fetches | `subscriptions.fetch_retention` (default 90 days), pruned by the expiry scan every 15 minutes |
| Network countries (of fetching networks) | 30 days; an unknown one (lookup off or failed) 1 day, so it is looked up again |
| Deleted links (tombstones) | the row forever; the token is erased once `subscriptions.tombstone` (default 30 days) has passed |
| Shadowrocket fetches | 90 days, by the daily `routing.prune` job |
| mtvpn imports (preview and result) | 30 days, by the daily `routing.prune` job (a running one is kept) |
| Superseded snapshots | 90 days after they were fetched (the accepted one forever), by the daily `routing.prune` job |
| Rejected snapshots | 90 days after they were fetched once settled (dismissed, or older than the accepted snapshot, or no longer the newest rejection); the one waiting for a decision is kept |
| Catalog generations | only the one in force; the previous one is deleted right after a refresh switches, a cut-short one by the next refresh (and by the prune job while no catalog refresh runs) |
| Discovery runs | 30 days, with their screenshot files (`<data dir>/discovery/<run>/`), by the daily `routing.prune` job: the directory first, then the row; a directory without a run goes too |
| Router script generations and their fetch URLs | forever (a few rows per router); a fetch URL's token is erased the moment the URL ends (used, expired, replaced), so none outlives its hour |
| Sign-in attempts | 30 days |
| Backups | 14 daily snapshots |
| Deployments and deployed files of retired servers | forever (sealed, never shown) |
