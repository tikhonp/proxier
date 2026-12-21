# Mihomo hosting

**Actors**: a member with `routing: own` or more, plus `subscriptions: own` or more to link or create subscription links; headless `mihomo` machines and Clash-compatible apps fetching `/r/{token}/rules.txt`, `/r/{token}/rules.yaml`, and `/r/{token}/{name}.yaml`; the routing module; the subscriptions module through `LinkIssuer`.

Remote macOS machines running bare `mihomo` need auto-updating domain lists from a routing list and a top-level `config.yaml` wired to each machine's subscription link and rule-provider. See [Mihomo integration](../../integrations/mihomo.md) for output formats and placeholders.

## Steps: routing list rule-provider

1. Open any routing list on Routing > Lists > **<list>**.
2. In the **Mihomo rule-provider** area:
   - When off, select **Enable rule-provider**. Proxier generates a sealed `rules_token` on the routing list. → `routing.list_updated{changes: rules_token, action: enabled}`
   - When on, Proxier shows the masked `/r/{token}/rules.txt` URL with **Reveal** and **Copy rules.txt**, plus **Copy rules.yaml**, **Regenerate URL…**, and **Turn off…**.
3. **Regenerate URL…** replaces the list's `rules_token` so the old URL answers `404` at once. Mihomo configs following that list render the new URL on their next fetch. → `routing.list_updated{changes: rules_token, action: regenerated}`
4. **Turn off…** clears `rules_token` and `rules_token_lookup` to `NULL` so the URL answers `404`. Proxier refuses this (`ErrRulesInUse`) while any Mihomo config still follows the list. → `routing.list_updated{changes: rules_token, action: disabled}`

## Steps: serving rule-providers

1. Rate limit per client IP together with `/s/`, `/r/`, and `/f/` at 60 requests per minute. An invalid token shape, unknown token, disabled rule-provider, or filename other than `rules.txt` or `rules.yaml` answers `404`.
2. Compute the routing list's effective domains after ownership and the server-hostname guard, then drop covered domains with `own.Prune`, matching Shadowrocket.
3. Render `rules.txt` (`text/plain; charset=utf-8`) or `rules.yaml` (`text/yaml; charset=utf-8`) with no timestamp.
4. Compute the strong `ETag` from the first 16 bytes of the SHA-256 hash of the rendered bytes. When `If-None-Match` matches, answer `304 Not Modified`.
5. For `HEAD`, send `Content-Type`, `ETag`, and `200 OK` without a body. For `GET`, send `200 OK` and the body. Never write to the database on rule-provider fetches.

## Steps: shared Mihomo templates

1. Routing > **Mihomo** (`/routing/mihomo`) shows **Configs** and **Templates** on one page.
2. **New template** takes a unique name of 1 to 60 characters, YAML content prefilled with a macOS starter template that can be typed or uploaded from a file, and an optional version note of at most 200 characters. Validation requires valid UTF-8, at most 256 KiB, and a single non-empty YAML mapping with no trailing documents. Saving creates version 1. → `routing.mihomo_template_created{name}`
3. **Edit template** renames the template or saves a new numbered version when the YAML changes. Saving unchanged content and name creates no version and records no event. Older versions can be viewed, diffed against the previous version, and restored. Restoring creates a new version with note `restored from v<n>` unless the latest version already has identical content. → `routing.mihomo_template_updated{changes, from, to, version}`
4. **Delete…** is refused (`ErrTemplateInUse`) while any Mihomo config uses the template. Otherwise Proxier deletes the template and its versions. → `routing.mihomo_template_deleted{name}`

## Hand off a shared template to an agent

1. On a saved template or in its editor, select **Hand off to an agent…**. You need permission to edit the template. The agent sees the latest saved YAML. Save any local edits you want to share first.
2. Check the template and its comments for secrets. Describe the change, choose an agent and select 30 minutes, 2 hours or 8 hours of access.
3. Choose **Create the hand-off**, then **Copy prompt**. Keep the prompt private. Anyone with its token can edit this template. Proxier shows the prompt once and records `routing.mihomo_agent_session_opened`.
4. Each changed save creates a live version. Every config using the template gets the latest version on its next fetch. The template page and editor show the session, save count and expiry. **What it changed** opens the activity for this session and template.
5. **Revoke access** stops the token immediately. Expiry and another hand-off for this template also end the session. Proxier records `routing.mihomo_agent_session_closed`. Saved versions remain available to view, compare and restore.

The agent sends the bearer token to `/agent/v1/mihomo`. Each session allows 60 requests per minute and 600 in total.

