# `client.ts` — optional browser client

A single, dependency-free TypeScript file that covers the common subset of a
data client used by browser apps. It talks to `core-api` through relative paths
(`/auth`, `/api`, `/public`, `/events`), so it works on the same origin as the
application.

It is optional. The API is plain HTTP; you can use `fetch` directly. The
client exists to reduce the diff when replacing a Supabase-style client, not to
hide the API.

## Browser use

```ts
import { createClient } from "./client";

export const db = createClient("https://app.example.com");
```

The exported object is not named `supabase` in this file. Your integration
module can alias it if that reduces the initial diff.

## Server-side use

```ts
const db = createClient(process.env.CORE_API_URL!, {
  serviceKey: process.env.CORE_API_SERVICE_KEY, // server only
  tenantId: "00000000-0000-0000-0000-000000000000",
  userId: "00000000-0000-0000-0000-000000000000", // optional actor
});
```

**Never put the service key in a browser bundle, a mobile app, or a public
environment variable.** It bypasses tenant role checks and can read across
tenants with `tenantId: "*"`. Browser code must authenticate a user and use the
user's JWT.

Admin calls made this way are audited by the server. `userId` becomes the actor
recorded in `core.audit_logs`, not an authentication credential.

`auth.admin.listUsers` lists platform-wide. The server also supports
`GET /admin/users?tenant_id=<uuid>` and `GET /admin/tenants/{id}/users`, but
this client does not expose them yet; call them with `fetch` when you need a
tenant-scoped listing with each user's role.

## Coverage

| API | Status |
|---|---|
| `auth.signInWithPassword`, `signOut`, `getSession`, `refreshSession` | Implemented |
| `auth.getUser`, `onAuthStateChange` | Implemented |
| `auth.resetPasswordForEmail` | Implemented (`POST /auth/forgot`) |
| `auth.signInWithOAuth({ provider: "google" })` | Implemented (browser redirect) |
| `auth.updateUser({ password, current_password })` | Implemented; current password required |
| `auth.admin.createUser/getUserById/updateUserById/deleteUser/listUsers` | Implemented; requires `serviceKey`. `listUsers` has no `tenant_id` option yet |
| `from(t).select/insert/update/upsert/delete` | Implemented |
| Filters `eq/neq/gt/gte/lt/lte/like/ilike/in/is/contains/match/or` | Implemented |
| `order/limit/range/single/maybeSingle/count` | Implemented |
| `storage.upload/download/remove/getPublicUrl/createSignedUrl(s)` | Implemented |
| `rpc(fn, args)` | Stub; returns `rpc_not_supported` unless you provide an `rpc` handler |
| `channel()/realtime` | Experimental SSE; see below |
| Embedded select (`parent:items(name)`) | Rejected; use an explicit endpoint |

## Differences that matter

### Session

The session is stored in `localStorage` under `postgrego.auth` (configurable
with `storageKey`). The client refreshes 60 seconds before expiry and uses a
single-flight promise, so concurrent tabs do not issue duplicate refreshes. A
failed refresh clears the session and emits `SIGNED_OUT`.

### Errors

Methods resolve `{ data, error }` and do not throw on an HTTP error. Check
`error` before using `data`. Network failures use `code: "network"`.

### Bulk update and delete

The client-side automatic `all=true` behavior was removed. An update or delete
without a filter reaches the server and is rejected with `400 filter_required`.
Add a filter. `all=true` remains an explicit server-side escape hatch; do not
use it from a browser.

### Upsert

`upsert(values, { onConflict })` requires `onConflict`. There is no implicit
`id` default, because not every table has an `id` and the server validates the
column against the manifest. The server also applies a tenant guard on
tenant-scoped tables.

```ts
await db.from("items").upsert({ id, name: "x" }, { onConflict: "id" });
```

### `not()`

Only the inversions the server understands are accepted:

- `not("status", "eq", "archived")` becomes `neq.status=archived`;
- `not("deleted_at", "is", null)` becomes `is.deleted_at=notnull`;
- every other operator fails locally with `not_unsupported`.

Sending `notin`/`notlike` or reusing the positive operator would silently
invert the filter, so the client refuses instead.

### Password reset and OAuth

- `resetPasswordForEmail(email)` calls `POST /auth/forgot`. The server always
  returns a neutral response, whether or not the address exists.
- The e-mail link carries a one-time token. To finish the reset, send it to
  `POST /auth/reset` with `{ token, password }`. There is no dedicated client
  method for the final step in this version; call the endpoint with `fetch` or
  add a helper in your app.
- `signInWithOAuth({ provider: "google" })` navigates to
  `/auth/oauth/google/start`. The server creates state and PKCE, sets the state
  cookie, and redirects to Google. The callback returns to `OAUTH_APP_URL`.
  `redirectTo` is accepted but not honored in this version.
- `updateUser({ password })` without `current_password` is refused. The
  authenticated password change requires the current password; use the reset
  flow for a forgotten password.
- `signUp()` is intentionally disabled. Users are created through the admin
  API.

### Storage

- Upload overwrites the path; there is no version history and `upsert: false`
  is not enforced.
- An upload above `CORE_API_MAX_UPLOAD` fails with `413 too_large`; when the
  server's upload semaphore is full it fails with `503 upload_busy`, so retry
  with backoff.
- `getPublicUrl` points to `/public/files/...` and only works for buckets
  marked public in the manifest.
- Signed links are HMAC-signed, expire in at most one hour, and are served by
  `/signed/files/...` without a session.
- Paths should include the tenant id when different tenants may use the same
  file name; `core.files` has a global `UNIQUE(bucket, path)`.

### RPC

There is no generic RPC endpoint. `rpc()` returns `rpc_not_supported` unless
the application supplies an `rpc` handler that calls an explicit product
endpoint. Do not add a generic SQL bridge.

### Realtime / SSE

`channel(name)` opens `GET /events` with the current access token. It is
**experimental**:

- only one-way server-to-client events, with no replay or history;
- streams are per tenant; the server filters by `tenant_id`, never by role —
  role-gated SSE is not implemented;
- the payload is projected to the manifest's `readable` columns, or the whole
  row via `to_jsonb` when the table is `open_read`; delete events carry only
  `{"id": ...}`;
- only a manifest table with a `tenant_id` and a single-column primary key is
  published; `service_only` and `no_single` tables never emit;
- the product must attach the `core.notify_change()` trigger to each table;
- the client supports `table`, `event`, and `eq` filters only;
- slow consumers lose events; reload with a query when needed.

Do not use SSE as a security boundary, and do not attach the trigger to tables
with secrets.

## Example

```ts
const { data: session, error } = await db.auth.signInWithPassword({
  email: "admin@example.com",
  password: "change-me-please",
});
if (error) throw new Error(error.message);

const { data: items } = await db
  .from("items")
  .select("id,name,status", { count: "exact" })
  .eq("status", "active")
  .order("created_at", { ascending: false })
  .limit(20);

const { data: file } = await db.storage
  .from("docs")
  .upload("tenant-id/report.pdf", blob, { contentType: "application/pdf" });

const { data: signed } = await db.storage
  .from("docs")
  .createSignedUrl("tenant-id/report.pdf", 300);
```

## Validation

The server is covered by `go test ./...`, `./scripts/verify.sh`, and
`./scripts/test-rls.sh`. This file has no separate browser test harness in the
template; validate it in your application against a real stack. The behavior
above is the contract: if the API changes, update this file and its README in
the same change.
