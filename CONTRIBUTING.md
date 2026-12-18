# Contributing

Thanks for helping improve cell-mcp. Security problems go through [SECURITY.md](SECURITY.md), not public issues.

## Branches and pull requests

- `develop` is the integration branch. `main` holds released code.
- Branch from `develop` with a prefix that matches the change: `fix/...`, `feat/...`, `docs/...`, `ci/...`.
- Open the pull request against `develop`. Pull requests are merged with a merge commit.
- A release is a pull request from `develop` to `main`. When it is merged, the release workflow tags the version, builds the binaries and pushes the `ghcr.io` image.

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/) in English:

| Prefix | Effect on the next release |
|---|---|
| `fix:` | patch version (`1.6.4` → `1.6.5`) |
| `feat:` or a `feat/` branch | minor version (`1.6.4` → `1.7.0`) |
| `type!:` or `BREAKING CHANGE` | major version |
| `docs:`, `test:`, `ci:`, `chore:` | patch version, unless skipped |

Changes that only touch `*.md`, `docs/` or `.github/` do not trigger a release. For other changes that should not be released (for example `LICENSE` or example configs), put `[skip release]` in the merge commit message, which is the pull request title.

## Before you push

```bash
gofmt -l ./cmd ./internal      # prints nothing when formatted
go vet ./...
go test -race -count=1 ./...
```

CI runs the same tests on Linux and Windows plus cross-compilation, `staticcheck`, `govulncheck` and a Docker build. All six checks must pass before a pull request can be merged into `develop` or `main`.

## Code notes

- Downstream strings reach the dashboard only through `textContent`; never use `innerHTML`.
- New limits, policies and validation need a test for the rejected case, not only the accepted one.
- Keep `README.md` and `README.ko.md` in step: a change to one goes into the other in the same pull request.
