# PickemsBot

Discord bot for CS2 tournament pick'ems, written in Go. Data lives in PostgreSQL (schema in `migrations/`). Standards below mirror `CONTRIBUTING.md`.

## Layout

- `main.go` - entrypoint
- `bot/` - Discord command handlers and runtime
- `app/` - application logic behind the handlers
- `store/` - PostgreSQL access
- `tournament/`, `scoring/` - bracket formats and pick scoring
- `sources/`, `ingest/` - external data (Liquipedia, PandaScore, VRS) and seeding jobs
- `web/` - HTTP server, pollers, observability
- `config/`, `metrics/`, `models/`, `internal/testutil/` - shared support

## Before opening a PR

`./scripts/quality_check.sh` must pass. It mirrors the CI workflow "CI - Go Full Quality Check". Docker must be running because store tests use testcontainers. Run it before every commit that is headed for a PR, and never open a PR while it fails.

It runs, in order and halting on the first failure:

1. `gofmt -l .` (fix with `gofmt -w .`)
2. `go build ./...`
3. `go vet ./...` and `go vet -tags=integration ./...`
4. `golint ./...` (any output fails)
5. `staticcheck ./...` and `staticcheck -tags=integration ./...`
6. `go test ./... -tags=test`
7. `go test ./... -tags=test,integration -coverpkg=./... -coverprofile=coverage.out`
8. Total coverage must be at least 80%
9. `govulncheck ./...`

For quick iteration use `go test ./... -tags=test`. Do not rely on it alone, since it skips the integration tests and the coverage gate.

## Tests and coverage

- Total coverage must stay at or above 80%. Coverage is unit plus integration with `-coverpkg=./...`, so code exercised from another package's tests counts.
- New features and bug fixes ship with tests. Cover new functions, new branches (including error paths), and add a regression test for every fixed bug.
- Store tests carry the `integration` build tag and run against a throwaway Postgres via testcontainers.
- Do not lower the threshold, exclude files from coverage, or skip tests to get the gate to pass. If the gate fails, add real tests or tell the user.
- Do not add tests or code purely to satisfy the gate when the written plan says not to. Raise it with the user instead.

## Database

The schema is defined only by the numbered golang-migrate files in `migrations/`. Read them for table definitions; do not duplicate them in docs.

- Schema changes go in a new migration with both `.up.sql` and `.down.sql`. Never edit a migration that has already shipped.
- The bot does not apply migrations at startup. Apply them with `migrate -path migrations -database "$POSTGRES_URI" up`.
- Store integration tests load the migrations into a testcontainers Postgres, so a schema change needs matching store tests.

## Conventions

- Conventional Commits: `<type>(optional-scope): <imperative summary>`, about 50 chars. Types: feat, fix, docs, style, refactor, test, chore.
- Branch names: `feat/...`, `fix/...`, `chore/...`. Work off `main`, never push to it.
- Update README or docs when behavior or APIs change.
- Keep comments short. No rationale or thought-process comments, and no comments on self-evident code.
- When modifying code, check that the surrounding comments are still accurate, especially doc comments describing what a function does. Also check the comments at its callers, in case they describe the old behavior.
- Comments describe the current code only. No history ("previously", "now", "changed from", "no longer"); git has that.
- No em-dashes in code, strings, comments or docs. Use hyphens.
- Do not set `test = false` in `config.toml`. `test = true` is the private test server and `false` is live production.
- Never commit or push unless asked, and a past request does not cover later work.

## PR descriptions

State which parts are AI-generated. Reference an issue with `Closes #N` when one exists. This is a personal project, so do not open a new issue for every change.
