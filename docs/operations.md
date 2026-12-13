# Operations

This page covers the day-to-day operation of a Postgrego stack: secrets,
migrations, health, backups, restore, and upgrades. The quickstart is in
[README.md](../README.md); the data contract is in [manifest.md](manifest.md).

## First boot

`./scripts/bootstrap.sh` (or `make bootstrap`) performs the whole first-boot
sequence: missing secrets, `.env`, external volumes, storage ownership, goose,
Postgres, migrations, the API, and the first admin. It is idempotent and never
removes volumes or data. On a host where you want each stage inspected
separately, follow the manual steps in [README.md](../README.md).

Only `scripts/bootstrap-admin.sh` creates the admin, through
`POST /admin/users` with `create_tenant: true`. It prints the generated password
once; nothing is written to the repository. Re-running it is safe and reports
`admin já existe` on HTTP 409.

## Secrets

Secrets are files, never environment values with the secret in them.

`secrets/` is consumed by Postgres and the migration runner:

```
secrets/app_user_password
secrets/service_role_password
secrets/migrator_password
secrets/backup_role_password
secrets/postgres_password
```

`secrets-api/` is consumed by the API as the distroless `nonroot` user
(uid 65532):

```
secrets-api/app_user_password
secrets-api/service_role_password
secrets-api/jwt_secret
secrets-api/service_key
secrets-api/google_client_secret   # may be empty to disable OAuth
secrets-api/smtp_password          # optional
```

Recommended ownership and mode:

```bash
chown root:65532 secrets-api/*
chmod 0440 secrets-api/*
chmod 0600 secrets/*
```

The Postgres container receives only the database passwords. `jwt_secret` and
`service_key` are mounted only into the API. The service key authenticates the
backend for admin and cross-tenant work; it must never reach a browser.

Rotating secrets:

- **JWT secret**: replace `secrets-api/jwt_secret` and restart the API. All
  access tokens become invalid and users must log in again (refresh tokens
  remain in the database but cannot mint a token signed with the old secret).
- **Service key**: replace `secrets-api/service_key`, restart the API, and
  update every backend that uses it before the old key is removed.
- **Database password**: `ALTER ROLE <role> PASSWORD ...` as `postgres`, update
  the file, and restart the affected service.
- **Google client secret**: rotate in the Google console, replace the file, and
  restart the API.

## Migrations

```bash
./scripts/migrate.sh status
./scripts/migrate.sh up
./scripts/migrate.sh down      # one step
```

The runner starts a one-shot `postgres:17-bookworm` container on
`<project>_net` (default `postgrego_net`), mounts the migrations and
`bin/goose`, reads `secrets/migrator_password` inside the container, and runs
goose. No password is passed on the host command line.

`migrator` owns the schemas and has `BYPASSRLS`, but is not a superuser. A
restore into a brand-new cluster still needs `postgres` to create roles and
fix ownership.

An applied migration is immutable. Add the next number; do not edit it. See
[migrations.md](migrations.md).

## Health and logs

```bash
docker compose ps
docker compose logs --tail=100 postgres
docker compose logs --tail=100 core-api

# The image is distroless; the binary has a healthcheck subcommand.
docker compose exec core-api /usr/local/bin/core-api healthcheck

# The API is published on loopback (127.0.0.1:${POSTGREGO_PORT:-8080}) and also
# reachable on the edge network at 172.30.0.10 for a reverse proxy.
curl -sS http://127.0.0.1:8080/health
```

`/health` checks both database pools and returns `503` if either is down. The
API logs JSON (`slog`) with `status` and `dur_ms` per request. It sets
`X-Content-Type-Options: nosniff`.

Common responses:

| Response | Meaning |
|---|---|
| `401 unauthorized` / `invalid_token` | Missing, malformed, or expired access token. |
| `401 account_disabled` | The user was disabled after the token was issued. |
| `403 tenant_inactive` | The tenant status is not `active`. |
| `403 forbidden_role` | The JWT role is not in `read_roles`/`write_roles`. |
| `403 forbidden` | An `/admin/*` route was called without the service key. |
| `404 unknown_table` | Table not in the manifest, or service-only without a service key. |
| `400 bad_request` | Invalid payload, role, or `tenant_id` UUID. |
| `400 filter_required` | Bulk update/delete without a filter or explicit `all=true`. |
| `409 email_exists` | Admin create/update with an e-mail already in use. |
| `409 owns_tenant` | Delete of a tenant owner; disable the user instead. |
| `413 too_large` | Upload above `CORE_API_MAX_UPLOAD`. |
| `503 upload_busy` | Upload concurrency semaphore is full; retry. |
| `503 events_off` | SSE hub is not configured. |

