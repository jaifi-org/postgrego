# Postgrego

Postgrego is a production-oriented template for a **PostgreSQL 17 + Go**
backend. It implements the auth, CRUD, storage, and admin subset that many
projects use from a self-hosted Supabase stack, without PostgREST, Studio, or
a JavaScript runtime in the data path.

It is **not a drop-in Supabase replacement**. If your application depends on
Studio, PostgREST query syntax, generic RPC, Supabase Realtime, edge
functions, or S3 storage, Postgrego will not run it unchanged. See
[ROADMAP.md](ROADMAP.md) for the explicit non-goals.

Postgrego is not affiliated with Supabase, Inc.

## What it is

Two processes:

```
postgres 17  +  core-api (Go, distroless non-root)
```

- `core-api` is a single Go binary built with the standard library and `pgx`.
- The product contract is a JSON manifest: tables, columns, roles, and buckets.
  The same binary serves any project; one stack per project.
- PostgreSQL is the only stateful dependency. Row-level security (RLS) is the
  tenant boundary; the API does not reimplement it in application code.
- Secrets are files mounted at `/run/secrets`. Postgres receives only database
  passwords.

## What it does

| Area | Routes |
|---|---|
| Auth | `POST /auth/login`, `POST /auth/refresh`, `POST /auth/logout`, `GET /auth/me`, `POST /auth/password`, `POST /auth/forgot`, `POST /auth/reset` |
| Google OAuth | `GET /auth/oauth/google/start`, `GET /auth/oauth/google/callback` |
| Data | `GET/POST/PATCH/DELETE /api/data/{table}` and `GET/PATCH/DELETE /api/data/{table}/{id}` |
| Storage | `GET/PUT/DELETE /api/files/{bucket}/{path}`, `POST /api/files/sign/{bucket}/{path}`, `GET /signed/files/{bucket}/{path}`, `GET /public/files/{bucket}/{path}` |
| Admin | `GET/POST /admin/users`, `GET/PATCH/DELETE /admin/users/{id}`, `GET /admin/tenants/{id}/users` (service key only) |
| Events | `GET /events` (tenant-scoped SSE, experimental) |
| Health | `GET /health` |

It does **not** provide: Studio, PostgREST, generic RPC, full realtime/replay,
public sign-up, MFA, e-mail verification, S3, HA, or a job queue.

Built with Go 1.27 and `pgx` 5.13; the only direct dependencies are `pgx`,
`golang-jwt`, and `x/crypto`.

## Requirements

- Docker Engine with Compose v2
- `openssl`
- `curl`
- `bash`
- Optional: `age` and `zstd` for encrypted backups (the bootstrap fetches a
  pinned, checksum-verified goose)

## Quickstart

`scripts/bootstrap.sh` takes a clean clone to a running stack. It generates the
secrets that are missing, creates the external volumes, fixes the storage
ownership for the non-root API, fetches a checksum-verified goose, starts
Postgres, applies migrations, builds and starts `core-api`, and creates the
first admin. It is idempotent and never runs `down -v` or deletes data.

```bash
git clone <your-repository> postgrego
cd postgrego
./scripts/bootstrap.sh        # or: make bootstrap
```

The first admin is created by `scripts/bootstrap-admin.sh` through
`POST /admin/users` with `create_tenant: true` and `role: owner`. Its e-mail and
password are printed **once**, and the password is not written to any file. Set
`POSTGREGO_ADMIN_EMAIL` and `POSTGREGO_ADMIN_PASSWORD` before bootstrapping if
you need fixed credentials. Other overrides: `POSTGREGO_PROJECT` and
`POSTGREGO_PORT`. Re-running the script is safe: existing secrets, volumes, and
an existing admin are kept.

The manual path below performs the same sequence step by step, for hosts where
you want to inspect or customize each stage.

### 1. Generate secrets

```bash
mkdir -p secrets secrets-api bin
umask 077

for name in app_user service_role migrator backup_role postgres; do
  openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c 40 \
    > "secrets/${name}_password"
done

openssl rand -base64 48 | tr -d '\n' > secrets/jwt_secret
openssl rand -base64 48 | tr -d '\n' > secrets/service_key
```

The API runs as the distroless `nonroot` user (uid 65532). Copy the secrets it
needs and give them the right owner and mode:

