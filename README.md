# ts-proxy

Simple proxy program to allow exposing individual services to a Tailnet, and
even to the Internet using Tailscale Funnel.

Unfortunately, the Tailscale daemon only allows exposing services using the
current node domain, and you can't spawn (so far) nodes for services. With this
you can!

On first run, each configured server (Tailscale node) may need to be authenticated
with your Tailscale account. You can supply an auth key via the environment (see
`auth_key: "${TS_AUTHKEY}"` in the config file) or follow the login URL printed
on first start.

After the initial login, Tailscale stores node state in the configured `state`.
It can be a folder (one subdirectory per server slug) or a postgres database.
There is no default, so a config with servers sets `state`. Subsequent starts
normally require no interaction.

TLS handlers bind immediately. The node certificate warms in the background as
soon as the node is up, and every handshake is served from that in-memory pair,
so a TLS connection never asks Tailscale for a certificate. A client that
arrives while a certificate is still being issued joins the same in-flight
fetch and gives up after ten seconds instead of hanging the connection, and
concurrent fetches share one issuance. While running, ts-proxy refreshes the
certificate hourly, so renewal does not depend on incoming traffic. When the CA
rate-limits issuance, the fetch fails at once with the CA's retry time instead
of retrying until the fetch times out; ts-proxy remembers that time and starts
no new attempt before it. With the postgres backend, ts-proxy asks tsnet to keep
the certificate and its ACME
account key in the same state database as the node, so a redeploy or a move to
another machine reuses them instead of requesting a new certificate. tsnet only
does that when it detects Kubernetes, so ts-proxy advertises that environment
before starting the nodes.

