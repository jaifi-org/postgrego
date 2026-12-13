# Changelog

All notable changes to Postgrego are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project
aims to follow [Semantic Versioning](https://semver.org/).

## [0.1.0] - 2026-12-13

First public template release. Postgrego is a PostgreSQL 17 + Go template for
the auth, CRUD, storage, and admin subset of a self-hosted backend. It is not
a drop-in replacement for Supabase: see `ROADMAP.md` for non-goals.

### Added

- `core-api` (Go, standard library + pgx) with a distroless non-root image and
  a single static binary.
- Authentication: password login, refresh, logout, `/auth/me`, password
  change, forgot/reset by e-mail token, and Google OAuth 2.0 with state cookie
  and PKCE.
- argon2id password hashing with legacy bcrypt verification and transparent
  rehash on login.
- HS256 JWTs with a `kid` header, short access-token TTL, and refresh-token
  families with rotation and reuse detection.
- Manifest-driven Auto-CRUD for `GET/POST/PATCH/DELETE /api/data/{table}` and
  row routes, with `readable`, `writable`, `filterable`, `orderable`,
  `read_roles`, and `write_roles`.
- Local blob storage with `/api/files`, `/public/files`, and
  `/signed/files`; uploads are staged, content-sniffed, and atomic.
- Tenant-scoped SSE at `/events`, with an example `NOTIFY` trigger for
  `app.items`.
- Service-key-only user administration at `/admin/users`.
- Goose migrations: `00001_core.sql`, `00002_auth.sql`,
  `00003_app_example.sql`, and `00004_core_api.sql`.
- Cluster bootstrap (`init/`) for roles, schemas, extensions, default
  privileges, and per-role timeouts.
- Encrypted backup and restore-test scripts for the database and the storage
  volume (`scripts/backup.sh`, `scripts/backup-storage.sh`,
  `scripts/restore-test.sh`, `scripts/restore-test-storage.sh`).
- Optional dependency-free browser client in `client/client.ts`.
- Documentation for the manifest, migrations, operations, the HTTP/curl flow,
  security reporting, contribution, and release scope.

### Security

- `app_user` has no `BYPASSRLS`; product tables use `ENABLE` + `FORCE` RLS and
  policies keyed on `app.tenant_id`.
- `tenant_id`, `user_id`, `created_by`, `updated_by`, and `created_at` are
  server-controlled; the client cannot move a row to another tenant.
- Upserts in tenant-scoped tables include a tenant guard in the `ON CONFLICT`
  clause.
- `open_read` and `open_write` are opt-in and log a warning when a sensitive
  column name is exposed; the manifest generator emits explicit allowlists by
  default.
- Login, password-reset, and OAuth-start limiters reserve an attempt atomically
  before verification and cap their in-memory maps.
- Changing or resetting a password revokes existing refresh tokens.
- Deleting or disabling a user through the admin API invalidates sessions;
  disabled users and inactive tenants are rejected by the auth middleware.
- The service key is compared in constant time and is never needed by the
  browser. Admin routes require it in addition to authentication.
- Uploads reject oversized bodies with a typed `413`, limit concurrent body
  reads, use a per-path advisory lock, and preserve the previous blob if the
  metadata write fails.
- Passwords are read from files under `/run/secrets`; Postgres receives only
  the database passwords, never the JWT secret or service key.
- Backups use a private temporary directory, age encryption, SHA-256 sidecar
  files, and retention; restore tests run against a disposable container.

### Known limitations

- No Supabase Studio, PostgREST compatibility layer, generic RPC, or full
  realtime/replay.
- SSE is experimental: there is no replay, no channel authorization beyond the
  tenant, no column projection, and the product must attach the notify trigger
  to each table.
- No public sign-up, MFA, e-mail verification flow, or social providers other
  than Google.
- The admin user list is global to the stack; tenant-filtered admin listing is
  not implemented in 0.1.
- Admin actions are not written to `core.audit_logs` by `core-api`. The table
  exists for product/worker use; an audit trail for admin calls is not part of
  this release.
- Rate limits are in-process; multi-instance deployments need a shared edge
  limiter.
- Single-node deployment only. No HA, failover, connection pooler, S3 storage,
  or object-store backend.
- `core.files` uses a global `UNIQUE(bucket, path)`; callers should prefix
  paths with the tenant id to avoid collisions.
