# cell-mcp

English | [한국어](README.ko.md)

Single-binary Go gateway that discovers MCP servers running locally, in Docker/WSL, or on the same LAN and exposes them through one unified endpoint.

It also includes a **Zero-Copy Data Plane (`cell-ref://`)** so large tool outputs do not have to round-trip through the LLM context window when passing data from one MCP server to another—without modifying existing MCP servers.

![cell-mcp dashboard: two servers that need attention flagged at the top, summary figures, how many tools clients see, and the servers table](docs/images/dashboard.png)

---

## Problem

Running more than a handful of MCP servers usually hits three issues:

1. **Repeated config**: Maintaining separate `mcp.json` files and process setups across Antigravity, Claude Desktop, Cursor, and CLI agents.
2. **Context bloat and transcription errors**: Exposing dozens of tool schemas eats context, and passing a few hundred KB of JSON/logs from tool A to tool B forces the LLM to ingest and re-emit all of it.
3. **Fragile sessions**: A single hung or crashed `stdio` MCP subprocess can break the client session.

`cell-mcp` handles these at the gateway layer in a single static binary (about 10–11 MB) with no external database or runtime dependencies.

![Token savings: the tool list sent to clients shrinks from 24.9 KB to 4.8 KB (−81%), and a 3,000-row tool result shrinks from 530 KB to a 1.5 KB handle card (−99.7%)](docs/images/token-savings.svg)

---

## Architecture

cell-mcp sits between your MCP clients and every MCP server it finds. Each server runs under its own supervisor with a circuit breaker, a router decides how many tool schemas clients see, and a zero-copy data plane keeps large tool results out of the LLM context.

See [docs/architecture.md](docs/architecture.md) for the system diagram, the data plane flow with measured savings, and the source layout. An interactive diagram is in [docs/architecture.html](docs/architecture.html).

---

## Features