| Request | Result |
|---|---|
| `GET /context` | Task, expiry, template name, version, config count and number of masked fields. |
| `GET /template` | Saved YAML with placeholders, masked values and an `ETag`. |
| `GET /output` | Preview with example URLs and hostname. The API never looks up a host's subscription or rule-provider tokens. |
| `POST /template/check` | Check the proposed YAML without saving. An empty body checks the saved version. This checks YAML and masked fields. It does not run Mihomo. |
| `PUT /template` | Replace the YAML with the complete request body. Send the `ETag` as `If-Match`. An optional `?note=` describes the change in up to 200 characters. |

Proxier replaces inline proxies, literal provider URLs and recognized credential fields such as `secret`, `authentication`, `password`, `private-key`, `age-secret-key` and `header` with `MASKED-BY-PROXIER`. Each marker must stay at the same YAML path. A provider with masked headers must keep its original URL. Agents can add external and inline providers. Proxier masks new provider URLs and payloads on the next read. In agent edits, each secret URL placeholder must fill the entire `url` field of its matching provider. Proxier restores the original values on save. Editing a template with masked fields can change YAML formatting. Comments and custom fields can contain secrets that Proxier cannot identify.

## Steps: per-host Mihomo configs

1. **New config** takes:
   - a name slugified to match `^[a-z0-9][a-z0-9._-]{0,62}$` as the file stem, such as `"Mac mini"` becoming `mac-mini` and serving `mac-mini.yaml`. The reserved name `rules` is refused;
   - a template the member may change;
   - a routing list the member may change. If the list has no `rules_token`, Proxier enables it in the same transaction;
   - a subscription link whose subscription allows the `mihomo` format, either an existing writable link from `LinkIssuer` or a new link created in the same transaction, defaulting its name to the config name when left blank. Both modes require `subscriptions: own` or more and a wired `LinkIssuer` port.
2. Saving creates the config with a sealed secret token and opens its page with the `/r/{token}/{name}.yaml` URL (**Reveal**, **Copy**, **Show QR**), a masked preview, a **Download** button, and wiring details. → `routing.mihomo_config_created{name, template, list, link}`
3. **Edit wiring…** changes the template, routing list, or subscription link. Changing the link requires `subscriptions: own` or more. Switching to a list without a `rules_token` enables it in the same transaction. Unchanged edits record nothing. → `routing.mihomo_config_updated{changes, template_from, template, from, to, link}`
4. **Regenerate URL…** replaces the config token so the old URL answers `404` at once and displays the new URL. → `routing.mihomo_config_updated{changes: token}`
5. **Disable…** and **Enable** toggle whether the config serves. Disabled configs answer `404`. → `routing.mihomo_config_updated{changes: disabled|enabled}`
6. **Delete…** deletes the config so the old URL answers `404`. Its template, routing list, and subscription link stay. → `routing.mihomo_config_deleted{name, list}`

## Steps: serving per-host configs

1. Rate limit per client IP under `/r/`. An invalid token shape, unknown token, disabled config, or filename other than `{name}.yaml` answers `404`.
2. Load the template's latest version, the routing list's `rules_token`, and the subscription link's current URL from `LinkIssuer`. If `LinkIssuer` is absent, the link was deleted, its subscription no longer allows `mihomo`, or the list has no `rules_token`, answer `404`.
3. Render with `strings.NewReplacer`, replacing `{{proxy_url}}` (`<linkURL>?format=mihomo`), `{{rules_url}}`, `{{rules_yaml_url}}`, and `{{proxier_host}}`.
4. For `HEAD`, send `Content-Type: text/yaml; charset=utf-8` and `200 OK` without a body and without recording the fetch.
5. For `GET`, update `last_fetch_at` and `last_fetch_ua`, trimmed to 256 characters, on `routing_mihomo_configs` and answer `200 OK` with `Content-Type: text/yaml; charset=utf-8`.

## Rules

