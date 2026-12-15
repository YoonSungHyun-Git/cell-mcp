# cell-mcp Architecture

English | [한국어](architecture.ko.md)

[← Back to README](../README.md)

An interactive diagram is available in [architecture.html](architecture.html).

## System Overview

```mermaid
flowchart TD
    C["Upstream Clients<br/>(Antigravity, Claude, Cursor, Web UI, Peer Cell)"]
    C -->|"stdio / Streamable HTTP (/mcp) / Legacy SSE (/sse)"| M

    subgraph BIN["cell-mcp (Single Go Binary)"]
        M["Cell Membrane<br/>Bearer Auth · X-Cell-Hops Loop Guard · /api/v1/register · Web Dashboard (/)"]
        M --> R["Semantic Router<br/>BM25 + 3-gram<br/>direct / auto(50+) / meta / semantic"]
        M --> DP["Zero-Copy Data Plane<br/>cell-ref:// · LRU+TTL · SHA-256<br/>inspect / transform / pipe"]
        M --> D["Auto-Discovery (8 Providers)<br/>Local(3s)+LAN(/24) · Docker(Auto-Probe/WSL)<br/>mDNS(HMAC) · File/Plugin · mcp.json · Push API"]
        R --> O["Organelle Supervisors<br/>Per-server Goroutine · Circuit Breaker · Ping · Backoff Restart"]
        DP --> O
        D --> O
    end

    O -->|stdio| S1["Local MCP / mcp.json"]
    O -->|"HTTP / SSE / docker exec"| S2["Docker / WSL Containers"]
    O -->|"HTTP / SSE"| S3["LAN MCP Servers"]
    O -->|"HTTP + X-Cell-Hops"| S4["Peer cell-mcp Nodes"]
```

## Zero-Copy Data Plane Flow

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

**How "tokens saved" is counted.** Byte figures are measured. Token figures (`estimated_tokens_saved` in `/status` and the dashboard) are estimates at 4 bytes per token, counted at two points that do not overlap:

- **When a result spills**: the raw result size minus the handle card size. These are input tokens the model did not have to read.
- **When a handle is resolved into another tool's arguments**: the resolved size. These are output tokens the model did not have to write to pass the data on.

One payload can therefore count once when it is spilled and again each time it is passed to a tool. Real token counts depend on the client's tokenizer and the content.

## Project Layout

```text
cell-mcp/
├── cmd/
│   ├── cell-mcp/          # Main CLI binary
│   └── mock-mcp/          # Mock MCP server with heavy dataset tools for local testing
├── docs/
│   ├── architecture.md    # This document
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
