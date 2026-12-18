# Changelog

Notable changes per release. Full notes, binaries and checksums are on [GitHub Releases](https://github.com/YoonSungHyun-Git/cell-mcp/releases). Versions follow [Semantic Versioning](https://semver.org/); image tags keep the leading `v` (`ghcr.io/yoonsunghyun-git/cell-mcp:v1.6.4`).

## [Unreleased]

### Docs
- MIT license, `SECURITY.md`, `CONTRIBUTING.md`, issue templates, this changelog and [docs/deploy.md](docs/deploy.md).
- Client setup for Claude Code, Claude Desktop and `mcpServers` JSON clients, with and without a token.
- Default port-scan ranges documented; `routing.mode: semantic` marked experimental (it currently behaves like `meta`).

## [1.6.4] - 2026-12-18

### Security
- Downstream HTTP/SSE clients only follow redirects that keep the same scheme and host (max 5 hops).
- `upstream.auth_token` and `mesh.auth_token` are separate. The mesh token opens `/mcp` and the read-only API only; the control API needs the operator token.
- `policy.min_trust` also hides resources and prompts, `policy.deny` also applies to prompt names, and policy globs treat `/` like any other character.
- A token that references an unset `${ENV}` is a startup error instead of an empty token.

### Upgrade notes
- Mesh users must set `mesh.auth_token` (or `-mesh-token`) on every node.
- `auth_token: "${CELL_AUTH_TOKEN}"` needs the variable set; delete the line to run on loopback without a token.

## [1.6.3] - 2026-12-16

### Fixed
- Dashboard: the empty Activity message no longer wraps one word per line, and the Overview Activity card matches the height of the column beside it.

## [1.6.2] - 2026-12-16

### Fixed
- Dashboard: readable error drill-down (`GET /api/v1/errors`, newest 200 failed calls), a per-server detail page, every tool listed in the catalog, Tools split into Metrics and Catalog pages, paged lists, server alerts behind a header bell.

## [1.6.1] - 2026-12-16

### Fixed
- Servers that answer the optional `ping` with `Method not found` are treated as healthy instead of being restarted every ~45 s.

## [1.6.0] - 2026-12-16

### Added
- Server trust levels (`operator`, `local`, `network`, `registered`) with `policy.min_trust` and `policy.approved_servers`.
- Data plane limits: `dataplane.max_resolve_mb`, `dataplane.max_pipe_steps`, and refusal of blobs larger than their quota.
- Restart for servers that used up `health.restart.max_retries` (dashboard button and retry API).

### Changed
- Results of tools with an `outputSchema`, and `ImageContent`, are passed through instead of spilled (opt back in with `dataplane.spill_structured` / `dataplane.spill_images`).

### Fixed
- One organelle per server name under concurrent attach; tool metrics bounded and removed on detach; a full registration queue returns `503` with `Retry-After`.

## [1.5.1] - 2026-12-15

### Security
- Release binaries rebuilt with a patched Go toolchain.

### Added
- Multi-arch Docker images on `ghcr.io`, `-healthcheck` flag and container `HEALTHCHECK`, more CI checks (gofmt, staticcheck, govulncheck, Docker build).

## [1.5.0] - 2026-12-11

### Added
- Redesigned dashboard overview, recovery details per server, activity/mesh/access panels, charts and a schema-driven tool runner.
- `GET /api/v1/events`, `GET /api/v1/metrics/history`, `POST /api/v1/servers/{name}/retry`.

## [1.4.0] - 2026-12-11

### Security
- Tightened security defaults; fixes six security advisories. **Breaking changes**: see the README's Security Defaults section. Replaces the withdrawn v1.3.2.

## [1.3.1] - 2026-12-04

### Added
- Disk spill quota (`max_disk_mb`), background TTL reaper, bounded tool-metrics map.

## [1.3.0] - 2026-12-02

### Security
- `stdio` registration blocked on `/api/v1/register`; `-auto` binds to `127.0.0.1` by default; dashboard bearer-token support.

### Added
- Nested JSON Schema handle resolution, JSON-AST `cell__ref_pipe` placeholders, image and spill-to-disk support in the data plane.

Older releases: see [GitHub Releases](https://github.com/YoonSungHyun-Git/cell-mcp/releases).

[Unreleased]: https://github.com/YoonSungHyun-Git/cell-mcp/compare/v1.6.4...develop
[1.6.4]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.6.4
[1.6.3]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.6.3
[1.6.2]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.6.2
[1.6.1]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.6.1
[1.6.0]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.6.0
[1.5.1]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.5.1
[1.5.0]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.5.0
[1.4.0]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.4.0
[1.3.1]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.3.1
[1.3.0]: https://github.com/YoonSungHyun-Git/cell-mcp/releases/tag/v1.3.0
