# End-to-end HTTP walkthrough

A copy-paste flow against a running stack: bootstrap an admin, log in, create
and edit a row, upload a file, generate a signed URL, and watch SSE.

Set the base URL once. The template publishes the API on `127.0.0.1:8080` for development. In
production, use your reverse-proxy URL.

```bash
export BASE_URL="${BASE_URL:-http://127.0.0.1:8080}"
export SERVICE_KEY="$(cat secrets/service_key)"
```

The service key is for **admin and bootstrap only**. Everything a browser does
should use a user access token. The examples use `python3` only to parse JSON
from responses; `jq` works the same way.

## 1. Health

```bash
curl -sS "$BASE_URL/health"
```

```json
{"status":"ok","version":"dev","time":"2026-12-13T12:00:00Z"}
```

## 2. Create the first admin (service key)

Replace the e-mail and password. `create_tenant: true` creates a personal
tenant owned by the user.

```bash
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

The response is `{"user": {...}}`. The tenant id is the user id for this
personal tenant.

If the user already exists, the API returns `409 email_exists`. Use a
different address or delete the test user.

## 3. Log in (user token)

```bash
LOGIN=$(curl -sS -X POST "$BASE_URL/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"change-me-please"}')

export ACCESS="$(printf '%s' "$LOGIN" | python3 -c 'import json,sys; print(json.load(sys.stdin)["access_token"])')"
export REFRESH="$(printf '%s' "$LOGIN" | python3 -c 'import json,sys; print(json.load(sys.stdin)["refresh_token"])')"
export TENANT="$(printf '%s' "$LOGIN" | python3 -c 'import json,sys; print(json.load(sys.stdin)["tenant"]["id"])')"
```

The login response contains `access_token`, `refresh_token`, `expires_in`,
`user`, `tenant`, and `memberships`. Access tokens are short-lived.

```bash
curl -sS "$BASE_URL/auth/me" \
  -H "Authorization: Bearer $ACCESS"
```

Refresh when the access token expires:

```bash
curl -sS -X POST "$BASE_URL/auth/refresh" \
  -H 'Content-Type: application/json' \
  -d "{\"refresh_token\":\"$REFRESH\"}"
```

Refresh tokens rotate. Replace `$REFRESH` with the new value from the response.
Reusing an old refresh token revokes the family and forces a new login.

## 4. CRUD

List the example table:

```bash
curl -sS "$BASE_URL/api/data/items?select=id,name,status&order=created_at.desc&limit=20" \
  -H "Authorization: Bearer $ACCESS"
```

Create a row. `tenant_id` and `user_id` are injected by the server.

```bash
ITEM=$(curl -sS -X POST "$BASE_URL/api/data/items" \
  -H "Authorization: Bearer $ACCESS" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Demo item","status":"active"}')

export ITEM_ID="$(printf '%s' "$ITEM" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
```

Read, update, and delete it:

```bash
curl -sS "$BASE_URL/api/data/items/$ITEM_ID" \
  -H "Authorization: Bearer $ACCESS"

curl -sS -X PATCH "$BASE_URL/api/data/items/$ITEM_ID" \
  -H "Authorization: Bearer $ACCESS" \
  -H 'Content-Type: application/json' \
  -d '{"status":"archived"}'

curl -sS -X DELETE "$BASE_URL/api/data/items/$ITEM_ID" \
  -H "Authorization: Bearer $ACCESS"
```

Filtered bulk update and delete use the same routes without an `{id}`:

```bash
curl -sS -X PATCH "$BASE_URL/api/data/items?eq.status=active" \
  -H "Authorization: Bearer $ACCESS" \
  -H 'Content-Type: application/json' \
  -d '{"status":"archived"}'
```

Without a filter, bulk update/delete returns `400 filter_required`. The
explicit `all=true` server escape hatch is not a browser pattern.

Allowed filter operators: `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `like`,
`ilike`, `in`, `is`, `contains`. The column must be in `filterable` in the
manifest.

## 5. Upload a private file

Bucket `docs` is private in the example manifest. Prefix the path with the
tenant id; `core.files` has a global `UNIQUE(bucket, path)`.

```bash
printf 'hello from postgrego\n' > /tmp/postgrego-demo.txt

curl -sS -X PUT "$BASE_URL/api/files/docs/$TENANT/demo.txt" \
  -H "Authorization: Bearer $ACCESS" \
  -H 'Content-Type: text/plain' \
  --data-binary @/tmp/postgrego-demo.txt
```

The response is file metadata, including `id`, `bucket`, `path`, `size_bytes`,
and `sha256`. Uploads above `CORE_API_MAX_UPLOAD` return `413 too_large`.

Download it with the session:

```bash
curl -sS "$BASE_URL/api/files/docs/$TENANT/demo.txt" \
  -H "Authorization: Bearer $ACCESS" \
  -o /tmp/postgrego-download.txt
```

Delete it (soft delete; the blob remains for audit):

```bash
curl -sS -X DELETE "$BASE_URL/api/files/docs/$TENANT/demo.txt" \
  -H "Authorization: Bearer $ACCESS"
```

## 6. Signed URL

Signed URLs do not need a session. The default TTL is 60 seconds; the maximum
is one hour.

```bash
SIGN=$(curl -sS -X POST "$BASE_URL/api/files/sign/docs/$TENANT/demo.txt?expires=300" \
  -H "Authorization: Bearer $ACCESS")

export SIGNED_URL="$(printf '%s' "$SIGN" | python3 -c 'import json,sys; print(json.load(sys.stdin)["signedUrl"])')"

curl -sS "$SIGNED_URL" -o /tmp/postgrego-signed.txt
```

An expired or tampered token returns `403 invalid_signature`.

## 7. Public bucket

`brand` is public in the example manifest. Uploads still require a session;
reads do not.

```bash
curl -sS -X PUT "$BASE_URL/api/files/brand/$TENANT/logo.txt" \
  -H "Authorization: Bearer $ACCESS" \
  -H 'Content-Type: text/plain' \
  --data-binary @/tmp/postgrego-demo.txt

curl -sS "$BASE_URL/public/files/brand/$TENANT/logo.txt"
```

A private bucket requested through `/public/files` returns `404`.

## 8. SSE

SSE is experimental and requires a user token. The example migration attaches
the notify trigger to `app.items`.

Terminal 1:

```bash
curl -N "$BASE_URL/events" \
  -H "Authorization: Bearer $ACCESS" \
  -H 'Accept: text/event-stream'
```

You should receive a `retry: 3000` line and periodic `: ping` comments.

Terminal 2:

```bash
curl -sS -X POST "$BASE_URL/api/data/items" \
  -H "Authorization: Bearer $ACCESS" \
  -H 'Content-Type: application/json' \
  -d '{"name":"SSE item","status":"active"}'
```

Terminal 1 receives a frame shaped like:

```
data: {"schema":"app","table":"items","eventType":"INSERT","new":{"id":"...","tenant_id":"...","name":"SSE item"},"old":null}
```

The API broadcasts only to subscribers of the same tenant and fetches the row
for the event. There is no replay, no per-row role check, and the payload is the
row; do not publish tables that contain secrets. For other tables, attach
`core.notify_change()` with a product migration.

## 9. Admin with the service key

List users:

```bash
curl -sS "$BASE_URL/admin/users?page=1&perPage=50" \
  -H "Authorization: Bearer $SERVICE_KEY"
```

Disable or delete a user:

```bash
curl -sS -X PATCH "$BASE_URL/admin/users/<user-id>" \
  -H "Authorization: Bearer $SERVICE_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"ban_duration":"permanent"}'

curl -sS -X DELETE "$BASE_URL/admin/users/<user-id>" \
  -H "Authorization: Bearer $SERVICE_KEY"
```

A tenant owner cannot be deleted; disable the account instead. Password changes
and bans revoke the user's refresh tokens. The auth middleware also rejects a
disabled account on the next request.

## 10. Log out

```bash
curl -sS -X POST "$BASE_URL/auth/logout" \
  -H 'Content-Type: application/json' \
  -d "{\"refresh_token\":\"$REFRESH\"}"
```

Logout revokes the whole refresh-token family and returns `204`.

## Error shape

Errors are JSON with a stable code:

```json
{"error":"tabela não exposta","code":"unknown_table"}
```

Use the `code` for branching and show `error` to the operator. Do not parse
the message text.
