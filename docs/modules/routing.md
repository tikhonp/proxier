# Routing

The routing module decides which domains go through the VPN and keeps every target in sync: MikroTik routers over SSH, hosted Shadowrocket configs, routing list Mihomo rule-providers, and hosted per-host Mihomo configs. It took over from `mtvpn.py`, the copyparty uploads and the hosted service-list files.

## What became of mtvpn

| mtvpn | Proxier |
|---|---|
| `services:` and `service_lists:` in `mtvpn.yaml`, plus hosted selector lists | **Routing lists** in the UI. Several, one default ([routing lists](../processes/routing/routing-lists.md)). |
| Selectors `iplist:…`, `v2fly:…`, URLs, `<tag>=<url>`, bare names | The same selectors, the same tag rules ([domain sources](../integrations/domain-sources.md)). |
| Your own domain lists as files on copyparty | **Custom services**, edited in Proxier. |
| `search`, `domains` | The catalog search page and the service preview ([catalog search](../processes/routing/catalog-search.md)). |
| `add`, `update`, `remove`, `--prune` | Automatic **sync** whenever a list, a service or a snapshot changes. Proxier removes tags it installed when they leave the list. Tags it never installed are reported, never deleted. |
| `update` run by hand | A **daily refresh** with safety checks and a digest ([upstream refresh](../processes/routing/upstream-refresh.md)). |
| `list -v` | The router page: what is installed, by tag, compared with what should be. **Drift** is detected and repaired. |
| `-n` dry run | **Preview sync**: the plan and the exact RouterOS script, before or instead of running. |
| `-r JUMPHOST:HOST` | A router's connection: host, user, optional jump host, over the tailnet. |
| `shadowrocket` + copyparty PUT | A **hosted Shadowrocket config** at a secret URL, always current ([Shadowrocket config](../processes/routing/shadowrocket-config.md)). |
| — | **Discovery**: type a website, get its domains ([discovery](../processes/routing/domain-discovery.md)). |
| — | History of every snapshot with diffs, notifications, a one-time [import of `mtvpn.yaml`](../processes/routing/mtvpn-import.md). |

Router-side behaviour stays **compatible with mtvpn**: same object types, same tags, same `mtvpn:` infra pins, same address-list and forwarder names. A router mtvpn managed needs no migration ([ADR 0010](../adr/0010-router-contract-stays-mtvpn-compatible.md)).

## Sources and selectors

A **service** is a named set of domains from one **source**. Sources are pluggable. There are four:

