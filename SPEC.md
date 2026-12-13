# ts-proxy

One process joins a tailnet as one or more nodes and publishes reachable TCP (and HTTP) services under those names.

Status: approved

The key words MUST, MUST NOT, SHOULD, SHOULD NOT, and MAY in this
document are to be interpreted as described in BCP 14
(RFC 2119, RFC 8174) when, and only when, they appear in all
capitals.

Genre: cli (plus an importable Go package used only by this binary)

## Intention

Job: give each configured service its own Tailscale identity (`hostname.ts.net`) without installing `tailscaled` per service.

Non-goals (this version):

- UDP catch-all
- Kernel TUN / iptables DNAT / true L3 wrap
- Funnel on ports other than the Tailscale Funnel set
- Preserving the tailnet peer address on the upstream socket

Tree-bound: `cmd/ts-proxyd`, `pkg/config`, `pkg/server`, `pkg/handler`, `pkg/statestore`, `pkg/status`, `example-config.yaml`.

## Technique

| ID | Input | Rule | Output |
|----|-------|------|--------|
| TEC-1 | YAML server + auth | One `tsnet.Server` per server slug, `state` selects the backend, and the file backend keeps `<state>/<slug>` | A tailnet node named `hostname` |
| TEC-2 | Handler `listen` + `upstream_address` | `Listen` (plain, or wrapped with `tls.NewListener` for TLS) / `ListenFunnel` then splice or HTTP reverse proxy | Port-specific publish |
| TEC-3 | Server `forward` host | `RegisterFallbackTCPHandler` after listeners; dest port N dials `forward:N` | Unmatched inbound TCP published |
| TEC-4 | `status_listen` | Plain HTTP outside tsnet. `GET /` and `GET /health` | Server state, node certificate lifecycle, and handler upstream availability |
| TEC-5 | `state` custom type (`statestore.State`) | A folder or `file:PATH` selects the file backend and keeps `PATH/<slug>/tailscaled.state`. `postgres://` runs lewkit `x/db` migrations and namespaced sqlc queries. There is no default. `Dir` gives each server its local tsnet runtime directory | Persisted tsnet node state |
| TEC-6 | TLS handler + postgres state | Set the Kubernetes detection variables before tsnet starts so its ACME extension keeps the certificate and ACME account key in the configured `ipn.StateStore`. Fetch the node certificate with `local.Client.CertPairWithValidity` in the background, refresh it hourly, honor the CA's rate-limit retry window (make the ACME 429 non-retriable at the transport so it is not retried inside the fetch), and terminate TLS from that pair with `tsnet.Server.Listen` + `tls.NewListener`; listeners bind without waiting for issuance | Certificate cached across restarts, every handshake served from memory |

TEC-3 wraps `tailscale.com/tsnet.Server.RegisterFallbackTCPHandler`. Listeners always win.

TEC-6 relies on tsnet's cert store selection: a custom `ipn.StateStore` is used for certificates only when tsnet detects Kubernetes, so the postgres backend sets `KUBERNETES_SERVICE_HOST` and `KUBERNETES_SERVICE_PORT` before the first `hostinfo` read. The node therefore reports `Env = "k8s"` to the control plane.

The certificate fetch reaches the CA through tailscaled's ACME extension, which has no client option of its own and uses `http.DefaultClient`. That client treats 429 as retriable, so a rate limit would only surface as our fetch timeout. `server.SurfaceACMERateLimits` wraps `http.DefaultClient.Transport` before any node starts and rewrites only an ACME rate-limit problem to a non-retriable status, keeping the problem document and `Retry-After` header. The local API then returns its own 429, which `local.RateLimitRetryAfter` and the message text turn into the retry time reported on the status listener.

## Tooling

| Technique | Relation | Cite |
|-----------|----------|------|
| TEC-1, TEC-2, TEC-3 | adopt | `tailscale.com/tsnet` v1.102.3 |
| TEC-4 | adopt | `github.com/a-h/templ` page, `sakuracss.Load` |
| TEC-5 file | adopt | `tailscale.com/ipn/store` FileStore |
| TEC-5 postgres | adopt | `github.com/lewtec/lewkit/x/db` (golang-migrate + pgx), sqlc queries |
| TEC-6 | adopt | `tailscale.com/client/local` `CertPairWithValidity`; tsnet ACME cert store in state-store mode; `tsnet.Server.Listen` plus `crypto/tls` `NewListener` |
| YAML + flags + env | adopt | `github.com/lewtec/lewkit/x/cmd` |
| HTTP reverse proxy + WhoIs headers | implement | `pkg/handler/http.go` (same header set as Tailscale serve / tclip) |
| TCP splice | implement | `pkg/handler/tcp.go` |

