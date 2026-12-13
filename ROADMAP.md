# Roadmap

This roadmap states what v0.1 is for and what it deliberately does not try to
be. It is a scope document, not a promise of dates.

## v0.1 — current scope

Postgrego v0.1 is a production-oriented template for a small self-hosted
backend:

- PostgreSQL 17 with a `core` schema and one product schema.
- A single Go `core-api` exposing:
  - password auth, refresh/logout, password reset, and Google OAuth;
  - manifest-driven CRUD with tenant isolation and role checks;
  - local file storage with public and signed links;
  - service-key-only user administration;
  - tenant-scoped SSE as an experimental change feed.
- Goose migrations, cluster bootstrap, encrypted backups, and restore tests.
- Docker Compose deployment with secrets in files and a hardened Postgres
  container.

The target operator is a team that wants a small, auditable backend on one
server and is willing to own the product schema, UI, workers, and business
logic.

## Explicit non-goals

These are out of scope for v0.1 and should not be inferred from the API shape:

- **Supabase Studio.** There is no admin UI, table editor, SQL editor, or
  dashboard. Administration is HTTP/curl or your own UI.
- **PostgREST compatibility.** The data API implements a deliberately small
  subset: flat selects, a fixed filter set, ordering, pagination, and count.
  Embedded resources, arbitrary SQL, and PostgREST operators outside the
  documented set are rejected.
- **Generic RPC.** There is no `/rpc` endpoint and no way to call a SQL
  function by name from the browser. Product operations become explicit Go
  endpoints.
- **Full realtime.** SSE is a one-way, best-effort change feed with no replay,
  no presence, no broadcast channels, and no per-row authorization beyond the
  tenant. Treat it as experimental.
- **High availability.** No replication, failover, leader election, or
  zero-downtime deploy. The template runs one Postgres and one API process.
- **S3 or object-store storage.** Files live on a local volume. There is no
  S3 backend, CDN integration, multipart upload, or cross-region replication.
- **Public sign-up and social login beyond Google.** Users are created by the
  admin API; Google is the only OAuth provider.
- **MFA, e-mail verification, and organization invitations.** Not implemented.
- **A job queue, scheduler, cache, or message broker.** Use PostgreSQL tables
  (`core.outbox`) and your own Go worker if you need one.
- **Multi-region or multi-cluster tenancy.** The recommendation is one cluster
  per deployment, one product schema per deployment, and RLS for tenants
  inside it.
- **Product features.** No CRM, billing, e-mail marketing, WhatsApp, AI, or
  vertical-specific schema ships with the template.

## Possible later work

Ideas that may be considered after v0.1, in no particular order:

- A shared rate limiter and a documented reverse-proxy profile.
- Optional S3-compatible storage behind the same API.
- A signed, allowlisted SSE projection per table and a replay cursor.
- Better observability: request ids, metrics, and slow-query dashboards.
- Automated integration tests against an ephemeral Postgres in CI.
- Release artifacts with SBOM, image signatures, and reproducible builds.
- A migration lint that checks `tenant_id`, RLS `FORCE`, grants, and notify
  triggers for every new product table.
- Tenant-filtered admin user listing, admin audit logging, and a durable audit
  export.
- Documentation translations beyond English and Brazilian Portuguese.

Nothing in this section is committed. Open an issue with the use case before
building it.
