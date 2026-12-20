# Routing lists

**Actors**: a member with `routing: own` or more; routing module; servers (through `ServerHostnames`); the sync engine.

A routing list groups the services a target follows. For example, "Main" can serve the home router and phone while "Parents" uses fewer services for another router. Lists replace mtvpn's `services:` and `service_lists:`.

This flow covers list edits, domain ownership and the guard that prevents routing a server's own hostname through the VPN.

## Steps: managing lists

1. Routing → **Lists**. "Main" exists from the first start and is the **default**, used for new targets.
2. **New list**: name (1–60 characters, unique, letter case counts), description. → `routing.list_created`
3. The list page:
   - its services in order, each with domain counts (owned / total) and a link;
   - **Add services** from existing services (ticked in a picker with a filter; they are appended in tag order), from a new selector (**Add service** with the list ticked), from search or from discovery;
   - **Remove** per row; reorder by drag, or `J`/`K` and the row's ↑/↓. After a reorder a band says what moved, which names change owner and which targets re-sync, with **Undo** (`u`);
   - its targets with their sync state;
   - the **Mihomo rule-provider** area: when off, **Enable rule-provider** generates a sealed `rules_token` (`routing.list_updated{changes: rules_token, action: enabled}`); when on, it shows the masked `/r/{token}/rules.txt` URL with **Reveal** and **Copy rules.txt**, plus **Copy rules.yaml**, **Regenerate URL…** (`action: regenerated`, invalidating the old URL at once), and **Turn off…** (`action: disabled`, clearing `rules_token` to `NULL`, refused with `ErrRulesInUse` while any Mihomo config still follows the list);
   - warnings: guard refusals of the last 7 days, and names left out now because they cover a server's hostname.

   Every change records → `routing.list_updated{added, removed, reordered}` and marks the list's targets for sync. **Rename…** changes the name and description (nothing to sync).
4. **Make default** moves the default mark to this list.
5. **Delete** is allowed only for a non-default list. When targets follow it (routers, Shadowrocket configs, or Mihomo configs), the dialog lists them and moves them to another list in the same transaction. Each moved router records `routing.router_updated{changes: list, from, to}` and is marked for sync, each moved Shadowrocket config records `routing.shadowrocket_updated{changes: list, from, to}`, and each moved Mihomo config records `routing.mihomo_config_updated{changes: list, from, to}`. When any Mihomo config moves, Proxier enables a `rules_token` on the destination list in the same transaction if it does not already have one. Its services stay. → `routing.list_deleted{name, moved}`
6. A target's page has **Routing list**. Switching it makes the next sync converge to the new list: tags not in the new list are removed, and new ones are installed.

## Rules

