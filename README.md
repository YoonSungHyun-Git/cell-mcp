# cell-mcp

English | [한국어](README.ko.md)

Single-binary Go gateway that discovers MCP servers running locally, in Docker/WSL, or on the same LAN and exposes them through one unified endpoint.

It also includes a **Zero-Copy Data Plane (`cell-ref://`)** so large tool outputs do not have to round-trip through the LLM context window when passing data from one MCP server to another—without modifying existing MCP servers.

---

## Problem

Running more than a handful of MCP servers usually hits three issues:

1. **Repeated config**: Maintaining separate `mcp.json` files and process setups across Antigravity, Claude Desktop, Cursor, and CLI agents.
2. **Context bloat and transcription errors**: Exposing dozens of tool schemas eats context, and passing a few hundred KB of JSON/logs from tool A to tool B forces the LLM to ingest and re-emit all of it.
3. **Fragile sessions**: A single hung or crashed `stdio` MCP subprocess can break the client session.

`cell-mcp` handles these at the gateway layer in a ~15MB static binary with no external database or runtime dependencies.

---

## Architecture

An interactive diagram is available in [docs/architecture.html](docs/architecture.html).

### System Overview

```mermaid
flowchart TD
    C["Upstream Clients<br/>(Antigravity, Claude, Cursor, Web UI, Peer Cell)"]
    C -->|"stdio / Streamable HTTP (/mcp) / Legacy SSE (/sse)"| M

    subgraph BIN["cell-mcp (Single Go Binary)"]
        M["Cell Membrane<br/>Bearer Auth · X-Cell-Hops Loop Guard · /api/v1/register · Web Dashboard (/)"]
        M --> R["Semantic Router<br/>BM25 + 3-gram<br/>direct / auto(50+) / meta / semantic"]
        M --> DP["Zero-Copy Data Plane<br/>cell-ref:// · LRU+TTL · SHA-256<br/>inspect / transform / pipe"]
        M --> D["Auto-Discovery (6 Providers)<br/>Local(3s)+LAN(/24) · Docker(Auto-Probe/WSL)<br/>mDNS(HMAC) · File/Plugin · mcp.json · Push API"]
        R --> O["Organelle Supervisors<br/>Per-server Goroutine · Circuit Breaker · Ping · Backoff Restart"]
        DP --> O
        D --> O
    end

    O -->|stdio| S1["Local MCP / mcp.json"]
    O -->|"HTTP / SSE / docker exec"| S2["Docker / WSL Containers"]
    O -->|"HTTP / SSE"| S3["LAN MCP Servers"]
    O -->|"HTTP + X-Cell-Hops"| S4["Peer cell-mcp Nodes"]
```

### Zero-Copy Data Plane Flow

When a downstream tool returns a payload above the threshold (default `4KB`), `cell-mcp` stores the raw bytes in a bounded LRU+TTL store and sends the LLM a compact handle card containing the schema, sample rows, and a `cell-ref://` URI.

```mermaid
sequenceDiagram
    participant LLM as LLM Client
    participant GW as cell-mcp (Data Plane)
    participant A as MCP A (bigdata)
    participant B as MCP B (summarize)

    LLM->>GW: call bigdata__generate_dataset(rows=3000)
    GW->>A: generate_dataset(rows=3000)
    A-->>GW: 476,008 bytes JSON (3,000 rows)
    Note over GW: Store in LRU + SHA-256 + extract schema/sample
    GW-->>LLM: Handle Card (~900B, ref="cell-ref://dd192a8e66")

    LLM->>GW: call cell__ref_transform(ref, region=="KR", sort_by="revenue")
    Note over GW: Filter/sort inside gateway (0 LLM tokens)
    GW-->>LLM: New Handle ("cell-ref://8b8a2a7601", 750 rows)

    LLM->>GW: call bigdata__summarize_dataset(rows="cell-ref://8b8a2a7601")
    Note over GW: Check target InputSchema(array) & inject native JSON
    GW->>B: summarize_dataset(rows=[...750 rows raw JSON...])
    B-->>GW: {"row_count": 750, "total_revenue": 36686000}
    GW-->>LLM: {"row_count": 750, "total_revenue": 36686000}
```