```bash
cp secrets/app_user_password \
   secrets/service_role_password \
   secrets/jwt_secret \
   secrets/service_key \
   secrets-api/

# OAuth is optional. The Compose file expects the file to exist, even if empty.
: > secrets-api/google_client_secret

chown root:65532 secrets-api/*
chmod 0440 secrets-api/*
chmod 0600 secrets/*
```

`secrets/jwt_secret` and `secrets/service_key` must be at least 32 bytes.

### 2. Create the external volumes

```bash
docker volume create postgrego_pgdata
docker volume create postgrego_storage
```

They are declared `external` on purpose: `docker compose down -v` must not
delete the database or the uploaded files.

### 3. Fetch goose

Migrations are run by a one-shot container. The runner expects a goose binary
at `bin/goose`:

```bash
./scripts/fetch-goose.sh
```

The script downloads the pinned `v3.24.1` release and refuses the binary if the
published SHA-256 does not match. To install by hand, download
`goose_linux_x86_64` (or `goose_linux_arm64`) from the goose release page to
`bin/goose`, `chmod +x` it, and verify the checksum yourself; an unverified
binary is replaced by the script.

### 4. Start Postgres

```bash
docker compose up -d postgres
docker compose logs -f postgres   # wait for "database system is ready"
```

`init/` runs once on the empty volume and creates the roles, schemas,
extensions, default privileges, and role timeouts. It does not create product
tables.

### 5. Apply migrations

```bash
./scripts/migrate.sh status
./scripts/migrate.sh up
```

This applies `00001_core.sql`, `00002_auth.sql`, `00003_app_example.sql`, and
`00004_core_api.sql`. See [docs/migrations.md](docs/migrations.md).

### 6. Start the API

```bash
docker compose --profile api up -d --build core-api
docker compose exec core-api /usr/local/bin/core-api healthcheck
```

The API is published on loopback at `127.0.0.1:${POSTGREGO_PORT}` (default
`8080`) for local smoke tests, and is also attached to the Compose edge network
at `172.30.0.10` for a reverse proxy. From the host:

```bash
export BASE_URL=http://127.0.0.1:8080
curl -sS "$BASE_URL/health"
```

A reverse proxy on the edge network can use `http://172.30.0.10:8080`. To drop
the loopback publish in production, override the service in a
`docker-compose.override.yml`; keep the `edge` network.

### 7. Create the first admin

`scripts/bootstrap-admin.sh` does this step for you (generating a random
password when none is set). To do it by hand: the admin API requires the
service key, not a user token. Create a user and a tenant in one call:

```bash
export SERVICE_KEY="$(cat secrets/service_key)"

curl -sS -X POST "$BASE_URL/admin/users" \
  -H "Authorization: Bearer $SERVICE_KEY" \
  -H 'Content-Type: application/json' \
  -d '{
    "email": "admin@example.com",
    "password": "change-me-please",
    "email_confirm": true,
    "name": "Admin",
    "create_tenant": true,
    "role": "owner"
  }'
```

The response contains the user. The tenant id is the user id because
`create_tenant` creates a personal tenant owned by that user. Log in:

```bash
curl -sS -X POST "$BASE_URL/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"change-me-please"}'
```

Keep the `access_token` and `refresh_token` from the response. The access token
is short-lived; use the refresh token against `/auth/refresh` when it expires.

### 8. First CRUD call

The example migration creates `app.items`, and the default manifest exposes it:

```bash
export TOKEN="<access_token from login>"

curl -sS "$BASE_URL/api/data/items?select=id,name,status&order=created_at.desc" \
  -H "Authorization: Bearer $TOKEN"

curl -sS -X POST "$BASE_URL/api/data/items" \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"First item","status":"active"}'
```

`tenant_id` and `user_id` are filled by the server; do not send them.

## Manifest example

`manifests/example.json` is the contract for the example schema:

```json
{
  "name": "example",
  "schema": "app",
  "tables": {
    "items": {
      "pk": "id",
      "has_user": true,
      "readable": ["id", "tenant_id", "name", "status", "user_id", "created_at", "updated_at"],
      "writable": ["name", "status"],
      "filterable": ["id", "name", "status", "user_id", "created_at"],
      "orderable": ["created_at", "name"],
      "read_roles": ["owner", "admin", "member"],
      "write_roles": ["owner", "admin"]
    }
  },
  "buckets": {
    "docs": { "public": false },
    "brand": { "public": true }
  }
}
```

