# Release checklist — Postgrego v0.1.0

Estado da preparação do repositório público. Critério global: um terceiro
consegue clonar, subir, criar admin, autenticar, fazer CRUD, upload e leitura
em menos de 10 minutos.

## Fase 0 — Decisões e congelamento

- [x] Base congelada em `6bc185a`
- [x] Branch de trabalho `release/v0.1.0`
- [x] Licença Apache-2.0
- [x] Projeto sem relação com produto interno
- [x] RBAC por `read_roles` / `write_roles`
- [x] SSE mantido e corrigido
- [x] Skill Cloudflare commitada em `.opencode/skills/security-audit`

## Fase 1 — Auditoria

- [x] Unit review + second check (14 achados, 2 primitivos, 3 refutados)
- [x] Cross-unit pass (3 novos achados)
- [x] Chain step (0 cadeias exploráveis)
- [x] Relatório final com lacunas justificadas

## Fase 2 — Segurança

### Auth e sessão
- [x] OAuth state com cookie HttpOnly/SameSite + PKCE
- [x] Troca de senha revoga refresh tokens
- [x] Ban/delete revoga refresh e invalida cache de sessão
- [x] Login limiter com reserva atômica
- [x] Reset limiter com teto e limite por IP
- [x] OAuth start com rate-limit e prune
- [x] `crypto/rand` falha fechado
- [x] `authMW` revalida `disabled_at` e `core.tenants.status`
- [x] OAuth `emailVerified` validado antes do vínculo

### Segredos e infraestrutura
- [x] Postgres recebe só as senhas do banco
- [x] `pg_dump` sem cópia em claro em falha
- [x] Backup do storage sem cópia em claro em falha
- [x] Restore-test em `mktemp -d` 0700
- [x] `test-rls.sh` sem senha em `argv`
- [x] Bootstrap sem senha em `argv`
- [x] Deadman removido do template
- [x] `cap_drop`/`no-new-privileges` no Postgres
- [x] Sem mount `./backups` no Postgres

### Mail e SSRF
- [x] Envio direto ao MX bloqueia loopback/RFC1918/link-local/IP literal
- [x] Endereço validado com `net/mail` e CR/LF rejeitado

### Storage e pool
- [x] Corpo lido antes de adquirir conexão + semáforo de upload
- [x] Upload atômico preservando blob anterior
- [x] 413 tipado
- [x] GET/sign com `X-Tenant-ID` explícito filtra tenant

### Autorização e produto
- [x] `open_*` opt-in + aviso de coluna sensível
- [x] `read_roles` / `write_roles` no manifesto e nos handlers
- [x] SSE com tenant na linha, allowlist de colunas e PK
- [x] Upsert com guarda de tenant
- [x] `GET /admin/users?tenant_id=` e `/admin/tenants/{id}/users`
- [x] Auditoria best-effort em `core.audit_logs`
- [x] Cliente sem `all=true` automático
- [x] Cliente: `getSession`, `not()`, `onConflict`, reset/OAuth
- [x] Partição DEFAULT para `core.audit_logs`

### Dependências
- [x] Go 1.27.5
- [x] pgx 5.13.0 (CVE crítica corrigida)
- [x] jwt 5.4.0, x/crypto 0.61.0, x/text 0.45.0, x/sys 0.51.0
- [x] `go mod verify` + `govulncheck` limpo
- [x] Bases pinadas por digest
- [x] Goose v3.24.1 com SHA-256

## Fase 3 — Clone limpo

- [x] Migrations lineares: core, auth, exemplo
- [x] `app.items` com RLS FORCE e grants
- [x] `scripts/bootstrap.sh` / `make bootstrap`
- [x] Goose baixado com checksum
- [x] Compose parametrizado (projeto, redes, volumes, subnet, IP)
- [x] Porta local de desenvolvimento
- [x] Storage com owner 65532 no bootstrap
- [x] Defaults neutros (`example.com`, TZ/ICU por env)
- [x] Quickstart na ordem correta
- [x] Scripts sem `/root`, `/var/lib/docker`, `/tmp/opencode`
- [x] Backup/restore portáveis
- [x] Primeiro admin documentado e testado

## Fase 4 — Release hygiene

- [x] `docs/PRODUCAO-VANTERO.md` removido
- [x] Script de dead-man switch específico de produto removido
- [x] Zero referências a produto interno no código/docs/compose
- [x] `LICENSE` Apache-2.0 + `NOTICE` + `THIRD-PARTY.md`
- [x] `SECURITY.md`, `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, `CHANGELOG.md`, `ROADMAP.md`
- [x] README EN + PT-BR
- [x] `openapi.yaml` validado (30 operações)
- [x] `examples/curl.md`
- [x] Módulo renomeado para `github.com/postgrego/postgrego`
- [x] Histórico squashado em commit único (branch `public`)

## Fase 5 — CI e supply chain

- [x] Workflow Go (vet, test, race, build)
- [x] Workflow de integração com Postgres efêmero
- [x] Workflow compose config + shellcheck
- [x] Gitleaks + secret scanning
- [x] CodeQL
- [x] Build de imagem + Trivy + SBOM
- [x] Release multi-arch no GHCR + assinatura
- [x] Dependabot
- [x] Actions pinadas por SHA
- [ ] Branch protection aplicada (depende do remoto)
- [ ] Tag `v0.1.0` (depende do push autorizado)

## Fase 6 — Comunidade

- [x] `make demo`
- [x] `openapi.yaml`
- [x] Exemplos de login, CRUD, upload, signed URL, SSE
- [x] Não-objetivos declarados
- [x] Demo de 10 minutos validada em stack descartável

## Fase 7 — Verificação final

- [x] `go vet ./...`
- [x] `go test ./...`
- [x] `go test -race ./...` (container Go 1.27.5)
- [x] Integração com Postgres real (`ci-integration.sh`)
- [x] `docker compose config -q`
- [x] Clone limpo em ambiente descartável
- [x] Dois stacks simultâneos
- [x] `gitleaks` no histórico
- [x] `govulncheck`
- [x] Upload, backup e restore testados
- [x] Mensagem no Telegram (enviada, message_id 113)

## Limitações conhecidas do v0.1

- SSE é por tenant; não há RBAC por papel no stream (apenas projeção de colunas).
- Buckets compartilham um namespace global de `bucket/path`; uploads de outro
  tenant recebem 409, não sobrescrevem.
- O audit global `GET /admin/users` e `GET /admin/users/{id}` não é auditado;
  mutações e a listagem por tenant são.
- Sem Studio, PostgREST, RPC genérica, replay de SSE, HA ou storage S3.
