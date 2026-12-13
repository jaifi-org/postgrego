# Data manifest

The core-api is generic. It only serves the tables and buckets described in the
JSON manifest pointed to by `CORE_API_MANIFEST`. With no manifest, the binary
starts with auth and admin only; no product table or bucket is exposed.

The manifest belongs to the product. This repository versions only
`manifests/example.json`; real manifests should stay out of Git.

## Format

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

Unknown fields are rejected. A typo in the manifest fails the boot instead of
being ignored.

## Table fields

| Field | Required | Effect |
|---|---|---|
| `pk` | Yes | Single-column primary key, used by `/{table}/{id}` routes and required for SSE events. |
| `schema` | No | Overrides the manifest-level schema for this table. |
| `readable` | Yes, unless `open_read` | Columns that can be selected and returned. |
| `writable` | No | Columns that can be inserted or updated. |
| `filterable` | No | Columns accepted in query-string filters. Empty means no filters. |
| `orderable` | No | Columns accepted in `order`. Empty means no ordering. |
| `has_user` | No | On create, the server fills `user_id`. |
| `open_read` | No | Exposes every existing column for reading. Opt-in. |
| `open_write` | No | Exposes every existing column for writing, except identity columns and the PK on update. Opt-in. |
| `read_roles` | No | `owner`, `admin`, `member`. Empty means any authenticated member. |
| `write_roles` | No | Same vocabulary; empty means any authenticated member. |
| `service_only` | No | Table has no `tenant_id`; reachable only with the service key and `X-Tenant-ID: *`. |
| `no_single` | No | Composite PK; use filters instead of `/{table}/{id}`. |

`name` and `schema` are labels/identifiers. `schema` defaults to `public`.
Table and column names must match `^[a-z_][a-z0-9_]*$`; bucket names must match
`^[a-z0-9][a-z0-9_-]*$`.

### Read and write allowlists

`readable` is the projection allowlist. A `select=` column not in the list is
rejected with `column not readable`. The insert/update response also uses
`readable`, so a column can be writable but not returned.

`writable` is checked on insert, update, and delete filters. Identity and
lifecycle columns are always server-controlled:

```
tenant_id, user_id, created_by, updated_by, created_at
```

On update, the PK (`id`) is also immutable. On insert, the PK may be supplied
only when it is in `writable` or `open_write` is enabled.

`open_read` and `open_write` expose the database catalog rather than a fixed
list. They are opt-in:

- `open_read` lets `select` and the response include any existing column.
- `open_write` lets insert/update write any existing column except the
  protected identity columns, and the PK is still immutable on update.
- At boot the API logs a warning for every open table that has a column whose
  name contains `token`, `secret`, `password`, `api_key`, `apikey`, `session`,
  `private_key`, or `credential`. The warning does not fail the boot; it is a
  signal to switch to explicit allowlists.

### Roles

`read_roles` and `write_roles` use the same three tenant roles as the JWT:

- `owner`
- `admin`
- `member`

The list is checked in the handler before SQL. A user whose role is not listed
receives `403 forbidden_role`. An empty or omitted list preserves compatibility
with older manifests and allows any authenticated member of the tenant.

The service key bypasses these role lists. It is a backend credential, not a
user role.

### Tenant and identity injection

For a normal user JWT:

- `tenant_id` is set from the token; a body value is rejected because the
  column is not writable.