- `readable` controls which columns can be selected and returned.
- `writable` controls which columns can be inserted or updated.
- `filterable` and `orderable` are separate allowlists.
- `read_roles` and `write_roles` accept `owner`, `admin`, and `member`. An
  empty list means "any authenticated member of the tenant". The service key
  bypasses these role lists.
- `has_user` fills `user_id` with the tenant id, following the template
  convention that the tenant id is the owner's user id. Leave it off if your
  tenant ids are not user ids.
- `open_read` and `open_write` are opt-in shortcuts that expose every existing
  column. They are useful for small trusted tables and dangerous for tables
  with tokens, secrets, or credentials; the API logs a warning when it sees a
  sensitive column name in an open table.
- `service_only` marks a global table with no `tenant_id`; it is reachable only
  with the service key and `X-Tenant-ID: *`.

Full reference: [docs/manifest.md](docs/manifest.md).

## Security model

Postgrego uses several layers; none of them is decorative.

### Database roles

| Role | Behavior |
|---|---|
| `migrator` | Owns schemas and tables, has `BYPASSRLS`, runs migrations. Not used by the API. |
| `app_user` | No `BYPASSRLS`, no superuser, short timeouts. The only role used for product data queries. |
| `service_role` | `BYPASSRLS`; used by auth, admin, storage metadata, and explicit cross-tenant backend calls. |
| `backup_role` | `BYPASSRLS` plus `pg_read_all_data`; used by `pg_dump` so RLS does not silently omit rows. |

Product tables must use `ENABLE` + `FORCE` RLS and a policy keyed on
`app.tenant_id`. `core-api` opens a transaction as `app_user`, sets
`app.tenant_id`, `app.user_id`, and `app.role` with `SET LOCAL`, and only then
runs the query. A missing tenant setting fails closed: the policy sees no
tenant and returns no rows.

### Tenant and role checks

The JWT contains the user id, tenant id, and role. Every data request also
verifies that the user still exists, is not disabled, the tenant is active,
and the membership still has the claimed role. The result is cached in process
for 10 seconds; an admin password change, ban, or delete invalidates the entry
immediately.

The manifest adds a second check: `read_roles` and `write_roles` are enforced
in the handler before SQL. `open_*` tables are explicitly opted in.

### Service key

The service key is a high-privilege backend credential:

- It authenticates `/admin/*`, cross-tenant reads, and backend jobs.
- `X-Tenant-ID: <uuid>` scopes a service call to one tenant.
- `X-Tenant-ID: *` allows cross-tenant access.
- `X-User-ID: <uuid>` identifies the acting user in an admin call; it is
  recorded in the audit row, never used as authentication.
- It must never be shipped to a browser or embedded in client code.

The browser client uses a user JWT. The optional `client/client.ts` exposes a
`serviceKey` option for server-side use only, and the README for that client
says so explicitly.

### Admin API

Every `/admin/*` route requires the service key; a user JWT is rejected with
`403 forbidden`.

| Route | Behavior |
|---|---|
| `GET /admin/users` | Paginated users (`page`, `perPage`, max 1000). With `?tenant_id=<uuid>`, only members of that tenant are listed. |
| `POST /admin/users` | Creates a user; `create_tenant`, `tenant_id` + `role`, or neither. |
| `GET /admin/users/{id}` | One user. |
| `PATCH /admin/users/{id}` | Email, name, password, or `ban_duration`. A password change or ban deletes the user's refresh tokens. |
| `DELETE /admin/users/{id}` | Hard delete, except a tenant owner, which returns `409 owns_tenant`; disable that user instead. |
| `GET /admin/tenants/{id}/users` | Same membership filter as `?tenant_id=`, and each user carries the `role` held in that tenant. |

### Admin audit

Create, update, and delete write a best-effort row to `core.audit_logs`, as does
the tenant-scoped listing. The row records the tenant, the action
(`admin.user.create`, `admin.user.update`, `admin.user.delete`,
`admin.tenant.users.list`), the target entity and id, the client IP (honoring
`CORE_API_TRUSTED_PROXIES`), the actor from `X-User-ID`, and a JSON `metadata`
object with the changed fields. Audit failures are logged as warnings and never
fail the administrative call, and an event with no resolvable tenant is skipped
with a warning. The global `GET /admin/users` list and `GET /admin/users/{id}`
are not audited. `core.audit_logs` is partitioned by month and is available to
product code and workers.