Measured on a live 3,000-row run (`generate_dataset` -> `hash_payload` -> `summarize_dataset` -> `cell__ref_transform` -> `summarize_dataset`):
- Payload seen by LLM: `476,008 B` -> `~900 B` (~99.8% reduction)
- Zero-copy bytes transferred directly between tools: `1.07 MB` (4 hops), estimated `416,277` tokens saved
- Payload integrity: bit-for-bit `SHA-256` match

---

## Features

### Auto-Discovery
- **Local + LAN Scanner**: Probes `127.0.0.1` on a fast 3-second loop and, with `-auto-lan`, local IPv4 `/24` subnets in a separate background loop. Extracts real server names from the MCP `initialize` response (`serverInfo.name`) and deduplicates identical remote URLs across providers.
- **Docker Auto-Probe, `/events` Stream & WSL Support**: Subscribes to Docker Engine `/events` (`start`/`stop`/`die`) for immediate container discovery when connected over Unix socket/HTTP (falling back to polling on CLI backends). Probes published ports on running containers even without `cell.mcp.enable=true` labels (skipping standard DB/infra ports like Postgres, MySQL, Redis, SSH). Supports `-docker-host wsl://Ubuntu` from Windows to scan native WSL2 `dockerd`, plus `cell.mcp.transport=stdio` via `docker exec -i`.
- **Self-Registration API**: `POST /api/v1/register` (remote `http`/`sse` only; `stdio` is blocked over HTTP to prevent RCE, with optional `ttl_seconds` heartbeat) and `DELETE /api/v1/register/{name}` for services on arbitrary ports or behind auth tokens. Requires `auth_token` (see [Security Defaults](#security-defaults)).
- **File, Plugin Dir, and `mcp.json` Watchers**: Hot-reloads `cell.yaml`, watches drop-in manifests/binaries in plugin folders, and imports standard `{"mcpServers": {...}}` configs from Claude Desktop, Cursor, or VS Code.
- **mDNS P2P Peering** (`-mdns`, requires a mesh token): Pure-Go RFC 6762 `_cell-mcp._tcp.local.` announcer/browser. Each announcement carries a timestamped `HMAC-SHA256` proof over the peer's address and metadata, so raw bearer tokens are never broadcast, and transitive `X-Cell-Hops` loop detection (`508 Loop Detected`) is enforced.

### Transport Multiplexing, Observability & Web Dashboard
- Serves both **Streamable HTTP (`/mcp`)** and **Legacy SSE (`/sse`)** on the same HTTP port, bridging legacy SSE servers to Streamable HTTP-only clients. `-auto` binds to `127.0.0.1:8080` by default. Binding to loopback alone does not stop web pages in your browser from reaching the gateway, so requests are also checked by Host and Origin (see [Security Defaults](#security-defaults)).
- Built-in dashboard at `http://127.0.0.1:8080/` (no external assets, works offline), with four tabs:
  - **Overview**: a banner that appears only when servers need attention (isolated, stopped, degraded, or failing many calls), with the last error, the time until the next reconnect, and **Retry now**; a summary strip (healthy servers, calls per minute, error rate, p95 latency, each with its time window); **What clients see** (how many downstream tools reach clients and as how many gateway tools, the routing mode and its meta switch point, and estimated tokens kept out of context); a servers table that lists problems first, with sync, retry, and lease times; calls per minute over the last hour; the slowest tools by p95; an **Activity** list of the last hour (breaker, reconnects, health, error-rate alerts, registrations, peers, routing and config changes); **Mesh** and **Access and policy** summaries; and data plane memory and disk use.
  - **Servers**: every server with state, discovery source, calls per minute, error rate over the last 5 minutes, and p95. The row menu offers Retry now, View errors, and Detach. **Add server** registers an HTTP/SSE server.
  - **Tools**: search by name or description, then run the tool from a form generated from its input schema (or edit the arguments as JSON). Tools without `readOnlyHint` show a warning before running. Shows the result with elapsed time, a latency histogram for the selected tool, and per-tool metrics sorted by errors.
  - **Data plane**: memory and disk quotas, memory use over the last hour, and blob and transfer counters.
- Bearer token entry is kept in `sessionStorage` for the current tab. **Connect a client** lists the `/mcp`, `/sse`, and register URLs.
- `POST /api/v1/servers/{name}/retry` skips the remaining reconnect backoff for a server that is waiting to reconnect (`202`; `409` if it is not waiting). It uses the same rules as the other control endpoints. `/status` reports `next_retry_at` for waiting servers, `lease_ends_at` for servers registered with a TTL, `client_tools` (the size of the gateway's `tools/list`), and an `access` section (listen address, whether a token is required, allowed origins and hosts, policy rules, tools hidden by policy). The token value itself is never included.
- `GET /api/v1/events[?window=<seconds>&limit=<n>]` returns recent activity events, newest first. The gateway keeps the last 500 in memory; they reset on restart.
- `/status` includes latency histograms, p50/p95/p99 estimates (from fixed buckets) and per-server totals. `GET /api/v1/metrics/history[?window=<seconds>]` returns up to one hour of 10-second samples, kept in memory and reset on restart. Both use the same Bearer token as the rest of the API.

### Context Optimization, Access Policy & Fault Isolation
- **Adaptive Routing (`direct` / `auto` / `meta` / `semantic`)**: Automatically switches to compressed mode once catalog size crosses `meta_threshold` (default 50). `search_tools` and `execute_tool` stay registered so clients that cache `tools/list` can still query and call newly absorbed servers without reconnecting.
- **Zero-Copy Data Plane**: Built-in `cell__ref_inspect` (pagination/JSONPath/grep), `cell__ref_transform` (filter/sort/project/limit), `cell__ref_pipe` (JSON AST `$prev` chaining), and `cell__ref_list`. Supports recursive nested JSON Schema resolution (`anyOf`/`oneOf`), binary/`ImageContent` handles, and bounded spill-to-disk (`disk_spill_mb`, `max_disk_mb`) with background TTL cleanup.
- **Tool Access Policy**: `policy.allow`, `policy.deny` glob rules (e.g. `*__delete_*`), and `policy.read_only` (`ReadOnlyHint` enforcement) applied consistently across `tools/list`, `search_tools`, `bind_tools`, direct calls, `execute_tool`, and `cell__ref_pipe`.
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
| mDNS peering requires `mesh.auth_token` (or `upstream.auth_token`, which it inherits). | Without a token, any announcement on the LAN was accepted. | Set a shared token on every node. To accept unauthenticated peers anyway, set `mesh.insecure_no_auth: true` or pass `-insecure-no-auth`. |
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

## Project Layout

```text
cell-mcp/
├── cmd/
│   ├── cell-mcp/          # Main CLI binary
│   └── mock-mcp/          # Mock MCP server with heavy dataset tools for local testing
├── docs/
│   └── architecture.html  # Interactive architecture diagram
├── configs/
│   └── cell.example.yaml  # Sample configuration covering all options
└── internal/
    ├── cell/              # Cell orchestrator, Organelle supervisor, routing & data plane bridge
    ├── config/            # YAML/JSON config loader, env expansion, validation
    ├── dataplane/         # Zero-Copy LRU+TTL store, profiler, schema-aware resolver, transform/inspect
    ├── discovery/         # Static, FileWatch, PluginDir, MCPJSON, Docker, PortScan, Push, mDNS
    ├── health/            # Circuit breaker and jittered exponential backoff
    ├── membrane/          # Upstream/downstream transports, control plane REST API, embedded UI
    ├── mesh/              # RFC 6762 mDNS wire codec/announcer, HMAC proofs, transitive hop guard
    ├── protocol/          # Namespace codec ({server}__{name}, cell://{server}/resource?uri=...)
    └── registry/          # Tool/resource/prompt catalog and BM25 + 3-gram semantic router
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

### Docker

```bash
docker build -t cell-mcp .
docker run --rm -p 8080:8080 -e CELL_AUTH_TOKEN=change-me cell-mcp
```

The container listens on `0.0.0.0:8080`, so it refuses to start without `CELL_AUTH_TOKEN`. Clients then send `Authorization: Bearer change-me`.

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

```bash
./bin/cell-mcp -config configs/cell.example.yaml -watch -transport http -addr 127.0.0.1:8080

# Stdio mode for local MCP clients
./bin/cell-mcp -config configs/cell.example.yaml -watch -transport stdio
```

### Client Configuration (`mcp_config.json`)

```json
{
  "mcpServers": {
    "cell-mcp": {
      "url": "http://127.0.0.1:8080/mcp"
    }
  }
}
```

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
