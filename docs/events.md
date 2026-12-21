# Events

Every state change records an event in the same transaction as the change ([architecture](./architecture.md#events-and-history)). Events are the activity history (the Activity page and each object's Activity tab) and the only input to notifications. The tables below are the full catalog. **Notify** is the default of each event's notification rule, which Settings → Notifications can change.

The payload lists the fields beyond the subject. A member's events (`auth.*`, `member.*`) have the subject `member:<id>`; those recorded before members say `admin:1`, which is member 1. Before members, `member.added` by `cli` was `admin.created` and `member.language_changed` was `admin.language_changed`; migration 00008 renamed them. Notification texts are given in English; each has a Russian twin in the catalogs.

## Platform

| Event | Subject | Payload | Notify | Notes |
|---|---|---|---|---|
| `member.added` | member | username, access (`owner` / `operator` / `viewer`, or every area's level: `servers=view,…`) | **on** | From Settings → Members, or the first member from `proxier manage create-admin` (actor `cli`, `owner`). [Members](./processes/platform/members.md). |
| `member.setup_link_created` | member | username, expires | off | Never the link. |
| `member.setup_completed` | member | username | off | The new member chose their password; actor is the new member. |
| `member.access_changed` | member | username, changes (`servers: view → manage, …`), access | **on** | |
| `member.removed` | member | username, heir (member ID), heir_username, sessions | **on** | `heir` takes over what the removed member owned. |
| `auth.signed_in` | member | ip, user agent, new_ip, method (`password` / `password+code` / `passkey`) | **on when `new_ip`** | "Signed in from a new IP 203.0.113.7 (Chrome on macOS)" |
| `auth.sign_in_failed` | — | ip, and username tried (password) or stage (`code` / `passkey`) | off | Never the code. |
| `auth.locked` | — | ip, failures, minutes | **on** | "5 failed sign-ins from 203.0.113.7; locked for 15 min" |
| `auth.password_changed` | member | — | **on** | |
| `auth.totp_enabled` | member | — | **on** | |
| `auth.totp_disabled` | member | — | **on** | |
| `auth.passkey_added` | member | name | **on** | |
| `auth.passkey_removed` | member | name | **on** | |
| `auth.second_factor_reset` | member | via (`cli`), totp, passkeys, sessions | **on** | `proxier manage reset-2fa <username>`; recorded only when it removed or ended something. |
| `auth.signed_out` | member | session (id), by (`self` / `settings`) | off | |
| `auth.signed_out_everywhere` | member | sessions ended | off | |
| `member.language_changed` | member | from, to | off | |
| `member.notifications_changed` | member | keys (`telegram.chat`, or `notifications.<type>` for one rule) | off | The member's own chat or one of their rules ([notifications](./processes/platform/notifications.md)). |
| `settings.changed` | setting group | keys changed (never values) | off | |
| `ssh.key_generated` | ssh key (`ssh:identity`) | fingerprint, regenerated | **on when `regenerated`** | The first start generates the key silently; **Regenerate** notifies, because every server, jump host and router needs the new key. |
| `ssh.host_key_pinned` | known host | address, fingerprint | off | First contact with an address (subject `ssh_host:<address>`). |
| `ssh.host_key_changed` | known host | address, old and new fingerprint | **on** | All work with that host stops until accepted. Recorded once per new key, however many jobs meet it. |
| `ssh.host_key_accepted` | known host | address, old and new fingerprint | off | |
| `ssh.host_forgotten` | known host | address, fingerprint | off | By a member, or when the servers module retires a server. |
| `job.failed` | job | type, error | **on** for job types without their own failure event | |
| `notification.failed` | event (`event:<id>`) | channel, to (the recipient's username), error | off, and never notifiable | A delivery gave up after its last retry. Shown on the recipient's dashboard. Those from before members have no `to`. |
| `backup.completed` | job | file, size | off | |
| `backup.failed` | job | error | **on** | The job's own failure event, so no `job.failed`. The message links to the job. |

## Servers

| Event | Subject | Payload | Notify | Notes |
|---|---|---|---|---|
| `template.created` | template | — | off | |
| `template.version_published` | template | version, warnings (their number), messages | off | |
| `template.default_version_changed` | template | from, to | off | |
| `template.archived` | template | slug | off | |
| `template.unarchived` | template | slug | off | |
| `template.deleted` | template | slug, name | off | A template that never built a server. |
| `template.changed` | template | fields (which of name, slug, description changed) | off | A rename or a new description. The slug changes only before the first version. |
| `template.draft_discarded` | template | based_on, revision | off | **Discard draft**. |
| `template.agent_session_opened` | template | expires_at, context | **on** | "An agent can edit the nginx-xhttp draft until 18:41". Anyone holding the copied prompt can do so. |
| `template.draft_saved` | template | by (`member` / `agent`; `admin` in rows from before members), files (the changed paths, at most 50), changed (their number), from_version (when the draft was created from a version), source (zip / git, for an import) | off | A save that changes no file records nothing. Also recorded when a draft is created from a version, from the skeleton or by an import. |
| `template.draft_validated` | template | by, errors, warnings | off | |
| `template.agent_session_closed` | template | reason (expired / revoked / published / discarded / replaced), saves, session | off | `replaced`: a new hand-off for the same draft ended it. The actor of a save or validation by the agent is `agent:<session id>`. |
| `server.created` | server | IP, country, hostname, whether its record is made by hand (`manual_dns`), template version, `access` with values `password` or `key`, `setup` with values `full` or `minimal` | off | |
| `server.provisioning_failed` | server | step, error | **on** | "nl-2: setup failed at 'Issue certificate': …" |
| `server.activated` | server | proxy test timings, forced | **on** | "nl-2 is ready (🇳🇱 Netherlands 2)"; when forced by **Activate anyway**: "nl-2 is active without a passing proxy test" |
| `server.redeployed` | server | kind (`redeploy` / `upgrade` / `params` / `restore` / `restart` / `images` / `reboot`), from version, to version, files changed; `rollout` (id) when a rolling upgrade ran it; `changed_images` for `images` | off | Rotation records `server.credentials_rotated` instead. |
| `server.redeploy_failed` | server | kind (also `rotate`), step, error; `rollout` when a rolling upgrade ran it; `restored` (kind `rotate`: whether the old files were put back); `cancelled` | **on**, except when `cancelled` | A cancelled job fails its deployment and records this with `cancelled: true`; the rollout still sees it. |
| `server.credentials_rotated` | server | keys rotated | **on** | |
| `server.ai_check_completed` | server | endpoint, service, reachable, score_available, error, discarded | off | One completed attempt. Cache updates and rate-limit cooldowns commit with it. Retirement discards the endpoint result but retains a completed cache update or cooldown. |
| `server.ai_history_pruned` | home | rows | off | Daily cleanup removes expired attempts and cache rows. Empty cleanup records nothing. |
| `server.health_changed` | server | from, to, reason, check summary | **on** for changes to `blocked`, `down`, and back to `healthy`. **off** for `degraded` and `unknown`; back to `healthy` only from `blocked` or `down` | "🔴 de-1 is down: unreachable over SSH and from 3/3 nodes abroad" |
| `server.still_unhealthy` | server | state, since | **on** | Reminder every 24 h while blocked or down. |
| `server.cert_expiring` | server | days_left | **on** | Once per crossing of the 14-day threshold (not daily): raised again only after the certificate was renewed and runs low again. |
| `server.disk_low` | server | free_pct | **on** | Under 10 % free, once per crossing. |
| `server.checks_paused` | server | until | off | |
| `server.checks_resumed` | server | by (`member` / `timer`; `admin` in rows from before members) | off | |
| `server.address_added` | server | ip, hostname | off | Recorded with the redeploy that follows. |
| `server.address_removed` | server | ip, hostname | off | Recorded with the redeploy that follows. |
| `server.retired` | server | dns_removed (names), dns_kept (name, reason), stack_removed | off | Recorded by the retire job's last step. |
| `server.retire_failed` | server | step, error, cancelled | **on** | "nl-2: retirement failed at …". The server stays out of service (retiring) until a member with `servers: manage` retries; a cancelled job notifies nothing. |
| `server.notes_changed` | server | — | off | Only when the notes changed. |
| `server.ip_changed` | server | from, to, kept (the old IP stays a previous IP), back (the new IP was a previous one), forced | off | Recorded by the Change IP job's DNS step, in the transaction that stores the IP ([IP change](./processes/servers/ip-change.md)). |
| `server.ip_change_failed` | server | to, step, error, cancelled | **on**, except when `cancelled` | "nl-1: moving to 203.0.113.20 failed at Proxy test". Before the DNS step the server is untouched at its IP. |
| `server.previous_ip_changed` | server | ip, from, to (`unknown` / `works` / `fails`), error (to `fails`) | **on** only from `fails` to `works` | "🟢 nl-1: previous IP 203.0.113.10 works again" / "Switch back to it from the server's Health tab." Activity words it by the state reached. |
| `server.previous_ip_forgotten` | server | ip | off | **Forget** on the Health tab. |
| `server.rollout_started` | rollout (`rollout:<id>`) | servers (names), to_version | off | A rolling upgrade began. |
| `server.rollout_finished` | rollout | state (`done` / `stopped` / `cancelled`), done, failed, not_started, skipped | off | Recorded once, when the rollout is no longer running and no server of it is. |
| `health.home_offline` | — | reference check results | off | Telegram is unreachable anyway. It's shown on the dashboard. |
| `health.foreign_unreachable` | — | reference check results | **on** | "Foreign internet is unreachable from home; server verdicts are on hold" |
| `health.home_recovered` | — | duration | **on** | |

`location.created`, `location.changed` and `location.deleted` date from when servers had a location ([ADR 0015](./adr/0015-servers-have-a-country-not-a-location.md)). They are no longer declared, so nothing records or notifies them, but old ones still read in Activity, their subject named from the `location.created` that added it ("nl · Netherlands", without a link).

## Subscriptions

| Event | Subject | Payload | Notify | Notes |
|---|---|---|---|---|
| `subscription.created` / `.deleted` | subscription | name | off | |
| `subscription.updated` | subscription | changes (the changed settings, comma-joined: name, title, description, formats, default format, update interval, hide unhealthy, hidden states, grace, auto add, score in endpoint names) | off | Nothing is recorded when nothing changed. |
| `subscription.servers_changed` | subscription | added, removed (names, comma-joined, `""` for none), reordered (bool); `auto: true` for the automatic add; `reason: "retired"` | off | Includes removals caused by retirement, one event per subscription. |
| `subscription.handed_over` | member (the removed one) | from, to (usernames), subscriptions, links (counts) | off | The reaction to `member.removed` gave the removed member's subscriptions and links to the heir (actor `system`). Recorded only when something moved. |
| `subscription.all_unhealthy` | subscription | servers (names, comma-joined), count | **on** | Hiding would leave the output empty, so every server is served ([fetch](./processes/subscriptions/subscription-fetch.md)). Raised by a fetch (actor `system`), at most hourly per subscription. |
| `link.created` | link | subscription (name), expiry | off | |
| `link.changed` | link | fields (of name, note, language, format, alert limits, alerts muted) | off | The plain edits of a link. |
| `link.disabled` / `link.enabled` | link | — | off | |
| `link.token_regenerated` | link | — | off | |
| `link.subscription_changed` | link | from, to (names) | off | |
| `link.expiry_changed` | link | from, to | off | |
| `link.expiring_soon` | link | expiry | **on** | Once per expiry, `subscriptions.expiry_warning` (3 days) before. Not sent when the link expires before the scan saw it. |
| `link.expired` | link | expiry | **on** | Once per expiry, by the expiry scan; a disabled link notifies once it is enabled again. |
| `link.deleted` | link | — | off | |
| `link.cut_off` | link | servers, skipped (names) | off | The rotations record their own events. |
| `link.shared_suspected` | link | networks, apps, window | **on** | At most once per link per 24 h; never names an IP. |

## Routing

Lists in payloads are one comma-joined string.

| Event | Subject | Payload | Notify | Notes |
|---|---|---|---|---|
| `routing.service_added` | service | selector (`""` custom), tag, source, origin | off | |
| `routing.service_updated` | service | changes (of source, name, tag, description, domains), from, to (selectors for a switch, tags for a rename), added, removed (names, for a domains change) | off | |
| `routing.service_removed` | service | selector, tag | off | |
| `routing.snapshot_accepted` | service | added, removed, suffix, exact, forced, in_round | off: the digest carries it | |
| `routing.snapshot_rejected` | service | reason (`empty`, `shrink`), old_count, new_count, lost_pct, in_round | **on** outside the daily round 🟡 | "netflix: new snapshot held back" / "It has 83 domains instead of 212 (a 61 % drop). Targets keep the old list until you decide." The same rejection again (equal to the one waiting) records nothing. |
| `routing.snapshot_dismissed` | service | new_count, automatic (true: a refresh equal to the accepted snapshot ended it; false: **Dismiss**) | off | |
| `routing.refresh_failing` | service | failures, error | **on** at 3 🔴 | Once per run of failures; a success resets. "netflix: refresh failing" / "3 failures in a row: HTTP 404. Targets keep the last good list." |
| `routing.refresh_digest` | `routing:refresh` | changed, added, removed, rejected, failing (started failing this round), still_failing, services (how many the round refreshed) | **on** when changed + rejected + failing > 0 📋 | Recorded after every daily round; a service failing for days is news on its first day only. "Routing refresh: 3 services changed (+42 / −5 domains)" or "Routing refresh: no changes" / "1 held back · 1 started failing · 2 still failing" (each part only when not zero). |
| `routing.catalog_refreshed` | `routing:catalog` | v2fly, iplist_main, iplist_beta, iplist_russia (entries; −1 for a source that failed) | off | Only when a source wrote a new generation or failed; an unchanged catalog records nothing. |
| `routing.catalog_refresh_failed` | `routing:catalog` | source, error, since | **on** after 3 failures in a row (3 days) 🔴 | Once per run of failures. "Catalog: v2fly failing since 6 Oct" / "HTTP 502. Search shows its catalog of 5 Oct." |
| `routing.list_created` | routing list | name | off | |
| `routing.list_updated` | routing list | changes (`services`, `order`, `default`, `rules_token`, or the fields: `name`, `description`); added or removed (tags, comma-joined), reordered (true), action (`enabled`, `regenerated`, `disabled` for `rules_token`), from, to (old and new name) | off | Nothing when nothing changed. Activity words it by what changed (the type's `Variant`, `lists.Change`): "Added youtube to routing list Main" or "Updated the Mihomo rule-provider URL". |
| `routing.list_deleted` | routing list | name, moved (the targets moved to another list, comma-joined) | off | Each moved router records `router_updated{changes: list, from, to}`, each Shadowrocket config `shadowrocket_updated{changes: list, from, to}`, and each Mihomo config `mihomo_config_updated{changes: list, from, to}`. |
| `routing.list_refused_server_hostname` | routing list | domain, server, hostname, service | off | Shown in the UI at once; one per list the refused change would have broken, recorded after its transaction rolled back. A refresh that brings such a name records nothing (the list shows a warning while it lasts). |
| `routing.shadowrocket_created` | Shadowrocket config | name, list, policy | off | Also by the mtvpn import |
| `routing.shadowrocket_updated` | Shadowrocket config | changes: `base` (+ version), `list` (+ from, to), `policy` (+ policy_from, policy), `list, policy`, `token`, `disabled`, `enabled` | off | Never the token. An edit that changes nothing records nothing. A base saved by an agent has actor `agent:<session id>`. |
| `routing.shadowrocket_deleted` | Shadowrocket config | name, list | off | Its agent sessions go with it, without `shadowrocket_agent_session_closed`. |
| `routing.shadowrocket_agent_session_opened` | Shadowrocket config | expires_at, agent, session | **on** 🤖 | "An agent can change the base config of iphone". Anyone holding the copied prompt can do so, and the phone gets each save. |
| `routing.shadowrocket_agent_session_closed` | Shadowrocket config | reason (expired / revoked / replaced), saves, session | off | |
| `routing.mihomo_agent_session_opened` | Mihomo template | expires_at, agent, session | **on** 🤖 | Anyone with the prompt can edit the shared template until the session ends. |
| `routing.mihomo_agent_session_closed` | Mihomo template | reason, saves, session | off | Access expired, a member revoked it or a new hand-off replaced it. |
| `routing.mihomo_template_created` | Mihomo template | name | off | A Mihomo template was created. |
| `routing.mihomo_template_updated` | Mihomo template | changes (of `name`, `content`), `from`, `to` (on rename), `version` (on content save or restore) | off | A Mihomo template changed. An edit or restore that changes nothing records nothing. |
| `routing.mihomo_template_deleted` | Mihomo template | name | off | A Mihomo template was deleted. Only allowed while no Mihomo config uses it. |
| `routing.mihomo_config_created` | Mihomo config | name, template, list, link | off | A Mihomo config was created. Also enables `rules_token` on the list in the same transaction when unset. |
| `routing.mihomo_config_updated` | Mihomo config | changes (of `template`, `list`, `link`, `token`, `disabled`, `enabled`), `template_from`, `template`, `from`, `to` (list names), `link` | off | A Mihomo config changed. Never includes the token. An edit that changes nothing records nothing. |
| `routing.mihomo_config_deleted` | Mihomo config | name, list | off | A Mihomo config was deleted. |
| `routing.router_added` | router | list, host, by (`routerscripts` when a router script registered it, else the actor) | off | |
| `routing.router_updated` | router | changes (of name, connection, names, list), from, to (the old and new name on a rename, list names on a list switch) | off | |
| `routing.router_connected` | router | version, board | off | First successful connection: a passing Test connection (saved with it, or of a saved router that never connected) or a sync's connect step; ends "awaiting setup". An awaiting router's probe records it too and queues the initial sync. |
| `routing.router_synced` | router | added, updated, removed, recorded, trigger (change, manual, initial) | off | Only when something was pushed or recorded: a sync with nothing to do records no event. |
| `routing.router_sync_failed` | router | step (connect, read, push, verify), error (the problem sentence), consecutive, manual, attempt, final | **on** when the job gives up (final) 🔴 | Recorded for every failed attempt; `final` is the last attempt or an error no retry fixes (a refused key, a changed or unknown host key, the tailnet off). "Home: sync gave up at connect" / "Proxier can't reach the router 10.20.1.1:22: connection refused. Nothing was changed on the router. · after 4 attempts" (the attempts only when more than one). |
| `routing.router_recovered` | router | failures, notified | **on** after a notified failure 🟢 | The first success after failed attempts; recovery sends no message if the failure sent none. "Home is in sync again" / "After 4 failed attempts." |
| `routing.router_paused` / `.resumed` | router | — | off | |
| `routing.router_removed` | router | name, cleaned | off | Kept: at once; cleaned: after the removal sync. A failed removal records `router_sync_failed{manual: true}`. |
| `routing.drift_detected` | router | tags, repair | **on** only when repair is off 🟡 | "{subject} drifted from what Proxier installed" / "Tags: {tags}. Auto-repair is off: open the router to repair." With repair off, recorded only when the set of drifting tags changes. |
| `routing.unmanaged_tags_found` | router | tags (the new ones) | **on** once per new set 🟡 | "{subject} has tags Proxier didn't install" / "{tags}. They stay; adopt, remove or ignore them on the router page." (plural forms). Ignored tags never count. |
| `routing.unmanaged_tag_ignored` | router | tag, ignored | off | |
| `routing.discovery_completed` / `.failed` | discovery run | website, hosts, suggestions / website, error | off | The member who started it is watching the run. |
| `routing.handed_over` | the removed member | from, to (usernames), lists, routers, shadowrocket, mihomo_templates, mihomo_configs, services (custom), imports, discovery (how many of each moved) | off | The reaction to `member.removed` (actor `system`): everything the removed member owned goes to the heir. Nothing moved, nothing recorded. |

## Router scripts

| Event | Subject | Payload | Notify | Notes |
|---|---|---|---|---|
| `routerscript.created` | router script | name | off | |
| `routerscript.changed` | router script | fields (of name, slug, description) | off | |
| `routerscript.draft_saved` | router script | based_on (the version number, 0 for none) | off | Also when Edit makes the draft from the current version. |
| `routerscript.draft_discarded` | router script | based_on | off | |
| `routerscript.version_published` | router script | version, parameters (count), warnings (count) | off | |
| `routerscript.current_changed` | router script | from, to (numbers) | off | Making the current version current again records nothing. |
| `routerscript.archived` | router script | archived (bool) | off | |
| `routerscript.deleted` | router script | name | off | Only a script no generation was made from. |
| `routerscript.handed_over` | member (the removed one) | from, to (usernames), generations (count) | off | The reaction to `member.removed` gave the removed member's generations, with their fetch URLs, to the heir (actor `system`). Recorded only when something moved. |
| `routerscript.generated` | generation | script, version, router, link (names, "" for none), registered, link_created (bools); recorded in one transaction with the `link.created` and `routing.router_added` it caused | off | |
| `routerscript.fetch_url_created` | generation | expires (time), replaced (bool: a URL that still worked was ended) | off | Actor `member:<id>`. |
| `routerscript.fetched` | generation | ip (through the trusted proxy), user_agent (at most 256 characters, "" for none) | **on** 📥 | Actor `system`. The module's own text: EN "Dacha · fresh-router v4 was fetched from 198.51.100.4" / "Mikrotik/7.24.5 Fetch. Its fetch URL is used up." (without a user agent only "Its fetch URL is used up."); RU "Dacha · fresh-router v4: файл скачан с 198.51.100.4" / "Mikrotik/7.24.5 Fetch. Ссылка для скачивания больше не работает." (without: "Ссылка для скачивания больше не работает."). |
| `routerscript.fetch_url_expired` | generation | expired (its expiry time) | off | It was never used: recorded by the 5-minute scan (actor `job:<id>`), or when a new URL is made for the generation before the scan saw it (actor the member). |
| `routerscript.agent_session_opened` | router script | expires_at, agent, context (diff: bool), session | **on** 🤖 | "An agent can edit the draft of fresh-router". Anyone holding the copied prompt can do so. |
| `routerscript.agent_session_closed` | router script | reason (expired / revoked / published / discarded / replaced), saves, session | off | A save by the agent is `routerscript.draft_saved` with actor `agent:<session id>`. Deleting the script deletes its sessions without this event. |

## Platform notification texts

Titles and sentences of the events the platform notifies about; each has a Russian twin in the catalog (`notify.<type>` and `notify.<type>.body`). `{subject}` is the subject's name when the message is queued; of `job.failed` it is the job's name, e.g. "Job #421 · Demo job".

| Event | Emoji | Title | Sentence |
|---|---|---|---|
| `auth.signed_in` (`new_ip`) | 🔐 | Signed in from a new IP {ip} | {browser} |
| `auth.locked` | 🔐 | {failures} failed sign-ins from {ip} | Locked for {minutes} min. |
| `auth.password_changed` | 🔐 | The password of {subject} was changed | Via {via}. |
| `auth.totp_enabled` | 🔐 | The authenticator app was turned on | Signing in with the password now asks for a code. |
| `auth.totp_disabled` | 🔐 | The authenticator app was turned off | The password alone signs in again. |
| `auth.passkey_added` | 🔐 | Passkey {name} was added | It signs in without the password. |
| `auth.passkey_removed` | 🔐 | Passkey {name} was removed | It no longer signs in. |
| `auth.second_factor_reset` | 🔐 | The authenticator app and passkeys were removed | From the command line; every session was ended. |
| `ssh.key_generated` (`regenerated`) | 🔐 | Proxier's SSH key was regenerated | Install the new key on every server, jump host and router. |
| `ssh.host_key_changed` | 🔐 | Host key of {subject} changed | Work with it is stopped until you accept the new key. |
| `job.failed` | 🔴 | {subject} failed | {error} |
| `backup.failed` | 🔴 | Backup failed | {error} |

An event without a subject (a lockout) links to Activity; any other links to its subject's page.

## Notification behaviour

- One event, at most one notification per recipient. Health flapping is handled before the event exists: a state changes only after consecutive confirmations ([health](./processes/servers/server-health.md)).
- Messages are short: an emoji for the state, the subject's name, one sentence, and an **Open in Proxier** button to the subject's page.
- An event goes to the members it concerns, each with the type on and a chat of their own: the owner of its subject and the members who manage its area (`manage_all`; for platform and servers events, `settings: manage` and `servers: manage`). A member's sign-ins and ways in (`auth.*` of a member, `member.language_changed`, `member.notifications_changed`) go to that member only; `member.added`, `member.access_changed`, `member.removed` and the setup link's events to the `settings: manage` members only ([recipients](./processes/platform/notifications.md#recipients)).
- Each message is in its recipient's language. Times use the configured time zone.
- Delivery details (retries, Telegram rate limits, failures): [notifications process](./processes/platform/notifications.md).

Subscriptions' texts (EN; each has its RU twin). The dates are the last day the link works, in the recipient's language and the display time zone; the button opens the link or subscription page.

| Event | Emoji | Title | Sentence |
|---|---|---|---|
| `link.expiring_soon` | ⏳ | {subject} expires on {date} | Extend it on its page if it should keep working. |
| `link.expired` | ⏳ | {subject} expired on {date} | Its app gets the "expired" entry on its next refresh. |
| `link.shared_suspected` | 🟡 | {subject} looks shared | Fetched from {networks} and {apps} in 24 h ("6 networks", "1 app": the language's plural forms). |
| `subscription.all_unhealthy` | 🟡 | Every server of {subject} is unhealthy | Hiding them would leave nothing, so all {count} are served. |
