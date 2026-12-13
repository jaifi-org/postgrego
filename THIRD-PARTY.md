# Third-party software

Postgrego is distributed under the Apache License 2.0. The following
third-party components are used by the template or by the operational
tooling documented here. Each component remains under its own license.

Postgrego is not affiliated with Supabase, Inc.

## Go modules

The `core-api` module is built with the Go standard library and the modules
below. Versions are pinned in `core-api/go.mod` and `core-api/go.sum`.

| Module | Purpose | License |
|---|---|---|
| `github.com/jackc/pgx/v5` | PostgreSQL driver and pool | MIT |
| `github.com/jackc/puddle/v2` | Connection pool used by pgx | MIT |
| `github.com/jackc/pgpassfile` | `pgpass` parsing used by pgx | MIT |
| `github.com/jackc/pgservicefile` | `pg_service.conf` parsing used by pgx | MIT |
| `github.com/golang-jwt/jwt/v5` | JWT signing and validation | MIT |
| `golang.org/x/crypto` | argon2id and related primitives | BSD-3-Clause |
| `golang.org/x/sync` | Concurrency helpers used by pgx | BSD-3-Clause |
| `golang.org/x/sys` | Low-level system calls used by pgx | BSD-3-Clause |
| `golang.org/x/text` | Text and collation support used by pgx | BSD-3-Clause |
| Go standard library | HTTP, crypto, mail, storage glue | BSD-3-Clause |

## Base images

| Image | License |
|---|---|
| `postgres:17-bookworm` | PostgreSQL License |
| `gcr.io/distroless/static-debian12:nonroot` | Apache-2.0 |

## Operational tools

These tools are not vendored in this repository. They are used to operate a
deployment and must be obtained from their upstream projects.

| Tool | Purpose | License |
|---|---|---|
| goose (`pressly/goose`) | Database migrations | Apache-2.0 |
| age (`FiloSottile/age`) | Encryption of database and storage backups | BSD-3-Clause |
| zstd (`facebook/zstd`) | Compression of storage backups | BSD-3-Clause |
| Python 3 | `scripts/generate-manifest.py` | PSF-2.0 |
| Caddy | Optional reverse proxy in front of the API | Apache-2.0 |

## Security audit skill

The `cloudflare/security-audit-skill` is vendored under
`.opencode/skills/security-audit` and is used as an internal review aid.

| Component | License |
|---|---|
| `security-audit` skill, Copyright (c) 2025-2026 Cloudflare, Inc. | MIT |

The full MIT text is kept at `.opencode/skills/security-audit/LICENSE`.

## Trademarks

PostgreSQL is a registered trademark of the PostgreSQL Global Development
Group. Google and Google Workspace are trademarks of Google LLC. Supabase is
a trademark of Supabase, Inc. Other names may be trademarks of their
respective owners. References are descriptive only and do not imply
affiliation or endorsement.
