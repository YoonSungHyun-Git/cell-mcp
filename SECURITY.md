# Security Policy

## Supported versions

Security fixes go into the latest release line only.

| Version | Supported |
|---------|-----------|
| 1.6.x (latest) | Yes |
| < 1.6 | No — upgrade to the latest release |

## Reporting a vulnerability

Please do **not** open a public issue, pull request or discussion for a security problem.

Report it privately through GitHub: open the repository's **Security** tab and choose **Report a vulnerability**. Include:

- the cell-mcp version (`cell-mcp -version`) and how it is run (binary, `go install`, Docker)
- the relevant configuration, with tokens and secrets removed
- steps to reproduce and what an attacker gains

You will get an acknowledgement within a few days. Fixes are developed in a private fork linked to the advisory, released as a patch version, and the advisory is published after the release.

## Hardening checklist

- Keep the gateway on `127.0.0.1` unless clients on other machines need it; a non-loopback bind requires `upstream.auth_token`.
- Use different values for `upstream.auth_token` (operator) and `mesh.auth_token` (shared with peers).
- Set `policy.min_trust` (for example `local`) when auto-discovery is on, and approve network or self-registered servers explicitly with `policy.approved_servers`.
- Prefer `CELL_AUTH_TOKEN` or a config file over `-auth-token` on the command line, which other local users can see in the process list.
