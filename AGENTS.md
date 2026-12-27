# AGENTS.md

This file is the single source of truth for coding agents working in `PandaWiki` (Fly Version / 乘风版).
`CLAUDE.md` points here so repository guidance stays consistent across tools.
Prefer small, targeted changes that match the repository's existing patterns.
Communicate with the user in Chinese unless they explicitly ask otherwise.

## Project Overview & Architecture (5-Container Stack-Slim)

PandaWiki is an AI-powered open-source knowledge base system (AGPL-3.0). The Fly Version (`stack-slim`) runs a streamlined **5-container** architecture (legacy Raglite / MQ / standalone consumer services have been removed):

1. **PostgreSQL 16 (`pgvector` + `pg_trgm`)** — Primary relational store, `rag_chunks` hybrid vector/trigram index, and `rag_jobs` durable async queue.
2. **Redis 7** — Cache, sessions, distributed locks, and rate limiting.
3. **API Server (`backend/cmd/api/`)** — Go Echo v4 API (port `8000`) with embedded RAG job worker (`RUN_WORKER=1`), GitHub sync scheduler, static admin server (`ADMIN_PORT=2443`), and object-storage proxy (`/static-file/*`). Exposes `/health` (liveness) and `/ready` (real PG + Redis readiness probe).
4. **Web App (`web/app/`)** — Next.js 16 user-facing knowledge base site (port `3010`).
5. **Caddy 2.10** — Reverse proxy and TLS termination (dynamic route sync via Caddy Admin socket).

External storage: S3-compatible object storage (e.g., Aliyun OSS / MinIO).

## Repository Layout

- `backend/` — Go backend (`cmd/api/`, `cmd/migrate/`, layered `handler/` → `usecase/` → `repo/` → `domain/`, `store/pg/`, `store/rag/`).
- `web/` — `pnpm` workspace root (`pnpm` only).
- `web/admin/` — React 19 + Vite admin console (Redux Toolkit, MUI, `@ctzhian/ui`, TipTap).
- `web/app/` — Next.js 16 user-facing web app (MUI, markdown-it, mermaid).
- `web/packages/` — Shared UI/theme/icon packages (`@panda-wiki/icons`, `@panda-wiki/themes`, `@panda-wiki/ui`).
- `docs/` — Deployment guides (`docs/deploy/quickstart.sh`), architecture and release notes.

## Backend Layer Boundaries

Strict layer separation — never put business rules into HTTP handlers:

- `handler/` — HTTP/MQ handlers (Echo v4). Validate input, call usecase, format response.
- `usecase/` — Business logic and transaction orchestration.
- `repo/` — Data access (`repo/pg/`, `repo/cache/`, `repo/mq/`, `repo/ipdb/`).
- `domain/` & `api/` — Domain models and request/response DTOs.
- `store/pg/` — PostgreSQL connection pool, fresh deploy SQL (`store/pg/migration/full_fresh_deploy.sql`), and idempotent column/index upgrades (`ensureUpgradedColumns` in `store/pg/pg.go`).
- `store/rag/` — PGVector + `pg_trgm` hybrid RAG engine (`PGRAG`, chunking, RRF fusion).

Receiver names: short and consistent — `u` (usecase), `h` (handler), `r` (repo).

## Database Schema Changes (Mandatory Double-Write)

Every PostgreSQL schema change MUST be applied in **both** places:

1. `backend/store/pg/migration/full_fresh_deploy.sql` (for fresh deployments).
2. `backend/store/pg/pg.go` (`ensureUpgradedColumns`) with idempotent `IF NOT EXISTS` DDL (for existing deployments upgrading in place).

## Tooling Versions & Core Commands

- **Go**: `1.26.0` (from `backend/go.mod`).
- **Frontend**: `pnpm` only (`web/admin`: Vite 8 + React 19; `web/app`: Next.js 16).
- **Host constraint**: Do not start persistent project dev/prod servers directly on the macOS host; use Docker/VM when running services.

### Backend (`cd backend`)

```bash
go build ./...                       # Build all packages
go test -race ./...                  # Run all tests with race detector
go test -race ./usecase -run TestX   # Run targeted test
make generate                        # Regenerate Swagger docs + Wire DI
make lint                            # Full delivery gate: generate + go mod tidy + golangci-lint
golangci-lint run                    # Quick lint only
```

### Frontend (`cd web`)

```bash
pnpm install --prefer-offline        # Install workspace dependencies
pnpm --dir admin build               # Admin typecheck (tsc -b) + Vite build
pnpm --dir app lint                  # App ESLint check
pnpm --dir app build                 # App Next.js production build
node app/tests/markdown-security.test.cjs  # Markdown XSS/security regression suite
```

## Code Style & Conventions

### Go

- Always format with `gofmt`/`goimports`; group imports as stdlib → third-party → local.
- Request structs end with `Req`, response structs with `Resp`.
- Wrap errors with context (`fmt.Errorf("...: %w", err)`); check sentinels with `errors.Is`.
- Never swallow errors silently; log internals via `u.logger.Error(...)` and return safe user-facing errors via `h.NewResponseWithError(...)`.
- Propagate `c.Request().Context()` in handlers; close streaming readers (`defer resp.Close()`).

### TypeScript / React

- Prettier formatting: 2-space indent, single quotes, trailing commas, LF endings.
- Use `@/` path aliases in `web/admin`. Prefer explicit types; avoid `any`.
- Clean up `AbortController` / SSE subscriptions on unmount and modal close.
- Do not hand-edit generated swagger files under `web/admin/src/request/`; use thin wrappers (e.g., `nodeStream.ts`) for streaming endpoints.
- When backend Swagger annotations or DTOs change, run `cd backend && make generate` and keep frontend request types synchronized.

## Verification Checklist (Required Before Delivery)

1. `cd backend && make lint` (or `make generate` + `golangci-lint run` when `pro/` submodule is absent)
2. `cd backend && go test -race ./...`
3. `cd web/admin && pnpm build`
4. `cd web/app && pnpm lint && pnpm build`
5. `node web/app/tests/markdown-security.test.cjs`