### Auth details

- argon2id with OWASP parameters; legacy bcrypt hashes are verified once and
  rehashed.
- HS256 JWT with `kid: v1`, issuer, expiry, and a short TTL.
- Refresh tokens are opaque, stored as SHA-256 hashes, rotated on every use,
  and grouped into families. Reuse of an already-used token revokes the family.
- Password change, password reset, and an admin ban or delete delete the user's
  refresh tokens.
- Login, password reset, and OAuth start have in-process reservation-based
  rate limits. They are per process, not shared across replicas.
- Google OAuth uses a state cookie (`HttpOnly`, `SameSite=Lax`, `Secure` on
  HTTPS) plus PKCE, and validates the ID token signature, issuer, audience,
  expiry, and verified e-mail.

### Storage

- Blob bytes live on the `postgrego_storage` volume; metadata lives in
  `core.files`.
- Private downloads are authorized through the `app_user` RLS policy.
- Public buckets are served from `/public/files` without a token.
- Signed links use an HMAC over the bucket/path with a TTL capped at one hour
  (default 60 seconds).
- Uploads are limited by `CORE_API_MAX_UPLOAD` and rejected with
  `413 too_large`; concurrent bodies are bounded by a semaphore that returns
  `503 upload_busy`. Each body is staged to a private temporary file,
  content-sniffed, installed atomically, and removed if the metadata write
  fails.
- `core.files` has a global `UNIQUE(bucket, path)`. Prefix storage paths with
  the tenant id if different tenants may use the same file name.

### SSE

`/events` is tenant-scoped and requires a user JWT. The product must attach the
`core.notify_change()` trigger to each table it wants to publish; the template
ships one for `app.items`. The trigger only sends `{schema, table, op, id,
tenant_id}`, and the hub resolves the table through the manifest before it
reads anything. A table is publishable only when it is in the manifest, has a
`tenant_id`, and has a single-column primary key; other tables drop their
events with a warning.

For each event the hub runs `select ... where <pk> = $1 and tenant_id = $2`, so
a NOTIFY for another tenant's row returns nothing. The payload is projected
through the manifest: only `readable` columns are emitted, or the whole row via
`to_jsonb` when `open_read` is true. Delete events carry only `{"id": ...}`.

SSE is still experimental: there is no replay or history, streams are per
tenant, and **role-gated SSE is not implemented** — the hub does not know the
subscriber's role, so a `member` receives events from tables whose
`read_roles` exclude `member`. Put row-level updates behind a query for
sensitive tables, and do not attach the trigger to tables that contain secrets.

## Configuration

Configuration is environment variables plus files. Variable names are
prefixed `CORE_API_`, `POSTGREGO_`, `SMTP_`, or `GOOGLE_`. Passwords, the JWT
secret, the service key, and the Google client secret are read from
`/run/secrets`, never from an environment variable value.

