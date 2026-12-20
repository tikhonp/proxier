# Overview

## What it replaced

The following manual tasks led to Proxier:

| Before | Problem |
|---|---|
| A fresh VPS got a shell setup script piped into bash. It asked for the domain, email and link name, and printed a `vless://` link into `credentials.txt`. DNS records were made by hand. | Every server was a manual session. Nothing remembered which servers existed, how they were built, or their secrets. Changing a server meant SSH and editing by hand. |
| Connection links were copied out of `credentials.txt` and sent to people one by one. | No list of who had access to what. A new server meant re-sending links; taking access away meant rebuilding the server. |
| Nothing watched the servers. | A blocked or dead server showed up as a complaint. |
| `mtvpn.py` (a CLI) filled the MikroTik address list from v2fly, iplist and URL sources over SSH, rendered the Shadowrocket config and uploaded it to copyparty. The service lists were text files on copyparty. | It ran only when run. Upstream changes reached routers only after a manual `update`. Finding a new site's domains was guesswork. |
| `fresh-router.rsc` was edited by hand for every new router. | Its current version and parameters lived in memory and git history. |

Proxier runs these tasks as one service. Members use the web UI, background jobs handle long operations, and client apps and routers use public token URLs.

## Who uses it

- **Members** sign in, each on their own, with a level of access in each area ([members](./processes/platform/members.md), [ADR 0018](./adr/0018-several-members-with-per-area-access.md)); the first one has the Owner preset and adds the others. Everything happens in the web UI, on a desktop or a phone, with Telegram notifications.
- **Link holders** (family, friends, members' own devices) never sign in. They see only what their app gets from their link (connection URIs, a title and an expiry date) and, opened in a browser, the link's page: which app to install and a button that adds the link to it.
- **Routers** are MikroTiks that Proxier reaches over SSH, directly or through a jump host on the tailnet, to keep their domain lists in sync. A new router downloads its filled-in setup script from a fetch URL.
- **Shadowrocket** on the phone subscribes to a hosted config URL.
- **Mihomo** machines and Clash-compatible apps fetch YAML proxy providers from subscription links, domain rule-providers from routing lists, and per-host top-level configs rendered from shared templates.

## Modules

Proxier is one service made of separate modules. Each can be changed or left out without rewriting the others ([ADR 0002](./adr/0002-modules-talk-through-ports-and-events.md)).

| Module | Purpose | Flows |
|---|---|---|
| **Platform** | Sign-in, settings, secrets, jobs and the scheduler, events and history, Telegram notifications, SSH, the tailnet, two languages, backups. | [sign-in](./processes/platform/sign-in.md), [members](./processes/platform/members.md), [jobs](./processes/platform/jobs.md), [notifications](./processes/platform/notifications.md) |
| **Servers** | Builds proxy servers from versioned templates. Connects with a root password or an account that already accepts Proxier's key. Keeps its DNS, stack and secrets. Checks from home and from abroad whether it works or is blocked. Shows its resources. | [template authoring](./processes/servers/template-authoring.md), [provisioning](./processes/servers/server-provisioning.md), [redeploy](./processes/servers/server-redeploy.md), [rotation](./processes/servers/credential-rotation.md), [health](./processes/servers/server-health.md), [stats](./processes/servers/server-stats.md), [retirement](./processes/servers/server-retirement.md) |
| **Subscriptions** | Groups servers into subscriptions and gives each person or device a link to one of them. Serves connection URIs or Mihomo YAML proxy lists at that link, or a page that gets a browser connected, with expiry and shared-link alerts. | [subscription management](./processes/subscriptions/subscription-management.md), [link lifecycle](./processes/subscriptions/link-lifecycle.md), [fetch](./processes/subscriptions/subscription-fetch.md), [shared-link alerts](./processes/subscriptions/shared-link-alerts.md) |
| **Routing** | What mtvpn did, always on: services from v2fly, iplist, URLs and custom lists; search; discovery of a site's domains; routing lists with Mihomo rule-provider URLs; router sync with drift repair; hosted Shadowrocket and Mihomo configs. | [catalog search](./processes/routing/catalog-search.md), [services](./processes/routing/service-management.md), [discovery](./processes/routing/domain-discovery.md), [upstream refresh](./processes/routing/upstream-refresh.md), [routing lists](./processes/routing/routing-lists.md), [router sync](./processes/routing/router-sync.md), [Shadowrocket](./processes/routing/shadowrocket-config.md), [Mihomo](./processes/routing/mihomo-config.md), [mtvpn import](./processes/routing/mtvpn-import.md) |
| **Router scripts** | Keeps `fresh-router.rsc` in versions and fills in its parameters for a new router. Can create the router's subscription link and register it for sync in the same step. Serves the result at a one-time fetch URL. | [versions](./processes/router-scripts/script-versions.md), [generation](./processes/router-scripts/script-generation.md) |

How they connect:

```mermaid
flowchart LR
    S[Servers] -- active servers, their endpoints and health --> SUB[Subscriptions]
    SUB -- create a link for a router --> RS[Router scripts]
    SUB -- link URLs for Mihomo configs --> RT[Routing]
    RT -- register router, list and forwarder names --> RS
    S -- dial through a server for discovery --> RT
    S -. hostnames that must never be routed .-> RT
    P[Platform] --- S & SUB & RT & RS
```

## What it does

1. A fresh VPS becomes an active, verified proxy server from the UI, with nothing typed over SSH and nothing done in DNS by hand.
2. Templates are versioned, edited in the UI, validated when published, and checked by a smoke test after every provisioning.
3. Every server is checked all the time: on the server, through a real proxy connection from home, and from check-host.net nodes inside and outside Russia. A change of verdict reaches Telegram.
4. Every person or device has its own named link. Links belong to a subscription, can expire, and raise an alert when they look shared.
5. Routers, Shadowrocket configs, and Mihomo rule-providers and host configs follow routing lists on their own, with safety checks on upstream changes. mtvpn and the copyparty uploads are retired.
6. Typing a site's address finds its domains.
7. A new router is set up from a filled-in, versioned `fresh-router.rsc` that it fetches itself.
8. The UI speaks English and Russian.
9. Several members share one Proxier, each with a level in each area, their own things and their own Telegram notifications.
10. Optional [AI IP checks](./processes/servers/ai-ip-checks.md) compare endpoint exit reputation for Claude and ChatGPT and add cached scores to subscription names.

## Out of scope

- Roles beyond a level per area, or anything multi-tenant: one site, whose servers every member shares ([ADR 0018](./adr/0018-several-members-with-per-area-access.md)). Selling access, payments, traffic accounting.
- Per-link credentials on servers. Credentials are shared per endpoint ([ADR 0004](./adr/0004-one-shared-credential-per-endpoint.md)).
- Ordering, paying for or cancelling VPSes through provider APIs.
- Managing a router beyond its tunneled-domain list (DHCP, VLANs, firewall).

## Backlog

These features are not implemented. The list is roughly in order of value.

- More subscription formats: sing-box JSON.
- Moving a blocked server to another VPS while keeping its name and credentials, with DNS repointed. Another IP of the same VPS is an [IP change](./processes/servers/ip-change.md).
- Adopting servers built without Proxier.
- Probe agents on mobile networks and other ISPs.
- A VLESS Reality endpoint type and template, as a fallback when a domain gets blocked.
- Wildcard certificates issued centrally through Cloudflare DNS-01, optionally with proxy hostnames on cover domains, so server names stay out of certificate-transparency logs ([servers module](./modules/servers.md#dns)).
- VPS billing and renewal reminders.
- IP ranges in services (Telegram, voice calls). Routing targets: a plain list URL, a sing-box rule-set.
- Discovery by HAR import and subdomain search.
- More Telegram bot commands (status, pause checks). The bot has `/link` ([telegram bot](./processes/platform/telegram-bot.md)).
- More notification channels: ntfy, email, webhook.

## Assumptions

- The blocking Proxier must detect is Russian. Home, where Proxier runs, is in Russia, so Proxier is itself a Russian vantage point ([ADR 0005](./adr/0005-home-is-the-russian-vantage-point.md)).
- Proxier runs on a machine at home, behind an HTTPS reverse proxy ([deployment](./deployment.md)). The UI and the public URLs share one public host with password sign-in ([ADR 0006](./adr/0006-one-public-host-for-admin-and-public-urls.md)).
- DNS is Cloudflare. Notifications go to Telegram. Servers run Debian or Ubuntu with Docker.
- Proxier uses Go and SQLite in one binary. CI validates changes and publishes images. The server renders the UI with templ and htmx. See [ADR 0001](./adr/0001-single-binary-sqlite-in-process-jobs.md) and [ADR 0014](./adr/0014-server-rendered-ui-templ-htmx.md).