- **Ownership** ([ADR 0013](../../adr/0013-one-owner-service-per-domain.md), [ADR 0016](../../adr/0016-every-listed-name-reaches-the-router.md)): within a list, each name is installed under exactly one tag, and every name a service lists is installed unless another service installs the same name:
  0. Names that trip the server-hostname guard, and names a target pins for itself (a router's infra pins), are taken out of every service first: nobody installs them.
  1. An **exact** domain is dropped from a service when another service has the same name as a suffix domain (a router holds one entry per name, and the suffix also covers the name's subdomains).
  2. A name that several services have in the same form (both suffix, or both exact) stays with the **first** of them in list order, its **owner**.

  A name **under** another service's suffix is installed all the same, whatever the order: `console.anthropic.com` in `mine` reaches the router while `anthropic` has `anthropic.com`. The router resolves only the names it is given and puts their addresses into the address list, so a subdomain added on purpose must be on it. Names under a service's **own** suffixes stay too (`mail.google.com` under `google.com`), in upstream and custom services alike, as mtvpn installed them.

  Shadowrocket configs and Mihomo rule-providers still drop a rule that another suffix rule of the list covers (`own.Prune`), because both engines match subdomains under a suffix rule ([Shadowrocket config](./shadowrocket-config.md#rules), [Mihomo hosting](./mihomo-config.md)). Removing, editing or reordering a service recomputes ownership, and every tag whose domains changed is re-synced. So a name shared by two services is never lost when one of them leaves.
- **Mihomo rule-provider**: turning off a list's `rules_token` is refused with `ErrRulesInUse` while any Mihomo config still follows the list. Creating or moving a Mihomo config onto a list without a `rules_token` enables it in the same transaction.
- **Server hostname guard**: a list must not contain a domain equal to, or a suffix of, any non-retired server's management or proxy hostname (an exact name only when equal). Adding a service to a list, and saving a custom service that is in a list, is refused, naming the server and the domain; nothing is written. → `routing.list_refused_server_hostname{domain, server, hostname, service}`, one per list it would have broken. A refresh or a switched source that brings such a name is never refused for it: the snapshot is accepted, the name is left out of what targets get, and the list shows a warning while it lasts. A new server whose hostname any listed name would cover is refused at provisioning, for the same reason.
- A service can be in any number of lists. Ownership is computed per list.
- Exactly one list is the default. The default can't be deleted.
- An empty list is allowed. Targets following it end up with no Proxier-installed tags.
- A list is its owner's. `view_all` reads everyone's and changes only its own; a list holds only services its changer may use (shared ones, or their own custom ones; `manage_all` any). Moving the default needs `manage_all`: it is every member's start ([routing: owners](../../modules/routing.md#owners)).

## Edge cases (each is a test)

- "Main" = [`v2fly:anthropic`, `custom:mine`], both containing suffix `claude.ai` → `anthropic` owns it. `mine` is installed without it.
- Remove `anthropic` from "Main" → `mine` now owns `claude.ai`. Both tags are re-synced, and `claude.ai` stays on the router.
- Reorder to [`mine`, `anthropic`] → `mine` owns `claude.ai`, `anthropic` drops it, and both re-sync.
- `anthropic` has suffix `anthropic.com`, and `mine` has exact `console.anthropic.com` → installed in `mine`, on routers as an exact FWD entry and an address-list entry tagged `mine`. Reordering the two, or removing `anthropic`, doesn't touch `mine` on the router.
- `mine` (first) has suffix `api.example.com`, and `other` (later) has suffix `example.com` → both are installed, whatever the order. Remove `other` → `mine` is unchanged.
- `mail` (first) has suffix `mail.google.com`, and `google` (later) has `google.com` and `mail.google.com` → `mail` owns `mail.google.com`, and `google` installs `google.com`.
- `anthropic` (first) has exact `claude.ai`, and `mine` (later) has suffix `claude.ai` → the exact entry is dropped from `anthropic` ("mine has it as a suffix"), and `mine` installs the suffix.
- Add a custom service with `hosts.example.com` to "Main" while `nl-1.hosts.example.com` exists → refused, naming nl-1.
- New server `nl-3.hosts.example.com` while "Main" contains suffix `example.com` → provisioning refused on the form, naming the list and service.
- Delete "Parents" with one router → refused, offering to move the router.
- Switch the home router from "Main" to "Parents" → the next sync removes tags missing from "Parents" and keeps or updates the rest.
- Delete the default list → refused.
- A member at `routing: own` opens another member's list, or its edit page → 404, and it isn't listed or offered.
- A member adds another member's custom service to their own list → 404, nothing added; a shared service → added.
- A Viewer opens another member's list → its services shown, a private one by tag without a link, the owner named, no controls; editing it → 403, nothing recorded.
- A member at `routing: own` makes their list the default → refused; `manage_all` → done.
- Enable the rule-provider on a list, regenerate its token so the old URL answers `404`, and turn it off when no Mihomo config follows the list.
- Turn off the rule-provider on a list followed by a Mihomo config; Proxier refuses with `ErrRulesInUse` and keeps the token active.
- Delete a non-default list followed by a Mihomo config; Proxier moves the config to the chosen replacement list, records `routing.mihomo_config_updated{changes: list, from, to}`, and enables `rules_token` on the replacement list in the same transaction when unset.