- Rule-providers and Mihomo configs share `/r/:token/:file` with Shadowrocket. The dispatcher routes `.conf` to Shadowrocket, `rules.txt` and `rules.yaml` to routing list rule-providers, and every other `.yaml` to Mihomo configs. Other extensions answer `404`.
- The secret token is always the first path segment under `/r/`, so `httpx.MaskPath` masks every URL in logs.
- Deleting a non-default routing list moves Mihomo configs following it to the chosen replacement list in the same transaction, enables `rules_token` on the replacement list when unset, and records `routing.mihomo_config_updated{changes: list, from, to}`.
- Ownership follows [routing: owners](../../modules/routing.md#owners). Templates and configs belong to their creator (`owner_id`), use `access.Scope` on every query, and move to the heir on `member.removed` (`routing.handed_over`).
- The config page preview masks `{{proxy_url}}`, `{{rules_url}}`, and `{{rules_yaml_url}}`. Viewing or copying the live config URL, showing its QR code, and clicking **Download** require read access to the linked subscription link in Subscriptions; without that access, the page shows only the masked preview and `/url`, `/qr`, and `/output` answer `403`. **Download** serves the real rendered YAML with `Cache-Control: no-store`, or returns `409` when the linked subscription or rule-provider is unavailable.
- The config page shows a warning band if the linked subscription link is deleted, disabled, or expired, if its subscription no longer allows `mihomo`, or if the routing list's rule-provider is off.
- Rule-provider comment headers sanitize control characters and line breaks in routing list names and tags so comments cannot break YAML or inject domain lines.

## Edge cases (each is a test)

- A member outside the template's scope gets `404` on hand-off. A viewer gets `403`. Reposting the same form shows "Already copied" and leaves the session unchanged.
- Missing and stale `If-Match` headers get `428` and `412` respectively. A stale editor save gets `409` and keeps the local text for copying.
- A moved or changed mask, a misplaced URL placeholder or restored YAML over 256 KiB gets `422` on save. Proxier refuses a hand-off if it cannot mask the template safely, including a literal reserved marker or an alias to a protected value.
- Revoked, replaced and expired tokens get `401`. Deleting the template deletes its sessions.
- Enabling the rule-provider on "Main" serves `/r/{token}/rules.txt` with `+.` suffix lines and bare exact lines, pruned of covered subdomains and guarded server hostnames.
- Fetching `/r/{token}/rules.yaml` returns a valid YAML `payload:` list with the same domains, and an empty list returns `payload: []`.
- Sending `If-None-Match` matching the returned `ETag` returns `304 Not Modified` with an empty body. Adding a service changes the `ETag` and returns `200 OK`.
- Regenerating `rules_token` makes the old URL return `404` and the new URL return `200`, and any Mihomo config following that list renders the new `rules_url` on its next fetch.
- Turning off `rules_token` on a list followed by a Mihomo config is refused with `ErrRulesInUse`. On a list with no Mihomo config, Proxier clears the token and returns `404` on later fetches.
- Creating a template with invalid YAML, trailing YAML documents, an empty body, non-UTF-8 bytes, or a size over 256 KiB is refused on save.
- Saving unchanged template YAML creates no new version and records no event. Saving changed YAML creates version 2, and restoring version 1 creates version 3 with version 1 content.
- Deleting a template used by a Mihomo config is refused with `ErrTemplateInUse`. Deleting the template succeeds after the config is removed.
- Creating a Mihomo config named `"rules"` is refused because `"rules"` is reserved for rule-providers.
- Creating or editing a Mihomo config with a link or subscription that excludes `mihomo`, or with another member's read-only (`view_all`) link or template, is refused. If a subscription later removes `mihomo`, `/r/{token}/{name}.yaml` answers `404`, `/output` answers `409`, and the config page shows a warning.
- Creating a Mihomo config on a list without a `rules_token` enables `rules_token` on that list in the same transaction.
- Creating a Mihomo config with a new subscription link through `LinkIssuer` commits the link and config in one transaction. A validation error creates neither.
- A member with `routing: view_all` and `subscriptions: none` (or `subscriptions: own` viewing another member's config) sees the masked preview without the live URL or download link and receives `403` from `/url`, `/qr`, and `/output`.
- Editing a config whose current subscription link is absent from the picker keeps the current link selected instead of silently replacing it.
- Rendering `rules.txt` or `rules.yaml` for a routing list with newlines in its name sanitizes the header comment without injecting domain lines or breaking YAML.
- Regenerating `rules_token` on a list whose rule-provider is off returns `ErrRulesDisabled` without re-enabling it.
- Fetching `/r/{token}/{name}.yaml` returns rendered YAML containing `?format=mihomo`, live `rules.txt` and `rules.yaml` URLs, and the `PROXIER_BASE_URL` hostname, and updates `last_fetch_at` and `last_fetch_ua`.
- Sending `HEAD /r/{token}/{name}.yaml` returns `200 OK` with `text/yaml; charset=utf-8` and does not update `last_fetch_at`.
- Fetching a disabled config, a mismatched filename, a regenerated old token, or a config whose subscription link was deleted returns `404`.
- Deleting a non-default routing list followed by a Mihomo config moves the config to the chosen replacement list and enables `rules_token` on that list in the same transaction when unset.
- A member at `routing: own` receives `404` for another member's template or config. A Viewer sees them without controls and receives `403` on edits. Removing a member hands their templates and configs to the heir.
