# Agent Guidelines for cell-mcp

## Git & Branching Conventions
- Write all commit messages, PR titles, PR descriptions, and release notes in **English** using Conventional Commits (`feat:`, `fix:`, `ci:`, `docs:`, `refactor:`, `test:`).
- Use the `develop` -> `main` batched release flow:
  - Develop features and fixes on typed branches (`feat/...`, `bug/...`, `fix/...`, `ci/...`) targeting `develop`.
  - Keep finished feature/bug branches unless the user explicitly asks to delete them.
  - Batch releases by opening a single `develop` -> `main` PR and merging with a merge commit so `.github/workflows/release.yml` runs once per release.

## Pull Request & Release Note Descriptions
- `.github/workflows/release.yml` copies the merged PR body directly to the top of the GitHub Release notes and automatically appends `## Commits` (categorized by commit type), `---`, `## What's Changed`, `## New Contributors`, and `**Full Changelog**`.
- Therefore, whenever creating a `develop` -> `main` release PR (or any PR targeting `main`):
  1. Inspect all commits since the latest `v*.*.*` tag (`git log <latest-tag>..HEAD --no-merges`).
  2. Automatically generate the PR description starting with `## Highlights`, grouped into clear thematic subsections (e.g. `### Security & Bug Fixes`, `### Zero-Copy Data Plane`, `### Observability, Policy & Discovery`, `### CI, Docker & Distribution`) with concise `**Bold title**: description` bullets.
  3. Omit internal PR review boilerplate (such as `## Verification` checklists or "Merging this PR triggers...") from release PR bodies so the published GitHub Release notes stay clean.
  4. Do not manually duplicate `## Commits`, `## What's Changed`, `## New Contributors`, or `**Full Changelog**` inside the PR description — the release workflow appends those automatically.

## Communication & Writing Style
- Keep prose, documentation, PR text, and announcements direct and plain; avoid AI marketing buzzwords or excessive hype.