## Admin API and audit

Every `/admin/*` route requires the service key; a user JWT receives `403
forbidden`.

| Route | Behavior |
|---|---|
| `GET /admin/users` | Paginated (`page`, `perPage` up to 1000). `?tenant_id=<uuid>` filters by `core.tenant_members`. |
| `POST /admin/users` | Creates a user; optionally with `create_tenant`, or `tenant_id` + `role`. Returns `201` or `409 email_exists`. |
| `GET /admin/users/{id}` | One user, `404` when absent. |
| `PATCH /admin/users/{id}` | Email, name, password, `ban_duration` (`none` lifts a ban). A password change or ban deletes refresh tokens and clears the session cache. |
| `DELETE /admin/users/{id}` | Hard delete. A tenant owner returns `409 owns_tenant`; disable instead. Returns `204`. |
| `GET /admin/tenants/{id}/users` | Members of one tenant with their `role` in that tenant. |

Create, update, delete, and the tenant-scoped listing write a best-effort row to
`core.audit_logs`: `tenant_id`, actor `user_id` from `X-User-ID`, `action`
(`admin.user.create`, `admin.user.update`, `admin.user.delete`,
`admin.tenant.users.list`), `entity`, `entity_id`, `ip` (respecting
`CORE_API_TRUSTED_PROXIES`), `metadata` (JSON of the changed fields), and
`created_at`. The tenant is taken from the metadata, the target user's
membership (owner first), or `X-Tenant-ID`; if none resolves, the event is
skipped with a warning. Audit failure is logged as a warning and never fails the
administrative call. The global `GET /admin/users` and `GET /admin/users/{id}`
are not audited.

`core.audit_logs` is range-partitioned by month. The initial migration creates
monthly partitions from 2026-12 through 2027-12, and migration `00005` adds a
DEFAULT partition so inserts never fail after the range is exhausted. Add
monthly partitions ahead of time for better pruning. Drop old partitions deliberately to
satisfy your retention policy.

## SSE

`GET /events` keeps one `LISTEN` connection per API process and fans out to
subscribers of the same tenant. Events are published only for manifest tables
that have `tenant_id` and a single-column primary key; the row is re-read with
`where <pk> = $1 and tenant_id = $2` and the payload is projected to `readable`
columns (`to_jsonb` for `open_read`). Delete events carry only `{"id": ...}`.
Streams are per tenant, have no replay, and drop events for slow consumers
(clients should re-query). The hub does not check roles, so role-gated SSE is not
implemented: do not attach `core.notify_change()` to role-restricted or
secret-bearing tables.

## Backups

Two independent backups are required: the database and the storage volume.
Neither is useful without the age private key.

### Database

```bash
AGE_KEY="$HOME/.secrets/age-postgrego.key" \
BACKUP_DIR="$PWD/backups" \
./scripts/backup.sh
```

What the script does:

- runs `pg_dump -Fc -Z 6` as `backup_role` (which has `BYPASSRLS` and
  `pg_read_all_data`, so RLS does not omit rows);
- writes the clear dump to a private temporary file in `BACKUP_DIR` (0600,
  `mktemp`) and removes it on exit or failure;
- encrypts with `age` to `postgrego-YYYYMMDD-HHMM.dump.age`;
- writes `postgrego-*.dump.age.sha256`;
- records best-effort row counts for the schemas known to the script;
- keeps 30 days of encrypted dumps and row-count files;
- removes clear `postgrego-*.dump` files older than one day, as a cleanup for
  interrupted legacy runs.

Variables: `BACKUP_DIR`, `AGE_KEY`, `AGE_PUB`, `PG_CONTAINER`.

Schedule it from cron or a timer. A six-hour interval gives an RPO of six
hours; choose based on your data. The database is recoverable from the dump,
but only if the key survives.

### Storage

```bash
AGE_KEY="$HOME/.secrets/age-postgrego.key" \
BACKUP_DIR="$PWD/backups" \
./scripts/backup-storage.sh
```

What the script does:

- reads the storage volume at `SRC` (default
  `/var/lib/docker/volumes/postgrego_storage/_data`);
- tars it with numeric owner into a private temporary directory (`mktemp -d`,
  0700);
- compresses with zstd and encrypts with age;
- writes a SHA-256 sidecar;
- keeps 7 daily, 28 weekly (Sunday), and 90 monthly (day 01) copies;
- removes clear tar files older than one day as cleanup.

Variables: `BACKUP_DIR`, `AGE_KEY`, `AGE_PUB`, `SRC`, `TMPDIR`.

Stop writes (or stop the API) for a fully consistent point-in-time archive.
The script protects the archive at rest, not the consistency of a live
filesystem.

