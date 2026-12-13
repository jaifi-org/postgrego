# Contributing to Postgrego

Thanks for taking the time to contribute. Postgrego is a small,
production-oriented template; changes should keep it understandable, boring,
and easy to audit.

## Before you start

- For a security issue, follow [SECURITY.md](SECURITY.md). Do not open a
  public issue.
- For a bug or a feature proposal, open an issue describing the use case and
  the current behavior. Large changes should be discussed before coding.
- Do not add a framework, ORM, queue, cache, or cloud SDK. The project uses
  the Go standard library plus `pgx`, `golang-jwt`, and `x/crypto`; shell is
  limited to operational glue.
- Do not introduce a feature that only one product needs. Product-specific
  code belongs outside this repository.

## Development setup

Requirements:

- Go matching `core-api/go.mod`;
- Docker with Compose v2;
- `gofmt`, `go vet`, and a shell with `bash`;
- `age`, `zstd`, and `pg_restore` only if you are changing backup or restore
  scripts.

The quickstart in [README.md](README.md) brings up Postgres, applies
migrations, and starts the API. For unit tests you do not need a database:

```bash
cd core-api
gofmt -l .
go vet ./...
go test ./...
```

Integration tests are skipped unless `CORE_TEST_DSN` points to a disposable
test database. Never point it at production.

## Style

### Go

- Follow `gofmt`; no exceptions. Run `gofmt -w` on changed files.
- Keep handlers explicit. Prefer small functions and standard-library
  primitives over clever abstractions.
- Use `context.Context` for request-scoped work and always close rows,
  transactions, and response bodies.
- Return typed errors where callers need to branch; log once, at the boundary.
- Do not log secrets, access tokens, refresh tokens, service keys, passwords,
  full request bodies, or decrypted backup contents.
- Add a test when behavior changes. Security-sensitive code needs a test for
  the failure path, not only the happy path.
- Keep SQL parameterized. Identifiers must come from the validated manifest or
  a fixed allowlist; never concatenate request data into SQL.

### Shell and Compose

- Use `#!/usr/bin/env bash` and `set -euo pipefail`.
- Quote variables; prefer `[[ ]]`; use `mktemp` for temporary files.
- Never pass passwords in `argv`. Read secrets from `/run/secrets` or a
  private file.
- Shell is for orchestration: `flock`, `docker exec`, backup/restore wrappers.
  Business logic and integrations belong in Go.
- Keep Compose changes small and reviewable. Do not remove volume protection,
  `cap_drop`, `no-new-privileges`, or read-only mounts without a clear reason.

### Documentation and examples

- Documentation changes are part of the change. Update the README, the
  relevant `docs/` page, and `examples/curl.md` when an endpoint or behavior
  changes.
- Use `example.com` domains and placeholder e-mail addresses in examples.
  Never paste a real host, tenant, token, or customer name.
- Do not claim a capability that the code does not implement. If something is
  experimental or unsupported, say so.

## Commits

Use [Conventional Commits](https://www.conventionalcommits.org/):

```
feat(auth): add password reset rate limit
fix(storage): roll back blob when metadata insert fails
docs(manifest): document read_roles and write_roles
test(api): cover cross-tenant upsert guard
chore(deps): update pgx
```

Keep each commit focused. Explain the why in the body when the change is not
obvious. Reference an issue when one exists.

### Developer Certificate of Origin

Contributions must be signed off under the
[Developer Certificate of Origin 1.1](https://developercertificate.org/). Add
a sign-off line to every commit:

```bash
git commit -s
```

This certifies that you wrote the change, or have the right to submit it under
the project's license. By contributing, you agree that your contribution is
licensed under the Apache License 2.0.

## Pull requests

A pull request should:

- explain the problem and the chosen approach;
- include tests or a clear note about why a test is not possible;
- pass `gofmt`, `go vet ./...`, and `go test ./...` in `core-api`;
- pass `docker compose config -q` if Compose changed;
- update documentation and examples;
- avoid unrelated formatting or refactors.

Before merging, a maintainer will review tenant isolation, authorization,
secret handling, and migration safety. Do not merge your own
security-sensitive change without a second review.

## Migrations

- An applied migration is immutable. Add the next numbered file; do not edit
  history.
- Every product table must have `tenant_id` (or be explicitly service-only),
  `ENABLE` + `FORCE` RLS, a policy keyed on `app.tenant_id`, and grants for
  `app_user`/`service_role` as appropriate.
- Test both `up` and `down` on a disposable database.
- Do not put secrets, product data, or vendor-specific schema in a migration
  that ships with the template.

## Secrets

- No secret in Git, ever. This includes test fixtures, screenshots, logs, and
  example `.env` files.
- Generate credentials with `openssl rand` (or `age-keygen` for backup keys)
  and keep them in files with restrictive permissions.
- If you accidentally commit a secret, rotate it first, then remove it from
  history. A rewrite alone is not enough.

## License

By contributing, you agree that your contribution is licensed under the
Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## Code of conduct

Participation is governed by [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).
