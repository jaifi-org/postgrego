# Migrations

Postgrego uses [goose](https://github.com/pressly/goose) and four linear
migrations. The cluster bootstrap in `init/` is separate and runs only once,
before any migration.

## The chain

| Version | File | Contents |
|---|---|---|
| `00001` | `00001_core.sql` | `core` types and tables: users, tenants, memberships, refresh/auth tokens, files, API keys, idempotency, outbox, tenant secrets, audit logs; base RLS and grants. |
| `00002` | `00002_auth.sql` | `core.user_identities`, `core.oauth_states`, `core.password_resets`; forced RLS, service-only access. |
| `00003` | `00003_app_example.sql` | Example `app` schema, `app.items`, RLS policy, grants, `core.notify_change()` and the SSE trigger. |
| `00004` | `00004_core_api.sql` | Adds `core.refresh_tokens.tenant_id` and its index so refresh issues the next access token for the correct tenant. |

Each file has a goose `Up` and `Down` section. There are no product-specific
migrations in this repository; the template must be able to clone and boot on
its own.

### `00001_core.sql`

This is the base contract:

- `core.users`, `core.tenants`, `core.tenant_members` with the `owner`,
  `admin`, `member` role enum.
- `core.refresh_tokens` and `core.auth_tokens` as `UNLOGGED` tables. A hard
  crash truncates them, which forces a new login; this is a deliberate
  trade-off for session state, not for durable data.
- `core.files` for storage metadata. Bytes are not in the database.
- `core.api_keys`, `core.idempotency_keys`, `core.outbox`,
  `core.tenant_secrets`, and partitioned `core.audit_logs`.
- `ENABLE` + `FORCE` RLS on every `core` table.
- Minimal grants for `app_user`: insert into `core.outbox` and read
  `core.files`, both constrained by `app.tenant_id`.

### `00002_auth.sql`

The auth tables are credential material and stay closed:

- `core.user_identities` links a user to an external provider (`google`).
- `core.oauth_states` stores the state, redirect target, PKCE verifier, and
  expiry.
- `core.password_resets` stores a SHA-256 hash of the reset token, never the
  token itself.

All three have `ENABLE` + `FORCE` RLS and grants only to `service_role`.
`app_user` is explicitly revoked as defense in depth.

### `00003_app_example.sql`

This is the reference product schema. It demonstrates the minimum contract for
any table you add:

```sql
CREATE TABLE app.items (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    name       text NOT NULL,
    status     text NOT NULL DEFAULT 'active'
               CHECK (status IN ('active', 'archived')),
    user_id    uuid REFERENCES core.users(id),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE app.items ENABLE ROW LEVEL SECURITY;
ALTER TABLE app.items FORCE ROW LEVEL SECURITY;

CREATE POLICY items_tenant_isolation ON app.items
    FOR ALL TO app_user
    USING  (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

GRANT SELECT, INSERT, UPDATE, DELETE ON app.items TO app_user, service_role;
```

It also creates `core.notify_change()`, a `SECURITY DEFINER` trigger function
that publishes `{schema, table, op, id, tenant_id}` on the
`postgrego_changes` channel. The trigger requires the table to have `id` and
`tenant_id` columns. `app.items` gets the notify trigger and an `updated_at`
touch trigger. The `Down` section drops the function only after dropping the
trigger; the `app` schema is dropped with `RESTRICT`, so other product tables
in `app.*` are preserved.

### `00004_core_api.sql`

Access tokens carry the tenant chosen at login. Refresh tokens need the same
tenant to issue the next access token for a user with multiple memberships.
This migration adds `core.refresh_tokens.tenant_id`, a foreign key to
`core.tenants`, and an index. `core.refresh_tokens` is unlogged and disposable,
so there is no backfill.

## Running

The runner executes goose in a one-shot container on `postgrego_net`:

```bash
./scripts/migrate.sh status
./scripts/migrate.sh up
./scripts/migrate.sh down      # one step only
./scripts/migrate.sh version
```

It requires `bin/goose` and the `migrator` password at
`secrets/migrator_password`. The password is passed to psql through a file
inside the container, not through the host command line.

To use a different directory:

```bash
MIGRATIONS_DIR=./migrations ./scripts/migrate.sh up
```

A relative `MIGRATIONS_DIR` is resolved against the repository root. Keep
migrations in the repository unless you are deliberately applying a product's
own chain.

## Rules

- An applied migration is immutable. Create the next numbered file; never edit
  history.
- Every product table must have `tenant_id` unless it is explicitly global
  (`service_only` in the manifest).
- Every product table must use `ENABLE` + `FORCE` RLS and a policy keyed on
  `app.tenant_id`.
- Grant `app_user` only the operations the table needs. Grant `service_role`
  for platform routines. Global tables get no `app_user` grant.
- Keep `pg_notify` payloads small. The default limit is 8 KB; the example
  function sends only identifiers and lets the API read the row.
- Test `up` and `down` on a disposable database. `down` must not drop a schema
  that still contains product tables.
- `migrator` owns the schemas and has `BYPASSRLS`; it is not a superuser. A
  restore into a new cluster still needs `postgres` to recreate roles and
  ownership.

## Adding a product table

Add a new file, for example `00005_product.sql`:

```sql
-- +goose Up
CREATE TABLE app.notes (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    title      text NOT NULL,
    body       text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE app.notes ENABLE ROW LEVEL SECURITY;
ALTER TABLE app.notes FORCE ROW LEVEL SECURITY;

CREATE POLICY notes_tenant_isolation ON app.notes
    FOR ALL TO app_user
    USING  (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

GRANT SELECT, INSERT, UPDATE, DELETE ON app.notes TO app_user, service_role;

CREATE TRIGGER notes_touch_updated_at
    BEFORE UPDATE ON app.notes
    FOR EACH ROW EXECUTE FUNCTION core.touch_updated_at();

CREATE TRIGGER notes_notify_change
    AFTER INSERT OR UPDATE OR DELETE ON app.notes
    FOR EACH ROW EXECUTE FUNCTION core.notify_change();

-- +goose Down
DROP TRIGGER IF EXISTS notes_notify_change ON app.notes;
DROP TRIGGER IF EXISTS notes_touch_updated_at ON app.notes;
DROP TABLE IF EXISTS app.notes;
```

Then add `notes` to the manifest with `readable`, `writable`, `filterable`,
`orderable`, and roles. The API validates the table and columns at boot.

## Bootstrap versus migrations

`init/00-bootstrap.sh` runs only on a new `PGDATA` volume and creates:

- roles `migrator`, `app_user`, `service_role`, `backup_role`;
- schemas `core`, `river`, `extensions`, and ownership of `public`;
- extensions `pg_stat_statements`, `pgcrypto`, `pg_trgm`, `unaccent`, `citext`;
- default privileges and per-role timeouts.

It does not create product tables or data. If you change role grants manually,
write a migration or update the bootstrap; do not rely on an ad-hoc `psql`
session.