### Offsite

There is no offsite destination configured by default. Copy the encrypted
dumps and the age private key to another machine. A backup that exists only on
the same disk as the database is not a backup.

## Restore

### Verify a database dump

```bash
AGE_KEY="$HOME/.secrets/age-postgrego.key" \
./scripts/restore-test.sh backups/postgrego-YYYYMMDD-HHMM.dump.age
```

The script starts a disposable Postgres container with no network, creates the
roles referenced by the dump, restores with `pg_restore`, compares table and
policy counts, and compares row counts when the sidecar exists. All clear
material stays in a private `mktemp -d` directory and is removed on exit,
including on failure.

### Manual database restore

Restore into a new database. Do not overwrite production while testing.

```bash
export AGE_KEY="$HOME/.secrets/age-postgrego.key"
export DUMP="backups/postgrego-YYYYMMDD-HHMM.dump.age"
export TMP="$(mktemp -d)"
chmod 700 "$TMP"

age -d -i "$AGE_KEY" "$DUMP" > "$TMP/restore.dump"

docker exec postgrego-postgres createdb -U postgres restore_check
docker cp "$TMP/restore.dump" postgrego-postgres:/tmp/restore.dump
docker exec postgrego-postgres \
  pg_restore -U postgres -d restore_check --no-owner --no-privileges \
  /tmp/restore.dump

docker exec postgrego-postgres dropdb -U postgres restore_check
rm -rf "$TMP"
```

If the dump is restored into an empty cluster, create the roles from `init/`
first. `--no-owner` avoids ownership errors when the role names differ; review
grants afterward. A production restore that replaces data is destructive:
take a fresh dump, stop the API, restore, verify, and only then start the API.

### Verify a storage archive

```bash
AGE_KEY="$HOME/.secrets/age-postgrego.key" \
./scripts/restore-test-storage.sh backups/storage-YYYYMMDD-HHMM.tar.zst.age
```

The script checks the encrypted file's SHA-256, decrypts and decompresses it to
a private temporary directory, samples files, and compares checksums against
the live volume. It fails if the archive is empty or a sample differs.

### Manual storage restore

```bash
age -d -i "$AGE_KEY" backups/storage-YYYYMMDD-HHMM.tar.zst.age \
  | zstd -d \
  | tar -x -C /var/lib/docker/volumes/postgrego_storage/_data --numeric-owner
```

Stop the API first. Restoring over a live volume can leave metadata in
`core.files` pointing at a blob that was replaced mid-upload.

## Upgrade

1. Take a database and storage backup and verify the age key.
2. `git pull` (or deploy the new image tag).
3. `./scripts/migrate.sh status` and `./scripts/migrate.sh up`.
4. `docker compose --profile api up -d --build core-api`.
5. `docker compose exec core-api /usr/local/bin/core-api healthcheck`.
6. Run `./scripts/verify.sh`, `./scripts/test-rls.sh`, and a product smoke
   test.
7. Re-run a restore test after a schema change.

Migrations are forward-only in practice; code rollback does not undo a
migration. If a release requires a data migration, keep the old code
compatible with the new schema for the duration of the deploy.

## Capacity and limits

The Compose defaults are sized for a small single-node deployment:

- Postgres: `mem_limit: 1g`, `max_connections: 50`, `shared_buffers: 256MB`,
  `work_mem: 4MB`, checksums on, `pg_stat_statements` preloaded.
- API: `mem_limit: 256m`, `read_only: true`, storage volume and `/tmp` tmpfs,
  non-root, no capabilities, `no-new-privileges`.
- Upload concurrency: 4 body reads; each body is staged to disk before a
  database connection is acquired.

Raise `max_connections` with the API pool sizes and the number of workers in
mind. An idle API holds two pools; a busy one can consume all six connections
per pool (`pool_max_conns=6`), so size Postgres and the API together.

Rate limits are in process memory. Two API replicas have independent counters;
put a shared limiter at the reverse proxy if you need a global limit.

## Logs and disk

The Compose logging driver keeps 10 MB × 3 files per container. Plan disk for:

- `postgrego_pgdata` (database, WAL, and temporary files);
- `postgrego_storage` (uploaded blobs, retained after soft delete);
- `backups/` (encrypted dumps and storage archives);
- Docker logs and image layers.

Deleting a file through the API is a soft delete: `core.files.deleted_at` is
set, but the blob remains for audit. Reclaiming that space is a deliberate
manual operation, not an automatic job.

## Single-node boundary

The template does not provide replication, failover, leader election, a
connection pooler, or zero-downtime deploys. The API and Postgres are single
processes. Plan a maintenance window for upgrades, and test restores on a
separate host before relying on them.