| Source | Selector | Notes |
|---|---|---|
| `v2fly` | `v2fly:anthropic` | Lists from `v2fly/domain-list-community`, with `include:` followed recursively. `regexp:` and `keyword:` lines are skipped (RouterOS can't express them) and reported. |
| `iplist` | `iplist:youtube.com` (a site), `iplist:apple` (a group), `iplist:beta:cloudflare.com` (portal pinned) | Three near-disjoint portals tried in order: main, beta, russia. An unreachable portal is never treated as "not found". |
| `url` | `https://…`, or `mine=https://…` to name the tag | Any list in v2fly or plain format. |
| `custom` | — (made in Proxier) | Domains edited in the UI. |

A bare name (`anthropic`) means `v2fly:anthropic`, as in mtvpn. The UI always spells selectors with their prefix. Full grammar, tag rules and source quirks: [domain sources](../integrations/domain-sources.md).

## Services

- Every service has a **tag**, which is its identity on routers (`comment=`) and is unique across services. Tags are `[a-z0-9][a-z0-9._!-]{0,62}`, never empty and never `telegram-cidr`. It is the selector without the source prefix (`v2fly:anthropic` → `anthropic`). URL sources take the named tag, the iplist query value, or the file name without its extension. A custom service's tag is chosen at creation (a slug of its name) and can be renamed. A rename makes every router replace the old tag with the new one. A custom service also records its **origin**: made in the editor, by Discover, by the mtvpn import or adopted from a router.
- Selectors are stored with their prefix (`v2fly:anthropic`). An iplist selector found on a portal other than main is stored pinned to it (`iplist:beta:apple`).
- Adding a selector whose tag is already taken doesn't create a second service. Proxier offers to **switch the source** of the existing one instead, e.g. from `iplist:apple` to `iplist:beta:apple`, or from `v2fly:youtube` to `youtube=https://…/my-youtube.txt`. Naming a URL with another tag makes a new service.
- A service's domains are a **snapshot**: suffix domains (they cover subdomains) and exact domains, plus the entries that were skipped and why. The newest **accepted** snapshot is what targets get. Upstream services are refreshed daily. A custom service gets a new snapshot every time it is saved.
- The **service page** shows the selector, source and portal, tag, counts, last check, the domain list (filterable, suffix and exact marked), the skipped entries, the snapshot history with diffs, the routing lists it's in, and which of its domains another service in the same lists already owns.
- A service can be removed from Proxier only when no routing list contains it.

Flows: [service management](../processes/routing/service-management.md).

## Catalog

The **catalog** indexes every selector the upstream sources offer: v2fly list names and iplist sites and groups per portal. It is refreshed daily and on demand. It also has a **reverse index** from domain to the selectors that contain it, used by discovery's catalog lookup ("claude.ai is in `v2fly:anthropic`"). Search and the index: [catalog search](../processes/routing/catalog-search.md).

## Discovery

Type a website. Proxier first looks it up in the catalog, suggesting existing services that contain it. Then it opens the site in headless Chromium, directly or through one of your servers, and records every hostname it loads. You tick which ones to keep, and they become a custom service (or extend one) in the routing lists you pick. Nothing changes until you save. Details: [discovery](../processes/routing/domain-discovery.md).

## Routing lists

- A **routing list** is a named, ordered set of services. "Main" exists from the start and is the default for new targets. Each target follows exactly one list. A service can be in many lists.
- **Ownership**: within a list, every name is installed once. It is computed (package `own`) whenever a page, a sync or a fetch needs it, never stored.
  - Names that trip the guard, and a router's infra pins, are taken out first: installed by nobody.
  - An exact name that another service has as a suffix is dropped: the suffix installs it.
  - A name that several services share in the same form goes to the first of them in list order that installs it.
  - Every other name is installed, also one under another service's suffix or under the service's own: the router resolves only the names it is given ([ADR 0016](../adr/0016-every-listed-name-reaches-the-router.md)).

  A list's services show **owned / total**: the names the service installs there, and the names in its snapshot. The service page says, per list, why the others aren't installed ("owned by anthropic (first in Main)", "mine has it as a suffix", "left out: covers nl-1.hosts.example.com (nl-1)"). Removing, editing or reordering services moves ownership, and every affected tag is re-synced ([ADR 0013](../adr/0013-one-owner-service-per-domain.md)).
- **Server hostname guard**: a list can't contain a domain that equals or covers a server's management or proxy hostname (e.g. a custom service with `example.com` would cover `nl-1.hosts.example.com`). Routing those names would send Proxier's own checks, and the router's mihomo connection, into the tunnel. Adding a service to a list and saving a custom service that is in a list are refused, naming the server and domain; a refresh that brings such a name is accepted, and the name is left out of what targets get, with a warning on the list. Provisioning asks routing (`RoutingGuard`) and refuses a hostname any listed name covers.
- **Mihomo rule-provider**: a routing list can carry an optional secret `rules_token` (sealed, with HMAC `rules_token_lookup`) that exposes its accepted domains at `/r/{token}/rules.txt` (`text/plain; charset=utf-8`) and `/r/{token}/rules.yaml` (`text/yaml; charset=utf-8`). Proxier runs ownership computation, applies the server-hostname guard, and drops covered domains with `own.Prune` before rendering. Responses omit timestamps, send a strong SHA-256 `ETag`, support `If-None-Match` (`304 Not Modified`), and perform no database writes. Turning off `rules_token` is refused (`ErrRulesInUse`) while any Mihomo config follows the list.

Flows: [routing lists](../processes/routing/routing-lists.md).

## Targets

Target kinds are pluggable. There are three target types, plus direct routing list rule-provider URLs:

**Router** (MikroTik, RouterOS 7):

| Field | Meaning | Default |
|---|---|---|
| Name | e.g. "Home", "Parents". | — |
| Routing list | The list it follows. | default list |
| Host, SSH port, user | How to reach it, e.g. its LAN address `10.20.1.1` behind a jump host. | port 22 |
| Jump host | Optional tailnet machine (host, port, user) to connect through. | none |
| Address list | RouterOS firewall address-list name. Must match the router script. | `to_vpn_list` |
| DoH forwarder | RouterOS DNS forwarder name. Must match the router script. | `vpn-doh` |
| State | `awaiting setup` (registered through `routers.Register`, never connected, no failure alerts, probed every 10 min for 7 days), `active`, `paused` (no syncs, previews or drift checks), or `removing` (a removal sync cleans what Proxier installed, then the router is deleted). | active, or awaiting setup when created by router scripts |

**Shadowrocket config**: a name, a routing list, a base config (versioned), a rule policy (default `PROXY`), and a secret URL `https://proxier.example.com/r/{token}/{name}.conf`.

**Mihomo config**: a name (file stem served as `{name}.yaml`, with `rules` reserved), a shared versioned top-level template, a routing list, a subscription link (through `subscriptions.LinkIssuer`), and a secret URL `https://proxier.example.com/r/{token}/{name}.yaml`.

## Router sync

Sync makes a router hold exactly what its routing list says, per tag, using the RouterOS objects mtvpn uses ([RouterOS integration](../integrations/routeros.md)):

1. Read the router: every DNS static entry in the address list (comment, name, match-subdomain, type, forward-to), and every non-dynamic address-list entry, grouped by tag (the DNS entries' comments).
2. Compute the desired domains per tag from the routing list (after ownership), the router's infra pins left out.
3. Plan per tag, comparing desired against what Proxier last applied and what the router actually holds, strictly (name and match-subdomain, `type=FWD` to the forwarder, and the address-list names): **unchanged**, **record** (matches but was never applied: recorded, nothing pushed), **update** (one idempotent service block: remove the tag, adopt untagged duplicates, add everything), **remove** (a tag Proxier installed that left the list, or a tag owning nothing in it), **forget** (applied but gone from the router).
4. Tags on the router that Proxier never installed are **unmanaged**: kept per router with their names, notified once per new set and never deleted on their own: a member can **Adopt** them (the catalog's selector, an existing service, or a custom service made from the router's names), **Remove** them from the router, or **Ignore** them.
5. Push the blocks in the order that never loses a name (updates gaining names, other updates, removals), packed into files of at most 2 000 names over SFTP and `/import`; scan the output, delete each file, verify, and record each tag as soon as its file succeeded.

Members add a router with **Test connection** and **Save**. During the test they confirm the jump-host and router fingerprints. Saving without a test is allowed, but the router waits for a passing test before its first sync. The first hop is direct or through the tailnet node, which is the default while that node runs.

Changes queue a sync after `routing.sync_delay`, 5 seconds by default, with requests coalesced per router. **Sync now**, **Resume** and drift repair also queue syncs. Drift checks run every `routing.drift_every` and compare the router with Proxier's applied record. When `routing.drift_repair` is off, a detected drift notifies and offers **Repair**.

Every attempt reloads the router and rebuilds the plan. Retries wait 5 minutes, 15 minutes and 1 hour. Proxier notifies only when the job gives up. Pausing stops syncs; removal can keep or clean installed entries. Sync never changes dynamic entries or `mtvpn:` infra pins. See [router sync](../processes/routing/router-sync.md).

## Shadowrocket config

Proxier renders the config when it's requested: the base config verbatim, with the routing list's rules spliced into `[Rule]` before `FINAL` (or ending with `FINAL,DIRECT`). Rules are `DOMAIN-SUFFIX` / `DOMAIN` with the rule policy, one `# <tag>` block per service, after ownership, without the rules another rule of the config covers. The phone subscribes to the URL once, and from then on every change reaches it on its next refresh.

A base config can be handed to a coding agent (Claude Code, Codex) through a one-time prompt and a short-lived token that reaches that base only, as a template or router script draft can. Each save the agent makes is a new base version that the phone gets; the agent never sees a `[Proxy]` line, the MITM certificate or the config's URL. Details: [Shadowrocket config](../processes/routing/shadowrocket-config.md), [Shadowrocket integration](../integrations/shadowrocket.md).

## Mihomo

Package `internal/modules/routing/mihomo` hosts routing list rule-providers, shared versioned top-level `config.yaml` templates, and per-host Mihomo configs.

- **Rule-providers** serve a routing list's pruned domains at `/r/{token}/rules.txt` and `/r/{token}/rules.yaml` for Mihomo `behavior: domain` with `ETag`, `304 Not Modified`, `HEAD`, and zero database writes.
- **Shared templates** (`routing_mihomo_templates`, `routing_mihomo_template_versions`) store versioned YAML documents validated as UTF-8, at most 256 KiB, and a single non-empty YAML mapping with no trailing documents. New templates start from a working macOS starter template (without an unauthenticated controller or static provider cache paths) and keep valid YAML syntax by placing `{{proxy_url}}`, `{{rules_url}}`, `{{rules_yaml_url}}`, and `{{proxier_host}}` inside YAML strings.
- **Hand off to an agent** gives a coding agent temporary access to one shared template. It can check and save YAML and preview the result with example URLs. Each config using that template picks up the latest version on its next fetch. See [agent access](../processes/routing/mihomo-config.md#hand-off-a-shared-template-to-an-agent).
- **Per-host configs** (`routing_mihomo_configs`) wire one template, one routing list, and one subscription link whose subscription allows `mihomo` to `/r/{token}/{name}.yaml`. Creating or switching a config to a list without a `rules_token` enables it in the same transaction. On every fetch, Proxier renders the template's latest version with the link's live `?format=mihomo` URL and the list's live rule-provider URLs. `GET` updates `last_fetch_at` and `last_fetch_ua` (trimmed to 256 characters); `HEAD` writes nothing.
- **Public `/r/:token/:file` dispatcher** (`routing.go`): routes `.conf` to Shadowrocket, `rules.txt` and `rules.yaml` to routing list rule-providers, and every other `.yaml` to Mihomo configs. Other paths answer `404`. Because the secret token is always the first segment under `/r/`, `httpx.MaskPath` masks every URL in logs.

Details: [Mihomo hosting](../processes/routing/mihomo-config.md), [Mihomo integration](../integrations/mihomo.md).

## Owners

Several members share one Proxier ([members](../processes/platform/members.md)); in routing, things have owners.

- **Owned**: routing lists, routers, Shadowrocket configs, Mihomo templates, Mihomo configs, custom services, mtvpn imports and discovery runs belong to the member who made them (`owner_id`). What an import's job or a discovery save creates belongs to the import's or run's owner; a custom service adopted from a router, to the router's owner. When a member is removed, everything they owned goes to their heir (`routing.handed_over`); routers keep syncing and configs keep serving.
- **Shared**: v2fly, iplist and URL services and the catalog are every routing member's (owner 0). Adding one, switching its source, refreshing it, deciding on its held-back snapshots and removing it need `routing: manage_all`, and so does the mtvpn import, which adds them.
- **Levels**: `own` sees and changes only its own things; `view_all` also reads everyone's lists, routers, configs, imports and runs, and changes only its own; `manage_all` reads and changes everything. Another member's thing opened by URL at `own` is not found (404), so IDs don't tell what exists; one a member reads but may not change answers 403 to a change and its page shows no controls. A thing of another member names its owner on its page.
- **Custom services are private**: only their owner and `manage_all` see them (their page, the services list, search, pickers) and can put them in lists, `view_all` included. A list of another member that holds one shows it by tag, without a link. Tags stay unique across every member, because a tag is a service's identity on routers: a taken tag is refused with "Another service has this tag.", which names neither the service nor its owner.
- **Lists a thing may follow**: a router, a Shadowrocket config, or a Mihomo config follows a list its owner may change, and a list holds only services its changer may use (shared ones, or custom ones they may change). Pickers offer only what the member may change (templates, lists, subscriptions, and links); a forged ID is a field error, or not found. Creating a Mihomo config or changing its subscription link also requires `subscriptions: own` or more, and reading a config's live URL, QR code, or unmasked download requires read access to its linked subscription link in Subscriptions.
- **The default list** is every member's start (new routers and configs), so only `manage_all` makes another list the default. A member whose grant can't use the default gets their first own list preselected.
- A list's targets of another member are named on the list page but not linked.

## Pages

- **Routing lists**: each list with its service count, domain count and targets. The list page holds the ordered services (drag to reorder, add from search or services), the domain total, its targets with their sync state, the **Mihomo rule-provider** area (enable, masked `rules.txt` URL with Reveal and Copy, Copy `rules.yaml`, Regenerate URL, Turn off), and warnings (guard refusals, rejected snapshots).
- **Services**: every service, with source, tag, domain counts, last refresh, state (ok / rejected snapshot waiting / failing), and the lists it's in. **Add service** opens search or a selector field. **New custom service** opens the domain editor.
- **Search**: the catalog search ([catalog search](../processes/routing/catalog-search.md)).
- **Discover**: the discovery form and its runs.
- **Routers**: each router with state, routing list, last sync (result, when), drift and unmanaged tags. The router page holds the connection (with **Test connection**), installed tags against desired ones, **Preview sync**, **Sync now**, the sync history with plans and logs, and activity.
- **Shadowrocket configs**: each config with list, URL and last fetch. The config page has the base config editor with version history, a **preview** of the rendered output, the URL (copy, QR, regenerate), the fetch log and **Hand off to an agent…** (with the band of an open session).
- **Mihomo** (`/routing/mihomo`, sidebar entry with Go key `g m`): lists **Configs** and **Templates** on one page. Template pages show the current YAML, configs using it, versions (View, Diff, Restore), and Delete; creating or editing a template opens the YAML code editor with file upload and a version note. Config pages show the secret URL (Reveal, Copy, QR), warning bands for unavailable upstream links or rule-providers, a masked rendered `config.yaml` preview with **Download**, wiring details, actions (Edit wiring, Regenerate URL, Disable/Enable, Delete), and activity. Templates and configs also appear in global search (`/`).

## Ports for other modules

| Port | Used by | Contract |
|---|---|---|
| `RouterRegistrar` (`Module.RouterRegistrar()`, `routing.go`) | router scripts | Every call takes the scope of the routing area it reaches (`access.Scope`; a member's pickers pass `Writable()`), `Register` the member (`access.Who`). `Lists` (within scope, the default first), `Routers` (within scope, every router not being removed), `Router` (one within scope as it is now: state, list, awaiting until, connected, last sync, host and jump host, address-list and forwarder names, and `KeyCommands`, the add page's three commands from `routeros.KeyCommands`; `ErrRouterNotFound` once removed or outside scope), `JumpHosts` (the distinct jump hosts of the routers within scope, with whether Proxier pinned each key), and `Register(ctx, tx, w, r, actor)`: `routers.Service.RegisterTx` inside the caller's transaction, the router `w`'s, in `awaiting setup`, following a list `w` may change (`ListID` 0: the default, only when `w` may change it), with `created_by = routerscripts` and `routing.router_added{by: routerscripts}` recorded with the member as actor; a member below `routing: own` is refused; its field errors (`routing.FieldErrors`, keyed as Add router's) come before anything is written. New routers get `routing.DefaultAddressList` / `DefaultForwarder`. |
| `RoutingGuard` | servers (provisioning) | `Covering(ctx, hostnames)`: for each hostname a listed name covers (any listed name, installed or not), the name, its service and its list. `Module.Guard()`, set with `srv.SetRouting(rt.Guard())`. |

It consumes `ServerHostnames` (the guard), `EndpointCatalog` and `ProxyDialer` (discovery through a server) from servers, and `LinkIssuer` (picking or creating subscription links for Mihomo configs) from subscriptions.

## Events

`routing.*`: see [events](../events.md#routing).