- `has_user: true` fills `user_id` with the tenant id (the template convention,
  where the tenant id is the owner's user id). Only enable `has_user` if your
  tenant ids follow that convention; otherwise leave it off and set `user_id`
  explicitly in product code.
- The query is also filtered by `tenant_id` in addition to RLS.

For a service call with `X-Tenant-ID: <uuid>`:

- The explicit tenant is injected into `tenant_id`.
- If `X-User-ID` is present and `has_user` is true, it becomes `user_id`.

For a service call with `X-Tenant-ID: *` (cross-tenant):

- The body must provide `tenant_id` (or, by legacy convention, `user_id`) on
  insert.
- `has_user` tables require an explicit `user_id` in the body.
- Reads and bulk writes are not tenant-filtered; the service key is trusted to
  scope them with filters.

### Upsert

`POST /api/data/{table}?on_conflict=col1,col2` uses `ON CONFLICT`. The columns
must exist and be readable. The `DO UPDATE` set excludes identity columns and
the conflict columns. In a tenant-scoped table the clause also requires
`table.tenant_id = excluded.tenant_id`, so a cross-tenant service upsert cannot
move or overwrite another tenant's row through a primary-key collision.

`ignore_duplicates=true` turns the clause into `DO NOTHING`.

## Query API

### Filters

The filter syntax is `?<op>.<column>=<value>`:

```
GET /api/data/items?eq.status=active&order=created_at.desc&limit=50
```

Supported operators: `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `like`, `ilike`,
`in`, `is`, `contains`.

- `in` accepts repeated values or a comma-separated list.
- `is` accepts `null`, `true`, `false`, and `notnull` (the client turns
  `not("col", "is", null)` into `?is.col=notnull`).
- `contains` is for array/JSON containment and is rejected for other types.
- `or` accepts a comma-separated list of simple conditions.

A filter on a column not listed in `filterable` is rejected. `like`/`ilike`
operate on the text representation of the column. Values are cast to the
column type when possible.

### Select, order, pagination

- `select=a,b,c` is a flat projection. Embedded relationships
  (`parent:items(name)`) are rejected; use an explicit endpoint.
- `order=col.asc`, `col.desc`, and `.nullsfirst`/`.nullslast` are accepted for
  columns in `orderable`.
- `limit` is 1..1000 (default 1000); `offset` is zero or greater.
- `count=exact` returns `Content-Range` and `X-Total-Count`.
- `head=true` returns headers without a body.

### Bulk update and delete

`PATCH /api/data/{table}` and `DELETE /api/data/{table}` operate on filters.
Without a filter they return `400 filter_required` unless the caller explicitly
passes `all=true`. The client does not add `all=true` automatically. Even with
`all=true`, a user JWT remains tenant-filtered; only a service key with
`X-Tenant-ID: *` can operate across tenants.

Insert accepts an object or an array of 1..500 objects. Values must be writable
columns.

## SSE and the manifest

`GET /events` uses the same manifest. When a `core.notify_change()` trigger
fires, the hub resolves the reported schema and table through the manifest and
drops the event unless the table:

- is present in the manifest;
- is tenant-scoped (`tenant_id`, not `service_only`);
- has a single-column `pk` (not `no_single`).

The trigger sends only `{schema, table, op, id, tenant_id}`. For insert and
update, the hub reads the row with `where <pk> = $1 and tenant_id = $2` and
emits a payload projected to the `readable` columns. With `open_read`, the
projection is `to_jsonb(row)`, so every existing column is emitted. A table with
neither `readable` nor `open_read` cannot emit (boot validation already
rejects that). Delete events carry only `{ "id": ... }`.

The hub does not evaluate `read_roles`/`write_roles`: SSE is tenant-scoped, not
role-scoped, and role-gated streaming is not implemented. Treat SSE as a
change notification, not an authorization boundary, and do not attach the
trigger to tables that hold secrets.

## Buckets

```json
"buckets": {
  "docs": { "public": false },
  "brand": { "public": true }
}
```

A bucket must be declared to be reachable. `public: true` serves
`GET /public/files/{bucket}/{path}` without an `Authorization` header. Private
buckets require a session or a signed link.

`core.files` has a global `UNIQUE(bucket, path)`. Two tenants using
`docs/report.pdf` collide. Prefix the path with the tenant id (for example
`<tenant-uuid>/report.pdf`) or use a tenant-specific bucket.

## Boot validation

The API fails to start if the manifest:

- contains an unknown JSON field;
- has an invalid schema, table, or column identifier;
- omits `pk`;
- has neither `readable` nor `open_read`;
- references a table that does not exist in the catalog;
- references a column that does not exist;
- has a table without `tenant_id` that is not `service_only`;
- declares `has_user` without a `user_id` column;
- uses a role outside `owner`, `admin`, `member`.

Validation runs against the live catalog before the HTTP listener starts. This
replaces a compiled allowlist: a broken manifest is a deploy-time error, not a
runtime surprise.

## Example table contract

The template migration creates `app.items` as the reference implementation:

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

Every product table needs the same shape: `tenant_id`, `ENABLE` + `FORCE` RLS,
a policy keyed on `app.tenant_id`, and explicit grants. The API does not grant
privileges for you.

## Generating a manifest

`scripts/generate-manifest.py` reads the database catalog and writes a closed
manifest:

```bash
python3 scripts/generate-manifest.py \
  --name example \
  --schema app \
  --out manifests/example.json
```

Defaults:

- `readable` is every non-sensitive column; credentials (`token`, `secret`,
  `password`, `key`, `session`, `credential`) are excluded.
- `writable` excludes identity and lifecycle columns.
- `filterable` is every existing column (a legacy PostgREST-compatible choice;
  narrow it if you want a stricter API).
- `orderable` uses the optional inventory plus `created_at`/`updated_at`.
- `read_roles` defaults to `owner,admin,member`; `write_roles` defaults to
  `owner,admin`.
- `service_only` is set automatically for tables without `tenant_id`.

`--open-read` and `--open-write` exist only for compatibility; they print a
warning and expose the whole catalog. Prefer editing the generated allowlists.

The generator connects through `docker exec postgrego-postgres psql`. Run it
while the stack is up.