As the [main build of Tailscale](https://tailscale.com/s/serve-headers), you
can get information about the user accessing the service using the following
headers that get forwarded to the upstream service:
- `Tailscale-User-Login`
- `Tailscale-User-Name`
- `Tailscale-User-Profile-Pic`

And yeah, you can use Tailscale as a single sign on and have a public facing
version! It's as safe and stable as
[tclip](https://github.com/tailscale-dev/tclip) is because this proxy uses the
exact same primitives.

> [!WARNING]
> You can count on the headers sent by ts-proxy as long as you follow the following conditions:
> - Anything that changes the headers name representation such as Apache with PHP could be cheated
> by passing the header TAILSCALE_USER_LOGIN, for example.
>
> - If some users can access your actual service directly without passing the traffic through ts-proxy
they can change all the headers they want, including authentication ones.
>
> - If you don't use the header authentication for anything in a given service these issues will not be a problem for that service.


## Usage

The CLI is [lewkit x/cmd](https://github.com/lewtec/lewkit). Subcommands are `server` and `config`.

```bash
# Show commands and flags
ts-proxyd --help

# Start the proxy (all servers defined in the config)
ts-proxyd server --config /etc/ts-proxy/config.yaml

# Dry-run: authenticate the Tailscale nodes and print the resolved
# server structure, then exit without serving traffic.
ts-proxyd server --dry-run --config config.yaml

# Print the resolved configuration after defaults and env expansion.
ts-proxyd config --config config.yaml
```

Global flags (available to all commands):

- `--config` – path to the YAML config file. If omitted, ts-proxyd looks for
  `ts-proxy.yaml` in the current directory, the user config directory
  (`os.UserConfigDir`/ts-proxy, which follows `XDG_CONFIG_HOME` on Unix), and
  `/etc/ts-proxy/`.
- `--state` – state backend: a folder, `file:PATH`, or `postgres://…` (overwrites the value in the config file). There is no default.
- `--stop-on-fail` – if any server fails, stop the whole process (instead of restarting the failed one).
- `--status-listen` – status listener address. Default `127.0.0.1:8090`. A bare port listens on every interface (`8090` means `:8090`).

`ts-proxyd server --help` lists `--dry-run`. `-h` / `--help` prints help, `--version` prints the build version, and `-v` raises log verbosity. Those flags come from lewkit.

## Status listener

`ts-proxyd server` binds `status_listen` before it starts any Tailscale node. `--dry-run` does not bind it.

Open `http://127.0.0.1:8090/` for a page that lists each server. The page shows the lifecycle state (`init`, `starting`, `authenticating`, `running`, `failed`, `stopped`), the hostname, `forward` when set, and each handler. Handler rows include a TCP dial result: `up`, `down`, or `unchecked` (UDP). A server with a TLS or Funnel handler also shows the node certificate: `pending` while the background fetch runs, `ready` after it succeeds, and `failed` when it fails, with how long ago that result changed. A failed certificate also shows the last error text and, when the CA rate-limited issuance, the retry time. `/health` carries the same `certificate_error` and `certificate_retry_at` fields. The page is a [templ](https://templ.guide) component. It loads [Sakura CSS](https://github.com/oxalorg/sakura) with `sakuracss.Load`. Each state, certificate, and availability has an icon beside the word.

The page keeps a server-sent stream at `/events`. The stream pushes a lifecycle change at once. The stream checks handler availability every 5 seconds.

While a server still needs a user, the page shows that server's Tailscale login link. The link disappears after authentication.

`GET /health` returns JSON. The status is `200` when every server is `running`. Any other state returns `503`. The body lists each server and handler either way.

```bash
curl -sS http://127.0.0.1:8090/health
```

Keep `status_listen` on a loopback address. The page shows upstream addresses. Set `status_listen` in YAML, or override it with `--status-listen` or `TS_PROXY_STATUS_LISTEN`.

## State backend

`state` chooses where each Tailscale node keeps its persisted state. It is one setting for the whole process, so every server uses the same backend with its state namespaced by slug. There is no default: a config with servers must set it.

A folder and `file:PATH` select the file backend. It keeps `<PATH>/<slug>/tailscaled.state`, which is the same layout as earlier releases.

```yaml
state: /var/lib/ts-proxy
```

To share state between hosts, use postgres:

```yaml
state: "postgres://user:password@db.example.com:5432/tsproxy?sslmode=require"
```

The postgres backend uses [lewkit's database package](https://github.com/lewtec/lewkit/tree/main/x/db). It applies the embedded migrations when it opens and stores every node state key in `ts_proxy_state`, keyed by server slug. Local tsnet runtime files stay under `os.UserConfigDir()/ts-proxy/<slug>`.

```yaml
# Read the backend from the environment.
state: "${TS_PROXY_STATE}"
```

Set it in YAML, or override it with `--state` or `TS_PROXY_STATE`.

## Configuration

Configuration is done via a YAML file (recommended), combined with a small number of
command-line flags and environment variables (Traefik-style).

See the well-commented [example-config.yaml](example-config.yaml) in the root of this repository for a complete example covering:

- Multiple independent Tailscale nodes ("servers")
- Named auth tokens (1 token can be used by many servers)
- Both HTTP and raw TCP handlers
- TLS termination + Tailscale Funnel on selected handlers
- Environment variable expansion inside `auth_key` values (`${TS_AUTHKEY}` etc.)

A minimal example:

```yaml
state: /var/lib/ts-proxy
# Or point every server at one postgres database:
# state: "postgres://user:password@db.example.com:5432/tsproxy?sslmode=require"
stop_on_fail: false

tokens:
  prod:
    auth_key: "${TS_AUTHKEY}"

servers:
  web:
    hostname: my-service
    token: prod
    handlers:
      - type: http
        listen: ":80"
        upstream_address: "127.0.0.1:8080"
      - type: http
        listen: ":443"
        upstream_address: "127.0.0.1:8080"
        tls: true
        funnel: true   # expose publicly via Tailscale Funnel
```

To publish every TCP port on a host you can already dial (for example `127.0.0.2`), set `forward` on the server. The node still appears as its hostname on the tailnet. A connection to `gremio.example.ts.net:22` is dialed as `127.0.0.2:22`.

```yaml
servers:
  gremio:
    hostname: gremio
    token: prod
    forward: 127.0.0.2
```

`forward` is a host without a port. IPv4, IPv6, and hostnames are valid. `forward: 127.0.0.2:80` is rejected.

Handlers still bind first. `forward` is only the miss path: a handler on `:80` owns `:80`; `:22` with no handler goes to `forward:22`. Omit `forward` and unmatched TCP is rejected, as before.

A server with no handlers and no `forward` is valid. The node stays on the tailnet and rejects every connection. The process logs a warning.

`forward` is TCP only. UDP, ICMP (other than ping to the tsnet node), and Funnel are unchanged: Funnel still needs an explicit handler on 443, 8443, or 10000. The upstream sees the ts-proxy process as the client, not the tailnet peer.

### Important notes about configuration
- Server and token names must match `^[a-zA-Z0-9_]+$` (letters, numbers, underscore).
- The file backend keeps each server in `<state>/<server-name>/tailscaled.state`.
- `state` values containing `${VAR}` are expanded at load time using the process environment.
- `auth_key` values containing `${VAR}` are expanded at load time using the process environment.
- The `config` subcommand shows you exactly what will be used after defaults are applied and variables expanded.
- You can override `state`, `stop_on_fail`, and `status_listen` from the command line or `TS_PROXY_STATE`, `TS_PROXY_STOP_ON_FAIL`, and `TS_PROXY_STATUS_LISTEN`.

## Release schedule
Version structure example: 0.7.10
  - 0: major
  - 7: minor
  - 10: patch

Each week an automatic PR is sent to update the package dependencies. For each update there will be a patch release.

Bug fixes would be shipped in patch releases.

Anything that has breaking changes by changing something in this repository will be released as a minor release.

No plans for bumping the major versions yet. 

## Next steps
- [ ] A way to expose a folder, maybe using single page application patterns, instead of only ports.
- [x] Multi-server support via YAML configuration (and a single process) — implemented. See `example-config.yaml` and the `server` / `config` subcommands.
- [x] `forward` wraps a reachable host as one Tailscale node for unmatched TCP ports.

## Related projects
This project re-uses the same Tailscale `tsnet` + header primitives as
[tclip](https://github.com/tailscale-dev/tclip).