## Terminology

| Concept | Approved | Banned |
|---------|----------|--------|
| One tsnet identity | server | node (except “Tailscale node” in prose), vhost |
| Port-specific publish | handler | route, mapping, endpoint |
| Host for unmatched TCP | forward | wrap, dest IP, catch-all, proxy_to |
| Inbound dest port reused on forward | dest port | published port, listen port (that name is the handler bind) |
| Loopback HTTP for `/` and `/health` | status listener | handler, admin API |

## Types

| Type | Exported | Identity or value | Mutable | Nil/error | Callers MUST NOT |
|------|----------|-------------------|---------|-----------|------------------|
| `config.Config` | yes | value | after load, no | `Validate` error | mutate while `Supervisor` runs |
| `config.ServerConfig` | yes | slug key | no | see Errors | set `forward` to `host:port` |
| `config.HandlerConfig` | yes | `listen` on that server | no | missing listen/upstream | share `listen` on one server |
| `statestore.State` | yes | process | backend SM | `Open` error | reuse after `Close` |
| `server.Server` | yes | slug | lifecycle SM | `ErrNotStarted` before `Start` | `Serve` before `Start` |

## Commands

| Command | Type it mutates | Transition | Bad input |
|---------|-----------------|------------|-----------|
| `ts-proxyd server` | each `Server` | start → authenticate → run. Also bind the status listener before any server starts | load/validate fail: exit 1, no nodes left running. Status bind fail: exit 1, no nodes left running |
| `ts-proxyd config` | none | print resolved YAML | same load/validate fail: exit 1 |
| `ts-proxyd server --dry-run` | each `Server` (auth only) | start then close. Do not bind the status listener | start fail: close earlier successes, exit 1 |

## Invariants

- INV-1 A server slug and token slug MUST match `^[a-zA-Z0-9_]+$`.
- INV-2 A handler `listen` on one server MUST be unique.
- INV-3 `forward` MUST be empty or a host with no port (IPv4, unbracketed IPv6, or hostname without `:`).
- INV-4 When a handler listens on dest port N, inbound TCP to N MUST go to that handler, never to `forward`.
- INV-5 When `forward` is set and no handler owns dest port N, inbound TCP to N MUST be dialed as `forward:N` over TCP.
- INV-6 When `forward` is empty, unmatched inbound TCP MUST be rejected.
- INV-7 A server with no handlers and no `forward` MUST stay running and MUST reject inbound TCP. The process SHOULD log a warning. Exception: `--dry-run` never serves, so it does not log that warning.
- INV-8 `forward` MUST NOT accept UDP or non-TCP IP protocols.
- INV-9 Funnel MUST exist only through an explicit handler (`ListenFunnel`).
- INV-10 HTTP handlers MUST add Tailscale WhoIs headers. TCP splice and `forward` MUST NOT invent those headers.
- INV-11 The status listener MUST be plain HTTP on `status_listen` (default `127.0.0.1:8090`). It MUST NOT use tsnet `Listen`, `ListenTLS`, or `ListenFunnel`. `GET /health` MUST return 200 only when every server state is `running`, and 503 otherwise. `GET /` MUST show each server state, each server certificate lifecycle (`pending`, `ready`, or `failed`, and when it last changed), the last certificate error and the CA's retry time when the last fetch failed, and each handler upstream availability. A server with no TLS or Funnel handler MUST omit the certificate. `GET /events` MUST push a server-sent event when a server changes state or certificate lifecycle. `--dry-run` MUST NOT bind it. An empty `status_listen` before defaults is filled. After defaults, a value that is not `host:port` MUST fail `Validate`.
- INV-12 `state` MUST be set when the config has at least one server. It MUST be a folder, `file:PATH`, or a `postgres://` / `postgresql://` URL. A folder and `file:PATH` select the file backend. Any other scheme MUST fail load. `ts-proxyd config` MUST print the canonical `file:PATH` or URL. `--state` and `TS_PROXY_STATE` MUST override it. An empty config with no servers MAY omit `state`.
- INV-13 The file backend MUST keep node state at `<PATH>/<slug>/tailscaled.state`. The postgres backend MUST namespace every tsnet state key by server slug, MUST apply `postgres/migrations` on open, and MUST treat a missing row as `ipn.ErrStateNotExist`. It MUST keep local tsnet runtime files under `os.UserConfigDir()/ts-proxy/<slug>`. Because that directory is ephemeral, `ts-proxyd server` MUST set `KUBERNETES_SERVICE_HOST` and `KUBERNETES_SERVICE_PORT` before tsnet starts when the backend is postgres, so the tsnet ACME extension stores the certificate and ACME account key in the namespaced state instead of `<slug>/certs`. The file backend MUST keep certificates under its persistent `<PATH>/<slug>` directory and MUST NOT set those variables.
- INV-14 A postgres connection or migration failure MUST stop `ts-proxyd server` before any server starts. `--dry-run` MUST use the configured backend for authentication.
- INV-15 A TLS handler MUST bind without waiting for certificate issuance, MUST NOT call `tsnet.Server.ListenTLS`, and MUST terminate TLS from the pair this server fetched (`tsnet.Server.Listen` plus `tls.NewListener`), so a handshake never triggers issuance. The server MUST fetch the node certificate with `local.Client.CertPairWithValidity` in the background (bounded by a timeout), MUST refresh it hourly, and MUST coalesce concurrent fetches for a domain into one. A handshake without a cached pair MUST join the fetch in flight and MUST stop waiting before the HTTP read header timeout, so a stuck order fails fast instead of hanging the connection. While serving, the hourly refresh MUST run even without inbound traffic, because tsnet's own Serve refresh loop is not used. A fetch failure MUST be logged and MUST NOT stop the process; a later handshake MAY retry. A rate-limit failure MUST remember the CA's retry time, from the `Retry-After` response or the message text, and MUST NOT start another issuance before that time. The rate-limit response MUST reach the fetch at once: before any node starts, ts-proxy MUST install a transport on the HTTP client tailscaled's ACME extension uses so the ACME 429 is not retried inside the fetch, because the retry would only end as a fetch timeout with no CA retry time. The server MUST report the latest fetch result as `pending`, `ready`, or `failed`, plus the last error text and retry time while failed, through the status listener (INV-11). A failed refresh MUST keep serving the cached pair, because a certificate that still works outlives a failed renewal. A Funnel handler MUST keep `tsnet.Server.ListenFunnel`, which owns the Funnel certificate.