| Variable | Purpose |
|---|---|
| `CORE_API_LISTEN` | Listen address (default `:8080`) |
| `CORE_API_DB_HOST`, `CORE_API_DB_PORT`, `CORE_API_DB_NAME` | Database connection target |
| `CORE_API_DB_APP_USER`, `CORE_API_DB_SVC_USER` | Database roles (defaults `app_user`, `service_role`) |
| `CORE_API_APP_PASSWORD_FILE`, `CORE_API_SVC_PASSWORD_FILE` | Password files |
| `CORE_API_JWT_SECRET_FILE`, `CORE_API_SERVICE_KEY_FILE` | JWT and service key files |
| `CORE_API_JWT_ISSUER`, `CORE_API_JWT_TTL` | Issuer and access-token TTL |
| `CORE_API_MANIFEST` | Manifest path; empty means auth/admin only |
| `CORE_API_STORAGE_ROOT` | Blob root (default `/data/storage`) |
| `CORE_API_MAX_UPLOAD` | Upload limit in bytes |
| `CORE_API_TRUSTED_ORIGINS`, `CORE_API_PUBLIC_URL` | CORS origin and public URL for signed links |
| `CORE_API_TRUSTED_PROXIES` | CIDRs allowed to supply client IP headers |
| `CORE_API_LOGIN_MAX`, `CORE_API_LOGIN_IP_MAX`, `CORE_API_LOGIN_WINDOW` | Login limits |
| `CORE_API_HASH_CONCURRENCY`, `CORE_API_HASH_QUEUE_TIMEOUT` | argon2 concurrency guard |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET_FILE` | Google OAuth client |
| `GOOGLE_OAUTH_REDIRECT_URI`, `OAUTH_APP_URL` | OAuth callback and app URL |
| `SMTP_HOST`, `SMTP_PORT`, `SMTP_FROM`, `SMTP_FROM_NAME` | Password-reset mail |
| `SMTP_USER`, `SMTP_PASS_FILE` | Optional SMTP auth |
| `POSTGREGO_MANIFEST`, `POSTGREGO_MAX_UPLOAD`, `POSTGREGO_PUBLIC_URL`, `POSTGREGO_TRUSTED_ORIGINS`, `POSTGREGO_VERSION` | Compose-level wiring for the API |

Set production values in `.env` or your orchestrator. The Compose defaults are
development placeholders (`example.com` addresses, a private bridge subnet,
and an API port published on loopback).

## Operations

```bash
./scripts/bootstrap.sh            # clean clone -> running stack + first admin
./scripts/bootstrap-admin.sh      # create/verify the first admin only
./scripts/fetch-goose.sh          # pinned, checksum-verified goose
./scripts/pg.sh up | down | restart | logs | psql | psql-app | psql-mig
./scripts/migrate.sh status | up | down
./scripts/verify.sh
./scripts/test-rls.sh
./scripts/backup.sh
./scripts/backup-storage.sh
./scripts/restore-test.sh
./scripts/restore-test-storage.sh
```

`make bootstrap`, `make up`, `make migrate`, `make test`, and the other Makefile
targets delegate to these scripts.

Backups require an age key. The scripts use `AGE_KEY`
(default `~/.secrets/age-postgrego.key`), `AGE_PUB`, and `BACKUP_DIR`. They
write an encrypted dump plus a SHA-256 sidecar, use private temporary
directories, and apply retention. **No offsite copy is configured by default;
copy the age private key and the backups to another machine or bucket.**

Restore procedures, health checks, and upgrade steps are in
[docs/operations.md](docs/operations.md).

## Tests

```bash
cd core-api
gofmt -l .
go vet ./...
go test ./...
```

Integration tests are skipped unless `CORE_TEST_DSN` points to a disposable
database:

```bash
CORE_TEST_DSN='postgres://...' go test ./...
```

With the stack running, also execute:

```bash
./scripts/verify.sh
./scripts/test-rls.sh
```

`verify.sh` checks the Postgres configuration and role privileges.
`test-rls.sh` checks that `app_user` cannot read `core` internals and that the
tenant policies behave. Neither replaces a review of your own product tables.

## Project layout

```
postgrego/
├── docker-compose.yml       # postgres + core-api (profile api)
├── core-api/                # Go stdlib + pgx
│   ├── cmd/core-api/
│   └── internal/{api,auth,config,db,events,httpx,mail,storage}
├── client/client.ts         # optional dependency-free browser client
├── manifests/example.json   # example data contract
├── init/                    # one-time cluster bootstrap
├── migrations/              # goose migrations
├── scripts/                 # bootstrap, migrate, verify, backup, restore, manifest
├── Makefile                 # short aliases for the scripts
├── examples/curl.md         # end-to-end HTTP walkthrough
└── docs/                    # manifest, migrations, operations
```

## Multi-project use

The recommended shape is **one stack per project**: its own Postgres volume,
its own `core-api`, and its own manifest. Use a separate database or cluster
for projects that need regulatory isolation. Schema separation organizes
tables; RLS plus a per-project role is what actually isolates tenants.

A Go worker for product business logic is a separate service owned by the
product, not part of Postgrego.

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md), follow the
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md), and report security issues through
[SECURITY.md](SECURITY.md). Contributions are accepted under the Apache
License 2.0 with a Developer Certificate of Origin sign-off.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Third-party
components and their licenses are listed in [THIRD-PARTY.md](THIRD-PARTY.md).

Postgrego is not affiliated with Supabase, Inc.
