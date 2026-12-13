# Security policy

## Supported versions

Postgrego is pre-1.0. Security fixes are made on the latest `0.1.x` release
and on the current `release/v0.1.0` branch. Older snapshots and forks are not
supported.

| Version | Supported |
|---|---|
| `0.1.x` | Yes |
| `< 0.1` | No |

## Reporting a vulnerability

**Do not open a public issue, discussion, or pull request for a suspected
vulnerability.**

Send a private report to:

```
security@example.com   <!-- REPLACE THIS ADDRESS BEFORE PUBLISHING -->
```

The address above is a placeholder. The maintainers must replace it with a
monitored security mailbox, and should publish a PGP key or an encrypted
reporting channel, before this repository is announced publicly.

Please include:

- the affected version or commit;
- the deployment shape (Postgres + `core-api`, optional proxy, manifest
  contents with secrets removed);
- reproduction steps or a minimal proof of concept;
- the impact you believe is possible, and any known mitigations;
- whether you want public credit.

Do not include live credentials, personal data, database dumps, or production
URLs. Redact tokens, cookies, service keys, and connection strings.

## What to expect

- We aim to acknowledge a report within 3 business days.
- We will confirm scope, reproduce the issue, and agree on a fix timeline
  with the reporter.
- We will coordinate disclosure. The default target is a fix and advisory
  within 90 days of the initial report. If a fix takes longer, we will explain
  why and agree on a revised date.
- Please give us a reasonable window before publishing. We will credit
  reporters who want credit.

## Scope

In scope:

- `core-api` authentication, authorization, tenant isolation, data API,
  storage, signed URLs, admin API, SSE, and request handling;
- `init/` and `migrations/` where they affect roles, grants, RLS, or default
  privileges;
- `docker-compose.yml`, secret mounting, and container hardening defaults;
- `scripts/` where they handle credentials, backups, or restore;
- the optional browser client in `client/client.ts`;
- documentation that could cause an operator to deploy an insecure setup.

Out of scope:

- vulnerabilities in PostgreSQL, Go, the base images, goose, age, zstd, Caddy,
  or other third-party components (report them upstream; tell us if the
  template needs a version bump or mitigation);
- product schemas, product workers, business rules, and manifests maintained
  outside this repository;
- misconfiguration by the operator, including publishing the service key,
  exposing the database port, disabling RLS, or granting `app_user`
  `BYPASSRLS`;
- denial of service through resource exhaustion without a concrete bypass of
  an intended limit;
- social engineering, phishing, and physical attacks;
- issues that require an already-compromised host, database superuser, or
  service key;
- missing hardening headers or best practices with no demonstrated impact.

## Security model in one page

- `app_user` has no `BYPASSRLS`; product tables use `ENABLE` + `FORCE` RLS and
  policies keyed on `app.tenant_id`, which `core-api` sets per transaction.
- `service_role` has `BYPASSRLS` and is reachable only through the service key
  held by the backend. The service key is not a browser credential.
- Access tokens are short-lived HS256 JWTs with a `kid`; refresh tokens are
  opaque, hashed at rest, rotated, and grouped in families. Reuse of a rotated
  token revokes the family.
- Password changes and password resets delete the user's refresh tokens.
- Login, password reset, and OAuth start use in-process reservation-based rate
  limits. They are per API process; a multi-instance deployment needs a shared
  limiter in front of the API.
- Google OAuth uses a state cookie (`HttpOnly`, `SameSite=Lax`, `Secure` when
  the app URL is HTTPS) and PKCE, and validates the ID token signature,
  issuer, audience, expiry, and verified e-mail.
- The admin API is service-key only. It is not reachable with a user JWT.
- Uploads are written to a private temporary file first, sniffed, installed
  atomically with rollback of the previous blob, and capped by size and a
  concurrency semaphore.
- Secrets are read from files under `/run/secrets`; Postgres receives only the
  database passwords. Backups are encrypted with age before they touch the
  backup directory.

Known limitations are documented in `README.md`, `docs/operations.md`, and
`ROADMAP.md`. Do not assume features that are not listed there.