### Auto-Discovery
- **Local + LAN Scanner**: Probes `127.0.0.1` on a fast 3-second loop and, with `-auto-lan`, local IPv4 `/24` subnets in a separate background loop. Extracts real server names from the MCP `initialize` response (`serverInfo.name`) and deduplicates identical remote URLs across providers. Default ports: `3000-3005`, `8000-8005`, `8080-8090`, `9000-9005`, `18080-18085`; change them with `discovery.port_scan.ports`.
- **Docker Auto-Probe, `/events` Stream & WSL Support**: Subscribes to Docker Engine `/events` (`start`/`stop`/`die`) for immediate container discovery when connected over Unix socket/HTTP (falling back to polling on CLI backends). Probes published ports on running containers even without `cell.mcp.enable=true` labels (skipping standard DB/infra ports like Postgres, MySQL, Redis, SSH). Supports `-docker-host wsl://Ubuntu` from Windows to scan native WSL2 `dockerd`, plus `cell.mcp.transport=stdio` via `docker exec -i`.
- **Self-Registration API**: `POST /api/v1/register` (remote `http`/`sse` only; `stdio` is blocked over HTTP to prevent RCE, with optional `ttl_seconds` heartbeat) and `DELETE /api/v1/register/{name}` for services on arbitrary ports or behind auth tokens. Requires `auth_token` (see [Security Defaults](#security-defaults)).
- **File, Plugin Dir, and `mcp.json` Watchers**: Hot-reloads `cell.yaml`, watches drop-in manifests/binaries in plugin folders, and imports standard `{"mcpServers": {...}}` configs from Claude Desktop, Cursor, or VS Code.
- **mDNS P2P Peering** (`-mdns`, requires a mesh token): Pure-Go RFC 6762 `_cell-mcp._tcp.local.` announcer/browser. Each announcement carries a timestamped `HMAC-SHA256` proof over the peer's address and metadata, so raw bearer tokens are never broadcast, and transitive `X-Cell-Hops` loop detection (`508 Loop Detected`) is enforced.

### Transport Multiplexing, Observability & Web Dashboard
- Serves both **Streamable HTTP (`/mcp`)** and **Legacy SSE (`/sse`)** on the same HTTP port, bridging legacy SSE servers to Streamable HTTP-only clients. `-auto` binds to `127.0.0.1:8080` by default. Binding to loopback alone does not stop web pages in your browser from reaching the gateway, so requests are also checked by Host and Origin (see [Security Defaults](#security-defaults)).
- Built-in dashboard at `http://127.0.0.1:8080/` (no external assets, works offline), with four tabs:
  - **Alerts** (the bell at the top right, on every page): a count of servers that need attention (isolated, stopped, degraded, or failing many calls), red until you open the list; each entry has the last error, the time until the next reconnect, **View errors** and **Retry now**.
  - **Overview**: a summary strip (healthy servers, calls per minute, error rate, p95 latency, each with its time window); **What clients see** (how many downstream tools reach clients and as how many gateway tools, the routing mode and its meta switch point, and estimated tokens kept out of context); a servers table that lists problems first, with sync, retry, and lease times; calls per minute over the last hour; the slowest tools by p95; an **Activity** list of the last hour (breaker, reconnects, health, error-rate alerts, registrations, peers, routing and config changes); **Mesh** and **Access and policy** summaries; and data plane memory and disk use.
  - **Servers**: every server with state, discovery source, calls per minute, error rate over the last 5 minutes, and p95. The row menu offers Retry now, View errors, and Detach. **Add server** registers an HTTP/SSE server.
  - **Tools**: search by name or description, then run the tool from a form generated from its input schema (or edit the arguments as JSON). Tools without `readOnlyHint` show a warning before running. Shows the result with elapsed time, a latency histogram for the selected tool, and per-tool metrics sorted by errors.
  - **Data plane**: memory and disk quotas, memory use over the last hour, and blob and transfer counters.
- Bearer token entry is kept in `sessionStorage` for the current tab. **Connect a client** lists the `/mcp`, `/sse`, and register URLs.
- `POST /api/v1/servers/{name}/retry` skips the remaining reconnect backoff for a server that is waiting to reconnect (`202`; `409` if it is not waiting). It uses the same rules as the other control endpoints. `/status` reports `next_retry_at` for waiting servers, `lease_ends_at` for servers registered with a TTL, `client_tools` (the size of the gateway's `tools/list`), and an `access` section (listen address, whether a token is required, allowed origins and hosts, policy rules, tools hidden by policy). The token value itself is never included.
- `GET /api/v1/events[?window=<seconds>&limit=<n>]` returns recent activity events, newest first. The gateway keeps the last 500 in memory; they reset on restart.
- `GET /api/v1/errors[?server=<name>&tool=<name>&limit=<n>]` returns recent failed tool calls with their full error text (up to 8 KB each), newest first. The gateway keeps the last 200 in memory; arguments are not stored.
- `GET /api/v1/tools` lists every tool when `q` is empty (`limit` up to 5000). `name=<tool>` returns one tool, and `schema=0` leaves out input schemas.
- `/status` includes latency histograms, p50/p95/p99 estimates (from fixed buckets) and per-server totals. `GET /api/v1/metrics/history[?window=<seconds>]` returns up to one hour of 10-second samples, kept in memory and reset on restart. Both use the same Bearer token as the rest of the API.

### Context Optimization, Access Policy & Fault Isolation
- **Adaptive Routing (`direct` / `auto` / `meta` / `semantic`)**: Automatically switches to compressed mode once catalog size crosses `meta_threshold` (default 50). `search_tools` and `execute_tool` stay registered so clients that cache `tools/list` can still query and call newly absorbed servers without reconnecting. `semantic` currently behaves like `meta`: `search_tools` uses the same built-in BM25 and character n-gram ranking in every mode, and the optional vector-embedding hook is not wired to any setting yet (experimental).
- **Zero-Copy Data Plane**: Built-in `cell__ref_inspect` (pagination/JSONPath/grep), `cell__ref_transform` (filter/sort/project/limit), `cell__ref_pipe` (JSON AST `$prev` chaining), and `cell__ref_list`. Supports recursive nested JSON Schema resolution (`anyOf`/`oneOf`), binary/`ImageContent` handles, and bounded spill-to-disk (`disk_spill_mb`, `max_disk_mb`) with background TTL cleanup. A single result larger than its memory or disk budget is refused with a tool error instead of being passed to the client, one tool call may resolve at most `max_resolve_mb` of handle data (default 64), and `cell__ref_pipe` accepts at most `max_pipe_steps` steps (default 16). Results of tools that declare an `outputSchema` are not spilled, because a handle card carries no `structuredContent` and clients that validate structured output would reject it; set `spill_structured: true` to spill them anyway. A large `structuredContent` counts toward `threshold_bytes` on its own. Images reach clients as `ImageContent` so multimodal clients can see them; set `spill_images: true` to turn large images into handle cards, optionally with their own `image_threshold_bytes` (default: `threshold_bytes`). `cell__ref_pipe` still passes images between steps through the data plane.
- **Tool Access Policy**: `policy.allow`, `policy.deny` glob rules (e.g. `*__delete_*`), `policy.read_only` (`ReadOnlyHint` enforcement), and `policy.min_trust` with `policy.approved_servers` (hide tools from servers found on the network or self-registered until you approve them) applied consistently across `tools/list`, `search_tools`, `bind_tools`, direct calls, `execute_tool`, and `cell__ref_pipe`. Globs match whole qualified names, so `*` also covers tool names that contain `/`. `min_trust` also hides a server's resources and prompts, and `deny` rules also apply to prompt names (`{server}__{prompt}`).
- **Organelle Supervisors**: Each downstream server runs in its own goroutine with periodic `Ping` checks, a Circuit Breaker, and exponential-backoff restarts.

---

## Security Defaults

These defaults changed in the security hardening release. Each item lists how to get the previous behavior back.

| Change | Previous behavior | How to restore / migrate |
|---|---|---|
| `POST /api/v1/tools/call`, `POST /api/v1/register`, `DELETE /api/v1/register/{name}` return `403` when no `auth_token` is set. | Open without a token. | Set a token: `upstream.auth_token`, `-auth-token`, or the `CELL_AUTH_TOKEN` environment variable. To keep running without a token on a trusted machine, set `upstream.allow_unauthenticated_control: true` or pass `-allow-unauthenticated-control`. |
| `POST /api/v1/tools/call` and `POST /api/v1/register` require `Content-Type: application/json` (otherwise `415`). | Any content type was accepted. | Send `Content-Type: application/json`. The dashboard already does. |
| When bound to a loopback address, requests whose `Host` header is not `localhost`, `127.0.0.1`, or `::1` get `403`. | Any `Host` accepted. | List extra names in `upstream.allowed_hosts` (e.g. `["gw.internal"]`), or `["*"]` to disable the check. Non-loopback binds are not Host-pinned. |
| HTTP/SSE bound to a non-loopback address (e.g. `0.0.0.0`) without `auth_token` refuses to start. | Started with a warning log. | Set a token (`upstream.auth_token`, `-auth-token`, or `CELL_AUTH_TOKEN`). To run without one anyway, set `upstream.insecure_no_auth: true` or pass `-insecure-no-auth`. |
| `-auto` scans Docker and `127.0.0.1` only. It no longer turns on LAN `/24` scanning or mesh/mDNS peering. | `-auto` also enabled LAN scanning, mesh and mDNS. | Add `-auto-lan` for LAN scanning and `-mdns -mesh-token <secret>` for mDNS peering. |
| mDNS peering requires `mesh.auth_token`. | Without a token, any announcement on the LAN was accepted. | Set a shared token on every node. To accept unauthenticated peers anyway, set `mesh.insecure_no_auth: true` or pass `-insecure-no-auth`. |
| `upstream.auth_token` and `mesh.auth_token` are separate (v1.6.4). The mesh token opens `/mcp` and the read-only API, never the control API. | Each token was copied into the other when one was empty. | Set `mesh.auth_token` (or `-mesh-token`) on every node. Startup fails with a message if a mesh peer would otherwise have no credentials. |
| A token that references an unset `${ENV_VAR}` is a startup error (v1.6.4). | The token expanded to an empty string, which turned authentication off. | Export the variable, or delete the `auth_token` line to run on loopback without a token. |
| mDNS announcements use a new signed format that includes a timestamp; peers reject announcements more than 2 minutes off their clock. | Proof covered only cell ID, cluster and port. | Upgrade all mesh nodes together and keep their clocks in sync (NTP). Older and newer nodes do not see each other over mDNS. Explicit `mesh.peers` entries are unaffected. |
| The Docker image still runs `-auto -addr 0.0.0.0:8080`, so it now needs a token. | Started without a token. | Pass `-e CELL_AUTH_TOKEN=<secret>` (see [Docker](#docker)). |
| Browser requests with an `Origin` header that does not match the gateway's own origin get `403` on every endpoint (including `/mcp` and `/sse`). | No Origin check. | Add trusted web origins to `upstream.allowed_origins` (e.g. `["https://my-ui.example"]`), or `["*"]` to disable the check. Clients that send no `Origin` (MCP SDKs, CLI tools, curl) are unaffected. |
| `cell-ref://` handles belong to the client session that created them. Other sessions cannot list, inspect, transform, pipe or pass them to tools, and `cell__ref_list` reports usage for the calling session only. Handle IDs are now 32 hex characters. A Streamable HTTP client that reconnects gets a new session and cannot use handles from the old one. stdio and legacy SSE connections each get their own scope, and calls through `POST /api/v1/tools/call` share one separate scope. | Any client could list and use any handle. | No setting restores sharing. Keep using a handle in the session that created it, or re-run the producing tool after reconnecting. Handles still expire after `dataplane.ttl`; the memory and disk limits are shared by all sessions. |

Example:

```yaml
upstream:
  transport: "http"
  address: "127.0.0.1:8080"
  auth_token: "${CELL_AUTH_TOKEN}"
  allowed_hosts: []                     # default: loopback names when bound to loopback
  allowed_origins: []                   # default: same-origin only
  allow_unauthenticated_control: false  # true restores the old open control API
  insecure_no_auth: false               # true allows a non-loopback bind without auth_token
mesh:
  auth_token: "${CELL_MESH_TOKEN}"      # required for mdns.enabled
  insecure_no_auth: false               # true accepts unauthenticated mDNS peers
```

---

## Install & Run

### Pre-built Binaries

Download single-binary archives (`linux`/`darwin`/`windows`, `amd64`/`arm64`) with `checksums.txt` from [GitHub Releases](https://github.com/YoonSungHyun-Git/cell-mcp/releases/latest).

### Build from Source

Requires Go 1.25+.

```bash
go build -o bin/cell-mcp ./cmd/cell-mcp
go build -o bin/mock-mcp ./cmd/mock-mcp
```

Or install with `go install` (releases after v1.4.0; earlier tags used a different module path):

```bash
go install github.com/YoonSungHyun-Git/cell-mcp/cmd/cell-mcp@latest
```

To pin a version, use its release tag instead of `latest`, for example `@v1.6.4`.

### Docker

Each release publishes a multi-arch image (linux/amd64, linux/arm64) to GitHub Container Registry, starting with v1.5.1. No login is needed:

```bash
docker run --rm -p 8080:8080 -e CELL_AUTH_TOKEN=change-me ghcr.io/yoonsunghyun-git/cell-mcp:latest
```

`latest` points to the newest release. To pin a version, use its release tag, including the leading `v` (`:v1.6.4`, not `:1.6.4`). Tags are listed on the [Releases](https://github.com/YoonSungHyun-Git/cell-mcp/releases) page.

To build it yourself instead:

```bash
docker build -t cell-mcp .
docker run --rm -p 8080:8080 -e CELL_AUTH_TOKEN=change-me cell-mcp
```

The container listens on `0.0.0.0:8080`, so it refuses to start without `CELL_AUTH_TOKEN`. Clients then send `Authorization: Bearer change-me`. The image has a `HEALTHCHECK` that runs `cell-mcp -healthcheck` against `/healthz`, so `docker ps` shows the container as `healthy` once it is serving.

### Zero-Config Auto-Absorption Gateway

```bash
# Scan localhost + Docker and serve /mcp, /sse, and Web UI at http://127.0.0.1:8080/
./bin/cell-mcp -auto

# Also scan local /24 LAN subnets and peer with other cells over mDNS (shared token required)
./bin/cell-mcp -auto -auto-lan -mdns -mesh-token "$CELL_MESH_TOKEN"

# On Windows, also scan native WSL2 Docker containers
./bin/cell-mcp.exe -auto -docker-host wsl://Ubuntu

# Import existing Claude/Cursor mcp.json configs
./bin/cell-mcp -auto -import-mcp-json "$HOME/.cursor/mcp.json"
```

### Config-Driven Mode

`configs/cell.example.yaml` reads its token from `${CELL_AUTH_TOKEN}`. Since v1.6.4 an unset variable stops startup instead of turning authentication off, so export it first or delete the `auth_token` line.

```bash
./bin/cell-mcp -config configs/cell.example.yaml -watch -transport http -addr 127.0.0.1:8080

# Stdio mode for local MCP clients
./bin/cell-mcp -config configs/cell.example.yaml -watch -transport stdio
```

### Client Configuration

The gateway serves Streamable HTTP at `http://127.0.0.1:8080/mcp` (legacy SSE at `/sse`). If `upstream.auth_token` is set, every client must send `Authorization: Bearer <token>`.

**Claude Code**

```bash
# Without a token (loopback only)
claude mcp add --transport http cell-mcp http://127.0.0.1:8080/mcp

# With a token
claude mcp add --transport http cell-mcp http://127.0.0.1:8080/mcp --header "Authorization: Bearer $CELL_AUTH_TOKEN"
```

**Claude Desktop** (`claude_desktop_config.json`): Desktop launches local servers over stdio, so run cell-mcp itself in stdio mode. It then discovers and absorbs servers the same way as the HTTP gateway.

```json
{
  "mcpServers": {
    "cell-mcp": {
      "command": "/path/to/cell-mcp",
      "args": ["-auto", "-transport", "stdio"]
    }
  }
}
```

To share one running HTTP gateway between Desktop and other clients instead, add it as a remote (custom) connector in Desktop's settings with the `/mcp` URL.

**Cursor and other clients that read `mcpServers` JSON**

```json
{
  "mcpServers": {
    "cell-mcp": {
      "url": "http://127.0.0.1:8080/mcp",
      "headers": { "Authorization": "Bearer <token>" }
    }
  }
}
```

Leave out `headers` when no token is set. The dashboard at `http://127.0.0.1:8080/` asks for the same token.

### Quick Local Demo

Start a mock MCP server on one of the default scanned ports (`18081`) in another terminal; it is absorbed within ~3 seconds:

```bash
./bin/mock-mcp -name demo-alpha -transport http -addr 127.0.0.1:18081
```

---

## Tests

```bash
go vet ./...
go test -count=1 -v ./...
```

---

## Contributing, Security & License

- [CONTRIBUTING.md](CONTRIBUTING.md): branch flow, commit style and checks.
- [SECURITY.md](SECURITY.md): report vulnerabilities privately, not in public issues.
- [CHANGELOG.md](CHANGELOG.md) and [docs/deploy.md](docs/deploy.md): release history, running cell-mcp as a service, and upgrading.
- Licensed under the [MIT License](LICENSE).
