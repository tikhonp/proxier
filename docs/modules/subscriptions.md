# Subscriptions

The subscriptions module gives people and devices access to servers. A **subscription** is a named, ordered set of servers. A **link** is a named secret URL for one person or device that serves the connection URIs or Mihomo YAML proxy list of exactly one subscription. Client apps (Happ, v2RayTun, Hiddify, Shadowrocket, Streisand, v2rayNG, Mihomo) add the link's URL as a subscription or proxy provider and refresh it. Opened in a browser, the URL shows the link's page, which helps the person install an app and add the link to it. That's all the link holder ever sees.

The module uses the servers module through its `EndpointCatalog` port and never touches servers itself.

Every subscription and link has an **owner**, the member who made it ([ownership](../processes/platform/members.md#ownership)): at `subscriptions: own` a member sees and changes only their own, `view_all` reads everyone's, `manage_all` changes everyone's. Servers are shared: whoever may add servers adds any active one.

## Subscriptions

| Field | Meaning | Default |
|---|---|---|
| Name | Shown to members only, unique (exact match), at most 60 characters. | — |
| Title | What apps show as the subscription's name (`profile-title`), at most 60 characters. | the name |
| Description | A note members see. | — |
| Servers | Ordered list of active servers. Every endpoint of each server is served, in that order. | empty |
| Formats | Which formats links may be served in, and the default: `uri-plain`, `uri-base64`, `mihomo` ([subscription format](../integrations/subscription-format.md)). | all three allowed, `uri-plain` default |
| Score in endpoint names | Off, IP reputation, Claude or ChatGPT. Adds a fresh cached value such as ` · Claude 85` to each matching endpoint. IP reputation uses the Claude-observed exit without a country override. Missing, stale, invalidated or disabled results add nothing. | off |
| Update interval | Whole hours suggested to apps between refreshes (`profile-update-interval`), 1–168. | 12 |
| Hide unhealthy servers | Off, or on with the states to hide, chosen from `blocked`, `down`, `degraded`, `unknown` (default `blocked`, `down`; `paused` never hides), and a grace period of 0–10 080 min (default 30). | off |
| Add new servers automatically | Every server that becomes active is appended to this subscription. | off |

Rules:

- A server can be in any number of subscriptions. Only **active** servers can be added. A server that is retired is removed from every subscription by the module's reaction to `server.retired`.
- **Hide unhealthy**: a server whose health state has been one of the hidden states for at least the grace period is left out of the output, and comes back as soon as it leaves those states. If hiding would leave the output with no servers, nothing is hidden and `subscription.all_unhealthy` is raised. A subscription never serves an empty list because of health ([fetch](../processes/subscriptions/subscription-fetch.md)).
- A server's display name in the output is its country's flag and English name and its number ("🇳🇱 Netherlands 1"), as the servers module stores it with the endpoint, whatever the link's language: a link's language changes only its stub entries.
- Scores decorate display names before URI escaping, base64 encoding, and Mihomo YAML rendering. Fetches and previews never query Net.Coffee. The setting preserves endpoint order, health hiding, credentials and stub text. A valid zero score is included. Some client apps may treat a changed name as a renamed entry.
- A member the servers module no longer serves (retiring, or without endpoints) stays in the list, shown "not in service", and is never served; its retirement removes it.
- A subscription with links can't be deleted. Its links must be moved to another subscription or deleted first. Deleted links do not block deletion; their URLs keep serving the removal message until their tombstones end.

Flows: [subscription management](../processes/subscriptions/subscription-management.md).

## Links

| Field | Meaning | Default |
|---|---|---|
| Name | Who or what it is for: "Mom — iPhone", "Router — Parents". Unique. | — |
| Subscription | Exactly one. | the only one, if there is one |
| Token | ≥ 128 random bits, URL-safe. The URL is `https://proxier.example.com/s/{token}`. | generated |
| State | `active`, `disabled` or `deleted`. "Expired" is an active link past its expiry. | active |
| Expiry | Optional date and time; after it the link serves its stub entry. | none |
| Language | Language of its stub entry text. | Settings default |
| Format override | One of the subscription's allowed formats, for an app that needs it. | none |
| Alert thresholds | Override the shared-link alert thresholds, or mute alerts for this link. | Settings defaults |
| Note | Members see it; the link holder doesn't. | — |

### What a link serves

| Link | Output |
|---|---|
| active, not expired | The subscription's connection URIs, in order, minus hidden servers. |
| active, but the subscription has no servers | One stub entry: "⚠️ No servers yet". |
| active, past expiry | One stub entry: "⏳ Expired on 1 Dec 2026 · @owner" (the last day it worked, in the link's language). |
| disabled | One stub entry: "⛔ Link disabled · @owner". |
| deleted, within the tombstone period (`subscriptions.tombstone`, 30 days) | One stub entry: "⛔ Link removed". |
| deleted, after the tombstone period, or a token that never existed | `404`. |

A browser opens the link's page in the link's language. It shows the subscription title and expiry, platform tabs, suggested apps with download and import buttons, and three import steps. **Copy link** and a QR code let the holder transfer the URL.

A disabled, expired or deleted link shows only its stub text and contact. Browser views enter the fetch log with format `page`. See [browser page](../integrations/subscription-format.md#browser-page) for app selection and content negotiation.

Headers, formats and rate limits: [fetch](../processes/subscriptions/subscription-fetch.md).

### Disabling is not revoking

Credentials are **shared per endpoint** ([ADR 0004](../adr/0004-one-shared-credential-per-endpoint.md)): every link to a server serves the same credential. So:

- **Disable, expire, delete** stop the link's *updates*. On its next refresh, the app replaces its server list with the stub entry. Most apps then have nothing left to connect with. That is why a disabled link serves a stub entry rather than an error: on an error, apps keep their old list.
- A person who copied a connection URI out of the app, or whose app stopped refreshing, **keeps access** until the server's credentials are rotated.
- **Cut-off** disables the link and can rotate every server in its subscription. Other links receive the new URIs on refresh. After rotation, old URIs stop working, including copies and the cut-off link's cached URIs.

The UI says this wherever it matters: the disable dialog, the delete dialog, and the cut-off dialog, which lists the servers to be rotated and how many other links will get new URIs.

### Actions

| Action | Effect |
|---|---|
| Copy URL / Show QR | Copy URL is one tap: the link page carries the URL in the button (on screen it stays masked until **Reveal**). The QR code encodes the URL, for scanning with the phone's app. |
| Disable / Enable | Switches between the stub entry and the real output. |
| Regenerate token | The old URL returns `404` at once, and a new URL is shown. Apps holding the old URL keep their last list, so use it when the URL leaked but the holder should keep access. |
| Change subscription | The next fetch serves the other subscription. |
| Set / extend / clear expiry | — |
| Cut off | Disable, plus rotate every server in the subscription ([rotation](../processes/servers/credential-rotation.md)). |
| Delete | Removed from lists. The URL serves "⛔ Link removed" for the tombstone period, then `404`. |

Flows: [link lifecycle](../processes/subscriptions/link-lifecycle.md).

## Fetch log and shared-link alerts

Every fetch of a link is recorded: time, IP, network (IPv4 /24, IPv6 /48), user agent, the app detected from it, the format (`page` for a view of the link's page in a browser, which counts like any fetch), and the outcome. The link page shows the log, distinct networks and apps over 24 h and 7 d, and the last fetch.

A link fetched from more networks or apps than one person's devices explain raises a **shared-link alert** (defaults: more than 10 networks or more than 5 apps in 24 hours, at most one alert per link per day): [shared-link alerts](../processes/subscriptions/shared-link-alerts.md).

## Pages

- **Subscriptions**: name, title, number of servers (with health dots), number of links, formats, hide-unhealthy on/off.
- **Subscription**: the server list (drag to reorder; add from active servers; each row shows health and whether it is hidden right now), settings, a **preview** of exactly what a link gets right now, the links of this subscription, and activity.
- **Links**: every link. Columns: name, subscription, state (active / disabled / expired / deleted), expiry, last fetch with app icon, fetches in 24 h, alert badge. Filters: subscription, state, expiring within 7 days, with alerts.
- **Link**: URL (copy, QR, regenerate), state and expiry, subscription, the preview of its current output, the alert band while it has an alert, **Who fetches it** (networks with their country and apps, over 24 h or 7 d), the alert limits, the fetch log, actions, activity. **Alert limits** (a page styled as a dialog) raises the limits of one link or mutes its alerts.
- **Dashboard → Links**: links with a shared-link alert ("Alex · alert · 12 networks, 4 apps in 24 h"), then active links expiring within 7 days ("Masha — Pixel · expiring · 9 Oct · in 4 days"), with **Links →**. Nothing to show, no area.
- **New link**: a small dialog (name, subscription, optional expiry, language). It ends on the link page with the URL and QR ready to share.
- **`/link` in Telegram** (`subscriptions.go`, the module's `BotCommands`): the same from the member's own chat, asking the name, then offering the subscriptions they may change; the answer holds the URL and a button to the link page ([steps](../processes/subscriptions/link-lifecycle.md#steps-from-telegram)).
- **The link's own page** (public, at the link's URL in a browser): see [What a link serves](#what-a-link-serves). The fetch log shows its views with format `page` and app Browser.

## Settings

Section `subscriptions`, on **Settings → Subscriptions**:

| Key | Default | Meaning |
|---|---|---|
| `subscriptions.link_language` | `ru` | Language of new links' stub entries. |
| `subscriptions.expiry_warning` | 72 h | `link.expiring_soon` this long before an expiry (1–720 h). |
| `subscriptions.alert_networks` | 10 | Shared-link alert above this many networks in 24 h. |
| `subscriptions.alert_apps` | 5 | The same for apps. |
| `subscriptions.network_country_url` | `https://ipinfo.io/{ip}/country` | Country lookup of a network's first address; empty turns it off. |
| `subscriptions.tombstone` | 30 days | How long a deleted link serves "⛔ Link removed" before it answers `404` (1–365 days). |
| `subscriptions.fetch_retention` | 90 days | Fetches older than this are deleted (at least 7 days). |
| `subscriptions.cutoff_rotates` | off | Whether Cut off also rotates every server of the link's subscription. Off: it only disables the link ([cut-off](../processes/servers/credential-rotation.md#steps-cut-off-rotating-for-a-link)). |

## Ports for other modules

| Port | Used by | Contract |
|---|---|---|
| `LinkIssuer` (`Module.LinkIssuer()`, `subscriptions.go`) | router scripts, routing | Each call takes an `access.Scope` of the subscriptions area: `Subscriptions` (those in scope, by name, with server counts and allowed `Formats`), `Links` (those in scope not deleted, by name, with subscription, state, allowed `Formats`, no URL), `Link` (one in scope as it is now, with its URL unless deleted and its subscription's allowed `Formats`; `ErrLinkNotFound` for no such row or one outside scope), and `Issue(ctx, tx, who, name, subscription, actor)` calling `links.Service.CreateTx` inside the caller's transaction. Both `IssuerSubscription` and `IssuedLink` expose `AllowsFormat(format)`. `Issue` creates an active link of `who` without expiry in `subscriptions.link_language`, in a subscription `who` may change, recording `link.created` with the member as actor. Its field errors (`subscriptions.FieldErrors`: `name`, `subscription`) return before any write. Router scripts and routing (Mihomo configs) pass `Writable()` scope when offering or binding links and subscriptions, read scope when checking whether a viewer may read a config's live URL or download, and `access.All` when serving public endpoints. |

## Events

`subscription.*`, `link.*`: see [events](../events.md#subscriptions).
