# Architecture

## Runtime

Proxier is **one Go binary** (`proxier`) in one container, with its data in one SQLite file ([ADR 0001](./adr/0001-single-binary-sqlite-in-process-jobs.md)). It runs on a machine in Russia, usually a home server ([deployment](./deployment.md)). Only discovery uses the headless Chromium sidecar. `proxier serve` runs the HTTP server, the scheduler and every worker pool in one process. `proxier manage …` holds the one-off commands (create the first member, reset a member's password or second factor, run migrations, back up).

```mermaid
flowchart LR
    subgraph Internet
        APPS[Client apps<br/>Happ, v2RayTun, Shadowrocket, Mihomo…]
        ADMINB[Members' browsers]
        TG[Telegram Bot API]
        CF[Cloudflare API]
        CH[check-host.net]
        UP[v2fly / GitHub<br/>iplist portals]
        SRV[Proxy servers<br/>nl-1, de-1…]
    end
    subgraph gateway [reverse proxy]
        NGX[TLS for the public host]
    end
    subgraph home [Proxier's machine, Russia]
        PX[proxier serve<br/>HTTP · scheduler · workers]
        DB[(SQLite<br/>/data/proxier.db)]
        CHR[Chromium<br/>headless sidecar]
    end
    subgraph tailnet [tailnet]
        JH[Jump hosts]
        RTR[MikroTik routers]
    end
    APPS -- GET /s/token, /r/token --> NGX
    ADMINB -- HTTPS --> NGX
    NGX -- HTTP --> PX
    PX --- DB
    PX -- CDP --> CHR
    PX -- SSH, proxy tests --> SRV
    PX -- HTTPS --> TG & CF & CH & UP
    PX -- tsnet node: SSH --> JH --> RTR
```

Proxier makes every outbound connection from its own machine, so its checks see the Russian network ([ADR 0005](./adr/0005-home-is-the-russian-vantage-point.md)). That machine usually sits behind a MikroTik with selective VPN routing, so one rule holds everywhere: **traffic from Proxier to its servers must never enter the router's VPN**, or the proxy test measures the tunnel instead of the Russian path. Proxier refuses routing lists that cover a server's hostname ([routing lists](./processes/routing/routing-lists.md)).

## Platform and modules

The code is a **platform** plus **modules** ([ADR 0002](./adr/0002-modules-talk-through-ports-and-events.md)). Modules are Go packages compiled in, not runtime plugins. `modules()` in `cmd/proxier/main.go` enables them. Taking one out of that list takes its pages, jobs and tables out of use, and the modules that depend on it hide the features that needed it.

The platform provides: the HTTP server and its middleware (session, CSRF, rate limits, i18n), settings, the secret vault, the job system and scheduler, the event log and dispatcher, notification channels, the SSH client (jump hosts, pinned host keys), the tailnet node, and the shared UI shell (layout, navigation, components).

Each module registers, at startup:

| Registration | Example (servers) |
|---|---|
| Migrations for its own tables, with its own version table | `servers_*` tables |
| Routes of its area (checked against the member's grant) and public routes | `/servers/...` on `servers`; subscriptions owns `/s/{token}` |
| Navigation entries and dashboard widgets | "Servers", fleet health widget |
| Job types: the queue, the resource key, retry policy, steps | `servers.provision` on queue `provisioning` |
| Schedules (periodic jobs) with defaults that Settings can change | self-check every 5 min |
| Event types it records, with default notification on/off and message text | `server.health_changed` |
| Event subscriptions (reactions to other modules' events) | subscriptions reacts to `server.retired` |
| Settings sections | Health thresholds |
| Translations (EN, RU) | `servers.*` keys |
| Ports it provides to other modules | `EndpointCatalog`, `ProxyDialer` |

**Ports** are small Go interfaces a module exports for others to call synchronously:

| Port | Provided by | Used by | What it does |
|---|---|---|---|
| `EndpointCatalog` | servers | subscriptions | List active servers, their endpoints, connection URI parts and current health state. |
| `Rotator` | servers | subscriptions | The rotation job of a server, for a cut-off to queue in its own transaction (one server at a time). |
| `ServerHostnames` | servers | routing | Every non-retired server with its name and management and proxy hostnames, which must never be routed (the guard names the server). |
| `RoutingGuard` | routing | servers (provisioning) | Which of a new server's hostnames a routing list covers, naming the list and the service, so the form refuses them. |
| `ProxyDialer` | servers | routing (discovery) | Open connections through a chosen server's endpoint: `Dial(ctx, serverID)` returns a `servers.DialFunc` (a func type of the servers root package, so routing imports nothing else of servers) and a closer. Discovery puts its own per-run SOCKS listener in front of it. |
| `LinkIssuer` | subscriptions | router scripts, routing | Lists subscriptions and links within the passed `access.Scope`, reads one link with its current URL, and provides `Issue` to create an active link for the member without expiry inside the caller's transaction. |
| `RouterRegistrar` | routing | router scripts | The routing lists, routers and known jump hosts to choose from, one router as it is now (state, last sync, names, the key commands), each within the `access.Scope` passed, and `Register`: save a router of the generating member in awaiting setup, on a list they may change, inside the caller's transaction and return it with its address-list and DoH-forwarder names. |

A port's consumer handles its absence. Without the subscriptions module, router scripts do not offer link creation and routing cannot link or issue subscription links for Mihomo configs.

**Events** carry the asynchronous reactions (below). A module never reads another module's tables.

### Extension points

Each is an interface plus a registry, so a new kind is a new Go file, not a change to the module.

| Module | Extension point | Built | Candidates |
|---|---|---|---|
| Servers | Endpoint type: builds connection URIs, tests a connection, validates params | `vless-xhttp-tls` | VLESS Reality, Hysteria2, Trojan |
| Servers | Step kind (template steps) | `base-bootstrap`, `upload-files`, `run`, `compose-up`, `compose-down`, `wait-http` | `apt-upgrade`, `reboot` |
| Servers | Self-check kind | `compose-running`, `http-local`, `cert-expiry`, `disk-free`, `run` | — |
| Servers | File validator | `xray`, `compose`, `nginx`, `json`, `yaml`, `shell` | `caddy`, `sing-box` |
| Servers | Generated-value kind | `uuid`, `hex`, `base64`, `password` | `x25519` (Reality keys) |
| Servers | DNS provider | Cloudflare | deSEC, Hetzner DNS |
| Servers | External checker | check-host.net | Globalping, probe agents |
| Subscriptions | Format | `uri-plain`, `uri-base64`, `mihomo` | sing-box JSON |
| Routing | Source | `v2fly`, `iplist`, `url`, `custom` | antifilter, community lists |
| Routing | Target kind | `mikrotik`, `shadowrocket`, `mihomo` (rule-provider and host config) | sing-box rule-set, plain list URL |
| Routing | Discovery method | catalog lookup, headless visit | HAR import, crt.sh subdomains, router DNS-cache learning |
| Platform | Notification channel | Telegram | ntfy, email, webhook |

## Jobs

All long or remote work runs as **jobs** stored in SQLite, so they survive restarts, can be retried and cancelled, and show a live log ([ADR 0001](./adr/0001-single-binary-sqlite-in-process-jobs.md), [jobs process](./processes/platform/jobs.md)).

- **Queues** each have a worker pool with fixed concurrency:

  | Queue | Jobs | Concurrency |
  |---|---|---|
  | `provisioning` | provision, redeploy, upgrade, rotate, restart stack, update images, retire | 2 |
  | `checks` | self-check + stats, proxy test, external check, reference check | 8 |
  | `routers` | router sync, drift check, connection test | 2 |
  | `refresh` | upstream refresh, catalog refresh and index | 2 |
  | `discovery` | discovery run | 1 |
  | `notify` | Telegram delivery | 1 |
  | `maintenance` | backups, retention cleanup, expiry scan, shared-link scan | 1 |

- **States**: `queued` → `running` → `succeeded` | `failed` | `cancelled`. `interrupted` is recorded when a restart cut a job short.
- **Steps**: a job is a sequence of named steps. Step state is stored, the UI shows progress per step, and an interrupted or retried job resumes from the first step that didn't finish. Every step is written so that running it twice is harmless.
- **Resource key**: at most one running job per key (`server:12`, `router:3`). Others with the same key wait in the queue. Health checks skip a server whose resource key is busy with a mutating job.
- **Coalescing key**: enqueueing a job whose coalescing key matches a queued (not yet running) job merges into it, but only if that job has never started. If the matching job is running (or has started and waits for a retry), exactly one follow-up is queued, and further requests merge into the follow-up. Router syncs use this, so adding five services in a minute causes one sync, not five.
- **Delay**: jobs can be queued to run after a moment. Router syncs wait 5 s (`routing.sync_delay`) after the triggering change, to gather more changes.
- **Retries**: each job type declares attempts and backoff, e.g. a router sync tries 4 times (5 min, 15 min, 1 h).
- **Cancellation**: a queued job is cancelled at once. A running job gets a cancel request, and its handler stops at the next step boundary (or inside a step that supports it).
- **Logs**: each job has an ordered log (time, level, step, line), streamed live to the UI. **Redaction**: every secret value the job knows (passwords, generated values, tokens) is replaced with `•••` before a line is stored or shown.
- **Scheduler**: periodic jobs are declared by modules (name, default interval or time of day, jitter). It enqueues them and never runs two of the same schedule at once.

## Events and history

Every state change records an **event** in the same transaction as the change ([events catalog](./events.md)): time, module, type, subject (`server:12`), actor (`member:<id>`, `system`, `job:<id>`), and a payload. Events are append-only and are the activity history.

A **dispatcher** delivers committed events to subscribers after the commit: other modules' reactions, and the notifier. Delivery is at least once, tracked by a cursor per subscriber. A handler runs inside the write transaction that advances its cursor, so a reaction that only writes locally happens exactly once; any other handler must be idempotent. A subscriber seen for the first time starts at the newest event. Nothing slow or remote happens inside a transaction: a reaction that needs the network enqueues a job.

## Reconciliation

Servers and targets follow one pattern: Proxier holds the **desired state**, remembers the **applied state**, and a job makes reality match:

| Thing | Desired | Applied record | Applied by |
|---|---|---|---|
| Server stack | Template version + parameters + generated values, rendered | Rendered files of the last successful deployment | redeploy |
| Router | Per tag: the domains the routing list gives it | Per tag: domain hash and counts installed | router sync |
| Shadowrocket config | Base config + routing list rules | Rendered on request | (no remote side) |
| Mihomo rule-provider and config | Routing list domains, or shared template + routing list + subscription link | Rendered on request | (no remote side) |
| Subscription output | Subscription servers, their endpoints and health | Computed on every fetch | (no remote side) |

Comparing desired with applied gives a **plan**. A member can preview the plan before it runs (redeploy diff, router sync preview), and the job only touches what differs.

## Data

- **SQLite** in WAL mode, one file on the `/data` volume, opened by the one process. Writes go through one connection, reads through a small pool ([ADR 0001](./adr/0001-single-binary-sqlite-in-process-jobs.md)).
- **Tables are owned by modules** and prefixed by module (`servers_`, `subs_`, `routing_`, `rscripts_`, platform without a prefix). Each module has its own migrations and migration-version table.
- **No foreign keys across modules.** A row may hold another module's ID, but cleanup happens by event. For example, `server.retired` makes subscriptions drop the server from every subscription ([ADR 0002](./adr/0002-modules-talk-through-ports-and-events.md)). Foreign keys inside a module are normal.
- **Secrets are encrypted at rest** with AES-256-GCM under a master key from the environment ([ADR 0012](./adr/0012-secrets-encrypted-root-password-never-stored.md)). Lookups by secret (link tokens) use an HMAC of the token, never the token itself.
- Full entity list: [data-model.md](./data-model.md).

## HTTP routes

One listener, two kinds of routes. The prefixes are fixed, so the gateway could split them across hosts without a code change ([ADR 0006](./adr/0006-one-public-host-for-admin-and-public-urls.md)).

| Prefix | Who | Auth | Purpose |
|---|---|---|---|
| `/login`, `/logout` | members | — | Sign-in |
| `/setup/{token}` | a new member | single-use token | Choosing a password ([members](./processes/platform/members.md)) |
| `/` (everything else) | members | session cookie + CSRF + the grant of the route's area | The UI |
| `/s/{token}` | client apps | token | Link output ([fetch](./processes/subscriptions/subscription-fetch.md)) |
| `/r/{token}/{name}.conf` | Shadowrocket | token | Hosted Shadowrocket config |
| `/r/{token}/rules.txt`, `/r/{token}/rules.yaml` | Mihomo | token | Routing list domain rule-provider with `ETag` and `304` |
| `/r/{token}/{name}.yaml` | Mihomo | token | Hosted per-host Mihomo config rendered from a shared template |
| `/f/{token}` | a router | single-use token | Router script fetch URL |
| `/healthz` | monitoring | — | Liveness (DB reachable, workers alive). Reveals nothing. |

Public routes never set cookies and always send `Cache-Control: no-store` and `X-Robots-Tag: noindex`. The `/s/`, `/r/` and `/f/` routes allow 60 requests per minute per client IP in a fixed window. Requests over the limit receive `429` with `Retry-After`. Agent routes apply per-session limits.

Unknown tokens receive the same plain `404` as unknown public paths. Request and error logs mask tokens as `/s/•••` or `/r/•••/home.conf` (and `/r/•••/rules.txt` or `/r/•••/mac-mini.yaml`). Proxier accepts `X-Real-IP` only from an address in `PROXIER_TRUSTED_PROXIES`. Otherwise it uses the socket peer's address.

## Outbound connections

| To | Why | How |
|---|---|---|
| Proxy servers | provisioning, redeploys, self-checks, stats | SSH (key, pinned host key) |
| Proxy servers | proxy tests, discovery through a server | embedded xray-core client ([ADR 0009](./adr/0009-embedded-xray-core-no-docker-socket.md)) |
| Routers (via jump hosts) | sync, drift checks | SSH over the embedded tailnet node ([ADR 0008](./adr/0008-tsnet-node-for-router-reachability.md)) |
| Cloudflare API | DNS records | HTTPS, API token |
| Net.Coffee (`ip.net.coffee`) | optional reputation lookup for explicit service exit IPs; disabled by default | HTTPS, anonymous undocumented API |
| Claude / ChatGPT trace URLs and OpenAI API | optional service exit observations and API reachability | HTTPS through the selected endpoint, with no direct fallback |
| check-host.net | external checks | HTTPS API |
| Telegram Bot API | notifications, bot commands (long polling) | HTTPS |
| raw.githubusercontent.com, api.github.com, codeload.github.com | v2fly lists, catalog, reverse index | HTTPS |
| iplist portals (main, beta, russia) | iplist lists and catalog | HTTPS |
| Public DNS resolvers (1.1.1.1, 8.8.8.8) | DNS propagation wait | DNS / DoH |
| The zone's nameservers (`*.ns.cloudflare.com`) | DNS propagation wait: the record is served before a resolver is asked | DNS, port 53 (UDP, then TCP) |
| IP country lookup (`https://ipinfo.io/{ip}/country` by default) | the country suggested for a new server (its IP); the country of each network that fetched a link (the network's first address, never the person's own; once a month per network) | HTTPS; settings `servers.ip_country_url`, `subscriptions.network_country_url` (empty turns each off) |
| Reference sites (one domestic, one foreign) | reference checks | HTTPS |

## Security model (summary)

- Every signed-in route checks the member's level in its area. Queries for owned resources take an `access.Scope`. At `own`, another member's resource returns 404. New members choose their password through a single-use setup link. See [members](./processes/platform/members.md#ownership) and [ADR 0018](./adr/0018-several-members-with-per-area-access.md).
- Members can enable authenticator codes for password sign-in or use passkeys alone. Per-IP lockout covers all three methods. New-IP sign-ins and authentication changes notify the affected member. Sessions have a short idle timeout, cookies are secure, and every state change requires CSRF protection. See [sign-in](./processes/platform/sign-in.md) and [notification recipients](./processes/platform/notifications.md#recipients).
- Secrets encrypted at rest. The root password of a new VPS is kept, encrypted, only until Proxier's key is installed, then erased ([ADR 0012](./adr/0012-secrets-encrypted-root-password-never-stored.md)).
- SSH host keys are pinned on first contact. A changed key stops all work with that host until a member with `settings: manage` accepts the new key on Settings → SSH ([ADR 0007](./adr/0007-agentless-ssh-with-pinned-host-keys.md)).
- Proxier never gets the Docker socket of the machine it runs on ([ADR 0009](./adr/0009-embedded-xray-core-no-docker-socket.md)).
- Tokens are long (≥ 128 bits), random, compared through HMAC lookups, and regenerable.
- Job logs and UI never show a secret unless a member who may see it reveals it on purpose (a server's secrets need `servers: manage`).

## Observability

- Structured JSON logs (`log/slog`) to stdout.
- Job history, the event log and check results inside Proxier are the operational record.
- `/healthz` for container health checks.

## Configuration

Environment variables hold what Proxier needs before the database is readable, and the secrets that must live outside it. Everything else is in Settings, stored in the database with secrets encrypted.

| Variable | Meaning | Default |
|---|---|---|
| `PROXIER_DATA_DIR` | Database, tailnet state, backups | `/data` |
| `PROXIER_MASTER_KEY` | 32-byte key (base64) that encrypts every secret. Losing it loses the secrets. | required |
| `PROXIER_LISTEN` | HTTP listen address | `:8080` |
| `PROXIER_BASE_URL` | Public base URL for the UI and public routes | required, e.g. `https://proxier.example.com` |
| `PROXIER_TRUSTED_PROXIES` | Addresses or CIDRs whose `X-Real-IP` is believed: the reverse proxy's | empty: the TCP peer is the client |
| `PROXIER_TS_CONTROL_URL` | Control server of the tailnet, Tailscale's or a headscale | `https://controlplane.tailscale.com` |
| `PROXIER_TS_AUTHKEY` | Pre-auth key for the first tailnet login | empty: tailnet off |
| `PROXIER_TS_HOSTNAME` | Tailnet node name | `proxier` |
| `PROXIER_CHROMIUM_URL` | CDP endpoint of the sidecar | empty: headless visit off |
| `PROXIER_TELEGRAM_API_URL` | Root of the Bot API: Telegram's, a self-hosted `telegram-bot-api` or a relay | `https://api.telegram.org` |
| `PROXIER_TZ` | Display time zone | `Europe/Moscow` |
| `PROXIER_LOG_LEVEL` | Log level | `info` |

## Tech stack

| Concern | Choice | Note |
|---|---|---|
| Language | Go 1.27 | |
| Database | SQLite through `modernc.org/sqlite` (no CGO) | |
| Migrations | goose, embedded, one version table per module | |
| SSH / file upload | `golang.org/x/crypto/ssh` + SFTP | jump hosts by dialing through the first client |
| Tailnet | `tailscale.com/tsnet` (Tailscale or headscale) | [ADR 0008](./adr/0008-tsnet-node-for-router-reachability.md) |
| Proxy client | `github.com/xtls/xray-core` as a library | proxy tests, discovery dialer, xray config validation |
| Compose validation | `compose-spec/compose-go` | |
| Headless browser | Chromium sidecar (`chromedp/headless-shell`) driven over CDP | discovery only |
| Public suffix list | `golang.org/x/net/publicsuffix` | registrable-domain grouping |
| UI | templ components + htmx (SSE for live logs), plain JS for the keymap, search pop-up, reorder, code editor and charts; styles from [ui/design/tokens.css](./ui/design/tokens.css) | [ADR 0014](./adr/0014-server-rendered-ui-templ-htmx.md) |
| i18n | message catalogs per module, EN and RU | |
| Images | multi-stage Dockerfile, distroless, non-root; GitHub Actions: build, vet, test, lint and govulncheck, then push `ghcr.io/tikhonp/proxier` ([deployment](./deployment.md#images-and-ci)) | |

## Code layout

The packages, the module interfaces and the rules every change follows are in [development.md](./development.md).