## Errors

| Operation | Bad input | Reaction |
|-----------|-----------|----------|
| `Config.Validate` | `forward` contains a port | `ErrForwardHostOnly`, load fails |
| `Config.Validate` | `status_listen` is not host:port | `ErrStatusListen`, load fails |
| `Config.Validate` | `state` is missing while servers exist | `statestore.ErrStateRequired`, load fails |
| `Config.Validate` | `state` has an unknown scheme or empty file path | `statestore.ErrInvalidState`, load fails |
| `statestore.State.Open` | postgres URL cannot connect or migrate | server command exits 1 before any node starts |
| `Config.Validate` | unknown handler type | `ErrUnknownHandlerType` |
| `Config.Validate` | handler missing listen/upstream | `ErrListenRequired` / `ErrUpstreamRequired` |
| `Config.ExpandEnv` | `${UNSET}` | `ErrUndefinedEnvVar` |
| `Server.Serve` | `Start` not called | `ErrNotStarted` |
| `Server.Serve` | certificate warm-up fails or times out | log and keep serving (listeners are already bound); a later handshake may retry outside a rate-limit window |
| certificate fetch | CA rate limit (ACME 429) | `ErrCertificateRateLimited`; the 429 is surfaced at once instead of retried into a fetch timeout, no issuance starts before the CA retry time, and handshakes fail fast with it (the status listener shows it) |
| `Server.Serve` | TLS handler while the tailnet has no certificate domain | `ErrHTTPSNotEnabled`, the server fails before binding |
| fallback dial | `forward:N` unreachable | close inbound conn, log, keep serving |

## Success

- `forward: 127.0.0.2` on hostname `gremio` makes `gremio.<tailnet>:22` reach `127.0.0.2:22` over TCP.
- The same server with a handler on `:80` still serves that handler on port 80.
- Omitting `forward` leaves unmatched ports closed.
- `ts-proxyd config` prints the resolved `forward` value.
- `GET /health` on `127.0.0.1:8090` returns 200 when every server is `running`, and the page at `/` shows that state.
- `GET /events` pushes an update when a server changes state.
- While a server is authenticating, the page shows its Tailscale login link.
- `ts-proxyd config` prints the resolved `status_listen` value.
- With `state: /var/lib/ts-proxy`, `ts-proxyd config` prints `state: file:/var/lib/ts-proxy` and each server keeps state at `/var/lib/ts-proxy/<slug>/tailscaled.state`.
- With `state: postgres://…`, node state survives a node move between hosts because every key is read from and written to postgres.
- `ts-proxyd config` prints the resolved `state` value.
- An empty config with no servers is valid without `state`.

## Later work

1. UDP unmatched-port publish (no public tsnet hook today).
2. Kernel L3 DNAT (`TS_DEST_IP` shape) for ICMP and other IP protocols.
3. PROXY protocol or TPROXY so the upstream sees the tailnet peer.
