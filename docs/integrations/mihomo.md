# Mihomo

Proxier serves headless `mihomo` machines and Clash-compatible apps through three public endpoints:

1. **Proxy provider** at `/s/{token}?format=mihomo`, or `/s/{token}` when a link overrides its format to `mihomo`, served by the subscriptions module.
2. **Domain rule-provider** at `/r/{token}/rules.txt` or `/r/{token}/rules.yaml`, served by a routing list.
3. **Top-level `config.yaml`** at `/r/{token}/{name}.yaml`, rendered on demand from a shared versioned template filled with one config's subscription link URL and routing list rule-provider URL.

Mihomo refreshes `proxy-providers` and `rule-providers` in memory on its own timer without restarting TUN or dropping connections. A machine fetches `/r/{token}/{name}.yaml` on first setup, when the shared template changes, or when its wiring or upstream tokens change.

## Proxy provider output

When a link serves format `mihomo`, Proxier writes `Content-Type: text/yaml; charset=utf-8`, `Cache-Control: no-store`, `profile-title`, `profile-update-interval`, `subscription-userinfo`, and `content-disposition` ending in `.yaml`.

Each `vless-xhttp-tls` endpoint renders as a YAML entry under `proxies:`:

```yaml
proxies:
  - name: 🇳🇱 Netherlands 1
    type: vless
    server: nl-1.hosts.example.com
    port: 443
    uuid: 6f1c2b7e-0d3a-4c8e-9a51-2f7d8e4b1a90
    udp: true
    tls: true
    servername: nl-1.hosts.example.com
    client-fingerprint: chrome
    alpn:
      - h2
    network: xhttp
    xhttp-opts:
      path: /0123456789abcdef
      host: nl-1.hosts.example.com
      mode: stream-up
```

If score suffixes are enabled on the subscription, Proxier appends the cached score to `name` before rendering YAML. UI previews mask `uuid` as `••••••••` and `xhttp-opts.path` as `/••••••••`.

Disabled, expired, deleted, and empty links return `200 OK` with a single unreachable stub entry under `proxies:`. Its `name` holds the localized stub text, so Mihomo replaces its cached proxy list instead of keeping old servers:

```yaml
proxies:
  - name: ⛔ Link disabled · @owner
    type: vless
    server: 127.0.0.1
    port: 1
    uuid: 00000000-0000-0000-0000-000000000000
    network: tcp
```

## Rule-provider output

Each routing list can expose a secret rule-provider URL for its accepted domains. Proxier computes domain ownership, applies the server-hostname guard, and drops domains already covered by a suffix domain before rendering.

One token serves two formats:

- `/r/{token}/rules.txt` sends `Content-Type: text/plain; charset=utf-8` for Mihomo `behavior: domain` with `format: text`. Prefer this format for smaller responses and faster parsing.
- `/r/{token}/rules.yaml` sends `Content-Type: text/yaml; charset=utf-8` for Mihomo `behavior: domain` with `format: yaml`, wrapped in `payload:`.

Domain mapping for `behavior: domain`:

- Suffix domain `anthropic.com` renders as `+.anthropic.com`, matching `anthropic.com` and every subdomain.
- Exact domain `youtubei.googleapis.com` renders as `youtubei.googleapis.com`, matching only that hostname.

Responses include no render timestamp. Unchanged domain sets produce identical bytes and an identical strong `ETag` built from the first 16 bytes of the SHA-256 hash. Requests with a matching `If-None-Match` receive `304 Not Modified`. Rule-provider fetches perform no database writes.

Example `rules.txt`:

```text
# Services from routing list "Main", by Proxier
# anthropic
+.anthropic.com
+.claude.ai
# youtube
+.youtube.com
youtubei.googleapis.com
```

Example `rules.yaml`:

```yaml
# Services from routing list "Main", by Proxier
payload:
  - '+.anthropic.com'
  - '+.claude.ai'
  - '+.youtube.com'
  - 'youtubei.googleapis.com'
```

An empty routing list serves `payload: []` for `rules.yaml` and only the header comment for `rules.txt`.

## Shared top-level config templates

A Mihomo template is a versioned YAML document. On save, Proxier verifies that it is valid UTF-8, at most 256 KiB, and decodes into a single non-empty YAML mapping with no trailing documents. Templates keep valid YAML syntax by placing fixed placeholders inside YAML strings:

| Placeholder | Replaced with |
|---|---|
| `{{proxy_url}}` | The linked subscription URL with `?format=mihomo` appended |
| `{{rules_url}}` | The routing list's `/r/{token}/rules.txt` URL |
| `{{rules_yaml_url}}` | The routing list's `/r/{token}/rules.yaml` URL |
| `{{proxier_host}}` | The hostname of `PROXIER_BASE_URL` |

Per-host configs pick a template, a routing list, and a subscription link. On every fetch of `/r/{token}/{name}.yaml`, Proxier loads the template's latest version and replaces those placeholders with `strings.NewReplacer` using the link's and routing list's current tokens.

## Headless macOS setup

Install and start `mihomo` with Homebrew:

```sh
brew install mihomo
curl -fsSL "https://proxier.example.com/r/<config-token>/<name>.yaml" -o /opt/homebrew/etc/mihomo/config.yaml
sudo brew services start mihomo
```

Run `sudo brew services start mihomo` when `tun.enable` is `true`, because macOS requires root privileges to create `utun` interfaces and manage routes. Run `brew services start mihomo` without `sudo` when using `mixed-port` and macOS system proxy settings instead of TUN.

Set `proxy: DIRECT` on both `proxy-providers` and `rule-providers`, put `DOMAIN,{{proxier_host}},DIRECT` above `RULE-SET`, and set `dns.proxy-server-nameserver`. That setup lets Mihomo reach Proxier and resolve proxy server hostnames even when all proxies are down or rotating. The starter template omits `path` on both providers so Mihomo derives unique cache filenames from each URL and picks up link or routing-list changes on reload instead of reusing a stale cache file.

The starter template omits `external-controller` so a root Mihomo daemon does not expose an unauthenticated local management API. To apply edits from a shared template on remote Macs, add a periodic `launchd` script that downloads `/r/<config-token>/<name>.yaml`, validates it with `mihomo -t -f <tmp>`, replaces `config.yaml`, and restarts the service with `sudo brew services restart mihomo`. If you enable `external-controller` for hot reload instead, configure a per-machine `secret` locally rather than storing a shared secret in template history.

Real-device verification against Homebrew `mihomo` on macOS and a live Xray XHTTP server is tracked in [open questions](../open-questions.md#mihomo-on-macos).
